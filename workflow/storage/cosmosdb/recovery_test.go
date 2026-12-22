package cosmosdb

import (
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"
	"github.com/gostdlib/base/concurrency/sync"
	"github.com/gostdlib/base/context"

	"github.com/element-of-surprise/coercion/workflow"
	"github.com/element-of-surprise/coercion/workflow/errors"
	"github.com/element-of-surprise/coercion/workflow/storage"
	"github.com/google/uuid"
	"github.com/kylelemons/godebug/pretty"
)

var pConfig = &pretty.Config{
	PrintStringers: true,
}

// TestRepairPlanSearch tests that a search entry left behind by a Plan update that failed after the plan document was
// written is repaired, by RepairPlanSearch (as Cancel calls it on finding a Plan that is already final) or by startup
// Recovery, and that a repair of an entry that already matches its Plan writes nothing.
func TestRepairPlanSearch(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name string
		// recovery repairs with Vault.Recovery instead of RepairPlanSearch.
		recovery bool
	}{
		{name: "Success: RepairPlanSearch repairs the search entry of a partly written pre-start cancellation"},
		{name: "Success: Recovery repairs the search entry of a partly written pre-start cancellation", recovery: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			client, r, u, v := newRepairVault()

			p := NewTestPlan()
			p.State.Set(workflow.State{Status: workflow.NotStarted})
			if err := v.Create(ctx, p); err != nil {
				t.Fatalf("Create: %s", err)
			}

			// A Plan that never started is cancelled by writing it as Cancelled. The plan document is written, but
			// writing its search entry fails.
			client.replaceItemErr = true
			state := p.State.Get()
			state.Status = workflow.Cancelled
			state.End = time.Now().UTC()
			p.State.Set(state)
			if err := v.UpdatePlan(ctx, p); err == nil {
				t.Fatal("UpdatePlan with a failing search entry write: got err == nil, want err != nil")
			}
			stored, err := v.Read(ctx, p.ID)
			if err != nil {
				t.Fatalf("Read: %s", err)
			}
			if stored.State.Get().Status != workflow.Cancelled || !searchFinds(t, r, workflow.NotStarted, p.ID) {
				t.Fatal("got search entry in sync with the Plan, want a Cancelled Plan with a NotStarted search entry")
			}

			// A repair that cannot write the entry says so.
			wantErr := errors.Error{Category: errors.CatInternal, Type: errors.TypeStorageUpdate}
			if err := u.RepairPlanSearch(ctx, stored); !errors.Is(err, wantErr) {
				t.Fatalf("RepairPlanSearch with a failing search entry write: got err == %v, want TypeStorageUpdate", err)
			}

			client.replaceItemErr = false
			if test.recovery {
				err = v.Recovery(ctx)
			} else {
				err = u.RepairPlanSearch(ctx, stored)
			}
			if err != nil {
				t.Fatalf("repair: %s", err)
			}
			if !searchFinds(t, r, workflow.Cancelled, p.ID) || searchFinds(t, r, workflow.NotStarted, p.ID) {
				t.Fatal("got Plan not found only by Search(Cancelled), want it found only by Search(Cancelled)")
			}

			writes := client.searchWrites.Load()
			if err := u.RepairPlanSearch(ctx, stored); err != nil {
				t.Fatalf("RepairPlanSearch of a matching entry: %s", err)
			}
			if err := v.Recovery(ctx); err != nil {
				t.Fatalf("Recovery with matching entries: %s", err)
			}
			if got := client.searchWrites.Load() - writes; got != 0 {
				t.Errorf("repair of a matching entry: got %d search entry writes, want 0", got)
			}
		})
	}
}

// TestRepairPlanSearchMissingEntry tests that RepairPlanSearch creates a Plan's search entry that is missing, which
// Replace cannot do.
func TestRepairPlanSearchMissingEntry(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	client, r, u, v := newRepairVault()

	p := NewTestPlan()
	if err := v.Create(ctx, p); err != nil {
		t.Fatalf("TestRepairPlanSearchMissingEntry: Create: %s", err)
	}
	if err := client.deleteSearchEntry(ctx, p.ID.String()); err != nil {
		t.Fatalf("TestRepairPlanSearchMissingEntry: deleteSearchEntry: %s", err)
	}
	stored, err := v.Read(ctx, p.ID)
	if err != nil {
		t.Fatalf("TestRepairPlanSearchMissingEntry: Read: %s", err)
	}
	status := stored.State.Get().Status
	if searchFinds(t, r, status, p.ID) {
		t.Fatal("TestRepairPlanSearchMissingEntry: got Plan found by Search, want its search entry missing")
	}

	if err := u.RepairPlanSearch(ctx, stored); err != nil {
		t.Fatalf("TestRepairPlanSearchMissingEntry: RepairPlanSearch: %s", err)
	}
	if !searchFinds(t, r, status, p.ID) {
		t.Errorf("TestRepairPlanSearchMissingEntry: got Plan not found by Search(%v), want it found", status)
	}
}

// newRepairVault returns a Vault on a fake store, with its reader and updater.
func newRepairVault() (*fakeStorage, reader, updater, *Vault) {
	client := newFakeStorage(testReg)
	mu := &sync.RWMutex{}
	r := reader{mu: mu, swarm: swarm, client: client, reg: testReg}
	u := newUpdater(mu, swarm, client, &azcosmos.ItemOptions{})
	v := &Vault{
		reader: r, creator: creator{mu: mu, swarm: swarm, client: client, reader: r},
		updater: u, recovery: recovery{reader: r, updater: u},
	}
	return client, r, u, v
}

type fakeSearch struct {
	results            []storage.ListResult
	readResult         *workflow.Plan
	searchErr, readErr bool
}

func (f *fakeSearch) readHeader(ctx context.Context, id uuid.UUID) (*workflow.Plan, error) {
	if f.readErr {
		return nil, errors.New("error")
	}
	return f.readResult, nil
}

func (f *fakeSearch) Search(ctx context.Context, filters storage.Filters) (chan storage.Stream[storage.ListResult], error) {
	if f.searchErr {
		return nil, errors.New("error")
	}

	ch := make(chan storage.Stream[storage.ListResult], len(f.results))
	for _, result := range f.results {
		ch <- storage.Stream[storage.ListResult]{Result: result}
	}
	close(ch)
	return ch, nil
}

type fakeUpdatePlan struct {
	err       bool
	updateWas *workflow.Plan
}

func (f *fakeUpdatePlan) RepairPlanSearch(ctx context.Context, plan *workflow.Plan) error {
	if f.err {
		return errors.New("error")
	}
	f.updateWas = plan
	return nil
}

func TestRecovery(t *testing.T) {
	t.Parallel()

	searchResult := []storage.ListResult{{ID: uuid.New()}}
	readResult := &workflow.Plan{ID: searchResult[0].ID}
	readResult.State.Set(workflow.State{Status: workflow.Cancelled})

	tests := []struct {
		name                          string
		results                       []storage.ListResult
		readResult                    *workflow.Plan
		searchErr, readErr, updateErr bool
		err                           bool
	}{
		{
			name: "No results",
		},
		{
			name:      "Error: search",
			searchErr: true,
			err:       true,
		},
		{
			name:    "Error: read plan",
			results: searchResult,
			readErr: true,
			err:     true,
		},
		{
			name:       "Error: update plan",
			results:    searchResult,
			readResult: readResult,
			updateErr:  true,
			err:        true,
		},
		{
			name:       "Success",
			results:    searchResult,
			readResult: readResult,
		},
	}

	for _, test := range tests {
		r := recovery{
			reader: &fakeSearch{
				results:    test.results,
				readResult: test.readResult,
				searchErr:  test.searchErr,
				readErr:    test.readErr,
			},
			updater: &fakeUpdatePlan{err: test.updateErr},
		}
		err := r.Recovery(t.Context())
		switch {
		case test.err && err == nil:
			t.Errorf("TestRecovery(%s): got err == nil, want err != nil", test.name)
			continue
		case !test.err && err != nil:
			t.Errorf("TestRecovery(%s): got err == %v, want err == nil", test.name, err)
			continue
		case err != nil:
			continue
		}
		if len(test.results) == 0 {
			continue
		}

		if diff := pConfig.Compare(r.updater.(*fakeUpdatePlan).updateWas, readResult); diff != "" {
			t.Errorf("TestRecovery(%s): -want/+got:\n%s", test.name, diff)
		}
	}
}
