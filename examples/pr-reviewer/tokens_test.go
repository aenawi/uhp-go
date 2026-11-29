package main

import (
	"testing"

	"github.com/aenawi/uhp-go/uhp"
)

// The cache is most of what a Claude Code review reads, and counted apart
// from its input tokens, so a line without it would show a review costing a
// fraction of what it did.
func TestTokensShowTheCache(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		resp *uhp.Response
		want string
	}{
		{nil, "the server did not report tokens"},
		{&uhp.Response{}, "the server did not report tokens"},
		{&uhp.Response{Usage: &uhp.Usage{InputTokens: 1000, OutputTokens: 50}}, "tokens: 1000 in, 50 out"},
		{&uhp.Response{Usage: &uhp.Usage{InputTokens: 6, OutputTokens: 935, CacheReadTokens: 117132, CacheWriteTokens: 21176}},
			"tokens: 6 in, 935 out, 117132 read from a cache and 21176 written to one"},
	} {
		if got := tokens(tc.resp); got != tc.want {
			t.Errorf("tokens() = %q, want %q", got, tc.want)
		}
	}
}
