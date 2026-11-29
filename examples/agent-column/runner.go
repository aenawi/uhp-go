package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/aenawi/uhp-go/uhp"
)

// job is one row to run.
type job struct {
	row        int    // index into the sheet's rows; printed one-based
	prompt     string // the rendered prompt
	key        string // the Idempotency-Key; see idempotencyKey
	act        action // actStart or actCollect
	responseID string // for actCollect: the task an earlier run started
}

// runner starts the rows' tasks and follows each one to its end, a few at a
// time.
type runner struct {
	client   *uhp.Client
	sheet    *sheet
	log      io.Writer
	harness  string
	model    string
	maxStep  int           // -1: not sent
	timeout  time.Duration // 0: not sent
	filesDir string        // "": -files is off

	// How hard to try. Tests shorten them.
	retries   int           // retries of a refused start before the batch stops
	retryBase time.Duration // the first wait, doubled per retry
	retryMax  time.Duration // and capped here
	pollEvery time.Duration // between reads of a task whose stream was lost

	stopFeed context.CancelFunc
	logMu    sync.Mutex

	mu         sync.Mutex
	running    map[int]string // row → id of its task, for the second Ctrl-C
	cancelling bool
	stopped    error // why the batch stopped early, if it did
	tokensIn   int
	tokensOut  int
	cacheRead  int             // tokens read from a prompt cache, as the server reports them
	cacheWrite int             // and written to one
	metered    int             // tasks that reported their tokens
	unmetered  int             // tasks whose server could not count them
	counted    map[string]bool // the tasks already added up, by id
}

func newRunner(c *uhp.Client, s *sheet, cfg config, log io.Writer) *runner {
	r := &runner{
		client:    c,
		sheet:     s,
		log:       log,
		harness:   cfg.harness,
		model:     cfg.model,
		maxStep:   cfg.maxStep,
		timeout:   cfg.timeout,
		retries:   8,
		retryBase: time.Second,
		retryMax:  30 * time.Second,
		pollEvery: 2 * time.Second,
		stopFeed:  func() {},
		running:   make(map[int]string),
		counted:   make(map[string]bool),
	}
	if cfg.files {
		r.filesDir = cfg.filesDir
	}
	return r
}

// run starts the jobs, concurrency at a time, and returns once every task it
// started has ended or been given up on.
//
// ctx ending is the first Ctrl-C: no job starts after it, and the running ones
// are left to finish. work is what their requests run under, and in main it
// never ends, because ending a request would only stop this process listening.
// The agent would carry on regardless. Stopping a task that is already running
// is cancelRunning's job, done on the server, where it actually stops it.
func (r *runner) run(ctx, work context.Context, jobs []job, concurrency int) {
	feed, stop := context.WithCancel(ctx)
	defer stop()
	r.stopFeed = stop

	queue := make(chan job)
	var wg sync.WaitGroup
	for range min(concurrency, len(jobs)) {
		wg.Go(func() {
			for j := range queue {
				r.do(feed, work, j)
			}
		})
	}
	for _, j := range jobs {
		select {
		case queue <- j:
		case <-feed.Done():
		}
		if feed.Err() != nil {
			break
		}
	}
	close(queue)
	wg.Wait()
}

// do takes one row from its job to a result in the sheet.
func (r *runner) do(feed, work context.Context, j job) {
	if feed.Err() != nil {
		return // stopped between the job being handed over and taken up
	}
	var resp *uhp.Response
	var err error
	if j.act == actCollect {
		resp, err = r.collect(feed, work, j)
	} else {
		resp, err = r.start(feed, work, j)
	}
	r.forget(j.row)

	var refused *rowError
	switch {
	case err == nil:
		r.finish(work, j, resp)
	case errors.Is(err, errNotStarted):
		// The batch stopped while this row waited to try again. It never
		// started, so its row stays as it was.
	case errors.As(err, &refused):
		r.logf("row %d: refused: %v", j.row+1, refused.err)
		r.save(j.row, result{Status: statusError, Detail: refused.err.Error(), Key: j.key})
	default:
		r.stop(fmt.Errorf("row %d: %w", j.row+1, err))
	}
}

// collect follows a task that an earlier run started and did not see end.
func (r *runner) collect(feed, work context.Context, j job) (*uhp.Response, error) {
	if r.track(j.row, j.responseID) {
		r.cancel(j.responseID)
	}
	resp, err := r.wait(work, j.responseID)
	if e, ok := uhp.AsError(err); ok && e.Code == uhp.CodeResponseNotFound {
		// The server no longer has it. A restart without durable storage
		// takes the key along with the response, so sending the key again
		// starts the work afresh rather than running it twice.
		r.forget(j.row)
		r.logf("row %d: %s is gone from the server; starting it again", j.row+1, j.responseID)
		return r.start(feed, work, j)
	}
	return resp, err
}

// start creates one row's task and follows it to its end.
//
// A refusal is retried under the same key when it is worth retrying: the
// server was full or rate-limited, or the connection broke. That is safe
// because a key the server has already seen gets that request's task back,
// never a second one. A refusal the row caused fails the row. Anything else
// would refuse every row the same way, so it stops the batch.
//
// Waiting for room on a full server is not counted against the retries while
// a task of this run is going. Room comes back when one of them ends, and an
// agent's turn can take far longer than the retries add up to. With none of
// ours running, a server that stays full or unavailable through every retry is
// not going to change soon.
func (r *runner) start(feed, work context.Context, j job) (*uhp.Response, error) {
	req := r.request(j.prompt)
	misses := 0
	for n := 0; ; n++ {
		if feed.Err() != nil {
			return nil, errNotStarted
		}
		st, err := r.client.Stream(work, req, j.key)
		if err == nil {
			resp, named, ferr := r.follow(work, j, st)
			if ferr == nil || named {
				return resp, ferr
			}
			err = ferr
		}
		if work.Err() != nil {
			return nil, err
		}
		switch classify(err) {
		case failRow:
			return nil, &rowError{err}
		case stopBatch:
			return nil, err
		}
		if !busy(err) || r.runningCount() == 0 {
			misses++
		}
		if misses > r.retries {
			return nil, fmt.Errorf("still failing after %d retries: %w", r.retries, err)
		}
		wait := r.backoff(n)
		r.logf("row %d: %v; trying again in %s", j.row+1, err, wait.Round(100*time.Millisecond))
		if sleep(feed, wait) != nil {
			return nil, errNotStarted
		}
	}
}

// follow reads a task's stream for two of its events, the first and the last.
//
// The first names the task, and is the reason this program streams at all.
// Client.Create would wait for the end just as well, but it says nothing until
// the task is over, and an id that arrives with the answer is no use for
// cancelling the task, or for finding it again after this process dies.
// Everything in between is the answer arriving piece by piece, which a batch
// has nobody to show to.
//
// The bool reports whether the task was named, which decides what an error
// means. Before it, the request can be sent again. After it, a task is running
// that must not be started twice.
func (r *runner) follow(work context.Context, j job, st *uhp.Stream) (*uhp.Response, bool, error) {
	defer func() { _ = st.Close() }()
	id := ""
	for {
		ev, err := st.Next()
		if err != nil {
			if id == "" {
				if errors.Is(err, io.EOF) {
					err = errors.New("the stream ended before it named the task")
				}
				return nil, false, err
			}
			// The stream is an optimisation over the stored response, so
			// losing it loses nothing: read the task back until it ends.
			resp, err := r.wait(work, id)
			return resp, true, err
		}
		if id == "" && ev.Response != nil && ev.Response.ID != "" {
			id = ev.Response.ID
			r.begin(j, ev.Response)
		}
		if ev.IsTerminal() && ev.Response != nil {
			return ev.Response, true, nil
		}
	}
}

// wait reads a task back until it has ended.
//
// Get is the authoritative record of a task, and reading it is safe on any
// server, which sending the POST again is not: a server that ignores
// Idempotency-Key would start the work a second time.
func (r *runner) wait(work context.Context, id string) (*uhp.Response, error) {
	failures := 0
	for {
		resp, err := r.client.Get(work, id)
		switch {
		case err == nil && resp.Status != uhp.StatusInProgress:
			return resp, nil
		case err == nil:
			failures = 0
		default:
			if e, ok := uhp.AsError(err); ok && e.Code == uhp.CodeResponseNotFound {
				return nil, err
			}
			failures++
			if failures > r.retries || work.Err() != nil {
				return nil, fmt.Errorf("cannot read task %s back, and it may still be running; "+
					"a re-run will look for it again: %w", id, err)
			}
		}
		if err := sleep(work, r.pollEvery); err != nil {
			return nil, err
		}
	}
}

// begin records a task as running the moment it is named. That record is the
// checkpoint a re-run reads back from. The task is cancelled at once if a
// second Ctrl-C came while it was being created.
func (r *runner) begin(j job, resp *uhp.Response) {
	r.save(j.row, result{
		Status:     string(uhp.StatusInProgress),
		ResponseID: resp.ID,
		SessionID:  sessionOf(resp),
		Key:        j.key,
	})
	if r.track(j.row, resp.ID) {
		r.cancel(resp.ID)
	}
}

// finish records how a task ended, and fetches its files when asked to.
func (r *runner) finish(work context.Context, j job, resp *uhp.Response) {
	res := result{
		Status:     string(resp.Status),
		ResponseID: resp.ID,
		SessionID:  sessionOf(resp),
		Key:        j.key,
	}
	switch resp.Status {
	case uhp.StatusCompleted:
		res.Answer = answerText(resp)
	case uhp.StatusIncomplete:
		// Never written as an answer. The work stopped short, and whatever
		// text it left behind would read like a result it is not.
		res.Detail = "stopped: " + reasonOf(resp)
	case uhp.StatusFailed:
		if resp.Error != nil {
			res.Detail = resp.Error.Error()
		}
	}
	if r.filesDir != "" && resp.Status == uhp.StatusCompleted && res.SessionID != "" {
		files, err := r.saveFiles(work, j, res.SessionID)
		res.Files = files
		if err != nil {
			res.Detail = "files: " + err.Error()
			r.logf("row %d: files: %v", j.row+1, err)
		}
	}
	r.count(resp)
	r.save(j.row, res)
	r.logf("row %d: %s", j.row+1, describe(res))
}

// cancelRunning is the second Ctrl-C: every running task is cancelled on the
// server, which is where cancelling one actually stops the agent. A task named
// after this is cancelled as soon as it is named (see begin).
//
// Each one then ends as cancelled and is recorded that way, so a re-run starts
// it again under a new attempt rather than reading back a cancellation.
func (r *runner) cancelRunning() {
	r.mu.Lock()
	r.cancelling = true
	ids := slices.Compact(slices.Sorted(maps.Values(r.running)))
	r.mu.Unlock()

	r.logf("agent-column: cancelling %d running task(s)", len(ids))
	for _, id := range ids {
		r.cancel(id)
	}
}

func (r *runner) cancel(id string) {
	// A context of its own: the batch's may already be over, and a cancel
	// that cannot be sent is worth knowing about rather than waiting on.
	ctx, done := context.WithTimeout(context.Background(), 30*time.Second)
	defer done()
	if _, err := r.client.Cancel(ctx, id); err != nil {
		r.logf("cancel %s: %v", id, err)
	}
}

// track remembers a row's running task, and reports whether it is to be
// cancelled straight away.
func (r *runner) track(row int, id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.running[row] = id
	return r.cancelling
}

func (r *runner) forget(row int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.running, row)
}

func (r *runner) runningCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.running)
}

// save writes a row's result. A sheet that cannot be written stops the batch:
// without the checkpoint, a crash would lose results that a re-run would then
// pay for again.
func (r *runner) save(row int, res result) {
	if err := r.sheet.set(row, res); err != nil {
		r.stop(fmt.Errorf("writing %s: %w", r.sheet.path, err))
	}
}

// stop ends the batch early: no row starts after it, and the running ones are
// left to finish. The first reason given is the one reported.
func (r *runner) stop(err error) {
	r.mu.Lock()
	if r.stopped == nil {
		r.stopped = err
	}
	r.mu.Unlock()
	r.stopFeed()
}

func (r *runner) stopReason() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopped
}

// count adds up a finished task's tokens, once per task: rows whose prompts
// came out the same share one.
func (r *runner) count(resp *uhp.Response) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.counted[resp.ID] {
		return
	}
	r.counted[resp.ID] = true
	u := resp.Usage
	if u == nil {
		// Null usage is a server that could not count, not a free task.
		r.unmetered++
		return
	}
	r.metered++
	r.tokensIn += u.InputTokens
	r.tokensOut += u.OutputTokens
	r.cacheRead += u.CacheReadTokens
	r.cacheWrite += u.CacheWriteTokens
}

func (r *runner) logf(format string, args ...any) {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	fmt.Fprintf(r.log, format+"\n", args...)
}

// request is the task for one prompt. The budgets are sent only when they are
// set, so that -max-step 0, which asks for no tool calls at all, is not
// mistaken for "no limit".
func (r *runner) request(prompt string) uhp.CreateResponseRequest {
	req := uhp.CreateResponseRequest{
		Input:    prompt,
		Model:    r.model,
		Metadata: map[string]any{"harness_id": r.harness},
	}
	if r.maxStep >= 0 {
		n := r.maxStep
		req.MaxStep = &n
	}
	if r.timeout > 0 {
		s := int(math.Ceil(r.timeout.Seconds()))
		req.TimeoutSeconds = &s
	}
	return req
}

func (r *runner) backoff(n int) time.Duration {
	d := r.retryMax
	if n < 16 && r.retryBase<<n < r.retryMax {
		d = r.retryBase << n
	}
	// Up to half again, at random, so that rows refused together do not all
	// come back together.
	return d + rand.N(d/2+1) // #nosec G404 -- jitter, not a secret.
}

// verdict is what a refusal to start a task means for the batch.
type verdict int

const (
	retry     verdict = iota // send it again, under the same key, after a wait
	failRow                  // the row is at fault: record that and carry on
	stopBatch                // every row would be refused the same way
)

// classify decides what a refused start means.
//
// Two refusals are the row's own fault: invalid_input, and file_too_large,
// which uhpd answers for a request over its size limit, as one huge cell
// makes it. A rate limit or a full server is worth waiting out. The rest (no
// such harness, no such model, a spent quota, a bad key) would refuse every
// row alike, so the batch stops before it burns through them.
func classify(err error) verdict {
	var mismatch *uhp.VersionMismatchError
	if errors.As(err, &mismatch) {
		return stopBatch
	}
	e, ok := uhp.AsError(err)
	if !ok {
		// The connection broke, or the stream ended before it named the
		// task. The same key can be sent again either way: if the first
		// attempt did start a task, the server hands that task back.
		return retry
	}
	switch e.Code {
	case uhp.CodeInvalidInput, uhp.CodeFileTooLarge:
		return failRow
	case uhp.CodeQuotaExhausted:
		// A 429, like rate_limited, but the opposite advice: the budget is
		// spent, and waiting will not refill it.
		return stopBatch
	case uhp.CodeRateLimited, uhp.CodeHarnessUnavailable:
		return retry
	}
	// A code this program does not know is judged by its type, which is UHP's
	// rule for codes a client does not recognise.
	switch e.Type {
	case uhp.ErrorTypeRateLimit, uhp.ErrorTypeServerError:
		return retry
	}
	return stopBatch
}

// busy is a refusal that means the server is full or rate-limiting: room
// comes back without anything changing on this side.
func busy(err error) bool {
	e, ok := uhp.AsError(err)
	return ok && (e.Code == uhp.CodeHarnessUnavailable || e.Type == uhp.ErrorTypeRateLimit)
}

// errNotStarted is a row that was waiting to try again when the batch
// stopped. It never started, so there is nothing to record.
var errNotStarted = errors.New("not started")

// rowError is a refusal the row caused. It fails that row alone.
type rowError struct{ err error }

func (e *rowError) Error() string { return e.err.Error() }
func (e *rowError) Unwrap() error { return e.err }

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

// describe is a result as one line of progress.
func describe(res result) string {
	switch {
	case res.Status == string(uhp.StatusCompleted):
		return fmt.Sprintf("completed  %s  %q", res.ResponseID, preview(res.Answer))
	case res.Detail != "":
		return fmt.Sprintf("%s  %s  %s", res.Status, res.ResponseID, res.Detail)
	default:
		return fmt.Sprintf("%s  %s", res.Status, res.ResponseID)
	}
}

// preview is the first line of an answer, cut to fit a line of progress.
func preview(s string) string {
	s, _, more := strings.Cut(s, "\n")
	const limit = 60
	if utf8.RuneCountInString(s) > limit {
		s, more = string([]rune(s)[:limit]), true
	}
	if more {
		s += "…"
	}
	return s
}
