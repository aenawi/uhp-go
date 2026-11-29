package main

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Everything a chart needs is worked out here, in numbers and plain strings,
// and page.html only places it. The page is an html/template, so every string
// the agent or the database supplied is escaped where it lands; nothing here
// builds markup.

// The drawing's own units. The SVG scales to its panel's width, and a chart
// in half a row of a wide page is drawn about as wide as it is shown, so that
// its text is the size of the page's own small print.
const (
	chartWidth = 560.0
	maxBars    = 50 // categories a bar chart draws; the rest are counted
	maxDots    = 60 // points beyond which a line is drawn without dots
)

type tick struct {
	Pos   float64
	Label string
}

type legendItem struct {
	Series int
	Name   string
}

type barChart struct {
	Width, Height     float64
	LabelX            float64 // where category labels end
	PlotBottom, AxisY float64
	ZeroX             float64
	Ticks             []tick
	Rows              []barRow
	Legend            []legendItem
	Label             string // for aria-label
}

type barRow struct {
	Label, Full string
	LabelY      float64
	Bars        []bar
}

type bar struct {
	Series         int
	X, Y, W, H     float64
	Value, Title   string
	ValueX, ValueY float64
	Anchor         string
}

type lineChart struct {
	Width, Height     float64
	PlotX, PlotRight  float64
	PlotTop, PlotBase float64
	YTicks, XLabels   []tick
	Series            []lineSeries
	Legend            []legendItem
	Label             string
}

type lineSeries struct {
	Series int
	Lines  []string // polyline points, broken where a value is missing
	Dots   []dot
}

type dot struct {
	X, Y  float64
	Title string
}

type numberView struct {
	Value string
}

type tableView struct {
	Columns []tableColumn
	Rows    [][]tableCell
}

type tableColumn struct {
	Name    string
	Numeric bool // every value in it is a number, so it is right-aligned
}

type tableCell struct {
	Text    string
	Numeric bool
}

// barGeometry lays out a horizontal bar chart: one band per row, one bar per
// value column in it, all measured from zero, so negative values go left.
func barGeometry(p panelResult, width float64) (*barChart, int) {
	t := p.table
	xi, _ := column(t.Columns, p.X)
	ys := columnsOf(t.Columns, p.Y)
	rows := t.Rows
	more := 0
	if len(rows) > maxBars {
		more = len(rows) - maxBars
		rows = rows[:maxBars]
	}

	lo, hi := 0.0, 0.0
	for _, row := range rows {
		for _, yi := range ys {
			if v, ok := number(row[yi]); ok {
				lo, hi = math.Min(lo, v), math.Max(hi, v)
			}
		}
	}
	ticks := niceTicks(lo, hi, 5)
	d0, d1 := ticks[0], ticks[len(ticks)-1]

	const (
		labelW = 140.0
		valueW = 70.0
		barH   = 14.0
		gap    = 2.0
		pad    = 10.0
		top    = 4.0
		bottom = 22.0
	)
	plotX, plotW := labelW+10, width-labelW-10-valueW
	scale := func(v float64) float64 { return plotX + (v-d0)/(d1-d0)*plotW }
	band := float64(len(ys))*barH + float64(len(ys)-1)*gap + pad

	c := &barChart{
		Width:  width,
		Height: top + float64(len(rows))*band + bottom,
		LabelX: labelW,
		ZeroX:  scale(0),
		Label:  p.Title,
	}
	c.PlotBottom = top + float64(len(rows))*band
	c.AxisY = c.PlotBottom + 15
	for _, v := range ticks {
		c.Ticks = append(c.Ticks, tick{Pos: scale(v), Label: compact(v)})
	}
	if len(ys) > 1 {
		c.Legend = legend(t.Columns, ys)
	}
	for r, row := range rows {
		y0 := top + float64(r)*band + pad/2
		name := formatValue(row[xi])
		br := barRow{Label: clip(name, 24), Full: name, LabelY: y0 + (band-pad)/2 + 4}
		for s, yi := range ys {
			v, ok := number(row[yi])
			if !ok {
				continue // NULL: no bar
			}
			x0, x1 := scale(0), scale(v)
			b := bar{
				Series: s,
				X:      math.Min(x0, x1), W: math.Abs(x1 - x0),
				Y: y0 + float64(s)*(barH+gap), H: barH,
				Value: p.Prefix + formatNumber(v) + p.Suffix,
			}
			b.Title = fmt.Sprintf("%s · %s: %s", name, label(t.Columns[yi]), b.Value)
			b.ValueY = b.Y + barH - 3
			if v < 0 {
				b.ValueX, b.Anchor = x1-4, "end"
			} else {
				b.ValueX, b.Anchor = x1+4, "start"
			}
			br.Bars = append(br.Bars, b)
		}
		c.Rows = append(c.Rows, br)
	}
	return c, more
}

// lineGeometry lays out a line chart: the rows in the order the query
// returned them along the bottom, each value column as a line. A NULL breaks
// its line rather than dropping it to zero.
func lineGeometry(p panelResult, width float64) *lineChart {
	t := p.table
	xi, _ := column(t.Columns, p.X)
	ys := columnsOf(t.Columns, p.Y)
	n := len(t.Rows)

	lo, hi := math.Inf(1), math.Inf(-1)
	for _, row := range t.Rows {
		for _, yi := range ys {
			if v, ok := number(row[yi]); ok {
				lo, hi = math.Min(lo, v), math.Max(hi, v)
			}
		}
	}
	if math.IsInf(lo, 1) {
		lo, hi = 0, 0
	}
	ticks := niceTicks(lo, hi, 5)
	d0, d1 := ticks[0], ticks[len(ticks)-1]

	c := &lineChart{
		Width: width, Height: 240,
		PlotX: 52, PlotRight: width - 16,
		PlotTop: 12, PlotBase: 240 - 28,
		Label: p.Title,
	}
	xAt := func(i int) float64 {
		if n == 1 {
			return (c.PlotX + c.PlotRight) / 2
		}
		return c.PlotX + float64(i)/float64(n-1)*(c.PlotRight-c.PlotX)
	}
	yAt := func(v float64) float64 { return c.PlotBase - (v-d0)/(d1-d0)*(c.PlotBase-c.PlotTop) }
	for _, v := range ticks {
		c.YTicks = append(c.YTicks, tick{Pos: yAt(v), Label: compact(v)})
	}
	every := max(1, (n+7)/8)
	for i := 0; i < n; i += every {
		c.XLabels = append(c.XLabels, tick{Pos: xAt(i), Label: clip(formatValue(t.Rows[i][xi]), 12)})
	}
	if len(ys) > 1 {
		c.Legend = legend(t.Columns, ys)
	}
	for s, yi := range ys {
		ls := lineSeries{Series: s}
		var run []string
		for i, row := range t.Rows {
			v, ok := number(row[yi])
			if !ok {
				if len(run) > 0 {
					ls.Lines = append(ls.Lines, strings.Join(run, " "))
				}
				run = nil
				continue
			}
			x, y := xAt(i), yAt(v)
			run = append(run, fmt.Sprintf("%s,%s", f1(x), f1(y)))
			if n <= maxDots {
				ls.Dots = append(ls.Dots, dot{X: x, Y: y, Title: fmt.Sprintf("%s · %s: %s%s%s",
					formatValue(row[xi]), label(t.Columns[yi]), p.Prefix, formatNumber(v), p.Suffix)})
			}
		}
		if len(run) > 0 {
			ls.Lines = append(ls.Lines, strings.Join(run, " "))
		}
		c.Series = append(c.Series, ls)
	}
	return c
}

// numberGeometry is a number panel: the first row's value in the column y
// names, or in the first column. Text is shown as it is, so a panel can name
// the top region as well as count its orders.
func numberGeometry(p panelResult) numberView {
	t := p.table
	i := 0
	if len(p.Y) == 1 {
		i, _ = column(t.Columns, p.Y[0])
	}
	v := t.Rows[0][i]
	if f, ok := number(v); ok {
		return numberView{Value: p.Prefix + formatNumber(f) + p.Suffix}
	}
	return numberView{Value: formatValue(v)}
}

// tableGeometry is a table panel. Numbers are right-aligned, and the columns
// y names get the panel's prefix and suffix.
func tableGeometry(p panelResult) tableView {
	t := p.table
	marked := make(map[int]bool)
	for _, i := range columnsOf(t.Columns, p.Y) {
		marked[i] = true
	}
	tv := tableView{Columns: make([]tableColumn, len(t.Columns))}
	for i, c := range t.Columns {
		tv.Columns[i] = tableColumn{Name: label(c), Numeric: len(t.Rows) > 0}
		for _, row := range t.Rows {
			switch row[i].(type) {
			case int64, float64, nil:
			default:
				tv.Columns[i].Numeric = false
			}
		}
	}
	for _, row := range t.Rows {
		cells := make([]tableCell, len(row))
		for i, v := range row {
			cells[i] = tableCell{Text: formatValue(v), Numeric: tv.Columns[i].Numeric}
			switch v.(type) {
			case int64, float64:
				if marked[i] {
					f, _ := number(v)
					cells[i].Text = p.Prefix + formatNumber(f) + p.Suffix
				}
			}
		}
		tv.Rows = append(tv.Rows, cells)
	}
	return tv
}

func columnsOf(cols, names []string) []int {
	out := make([]int, 0, len(names))
	for _, name := range names {
		if i, ok := column(cols, name); ok {
			out = append(out, i)
		}
	}
	return out
}

func legend(cols []string, ys []int) []legendItem {
	out := make([]legendItem, len(ys))
	for s, yi := range ys {
		out[s] = legendItem{Series: s, Name: label(cols[yi])}
	}
	return out
}

// formatValue writes a cell as a label: numbers as formatNumber does, text as
// it is, and NULL as a dash.
func formatValue(v any) string {
	switch x := v.(type) {
	case nil:
		return "—"
	case int64:
		return formatNumber(float64(x))
	case float64:
		return formatNumber(x)
	case string:
		return x
	default:
		return fmt.Sprint(x)
	}
}

// formatNumber writes a number with thousands separators. A whole number has
// no decimals. Any other has two, which is right for money, the commonest
// thing on a dashboard, and close enough for the rest; below one it has up to
// four, so that a rate of 0.0123 does not read as 0.01.
func formatNumber(v float64) string {
	var s string
	switch a := math.Abs(v); {
	case v == math.Trunc(v) || a >= 1e15:
		s = strconv.FormatFloat(v, 'f', 0, 64)
	case a >= 1:
		s = strconv.FormatFloat(v, 'f', 2, 64)
	default:
		s = strings.TrimRight(strings.TrimRight(strconv.FormatFloat(v, 'f', 4, 64), "0"), ".")
	}
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign, s = "-", s[1:]
	}
	if s == "0" {
		return "0" // and never "-0"
	}
	whole, frac, _ := strings.Cut(s, ".")
	var b strings.Builder
	for i, c := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if frac != "" {
		return sign + b.String() + "." + frac
	}
	return sign + b.String()
}

// label is a column name as a person reads it: revenue_by_month becomes
// "revenue by month". A name the agent spelled with spaces is left alone.
func label(col string) string { return strings.ReplaceAll(col, "_", " ") }

// compact writes an axis label: 1.5K, 12M, and small numbers with no more
// decimals than they have.
func compact(v float64) string {
	for _, u := range []struct {
		size   float64
		suffix string
	}{{1e12, "T"}, {1e9, "B"}, {1e6, "M"}, {1e3, "K"}} {
		if math.Abs(v) >= u.size {
			return strconv.FormatFloat(math.Round(v/u.size*10)/10, 'f', -1, 64) + u.suffix
		}
	}
	if v == 0 {
		return "0"
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// niceTicks returns evenly spaced round values (steps of 1, 2 or 5 times a
// power of ten) from at or below lo to at or above hi, about want of them,
// and always at least two that differ, which the scales divide by.
func niceTicks(lo, hi float64, want int) []float64 {
	if hi < lo {
		lo, hi = hi, lo
	}
	switch pad := math.Abs(lo) * 0.1; {
	case hi != lo:
	case lo == 0:
		hi = 1 // all zeros: a scale from zero up
	case pad == 0 || lo-pad == lo:
		lo, hi = lo-1, hi+1 // too small for a tenth of it to register
	default:
		lo, hi = lo-pad, hi+pad
	}
	step := niceStep((hi - lo) / float64(max(want-1, 1)))
	if math.IsInf(step, 0) || math.IsNaN(step) || step <= 0 {
		return []float64{lo, hi} // only for values fits refuses to draw
	}
	// Rounded to the step's own decimals, which sheds the float error that
	// would otherwise print as 0.30000000000000004. Past fifteen decimals a
	// float has none left to shed.
	decimals := max(0, int(-math.Floor(math.Log10(step))))
	start := math.Floor(lo/step) * step
	var ticks []float64
	for i := 0; ; i++ {
		v := start + float64(i)*step
		if decimals <= 15 {
			v, _ = strconv.ParseFloat(strconv.FormatFloat(v, 'f', decimals, 64), 64)
		}
		if v == 0 {
			v = 0 // and never -0
		}
		ticks = append(ticks, v)
		if (v >= hi-step*1e-9 && i > 0) || i > 100 {
			break
		}
	}
	return ticks
}

// niceStep rounds x to the nearest 1, 2 or 5 times a power of ten.
func niceStep(x float64) float64 {
	exp := math.Pow(10, math.Floor(math.Log10(x)))
	switch f := x / exp; {
	case f < 1.5:
		return exp
	case f < 3:
		return 2 * exp
	case f < 7:
		return 5 * exp
	default:
		return 10 * exp
	}
}

// f1 writes a coordinate with at most one decimal, which keeps the SVG small.
func f1(v float64) string { return strconv.FormatFloat(math.Round(v*10)/10, 'f', -1, 64) }
