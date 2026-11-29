package main

import (
	"math"
	"slices"
	"strings"
	"testing"
)

func TestFormatNumber(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		v    float64
		want string
	}{
		{0, "0"},
		{math.Copysign(0, -1), "0"},
		{7, "7"},
		{-7, "-7"},
		{1234, "1,234"},
		{1234567, "1,234,567"},
		{-1234567, "-1,234,567"},
		{29569.3, "29,569.30"},
		{1234567.891, "1,234,567.89"},
		{38.7, "38.70"},
		{0.5, "0.5"},
		{0.012345, "0.0123"},
		{-0.00001, "0"},
		{999.999, "1,000.00"},
		{1e15, "1,000,000,000,000,000"},
	} {
		if got := formatNumber(tc.v); got != tc.want {
			t.Errorf("formatNumber(%v) = %q, want %q", tc.v, got, tc.want)
		}
	}
}

func TestCompact(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		v    float64
		want string
	}{
		{0, "0"}, {999, "999"}, {1500, "1.5K"}, {12000, "12K"}, {2500000, "2.5M"}, {-2500, "-2.5K"}, {0.25, "0.25"}, {3e9, "3B"},
	} {
		if got := compact(tc.v); got != tc.want {
			t.Errorf("compact(%v) = %q, want %q", tc.v, got, tc.want)
		}
	}
}

func TestNiceTicks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		lo, hi float64
		want   []float64
	}{
		{0, 10061, []float64{0, 2000, 4000, 6000, 8000, 10000, 12000}},
		{8984, 17200, []float64{8000, 10000, 12000, 14000, 16000, 18000}},
		{0, 0, []float64{0, 0.2, 0.4, 0.6, 0.8, 1}},
		{-30, 70, []float64{-40, -20, 0, 20, 40, 60, 80}},
		{3.1, 3.4, []float64{3.1, 3.2, 3.3, 3.4}},
		{5, 5, []float64{4.4, 4.6, 4.8, 5, 5.2, 5.4, 5.6}},
	} {
		got := niceTicks(tc.lo, tc.hi, 5)
		if !slices.Equal(got, tc.want) {
			t.Errorf("niceTicks(%v, %v) = %v, want %v", tc.lo, tc.hi, got, tc.want)
		}
		if got[0] > tc.lo || got[len(got)-1] < tc.hi {
			t.Errorf("niceTicks(%v, %v) = %v does not cover the range", tc.lo, tc.hi, got)
		}
	}
}

func TestNiceTicksSurviveExtremes(t *testing.T) {
	t.Parallel()
	for _, r := range [][2]float64{{4.9e-324, 4.9e-324}, {1e-300, 2e-300}, {-1e15, 1e15}, {123456789, 123456789}} {
		got := niceTicks(r[0], r[1], 5)
		if len(got) < 2 || got[0] >= got[len(got)-1] {
			t.Errorf("niceTicks(%v, %v) = %v: want two or more rising values", r[0], r[1], got)
		}
		for _, v := range got {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				t.Errorf("niceTicks(%v, %v) = %v", r[0], r[1], got)
				break
			}
		}
	}
}

func TestBarsAreMeasuredFromZero(t *testing.T) {
	t.Parallel()
	p := panelResult{panel: panel{Title: "Change", X: "region", Y: []string{"change"}, Suffix: "%"},
		table: &table{Columns: []string{"region", "change"}, Rows: [][]any{{"Up", 40.0}, {"Down", -20.0}, {"Unknown", nil}}}}
	c, more := barGeometry(p, chartWidth)
	if more != 0 || len(c.Rows) != 3 {
		t.Fatalf("%d rows and %d more", len(c.Rows), more)
	}
	up, down := c.Rows[0].Bars[0], c.Rows[1].Bars[0]
	if up.X != c.ZeroX || down.X+down.W != c.ZeroX {
		t.Errorf("zero at %v; up starts at %v, down ends at %v", c.ZeroX, up.X, down.X+down.W)
	}
	if up.W <= down.W || up.Anchor != "start" || down.Anchor != "end" {
		t.Errorf("up %+v, down %+v", up, down)
	}
	if up.Value != "40%" || !strings.Contains(down.Title, "Down · change: -20%") {
		t.Errorf("labels %q and %q", up.Value, down.Title)
	}
	if len(c.Rows[2].Bars) != 0 {
		t.Error("a NULL was drawn as a bar")
	}
}

func TestOnlyTheFirstBarsAreDrawn(t *testing.T) {
	t.Parallel()
	rows := make([][]any, maxBars+7)
	for i := range rows {
		rows[i] = []any{"c", int64(i)}
	}
	p := panelResult{panel: panel{X: "c", Y: []string{"n"}}, table: &table{Columns: []string{"c", "n"}, Rows: rows}}
	c, more := barGeometry(p, chartWidth)
	if len(c.Rows) != maxBars || more != 7 {
		t.Errorf("%d rows drawn and %d more, want %d and 7", len(c.Rows), more, maxBars)
	}
}

func TestALineBreaksWhereAValueIsMissing(t *testing.T) {
	t.Parallel()
	p := panelResult{panel: panel{X: "m", Y: []string{"a", "b"}},
		table: &table{Columns: []string{"m", "a", "b"}, Rows: [][]any{
			{"Jan", 1.0, int64(5)}, {"Feb", nil, int64(6)}, {"Mar", 3.0, int64(7)}, {"Apr", 4.0, "8"}}}}
	c := lineGeometry(p, chartWidth)
	if len(c.Series) != 2 {
		t.Fatalf("%d series", len(c.Series))
	}
	if got := len(c.Series[0].Lines); got != 2 {
		t.Errorf("series a has %d lines, want 2 around the gap", got)
	}
	if got := len(c.Series[1].Lines); got != 1 || len(c.Series[1].Dots) != 4 {
		t.Errorf("series b has %d lines and %d dots", got, len(c.Series[1].Dots))
	}
	if len(c.Legend) != 2 || c.Legend[1].Name != "b" {
		t.Errorf("legend %+v", c.Legend)
	}
}

func TestLayoutLeavesNoHoles(t *testing.T) {
	t.Parallel()
	kinds := func(ks ...string) []panelView {
		out := make([]panelView, len(ks))
		for i, k := range ks {
			out[i].Kind = k
		}
		return out
	}
	for _, tc := range []struct {
		kinds []string
		want  []int
	}{
		{[]string{"number", "number", "bar", "line", "table"}, []int{6, 6, 6, 6, 12}},
		{[]string{"number", "number", "number", "bar"}, []int{4, 4, 4, 12}},
		{[]string{"number", "number", "number", "number", "number"}, []int{3, 3, 3, 3, 3}},
		{[]string{"bar", "line", "bar", "broken", "number"}, []int{6, 6, 12, 12, 12}},
	} {
		ps := kinds(tc.kinds...)
		layout(ps)
		got := make([]int, len(ps))
		for i, p := range ps {
			got[i] = p.Span
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("layout(%v) = %v, want %v", tc.kinds, got, tc.want)
		}
	}
}
