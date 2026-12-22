package azblob

import (
	"bytes"
	"fmt"
	"maps"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/go-json-experiment/json"
	"github.com/google/uuid"
	"github.com/gostdlib/base/concurrency/worker"
	"github.com/gostdlib/base/context"

	"github.com/element-of-surprise/coercion/workflow"
	"github.com/element-of-surprise/coercion/workflow/errors"
	"github.com/element-of-surprise/coercion/workflow/storage/azblob/internal/blobops"
)

// uploader uploads a plan and its sub-objects to blob storage.
type uploader struct {
	client      blobops.Ops
	prefix      string
	planObjPool *worker.Pool // For blocks and plan-level checks
	blockPool   *worker.Pool // For sequences and block-level checks
	leafObjPool *worker.Pool // For actions (leaf operations)
}

type uploadPlanType uint8

const (
	uptUnknown uploadPlanType = iota
	uptCreate
	uptUpdate
	uptComplete
)

// uploadPlan uploads a plan and all its sub-objects to blob storage.
// Write order: planEntry (with metadata) → sub-objects → workflow.Plan object
func (u *uploader) uploadPlan(ctx context.Context, p *workflow.Plan, uploadPlanType uploadPlanType) error {
	if p == nil {
		return errors.E(ctx, errors.CatInternal, errors.TypeParameter, fmt.Errorf("commitPlan: plan cannot be nil"))
	}
	if p.ID == uuid.Nil {
		return errors.E(ctx, errors.CatUser, errors.TypeParameter, fmt.Errorf("commitPlan: plan ID cannot be nil"))
	}
	if uploadPlanType == uptUnknown {
		return errors.E(ctx, errors.CatInternal, errors.TypeParameter, fmt.Errorf("commitPlan: uploadPlanType cannot be unknown"))
	}

	containerName := containerForPlan(u.prefix, p.ID)

	if uploadPlanType == uptCreate {
		if err := u.client.EnsureContainer(ctx, containerName); err != nil {
			return errors.E(ctx, errors.CatInternal, errors.TypeStorageCreate, fmt.Errorf("failed to create container: %w", err))
		}
	}

	var previous azcore.ETag
	if uploadPlanType != uptCreate {
		var err error
		previous, err = u.entryVersion(ctx, containerName, p)
		if err != nil {
			return err
		}
		if previous == "" && p.State.Get().Status == workflow.NotStarted {
			// A NotStarted update that creates the entry also owns cleanup if initialization fails.
			uploadPlanType = uptCreate
		}
	}

	md, err := planToMetadata(ctx, p)
	if err != nil {
		return errors.E(ctx, errors.CatInternal, errors.TypeStoragePut, fmt.Errorf("failed to convert plan to metadata: %w", err))
	}

	if p.GroupID != uuid.Nil {
		md[mdKeyGroupID] = toPtr(p.GroupID.String())
	}

	// Do NOT attempt to make these uploads concurrent. This will screw up the ordering that is required to
	// do consistency checks since we don't have transactions.
	//
	// The entry is always written before the object. The entry's metadata is the authority for the plan's state, so
	// if the object upload fails on an update or completion the stale object is left in place and readers rebuild the
	// plan from the entry (see fetchPlanFromContainer). Only a failed create removes the entry, because a create that
	// never wrote its object is not a plan yet.
	if err := u.uploadPlanEntry(ctx, p, md, previous); err != nil {
		return err
	}

	// Once execution starts, sub-objects have their own updates.
	if uploadPlanType == uptCreate || p.State.Get().Status == workflow.NotStarted {
		if err := u.uploadSubObjects(ctx, containerName, p); err != nil {
			if uploadPlanType == uptCreate {
				return u.failCreate(ctx, containerName, p.ID, err)
			}
			return errors.E(ctx, errors.CatInternal, errors.TypeStoragePut, err)
		}
	}

	if err := u.uploadPlanObject(ctx, p, md, uploadPlanType); err != nil {
		return err
	}

	return nil
}

// entryVersion returns the ETag of plan p's stored entry. It fences the upload against any write committed after the
// entry was read, including a timed-out PUT that the service applies later, so neither write replaces the other. A
// missing entry returns an empty ETag for a create-only upload.
//
// A final Plan is never reopened. p may have been read before another write finished it, such as a Start that read a
// NotStarted Plan before a pre-start cancellation's write landed. If p is NotStarted or Running and the entry is
// Completed, Failed, Stopped or Cancelled, nothing is written and a permanent error is returned. The entry's state
// metadata decides, as readers take the Plan's state from it. If p is not final and that metadata does not decode,
// the entry may be final, so it is a TypeStorageInconsistent error. A final p is fenced by the ETag alone, so a retried
// final write, such as one whose object upload failed, can complete.
func (u *uploader) entryVersion(ctx context.Context, containerName string, p *workflow.Plan) (azcore.ETag, error) {
	b, err := u.client.GetBlobVersion(ctx, containerName, planEntryBlobName(p.ID))
	if err != nil {
		if blobops.IsNotFound(err) {
			return "", nil
		}
		return "", errors.E(ctx, errors.CatInternal, errors.TypeStorageGet, fmt.Errorf("failed to read planEntry blob(%s) before update: %w", p.ID, err))
	}
	if b.ETag == "" || b.ETag == azcore.ETagAny {
		return "", errors.E(ctx, errors.CatInternal, errors.TypeStorageGet, fmt.Errorf("planEntry blob(%s) returned no specific ETag for update", p.ID))
	}

	status := p.State.Get().Status
	if isFinal(status) {
		return b.ETag, nil
	}
	pm, err := mapToPlanMeta(b.Metadata)
	if err != nil {
		return "", errUndecodable(ctx, fmt.Sprintf("plan(%s) entry blob state could not be decoded before a %v update, and may be final", p.ID, status), err)
	}
	if stored := pm.State.Status; isFinal(stored) {
		return "", errors.E(
			ctx,
			errors.CatInternal,
			errors.TypeStorageUpdate,
			fmt.Errorf("plan(%s) is %v in storage and cannot be stored as %v: %w", p.ID, stored, status, errors.ErrPermanent),
		)
	}
	return b.ETag, nil
}

// isFinal reports whether a Plan with status s has finished.
func isFinal(s workflow.Status) bool {
	switch s {
	case workflow.Completed, workflow.Failed, workflow.Stopped, workflow.Cancelled:
		return true
	}
	return false
}

// failCreate cleans up after a create failed with err by deleting its planEntry, and returns err as a storage put
// error. If the cleanup also fails, both are returned, wrapped as a storage put error.
func (u *uploader) failCreate(ctx context.Context, containerName string, id uuid.UUID, err error) error {
	dErr := deleteEntry(ctx, u.client, containerName, id)
	if dErr == nil {
		return errors.E(ctx, errors.CatInternal, errors.TypeStoragePut, err)
	}
	return errors.E(ctx, errors.CatInternal, errors.TypeStoragePut, errors.Join(err, dErr))
}

// deleteEntry deletes plan id's entry blob, as is done when a create did not finish so the plan does not look half
// created. A missing entry is not an error.
func deleteEntry(ctx context.Context, client blobops.Ops, containerName string, id uuid.UUID) error {
	if err := client.DeleteBlob(ctx, containerName, planEntryBlobName(id)); err != nil && !blobops.IsNotFound(err) {
		return errors.E(ctx, errors.CatInternal, errors.TypeStorageDelete, fmt.Errorf("failed to delete planEntry blob(%s): %w", id, err))
	}
	return nil
}

// uploadPlanEntry uploads the planEntry blob for a plan (used for lightweight updates).
func (u *uploader) uploadPlanEntry(ctx context.Context, p *workflow.Plan, md map[string]*string, previous azcore.ETag) error {
	containerName := containerForPlan(u.prefix, p.ID)

	if err := u.client.EnsureContainer(ctx, containerName); err != nil {
		return errors.E(ctx, errors.CatInternal, errors.TypeStorageCreate, fmt.Errorf("failed to create container: %w", err))
	}

	planEntry, err := planToPlanEntry(p)
	if err != nil {
		return errors.E(ctx, errors.CatUser, errors.TypeParameter, err)
	}

	planEntryData, err := json.Marshal(planEntry)
	if err != nil {
		return errors.E(ctx, errors.CatInternal, errors.TypeStoragePut, fmt.Errorf("failed to marshal planEntry: %w", err))
	}

	entryBlobName := planEntryBlobName(p.ID)
	md = maps.Clone(md)
	md[mdPlanType] = toPtr(ptEntry)
	err = u.client.UploadBlobIfUnchanged(ctx, containerName, entryBlobName, blobops.Blob{Metadata: md, Data: planEntryData, ETag: previous})
	// The SDK can retry a successful PUT whose response was lost. Its original condition then fails:
	// acknowledge the exact entry already stored, but never refresh the ETag and replay a stale PUT.
	if bloberror.HasCode(err, bloberror.ConditionNotMet, bloberror.BlobAlreadyExists) {
		stored, readErr := u.client.GetBlobVersion(ctx, containerName, entryBlobName)
		switch {
		case readErr != nil:
			err = fmt.Errorf("%w; checking the stored planEntry: %w", err, readErr)
		case matchesEntry(stored, planEntryData, md):
			return nil
		}
	}
	if err != nil {
		return errors.E(ctx, errors.CatInternal, errors.TypeStoragePut, fmt.Errorf("failed to upload planEntry blob: %w", err))
	}
	return nil
}

// matchesEntry compares the whole entry, including the metadata that decides whether the plan is recoverable.
// Azure can change the case of metadata keys; the uploader's keys are lowercase.
func matchesEntry(stored blobops.Blob, data []byte, md map[string]*string) bool {
	if !bytes.Equal(stored.Data, data) || len(stored.Metadata) != len(md) {
		return false
	}
	for k, v := range stored.Metadata {
		want := md[strings.ToLower(k)]
		if v == nil || want == nil || *v != *want {
			return false
		}
	}
	return true
}

// uploadPlanObject uploads the full plan object blob for a plan. If the upload fails during a create, the planEntry is
// removed (see uploadPlan for why only a create does this).
func (u *uploader) uploadPlanObject(ctx context.Context, p *workflow.Plan, md map[string]*string, uploadPlanType uploadPlanType) error {
	containerName := containerForPlan(u.prefix, p.ID)

	cleanup := func(err error) error {
		if uploadPlanType != uptCreate {
			return err
		}
		return u.failCreate(ctx, containerName, p.ID, err)
	}

	planObjectData, err := json.Marshal(p)
	if err != nil {
		return cleanup(errors.E(ctx, errors.CatInternal, errors.TypeStoragePut, fmt.Errorf("failed to marshal plan object: %w", err)))
	}

	objectBlobName := planObjectBlobName(p.ID)
	md = maps.Clone(md)
	md[mdPlanType] = toPtr(string(ptObject))
	if err := u.client.UploadBlob(ctx, containerName, objectBlobName, md, planObjectData); err != nil {
		return cleanup(errors.E(ctx, errors.CatInternal, errors.TypeStoragePut, fmt.Errorf("failed to upload plan object blob: %w", err)))
	}
	return nil
}

// uploadSubObjects uploads all sub-object blobs for a plan.
func (u *uploader) uploadSubObjects(ctx context.Context, containerName string, p *workflow.Plan) error {
	g := u.planObjPool.Group()

	for _, checks := range []*workflow.Checks{p.BypassChecks, p.PreChecks, p.PostChecks, p.ContChecks, p.DeferredChecks} {
		if ctx.Err() != nil {
			break
		}
		if checks != nil {
			g.Go(
				ctx,
				func(ctx context.Context) error {
					return u.uploadChecksBlob(ctx, containerName, p.ID, checks)
				},
			)
		}
	}

	if p.DeferredActions != nil && ctx.Err() == nil {
		g.Go(
			ctx,
			func(ctx context.Context) error {
				return u.uploadDeferredActionsBlob(ctx, containerName, p.ID, p.DeferredActions)
			},
		)
	}

	for i, block := range p.Blocks {
		if ctx.Err() != nil {
			break
		}

		g.Go(
			ctx,
			func(ctx context.Context) error {
				return u.uploadBlockBlob(ctx, containerName, p.ID, block, i)
			},
		)
	}

	if err := g.Wait(ctx); err != nil {
		return err
	}
	// The loops here and below stop starting uploads once ctx ends, without an error. Not every sub-object was then
	// written, and the plan object must never be written over missing sub-objects.
	if ctx.Err() != nil {
		return errors.E(ctx, errors.CatInternal, errors.TypeTimeout, fmt.Errorf("sub-object uploads stopped: %w", context.Cause(ctx)))
	}
	return nil
}

// uploadBlockBlob uploads a block blob and all its sub-objects.
func (u *uploader) uploadBlockBlob(ctx context.Context, containerName string, planID uuid.UUID, block *workflow.Block, pos int) error {
	blockEntry, err := blockToEntry(block, pos)
	if err != nil {
		return fmt.Errorf("failed to convert block to entry: %w", err)
	}

	blockData, err := json.Marshal(blockEntry)
	if err != nil {
		return fmt.Errorf("failed to marshal block: %w", err)
	}

	g := u.blockPool.Group()

	blockBlobName := blockBlobName(planID, block.ID)
	g.Go(
		ctx,
		func(ctx context.Context) error {
			if err := u.client.UploadBlob(ctx, containerName, blockBlobName, nil, blockData); err != nil {
				return fmt.Errorf("failed to upload block blob: %w", err)
			}
			return nil
		},
	)

	for _, checks := range []*workflow.Checks{block.BypassChecks, block.PreChecks, block.PostChecks, block.ContChecks, block.DeferredChecks} {
		if ctx.Err() != nil {
			break
		}
		if checks != nil {
			g.Go(
				ctx,
				func(ctx context.Context) error {
					return u.uploadChecksBlob(ctx, containerName, planID, checks)
				},
			)
		}
	}

	for i, seq := range block.Sequences {
		g.Go(
			ctx,
			func(ctx context.Context) error {
				return u.uploadSequenceBlob(ctx, containerName, planID, seq, i)
			},
		)
	}

	return g.Wait(ctx)
}

// uploadSequenceBlob uploads a sequence blob and all its actions.
// Uses leafPool for action uploads since actions are leaf operations with no children,
// avoiding deadlock from nested waits in limited pools.
func (u *uploader) uploadSequenceBlob(ctx context.Context, containerName string, planID uuid.UUID, seq *workflow.Sequence, pos int) error {
	seqEntry, err := sequenceToEntry(seq, pos)
	if err != nil {
		return fmt.Errorf("failed to convert sequence to entry: %w", err)
	}

	seqData, err := json.Marshal(seqEntry)
	if err != nil {
		return fmt.Errorf("failed to marshal sequence: %w", err)
	}

	g := u.leafObjPool.Group()

	seqBlobName := sequenceBlobName(planID, seq.ID)
	g.Go(
		ctx,
		func(ctx context.Context) error {
			if err := u.client.UploadBlob(ctx, containerName, seqBlobName, nil, seqData); err != nil {
				return fmt.Errorf("failed to upload sequence blob: %w", err)
			}
			return nil
		},
	)

	for i, action := range seq.Actions {
		if ctx.Err() != nil {
			break
		}
		g.Go(
			ctx,
			func(ctx context.Context) error {
				return u.uploadActionBlob(ctx, containerName, planID, action, i)
			},
		)
	}

	return g.Wait(ctx)
}

// uploadChecksBlob uploads a checks blob and all its actions.
// Uses leafPool for action uploads since actions are leaf operations with no children,
// avoiding deadlock from nested waits in limited pools.
func (u *uploader) uploadChecksBlob(ctx context.Context, containerName string, planID uuid.UUID, checks *workflow.Checks) error {
	checksEntry, err := checksToEntry(checks)
	if err != nil {
		return fmt.Errorf("failed to convert checks to entry: %w", err)
	}

	checksData, err := json.Marshal(checksEntry)
	if err != nil {
		return fmt.Errorf("failed to marshal checks: %w", err)
	}

	g := u.leafObjPool.Group()

	checksBlobName := checksBlobName(planID, checks.ID)
	g.Go(
		ctx,
		func(ctx context.Context) error {
			if err := u.client.UploadBlob(ctx, containerName, checksBlobName, nil, checksData); err != nil {
				return fmt.Errorf("failed to upload checks blob: %w", err)
			}
			return nil
		},
	)

	for i, action := range checks.Actions {
		if ctx.Err() != nil {
			break
		}
		g.Go(
			ctx,
			func(ctx context.Context) error {
				return u.uploadActionBlob(ctx, containerName, planID, action, i)
			},
		)
	}

	return g.Wait(ctx)
}

// uploadActionBlob uploads a single action blob.
func (u *uploader) uploadActionBlob(ctx context.Context, containerName string, planID uuid.UUID, action *workflow.Action, pos int) error {
	// Convert action to entry
	actionEntry, err := actionToEntry(action, pos)
	if err != nil {
		return fmt.Errorf("failed to convert action to entry: %w", err)
	}

	// Marshal and upload action blob
	actionData, err := json.Marshal(actionEntry)
	if err != nil {
		return fmt.Errorf("failed to marshal action: %w", err)
	}

	actionBlobName := actionBlobName(planID, action.ID)
	if err := u.client.UploadBlob(ctx, containerName, actionBlobName, nil, actionData); err != nil {
		return fmt.Errorf("failed to upload action blob: %w", err)
	}

	return nil
}
