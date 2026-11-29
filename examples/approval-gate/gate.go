package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/aenawi/uhp-go/uhp"
)

// errStopped is a task, or a wait for an answer, that Ctrl-C stopped.
var errStopped = errors.New("stopped by Ctrl-C")

// gate runs one task to its end, putting each question it ends on to the
// person and sending the answer back as the next turn.
type gate struct {
	client *uhp.Client
	cfg    config
	caps   uhp.Capabilities

	// lines is what the person types, a line at a time; closed when stdin
	// ends. Read by a goroutine of its own, so Ctrl-C can stop a wait for an
	// answer that is blocked reading.
	lines <-chan string
	// terminal is stdin being one, which is when a secret is read with echo
	// off.
	terminal bool
	out      io.Writer // the agent's words and the questions
	note     io.Writer // what this program says about the run
	audit    *audit

	runID string
	turns int // tasks started, which numbers their idempotency keys
	asked int // questions answered

	// What the run's tasks cost, as the server counted.
	tokensIn, tokensOut, cacheRead, cacheWrite, metered, unmetered int

	pollEvery time.Duration
	stopWait  time.Duration
}

func newGate(client *uhp.Client, cfg config, caps uhp.Capabilities, stdin io.Reader, out, note io.Writer, a *audit) *gate {
	return &gate{
		client: client, cfg: cfg, caps: caps,
		lines: readLines(stdin), terminal: isTerminal(stdin),
		out: out, note: note, audit: a,
		runID:     newRunID(),
		pollEvery: time.Second,
		stopWait:  30 * time.Second,
	}
}

func newRunID() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// readLines feeds stdin's lines to a channel, closing it when stdin ends.
func readLines(r io.Reader) <-chan string {
	ch := make(chan string)
	go func() {
		defer close(ch)
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 4096), 1<<20)
		for sc.Scan() {
			ch <- sc.Text()
		}
	}()
	return ch
}

func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// run is the whole program once the server has been read: the first task, or
// the response --continue names, and then each question until the task ends.
func (g *gate) run(ctx context.Context) int {
	var resp *uhp.Response
	if g.cfg.resume != "" {
		r, err := g.client.Get(ctx, g.cfg.resume)
		if err != nil {
			fmt.Fprintf(g.note, "approval-gate: reading %s: %v\n", g.cfg.resume, err)
			return exitSetup
		}
		if questionOf(r) == nil {
			fmt.Fprintf(g.note, "approval-gate: %s is %s and is not waiting on a question; there is nothing to answer\n",
				r.ID, describe(r))
			return exitEnded
		}
		fmt.Fprint(g.out, printable(answerText(r))+"\n")
		resp = r
	} else {
		req, err := g.firstRequest(ctx)
		if err != nil {
			fmt.Fprintf(g.note, "approval-gate: %v\n", err)
			return exitSetup
		}
		fmt.Fprintf(g.note, "approval-gate: starting the task on %s\n", g.cfg.harness)
		resp, err = g.turn(ctx, req, "")
		if err != nil {
			return g.after(resp, err, true)
		}
	}
	return g.follow(ctx, resp)
}

// after reports a turn that did not come back cleanly. A question it ended on
// still stands however the program stopped — Ctrl-C as the turn ended, say —
// so it is offered for later. A first turn the server never named started
// nothing this program knows of.
func (g *gate) after(resp *uhp.Response, err error, first bool) int {
	if questionOf(resp) != nil {
		g.waiting(resp)
		return exitWaiting
	}
	if first && resp == nil && !errors.Is(err, errStopped) {
		fmt.Fprintf(g.note, "approval-gate: the task did not start: %v\n", err)
		return exitSetup
	}
	return g.ended(resp, err)
}

// firstRequest is the task as the agent is given it: the work, the files to do
// it on, and the policy of what to ask about as its own instructions.
func (g *gate) firstRequest(ctx context.Context) (uhp.CreateResponseRequest, error) {
	req := uhp.CreateResponseRequest{
		Input:        g.cfg.task,
		Instructions: g.cfg.policy,
		Metadata:     map[string]any{"harness_id": g.cfg.harness},
		Model:        g.cfg.model,
	}
	if len(g.cfg.files) == 0 {
		return req, nil
	}
	parts := []inputPart{{Type: "input_text", Text: g.cfg.task}}
	for _, path := range g.cfg.files {
		f, err := os.Open(path) // #nosec G304 G703 -- --file, which the user named to hand the agent.
		if err != nil {
			return req, err
		}
		up, err := g.client.Upload(ctx, base(path), f)
		_ = f.Close()
		if err != nil {
			return req, fmt.Errorf("uploading %s: %w", path, err)
		}
		parts = append(parts, inputPart{Type: "input_file", FileID: up.ID, Filename: base(path)})
	}
	req.Input = []any{map[string]any{"role": "user", "content": parts}}
	return req, nil
}

// inputPart is one content part of a message item.
type inputPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	FileID   string `json:"file_id,omitempty"`
	Filename string `json:"filename,omitempty"`
}

// follow carries the task on from resp until it ends: each question it ends on
// is put to the person and answered with the next turn.
func (g *gate) follow(ctx context.Context, resp *uhp.Response) int {
	for {
		q := questionOf(resp)
		if q == nil {
			return g.ended(resp, nil)
		}
		next, err := g.answer(ctx, resp, q)
		if errors.Is(err, errWaiting) {
			g.waiting(resp)
			return exitWaiting
		}
		if err != nil {
			return g.after(next, err, false)
		}
		resp = next
	}
}

// errWaiting is a question the person did not answer: stdin ended, or Ctrl-C
// came while the program was waiting. The question still stands.
var errWaiting = errors.New("the question is still waiting for an answer")

// answer puts one question to the person and sends the answer as the next
// turn, returning the turn's response once it ends.
//
// A refusal that leaves the question standing (422: the answer does not fit)
// puts it to the person again. One that ends it is reported: 409, it no longer
// stands, and 410, it expired, after which the agent is asked to ask again.
func (g *gate) answer(ctx context.Context, resp *uhp.Response, q *uhp.OutputItem) (*uhp.Response, error) {
	for {
		ans, err := g.ask(ctx, q, answerText(resp))
		if err != nil {
			return nil, err
		}
		req := uhp.CreateResponseRequest{
			PreviousResponseID: &resp.ID,
			Input: []any{uhp.InputResponse{
				Type: "input_response", InputRequestID: q.ID, Answer: ans,
			}},
			Metadata: g.metadataFor(resp),
			Model:    g.cfg.model,
		}
		next, err := g.turn(ctx, req, sessionOf(resp))
		if next != nil {
			// The server took the answer: the turn it started is the record.
			g.asked++
			g.audit.record(resp, q, ans)
		}
		e, isUHP := uhp.AsError(err)
		switch {
		case err == nil, next != nil:
			return next, err
		case isUHP && e.Code == uhp.CodeInputResponseInvalid:
			fmt.Fprintf(g.out, "The server did not take that answer: %s\n", printable(e.Message))
		case isUHP && e.Code == uhp.CodeInputRequestExpired:
			fmt.Fprintln(g.out, "That question expired before your answer reached it. Asking the agent to ask again.")
			return g.turn(ctx, uhp.CreateResponseRequest{
				PreviousResponseID: &resp.ID,
				Input:              "My answer came after your question expired. If you still need it, ask me again.",
				Metadata:           g.metadataFor(resp),
				Model:              g.cfg.model,
			}, sessionOf(resp))
		case isUHP && e.Code == uhp.CodeInputNotPending:
			why := "it was answered, passed over by a later turn, or let expire"
			if state, _ := e.Detail["state"].(string); state != "" {
				why = "the server says it was " + printable(state)
			}
			return nil, fmt.Errorf("that question no longer stands: %s", why)
		default:
			return nil, err
		}
	}
}

// metadataFor names the harness a continuation runs on: the one the response
// says ran it, which is the session's, or --harness when it does not say.
func (g *gate) metadataFor(resp *uhp.Response) map[string]any {
	if h, _ := resp.Metadata["harness_id"].(string); h != "" {
		return map[string]any{"harness_id": h}
	}
	if g.cfg.harness != "" {
		return map[string]any{"harness_id": g.cfg.harness}
	}
	return nil
}

// turn starts one task and follows it to its end. The agent's words are shown
// as they come when the server streams, and the response is read back if the
// stream breaks once the task is named.
//
// An error means the task could not be started, could not be followed to its
// end, or was stopped by Ctrl-C; a task that was started comes back beside the
// error whenever its last state is known.
//
// `session` is the session the turn continues, or "" for the first: Ctrl-C
// before the server names the task can then still stop it, by its session.
func (g *gate) turn(ctx context.Context, req uhp.CreateResponseRequest, session string) (*uhp.Response, error) {
	g.turns++
	key := fmt.Sprintf("approval-gate/%s/%d", g.runID, g.turns)
	var resp *uhp.Response
	var err error
	for attempt := 1; ; attempt++ {
		if g.caps.Streaming {
			resp, err = g.stream(ctx, req, key)
		} else {
			resp, err = g.client.Create(ctx, req, key)
			if err == nil {
				fmt.Fprint(g.out, printable(answerText(resp)))
			}
		}
		// Sent again only when the connection broke before the task was
		// named, and under the same key, which a server answers with the task
		// it already started if the first one got through. A refusal is the
		// server's answer, and sending it again would get the same one.
		if err == nil || resp != nil || ctx.Err() != nil || attempt == sendAttempts || answered(err) {
			break
		}
		fmt.Fprintf(g.note, "approval-gate: %v; sending the turn again\n", err)
		if sleep(ctx, time.Duration(attempt)*g.pollEvery) != nil {
			break
		}
	}
	if err != nil && ctx.Err() != nil {
		switch {
		case resp != nil && resp.Status == uhp.StatusInProgress:
			resp = g.stop(resp.ID)
		case resp == nil:
			g.stopUnnamed(session)
		}
		return resp, errStopped
	}
	if resp != nil && resp.Status != uhp.StatusInProgress {
		g.count(resp)
	}
	return resp, err
}

// sendAttempts is how many times a turn is sent when the connection breaks
// before the task is named.
const sendAttempts = 3

// answered reports whether an error is the server's own answer, as opposed to
// a connection that broke before one came.
func answered(err error) bool {
	var mismatch *uhp.VersionMismatchError
	if errors.As(err, &mismatch) {
		return true
	}
	_, ok := uhp.AsError(err)
	return ok
}

// stream follows a streamed task. The first event names it, so from then on it
// can be read back or stopped whatever happens to the connection.
func (g *gate) stream(ctx context.Context, req uhp.CreateResponseRequest, key string) (*uhp.Response, error) {
	st, err := g.client.Stream(ctx, req, key)
	if err != nil {
		return nil, err
	}
	defer func() { _ = st.Close() }()
	var named *uhp.Response
	atLineStart := true
	for {
		ev, err := st.Next()
		if err != nil {
			if named == nil {
				return nil, err
			}
			if ctx.Err() != nil {
				return named, err
			}
			fmt.Fprintf(g.note, "\napproval-gate: lost the stream of %s (%v); reading it back\n", named.ID, err)
			resp, werr := g.wait(ctx, named.ID)
			if resp != nil && resp.Status != uhp.StatusInProgress {
				fmt.Fprint(g.out, printable(answerText(resp)))
			}
			return resp, werr
		}
		if named == nil && ev.Response != nil && ev.Response.ID != "" {
			named = ev.Response
		}
		switch ev.Type {
		case uhp.EventOutputTextDelta:
			text := printable(ev.Delta)
			fmt.Fprint(g.out, text)
			if text != "" {
				atLineStart = strings.HasSuffix(text, "\n")
			}
		case uhp.EventOutputItemDone:
			if ev.Item != nil && ev.Item.Type == "function_call" && !isAskCall(ev.Item.Name) {
				if !atLineStart {
					fmt.Fprintln(g.out)
				}
				fmt.Fprintf(g.out, "  [%s]\n", printable(ev.Item.Name))
				atLineStart = true
			}
		}
		if ev.IsTerminal() && ev.Response != nil {
			if !atLineStart {
				fmt.Fprintln(g.out)
			}
			return ev.Response, nil
		}
	}
}

// isAskCall is the agent's call to the question tool, which the question
// itself shows better than its name would. A runtime may prefix the tool's
// name with its server's, as Claude Code does.
func isAskCall(name string) bool { return name == "ask_user" || strings.HasSuffix(name, "__ask_user") }

// wait reads a task back until it has ended. Reading is safe on any server,
// where sending the turn again is not. A task that cannot be read back is
// cancelled before wait gives up on it: nobody would be following it, and it
// would run on, and bill, unseen.
func (g *gate) wait(ctx context.Context, id string) (*uhp.Response, error) {
	failures := 0
	for {
		resp, err := g.client.Get(ctx, id)
		switch {
		case err == nil && resp.Status != uhp.StatusInProgress:
			return resp, nil
		case err == nil:
			failures = 0
		default:
			if e, ok := uhp.AsError(err); ok && e.Code == uhp.CodeResponseNotFound {
				return nil, err
			}
			if failures++; failures >= readAttempts {
				g.stop(id)
				return nil, fmt.Errorf("cannot read %s back (%w), so it was cancelled", id, err)
			}
		}
		if sleep(ctx, g.pollEvery) != nil {
			return g.stop(id), errStopped
		}
	}
}

// readAttempts is how many reads of a task in a row may fail before it is given
// up on.
const readAttempts = 10

// stopUnnamed stops a turn Ctrl-C caught before the server named its task: by
// the session it continues, which is this run's to stop. A first turn has no
// session yet, so it cannot be found from here, and the person is told so.
func (g *gate) stopUnnamed(session string) {
	if session == "" {
		fmt.Fprintln(g.note, "approval-gate: Ctrl-C came before the server named the task, so it could "+
			"not be stopped from here; if it started, `uhpc sessions` lists it")
		return
	}
	if !g.caps.Cancellation {
		fmt.Fprintf(g.note, "approval-gate: the server cannot cancel tasks, so what runs in %s runs on\n", session)
		return
	}
	ctx, done := context.WithTimeout(context.Background(), g.stopWait)
	defer done()
	if err := g.client.CancelSession(ctx, session); err != nil {
		fmt.Fprintf(g.note, "approval-gate: could not cancel what runs in %s: %v\n", session, err)
		return
	}
	fmt.Fprintf(g.note, "approval-gate: cancelled what was starting in %s\n", session)
}

func sessionOf(resp *uhp.Response) string {
	s, _ := resp.Metadata["session_id"].(string)
	return s
}

// stop cancels a task on the server and waits a while for it to end. Closing
// the connection alone would leave the agent working, and billing.
func (g *gate) stop(id string) *uhp.Response {
	if !g.caps.Cancellation {
		fmt.Fprintf(g.note, "approval-gate: the server cannot cancel tasks, so %s runs on\n", id)
		return nil
	}
	ctx, done := context.WithTimeout(context.Background(), g.stopWait)
	defer done()
	if _, err := g.client.Cancel(ctx, id); err != nil {
		fmt.Fprintf(g.note, "approval-gate: could not cancel %s: %v\n", id, err)
		return nil
	}
	for {
		resp, err := g.client.Get(ctx, id)
		if err == nil && resp.Status != uhp.StatusInProgress {
			return resp
		}
		if sleep(ctx, g.pollEvery) != nil {
			return nil
		}
	}
}

func (g *gate) count(resp *uhp.Response) {
	u := resp.Usage
	if u == nil {
		g.unmetered++
		return
	}
	g.metered++
	g.tokensIn += u.InputTokens
	g.tokensOut += u.OutputTokens
	g.cacheRead += u.CacheReadTokens
	g.cacheWrite += u.CacheWriteTokens
}

// ended reports how the run ended and returns its exit status.
func (g *gate) ended(resp *uhp.Response, err error) int {
	status := exitEnded
	switch {
	case errors.Is(err, errStopped):
		fmt.Fprintln(g.note, "\napproval-gate: stopped by Ctrl-C")
	case err != nil:
		fmt.Fprintf(g.note, "approval-gate: %v\n", err)
	case resp.Status == uhp.StatusCompleted:
		status = exitDone
		fmt.Fprintf(g.note, "approval-gate: done — %s answered, %s run\n", plural(g.asked, "question"), plural(g.turns, "task"))
	default:
		fmt.Fprintf(g.note, "approval-gate: the task ended %s\n", describe(resp))
	}
	if line := tokenLine(g.tokensIn, g.tokensOut, g.cacheRead, g.cacheWrite, g.metered, g.unmetered); line != "" {
		fmt.Fprintln(g.note, "approval-gate: "+line)
	}
	return status
}

// waiting says how to answer the question later. It stands on the server until
// it is answered or passed over, and nothing runs in the meantime.
func (g *gate) waiting(resp *uhp.Response) {
	cmd := "approval-gate --continue " + resp.ID
	fmt.Fprintf(g.note, "\napproval-gate: the question is still waiting, and nothing runs until it is "+
		"answered. Answer it later with:\n  %s\n", cmd)
	if line := tokenLine(g.tokensIn, g.tokensOut, g.cacheRead, g.cacheWrite, g.metered, g.unmetered); line != "" {
		fmt.Fprintln(g.note, "approval-gate: "+line)
	}
}

// questionOf is the question a response ended on — its last input_request item
// — or nil when it ended on none.
func questionOf(resp *uhp.Response) *uhp.OutputItem {
	if resp == nil || resp.Status != uhp.StatusIncomplete || reasonOf(resp) != uhp.ReasonInputRequired {
		return nil
	}
	for i := len(resp.Output) - 1; i >= 0; i-- {
		if resp.Output[i].Type == "input_request" {
			return &resp.Output[i]
		}
	}
	return nil
}

func reasonOf(resp *uhp.Response) string {
	reason, _ := resp.IncompleteDetails["reason"].(string)
	return reason
}

// describe is how a task ended, for a person.
func describe(resp *uhp.Response) string {
	switch resp.Status {
	case uhp.StatusIncomplete:
		if r := reasonOf(resp); r != "" {
			return "incomplete (" + printable(r) + ")"
		}
	case uhp.StatusFailed:
		if resp.Error != nil {
			return "failed: " + printable(resp.Error.Message)
		}
	}
	return string(resp.Status)
}

// answerText is the text of a response's messages.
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

// printable drops what a terminal would act on rather than show — control
// characters other than newline and tab, and the bidirectional and invisible
// formatting characters that make text read differently from how it is
// stored. The agent's words and its questions are the model's, and they go
// straight to a person's terminal.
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
