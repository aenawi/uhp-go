package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

// bakeoff is one run: the contestants, the server, and what is known so far.
//
// The contestants are written by one goroutine, the one in race that reads
// the updates. Each task is followed by a goroutine of its own, which only
// sends updates, so the table needs no lock.
type bakeoff struct {
	client  *uhp.Client
	cfg     config
	caps    uhp.Capabilities
	impl    *uhp.Implementation
	runID   string
	started time.Time
	ended   time.Time
	view    *view

	all    []*contestant
	judges []*contestant
	judged *judgement

	// interrupted is set by the first Ctrl-C, and abandoned by the second.
	interrupted bool
	abandoned   bool

	// running counts the tasks of this run the server has named and that
	// have not ended. A start refused because the server is full waits for
	// one of them to end rather than giving up.
	running atomic.Int32

	// How hard to try. Tests shorten them.
	retries   int           // refused starts before a contestant is given up on
	retryBase time.Duration // the first wait, doubled per retry
	retryMax  time.Duration // and capped here
	pollEvery time.Duration // between reads of a task whose stream broke
	tick      time.Duration // between frames of the live table

	// shuffle puts the answers in the order the judge reads them in.
	shuffle func([]*contestant)
}

// updateKind is what happened to a contestant.
type updateKind int

const (
	kindRetrying   updateKind = iota // its start was refused for now; trying again after wait
	kindNamed                        // the server named its task
	kindFirst                        // its first output arrived
	kindEnded                        // its task ended
	kindRefused                      // its start was refused, for good
	kindLost                         // its task started and could not be followed to its end
	kindNotStarted                   // Ctrl-C came before its task started
)

// update is one thing that happened to one contestant, sent from the
// goroutine that follows its task to the one that keeps the table.
type update struct {
	i      int
	kind   updateKind
	at     time.Time     // kindNamed: when the request was sent. kindFirst, kindEnded: when it arrived
	resp   *uhp.Response // kindNamed, kindEnded
	err    error         // kindRetrying, kindRefused, kindLost; for kindEnded, why files is unknown
	wait   time.Duration // kindRetrying
	files  []string      // kindEnded
	polled bool          // kindEnded: read back with Get, because the stream broke
}

func (k updateKind) final() bool {
	return k == kindEnded || k == kindRefused || k == kindLost || k == kindNotStarted
}

// race sends the task to every runnable contestant at once and follows them
// all to their ends, drawing the table as it goes. It returns once every one
// has ended, or at the second Ctrl-C.
//
// This is the fan-in: one goroutine per task, each sending updates on one
// channel, and this loop the only reader, so the contestants have one writer.
func (b *bakeoff) race(stops *stops) {
	updates := make(chan update)
	// quit lets a goroutine still sending updates go once nobody reads them,
	// after the second Ctrl-C.
	quit := make(chan struct{})
	defer close(quit)
	start, stopStarting := context.WithCancel(context.Background())
	defer stopStarting()
	// work is what every request runs under, and it never ends here: ending a
	// request only stops this process listening, and the agent would carry
	// on. Stopping a task is Cancel's job, on the server.
	work := context.Background()

	pending := 0
	for i, c := range b.all {
		if !c.runnable {
			continue
		}
		pending++
		req, key := b.request(c), b.key(i)
		send := func(u update) {
			u.i = i
			select {
			case updates <- u:
			case <-quit:
			}
		}
		go b.compete(start, work, req, key, send)
	}

	tick := time.NewTicker(b.tick)
	defer tick.Stop()
	first := stops.first
	for pending > 0 {
		b.view.frame(b.frame(time.Now()))
		select {
		case u := <-updates:
			b.apply(u)
			if u.kind.final() {
				pending--
			}
		case <-tick.C:
		case <-first:
			first = nil
			b.interrupted = true
			stopStarting()
			b.cancelRunning()
		case <-stops.second:
			b.abandoned = true
			b.view.logf("stopped without waiting for the running tasks to end")
			return
		}
	}
}

// compete starts one contestant's task and follows it to its end.
//
// A start the server refuses for now (it is full, or rate-limiting), and one
// whose connection broke before the task was named, is tried again under the
// same key after a wait. That is safe because a server hands a key it has
// seen the task it already started, never a second one. Any other refusal is
// final for this contestant and for nobody else.
//
// Waiting for room on a full server is not counted against the retries while
// another task of this run is going. Room comes back when one of them ends,
// and an agent's turn can take far longer than the retries add up to.
func (b *bakeoff) compete(start, work context.Context, req uhp.CreateResponseRequest, key string, send func(update)) {
	misses := 0
	for n := 0; ; n++ {
		if start.Err() != nil {
			send(update{kind: kindNotStarted})
			return
		}
		sent := time.Now()
		st, err := b.client.Stream(work, req, key)
		if err == nil {
			var o outcome
			o, err = b.watch(work, st,
				func(resp *uhp.Response) {
					b.running.Add(1)
					send(update{kind: kindNamed, at: sent, resp: resp})
				},
				func(at time.Time) { send(update{kind: kindFirst, at: at}) })
			if o.named {
				b.running.Add(-1)
				if err != nil {
					send(update{kind: kindLost, err: err})
					return
				}
				files, ferr := b.files(work, o.resp)
				send(update{kind: kindEnded, at: o.at, resp: o.resp, files: files, err: ferr, polled: o.polled})
				return
			}
		}
		if !retryable(err) {
			send(update{kind: kindRefused, err: err})
			return
		}
		if !busy(err) || b.running.Load() == 0 {
			misses++
		}
		if misses > b.retries {
			send(update{kind: kindRefused, err: fmt.Errorf("still refused after %s: %w", plural(n+1, "attempt"), err)})
			return
		}
		wait := b.backoff(n)
		send(update{kind: kindRetrying, err: err, wait: wait})
		if sleep(start, wait) != nil {
			send(update{kind: kindNotStarted})
			return
		}
	}
}

// outcome is how a watched task ended.
type outcome struct {
	resp   *uhp.Response // the terminal response
	at     time.Time     // when its end was seen
	polled bool          // read back with Get, because the stream broke
	named  bool          // the stream named the task
}

// watch reads a task's stream to its end. named is called once, when the
// stream first names the task, and first once, at its first output.
//
// Until the task is named, an error means the request can be sent again: no
// task is known to exist. After it, the task is running whatever happens to
// this connection, so a broken stream is followed by reading the task back
// with Get, which is the authoritative record of a task.
func (b *bakeoff) watch(ctx context.Context, st *uhp.Stream, named func(*uhp.Response), first func(time.Time)) (outcome, error) {
	defer func() { _ = st.Close() }()
	var o outcome
	id, seenFirst := "", false
	for {
		ev, err := st.Next()
		if err != nil {
			if id == "" {
				if errors.Is(err, io.EOF) {
					err = errors.New("the stream ended before it named the task")
				}
				return o, err
			}
			resp, at, werr := b.wait(ctx, id)
			if werr != nil {
				return o, fmt.Errorf("the stream broke (%v), and reading %s back failed: %w", err, id, werr)
			}
			o.resp, o.at, o.polled = resp, at, true
			return o, nil
		}
		now := time.Now()
		if id == "" && ev.Response != nil && ev.Response.ID != "" {
			id, o.named = ev.Response.ID, true
			named(ev.Response)
		}
		if !seenFirst && isOutput(ev) {
			seenFirst = true
			first(now)
		}
		if ev.IsTerminal() && ev.Response != nil {
			if id == "" {
				return o, errors.New("the stream ended without naming the task")
			}
			o.resp, o.at = ev.Response, now
			return o, nil
		}
	}
}

// isOutput reports whether an event carries something the agent produced: a
// piece of text or of a reasoning summary, or a tool call. The first such
// event is the contestant's first token.
//
// An item being added does not count unless it is a tool call. A server may
// open an empty message before the agent has said anything, and timing that
// would time the server. Event types UHP does not define count for nothing: a
// client ignores what it does not know, and that includes timing it.
func isOutput(ev uhp.Event) bool {
	switch ev.Type {
	case uhp.EventOutputTextDelta, uhp.EventReasoningSummaryTextDelta, uhp.EventFunctionCallArgumentsDelta:
		return ev.Delta != ""
	case uhp.EventFunctionCallArgumentsDone:
		return true
	case uhp.EventOutputItemAdded:
		return ev.Item != nil && ev.Item.Type == "function_call"
	}
	return false
}

// wait reads a task back until it has ended, and says when it saw that.
//
// Reading is safe on any server, which sending the request again is not: a
// server that ignores Idempotency-Key would start the work a second time.
func (b *bakeoff) wait(ctx context.Context, id string) (*uhp.Response, time.Time, error) {
	failures := 0
	for {
		resp, err := b.client.Get(ctx, id)
		switch {
		case err == nil && resp.Status != uhp.StatusInProgress:
			return resp, time.Now(), nil
		case err == nil:
			failures = 0
		default:
			if e, ok := uhp.AsError(err); ok && e.Code == uhp.CodeResponseNotFound {
				return nil, time.Time{}, err
			}
			failures++
			if failures > b.retries {
				return nil, time.Time{}, err
			}
		}
		if err := sleep(ctx, b.pollEvery); err != nil {
			return nil, time.Time{}, err
		}
	}
}

// files lists what a finished task wrote. Every contestant works in a
// session of its own, so the session's files are the task's.
//
// nil means not known: the server does not keep files (files_output: false),
// or the list could not be read, and the error says which.
func (b *bakeoff) files(ctx context.Context, resp *uhp.Response) ([]string, error) {
	if !b.caps.FilesOutput {
		return nil, nil
	}
	session := sessionOf(resp)
	if session == "" {
		return nil, errors.New("the response names no session, so its files cannot be listed")
	}
	fs, err := b.client.SessionFiles(ctx, session)
	if err != nil {
		return nil, fmt.Errorf("listing its files: %w", err)
	}
	names := make([]string, 0, len(fs))
	for _, f := range fs {
		names = append(names, f.Filename)
	}
	return names, nil
}

// apply folds one update into the table, and says it in the log where the
// table cannot: on a terminal only problems are logged, because the table
// shows the rest, and elsewhere every step is a line.
func (b *bakeoff) apply(u update) {
	c := b.all[u.i]
	quiet := b.view.live
	switch u.kind {
	case kindRetrying:
		c.Status, c.Detail = statusRetrying, u.err.Error()
		b.view.logf("%s: %v; trying again in %s", c.name(), u.err, u.wait.Round(100*time.Millisecond))

	case kindNamed:
		c.Status, c.ResponseID, c.SessionID, c.Detail = statusRunning, u.resp.ID, sessionOf(u.resp), ""
		c.sentAt = u.at
		if !quiet {
			b.view.logf("%s: working (%s)", c.name(), u.resp.ID)
		}
		if b.interrupted && b.caps.Cancellation {
			// Named after Ctrl-C asked for every task to stop.
			c.Status = statusCancelling
			go b.cancel(c.ResponseID)
		}
		b.checkpoint()

	case kindFirst:
		c.FirstToken = millis(u.at.Sub(c.sentAt))
		if !quiet {
			b.view.logf("%s: first token after %s", c.name(), seconds(c.FirstToken))
		}

	case kindEnded:
		c.end(u)
		if !quiet || c.Status != string(uhp.StatusCompleted) {
			b.view.logf("%s: %s", c.name(), c.story(b.caps.FilesOutput))
		}
		if u.err != nil {
			b.view.logf("%s: files: %v", c.name(), u.err)
		}
		b.checkpoint()

	case kindRefused:
		c.Status, c.Detail, c.Code = statusRefused, u.err.Error(), codeOf(u.err)
		b.view.logf("%s: refused: %v", c.name(), u.err)

	case kindLost:
		c.Status, c.Detail = statusLost, u.err.Error()
		b.view.logf("%s: %v", c.name(), u.err)

	case kindNotStarted:
		c.Status, c.Detail = statusNotRun, "Ctrl-C stopped it before it started"
	}
}

// end records how a contestant's task ended.
func (c *contestant) end(u update) {
	resp := u.resp
	c.Status, c.Detail, c.Code = string(resp.Status), "", ""
	c.ResponseID, c.SessionID, c.Ran = resp.ID, sessionOf(resp), resp.Model
	c.Usage, c.Polled = resp.Usage, u.polled
	if !c.sentAt.IsZero() {
		c.Total = millis(u.at.Sub(c.sentAt))
	}
	c.Files = u.files
	switch resp.Status {
	case uhp.StatusCompleted:
		c.Answer = answerText(resp)
		if c.Answer == "" {
			c.Detail = "it completed without saying anything"
		}
	case uhp.StatusIncomplete:
		// Never kept as an answer: the work stopped short, and the text it
		// left would read like a result it is not.
		c.Detail = "stopped: " + reasonOf(resp)
	case uhp.StatusFailed:
		if resp.Error != nil {
			c.Detail, c.Code = resp.Error.Error(), resp.Error.Code
		}
	}
}

// story is a contestant's end as one line of the log.
func (c *contestant) story(filesKept bool) string {
	if c.Status != string(uhp.StatusCompleted) {
		if c.Detail != "" && c.Detail != c.Status {
			return c.Status + ": " + c.Detail
		}
		return c.Status
	}
	parts := []string{"completed in " + seconds(c.Total)}
	if u := c.Usage; u != nil {
		line := fmt.Sprintf("%s tokens in, %s out", thousands(u.InputTokens), thousands(u.OutputTokens))
		if u.CacheReadTokens > 0 || u.CacheWriteTokens > 0 {
			line += fmt.Sprintf(", %s read from a cache and %s written to one", thousands(u.CacheReadTokens),
				thousands(u.CacheWriteTokens))
		}
		parts = append(parts, line)
	} else {
		parts = append(parts, "tokens not reported")
	}
	if filesKept && c.Files != nil {
		parts = append(parts, plural(len(c.Files), "file"))
	}
	return strings.Join(parts, "; ")
}

// cancelRunning is the first Ctrl-C: every task that is running is cancelled
// on the server, where cancelling one actually stops the agent. A task named
// after this is cancelled as soon as it is named (see apply).
func (b *bakeoff) cancelRunning() {
	if !b.caps.Cancellation {
		b.view.logf("this server cannot cancel tasks, so they run on; Ctrl-C again to stop waiting for them")
		return
	}
	n := 0
	for _, c := range b.all {
		if c.Status == statusRunning {
			c.Status = statusCancelling
			n++
			go b.cancel(c.ResponseID)
		}
	}
	b.view.logf("cancelling %s on the server; Ctrl-C again to stop waiting", plural(n, "running task"))
}

func (b *bakeoff) cancel(id string) {
	// A context of its own: a cancel that cannot be sent is worth knowing
	// about rather than waiting on.
	ctx, done := context.WithTimeout(context.Background(), 30*time.Second)
	defer done()
	if _, err := b.client.Cancel(ctx, id); err != nil {
		b.view.logf("cancelling %s: %v", id, err)
	}
}

// request is the task one contestant is sent. The budgets are sent only when
// they are set, so that --max-step 0, which asks for no tool calls at all, is
// not mistaken for no limit.
func (b *bakeoff) request(c *contestant) uhp.CreateResponseRequest {
	req := uhp.CreateResponseRequest{
		Input:    b.cfg.prompt,
		Model:    c.Model,
		Metadata: map[string]any{"harness_id": c.Harness.ID},
	}
	req.MaxStep, req.TimeoutSeconds = b.budgets()
	return req
}

func (b *bakeoff) budgets() (maxStep, timeoutSeconds *int) {
	if b.cfg.maxStep >= 0 {
		n := b.cfg.maxStep
		maxStep = &n
	}
	if b.cfg.timeout > 0 {
		s := int(math.Ceil(b.cfg.timeout.Seconds()))
		timeoutSeconds = &s
	}
	return maxStep, timeoutSeconds
}

// key is one contestant's Idempotency-Key: the run's id and its place in the
// table. A run has an id of its own, so running the bakeoff again starts new
// tasks, which is the point of running it again. Within a run, a start sent
// twice is one task.
func (b *bakeoff) key(i int) string { return fmt.Sprintf("bakeoff/%s/%d", b.runID, i) }

// retryable reports whether a refused start is worth sending again, under
// the same key, after a wait.
func retryable(err error) bool {
	var mismatch *uhp.VersionMismatchError
	if errors.As(err, &mismatch) {
		return false
	}
	e, ok := uhp.AsError(err)
	if !ok {
		// The connection broke, or the stream ended before it named the
		// task. The key makes sending it again safe either way.
		return true
	}
	switch e.Code {
	case uhp.CodeHarnessUnavailable, uhp.CodeRateLimited:
		return true
	case uhp.CodeQuotaExhausted:
		// A 429 like rate_limited, with the opposite advice: the budget is
		// spent, and waiting will not refill it.
		return false
	}
	// A code this program does not know is judged by its type, which is
	// UHP's rule for codes a client does not recognise.
	return e.Type == uhp.ErrorTypeServerError || e.Type == uhp.ErrorTypeRateLimit
}

// busy is a refusal that means the server is full or rate-limiting: room
// comes back without anything changing on this side.
func busy(err error) bool {
	e, ok := uhp.AsError(err)
	return ok && (e.Code == uhp.CodeHarnessUnavailable || e.Type == uhp.ErrorTypeRateLimit)
}

func (b *bakeoff) backoff(n int) time.Duration {
	d := b.retryMax
	if n < 16 && b.retryBase<<n < b.retryMax {
		d = b.retryBase << n
	}
	// Up to half again, at random, so that starts refused together do not
	// all come back together.
	return d + rand.N(d/2+1) // #nosec G404 -- jitter, not a secret.
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func sessionOf(resp *uhp.Response) string {
	s, _ := resp.Metadata["session_id"].(string)
	return s
}

func codeOf(err error) string {
	if e, ok := uhp.AsError(err); ok {
		return e.Code
	}
	return ""
}

// answerText is the text of the response's messages, a blank line between
// two of them. The other output items, reasoning and tool calls, are how the
// agent got there rather than what it said.
func answerText(resp *uhp.Response) string {
	var messages []string
	for _, item := range resp.Output {
		if item.Type != "message" {
			continue
		}
		var b strings.Builder
		for _, part := range item.Content {
			b.WriteString(part.Text)
		}
		if text := strings.TrimSpace(b.String()); text != "" {
			messages = append(messages, text)
		}
	}
	return strings.Join(messages, "\n\n")
}

func reasonOf(resp *uhp.Response) string {
	if reason, ok := resp.IncompleteDetails["reason"].(string); ok && reason != "" {
		return reason
	}
	return "no reason given"
}

func millis(d time.Duration) *int64 {
	ms := d.Milliseconds()
	return &ms
}
