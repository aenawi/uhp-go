package main

import "testing"

// The cache is most of what a Claude Code task reads, and counted apart from
// its input tokens, so a line without it would show a run thousands of times
// cheaper than it was.
func TestTokenLine(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in, out, read, write, metered, unmetered int
		want                                     string
	}{
		{0, 0, 0, 0, 0, 0, ""},
		{100, 5, 0, 0, 2, 0, "tokens: 100 in, 5 out, across the 2 task(s) that ended in this run"},
		{26, 15723, 526421, 105043, 4, 0,
			"tokens: 26 in, 15723 out, 526421 read from a cache and 105043 written to one, across the 4 task(s) that ended in this run"},
		{100, 5, 7, 0, 1, 2,
			"tokens: 100 in, 5 out, 7 read from a cache and 0 written to one, from 1 of the 3 task(s) that ended in this run; the server could not count the rest"},
		{0, 0, 0, 0, 0, 3, "tokens: not reported by the server for the 3 task(s) that ended in this run"},
	} {
		if got := tokenLine(tc.in, tc.out, tc.read, tc.write, tc.metered, tc.unmetered); got != tc.want {
			t.Errorf("tokenLine() = %q\nwant         %q", got, tc.want)
		}
	}
}
