/*
Package coercion provides a workflow engine that can execute complex workflows using
reusable plugins. This is designed for localized workflows and not workflows on shared mediums.
Aka, there are no policy engines, emergency stop systems or centralization mechanisms that keep
teams from running over each other.

Use of this package encourages using github.com/gostdlib/base/init.Service() in your main after your flag parsing.
*/
package coercion

import (
	"fmt"
	"iter"
	"time"

	"github.com/element-of-surprise/coercion/internal/execute"
	"github.com/element-of-surprise/coercion/plugins/registry"
	"github.com/element-of-surprise/coercion/workflow"
	"github.com/element-of-surprise/coercion/workflow/errors"
	"github.com/element-of-surprise/coercion/workflow/storage"
	"github.com/element-of-surprise/coercion/workflow/utils/walk"
	"github.com/google/uuid"
	"github.com/gostdlib/base/context"
	"github.com/gostdlib/base/values/chans"
)

// This makes UUID generation much faster.
func init() {
	uuid.EnableRandPool()
}

// ErrNoLocalRun is wrapped by Cancel when storage says Running but this Workstream has no run to signal.
// Retry once recovery owns the plan. WithNoRecovery returns a permanent recovery-disabled error instead.
var ErrNoLocalRun = errors.NoLocalRun

// Result is a generic result returned in a stream of results.
type Result[T any] struct {
	// Data is the data to be returned.
	Data T
	// Err is an error in the stream. Data will be its type's zero value.
	Err error
}

// Workstream provides a way to submit and execute workflow.Plans. You only need one Workstream
// per application. It is safe to use concurrently.
type Workstream struct {
	reg   *registry.Register
	exec  *execute.Plans
	store storage.Vault

	execOptions []execute.Option
}

// Option is an optional argument for New(). For future use.
type Option func(*Workstream) error

// WithMaxLastUpdate sets the maximum amount of time that can pass between updates to a Plan.
// If a Plan has not been updated in this amount of time, it is considered stale and cannot be recovered or resumed:
// startup recovery and Wait mark it Failed with FRExceedRecovery instead of running it.
// If this is not set, the default is 30 minutes.
func WithMaxLastUpdate(d time.Duration) Option {
	return func(w *Workstream) error {
		w.execOptions = append(w.execOptions, execute.WithMaxLastUpdate(d))
		return nil
	}
}

// WithMaxSubmit sets the maximum amount of time that can pass between submission and start of a Plan.
// If a Plan has not been started in this amount of time, it is considered stale and cannot be started.
// If this is not set, the default is 30 minutes.
func WithMaxSubmit(d time.Duration) Option {
	return func(p *Workstream) error {
		p.execOptions = append(p.execOptions, execute.WithMaxSubmit(d))
		return nil
	}
}

// WithNoRecovery disables recovery at startup and by Wait. It does not prevent cancelling a locally running
// plan or recovering a plan in a future Workstream without this option.
func WithNoRecovery() Option {
	return func(w *Workstream) error {
		w.execOptions = append(w.execOptions, execute.WithNoRecovery())
		return nil
	}
}

// New creates a new Workstream.
func New(ctx context.Context, reg *registry.Register, store storage.Vault, options ...Option) (*Workstream, error) {
	if store == nil {
		return nil, errors.E(ctx, errors.CatInternal, errors.TypeBug, errors.New("storage is required"))
	}
	if reg == nil {
		return nil, errors.E(ctx, errors.CatInternal, errors.TypeBug, errors.New("registry is required"))
	}

	// Some storage systems may need to recover from a previous state after a crash.
	if r, ok := store.(storage.Recovery); ok {
		if err := r.Recovery(ctx); err != nil {
			return nil, errors.E(ctx, errors.CatInternal, errors.TypeBug, err)
		}
	}

	ws := &Workstream{reg: reg, store: store}
	for _, o := range options {
		if err := o(ws); err != nil {
			return nil, err
		}
	}

	exec, err := execute.New(ctx, store, reg, ws.execOptions...)
	if err != nil {
		return nil, errors.E(ctx, errors.CatInternal, errors.TypeBug, err)
	}
	ws.exec = exec

	return ws, nil
}

type defaulter interface {
	Defaults()
}

// Submit submits a workflow.Plan to the Workstream for execution. It returns the UUID of the plan.
// If the plan is invalid, an error is returned. The plan is not executed on Submit(), you must use
// Start() to begin execution. Using the Plan object after submitting it results in undefined behavior.
// To get the status of the plan, use the Status method.
func (w *Workstream) Submit(ctx context.Context, plan *workflow.Plan) (uuid.UUID, error) {
	if err := w.populateRegistry(ctx, plan); err != nil {
		return uuid.Nil, err
	}
	w.requestDefaults(ctx, plan)

	if err := workflow.Validate(plan); err != nil {
		return uuid.Nil, err
	}

	for item := range walk.Plan(plan) {
		if def, ok := item.Value.(defaulter); ok {
			def.Defaults()
		}
	}
	plan.SubmitTime = w.now()

	if err := w.store.Create(ctx, plan); err != nil {
		return uuid.Nil, err
	}

	return plan.ID, nil
}

type setPlanIDer interface {
	SetPlanID(uuid.UUID)
}

// requestDefaults finds all actions and callds Defaults() on the request objects.
func (w *Workstream) requestDefaults(ctx context.Context, plan *workflow.Plan) {
	for item := range walk.Plan(plan) {
		if item.Value.Type() != workflow.OTPlan {
			item.Value.(setPlanIDer).SetPlanID(plan.ID)
		}
		switch item.Value.Type() {
		case workflow.OTAction:
			a := item.Action()
			if v, ok := a.Req.(defaulter); ok {
				v.Defaults()
			}
		}
	}
}

func (w *Workstream) populateRegistry(ctx context.Context, plan *workflow.Plan) error {
	for item := range walk.Plan(plan) {
		if item.Value.Type() == workflow.OTAction {
			a := item.Action()
			if a.HasRegister() {
				return errors.E(ctx, errors.CatInternal, errors.TypeBug, fmt.Errorf("action(%s) had register set, which is not allowed", a.Name))
			}
			a.SetRegister(w.reg)
		}
	}
	return nil
}

// Start begins execution of a plan with the given id. The plan must have been submitted to the workstream. A plan that
// has already started or has a final state, such as one Cancel stored as Cancelled before it started, is left as it is
// and Start returns nil.
func (w *Workstream) Start(ctx context.Context, id uuid.UUID) error {
	return w.exec.Start(ctx, id)
}

// Cancel stops admission of new sequences and blocks and waits for the plan to reach a terminal state in storage.
// Sequences already admitted finish their remaining actions and retries, and applicable cleanup runs. A nil error
// means the plan is terminal, not necessarily Cancelled: a genuine failure can make it Failed and a fully executed
// last block can still complete normally. Use Wait to read the outcome. An already-terminal plan keeps its outcome.
// A submitted plan that has not started is stored as Cancelled without running anything, including cleanup.
//
// Concurrent callers share the run's completion. Ending ctx stops only that caller's wait; it does not undo an
// accepted request. The request itself is not persisted. If the service restarts before the plan finishes, normal
// recovery may start more work; call Cancel again. Do not synchronously wait for a plan's cancellation from a
// plugin whose completion that same plan must await.
//
// Cancel never starts recovery. A stored Running plan with no local run returns an error wrapping ErrNoLocalRun,
// or the permanent recovery-disabled error with WithNoRecovery. Unknown IDs return a not-found error. A timeout or
// storage error does not confirm the final write; retrying with the same ID is safe.
func (w *Workstream) Cancel(ctx context.Context, id uuid.UUID) error {
	return w.exec.Cancel(ctx, id)
}

// Plan returns the plan with the given id. If the plan does not exist, an error is returned.
func (w *Workstream) Plan(ctx context.Context, id uuid.UUID) (*workflow.Plan, error) {
	return w.store.Read(ctx, id)
}

// Wait waits for the plan with the given id to complete and returns the Plan's final state, which is Completed,
// Failed, Stopped or Cancelled. A cancelled plan is returned like any other finished plan, not as an error. If the plan
// does not exist, or was submitted but not started, an error is returned. If the context is canceled, the error wraps
// the context's cause (errors.Is(err, context.Canceled) holds). If storage records the Plan as Running but no run for
// it is in flight in this Workstream, Wait resumes it from where it left off, as startup recovery does, and waits for
// it; like startup recovery, this assumes this is the only Workstream executing Plans from this storage. A Plan not
// updated within the WithMaxLastUpdate limit is marked Failed instead of resumed and returned. With WithNoRecovery,
// Wait does not resume the Plan and returns a permanent error instead. Errors that
// retrying cannot fix wrap errors.ErrPermanent, as do storage errors after the store has already run out of retries.
func (w *Workstream) Wait(ctx context.Context, id uuid.UUID) (*workflow.Plan, error) {
	return w.exec.Wait(ctx, id)
}

// DefaultStatusInterval is the interval Status uses between updates when it is given one that is not positive.
const DefaultStatusInterval = 10 * time.Second

// Status returns an iterator that will receive updates on the status of the plan with the given id. The interval
// is the time between updates. Iteration terminates after the first Result whose Plan is not Running, or when an error
// occurs. A Plan that is not Running has a final status (Completed, Failed, Stopped or Cancelled) or is NotStarted
// (Submit stored it but Start has not run it yet), so a Plan read before it starts ends iteration too. A Plan stays
// Running while cancellation drains admitted work and runs cleanup.
// If the Context is canceled, this will stop iteration. It is not necessary to cancel the iterator, but it will
// be running in the background until the interval expires. Regardless of the final status of the Plan,
// the last Result will have Err set to nil. An interval that is not positive uses DefaultStatusInterval.
func (w *Workstream) Status(ctx context.Context, id uuid.UUID, interval time.Duration) iter.Seq[Result[*workflow.Plan]] {
	if interval <= 0 {
		interval = DefaultStatusInterval
	}
	return func(yield func(Result[*workflow.Plan]) bool) {
		t := time.NewTicker(interval)
		defer t.Stop()

		for {
			// Stop on a tick that arrives after ctx is done (ResultOKCanceled) too, so no read starts once ctx is done.
			if _, r := chans.Get(ctx, t.C); r != chans.ResultOK {
				return
			}
			plan, err := w.store.Read(ctx, id)
			if err != nil {
				yield(Result[*workflow.Plan]{Data: nil, Err: err})
				return
			}
			if !yield(Result[*workflow.Plan]{Data: plan, Err: nil}) {
				return
			}
			if plan.State.Get().Status != workflow.Running {
				return
			}
		}
	}
}

func (w *Workstream) now() time.Time {
	return time.Now().UTC()
}
