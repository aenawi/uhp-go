package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/uhp"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

// readReport reads the bakeoff.json a run wrote.
func readReport(t *testing.T, dir string) report {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "bakeoff.json"))
	if err != nil {
		t.Fatalf("read bakeoff.json: %v", err)
	}
	var r report
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatalf("decode bakeoff.json: %v\n%s", err, data)
	}
	return r
}

func byName(r report, name string) *contestant {
	for _, c := range r.Contestants {
		if c.Harness.Name == name {
			return c
		}
	}
	return nil
}

// notReady is a harness whose CLI is missing: uhpd reports it unavailable.
func notReady(base string) *fakeHarness {
	fh := harness(base, base+"-model", answers("never"))
	fh.h.Status = uhpgo.HarnessUnavailable
	return fh
}

func TestEveryReadyHarnessRunsAtOnceAndOneThatIsNotReadyIsShown(t *testing.T) {
	claude := harness("claude-code", "sonnet", func(string) fakeTask {
		return fakeTask{answer: "Here it is.", usage: &uhp.Usage{InputTokens: 12345, OutputTokens: 678},
			files: []string{"roman.go", "roman_test.go"}}
	})
	// pi reports no usage, as on uhpd.
	pi := harness("pi", "probe-model", func(string) fakeTask { return fakeTask{answer: "Done."} })
	f := newFake(t, claude, notReady("codex"), pi)
	dir := t.TempDir()

	code, stdout, stderr := bake(t, f, dir, nil, "--prompt", "Write roman.go.")
	if code != exitDone {
		t.Fatalf("exit %d, want %d\nstdout:\n%s\nstderr:\n%s", code, exitDone, stdout, stderr)
	}
	if n := f.taskCount(); n != 2 {
		t.Errorf("%d tasks started, want 2: none on the harness that is not ready", n)
	}
	for _, want := range []string{"HARNESS", "Claude-code", "12,345", "678", "Codex", "not ready (unavailable)", "Pi"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the table does not show %q:\n%s", want, stdout)
		}
	}
	if !strings.Contains(stderr, "not taking part: Codex") {
		t.Errorf("stderr does not say codex is sitting out:\n%s", stderr)
	}

	r := readReport(t, dir)
	if len(r.Contestants) != 3 || r.EndedAt == nil || r.Prompt != "Write roman.go." || !r.FilesKept {
		t.Fatalf("bakeoff.json = %+v", r)
	}
	c := byName(r, "Claude-code")
	if c.Status != "completed" || c.Model != "sonnet" || c.Ran != "sonnet" || c.Answer != "Here it is." ||
		c.Usage == nil || c.Usage.InputTokens != 12345 || len(c.Files) != 2 || c.ResponseID == "" ||
		c.FirstToken == nil || c.Total == nil {
		t.Errorf("claude-code = %+v", c)
	}
	if p := byName(r, "Pi"); p.Usage != nil || p.Status != "completed" {
		t.Errorf("pi = %+v; a server that did not count tokens is null, not zeros", p)
	}
	if x := byName(r, "Codex"); x.Status != statusNotReady || x.Harness.Status != uhpgo.HarnessUnavailable || x.ResponseID != "" {
		t.Errorf("codex = %+v", x)
	}
	md, err := os.ReadFile(filepath.Join(dir, "bakeoff.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"| Claude-code | sonnet | completed |", "Tokens are blank where the server did not count them.",
		"## Pi (probe-model)", "Done."} {
		if !strings.Contains(string(md), want) {
			t.Errorf("bakeoff.md does not say %q:\n%s", want, md)
		}
	}
}

// A harness --harness named was asked for, so its not running counts.
func TestANamedHarnessThatIsNotReadyCountsAgainstTheRun(t *testing.T) {
	f := newFake(t, harness("claude-code", "sonnet", answers("ok")), notReady("codex"))
	dir := t.TempDir()
	code, stdout, _ := bake(t, f, dir, nil, "--harness", "claude-code,codex", "--prompt", "hi")
	if code != exitShort {
		t.Errorf("exit %d, want %d", code, exitShort)
	}
	if n := f.taskCount(); n != 1 {
		t.Errorf("%d tasks, want 1", n)
	}
	if !strings.Contains(stdout, "not ready (unavailable)") {
		t.Errorf("codex is not shown as not ready:\n%s", stdout)
	}
}

func TestEachContestantIsSentItsOwnKeyAndModel(t *testing.T) {
	claude := harness("claude-code", "sonnet", answers("ok"))
	claude.models = append(claude.models, uhp.Model{ID: "opus", Available: true})
	f := newFake(t, claude, harness("pi", "probe-model", answers("ok")))
	dir := t.TempDir()
	if code, _, stderr := bake(t, f, dir, nil, "--harness", "claude-code=opus, pi", "--prompt", "hi",
		"--max-step", "0", "--timeout", "90s"); code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	posts := f.postsSoFar()
	if len(posts) != 2 {
		t.Fatalf("%d posts, want 2", len(posts))
	}
	slices.SortFunc(posts, func(a, b fakePost) int { return strings.Compare(a.harness, b.harness) })
	if posts[0].harness != "chrn_claude-code" || posts[0].model != "opus" ||
		posts[1].harness != "chrn_pi" || posts[1].model != "probe-model" {
		t.Errorf("posts went to %+v and %+v", posts[0], posts[1])
	}
	runID := readReport(t, dir).RunID
	for _, p := range posts {
		if !strings.HasPrefix(p.key, "bakeoff/"+runID+"/") {
			t.Errorf("key %q is not under the run's id %q", p.key, runID)
		}
		if p.req.MaxStep == nil || *p.req.MaxStep != 0 || p.req.TimeoutSeconds == nil || *p.req.TimeoutSeconds != 90 {
			t.Errorf("budgets not sent: %+v", p.req)
		}
	}
	if posts[0].key == posts[1].key {
		t.Errorf("both contestants were sent key %q", posts[0].key)
	}
}

func TestTheFirstTokenAndTheTotalAreTimedFromTheRequest(t *testing.T) {
	slow := harness("claude-code", "sonnet", func(string) fakeTask {
		return fakeTask{answer: "late", delay: 60 * time.Millisecond}
	})
	// A tool call is output too: an agent that starts by reading has
	// started answering.
	tool := harness("pi", "probe-model", func(string) fakeTask {
		return fakeTask{answer: "read it", tool: true, block: true}
	})
	f := newFake(t, slow, tool)
	go func() {
		eventually(func() bool { return f.taskCount() == 2 })
		time.Sleep(150 * time.Millisecond)
		f.release()
	}()
	dir := t.TempDir()
	if code, _, stderr := bake(t, f, dir, nil, "--prompt", "hi"); code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	r := readReport(t, dir)
	s := byName(r, "Claude-code")
	if s.FirstToken == nil || *s.FirstToken < 60 || s.Total == nil || *s.Total < *s.FirstToken {
		t.Errorf("claude-code timed %v to its first token and %v in all; want at least 60ms, and the total after it",
			ptr(s.FirstToken), ptr(s.Total))
	}
	p := byName(r, "Pi")
	if p.FirstToken == nil || *p.FirstToken > 100 || p.Total == nil || *p.Total < 120 {
		t.Errorf("pi timed %v to its first token and %v in all; want its tool call early and its end late",
			ptr(p.FirstToken), ptr(p.Total))
	}
}

func ptr(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

// A full server refuses for now. The start is sent again under the same key,
// which a refused request left free, and the server starts one task.
func TestARefusedStartIsSentAgainUnderTheSameKey(t *testing.T) {
	calls := 0
	busy := harness("claude-code", "sonnet", func(string) fakeTask {
		calls++
		if calls <= 2 {
			return fakeTask{refuse: unavailable}
		}
		return fakeTask{answer: "made it"}
	})
	f := newFake(t, busy)
	dir := t.TempDir()
	code, _, stderr := bake(t, f, dir, nil, "--prompt", "hi")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	posts := f.postsSoFar()
	if len(posts) != 3 || posts[0].key != posts[2].key || f.taskCount() != 1 {
		t.Errorf("%d posts (keys %q, %q), %d tasks; want 3 posts under one key and 1 task",
			len(posts), posts[0].key, posts[len(posts)-1].key, f.taskCount())
	}
	if !strings.Contains(stderr, "trying again") {
		t.Errorf("stderr does not mention the retry:\n%s", stderr)
	}
}

func TestARefusalThatWillNotChangeEndsThatContestantAlone(t *testing.T) {
	for _, refusal := range []*fakeRefusal{noModel, quotaSpent, badInput} {
		t.Run(refusal.code, func(t *testing.T) {
			f := newFake(t,
				harness("claude-code", "sonnet", func(string) fakeTask { return fakeTask{refuse: refusal} }),
				harness("pi", "probe-model", answers("fine")))
			dir := t.TempDir()
			code, stdout, _ := bake(t, f, dir, nil, "--prompt", "hi")
			if code != exitShort {
				t.Errorf("exit %d, want %d", code, exitShort)
			}
			if n := len(f.postsSoFar()); n != 2 {
				t.Errorf("%d posts, want 2: a refusal that will not change is not sent again", n)
			}
			if !strings.Contains(stdout, "refused ("+refusal.code+")") {
				t.Errorf("the table does not show the refusal:\n%s", stdout)
			}
			if p := byName(readReport(t, dir), "Pi"); p.Status != "completed" {
				t.Errorf("pi = %s; one contestant's refusal stopped another", p.Status)
			}
		})
	}
}

// The stream is an optimisation over the stored response: a contestant whose
// stream broke is read back with Get, and the table says so.
func TestAContestantWhoseStreamBreaksIsReadBack(t *testing.T) {
	f := newFake(t, harness("claude-code", "sonnet", func(string) fakeTask {
		return fakeTask{answer: "still here", drop: true}
	}))
	dir := t.TempDir()
	if code, _, stderr := bake(t, f, dir, nil, "--prompt", "hi"); code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	c := readReport(t, dir).Contestants[0]
	if c.Status != "completed" || c.Answer != "still here" || !c.Polled || c.Total == nil {
		t.Errorf("contestant = %+v; want it completed, read back, with a total", c)
	}
	if n := f.taskCount(); n != 1 {
		t.Errorf("%d tasks; reading a task back must not start another", n)
	}
}

func TestIncompleteAndFailedTasksAreShownAndNotKeptAsAnswers(t *testing.T) {
	f := newFake(t,
		harness("claude-code", "sonnet", func(string) fakeTask {
			return fakeTask{answer: "half a thought", end: uhp.StatusIncomplete, reason: uhp.ReasonMaxSteps}
		}),
		harness("codex", "gpt", func(string) fakeTask {
			return fakeTask{end: uhp.StatusFailed, code: uhp.CodeHarnessError}
		}))
	dir := t.TempDir()
	code, stdout, _ := bake(t, f, dir, nil, "--prompt", "hi")
	if code != exitShort {
		t.Errorf("exit %d, want %d", code, exitShort)
	}
	for _, want := range []string{"incomplete (max_steps)", "failed (harness_error)", "Codex: harness_error: the agent fell over"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout does not show %q:\n%s", want, stdout)
		}
	}
	if c := byName(readReport(t, dir), "Claude-code"); c.Answer != "" {
		t.Errorf("an incomplete task's text was kept as its answer: %q", c.Answer)
	}
}

// waitFor polls until cond holds, or fails the test after two seconds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	if !eventually(cond) {
		t.Fatalf("timed out waiting for %s", what)
	}
}

// eventually polls until cond holds, for at most two seconds, and reports
// whether it did. Unlike waitFor it can run off the test's goroutine.
func eventually(cond func() bool) bool {
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(2 * time.Millisecond)
	}
	return true
}

// tasksNamed reports whether bakeoff.json in dir records a task for each of n
// contestants.
func tasksNamed(dir string, n int) func() bool {
	return func() bool {
		r := readReportIfAny(dir)
		if r == nil || len(r.Contestants) != n {
			return false
		}
		for _, c := range r.Contestants {
			if c.ResponseID == "" {
				return false
			}
		}
		return true
	}
}

func TestCtrlCCancelsEveryRunningTaskOnTheServer(t *testing.T) {
	blocks := func(string) fakeTask { return fakeTask{answer: "partial", block: true} }
	f := newFake(t, harness("claude-code", "sonnet", blocks), harness("pi", "probe-model", blocks))
	signals := make(chan os.Signal, 2)
	dir := t.TempDir()
	type result struct {
		code           int
		stdout, stderr string
	}
	done := make(chan result, 1)
	go func() {
		code, stdout, stderr := bake(t, f, dir, signals, "--prompt", "hi", "--judge", "claude-code")
		done <- result{code, stdout, stderr}
	}()

	waitFor(t, "both tasks to be named", tasksNamed(dir, 2))
	signals <- os.Interrupt
	res := <-done

	if res.code != exitShort {
		t.Errorf("exit %d, want %d", res.code, exitShort)
	}
	cancels := f.cancelsSoFar()
	slices.Sort(cancels)
	if len(cancels) != 2 || cancels[0] != "resp_1" || cancels[1] != "resp_2" {
		t.Errorf("cancelled %v, want both tasks", cancels)
	}
	r := readReport(t, dir)
	for _, c := range r.Contestants {
		if c.Status != "cancelled" {
			t.Errorf("%s is %s, want cancelled", c.Harness.Name, c.Status)
		}
	}
	if r.Judge == nil || r.Judge.Status != judgeSkipped {
		t.Errorf("judge = %+v; Ctrl-C should keep the judging from starting", r.Judge)
	}
	if n := f.taskCount(); n != 2 {
		t.Errorf("%d tasks; the judging started after Ctrl-C", n)
	}
}

func readReportIfAny(dir string) *report {
	data, err := os.ReadFile(filepath.Join(dir, "bakeoff.json"))
	if err != nil {
		return nil
	}
	var r report
	if json.Unmarshal(data, &r) != nil {
		return nil
	}
	return &r
}

// On a server that cannot cancel, the first Ctrl-C can only say so, and the
// second stops waiting. What is known so far is still written down.
func TestASecondCtrlCStopsWaiting(t *testing.T) {
	f := newFake(t, harness("claude-code", "sonnet", func(string) fakeTask { return fakeTask{block: true} }))
	f.set(func(f *fakeServer) { f.caps.Cancellation = false })
	signals := make(chan os.Signal, 2)
	dir := t.TempDir()
	done := make(chan int, 1)
	var stderr string
	go func() {
		var code int
		code, _, stderr = bake(t, f, dir, signals, "--prompt", "hi")
		done <- code
	}()
	waitFor(t, "the task to be named", tasksNamed(dir, 1))
	signals <- os.Interrupt
	time.Sleep(20 * time.Millisecond)
	signals <- os.Interrupt

	select {
	case code := <-done:
		if code != exitShort {
			t.Errorf("exit %d, want %d", code, exitShort)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the second Ctrl-C did not stop the run")
	}
	if !strings.Contains(stderr, "cannot cancel") || !strings.Contains(stderr, "stopped without waiting") {
		t.Errorf("stderr:\n%s", stderr)
	}
	if n := len(f.cancelsSoFar()); n != 0 {
		t.Errorf("%d cancels sent to a server that cannot cancel", n)
	}
	if c := readReport(t, dir).Contestants[0]; c.ResponseID != "resp_1" {
		t.Errorf("bakeoff.json lost the running task's id: %+v", c)
	}
}

func TestNothingIsStartedWhenTheRunCannotHappen(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		set  func(*fakeServer)
		want string
	}{
		{"no harness ready", []string{"--prompt", "hi"}, func(f *fakeServer) {
			f.harnesses = []*fakeHarness{notReady("codex"), notReady("pi")}
		}, "no harness can take the task"},
		{"an unknown harness", []string{"--harness", "claude-code,nope", "--prompt", "hi"}, nil,
			`the server has no harness "nope"; it has chrn_claude-code`},
		{"an unknown judge", []string{"--judge", "nope", "--prompt", "hi"}, nil, `--judge: the server has no harness "nope"`},
		{"a judge that is not ready", []string{"--judge", "codex", "--prompt", "hi"}, func(f *fakeServer) {
			f.harnesses = append(f.harnesses, notReady("codex"))
		}, "no harness --judge names can judge"},
		{"no streaming", []string{"--prompt", "hi"}, func(f *fakeServer) { f.caps.Streaming = false }, "does not stream"},
		{"a judge with no files in", []string{"--judge", "claude-code", "--prompt", "hi"}, func(f *fakeServer) {
			f.caps.FilesInput = false
		}, "files_input: false"},
		{"a model the harness does not list", []string{"--harness", "claude-code=gpt-9", "--prompt", "hi"}, nil,
			`it does not list model "gpt-9"; it lists sonnet`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t, harness("claude-code", "sonnet", answers("ok")))
			if tc.set != nil {
				f.set(tc.set)
			}
			dir := t.TempDir()
			code, _, stderr := bake(t, f, dir, nil, tc.args...)
			if code != exitSetup {
				t.Errorf("exit %d, want %d", code, exitSetup)
			}
			if !strings.Contains(stderr, tc.want) {
				t.Errorf("stderr does not say %q:\n%s", tc.want, stderr)
			}
			if n := len(f.postsSoFar()); n != 0 {
				t.Errorf("%d tasks posted", n)
			}
			if _, err := os.Stat(filepath.Join(dir, "bakeoff.json")); err == nil {
				t.Error("bakeoff.json was written for a run that never started")
			}
		})
	}
}

func TestADryRunShowsThePlanAndStartsNothing(t *testing.T) {
	f := newFake(t, harness("claude-code", "sonnet", answers("ok")), notReady("codex"),
		harness("pi", "probe-model", answers("ok")))
	dir := t.TempDir()
	code, stdout, _ := bake(t, f, dir, nil, "--dry-run", "--prompt", "hi", "--judge", "claude-code")
	if code != exitDone {
		t.Errorf("exit %d", code)
	}
	if n := len(f.postsSoFar()); n != 0 {
		t.Errorf("a dry run posted %d tasks", n)
	}
	for _, want := range []string{"chrn_claude-code", "sonnet", "yes", "no: the server reports it unavailable",
		"A run would start 2 tasks at once, then one to judge them on Claude-code (sonnet)."} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the plan does not show %q:\n%s", want, stdout)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "bakeoff.json")); err == nil {
		t.Error("a dry run wrote bakeoff.json")
	}
}

// Last week's numbers are how a regression shows, so a new run moves them
// aside rather than writing over them.
func TestAnEarlierRunsFilesAreKept(t *testing.T) {
	f := newFake(t, harness("claude-code", "sonnet", answers("ok")))
	dir := t.TempDir()
	if code, _, stderr := bake(t, f, dir, nil, "--prompt", "first"); code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	old := filepath.Join(dir, "bakeoff.json")
	stamp := time.Date(2026, 11, 22, 9, 15, 0, 0, time.Local)
	if err := os.Chtimes(old, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := bake(t, f, dir, nil, "--prompt", "second")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	kept := filepath.Join(dir, "bakeoff.20261122-091500.json")
	data, err := os.ReadFile(kept)
	if err != nil {
		t.Fatalf("the first run's results were not kept: %v\n%s", err, stderr)
	}
	if !strings.Contains(string(data), `"prompt": "first"`) || readReport(t, dir).Prompt != "second" {
		t.Errorf("kept %s; bakeoff.json is now %q", data, readReport(t, dir).Prompt)
	}
	if !strings.Contains(stderr, "kept the last run's") {
		t.Errorf("stderr does not say the old results were kept:\n%s", stderr)
	}
}

func TestAServerWithoutFilesLeavesFilesBlank(t *testing.T) {
	f := newFake(t, harness("claude-code", "sonnet", func(string) fakeTask {
		return fakeTask{answer: "ok", files: []string{"a.go"}}
	}))
	f.set(func(f *fakeServer) { f.caps.FilesOutput = false })
	dir := t.TempDir()
	code, _, stderr := bake(t, f, dir, nil, "--prompt", "hi")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	if c := readReport(t, dir).Contestants[0]; c.Files != nil {
		t.Errorf("files = %v on a server that does not keep them; want null", c.Files)
	}
	if !strings.Contains(stderr, "FILES stays blank") {
		t.Errorf("stderr:\n%s", stderr)
	}
}

func TestFlagsAreChecked(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "one of --prompt and --prompt-file"},
		{[]string{"--prompt", "a", "--prompt-file", "b"}, "one of --prompt and --prompt-file"},
		{[]string{"--prompt", "  "}, "the task is empty"},
		{[]string{"--prompt", "a", "--harness", "=opus"}, "names a model and no harness"},
		{[]string{"--prompt", "a", "--harness", "claude-code="}, "names no model after the ="},
		{[]string{"--prompt", "a", "--max-step", "-2"}, "--max-step must be 0 or more"},
		{[]string{"--prompt", "a", "--out", "x", "--summary", "x"}, "name the same file"},
		{[]string{"--prompt", "a", "extra"}, `unexpected argument "extra"`},
	} {
		var stderr strings.Builder
		code := run(tc.args, func(string) string { return "" }, nil, &strings.Builder{}, &stderr)
		if code != exitSetup || !strings.Contains(stderr.String(), tc.want) {
			t.Errorf("%q: exit %d, stderr %q; want %d and %q", tc.args, code, stderr.String(), exitSetup, tc.want)
		}
	}
}

// $UHP_BASE_URL pointing at something that is not a UHP server is a setup
// error with the address in it.
func TestAServerThatIsNotUHPIsASetupError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	env := map[string]string{"UHP_BASE_URL": srv.URL + "/"}
	var stderr strings.Builder
	code := run([]string{"--prompt", "hi"}, func(k string) string { return env[k] }, nil, &strings.Builder{}, &stderr)
	if code != exitSetup || !strings.Contains(stderr.String(), "reading "+srv.URL+"/v1/uhp: 404") {
		t.Errorf("exit %d, stderr %q", code, stderr.String())
	}
}
