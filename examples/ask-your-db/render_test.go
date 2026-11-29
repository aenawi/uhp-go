package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

func render(t *testing.T, ev *evaluation) string {
	t.Helper()
	var b strings.Builder
	if err := renderPage(&b, pageFor(ev, "shop.db", "sess_1", time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC))); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestThePageDrawsEveryKindOfPanel(t *testing.T) {
	t.Parallel()
	d := openTestDB(t, sampleDB(t))
	html := render(t, d.evaluate(context.Background(), []byte(readFile(t, "testdata/revenue.json"))))
	for _, want := range []string{
		`<section class="panel number w6">`, `<section class="panel bar w6">`, `<section class="panel line w6">`,
		`<section class="panel table w12">`, "<polyline", "<rect", `<td class="num">`, "$29,569.30",
		"this quarter", "<summary>SQL: by_region</summary>", "queried 28 Nov 2026 12:00:00 UTC",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("the page has no %q", want)
		}
	}
}

// Everything on the page that the agent or the data supplied is text, never
// markup: a title, a summary, a note, a column name, a value. The page also
// carries a policy that would refuse a script if one got through.
func TestThePageEscapesWhatTheAgentAndTheDataSupplied(t *testing.T) {
	t.Parallel()
	d := openTestDB(t, sampleDB(t))
	evil := `<script>alert(1)</script>`
	ev := d.evaluate(context.Background(), []byte(`{"version": 1,
	  "title": "<script>alert(1)</script>",
	  "summary": "</title><img src=x onerror=alert(1)>",
	  "queries": {
		"q": "SELECT '<script>alert(1)</script>' AS \"<b>label</b>\", 1 AS \"n\"\" onload=\"\"alert(1)\"",
		"t": "SELECT '<img src=x onerror=alert(1)>' AS v"},
	  "panels": [
		{"title": "\"><svg onload=alert(1)>", "query": "q", "chart": "bar", "x": "<b>label</b>", "y": ["n\" onload=\"alert(1)"],
		 "note": "<a href=javascript:alert(1)>x</a>", "prefix": "<i>"},
		{"title": "t", "query": "t", "chart": "table"},
		{"title": "n", "query": "t", "chart": "number"}]}`))
	if len(ev.problems) != 0 {
		t.Fatalf("problems: %v", ev.problems)
	}
	html := render(t, ev)
	for _, bad := range []string{"<script", "<img", "<svg onload", "<a href", "<b>", "<i>", `" onload="`} {
		if strings.Contains(html, bad) {
			t.Errorf("the page contains %q unescaped", bad)
		}
	}
	if !strings.Contains(html, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Errorf("the title %q is not on the page as text", evil)
	}
	if !strings.Contains(html, `content="default-src 'none'; style-src 'unsafe-inline'`) {
		t.Error("the page has no content security policy")
	}
}

func TestABrokenPanelSaysWhyWhereItWouldBe(t *testing.T) {
	t.Parallel()
	d := openTestDB(t, sampleDB(t))
	html := render(t, d.evaluate(context.Background(), []byte(`{"version": 1, "title": "T",
	  "queries": {"a": "SELECT 1 AS one", "b": "DELETE FROM orders"},
	  "panels": [{"title": "One", "query": "a", "chart": "number"}, {"title": "Gone", "query": "b", "chart": "number"}]}`)))
	first, second := strings.Index(html, ">One<"), strings.Index(html, ">Gone<")
	if first < 0 || second < first {
		t.Fatal("the panels are not in their order")
	}
	if !strings.Contains(html[second:], `<p class="error">query b: a query must be a SELECT`) {
		t.Error("the broken panel does not say why")
	}
	if !strings.Contains(html, "This dashboard has 1 problem.") {
		t.Error("the header does not count the problems")
	}
}

func TestAnUnreadableDashboardStillMakesAPage(t *testing.T) {
	t.Parallel()
	d := openTestDB(t, sampleDB(t))
	html := render(t, d.evaluate(context.Background(), []byte("not json")))
	if !strings.Contains(html, "This dashboard could not be read") || !strings.Contains(html, "dashboard.json: it is not valid") {
		t.Errorf("the page:\n%s", html)
	}
}

func TestAnEmptyResultIsNotAProblem(t *testing.T) {
	t.Parallel()
	d := openTestDB(t, sampleDB(t))
	ev := d.evaluate(context.Background(), []byte(`{"version": 1, "title": "T",
	  "queries": {"none": "SELECT region, count(*) AS n FROM customers WHERE region = 'Antarctica' GROUP BY region"},
	  "panels": [{"title": "Antarctica", "query": "none", "chart": "bar", "x": "region", "y": ["n"]}]}`))
	if len(ev.problems) != 0 {
		t.Fatalf("problems: %v", ev.problems)
	}
	if html := render(t, ev); !strings.Contains(html, "The query returned no rows.") {
		t.Error("the empty panel does not say so")
	}
}
