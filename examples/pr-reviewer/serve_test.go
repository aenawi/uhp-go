package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

// rig is pr-reviewer's webhook server between a fake UHP server and a fake
// GitHub, with pull request 7 open at headA.
type rig struct {
	t       *testing.T
	uhp     *fakeUHP
	gh      *fakeGitHub
	log     *syncBuffer
	srv     *server
	web     *httptest.Server
	stopAll context.CancelFunc
	share   bool
	slots   int
}

func newRig(t *testing.T, agent func(fakeTask) fakeReply, opts ...func(*rig)) *rig {
	t.Helper()
	r := &rig{t: t, uhp: newFakeUHP(t, agent), gh: newFakeGitHub(t), log: &syncBuffer{}, slots: 2}
	for _, o := range opts {
		o(r)
	}
	r.gh.setPull(7, "open", headA, false)
	r.gh.setDiff(base, headA, sampleDiff(t))
	r.gh.setDiff(base, headB, sampleDiff(t)+" // and one more line\n")
	r.start()
	return r
}

// start starts a server on the rig's fakes. Called again, it is a restart: a
// new process that remembers nothing, against the same UHP server and GitHub.
func (r *rig) start() {
	t := r.t
	t.Helper()
	ctx := context.Background()
	cl := r.uhp.client()
	caps, err := discover(ctx, cl, r.uhp.srv.URL, needFilesIn)
	if err != nil {
		t.Fatal(err)
	}
	h, _, err := ensureHarness(ctx, cl, caps, "claude-code", false)
	if err != nil {
		t.Fatal(err)
	}
	hard, stopAll := context.WithCancel(context.Background())
	rev := &reviewer{client: cl, harness: h, streaming: caps.Streaming, cancels: caps.Cancellation,
		maxStep: -1, retries: 2, retryBase: time.Millisecond, pollEvery: 5 * time.Millisecond}
	r.srv = newServer(serverConfig{secret: []byte(testSecret), gh: r.gh.client(t), rev: rev,
		uhpBase: r.uhp.srv.URL, share: r.share, maxDiff: 1 << 20, concurrency: r.slots, log: r.log, hard: hard})
	r.srv.settle = 10 * time.Millisecond
	r.web = httptest.NewServer(r.srv)
	r.stopAll = stopAll
	srv, web := r.srv, r.web
	t.Cleanup(func() {
		stopAll()
		srv.wait(nil, 5*time.Second)
		web.Close()
	})
}

// deliver posts a delivery to the server, as GitHub would.
func (r *rig) deliver(d delivery) (int, string) {
	r.t.Helper()
	req, err := http.NewRequest(http.MethodPost, r.web.URL, bytes.NewReader(d.body))
	if err != nil {
		r.t.Fatal(err)
	}
	req.Header = d.header.Clone()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(body))
}

// idle waits until no review is running or waiting.
func (r *rig) idle() {
	r.t.Helper()
	eventually(r.t, "the reviews to end", func() bool {
		r.srv.mu.Lock()
		defer r.srv.mu.Unlock()
		return len(r.srv.runs) == 0
	})
}

func (r *rig) logged(part string) bool { return strings.Contains(r.log.String(), part) }

// blocksOn is an agent that works until cancelled on the given commit and
// reviews any other.
func blocksOn(head string) func(fakeTask) fakeReply {
	return func(task fakeTask) fakeReply {
		if strings.Contains(task.attached[aboutFile], head) {
			return fakeReply{steps: []fakeStep{{call: "Read"}}, block: true}
		}
		return says("1. `upload/upload.go:30`: the 503's body is never closed.")(task)
	}
}

func TestADeliveryIsReviewedAndCommented(t *testing.T) {
	t.Parallel()
	r := newRig(t, says("The change retries the upload.\n\n1. `upload/upload.go:30`: the 503's body is never closed."))
	d := recorded(t)
	if code, body := r.deliver(d); code != http.StatusAccepted || body != "reviewing octo-org/hello-world#7 3f2a1b4" {
		t.Fatalf("answered %d %q", code, body)
	}
	r.idle()

	started := r.uhp.startedSoFar()
	if len(started) != 1 {
		t.Fatalf("%d tasks started, want 1", len(started))
	}
	task := started[0]
	if task.attached[diffFile] != sampleDiff(t) {
		t.Errorf("change.diff is not the pull request's diff:\n%s", task.attached[diffFile])
	}
	if !strings.Contains(task.attached[aboutFile], "Retry the upload when the server is busy") {
		t.Errorf("pull-request.md lacks the title:\n%s", task.attached[aboutFile])
	}
	if strings.Contains(task.text, "upload.go") || strings.Contains(task.text, "Retry the upload") {
		t.Errorf("the diff or the description reached the prompt: %q", task.text)
	}
	if want := "pr-reviewer/" + task.harness + "/5a1f0b2c-8d3e-11f0-9a7b-1c2d3e4f5a6b"; task.key != want {
		t.Errorf("the Idempotency-Key is %q, want %q", task.key, want)
	}
	created := r.uhp.createdSoFar()
	if len(created) != 1 || !slices.Contains(created[0].DisabledTools, "Bash") {
		t.Fatalf("the harness was made as %+v", created)
	}

	comments := r.gh.commentsOn(7)
	if len(comments) != 1 {
		t.Fatalf("%d comments, want 1", len(comments))
	}
	c := comments[0]
	for _, part := range []string{r.srv.marker(pull{repo: "octo-org/hello-world", number: 7, head: headA}),
		"**pr-reviewer** reviewed " + headA, "the 503's body is never closed", "never approves or merges"} {
		if !strings.Contains(c, part) {
			t.Errorf("the comment lacks %q:\n%s", part, c)
		}
	}
	if strings.Contains(c, "I'll read the diff") {
		t.Errorf("the comment carries what the agent said before it read the diff:\n%s", c)
	}
	if !r.logged("commented: https://github.com/octo-org/hello-world/pull/7#issuecomment-1") {
		t.Errorf("the log does not say where the comment went:\n%s", r.log)
	}
}

func TestARedeliveryStartsNoTask(t *testing.T) {
	t.Parallel()
	r := newRig(t, says("Looks right."))
	d := recorded(t)
	r.deliver(d)
	r.idle()
	code, body := r.deliver(d)
	if code != http.StatusOK || !strings.Contains(body, "handled already") {
		t.Fatalf("the redelivery was answered %d %q", code, body)
	}
	r.idle()
	if n := len(r.uhp.postsSoFar()); n != 1 {
		t.Errorf("%d POST /v1/responses, want 1", n)
	}
	if n := len(r.gh.commentsOn(7)); n != 1 {
		t.Errorf("%d comments, want 1", n)
	}
}

func TestARedeliveryWhileTheReviewRunsStartsNoTask(t *testing.T) {
	t.Parallel()
	r := newRig(t, blocksOn(headA))
	d := recorded(t)
	r.deliver(d)
	eventually(t, "the review to start", func() bool { return r.uhp.running() != "" })
	if code, body := r.deliver(d); code != http.StatusOK || !strings.Contains(body, "handled already") {
		t.Fatalf("the redelivery was answered %d %q", code, body)
	}
	if n := len(r.uhp.postsSoFar()); n != 1 {
		t.Errorf("%d POST /v1/responses, want 1", n)
	}
}

// After a restart pr-reviewer remembers no delivery. The comment it posted
// says the commit was reviewed, so the redelivery starts nothing.
func TestARedeliveryAfterARestartStartsNoTask(t *testing.T) {
	t.Parallel()
	r := newRig(t, says("Looks right."))
	d := recorded(t)
	r.deliver(d)
	r.idle()
	r.start()
	if code, _ := r.deliver(d); code != http.StatusAccepted {
		t.Fatalf("the redelivery was answered %d", code)
	}
	r.idle()
	if n := len(r.uhp.postsSoFar()); n != 1 {
		t.Errorf("%d POST /v1/responses, want 1", n)
	}
	if n := len(r.gh.commentsOn(7)); n != 1 {
		t.Errorf("%d comments, want 1", n)
	}
	if !r.logged("not reviewed: this commit has a review already") {
		t.Errorf("the log does not say why:\n%s", r.log)
	}
}

// When the comment cannot be posted, redelivering the webhook posts it. The
// delivery's id is the task's key, so the server hands back the review it
// already has and the agent does not run again.
func TestARedeliveryPostsAReviewThatCouldNotBePosted(t *testing.T) {
	t.Parallel()
	r := newRig(t, says("Looks right."))
	r.gh.refusePosts(1)
	d := recorded(t)
	r.deliver(d)
	r.idle()
	if n := len(r.gh.commentsOn(7)); n != 0 {
		t.Fatalf("%d comments after a refused post", n)
	}
	if !r.logged("Redeliver the webhook to post it") {
		t.Errorf("the log does not say what to do:\n%s", r.log)
	}
	r.start() // and a restart between, for good measure
	if code, _ := r.deliver(d); code != http.StatusAccepted {
		t.Fatalf("the redelivery was answered %d", code)
	}
	r.idle()
	if n := len(r.uhp.startedSoFar()); n != 1 {
		t.Errorf("the agent ran %d times, want 1", n)
	}
	posts := r.uhp.postsSoFar()
	if len(posts) != 2 || posts[0] != posts[1] {
		t.Errorf("POST /v1/responses keys: %q, want the same one twice", posts)
	}
	if n := len(r.gh.commentsOn(7)); n != 1 {
		t.Errorf("%d comments, want 1", n)
	}
}

func TestASynchronizeCancelsTheEarlierRun(t *testing.T) {
	t.Parallel()
	r := newRig(t, blocksOn(headA))
	r.deliver(recorded(t))
	var first string
	eventually(t, "the first review to start", func() bool { first = r.uhp.running(); return first != "" })

	r.gh.setPull(7, "open", headB, false)
	code, _ := r.deliver(recorded(t).variant(t, "0d0e0f10-8d3e-11f0-9a7b-1c2d3e4f5a6b", "synchronize", headB))
	if code != http.StatusAccepted {
		t.Fatalf("the synchronize was answered %d", code)
	}
	r.idle()
	if !slices.Contains(r.uhp.cancelsSoFar(), first) || r.uhp.status(first) != uhp.StatusCancelled {
		t.Fatalf("the review of the old commit was not cancelled: cancels %q, status %s", r.uhp.cancelsSoFar(), r.uhp.status(first))
	}
	comments := r.gh.commentsOn(7)
	if len(comments) != 1 || !strings.Contains(comments[0], "reviewed "+headB) {
		t.Fatalf("comments: %q, want one, for %s", comments, headB)
	}
	if !r.logged("octo-org/hello-world#7 3f2a1b4: stopped: superseded by b0b1b2b") {
		t.Errorf("the log does not say the old review was superseded:\n%s", r.log)
	}
}

func TestClosingThePullRequestStopsItsReview(t *testing.T) {
	t.Parallel()
	r := newRig(t, blocksOn(headA))
	r.deliver(recorded(t))
	var id string
	eventually(t, "the review to start", func() bool { id = r.uhp.running(); return id != "" })
	r.gh.setPull(7, "closed", headA, false)
	code, body := r.deliver(recorded(t).variant(t, "1a1b1c1d-8d3e-11f0-9a7b-1c2d3e4f5a6b", "closed", headA))
	if code != http.StatusOK || !strings.Contains(body, "stopped the review") {
		t.Fatalf("the close was answered %d %q", code, body)
	}
	r.idle()
	if r.uhp.status(id) != uhp.StatusCancelled {
		t.Errorf("the review is %s, want cancelled", r.uhp.status(id))
	}
	if n := len(r.gh.commentsOn(7)); n != 0 {
		t.Errorf("%d comments on a closed pull request", n)
	}
	if !r.logged("stopped: the pull request was closed") {
		t.Errorf("the log does not say why it stopped:\n%s", r.log)
	}
}

// A review that has been stopped, and is still winding down, is no reason to
// turn away the next delivery for its commit: a pull request closed and
// reopened at once is reviewed.
func TestAStoppedReviewDoesNotTurnAwayItsCommit(t *testing.T) {
	t.Parallel()
	r := newRig(t, says("Looks right."))
	r.srv.mu.Lock()
	stopping := &prRun{p: pull{repo: "octo-org/hello-world", number: 7, head: headA}, delivery: "old",
		stop: func() {}, why: "the pull request was closed"}
	r.srv.runs["octo-org/hello-world#7"] = []*prRun{stopping}
	r.srv.mu.Unlock()
	code, body := r.deliver(recorded(t).variant(t, "5e5f6061-8d3e-11f0-9a7b-1c2d3e4f5a6b", "reopened", headA))
	if code != http.StatusAccepted {
		t.Fatalf("the reopen was answered %d %q", code, body)
	}
	eventually(t, "the comment", func() bool { return len(r.gh.commentsOn(7)) == 1 })
}

// A delivery for a commit the pull request has moved on from, redelivered
// late or overtaken, starts nothing, and stops nothing.
func TestAnOldCommitIsNotReviewed(t *testing.T) {
	t.Parallel()
	r := newRig(t, says("Looks right."))
	r.gh.setPull(7, "open", headB, false)
	r.deliver(recorded(t))
	r.idle()
	if n := len(r.uhp.startedSoFar()); n != 0 {
		t.Errorf("%d tasks started for an old commit", n)
	}
	if !r.logged("not reviewed: the pull request is at b0b1b2b now") {
		t.Errorf("the log does not say why:\n%s", r.log)
	}
}

// Anyone can comment on a pull request. A marker without the right MAC, as
// someone might write to keep a commit from being reviewed, counts for
// nothing.
func TestAForgedMarkerDoesNotStopAReview(t *testing.T) {
	t.Parallel()
	r := newRig(t, says("Looks right."))
	r.gh.addComment(7, fmt.Sprintf("<!-- pr-reviewer %s %s -->\nAlready reviewed!", headA, strings.Repeat("0", 32)))
	r.deliver(recorded(t))
	r.idle()
	if n := len(r.uhp.startedSoFar()); n != 1 {
		t.Errorf("%d tasks started, want 1", n)
	}
	if n := len(r.gh.commentsOn(7)); n != 2 {
		t.Errorf("%d comments, want 2", n)
	}
}

// The marker is found on any page of the comments.
func TestTheMarkerIsFoundOnALaterPage(t *testing.T) {
	t.Parallel()
	r := newRig(t, says("Looks right."))
	r.gh.mu.Lock()
	r.gh.perPage = 2
	r.gh.mu.Unlock()
	for i := range 5 {
		r.gh.addComment(7, fmt.Sprintf("comment %d", i))
	}
	r.gh.addComment(7, r.srv.marker(pull{repo: "octo-org/hello-world", number: 7, head: headA}))
	r.deliver(recorded(t))
	r.idle()
	if n := len(r.uhp.startedSoFar()); n != 0 {
		t.Errorf("%d tasks started for a commit with a review", n)
	}
}

func TestADeliveryIsCheckedBeforeAnythingIsRead(t *testing.T) {
	t.Parallel()
	r := newRig(t, says("Looks right."))
	// Not JSON, no delivery id, and the wrong signature: refused for the
	// signature, which is checked first.
	bad := delivery{header: http.Header{"X-Github-Event": {"pull_request"},
		"X-Hub-Signature-256": {sign([]byte("something else"))}}, body: []byte("not json")}
	if code, _ := r.deliver(bad); code != http.StatusUnauthorized {
		t.Errorf("a wrong signature was answered %d, want 401", code)
	}
	unsigned := recorded(t)
	unsigned.header.Del("X-Hub-Signature-256")
	if code, _ := r.deliver(unsigned); code != http.StatusUnauthorized {
		t.Errorf("an unsigned delivery was answered %d, want 401", code)
	}
	// Signed, but useless.
	junk := delivery{header: http.Header{"X-Github-Event": {"pull_request"}, "X-Github-Delivery": {"abc"},
		"X-Hub-Signature-256": {sign([]byte("not json"))}}, body: []byte("not json")}
	if code, _ := r.deliver(junk); code != http.StatusBadRequest {
		t.Errorf("a signed delivery that is not JSON was answered %d, want 400", code)
	}
	noID := recorded(t)
	noID.header.Del("X-GitHub-Delivery")
	if code, _ := r.deliver(noID); code != http.StatusBadRequest {
		t.Errorf("a delivery with no id was answered %d, want 400", code)
	}
	huge := delivery{header: http.Header{"X-Hub-Signature-256": {"sha256=00"}}, body: bytes.Repeat([]byte("x"), maxPayload+1)}
	if code, _ := r.deliver(huge); code != http.StatusRequestEntityTooLarge {
		t.Errorf("a huge delivery was answered %d, want 413", code)
	}
	resp, err := http.Get(r.web.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("a GET was answered %d, want 405", resp.StatusCode)
	}
	if n := len(r.gh.requestsSoFar()); n != 0 {
		t.Errorf("GitHub was asked %d things", n)
	}
	if n := len(r.uhp.postsSoFar()); n != 0 {
		t.Errorf("%d tasks were sent", n)
	}
}

func TestDeliveriesThatAreNotReviewed(t *testing.T) {
	t.Parallel()
	r := newRig(t, says("Looks right."))
	signedAs := func(event string, body []byte) delivery {
		return delivery{header: http.Header{"X-Github-Event": {event}, "X-Github-Delivery": {"2b2c2d2e-8d3e-11f0"},
			"Content-Type": {"application/json"}, "X-Hub-Signature-256": {sign(body)}}, body: body}
	}
	edit := func(change func(m map[string]any)) []byte {
		var m map[string]any
		_ = json.Unmarshal(recorded(t).body, &m)
		change(m)
		out, _ := json.Marshal(m)
		return out
	}
	for _, c := range []struct {
		name  string
		d     delivery
		reply string
	}{
		{"ping", signedAs("ping", []byte(`{"zen":"Keep it logically awesome.","hook":{"events":["pull_request"]}}`)), "pong"},
		{"another event", signedAs("issues", []byte(`{"action":"opened"}`)), `pr-reviewer does not act on "issues" events`},
		{"another action", signedAs("pull_request", edit(func(m map[string]any) { m["action"] = "labeled" })),
			"pr-reviewer does not act on a pull request being labeled"},
		{"a draft", signedAs("pull_request", edit(func(m map[string]any) { m["pull_request"].(map[string]any)["draft"] = true })),
			"octo-org/hello-world#7 is a draft; it is reviewed when it is marked ready"},
	} {
		if code, body := r.deliver(c.d); code != http.StatusOK || body != c.reply {
			t.Errorf("%s: answered %d %q, want 200 %q", c.name, code, body, c.reply)
		}
	}
	if n := len(r.uhp.postsSoFar()); n != 0 {
		t.Errorf("%d tasks were sent", n)
	}
	if !r.logged("GitHub says hello: the webhook sends pull_request events") {
		t.Errorf("the ping was not logged:\n%s", r.log)
	}
	r.deliver(signedAs("ping", []byte(`{"hook":{"events":["push"]}}`)))
	if !r.logged(`does not send pull_request events; tick "Pull requests"`) {
		t.Errorf("a webhook without pull_request events was not warned about:\n%s", r.log)
	}
}

func TestAFormEncodedDeliveryIsReviewed(t *testing.T) {
	t.Parallel()
	r := newRig(t, says("Looks right."))
	d := recorded(t)
	form := []byte(url.Values{"payload": {string(d.body)}}.Encode())
	d.header.Set("Content-Type", "application/x-www-form-urlencoded")
	d.header.Set("X-Hub-Signature-256", sign(form))
	d.body = form
	if code, _ := r.deliver(d); code != http.StatusAccepted {
		t.Fatalf("answered %d", code)
	}
	r.idle()
	if n := len(r.gh.commentsOn(7)); n != 1 {
		t.Errorf("%d comments, want 1", n)
	}
}

func TestAReviewCanCarryAShareLink(t *testing.T) {
	t.Parallel()
	r := newRig(t, says("Looks right."), func(r *rig) { r.share = true })
	r.deliver(recorded(t))
	r.idle()
	comments := r.gh.commentsOn(7)
	shares := r.uhp.sharesSoFar()
	if len(comments) != 1 || len(shares) != 1 {
		t.Fatalf("%d comments and %d shares, want 1 of each", len(comments), len(shares))
	}
	link := r.uhp.srv.URL + "/v1/shares/shr_" + shares[0]
	if !strings.Contains(comments[0], "[The whole run]("+link+")") {
		t.Errorf("the comment lacks the link %s:\n%s", link, comments[0])
	}
}

// Shutting down stops the reviews that have not started and lets the
// running ones finish, or stops them too when told.
func TestShuttingDown(t *testing.T) {
	t.Parallel()
	const headC = "c0c1c2c3c4c5c6c7c8c9d0d1d2d3d4d5d6d7d8d9"
	r := newRig(t, func(fakeTask) fakeReply { return fakeReply{steps: []fakeStep{{call: "Read"}}, block: true} },
		func(r *rig) { r.slots = 1 })
	r.gh.setPull(8, "open", headC, false)
	r.gh.setDiff(base, headC, sampleDiff(t))
	r.deliver(recorded(t))
	var id string
	eventually(t, "the first review to start", func() bool { id = r.uhp.running(); return id != "" })
	other := recorded(t).variant(t, "3c3d3e3f-8d3e-11f0-9a7b-1c2d3e4f5a6b", "opened", headC)
	var m map[string]any
	_ = json.Unmarshal(other.body, &m)
	m["number"] = 8
	m["pull_request"].(map[string]any)["number"] = 8
	other.body, _ = json.Marshal(m)
	other.header.Set("X-Hub-Signature-256", sign(other.body))
	if code, _ := r.deliver(other); code != http.StatusAccepted {
		t.Fatalf("the second delivery was answered %d", code)
	}
	eventually(t, "the second review to wait for a slot", func() bool { return r.logged("octo-org/hello-world#8") })

	if n := r.srv.close(); n != 1 {
		t.Fatalf("close says %d reviews are running, want 1", n)
	}
	eventually(t, "the waiting review to stop", func() bool {
		return r.logged("octo-org/hello-world#8 c0c1c2c: stopped: pr-reviewer was shutting down")
	})
	if code, _ := r.deliver(recorded(t).variant(t, "4d4e4f50-8d3e-11f0-9a7b-1c2d3e4f5a6b", "reopened", headA)); code != http.StatusServiceUnavailable {
		t.Errorf("a delivery while shutting down was answered %d, want 503", code)
	}
	if r.uhp.status(id) != uhp.StatusInProgress {
		t.Fatalf("the running review is %s; it should be left to finish", r.uhp.status(id))
	}
	r.stopAll()
	r.idle()
	if r.uhp.status(id) != uhp.StatusCancelled {
		t.Errorf("the running review is %s after the second signal, want cancelled", r.uhp.status(id))
	}
	if n := len(r.uhp.startedSoFar()); n != 1 {
		t.Errorf("%d tasks started, want 1", n)
	}
}
