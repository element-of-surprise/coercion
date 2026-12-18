package cosmosdb

import (
	"fmt"

	"github.com/gostdlib/base/concurrency/sync"
	"github.com/gostdlib/base/context"

	"github.com/element-of-surprise/coercion/internal/private"
	"github.com/element-of-surprise/coercion/workflow"
	"github.com/element-of-surprise/coercion/workflow/storage"
	"github.com/go-json-experiment/json"
	"github.com/google/uuid"

	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"
	"github.com/gostdlib/base/retry/exponential"
)

var _ storage.Updater = updater{}

// patchItemer provides patching methods for storage entries. Implemented by azcosmos.ContainerClient.
type patchItemer interface {
	PatchItem(context.Context, azcosmos.PartitionKey, string, azcosmos.PatchOperations, *azcosmos.ItemOptions) (azcosmos.ItemResponse, error)
}

// updater implements the storage.updater interface.
type updater struct {
	planUpdater
	checksUpdater
	blockUpdater
	sequenceUpdater
	actionUpdater
	deferredActionsUpdater
	deferBatchUpdater
	changesUpdater

	reader reader
	private.Storage
}

// newUpdater returns an updater. swarm must be the creator's swarm, because plan updates rewrite the plan's search
// entry and searches filter on it.
func newUpdater(mu *sync.RWMutex, swarm string, client planPatcher, defaultIOpts *azcosmos.ItemOptions) updater {
	uo := updater{}

	uo.planUpdater = planUpdater{
		mu:           mu,
		swarm:        swarm,
		client:       client,
		defaultIOpts: defaultIOpts,
	}
	uo.checksUpdater = checksUpdater{
		mu:           mu,
		client:       client,
		defaultIOpts: defaultIOpts,
	}
	uo.blockUpdater = blockUpdater{
		mu:           mu,
		client:       client,
		defaultIOpts: defaultIOpts,
	}
	uo.sequenceUpdater = sequenceUpdater{
		mu:           mu,
		client:       client,
		defaultIOpts: defaultIOpts,
	}
	uo.actionUpdater = actionUpdater{
		mu:           mu,
		client:       client,
		defaultIOpts: defaultIOpts,
	}
	uo.deferredActionsUpdater = deferredActionsUpdater{
		mu:           mu,
		client:       client,
		defaultIOpts: defaultIOpts,
	}
	uo.deferBatchUpdater = deferBatchUpdater{
		mu:           mu,
		client:       client,
		defaultIOpts: defaultIOpts,
	}
	uo.changesUpdater = changesUpdater{
		mu:     mu,
		client: client,
	}
	return uo
}

// UpdateObject provides a way to update any of the workflow.Object types instead of having to do the type detection yourself.
func (u updater) UpdateObject(ctx context.Context, o workflow.Object) error {
	switch o.Type() {
	case workflow.OTPlan:
		return u.UpdatePlan(ctx, o.(*workflow.Plan))
	case workflow.OTBlock:
		return u.UpdateBlock(ctx, o.(*workflow.Block))
	case workflow.OTCheck:
		return u.UpdateChecks(ctx, o.(*workflow.Checks))
	case workflow.OTAction:
		return u.UpdateAction(ctx, o.(*workflow.Action))
	case workflow.OTSequence:
		return u.UpdateSequence(ctx, o.(*workflow.Sequence))
	case workflow.OTDeferredActions:
		return u.UpdateDeferredActions(ctx, o.(*workflow.DeferredActions))
	case workflow.OTBatch:
		return u.UpdateDeferBatch(ctx, o.(*workflow.DeferBatch))
	}
	// If UpdateObject is passed a bad object, the whole program is screwed.
	panic(fmt.Sprintf("bug: cannot update object type %T", o))
}

func patchItemWithRetry(ctx context.Context, cc patchItemer, pk azcosmos.PartitionKey, id string, patch azcosmos.PatchOperations, itemOpt *azcosmos.ItemOptions) (azcosmos.ItemResponse, error) {
	var resp azcosmos.ItemResponse
	var err error
	patchItem := func(ctx context.Context, r exponential.Record) error {
		resp, err = cc.PatchItem(ctx, pk, id, patch, itemOpt)
		if err != nil {
			if !isRetriableError(err) {
				return fmt.Errorf("%w: %w", err, exponential.ErrPermanent)
			}
			return err
		}
		return nil
	}
	if err := backoff.Retry(context.WithoutCancel(ctx), patchItem); err != nil {
		return azcosmos.ItemResponse{}, fmt.Errorf("failed to patch item through Cosmos DB API: %w", err)
	}
	return resp, nil
}

// replaceSearch replaces the search entry for the plan. The entry is built the same way Create builds it, so it keeps
// the swarm that searches filter on.
func (u planUpdater) replaceSearch(ctx context.Context, plan *workflow.Plan) error {
	se, err := planToSearchEntry(u.swarm, plan)
	if err != nil {
		return fmt.Errorf("failed to build search record: %w", err)
	}
	return u.writeSearch(ctx, se, true)
}

// writeSearch writes se as its plan's search entry, replacing the entry if replace is set and creating it otherwise.
func (u planUpdater) writeSearch(ctx context.Context, se searchEntry, replace bool) error {
	b, err := json.Marshal(se)
	if err != nil {
		return fmt.Errorf("failed to marshal search record: %w", err)
	}

	searchBatch := u.client.NewTransactionalBatch(searchKey)
	if replace {
		searchBatch.ReplaceItem(se.ID.String(), b, emptyItemOptions)
	} else {
		searchBatch.CreateItem(b, emptyItemOptions)
	}

	writeSearch := func(ctx context.Context, r exponential.Record) error {
		resp, err := u.client.ExecuteTransactionalBatch(ctx, searchBatch, emptyBatchOptions)
		if err != nil {
			if !isRetriableError(err) {
				return fmt.Errorf("%w: %w", err, exponential.ErrPermanent)
			}
			return err
		}
		return batchErr(resp)
	}
	if err := backoff.Retry(context.WithoutCancel(ctx), writeSearch); err != nil {
		return fmt.Errorf("failed to write plan(%s) search entry: %w", se.ID, err)
	}
	return nil
}

// readSearch reads the search entry of plan id. found is false if there is none. An entry that cannot be decoded is
// returned as found but empty, so it matches no plan and is rewritten. Retries are bounded by ctx.
func (u planUpdater) readSearch(ctx context.Context, id uuid.UUID) (se searchEntry, found bool, err error) {
	read := func(ctx context.Context, r exponential.Record) error {
		resp, err := u.client.ReadItem(ctx, searchKey, id.String(), u.defaultIOpts)
		switch {
		case err == nil:
		case isNotFound(err):
			se, found = searchEntry{}, false
			return nil
		case !isRetriableError(err):
			return fmt.Errorf("%w: %w", err, exponential.ErrPermanent)
		default:
			return err
		}
		se, found = searchEntry{}, true
		if err := unmarshalDoc(resp.Value, &se); err != nil {
			se = searchEntry{}
		}
		return nil
	}
	if err := backoff.Retry(ctx, read); err != nil {
		return searchEntry{}, false, fmt.Errorf("failed to read plan(%s) search entry: %w", id, err)
	}
	return se, found, nil
}
