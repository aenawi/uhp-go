package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"

	"github.com/aenawi/uhp-go/uhp"
)

// job follows one long job to its end: each turn until it ends, and a resume
// for every turn the server cut short, until one completes.
type job struct {
	client    *uhp.Client
	cfg       config
	caps      uhp.Capabilities
	st        *state
	out, note io.Writer

	// pollEvery is how often a turn is read back when there is no stream to
	// follow, and how often a server that is not answering is asked again.
	pollEvery time.Duration

	// shown is how much of each turn's text has been printed, so a turn that
	// is followed by its stream, then read back, prints nothing twice.
	shown       map[string]int
	atLineStart bool
}

func newJob(c *uhp.Client, cfg config, caps uhp.Capabilities, st *state, out, note io.Writer) *job {
	return &job{
		client: c, cfg: cfg, caps: caps, st: st, out: out, note: note,
		pollEvery: 2 * time.Second, shown: make(map[string]int), atLineStart: true,
	}
}

// run follows the job until a turn completes, the job ends some other way, or
// Ctrl-C stops the following.
func (j *job) run(ctx context.Context) int {
	if !j.caps.Idempotency {
		j.say("warning: the server ignores Idempotency-Key, so a request sent again after a lost " +
			"connection could start a turn twice")
	}
	var resp *uhp.Response
	var err error
	if cur := j.st.current(); cur != "" {
		j.say("picking up job %s from %s: following %s", j.st.Job, j.st.path, cur)
		resp, err = j.follow(ctx, cur)
	} else {
		resp, err = j.send(ctx, j.startRequest(), j.st.startKey(), false)
	}
	for {
		if err != nil {
			return j.stopped(ctx, err)
		}
		switch {
		case resp.Status == uhp.StatusCompleted:
			return j.finish(ctx)
		case interrupted(resp):
			j.say("%s was cut short by the server: %s", resp.ID, describeCut(resp))
			if j.st.Resumes >= j.cfg.maxResumes {
				j.say("the job has been resumed %d times already (--max-resumes %d), so it stops here; "+
					"run again with a higher --max-resumes to carry it on", j.st.Resumes, j.cfg.maxResumes)
				return exitEnded
			}
			if err = j.waitForServer(ctx); err == nil {
				resp, err = j.resume(ctx, resp)
			}
		default:
			j.say("%s ended %s, which is not something a resume carries on: %s", resp.ID, resp.Status, why(resp))
			return exitEnded
		}
	}
}

func (j *job) startRequest() uhp.CreateResponseRequest {
	return uhp.CreateResponseRequest{
		Input: j.st.Task, Model: j.st.Model, Instructions: j.st.Instructions,
		Metadata: map[string]any{"harness_id": j.st.Harness},
	}
}

// resume carries on a turn the server cut short, in its session (Tasks §3.3).
// The job's own model and instructions go with it, since a resume, like any
// follow-up, takes them from its request; the server tells the agent it was
// cut off, and the note comes after that, in the person's words.
func (j *job) resume(ctx context.Context, cut *uhp.Response) (*uhp.Response, error) {
	j.say("resuming it in session %s (resume %d of at most %d), with the note: %q",
		j.st.Session, j.st.Resumes+1, j.cfg.maxResumes, j.st.Note)
	req := uhp.CreateResponseRequest{
		Input:              []uhp.Resume{{Type: "resume", Note: j.st.Note}},
		PreviousResponseID: &cut.ID,
		Model:              j.st.Model,
		Instructions:       j.st.Instructions,
		Metadata:           map[string]any{"harness_id": j.st.Harness},
	}
	resp, err := j.send(ctx, req, j.st.resumeKey(cut.ID), true)
	if e, ok := uhp.AsError(err); ok && e.Code == uhp.CodeResumeNotPending {
		return j.notPending(ctx, cut, e)
	}
	return resp, err
}

// notPending answers a resume the server refused because the cut turn cannot
// be carried on: it was resumed already, or a later task ran after it. The
// first is this job's own resume, sent by a run that did not hear back — a
// server that restarts forgets the idempotency key that would have found it —
// so the job follows the turn that resume started. The second is somebody
// else's task, and the job stops rather than adopt it.
func (j *job) notPending(ctx context.Context, cut *uhp.Response, refusal *uhp.Error) (*uhp.Response, error) {
	state, _ := refusal.Detail["state"].(string)
	if state != "resumed" {
		return nil, fmt.Errorf("%s cannot be resumed (%s): a later task ran in its session after it. "+
			"`uhpc turns %s` shows what ran", cut.ID, refusal.Message, j.st.Session)
	}
	next, err := j.turnAfter(ctx, cut.ID)
	if err != nil {
		return nil, err
	}
	j.say("%s was resumed already, by %s; following that", cut.ID, next)
	j.st.Resumes++
	if err := j.adopt(next, j.st.Session); err != nil {
		return nil, err
	}
	return j.follow(ctx, next)
}

// turnAfter is the turn that carried the session on after the given one: the
// newest turn after it that ran. A turn the server could not start — its CLI
// would not run — is a record and not a turn of the job: it ended failed with a
// `server_error`, ran nothing, and is passed by, as the server itself passes it
// by when it decides what a resume names.
func (j *job) turnAfter(ctx context.Context, id string) (string, error) {
	raw, err := j.client.SessionTurns(ctx, j.st.Session)
	if err != nil {
		return "", fmt.Errorf("reading session %s: %w", j.st.Session, err)
	}
	ids := make([]string, 0, len(raw))
	for _, item := range raw {
		var turn struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(item, &turn) == nil && turn.ID != "" {
			ids = append(ids, turn.ID)
		}
	}
	for i := len(ids) - 1; i >= 0 && ids[i] != id; i-- {
		resp, err := j.client.Get(ctx, ids[i])
		if err != nil {
			return "", fmt.Errorf("reading %s: %w", ids[i], err)
		}
		if resp.Status == uhp.StatusFailed && resp.Error != nil && resp.Error.Type == uhp.ErrorTypeServerError {
			continue
		}
		return ids[i], nil
	}
	return "", fmt.Errorf("the server says %s was resumed, and session %s has no turn after it that ran", id, j.st.Session)
}

// send starts a turn and follows it to its end.
//
// It is sent again, under the same key, while the server is not answering it —
// a connection that broke before the server named the turn, or a server error
// such as a `503` from a server too busy to start one — and until --wait runs
// out. A server that kept the key answers a repeat with the turn it already
// started, and one that refused the start gave the key back, so a repeat
// starts nothing twice. A refusal of the request itself is not sent again.
func (j *job) send(ctx context.Context, req uhp.CreateResponseRequest, key string, resumed bool) (*uhp.Response, error) {
	deadline := time.Now().Add(j.cfg.wait)
	pause := j.pollEvery
	for {
		st, err := j.client.Stream(ctx, req, key)
		if err == nil {
			resp, named, werr := j.watch(ctx, st, resumed)
			_ = st.Close()
			switch {
			case werr == nil:
				return resp, nil
			case named != "" && ctx.Err() != nil:
				// Ctrl-C, not a lost connection.
				return nil, ctx.Err()
			case named != "":
				// Named, so it can be read back whatever happened to the
				// connection: a server that stopped will say so on the
				// response once it is back.
				j.say("lost the stream of %s (%v)", named, werr)
				return j.follow(ctx, named)
			}
			err = werr
		}
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case !down(err):
			return nil, err
		case time.Now().After(deadline):
			return nil, fmt.Errorf("the turn could not be started within %s (--wait): %w", j.cfg.wait, err)
		}
		j.say("the turn was not started (%v); sending it again", err)
		if werr := j.waitForServer(ctx); werr != nil {
			return nil, werr
		}
		if err := sleep(ctx, pause); err != nil {
			return nil, err
		}
		pause = min(2*pause, 30*time.Second)
	}
}

// watch reads a turn's stream to its end, printing the agent's text as it
// arrives. It reports the turn's id once the server has named it, so the turn
// can be read back if the stream breaks.
func (j *job) watch(ctx context.Context, st *uhp.Stream, resumed bool) (*uhp.Response, string, error) {
	named := ""
	for {
		ev, err := st.Next()
		if err != nil {
			if err == io.EOF {
				err = errors.New("the stream ended before the turn did")
			}
			return nil, named, err
		}
		if named == "" && ev.Response != nil && ev.Response.ID != "" {
			named = ev.Response.ID
			session, _ := ev.Response.Metadata["session_id"].(string)
			if resumed {
				j.st.Resumes++
			}
			if err := j.adopt(named, session); err != nil {
				return nil, named, err
			}
			verb := "started"
			if resumed {
				verb = "resumed the job as"
			}
			j.say("%s %s in session %s", verb, named, session)
		}
		switch ev.Type {
		case uhp.EventOutputTextDelta:
			j.print(named, ev.Delta)
		case uhp.EventOutputItemDone:
			if ev.Item != nil && ev.Item.Type == "function_call" {
				j.line("  [" + printable(ev.Item.Name) + "]")
			}
		}
		if ev.IsTerminal() && ev.Response != nil {
			if !j.atLineStart {
				j.line("")
			}
			return ev.Response, named, nil
		}
		if ctx.Err() != nil {
			return nil, named, ctx.Err()
		}
	}
}

// follow reads a turn back until it ends, printing what it says as it grows.
// It is how a turn is followed without its stream: one this program started
// before it restarted, or one whose stream broke. A server that stops
// answering is waited for, and the turn read again once it is back.
func (j *job) follow(ctx context.Context, id string) (*uhp.Response, error) {
	for {
		resp, err := j.client.Get(ctx, id)
		switch {
		case err == nil:
			text := answerText(resp)
			if n := j.shown[id]; len(text) > n {
				j.print(id, text[n:])
			}
			if resp.Status != uhp.StatusInProgress {
				if !j.atLineStart {
					j.line("")
				}
				return resp, nil
			}
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case !down(err):
			return nil, fmt.Errorf("reading %s: %w", id, err)
		default:
			if werr := j.waitForServer(ctx); werr != nil {
				return nil, werr
			}
			continue
		}
		if err := sleep(ctx, j.pollEvery); err != nil {
			return nil, err
		}
	}
}

// waitForServer returns once the server answers its discovery document again,
// or gives up after --wait.
func (j *job) waitForServer(ctx context.Context) error {
	deadline := time.Now().Add(j.cfg.wait)
	waiting := false
	for {
		_, err := j.client.Discover(ctx)
		switch {
		case err == nil:
			if waiting {
				j.say("the server is back")
			}
			return nil
		case ctx.Err() != nil:
			return ctx.Err()
		case !waiting:
			j.say("the server is not answering (%v); waiting up to %s for it to come back", err, j.cfg.wait)
			waiting = true
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the server did not come back within %s (--wait)", j.cfg.wait)
		}
		if err := sleep(ctx, j.pollEvery); err != nil {
			return err
		}
	}
}

// adopt records a turn as the job's newest, and the session it runs in.
func (j *job) adopt(id, session string) error {
	if j.st.current() != id {
		j.st.Turns = append(j.st.Turns, id)
	}
	if session != "" {
		j.st.Session = session
	}
	if err := j.st.save(); err != nil {
		return fmt.Errorf("saving the job to %s: %w", j.st.path, err)
	}
	return nil
}

// stopped says how the job was left when the following stopped early.
func (j *job) stopped(ctx context.Context, err error) int {
	if ctx.Err() != nil {
		cur := j.st.current()
		if cur == "" {
			j.say("stopped before the server named the first turn. Run again with no job to pick it up")
			return exitDetached
		}
		j.say("stopped following. The job is still running on the server, and costs while it runs.\n"+
			"  pick it up again:  survive-a-restart --state %s\n"+
			"  stop it:           uhpc cancel %s", j.st.path, cur)
		return exitDetached
	}
	j.say("%v", err)
	return exitEnded
}

// finish reports a completed job: its turns, all in one session, the files the
// session holds, and the tokens the turns used.
func (j *job) finish(ctx context.Context) int {
	j.st.Done = true
	if err := j.st.save(); err != nil {
		j.say("warning: could not mark the job done in %s: %v", j.st.path, err)
	}
	turns := len(j.st.Turns)
	j.say("the job is done: %s in session %s, %s", plural(turns, "turn"), j.st.Session, resumedTimes(j.st.Resumes))
	var u tally
	for i, id := range j.st.Turns {
		what := "completed"
		if i < turns-1 {
			what = "cut short by the server, then resumed"
		}
		fmt.Fprintf(j.note, "  %d  %s  %s\n", i+1, id, what)
		if resp, err := j.client.Get(ctx, id); err == nil {
			u.add(resp.Usage)
		}
	}
	if j.caps.FilesOutput && j.st.Session != "" {
		if files, err := j.client.SessionFiles(ctx, j.st.Session); err == nil && len(files) > 0 {
			names := make([]string, 0, len(files))
			for _, f := range files {
				names = append(names, printable(f.Filename))
			}
			j.say("the session's files: %s", strings.Join(names, ", "))
		}
	}
	j.say("%s", u.String(turns))
	return exitDone
}

// tally is the token usage of the turns that reported one.
type tally struct {
	turns, in, cacheRead, cacheWrite, out int
}

func (t *tally) add(u *uhp.Usage) {
	if u == nil {
		return
	}
	t.turns++
	t.in += u.InputTokens
	t.cacheRead += u.CacheReadTokens
	t.cacheWrite += u.CacheWriteTokens
	t.out += u.OutputTokens
}

func (t tally) String(turns int) string {
	if t.turns == 0 {
		return "tokens: no turn reported its usage"
	}
	s := fmt.Sprintf("tokens: %d in, %d read from the prompt cache, %d written to it, %d out",
		t.in, t.cacheRead, t.cacheWrite, t.out)
	if t.turns < turns {
		s += fmt.Sprintf(" (%d of %d turns reported their usage; a turn cut short often has none)", t.turns, turns)
	}
	return s
}

// interrupted reports whether a response is a turn the server cut short:
// failed, with error.detail.reason "interrupted" (Tasks §3.3).
func interrupted(resp *uhp.Response) bool {
	return resp.Status == uhp.StatusFailed && resp.Error != nil &&
		resp.Error.Detail["reason"] == uhp.ReasonInterrupted
}

// describeCut says what an interrupted response says the cut left behind.
func describeCut(resp *uhp.Response) string {
	var parts []string
	switch resp.Error.Detail["workspace"] {
	case uhp.WorkspaceKept:
		parts = append(parts, "its files are as it left them")
	case uhp.WorkspaceCheckpoint:
		parts = append(parts, "its files are as of its last saved step")
	case uhp.WorkspaceLost:
		parts = append(parts, "its files are gone, and it carries on from the conversation alone")
	}
	if repeat, ok := resp.Error.Detail["effects_may_repeat"].(bool); !ok || repeat {
		parts = append(parts, "the step it was on may run again")
	}
	if len(parts) == 0 {
		return "the server says nothing more about it"
	}
	return strings.Join(parts, "; ")
}

// why is what a response that ended some other way says about it.
func why(resp *uhp.Response) string {
	switch {
	case resp.Error != nil:
		return printable(resp.Error.Message)
	case resp.IncompleteDetails != nil:
		reason, _ := resp.IncompleteDetails["reason"].(string)
		return "incomplete_details.reason " + printable(reason)
	}
	return "no reason given"
}

// down reports whether an error means the server is not answering — a
// connection that failed, or a server error — rather than an answer about the
// request.
func down(err error) bool {
	var mismatch *uhp.VersionMismatchError
	if errors.As(err, &mismatch) {
		return false
	}
	e, ok := uhp.AsError(err)
	return !ok || e.Type == uhp.ErrorTypeServerError
}

func answerText(resp *uhp.Response) string {
	var b strings.Builder
	for _, item := range resp.Output {
		if item.Type != "message" {
			continue
		}
		for _, part := range item.Content {
			b.WriteString(part.Text)
		}
	}
	return b.String()
}

// print writes some of a turn's text, and remembers how much was written.
func (j *job) print(id, text string) {
	if text == "" {
		return
	}
	j.shown[id] += len(text)
	shown := printable(text)
	fmt.Fprint(j.out, shown)
	if shown != "" {
		j.atLineStart = strings.HasSuffix(shown, "\n")
	}
}

// line writes a whole line of output.
func (j *job) line(s string) {
	if !j.atLineStart {
		fmt.Fprintln(j.out)
	}
	if s != "" {
		fmt.Fprintln(j.out, s)
	}
	j.atLineStart = true
}

// say writes a note about the job, on a line of its own.
func (j *job) say(format string, args ...any) {
	if !j.atLineStart {
		fmt.Fprintln(j.out)
		j.atLineStart = true
	}
	fmt.Fprintf(j.note, "survive-a-restart: "+format+"\n", args...)
}

// printable drops what a terminal would act on rather than show — control
// characters other than newline and tab, and the bidirectional and invisible
// formatting characters that make text read differently from how it is stored.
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

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func resumedTimes(n int) string {
	switch n {
	case 0:
		return "never resumed"
	case 1:
		return "resumed once"
	}
	return fmt.Sprintf("resumed %d times", n)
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
