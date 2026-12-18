package actions

import (
	"fmt"
	"reflect"
	"time"

	"github.com/element-of-surprise/coercion/plugins"
	"github.com/element-of-surprise/coercion/plugins/registry"
	"github.com/element-of-surprise/coercion/workflow"
	"github.com/element-of-surprise/coercion/workflow/context"
	"github.com/element-of-surprise/coercion/workflow/errors"
	"github.com/element-of-surprise/coercion/workflow/storage"

	"github.com/gostdlib/base/retry/exponential"
	"github.com/gostdlib/base/statemachine"
	"github.com/gostdlib/base/telemetry/log"
	"github.com/gostdlib/base/values/chans"
	"github.com/gostdlib/base/values/generics/result"
)

// Data is the data passed to the state machine.
type Data struct {
	// Action is the action to run.
	Action *workflow.Action
	// Updater is the storage.ActionUpdater to write the action to.
	Updater storage.ActionUpdater
	// Registry is the registry to get the plugin from.
	Registry *registry.Register

	// plugin is the plugin to run. This is set by the GetPlugin state.
	plugin plugins.Plugin
	// interrupted is set when an interrupt (see WithInterrupt) stopped the action before it finished. End records it
	// Cancelled rather than Failed.
	interrupted bool
	// err is the error that occurred during the state machine. As all states must
	// call the End state, this is the error that will be returned.
	err error
}

// ErrInterrupted is wrapped by the error of an action that an interrupt stopped (see WithInterrupt). The action is
// Cancelled, not Failed: it was stopped on purpose, not by a failure of its plugin.
var ErrInterrupted = errors.New("action interrupted by a cancellation request")

// interruptMsg is the message of the attempt an interrupt cut short. Set here to syncronize changes with test code.
const interruptMsg = "plugin execution interrupted by a cancellation request"

type interruptKey struct{}

// WithInterrupt returns a copy of ctx under which an action stops when interrupt closes. Only checks that a
// cancellation request may interrupt run under it: sequence actions and deferred work never do. An interrupt is a
// value, so it survives context.WithoutCancel, and it does not end ctx.
//
// An interrupted action ends Cancelled, and its error wraps ErrInterrupted. Its attempt in flight has its Context
// cancelled and is recorded with the interruption as its error, written with the action's Cancelled state; a
// cooperative plugin stops, and one that ignores its Context is no longer waited for. No further attempt starts,
// including after a wait between retries that the interrupt cuts short. An attempt that ended before the interrupt,
// with a response or by timing out, keeps its result, and an action that already failed for good, permanently or with
// the last attempt its retries allow, stays Failed. A nil interrupt returns ctx.
func WithInterrupt(ctx context.Context, interrupt <-chan struct{}) context.Context {
	if interrupt == nil {
		return ctx
	}
	return context.WithValue(ctx, interruptKey{}, interrupt)
}

// WithoutInterrupt detaches a new run from the caller's check interrupt, preserving unrelated context values.
func WithoutInterrupt(ctx context.Context) context.Context {
	if interruptOf(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, interruptKey{}, (<-chan struct{})(nil))
}

// interruptOf returns the interrupt WithInterrupt put on ctx, or nil if there is none.
func interruptOf(ctx context.Context) <-chan struct{} {
	ch, _ := ctx.Value(interruptKey{}).(<-chan struct{})
	return ch
}

// closed reports whether ch is closed. A nil ch never is.
func closed(ch <-chan struct{}) bool {
	if ch == nil {
		return false
	}
	_, _, closed := chans.TryGet(ch)
	return closed
}

type nower func() time.Time

// Runner is a state machine that runs a workflow.Action.
type Runner struct {
	nower nower
}

// Start stats the statemachine and marks the action as running.
func (r Runner) Start(req statemachine.Request[Data]) statemachine.Request[Data] {
	action := req.Data.Action
	updater := req.Data.Updater

	// This means that it is a recovered action.
	if action.State.Get().Status != workflow.NotStarted {
		switch action.State.Get().Status {
		case workflow.Running:
			req.Next = r.GetPlugin
			return req
		case workflow.Completed, workflow.Failed:
			// This should already be recorded in the DB with no updates needed. We just exit.
			req.Next = nil
			return req
		default:
			// This is a bug. We should never be in this state. The most likely would be Stopped.
			// But this workflow should have never gotten here.
			req.Err = errors.E(req.Ctx, errors.CatInternal, errors.TypeBug, fmt.Errorf("action is in an unsupported state: %v", action.State.Get().Status))
			req.Next = nil
			return req
		}

	}

	state := action.State.Get()
	state.Start = r.now()
	state.Status = workflow.Running
	action.State.Set(state)

	if err := updater.UpdateAction(req.Ctx, action); err != nil {
		log.Fatalf("failed to write Action: %v", err)
	}

	req.Next = r.GetPlugin
	return req
}

// GetPlugin gets the plugin from the registry and sets it in the Data object.
func (r Runner) GetPlugin(req statemachine.Request[Data]) statemachine.Request[Data] {
	action := req.Data.Action

	p := req.Data.Registry.Plugin(action.Plugin)
	// This is defense in depth. The plugin should be checked when the Plan is created.
	if p == nil {
		req.Data.err = errors.E(req.Ctx, errors.CatInternal, errors.TypeBug, fmt.Errorf("plugin %s not found", action.Plugin))
		req.Next = r.End
		return req
	}

	req.Data.plugin = p
	req.Next = r.Execute
	return req
}

// Execute runs the plugin with its retry policy. An interrupt stops a check's attempts.
func (r Runner) Execute(req statemachine.Request[Data]) statemachine.Request[Data] {
	action := req.Data.Action
	backoff := exponential.Must(
		exponential.New(exponential.WithPolicy(req.Data.plugin.RetryPolicy())),
	)

	interrupt := interruptOf(req.Ctx)
	// The interrupt ends the retries' Context too, so it cuts a wait between attempts short. Attempts and their writes
	// use req.Ctx, so the interrupt never keeps the action's state from being written.
	retryCtx, stop := interruptible(req.Ctx, interrupt)
	defer stop()

	err := backoff.Retry(
		retryCtx,
		func(context.Context, exponential.Record) error {
			return r.exec(req.Ctx, req.Data)
		},
	)
	// The interrupt is told apart by what ended the action, not by whether it has closed since: exec reports one that
	// stopped an attempt, and the retries' Context records one that ended a wait between attempts as its cause.
	if errors.Is(err, exponential.ErrRetryCanceled) && errors.Is(context.Cause(retryCtx), ErrInterrupted) {
		// A wait follows every retryable failure, even the last one the action's retries allow, so the interrupt can
		// end one the action would only have left to report it failed for good. That genuine failure wins over the
		// interrupt, as recovery settles it (see fixAction). A wait before an attempt that was still allowed is where
		// the interrupt stopped the action.
		if attempts := action.Attempts.Get(); len(attempts) > action.Retries {
			err = errExhausted(req.Ctx, action, attempts)
		} else {
			err = errInterrupted(req.Ctx, action)
		}
	}
	req.Data.interrupted = errors.Is(err, ErrInterrupted)
	req.Data.err = err
	req.Next = r.End
	return req
}

// interruptible ends the backoff when a check is interrupted, with ErrInterrupted as the cause.
func interruptible(ctx context.Context, interrupt <-chan struct{}) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	release := func() { cancel(nil) }
	if interrupt == nil {
		return ctx, release
	}
	// The default pool refuses the job only when ctx is already done, when there is nothing left to end.
	context.Pool(ctx).Default().Submit(
		ctx,
		func() {
			select {
			case <-interrupt:
				cancel(ErrInterrupted)
			case <-ctx.Done():
			}
		},
	)
	return ctx, release
}

// End marks the end of the action and handles writing the final state to the store.
// If any error was recorded in the Data object, it will be promoted as the error of the Request.
func (r Runner) End(req statemachine.Request[Data]) statemachine.Request[Data] {
	action := req.Data.Action
	updater := req.Data.Updater

	state := action.State.Get()
	switch {
	case req.Data.interrupted:
		state.Status = workflow.Cancelled
	case req.Data.err != nil:
		state.Status = workflow.Failed
	default:
		state.Status = workflow.Completed
	}
	state.End = r.now()
	action.State.Set(state)

	if err := updater.UpdateAction(req.Ctx, action); err != nil {
		log.Fatalf("failed to write Action: %v", err)
	}
	req.Err = req.Data.err
	return req
}

// pluginTimeoutMsg is the message returned when a plugin times out. Set here
// to syncronize changes with test code.
const pluginTimeoutMsg = "plugin execution timed out"

// unexpectedTypeMsg returns a message for when a plugin returns an unexpected response type.
// This is used to syncronize changes with test code.
func unexpectedTypeMsg(plugin plugins.Plugin, got, want any) string {
	return fmt.Sprintf("plugin(%s) returned a type %T but expected %T", plugin.Name(), got, want)
}

// exec runs the action once using the plugin and writes the result to the store, unless the action
// has exceeded the maximum number of retries. In that case, it returns a permanent error that wraps the last
// attempt's error.
//
// If ctx carries an interrupt (see WithInterrupt) that has closed, no attempt starts. One that closes while the
// attempt runs cuts it short: the attempt is recorded as interrupted, and the action is set Cancelled in the same
// write, so a stored action never holds an interrupted attempt that could be read as a plugin failure. Either way exec
// returns a permanent error that wraps ErrInterrupted.
func (r Runner) exec(ctx context.Context, data Data) error {
	action, plugin := data.Action, data.plugin
	if attempts := action.Attempts.Get(); len(attempts) > action.Retries {
		return errExhausted(ctx, action, attempts)
	}
	interrupt := interruptOf(ctx)
	if closed(interrupt) {
		return errInterrupted(ctx, action)
	}

	attempt := workflow.Attempt{
		Start: r.now(),
	}
	runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), action.Timeout)
	out := run(runCtx, plugin, action.Req, interrupt)
	cancel()
	attempt.End = r.now()

	var err error
	switch out.Type() {
	case outcomeTypeInterrupt:
		attempt.Err = &plugins.Error{
			Message:   interruptMsg,
			Permanent: false,
		}
		state := action.State.Get()
		state.Status = workflow.Cancelled
		state.End = attempt.End
		action.State.Set(state)
		err = errInterrupted(ctx, action)
	case outcomeTypeTimeout:
		attempt.Err = &plugins.Error{
			Message:   pluginTimeoutMsg,
			Permanent: false,
		}
		err = attempt.Err
	case outcomeTypeReply:
		err = out.Reply().record(ctx, plugin, &attempt)
	default:
		return errors.E(ctx, errors.CatInternal, errors.TypeBug, fmt.Errorf("unknown attempt outcome %v: %w", out.Type(), errors.ErrPermanent))
	}
	action.Attempts.Append(attempt)
	if writeErr := data.Updater.UpdateAction(ctx, action); writeErr != nil {
		log.Fatalf("failed to write Action: %v", writeErr)
	}
	return err
}

// record stores the plugin reply, rejecting a response that readers would not be able to decode.
func (reply Reply) record(ctx context.Context, plugin plugins.Plugin, attempt *workflow.Attempt) error {
	attempt.Resp, attempt.Err = reply.resp, reply.err
	if attempt.Resp != nil {
		expect := plugin.Response()
		if !isType(attempt.Resp, expect) {
			attempt.Err = &plugins.Error{
				Message:   unexpectedTypeMsg(plugin, attempt.Resp, expect),
				Permanent: true,
			}
			attempt.Resp = nil
		}
	}
	if attempt.Err == nil {
		return nil
	}
	if attempt.Err.Permanent {
		return errPermanent(ctx, attempt.Err)
	}
	return attempt.Err
}

// errExhausted returns the permanent error for an action whose attempts exceed its retries. It wraps the last
// attempt's *plugins.Error, when there is one, so callers can reach the real failure with errors.As.
func errExhausted(ctx context.Context, action *workflow.Action, attempts []workflow.Attempt) error {
	if len(attempts) == 0 || attempts[len(attempts)-1].Err == nil {
		return errors.ErrPlugin(ctx, fmt.Errorf("action(%s) exhausted %d retries: %w", action.Name, action.Retries, errors.ErrPermanent))
	}
	last := attempts[len(attempts)-1].Err
	return errors.ErrPlugin(ctx, fmt.Errorf("action(%s) exhausted %d retries: %w: %w", action.Name, action.Retries, errors.ErrPermanent, last))
}

// errInterrupted returns the permanent error for an action an interrupt stopped, so its retry stops. It wraps
// ErrInterrupted.
func errInterrupted(ctx context.Context, action *workflow.Action) error {
	return errors.ErrPlugin(ctx, fmt.Errorf("action(%s): %w: %w", action.Name, ErrInterrupted, errors.ErrPermanent))
}

// errPermanent returns err marked permanent, so the retry of the action stops.
func errPermanent(ctx context.Context, err *plugins.Error) error {
	return errors.ErrPlugin(ctx, fmt.Errorf("%w: %w", errors.ErrPermanent, err))
}

func (r Runner) now() time.Time {
	if r.nower == nil {
		return time.Now().UTC()
	}
	return r.nower().UTC()
}

//go:generate go tool github.com/gostdlib/base/values/generators/union -n outcome -t Reply,Timeout,Interrupt -noAny -output attempt_outcome_union.go

// Reply holds the result returned by the plugin itself.
type Reply struct {
	resp any
	err  *plugins.Error
}

// Timeout means the attempt context ended before a reply.
type Timeout struct{}

// Interrupt means a cancellation request stopped the check.
type Interrupt struct{}

// run executes the plugin on the default pool and reports what ended the attempt. The default pool refuses work only
// when ctx is already done, which counts as a timeout. On an interrupt the caller cancels ctx so the plugin can stop.
//
// The plugin runs on the default pool, never on a Limited pool ctx may carry: a Limited pool can be shared with (and
// have its tokens held by) the parent sequence, which would starve the plugin until every attempt times out, and a
// plugin that ignores ctx would hold a Limited slot forever.
func run(ctx context.Context, plugin plugins.Plugin, req any, interrupt <-chan struct{}) outcome {
	rv := result.New[outcome]()
	ok := context.Pool(ctx).Default().Submit(
		ctx,
		func() {
			var out outcome
			resp, err := plugin.Execute(ctx, req)
			out.SetReply(Reply{resp: resp, err: err})
			rv.Set(out, nil)
		},
	)
	var out outcome
	if !ok {
		out.SetTimeout(Timeout{})
		return out
	}

	select {
	case <-interrupt:
		// The attempt is classified by what ended it first: a response or a timeout that came with the interrupt
		// still counts as the attempt's own end.
		if !closed(rv.Done()) && ctx.Err() == nil {
			out.SetInterrupt(Interrupt{})
			return out
		}
	case <-rv.Done():
	case <-ctx.Done():
	}

	// The worker always Sets a nil error, so an error here can only be the context ending first.
	out, err := rv.Wait(ctx)
	if err != nil {
		out.SetTimeout(Timeout{})
	}
	return out
}

func isType(a, b any) bool {
	return reflect.TypeOf(a) == reflect.TypeOf(b)
}
