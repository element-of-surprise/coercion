package cosmosdb

import (
	"github.com/element-of-surprise/coercion/workflow"
	"github.com/element-of-surprise/coercion/workflow/storage"
	"github.com/google/uuid"
	"github.com/gostdlib/base/context"
)

type recovery struct {
	reader interface {
		Search(context.Context, storage.Filters) (chan storage.Stream[storage.ListResult], error)
		readHeader(context.Context, uuid.UUID) (*workflow.Plan, error)
	}
	updater storage.PlanSearchRepairer
}

// Recovery implements storage.Recovery. There is a case where when we write our search entries
// an update could be missed because writing the object and the search entry is not atomic.
// The service could die between these operations. This method is used to recover from that case.
func (r recovery) Recovery(ctx context.Context) error {
	// Either nonterminal status can be left in search after the primary document reached a final state.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := r.reader.Search(ctx, storage.Filters{ByStatus: []workflow.Status{workflow.NotStarted, workflow.Running}})
	if err != nil {
		return err
	}
	for entry := range stream {
		if entry.Err != nil {
			return entry.Err
		}
		p, err := r.reader.readHeader(ctx, entry.Result.ID)
		if err != nil {
			return err
		}
		if searchMatchesPlan(entry.Result, p) {
			continue
		}
		if err := r.updater.RepairPlanSearch(ctx, p); err != nil {
			return err
		}
	}
	return nil
}

func searchMatchesPlan(entry storage.ListResult, p *workflow.Plan) bool {
	s := p.State.Get()
	return entry.GroupID == p.GroupID && entry.Name == p.Name && entry.Descr == p.Descr &&
		entry.SubmitTime.Equal(p.SubmitTime) && entry.State.Status == s.Status &&
		entry.State.Start.Equal(s.Start) && entry.State.End.Equal(s.End)
}
