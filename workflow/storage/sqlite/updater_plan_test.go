package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/gostdlib/base/concurrency/sync"

	"github.com/element-of-surprise/coercion/plugins/registry"
	"github.com/element-of-surprise/coercion/workflow"
	"github.com/element-of-surprise/coercion/workflow/storage/sqlite/testing/plugins"
)

func TestUpdatePlan(t *testing.T) {
	t.Parallel()

	done := workflow.State{Status: workflow.Completed, Start: time.Unix(100, 0).UTC(), End: time.Unix(200, 0).UTC()}
	// cancelled is how Cancel stores a Plan that never started.
	cancelled := workflow.State{Status: workflow.Cancelled, End: time.Unix(200, 0).UTC()}
	// created and heartbeat are the Plan's RuntimeUpdate when it is stored and when it is updated. Startup recovery ages
	// a Plan out by its last update, so a heartbeat that is not stored lets a restart fail a Plan that is still live.
	created := time.Unix(150, 0).UTC()
	heartbeat := time.Unix(300, 0).UTC()

	tests := []struct {
		name string
		// stored is whether the Plan is stored before it is updated.
		stored bool
		state  workflow.State
		// endCtx ends the Context before UpdatePlan is called.
		endCtx  bool
		wantErr bool
	}{
		{
			name:   "Success: a stored Plan's state and RuntimeUpdate are updated.",
			stored: true,
			state:  done,
		},
		{
			// The write is one local transaction that its Context does not interrupt, so once UpdatePlan returns it
			// has committed and cannot land later.
			name:   "Success: a NotStarted Plan stored as Cancelled has landed when UpdatePlan returns, even with an ended Context.",
			stored: true,
			state:  cancelled,
			endCtx: true,
		},
		{
			name:    "Error: a Plan with no stored row is not updated.",
			state:   done,
			wantErr: true,
		},
	}

	reg := registry.New()
	reg.Register(&plugins.CheckPlugin{})
	reg.Register(&plugins.HelloPlugin{})

	for _, test := range tests {
		pool, err := freshInMemoryPool(t)
		if err != nil {
			t.Fatalf("TestUpdatePlan(%s): freshInMemoryPool: %s", test.name, err)
		}
		t.Cleanup(func() { pool.Close() })

		p := createTestPlan(t, time.Now().UTC())
		p.RuntimeUpdate.Set(created)
		if test.stored {
			conn, err := pool.Take(t.Context())
			if err != nil {
				t.Fatalf("TestUpdatePlan(%s): Take: %s", test.name, err)
			}
			err = commitPlan(t.Context(), conn, p, nil)
			pool.Put(conn)
			if err != nil {
				t.Fatalf("TestUpdatePlan(%s): commitPlan: %s", test.name, err)
			}
			rdr := reader{mu: &sync.RWMutex{}, pool: pool, reg: reg}
			got, err := rdr.Read(t.Context(), p.ID)
			if err != nil {
				t.Fatalf("TestUpdatePlan(%s): Read after commitPlan: %s", test.name, err)
			}
			if !got.RuntimeUpdate.Get().Equal(created) {
				t.Errorf("TestUpdatePlan(%s): after commitPlan got RuntimeUpdate %v, want %v", test.name, got.RuntimeUpdate.Get(), created)
			}
		}
		p.State.Set(test.state)
		p.RuntimeUpdate.Set(heartbeat)

		ctx := t.Context()
		if test.endCtx {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			cancel()
		}
		capture := &CaptureStmts{}
		u := objectUpdater{mu: &sync.RWMutex{}, pool: pool, capture: capture}
		err = u.UpdatePlan(ctx, p)
		switch {
		case err == nil && test.wantErr:
			t.Errorf("TestUpdatePlan(%s): got err == nil, want err != nil", test.name)
			continue
		case err != nil && !test.wantErr:
			t.Errorf("TestUpdatePlan(%s): got err == %s, want err == nil", test.name, err)
			continue
		case err != nil:
			if capture.Len() != 0 {
				t.Errorf("TestUpdatePlan(%s): got %d captured updates, want 0", test.name, capture.Len())
			}
			continue
		}

		rdr := reader{mu: &sync.RWMutex{}, pool: pool, reg: reg}
		got, err := rdr.Read(t.Context(), p.ID)
		if err != nil {
			t.Fatalf("TestUpdatePlan(%s): Read: %s", test.name, err)
		}
		if got.State.Get().Status != test.state.Status {
			t.Errorf("TestUpdatePlan(%s): got status %v, want %v", test.name, got.State.Get().Status, test.state.Status)
		}
		if !got.RuntimeUpdate.Get().Equal(heartbeat) {
			t.Errorf("TestUpdatePlan(%s): got RuntimeUpdate %v, want %v", test.name, got.RuntimeUpdate.Get(), heartbeat)
		}
	}
}
