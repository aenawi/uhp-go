package main

import (
	"strings"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

// Claude Code counts the prompt cache apart from its input tokens, and it is
// most of what a task reads, so a bakeoff that showed input tokens alone
// would rank it thousands of times cheaper than it was. The cache is shown
// beside them, as the server reports it.
var claudeLike = &uhp.Usage{InputTokens: 26, OutputTokens: 15723, CacheReadTokens: 526421, CacheWriteTokens: 105043}

func TestCachedIsBlankUnlessReported(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		u           *uhp.Usage
		read, wrote string
	}{
		{nil, "", ""},
		{&uhp.Usage{InputTokens: 900, OutputTokens: 80}, "", ""},
		{claudeLike, "526,421", "105,043"},
		{&uhp.Usage{InputTokens: 50000, CacheReadTokens: 40000}, "40,000", ""},
	} {
		if got := cached(tc.u, true); got != tc.read {
			t.Errorf("cached(%+v, read) = %q, want %q", tc.u, got, tc.read)
		}
		if got := cached(tc.u, false); got != tc.wrote {
			t.Errorf("cached(%+v, written) = %q, want %q", tc.u, got, tc.wrote)
		}
	}
}

func TestTheCostAndTheStoryShowTheCache(t *testing.T) {
	t.Parallel()
	b := &bakeoff{all: []*contestant{
		{ResponseID: "resp_1", Usage: claudeLike},
		{ResponseID: "resp_2", Usage: &uhp.Usage{InputTokens: 1000, OutputTokens: 50}},
		{ResponseID: "resp_3"}, // not counted
		{},                     // never ran
	}}
	want := "3 tasks: 1,026 tokens in and 15,773 out, from the 2 whose tokens the server counted; " +
		"the server also reports 526,421 read from a cache and 105,043 written to one"
	if got := b.cost(); got != want {
		t.Errorf("cost() = %q\nwant     %q", got, want)
	}

	total := int64(1400)
	c := &contestant{Status: string(uhp.StatusCompleted), Total: &total, Usage: claudeLike}
	if got, want := c.story(false), "completed in 1.4s; 26 tokens in, 15,723 out, 526,421 read from a cache and "+
		"105,043 written to one"; got != want {
		t.Errorf("story() = %q\nwant      %q", got, want)
	}
}

// The table and the summary carry the cache in columns of their own.
func TestTheTableHasCacheColumns(t *testing.T) {
	t.Parallel()
	total := int64(1400)
	b := &bakeoff{all: []*contestant{{
		Harness: harnessInfo{ID: "chrn_claude", Name: "Claude Code"}, Status: string(uhp.StatusCompleted),
		ResponseID: "resp_1", Total: &total, Usage: claudeLike,
	}}}
	var out strings.Builder
	b.table(&out, time.Now(), true)
	for _, want := range []string{"CACHE READ", "CACHE WRITE", "526,421", "105,043"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the table does not hold %q:\n%s", want, out.String())
		}
	}
}
