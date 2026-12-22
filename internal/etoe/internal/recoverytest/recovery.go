package recoverytest

import (
	"context"
	"flag"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	workstream "github.com/element-of-surprise/coercion"
	"github.com/element-of-surprise/coercion/plugins/registry"
	"github.com/element-of-surprise/coercion/workflow"
	"github.com/element-of-surprise/coercion/workflow/storage"
	"github.com/element-of-surprise/coercion/workflow/storage/sqlite"
	"github.com/element-of-surprise/coercion/workflow/utils/walk"
	"github.com/google/uuid"
)

const (
	childPlan = "WORKSTREAM_TEST_RECOVERY_PLAN"
	childRoot = "WORKSTREAM_TEST_RECOVERY_ROOT"
)

func ChildArgs(t *testing.T) (uuid.UUID, string) {
	t.Helper()
	value := os.Getenv(childPlan)
	if value == "" {
		return uuid.Nil, ""
	}
	id, err := uuid.Parse(value)
	if err != nil || id == uuid.Nil {
		t.Fatalf("invalid recovery subprocess plan ID %q: %v", value, err)
	}
	return id, os.Getenv(childRoot)
}

func OpenSQLite(t *testing.T, ctx context.Context, root string, reg *registry.Register) storage.Vault {
	t.Helper()
	vault, err := sqlite.New(ctx, root, reg)
	if err != nil {
		t.Fatalf("open recovery test SQLite vault: %v", err)
	}
	t.Cleanup(func() {
		if err := vault.Close(context.Background()); err != nil {
			t.Errorf("close recovery test SQLite vault: %v", err)
		}
	})
	return vault
}

func RunChild(t *testing.T, ctx context.Context, vault storage.Vault, reg *registry.Register, id uuid.UUID) {
	t.Helper()
	ws, err := workstream.New(ctx, reg, vault, workstream.WithNoRecovery())
	if err != nil {
		t.Fatalf("create recovery subprocess workstream: %v", err)
	}
	if err := ws.Start(ctx, id); err != nil {
		t.Fatalf("start plan in recovery subprocess: %v", err)
	}
	plan, err := ws.Wait(ctx, id)
	if err != nil {
		t.Fatalf("wait for plan in recovery subprocess: %v", err)
	}
	t.Fatalf("plan reached %s before the recovery subprocess was killed", plan.GetState().Status)
}

// Crash waits for the long action's Running state to reach storage before killing the executor.
func Crash(t *testing.T, vault storage.Vault, root string, id uuid.UUID) time.Time {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	binary, err := os.Executable()
	if err != nil {
		t.Fatalf("find recovery test binary: %v", err)
	}
	args := []string{"-test.run=^TestStorageRecovery$"}
	flag.Visit(func(f *flag.Flag) {
		if !strings.HasPrefix(f.Name, "test.") {
			args = append(args, "-"+f.Name+"="+f.Value.String())
		}
	})
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = append(os.Environ(), childPlan+"="+id.String(), childRoot+"="+root)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start recovery subprocess: %v", err)
	}
	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()
	start := waitForAction(t, ctx, vault, id, time.Time{}, done)
	if err := cmd.Process.Kill(); err != nil {
		cancel()
		<-done
		t.Fatalf("kill recovery subprocess: %v (subprocess result: %v)", err, waitErr)
	}
	<-done
	return start
}

func WaitForRestart(t *testing.T, vault storage.Vault, id uuid.UUID, start time.Time) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// Workstream.Wait can resume an abandoned plan itself; check startup recovery before calling it.
	waitForAction(t, ctx, vault, id, start, nil)
}

func waitForAction(t *testing.T, ctx context.Context, vault storage.Vault, id uuid.UUID, after time.Time, childDone <-chan struct{}) time.Time {
	t.Helper()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		p, err := vault.Read(ctx, id)
		if err != nil {
			t.Fatalf("read recovery plan %s: %v", id, err)
		}
		for item := range walk.Plan(p) {
			if item.Value.Type() != workflow.OTAction || item.Action().Name != "long-action" {
				continue
			}
			state := item.Action().GetState()
			running := p.GetState().Status == workflow.Running && state.Status == workflow.Running
			restartedAndCompleted := !after.IsZero() && state.Status == workflow.Completed
			if state.Start.After(after) && (running || restartedAndCompleted) {
				return state.Start
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for long action in recovery plan %s to start after %v: %v", id, after, ctx.Err())
		case <-childDone:
			t.Fatal("recovery subprocess exited before its checkpoint was observed")
		case <-ticker.C:
		}
	}
}
