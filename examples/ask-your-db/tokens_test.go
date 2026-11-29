package main

import (
	"bytes"
	"testing"
)

// The cache is most of what a Claude Code turn reads, and counted apart from
// its input tokens, so a line without it would show a question answered for
// a fraction of what it cost.
func TestTheReportShowsTheCache(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		a    asker
		want string
	}{
		{asker{turns: 2, metered: 2, tokensIn: 26, tokensOut: 15723, cacheRead: 526421, cacheWrite: 105043},
			"ask-your-db: 2 agent turns; tokens: 26 in, 15,723 out, 526,421 read from a cache and 105,043 written to one\n"},
		{asker{turns: 2, metered: 2, tokensIn: 1000, tokensOut: 50},
			"ask-your-db: 2 agent turns; tokens: 1,000 in, 50 out\n"},
		{asker{turns: 3, metered: 1, unmetered: 2, tokensIn: 1000, tokensOut: 50, cacheRead: 9},
			"ask-your-db: 3 agent turns; tokens: 1,000 in, 50 out, 9 read from a cache and 0 written to one, from the 1 the server counted\n"},
		{asker{turns: 1, unmetered: 1}, "ask-your-db: 1 agent turn; the server did not report tokens\n"},
	} {
		var log bytes.Buffer
		tc.a.log = &log
		tc.a.report()
		if log.String() != tc.want {
			t.Errorf("report() wrote %q\nwant        %q", log.String(), tc.want)
		}
	}
}
