package sm

import (
	"testing"
	"time"

	"github.com/kylelemons/godebug/pretty"

	"github.com/element-of-surprise/coercion/plugins"
	"github.com/element-of-surprise/coercion/workflow"
	"github.com/element-of-surprise/coercion/workflow/utils/walk"
)

// cancelSeq returns a sequence named name with the given status and actions, started at start if it has started.
func cancelSeq(name string, status workflow.Status, start time.Time, actions ...*workflow.Action) *workflow.Sequence {
	seq := &workflow.Sequence{ID: workflow.NewV7(), Name: name, Actions: actions}
	state := workflow.State{Status: status}
	if status != workflow.NotStarted {
		state.Start = start
	}
	if status == workflow.Completed || status == workflow.Failed {
		state.End = start
	}
	seq.State.Set(state)
	return seq
}

// cancelBlock returns a block with the given status and sequences, entered at start if it has started.
func cancelBlock(status workflow.Status, start time.Time, seqs ...*workflow.Sequence) *workflow.Block {
	b := &workflow.Block{ID: workflow.NewV7(), Sequences: seqs, Concurrency: 1}
	state := workflow.State{Status: status}
	if status != workflow.NotStarted {
		state.Start = start
	}
	if status == workflow.Completed || status == workflow.Failed || status == workflow.Cancelled {
		state.End = start
	}
	b.State.Set(state)
	return b
}

// cancelPlan returns a Running Plan with blocks, and deferred batches "success" (OnSuccess), "failure" (OnFailure) and
// "always" (Always).
func cancelPlan(start time.Time, blocks ...*workflow.Block) *workflow.Plan {
	p := runningPlan(blocks...)
	p.DeferredActions = recoveryDA(
		workflow.NotStarted,
		recoveryBatch(workflow.OnSuccess, false, workflow.NotStarted, settlementAction("success", workflow.NotStarted, start)),
		recoveryBatch(workflow.OnFailure, false, workflow.NotStarted, settlementAction("failure", workflow.NotStarted, start)),
		recoveryBatch(workflow.Always, false, workflow.NotStarted, settlementAction("always", workflow.NotStarted, start)),
	)
	return p
}

// withAttempts sets attempts on a and returns it.
func withAttempts(a *workflow.Action, attempts ...workflow.Attempt) *workflow.Action {
	a.Attempts.Set(attempts)
	return a
}

// TestRecoveryCancel tests the recovery of a Running Plan that a cancellation request left partial before a restart.
// The request itself is lost with the restart and is not rebuilt: a block it left Cancelled keeps that outcome and has
// its cleanup finished, the blocks after it run, and the Plan ends Cancelled, with only its Always batches, unless
// something failed. Deferred work a request started while blocks were left is finished without entering them.
func TestRecoveryCancel(t *testing.T) {
	t.Parallel()

	start := time.Now().Add(-time.Minute)
	cut := workflow.Attempt{Start: start}
	passed := workflow.Attempt{Start: start, End: start}
	permanent := workflow.Attempt{Start: start, End: start, Err: &plugins.Error{Message: "permanent", Permanent: true}}
	// interrupted is the attempt the action runner stores, with the action Cancelled, for one an interrupt cut short.
	interrupted := workflow.Attempt{Start: start, End: start, Err: &plugins.Error{Message: "plugin execution interrupted by a cancellation request"}}
	// cancelledAction returns an action an interrupt stopped, stored as the action runner stores it.
	cancelledAction := func(name string, attempts ...workflow.Attempt) *workflow.Action {
		a := withAttempts(settlementAction(name, workflow.Cancelled, start), attempts...)
		a.State.Set(workflow.State{Status: workflow.Cancelled, Start: start, End: start})
		return a
	}
	unentered := func(name string) *workflow.Block {
		return cancelBlock(workflow.NotStarted, start, cancelSeq(name, workflow.NotStarted, start, settlementAction(name, workflow.NotStarted, start)))
	}
	// cancelled is a block a request left partial and ExecuteSequences wrote Cancelled, with "s1" done and "s2" kept
	// out. deferred are its DeferredChecks. With ended unset the crash came before BlockEnd wrote its End.
	cancelled := func(status workflow.Status, ended bool, deferred *workflow.Checks) *workflow.Block {
		b := cancelBlock(status, start,
			cancelSeq("s1", workflow.Completed, start, withAttempts(settlementAction("a", workflow.Completed, start), passed)),
			cancelSeq("s2", workflow.NotStarted, start, settlementAction("other", workflow.NotStarted, start)),
		)
		state := workflow.State{Status: status, Start: start}
		if ended {
			state.End = start
		}
		b.State.Set(state)
		b.DeferredChecks = deferred
		return b
	}
	deferredLeft := func() *workflow.Checks {
		return recoveryChecks(workflow.NotStarted, settlementAction("block deferred", workflow.NotStarted, start))
	}
	deferredFailed := func() *workflow.Checks {
		return recoveryChecks(workflow.Failed, withAttempts(settlementAction("block deferred", workflow.Failed, start), permanent))
	}
	deferredDone := func() *workflow.Checks {
		return recoveryChecks(workflow.Completed, withAttempts(settlementAction("block deferred", workflow.Completed, start), passed))
	}
	// withPost adds Plan PostChecks with the action "post" to p.
	withPost := func(p *workflow.Plan) *workflow.Plan {
		p.PostChecks = recoveryChecks(workflow.NotStarted, settlementAction("post", workflow.NotStarted, start))
		return p
	}

	tests := []struct {
		name string
		plan func() *workflow.Plan
		// fail names the actions that fail when they run.
		fail []string
		// failType fails the first write of an object of this type, so the first Recovery ends on it and a second
		// runs on what it stored, as a restart does.
		failType workflow.ObjectType
		wantRan  map[string]int
		// wantActions are the statuses of actions by name.
		wantActions map[string]workflow.Status
		// wantSeqs are the statuses of sequences by name.
		wantSeqs    map[string]workflow.Status
		wantBlocks  []workflow.Status
		wantBatches []workflow.Status
		wantStatus  workflow.Status
		wantReason  workflow.FailureReason
		wantErr     bool
	}{
		{
			name: "Success: a Cancelled block finishes its DeferredChecks and keeps its outcome, and the blocks after it run",
			plan: func() *workflow.Plan {
				return withPost(cancelPlan(start, cancelled(workflow.Cancelled, true, deferredLeft()), unentered("b2")))
			},
			wantRan:     map[string]int{"block deferred": 1, "b2": 1, "always": 1},
			wantActions: map[string]workflow.Status{"block deferred": workflow.Completed, "other": workflow.NotStarted, "b2": workflow.Completed, "post": workflow.NotStarted},
			wantSeqs:    map[string]workflow.Status{"s1": workflow.Completed, "s2": workflow.NotStarted},
			wantBlocks:  []workflow.Status{workflow.Cancelled, workflow.Completed},
			wantBatches: []workflow.Status{workflow.NotStarted, workflow.NotStarted, workflow.Completed},
			wantStatus:  workflow.Cancelled,
		},
		{
			name: "Success: a Cancelled block that finished is not finished again, and the blocks after it run",
			plan: func() *workflow.Plan {
				return cancelPlan(start, cancelled(workflow.Cancelled, true, deferredDone()), unentered("b2"))
			},
			wantRan:     map[string]int{"b2": 1, "always": 1},
			wantActions: map[string]workflow.Status{"block deferred": workflow.Completed, "b2": workflow.Completed},
			wantBlocks:  []workflow.Status{workflow.Cancelled, workflow.Completed},
			wantBatches: []workflow.Status{workflow.NotStarted, workflow.NotStarted, workflow.Completed},
			wantStatus:  workflow.Cancelled,
		},
		{
			name: "Success: a Cancelled last block finishes its DeferredChecks, the Plan PostChecks are skipped and the Plan is Cancelled",
			plan: func() *workflow.Plan {
				return withPost(cancelPlan(start, completedBlock(), cancelled(workflow.Cancelled, false, deferredLeft())))
			},
			wantRan:     map[string]int{"block deferred": 1, "always": 1},
			wantActions: map[string]workflow.Status{"block deferred": workflow.Completed, "post": workflow.NotStarted},
			wantBlocks:  []workflow.Status{workflow.Completed, workflow.Cancelled},
			wantBatches: []workflow.Status{workflow.NotStarted, workflow.NotStarted, workflow.Completed},
			wantStatus:  workflow.Cancelled,
		},
		{
			name: "Success: a Cancelled block whose DeferredChecks completed before the crash cut its ending short gets its End",
			plan: func() *workflow.Plan {
				return cancelPlan(start, cancelled(workflow.Cancelled, false, deferredDone()), unentered("b2"))
			},
			wantRan:     map[string]int{"b2": 1, "always": 1},
			wantActions: map[string]workflow.Status{"block deferred": workflow.Completed, "b2": workflow.Completed},
			wantBlocks:  []workflow.Status{workflow.Cancelled, workflow.Completed},
			wantBatches: []workflow.Status{workflow.NotStarted, workflow.NotStarted, workflow.Completed},
			wantStatus:  workflow.Cancelled,
		},
		{
			name: "Success: a Cancelled block with no DeferredChecks whose ending the crash cut short gets its End",
			plan: func() *workflow.Plan {
				return cancelPlan(start, cancelled(workflow.Cancelled, false, nil), unentered("b2"))
			},
			wantRan:     map[string]int{"b2": 1, "always": 1},
			wantBlocks:  []workflow.Status{workflow.Cancelled, workflow.Completed},
			wantBatches: []workflow.Status{workflow.NotStarted, workflow.NotStarted, workflow.Completed},
			wantStatus:  workflow.Cancelled,
		},
		{
			name: "Success: a Cancelled block's ContChecks pass the crash cut is not taken for a failure",
			plan: func() *workflow.Plan {
				b := cancelled(workflow.Cancelled, false, deferredLeft())
				b.ContChecks = recoveryChecks(workflow.Running, withAttempts(settlementAction("block cont", workflow.Running, start), cut))
				return cancelPlan(start, b, unentered("b2"))
			},
			wantRan:     map[string]int{"block deferred": 1, "b2": 1, "always": 1},
			wantActions: map[string]workflow.Status{"block cont": workflow.NotStarted, "block deferred": workflow.Completed, "b2": workflow.Completed},
			wantBlocks:  []workflow.Status{workflow.Cancelled, workflow.Completed},
			wantBatches: []workflow.Status{workflow.NotStarted, workflow.NotStarted, workflow.Completed},
			wantStatus:  workflow.Cancelled,
		},
		{
			name: "Success: a Cancelled block is finished when the first Recovery fails on its Plan write",
			plan: func() *workflow.Plan {
				return cancelPlan(start, cancelled(workflow.Cancelled, false, deferredLeft()), unentered("b2"))
			},
			failType:    workflow.OTPlan,
			wantRan:     map[string]int{"block deferred": 1, "b2": 1, "always": 1},
			wantActions: map[string]workflow.Status{"block deferred": workflow.Completed, "b2": workflow.Completed},
			wantBlocks:  []workflow.Status{workflow.Cancelled, workflow.Completed},
			wantBatches: []workflow.Status{workflow.NotStarted, workflow.NotStarted, workflow.Completed},
			wantStatus:  workflow.Cancelled,
		},
		{
			name: "Error: a block after a Cancelled one that fails fails the Plan, which runs its OnFailure and Always batches",
			plan: func() *workflow.Plan {
				return cancelPlan(start, cancelled(workflow.Cancelled, true, deferredDone()), unentered("b2"), unentered("b3"))
			},
			fail:        []string{"b2"},
			wantRan:     map[string]int{"b2": 1, "failure": 1, "always": 1},
			wantActions: map[string]workflow.Status{"b2": workflow.Failed, "b3": workflow.NotStarted},
			wantBlocks:  []workflow.Status{workflow.Cancelled, workflow.Failed, workflow.NotStarted},
			wantBatches: []workflow.Status{workflow.NotStarted, workflow.Completed, workflow.Completed},
			wantStatus:  workflow.Failed,
			wantReason:  workflow.FRBlock,
			wantErr:     true,
		},
		{
			name: "Error: a failure of a Cancelled block's DeferredChecks fails the block and no block after it runs",
			plan: func() *workflow.Plan {
				return cancelPlan(start, cancelled(workflow.Cancelled, true, deferredLeft()), unentered("b2"))
			},
			fail:        []string{"block deferred"},
			wantRan:     map[string]int{"block deferred": 1, "failure": 1, "always": 1},
			wantActions: map[string]workflow.Status{"block deferred": workflow.Failed, "other": workflow.NotStarted, "b2": workflow.NotStarted},
			wantSeqs:    map[string]workflow.Status{"s1": workflow.Completed, "s2": workflow.NotStarted},
			wantBlocks:  []workflow.Status{workflow.Failed, workflow.NotStarted},
			wantBatches: []workflow.Status{workflow.NotStarted, workflow.Completed, workflow.Completed},
			wantStatus:  workflow.Failed,
			wantReason:  workflow.FRBlock,
			wantErr:     true,
		},
		{
			// The run wrote the partial block Cancelled, then its DeferredChecks Failed, and crashed before it wrote the
			// block Failed and its End. The stored failure fails the block and the checks are not run again.
			name: "Error: a stored DeferredChecks failure of a Cancelled block the crash cut short fails it",
			plan: func() *workflow.Plan {
				return cancelPlan(start, cancelled(workflow.Cancelled, false, deferredFailed()), unentered("b2"))
			},
			wantRan:     map[string]int{"failure": 1, "always": 1},
			wantActions: map[string]workflow.Status{"block deferred": workflow.Failed, "b2": workflow.NotStarted},
			wantBlocks:  []workflow.Status{workflow.Failed, workflow.NotStarted},
			wantBatches: []workflow.Status{workflow.NotStarted, workflow.Completed, workflow.Completed},
			wantStatus:  workflow.Failed,
			wantReason:  workflow.FRBlock,
			wantErr:     true,
		},
		{
			name: "Error: a stored DeferredChecks failure of a Cancelled block is kept when the first Recovery fails on its Plan write",
			plan: func() *workflow.Plan {
				return cancelPlan(start, cancelled(workflow.Cancelled, false, deferredFailed()), unentered("b2"))
			},
			failType:    workflow.OTPlan,
			wantRan:     map[string]int{"failure": 1, "always": 1},
			wantActions: map[string]workflow.Status{"block deferred": workflow.Failed, "b2": workflow.NotStarted},
			wantBlocks:  []workflow.Status{workflow.Failed, workflow.NotStarted},
			wantBatches: []workflow.Status{workflow.NotStarted, workflow.Completed, workflow.Completed},
			wantStatus:  workflow.Failed,
			wantReason:  workflow.FRBlock,
			wantErr:     true,
		},
		{
			name: "Error: a Cancelled block's DeferredChecks the crash cut after an action failed fail it and are not run again",
			plan: func() *workflow.Plan {
				deferred := recoveryChecks(
					workflow.Running,
					withAttempts(settlementAction("block deferred", workflow.Failed, start), permanent),
					withAttempts(settlementAction("block deferred cut", workflow.Running, start), cut),
				)
				return cancelPlan(start, cancelled(workflow.Cancelled, false, deferred), unentered("b2"))
			},
			wantRan:     map[string]int{"failure": 1, "always": 1},
			wantActions: map[string]workflow.Status{"block deferred": workflow.Failed, "b2": workflow.NotStarted},
			wantBlocks:  []workflow.Status{workflow.Failed, workflow.NotStarted},
			wantBatches: []workflow.Status{workflow.NotStarted, workflow.Completed, workflow.Completed},
			wantStatus:  workflow.Failed,
			wantReason:  workflow.FRBlock,
			wantErr:     true,
		},
		{
			// BlockEnd takes the block's ContChecks' last result after its DeferredChecks: a failure they stored fails it.
			name: "Error: a ContChecks failure a Cancelled block stored before the crash cut its ending short fails it",
			plan: func() *workflow.Plan {
				b := cancelled(workflow.Cancelled, false, deferredDone())
				b.ContChecks = recoveryChecks(workflow.Failed, withAttempts(settlementAction("block cont", workflow.Failed, start), permanent))
				return cancelPlan(start, b, unentered("b2"))
			},
			wantRan:     map[string]int{"failure": 1, "always": 1},
			wantActions: map[string]workflow.Status{"block cont": workflow.Failed, "block deferred": workflow.Completed, "b2": workflow.NotStarted},
			wantBlocks:  []workflow.Status{workflow.Failed, workflow.NotStarted},
			wantBatches: []workflow.Status{workflow.NotStarted, workflow.Completed, workflow.Completed},
			wantStatus:  workflow.Failed,
			wantReason:  workflow.FRBlock,
			wantErr:     true,
		},
		{
			// The Plan's ContChecks failed while cancelRun joined them: the Cancelled block is still finished from what
			// is stored, and its cut ContChecks pass is not settled as a failure.
			name: "Error: after the Plan ContChecks failed, a Cancelled block the crash cut short gets its End and stays Cancelled",
			plan: func() *workflow.Plan {
				b := cancelled(workflow.Cancelled, false, deferredDone())
				b.ContChecks = recoveryChecks(workflow.Running, withAttempts(settlementAction("block cont", workflow.Running, start), cut))
				p := cancelPlan(start, b, unentered("b2"))
				p.ContChecks = recoveryChecks(workflow.Failed, withAttempts(settlementAction("plan cont", workflow.Failed, start), permanent))
				return p
			},
			wantRan:     map[string]int{"failure": 1, "always": 1},
			wantActions: map[string]workflow.Status{"plan cont": workflow.Failed, "block cont": workflow.NotStarted, "block deferred": workflow.Completed, "b2": workflow.NotStarted},
			wantBlocks:  []workflow.Status{workflow.Cancelled, workflow.NotStarted},
			wantBatches: []workflow.Status{workflow.NotStarted, workflow.Completed, workflow.Completed},
			wantStatus:  workflow.Failed,
			wantReason:  workflow.FRContCheck,
			wantErr:     true,
		},
		{
			name: "Error: a block failed by its DeferredChecks whose End the crash kept from being written gets one",
			plan: func() *workflow.Plan {
				return cancelPlan(start, cancelled(workflow.Failed, false, deferredFailed()), unentered("b2"))
			},
			wantRan:     map[string]int{"failure": 1, "always": 1},
			wantActions: map[string]workflow.Status{"block deferred": workflow.Failed, "b2": workflow.NotStarted},
			wantBlocks:  []workflow.Status{workflow.Failed, workflow.NotStarted},
			wantBatches: []workflow.Status{workflow.NotStarted, workflow.Completed, workflow.Completed},
			wantStatus:  workflow.Failed,
			wantReason:  workflow.FRBlock,
			wantErr:     true,
		},
		{
			// Deferred work starts while blocks are left only after a request: it is finished, and no block is entered.
			name: "Success: a crash in the Always batch a request started runs that batch again, selects no other and enters no block",
			plan: func() *workflow.Plan {
				p := withPost(cancelPlan(start, completedBlock(), unentered("b2")))
				p.DeferredActions = recoveryDA(
					workflow.Running,
					recoveryBatch(workflow.OnSuccess, false, workflow.NotStarted, settlementAction("success", workflow.NotStarted, start)),
					recoveryBatch(workflow.OnFailure, false, workflow.NotStarted, settlementAction("failure", workflow.NotStarted, start)),
					recoveryBatch(workflow.Always, false, workflow.Running, withAttempts(settlementAction("always", workflow.Running, start), cut)),
				)
				return p
			},
			wantRan:     map[string]int{"always": 1},
			wantActions: map[string]workflow.Status{"b2": workflow.NotStarted, "post": workflow.NotStarted},
			wantBlocks:  []workflow.Status{workflow.Completed, workflow.NotStarted},
			wantBatches: []workflow.Status{workflow.NotStarted, workflow.NotStarted, workflow.Completed},
			wantStatus:  workflow.Cancelled,
		},
		{
			name: "Error: the failure of a started Always batch is not taken for a failure that selects the OnFailure batch",
			plan: func() *workflow.Plan {
				p := cancelPlan(start, completedBlock(), unentered("b2"))
				p.DeferredActions = recoveryDA(
					workflow.Running,
					recoveryBatch(workflow.OnSuccess, false, workflow.NotStarted, settlementAction("success", workflow.NotStarted, start)),
					recoveryBatch(workflow.OnFailure, false, workflow.NotStarted, settlementAction("failure", workflow.NotStarted, start)),
					recoveryBatch(workflow.Always, true, workflow.Failed, withAttempts(settlementAction("always", workflow.Failed, start), permanent)),
				)
				return p
			},
			wantRan:     map[string]int{},
			wantBlocks:  []workflow.Status{workflow.Completed, workflow.NotStarted},
			wantBatches: []workflow.Status{workflow.NotStarted, workflow.NotStarted, workflow.Failed},
			wantStatus:  workflow.Failed,
			wantReason:  workflow.FRDeferredAction,
			wantErr:     true,
		},
		{
			name: "Success: Plan PreChecks a request cut short are run again, and the blocks run",
			plan: func() *workflow.Plan {
				p := withPost(cancelPlan(start, unentered("b1")))
				p.PreChecks = recoveryChecks(workflow.Cancelled, cancelledAction("pre", interrupted))
				return p
			},
			wantRan:     map[string]int{"pre": 1, "b1": 1, "post": 1, "success": 1, "always": 1},
			wantActions: map[string]workflow.Status{"pre": workflow.Completed, "b1": workflow.Completed, "post": workflow.Completed},
			wantBlocks:  []workflow.Status{workflow.Completed},
			wantBatches: []workflow.Status{workflow.Completed, workflow.NotStarted, workflow.Completed},
			wantStatus:  workflow.Completed,
		},
		{
			name: "Success: Plan PreChecks an interrupt stopped before the crash wrote them are run again, and the blocks run",
			plan: func() *workflow.Plan {
				p := cancelPlan(start, unentered("b1"))
				p.PreChecks = recoveryChecks(workflow.Running, cancelledAction("pre", interrupted))
				return p
			},
			wantRan:     map[string]int{"pre": 1, "b1": 1, "success": 1, "always": 1},
			wantActions: map[string]workflow.Status{"pre": workflow.Completed, "b1": workflow.Completed},
			wantBlocks:  []workflow.Status{workflow.Completed},
			wantBatches: []workflow.Status{workflow.Completed, workflow.NotStarted, workflow.Completed},
			wantStatus:  workflow.Completed,
		},
	}

	for _, test := range tests {
		got := runRecoveredRetried(t, test.plan(), test.failType, test.fail...)
		switch {
		case got.err == nil && test.wantErr:
			t.Errorf("TestRecoveryCancel(%s): got err == nil, want err != nil", test.name)
		case got.err != nil && !test.wantErr:
			t.Errorf("TestRecoveryCancel(%s): got err == %s, want err == nil", test.name, got.err)
		}
		// The request was lost with the restart: recovery must not take what it left stored for a new one.
		if got.cancellation.IsRequested() {
			t.Errorf("TestRecoveryCancel(%s): got the recovered run's Cancellation requested, want it not", test.name)
		}

		if diff := pretty.Compare(test.wantRan, got.ran); diff != "" {
			t.Errorf("TestRecoveryCancel(%s): action runs -want +got:\n%s", test.name, diff)
		}
		gotActions := map[string]workflow.Status{}
		gotSeqs := map[string]workflow.Status{}
		for item := range walk.Plan(got.stored) {
			switch v := item.Value.(type) {
			case *workflow.Action:
				if _, ok := test.wantActions[v.Name]; ok {
					gotActions[v.Name] = v.State.Get().Status
				}
			case *workflow.Sequence:
				if _, ok := test.wantSeqs[v.Name]; ok {
					gotSeqs[v.Name] = v.State.Get().Status
				}
			}
		}
		if test.wantActions == nil {
			test.wantActions = map[string]workflow.Status{}
		}
		if diff := pretty.Compare(test.wantActions, gotActions); diff != "" {
			t.Errorf("TestRecoveryCancel(%s): action statuses -want +got:\n%s", test.name, diff)
		}
		if test.wantSeqs == nil {
			test.wantSeqs = map[string]workflow.Status{}
		}
		if diff := pretty.Compare(test.wantSeqs, gotSeqs); diff != "" {
			t.Errorf("TestRecoveryCancel(%s): sequence statuses -want +got:\n%s", test.name, diff)
		}
		var blocks []workflow.Status
		for i, b := range got.stored.Blocks {
			state := b.State.Get()
			blocks = append(blocks, state.Status)
			switch state.Status {
			case workflow.Completed, workflow.Failed, workflow.Cancelled:
				if state.End.IsZero() {
					t.Errorf("TestRecoveryCancel(%s): block %d is %v with no End", test.name, i, state.Status)
				}
			}
		}
		if diff := pretty.Compare(test.wantBlocks, blocks); diff != "" {
			t.Errorf("TestRecoveryCancel(%s): block statuses -want +got:\n%s", test.name, diff)
		}
		var batches []workflow.Status
		for _, b := range got.stored.DeferredActions.DeferredBatches {
			batches = append(batches, b.State.Get().Status)
		}
		if diff := pretty.Compare(test.wantBatches, batches); diff != "" {
			t.Errorf("TestRecoveryCancel(%s): deferred batch statuses -want +got:\n%s", test.name, diff)
		}
		if got := got.stored.State.Get().Status; got != test.wantStatus {
			t.Errorf("TestRecoveryCancel(%s): got Plan status %v, want %v", test.name, got, test.wantStatus)
		}
		if got.stored.Reason != test.wantReason {
			t.Errorf("TestRecoveryCancel(%s): got Plan reason %v, want %v", test.name, got.stored.Reason, test.wantReason)
		}
	}
}
