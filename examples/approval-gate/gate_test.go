package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

// The whole job: the agent asks before it deletes, the person says yes, and the
// answer goes back as the next turn of the same session, chained on the
// response that asked.
func TestTheAgentAsksAndTheAnswerIsTheNextTurn(t *testing.T) {
	t.Parallel()
	f := newFake(t,
		fakeReply{text: "I found three logs older than 30 days.", calls: []string{"Bash", "mcp__uhpd__ask_user"},
			ask: confirmQuestion("inreq_1"), usage: &uhp.Usage{InputTokens: 10, OutputTokens: 5, CacheReadTokens: 7}},
		fakeReply{text: "Deleted the three old logs.", usage: &uhp.Usage{InputTokens: 4, OutputTokens: 2}},
	)
	r := runGate(context.Background(), t, f, strings.NewReader("y\n"),
		"--harness", "claude-code", "Delete the logs older than 30 days.")
	if r.code != exitDone {
		t.Fatalf("exit %d\nout: %s\nnote: %s", r.code, r.out, r.note)
	}

	posts := f.postsSoFar()
	if len(posts) != 2 {
		t.Fatalf("%d tasks started, want 2", len(posts))
	}
	first := posts[0].body
	if first["input"] != "Delete the logs older than 30 days." || !strings.Contains(first["instructions"].(string), "ask_user") {
		t.Errorf("first turn = %v", first)
	}
	ans := answerOf(posts[1])
	if posts[1].body["previous_response_id"] != "resp_1" || ans == nil ||
		ans["input_request_id"] != "inreq_1" || ans["answer"] != "yes" {
		t.Fatalf("the answer turn = %v", posts[1].body)
	}
	if h := posts[1].body["metadata"].(map[string]any)["harness_id"]; h != "claude-code" {
		t.Errorf("the answer turn runs on %v", h)
	}
	if posts[0].key == "" || posts[0].key == posts[1].key || !strings.HasPrefix(posts[1].key, "approval-gate/") {
		t.Errorf("idempotency keys %q and %q", posts[0].key, posts[1].key)
	}

	// The agent's words, its tool calls by name but not the question tool's,
	// and the options numbered — the prompt itself was already in the text.
	for _, want := range []string{"I found three logs", "[Bash]", "1) Yes  [yes]", "2) No  [no]", "Deleted the three old logs."} {
		if !strings.Contains(r.out, want) {
			t.Errorf("the output lacks %q:\n%s", want, r.out)
		}
	}
	if strings.Contains(r.out, "[mcp__uhpd__ask_user]") || strings.Contains(r.out, "? Delete") {
		t.Errorf("the question tool or the prompt was shown twice:\n%s", r.out)
	}
	for _, want := range []string{"done — 1 question answered, 2 tasks run",
		"tokens: 14 in, 7 out, 7 read from a cache and 0 written to one, across the 2 task(s)"} {
		if !strings.Contains(r.note, want) {
			t.Errorf("the report lacks %q:\n%s", want, r.note)
		}
	}
}

// An answer that fits no option is asked again here, without a turn: the
// server would only refuse it.
func TestAnAnswerThatFitsNoOptionIsAskedAgain(t *testing.T) {
	t.Parallel()
	f := newFake(t, fakeReply{ask: confirmQuestion("inreq_1")}, fakeReply{text: "Kept them."})
	r := runGate(context.Background(), t, f, strings.NewReader("maybe\n2\n"), "--harness", "h", "go")
	posts := f.postsSoFar()
	if r.code != exitDone || len(posts) != 2 || answerOf(posts[1])["answer"] != "no" {
		t.Fatalf("exit %d, posts %v\n%s", r.code, posts, r.out)
	}
	if !strings.Contains(r.out, "answer with a number from 1 to 2") {
		t.Errorf("no hint after a bad answer:\n%s", r.out)
	}
}

// A 422 leaves the question standing, so it is put to the person again; a 410
// ends it, and the agent is asked to ask again; a 409 ends the run.
func TestTheServersRefusalsOfAnAnswer(t *testing.T) {
	t.Parallel()
	invalid := &uhp.Error{Type: uhp.ErrorTypeInvalidRequest, Code: uhp.CodeInputResponseInvalid, Message: "not one of its option ids"}
	expired := &uhp.Error{Type: uhp.ErrorTypeInvalidRequest, Code: uhp.CodeInputRequestExpired, Message: "expired"}
	gone := &uhp.Error{Type: uhp.ErrorTypeInvalidRequest, Code: uhp.CodeInputNotPending, Message: "not pending",
		Detail: map[string]any{"state": "answered"}}

	t.Run("422 asks again", func(t *testing.T) {
		t.Parallel()
		f := newFake(t, fakeReply{ask: confirmQuestion("inreq_1")}, fakeReply{refuse: invalid, httpStatus: 422}, fakeReply{text: "ok"})
		r := runGate(context.Background(), t, f, strings.NewReader("yes\nno\n"), "--harness", "h", "go")
		posts := f.postsSoFar()
		if r.code != exitDone || len(posts) != 3 || answerOf(posts[2])["answer"] != "no" {
			t.Fatalf("exit %d, %d posts\n%s\n%s", r.code, len(posts), r.out, r.note)
		}
		if !strings.Contains(r.out, "did not take that answer: not one of its option ids") {
			t.Errorf("the refusal was not shown:\n%s", r.out)
		}
	})
	t.Run("410 has the agent ask again", func(t *testing.T) {
		t.Parallel()
		f := newFake(t, fakeReply{ask: confirmQuestion("inreq_1")}, fakeReply{refuse: expired, httpStatus: 410},
			fakeReply{ask: confirmQuestion("inreq_2")}, fakeReply{text: "ok"})
		r := runGate(context.Background(), t, f, strings.NewReader("yes\nyes\n"), "--harness", "h", "go")
		posts := f.postsSoFar()
		if r.code != exitDone || len(posts) != 4 {
			t.Fatalf("exit %d, %d posts\n%s\n%s", r.code, len(posts), r.out, r.note)
		}
		if text, _ := posts[2].body["input"].(string); !strings.Contains(text, "expired") || posts[2].body["previous_response_id"] != "resp_1" {
			t.Errorf("after the 410 = %v", posts[2].body)
		}
		if answerOf(posts[3])["input_request_id"] != "inreq_2" {
			t.Errorf("the second question's answer = %v", posts[3].body)
		}
	})
	t.Run("409 ends the run", func(t *testing.T) {
		t.Parallel()
		f := newFake(t, fakeReply{ask: confirmQuestion("inreq_1")}, fakeReply{refuse: gone, httpStatus: 409})
		r := runGate(context.Background(), t, f, strings.NewReader("yes\n"), "--harness", "h", "go")
		if r.code != exitEnded || !strings.Contains(r.note, "no longer stands: the server says it was answered") {
			t.Fatalf("exit %d\n%s", r.code, r.note)
		}
	})
}

// Nothing waits on the server: with no answer the question stands, the program
// says how to answer it later, and --continue does.
func TestAQuestionLeftUnansweredCanBeAnsweredLater(t *testing.T) {
	t.Parallel()
	f := newFake(t, fakeReply{text: "Found them.", ask: confirmQuestion("inreq_1")}, fakeReply{text: "Kept them."})
	r := runGate(context.Background(), t, f, strings.NewReader(""), "--harness", "claude-code", "go")
	if r.code != exitWaiting || !strings.Contains(r.note, "approval-gate --continue resp_1") {
		t.Fatalf("exit %d\n%s", r.code, r.note)
	}

	r = runGate(context.Background(), t, f, strings.NewReader("no\n"), "--continue", "resp_1")
	posts := f.postsSoFar()
	if r.code != exitDone || len(posts) != 2 {
		t.Fatalf("exit %d, %d posts\n%s\n%s", r.code, len(posts), r.out, r.note)
	}
	if posts[1].body["previous_response_id"] != "resp_1" || answerOf(posts[1])["answer"] != "no" ||
		posts[1].body["metadata"].(map[string]any)["harness_id"] != "claude-code" {
		t.Errorf("--continue sent %v", posts[1].body)
	}
	if !strings.Contains(r.out, "Found them.") {
		t.Errorf("--continue did not show what the agent said before it asked:\n%s", r.out)
	}
}

func TestContinueNeedsAResponseThatAsked(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	f.store(&uhp.Response{ID: "resp_9", Object: "response", Status: uhp.StatusCompleted, Output: []uhp.OutputItem{}})
	r := runGate(context.Background(), t, f, strings.NewReader(""), "--continue", "resp_9")
	if r.code != exitEnded || !strings.Contains(r.note, "not waiting on a question") {
		t.Fatalf("exit %d\n%s", r.code, r.note)
	}
}

// A secret is sent once, in the answer, and shown and written nowhere else.
func TestASecretIsSentAndShownNowhere(t *testing.T) {
	t.Parallel()
	const secret = "tok-8c1f-really-secret"
	f := newFake(t,
		fakeReply{ask: &uhp.OutputItem{ID: "inreq_1", Type: "input_request", Kind: "secret", Prompt: "The deploy token?"}},
		fakeReply{text: "Deployed."})
	log := filepath.Join(t.TempDir(), "approvals.jsonl")
	r := runGate(context.Background(), t, f, strings.NewReader(secret+"\n"), "--harness", "h", "--log", log, "deploy")
	if r.code != exitDone {
		t.Fatalf("exit %d\n%s\n%s", r.code, r.out, r.note)
	}
	if got := answerOf(f.postsSoFar()[1])["answer"]; got != secret {
		t.Fatalf("the answer sent = %v", got)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for where, s := range map[string]string{"the output": r.out, "the report": r.note, "the log": string(data)} {
		if strings.Contains(s, secret) {
			t.Errorf("the secret is in %s:\n%s", where, s)
		}
	}
	if !strings.Contains(string(data), secretInAudit) || !strings.Contains(r.out, "not shown") {
		t.Errorf("log = %s\nout = %s", data, r.out)
	}
}

func TestTheLogRecordsEachQuestionAndItsAnswer(t *testing.T) {
	t.Parallel()
	f := newFake(t, fakeReply{ask: confirmQuestion("inreq_1")}, fakeReply{text: "ok"})
	log := filepath.Join(t.TempDir(), "approvals.jsonl")
	if r := runGate(context.Background(), t, f, strings.NewReader("Yes\n"), "--harness", "h", "--log", log, "go"); r.code != exitDone {
		t.Fatalf("exit %d\n%s", r.code, r.note)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(data))
	for _, want := range []string{`"response_id":"resp_1"`, `"session_id":"sess_1"`, `"input_request_id":"inreq_1"`,
		`"kind":"confirm"`, `"answer":"yes"`, `"label":"Yes"`, `"answered_at":"`} {
		if !strings.Contains(line, want) {
			t.Errorf("the log line lacks %s: %s", want, line)
		}
	}
}

// Files handed to the agent are uploaded and attached to the first turn.
func TestFilesAreHandedToTheAgent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	old, keep := filepath.Join(dir, "old-1.log"), filepath.Join(dir, "app.log")
	for _, p := range []string{old, keep} {
		if err := os.WriteFile(p, []byte("log of "+filepath.Base(p)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f := newFake(t, fakeReply{ask: confirmQuestion("inreq_1")}, fakeReply{text: "Deleted old-1.log."})
	r := runGate(context.Background(), t, f, strings.NewReader("yes\n"), "--harness", "h", "--file", old, "--file", keep, "clean up")
	if r.code != exitDone {
		t.Fatalf("exit %d\n%s", r.code, r.note)
	}
	if strings.Join(f.uploads, ";") != "old-1.log=log of old-1.log;app.log=log of app.log" {
		t.Errorf("uploads = %v", f.uploads)
	}
	msg := f.postsSoFar()[0].body["input"].([]any)[0].(map[string]any)
	parts := msg["content"].([]any)
	if len(parts) != 3 || parts[1].(map[string]any)["file_id"] != "file_1" || parts[2].(map[string]any)["filename"] != "app.log" {
		t.Errorf("first turn's parts = %v", parts)
	}
}

// Ctrl-C while the agent works stops the task on the server, where stopping it
// counts; closing the connection would leave it running.
func TestCtrlCStopsTheRunningTask(t *testing.T) {
	t.Parallel()
	f := newFake(t, fakeReply{text: "Working on it.", block: true})
	ctx, interrupt := context.WithCancel(context.Background())
	done := make(chan result, 1)
	go func() { done <- runGate(ctx, t, f, strings.NewReader(""), "--harness", "h", "go") }()
	waitFor(t, func() bool { return len(f.postsSoFar()) == 1 })
	time.Sleep(50 * time.Millisecond)
	interrupt()
	r := <-done
	if r.code != exitEnded || !strings.Contains(r.note, "stopped by Ctrl-C") {
		t.Fatalf("exit %d\n%s", r.code, r.note)
	}
	f.mu.Lock()
	status := f.responses["resp_1"].Status
	f.mu.Unlock()
	if status != uhp.StatusCancelled {
		t.Errorf("the task on the server is %s", status)
	}
}

// Ctrl-C while the program waits for an answer leaves the question standing.
func TestCtrlCWhileWaitingLeavesTheQuestion(t *testing.T) {
	t.Parallel()
	f := newFake(t, fakeReply{ask: confirmQuestion("inreq_1")})
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	ctx, interrupt := context.WithCancel(context.Background())
	var out syncBuffer
	done := make(chan int, 1)
	go func() {
		cfg, _ := parseFlags([]string{"--harness", "h", "go"}, io.Discard, f.env)
		client := uhp.NewClient(cfg.baseURL, cfg.apiKey)
		caps, _ := preflight(ctx, client, cfg, io.Discard)
		g := newGate(client, cfg, caps, pr, &out, &out, &audit{})
		done <- g.run(ctx)
	}()
	waitFor(t, func() bool { return strings.Contains(out.String(), "> ") })
	interrupt()
	if code := <-done; code != exitWaiting || !strings.Contains(out.String(), "--continue resp_1") {
		t.Fatalf("exit %d\n%s", code, out.String())
	}
}

// A stream that breaks once the task is named loses nothing: the task is read
// back, and its question asked.
func TestALostStreamIsReadBack(t *testing.T) {
	t.Parallel()
	f := newFake(t, fakeReply{ask: confirmQuestion("inreq_1"), drop: true}, fakeReply{text: "ok"})
	r := runGate(context.Background(), t, f, strings.NewReader("no\n"), "--harness", "h", "go")
	if r.code != exitDone || len(f.postsSoFar()) != 2 {
		t.Fatalf("exit %d\n%s\n%s", r.code, r.out, r.note)
	}
	if !strings.Contains(r.note, "lost the stream of resp_1") {
		t.Errorf("the lost stream was not said:\n%s", r.note)
	}
}

// A turn whose connection broke before the task was named is sent again under
// the same key, so a server that did take the first one answers with that task
// rather than running it twice.
func TestATurnCutOffOnTheWayIsSentAgainUnderItsKey(t *testing.T) {
	t.Parallel()
	for name, cut := range map[string]func(*fakeUHP){
		// The client sends it again itself, under the same key.
		"a connection that breaks": func(f *fakeUHP) { f.hangUps = 1 },
		// A stream that ends with nothing in it is an answer the client
		// cannot read as a refusal, so this program sends it again.
		"a stream that names nothing": func(f *fakeUHP) { f.emptyStreams = 1 },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFake(t, fakeReply{text: "Done."})
			cut(f)
			r := runGate(context.Background(), t, f, strings.NewReader(""), "--harness", "h", "go")
			posts := f.postsSoFar()
			if r.code != exitDone || len(posts) != 2 || posts[0].key != posts[1].key {
				t.Fatalf("exit %d, posts %+v\n%s", r.code, posts, r.note)
			}
		})
	}
}

// What the agent writes goes to a person's terminal, so what a terminal would
// act on is dropped from it.
func TestTheAgentsWordsCannotDriveTheTerminal(t *testing.T) {
	t.Parallel()
	f := newFake(t, fakeReply{text: "\x1b[2J\x1b]0;owned\x07Done.\u202e"})
	r := runGate(context.Background(), t, f, strings.NewReader(""), "--harness", "h", "go")
	if r.code != exitDone || strings.ContainsAny(r.out, "\x1b\x07\u202e") || !strings.Contains(r.out, "Done.") {
		t.Fatalf("exit %d, out %q", r.code, r.out)
	}
}

func TestATaskThatFailsIsReported(t *testing.T) {
	t.Parallel()
	f := newFake(t, fakeReply{fail: "the CLI is not logged in"})
	r := runGate(context.Background(), t, f, strings.NewReader(""), "--harness", "h", "go")
	if r.code != exitEnded || !strings.Contains(r.note, "failed: the CLI is not logged in") {
		t.Fatalf("exit %d\n%s", r.code, r.note)
	}
}

// What the server cannot do is said before anything is started.
func TestPreflight(t *testing.T) {
	t.Parallel()
	t.Run("a server that cannot ask", func(t *testing.T) {
		t.Parallel()
		f := newFake(t)
		f.caps.InputRequests = false
		var out, errs strings.Builder
		code := run(context.Background(), []string{"--harness", "h", "go"}, strings.NewReader(""), &out, &errs, f.env)
		if code != exitSetup || !strings.Contains(errs.String(), "input_requests: false") {
			t.Fatalf("exit %d: %s", code, errs.String())
		}
		if len(f.postsSoFar()) != 0 {
			t.Error("a task was started")
		}
	})
	t.Run("files on a server that takes none", func(t *testing.T) {
		t.Parallel()
		f := newFake(t)
		f.caps.FilesInput = false
		file := filepath.Join(t.TempDir(), "a.log")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		var errs strings.Builder
		code := run(context.Background(), []string{"--harness", "h", "--file", file, "go"}, strings.NewReader(""), io.Discard, &errs, f.env)
		if code != exitSetup || !strings.Contains(errs.String(), "UHP_WORKSPACE") {
			t.Fatalf("exit %d: %s", code, errs.String())
		}
	})
	t.Run("a harness that is not there", func(t *testing.T) {
		t.Parallel()
		var errs strings.Builder
		code := run(context.Background(), []string{"--harness", "missing", "go"}, strings.NewReader(""), io.Discard, &errs, newFake(t).env)
		if code != exitSetup || !strings.Contains(errs.String(), `no harness "missing"`) {
			t.Fatalf("exit %d: %s", code, errs.String())
		}
	})
	t.Run("a harness that cannot ask is warned about", func(t *testing.T) {
		t.Parallel()
		f := newFake(t, fakeReply{text: "Done, without asking."})
		f.harnessCaps = []string{"streaming", "sessions"}
		var out, errs strings.Builder
		code := run(context.Background(), []string{"--harness", "pi", "go"}, strings.NewReader(""), &out, &errs, f.env)
		if code != exitDone || !strings.Contains(errs.String(), `harness "pi" does not list input_requests`) {
			t.Fatalf("exit %d: %s", code, errs.String())
		}
	})
}

func TestFlags(t *testing.T) {
	t.Parallel()
	env := func(string) string { return "" }
	for _, tc := range []struct {
		args []string
		says string
	}{
		{[]string{"go"}, "--harness is required"},
		{[]string{"--harness", "h"}, "say what the agent should do"},
		{[]string{"--continue", "resp_1", "--harness", "h", "also this"}, "give it nothing else"},
		{[]string{"--harness", "h", "--task-file", "x", "and this"}, "not both"},
	} {
		if _, err := parseFlags(tc.args, io.Discard, env); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("parseFlags(%v) = %v, want %q", tc.args, err, tc.says)
		}
	}
	cfg, err := parseFlags([]string{"--continue", "resp_1"}, io.Discard, env)
	if err != nil || cfg.resume != "resp_1" || cfg.baseURL != "http://localhost:8080" {
		t.Errorf("--continue alone: %+v, %v", cfg, err)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A first turn the server refused started nothing: exit 2, as the README says.
func TestARefusedFirstTurnStartedNothing(t *testing.T) {
	t.Parallel()
	f := newFake(t, fakeReply{refuse: &uhp.Error{Type: uhp.ErrorTypeInvalidRequest, Code: uhp.CodeModelUnavailable,
		Message: "no such model"}, httpStatus: 422})
	r := runGate(context.Background(), t, f, strings.NewReader(""), "--harness", "h", "go")
	if r.code != exitSetup || !strings.Contains(r.note, "did not start") {
		t.Fatalf("exit %d\n%s", r.code, r.note)
	}
}

// Ctrl-C before the server names the answering turn's task still stops it, by
// the session it continues.
func TestCtrlCBeforeTheTaskIsNamedStopsItsSession(t *testing.T) {
	t.Parallel()
	f := newFake(t, fakeReply{ask: confirmQuestion("inreq_1")})
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	ctx, interrupt := context.WithCancel(context.Background())
	var out syncBuffer
	done := make(chan int, 1)
	go func() {
		cfg, _ := parseFlags([]string{"--harness", "h", "go"}, io.Discard, f.env)
		client := uhp.NewClient(cfg.baseURL, cfg.apiKey)
		caps, _ := preflight(ctx, client, cfg, io.Discard)
		g := newGate(client, cfg, caps, pr, &out, &out, &audit{})
		g.pollEvery = 5 * time.Millisecond
		done <- g.run(ctx)
	}()
	waitFor(t, func() bool { return strings.Contains(out.String(), "> ") })
	// The answering turn's start is the one that never answers.
	f.mu.Lock()
	f.stalls = 1
	f.mu.Unlock()
	if _, err := io.WriteString(pw, "yes\n"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(f.postsSoFar()) == 2 })
	time.Sleep(20 * time.Millisecond)
	interrupt()
	code := <-done
	f.mu.Lock()
	cancels := append([]string(nil), f.sessionCancels...)
	f.mu.Unlock()
	if code != exitEnded || len(cancels) != 1 || cancels[0] != "sess_1" {
		t.Fatalf("exit %d, session cancels %v\n%s", code, cancels, out.String())
	}
}

// A question the turn ended on still stands however the program stopped, and
// is offered for later.
func TestAQuestionStillStandsAfterAStop(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	cfg, _ := parseFlags([]string{"--harness", "h", "go"}, io.Discard, f.env)
	var out syncBuffer
	g := newGate(uhp.NewClient(cfg.baseURL, ""), cfg, uhp.Capabilities{}, strings.NewReader(""), &out, &out, &audit{})
	asked := &uhp.Response{ID: "resp_5", Status: uhp.StatusIncomplete,
		IncompleteDetails: map[string]any{"reason": uhp.ReasonInputRequired},
		Output:            []uhp.OutputItem{*confirmQuestion("inreq_5")}}
	if code := g.after(asked, errStopped, false); code != exitWaiting || !strings.Contains(out.String(), "--continue resp_5") {
		t.Fatalf("exit %d\n%s", code, out.String())
	}
}
