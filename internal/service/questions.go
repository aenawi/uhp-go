package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/aenawi/uhp-go/internal/askuser"
	"github.com/aenawi/uhp-go/internal/domain"
	"github.com/aenawi/uhp-go/internal/harness"
	"github.com/aenawi/uhp-go/uhp"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

// A task can end on a question for the person, and the next task in its
// session can answer it (Tasks §3.2). This file is both halves as the service
// sees them: the question a run ends on, and what a later task's input does to
// it — answers it, passes it over, or finds it gone. See ADR-0012.

// AskTool is the command a runtime starts to serve the ask_user tool over
// stdio MCP: uhpd itself, run with askuser.ServeArg. See cmd/uhpd.
type AskTool struct {
	Command string
	Args    []string
}

// WithAskTool gives every harness that can be given ask_user the tool, so a
// task on one can end on a question for the person (Tasks §3.2), and makes the
// server report input_requests.
//
// Without it no task here can ask, discovery says so, and no harness lists
// `input_requests`: an `input_response` then has no question to answer and is
// refused input_not_pending.
func WithAskTool(t AskTool) Option {
	return func(s *TaskService) {
		if t.Command == "" {
			return
		}
		s.askTool = &AskTool{Command: t.Command, Args: append([]string(nil), t.Args...)}
	}
}

// InputRequestsEnabled reports whether a task here can end on a question for
// the person: the discovery document's input_requests.
func (s *TaskService) InputRequestsEnabled() bool { return s.askTool != nil }

// asks reports whether a run on this adapter carries ask_user: the deployment
// can start the tool, the base can be given it, and the response will still be
// there to answer. A task sent with `store: false` is dropped the moment it
// ends, so a question it ended on could never be answered — it is not given
// the tool, and asks in prose like a base that cannot ask.
//
// A request served in a version from before questions is not given it either;
// see CreateTaskRequest.WithoutQuestions.
func (s *TaskService) asks(adapter harness.Adapter, req CreateTaskRequest) bool {
	if s.askTool == nil || req.WithoutQuestions || (req.Store != nil && !*req.Store) {
		return false
	}
	return uhpgo.HasCapability(adapter.Info().Capabilities, uhpgo.CapInputRequests)
}

// Answer is a request's `input_response` item, as the transport read it: the
// question it answers, and the answer.
type Answer struct {
	// RequestID is the `inreq_` id of the question it answers.
	RequestID string
	// Text is the answer. IsText is false when the item's `answer` was absent
	// or not a string, which no question takes.
	Text   string
	IsText bool
}

// InputNotPendingError is an answer to a question the response is not waiting
// on (409 `input_not_pending`): it never asked one by that id, or the question
// was answered, passed over by a later task, or let expire before one ran.
// Not a 404, which §3.2 rules out: the response exists.
type InputNotPendingError struct {
	RequestID string
	// State is what became of the question, when the response did ask it:
	// answered, voided or expired. Empty when it asked no question by that id.
	State string
}

func (e *InputNotPendingError) Error() string {
	if e.State != "" {
		return fmt.Sprintf("service: input request %s was already %s", e.RequestID, e.State)
	}
	return fmt.Sprintf("service: the response has no pending input request %s", e.RequestID)
}

// InputRequestExpiredError is an answer that came after the question's
// expires_at (410 `input_request_expired`). The question is gone: a new task
// gets the harness to ask again.
type InputRequestExpiredError struct {
	RequestID string
	ExpiresAt int64
}

func (e *InputRequestExpiredError) Error() string {
	return fmt.Sprintf("service: input request %s expired at %s; send a new task and the harness asks again",
		e.RequestID, time.Unix(e.ExpiresAt, 0).UTC().Format(time.RFC3339))
}

// InputResponseInvalidError is an answer that does not fit its question (422
// `input_response_invalid`). The question stays pending for a better one.
type InputResponseInvalidError struct {
	RequestID string
	Kind      string
	Reason    string
	// Options are the ids a choice or a confirm takes.
	Options []string
}

func (e *InputResponseInvalidError) Error() string {
	return fmt.Sprintf("service: %s; input request %s is still pending", e.Reason, e.RequestID)
}

// turnInput is what the session's question does to one task.
type turnInput struct {
	// text is what the harness is given as this task's input: the answer and
	// the question it answers, then anything else the request said.
	text string
	// items are the input items to store, with a secret answer redacted.
	items []json.RawMessage
	// env carries a secret answer to the harness for the one turn that
	// answers, and secrets is what this run must never report: that answer,
	// and every secret answered earlier in the session (secretBook).
	env     map[string]string
	secrets []string
	// remember is a secret this turn answers, to be masked in every later
	// turn of the session once this one is running.
	remember string
	// voided names the question this task passes over, for
	// metadata.voided_input_requests.
	voided []string
	// settle records what became of the question on the task that asked it.
	// It runs once this task is running and not before: a task that never
	// starts has not passed the question over, and leaves it standing.
	settle func(context.Context)
}

// questionInput works out what a task's input does to its session's question,
// and refuses an answer the question cannot take.
//
// The caller holds the session's start claim, so nothing else settles the
// question between this read and the settle that follows the task's start.
func (s *TaskService) questionInput(ctx context.Context, req CreateTaskRequest, sessionID string, now time.Time) (turnInput, error) {
	in := turnInput{text: req.Input, items: req.InputItems}
	if req.PreviousResponseID == "" {
		if req.Answer != nil {
			// The transport refuses this first; the service refuses it too,
			// so no caller can start a session with an answer in it.
			return turnInput{}, fmt.Errorf("%w: an input_response answers the response named in previous_response_id",
				ErrInvalidInput)
		}
		return in, nil
	}
	asking, err := s.pendingQuestion(ctx, sessionID)
	if err != nil {
		return turnInput{}, err
	}
	if req.Answer != nil {
		return s.answerInput(ctx, req, asking, now)
	}
	if asking == nil {
		return in, nil
	}
	// Anything but the answer passes the question over (§3.2), and is named
	// on the new response. A question already past its expiry is not pending,
	// so there is nothing to name; it is closed all the same, so it is never
	// found again.
	item := asking.InputRequest()
	state := domain.InputRequestExpired
	if !expired(item, now) {
		state = domain.InputRequestVoided
		in.voided = []string{item.ID}
	}
	in.settle = s.settleQuestion(asking, state)
	return in, nil
}

// pendingQuestion finds the task in a session whose question still stands, or
// nil. Every task that runs in a session settles the question before it, so
// only the newest task that asked one can be holding it, and only if nothing
// has settled it since; a task after it that failed to start settled nothing.
func (s *TaskService) pendingQuestion(ctx context.Context, sessionID string) (*domain.Task, error) {
	tasks, err := s.store.ListSessionTasks(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("%w: list tasks of session %q: %w", ErrStorage, sessionID, err)
	}
	for i := len(tasks) - 1; i >= 0; i-- {
		if tasks[i].InputRequest() == nil {
			continue
		}
		if tasks[i].InputRequestState != "" {
			return nil, nil
		}
		return tasks[i], nil
	}
	return nil, nil
}

// answerInput checks an answer against the question it names, in the order
// §3.2 gives the refusals: no such question pending, then an expired one, then
// an answer that does not fit.
func (s *TaskService) answerInput(ctx context.Context, req CreateTaskRequest, asking *domain.Task, now time.Time) (turnInput, error) {
	a := req.Answer
	var item *uhp.OutputItem
	if asking != nil && asking.ID == req.PreviousResponseID {
		item = asking.InputRequest()
	}
	if item == nil || item.ID != a.RequestID {
		return turnInput{}, s.notPending(ctx, req.PreviousResponseID, a.RequestID)
	}
	if expired(item, now) {
		return turnInput{}, &InputRequestExpiredError{RequestID: item.ID, ExpiresAt: item.ExpiresAt}
	}
	q := questionOf(item)
	reason := "the answer is a string"
	fits := a.IsText
	if fits {
		if err := q.Fits(a.Text); err != nil {
			reason, fits = err.Error(), false
		}
	}
	if !fits {
		return turnInput{}, &InputResponseInvalidError{
			RequestID: item.ID, Kind: q.Kind, Reason: reason, Options: optionIDs(q),
		}
	}

	in := turnInput{items: req.InputItems, settle: s.settleQuestion(asking, domain.InputRequestAnswered)}
	envName := ""
	if q.Kind == askuser.KindSecret {
		envName = answerEnvName(item.ID)
		in.env = map[string]string{envName: a.Text}
		in.secrets = []string{a.Text}
		in.remember = a.Text
		in.items = redactAnswer(req.InputItems, item.ID)
	}
	in.text = answerPrompt(q, a.Text, envName)
	if strings.TrimSpace(req.Input) != "" {
		in.text += "\n\nThey also wrote:\n" + req.Input
	}
	return in, nil
}

// notPending is the refusal for an answer naming a question the response is
// not waiting on, saying what became of it when the response did ask it.
func (s *TaskService) notPending(ctx context.Context, responseID, requestID string) error {
	refusal := &InputNotPendingError{RequestID: requestID}
	prev, found, err := s.store.GetTask(ctx, responseID)
	if err != nil {
		return fmt.Errorf("%w: read response %q: %w", ErrStorage, responseID, err)
	}
	if found {
		if item := prev.InputRequest(); item != nil && item.ID == requestID {
			refusal.State = prev.InputRequestState
		}
	}
	return refusal
}

// settleQuestion records on the task that asked what became of its question.
//
// A failed write is logged and not returned: the task that settles it is
// already running, and failing it now would stop work a client is waiting on
// over bookkeeping. What the failure costs is a question that still reads as
// pending — so it is logged at ERROR, where somebody will see it.
func (s *TaskService) settleQuestion(asking *domain.Task, state string) func(context.Context) {
	return func(ctx context.Context) {
		asking.InputRequestState = state
		if err := s.store.UpdateTask(ctx, asking); err != nil && !s.taskGone(ctx, asking.ID) {
			s.log.Error("could not record what became of a question; it may be answered twice",
				"error", err, "task_id", asking.ID, "state", state)
		}
	}
}

func expired(item *uhp.OutputItem, now time.Time) bool {
	return item.ExpiresAt != 0 && now.Unix() > item.ExpiresAt
}

func questionOf(item *uhp.OutputItem) askuser.Question {
	return askuser.Question{Kind: item.Kind, Prompt: item.Prompt, Options: item.Options, ExpiresAt: item.ExpiresAt}
}

func optionIDs(q askuser.Question) []string {
	if len(q.Options) == 0 {
		return nil
	}
	ids := make([]string, len(q.Options))
	for i, o := range q.Options {
		ids[i] = o.ID
	}
	return ids
}

// notEnvName is everything an environment variable name may not hold.
var notEnvName = regexp.MustCompile(`[^A-Za-z0-9]+`)

// answerEnvName is the variable a secret answer reaches the harness in, named
// after the question so two answers in one turn could not collide.
func answerEnvName(requestID string) string {
	id := strings.TrimPrefix(requestID, "inreq_")
	return "UHP_ANSWER_" + strings.ToUpper(notEnvName.ReplaceAllString(id, "_"))
}

// answerPrompt is the answer as the harness is given it: the question, then the
// answer, as the person's reply. §3.2 has the question travel with the answer
// so the harness does not depend on its own record of having asked.
//
// The question and the option ids are the model's own words, written after
// whatever it read in the task, and this text reaches it as the person's; so
// they come back quoted, unable to close their quotes or start a line of their
// own. What the person typed comes back as typed. A secret is never in the
// text at all: the harness is told which variable holds it.
func answerPrompt(q askuser.Question, answer, envName string) string {
	asked := "You asked the person: " + quote(q.Prompt)
	switch {
	case envName != "":
		return asked + "\nThey answered with a secret, which is not written here. It is in the " +
			"environment variable " + envName + " for this turn only: read it from there when you " +
			"need it, and never print, repeat or store its value."
	case q.Kind == askuser.KindChoice || q.Kind == askuser.KindConfirm:
		return asked + "\nThey answered: " + quote(answer) + " (" + quote(q.Label(answer)) + ")"
	default:
		return asked + "\nThey answered:\n" + answer
	}
}

// quote renders s as a JSON string: quoted, with every quote, backslash and
// line break inside it escaped.
func quote(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		// Unreachable: a string always encodes.
		return `""`
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// redactedAnswer stands in for a secret answer wherever a client could read it.
const redactedAnswer = "[redacted]"

// redactAnswer is the input items with a secret answer replaced: §3.2 keeps it
// out of `input_items` along with everything else a client reads.
//
// The answer's item is replaced whole, by one this server writes, rather than
// patched. The transport read it with encoding/json, which matches keys without
// regard to case and lets the last of two duplicates win — so `"Answer"`, or an
// `"answer"` and an `"Answer"` side by side, is the answer the harness got, and
// patching the one key spelled `answer` would store the other as sent. An item
// is the answer's when its type reads as `input_response` the same way, and a
// request carries at most one.
func redactAnswer(items []json.RawMessage, requestID string) []json.RawMessage {
	redacted, err := json.Marshal(map[string]string{
		"type": "input_response", "input_request_id": requestID, "answer": redactedAnswer,
	})
	if err != nil {
		// Unreachable: a map of strings always encodes.
		redacted = json.RawMessage(`{"type":"input_response","answer":"` + redactedAnswer + `"}`)
	}
	out := make([]json.RawMessage, len(items))
	for i, raw := range items {
		out[i] = raw
		var item struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(raw, &item) == nil && item.Type == "input_response" {
			out[i] = redacted
		}
	}
	return out
}

// secretBook remembers each secret answered in a session, so every later turn
// in it is masked as well as the one that answered.
//
// The agent was given the value, and a tool that printed it has put it in the
// runtime's own transcript, which every later turn resumes. A later turn that
// repeats it would otherwise report it, and §3.2 keeps a secret out of every
// event, not only the next turn's. The book is in memory and nowhere else: a
// secret this server wrote to its store would be one more place to leak it
// from, so after a restart later turns are masked no more — which is said in
// docs/api.md rather than left to be found.
type secretBook struct {
	mu        sync.Mutex
	bySession map[string][]string
}

func newSecretBook() *secretBook { return &secretBook{bySession: make(map[string][]string)} }

func (b *secretBook) of(session string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.bySession[session]...)
}

func (b *secretBook) add(session, secret string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, have := range b.bySession[session] {
		if have == secret {
			return
		}
	}
	b.bySession[session] = append(b.bySession[session], secret)
}

func (b *secretBook) forget(session string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.bySession, session)
}

// questionWatch follows a run's calls to ask_user until one of them is
// accepted. It belongs to the supervisor goroutine and needs no lock.
type questionWatch struct {
	// asked is each call's question, by call id, until its result arrives.
	asked map[string]*askuser.Question
	// accepted is the question the run ends on, once the tool has said yes.
	accepted *askuser.Question
}

// accepts reports whether upd is the result that accepts one of the run's
// questions — the moment the turn ends (ADR-0012). The call is not that
// moment: the runtime's own transcript then holds a call without its answer,
// and a resume continues from the transcript.
func (w *questionWatch) accepts(upd harness.RunUpdate) bool {
	if w.accepted != nil || upd.ToolCallID == "" {
		return false
	}
	switch upd.Type {
	case harness.UpdateToolCall:
		if upd.Question != nil {
			if w.asked == nil {
				w.asked = make(map[string]*askuser.Question)
			}
			w.asked[upd.ToolCallID] = upd.Question
		}
	case harness.UpdateToolResult:
		if q, ok := w.asked[upd.ToolCallID]; ok && askuser.Accepted(upd.ToolOutput) {
			w.accepted = q
			return true
		}
	}
	return false
}

// questionEvents is endOnQuestion for a run that ended `incomplete` for
// `reason`, and nothing for one a budget stopped.
func questionEvents(task *domain.Task, reason string, q *askuser.Question, seq *sequencer) []uhpgo.Event {
	if reason != uhp.ReasonInputRequired || q == nil {
		return nil
	}
	return endOnQuestion(task, *q, seq)
}

// endOnQuestion puts the question a run ended on into its response, and
// returns the events that say so: the question as the message's last words,
// so a client that renders only message items shows it (§3.1), and then the
// `input_request` item itself, the response's last.
func endOnQuestion(task *domain.Task, q askuser.Question, seq *sequencer) []uhpgo.Event {
	text := q.Text()
	if task.Text() != "" {
		text = "\n\n" + text
	}
	evs := appendText(task, seq, text)

	item := uhp.OutputItem{
		ID: newInputRequestID(), Type: "input_request", Status: "completed",
		Kind: q.Kind, Prompt: q.Prompt, Options: q.Options, ExpiresAt: q.ExpiresAt,
	}
	task.Output = append(task.Output, item)
	idx := len(task.Output) - 1
	// Streaming §2.2: every item type travels as added, then done. The shell
	// says what the item is and nothing of what it asks.
	shell := uhp.OutputItem{ID: item.ID, Type: item.Type, Status: "in_progress", Kind: item.Kind}
	return append(evs,
		seq.next(uhp.Event{Type: "response.output_item.added", Item: &shell, ItemID: item.ID, OutputIndex: intp(idx)}),
		seq.next(uhp.Event{Type: "response.output_item.done", Item: &item, ItemID: item.ID, OutputIndex: intp(idx)}),
	)
}

func newInputRequestID() string {
	return "inreq_" + strings.ReplaceAll(uuid.NewString(), "-", "")
}

// redactRun keeps a run's secret answers out of everything it reports (Tasks
// §3.2): each secret is replaced in the text, the tool calls, their results and
// a failure's words before the supervisor sees any of it, so it reaches no
// event, no stored response and no read.
//
// Text arrives a fragment at a time and a secret can straddle two fragments,
// so the end of the text that could still be the start of one is held back
// until the next fragment settles it — or until the run ends, when what is held
// cannot be a secret and goes out.
func redactRun(in <-chan harness.RunUpdate, secrets []string) <-chan harness.RunUpdate {
	out := make(chan harness.RunUpdate, cap(in))
	r := newRedactor(secrets)
	go func() {
		defer close(out)
		for upd := range in {
			for _, u := range r.updates(upd) {
				out <- u
			}
		}
		if held := r.flush(); held != "" {
			out <- harness.RunUpdate{Type: harness.UpdateDelta, Delta: held}
		}
	}()
	return out
}

// redactor replaces secrets in a run's updates. It holds one run's state.
type redactor struct {
	// forms are each secret as it can appear: as typed, and as it reads inside
	// a JSON string, which is how a tool call's arguments carry it.
	forms []string
	// held is the end of the text so far that could be the start of a secret.
	held string
}

func newRedactor(secrets []string) *redactor {
	r := &redactor{}
	for _, s := range secrets {
		if s == "" {
			continue
		}
		r.forms = append(r.forms, s)
		if q := quote(s); len(q) > 2 && q[1:len(q)-1] != s {
			r.forms = append(r.forms, q[1:len(q)-1])
		}
	}
	return r
}

func (r *redactor) mask(s string) string {
	for _, f := range r.forms {
		s = strings.ReplaceAll(s, f, redactedAnswer)
	}
	return s
}

// updates is upd with every secret masked: none, one or two updates, since a
// text fragment can be held back whole and a terminal update is preceded by
// whatever text was held.
func (r *redactor) updates(upd harness.RunUpdate) []harness.RunUpdate {
	switch upd.Type {
	case harness.UpdateDelta:
		text := r.mask(r.held + upd.Delta)
		keep := r.holdBack(text)
		r.held, upd.Delta = text[len(text)-keep:], text[:len(text)-keep]
		if upd.Delta == "" {
			return nil
		}
		return []harness.RunUpdate{upd}
	case harness.UpdateToolCall:
		upd.ToolName = r.mask(upd.ToolName)
		upd.ToolArguments = r.mask(upd.ToolArguments)
		if upd.Question != nil {
			// Parsed from the arguments before they were masked, so every
			// string of it is masked again here: the question goes into the
			// response as an item and as the message's last words.
			q := *upd.Question
			q.Prompt = r.mask(q.Prompt)
			q.Options = make([]uhp.InputRequestOption, len(upd.Question.Options))
			for i, o := range upd.Question.Options {
				q.Options[i] = uhp.InputRequestOption{ID: r.mask(o.ID), Label: r.mask(o.Label)}
			}
			upd.Question = &q
		}
	case harness.UpdateToolResult:
		upd.ToolOutput = r.mask(upd.ToolOutput)
	}
	if upd.Err != nil {
		// Replaced only when a secret was in it, so an error with nothing to
		// hide keeps its type for whoever reads it next.
		if msg := r.mask(upd.Err.Error()); msg != upd.Err.Error() {
			upd.Err = errors.New(msg)
		}
	}
	if upd.Type.Terminal() {
		if held := r.flush(); held != "" {
			return []harness.RunUpdate{{Type: harness.UpdateDelta, Delta: held}, upd}
		}
	}
	return []harness.RunUpdate{upd}
}

// holdBack is how many bytes at the end of text are a proper prefix of some
// form of a secret, and so cannot be sent until more text says which.
func (r *redactor) holdBack(text string) int {
	keep := 0
	for _, f := range r.forms {
		for n := min(len(f)-1, len(text)); n > keep; n-- {
			if strings.HasSuffix(text, f[:n]) {
				keep = n
				break
			}
		}
	}
	return keep
}

func (r *redactor) flush() string {
	held := r.held
	r.held = ""
	return held
}
