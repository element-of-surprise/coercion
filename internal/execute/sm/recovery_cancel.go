package sm

import (
	"github.com/element-of-surprise/coercion/workflow"
	"github.com/gostdlib/base/statemachine"
	"github.com/gostdlib/base/telemetry/log"
)

// This file holds how recovery treats what a cancellation request left stored. The request itself is lost with the
// restart (see Recovery), so only its effects are read: a block it left partial is Cancelled, and the Plan's checks it
// cut short are Cancelled.

// cancelledBlocks reports whether a block of p was left partial by a cancellation request: it is Cancelled. The
// Plan then cannot complete normally, so recovery sets Data.cancelled from it, which PlanDeferredActions and End read
// as a live run does. A failure still wins over it (see selectDeferredBatches).
func cancelledBlocks(p *workflow.Plan) bool {
	for _, b := range p.Blocks {
		if b.State.Get().Status == workflow.Cancelled {
			return true
		}
	}
	return false
}

// unfinishedCancelledBlock returns the Cancelled block whose ending the crash cut short, or nil. A run writes it
// Cancelled, then runs its DeferredChecks, then BlockEnd takes its ContChecks' last result and writes its End. So one
// whose DeferredChecks are left to run, or that has no End, is unfinished, whatever its DeferredChecks' outcome:
// FinishCancelledBlock finishes it from what is stored.
func unfinishedCancelledBlock(p *workflow.Plan) *workflow.Block {
	for _, b := range p.Blocks {
		state := b.State.Get()
		if state.Status != workflow.Cancelled {
			continue
		}
		if state.End.IsZero() || (b.DeferredChecks != nil && b.DeferredChecks.State.Get().Status == workflow.NotStarted) {
			return b
		}
	}
	return nil
}

// isRunning reports whether seq is Running.
func isRunning(seq *workflow.Sequence) bool {
	return seq.State.Get().Status == workflow.Running
}

// guards reports whether ContChecks c are started again to guard draining work: c exists, and its last pass passed
// or was cut by the crash (fixChecks reset it to NotStarted). Failed ContChecks ended their loop, and ContChecks a
// cancellation request cut short are not run again.
func guards(c *workflow.Checks) bool {
	if c == nil {
		return false
	}
	switch c.State.Get().Status {
	case workflow.NotStarted, workflow.Completed:
		return true
	}
	return false
}

// FinishCancelledBlock finishes the recovered Cancelled block in blocks[0] (see unfinishedCancelledBlock), as
// BlockDeferredChecks and BlockEnd would have. DeferredChecks left to run run; ones that completed are not run again,
// and ones that failed keep their failure and fail the block, as BlockDeferredChecks fails it. A failure the block's
// ContChecks stored before the crash fails it too, as BlockEnd fails it: their loop is not started again. Otherwise the
// block stays Cancelled. Its End is written if the crash left it unwritten. BlockEnd itself is not used: for a block
// that stayed Cancelled it would end the run through cancelRun, which a lost request must not do.
//
// The block is then taken off blocks. A failure, the block's or one the Plan already had, sends the Plan to its
// deferred work, whose batches are selected from the outcome. Otherwise the blocks left in blocks run, as Recovery
// queued them, or with none left the Plan goes on as after its last block.
func (s *States) FinishCancelledBlock(req statemachine.Request[Data]) statemachine.Request[Data] {
	h := req.Data.blocks[0]
	req = s.BlockDeferredChecks(req)
	if checksFailed(h.block.ContChecks) {
		s.failBlock(h.block)
		req.Data.err = checksErr(req.Ctx, h.block.ContChecks)
	}
	state := h.block.State.Get()
	if state.End.IsZero() {
		state.End = s.now()
		h.block.State.Set(state)
	}
	if err := s.store.UpdateBlock(req.Ctx, h.block); err != nil {
		log.Fatalf("failed to write Block: %v", err)
	}
	req.Data.blocks = req.Data.blocks[1:]

	switch {
	case req.Data.err != nil || planHasFailed(req.Data.Plan, nil):
		req.Data.blocks = nil
		req.Next = s.PlanDeferredActions
	case len(req.Data.blocks) == 0:
		req.Data.blocks = nil
		req.Next = s.PlanPostChecks
	default:
		req.Next = s.PlanBypassChecks
	}
	return req
}

// blockDeferredState returns the state that finishes the DeferredChecks of the recovered block b.
func (s *States) blockDeferredState(b *workflow.Block) statemachine.State[Data] {
	if b.State.Get().Status == workflow.Cancelled {
		return s.FinishCancelledBlock
	}
	return s.BlockDeferredChecks
}
