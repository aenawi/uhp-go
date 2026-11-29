package main

import (
	"context"
	"strings"
	"testing"
)

func TestParseDashboardIsStrict(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, json, want string }{
		{"not json", "panels: []", "not valid"},
		{"an unknown field", `{"version": 1, "title": "t", "charts": []}`, `unknown field "charts"`},
		{"an unknown panel field", `{"version": 1, "title": "t", "panels": [{"xaxis": "a"}]}`, `unknown field "xaxis"`},
		{"two objects", `{"version": 1} {"version": 1}`, "more after the closing }"},
		{"too big", `{"title": "` + strings.Repeat("a", maxDashboardBytes) + `"}`, "larger than"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseDashboard([]byte(tc.json))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("parseDashboard = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestEvaluateTheSampleDashboard(t *testing.T) {
	t.Parallel()
	d := openTestDB(t, sampleDB(t))
	ev := d.evaluate(context.Background(), []byte(readFile(t, "testdata/revenue.json")))
	if len(ev.problems) != 0 {
		t.Fatalf("problems: %v", ev.problems)
	}
	if len(ev.panels) != 5 {
		t.Fatalf("%d panels, want 5", len(ev.panels))
	}
	for _, p := range ev.panels {
		if p.table == nil || len(p.table.Rows) == 0 {
			t.Errorf("panel %q has no rows", p.Title)
		}
	}
	if regions := ev.panels[2].table.Rows; len(regions) != 5 {
		t.Errorf("revenue by region has %d rows, want the 5 regions", len(regions))
	}
}

// One pass says everything that is wrong, so that one repair turn can fix
// all of it, and says where each thing is.
func TestEvaluateSaysEverythingAtOnce(t *testing.T) {
	t.Parallel()
	d := openTestDB(t, sampleDB(t))
	ev := d.evaluate(context.Background(), []byte(`{"version": 2, "title": "",
	  "queries": {
		"Bad Name": "SELECT 1 AS n",
		"regions": "SELECT region, count(*) AS customers FROM customers GROUP BY region",
		"typo": "SELECT regoin FROM customers",
		"names": "SELECT name AS customers FROM customers LIMIT 3"},
	  "panels": [
		{"title": "A pie", "query": "regions", "chart": "pie"},
		{"title": "Lost", "query": "nowhere", "chart": "number"},
		{"title": "Wrong column", "query": "regions", "chart": "bar", "x": "region", "y": ["count"]},
		{"title": "Typo", "query": "typo", "chart": "table"},
		{"title": "Typo again", "query": "typo", "chart": "number"},
		{"title": "Text as a number", "query": "names", "chart": "line", "x": "customers", "y": ["customers"]},
		{"title": "Fine", "query": "regions", "chart": "bar", "x": "REGION", "y": ["Customers"]}]}`))

	want := []string{
		"dashboard.json: version must be 1, and it is 2",
		"dashboard.json: title is missing",
		`query "Bad Name": a query's name is lower-case letters`,
		`panel 1 ("A pie"): chart "pie" is not one of number, bar, line and table`,
		`panel 2 ("Lost"): query names "nowhere", and queries has no such entry`,
		`panel 3 ("Wrong column"): y names column "count", and query regions returns "region", "customers"`,
		"query typo: no such column: regoin",
		`panel 6 ("Text as a number"): y column "customers" must hold numbers, and row 1 holds text`,
	}
	got := make([]string, len(ev.problems))
	for i, p := range ev.problems {
		got[i] = p.String()
	}
	all := strings.Join(got, "\n")
	for _, w := range want {
		if !strings.Contains(all, w) {
			t.Errorf("no problem says %q; they are:\n%s", w, all)
		}
	}
	// The data never goes back to the agent, and these problems do.
	for _, name := range []string{"Kofi", "Amara", "@example.com"} {
		if strings.Contains(all, name) {
			t.Errorf("a problem quotes the data (%q):\n%s", name, all)
		}
	}
	if n := strings.Count(all, "query typo:"); n != 1 {
		t.Errorf("the failing query is reported %d times, want once:\n%s", n, all)
	}
	if len(ev.panels) != 7 {
		t.Fatalf("%d panels, want all 7", len(ev.panels))
	}
	for i, p := range ev.panels[:6] {
		if p.err == "" {
			t.Errorf("panel %d has no error", i+1)
		}
	}
	if last := ev.panels[6]; last.err != "" || last.table == nil {
		t.Errorf("the panel whose names differ only in case failed: %s", last.err)
	}
}

func TestAValueTooLargeToDrawIsAProblem(t *testing.T) {
	t.Parallel()
	d := openTestDB(t, sampleDB(t))
	ev := d.evaluate(context.Background(), []byte(`{"version": 1, "title": "T",
	  "queries": {"huge": "SELECT 'a' AS k, 1.7e308 AS v UNION ALL SELECT 'b', -1.7e308"},
	  "panels": [{"title": "Huge", "query": "huge", "chart": "bar", "x": "k", "y": ["v"]}]}`))
	if len(ev.problems) != 1 || !strings.Contains(ev.problems[0].what, "too large to draw in row 1") {
		t.Fatalf("problems: %v", ev.problems)
	}
	if html := render(t, ev); strings.Contains(html, "NaN") {
		t.Error("the page has NaN in it")
	}
}

func TestPanelCheck(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		p    panel
		want string
	}{
		{"a bar without x", panel{Title: "t", Query: "q", Chart: chartBar, Y: []string{"n"}}, "needs x"},
		{"a line without y", panel{Title: "t", Query: "q", Chart: chartLine, X: "m"}, "needs y, 1 to 4"},
		{"five lines", panel{Title: "t", Query: "q", Chart: chartLine, X: "m", Y: []string{"a", "b", "c", "d", "e"}}, "needs y, 1 to 4"},
		{"a number with x", panel{Title: "t", Query: "q", Chart: chartNumber, X: "m"}, "has no x"},
		{"a number with two values", panel{Title: "t", Query: "q", Chart: chartNumber, Y: []string{"a", "b"}}, "shows one column"},
		{"a table with x", panel{Title: "t", Query: "q", Chart: chartTable, X: "m"}, "has no x"},
		{"no chart", panel{Title: "t", Query: "q"}, "chart is missing"},
		{"no title", panel{Query: "q", Chart: chartTable}, "title is missing"},
		{"a long prefix", panel{Title: "t", Query: "q", Chart: chartTable, Prefix: "dollars: "}, "at most 8 characters"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.p.check()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("check = %v, want %q", err, tc.want)
			}
		})
	}
	ok := panel{Title: "t", Query: "q", Chart: chartBar, X: "region", Y: []string{"a", "b"}}
	if err := ok.check(); err != nil {
		t.Errorf("a good panel: %v", err)
	}
}

func TestProblemReportIsAList(t *testing.T) {
	t.Parallel()
	got := problemReport([]problem{{"query a", "no such table: x"}, {`panel 2 ("B")`, "title is missing"}})
	want := "1. query a: no such table: x\n2. panel 2 (\"B\"): title is missing\n"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
