package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

const sampleQuestion = "How did revenue move by region this quarter?"

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// runCmd runs ask-your-db as main would, against the fake, and returns its
// exit status and what it wrote to stderr.
func runCmd(t *testing.T, f *fakeServer, args ...string) (int, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(args, f.env, &stdout, &stderr)
	return code, stderr.String()
}

// writes is an agent that writes the same dashboard.json on every turn.
func writes(dashboard string) func(fakeTurn) fakeReply {
	return func(fakeTurn) fakeReply {
		return fakeReply{write: map[string]string{dashboardFile: dashboard}, text: "Done."}
	}
}

func panels(html string) int { return strings.Count(html, `<section class="panel `) }

func TestAskDrawsTheSampleQuestion(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	f := newFake(t, writes(readFile(t, "testdata/revenue.json")))
	out := filepath.Join(t.TempDir(), "dashboard.html")

	code, log := runCmd(t, f, "ask", "--db", db, "--harness", "claude-code", "--out", out, sampleQuestion)
	if code != exitDone {
		t.Fatalf("exit %d:\n%s", code, log)
	}

	made := f.createdSoFar()
	if len(made) != 1 {
		t.Fatalf("%d harnesses created, want 1", len(made))
	}
	h := made[0]
	if !strings.HasPrefix(h.Name, "ask-your-db claude-code ") || h.Base != "claude-code" || h.SystemPrompt != systemPrompt {
		t.Errorf("the harness is %+v", h)
	}
	if len(h.Skills) != 1 || h.Skills[0].Name != skillName || !strings.Contains(h.Skills[0].Content, "# dashboard.json") {
		t.Errorf("the harness's skills are %+v", h.Skills)
	}

	posts := f.postsSoFar()
	if len(posts) != 1 {
		t.Fatalf("%d tasks, want 1", len(posts))
	}
	p := posts[0]
	if p.turn.input != sampleQuestion || p.req.Instructions != instructNew || p.turn.harness != "chrn_1" {
		t.Errorf("the turn was %+v", p.turn)
	}
	if !strings.HasPrefix(p.key, "ask-your-db-") {
		t.Errorf("Idempotency-Key %q", p.key)
	}
	schema := p.turn.attached["schema.md"]
	if !strings.Contains(schema, "CREATE TABLE orders") || strings.Contains(schema, db) {
		t.Errorf("schema.md was:\n%s", schema)
	}

	html := readFile(t, out)
	if n := panels(html); n < 3 {
		t.Errorf("%d panels drawn, want at least 3", n)
	}
	for _, want := range []string{"Revenue by region, this quarter", "<svg", "<table", "North America"} {
		if !strings.Contains(html, want) {
			t.Errorf("the page has no %q", want)
		}
	}
	if strings.Contains(html, "broken") || strings.Contains(log, "problem:") {
		t.Errorf("a panel failed:\n%s", log)
	}
	if info, err := os.Stat(out); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the page's mode is %v (%v), want 0600", info.Mode().Perm(), err)
	}
}

func TestAskFindsItsHarnessAgain(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	f := newFake(t, writes(readFile(t, "testdata/revenue.json")))
	out := filepath.Join(t.TempDir(), "d.html")
	for range 2 {
		if code, log := runCmd(t, f, "ask", "--db", db, "--harness", "claude-code", "--out", out, sampleQuestion); code != exitDone {
			t.Fatalf("exit %d:\n%s", code, log)
		}
	}
	if made := f.createdSoFar(); len(made) != 1 {
		t.Errorf("%d harnesses created over two runs, want 1", len(made))
	}
	posts := f.postsSoFar()
	if posts[0].turn.harness != posts[1].turn.harness {
		t.Errorf("the two runs used %s and %s", posts[0].turn.harness, posts[1].turn.harness)
	}
	// Each run is its own work, so each has its own key.
	if posts[0].key == posts[1].key {
		t.Error("two runs sent the same Idempotency-Key")
	}
}

func TestAskSendsProblemsBackOnTheSameSession(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	good := readFile(t, "testdata/revenue.json")
	broken := strings.Replace(good, "SUM(o.quantity * o.unit_price), 2) AS revenue\\nFROM orders o, q",
		"SUM(o.quantity * o.price), 2) AS revenue\\nFROM orders o, q", 1)
	if broken == good {
		t.Fatal("the test did not break the dashboard")
	}
	f := newFake(t, func(turn fakeTurn) fakeReply {
		if turn.number == 1 {
			return fakeReply{write: map[string]string{dashboardFile: broken}}
		}
		return fakeReply{write: map[string]string{dashboardFile: good}}
	})
	code, log := runCmd(t, f, "ask", "--db", db, "--harness", "claude-code", "--out", filepath.Join(t.TempDir(), "d.html"), sampleQuestion)
	if code != exitDone {
		t.Fatalf("exit %d:\n%s", code, log)
	}
	posts := f.postsSoFar()
	if len(posts) != 2 {
		t.Fatalf("%d tasks, want 2", len(posts))
	}
	repair := posts[1]
	first := f.only().turns[0]
	switch {
	case repair.turn.previous != first:
		t.Errorf("the repair continues %q, want %q", repair.turn.previous, first)
	case repair.turn.session != posts[0].turn.session:
		t.Errorf("the repair ran in %s, not %s", repair.turn.session, posts[0].turn.session)
	case repair.req.Instructions != instructRepair:
		t.Errorf("the repair's instructions are %q", repair.req.Instructions)
	case !strings.Contains(repair.turn.input, "query quarter_revenue: no such column: o.price"):
		t.Errorf("the repair says:\n%s", repair.turn.input)
	}
	if len(repair.turn.attached) != 0 {
		t.Error("the repair sent schema.md again")
	}
}

func TestAskGivesUpAfterTheRepairsItIsAllowed(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	bad := strings.Replace(readFile(t, "testdata/revenue.json"), `"x": "month"`, `"x": "mon"`, 1)
	f := newFake(t, writes(bad))
	out := filepath.Join(t.TempDir(), "d.html")
	code, log := runCmd(t, f, "ask", "--db", db, "--harness", "claude-code", "--out", out, sampleQuestion)
	if code != exitProblems {
		t.Fatalf("exit %d, want %d:\n%s", code, exitProblems, log)
	}
	if n := len(f.postsSoFar()); n != 3 {
		t.Errorf("%d tasks, want the first and two repairs", n)
	}
	html := readFile(t, out)
	if !strings.Contains(html, `x names column &#34;mon&#34;`) {
		t.Errorf("the page does not say why the line chart failed")
	}
	if n := panels(html); n != 5 {
		t.Errorf("%d panels on the page, want all 5, the failed one included", n)
	}
	if !strings.Contains(log, "4 of 5 panels drawn") {
		t.Errorf("the log says:\n%s", log)
	}
}

// What the agent wrote reaches the terminal only as text. SQLite's message
// for a token it cannot read quotes the token, so an escape sequence in a
// query would otherwise reach the terminal raw: ESC c resets it.
func TestTheLogCarriesNoControlCharacters(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	f := newFake(t, writes(`{"version": 1, "title": "T",
	  "queries": {"q": "SELECT 1 AS n FROM orders WHERE \u001bc\u0007"},
	  "panels": [{"title": "N", "query": "q", "chart": "number"}]}`))
	code, log := runCmd(t, f, "ask", "--db", db, "--harness", "claude-code", "--repairs", "0",
		"--out", filepath.Join(t.TempDir(), "d.html"), sampleQuestion)
	if code != exitProblems || !strings.Contains(log, "problem: query q: unrecognized token") {
		t.Fatalf("exit %d:\n%q", code, log)
	}
	if strings.ContainsAny(log, "\x1b\x07") {
		t.Errorf("the log holds control characters:\n%q", log)
	}
}

func TestAskRefusesAWriteStatement(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	dash := `{"version": 1, "title": "Tidy up", "queries": {
		"cleanup": "DELETE FROM orders WHERE status = 'cancelled'",
		"sneaky": "WITH old AS (SELECT id FROM orders) DELETE FROM orders WHERE id IN old",
		"orders": "SELECT count(*) AS orders FROM orders"},
	  "panels": [
		{"title": "Cleaned", "query": "cleanup", "chart": "number"},
		{"title": "Sneaky", "query": "sneaky", "chart": "number"},
		{"title": "Orders", "query": "orders", "chart": "number"}]}`
	f := newFake(t, writes(dash))
	out := filepath.Join(t.TempDir(), "d.html")
	code, log := runCmd(t, f, "ask", "--db", db, "--harness", "claude-code", "--repairs", "0", "--out", out, "Tidy up the orders")
	if code != exitProblems {
		t.Fatalf("exit %d, want %d:\n%s", code, exitProblems, log)
	}
	for _, want := range []string{
		"problem: query cleanup: a query must be a SELECT, optionally starting with WITH, and this one starts with DELETE",
		"problem: query sneaky: a WITH must lead to a SELECT, and this one leads to DELETE",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("the log does not say %q:\n%s", want, log)
		}
	}
	if !strings.Contains(readFile(t, out), "this one starts with DELETE") {
		t.Error("the page does not show the refusal")
	}
	d := openTestDB(t, db)
	if n := orderCount(t, d); n == 0 {
		t.Error("the orders are gone")
	}
	got, err := d.run(context.Background(), "SELECT count(*) FROM orders WHERE status = 'cancelled'")
	if err != nil || got.Rows[0][0].(int64) == 0 {
		t.Errorf("the cancelled orders were deleted (%v)", err)
	}
}

func TestAskChangesADashboardOnItsSession(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	first := readFile(t, "testdata/revenue.json")
	f := newFake(t, func(turn fakeTurn) fakeReply {
		if turn.number == 1 {
			return fakeReply{write: map[string]string{dashboardFile: first}}
		}
		var d map[string]any
		if err := json.Unmarshal([]byte(turn.files[dashboardFile]), &d); err != nil {
			t.Errorf("the follow-up found no dashboard to change: %v", err)
		}
		d["queries"].(map[string]any)["customers"] = "SELECT count(*) AS customers FROM customers"
		d["panels"] = append(d["panels"].([]any), map[string]any{"title": "Customers", "query": "customers", "chart": "number"})
		changed, _ := json.Marshal(d)
		return fakeReply{write: map[string]string{dashboardFile: string(changed)}}
	})
	out := filepath.Join(t.TempDir(), "d.html")
	if code, log := runCmd(t, f, "ask", "--db", db, "--harness", "claude-code", "--out", out, sampleQuestion); code != exitDone {
		t.Fatalf("exit %d:\n%s", code, log)
	}
	sess := f.only()
	code, log := runCmd(t, f, "ask", "--db", db, "--session", sess.id, "--out", out, "Add how many customers there are.")
	if code != exitDone {
		t.Fatalf("exit %d:\n%s", code, log)
	}
	posts := f.postsSoFar()
	if len(posts) != 2 {
		t.Fatalf("%d tasks, want 2", len(posts))
	}
	follow := posts[1]
	switch {
	case follow.turn.session != sess.id:
		t.Errorf("the follow-up ran in %s, not %s", follow.turn.session, sess.id)
	case follow.turn.previous != sess.turns[0]:
		t.Errorf("the follow-up continues %q, want %q", follow.turn.previous, sess.turns[0])
	case follow.turn.harness != sess.harness:
		t.Errorf("the follow-up ran on %s, not the session's %s", follow.turn.harness, sess.harness)
	case follow.req.Instructions != instructChange:
		t.Errorf("the follow-up's instructions are %q", follow.req.Instructions)
	case !strings.Contains(follow.turn.attached["schema.md"], "## customers"):
		t.Error("the follow-up did not send schema.md again")
	}
	if html := readFile(t, out); panels(html) != 6 || !strings.Contains(html, "Customers") {
		t.Errorf("the changed page has %d panels", panels(html))
	}
}

func TestAskAsksAgainWhenNoFileWasWritten(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	f := newFake(t, func(turn fakeTurn) fakeReply {
		if turn.number == 1 {
			return fakeReply{write: map[string]string{"out/" + dashboardFile: "{}"}, text: "I wrote it in out/."}
		}
		if !strings.Contains(turn.input, "it was not written") {
			t.Errorf("the repair says:\n%s", turn.input)
		}
		return fakeReply{write: map[string]string{dashboardFile: readFile(t, "testdata/revenue.json")}}
	})
	if code, log := runCmd(t, f, "ask", "--db", db, "--harness", "claude-code", "--out", filepath.Join(t.TempDir(), "d.html"), sampleQuestion); code != exitDone {
		t.Fatalf("exit %d:\n%s", code, log)
	}
}

func TestAskStopsWithAReasonWhenTheServerCannot(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	for _, tc := range []struct {
		name   string
		change func(*uhp.Capabilities)
		want   string
	}{
		{"no files out", func(c *uhp.Capabilities) { c.FilesOutput = false }, "files_output is false"},
		{"no files in", func(c *uhp.Capabilities) { c.FilesInput = false }, "files_input is false"},
		{"no sessions", func(c *uhp.Capabilities) { c.Sessions = false }, "sessions is false"},
		{"no harness management", func(c *uhp.Capabilities) { c.HarnessManagement = false }, "harness_management is false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t, writes("{}"))
			f.setCaps(tc.change)
			code, log := runCmd(t, f, "ask", "--db", db, "--harness", "claude-code", sampleQuestion)
			if code != exitSetup || !strings.Contains(log, tc.want) {
				t.Errorf("exit %d, want %d and %q:\n%s", code, exitSetup, tc.want, log)
			}
			if n := len(f.postsSoFar()); n != 0 {
				t.Errorf("%d tasks started", n)
			}
		})
	}
}

func TestAskRefusesBadInvocations(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	f := newFake(t, writes("{}"))
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"ask", "--db", db, sampleQuestion}, "--harness is required"},
		{[]string{"ask", "--db", db, "--harness", "claude-code"}, "ask what?"},
		{[]string{"ask", "--db", db, sampleQuestion, "--harness", "claude-code"}, "flags go before it"},
		{[]string{"ask", "--harness", "claude-code", sampleQuestion}, "--db is required"},
		{[]string{"ask", "--db", filepath.Join(t.TempDir(), "none.db"), "--harness", "claude-code", sampleQuestion}, "no database at"},
		{[]string{"ask", "--db", db, "--harness", "nobody", sampleQuestion}, `no harness "nobody"; it has claude-code`},
		{[]string{"ask", "--db", db, "--harness", "claude-code", "--samples", "500", sampleQuestion}, "--samples must be"},
		{[]string{"ask", "--db", db, "--session", "sess_nope", "Add a panel."}, "sess_nope: the server has no such session"},
		{[]string{"frobnicate"}, `no command "frobnicate"`},
	} {
		code, log := runCmd(t, f, tc.args...)
		if code != exitSetup || !strings.Contains(log, tc.want) {
			t.Errorf("%v: exit %d, want %d and %q:\n%s", tc.args, code, exitSetup, tc.want, log)
		}
	}
	if n := len(f.postsSoFar()); n != 0 {
		t.Errorf("%d tasks started", n)
	}
}

func TestAskSendsSamplesOnlyWhenAsked(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	f := newFake(t, writes(readFile(t, "testdata/revenue.json")))
	out := filepath.Join(t.TempDir(), "d.html")
	runCmd(t, f, "ask", "--db", db, "--harness", "claude-code", "--out", out, sampleQuestion)
	runCmd(t, f, "ask", "--db", db, "--harness", "claude-code", "--samples", "3", "--out", out, sampleQuestion)
	posts := f.postsSoFar()
	if without := posts[0].turn.attached["schema.md"]; strings.Contains(without, "@example.com") {
		t.Error("rows of data went to the agent without --samples")
	}
	if with := posts[1].turn.attached["schema.md"]; !strings.Contains(with, "@example.com") || !strings.Contains(with, "Its first 3 rows") {
		t.Errorf("--samples 3 sent:\n%s", with)
	}
}

// The protocol counts a turn's budget in whole seconds, and uhpd refuses 0.
func TestATimeoutIsRoundedUpToWholeSeconds(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	f := newFake(t, writes(readFile(t, "testdata/revenue.json")))
	if code, log := runCmd(t, f, "ask", "--db", db, "--harness", "claude-code", "--timeout", "500ms",
		"--out", filepath.Join(t.TempDir(), "d.html"), sampleQuestion); code != exitDone {
		t.Fatalf("exit %d:\n%s", code, log)
	}
	if p := f.postsSoFar(); p[0].req.TimeoutSeconds == nil || *p[0].req.TimeoutSeconds != 1 {
		t.Errorf("timeout_seconds = %v, want 1", p[0].req.TimeoutSeconds)
	}
}

func TestAskWorksWithoutStreaming(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	f := newFake(t, writes(readFile(t, "testdata/revenue.json")))
	f.setCaps(func(c *uhp.Capabilities) { c.Streaming = false })
	code, log := runCmd(t, f, "ask", "--db", db, "--harness", "claude-code", "--out", filepath.Join(t.TempDir(), "d.html"), sampleQuestion)
	if code != exitDone {
		t.Fatalf("exit %d:\n%s", code, log)
	}
	if p := f.postsSoFar(); len(p) != 1 || p[0].req.Stream {
		t.Errorf("the task was streamed, or not sent once: %+v", p)
	}
}

func TestATurnRetriesABusyServerWithTheSameKey(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	f := newFake(t, writes(readFile(t, "testdata/revenue.json")))
	f.mu.Lock()
	f.refuse = []fakeRefusal{{http.StatusServiceUnavailable, uhp.CodeHarnessUnavailable}}
	f.mu.Unlock()
	a := testAsker(t, f, db)
	if _, _, err := a.start(context.Background(), "claude-code", sampleQuestion); err != nil {
		t.Fatal(err)
	}
	posts := f.postsSoFar()
	if len(posts) != 2 || posts[0].key != posts[1].key {
		t.Fatalf("want two attempts under one key, got %+v", posts)
	}
}

// Ctrl-C is the context ending. The turn must be cancelled on the server,
// where cancelling it stops the agent: dropping the connection would not.
func TestStoppingATurnCancelsItOnTheServer(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	f := newFake(t, func(fakeTurn) fakeReply { return fakeReply{block: true} })
	a := testAsker(t, f, db)
	ctx, stop := context.WithCancel(context.Background())
	go func() {
		for len(f.postsSoFar()) == 0 {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)
		stop()
	}()
	session, _, err := a.start(ctx, "claude-code", sampleQuestion)
	if err != errStopped {
		t.Fatalf("start = %v, want errStopped", err)
	}
	if c := f.cancelsSoFar(); len(c) != 1 || c[0] != f.only().turns[0] {
		t.Errorf("cancelled %v", c)
	}
	if session != f.only().id {
		t.Errorf("start returned session %q, want %q to carry on from", session, f.only().id)
	}
}

// On a server that cannot stream, a task has no id until it ends. A change
// or a repair still has a handle on it: its session.
func TestStoppingAnUnnamedTurnCancelsItsSession(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	f := newFake(t, func(turn fakeTurn) fakeReply {
		if turn.number == 1 {
			return fakeReply{write: map[string]string{dashboardFile: readFile(t, "testdata/revenue.json")}}
		}
		return fakeReply{block: true}
	})
	a := testAsker(t, f, db)
	a.streaming = false
	session, _, err := a.start(context.Background(), "claude-code", sampleQuestion)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	go func() {
		for len(f.postsSoFar()) < 2 {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)
		stop()
	}()
	if _, err := a.change(ctx, &uhp.Session{ID: session, HarnessID: "claude-code"}, "Add a panel."); err != errStopped {
		t.Fatalf("change = %v, want errStopped", err)
	}
	if c := f.sessionCancelsSoFar(); len(c) != 1 || c[0] != session {
		t.Errorf("sessions cancelled: %v, want %s", c, session)
	}
}

// A question has no session until the server names it, so a question
// stopped before that is said to be still running, not claimed stopped.
func TestStoppingAnUnnamedQuestionSaysItMayRunOn(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	f := newFake(t, func(fakeTurn) fakeReply { return fakeReply{block: true} })
	a := testAsker(t, f, db)
	a.streaming = false
	var log bytes.Buffer
	a.log = &log
	ctx, stop := context.WithCancel(context.Background())
	go func() {
		for len(f.postsSoFar()) == 0 {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)
		stop()
	}()
	if _, _, err := a.start(ctx, "claude-code", sampleQuestion); err != errStopped {
		t.Fatalf("start = %v, want errStopped", err)
	}
	if !strings.Contains(log.String(), "it may still run on the server") {
		t.Errorf("the log says:\n%s", log.String())
	}
	if c := f.sessionCancelsSoFar(); len(c) != 0 {
		t.Errorf("cancelled sessions %v with no session to cancel", c)
	}
}

// A turn that stops at a budget may have written the file first. It is drawn
// as it is, with no repair turn, and the session is there to carry on from.
func TestATurnThatStopsShortIsStillDrawn(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	f := newFake(t, func(fakeTurn) fakeReply {
		return fakeReply{write: map[string]string{dashboardFile: readFile(t, "testdata/revenue.json")},
			status: uhp.StatusIncomplete}
	})
	out := filepath.Join(t.TempDir(), "d.html")
	code, log := runCmd(t, f, "ask", "--db", db, "--harness", "claude-code", "--out", out, sampleQuestion)
	if code != exitProblems {
		t.Fatalf("exit %d, want %d:\n%s", code, exitProblems, log)
	}
	if n := len(f.postsSoFar()); n != 1 {
		t.Errorf("%d tasks, want 1: a turn that stopped short gets no repair", n)
	}
	if !strings.Contains(log, "the question ended incomplete") || !strings.Contains(log, "--session "+f.only().id) {
		t.Errorf("the log says:\n%s", log)
	}
	if n := panels(readFile(t, out)); n != 5 {
		t.Errorf("%d panels drawn, want the 5 the agent wrote", n)
	}
}

func TestARefusedFirstTaskStartsNothing(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	f := newFake(t, writes("{}"))
	f.mu.Lock()
	f.refuse = []fakeRefusal{{http.StatusBadRequest, uhp.CodeModelUnavailable}}
	f.mu.Unlock()
	code, log := runCmd(t, f, "ask", "--db", db, "--harness", "claude-code", "--model", "nope", sampleQuestion)
	if code != exitSetup || !strings.Contains(log, "model_unavailable") {
		t.Errorf("exit %d, want %d:\n%s", code, exitSetup, log)
	}
}

func testAsker(t *testing.T, f *fakeServer, dbPath string) *asker {
	t.Helper()
	var log bytes.Buffer
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("log:\n%s", log.String())
		}
	})
	return &asker{
		client: f.client(), db: openTestDB(t, dbPath), log: &log, streaming: true,
		maxStep: -1, repairs: 2, retries: 3, retryBase: time.Millisecond, pollEvery: time.Millisecond,
	}
}
