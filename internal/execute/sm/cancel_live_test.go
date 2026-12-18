package sm

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/gostdlib/base/concurrency/sync"
	"github.com/gostdlib/base/statemachine"

	testplugins "github.com/element-of-surprise/coercion/internal/execute/sm/testing/plugins"
	"github.com/element-of-surprise/coercion/plugins"
	"github.com/element-of-surprise/coercion/plugins/registry"
	"github.com/element-of-surprise/coercion/workflow"
	"github.com/element-of-surprise/coercion/workflow/context"
	"github.com/element-of-surprise/coercion/workflow/errors"
	"github.com/element-of-surprise/coercion/workflow/storage"
)

const livePluginName = "livePlugin"

// recoveredStart is the Start of the objects a recovered Plan in the live tests had begun before its restart.
var recoveredStart = time.Unix(1000, 0).UTC()

// liveHook runs for call number call (from 1) of the livePlugin for an Arg. A non-nil error fails the attempt.
type liveHook func(ctx context.Context, call int) *plugins.Error

// livePlugin is a plugin whose Execute runs the hook for its Req's Arg, if there is one, and otherwise succeeds. It
// counts the calls for each Arg. hooks must be set before the plugin runs.
type livePlugin struct {
	*testplugins.Plugin
	hooks map[string]liveHook

	mu    sync.Mutex
	calls map[string]int
}

func newLivePlugin() *livePlugin {
	return &livePlugin{
		Plugin: &testplugins.Plugin{PlugName: livePluginName, IsCheckPlugin: true},
		hooks:  map[string]liveHook{},
		calls:  map[string]int{},
	}
}

func (p *livePlugin) Execute(ctx context.Context, req any) (any, *plugins.Error) {
	arg := req.(testplugins.Req).Arg
	p.mu.Lock()
	p.calls[arg]++
	call := p.calls[arg]
	p.mu.Unlock()

	if h := p.hooks[arg]; h != nil {
		if err := h(ctx, call); err != nil {
			return nil, err
		}
	}
	return testplugins.Resp{Arg: "ok"}, nil
}

func (p *livePlugin) callCount(arg string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[arg]
}

// failNow is a liveHook that fails permanently.
func failNow(context.Context, int) *plugins.Error {
	return &plugins.Error{Message: "failed", Permanent: true}
}

// blockUntilDone returns a liveHook that closes entered and waits for its Context to end, as an attempt an interrupt
// cuts short has.
func blockUntilDone(entered chan struct{}) liveHook {
	var once sync.Once
	return func(ctx context.Context, call int) *plugins.Error {
		once.Do(func() { close(entered) })
		<-ctx.Done()
		return &plugins.Error{Message: "context done"}
	}
}

// liveAction returns a NotStarted action of the livePlugin for arg that may retry once.
func liveAction(arg string) *workflow.Action {
	a := &workflow.Action{
		ID:      workflow.NewV7(),
		Name:    arg,
		Plugin:  livePluginName,
		Timeout: time.Minute,
		Retries: 1,
		Req:     testplugins.Req{Arg: arg},
	}
	a.State.Set(workflow.State{})
	return a
}

// liveChecks returns NotStarted Checks with a liveAction for each of args.
func liveChecks(args ...string) *workflow.Checks {
	c := &workflow.Checks{ID: workflow.NewV7()}
	for _, arg := range args {
		c.Actions = append(c.Actions, liveAction(arg))
	}
	c.State.Set(workflow.State{})
	return c
}

// liveBlock describes a block of a live Plan. cont gives the block ContChecks.
type liveBlock struct {
	seqs, concurrency, tolerated int
	cont                         bool
}

// newLivePlan returns a NotStarted Plan with ContChecks, PostChecks and DeferredChecks, an Always, an OnSuccess and an
// OnFailure deferred batch, and blocks. Block i has PostChecks "b<i> post", DeferredChecks "b<i> deferred", an hour long
// ExitDelay and its sequences: sequence j is "b<i>s<j>" and runs a single liveAction of the same name. A block with
// cont set has ContChecks "b<i> cont". The ContChecks of the Plan, "plan cont", and of blocks wait an hour between
// passes.
func newLivePlan(blocks ...liveBlock) *workflow.Plan {
	newBatch := func(when workflow.WhenDeferred) *workflow.DeferBatch {
		b := &workflow.DeferBatch{When: when}
		b.Actions = []*workflow.Action{liveAction(fmt.Sprint(when))}
		b.ID = workflow.NewV7()
		b.Name = fmt.Sprint(when)
		b.State.Set(workflow.State{})
		return b
	}

	plan := &workflow.Plan{
		ID:             workflow.NewV7(),
		ContChecks:     liveChecks("plan cont"),
		PostChecks:     liveChecks("plan post"),
		DeferredChecks: liveChecks("plan deferred"),
		DeferredActions: &workflow.DeferredActions{
			ID:              workflow.NewV7(),
			DeferredBatches: []*workflow.DeferBatch{newBatch(workflow.Always), newBatch(workflow.OnSuccess), newBatch(workflow.OnFailure)},
		},
	}
	plan.ContChecks.Delay = time.Hour
	plan.State.Set(workflow.State{})
	plan.DeferredActions.State.Set(workflow.State{})

	for i, lb := range blocks {
		b := &workflow.Block{
			ID:                workflow.NewV7(),
			Name:              fmt.Sprintf("b%d", i),
			Concurrency:       lb.concurrency,
			ToleratedFailures: lb.tolerated,
			ExitDelay:         time.Hour,
			PostChecks:        liveChecks(fmt.Sprintf("b%d post", i)),
			DeferredChecks:    liveChecks(fmt.Sprintf("b%d deferred", i)),
		}
		if lb.cont {
			b.ContChecks = liveChecks(fmt.Sprintf("b%d cont", i))
			b.ContChecks.Delay = time.Hour
		}
		b.State.Set(workflow.State{})
		for j := 0; j < lb.seqs; j++ {
			name := fmt.Sprintf("b%ds%d", i, j)
			seq := &workflow.Sequence{ID: workflow.NewV7(), Name: name, Actions: []*workflow.Action{liveAction(name)}}
			seq.State.Set(workflow.State{})
			b.Sequences = append(b.Sequences, seq)
		}
		plan.Blocks = append(plan.Blocks, b)
	}
	return plan
}

// newLiveStates returns States that run actions and checks with plugin, write to store and wait on timer.
func newLiveStates(t *testing.T, plugin *livePlugin, store storage.Vault, timer *manualTimer) *States {
	t.Helper()
	reg := registry.New()
	if err := reg.Register(plugin); err != nil {
		t.Fatalf("Register: %v", err)
	}
	return &States{registry: reg, store: store, testTimer: timer.timer}
}

// runLive runs plan from its start to its final state with c, and fails the test if it does not end in time.
func runLive(t *testing.T, s *States, plan *workflow.Plan, c *Cancellation) error {
	t.Helper()
	return runWithin(t, func() error {
		req := statemachine.Request[Data]{Ctx: t.Context(), Data: Data{Plan: plan, Cancellation: c}, Next: s.Start}
		_, err := statemachine.Run("live", req)
		return err
	})
}

// drainHooks keeps the first block check running until its admitted sequence has completed. Neither ordering depends
// on how quickly the workers are scheduled.
func drainHooks(t *testing.T, b *workflow.Block, request func(), checkErr *plugins.Error) map[string]liveHook {
	entered := make(chan struct{})
	seq := b.Sequences[0]
	return map[string]liveHook{
		b.ContChecks.Actions[0].Name: func(context.Context, int) *plugins.Error {
			close(entered)
			waitUntil(t, func() bool { return seq.State.Get().Status == workflow.Completed }, "the admitted sequence to finish")
			return checkErr
		},
		seq.Actions[0].Name: func(context.Context, int) *plugins.Error {
			if _, r := getWithin(t, entered, 5*time.Second); !r.Closed() {
				t.Error("the block check did not start")
				return &plugins.Error{Message: "block check did not start", Permanent: true}
			}
			if request != nil {
				request()
			}
			return nil
		},
	}
}

// waitUntil polls cond until it holds and fails the test if it does not hold in time.
func waitUntil(t *testing.T, cond func() bool, what string) bool {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Errorf("timed out waiting for %s", what)
			return false
		}
		time.Sleep(time.Millisecond)
	}
	return true
}

func batchStatuses(plan *workflow.Plan) []workflow.Status {
	var out []workflow.Status
	for _, b := range plan.DeferredActions.DeferredBatches {
		out = append(out, b.State.Get().Status)
	}
	return out
}

// interruptedAttempt reports whether a, as stored last in store, is Cancelled and holds a single attempt that an
// interrupt cut short: one with a retryable error and no response.
func interruptedAttempt(store *fakeUpdater, a *workflow.Action) error {
	store.lock.Lock()
	defer store.lock.Unlock()
	var stored *workflow.Action
	for _, sa := range store.actions {
		if sa.ID == a.ID {
			stored = sa
		}
	}
	switch {
	case stored == nil:
		return fmt.Errorf("action(%s) was never stored", a.Name)
	case stored.State.Get().Status != workflow.Cancelled:
		return fmt.Errorf("stored action(%s) is %v, want Cancelled", a.Name, stored.State.Get().Status)
	}
	attempts := stored.Attempts.Get()
	if len(attempts) != 1 || attempts[0].Err == nil || attempts[0].Err.Permanent || attempts[0].Resp != nil {
		return fmt.Errorf("stored action(%s) has attempts %+v, want one interrupted attempt", a.Name, attempts)
	}
	return nil
}

// TestCancelActiveBlock runs Plans through to their final state with a cancellation request made while a block's
// sequences run.
func TestCancelActiveBlock(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		blocks []liveBlock
		// contDelay, if set, is the delay between passes of the Plan's ContChecks.
		contDelay time.Duration
		// hooks returns the plugin's hooks. request makes the cancellation request.
		hooks func(request func(), b *workflow.Block) map[string]liveHook

		// wantSeqs is the status of each block's sequences.
		wantSeqs [][]workflow.Status
		// wantBlocks, wantPost and wantDeferred are the status of each block and of its PostChecks and DeferredChecks.
		wantBlocks, wantPost, wantDeferred []workflow.Status
		// wantCalls are plugin calls for some Args.
		wantCalls map[string]int
		// wantPartial is set if the request left the first block partial: it is written Cancelled before its
		// DeferredChecks run, and after its ContChecks end. Otherwise it is never written Cancelled.
		wantPartial bool
		// wantBlockCont is the status of the first block's ContChecks, if it has them.
		wantBlockCont workflow.Status
		// wantContCancelled is set if the Plan's ContChecks pass in flight was interrupted.
		wantContCancelled bool
		// wantExitDelays is the number of ExitDelays started.
		wantExitDelays int

		wantStatus   workflow.Status
		wantReason   workflow.FailureReason
		wantErr      bool
		wantBatches  []workflow.Status
		wantPlanPost workflow.Status
	}{
		{
			name:   "Success: a request in the last block keeps its later sequences out: block and Plan Cancelled, Always defers only",
			blocks: []liveBlock{{seqs: 3, concurrency: 1}},
			hooks: func(request func(), _ *workflow.Block) map[string]liveHook {
				return map[string]liveHook{"b0s0": func(context.Context, int) *plugins.Error { request(); return nil }}
			},
			wantSeqs:     [][]workflow.Status{{workflow.Completed, workflow.NotStarted, workflow.NotStarted}},
			wantBlocks:   []workflow.Status{workflow.Cancelled},
			wantPost:     []workflow.Status{workflow.NotStarted},
			wantDeferred: []workflow.Status{workflow.Completed},
			wantCalls:    map[string]int{"b0s0": 1, "b0s1": 0, "b0s2": 0, "b0 post": 0, "b0 deferred": 1},
			wantPartial:  true,
			wantStatus:   workflow.Cancelled,
			wantReason:   workflow.FRUnknown,
			wantBatches:  []workflow.Status{workflow.Completed, workflow.NotStarted, workflow.NotStarted},
			wantPlanPost: workflow.NotStarted,
		},
		{
			name:   "Success: a request in a non-final block leaves it partial and the next block untouched",
			blocks: []liveBlock{{seqs: 2, concurrency: 1}, {seqs: 1, concurrency: 1}},
			hooks: func(request func(), _ *workflow.Block) map[string]liveHook {
				return map[string]liveHook{"b0s0": func(context.Context, int) *plugins.Error { request(); return nil }}
			},
			wantSeqs:     [][]workflow.Status{{workflow.Completed, workflow.NotStarted}, {workflow.NotStarted}},
			wantBlocks:   []workflow.Status{workflow.Cancelled, workflow.NotStarted},
			wantPost:     []workflow.Status{workflow.NotStarted, workflow.NotStarted},
			wantDeferred: []workflow.Status{workflow.Completed, workflow.NotStarted},
			wantCalls:    map[string]int{"b0s1": 0, "b1s0": 0, "b1 post": 0, "b1 deferred": 0},
			wantPartial:  true,
			wantStatus:   workflow.Cancelled,
			wantReason:   workflow.FRUnknown,
			wantBatches:  []workflow.Status{workflow.Completed, workflow.NotStarted, workflow.NotStarted},
			wantPlanPost: workflow.NotStarted,
		},
		{
			name:   "Success: a tolerated failure in a partial block keeps it Cancelled",
			blocks: []liveBlock{{seqs: 3, concurrency: 1, tolerated: 1}},
			hooks: func(request func(), _ *workflow.Block) map[string]liveHook {
				return map[string]liveHook{
					"b0s0": failNow,
					"b0s1": func(context.Context, int) *plugins.Error { request(); return nil },
				}
			},
			wantSeqs:     [][]workflow.Status{{workflow.Failed, workflow.Completed, workflow.NotStarted}},
			wantBlocks:   []workflow.Status{workflow.Cancelled},
			wantPost:     []workflow.Status{workflow.NotStarted},
			wantDeferred: []workflow.Status{workflow.Completed},
			wantCalls:    map[string]int{"b0s2": 0},
			wantPartial:  true,
			wantStatus:   workflow.Cancelled,
			wantReason:   workflow.FRUnknown,
			wantBatches:  []workflow.Status{workflow.Completed, workflow.NotStarted, workflow.NotStarted},
			wantPlanPost: workflow.NotStarted,
		},
		{
			name:   "Error: admitted sequences drain with their retries after a request and a failure past tolerance: block and Plan Failed",
			blocks: []liveBlock{{seqs: 3, concurrency: 2}},
			hooks: func(request func(), _ *workflow.Block) map[string]liveHook {
				s1Entered, s0Failing := make(chan struct{}), make(chan struct{})
				return map[string]liveHook{
					"b0s0": func(context.Context, int) *plugins.Error {
						<-s1Entered
						request()
						close(s0Failing)
						return &plugins.Error{Message: "failed", Permanent: true}
					},
					// b0s1 fails once, after the request and the failure, and succeeds on its retry.
					"b0s1": func(ctx context.Context, call int) *plugins.Error {
						if call > 1 {
							return nil
						}
						close(s1Entered)
						<-s0Failing
						return &plugins.Error{Message: "retry me"}
					},
				}
			},
			wantSeqs:     [][]workflow.Status{{workflow.Failed, workflow.Completed, workflow.NotStarted}},
			wantBlocks:   []workflow.Status{workflow.Failed},
			wantPost:     []workflow.Status{workflow.NotStarted},
			wantDeferred: []workflow.Status{workflow.Completed},
			wantCalls:    map[string]int{"b0s1": 2, "b0s2": 0},
			wantStatus:   workflow.Failed,
			wantReason:   workflow.FRBlock,
			wantErr:      true,
			wantBatches:  []workflow.Status{workflow.Completed, workflow.NotStarted, workflow.Completed},
			wantPlanPost: workflow.NotStarted,
		},
		{
			name:   "Success: a non-final block whose sequences all finish within tolerance runs its PostChecks, then the Plan is Cancelled",
			blocks: []liveBlock{{seqs: 2, concurrency: 1, tolerated: 1}, {seqs: 1, concurrency: 1}},
			hooks: func(request func(), _ *workflow.Block) map[string]liveHook {
				return map[string]liveHook{
					"b0s0": failNow,
					"b0s1": func(context.Context, int) *plugins.Error { request(); return nil },
				}
			},
			wantSeqs:       [][]workflow.Status{{workflow.Failed, workflow.Completed}, {workflow.NotStarted}},
			wantBlocks:     []workflow.Status{workflow.Completed, workflow.NotStarted},
			wantPost:       []workflow.Status{workflow.Completed, workflow.NotStarted},
			wantDeferred:   []workflow.Status{workflow.Completed, workflow.NotStarted},
			wantCalls:      map[string]int{"b1s0": 0},
			wantExitDelays: 1,
			wantStatus:     workflow.Cancelled,
			wantReason:     workflow.FRUnknown,
			wantBatches:    []workflow.Status{workflow.Completed, workflow.NotStarted, workflow.NotStarted},
			wantPlanPost:   workflow.NotStarted,
		},
		{
			name:   "Success: a request during the last sequence of the last block: the finished Plan completes normally",
			blocks: []liveBlock{{seqs: 2, concurrency: 1}},
			hooks: func(request func(), _ *workflow.Block) map[string]liveHook {
				return map[string]liveHook{"b0s1": func(context.Context, int) *plugins.Error { request(); return nil }}
			},
			wantSeqs:       [][]workflow.Status{{workflow.Completed, workflow.Completed}},
			wantBlocks:     []workflow.Status{workflow.Completed},
			wantPost:       []workflow.Status{workflow.Completed},
			wantDeferred:   []workflow.Status{workflow.Completed},
			wantExitDelays: 1,
			wantStatus:     workflow.Completed,
			wantReason:     workflow.FRUnknown,
			wantBatches:    []workflow.Status{workflow.Completed, workflow.Completed, workflow.NotStarted},
			wantPlanPost:   workflow.Completed,
		},
		{
			name:   "Error: a partial block whose DeferredChecks fail is Failed, and so is the Plan",
			blocks: []liveBlock{{seqs: 2, concurrency: 1}},
			hooks: func(request func(), _ *workflow.Block) map[string]liveHook {
				return map[string]liveHook{
					"b0s0":        func(context.Context, int) *plugins.Error { request(); return nil },
					"b0 deferred": failNow,
				}
			},
			wantSeqs:     [][]workflow.Status{{workflow.Completed, workflow.NotStarted}},
			wantBlocks:   []workflow.Status{workflow.Failed},
			wantPost:     []workflow.Status{workflow.NotStarted},
			wantDeferred: []workflow.Status{workflow.Failed},
			wantPartial:  true,
			wantStatus:   workflow.Failed,
			wantReason:   workflow.FRBlock,
			wantErr:      true,
			wantBatches:  []workflow.Status{workflow.Completed, workflow.NotStarted, workflow.Completed},
			wantPlanPost: workflow.NotStarted,
		},
		{
			name:      "Success: the Plan's ContChecks pass in flight when a partial block ends the run is interrupted, not failed",
			blocks:    []liveBlock{{seqs: 2, concurrency: 1}},
			contDelay: time.Millisecond,
			hooks: func(request func(), _ *workflow.Block) map[string]liveHook {
				passRunning := make(chan struct{})
				// The first pass runs with the Plan's PreChecks and the second is the loop's first, which waits.
				wait := blockUntilDone(passRunning)
				return map[string]liveHook{
					"plan cont": func(ctx context.Context, call int) *plugins.Error {
						if call == 1 {
							return nil
						}
						return wait(ctx, call)
					},
					"b0s0": func(context.Context, int) *plugins.Error {
						<-passRunning
						request()
						return nil
					},
				}
			},
			wantSeqs:          [][]workflow.Status{{workflow.Completed, workflow.NotStarted}},
			wantBlocks:        []workflow.Status{workflow.Cancelled},
			wantPost:          []workflow.Status{workflow.NotStarted},
			wantDeferred:      []workflow.Status{workflow.Completed},
			wantCalls:         map[string]int{"plan cont": 2},
			wantPartial:       true,
			wantContCancelled: true,
			wantStatus:        workflow.Cancelled,
			wantReason:        workflow.FRUnknown,
			wantBatches:       []workflow.Status{workflow.Completed, workflow.NotStarted, workflow.NotStarted},
			wantPlanPost:      workflow.NotStarted,
		},
		{
			name:   "Success: the block's ContChecks pass in flight when a partial block is decided ends before the block is written Cancelled",
			blocks: []liveBlock{{seqs: 2, concurrency: 1, cont: true}},
			hooks: func(request func(), b *workflow.Block) map[string]liveHook {
				return drainHooks(t, b, request, nil)
			},
			wantSeqs:      [][]workflow.Status{{workflow.Completed, workflow.NotStarted}},
			wantBlocks:    []workflow.Status{workflow.Cancelled},
			wantPost:      []workflow.Status{workflow.NotStarted},
			wantDeferred:  []workflow.Status{workflow.Completed},
			wantCalls:     map[string]int{"b0 cont": 1, "b0s1": 0},
			wantPartial:   true,
			wantBlockCont: workflow.Completed,
			wantStatus:    workflow.Cancelled,
			wantReason:    workflow.FRUnknown,
			wantBatches:   []workflow.Status{workflow.Completed, workflow.NotStarted, workflow.NotStarted},
			wantPlanPost:  workflow.NotStarted,
		},
		{
			name:   "Error: the block's ContChecks fail while a partial block drains: block and Plan Failed",
			blocks: []liveBlock{{seqs: 2, concurrency: 1, cont: true}},
			hooks: func(request func(), b *workflow.Block) map[string]liveHook {
				return drainHooks(t, b, request, &plugins.Error{Message: "failed", Permanent: true})
			},
			wantSeqs:      [][]workflow.Status{{workflow.Completed, workflow.NotStarted}},
			wantBlocks:    []workflow.Status{workflow.Failed},
			wantPost:      []workflow.Status{workflow.NotStarted},
			wantDeferred:  []workflow.Status{workflow.Completed},
			wantCalls:     map[string]int{"b0 cont": 1, "b0s1": 0},
			wantBlockCont: workflow.Failed,
			wantStatus:    workflow.Failed,
			wantReason:    workflow.FRBlock,
			wantErr:       true,
			wantBatches:   []workflow.Status{workflow.Completed, workflow.NotStarted, workflow.Completed},
			wantPlanPost:  workflow.NotStarted,
		},
	}

	for _, test := range tests {
		store := &fakeUpdater{}
		plan := newLivePlan(test.blocks...)
		if test.contDelay != 0 {
			plan.ContChecks.Delay = test.contDelay
		}
		c := NewCancellation()
		plugin := newLivePlugin()
		plugin.hooks = test.hooks(c.Request, plan.Blocks[0])
		timer := newManualTimer()
		s := newLiveStates(t, plugin, store, timer)

		err := runLive(t, s, plan, c)

		if (err != nil) != test.wantErr {
			t.Errorf("TestCancelActiveBlock(%s): got err == %v, want err == %v", test.name, err, test.wantErr)
		}
		if got := plan.State.Get().Status; got != test.wantStatus {
			t.Errorf("TestCancelActiveBlock(%s): got Plan status %v, want %v", test.name, got, test.wantStatus)
		}
		if plan.Reason != test.wantReason {
			t.Errorf("TestCancelActiveBlock(%s): got Plan reason %v, want %v", test.name, plan.Reason, test.wantReason)
		}
		if got := batchStatuses(plan); !slices.Equal(got, test.wantBatches) {
			t.Errorf("TestCancelActiveBlock(%s): got Always/OnSuccess/OnFailure batches %v, want %v", test.name, got, test.wantBatches)
		}
		if got := plan.PostChecks.State.Get().Status; got != test.wantPlanPost {
			t.Errorf("TestCancelActiveBlock(%s): got Plan PostChecks %v, want %v", test.name, got, test.wantPlanPost)
		}
		if got := plan.DeferredChecks.State.Get().Status; got != workflow.Completed {
			t.Errorf("TestCancelActiveBlock(%s): got Plan DeferredChecks %v, want Completed", test.name, got)
		}
		if got := len(timer.created); got != test.wantExitDelays {
			t.Errorf("TestCancelActiveBlock(%s): got %d ExitDelays started, want %d", test.name, got, test.wantExitDelays)
		}
		for arg, want := range test.wantCalls {
			if got := plugin.callCount(arg); got != want {
				t.Errorf("TestCancelActiveBlock(%s): got %d calls of %s, want %d", test.name, got, arg, want)
			}
		}

		for i, b := range plan.Blocks {
			if got := b.State.Get().Status; got != test.wantBlocks[i] {
				t.Errorf("TestCancelActiveBlock(%s): got block %s %v, want %v", test.name, b.Name, got, test.wantBlocks[i])
			}
			switch {
			case test.wantBlocks[i] == workflow.NotStarted:
				if got := b.State.Get(); got != (workflow.State{}) {
					t.Errorf("TestCancelActiveBlock(%s): got unentered block %s state %+v, want no start or end", test.name, b.Name, got)
				}
			case b.State.Get().End.IsZero():
				t.Errorf("TestCancelActiveBlock(%s): block %s has no End", test.name, b.Name)
			}
			if got := b.PostChecks.State.Get().Status; got != test.wantPost[i] {
				t.Errorf("TestCancelActiveBlock(%s): got block %s PostChecks %v, want %v", test.name, b.Name, got, test.wantPost[i])
			}
			if got := b.DeferredChecks.State.Get().Status; got != test.wantDeferred[i] {
				t.Errorf("TestCancelActiveBlock(%s): got block %s DeferredChecks %v, want %v", test.name, b.Name, got, test.wantDeferred[i])
			}
			for j, seq := range b.Sequences {
				want := test.wantSeqs[i][j]
				if got := seq.State.Get().Status; got != want {
					t.Errorf("TestCancelActiveBlock(%s): got sequence %s %v, want %v", test.name, seq.Name, got, want)
				}
				if want != workflow.NotStarted {
					continue
				}
				// A sequence kept out is untouched: it is never written and its action never runs.
				if got := seq.State.Get(); got != (workflow.State{}) {
					t.Errorf("TestCancelActiveBlock(%s): got unstarted sequence %s state %+v, want no start or end", test.name, seq.Name, got)
				}
				if got := plugin.callCount(seq.Name); got != 0 {
					t.Errorf("TestCancelActiveBlock(%s): unstarted sequence %s ran %d times", test.name, seq.Name, got)
				}
			}
		}

		// A partial block is stored Cancelled before its DeferredChecks run, so a restart finishes them rather than
		// resuming its sequences, and after its ContChecks end, so no pass of theirs is stored Running under it.
		b := plan.Blocks[0]
		var first *workflow.Block
		store.lock.Lock()
		for _, sb := range store.blocks {
			if sb.ID == b.ID && sb.State.Get().Status == workflow.Cancelled {
				first = sb
				break
			}
		}
		store.lock.Unlock()
		switch {
		case !test.wantPartial:
			if first != nil {
				t.Errorf("TestCancelActiveBlock(%s): block %s was stored Cancelled, want never", test.name, b.Name)
			}
		case first == nil:
			t.Errorf("TestCancelActiveBlock(%s): block %s was never stored Cancelled", test.name, b.Name)
		case first.DeferredChecks.State.Get().Status != workflow.NotStarted:
			t.Errorf("TestCancelActiveBlock(%s): block %s was first stored Cancelled with DeferredChecks %v, want NotStarted", test.name, b.Name, first.DeferredChecks.State.Get().Status)
		case first.ContChecks != nil && first.ContChecks.State.Get().Status == workflow.Running:
			t.Errorf("TestCancelActiveBlock(%s): block %s was first stored Cancelled with its ContChecks Running", test.name, b.Name)
		}
		if b.ContChecks != nil {
			if got := b.ContChecks.State.Get().Status; got != test.wantBlockCont {
				t.Errorf("TestCancelActiveBlock(%s): got block %s ContChecks %v, want %v", test.name, b.Name, got, test.wantBlockCont)
			}
		}

		if test.wantContCancelled {
			if got := plan.ContChecks.State.Get().Status; got != workflow.Cancelled {
				t.Errorf("TestCancelActiveBlock(%s): got Plan ContChecks %v, want Cancelled", test.name, got)
			}
			if err := interruptedAttempt(store, plan.ContChecks.Actions[0]); err != nil {
				t.Errorf("TestCancelActiveBlock(%s): %v", test.name, err)
			}
		}
	}
}

// TestExecuteSequencesRecoveredRunning shows that a sequence a recovered block had admitted before a restart runs to
// its end, keeping its Start, while a request made after the restart keeps the block's other sequences out, and that it
// does so even when a failure fails the block. Without a request such a failure settles it Failed instead, as before.
func TestExecuteSequencesRecoveredRunning(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// seqs is the recovered status of each sequence of the Running block, which tolerates tolerated failures.
		seqs      []workflow.Status
		tolerated int
		// contFailed queues a failure of the Plan's ContChecks.
		contFailed bool
		// noRequest makes no request.
		noRequest bool

		wantSeqs   []workflow.Status
		wantBlock  workflow.Status
		wantNext   func(s *States) any
		wantCancel bool
		wantErr    bool
	}{
		{
			name:       "Success: the admitted sequence runs and the one not started stays out: the block is partial",
			seqs:       []workflow.Status{workflow.Running, workflow.NotStarted},
			wantSeqs:   []workflow.Status{workflow.Completed, workflow.NotStarted},
			wantBlock:  workflow.Cancelled,
			wantNext:   func(s *States) any { return s.BlockDeferredChecks },
			wantCancel: true,
		},
		{
			name:      "Success: the last sequence was admitted: it runs and the block is full",
			seqs:      []workflow.Status{workflow.Completed, workflow.Running},
			wantSeqs:  []workflow.Status{workflow.Completed, workflow.Completed},
			wantBlock: workflow.Running,
			wantNext:  func(s *States) any { return s.BlockPostChecks },
		},
		{
			name:      "Error: recorded failures exceed what the block tolerates: the admitted sequence still drains, the block fails",
			seqs:      []workflow.Status{workflow.Failed, workflow.Running, workflow.NotStarted},
			wantSeqs:  []workflow.Status{workflow.Failed, workflow.Completed, workflow.NotStarted},
			wantBlock: workflow.Failed,
			wantNext:  func(s *States) any { return s.BlockDeferredChecks },
			wantErr:   true,
		},
		{
			name:       "Error: the Plan's ContChecks failed: the admitted sequence still drains, the block fails",
			seqs:       []workflow.Status{workflow.Running, workflow.NotStarted},
			tolerated:  1,
			contFailed: true,
			wantSeqs:   []workflow.Status{workflow.Completed, workflow.NotStarted},
			wantBlock:  workflow.Failed,
			wantNext:   func(s *States) any { return s.BlockDeferredChecks },
			wantErr:    true,
		},
		{
			name:      "Error: without a request, recorded failures keep the admitted sequence from resuming and settle it Failed",
			seqs:      []workflow.Status{workflow.Failed, workflow.Running},
			noRequest: true,
			wantSeqs:  []workflow.Status{workflow.Failed, workflow.Failed},
			wantBlock: workflow.Failed,
			wantNext:  func(s *States) any { return s.BlockDeferredChecks },
			wantErr:   true,
		},
	}

	for _, test := range tests {
		store := &fakeUpdater{}
		plan := newLivePlan(liveBlock{seqs: len(test.seqs), concurrency: 1, tolerated: test.tolerated})
		plan.State.Set(workflow.State{Status: workflow.Running})
		b := plan.Blocks[0]
		b.State.Set(workflow.State{Status: workflow.Running, Start: recoveredStart})
		for i, seq := range b.Sequences {
			if test.seqs[i] != workflow.NotStarted {
				seq.State.Set(workflow.State{Status: test.seqs[i], Start: recoveredStart})
			}
			switch test.seqs[i] {
			case workflow.Completed:
				seq.Actions[0].State.Set(workflow.State{Status: workflow.Completed})
			case workflow.Failed:
				seq.Actions[0].State.Set(workflow.State{Status: workflow.Failed})
				seq.Actions[0].Attempts.Set([]workflow.Attempt{{Err: &plugins.Error{Message: "failed", Permanent: true}}})
			}
		}
		planCont := make(chan error, 1)
		if test.contFailed {
			planCont <- fmt.Errorf("plan ContChecks failed")
		}

		c := NewCancellation()
		if !test.noRequest {
			c.Request()
		}
		plugin := newLivePlugin()
		s := newLiveStates(t, plugin, store, newManualTimer())

		closed := make(chan error)
		close(closed)
		req := statemachine.Request[Data]{
			Ctx: t.Context(),
			Data: Data{
				Plan:            plan,
				Cancellation:    c,
				recovered:       true,
				blocks:          []block{{block: b, contCheckResult: closed}},
				contCheckResult: planCont,
			},
		}
		req = runWithin(t, func() statemachine.Request[Data] { return s.ExecuteSequences(req) })

		if (req.Data.err != nil) != test.wantErr {
			t.Errorf("TestExecuteSequencesRecoveredRunning(%s): got err == %v, want err != nil == %v", test.name, req.Data.err, test.wantErr)
		}
		if got, want := methodName(req.Next), methodName(test.wantNext(s)); got != want {
			t.Errorf("TestExecuteSequencesRecoveredRunning(%s): got next state %s, want %s", test.name, got, want)
		}
		if req.Data.cancelled != test.wantCancel {
			t.Errorf("TestExecuteSequencesRecoveredRunning(%s): got cancelled == %v, want %v", test.name, req.Data.cancelled, test.wantCancel)
		}
		if got := b.State.Get().Status; got != test.wantBlock {
			t.Errorf("TestExecuteSequencesRecoveredRunning(%s): got block %v, want %v", test.name, got, test.wantBlock)
		}
		for i, seq := range b.Sequences {
			if got := seq.State.Get().Status; got != test.wantSeqs[i] {
				t.Errorf("TestExecuteSequencesRecoveredRunning(%s): got sequence %s %v, want %v", test.name, seq.Name, got, test.wantSeqs[i])
			}
			want := 0
			if test.seqs[i] == workflow.Running && test.wantSeqs[i] == workflow.Completed {
				want = 1
			}
			if got := plugin.callCount(seq.Name); got != want {
				t.Errorf("TestExecuteSequencesRecoveredRunning(%s): got %d calls of sequence %s, want %d", test.name, got, seq.Name, want)
			}
			if test.seqs[i] != workflow.Running {
				continue
			}
			// The sequence was admitted before the restart: neither it nor any write of it takes a new Start.
			if got := seq.State.Get().Start; !got.Equal(recoveredStart) {
				t.Errorf("TestExecuteSequencesRecoveredRunning(%s): got sequence %s Start %v, want its recovered %v", test.name, seq.Name, got, recoveredStart)
			}
			store.lock.Lock()
			for _, stored := range store.seqs {
				if stored.ID == seq.ID && !stored.State.Get().Start.Equal(recoveredStart) {
					t.Errorf("TestExecuteSequencesRecoveredRunning(%s): sequence %s was written with Start %v, want its recovered %v", test.name, seq.Name, stored.State.Get().Start, recoveredStart)
				}
			}
			store.lock.Unlock()
		}
	}
}

// TestDrainContFailure shows that when a failure of the Plan's ContChecks arrives before ExecuteBlock resumes a block
// the recovered Plan had entered, and the restarted run has a cancellation request, the sequence the block admitted
// drains, keeping its Start and guarded by the block's ContChecks, which are stopped before the block is written
// Failed. The failure and the Plan's FRContCheck reason stand, unless the block's ContChecks fail while guarding the
// drain.
func TestDrainContFailure(t *testing.T) {
	t.Parallel()

	planErr := &plugins.Error{Message: "plan ContChecks failed", Permanent: true}
	blockErr := &plugins.Error{Message: "block ContChecks failed", Permanent: true}
	tests := []struct {
		name            string
		completedPrefix bool
		planFails       bool
		blockFailure    *plugins.Error
		wantCause       error
		wantStatus      workflow.Status
		wantReason      workflow.FailureReason
		wantCont        workflow.Status
		wantOnFailure   workflow.Status
	}{
		{
			name:            "Success: when checks pass, the admitted sequence drains and the partial block is cancelled",
			completedPrefix: true,
			wantStatus:      workflow.Cancelled,
			wantCont:        workflow.Completed,
		},
		{
			name:            "Error: after an earlier block completed, the admitted sequence drains and the Plan's ContChecks failure stands",
			completedPrefix: true,
			planFails:       true,
			wantCause:       planErr,
			wantStatus:      workflow.Failed,
			wantReason:      workflow.FRContCheck,
			wantOnFailure:   workflow.Completed,
			wantCont:        workflow.Completed,
		},
		{
			name:          "Error: the block's ContChecks fail while guarding the drain: theirs is the block's error",
			planFails:     true,
			blockFailure:  blockErr,
			wantCause:     blockErr,
			wantStatus:    workflow.Failed,
			wantReason:    workflow.FRContCheck,
			wantOnFailure: workflow.Completed,
			wantCont:      workflow.Failed,
		},
	}

	for _, test := range tests {
		store := &fakeUpdater{}
		plan := newLivePlan(liveBlock{seqs: 2, concurrency: 1, cont: true})
		plan.State.Set(workflow.State{Status: workflow.Running, Start: recoveredStart})

		b := plan.Blocks[0]
		if test.completedPrefix {
			plan.Blocks = append([]*workflow.Block{completedBlock()}, plan.Blocks...)
		}
		b.State.Set(workflow.State{Status: workflow.Running, Start: recoveredStart})
		admitted, kept := b.Sequences[0], b.Sequences[1]
		admitted.State.Set(workflow.State{Status: workflow.Running, Start: recoveredStart})

		plugin := newLivePlugin()
		plugin.hooks = drainHooks(t, b, nil, test.blockFailure)
		// The request is made in this process before the restarted run reaches the block.
		c := NewCancellation()
		c.Request()
		s := newLiveStates(t, plugin, store, newManualTimer())

		err := runWithin(t, func() error {
			req := s.Recovery(statemachine.Request[Data]{
				Ctx:  t.Context(),
				Data: Data{Plan: plan, Cancellation: c},
			})
			if req.Err != nil {
				return req.Err
			}
			// Deliver the restarted Plan check's result after recovery builds the queue but before block dispatch.
			pc := plan.ContChecks
			status := workflow.Completed
			if test.planFails {
				status = workflow.Failed
				pc.Actions[0].Attempts.Set([]workflow.Attempt{{Err: planErr}})
				req.Data.contCheckResult <- planErr
			}
			pc.Actions[0].State.Set(workflow.State{Status: status})
			pc.State.Set(workflow.State{Status: status})
			req.Next = s.ExecuteBlock
			_, err := statemachine.Run("live", req)
			return err
		})

		// DrainContFailure substitutes a joined block-check failure for the plan-check error; End returns that cause.
		var group *sync.Errors
		if errors.As(err, &group) {
			err = group.Joined()
		}
		if !errors.Is(err, test.wantCause) {
			t.Errorf("TestDrainContFailure(%s): got err %v, want %v", test.name, err, test.wantCause)
		}
		if got := plan.State.Get().Status; got != test.wantStatus {
			t.Errorf("TestDrainContFailure(%s): got Plan %v, want %v", test.name, got, test.wantStatus)
		}
		if plan.Reason != test.wantReason {
			t.Errorf("TestDrainContFailure(%s): got Plan reason %v, want %v", test.name, plan.Reason, test.wantReason)
		}
		if got, want := batchStatuses(plan), []workflow.Status{workflow.Completed, workflow.NotStarted, test.wantOnFailure}; !slices.Equal(got, want) {
			t.Errorf("TestDrainContFailure(%s): got Always/OnSuccess/OnFailure batches %v, want %v", test.name, got, want)
		}
		if got := b.State.Get(); got.Status != test.wantStatus || got.End.IsZero() {
			t.Errorf("TestDrainContFailure(%s): got block %v with End %v, want %v with an End", test.name, got.Status, got.End, test.wantStatus)
		}
		if got := b.ContChecks.State.Get().Status; got != test.wantCont {
			t.Errorf("TestDrainContFailure(%s): got block ContChecks %v, want %v", test.name, got, test.wantCont)
		}
		if got := b.DeferredChecks.State.Get().Status; got != workflow.Completed {
			t.Errorf("TestDrainContFailure(%s): got block DeferredChecks %v, want Completed", test.name, got)
		}
		if got := admitted.State.Get(); got.Status != workflow.Completed || !got.Start.Equal(recoveredStart) {
			t.Errorf("TestDrainContFailure(%s): got admitted sequence %v with Start %v, want Completed with its recovered Start", test.name, got.Status, got.Start)
		}
		if got := kept.State.Get(); got != (workflow.State{}) {
			t.Errorf("TestDrainContFailure(%s): got unstarted sequence state %+v, want untouched", test.name, got)
		}
		for arg, want := range map[string]int{"b0s0": 1, "b0s1": 0, "b0 cont": 1, "plan cont": 0} {
			if got := plugin.callCount(arg); got != want {
				t.Errorf("TestDrainContFailure(%s): got %d calls of %s, want %d", test.name, got, arg, want)
			}
		}

		// The block's terminal header is written only once nothing under it is Running.
		store.lock.Lock()
		for _, sb := range store.blocks {
			if sb.ID != b.ID || sb.State.Get().Status != test.wantStatus {
				continue
			}
			if sb.ContChecks.State.Get().Status == workflow.Running {
				t.Errorf("TestDrainContFailure(%s): block was stored %v with its ContChecks Running", test.name, test.wantStatus)
			}
			for _, seq := range sb.Sequences {
				if seq.State.Get().Status == workflow.Running {
					t.Errorf("TestDrainContFailure(%s): block was stored %v with sequence %s Running", test.name, test.wantStatus, seq.Name)
				}
			}
		}
		store.lock.Unlock()
	}
}

// TestExecuteSequencesAdmit shows that a request keeps out every sequence not yet admitted, and does not take back an
// admission already made, even while that sequence's Running transition is still being written.
func TestExecuteSequencesAdmit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// requestRunning, if set, is the sequence whose action makes the request while it runs.
		requestRunning string
		// requestWrite, if set, is the sequence whose Running write makes the request just before it is stored.
		requestWrite string

		wantSeqs      []workflow.Status
		wantBlock     workflow.Status
		wantNext      func(s *States) any
		wantCancelled bool
	}{
		{
			name:           "Success: a request while the first sequence runs keeps the second out: the block is partial",
			requestRunning: "b0s0",
			wantSeqs:       []workflow.Status{workflow.Completed, workflow.NotStarted},
			wantBlock:      workflow.Cancelled,
			wantNext:       func(s *States) any { return s.BlockDeferredChecks },
			wantCancelled:  true,
		},
		{
			name:          "Success: a request after the first sequence is admitted, before its write, keeps it admitted",
			requestWrite:  "b0s0",
			wantSeqs:      []workflow.Status{workflow.Completed, workflow.NotStarted},
			wantBlock:     workflow.Cancelled,
			wantNext:      func(s *States) any { return s.BlockDeferredChecks },
			wantCancelled: true,
		},
		{
			name:         "Success: a request after the last sequence is admitted leaves the block whole",
			requestWrite: "b0s1",
			wantSeqs:     []workflow.Status{workflow.Completed, workflow.Completed},
			wantBlock:    workflow.Running,
			wantNext:     func(s *States) any { return s.BlockPostChecks },
		},
	}

	for _, test := range tests {
		store := newOrderedUpdater()
		plan := newLivePlan(liveBlock{seqs: 2, concurrency: 1})
		plan.State.Set(workflow.State{Status: workflow.Running})
		b := plan.Blocks[0]
		b.State.Set(workflow.State{Status: workflow.Running, Start: recoveredStart})

		c := NewCancellation()
		plugin := newLivePlugin()
		if test.requestRunning != "" {
			plugin.hooks[test.requestRunning] = func(context.Context, int) *plugins.Error {
				c.Request()
				return nil
			}
		}
		if test.requestWrite != "" {
			store.beforeSeq = func(seq *workflow.Sequence) {
				if seq.Name == test.requestWrite && seq.State.Get().Status == workflow.Running {
					c.Request()
				}
			}
		}
		s := newLiveStates(t, plugin, store, newManualTimer())

		closed := make(chan error)
		close(closed)
		req := statemachine.Request[Data]{
			Ctx: t.Context(),
			Data: Data{
				Plan:            plan,
				Cancellation:    c,
				blocks:          []block{{block: b, contCheckResult: closed}},
				contCheckResult: make(chan error, 1),
			},
		}
		req = runWithin(t, func() statemachine.Request[Data] { return s.ExecuteSequences(req) })

		if !c.IsRequested() {
			t.Errorf("TestExecuteSequencesAdmit(%s): the request was never made", test.name)
		}
		if req.Data.err != nil {
			t.Errorf("TestExecuteSequencesAdmit(%s): got err %v, want nil", test.name, req.Data.err)
		}
		if got, want := methodName(req.Next), methodName(test.wantNext(s)); got != want {
			t.Errorf("TestExecuteSequencesAdmit(%s): got next state %s, want %s", test.name, got, want)
		}
		if req.Data.cancelled != test.wantCancelled {
			t.Errorf("TestExecuteSequencesAdmit(%s): got cancelled == %v, want %v", test.name, req.Data.cancelled, test.wantCancelled)
		}
		if got := b.State.Get().Status; got != test.wantBlock {
			t.Errorf("TestExecuteSequencesAdmit(%s): got block %v, want %v", test.name, got, test.wantBlock)
		}
		for i, seq := range b.Sequences {
			want := test.wantSeqs[i]
			if got := seq.State.Get().Status; got != want {
				t.Errorf("TestExecuteSequencesAdmit(%s): got sequence %s %v, want %v", test.name, seq.Name, got, want)
			}
			var stored []workflow.Status
			store.lock.Lock()
			for _, ss := range store.seqs {
				if ss.ID == seq.ID {
					stored = append(stored, ss.State.Get().Status)
				}
			}
			store.lock.Unlock()
			// An admitted sequence is written Running and then with its end; one kept out is never written or run.
			wantStored := []workflow.Status{workflow.Running, want}
			wantCalls := 1
			if want == workflow.NotStarted {
				wantStored, wantCalls = nil, 0
				if got := seq.State.Get(); got != (workflow.State{}) {
					t.Errorf("TestExecuteSequencesAdmit(%s): got sequence %s state %+v, want untouched", test.name, seq.Name, got)
				}
			}
			if !slices.Equal(stored, wantStored) {
				t.Errorf("TestExecuteSequencesAdmit(%s): got sequence %s stored as %v, want %v", test.name, seq.Name, stored, wantStored)
			}
			if got := plugin.callCount(seq.Name); got != wantCalls {
				t.Errorf("TestExecuteSequencesAdmit(%s): got %d calls of sequence %s, want %d", test.name, got, seq.Name, wantCalls)
			}
		}
	}
}

// TestCancelBeforeBlockChecks runs Plans through to their final state with a cancellation request made while the Plan's
// checks that run before its first block are running.
func TestCancelBeforeBlockChecks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// bypass and pre, if set, are the Args of the Plan's BypassChecks and PreChecks actions.
		bypass, pre []string
		// blocking is the Arg whose attempt runs until it is interrupted. The request is made once it runs.
		blocking string
		// failing, if set, is the Arg that fails at once.
		failing string
		// after are the Args of the Plan's PreChecks and ContChecks actions that must end before the request is made.
		after []string

		// wantBypass, wantPre and wantCont are the status of the Plan's BypassChecks, PreChecks and ContChecks.
		wantBypass, wantPre, wantCont workflow.Status
		wantStatus                    workflow.Status
		wantReason                    workflow.FailureReason
		wantErr                       bool
		wantBatches                   []workflow.Status
	}{
		{
			name:        "Success: PreChecks a request interrupts are Cancelled, and so is the Plan",
			pre:         []string{"plan pre"},
			blocking:    "plan pre",
			after:       []string{"plan cont"},
			wantPre:     workflow.Cancelled,
			wantCont:    workflow.Completed,
			wantStatus:  workflow.Cancelled,
			wantReason:  workflow.FRUnknown,
			wantBatches: []workflow.Status{workflow.Completed, workflow.NotStarted, workflow.NotStarted},
		},
		{
			name:        "Error: a genuine PreChecks failure wins over the interrupt of their other action",
			pre:         []string{"plan pre", "plan pre fail"},
			blocking:    "plan pre",
			failing:     "plan pre fail",
			after:       []string{"plan pre fail", "plan cont"},
			wantPre:     workflow.Failed,
			wantCont:    workflow.Completed,
			wantStatus:  workflow.Failed,
			wantReason:  workflow.FRPreCheck,
			wantErr:     true,
			wantBatches: []workflow.Status{workflow.Completed, workflow.NotStarted, workflow.Completed},
		},
		{
			name:        "Success: BypassChecks a request interrupts are Cancelled, not a failed bypass that runs the Plan",
			bypass:      []string{"plan bypass"},
			pre:         []string{"plan pre"},
			blocking:    "plan bypass",
			wantBypass:  workflow.Cancelled,
			wantPre:     workflow.NotStarted,
			wantCont:    workflow.NotStarted,
			wantStatus:  workflow.Cancelled,
			wantReason:  workflow.FRUnknown,
			wantBatches: []workflow.Status{workflow.Completed, workflow.NotStarted, workflow.NotStarted},
		},
		{
			name:        "Success: the ContChecks pass run with the PreChecks is interrupted: Cancelled, not a failure",
			pre:         []string{"plan pre"},
			blocking:    "plan cont",
			after:       []string{"plan pre"},
			wantPre:     workflow.Completed,
			wantCont:    workflow.Cancelled,
			wantStatus:  workflow.Cancelled,
			wantReason:  workflow.FRUnknown,
			wantBatches: []workflow.Status{workflow.Completed, workflow.NotStarted, workflow.NotStarted},
		},
	}

	for _, test := range tests {
		store := &fakeUpdater{}
		plan := newLivePlan(liveBlock{seqs: 1, concurrency: 1})
		if test.bypass != nil {
			plan.BypassChecks = liveChecks(test.bypass...)
		}
		plan.PreChecks = liveChecks(test.pre...)
		var after []*workflow.Action
		for _, a := range slices.Concat(plan.PreChecks.Actions, plan.ContChecks.Actions) {
			if slices.Contains(test.after, a.Name) {
				after = append(after, a)
			}
		}

		c := NewCancellation()
		plugin := newLivePlugin()
		entered := make(chan struct{})
		plugin.hooks[test.blocking] = blockUntilDone(entered)
		if test.failing != "" {
			plugin.hooks[test.failing] = failNow
		}
		s := newLiveStates(t, plugin, store, newManualTimer())

		request := c.Request
		context.Pool(t.Context()).Submit(t.Context(), func() {
			if !waitFor(t, entered, test.blocking) {
				return
			}
			ended := func() bool {
				for _, a := range after {
					if status := a.State.Get().Status; status != workflow.Completed && status != workflow.Failed {
						return false
					}
				}
				return true
			}
			if !waitUntil(t, ended, fmt.Sprint(test.after)) {
				return
			}
			request()
		})
		err := runLive(t, s, plan, c)

		if (err != nil) != test.wantErr {
			t.Errorf("TestCancelBeforeBlockChecks(%s): got err == %v, want err == %v", test.name, err, test.wantErr)
		}
		if got := plan.State.Get().Status; got != test.wantStatus {
			t.Errorf("TestCancelBeforeBlockChecks(%s): got Plan status %v, want %v", test.name, got, test.wantStatus)
		}
		if plan.Reason != test.wantReason {
			t.Errorf("TestCancelBeforeBlockChecks(%s): got Plan reason %v, want %v", test.name, plan.Reason, test.wantReason)
		}
		if test.bypass != nil {
			if got := plan.BypassChecks.State.Get().Status; got != test.wantBypass {
				t.Errorf("TestCancelBeforeBlockChecks(%s): got Plan BypassChecks %v, want %v", test.name, got, test.wantBypass)
			}
		}
		if got := plan.PreChecks.State.Get().Status; got != test.wantPre {
			t.Errorf("TestCancelBeforeBlockChecks(%s): got Plan PreChecks %v, want %v", test.name, got, test.wantPre)
		}
		if got := plan.ContChecks.State.Get().Status; got != test.wantCont {
			t.Errorf("TestCancelBeforeBlockChecks(%s): got Plan ContChecks %v, want %v", test.name, got, test.wantCont)
		}
		if got := plan.PostChecks.State.Get().Status; got != workflow.NotStarted {
			t.Errorf("TestCancelBeforeBlockChecks(%s): got Plan PostChecks %v, want NotStarted", test.name, got)
		}
		if got := plan.DeferredChecks.State.Get().Status; got != workflow.Completed {
			t.Errorf("TestCancelBeforeBlockChecks(%s): got Plan DeferredChecks %v, want Completed", test.name, got)
		}
		if got := batchStatuses(plan); !slices.Equal(got, test.wantBatches) {
			t.Errorf("TestCancelBeforeBlockChecks(%s): got Always/OnSuccess/OnFailure batches %v, want %v", test.name, got, test.wantBatches)
		}
		for _, b := range plan.Blocks {
			if got := b.State.Get(); got != (workflow.State{}) {
				t.Errorf("TestCancelBeforeBlockChecks(%s): got block %s state %+v, want NotStarted with no start or end", test.name, b.Name, got)
			}
			for _, seq := range b.Sequences {
				if got := plugin.callCount(seq.Name); got != 0 {
					t.Errorf("TestCancelBeforeBlockChecks(%s): sequence %s ran %d times", test.name, seq.Name, got)
				}
			}
		}

		// The attempt the request cut short is stored with the action's Cancelled state.
		var blocking *workflow.Action
		for _, checks := range []*workflow.Checks{plan.BypassChecks, plan.PreChecks, plan.ContChecks} {
			if checks == nil {
				continue
			}
			for _, a := range checks.Actions {
				if a.Name == test.blocking {
					blocking = a
				}
			}
		}
		if err := interruptedAttempt(store, blocking); err != nil {
			t.Errorf("TestCancelBeforeBlockChecks(%s): %v", test.name, err)
		}
		if got := plugin.callCount(test.blocking); got != 1 {
			t.Errorf("TestCancelBeforeBlockChecks(%s): got %d calls of %s, want 1, as an interrupted action is not retried", test.name, got, test.blocking)
		}
	}
}

// TestPlanPreChecksActiveBlock shows that a cancellation request does not interrupt or skip the Plan's PreChecks of a
// recovered Plan whose block is active: that block's admitted work still runs under them.
func TestPlanPreChecksActiveBlock(t *testing.T) {
	t.Parallel()

	store := &fakeUpdater{}
	plan := newLivePlan(liveBlock{seqs: 1, concurrency: 1})
	plan.ContChecks = nil
	plan.PreChecks = liveChecks("plan pre")
	plan.State.Set(workflow.State{Status: workflow.Running})
	plan.Blocks[0].State.Set(workflow.State{Status: workflow.Running, Start: recoveredStart})

	c := NewCancellation()
	c.Request()
	plugin := newLivePlugin()
	s := newLiveStates(t, plugin, store, newManualTimer())

	req := statemachine.Request[Data]{Ctx: t.Context(), Data: Data{Plan: plan, Cancellation: c, recovered: true}}
	req = runWithin(t, func() statemachine.Request[Data] { return s.PlanPreChecks(req) })

	if got, want := methodName(req.Next), methodName(s.PlanStartContChecks); got != want {
		t.Errorf("TestPlanPreChecksActiveBlock: got next state %s, want %s", got, want)
	}
	if req.Data.cancelled || req.Data.err != nil {
		t.Errorf("TestPlanPreChecksActiveBlock: got cancelled == %v, err == %v, want neither", req.Data.cancelled, req.Data.err)
	}
	if got := plan.PreChecks.State.Get().Status; got != workflow.Completed {
		t.Errorf("TestPlanPreChecksActiveBlock: got PreChecks %v, want Completed", got)
	}
	if got := plugin.callCount("plan pre"); got != 1 {
		t.Errorf("TestPlanPreChecksActiveBlock: got %d PreChecks calls, want 1", got)
	}
}
