package main

import (
	_ "embed"
	"fmt"
	"html/template"
	"io"
	"time"
)

//go:embed page.html
var pageHTML string

// pageTemplate draws a dashboard. It is an html/template, so every string in
// it is escaped for where it lands, including inside the SVG, and the page
// carries no script: its own content security policy forbids any.
var pageTemplate = template.Must(template.New("page").Funcs(template.FuncMap{
	"f1":  f1,
	"add": func(a, b float64) float64 { return a + b },
}).Parse(pageHTML))

type pageView struct {
	Title, Summary           string
	Database, RanAt, Session string
	Problems                 []string
	Panels                   []panelView
}

type panelView struct {
	Kind                string // number, bar, line, table, or broken
	Span                int    // twelfths of a row; see layout
	Title, Note, Notice string
	Error               string
	Query, SQL          string
	Empty               bool
	Number              *numberView
	Bar                 *barChart
	Line                *lineChart
	Table               *tableView
}

// pageFor turns an evaluation into what the page shows. A panel that cannot
// be drawn is still shown, with the reason, where it would have been: a
// dashboard that dropped it would look complete.
func pageFor(ev *evaluation, dbName, session string, ranAt time.Time) pageView {
	p := pageView{
		Database: dbName,
		Session:  session,
		RanAt:    ranAt.Format("2 Jan 2006 15:04:05 MST"),
	}
	for _, pr := range ev.problems {
		p.Problems = append(p.Problems, pr.String())
	}
	if ev.dash == nil {
		p.Title = "This dashboard could not be read"
		return p
	}
	p.Title, p.Summary = ev.dash.Title, ev.dash.Summary
	if p.Title == "" {
		p.Title = "Untitled dashboard"
	}
	for _, r := range ev.panels {
		v := panelView{Kind: r.Chart, Title: r.Title, Note: r.Note, Query: r.Query, SQL: r.sql}
		switch {
		case r.err != "":
			v.Kind, v.Error = "broken", r.err
		case len(r.table.Rows) == 0:
			v.Empty = true
		}
		p.Panels = append(p.Panels, v)
	}
	layout(p.Panels)
	for i, r := range ev.panels {
		v := &p.Panels[i]
		if v.Error != "" || v.Empty {
			continue
		}
		width := chartWidth * float64(v.Span) / 6 // a half row is chartWidth wide
		switch r.Chart {
		case chartNumber:
			n := numberGeometry(r)
			v.Number = &n
		case chartBar:
			var more int
			v.Bar, more = barGeometry(r, width)
			if more > 0 {
				v.Notice = fmt.Sprintf("The first %d bars are drawn, of %d%s.", maxBars, len(r.table.Rows), orMore(r.table))
			}
		case chartLine:
			v.Line = lineGeometry(r, width)
		case chartTable:
			t := tableGeometry(r)
			v.Table = &t
		}
		if v.Notice == "" && r.table.Truncated {
			v.Notice = fmt.Sprintf("Only the first %d rows are shown: the query returned more.", len(r.table.Rows))
		}
	}
	return p
}

// layout gives each panel its width, in twelfths of a row, so that the page
// has no holes on a wide screen. Numbers next to each other share a row, up to
// four to a row. Charts go two to a row, and the last of an odd run takes a
// row to itself, drawn twice as wide rather than scaled up. Tables, and panels
// that could not be drawn, take a row.
func layout(panels []panelView) {
	group := func(v panelView) string {
		switch v.Kind {
		case chartNumber:
			return chartNumber
		case chartBar, chartLine:
			return "chart"
		}
		return "row"
	}
	for i := 0; i < len(panels); {
		g, j := group(panels[i]), i
		for j < len(panels) && group(panels[j]) == g {
			j++
		}
		for k := i; k < j; k++ {
			switch g {
			case chartNumber:
				panels[k].Span = 12 / min(j-i, 4)
			case "chart":
				panels[k].Span = 6
				if k == j-1 && (j-i)%2 == 1 {
					panels[k].Span = 12
				}
			default:
				panels[k].Span = 12
			}
		}
		i = j
	}
}

func orMore(t *table) string {
	if t.Truncated {
		return " or more"
	}
	return ""
}

func renderPage(w io.Writer, p pageView) error { return pageTemplate.Execute(w, p) }
