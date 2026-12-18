package etoe

import (
	"testing"
	"time"

	workstream "github.com/element-of-surprise/coercion"
	testplugin "github.com/element-of-surprise/coercion/internal/execute/sm/testing/plugins"
	"github.com/element-of-surprise/coercion/plugins"
	"github.com/element-of-surprise/coercion/plugins/registry"
	"github.com/element-of-surprise/coercion/workflow"
	"github.com/element-of-surprise/coercion/workflow/context"
	"github.com/element-of-surprise/coercion/workflow/errors"
	"github.com/element-of-surprise/coercion/workflow/storage/sqlite"
	"github.com/gostdlib/base/concurrency/sync"
	"github.com/gostdlib/base/values/chans"
	"github.com/gostdlib/base/values/generics/result"
)

// The gate lives on the plugin because Start reloads the request from SQLite; request channels are not persisted.
type gatedPlugin struct {
	*testplugin.Plugin
	started        chan struct{}
	release        chan struct{}
	cleanupStarted chan struct{}
	releaseCleanup chan struct{}
}

func (p *gatedPlugin) Execute(ctx context.Context, req any) (any, *plugins.Error) {
	r := req.(testplugin.Req)
	switch r.Arg {
	case "hold":
		r.Started, r.PauseUntil = p.started, p.release
	case "cleanup":
		r.Arg, r.Started, r.PauseUntil = "planid", p.cleanupStarted, p.releaseCleanup
	}
	return p.Plugin.Execute(ctx, r)
}

func TestCancelDrainsAdmittedSequence(t *testing.T) {
	t.Parallel()

	ctx, stop := context.WithTimeout(t.Context(), 15*time.Second)
	defer stop()
	plug := &gatedPlugin{
		Plugin: &testplugin.Plugin{AlwaysRespond: true}, started: make(chan struct{}), release: make(chan struct{}),
		cleanupStarted: make(chan struct{}), releaseCleanup: make(chan struct{}),
	}
	reg := registry.New()
	if err := reg.Register(plug); err != nil {
		t.Fatalf("%s: register plugin: %v", t.Name(), err)
	}
	vault, err := sqlite.New(ctx, "", reg, sqlite.WithInMemory())
	if err != nil {
		t.Fatalf("%s: open SQLite: %v", t.Name(), err)
	}
	defer func() {
		if err := vault.Close(ctx); err != nil {
			t.Errorf("%s: close SQLite: %v", t.Name(), err)
		}
	}()
	ws, err := workstream.New(ctx, reg, vault)
	if err != nil {
		t.Fatalf("%s: create Workstream: %v", t.Name(), err)
	}

	plan := deferredActionsPlan(t, "hold", newDeferBatch("cleanup", workflow.Always, false, "cleanup"))
	action := func(name string) *workflow.Action {
		return &workflow.Action{Name: name, Descr: name, Plugin: testplugin.Name, Req: testplugin.Req{Arg: "planid"}}
	}
	// With one slot, the first sequence owns it until both its held action and its trailing action finish.
	block := plan.Blocks[0]
	first := block.Sequences[0]
	first.Actions = append(first.Actions, action("finish admitted work"))
	block.Sequences = append(block.Sequences, &workflow.Sequence{Name: "queued", Descr: "queued", Actions: []*workflow.Action{action("must not run")}})
	id, err := ws.Submit(ctx, plan)
	if err != nil {
		t.Fatalf("%s: Submit: %v", t.Name(), err)
	}
	if err := ws.Start(ctx, id); err != nil {
		t.Fatalf("%s: Start: %v", t.Name(), err)
	}

	release := sync.OnceFunc(func() { close(plug.release) })
	releaseCleanup := sync.OnceFunc(func() { close(plug.releaseCleanup) })
	defer func() {
		release()
		releaseCleanup()
		// Even on failure, let the run finish before closing its SQLite pool.
		waitCtx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		_, err := ws.Wait(waitCtx, id)
		if err != nil {
			t.Errorf("%s: Wait: %v", t.Name(), err)
		}
	}()
	if _, r := chans.Get(ctx, plug.started); !r.Closed() {
		t.Fatal("first action did not start")
	}
	// The deadline is the behavior under test: a synchronous Cancel cannot succeed while the action is held.
	short, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	err = ws.Cancel(short, id)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%s: Cancel with an action in flight returned %v, want deadline exceeded", t.Name(), err)
	}
	done := result.New[struct{}]()
	context.Pool(ctx).Default().Submit(ctx, func() { done.Set(struct{}{}, ws.Cancel(ctx, id)) })
	release()
	if _, r := chans.Get(ctx, plug.cleanupStarted); !r.Closed() {
		t.Fatal("cleanup did not start")
	}
	if _, _, closed := chans.TryGet(done.Done()); closed {
		t.Fatal("Cancel returned before cleanup finished")
	}
	releaseCleanup()
	if _, err := done.Wait(ctx); err != nil {
		t.Fatalf("%s: Cancel: %v", t.Name(), err)
	}
	// Read directly: Wait would hide a Cancel that returned before the terminal write.
	got, err := ws.Plan(ctx, id)
	if err != nil {
		t.Fatalf("%s: read after Cancel: %v", t.Name(), err)
	}
	if status := got.State.Get().Status; status != workflow.Cancelled {
		t.Errorf("%s: after Cancel got %v, want Cancelled", t.Name(), status)
	}
	admitted, queued := got.Blocks[0].Sequences[0], got.Blocks[0].Sequences[1]
	if status := admitted.State.Get().Status; status != workflow.Completed {
		t.Errorf("%s: admitted sequence is %v, want Completed", t.Name(), status)
	}
	if status, attempts := queued.State.Get().Status, len(queued.Actions[0].Attempts.Get()); status != workflow.NotStarted || attempts != 0 {
		t.Errorf("%s: queued sequence is %v with %d attempts, want NotStarted with none", t.Name(), status, attempts)
	}
	for _, a := range []*workflow.Action{admitted.Actions[1], got.DeferredActions.DeferredBatches[0].Actions[0]} {
		if err := testPlugResp(a, id); err != nil {
			t.Errorf("%s: %v", t.Name(), err)
		}
	}

	calls := plug.Calls.Load()
	restarted, err := workstream.New(ctx, reg, vault)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Cancel(ctx, id); err != nil {
		t.Fatalf("%s: retry after restart: %v", t.Name(), err)
	}
	if n := plug.Calls.Load(); n != calls {
		t.Errorf("%s: retry after restart made %d extra plugin calls", t.Name(), n-calls)
	}
}
