package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

// The files a review attaches. The agent reads them in its working
// directory; the system prompt names them.
const (
	diffFile  = "change.diff"
	aboutFile = "pull-request.md"
)

// inputMessage and inputPart are a task's input as items, for a message that
// carries files. The protocol leaves input items untyped, and the uhp package
// with it, so these are this program's.
type inputMessage struct {
	Role    string      `json:"role"`
	Content []inputPart `json:"content"`
}

type inputPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	FileID   string `json:"file_id,omitempty"`
	Filename string `json:"filename,omitempty"`
}

// reviewer runs reviews on one harness.
type reviewer struct {
	client    *uhp.Client
	harness   *uhp.Harness
	streaming bool
	cancels   bool // the server can cancel a task

	model   string
	maxStep int           // -1: not sent
	timeout time.Duration // 0: not sent

	// How hard to try. Tests shorten them.
	retries   int
	retryBase time.Duration
	pollEvery time.Duration
}

// change is one thing to review.
type change struct {
	diff  []byte
	about []byte // pull-request.md, for a pull request; nil otherwise
	text  string // what the task asks, in the input beside the files
	key   string // the task's Idempotency-Key
}

// result is what came of a review task.
type result struct {
	resp    *uhp.Response // nil when no task was named
	review  string        // the agent's last message
	session string
	took    time.Duration
}

// errStopped is a review that was stopped: by Ctrl-C, by a newer push, or by
// its pull request closing.
var errStopped = errors.New("stopped")

// run uploads the change's files and runs one review task to its end.
//
// Stopping ctx stops the review on the server, where stopping it counts:
// dropping the connection would leave the agent working. It returns the
// result even when the review went wrong, as far as it got.
func (r *reviewer) run(ctx context.Context, c change, logf func(string, ...any)) (*result, error) {
	input, err := r.attach(ctx, c, logf)
	if err != nil {
		if ctx.Err() != nil {
			return &result{}, errStopped
		}
		return &result{}, err
	}
	req := uhp.CreateResponseRequest{
		Input:    input,
		Model:    r.model,
		Metadata: map[string]any{"harness_id": r.harness.ID},
	}
	if r.maxStep >= 0 {
		n := r.maxStep
		req.MaxStep = &n
	}
	if r.timeout > 0 {
		s := seconds(r.timeout)
		req.TimeoutSeconds = &s
	}

	started := time.Now()
	var resp *uhp.Response
	var sent, named bool
	var last string // what the agent wrote after its last tool call, where the stream said
	for attempt := 0; ; attempt++ {
		if ctx.Err() != nil {
			break
		}
		sent = true
		if r.streaming {
			resp, named, last, err = r.follow(ctx, req, c.key, logf)
		} else {
			resp, err = r.client.Create(ctx, req, c.key)
			named = err == nil
		}
		if err == nil || named || ctx.Err() != nil || !retryable(err) || attempt == r.retries {
			break
		}
		// The task may or may not have started. The same key makes that
		// safe: a server that has seen it hands back the same task.
		wait := r.retryBase << attempt
		logf("%v; trying again in %s", err, wait)
		if sleep(ctx, wait) != nil {
			break
		}
	}

	res := &result{took: time.Since(started).Round(time.Second)}
	if named {
		res.resp = resp
		res.session, _ = resp.Metadata["session_id"].(string)
		res.review = strings.TrimSpace(printable(reviewOf(answerText(resp), last)))
	}
	switch {
	case ctx.Err() != nil:
		if sent && !named {
			logf("the task had not been named, so it could not be stopped on the server; it may still run there")
		}
		return res, errStopped
	case err != nil:
		return res, err
	case resp.Status != uhp.StatusCompleted:
		return res, fmt.Errorf("the review ended %s after %s: %s", resp.Status, res.took, whyEnded(resp))
	case res.review == "":
		return res, errors.New("the agent wrote no review")
	}
	return res, nil
}

// attach uploads the change's files and returns an input that carries them
// beside the task's words. The diff is a file, never part of the prompt: it
// can be large, and it is someone else's text.
func (r *reviewer) attach(ctx context.Context, c change, logf func(string, ...any)) ([]inputMessage, error) {
	parts := []inputPart{{Type: "input_text", Text: c.text}}
	files := []struct {
		name string
		data []byte
	}{{diffFile, c.diff}, {aboutFile, c.about}}
	for _, f := range files {
		if f.data == nil {
			continue
		}
		up, err := r.client.Upload(ctx, f.name, bytes.NewReader(f.data))
		if err != nil {
			return nil, fmt.Errorf("uploading %s: %w", f.name, err)
		}
		logf("%s: %s (%s)", f.name, size(int64(len(f.data))), up.ID)
		parts = append(parts, inputPart{Type: "input_file", FileID: up.ID, Filename: f.name})
	}
	return []inputMessage{{Role: "user", Content: parts}}, nil
}

// follow streams a review task: its first event names it, and its last event
// is the result. The bool reports whether the task was named, after which the
// request must not be sent again. The string is what the agent wrote after its
// last tool call, on a server that names each call in the stream (on uhpd,
// claude-code's), and "" otherwise.
//
// The stream is not tied to ctx. Stopping a review is a Cancel sent to the
// server once the stream has named the task, and the stream then ends with the
// task's own last event. A review stopped before its first event is cancelled
// when that event arrives.
func (r *reviewer) follow(ctx context.Context, req uhp.CreateResponseRequest, key string, logf func(string, ...any)) (*uhp.Response, bool, string, error) {
	st, err := r.client.Stream(context.WithoutCancel(ctx), req, key)
	if err != nil {
		return nil, false, "", err
	}
	defer func() { _ = st.Close() }()
	stop := &stopper{r: r, logf: logf}
	defer stop.watch(ctx)()

	var first *uhp.Response
	var last strings.Builder
	for {
		ev, err := st.Next()
		if err != nil {
			if first == nil {
				if errors.Is(err, io.EOF) {
					err = errors.New("the stream ended before it named the task")
				}
				return nil, false, "", err
			}
			// The stream is a convenience over the stored response, so losing
			// it loses nothing but where the agent's tool calls fell.
			logf("lost the stream (%v); reading %s back", err, first.ID)
			resp, err := r.wait(ctx, first.ID)
			if resp == nil {
				return first, true, "", err
			}
			stop.ended()
			return resp, true, "", err
		}
		if first == nil && ev.Response != nil && ev.Response.ID != "" {
			first = ev.Response
			logf("the agent is working (%s)", first.ID)
			stop.named(first.ID)
		}
		switch {
		case ev.Type == uhp.EventOutputTextDelta:
			last.WriteString(ev.Delta)
		case ev.Type == uhp.EventOutputItemAdded && ev.Item != nil && ev.Item.Type == "function_call":
			logf("the agent calls %s", ev.Item.Name)
			last.Reset()
		case ev.IsTerminal() && ev.Response != nil:
			stop.ended()
			return ev.Response, true, last.String(), nil
		}
	}
}

// reviewOf finds the review in text, all that the agent wrote: from the
// first reviewStart on. An agent that did not begin its review the way it was
// asked to gets last, what it wrote after its last tool call, when the stream
// said where that was, and otherwise all of text.
//
// A response carries all of a task's text as one message, so what the agent
// says before it reads the diff ("I'll read the diff first.") runs into the
// review, on pi without so much as a line break. Only a base that names its
// tool calls in the stream says where its messages end, and on uhpd that is
// claude-code alone, which is why the heading is what is relied on.
func reviewOf(text, last string) string {
	if i := strings.Index(text, reviewStart); i >= 0 {
		return text[i:]
	}
	if strings.TrimSpace(last) != "" {
		return last
	}
	return text
}

// stopper cancels a streamed task on the server when its review is stopped:
// at once if the task has been named, or as soon as it is.
type stopper struct {
	r    *reviewer
	logf func(string, ...any)

	mu        sync.Mutex
	id        string
	stopped   bool
	over      bool // the task has ended, so there is nothing to cancel
	cancelled bool
}

// watch watches ctx until the returned function is called. That function
// waits for a cancel the watch started, and makes the cancel itself when ctx
// ended too close to the end of the stream for the watch to see it.
func (s *stopper) watch(ctx context.Context) func() {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		select {
		case <-ctx.Done():
			s.stop()
		case <-done:
		}
	})
	return func() {
		close(done)
		wg.Wait()
		if ctx.Err() != nil {
			s.stop() // a second stop changes nothing
		}
	}
}

func (s *stopper) ended() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.over = true
}

func (s *stopper) stop() {
	s.mu.Lock()
	s.stopped = true
	id := s.claim()
	s.mu.Unlock()
	if id != "" {
		s.r.cancel(id, s.logf)
	}
}

func (s *stopper) named(id string) {
	s.mu.Lock()
	s.id = id
	id = s.claim()
	s.mu.Unlock()
	if id != "" {
		s.r.cancel(id, s.logf)
	}
}

// claim returns the task to cancel, once: when it is named, stopped, and
// still running. The caller holds mu.
func (s *stopper) claim() string {
	if !s.stopped || s.id == "" || s.over || s.cancelled {
		return ""
	}
	s.cancelled = true
	return s.id
}

// cancel stops a task on the server.
func (r *reviewer) cancel(id string, logf func(string, ...any)) {
	if !r.cancels {
		logf("the server cannot cancel tasks, so %s carries on until it ends", id)
		return
	}
	ctx, done := context.WithTimeout(context.Background(), 30*time.Second)
	defer done()
	if _, err := r.client.Cancel(ctx, id); err != nil {
		logf("could not cancel %s: %v", id, err)
		return
	}
	logf("cancelled %s", id)
}

// wait reads a task back until it has ended. Get is the record of a task, and
// reading it is safe on any server, where sending the POST again is not.
func (r *reviewer) wait(ctx context.Context, id string) (*uhp.Response, error) {
	failures := 0
	for {
		resp, err := r.client.Get(ctx, id)
		switch {
		case err == nil && resp.Status != uhp.StatusInProgress:
			return resp, nil
		case err == nil:
			failures = 0
		case ctx.Err() != nil:
			return nil, errStopped
		default:
			failures++
			if failures > r.retries {
				return nil, fmt.Errorf("cannot read %s back, and it may still be running: %w", id, err)
			}
		}
		if sleep(ctx, r.pollEvery) != nil {
			return nil, errStopped
		}
	}
}

// answerText is all the text of a response's messages.
func answerText(resp *uhp.Response) string {
	var parts []string
	for _, item := range resp.Output {
		if item.Type != "message" {
			continue
		}
		for _, c := range item.Content {
			if t := strings.TrimSpace(c.Text); t != "" {
				parts = append(parts, t)
			}
		}
	}
	return strings.Join(parts, "\n\n")
}

// whyEnded says why a task did not complete.
func whyEnded(resp *uhp.Response) string {
	switch {
	case resp.Error != nil:
		return resp.Error.Error()
	case resp.IncompleteDetails != nil:
		if r, ok := resp.IncompleteDetails["reason"].(string); ok && r != "" {
			return "stopped by " + r
		}
	}
	return "no reason given"
}

// retryable reports whether a failed request is worth sending again: the
// server was busy or briefly unreachable. Anything the request itself caused
// would fail the same way again.
func retryable(err error) bool {
	e, ok := uhp.AsError(err)
	if !ok {
		return true // the connection, not the server, failed
	}
	switch e.Code {
	case uhp.CodeHarnessUnavailable, uhp.CodeRateLimited:
		return true
	case uhp.CodeQuotaExhausted:
		return false
	}
	return e.Type == uhp.ErrorTypeServerError
}

// tokens says what a review cost, as far as the server counted it.
//
// Tokens read from and written to a prompt cache are said beside the input
// tokens, not added to them: Claude Code counts them apart, and they are most
// of what a review reads, while Codex counts its cache reads within its input
// tokens. The protocol does not say which, so they are shown as reported.
func tokens(resp *uhp.Response) string {
	if resp == nil || resp.Usage == nil {
		return "the server did not report tokens" // null, not zero, is "not counted"
	}
	u := resp.Usage
	line := fmt.Sprintf("tokens: %d in, %d out", u.InputTokens, u.OutputTokens)
	if u.CacheReadTokens > 0 || u.CacheWriteTokens > 0 {
		line += fmt.Sprintf(", %d read from a cache and %d written to one", u.CacheReadTokens, u.CacheWriteTokens)
	}
	return line
}
