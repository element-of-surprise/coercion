package execute

import (
	"github.com/google/uuid"
	"github.com/gostdlib/base/concurrency/sync"
	"github.com/gostdlib/base/values/chans"
	"github.com/gostdlib/base/values/generics/result"

	"github.com/element-of-surprise/coercion/internal/execute/sm"
	"github.com/element-of-surprise/coercion/workflow/context"
)

// running gives exactly one caller ownership of a Plan ID, including while it decides whether to launch a run.
type running struct {
	claims sync.ShardedMap[uuid.UUID, *claim]
}

type claim struct {
	r            *running
	id           uuid.UUID
	cancel       context.CancelFunc
	cancellation *sm.Cancellation
	done         *result.Value[struct{}]
	decision     *result.Value[decision]
	once         sync.Once
}

type decision struct {
	launched bool
	started  *sm.Started // startup report, only for a recovery
	// join is the result Cancel should wait for. A claim that only inspected storage leaves it nil: try again.
	join *result.Value[struct{}]
}

func newRunning() *running {
	return &running{claims: sync.ShardedMap[uuid.UUID, *claim]{IsEqual: func(a, b *claim) bool { return a == b }}}
}

// claim returns either the new claim or the exact claim this caller lost to.
func (r *running) claim(id uuid.UUID, cancel context.CancelFunc) (c *claim, won bool) {
	c = &claim{r: r, id: id, cancel: cancel, cancellation: sm.NewCancellation(), done: result.New[struct{}](), decision: result.New[decision]()}
	var owner *claim
	r.claims.SetAccept(id, c, func(prev *claim, exists bool) bool {
		owner = prev
		return !exists
	})
	if owner != nil {
		return owner, false
	}
	return c, true
}

func (r *running) wait(id uuid.UUID) (<-chan struct{}, bool) {
	c, ok := r.claims.Get(id)
	if !ok {
		return nil, false
	}
	return c.done.Done(), true
}

func (c *claim) launched(started *sm.Started) {
	c.once.Do(func() { c.decision.Set(decision{launched: true, started: started, join: c.done}, nil) })
}

// release gives up a claim that made no cancellation decision. Cancel must decide again under a fresh claim.
func (c *claim) release() {
	c.finish(decision{}, nil)
}

// complete publishes the result of a run or of cancelling a Plan without a run.
func (c *claim) complete(err error) {
	c.finish(decision{join: c.done}, err)
}

func (c *claim) finish(d decision, err error) {
	c.cancel()
	c.r.claims.CompareAndDelete(c.id, c)
	c.done.Set(struct{}{}, err)
	c.once.Do(func() { c.decision.Set(d, nil) })
}

// await gives a decision already made precedence over a context ending at the same time.
func (c *claim) await(ctx context.Context) (decision, error) {
	if _, r := chans.Get(ctx, c.decision.Done()); !r.Closed() {
		return decision{}, context.Cause(ctx)
	}
	return c.decision.Wait(context.WithoutCancel(ctx))
}

func (c *claim) executing(ctx context.Context) (bool, error) {
	d, err := c.await(ctx)
	if err != nil || !d.launched {
		return false, err
	}
	if d.started != nil {
		if err := d.started.Wait(ctx); err != nil {
			return false, err
		}
	}
	return true, nil
}
