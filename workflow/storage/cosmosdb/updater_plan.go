package cosmosdb

import (
	"github.com/gostdlib/base/concurrency/sync"

	"github.com/gostdlib/base/context"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"
	"github.com/element-of-surprise/coercion/internal/private"
	"github.com/element-of-surprise/coercion/workflow"
	"github.com/element-of-surprise/coercion/workflow/errors"
	"github.com/element-of-surprise/coercion/workflow/storage"
)

var _ storage.PlanUpdater = planUpdater{}
var _ storage.PlanSearchRepairer = planUpdater{}

type planPatcher interface {
	creatorClient
	patchItemer
	// ReadItem reads a document. RepairPlanSearch reads the plan's search entry with it.
	ReadItem(ctx context.Context, partitionKey azcosmos.PartitionKey, itemId string, o *azcosmos.ItemOptions) (azcosmos.ItemResponse, error)
}

// planUpdater implements the storage.PlanUpdater interface.
type planUpdater struct {
	mu *sync.RWMutex
	// swarm is written to the plan's search entry on each update, as Create writes it.
	swarm        string
	client       planPatcher
	defaultIOpts *azcosmos.ItemOptions

	private.Storage
}

// RepairPlanSearch implements storage.PlanSearchRepairer. It redoes the second half of a Plan update that failed
// after the plan document was written. It writes the search entry only when the entry does not match p, so a repeated
// repair, such as a retried Cancel of a Plan that is already final, writes nothing. A missing entry is created.
func (u planUpdater) RepairPlanSearch(ctx context.Context, p *workflow.Plan) error {
	want, err := planToSearchEntry(u.swarm, p)
	if err != nil {
		return errors.E(ctx, errors.CatInternal, errors.TypeParameter, err)
	}

	u.mu.Lock()
	defer u.mu.Unlock()

	got, found, err := u.readSearch(ctx, p.ID)
	if err != nil {
		return errors.E(ctx, errors.CatInternal, errors.TypeStorageGet, err)
	}
	if found && got.equal(want) {
		return nil
	}
	if err := u.writeSearch(ctx, want, found); err != nil {
		return errors.E(ctx, errors.CatInternal, errors.TypeStorageUpdate, err)
	}
	return nil
}

// UpdatePlan implements storage.PlanUpdater.UpdatePlan().
func (u planUpdater) UpdatePlan(ctx context.Context, p *workflow.Plan) error {
	u.mu.Lock()
	defer u.mu.Unlock()

	patch := azcosmos.PatchOperations{}
	patch.AppendReplace("/reason", p.Reason)
	patch.AppendReplace("/stateStatus", p.State.Get().Status)
	patch.AppendReplace("/stateStart", p.State.Get().Start)
	patch.AppendReplace("/stateEnd", p.State.Get().End)
	patch.AppendReplace("/submitTime", p.SubmitTime)
	// Set, not Replace: a Replace fails on a plan document written before it had runtimeUpdate.
	patch.AppendSet("/runtimeUpdate", p.RuntimeUpdate.Get())

	itemOpt := itemOptions(u.defaultIOpts)
	var ifMatchEtag *azcore.ETag = nil
	if p.State.Get().ETag != "" {
		etag := p.State.Get().ETag
		ifMatchEtag = (*azcore.ETag)(&etag)
	}
	itemOpt.IfMatchEtag = ifMatchEtag

	resp, err := patchItemWithRetry(ctx, u.client, key(p), p.GetID().String(), patch, itemOpt)
	if err != nil {
		return errors.E(ctx, errors.CatUser, errors.TypeStorageUpdate, err)
	}
	// The plan document is written, so p takes its new ETag even if the search entry fails below. Otherwise the next
	// update of p would be fenced off by this one.
	state := p.State.Get()
	state.ETag = string(resp.ETag)
	p.State.Set(state)

	if err := u.replaceSearch(ctx, p); err != nil {
		return errors.E(ctx, errors.CatUser, errors.TypeStorageUpdate, err)
	}
	return nil
}
