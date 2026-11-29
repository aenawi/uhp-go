package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aenawi/uhp-go/uhp"
)

// errStopped is a task, or a run, that Ctrl-C stopped.
var errStopped = errors.New("stopped by Ctrl-C")

// turnRecord is one task the run started, as the record keeps it: the
// planner's, or a teammate's.
type turnRecord struct {
	Who   string `json:"who"`   // a teammate's name, or "planner"
	Label string `json:"label"` // plan, plan-repair, step-2, chat-1.3

	Response string `json:"response_id,omitempty"`
	Session  string `json:"session_id,omitempty"`

	// Status is the response's, or one of the three below for a task that
	// has none to report.
	Status  string     `json:"status"`
	Detail  string     `json:"detail,omitempty"`
	Seconds float64    `json:"seconds"`
	Usage   *uhp.Usage `json:"usage"` // null when the server did not count, never zeros

	// Handed is the files given to it before it began, and Wrote the files
	// it wrote or changed, by the names they are handed on under.
	Handed []string `json:"handed,omitempty"`
	Wrote  []string `json:"wrote,omitempty"`
	Answer string   `json:"answer,omitempty"`
}

// The statuses of a turn that has no response status to report.
const (
	statusRefused = "refused" // the server would not start it
	statusStopped = "stopped" // Ctrl-C came before it ended
	statusLost    = "lost"    // it started, and could not be followed to its end
)

// owner is who a task runs for, for stopping one whose id was never learned:
// the session it continues, and the harness it runs on when this run made
// that harness, so that every session on it is this run's to cancel.
type owner struct {
	session string
	harness string
}

// task runs one task to its end, and returns its response, whatever its
// status. An error means it could not be started, was stopped by Ctrl-C, or
// could not be followed to its end.
//
// It streams when the server can, to show a teammate's words as they come and
// to learn the task's id while there is still time to cancel it. A start the
// server refuses for now (it is busy, or rate-limiting), or one whose
// connection broke before the task was named, is sent again under the same
// Idempotency-Key, which a server answers with the task it already started
// rather than a second one.
func (t *team) task(tr *turnRecord, own owner, req uhp.CreateResponseRequest, v *voice) (*uhp.Response, error) {
	if t.stopped() {
		tr.Status = statusStopped
		return nil, errStopped
	}
	req.MaxStep, req.TimeoutSeconds = t.budgets()
	key := t.key(tr.Label)
	started := time.Now()
	defer func() { tr.Seconds = math.Round(time.Since(started).Seconds()*10) / 10 }()

	var resp *uhp.Response
	var named bool
	var err error
	for attempt := 0; ; attempt++ {
		if t.caps.Streaming {
			resp, named, err = t.follow(req, key, v)
		} else {
			resp, err = t.client.Create(t.stops.work, req, key)
			named = resp != nil
		}
		if err == nil || named || t.stopped() || !retryable(err) || attempt >= t.retries {
			break
		}
		wait := t.backoff(attempt)
		t.log.logf("%s: %v; trying again in %s", tr.Who, err, wait.Round(100*time.Millisecond))
		if sleep(t.stops.work, wait) != nil {
			break
		}
	}
	v.end()
	if !t.caps.Streaming && resp != nil {
		v.whole(answerText(resp)) // it could not be shown as it came
	}
	if named {
		t.tasks++ // it ran, whether or not it got to its end
	}
	if resp != nil {
		tr.Response, tr.Session = resp.ID, sessionOf(resp)
		if resp.Status != uhp.StatusInProgress {
			t.settle(tr, resp)
		}
	}

	switch {
	case errors.Is(err, errStopped) || (err != nil && t.stopped()):
		if !named {
			t.cancelUnnamed(own)
		}
		if resp == nil || resp.Status == uhp.StatusInProgress {
			tr.Status = statusStopped
		}
		if tr.Status != string(uhp.StatusCompleted) {
			tr.Detail = "stopped by Ctrl-C"
		}
		return resp, errStopped
	case err != nil && named:
		tr.Status, tr.Detail = statusLost, err.Error()
		return resp, err
	case err != nil:
		tr.Status, tr.Detail = statusRefused, err.Error()
		return nil, err
	}
	return resp, nil
}

// settle records how a task ended, and counts its tokens.
func (t *team) settle(tr *turnRecord, resp *uhp.Response) {
	tr.Status, tr.Usage, tr.Answer, tr.Detail = string(resp.Status), resp.Usage, answerText(resp), ""
	if u := resp.Usage; u != nil {
		t.metered++
		t.tokensIn += u.InputTokens
		t.tokensOut += u.OutputTokens
		t.cacheRead += u.CacheReadTokens
		t.cacheWrite += u.CacheWriteTokens
	}
	switch resp.Status {
	case uhp.StatusIncomplete:
		tr.Detail = "stopped short: " + reasonOf(resp)
	case uhp.StatusFailed:
		tr.Detail = "the task failed without saying why"
		if resp.Error != nil {
			tr.Detail = resp.Error.Error()
		}
	case uhp.StatusCancelled:
		tr.Detail = "cancelled"
	}
}

// follow streams a task: the first event names it, the text is shown as the
// agent writes it, and the last event is the result. The bool reports whether
// the task was named, after which the request must not be sent again.
//
// A stream that breaks after the task was named loses nothing: the task runs
// on, and is read back with Get, which is the record of a task. Ctrl-C stops
// it on the server, where stopping it counts; closing the connection would
// leave the agent working.
func (t *team) follow(req uhp.CreateResponseRequest, key string, v *voice) (*uhp.Response, bool, error) {
	st, err := t.client.Stream(t.stops.work, req, key)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = st.Close() }()
	var first *uhp.Response
	for {
		ev, err := st.Next()
		if err != nil {
			v.end()
			if t.stopped() {
				if first == nil {
					return nil, false, errStopped
				}
				if end := t.stop(first.ID); end != nil {
					return end, true, errStopped
				}
				return first, true, errStopped
			}
			if first == nil {
				if errors.Is(err, io.EOF) {
					err = errors.New("the stream ended before it named the task")
				}
				return nil, false, err
			}
			t.log.logf("lost the stream of %s (%v); reading it back", first.ID, err)
			resp, err := t.wait(first.ID)
			if resp == nil {
				return first, true, err
			}
			if err == nil {
				v.whole(answerText(resp))
			}
			return resp, true, err
		}
		if first == nil && ev.Response != nil && ev.Response.ID != "" {
			first = ev.Response
		}
		v.event(ev)
		if ev.IsTerminal() && ev.Response != nil {
			return ev.Response, true, nil
		}
	}
}

// wait reads a task back until it has ended. Reading is safe on any server,
// where sending the request again is not: a server that ignores
// Idempotency-Key would start the work a second time.
//
// A task that cannot be read back is cancelled before wait gives up on it:
// nobody would be following it then, and it would run on, and bill, unseen.
func (t *team) wait(id string) (*uhp.Response, error) {
	failures := 0
	for {
		resp, err := t.client.Get(t.stops.work, id)
		switch {
		case err == nil && resp.Status != uhp.StatusInProgress:
			return resp, nil
		case err == nil:
			failures = 0
		case t.stopped():
			return t.stop(id), errStopped
		default:
			if isCode(err, uhp.CodeResponseNotFound) {
				return nil, err
			}
			failures++
			if failures > t.retries {
				t.cancel(id)
				return nil, fmt.Errorf("cannot read %s back (%w), so it was cancelled", id, err)
			}
		}
		if sleep(t.stops.work, t.pollEvery) != nil {
			return t.stop(id), errStopped
		}
	}
}

// stopWait is how long a stopped task is waited for, to end on the server.
const stopWait = 30 * time.Second

// stop cancels a task and waits for it to end, under the context the second
// Ctrl-C ends. It returns the task ended, or nil when it was not seen to end.
//
// The wait is the point. A server records the files a task wrote when the
// task ends, and answers a cancel before that (uhpd does both), so the files
// listed straight after a cancel would not hold the ones the stopped turn
// wrote, and the bundle would lose them.
func (t *team) stop(id string) *uhp.Response {
	if !t.cancel(id) {
		return nil
	}
	ctx, done := context.WithTimeout(t.stops.after, stopWait)
	defer done()
	for {
		resp, err := t.client.Get(ctx, id)
		if err == nil && resp.Status != uhp.StatusInProgress {
			return resp
		}
		if sleep(ctx, t.pollEvery) != nil {
			if t.stops.after.Err() == nil {
				t.log.logf("%s had not ended %s after it was cancelled, so the files it wrote last may be missing",
					id, stopWait)
			}
			return nil
		}
	}
}

// cancel asks the server to stop a task, and reports whether it took the
// request. It has a context of its own, which the second Ctrl-C ends: a
// cancel that cannot be sent is worth knowing about rather than waiting on.
func (t *team) cancel(id string) bool {
	if !t.caps.Cancellation {
		t.log.logf("the server cannot cancel tasks, so %s runs on", id)
		return false
	}
	ctx, done := context.WithTimeout(t.stops.after, 15*time.Second)
	defer done()
	if _, err := t.client.Cancel(ctx, id); err != nil {
		t.log.logf("could not cancel %s: %v", id, err)
		return false
	}
	t.log.logf("cancelled %s on the server", id)
	return true
}

// cancelUnnamed stops a task Ctrl-C caught before its id was known: on a
// server that does not stream, or in the moment before a stream names its
// task. What runs in the session it continues is cancelled. A first turn has
// no session yet, so on a harness this run made, where every session is this
// run's, each one is cancelled. The planner's first turn runs on a harness
// that is not this run's, and may carry on.
func (t *team) cancelUnnamed(own owner) {
	ctx, done := context.WithTimeout(t.stops.after, 15*time.Second)
	defer done()
	var sessions []string
	switch {
	case own.session != "":
		sessions = append(sessions, own.session)
	case own.harness != "" && t.caps.SessionListing:
		list, err := t.client.ListSessions(ctx, uhp.SessionFilter{Harness: own.harness})
		if err != nil {
			t.log.logf("could not list the sessions on %s to cancel the task in one: %v", own.harness, err)
			return
		}
		for _, s := range list.Sessions {
			sessions = append(sessions, s.ID)
		}
	}
	if len(sessions) == 0 {
		t.log.logf("the task had not been named, so it could not be cancelled; it may still run on the server")
		return
	}
	for _, id := range sessions {
		if err := t.client.CancelSession(ctx, id); err != nil {
			t.log.logf("could not cancel what runs in %s: %v", id, err)
			continue
		}
		t.log.logf("cancelled what was running in %s", id)
	}
}

// key is a task's Idempotency-Key: the run's id and the turn's label, which
// is unique within the run. A run has an id of its own, so running the team
// again starts new tasks; within a run, a start sent twice is one task.
func (t *team) key(label string) string { return "agent-team/" + t.runID + "/" + label }

// budgets are the --max-step and --timeout each task is sent, and nil when
// they are unset, so that --max-step 0, which asks for no tool calls at all,
// is not mistaken for no limit.
func (t *team) budgets() (maxStep, timeoutSeconds *int) {
	if t.cfg.maxStep >= 0 {
		n := t.cfg.maxStep
		maxStep = &n
	}
	if t.cfg.timeout > 0 {
		s := int(math.Ceil(t.cfg.timeout.Seconds()))
		timeoutSeconds = &s
	}
	return maxStep, timeoutSeconds
}

func (t *team) backoff(n int) time.Duration {
	d := t.retryMax
	if n < 16 && t.retryBase<<n < t.retryMax {
		d = t.retryBase << n
	}
	// Up to half again, at random, so that two clients refused together do
	// not come back together.
	return d + rand.N(d/2+1) // #nosec G404 -- jitter, not a secret.
}

// retryable reports whether a refused start is worth sending again, under the
// same key, after a wait.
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

// makePlan asks the planner for the team and the steps. A plan that does not
// hold to the rules goes back to the planner once, on its own session, with
// every problem listed; a second plan that does not hold either ends the run,
// because a third ask is unlikely to go better and every ask costs a task.
func (t *team) makePlan() error {
	s := t.seats[0]
	t.log.logf("asking %s for a plan; Ctrl-C stops it", s.describe())
	first, err := t.askPlanner("plan", "", uhp.CreateResponseRequest{
		Input:        t.cfg.brief,
		Instructions: plannerInstructions(t.rules, t.seats),
	})
	if err != nil {
		return err
	}
	p, problems := t.readPlanAnswer(first.answer)
	if len(problems) == 0 {
		t.plan = p
		return nil
	}
	t.log.logf("the plan cannot be used as it is:")
	for _, pr := range problems {
		t.log.logf("  - %s", pr)
	}
	t.log.logf("sending it back to the planner to fix, once (1 more task)")
	second, err := t.askPlanner("plan-repair", first.session, uhp.CreateResponseRequest{
		Input:              repairText(problems),
		PreviousResponseID: &first.id,
	})
	if err != nil {
		return err
	}
	p, problems = t.readPlanAnswer(second.answer)
	if len(problems) > 0 {
		return fmt.Errorf("the planner's second plan could not be used either:\n  - %s",
			strings.Join(problems, "\n  - "))
	}
	t.plan = p
	return nil
}

// plannerAnswer is what one of the planner's turns came back with.
type plannerAnswer struct{ id, session, answer string }

// askPlanner runs one of the planner's turns on the first --harness, quietly:
// the answer is JSON for agent-team, not words for the person.
func (t *team) askPlanner(label, session string, req uhp.CreateResponseRequest) (plannerAnswer, error) {
	s := t.seats[0]
	req.Model = s.Model
	req.Metadata = map[string]any{"harness_id": s.Harness.ID}
	tr := &turnRecord{Who: "planner", Label: label}
	t.planner = append(t.planner, tr)
	resp, err := t.task(tr, owner{session: session}, req, nil)
	if err != nil {
		return plannerAnswer{}, err
	}
	if resp.Status != uhp.StatusCompleted {
		return plannerAnswer{}, fmt.Errorf("the planner's task ended %s: %s", resp.Status, tr.Detail)
	}
	t.log.logf("the planner answered in %s (%s)", seconds(tr.Seconds), resp.ID)
	return plannerAnswer{id: resp.ID, session: sessionOf(resp), answer: tr.Answer}, nil
}

func (t *team) readPlanAnswer(answer string) (*Plan, []string) {
	text, err := planText(answer)
	if err != nil {
		return nil, []string{err.Error()}
	}
	return decodePlan(text, t.rules)
}

// voice prints one teammate's words as they arrive, every line led by its
// name: "copywriter> ". The tools it calls show where the server names them
// in the stream, which on uhpd is claude-code alone. A nil voice prints
// nothing, which is the planner's.
type voice struct {
	w       io.Writer
	prefix  string
	atStart bool // at the start of a line
}

func newVoice(w io.Writer, name string) *voice {
	return &voice{w: w, prefix: name + "> ", atStart: true}
}

func (v *voice) event(ev uhp.Event) {
	if v == nil {
		return
	}
	switch {
	case ev.Type == uhp.EventOutputTextDelta:
		v.write(ev.Delta)
	case ev.Type == uhp.EventOutputItemAdded && ev.Item != nil && ev.Item.Type == "function_call":
		v.end()
		v.write("  [" + ev.Item.Name + "]\n")
	case ev.Type == uhp.EventOutputItemAdded && ev.Item != nil && ev.Item.Type == "message":
		// A new message after one that did not end its line, so that two of
		// them do not run together.
		v.end()
	}
}

// write prints text, leading every line with the teammate's name. The text
// is the agent's, so it is made printable first: an agent can be talked into
// writing escape sequences, and a terminal obeys them.
func (v *voice) write(s string) {
	if v == nil {
		return
	}
	s = printable(s)
	for s != "" {
		if v.atStart {
			_, _ = io.WriteString(v.w, v.prefix)
			v.atStart = false
		}
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			_, _ = io.WriteString(v.w, s)
			return
		}
		_, _ = io.WriteString(v.w, s[:i+1])
		s = s[i+1:]
		v.atStart = true
	}
}

// end finishes a line left open.
func (v *voice) end() {
	if v != nil && !v.atStart {
		_, _ = io.WriteString(v.w, "\n")
		v.atStart = true
	}
}

// whole prints an answer that did not stream.
func (v *voice) whole(text string) {
	if v == nil || text == "" {
		return
	}
	v.end()
	v.write(text)
	v.end()
}

// answerText is the text of a response's messages, a blank line between two
// of them. The other output items, reasoning and tool calls, are how the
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

func sessionOf(resp *uhp.Response) string {
	s, _ := resp.Metadata["session_id"].(string)
	return s
}

func reasonOf(resp *uhp.Response) string {
	if reason, ok := resp.IncompleteDetails["reason"].(string); ok && reason != "" {
		return reason
	}
	return "no reason given"
}

// printable drops the characters a terminal acts on rather than shows, and
// the ones that make text read differently from how it is stored: control
// characters other than newline and tab, the bidirectional overrides,
// isolates and marks, and the tag characters, which show as nothing and which
// a model reads all the same.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case unicode.IsControl(r), r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069,
			r == 0x200E, r == 0x200F, r == 0x061C, r >= 0xE0000 && r <= 0xE007F:
			return -1
		}
		return r
	}, s)
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// clip shortens s to n characters, marking the cut.
func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// fenced puts text in a fence with more backticks than it holds, so that
// nothing in it can close the fence and pass for what is around it.
func fenced(text string) string {
	longest, run := 0, 0
	for _, r := range text {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", max(3, longest+1))
	return fence + "\n" + strings.TrimRight(text, "\n") + "\n" + fence
}

// seconds is a turn's time for a person: tenths below ten seconds, whole
// seconds above.
func seconds(s float64) string {
	if s < 10 {
		return fmt.Sprintf("%.1fs", s)
	}
	return fmt.Sprintf("%.0fs", s)
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	if strings.HasSuffix(word, "s") {
		return fmt.Sprintf("%d %ses", n, word)
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// thousands writes n with commas: 12,345.
func thousands(n int) string {
	s := fmt.Sprint(n)
	if n < 0 {
		return "-" + thousands(-n)
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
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

func marshalIndent(v any) ([]byte, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}
