package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/internal/domain"
	"github.com/aenawi/uhp-go/internal/harness"
	"github.com/aenawi/uhp-go/uhp"
)

// The cut turn's script: the harness names its own session, says part of its
// answer, and works on until something stops it.
var cutScript = []harness.RunUpdate{
	{Type: harness.UpdateSessionID, SessionID: "native-1"},
	{Type: harness.UpdateDelta, Delta: "Moved the first three handlers."},
	{Type: waitForStop},
}

// doneScript is every later turn: a word and done.
var doneScript = []harness.RunUpdate{
	{Type: harness.UpdateDelta, Delta: "Finished."},
	{Type: harness.UpdateCompleted},
}

const jobRequest = "Move every payment handler into payments/, one commit per handler."

// userItem is a request's text as the transport stores it.
func userItem(text string) []json.RawMessage {
	item, err := json.Marshal(map[string]any{
		"type": "message", "role": "user",
		"content": []map[string]any{{"type": "input_text", "text": text}},
	})
	if err != nil {
		panic(err)
	}
	return []json.RawMessage{item}
}

// resumeItem is a resume as the transport stores it.
func resumeItem(note string) []json.RawMessage {
	item, err := json.Marshal(map[string]any{"type": "resume", "note": note})
	if err != nil {
		panic(err)
	}
	return []json.RawMessage{item}
}

// resumeReq is a resume of the response id, with the person's note.
func resumeReq(id, note string) CreateTaskRequest {
	return CreateTaskRequest{
		PreviousResponseID: id, HarnessID: "chrn_echo",
		Resume: &Resume{Note: note}, InputItems: resumeItem(note),
	}
}

// eventually polls cond until it holds, failing the test after five seconds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// cutShort runs req on one service until it is mid-turn — the harness has named
// its own session and said part of its answer — and returns the service that
// came up after that one died, over the same store and workspace, having
// settled the turn interrupted at boot, with the cut task as it now reads.
//
// The first service's run is still blocked when this returns, as a crashed
// process's would be from the store's point of view; it is stopped at cleanup.
func cutShort(t *testing.T, root string, a *askingAdapter, req CreateTaskRequest) (*TaskService, *domain.Task) {
	t.Helper()
	ctx := context.Background()
	shared := newMemStore()
	var opts []Option
	if root != "" {
		opts = append(opts, WithWorkspace(root))
	}
	if req.HarnessID == "" {
		req.HarnessID = "chrn_echo"
	}
	before := NewTaskService(newRegistryWith(a), shared, testLogger(), opts...)
	task, r, err := before.StartTask(ctx, req)
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	eventually(t, "the harness to name its session", func() bool {
		sess, err := before.GetSession(ctx, task.SessionID)
		return err == nil && sess.NativeSessionID != ""
	})
	t.Cleanup(func() {
		_ = a.Cancel(ctx, task.ID)
		wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_ = r.Wait(wctx)
	})

	after := NewTaskService(newRegistryWith(a), shared, testLogger(), opts...)
	if _, err := after.SettleInterrupted(ctx); err != nil {
		t.Fatalf("SettleInterrupted: %v", err)
	}
	cut, err := after.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if !cut.Interrupted() {
		t.Fatalf("the cut task reads %s %+v, not interrupted", cut.Status, cut.Error)
	}
	return after, cut
}

// Tasks §3.3: a resume runs as a continuation of the session, on the base's own
// resume, and the harness is told in the server's words that the turn was cut
// off — what survived, that the last step may have happened — then the request
// it was working on, and the person's note as their words. A resume is
// single-use: the second is 409 resume_not_pending, resumed.
func TestAnInterruptedTurnIsResumedInItsOwnSession(t *testing.T) {
	root := t.TempDir()
	a := newAskingAdapter(cutScript, doneScript)
	svc, cut := cutShort(t, root, a, CreateTaskRequest{Input: jobRequest, InputItems: userItem(jobRequest)})

	got, _ := run(t, svc, resumeReq(cut.ID, "skip the slow tests"))

	if got.Status != uhp.StatusCompleted {
		t.Fatalf("resumed task = %s %+v, want completed", got.Status, got.Error)
	}
	if got.SessionID != cut.SessionID {
		t.Errorf("session = %s, want the cut turn's %s: a resume continues the session", got.SessionID, cut.SessionID)
	}
	if got.PreviousResponseID == nil || *got.PreviousResponseID != cut.ID {
		t.Errorf("previous_response_id = %v, want %s", got.PreviousResponseID, cut.ID)
	}
	if len(got.InputItems) != 1 || !isResumeItems(got.InputItems) {
		t.Errorf("input_items = %s, want the resume as it was sent", got.InputItems)
	}

	resumed := a.request(t, 1)
	if resumed.NativeSessionID != "native-1" {
		t.Errorf("native session = %q, want native-1: the base's own resume carries the conversation",
			resumed.NativeSessionID)
	}
	for _, want := range []string{
		"cut off before it finished",
		"as you left them",
		"may or may not have finished",
		"do not start the work again",
		"The request you were working on:\n" + jobRequest,
		"The person adds:\nskip the slow tests",
	} {
		if !strings.Contains(resumed.Input, want) {
			t.Errorf("the harness was not told %q; it was given:\n%s", want, resumed.Input)
		}
	}
	// The person's words come last, after everything the server said.
	if !strings.HasSuffix(resumed.Input, "skip the slow tests") {
		t.Errorf("the note is not the last thing the harness reads:\n%s", resumed.Input)
	}

	after, err := svc.GetTask(context.Background(), cut.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if after.ResumeState != domain.ResumeResumed {
		t.Errorf("the cut task's resume state = %q, want %q", after.ResumeState, domain.ResumeResumed)
	}
	if after.Status != uhp.StatusFailed {
		t.Errorf("the cut task now reads %s: Lifecycle §3 forbids leaving a terminal state", after.Status)
	}

	_, _, err = svc.StartTask(context.Background(), resumeReq(cut.ID, "again"))
	var refused *ResumeNotPendingError
	if !errors.As(err, &refused) || refused.State != domain.ResumeResumed || refused.ResponseID != cut.ID {
		t.Fatalf("a second resume = %v, want resume_not_pending (resumed)", err)
	}
}

// A response nothing cut short has nothing to resume (409, not_interrupted),
// and the refusal starts nothing and changes nothing.
func TestAResumeOfATurnThatWasNotInterruptedIsRefused(t *testing.T) {
	a := newAskingAdapter(doneScript)
	svc := NewTaskService(newRegistryWith(a), newMemStore(), testLogger())
	first, _ := run(t, svc, CreateTaskRequest{Input: "hello", InputItems: userItem("hello")})

	_, _, err := svc.StartTask(context.Background(), resumeReq(first.ID, ""))
	var refused *ResumeNotPendingError
	if !errors.As(err, &refused) || refused.State != resumeNotInterrupted {
		t.Fatalf("resume of a completed task = %v, want resume_not_pending (not_interrupted)", err)
	}
	turns, err := svc.SessionTurns(context.Background(), first.SessionID)
	if err != nil || len(turns) != 1 {
		t.Fatalf("the session has %d turns (%v); a refused resume must start none", len(turns), err)
	}
	again, err := svc.GetTask(context.Background(), first.ID)
	if err != nil || again.Status != uhp.StatusCompleted || again.ResumeState != "" {
		t.Fatalf("the named response changed: %s %q %v", again.Status, again.ResumeState, err)
	}
}

// §3.3: any other input chained on an interrupted response is a normal task.
// It runs without the resume words, and leaves the cut turn behind: a resume
// after it is refused, passed_over.
func TestAnyOtherTaskPassesTheInterruptedTurnOver(t *testing.T) {
	a := newAskingAdapter(cutScript, doneScript)
	svc, cut := cutShort(t, "", a, CreateTaskRequest{Input: jobRequest, InputItems: userItem(jobRequest)})

	got, _ := run(t, svc, CreateTaskRequest{
		Input: "never mind that, list the handlers", InputItems: userItem("never mind that, list the handlers"),
		PreviousResponseID: cut.ID,
	})
	if got.Status != uhp.StatusCompleted {
		t.Fatalf("follow-up = %s %+v", got.Status, got.Error)
	}
	if in := a.request(t, 1).Input; strings.Contains(in, "cut off") {
		t.Errorf("a plain follow-up was given the resume words:\n%s", in)
	}

	cutNow, err := svc.GetTask(context.Background(), cut.ID)
	if err != nil || cutNow.ResumeState != domain.ResumePassedOver {
		t.Fatalf("cut task resume state = %q (%v), want passed_over", cutNow.ResumeState, err)
	}
	_, _, err = svc.StartTask(context.Background(), resumeReq(cut.ID, ""))
	var refused *ResumeNotPendingError
	if !errors.As(err, &refused) || refused.State != domain.ResumePassedOver {
		t.Fatalf("resume after a follow-up = %v, want resume_not_pending (passed_over)", err)
	}
}

// A resume that never started — the CLI would not run — resumed nothing, so the
// turn can still be resumed, as a question still stands after an answer that
// failed to start.
func TestAResumeThatFailedToStartLeavesTheTurnResumable(t *testing.T) {
	a := newAskingAdapter(cutScript, doneScript)
	a.failStart = map[int]bool{1: true}
	svc, cut := cutShort(t, "", a, CreateTaskRequest{Input: jobRequest, InputItems: userItem(jobRequest)})

	if _, _, err := svc.StartTask(context.Background(), resumeReq(cut.ID, "")); err == nil {
		t.Fatal("the resume started although the adapter refused it")
	}
	got, _ := run(t, svc, resumeReq(cut.ID, "second try"))
	if got.Status != uhp.StatusCompleted {
		t.Fatalf("the retried resume = %s %+v, want completed", got.Status, got.Error)
	}
}

// A resume sent with `store: false` is deleted when it ends. The turn it resumed
// must not come back to life with it, or it could be resumed twice.
func TestATurnResumedByAnUnstoredTaskStaysResumed(t *testing.T) {
	a := newAskingAdapter(cutScript, doneScript)
	svc, cut := cutShort(t, "", a, CreateTaskRequest{Input: jobRequest, InputItems: userItem(jobRequest)})

	req := resumeReq(cut.ID, "")
	no := false
	req.Store = &no
	task, r, err := svc.StartTask(context.Background(), req)
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	collect(t, r)
	if _, err := svc.GetTask(context.Background(), task.ID); !errors.Is(err, ErrResponseNotFound) {
		t.Fatalf("the unstored resume is still readable: %v", err)
	}
	_, _, err = svc.StartTask(context.Background(), resumeReq(cut.ID, ""))
	var refused *ResumeNotPendingError
	if !errors.As(err, &refused) || refused.State != domain.ResumeResumed {
		t.Fatalf("a resume after the unstored one = %v, want resume_not_pending (resumed)", err)
	}
}

// A job cut short twice: the resume of the resume is reminded of the request
// the job began with, not of the resume, which asked nothing of its own.
func TestAResumeOfAResumeRepeatsTheOriginalRequest(t *testing.T) {
	a := newAskingAdapter(cutScript)
	svc, cut := cutShort(t, "", a, CreateTaskRequest{Input: jobRequest, InputItems: userItem(jobRequest)})

	// The resume is cut short too: a second process takes over from this one.
	task, r, err := svc.StartTask(context.Background(), resumeReq(cut.ID, "first note"))
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	eventually(t, "the resumed run to speak", func() bool {
		got, err := svc.GetTask(context.Background(), task.ID)
		return err == nil && got.Text() != ""
	})
	t.Cleanup(func() {
		_ = a.Cancel(context.Background(), task.ID)
		_ = r.Wait(context.Background())
	})
	third := NewTaskService(newRegistryWith(a), svc.store, testLogger())
	if _, err := third.SettleInterrupted(context.Background()); err != nil {
		t.Fatalf("SettleInterrupted: %v", err)
	}
	a.mu.Lock()
	a.scripts = append(a.scripts, doneScript)
	a.mu.Unlock()

	got, _ := run(t, third, resumeReq(task.ID, "second note"))
	if got.Status != uhp.StatusCompleted {
		t.Fatalf("second resume = %s %+v", got.Status, got.Error)
	}
	in := a.request(t, 2).Input
	if !strings.Contains(in, "The request you were working on:\n"+jobRequest) {
		t.Errorf("the second resume was not reminded of the job's request:\n%s", in)
	}
	if strings.Contains(in, "first note") {
		t.Errorf("the second resume repeated the first resume's note as the request:\n%s", in)
	}
}

// §3.3: a resume whose workspace is lost is accepted, and the harness is told
// the files are gone and it has the conversation alone.
func TestAResumeWithALostWorkspaceIsAcceptedAndSaysSo(t *testing.T) {
	root := t.TempDir()
	a := newAskingAdapter(cutScript, doneScript)
	shared := newMemStore()
	before := NewTaskService(newRegistryWith(a), shared, testLogger(), WithWorkspace(root))
	task, r, err := before.StartTask(context.Background(),
		CreateTaskRequest{Input: jobRequest, InputItems: userItem(jobRequest), HarnessID: "chrn_echo"})
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	eventually(t, "the harness to speak", func() bool {
		got, err := before.GetTask(context.Background(), task.ID)
		return err == nil && got.Text() != ""
	})
	t.Cleanup(func() {
		_ = a.Cancel(context.Background(), task.ID)
		_ = r.Wait(context.Background())
	})
	if err := os.RemoveAll(filepath.Join(root, task.SessionID)); err != nil {
		t.Fatalf("remove the working directory: %v", err)
	}
	after := NewTaskService(newRegistryWith(a), shared, testLogger(), WithWorkspace(root))
	if _, err := after.SettleInterrupted(context.Background()); err != nil {
		t.Fatalf("SettleInterrupted: %v", err)
	}

	got, _ := run(t, after, resumeReq(task.ID, ""))
	if got.Status != uhp.StatusCompleted {
		t.Fatalf("resume of a lost workspace = %s %+v, want completed", got.Status, got.Error)
	}
	in := a.request(t, 1).Input
	if !strings.Contains(in, "did not survive") || strings.Contains(in, "as you left them") {
		t.Errorf("the harness was not told its files are gone:\n%s", in)
	}
}

// An interrupted turn that a later task ran after, before this server recorded
// what became of one, was passed over all the same.
func TestATurnRunPastBeforeThisServerKeptARecordIsPassedOver(t *testing.T) {
	a := newAskingAdapter(cutScript, doneScript)
	svc, cut := cutShort(t, "", a, CreateTaskRequest{Input: jobRequest, InputItems: userItem(jobRequest)})
	run(t, svc, CreateTaskRequest{Input: "next", InputItems: userItem("next"), PreviousResponseID: cut.ID})

	// As a record written before ResumeState existed reads.
	old, err := svc.GetTask(context.Background(), cut.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	old.ResumeState = ""
	if err := svc.store.UpdateTask(context.Background(), old); err != nil {
		t.Fatalf("UpdateTask: %v", err)
	}
	_, _, err = svc.StartTask(context.Background(), resumeReq(cut.ID, ""))
	var refused *ResumeNotPendingError
	if !errors.As(err, &refused) || refused.State != domain.ResumePassedOver {
		t.Fatalf("resume = %v, want resume_not_pending (passed_over)", err)
	}
}

// §3.3: a retry of a resume that carries the same Idempotency-Key is answered
// with the first resume's task, not refused as a second resume and not run
// twice.
func TestAResumeRetriedWithItsKeyIsTheFirstResume(t *testing.T) {
	a := newAskingAdapter(cutScript, doneScript)
	svc, cut := cutShort(t, "", a, CreateTaskRequest{Input: jobRequest, InputItems: userItem(jobRequest)})

	req := resumeReq(cut.ID, "")
	req.IdempotencyKey = "resume-" + cut.ID
	first, _ := run(t, svc, req)
	again, r, err := svc.StartTask(context.Background(), req)
	if err != nil {
		t.Fatalf("the retry was refused: %v", err)
	}
	collect(t, r)
	if again.ID != first.ID {
		t.Errorf("the retry started %s, want the first resume %s", again.ID, first.ID)
	}
	a.mu.Lock()
	runs := len(a.runs)
	a.mu.Unlock()
	if runs != 2 {
		t.Errorf("the harness ran %d times, want 2: the cut turn and one resume", runs)
	}
}

// The service refuses a resume naming no response, so no caller can start a
// session with one, whatever the transport does first.
func TestAResumeNamingNoResponseIsRefused(t *testing.T) {
	svc := NewTaskService(newRegistryWith(newAskingAdapter(doneScript)), newMemStore(), testLogger())
	req := resumeReq("", "")
	_, _, err := svc.StartTask(context.Background(), req)
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("resume with no previous_response_id = %v, want ErrInvalidInput", err)
	}
}

// What the harness is reminded of is the text the person sent, in any of the
// shapes the transport accepts, and never more than a bounded amount of it.
func TestTheCutRequestIsThePersonsTextBounded(t *testing.T) {
	items := []json.RawMessage{
		json.RawMessage(`{"type":"message","role":"user","content":"as a string"}`),
		json.RawMessage(`{"type":"message","role":"user","content":[{"type":"input_text","text":"as a part"},{"type":"input_file","file_id":"file_1"}]}`),
		json.RawMessage(`{"type":"input_text","text":"bare"}`),
		json.RawMessage(`{"type":"input_file","file_id":"file_2"}`),
	}
	if got := itemsText(items); got != "as a string\nas a part\nbare" {
		t.Errorf("itemsText = %q", got)
	}
	long := strings.Repeat("é", resumeRequestMax+10)
	clipped := clip(long, resumeRequestMax)
	if !strings.HasSuffix(clipped, " […]") || len([]rune(clipped)) != resumeRequestMax+4 {
		t.Errorf("clip kept %d characters, ending %q", len([]rune(clipped)), clipped[len(clipped)-8:])
	}
	if clip("short", resumeRequestMax) != "short" {
		t.Error("clip changed a request under the bound")
	}
}

// The resume words follow what the interruption says it left: nothing about a
// working directory when it says nothing, and no warning about a repeated step
// when it says none was in flight.
func TestTheResumeWordsFollowTheInterruptedDetail(t *testing.T) {
	cut := &domain.Task{Response: uhp.Response{Status: uhp.StatusFailed, Error: &uhp.Error{
		Detail: map[string]any{"reason": "interrupted", "effects_may_repeat": false},
	}}}
	got := resumePrompt(cut, "", "")
	if strings.Contains(got, "working directory are") || strings.Contains(got, "may or may not have finished") {
		t.Errorf("said more than the detail did:\n%s", got)
	}
	if strings.Contains(got, "The person adds") || strings.Contains(got, "The request you were") {
		t.Errorf("named a note or a request it was not given:\n%s", got)
	}
}
