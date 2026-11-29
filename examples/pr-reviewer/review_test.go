package main

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

func TestReviewPrintsTheAgentsLastMessage(t *testing.T) {
	t.Parallel()
	const review = "The change retries the upload.\n\n1. `upload/upload.go:30`: the 503's body is never closed."
	f := newFakeUHP(t, says(review))
	diff := sampleDiff(t)
	code, stdout, stderr := runCmd(t, f, diff, "review", "--harness", "claude-code")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	want := review + "\n\n_An agent wrote this review from the diff alone (claude-code, fake-model). " +
		"It comments, and never approves or merges._\n"
	if stdout != want {
		t.Errorf("stdout:\n%s\nwant:\n%s", stdout, want)
	}
	started := f.startedSoFar()
	if len(started) != 1 {
		t.Fatalf("%d tasks, want 1", len(started))
	}
	task := started[0]
	if task.attached[diffFile] != diff {
		t.Errorf("change.diff is not the diff on stdin")
	}
	if task.text != reviewText || strings.Contains(task.text, "upload") {
		t.Errorf("the task asks %q; the diff belongs in the file", task.text)
	}
	if _, ok := task.attached[aboutFile]; ok {
		t.Errorf("a diff on stdin came with pull-request.md")
	}
	for _, part := range []string{"harness \"pr-reviewer claude-code ", "created", "change.diff: " + size(int64(len(diff))),
		"the agent calls Read", "reviewed in"} {
		if !strings.Contains(stderr, part) {
			t.Errorf("stderr lacks %q:\n%s", part, stderr)
		}
	}
}

// On most bases nothing in the stream says where the agent's narration ends
// and its review begins: the review begins at its heading.
func TestReviewTakesTheReviewFromItsHeading(t *testing.T) {
	t.Parallel()
	const review = "### Summary\nIt retries the upload.\n\n### Findings\n1. `upload/upload.go:30`: the 503's body is never closed."
	f := newFakeUHP(t, func(fakeTask) fakeReply {
		return fakeReply{steps: []fakeStep{{text: "I'll read the diff first."}, {text: review}}}
	})
	code, stdout, stderr := runCmd(t, f, sampleDiff(t), "review", "--harness", "claude-code")
	if code != exitDone || !strings.HasPrefix(stdout, review+"\n\n_An agent wrote") {
		t.Errorf("exit %d, stdout:\n%s\n%s", code, stdout, stderr)
	}
}

func TestReviewMakesALockedDownHarnessOnce(t *testing.T) {
	t.Parallel()
	f := newFakeUHP(t, says("Looks right."))
	for range 2 {
		if code, _, stderr := runCmd(t, f, sampleDiff(t), "review", "--harness", "claude-code"); code != exitDone {
			t.Fatalf("exit %d\n%s", code, stderr)
		}
	}
	created := f.createdSoFar()
	if len(created) != 1 {
		t.Fatalf("%d harnesses made, want 1", len(created))
	}
	spec := created[0]
	want, _ := harnessSpec("claude-code")
	if spec.Name != want.Name || !strings.HasPrefix(spec.Name, "pr-reviewer claude-code ") {
		t.Errorf("named %q, want %q", spec.Name, want.Name)
	}
	for _, tool := range []string{"Bash", "Edit", "Write", "NotebookEdit", "WebFetch", "WebSearch"} {
		if !slices.Contains(spec.DisabledTools, tool) {
			t.Errorf("%s is not blocked: %q", tool, spec.DisabledTools)
		}
	}
	if spec.MaxStep == nil || *spec.MaxStep != 40 || spec.TimeoutSeconds == nil || *spec.TimeoutSeconds != 900 {
		t.Errorf("budgets %v steps, %v seconds; want 40 and 900", spec.MaxStep, spec.TimeoutSeconds)
	}
	if spec.SystemPrompt != systemPrompt {
		t.Errorf("the system prompt is not the reviewer's")
	}
	for _, task := range f.startedSoFar() {
		if task.harness != "chrn_1" {
			t.Errorf("a review ran on %q, not on the reviewer harness", task.harness)
		}
	}
}

func TestReviewRefusesAHarnessThatIsNotLockedDown(t *testing.T) {
	t.Parallel()
	for name, tamper := range map[string]func(*uhp.Harness){
		"a tool unblocked": func(h *uhp.Harness) {
			h.DisabledTools = slices.DeleteFunc(slices.Clone(h.DisabledTools), func(s string) bool { return s == "Bash" })
		},
		"an MCP server added": func(h *uhp.Harness) {
			h.McpServers = []uhp.McpServer{{Name: "deploy", URL: "https://mcp.example.com"}}
		},
	} {
		f := newFakeUHP(t, says("Looks right."))
		f.tamper = tamper
		code, stdout, stderr := runCmd(t, f, sampleDiff(t), "review", "--harness", "claude-code")
		if code != exitSetup || stdout != "" || !strings.Contains(stderr, "pr-reviewer makes it again") {
			t.Errorf("%s: exit %d, stdout %q\n%s", name, code, stdout, stderr)
		}
		if n := len(f.postsSoFar()); n != 0 {
			t.Errorf("%s: %d tasks sent on a harness that is not locked down", name, n)
		}
	}
}

func TestReviewRefusesAnAgentItCannotLockDown(t *testing.T) {
	t.Parallel()
	f := newFakeUHP(t, says("Looks right."))
	code, _, stderr := runCmd(t, f, sampleDiff(t), "review", "--harness", "hermes")
	if code != exitSetup || !strings.Contains(stderr, `cannot lock down an agent on "hermes"`) ||
		!strings.Contains(stderr, "claude-code, codex, grok-cli, opencode and pi") {
		t.Errorf("exit %d\n%s", code, stderr)
	}

	code, _, stderr = runCmd(t, f, sampleDiff(t), "review", "--harness", "codex")
	if code != exitSetup || !strings.Contains(stderr, "Pass --unlocked") {
		t.Errorf("codex without --unlocked: exit %d\n%s", code, stderr)
	}
	code, _, stderr = runCmd(t, f, sampleDiff(t), "review", "--harness", "codex", "--unlocked")
	if code != exitDone || !strings.Contains(stderr, "codex cannot block tools") {
		t.Errorf("codex with --unlocked: exit %d\n%s", code, stderr)
	}
	if created := f.createdSoFar(); len(created) != 1 || created[0].Base != "codex" {
		t.Errorf("harnesses made: %+v", created)
	}
}

func TestReviewOfNothing(t *testing.T) {
	t.Parallel()
	f := newFakeUHP(t, says("Looks right."))
	for _, stdin := range []string{"", " \n\t\n"} {
		code, _, stderr := runCmd(t, f, stdin, "review", "--harness", "claude-code")
		if code != exitSetup || !strings.Contains(stderr, "the diff is empty") {
			t.Errorf("stdin %q: exit %d\n%s", stdin, code, stderr)
		}
	}
	code, _, stderr := runCmd(t, f, sampleDiff(t), "review", "--harness", "claude-code", "--max-diff", "100")
	if code != exitSetup || !strings.Contains(stderr, "the diff is over 100 bytes") {
		t.Errorf("a diff over --max-diff: exit %d\n%s", code, stderr)
	}
	if n := len(f.postsSoFar()); n != 0 {
		t.Errorf("%d tasks sent", n)
	}
}

func TestReviewThatStopsShortPrintsNothing(t *testing.T) {
	t.Parallel()
	f := newFakeUHP(t, func(fakeTask) fakeReply {
		return fakeReply{steps: []fakeStep{{call: "Read"}, {text: "1. The first finding"}},
			status: uhp.StatusIncomplete, reason: "max_step"}
	})
	code, stdout, stderr := runCmd(t, f, sampleDiff(t), "review", "--harness", "claude-code")
	if code != exitProblems || stdout != "" || !strings.Contains(stderr, "the review ended incomplete") ||
		!strings.Contains(stderr, "stopped by max_step") {
		t.Errorf("exit %d, stdout %q\n%s", code, stdout, stderr)
	}

	f = newFakeUHP(t, func(fakeTask) fakeReply { return fakeReply{steps: []fakeStep{{call: "Read"}}} })
	code, stdout, stderr = runCmd(t, f, sampleDiff(t), "review", "--harness", "claude-code")
	if code != exitProblems || stdout != "" || !strings.Contains(stderr, "the agent wrote no review") {
		t.Errorf("no review: exit %d, stdout %q\n%s", code, stdout, stderr)
	}
}

func TestReviewNeedsWhatItUses(t *testing.T) {
	t.Parallel()
	f := newFakeUHP(t, says("Looks right."))
	f.setCaps(func(c *uhp.Capabilities) { c.FilesInput = false })
	code, _, stderr := runCmd(t, f, sampleDiff(t), "review", "--harness", "claude-code")
	if code != exitSetup || !strings.Contains(stderr, "files_input is false") || !strings.Contains(stderr, "UHP_WORKSPACE") {
		t.Errorf("no files in: exit %d\n%s", code, stderr)
	}

	f = newFakeUHP(t, says("Looks right."))
	f.setCaps(func(c *uhp.Capabilities) { c.SessionSharing = false })
	code, _, stderr = runCmd(t, f, sampleDiff(t), "review", "--harness", "claude-code", "--share")
	if code != exitSetup || !strings.Contains(stderr, "UHP_SESSION_SHARING=1") {
		t.Errorf("--share without sharing: exit %d\n%s", code, stderr)
	}

	f = newFakeUHP(t, says("Looks right."))
	f.setCaps(func(c *uhp.Capabilities) { c.HarnessManagement = false })
	code, _, stderr = runCmd(t, f, sampleDiff(t), "review", "--harness", "claude-code")
	if code != exitSetup || !strings.Contains(stderr, "harness_management is false") {
		t.Errorf("no harness management: exit %d\n%s", code, stderr)
	}
	if n := len(f.postsSoFar()); n != 0 {
		t.Errorf("%d tasks sent", n)
	}

	code, _, stderr = runCmd(t, f, sampleDiff(t), "review", "--harness", "nobody")
	if code != exitSetup || !strings.Contains(stderr, `the server has no harness "nobody"; it has claude-code, pi, codex, hermes`) {
		t.Errorf("an unknown harness: exit %d\n%s", code, stderr)
	}
}

func TestReviewWithAShareLink(t *testing.T) {
	t.Parallel()
	f := newFakeUHP(t, says("Looks right."))
	code, stdout, stderr := runCmd(t, f, sampleDiff(t), "review", "--harness", "claude-code", "--share")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	shares := f.sharesSoFar()
	if len(shares) != 1 {
		t.Fatalf("%d sessions shared, want 1", len(shares))
	}
	if link := f.srv.URL + "/v1/shares/shr_" + shares[0]; !strings.Contains(stdout, "[The whole run]("+link+") is public") {
		t.Errorf("stdout lacks the link %s:\n%s", link, stdout)
	}
}

func TestReviewOnAServerThatCannotStream(t *testing.T) {
	t.Parallel()
	f := newFakeUHP(t, says("1. A finding."))
	f.setCaps(func(c *uhp.Capabilities) { c.Streaming = false })
	code, stdout, stderr := runCmd(t, f, sampleDiff(t), "review", "--harness", "claude-code")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	// Without a stream there is no telling where the review began, so all of
	// the agent's text is the review.
	if !strings.HasPrefix(stdout, "I'll read the diff.1. A finding.") {
		t.Errorf("stdout:\n%s", stdout)
	}
	if !strings.Contains(stderr, "does not stream") {
		t.Errorf("no warning that it cannot be stopped:\n%s", stderr)
	}
}

func TestReviewRetriesUnderOneKey(t *testing.T) {
	t.Parallel()
	f := newFakeUHP(t, says("Looks right."))
	f.refuseNext(http.StatusServiceUnavailable, http.StatusServiceUnavailable)
	code, _, stderr := runCmd(t, f, sampleDiff(t), "review", "--harness", "claude-code")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	posts := f.postsSoFar()
	if len(posts) != 3 || posts[0] != posts[1] || posts[1] != posts[2] || !strings.HasPrefix(posts[0], "pr-reviewer-") {
		t.Errorf("POST keys %q, want one key three times", posts)
	}
	if n := len(f.startedSoFar()); n != 1 {
		t.Errorf("%d tasks started, want 1", n)
	}
}

func TestReviewBudgetsGoWithTheTask(t *testing.T) {
	t.Parallel()
	f := newFakeUHP(t, says("Looks right."))
	code, _, stderr := runCmd(t, f, sampleDiff(t), "review", "--harness", "claude-code",
		"--max-step", "5", "--timeout", "90s", "--model", "claude-opus-5")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	task := f.startedSoFar()[0]
	if task.maxStep == nil || *task.maxStep != 5 || task.timeout == nil || *task.timeout != 90 || task.model != "claude-opus-5" {
		t.Errorf("the task carried max_step %v, timeout %v, model %q", task.maxStep, task.timeout, task.model)
	}
}

func TestReviewDefusesMentions(t *testing.T) {
	t.Parallel()
	f := newFakeUHP(t, says("@alice and @octo-org/security should look; see `@Override`."))
	code, stdout, _ := runCmd(t, f, sampleDiff(t), "review", "--harness", "claude-code")
	if code != exitDone || !strings.HasPrefix(stdout, "@\u200balice and @\u200bocto-org/security should look; see `@Override`.") {
		t.Errorf("exit %d, stdout:\n%q", code, stdout)
	}
}

func TestReviewFlags(t *testing.T) {
	t.Parallel()
	f := newFakeUHP(t, says("Looks right."))
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"review"}, "--harness is required"},
		{[]string{"review", "--harness", "claude-code", "main"}, `unexpected argument "main"`},
		{[]string{"review", "--harness", "claude-code", "--max-step", "-2"}, "--max-step must be 0 or more"},
		{[]string{"review", "--harness", "claude-code", "--base", "--output=/tmp/x"}, "looks like an option"},
		{[]string{"nonsense"}, `there is no command "nonsense"`},
	} {
		code, _, stderr := runCmd(t, f, sampleDiff(t), c.args...)
		if code != exitSetup || !strings.Contains(stderr, c.want) {
			t.Errorf("%q: exit %d\n%s", c.args, code, stderr)
		}
	}
	if code, stdout, _ := runCmd(t, f, "", "help"); code != exitDone || !strings.Contains(stdout, "pr-reviewer review") {
		t.Errorf("help: exit %d", code)
	}
}

// Stopping a review cancels its task on the server, where stopping it counts.
func TestStoppingAReviewCancelsItsTask(t *testing.T) {
	t.Parallel()
	f := newFakeUHP(t, func(fakeTask) fakeReply { return fakeReply{steps: []fakeStep{{call: "Read"}}, block: true} })
	r := testReviewer(t, f)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := r.run(ctx, change{diff: []byte(sampleDiff(t)), text: reviewText, key: newKey()}, t.Logf)
		done <- err
	}()
	var id string
	eventually(t, "the task to start", func() bool { id = f.running(); return id != "" })
	stop()
	if err := <-done; !errors.Is(err, errStopped) {
		t.Fatalf("run returned %v, want errStopped", err)
	}
	if !slices.Contains(f.cancelsSoFar(), id) || f.status(id) != uhp.StatusCancelled {
		t.Errorf("the task is %s; cancels %q", f.status(id), f.cancelsSoFar())
	}
}

// A review stopped before the server has named its task is cancelled as soon
// as the server names it, not left running.
func TestAReviewStoppedBeforeItsTaskIsNamedIsCancelledWhenItIs(t *testing.T) {
	t.Parallel()
	f := newFakeUHP(t, func(fakeTask) fakeReply { return fakeReply{steps: []fakeStep{{call: "Read"}}, block: true} })
	gate := make(chan struct{})
	f.gate = gate
	r := testReviewer(t, f)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := r.run(ctx, change{diff: []byte(sampleDiff(t)), text: reviewText, key: newKey()}, t.Logf)
		done <- err
	}()
	var id string
	eventually(t, "the task to start", func() bool { id = f.running(); return id != "" })
	stop()
	time.Sleep(20 * time.Millisecond) // the stop lands while the stream has not named the task
	if n := len(f.cancelsSoFar()); n != 0 {
		t.Fatalf("%d cancels before the task was named", n)
	}
	close(gate)
	if err := <-done; !errors.Is(err, errStopped) {
		t.Fatalf("run returned %v, want errStopped", err)
	}
	if !slices.Contains(f.cancelsSoFar(), id) || f.status(id) != uhp.StatusCancelled {
		t.Errorf("the task is %s; cancels %q", f.status(id), f.cancelsSoFar())
	}
}

func testReviewer(t *testing.T, f *fakeUHP) *reviewer {
	t.Helper()
	cl := f.client()
	h, _, err := ensureHarness(context.Background(), cl, f.caps, "claude-code", false)
	if err != nil {
		t.Fatal(err)
	}
	return &reviewer{client: cl, harness: h, streaming: true, cancels: true, maxStep: -1,
		retries: 2, retryBase: time.Millisecond, pollEvery: 5 * time.Millisecond}
}
