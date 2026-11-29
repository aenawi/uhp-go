package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// dashboardFile is the name of the file the agent writes, in its working
// directory, and the name this program looks for among the session's files.
const dashboardFile = "dashboard.json"

// maxDashboardBytes bounds the file. Twelve panels of SQL fit in a few
// kilobytes; anything near this is not a dashboard.
const maxDashboardBytes = 256 << 10

// The chart kinds, and how many value columns each one draws.
const (
	chartNumber = "number"
	chartBar    = "bar"
	chartLine   = "line"
	chartTable  = "table"

	maxPanels  = 12
	maxQueries = 20
	maxSeries  = 4

	// maxDrawable is the largest value a chart draws. Beyond it a float no
	// longer holds every whole number, and a range of such values overflows.
	maxDrawable = 1e15
)

// dashboard is dashboard.json, as the dashboard-json skill describes it to
// the agent (skill/SKILL.md). The two must say the same thing.
type dashboard struct {
	Version int               `json:"version"`
	Title   string            `json:"title"`
	Summary string            `json:"summary,omitempty"`
	Queries map[string]string `json:"queries"`
	Panels  []panel           `json:"panels"`
}

type panel struct {
	Title  string   `json:"title"`
	Query  string   `json:"query"`
	Chart  string   `json:"chart"`
	X      string   `json:"x,omitempty"`
	Y      []string `json:"y,omitempty"`
	Note   string   `json:"note,omitempty"`
	Prefix string   `json:"prefix,omitempty"`
	Suffix string   `json:"suffix,omitempty"`
}

// problem is one thing wrong with a dashboard, said so that the person
// reading the terminal and the agent fixing the file both know where to look.
type problem struct {
	where string // "dashboard.json", "query revenue", `panel 2 ("Orders")`
	what  string
}

func (p problem) String() string { return p.where + ": " + p.what }

// evaluation is a dashboard after its queries ran: what to draw, and what is
// wrong.
type evaluation struct {
	dash     *dashboard // nil when the file could not be read at all
	panels   []panelResult
	problems []problem
}

type panelResult struct {
	panel
	sql   string
	table *table
	err   string // why the panel cannot be drawn; empty when it can
}

// parseDashboard reads dashboard.json strictly: an unknown field is an error,
// not something to skip. "xaxis" for "x", or "charts" for "panels", is a
// mistake the agent can fix once it is told, and skipping it would draw a
// dashboard that silently lacks what was asked for.
func parseDashboard(data []byte) (*dashboard, error) {
	if len(data) > maxDashboardBytes {
		return nil, fmt.Errorf("it is larger than %d KB", maxDashboardBytes>>10)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var d dashboard
	if err := dec.Decode(&d); err != nil {
		return nil, fmt.Errorf("it is not valid: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("it has more after the closing }")
	}
	return &d, nil
}

var queryName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// evaluate checks a dashboard and runs the queries its panels use, each once,
// and says everything that is wrong in one pass, so that one repair turn can
// fix all of it.
func (d *database) evaluate(ctx context.Context, data []byte) *evaluation {
	ev := &evaluation{}
	dash, err := parseDashboard(data)
	if err != nil {
		ev.problems = append(ev.problems, problem{dashboardFile, err.Error()})
		return ev
	}
	ev.dash = dash
	add := func(where, format string, args ...any) {
		ev.problems = append(ev.problems, problem{where, fmt.Sprintf(format, args...)})
	}

	if dash.Version != 1 {
		add(dashboardFile, "version must be 1, and it is %d", dash.Version)
	}
	switch n := utf8.RuneCountInString(strings.TrimSpace(dash.Title)); {
	case n == 0:
		add(dashboardFile, "title is missing")
	case n > 200:
		add(dashboardFile, "title is %d characters long; keep it under 200", n)
	}
	if n := utf8.RuneCountInString(dash.Summary); n > 600 {
		add(dashboardFile, "summary is %d characters long; keep it under 600", n)
	}
	switch n := len(dash.Panels); {
	case n == 0:
		add(dashboardFile, "panels is empty: a dashboard needs at least one panel")
	case n > maxPanels:
		add(dashboardFile, "it has %d panels, and %d is the most; the rest are not drawn", n, maxPanels)
		dash.Panels = dash.Panels[:maxPanels]
	}
	if len(dash.Queries) > maxQueries {
		add(dashboardFile, "it has %d queries, and %d is the most", len(dash.Queries), maxQueries)
	}
	names := make([]string, 0, len(dash.Queries))
	for name := range dash.Queries {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if !queryName.MatchString(name) {
			add(fmt.Sprintf("query %q", name), "a query's name is lower-case letters, digits and _, starting with a letter")
		}
	}

	type outcome struct {
		t   *table
		err error
	}
	ran := make(map[string]outcome)
	for i, p := range dash.Panels {
		r := panelResult{panel: p}
		where := fmt.Sprintf("panel %d (%q)", i+1, p.Title)
		if err := p.check(); err != nil {
			r.err = err.Error()
			add(where, "%s", r.err)
			ev.panels = append(ev.panels, r)
			continue
		}
		query, ok := dash.Queries[p.Query]
		if !ok {
			r.err = fmt.Sprintf("query names %q, and queries has no such entry", p.Query)
			add(where, "%s", r.err)
			ev.panels = append(ev.panels, r)
			continue
		}
		r.sql = query
		got, done := ran[p.Query]
		if !done {
			got.t, got.err = d.run(ctx, query)
			ran[p.Query] = got
			if got.err != nil {
				add(fmt.Sprintf("query %s", p.Query), "%v", got.err)
			}
		}
		if got.err != nil {
			r.err = fmt.Sprintf("query %s: %v", p.Query, got.err)
			ev.panels = append(ev.panels, r)
			continue
		}
		if err := p.fits(got.t); err != nil {
			r.err = err.Error()
			add(where, "%s", r.err)
			ev.panels = append(ev.panels, r)
			continue
		}
		r.table = got.t
		ev.panels = append(ev.panels, r)
	}
	return ev
}

// check is what can be said of a panel before its query runs.
func (p panel) check() error {
	var bad []string
	switch n := utf8.RuneCountInString(strings.TrimSpace(p.Title)); {
	case n == 0:
		bad = append(bad, "title is missing")
	case n > 120:
		bad = append(bad, "title is longer than 120 characters")
	}
	if p.Query == "" {
		bad = append(bad, "query is missing: it names one of queries")
	}
	if utf8.RuneCountInString(p.Note) > 300 {
		bad = append(bad, "note is longer than 300 characters")
	}
	if utf8.RuneCountInString(p.Prefix) > 8 || utf8.RuneCountInString(p.Suffix) > 8 {
		bad = append(bad, "prefix and suffix are at most 8 characters each")
	}
	for _, y := range p.Y {
		if strings.TrimSpace(y) == "" {
			bad = append(bad, "y has an empty column name")
			break
		}
	}
	switch p.Chart {
	case chartNumber:
		if p.X != "" {
			bad = append(bad, "a number panel has no x")
		}
		if len(p.Y) > 1 {
			bad = append(bad, "a number panel shows one column: give y one name, or none for the first column")
		}
	case chartBar, chartLine:
		if p.X == "" {
			bad = append(bad, fmt.Sprintf("a %s panel needs x, the column along its axis", p.Chart))
		}
		if len(p.Y) == 0 || len(p.Y) > maxSeries {
			bad = append(bad, fmt.Sprintf("a %s panel needs y, 1 to %d numeric columns", p.Chart, maxSeries))
		}
	case chartTable:
		if p.X != "" {
			bad = append(bad, "a table panel has no x; y may name the columns that get prefix and suffix")
		}
	case "":
		bad = append(bad, "chart is missing: number, bar, line or table")
	default:
		bad = append(bad, fmt.Sprintf("chart %q is not one of number, bar, line and table", p.Chart))
	}
	if len(bad) > 0 {
		return errors.New(strings.Join(bad, "; "))
	}
	return nil
}

// fits checks a panel against what its query returned: the columns it names
// exist, and the ones it draws as values hold numbers. A query that returns
// no rows fits; the panel says there is nothing to show.
func (p panel) fits(t *table) error {
	if len(t.Columns) == 0 {
		return errors.New("its query returns no columns")
	}
	col := func(role, name string) (int, error) {
		if i, ok := column(t.Columns, name); ok {
			return i, nil
		}
		return 0, fmt.Errorf("%s names column %q, and query %s returns %s",
			role, name, p.Query, strings.Join(quoteAll(t.Columns), ", "))
	}
	if p.X != "" {
		if _, err := col("x", p.X); err != nil {
			return err
		}
	}
	for _, y := range p.Y {
		i, err := col("y", y)
		if err != nil {
			return err
		}
		if p.Chart != chartBar && p.Chart != chartLine {
			continue
		}
		for r, row := range t.Rows {
			if row[i] == nil {
				continue
			}
			// The value itself is never quoted: this goes back to the agent,
			// and the agent was not sent the data.
			f, ok := number(row[i])
			switch {
			case !ok:
				return fmt.Errorf("y column %q must hold numbers, and row %d holds text", t.Columns[i], r+1)
			case math.Abs(f) > maxDrawable:
				return fmt.Errorf("y column %q holds a number too large to draw in row %d; "+
					"keep values within ±1e15, by changing units if need be", t.Columns[i], r+1)
			}
		}
	}
	return nil
}

// column finds a column by name: exactly, or else by the one name that
// differs only in case, so that "AS Revenue" and y: ["revenue"] do not cost a
// repair turn.
func column(cols []string, name string) (int, bool) {
	for i, c := range cols {
		if c == name {
			return i, true
		}
	}
	found := -1
	for i, c := range cols {
		if strings.EqualFold(c, name) {
			if found >= 0 {
				return 0, false
			}
			found = i
		}
	}
	return found, found >= 0
}

func quoteAll(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = fmt.Sprintf("%q", n)
	}
	return out
}

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// problemReport is the problems as the agent is sent them: a numbered list,
// one per line.
func problemReport(problems []problem) string {
	var b strings.Builder
	for i, p := range problems {
		fmt.Fprintf(&b, "%d. %s\n", i+1, p)
	}
	return b.String()
}
