package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/aenawi/uhp-go/uhp"
)

// skillMD is the dashboard-json skill: the contract for dashboard.json, which
// the server writes into every session's working directory as a folder the
// agent can read (Harnesses §4.2).
//
//go:embed skill/SKILL.md
var skillMD string

const skillName = "dashboard-json"

// systemPrompt is the harness's standing instruction: who the agent is here,
// and the rules that hold for every task on the harness.
const systemPrompt = `You build dashboards for ask-your-db. Each task is about one SQLite database, and schema.md in your working directory describes it. You answer by writing dashboard.json in your working directory, in the format the dashboard-json skill describes: read the skill before you write the file.

You never see the database. Do not look for it, connect to it, or run SQL or any other program to try a query: ask-your-db runs every query itself, read-only, and sends you back any error. Use only the tables and columns in schema.md.

Write no file other than dashboard.json. When you are done, reply in one or two sentences saying what the dashboard shows.`

// What each kind of turn asks, as the turn's own instructions. The person's
// words go in the input, so that the session's title is their question.
const (
	instructNew    = `Write dashboard.json to answer the question in this message. schema.md describes the database.`
	instructChange = `Change dashboard.json as this message asks, and keep everything it does not mention. ` +
		`schema.md describes the database as it is now.`
	instructRepair = `ask-your-db ran dashboard.json and found the problems listed in this message. ` +
		`Fix each one in dashboard.json and change nothing else.`
)

// harnessPrefix starts the name of every harness this program makes.
const harnessPrefix = "ask-your-db "

// harnessSpec is the harness ask-your-db runs on, for one base.
func harnessSpec(base string) uhp.HarnessCreate {
	return uhp.HarnessCreate{
		Name:         harnessName(base),
		Base:         base,
		SystemPrompt: systemPrompt,
		Skills:       []uhp.Skill{{Name: skillName, Content: skillMD}},
	}
}

// harnessName names the harness after its base and a digest of what it is
// told, such as "ask-your-db claude-code 3f9a1c2e".
//
// The name is how a later run finds the harness again: there is no other
// way to tell a create that was retried from a second one, until a server
// honours an Idempotency-Key on harness creation (harness_idempotency). The
// digest is in the name so that changing the skill or the prompt makes a new
// harness instead of finding the old one, and a dashboard made before the
// change carries on with what it was made with.
func harnessName(base string) string {
	sum := sha256.Sum256([]byte(base + "\x00" + systemPrompt + "\x00" + skillMD))
	return harnessPrefix + base + " " + hex.EncodeToString(sum[:4])
}

// ensureHarness finds ask-your-db's harness for the base of the one the user
// picked, or makes it. It reports whether it made one.
//
// "--harness claude-code" picks the agent, the way it does in the other
// examples; ask-your-db then runs on a harness of its own on the same base,
// with its own prompt and skill. When two harnesses have the name, which a
// race between two first runs could cause, the older one wins, so that every
// later run agrees on it.
func ensureHarness(ctx context.Context, c *uhp.Client, caps uhp.Capabilities, pick string) (*uhp.Harness, bool, error) {
	picked, err := c.GetHarness(ctx, pick)
	if err != nil {
		if e, ok := uhp.AsError(err); ok && e.Code == uhp.CodeHarnessNotFound {
			return nil, false, fmt.Errorf("the server has no harness %q%s", pick, harnessList(ctx, c))
		}
		return nil, false, fmt.Errorf("reading harness %q: %w", pick, err)
	}
	if strings.HasPrefix(picked.Name, harnessPrefix) {
		return picked, false, nil // one of ours, picked by id
	}
	spec := harnessSpec(picked.Base)
	all, err := c.ListHarnesses(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("listing harnesses: %w", err)
	}
	var found []uhp.Harness
	for _, h := range all {
		if h.Name == spec.Name {
			found = append(found, h)
		}
	}
	if len(found) > 0 {
		oldest := slices.MinFunc(found, func(a, b uhp.Harness) int {
			if a.CreatedAt != b.CreatedAt {
				return int(a.CreatedAt - b.CreatedAt)
			}
			return strings.Compare(a.ID, b.ID)
		})
		return &oldest, false, nil
	}
	if !caps.HarnessManagement {
		return nil, false, fmt.Errorf("the server does not let clients create harnesses "+
			"(capabilities.harness_management is false), and ask-your-db needs one named %q, "+
			"with its own instructions and skill", spec.Name)
	}
	made, err := c.CreateHarness(ctx, spec)
	if err != nil {
		return nil, false, fmt.Errorf("creating harness %q: %w", spec.Name, err)
	}
	return made, true, nil
}

// inputMessage and inputPart are a task's input as items, for a message that
// carries a file. The protocol leaves input items untyped, and the uhp
// package with it, so these are this program's.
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

// asker runs the turns that write and repair a dashboard.
type asker struct {
	client    *uhp.Client
	db        *database
	log       io.Writer
	streaming bool

	model   string
	maxStep int           // -1: not sent
	timeout time.Duration // 0: not sent
	samples int
	repairs int

	// How hard to try. Tests shorten them.
	retries   int
	retryBase time.Duration
	pollEvery time.Duration

	turns                 int
	tokensIn, tokensOut   int
	cacheRead, cacheWrite int // tokens read from and written to a prompt cache, as the server reports them
	metered, unmetered    int
}

// errStopped is a task the user stopped with Ctrl-C.
var errStopped = errors.New("stopped")

// start asks a new question: the schema goes to the agent as a file, and the
// agent writes dashboard.json in a session of its own. It returns the session
// whenever the server named one, even when the run went wrong, so that a
// follow-up can carry on there.
func (a *asker) start(ctx context.Context, harnessID, question string) (string, *evaluation, error) {
	input, err := a.withSchema(ctx, question)
	if err != nil {
		return "", nil, err
	}
	resp, err := a.turn(ctx, "the question", "", uhp.CreateResponseRequest{
		Input:        input,
		Instructions: instructNew,
		Metadata:     map[string]any{"harness_id": harnessID},
	})
	session := ""
	if resp != nil {
		session = sessionOf(resp)
	}
	switch {
	case err != nil:
		return session, a.stoppedShort(ctx, session, resp, err), err
	case session == "":
		return "", nil, fmt.Errorf("the server did not say which session %s is in", resp.ID)
	}
	ev, err := a.settle(ctx, session, harnessID, resp)
	return session, ev, err
}

// change is a follow-up: a new turn on the dashboard's session, chained with
// previous_response_id to its last turn, so the agent edits the file it wrote
// rather than starting again. The schema is sent again, in case the database
// changed since.
func (a *asker) change(ctx context.Context, sess *uhp.Session, request string) (*evaluation, error) {
	session := sess.ID
	last, err := lastTurn(ctx, a.client, session)
	if err != nil {
		return nil, err
	}
	input, err := a.withSchema(ctx, request)
	if err != nil {
		return nil, err
	}
	resp, err := a.turn(ctx, "the change", session, uhp.CreateResponseRequest{
		Input:              input,
		Instructions:       instructChange,
		PreviousResponseID: &last,
		// The session's own harness: a server refuses a continuation on any
		// other (harness_mismatch).
		Metadata: map[string]any{"harness_id": sess.HarnessID},
	})
	if err != nil {
		return a.stoppedShort(ctx, session, resp, err), err
	}
	return a.settle(ctx, session, sess.HarnessID, resp)
}

// stoppedShort is what to draw after a turn that did not complete. One that
// ended at a budget, or failed, may have written dashboard.json first, so the
// file is read and drawn as it is, with no repair turn after it. One the user
// stopped is left alone.
func (a *asker) stoppedShort(ctx context.Context, session string, resp *uhp.Response, err error) *evaluation {
	if resp == nil || session == "" || errors.Is(err, errStopped) {
		return nil
	}
	ev, lerr := a.look(ctx, session)
	if lerr != nil {
		return nil
	}
	return ev
}

// withSchema uploads schema.md and returns an input that carries it beside
// the person's words.
func (a *asker) withSchema(ctx context.Context, text string) ([]inputMessage, error) {
	schema, err := a.db.schema(ctx, a.samples)
	if err != nil {
		return nil, err
	}
	f, err := a.client.Upload(ctx, "schema.md", strings.NewReader(schema))
	if err != nil {
		return nil, fmt.Errorf("uploading schema.md: %w", err)
	}
	rows := "no rows of data"
	if a.samples > 0 {
		rows = fmt.Sprintf("up to %s from each table", plural(a.samples, "row"))
	}
	a.logf("schema.md: %.1f KB, %s (%s)", float64(len(schema))/1024, rows, f.ID)
	return []inputMessage{{Role: "user", Content: []inputPart{
		{Type: "input_text", Text: text},
		{Type: "input_file", FileID: f.ID, Filename: "schema.md"},
	}}}, nil
}

// settle reads the dashboard the agent wrote and runs it. While it has
// problems and repair turns are left, the problems go back to the agent, on
// the same session, and it is read again.
//
// It returns the latest evaluation it has, even with problems left and even
// when the run then went wrong, so that what can be drawn is drawn.
func (a *asker) settle(ctx context.Context, session, harnessID string, last *uhp.Response) (*evaluation, error) {
	var ev *evaluation
	for round := 1; ; round++ {
		next, err := a.look(ctx, session)
		if err != nil {
			return ev, err
		}
		ev = next
		if len(ev.problems) == 0 || round > a.repairs {
			return ev, nil
		}
		resp, err := a.turn(ctx, fmt.Sprintf("repair %d of %d", round, a.repairs), session, uhp.CreateResponseRequest{
			Input: fmt.Sprintf("ask-your-db ran %s and found %s:\n\n%s",
				dashboardFile, plural(len(ev.problems), "problem"), problemReport(ev.problems)),
			Instructions:       instructRepair,
			PreviousResponseID: &last.ID,
			Metadata:           map[string]any{"harness_id": harnessID},
		})
		if err != nil {
			// A repair that stopped short may have fixed some of it first.
			if again := a.stoppedShort(ctx, session, resp, err); again != nil {
				ev = again
			}
			return ev, err
		}
		last = resp
	}
}

// look downloads the session's dashboard.json and runs it, and says what it
// found. A dashboard that is not there is a problem to send back, not an
// error.
//
// Ctrl-C interrupts the queries, which would then report themselves as
// problems; it is reported as the stop it is instead.
func (a *asker) look(ctx context.Context, session string) (*evaluation, error) {
	data, err := fetchDashboard(ctx, a.client, session)
	var ev *evaluation
	switch {
	case ctx.Err() != nil:
		return nil, errStopped
	case errors.Is(err, errNoDashboard):
		ev = &evaluation{problems: []problem{{dashboardFile,
			"it was not written: write it in your working directory, not in a folder inside it"}}}
	case err != nil:
		return nil, err
	default:
		ev = a.db.evaluate(ctx, data)
		if ctx.Err() != nil {
			return nil, errStopped
		}
	}
	if ev.dash != nil {
		a.logf("%s: %s, %s", dashboardFile, plural(len(ev.dash.Panels), "panel"), plural(len(ev.dash.Queries), "query"))
	}
	for _, p := range ev.problems {
		a.logf("problem: %s", p)
	}
	return ev, nil
}

// turn runs one task to its end, and returns it, with an error when it did
// not complete. It streams when the server can, to show the agent working and
// to learn the task's id while there is still time to cancel it. what names
// the turn in the log. session is the session the turn continues, for a
// change or a repair, and empty for a question.
//
// Ctrl-C cancels the task on the server, by its id once the stream has named
// it. Before that, or on a server that cannot stream, the only handle on it
// is its session, and a question has none yet.
func (a *asker) turn(ctx context.Context, what, session string, req uhp.CreateResponseRequest) (*uhp.Response, error) {
	req.Model = a.model
	if a.maxStep >= 0 {
		n := a.maxStep
		req.MaxStep = &n
	}
	if a.timeout > 0 {
		s := int(math.Ceil(a.timeout.Seconds())) // whole seconds, and never 0
		req.TimeoutSeconds = &s
	}
	a.logf("%s: the agent is working. Ctrl-C stops it.", what)
	started := time.Now()

	key := newKey()
	var resp *uhp.Response
	var named bool
	var err error
	for attempt := 0; ; attempt++ {
		if a.streaming {
			resp, named, err = a.follow(ctx, req, key)
		} else {
			resp, err = a.client.Create(ctx, req, key)
			named = resp != nil
		}
		if named {
			a.turns++ // a task ran, whether or not it got to the end
		}
		if err == nil || named || ctx.Err() != nil || !retryable(err) || attempt == a.retries {
			break
		}
		// The task may or may not have started. The same key makes that
		// safe: a server that has seen it hands back the same task.
		wait := a.retryBase << attempt
		a.logf("%s: %v; trying again in %s", what, err, wait)
		if sleep(ctx, wait) != nil {
			break
		}
	}
	if err != nil && (errors.Is(err, errStopped) || ctx.Err() != nil) {
		if !named {
			a.cancelUnnamed(session)
		}
		return resp, errStopped
	}
	if err != nil {
		return resp, fmt.Errorf("%s: %w", what, err)
	}
	a.count(resp)
	took := time.Since(started).Round(time.Second)
	if resp.Status != uhp.StatusCompleted {
		return resp, fmt.Errorf("%s ended %s after %s: %s", what, resp.Status, took, whyEnded(resp))
	}
	a.logf("%s: completed in %s (%s)", what, took, resp.ID)
	if text := answerText(resp); text != "" && !a.streaming {
		a.logf("the agent says: %s", text) // a stream showed it as it came
	}
	return resp, nil
}

// cancelUnnamed stops a task Ctrl-C caught before its id was known: whatever
// runs in its session, when it has one. A question's task has none yet, and
// may carry on.
func (a *asker) cancelUnnamed(session string) {
	if session == "" {
		a.logf("the task had not been named yet, so it could not be cancelled; it may still run on the server")
		return
	}
	ctx, done := context.WithTimeout(context.Background(), 30*time.Second)
	defer done()
	if err := a.client.CancelSession(ctx, session); err != nil {
		a.logf("could not cancel what runs in %s: %v", session, err)
		return
	}
	a.logf("cancelled what was running in %s", session)
}

// follow streams a task: its first event names it, its text is shown as the
// agent writes it, and its last event is the result. The bool reports
// whether the task was named, after which the request must not be sent again.
// When Ctrl-C stops a named task, the response its first event carried comes
// back with errStopped, for the session it names.
func (a *asker) follow(ctx context.Context, req uhp.CreateResponseRequest, key string) (*uhp.Response, bool, error) {
	st, err := a.client.Stream(ctx, req, key)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = st.Close() }()
	var first *uhp.Response
	midLine := false
	for {
		ev, err := st.Next()
		if err != nil {
			if midLine {
				fmt.Fprintln(a.log)
			}
			if ctx.Err() != nil {
				if first != nil {
					a.cancel(first.ID)
				}
				return first, first != nil, errStopped
			}
			if first == nil {
				if errors.Is(err, io.EOF) {
					err = errors.New("the stream ended before it named the task")
				}
				return nil, false, err
			}
			// The stream is a convenience over the stored response, so losing
			// it loses nothing: read the task back until it ends.
			a.logf("lost the stream (%v); reading %s back", err, first.ID)
			resp, err := a.wait(ctx, first.ID)
			if resp == nil {
				resp = first
			}
			return resp, true, err
		}
		if first == nil && ev.Response != nil && ev.Response.ID != "" {
			first = ev.Response
		}
		switch {
		case ev.Type == uhp.EventOutputTextDelta:
			text := printable(ev.Delta)
			fmt.Fprint(a.log, text)
			midLine = !strings.HasSuffix(text, "\n") && (midLine || text != "")
		case ev.Type == uhp.EventOutputItemAdded && ev.Item != nil && ev.Item.Type == "function_call":
			if midLine {
				fmt.Fprintln(a.log)
			}
			fmt.Fprintf(a.log, "  [%s]\n", printable(ev.Item.Name))
			midLine = false
		case ev.IsTerminal() && ev.Response != nil:
			if midLine {
				fmt.Fprintln(a.log)
			}
			return ev.Response, true, nil
		}
	}
}

// wait reads a task back until it has ended. Get is the record of a task, and
// reading it is safe on any server, where sending the POST again is not.
func (a *asker) wait(ctx context.Context, id string) (*uhp.Response, error) {
	failures := 0
	for {
		resp, err := a.client.Get(ctx, id)
		switch {
		case err == nil && resp.Status != uhp.StatusInProgress:
			return resp, nil
		case err == nil:
			failures = 0
		case ctx.Err() != nil:
			a.cancel(id)
			return nil, errStopped
		default:
			failures++
			if failures > a.retries {
				return nil, fmt.Errorf("cannot read %s back, and it may still be running: %w", id, err)
			}
		}
		if sleep(ctx, a.pollEvery) != nil {
			a.cancel(id)
			return nil, errStopped
		}
	}
}

// cancel stops a task on the server, which is where stopping it counts:
// closing the connection would leave the agent working.
func (a *asker) cancel(id string) {
	ctx, done := context.WithTimeout(context.Background(), 30*time.Second)
	defer done()
	if _, err := a.client.Cancel(ctx, id); err != nil {
		a.logf("could not cancel %s: %v", id, err)
		return
	}
	a.logf("cancelled %s", id)
}

func (a *asker) count(resp *uhp.Response) {
	if resp.Usage == nil {
		a.unmetered++ // a server that cannot count says null, not zero
		return
	}
	a.metered++
	a.tokensIn += resp.Usage.InputTokens
	a.tokensOut += resp.Usage.OutputTokens
	a.cacheRead += resp.Usage.CacheReadTokens
	a.cacheWrite += resp.Usage.CacheWriteTokens
}

// logf writes a line of progress. Lines carry text the agent wrote, such as a
// panel's title in a problem, so they go through printable like its answer.
func (a *asker) logf(format string, args ...any) {
	fmt.Fprintln(a.log, printable("ask-your-db: "+fmt.Sprintf(format, args...)))
}

// errNoDashboard is a session with no dashboard.json among its files.
var errNoDashboard = errors.New("no " + dashboardFile + " in this session")

// fetchDashboard downloads the session's dashboard.json: the session is the
// dashboard, so this is how one is opened. It sends two GETs and starts no
// task.
//
// Only a dashboard.json at the top of the working directory counts. The file
// list holds everything the agent wrote, and a copy in a folder is not the
// file the contract names.
func fetchDashboard(ctx context.Context, c *uhp.Client, session string) ([]byte, error) {
	files, err := c.SessionFiles(ctx, session)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(files, func(f uhp.File) bool { return f.Filename == dashboardFile })
	if i < 0 {
		return nil, errNoDashboard
	}
	f := files[i]
	if f.ContainerID == "" {
		return nil, fmt.Errorf("the server did not say which container holds %s", dashboardFile)
	}
	body, err := c.Download(ctx, f.ContainerID, f.ID)
	if e, ok := uhp.AsError(err); ok && e.Code == uhp.CodeFileNotFound {
		// Listed, but its bytes are gone: the agent deleted or moved it in a
		// later turn, and the server still remembers that it once wrote it.
		return nil, errNoDashboard
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = body.Close() }()
	return io.ReadAll(io.LimitReader(body, maxDashboardBytes+1))
}

// lastTurn is the response a follow-up continues: the session's latest turn,
// as the server records it.
func lastTurn(ctx context.Context, c *uhp.Client, session string) (string, error) {
	raw, err := c.SessionTurns(ctx, session)
	if err != nil {
		return "", fmt.Errorf("reading the turns of %s: %w", session, err)
	}
	for i := len(raw) - 1; i >= 0; i-- {
		var t uhp.TurnItem
		if err := json.Unmarshal(raw[i], &t); err != nil {
			continue
		}
		if t.ID != "" {
			return t.ID, nil
		}
	}
	return "", fmt.Errorf("session %s has no turn to continue from", session)
}

func sessionOf(resp *uhp.Response) string {
	s, _ := resp.Metadata["session_id"].(string)
	return s
}

// answerText is the text of the response's messages.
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
	return strings.Join(parts, " ")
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

// newKey is a fresh Idempotency-Key for one task. A retry of the same request
// reuses it, so the server can tell the retry from new work; the next task
// gets a new one.
func newKey() string {
	return "ask-your-db-" + rand.Text()
}

// printable drops what a terminal would act on rather than show: control
// characters, which the agent's text could use to move the cursor or change
// the window's title, and the marks that reorder text on screen.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case unicode.IsControl(r), r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069:
			return -1
		}
		return r
	}, s)
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func harnessList(ctx context.Context, c *uhp.Client) string {
	hs, err := c.ListHarnesses(ctx)
	if err != nil || len(hs) == 0 {
		return ""
	}
	var ids []string
	for _, h := range hs {
		if !strings.HasPrefix(h.Name, harnessPrefix) {
			ids = append(ids, h.ID)
		}
	}
	if len(ids) == 0 {
		return ""
	}
	return "; it has " + strings.Join(ids, ", ")
}
