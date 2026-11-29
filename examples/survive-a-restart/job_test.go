package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

// fast is the tuning every test runs with: no client retries of its own and
// short waits, so a server that is down for three requests is down for three
// requests, and a test takes milliseconds.
func fast(c *uhp.Client, j *job) {
	c.MaxRetries = -1
	c.RetryBase = time.Millisecond
	if j != nil {
		j.pollEvery = time.Millisecond
	}
}

// result is one run of the program.
type result struct {
	code      int
	out, note string
	statePath string
}

func (r result) state(t *testing.T) *state {
	t.Helper()
	st, err := loadState(r.statePath)
	if err != nil {
		t.Fatalf("read the state: %v", err)
	}
	return st
}

// runIn runs the program against the fake, with its state in dir.
func runIn(ctx context.Context, t *testing.T, f *fakeServer, dir string, args ...string) result {
	t.Helper()
	statePath := filepath.Join(dir, "job.json")
	var out, note bytes.Buffer
	code := runWith(ctx, append([]string{"--state", statePath}, args...), &out, &note, f.env, fast)
	return result{code: code, out: out.String(), note: note.String(), statePath: statePath}
}

func mustContain(t *testing.T, what, got string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("%s does not say %q:\n%s", what, want, got)
		}
	}
}

// The job: the server dies in the middle of the first turn, is down for a
// while, and comes back reporting the turn interrupted. The program waits for
// it, resumes the turn in the same session with its note and the job's own
// model and instructions, under a key derived from the cut turn, and follows
// the resume to the end.
func TestAJobCutShortByACrashIsResumedInItsSession(t *testing.T) {
	f := newFakeServer(t,
		fakeTurn{text: "Moved three handlers. ", end: "crash", down: 3},
		fakeTurn{text: "Moved the other two. Done.", usage: &uhp.Usage{InputTokens: 10, OutputTokens: 5, CacheReadTokens: 900}},
	)
	dir := t.TempDir()
	instructions := filepath.Join(dir, "instructions.md")
	if err := os.WriteFile(instructions, []byte("Commit after each handler."), 0o600); err != nil {
		t.Fatal(err)
	}
	r := runIn(context.Background(), t, f, dir, "--harness", "pi", "--model", "m1",
		"--instructions-file", instructions, "Move every handler into handlers/.")

	if r.code != exitDone {
		t.Fatalf("exit %d, want %d\nout:\n%s\nnote:\n%s", r.code, exitDone, r.out, r.note)
	}
	if r.out != "Moved three handlers. \nMoved the other two. Done.\n" {
		t.Errorf("out = %q: each turn's words once, in order", r.out)
	}
	mustContain(t, "the notes", r.note,
		"started resp_1 in session sess_1",
		"lost the stream of resp_1",
		"waiting up to",
		"the server is back",
		"resp_1 was cut short by the server: its files are as it left them; the step it was on may run again",
		"resuming it in session sess_1 (resume 1 of at most 5)",
		"resumed the job as resp_2 in session sess_1",
		"the job is done: 2 turns in session sess_1, resumed once",
		"1  resp_1  cut short by the server, then resumed",
		"2  resp_2  completed",
		"the session's files: progress-1.md, progress-2.md",
		"tokens: 10 in, 900 read from the prompt cache, 0 written to it, 5 out (1 of 2 turns",
	)

	posts := f.postsSnapshot()
	if len(posts) != 2 {
		t.Fatalf("%d turns were sent, want 2", len(posts))
	}
	st := r.state(t)
	resume := posts[1]
	if resume.key != "survive-a-restart/"+st.Job+"/resume/resp_1" {
		t.Errorf("resume key = %q", resume.key)
	}
	wantInput := []any{map[string]any{"type": "resume", "note": defaultNote}}
	if !reflect.DeepEqual(resume.body["input"], wantInput) {
		t.Errorf("resume input = %v, want %v", resume.body["input"], wantInput)
	}
	if resume.body["previous_response_id"] != "resp_1" || resume.body["model"] != "m1" ||
		resume.body["instructions"] != "Commit after each handler." ||
		resume.body["metadata"].(map[string]any)["harness_id"] != "pi" {
		t.Errorf("resume body = %v: chained on the cut turn, with the job's model, instructions and harness", resume.body)
	}
	if posts[0].key != st.startKey() || posts[0].body["input"] != "Move every handler into handlers/." {
		t.Errorf("start = %q %v", posts[0].key, posts[0].body)
	}
	if !reflect.DeepEqual(st.Turns, []string{"resp_1", "resp_2"}) || st.Resumes != 1 || !st.Done || st.Session != "sess_1" {
		t.Errorf("state = %+v", st)
	}
}

// uhpd drains as it stops: the stream gets the turn's interrupted ending
// before the connection closes, and the server is gone for a while after it.
func TestAJobCutShortByADrainIsResumed(t *testing.T) {
	f := newFakeServer(t, fakeTurn{text: "Halfway.", end: "drain", down: 2}, fakeTurn{text: "Done."})
	r := runIn(context.Background(), t, f, t.TempDir(), "--harness", "pi", "the job")
	if r.code != exitDone {
		t.Fatalf("exit %d\n%s", r.code, r.note)
	}
	if strings.Contains(r.note, "lost the stream") {
		t.Errorf("a drained stream ended with the turn's ending, not a lost connection:\n%s", r.note)
	}
	mustContain(t, "the notes", r.note, "resp_1 was cut short by the server", "the server is back", "resumed once")
}

// This program can be stopped and started again too: run with no job, it picks
// up the one in its state file and follows the turn it was following.
func TestTheProgramPicksUpTheJobItWasFollowing(t *testing.T) {
	f := newFakeServer(t)
	f.seed(uhp.Response{ID: "resp_1", Status: uhp.StatusInProgress, Output: []uhp.OutputItem{message("resp_1", "Still going.")}},
		fakeTurn{end: "running", polls: 2})
	dir := t.TempDir()
	st := &state{Job: "job1", Harness: "pi", Task: "the job", Note: defaultNote, Session: "sess_1",
		Turns: []string{"resp_1"}, path: filepath.Join(dir, "job.json")}
	if err := st.save(); err != nil {
		t.Fatal(err)
	}

	r := runIn(context.Background(), t, f, dir)
	if r.code != exitDone {
		t.Fatalf("exit %d\n%s", r.code, r.note)
	}
	mustContain(t, "the notes", r.note, "picking up job job1", "following resp_1", "never resumed")
	if r.out != "Still going.\n" {
		t.Errorf("out = %q, want the turn's text once", r.out)
	}
	if posts := f.postsSnapshot(); len(posts) != 0 {
		t.Errorf("picking a job up sent %d turns; it should only read", len(posts))
	}
}

// A job the server cut short while this program was stopped is resumed when it
// is picked up, under the same key a run that never stopped would have used.
func TestAJobCutWhileThisProgramWasStoppedIsResumedOnPickUp(t *testing.T) {
	f := newFakeServer(t, fakeTurn{text: "Done."})
	f.seed(interruptedResponse("resp_1", "Halfway."), fakeTurn{})
	dir := t.TempDir()
	st := &state{Job: "job1", Harness: "pi", Task: "the job", Note: "old note", Session: "sess_1",
		Turns: []string{"resp_1"}, path: filepath.Join(dir, "job.json")}
	if err := st.save(); err != nil {
		t.Fatal(err)
	}

	r := runIn(context.Background(), t, f, dir, "--note", "skip the docs")
	if r.code != exitDone {
		t.Fatalf("exit %d\n%s", r.code, r.note)
	}
	posts := f.postsSnapshot()
	if len(posts) != 1 || posts[0].key != "survive-a-restart/job1/resume/resp_1" {
		t.Fatalf("posts = %+v", posts)
	}
	if note := posts[0].body["input"].([]any)[0].(map[string]any)["note"]; note != "skip the docs" {
		t.Errorf("note = %v: the note is the person's to change between runs", note)
	}
}

// A resume an earlier run sent, and did not hear back from before the server
// restarted and forgot its key, is the job's own: the program follows the turn
// it started rather than give up. A resume that never started sits between
// them in the session, a record of a CLI that would not run, and is passed by.
func TestAResumeAnEarlierRunSentIsFollowed(t *testing.T) {
	f := newFakeServer(t)
	f.seed(interruptedResponse("resp_1", "Halfway."), fakeTurn{})
	f.seed(uhp.Response{ID: "resp_2", Status: uhp.StatusFailed, Error: &uhp.Error{Type: uhp.ErrorTypeServerError,
		Code: "adapter_start_failed", Message: "start pi: executable file not found"}}, fakeTurn{})
	f.seed(uhp.Response{ID: "resp_3", Status: uhp.StatusCompleted, Output: []uhp.OutputItem{message("resp_3", "Done.")}}, fakeTurn{})
	f.resumed["resp_1"] = true
	dir := t.TempDir()
	st := &state{Job: "job1", Harness: "pi", Task: "the job", Note: defaultNote, Session: "sess_1",
		Turns: []string{"resp_1"}, path: filepath.Join(dir, "job.json")}
	if err := st.save(); err != nil {
		t.Fatal(err)
	}

	r := runIn(context.Background(), t, f, dir)
	if r.code != exitDone {
		t.Fatalf("exit %d\n%s", r.code, r.note)
	}
	mustContain(t, "the notes", r.note, "resp_1 was resumed already, by resp_3; following that")
	if got := r.state(t); !reflect.DeepEqual(got.Turns, []string{"resp_1", "resp_3"}) || got.Resumes != 1 {
		t.Errorf("state = %+v", got)
	}
}

// The note is the person's to set, and a pick-up that gives none keeps the one
// the job was started with rather than the built-in one.
func TestTheJobsNoteOutlivesAPickUp(t *testing.T) {
	f := newFakeServer(t, fakeTurn{text: "Done."})
	f.seed(interruptedResponse("resp_1", "Halfway."), fakeTurn{})
	dir := t.TempDir()
	st := &state{Job: "job1", Harness: "pi", Task: "the job", Note: "skip the slow tests", Session: "sess_1",
		Turns: []string{"resp_1"}, path: filepath.Join(dir, "job.json")}
	if err := st.save(); err != nil {
		t.Fatal(err)
	}
	r := runIn(context.Background(), t, f, dir)
	if r.code != exitDone {
		t.Fatalf("exit %d\n%s", r.code, r.note)
	}
	posts := f.postsSnapshot()
	if note := posts[0].body["input"].([]any)[0].(map[string]any)["note"]; note != "skip the slow tests" {
		t.Errorf("note = %v, want the job's own", note)
	}
	if got := r.state(t); got.Note != "skip the slow tests" {
		t.Errorf("saved note = %q", got.Note)
	}
}

// A server too busy to start the resume says so with a 503. That is the server
// not answering the request yet, not a refusal of it: the resume is sent again
// under its key, and the job carries on.
func TestAResumeTheServerIsTooBusyForIsSentAgain(t *testing.T) {
	f := newFakeServer(t, fakeTurn{text: "One.", end: "crash", down: 1}, fakeTurn{text: "Two."})
	f.busy = 0
	r := runWithBusyResume(t, f)
	if r.code != exitDone {
		t.Fatalf("exit %d\n%s", r.code, r.note)
	}
	posts := f.postsSnapshot()
	if len(posts) != 3 || posts[1].key != posts[2].key || !strings.Contains(posts[1].key, "/resume/resp_1") {
		t.Fatalf("posts = %+v; want the start, the refused resume and the same resume again", posts)
	}
	mustContain(t, "the notes", r.note, "the turn was not started", "server_busy")
}

// runWithBusyResume runs a new job against a server that refuses the first
// resume 503: the first turn has to have been started before busy is set.
func runWithBusyResume(t *testing.T, f *fakeServer) result {
	t.Helper()
	dir := t.TempDir()
	statePath := filepath.Join(dir, "job.json")
	var out, note bytes.Buffer
	code := runWith(context.Background(), []string{"--state", statePath, "--harness", "pi", "the job"},
		&out, &note, f.env, func(c *uhp.Client, j *job) {
			fast(c, j)
			if j != nil {
				go func() {
					for len(f.postsSnapshot()) == 0 {
						time.Sleep(time.Millisecond)
					}
					f.mu.Lock()
					f.busy = 1
					f.mu.Unlock()
				}()
			}
		})
	return result{code: code, out: out.String(), note: note.String(), statePath: statePath}
}

// Somebody else's task ran in the session after the cut turn: the job cannot
// be resumed, and the program says so rather than adopt that task.
func TestAJobPassedOverByAnotherTaskStops(t *testing.T) {
	f := newFakeServer(t)
	f.seed(interruptedResponse("resp_1", "Halfway."), fakeTurn{})
	f.seed(uhp.Response{ID: "resp_2", Status: uhp.StatusCompleted}, fakeTurn{})
	dir := t.TempDir()
	st := &state{Job: "job1", Harness: "pi", Task: "the job", Note: defaultNote, Session: "sess_1",
		Turns: []string{"resp_1"}, path: filepath.Join(dir, "job.json")}
	if err := st.save(); err != nil {
		t.Fatal(err)
	}
	r := runIn(context.Background(), t, f, dir)
	if r.code != exitEnded {
		t.Fatalf("exit %d, want %d\n%s", r.code, exitEnded, r.note)
	}
	mustContain(t, "the notes", r.note, "resp_1 cannot be resumed", "a later task ran in its session")
}

// A turn that failed on its own is the work's answer, not the server's cut: it
// is not resumed.
func TestAJobThatFailsOnItsOwnIsNotResumed(t *testing.T) {
	f := newFakeServer(t, fakeTurn{text: "I could not.", end: "fail"})
	r := runIn(context.Background(), t, f, t.TempDir(), "--harness", "pi", "the job")
	if r.code != exitEnded {
		t.Fatalf("exit %d\n%s", r.code, r.note)
	}
	mustContain(t, "the notes", r.note, "resp_1 ended failed, which is not something a resume carries on: the agent gave up")
	if posts := f.postsSnapshot(); len(posts) != 1 {
		t.Errorf("%d turns were sent, want 1", len(posts))
	}
}

// --max-resumes bounds how many times a job is carried on.
func TestTheJobStopsAfterItsMostResumes(t *testing.T) {
	f := newFakeServer(t,
		fakeTurn{text: "One.", end: "crash", down: 1},
		fakeTurn{text: "Two.", end: "crash", down: 1},
	)
	r := runIn(context.Background(), t, f, t.TempDir(), "--harness", "pi", "--max-resumes", "1", "the job")
	if r.code != exitEnded {
		t.Fatalf("exit %d\n%s", r.code, r.note)
	}
	mustContain(t, "the notes", r.note, "resumed 1 times already (--max-resumes 1)")
	if posts := f.postsSnapshot(); len(posts) != 2 {
		t.Errorf("%d turns were sent, want 2", len(posts))
	}
}

// A server that does not come back within --wait is given up on.
func TestTheJobGivesUpOnAServerThatDoesNotComeBack(t *testing.T) {
	f := newFakeServer(t, fakeTurn{text: "One.", end: "crash", down: 1 << 30})
	r := runIn(context.Background(), t, f, t.TempDir(), "--harness", "pi", "--wait", "30ms", "the job")
	if r.code != exitEnded {
		t.Fatalf("exit %d\n%s", r.code, r.note)
	}
	mustContain(t, "the notes", r.note, "the server did not come back within 30ms (--wait)")
}

// A first turn whose request never reached the server is sent again, under the
// same key, once the server answers.
func TestAStartThatNeverArrivedIsSentAgainUnderItsKey(t *testing.T) {
	f := newFakeServer(t, fakeTurn{text: "Done."})
	r := runWithDroppedFirstPost(t, f)
	if r.code != exitDone {
		t.Fatalf("exit %d\n%s", r.code, r.note)
	}
	posts := f.postsSnapshot()
	if len(posts) != 1 {
		t.Fatalf("%d turns reached the server, want 1", len(posts))
	}
	if st := r.state(t); posts[0].key != st.startKey() {
		t.Errorf("key = %q, want %q", posts[0].key, st.startKey())
	}
	mustContain(t, "the notes", r.note, "the turn was not started")
}

// runWithDroppedFirstPost runs a new job against a server that drops the first
// requests after the preflight, beginning with the first turn's POST.
//
// Three, not one: Go's transport sends a request that carries an
// Idempotency-Key again by itself when a reused connection dies before an
// answer, so the first drop alone never reaches the program.
func runWithDroppedFirstPost(t *testing.T, f *fakeServer) result {
	t.Helper()
	dir := t.TempDir()
	statePath := filepath.Join(dir, "job.json")
	var out, note bytes.Buffer
	code := runWith(context.Background(), []string{"--state", statePath, "--harness", "pi", "the job"},
		&out, &note, f.env, func(c *uhp.Client, j *job) {
			fast(c, j)
			if j != nil {
				f.mu.Lock()
				f.down = 3
				f.mu.Unlock()
			}
		})
	return result{code: code, out: out.String(), note: note.String(), statePath: statePath}
}

// Ctrl-C stops following and leaves the job running: nothing is cancelled, the
// state is saved, and the person is told how to pick it up and how to stop it.
func TestCtrlCLeavesTheJobRunning(t *testing.T) {
	f := newFakeServer(t, fakeTurn{text: "Working.", end: "running", polls: 1 << 30})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for {
			f.mu.Lock()
			n := f.gets["resp_1"]
			f.mu.Unlock()
			if n >= 3 {
				cancel()
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	r := runIn(ctx, t, f, t.TempDir(), "--harness", "pi", "the job")
	if r.code != exitDetached {
		t.Fatalf("exit %d, want %d\n%s", r.code, exitDetached, r.note)
	}
	mustContain(t, "the notes", r.note, "still running on the server", "survive-a-restart --state", "uhpc cancel resp_1")
	if f.cancels != 0 {
		t.Errorf("Ctrl-C cancelled the job %d times", f.cancels)
	}
	if st := r.state(t); st.current() != "resp_1" || st.Done {
		t.Errorf("state = %+v", st)
	}
}

// Ctrl-C while the stream is open is the person stopping, not a lost
// connection, and the program says only the first.
func TestCtrlCOnAnOpenStreamIsNotALostConnection(t *testing.T) {
	f := newFakeServer(t, fakeTurn{text: "Working.", end: "hold"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for len(f.postsSnapshot()) == 0 {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	r := runIn(ctx, t, f, t.TempDir(), "--harness", "pi", "the job")
	if r.code != exitDetached {
		t.Fatalf("exit %d, want %d\n%s", r.code, exitDetached, r.note)
	}
	if strings.Contains(r.note, "lost the stream") {
		t.Errorf("Ctrl-C was reported as a lost connection:\n%s", r.note)
	}
	mustContain(t, "the notes", r.note, "stopped following", "uhpc cancel resp_1")
}

// A server that cannot resume is told up front, before anything starts.
func TestAServerThatCannotResumeIsRefusedUpFront(t *testing.T) {
	f := newFakeServer(t)
	f.caps.Resume = false
	r := runIn(context.Background(), t, f, t.TempDir(), "--harness", "pi", "the job")
	if r.code != exitSetup {
		t.Fatalf("exit %d\n%s", r.code, r.note)
	}
	mustContain(t, "the notes", r.note, "resume: false")
	if posts := f.postsSnapshot(); len(posts) != 0 {
		t.Errorf("%d turns were sent to a server that cannot resume", len(posts))
	}
}

// A new job does not overwrite a job that is still going, which would lose the
// only record of where it runs; a finished one is replaced.
func TestANewJobKeepsAnUnfinishedOne(t *testing.T) {
	f := newFakeServer(t, fakeTurn{text: "Done."})
	dir := t.TempDir()
	st := &state{Job: "job1", Harness: "pi", Task: "old", Turns: []string{"resp_9"}, path: filepath.Join(dir, "job.json")}
	if err := st.save(); err != nil {
		t.Fatal(err)
	}
	r := runIn(context.Background(), t, f, dir, "--harness", "pi", "a new job")
	if r.code != exitSetup {
		t.Fatalf("exit %d\n%s", r.code, r.note)
	}
	mustContain(t, "the notes", r.note, "holds a job that is not finished (resp_9)")

	st.Done = true
	if err := st.save(); err != nil {
		t.Fatal(err)
	}
	if r := runIn(context.Background(), t, f, dir, "--harness", "pi", "a new job"); r.code != exitDone {
		t.Fatalf("a finished job was not replaced: exit %d\n%s", r.code, r.note)
	}
}

func TestFlags(t *testing.T) {
	f := newFakeServer(t)
	for _, c := range []struct {
		args []string
		says string
	}{
		{[]string{"the job"}, "--harness is required"},
		{[]string{"--harness", "pi", "--task-file", "x", "the job"}, "not both"},
		{[]string{"--model", "m1"}, "are for a new job"},
		{[]string{"--max-resumes", "-1", "--harness", "pi", "job"}, "cannot be negative"},
		{[]string{"--wait", "0s", "--harness", "pi", "job"}, "positive duration"},
		{[]string{}, "no job to pick up"},
		{[]string{"--harness", "missing", "the job"}, `no harness "missing"`},
	} {
		r := runIn(context.Background(), t, f, t.TempDir(), c.args...)
		if r.code != exitSetup || !strings.Contains(r.note, c.says) {
			t.Errorf("%v: exit %d, %q; want %d saying %q", c.args, r.code, r.note, exitSetup, c.says)
		}
	}
}

func TestDescribeCut(t *testing.T) {
	lost := interruptedResponse("resp_1", "")
	lost.Error.Detail = map[string]any{"reason": "interrupted", "workspace": "lost", "effects_may_repeat": false}
	if got := describeCut(&lost); got != "its files are gone, and it carries on from the conversation alone" {
		t.Errorf("describeCut = %q", got)
	}
	bare := interruptedResponse("resp_1", "")
	bare.Error.Detail = map[string]any{"reason": "interrupted"}
	if got := describeCut(&bare); got != "the step it was on may run again" {
		t.Errorf("describeCut with no detail = %q: say true unless told false", got)
	}
	failed := uhp.Response{Status: uhp.StatusFailed, Error: &uhp.Error{Message: "no"}}
	if interrupted(&failed) || !interrupted(&lost) {
		t.Error("interrupted is the reason, not the status")
	}
}
