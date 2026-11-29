package main

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// countDashboard is a dashboard whose one number is the number of orders, so
// a test can see that the page was drawn from the data as it is now.
const countDashboard = `{"version": 1, "title": "Orders", "queries": {"n": "SELECT count(*) AS orders FROM orders"},
  "panels": [{"title": "Orders so far", "query": "n", "chart": "number"}]}`

// asked runs one ask against a fresh fake and returns the fake and the
// dashboard's session.
func asked(t *testing.T, db, dashboard string) (*fakeServer, string) {
	t.Helper()
	f := newFake(t, writes(dashboard))
	code, log := runCmd(t, f, "ask", "--db", db, "--harness", "claude-code", "--out", filepath.Join(t.TempDir(), "first.html"), "How many orders?")
	if code != exitDone {
		t.Fatalf("ask: exit %d:\n%s", code, log)
	}
	return f, f.only().id
}

func TestOpenRunsTheSQLAgainAndStartsNoTask(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	f, session := asked(t, db, countDashboard)
	before := orderCount(t, openTestDB(t, db))
	out := filepath.Join(t.TempDir(), "again.html")

	if code, log := runCmd(t, f, "open", "--db", db, "--out", out, session); code != exitDone {
		t.Fatalf("open: exit %d:\n%s", code, log)
	}
	if !strings.Contains(readFile(t, out), formatNumber(float64(before))) {
		t.Errorf("the page does not show %d orders", before)
	}

	addOrder(t, db)
	if code, log := runCmd(t, f, "open", "--db", db, "--out", out, session); code != exitDone {
		t.Fatalf("open: exit %d:\n%s", code, log)
	}
	if !strings.Contains(readFile(t, out), formatNumber(float64(before+1))) {
		t.Errorf("the reopened page does not show the new order: want %d", before+1)
	}
	if n := len(f.postsSoFar()); n != 1 {
		t.Errorf("%d POST /v1/responses in all, want only the ask's", n)
	}
}

func TestOpenSaysWhatIsWrong(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	f, session := asked(t, db, countDashboard)
	if code, log := runCmd(t, f, "open", "--db", db, "sess_nope"); code != exitSetup || !strings.Contains(log, "sess_nope: the server has no such session") {
		t.Errorf("an unknown session: exit %d:\n%s", code, log)
	}
	if code, log := runCmd(t, f, "open", "--db", db); code != exitSetup || !strings.Contains(log, "name the dashboard's session") {
		t.Errorf("no session: exit %d:\n%s", code, log)
	}

	// The same dashboard on a database without the orders table: the panel
	// fails, and the way to fix it is a follow-up, never a turn of open's own.
	other := sampleDB(t)
	dropOrders(t, other)
	out := filepath.Join(t.TempDir(), "d.html")
	code, log := runCmd(t, f, "open", "--db", other, "--out", out, session)
	if code != exitProblems || !strings.Contains(log, "no such table: orders") || !strings.Contains(log, "--session "+session) {
		t.Errorf("a panel that fails: exit %d:\n%s", code, log)
	}
	if !strings.Contains(readFile(t, out), "no such table: orders") {
		t.Error("the page does not say why the panel failed")
	}
}

// A file the agent deleted in a later turn is still listed by a server that
// remembers writing it, and its bytes are gone. That is no dashboard.
func TestADeletedDashboardIsNoDashboard(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	f, session := asked(t, db, countDashboard)
	f.mu.Lock()
	f.sessions[session].gone = map[string]bool{dashboardFile: true}
	f.mu.Unlock()
	code, said := runCmd(t, f, "open", "--db", db, session)
	if code != exitSetup || !strings.Contains(said, "no dashboard.json in this session") {
		t.Errorf("open: exit %d:\n%s", code, said)
	}
	s := &server{client: f.client(), db: openTestDB(t, db), caps: f.caps, log: log.New(io.Discard, "", 0), now: time.Now}
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/d/"+session, nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("serve: %d, want 404", rec.Code)
	}
}

func TestServeDrawsEachLoadFromTheData(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	f, session := asked(t, db, countDashboard)
	d := openTestDB(t, db)
	s := &server{client: f.client(), db: d, caps: f.caps, log: log.New(io.Discard, "", 0), now: time.Now}
	srv := httptest.NewServer(s.handler())
	defer srv.Close()

	get := func(path string) (int, http.Header, string) {
		t.Helper()
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header, string(body)
	}

	before := orderCount(t, d)
	status, h, body := get("/d/" + session)
	if status != http.StatusOK || !strings.Contains(body, formatNumber(float64(before))) {
		t.Fatalf("GET /d/%s: %d\n%s", session, status, body)
	}
	for name, want := range map[string]string{
		"Content-Security-Policy": "default-src 'none'",
		"X-Content-Type-Options":  "nosniff",
		"Cache-Control":           "no-store",
		"Content-Type":            "text/html; charset=utf-8",
	} {
		if !strings.Contains(h.Get(name), want) {
			t.Errorf("%s: %q, want %q", name, h.Get(name), want)
		}
	}

	addOrder(t, db)
	if _, _, body := get("/d/" + session); !strings.Contains(body, formatNumber(float64(before+1))) {
		t.Errorf("a reload does not show the new order: want %d", before+1)
	}

	status, _, body = get("/")
	if status != http.StatusOK || !strings.Contains(body, `href="/d/`+session+`"`) || !strings.Contains(body, "How many orders?") {
		t.Errorf("GET /: %d\n%s", status, body)
	}
	if status, _, _ := get("/d/sess_nope"); status != http.StatusNotFound {
		t.Errorf("an unknown session: %d", status)
	}
	if n := len(f.postsSoFar()); n != 1 {
		t.Errorf("%d POST /v1/responses in all, want only the ask's", n)
	}
}

func TestServeListsTheNewestFirst(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	f := newFake(t, writes(countDashboard))
	for _, q := range []string{"First question", "Second question", "Third question"} {
		if code, said := runCmd(t, f, "ask", "--db", db, "--harness", "claude-code", "--out", filepath.Join(t.TempDir(), "d.html"), q); code != exitDone {
			t.Fatalf("exit %d:\n%s", code, said)
		}
	}
	s := &server{client: f.client(), db: openTestDB(t, db), caps: f.caps, log: log.New(io.Discard, "", 0), now: time.Now}
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	body := rec.Body.String()
	third, second, first := strings.Index(body, "Third"), strings.Index(body, "Second"), strings.Index(body, "First")
	if third < 0 || !(third < second && second < first) {
		t.Errorf("the index is not newest first:\n%s", body)
	}
}

func TestServeListsOnlyItsOwnSessions(t *testing.T) {
	t.Parallel()
	db := sampleDB(t)
	f, session := asked(t, db, countDashboard)
	// A session on a harness ask-your-db did not make: another program's.
	f.mu.Lock()
	f.sessions["sess_other"] = &fakeSession{id: "sess_other", harness: "claude-code", title: "Someone else's chat", files: map[string]string{}}
	f.mu.Unlock()
	s := &server{client: f.client(), db: openTestDB(t, db), caps: f.caps, log: log.New(io.Discard, "", 0), now: time.Now}
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	body := rec.Body.String()
	if !strings.Contains(body, session) || strings.Contains(body, "sess_other") {
		t.Errorf("the index lists:\n%s", body)
	}
	rec = httptest.NewRecorder()
	s.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/d/sess_other", nil))
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "has no dashboard.json") {
		t.Errorf("another program's session: %d\n%s", rec.Code, rec.Body.String())
	}
}
