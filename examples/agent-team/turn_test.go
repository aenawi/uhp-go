package main

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

func TestRetryable(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"a broken connection", errors.New("connection reset"), true},
		{"a busy harness", &uhp.Error{Type: uhp.ErrorTypeServerError, Code: uhp.CodeHarnessUnavailable}, true},
		{"rate limited", &uhp.Error{Type: uhp.ErrorTypeRateLimit, Code: uhp.CodeRateLimited}, true},
		{"a code it does not know, as a server error", &uhp.Error{Type: uhp.ErrorTypeServerError, Code: "overloaded"}, true},
		{"a code it does not know, as a rate limit", &uhp.Error{Type: uhp.ErrorTypeRateLimit, Code: "slow_down"}, true},
		{"a spent quota", &uhp.Error{Type: uhp.ErrorTypeRateLimit, Code: uhp.CodeQuotaExhausted}, false},
		{"a bad request", &uhp.Error{Type: uhp.ErrorTypeInvalidRequest, Code: uhp.CodeInvalidInput}, false},
		{"a busy session", &uhp.Error{Type: uhp.ErrorTypeInvalidRequest, Code: uhp.CodeSessionBusy}, false},
		{"a version the server does not speak", &uhp.VersionMismatchError{Requested: "a", Served: "b"}, false},
		{"a wrapped refusal", fmt.Errorf("starting: %w", &uhp.Error{Type: uhp.ErrorTypeInvalidRequest, Code: uhp.CodeInvalidInput}), false},
	} {
		if got := retryable(tc.err); got != tc.want {
			t.Errorf("retryable(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestBackoffDoublesUpToItsCap(t *testing.T) {
	t.Parallel()
	tm := &team{retryBase: time.Second, retryMax: 30 * time.Second}
	for n, base := range map[int]time.Duration{0: time.Second, 1: 2 * time.Second, 3: 8 * time.Second, 5: 30 * time.Second, 40: 30 * time.Second} {
		for range 20 {
			if d := tm.backoff(n); d < base || d > base+base/2 {
				t.Fatalf("backoff(%d) = %s, want %s to %s", n, d, base, base+base/2)
			}
		}
	}
}

// The cache is most of what a Claude Code turn reads, and a cost line that
// left it out would make the run look thousands of times cheaper than it was.
func TestCostShowsTheCache(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		tm   team
		want string
	}{
		{team{}, ""},
		{team{tasks: 2}, "2 tasks; the server did not count their tokens"},
		{team{tasks: 1}, "1 task; the server did not count its tokens"},
		{team{tasks: 4, metered: 4, tokensIn: 26, tokensOut: 15723, cacheRead: 526421, cacheWrite: 105043},
			"4 tasks: 26 tokens in and 15,723 out; the server also reports 526,421 read from a cache and 105,043 written to one"},
		{team{tasks: 3, metered: 1, tokensIn: 900, tokensOut: 300},
			"3 tasks: 900 tokens in and 300 out, from the 1 whose tokens the server counted"},
	} {
		if got := tc.tm.cost(); got != tc.want {
			t.Errorf("cost() = %q\nwant      %q", got, tc.want)
		}
	}
}
