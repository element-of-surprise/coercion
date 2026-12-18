package execute

import (
	"fmt"

	"github.com/google/uuid"
	"github.com/gostdlib/base/values/chans"

	"github.com/element-of-surprise/coercion/workflow"
	"github.com/element-of-surprise/coercion/workflow/context"
	"github.com/element-of-surprise/coercion/workflow/errors"
	"github.com/element-of-surprise/coercion/workflow/storage"
)

// Cancel stops admission on the owning run and waits for its terminal write. Without a local run it can cancel
// an unstarted Plan, but never starts recovery. A caller's deadline bounds its wait, not the owner's work.
func (e *Plans) Cancel(ctx context.Context, id uuid.UUID) error {
	for {
		if ctx.Err() != nil {
			return cancelTimeout(ctx, id)
		}
		runCtx, c, won := e.claimRun(ctx, id)
		done := c.done
		if won {
			// Even a pre-start write can outlast the first caller. Keep the claim until the store returns.
			if !context.Pool(runCtx).Default().Submit(
				runCtx,
				func() {
					err := e.cancelStored(runCtx, id)
					e.waitReads.Forget(runCtx, id)
					c.complete(err)
				},
			) {
				c.complete(errors.E(ctx, errors.CatInternal, errors.TypeBug, fmt.Errorf("worker pool refused to cancel plan(%s)", id)))
			}
		} else {
			d, err := c.await(ctx)
			if err != nil {
				return cancelTimeout(ctx, id)
			}
			if d.join == nil {
				continue // Start, Wait or recovery released the claim without launching.
			}
			done = d.join
			if d.launched {
				c.cancellation.Request()
			}
		}
		if _, r := chans.Get(ctx, done.Done()); !r.Closed() {
			return cancelTimeout(ctx, id)
		}
		_, err := done.Wait(context.WithoutCancel(ctx))
		return err
	}
}

func cancelTimeout(ctx context.Context, id uuid.UUID) error {
	return errors.E(ctx, errors.CatInternal, errors.TypeTimeout, fmt.Errorf("stopped waiting to cancel plan(%s): %w", id, context.Cause(ctx)))
}

// cancelStored owns the claim, so Start cannot launch the NotStarted snapshot while it is being cancelled.
func (e *Plans) cancelStored(ctx context.Context, id uuid.UUID) error {
	plan, err := e.readStored(ctx, id)
	if err != nil {
		return err
	}
	state := plan.State.Get()
	switch state.Status {
	case workflow.NotStarted:
		state.Status, state.End = workflow.Cancelled, e.now()
		plan.State.Set(state)
		if err := e.store.UpdatePlan(ctx, plan); err != nil {
			return errors.E(ctx, errors.CatInternal, errors.TypeStorageUpdate, err)
		}
		return nil
	case workflow.Running:
		if !e.recovery {
			return errRecoveryDisabled(ctx, id)
		}
		return errors.E(ctx, errors.CatUser, errors.TypeParameter, fmt.Errorf("plan(%s) is Running in storage: %w", id, errors.NoLocalRun))
	case workflow.Completed, workflow.Failed, workflow.Stopped, workflow.Cancelled:
		// The terminal write may have committed the Plan but not its search entry. Never rewrite the Plan itself.
		if r, ok := e.store.(storage.PlanSearchRepairer); ok {
			return r.RepairPlanSearch(ctx, plan)
		}
		return nil
	default:
		return errors.ErrStorageInconsistent(ctx, fmt.Errorf("plan(%s) has unexpected status %v", id, state.Status))
	}
}
