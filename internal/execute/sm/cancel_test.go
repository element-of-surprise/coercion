package sm

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gostdlib/base/concurrency/sync"
	"github.com/gostdlib/base/statemachine"
	"github.com/gostdlib/base/values/chans"

	"github.com/element-of-surprise/coercion/workflow"
	"github.com/element-of-surprise/coercion/workflow/context"
	"github.com/element-of-surprise/coercion/workflow/storage"
	"github.com/element-of-surprise/coercion/workflow/utils/changes"
)

func getWithin[T any](t *testing.T, ch <-chan T, d time.Duration) (T, chans.Result) {
	ctx, cancel := context.WithTimeout(t.Context(), d)
	defer cancel()
	return chans.Get(ctx, ch)
}

// waitFor waits for a value on, or the close of, ch and fails the test if neither comes in time.
func waitFor[T any](t *testing.T, ch <-chan T, what string) bool {
	t.Helper()
	if _, r := getWithin(t, ch, 5*time.Second); r == chans.ResultCtxDone {
		t.Errorf("timed out waiting for %s", what)
		return false
	}
	return true
}

// runWithin runs f on the pool and fails the test if it does not return in time, so a hang fails instead of stalling.
func runWithin[T any](t *testing.T, f func() T) T {
	t.Helper()
	done := make(chan T, 1)
	context.Pool(t.Context()).Submit(t.Context(), func() { done <- f() })
	got, r := getWithin(t, done, 5*time.Second)
	if !r.OK() {
		t.Fatalf("did not return")
	}
	return got
}

// manualTimer is a testTimer whose timers fire only when the test says so. Each timer made is reported on created.
type manualTimer struct {
	created chan time.Duration
	fire    chan time.Time
}

func newManualTimer() *manualTimer {
	return &manualTimer{created: make(chan time.Duration, 10), fire: make(chan time.Time, 1)}
}

func (m *manualTimer) timer(d time.Duration) (<-chan time.Time, func()) {
	m.created <- d
	return m.fire, func() {}
}

// waitCreated waits for a timer to be made.
func (m *manualTimer) waitCreated(t *testing.T) bool {
	t.Helper()
	return waitFor(t, m.created, "a delay timer")
}

// orderedUpdater is a fakeUpdater that logs its Plan and Block writes in order, including those of UpdateChanges, and
// can run a hook before each Block or Sequence write.
type orderedUpdater struct {
	*fakeUpdater

	mu          sync.Mutex
	order       []string
	beforeBlock func(*workflow.Block)
	beforeSeq   func(*workflow.Sequence)
}

func newOrderedUpdater() *orderedUpdater {
	return &orderedUpdater{fakeUpdater: &fakeUpdater{}}
}

func (o *orderedUpdater) log(entry string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.order = append(o.order, entry)
}

func (o *orderedUpdater) writes() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.order)
}

func (o *orderedUpdater) UpdatePlan(ctx context.Context, plan *workflow.Plan) error {
	o.log(fmt.Sprintf("plan:%v", plan.State.Get().Status))
	return o.fakeUpdater.UpdatePlan(ctx, plan)
}

func (o *orderedUpdater) UpdateBlock(ctx context.Context, block *workflow.Block) error {
	if o.beforeBlock != nil {
		o.beforeBlock(block)
	}
	o.log(fmt.Sprintf("block:%s:%v", block.Name, block.State.Get().Status))
	return o.fakeUpdater.UpdateBlock(ctx, block)
}

func (o *orderedUpdater) UpdateSequence(ctx context.Context, seq *workflow.Sequence) error {
	if o.beforeSeq != nil {
		o.beforeSeq(seq)
	}
	return o.fakeUpdater.UpdateSequence(ctx, seq)
}

func (o *orderedUpdater) UpdateChanges(ctx context.Context, plan *workflow.Plan, before changes.Snapshot) error {
	return storage.WriteChanges(ctx, o, plan, before)
}

func TestCancellation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// nilCancellation uses a nil *Cancellation.
		nilCancellation bool
		// requests is how many Requests are made at once before the object is admitted.
		requests int

		wantRequested bool
		wantAdmitted  bool
	}{
		{
			name:         "Success: with no request an object is admitted and reserved",
			wantAdmitted: true,
		},
		{
			name:          "Success: a request keeps the next object out without reserving it",
			requests:      1,
			wantRequested: true,
		},
		{
			name:          "Success: Requests made at once close admission once",
			requests:      10,
			wantRequested: true,
		},
		{
			name:            "Success: a nil Cancellation ignores Requests, is never requested and always admits",
			nilCancellation: true,
			requests:        2,
			wantAdmitted:    true,
		},
	}

	for _, test := range tests {
		c := NewCancellation()
		if test.nilCancellation {
			c = nil
		}

		g := context.Pool(t.Context()).Group()
		for range test.requests {
			g.Go(t.Context(), func(ctx context.Context) error {
				c.Request()
				return nil
			})
		}
		if err := g.Wait(t.Context()); err != nil {
			t.Fatalf("TestCancellation(%s): Requests: %v", test.name, err)
		}

		if got := c.IsRequested(); got != test.wantRequested {
			t.Errorf("TestCancellation(%s): got IsRequested %v, want %v", test.name, got, test.wantRequested)
		}
		// A nil Cancellation's Requested is nil, which never closes, and chans.TryGet does not take nil channels.
		closed := false
		select {
		case <-c.Requested():
			closed = true
		default:
		}
		if closed != test.wantRequested {
			t.Errorf("TestCancellation(%s): got Requested closed %v, want %v", test.name, closed, test.wantRequested)
		}
		reserved := false
		if got := c.admit(func() { reserved = true }); got != test.wantAdmitted || reserved != test.wantAdmitted {
			t.Errorf("TestCancellation(%s): got admitted %v and reserved %v, want both %v", test.name, got, reserved, test.wantAdmitted)
		}
	}
}

// TestCancellationAdmitRace tests that a Request made while an object is being reserved does not take effect until
// the reservation is made, so the object is admitted wholly before the request, and the next one is kept out.
func TestCancellationAdmitRace(t *testing.T) {
	t.Parallel()

	c := NewCancellation()
	requested := make(chan struct{})
	admitted := c.admit(func() {
		started := make(chan struct{})
		context.Pool(t.Context()).Submit(t.Context(), func() {
			close(started)
			c.Request()
			close(requested)
		})
		waitFor(t, started, "the Request to start")
		// Give the Request time to reach admission's lock: it must not close admission under the reservation.
		time.Sleep(20 * time.Millisecond)
		if c.IsRequested() {
			t.Errorf("TestCancellationAdmitRace: got a Request closing admission while an object was being reserved")
		}
	})
	if !admitted {
		t.Errorf("TestCancellationAdmitRace: got the object being reserved kept out, want it admitted")
	}
	if !waitFor(t, requested, "the Request to return") {
		return
	}
	if c.admit(func() {}) {
		t.Errorf("TestCancellationAdmitRace: got an object admitted after the Request, want it kept out")
	}
}

func TestExecuteBlockCancel(t *testing.T) {
	t.Parallel()

	states := &States{}
	startAt := time.Unix(2000, 0).UTC()

	// env is what a test case drives.
	type env struct {
		c       *Cancellation
		timer   *manualTimer
		updater *orderedUpdater
		// contResults is the Plan's ContChecks result channel.
		contResults chan error
		cancel      context.CancelFunc
	}

	tests := []struct {
		name          string
		entranceDelay time.Duration
		// recovered starts the block Running in a recovered run.
		recovered bool
		// setup configures e before anything runs.
		setup func(t *testing.T, e env)
		// before runs before ExecuteBlock.
		before func(t *testing.T, e env)
		// during runs alongside ExecuteBlock.
		during func(t *testing.T, e env)
		// beforeAdmit runs once the EntranceDelay has ended, before admission.
		beforeAdmit func(t *testing.T, e env)

		wantState     workflow.State
		wantWrites    []string
		wantNext      statemachine.State[Data]
		wantCancelled bool
		wantErr       bool
		wantNoTimer   bool
	}{
		{
			name:          "Success: a request during EntranceDelay wakes it and leaves the block NotStarted and unwritten",
			entranceDelay: time.Hour,
			during: func(t *testing.T, e env) {
				e.timer.waitCreated(t)
				e.c.Request()
			},
			wantNext:      states.PlanDeferredActions,
			wantCancelled: true,
		},
		{
			name:          "Success: a request before the block enters no delay and leaves it NotStarted and unwritten",
			entranceDelay: time.Hour,
			before: func(t *testing.T, e env) {
				e.c.Request()
			},
			wantNext:      states.PlanDeferredActions,
			wantCancelled: true,
			wantNoTimer:   true,
		},
		{
			name:          "Success: a request after the delay fired, before admission, keeps the block NotStarted",
			entranceDelay: time.Hour,
			during: func(t *testing.T, e env) {
				e.timer.waitCreated(t)
				e.timer.fire <- time.Time{}
			},
			beforeAdmit: func(t *testing.T, e env) {
				e.c.Request()
			},
			wantNext:      states.PlanDeferredActions,
			wantCancelled: true,
		},
		{
			name: "Success: a request after admission, while the block's entry is written, does not take the entry back",
			setup: func(t *testing.T, e env) {
				e.updater.beforeBlock = func(*workflow.Block) { e.c.Request() }
			},
			wantState:  workflow.State{Status: workflow.Running, Start: startAt},
			wantWrites: []string{"block:block:Running"},
			wantNext:   states.BlockBypassChecks,
		},
		{
			name:          "Error: a ContChecks failure during EntranceDelay fails the Plan and leaves the block NotStarted",
			entranceDelay: time.Hour,
			during: func(t *testing.T, e env) {
				e.timer.waitCreated(t)
				e.contResults <- fmt.Errorf("ContChecks failed")
				e.timer.fire <- time.Time{}
			},
			wantNext: states.PlanDeferredActions,
			wantErr:  true,
		},
		{
			name:          "Success: with no request the block is entered when its delay ends and written Running once",
			entranceDelay: time.Hour,
			during: func(t *testing.T, e env) {
				e.timer.waitCreated(t)
				e.timer.fire <- time.Time{}
			},
			wantState:  workflow.State{Status: workflow.Running, Start: startAt},
			wantWrites: []string{"block:block:Running"},
			wantNext:   states.BlockBypassChecks,
		},
		{
			name:          "Error: the Context ending during EntranceDelay still stops the block",
			entranceDelay: time.Hour,
			during: func(t *testing.T, e env) {
				e.timer.waitCreated(t)
				e.cancel()
			},
			wantState:  workflow.State{Status: workflow.Stopped},
			wantWrites: []string{"block:block:Stopped"},
			wantNext:   states.PlanDeferredActions,
			wantErr:    true,
		},
		{
			name:          "Success: a recovered Running block was entered before, so a request does not keep it out",
			entranceDelay: time.Hour,
			recovered:     true,
			before: func(t *testing.T, e env) {
				e.c.Request()
			},
			wantState:   workflow.State{Status: workflow.Running, Start: startAt},
			wantWrites:  []string{"block:block:Running"},
			wantNext:    states.BlockBypassChecks,
			wantNoTimer: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			updater := newOrderedUpdater()
			b := &workflow.Block{ID: workflow.NewV7(), Name: "block", EntranceDelay: test.entranceDelay}
			if test.recovered {
				b.State.Set(workflow.State{Status: workflow.Running, Start: startAt})
			} else {
				b.State.Set(workflow.State{})
			}
			plan := &workflow.Plan{ID: workflow.NewV7(), Blocks: []*workflow.Block{b}}
			plan.State.Set(workflow.State{Status: workflow.Running})

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			e := env{
				c:           NewCancellation(),
				timer:       newManualTimer(),
				updater:     updater,
				contResults: make(chan error, 1),
				cancel:      cancel,
			}
			s := &States{store: updater, nower: func() time.Time { return startAt }, testTimer: e.timer.timer}
			if test.beforeAdmit != nil {
				s.testBeforeAdmit = func() { test.beforeAdmit(t, e) }
			}

			if test.setup != nil {
				test.setup(t, e)
			}
			if test.before != nil {
				test.before(t, e)
			}
			if test.during != nil {
				context.Pool(t.Context()).Submit(t.Context(), func() { test.during(t, e) })
			}

			req := statemachine.Request[Data]{
				Ctx: ctx,
				Data: Data{
					Plan:            plan,
					Cancellation:    e.c,
					recovered:       test.recovered,
					contCheckResult: e.contResults,
					blocks:          []block{{block: b, contCheckResult: make(chan error, 1)}},
				},
			}
			req = runWithin(t, func() statemachine.Request[Data] { return s.ExecuteBlock(req) })

			if methodName(req.Next) != methodName(test.wantNext) {
				t.Errorf("TestExecuteBlockCancel(%s): got next %v, want %v", test.name, methodName(req.Next), methodName(test.wantNext))
			}
			if req.Data.cancelled != test.wantCancelled {
				t.Errorf("TestExecuteBlockCancel(%s): got cancelled %v, want %v", test.name, req.Data.cancelled, test.wantCancelled)
			}
			if (req.Data.err != nil) != test.wantErr {
				t.Errorf("TestExecuteBlockCancel(%s): got err == %v, want err == %v", test.name, req.Data.err, test.wantErr)
			}
			if got := b.State.Get(); got != test.wantState {
				t.Errorf("TestExecuteBlockCancel(%s): got block state %+v, want %+v", test.name, got, test.wantState)
			}
			if got := updater.writes(); fmt.Sprint(got) != fmt.Sprint(test.wantWrites) {
				t.Errorf("TestExecuteBlockCancel(%s): got writes %v, want %v", test.name, got, test.wantWrites)
			}
			if test.wantNoTimer && len(e.timer.created) != 0 {
				t.Errorf("TestExecuteBlockCancel(%s): got a delay timer, want no delay", test.name)
			}
		})
	}
}

// TestExecuteBlockBypassedCancel tests that completing a Block an earlier bypassed Block bypasses is its admission:
// a request made first leaves it NotStarted, like an entrance.
func TestExecuteBlockBypassedCancel(t *testing.T) {
	t.Parallel()

	states := &States{}
	at := time.Unix(1000, 0).UTC()

	tests := []struct {
		name string
		// requested makes a request before the Block would be completed.
		requested bool

		wantState  workflow.Status
		wantWrites []string
		wantNext   statemachine.State[Data]
	}{
		{
			name:       "Success: with no request the bypassed Block is written Completed once",
			wantState:  workflow.Completed,
			wantWrites: []string{"block:lister:Completed"},
			wantNext:   states.ExecuteBlock,
		},
		{
			name:      "Success: a request leaves the Block NotStarted and unwritten",
			requested: true,
			wantState: workflow.NotStarted,
			wantNext:  states.PlanDeferredActions,
		},
	}

	for _, test := range tests {
		key := uuid.New()
		seq := &workflow.Sequence{ID: workflow.NewV7(), Name: "seq"}
		seq.State.Set(workflow.State{})
		listed := &workflow.Block{ID: workflow.NewV7(), Name: "listed", Key: key, Sequences: []*workflow.Sequence{seq}}
		listed.State.Set(workflow.State{Status: workflow.Completed})
		lister := &workflow.Block{ID: workflow.NewV7(), Name: "lister", BypassIfBypassed: []uuid.UUID{key}}
		lister.State.Set(workflow.State{})
		plan := &workflow.Plan{ID: workflow.NewV7(), Blocks: []*workflow.Block{listed, lister}}
		plan.State.Set(workflow.State{Status: workflow.Running})

		updater := newOrderedUpdater()
		c := NewCancellation()
		if test.requested {
			c.Request()
		}

		s := &States{store: updater, nower: func() time.Time { return at }}
		req := statemachine.Request[Data]{
			Ctx:  t.Context(),
			Data: Data{Plan: plan, Cancellation: c, blocks: []block{{block: lister, contCheckResult: make(chan error, 1)}}},
		}
		req = runWithin(t, func() statemachine.Request[Data] { return s.ExecuteBlock(req) })

		if methodName(req.Next) != methodName(test.wantNext) {
			t.Errorf("TestExecuteBlockBypassedCancel(%s): got next %v, want %v", test.name, methodName(req.Next), methodName(test.wantNext))
		}
		if req.Data.err != nil {
			t.Errorf("TestExecuteBlockBypassedCancel(%s): got err == %v, want nil", test.name, req.Data.err)
		}
		if req.Data.cancelled != test.requested {
			t.Errorf("TestExecuteBlockBypassedCancel(%s): got cancelled %v, want %v", test.name, req.Data.cancelled, test.requested)
		}
		if got := lister.State.Get().Status; got != test.wantState {
			t.Errorf("TestExecuteBlockBypassedCancel(%s): got Block %v, want %v", test.name, got, test.wantState)
		}
		if test.wantState == workflow.NotStarted && lister.State.Get() != (workflow.State{}) {
			t.Errorf("TestExecuteBlockBypassedCancel(%s): got Block state %+v, want no start or end", test.name, lister.State.Get())
		}
		if got := updater.writes(); fmt.Sprint(got) != fmt.Sprint(test.wantWrites) {
			t.Errorf("TestExecuteBlockBypassedCancel(%s): got writes %v, want %v", test.name, got, test.wantWrites)
		}
	}
}

func TestBlockEndCancelExitDelay(t *testing.T) {
	t.Parallel()

	states := &States{}
	endAt := time.Unix(3000, 0).UTC()

	tests := []struct {
		name string
		// blocks is the number of blocks, the first of which ends.
		blocks int
		// wantAfter is the state ExecuteBlock goes to after BlockEnd.
		wantAfter statemachine.State[Data]
	}{
		{
			name:      "Success: a request cuts a non-final block's ExitDelay short, keeps it Completed and enters no next block",
			blocks:    2,
			wantAfter: states.PlanDeferredActions,
		},
		{
			name:      "Success: a request cuts the final block's ExitDelay short and the Plan completes normally",
			blocks:    1,
			wantAfter: states.PlanPostChecks,
		},
	}

	for _, test := range tests {
		updater := &fakeUpdater{}
		timer := newManualTimer()
		s := &States{store: updater, nower: func() time.Time { return endAt }, testTimer: timer.timer}

		plan := &workflow.Plan{ID: workflow.NewV7()}
		plan.State.Set(workflow.State{Status: workflow.Running})
		var blocks []block
		for i := 0; i < test.blocks; i++ {
			b := &workflow.Block{ID: workflow.NewV7(), Name: fmt.Sprintf("block%d", i), ExitDelay: time.Hour}
			b.State.Set(workflow.State{})
			plan.Blocks = append(plan.Blocks, b)
			blocks = append(blocks, block{block: b, contCheckResult: make(chan error, 1)})
		}
		first := plan.Blocks[0]
		first.State.Set(workflow.State{Status: workflow.Running, Start: endAt.Add(-time.Minute)})

		c := NewCancellation()
		context.Pool(t.Context()).Submit(t.Context(), func() {
			timer.waitCreated(t)
			c.Request()
		})

		req := statemachine.Request[Data]{Ctx: t.Context(), Data: Data{Plan: plan, Cancellation: c, blocks: blocks}}
		req = runWithin(t, func() statemachine.Request[Data] { return s.BlockEnd(req) })

		if req.Data.err != nil {
			t.Errorf("TestBlockEndCancelExitDelay(%s): got err == %v, want nil", test.name, req.Data.err)
		}
		if got, want := first.State.Get(), (workflow.State{Status: workflow.Completed, Start: endAt.Add(-time.Minute), End: endAt}); got != want {
			t.Errorf("TestBlockEndCancelExitDelay(%s): got ended block state %+v, want %+v", test.name, got, want)
		}
		if methodName(req.Next) != methodName(states.ExecuteBlock) {
			t.Errorf("TestBlockEndCancelExitDelay(%s): got next %v, want ExecuteBlock", test.name, methodName(req.Next))
		}

		req = runWithin(t, func() statemachine.Request[Data] { return s.ExecuteBlock(req) })
		if methodName(req.Next) != methodName(test.wantAfter) {
			t.Errorf("TestBlockEndCancelExitDelay(%s): got next after ExecuteBlock %v, want %v", test.name, methodName(req.Next), methodName(test.wantAfter))
		}
		if wantCancelled := test.blocks > 1; req.Data.cancelled != wantCancelled {
			t.Errorf("TestBlockEndCancelExitDelay(%s): got cancelled %v, want %v", test.name, req.Data.cancelled, wantCancelled)
		}
		for _, b := range plan.Blocks[1:] {
			if got := b.State.Get(); got != (workflow.State{}) {
				t.Errorf("TestBlockEndCancelExitDelay(%s): got next block state %+v, want NotStarted with no start or end", test.name, got)
			}
		}
		// Only the ended block is written: the next block was never entered.
		if len(updater.blocks) != 1 {
			t.Errorf("TestBlockEndCancelExitDelay(%s): got %d block writes, want 1", test.name, len(updater.blocks))
		}
	}
}

// cancelRun is a Plan for a run through to its final state, with checks, defers and blocks that each have an ExitDelay
// and no EntranceDelay, and a States that runs it with fake runners and a manual timer.
type cancelRun struct {
	plan  *workflow.Plan
	s     *States
	timer *manualTimer
	data  Data

	mu  sync.Mutex
	ran map[string]int
}

// newCancelRun returns a cancelRun of blocks blocks that writes to store. If contFailOnStop is set, the Plan's
// ContChecks report a genuine failure from the pass running as they are stopped.
func newCancelRun(blocks int, store storage.Vault, contFailOnStop bool) *cancelRun {
	r := &cancelRun{timer: newManualTimer(), ran: map[string]int{}}
	count := func(name string) {
		r.mu.Lock()
		r.ran[name]++
		r.mu.Unlock()
	}
	newChecks := func(name string) *workflow.Checks {
		c := &workflow.Checks{ID: workflow.NewV7(), Actions: []*workflow.Action{{ID: workflow.NewV7(), Name: name}}}
		c.State.Set(workflow.State{})
		c.Actions[0].State.Set(workflow.State{})
		return c
	}
	newBatch := func(when workflow.WhenDeferred) *workflow.DeferBatch {
		b := &workflow.DeferBatch{When: when}
		b.ID = workflow.NewV7()
		b.Name = fmt.Sprint(when)
		b.Actions = []*workflow.Action{{ID: workflow.NewV7(), Name: fmt.Sprint(when)}}
		b.State.Set(workflow.State{})
		b.Actions[0].State.Set(workflow.State{})
		return b
	}

	plan := &workflow.Plan{
		ID:             workflow.NewV7(),
		ContChecks:     newChecks("plan cont"),
		PostChecks:     newChecks("plan post"),
		DeferredChecks: newChecks("plan deferred"),
		DeferredActions: &workflow.DeferredActions{
			ID:              workflow.NewV7(),
			DeferredBatches: []*workflow.DeferBatch{newBatch(workflow.Always), newBatch(workflow.OnSuccess), newBatch(workflow.OnFailure)},
		},
	}
	plan.State.Set(workflow.State{Status: workflow.Running})
	plan.ContChecks.State.Set(workflow.State{Status: workflow.Completed})
	plan.DeferredActions.State.Set(workflow.State{})
	for i := 0; i < blocks; i++ {
		name := fmt.Sprintf("block%d", i)
		seq := &workflow.Sequence{ID: workflow.NewV7(), Name: name, Actions: []*workflow.Action{{ID: workflow.NewV7(), Name: name}}}
		seq.State.Set(workflow.State{})
		seq.Actions[0].State.Set(workflow.State{})
		b := &workflow.Block{
			ID:             workflow.NewV7(),
			Name:           name,
			Concurrency:    1,
			ExitDelay:      time.Hour,
			DeferredChecks: newChecks(name + " deferred"),
			Sequences:      []*workflow.Sequence{seq},
		}
		b.State.Set(workflow.State{})
		plan.Blocks = append(plan.Blocks, b)
	}
	r.plan = plan

	// The Plan's ContChecks pass and are stopped by the run: a pass that is running as they stop may fail.
	results := make(chan error, 1)
	var stop sync.Once
	contCancel := func() {
		stop.Do(func() {
			if contFailOnStop {
				plan.ContChecks.State.Set(workflow.State{Status: workflow.Failed})
				results <- fmt.Errorf("ContChecks failed")
			}
			close(results)
		})
	}

	r.s = &States{
		store:     store,
		testTimer: r.timer.timer,
		testActionRunner: func(ctx context.Context, a *workflow.Action, updater storage.ActionUpdater) error {
			count(a.Name)
			a.State.Set(workflow.State{Status: workflow.Completed})
			return nil
		},
		testChecksRunner: func(ctx context.Context, checks *workflow.Checks) error {
			count(checks.Actions[0].Name)
			checks.State.Set(workflow.State{Status: workflow.Completed})
			return nil
		},
	}

	r.data = Data{Plan: plan, contCheckResult: results, contCancel: contCancel}
	for _, b := range plan.Blocks {
		r.data.blocks = append(r.data.blocks, block{block: b, contCheckResult: make(chan error, 1)})
	}
	return r
}

// run runs the Plan from its first block to its final state with c, and returns whether End stored that state.
func (r *cancelRun) run(ctx context.Context, c *Cancellation) (bool, error) {
	data := r.data
	data.Cancellation = c
	req, err := statemachine.Run("cancelRun", statemachine.Request[Data]{Ctx: ctx, Data: data, Next: r.s.ExecuteBlock})
	return req.Data.TerminalStored, err
}

func (r *cancelRun) ranCount(name string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ran[name]
}

// TestCancelRun runs a Plan whose first block finishes and is cancelled in its ExitDelay, through to its final state.
func TestCancelRun(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// blocks is the number of blocks in the Plan.
		blocks int
		// contFailOnStop has the Plan's ContChecks report a genuine failure from the pass running as they are stopped.
		contFailOnStop bool

		wantStatus workflow.Status
		wantReason workflow.FailureReason
		wantErr    bool
		// wantBatches is the status of the Always, OnSuccess and OnFailure batches.
		wantBatches   []workflow.Status
		wantPostCheck workflow.Status
	}{
		{
			name:          "Success: cancelled before the second block: Cancelled, Always defers only, the next block untouched",
			blocks:        2,
			wantStatus:    workflow.Cancelled,
			wantReason:    workflow.FRUnknown,
			wantBatches:   []workflow.Status{workflow.Completed, workflow.NotStarted, workflow.NotStarted},
			wantPostCheck: workflow.NotStarted,
		},
		{
			name:           "Error: a genuine ContChecks failure while cancelling wins over cancellation",
			blocks:         2,
			contFailOnStop: true,
			wantStatus:     workflow.Failed,
			wantReason:     workflow.FRContCheck,
			wantErr:        true,
			wantBatches:    []workflow.Status{workflow.Completed, workflow.NotStarted, workflow.Completed},
			wantPostCheck:  workflow.NotStarted,
		},
		{
			name:          "Success: cancelled in the final block's ExitDelay: the finished Plan completes normally",
			blocks:        1,
			wantStatus:    workflow.Completed,
			wantReason:    workflow.FRUnknown,
			wantBatches:   []workflow.Status{workflow.Completed, workflow.Completed, workflow.NotStarted},
			wantPostCheck: workflow.Completed,
		},
	}

	for _, test := range tests {
		updater := &fakeUpdater{}
		r := newCancelRun(test.blocks, updater, test.contFailOnStop)
		plan := r.plan

		c := NewCancellation()
		context.Pool(t.Context()).Submit(t.Context(), func() {
			// The first block's ExitDelay is the first delay: it has no EntranceDelay.
			r.timer.waitCreated(t)
			c.Request()
		})
		type result struct {
			stored bool
			err    error
		}
		got := runWithin(t, func() result {
			stored, err := r.run(t.Context(), c)
			return result{stored: stored, err: err}
		})
		err := got.err

		if (err != nil) != test.wantErr {
			t.Errorf("TestCancelRun(%s): got err == %v, want err == %v", test.name, err, test.wantErr)
		}
		if got := plan.State.Get().Status; got != test.wantStatus {
			t.Errorf("TestCancelRun(%s): got Plan status %v, want %v", test.name, got, test.wantStatus)
		}
		if plan.Reason != test.wantReason {
			t.Errorf("TestCancelRun(%s): got Plan reason %v, want %v", test.name, plan.Reason, test.wantReason)
		}
		if got := plan.Blocks[0].State.Get().Status; got != workflow.Completed {
			t.Errorf("TestCancelRun(%s): got first block %v, want Completed", test.name, got)
		}
		if got := plan.Blocks[0].DeferredChecks.State.Get().Status; got != workflow.Completed {
			t.Errorf("TestCancelRun(%s): got first block DeferredChecks %v, want Completed", test.name, got)
		}
		for _, b := range plan.Blocks[1:] {
			if got := b.State.Get(); got != (workflow.State{}) {
				t.Errorf("TestCancelRun(%s): got unentered block state %+v, want NotStarted with no start or end", test.name, got)
			}
			if r.ranCount(b.Name) != 0 || r.ranCount(b.Name+" deferred") != 0 {
				t.Errorf("TestCancelRun(%s): unentered block %s ran its sequence or defers", test.name, b.Name)
			}
		}
		var batches []workflow.Status
		for _, b := range plan.DeferredActions.DeferredBatches {
			batches = append(batches, b.State.Get().Status)
		}
		if fmt.Sprint(batches) != fmt.Sprint(test.wantBatches) {
			t.Errorf("TestCancelRun(%s): got Always/OnSuccess/OnFailure batches %v, want %v", test.name, batches, test.wantBatches)
		}
		if got := plan.PostChecks.State.Get().Status; got != test.wantPostCheck {
			t.Errorf("TestCancelRun(%s): got Plan PostChecks %v, want %v", test.name, got, test.wantPostCheck)
		}
		if got := plan.DeferredChecks.State.Get().Status; got != workflow.Completed {
			t.Errorf("TestCancelRun(%s): got Plan DeferredChecks %v, want Completed", test.name, got)
		}
		if !got.stored {
			t.Errorf("TestCancelRun(%s): got TerminalStored false, want true", test.name)
		}
		if last := updater.plans[len(updater.plans)-1]; last.State.Get().Status != test.wantStatus {
			t.Errorf("TestCancelRun(%s): got final stored Plan %v, want %v", test.name, last.State.Get().Status, test.wantStatus)
		}
	}
}
