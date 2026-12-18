package execute

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gostdlib/base/concurrency/sync"
	"github.com/gostdlib/base/statemachine"
	"github.com/gostdlib/base/values/chans"
	"github.com/gostdlib/base/values/generics/result"

	"github.com/element-of-surprise/coercion/internal/execute/sm"
	"github.com/element-of-surprise/coercion/workflow"
	"github.com/element-of-surprise/coercion/workflow/context"
	"github.com/element-of-surprise/coercion/workflow/errors"
	"github.com/element-of-surprise/coercion/workflow/storage"
)

func TestCancelStored(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		status     workflow.Status
		missing    bool
		noRecovery bool
		wantErr    error
		wantWrites int
	}{
		{name: "Success: cancel before Start", wantWrites: 1},
		{name: "Success: don't overwrite a completed plan", status: workflow.Completed},
		{name: "Success: don't overwrite a failed plan", status: workflow.Failed},
		{name: "Success: don't overwrite a stopped plan", status: workflow.Stopped},
		{name: "Success: repeated cancellation", status: workflow.Cancelled},
		{name: "Error: no local owner", status: workflow.Running, wantErr: errors.NoLocalRun},
		{name: "Error: recovery disabled", status: workflow.Running, noRecovery: true, wantErr: errors.ErrPermanent},
		{name: "Error: unknown ID", missing: true, wantErr: storage.ErrNotFound},
	} {
		ctx := t.Context()
		p := &workflow.Plan{ID: NewV7()}
		p.State.Set(workflow.State{Status: test.status})
		s := &fakeStore{m: map[uuid.UUID]*workflow.Plan{}}
		if !test.missing {
			s.m[p.ID] = p
		}
		e := &Plans{running: newRunning(), store: s, recovery: !test.noRecovery}
		err := e.Cancel(ctx, p.ID)
		// Callers retry an unowned plan once recovery starts; disabled recovery and a missing ID are permanent.
		if !errors.Is(err, test.wantErr) || s.updateCalls != test.wantWrites {
			t.Errorf("%s(%s): got error %v and %d writes; want %v and %d", t.Name(), test.name, err, s.updateCalls, test.wantErr, test.wantWrites)
		}
	}
}

// gatedUpdate holds a header write after the owner has claimed the ID. It can also lose the acknowledgement.
type gatedUpdate struct {
	*fakeStore
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *gatedUpdate) Read(ctx context.Context, id uuid.UUID) (*workflow.Plan, error) {
	stored, err := s.fakeStore.Read(ctx, id)
	if err != nil {
		return nil, err
	}
	p := &workflow.Plan{ID: id, SubmitTime: stored.SubmitTime}
	p.State.Set(stored.State.Get())
	return p, nil
}

func (s *gatedUpdate) UpdatePlan(ctx context.Context, plan *workflow.Plan) error {
	s.once.Do(func() { close(s.entered) })
	if _, r := chans.Get(ctx, s.release); !r.Closed() {
		return context.Cause(ctx)
	}
	s.m[plan.ID].State.Set(plan.State.Get())
	return s.fakeStore.UpdatePlan(ctx, plan)
}

func callAsync(ctx context.Context, f func() error) *result.Value[struct{}] {
	r := result.New[struct{}]()
	context.Pool(ctx).Default().Submit(ctx, func() { r.Set(struct{}{}, f()) })
	return r
}

func requireClosed(t *testing.T, ctx context.Context, ch <-chan struct{}, what string) {
	t.Helper()
	if _, r := chans.Get(ctx, ch); !r.Closed() {
		t.Fatalf("%s: timed out waiting for %s", t.Name(), what)
	}
}

func TestCancelPrestartRace(t *testing.T) {
	t.Parallel()
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	p := &workflow.Plan{ID: NewV7(), SubmitTime: time.Now()}
	p.State.Set(workflow.State{Status: workflow.NotStarted})
	lostAck := errors.New("terminal write acknowledgement lost")
	s := &gatedUpdate{
		fakeStore: &fakeStore{m: map[uuid.UUID]*workflow.Plan{p.ID: p}, updateErr: lostAck},
		entered:   make(chan struct{}), release: make(chan struct{}),
	}
	release := sync.OnceFunc(func() { close(s.release) })
	defer release()
	e := &Plans{running: newRunning(), store: s}
	caller, cancel := context.WithCancel(ctx)
	defer cancel()
	first := callAsync(ctx, func() error { return e.Cancel(caller, p.ID) })
	requireClosed(t, ctx, s.entered, "pre-start cancellation write")
	cancel()
	if _, err := first.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("%s: caller left with %v, want context cancellation", t.Name(), err)
	}
	joiner := newDoneSignal(ctx)
	second := callAsync(ctx, func() error { return e.Cancel(joiner, p.ID) })
	requireClosed(t, ctx, joiner.called, "second Cancel to join the claim")
	starter := newDoneSignal(ctx)
	start := callAsync(ctx, func() error { return e.Start(starter, p.ID) })
	requireClosed(t, ctx, starter.called, "Start to find the cancellation claim")
	if status := p.State.Get().Status; status != workflow.NotStarted {
		t.Fatalf("%s: before the write completed got %v, want NotStarted", t.Name(), status)
	}
	release()
	if _, err := second.Wait(ctx); !errors.Is(err, lostAck) {
		t.Errorf("%s: joined Cancel returned %v, want the unconfirmed write error", t.Name(), err)
	}
	if _, err := start.Wait(ctx); err != nil {
		t.Fatalf("%s: Start after the terminal write: %v", t.Name(), err)
	}
	if err := e.Cancel(ctx, p.ID); err != nil || s.updateCalls != 1 || p.State.Get().Status != workflow.Cancelled {
		t.Errorf("%s: retry: error %v, %d writes, status %v; want nil, one write, Cancelled", t.Name(), err, s.updateCalls, p.State.Get().Status)
	}
}

func TestCancelRunCompletion(t *testing.T) {
	t.Parallel()
	writeErr := errors.New("terminal write failed")
	for _, test := range []struct {
		name   string
		status workflow.Status
		runErr error
		stored bool
	}{
		{name: "Success: drained and cancelled", status: workflow.Cancelled, stored: true},
		{name: "Success: too late to prevent completion", status: workflow.Completed, stored: true},
		{name: "Success: workflow failure was stored", status: workflow.Failed, runErr: errors.New("plugin failed"), stored: true},
		{name: "Error: final write failed", status: workflow.Running, runErr: writeErr},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
			defer stop()
			p := &workflow.Plan{ID: NewV7(), SubmitTime: time.Now()}
			p.State.Set(workflow.State{Status: workflow.NotStarted})
			s := &gatedUpdate{fakeStore: &fakeStore{m: map[uuid.UUID]*workflow.Plan{p.ID: p}}, entered: make(chan struct{}), release: make(chan struct{})}
			launch := sync.OnceFunc(func() { close(s.release) })
			defer launch()
			requested, finalWrite := make(chan struct{}), make(chan struct{})
			finish := sync.OnceFunc(func() { close(finalWrite) })
			defer finish()
			e := &Plans{running: newRunning(), store: s, states: &sm.States{}, maxSubmit: time.Hour}
			e.addValidators()
			e.runner = func(_ string, req statemachine.Request[sm.Data], _ ...statemachine.Option) (statemachine.Request[sm.Data], error) {
				if _, r := chans.Get(ctx, req.Data.Cancellation.Requested()); !r.Closed() {
					return req, context.Cause(ctx)
				}
				close(requested)
				if _, r := chans.Get(ctx, finalWrite); !r.Closed() {
					return req, context.Cause(ctx)
				}
				p.State.Set(workflow.State{Status: test.status})
				req.Data.TerminalStored = test.stored
				return req, test.runErr
			}
			start := callAsync(ctx, func() error { return e.Start(ctx, p.ID) })
			requireClosed(t, ctx, s.entered, "Start to claim the plan")
			caller, cancel := context.WithCancel(ctx)
			defer cancel()
			starting := newDoneSignal(caller)
			first := callAsync(ctx, func() error { return e.Cancel(starting, p.ID) })
			requireClosed(t, ctx, starting.called, "Cancel to find the undecided Start")
			launch()
			if _, err := start.Wait(ctx); err != nil {
				t.Fatal(err)
			}
			requireClosed(t, ctx, requested, "the running plan to receive cancellation")
			secondCtx := newDoneSignal(ctx)
			second := callAsync(ctx, func() error { return e.Cancel(secondCtx, p.ID) })
			requireClosed(t, ctx, secondCtx.called, "another Cancel to join")
			cancel()
			if _, err := first.Wait(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("%s: first Cancel: %v, want context cancellation before final write", t.Name(), err)
			}
			finish()
			_, err := second.Wait(ctx)
			if (test.stored && err != nil) || (!test.stored && !errors.Is(err, writeErr)) {
				t.Errorf("%s: joined Cancel: %v (terminal stored: %t)", t.Name(), err, test.stored)
			}
		})
	}
}
