package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/aenawi/uhp-go/internal/domain"
	"github.com/aenawi/uhp-go/uhp"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

// A turn this server cut short — a restart, a crash, a shutdown — can be carried
// on by the next task in its session, with a `resume` item chained on it (Tasks
// §3.3). This file is that half of an interruption: which turn can still be
// resumed, what the harness is told when one is, and what any other task does
// to it. The other half, how a turn comes to be interrupted at all, is in
// interrupted.go and drain.go. See ADR-0013.

// Resume is a request's `resume` item, as the transport read it: the person's
// note for the harness, which may be empty.
type Resume struct {
	Note string
}

// The values of ResumeNotPendingError.State.
const (
	// resumeNotInterrupted: the response ended on its own, or is still
	// running, or a budget, a question or a client's cancel ended it.
	resumeNotInterrupted = "not_interrupted"
)

// ResumeNotPendingError is a resume naming a response there is nothing to carry
// on from (409 `resume_not_pending`): it was not interrupted, or a later task
// in its session already resumed it or passed it over. A resume is single-use
// and explicit, so the second one for a turn is refused rather than run again.
type ResumeNotPendingError struct {
	ResponseID string
	// State says which: not_interrupted, resumed or passed_over.
	State string
}

func (e *ResumeNotPendingError) Error() string {
	if e.State == resumeNotInterrupted {
		return fmt.Sprintf("service: response %s was not interrupted, so there is nothing to resume", e.ResponseID)
	}
	return fmt.Sprintf("service: response %s was already %s by a later task", e.ResponseID,
		strings.ReplaceAll(e.State, "_", " "))
}

// resumeInput works out the task a `resume` item starts: the turn it names must
// be the one its session can still carry on, and the harness is told, in this
// server's words, that the turn was cut off, before anything the person added.
//
// The caller holds the session's start claim, so nothing else can resume the
// turn, or pass it over, between this read and the settle that follows the
// task's start.
func (s *TaskService) resumeInput(ctx context.Context, req CreateTaskRequest, sessionID string) (turnInput, error) {
	if req.PreviousResponseID == "" {
		// The transport refuses this first; the service refuses it too, so no
		// caller can start a session with a resume in it.
		return turnInput{}, fmt.Errorf("%w: a resume carries on the response named in previous_response_id",
			ErrInvalidInput)
	}
	cut, err := s.pendingInterruption(ctx, sessionID)
	if err != nil {
		return turnInput{}, err
	}
	if cut == nil || cut.ID != req.PreviousResponseID {
		return turnInput{}, s.resumeNotPending(ctx, req.PreviousResponseID)
	}
	request, err := s.cutRequest(ctx, cut)
	if err != nil {
		return turnInput{}, err
	}
	return turnInput{
		text:   resumePrompt(cut, request, req.Resume.Note),
		items:  req.InputItems,
		settle: s.settleInterruption(cut, domain.ResumeResumed),
	}, nil
}

// pendingInterruption finds the task in a session that can still be resumed,
// or nil: the newest task that ran, when the server cut it short and nothing
// has resumed it or passed it over since.
//
// A task refused at its start ran nothing, so it passes nothing over and is
// looked past, as it is for a question. Every task that runs settles the
// interruption before it, so only the newest one that ran can be holding one;
// the state recorded on it covers the newest going backwards, when a later
// task sent with `store: false` is deleted as it ends.
func (s *TaskService) pendingInterruption(ctx context.Context, sessionID string) (*domain.Task, error) {
	tasks, err := s.store.ListSessionTasks(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("%w: list tasks of session %q: %w", ErrStorage, sessionID, err)
	}
	for i := len(tasks) - 1; i >= 0; i-- {
		t := tasks[i]
		if neverRan(t) {
			continue
		}
		if t.Interrupted() && t.ResumeState == "" {
			return t, nil
		}
		return nil, nil
	}
	return nil, nil
}

// neverRan reports whether a task was refused at its start, by an adapter that
// would not run it, rather than run and ended.
func neverRan(t *domain.Task) bool {
	return t.Status == uhp.StatusFailed && t.Error != nil && t.Error.Code == uhpgo.CodeAdapterStartFailed
}

// resumeNotPending is the refusal for a resume naming a response that cannot be
// resumed, saying why.
func (s *TaskService) resumeNotPending(ctx context.Context, responseID string) error {
	refusal := &ResumeNotPendingError{ResponseID: responseID, State: resumeNotInterrupted}
	prev, found, err := s.store.GetTask(ctx, responseID)
	if err != nil {
		return fmt.Errorf("%w: read response %q: %w", ErrStorage, responseID, err)
	}
	if found && prev.Interrupted() {
		// Interrupted but not the turn its session can carry on: a later task
		// resumed it or passed it over. One that ran before this server kept
		// that record has none, and was passed over.
		refusal.State = prev.ResumeState
		if refusal.State == "" {
			refusal.State = domain.ResumePassedOver
		}
	}
	return refusal
}

// settleInterruption records on an interrupted task what became of it. Like
// settleQuestion, a failed write is logged rather than returned: the task that
// settles it is already running, and what the failure costs is a turn that
// still reads as resumable — so it is logged at ERROR.
func (s *TaskService) settleInterruption(cut *domain.Task, state string) func(context.Context) {
	return func(ctx context.Context) {
		cut.ResumeState = state
		if err := s.store.UpdateTask(ctx, cut); err != nil && !s.taskGone(ctx, cut.ID) {
			s.log.Error("could not record what became of an interrupted task; it may be resumed twice",
				"error", err, "task_id", cut.ID, "state", state)
		}
	}
}

// passOverInput is a task's input with one more effect: it leaves the session's
// interrupted turn behind, once it is running (Tasks §3.3: any other input
// chained on an interrupted response is a normal task).
func (s *TaskService) passOverInput(ctx context.Context, in turnInput, sessionID string) (turnInput, error) {
	cut, err := s.pendingInterruption(ctx, sessionID)
	if err != nil || cut == nil {
		return in, err
	}
	in.settle = settleBoth(in.settle, s.settleInterruption(cut, domain.ResumePassedOver))
	return in, nil
}

// settleBoth runs a, then b, either of which may be nil.
func settleBoth(a, b func(context.Context)) func(context.Context) {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	}
	return func(ctx context.Context) {
		a(ctx)
		b(ctx)
	}
}

// resumeRequestMax bounds how much of the cut turn's request a resume repeats,
// in characters. The prompt reaches every base as one argument, which Linux
// caps at 128 KiB, and the request was sent in full once already: what is
// repeated is a reminder for a harness whose own record of it did not survive.
const resumeRequestMax = 4000

// maxResumeChain bounds how far back cutRequest follows a turn that was itself
// a resume. Each hop is one read, and a chain this long is a job cut short
// eight times running.
const maxResumeChain = 8

// cutRequest is what the person asked of the cut turn, in their words: the text
// of its input items. A turn that was itself a resume asked nothing of its own,
// so the request is the one it carried on, followed back through the chain.
// Empty when the turn's request had no text, such as an answer to a question,
// which the harness's own record holds.
func (s *TaskService) cutRequest(ctx context.Context, cut *domain.Task) (string, error) {
	t := cut
	for range maxResumeChain {
		if !isResumeItems(t.InputItems) {
			return clip(itemsText(t.InputItems), resumeRequestMax), nil
		}
		if t.PreviousResponseID == nil {
			return "", nil
		}
		prev, found, err := s.store.GetTask(ctx, *t.PreviousResponseID)
		if err != nil {
			return "", fmt.Errorf("%w: read response %q: %w", ErrStorage, *t.PreviousResponseID, err)
		}
		if !found {
			return "", nil
		}
		t = prev
	}
	return "", nil
}

// isResumeItems reports whether a task's input was a resume, which stands
// alone in `input`.
func isResumeItems(items []json.RawMessage) bool {
	if len(items) != 1 {
		return false
	}
	var item struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(items[0], &item) == nil && item.Type == "resume"
}

// itemsText is the text of a request's input items, a line per part: a message
// item's content, as a string or as text parts, and a bare text part. Files,
// answers and resumes carry no words of the person's and are passed by.
func itemsText(items []json.RawMessage) string {
	type part struct {
		Type    string          `json:"type"`
		Text    string          `json:"text"`
		Content json.RawMessage `json:"content"`
	}
	textPart := func(p part) string {
		switch p.Type {
		case "input_text", "text", "output_text", "":
			return p.Text
		}
		return ""
	}
	var lines []string
	add := func(s string) {
		if strings.TrimSpace(s) != "" {
			lines = append(lines, s)
		}
	}
	for _, raw := range items {
		var item part
		if json.Unmarshal(raw, &item) != nil {
			continue
		}
		if len(item.Content) == 0 {
			add(textPart(item))
			continue
		}
		var s string
		if json.Unmarshal(item.Content, &s) == nil {
			add(s)
			continue
		}
		var parts []part
		if json.Unmarshal(item.Content, &parts) == nil {
			for _, p := range parts {
				add(textPart(p))
			}
		}
	}
	return strings.Join(lines, "\n")
}

// clip shortens s to at most limit characters, cutting on a character
// boundary and saying that it did.
func clip(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	runes := []rune(s)
	return strings.TrimRight(string(runes[:limit]), " \n\t") + " […]"
}

// resumePrompt is what the harness is told when it carries on a turn this
// server cut short (Tasks §3.3): that the turn was cut off, what of its
// working directory survived, that the step it was on may have happened, and
// to carry on rather than start again. Then the request it was working on,
// since its own record of the conversation may not have survived the cut, and
// last the person's note, as they wrote it.
//
// Every base hears this, and a base with a resume of its own — every base here
// — is also resumed into its own session, as any follow-up is.
func resumePrompt(cut *domain.Task, request, note string) string {
	var b strings.Builder
	b.WriteString("Your previous turn in this conversation was cut off before it finished, " +
		"because the server running you stopped or restarted.")
	var detail map[string]any
	if cut.Error != nil {
		detail = cut.Error.Detail
	}
	switch detail["workspace"] {
	case uhp.WorkspaceKept:
		b.WriteString(" The files in your working directory are as you left them.")
	case uhp.WorkspaceCheckpoint:
		b.WriteString(" The files in your working directory are as they were at your last saved step; " +
			"what you did after it is gone.")
	case uhp.WorkspaceLost:
		b.WriteString(" The files in your working directory did not survive; this conversation is all " +
			"that is left of the work.")
	}
	// §3.3 has a server say true unless it knows no step was in flight, so
	// anything but an explicit false is read as true.
	if repeat, ok := detail["effects_may_repeat"].(bool); !ok || repeat {
		b.WriteString(" The step you were taking when it stopped may or may not have finished: check what " +
			"it already did before you repeat anything that changes something outside your working directory.")
	}
	b.WriteString(" Carry on from where you stopped; do not start the work again.")
	if request != "" {
		b.WriteString("\n\nThe request you were working on:\n")
		b.WriteString(request)
	}
	if note != "" {
		b.WriteString("\n\nThe person adds:\n")
		b.WriteString(note)
	}
	return b.String()
}
