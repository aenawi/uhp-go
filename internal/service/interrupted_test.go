package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

// crashedMidRun starts a task that never finishes on one service and returns
// that task together with a second service over the same store and workspace:
// the process that comes up after the first one died. The first service's run
// is still blocked when this returns, which is the point — as far as the store
// is concerned, the task is in_progress and nobody is running it.
//
// The release function lets the abandoned run end once the test is done with
// it, so it does not outlive the test.
func crashedMidRun(t *testing.T, root string, store *bool) (*TaskService, string, string) {
	t.Helper()
	shared := newMemStore()
	var opts []Option
	if root != "" {
		opts = append(opts, WithWorkspace(root))
	}
	adapter := newStubbornAdapter()
	before := NewTaskService(newRegistryWith(adapter), shared, testLogger(), opts...)
	task, run, err := before.StartTask(context.Background(),
		CreateTaskRequest{Input: "a long job", HarnessID: "chrn_stubborn", Store: store})
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	<-adapter.started
	t.Cleanup(func() {
		close(adapter.release)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = run.Wait(ctx)
	})

	after := NewTaskService(newRegistryWith(newStubbornAdapter()), shared, testLogger(), opts...)
	return after, task.ID, task.SessionID
}

// Lifecycle §3 (2026-10-19): a turn the server itself cut short — a restart —
// is reported failed with error.detail.reason "interrupted". Before this the
// task read in_progress for ever, because the only thing that could settle it
// was a supervisor that died with the last process.
func TestATaskTheLastProcessWasRunningIsSettledInterrupted(t *testing.T) {
	root := t.TempDir()
	svc, id, sessionID := crashedMidRun(t, root, nil)
	ctx := context.Background()

	n, err := svc.SettleInterrupted(ctx)
	if err != nil {
		t.Fatalf("SettleInterrupted: %v", err)
	}
	if n != 1 {
		t.Fatalf("settled %d tasks, want 1", n)
	}

	got, err := svc.GetTask(ctx, id)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.Status != uhp.StatusFailed {
		t.Fatalf("status = %q, want failed: a cut turn is neither incomplete (a budget) nor cancelled (a request)", got.Status)
	}
	if got.IncompleteDetails != nil {
		t.Errorf("incomplete_details = %v, want null on a failed response", got.IncompleteDetails)
	}
	if got.Error == nil {
		t.Fatal("error is null on a failed response")
	}
	if got.Error.Type != uhp.ErrorTypeHarness || got.Error.Code != uhp.CodeHarnessError {
		t.Errorf("error = %s/%s, want harness_error/harness_error", got.Error.Type, got.Error.Code)
	}
	if got.Error.Detail["reason"] != uhp.ReasonInterrupted {
		t.Errorf("error.detail.reason = %v, want %q", got.Error.Detail["reason"], uhp.ReasonInterrupted)
	}
	// The session's directory is on disk, untouched by the crash.
	if got.Error.Detail["workspace"] != uhp.WorkspaceKept {
		t.Errorf("error.detail.workspace = %v, want %q", got.Error.Detail["workspace"], uhp.WorkspaceKept)
	}
	if got.Error.Detail["effects_may_repeat"] != true {
		t.Errorf("error.detail.effects_may_repeat = %v, want true: nothing recorded whether a step was in flight",
			got.Error.Detail["effects_may_repeat"])
	}

	sess, err := svc.GetSession(ctx, sessionID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sess.Status != string(uhp.StatusFailed) {
		t.Errorf("session status = %q, want failed: the listing would otherwise say the session is still running", sess.Status)
	}

	turns, err := svc.SessionTurns(ctx, sessionID)
	if err != nil || len(turns) != 1 {
		t.Fatalf("SessionTurns = %v, %v", turns, err)
	}
	if turns[0].CompletedAt == nil {
		t.Error("the settled turn has no completed_at; it ended when it was settled")
	}

	// And it stays settled: running the sweep again finds nothing.
	if n, err := svc.SettleInterrupted(ctx); err != nil || n != 0 {
		t.Errorf("second SettleInterrupted = %d, %v; want 0, nil", n, err)
	}
}

// A cut turn whose working directory is gone says so, because a client
// deciding whether to carry on needs to know it would start from nothing.
func TestAnInterruptedTaskWhoseWorkspaceIsGoneSaysLost(t *testing.T) {
	root := t.TempDir()
	svc, id, sessionID := crashedMidRun(t, root, nil)
	if err := os.RemoveAll(filepath.Join(root, sessionID)); err != nil {
		t.Fatalf("remove the working directory: %v", err)
	}

	if _, err := svc.SettleInterrupted(context.Background()); err != nil {
		t.Fatalf("SettleInterrupted: %v", err)
	}
	got, err := svc.GetTask(context.Background(), id)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.Error.Detail["workspace"] != uhp.WorkspaceLost {
		t.Errorf("error.detail.workspace = %v, want %q", got.Error.Detail["workspace"], uhp.WorkspaceLost)
	}
}

// Without UHP_WORKSPACE there is no per-session directory, so there is nothing
// for `workspace` to describe and it is left out rather than guessed.
func TestAnInterruptedTaskWithNoWorkspaceRootSaysNothingAboutOne(t *testing.T) {
	svc, id, _ := crashedMidRun(t, "", nil)
	if _, err := svc.SettleInterrupted(context.Background()); err != nil {
		t.Fatalf("SettleInterrupted: %v", err)
	}
	got, err := svc.GetTask(context.Background(), id)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if _, said := got.Error.Detail["workspace"]; said {
		t.Errorf("error.detail.workspace = %v, want it absent with no workspace root", got.Error.Detail["workspace"])
	}
	if got.Error.Detail["reason"] != uhp.ReasonInterrupted {
		t.Errorf("error.detail.reason = %v, want %q", got.Error.Detail["reason"], uhp.ReasonInterrupted)
	}
}

// store: false asked for the record to exist only while the run needed it. The
// run is gone, and so is the one delivery it was owed, so the record goes too
// rather than becoming readable for the first time after a crash.
func TestAnInterruptedUnstoredTaskIsDropped(t *testing.T) {
	keep := false
	svc, id, _ := crashedMidRun(t, t.TempDir(), &keep)

	n, err := svc.SettleInterrupted(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("SettleInterrupted = %d, %v; want 1, nil", n, err)
	}
	if _, err := svc.GetTask(context.Background(), id); !errors.Is(err, ErrResponseNotFound) {
		t.Fatalf("GetTask = %v, want ErrResponseNotFound", err)
	}
}

// A task this process is running is not anybody's leftover.
func TestSettleInterruptedLeavesARunningTaskAlone(t *testing.T) {
	adapter := newStubbornAdapter()
	svc := NewTaskService(newRegistryWith(adapter), newMemStore(), testLogger())
	task, run, err := svc.StartTask(context.Background(), CreateTaskRequest{Input: "a", HarnessID: "chrn_stubborn"})
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	<-adapter.started
	defer func() {
		close(adapter.release)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = run.Wait(ctx)
	}()

	if n, err := svc.SettleInterrupted(context.Background()); err != nil || n != 0 {
		t.Fatalf("SettleInterrupted = %d, %v; want 0, nil", n, err)
	}
	got, err := svc.GetTask(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.Status != uhp.StatusInProgress {
		t.Errorf("status = %q, want in_progress: this process is running it", got.Status)
	}
}
