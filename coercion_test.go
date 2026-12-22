package coercion

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gostdlib/base/context"

	"github.com/element-of-surprise/coercion/internal/execute/sm/actions"
	testplugin "github.com/element-of-surprise/coercion/internal/execute/sm/testing/plugins"
	"github.com/element-of-surprise/coercion/plugins/registry"
	"github.com/element-of-surprise/coercion/workflow"
	"github.com/element-of-surprise/coercion/workflow/builder"
	"github.com/element-of-surprise/coercion/workflow/errors"
	"github.com/element-of-surprise/coercion/workflow/storage"
	"github.com/element-of-surprise/coercion/workflow/storage/sqlite"
)

// fakeStatusStore returns the Plan with the next status in statuses on each Read, and the last one once they run out.
// If err is set, every Read returns it instead.
type fakeStatusStore struct {
	storage.Vault

	statuses []workflow.Status
	err      error
	reads    atomic.Int32
}

func (f *fakeStatusStore) Read(ctx context.Context, id uuid.UUID) (*workflow.Plan, error) {
	n := int(f.reads.Add(1)) - 1
	if f.err != nil {
		return nil, f.err
	}
	p := &workflow.Plan{ID: id}
	p.State.Set(workflow.State{Status: f.statuses[min(n, len(f.statuses)-1)]})
	return p, nil
}

// TestStatus is also a regression test: Status chose at random between a done Context and a due tick, so once the
// Context was cancelled it could still read the Plan and yield a result. No read may start once the Context is done.
func TestStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		statuses []workflow.Status
		readErr  error
		interval time.Duration
		// cancelled runs Status with a Context that is already done. The run is repeated, since the bug picked the
		// due tick only some of the time.
		cancelled   bool
		wantResults int
		wantReads   int32
		wantErr     bool
	}{
		{
			name:        "Success: results are yielded until the Plan is no longer Running",
			statuses:    []workflow.Status{workflow.Running, workflow.Completed},
			interval:    time.Nanosecond,
			wantResults: 2,
			wantReads:   2,
		},
		{
			name:        "Success: a cancelled Context stops iteration before any read",
			statuses:    []workflow.Status{workflow.Running},
			interval:    time.Nanosecond,
			cancelled:   true,
			wantResults: 0,
			wantReads:   0,
		},
		{
			// Regression: time.NewTicker panicked on an interval that was not positive.
			name:        "Success: an interval that is not positive uses the default instead of panicking",
			statuses:    []workflow.Status{workflow.Running},
			interval:    0,
			cancelled:   true,
			wantResults: 0,
			wantReads:   0,
		},
		{
			name:        "Error: a failed read is yielded and ends iteration",
			statuses:    []workflow.Status{workflow.Running},
			readErr:     fmt.Errorf("read failed"),
			interval:    time.Nanosecond,
			wantResults: 1,
			wantReads:   1,
			wantErr:     true,
		},
	}

	for _, test := range tests {
		runs := 1
		if test.cancelled {
			runs = 200
		}
		for i := 0; i < runs; i++ {
			store := &fakeStatusStore{statuses: test.statuses, err: test.readErr}
			w := &Workstream{store: store}

			ctx, cancel := context.WithCancel(t.Context())
			if test.cancelled {
				cancel()
			}
			results := 0
			var lastErr error
			for r := range w.Status(ctx, uuid.New(), test.interval) {
				results++
				lastErr = r.Err
			}
			cancel()

			switch {
			case lastErr == nil && test.wantErr:
				t.Errorf("TestStatus(%s): got err == nil, want err != nil", test.name)
			case lastErr != nil && !test.wantErr:
				t.Errorf("TestStatus(%s): got err == %s, want err == nil", test.name, lastErr)
			}
			if results != test.wantResults {
				t.Errorf("TestStatus(%s): run %d: got %d results, want %d", test.name, i, results, test.wantResults)
			}
			if got := store.reads.Load(); got != test.wantReads {
				t.Errorf("TestStatus(%s): run %d: got %d reads, want %d", test.name, i, got, test.wantReads)
			}
			if t.Failed() {
				break
			}
		}
	}
}

func submitTestPlan(t *testing.T) (*Workstream, uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	reg := registry.New()
	if err := reg.Register(&testplugin.Plugin{AlwaysRespond: true}); err != nil {
		t.Fatalf("registering plugin: %s", err)
	}
	vault, err := sqlite.New(ctx, "", reg, sqlite.WithInMemory())
	if err != nil {
		t.Fatalf("creating store: %s", err)
	}
	t.Cleanup(func() { vault.Close(context.Background()) })
	ws, err := New(ctx, reg, vault)
	if err != nil {
		t.Fatalf("creating Workstream: %s", err)
	}

	build, err := builder.New("cancel", "plan to cancel")
	if err != nil {
		t.Fatalf("creating builder: %s", err)
	}
	build.AddBlock(builder.BlockArgs{Name: "block", Descr: "block", Concurrency: 1})
	build.AddSequence(&workflow.Sequence{Name: "seq", Descr: "seq"})
	build.AddAction(&workflow.Action{Name: "action", Descr: "action", Plugin: testplugin.Name, Req: testplugin.Req{Arg: "arg"}})
	plan, err := build.Plan()
	if err != nil {
		t.Fatalf("building plan: %s", err)
	}
	id, err := ws.Submit(ctx, plan)
	if err != nil {
		t.Fatalf("Submit: %s", err)
	}
	return ws, id
}

// TestCancelUnstarted cancels a submitted Plan that was never started through the public API, with a real store: Wait
// reports it Cancelled, as a finished Plan rather than an error, and Start and a second Cancel leave it as it is.
func TestCancelUnstarted(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	ws, id := submitTestPlan(t)
	if err := ws.Cancel(ctx, id); err != nil {
		t.Fatalf("TestCancelUnstarted: Cancel: got err == %s, want err == nil", err)
	}

	if err := ws.Start(ctx, id); err != nil {
		t.Errorf("TestCancelUnstarted: Start: got err == %s, want err == nil", err)
	}
	if err := ws.Cancel(ctx, id); err != nil {
		t.Errorf("TestCancelUnstarted: second Cancel: got err == %s, want err == nil", err)
	}
	got, err := ws.Wait(ctx, id)
	if err != nil {
		t.Fatalf("TestCancelUnstarted: Wait: got err == %s, want err == nil", err)
	}
	if status := got.State.Get().Status; status != workflow.Cancelled {
		t.Errorf("TestCancelUnstarted: got status %v, want %v", status, workflow.Cancelled)
	}
	if !got.State.Get().Start.IsZero() {
		t.Errorf("TestCancelUnstarted: got Start %v, want the plan never started", got.State.Get().Start)
	}

	if err := ws.Cancel(ctx, workflow.NewV7()); !errors.IsNotFound(err) {
		t.Errorf("TestCancelUnstarted: Cancel of an unknown plan: got err == %v, want a not-found error", err)
	}
}

func TestWaitRecoveryIgnoresCallerInterrupt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	ws, id := submitTestPlan(t)
	p, err := ws.Plan(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	p.State.Set(workflow.State{Status: workflow.Running, Start: time.Now().UTC()})
	if err := ws.store.UpdatePlan(ctx, p); err != nil {
		t.Fatal(err)
	}

	// Wait was called from an interrupted check on a different Plan. Its interrupt must not reach
	// the sequence that Wait resumes on this Plan.
	interrupt := make(chan struct{})
	close(interrupt)
	got, err := ws.Wait(actions.WithInterrupt(ctx, interrupt), id)
	if err != nil {
		t.Fatal(err)
	}
	a := got.Blocks[0].Sequences[0].Actions[0]
	if got.State.Get().Status != workflow.Completed || a.State.Get().Status != workflow.Completed || len(a.Attempts.Get()) != 1 {
		t.Errorf("got Plan %v, action %v and %d attempts; want both Completed after one attempt", got.State.Get().Status, a.State.Get().Status, len(a.Attempts.Get()))
	}
}
