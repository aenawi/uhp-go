package main

import (
	"strings"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

func TestAnAnswerIsReadTheWayAPersonTypesIt(t *testing.T) {
	t.Parallel()
	choice := &uhp.OutputItem{Kind: "choice", Options: []uhp.InputRequestOption{
		{ID: "blue-green", Label: "Blue-green"}, {ID: "canary", Label: "Canary, 5%"}, {ID: "2", Label: "Two"}}}
	confirm := &uhp.OutputItem{Kind: "confirm", Options: []uhp.InputRequestOption{{ID: "yes", Label: "Yes"}, {ID: "no", Label: "No"}}}
	text := &uhp.OutputItem{Kind: "free_text"}
	secret := &uhp.OutputItem{Kind: "secret"}

	for _, tc := range []struct {
		q          *uhp.OutputItem
		typed, got string
		refused    bool
	}{
		{q: choice, typed: "1", got: "blue-green"},
		{q: choice, typed: " canary ", got: "canary"},
		{q: choice, typed: "CANARY, 5%", got: "canary"}, // by label, any case
		{q: choice, typed: "2", got: "canary"},          // a number is a position first
		{q: choice, typed: "4", refused: true},
		{q: choice, typed: "y", refused: true}, // y is yes only where yes is an option
		{q: confirm, typed: "y", got: "yes"},
		{q: confirm, typed: "N", got: "no"},
		{q: confirm, typed: "No", got: "no"},
		{q: confirm, typed: "sure", refused: true},
		{q: text, typed: "  release/2.4 ", got: "release/2.4"},
		{q: text, typed: "   ", refused: true},
		{q: secret, typed: " pass phrase ", got: " pass phrase "}, // as typed
		{q: secret, typed: "", refused: true},
	} {
		got, err := parseAnswer(tc.q, tc.typed)
		if tc.refused != (err != nil) || (!tc.refused && got != tc.got) {
			t.Errorf("%s %q: got %q, %v; want %q (refused %v)", tc.q.Kind, tc.typed, got, err, tc.got, tc.refused)
		}
	}
}

func TestTheQuestionAsShown(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_800_000_000, 0)
	q := &uhp.OutputItem{Kind: "confirm", Prompt: "Deploy v2.4 to production?", ExpiresAt: now.Unix() + 125,
		Options: []uhp.InputRequestOption{{ID: "yes", Label: "Yes"}, {ID: "no", Label: "No"}}}

	block := questionBlock(q, "I am ready to deploy.", now)
	for _, want := range []string{"? Deploy v2.4 to production?", "1) Yes  [yes]", "answer within 2m5s"} {
		if !strings.Contains(block, want) {
			t.Errorf("block lacks %q:\n%s", want, block)
		}
	}
	// Already on screen in the agent's words: only the options are repeated.
	if block := questionBlock(q, "Ready.\n\nDeploy v2.4 to production?\n- Yes (yes)", now); strings.Contains(block, "? Deploy") {
		t.Errorf("the prompt was shown twice:\n%s", block)
	}
	if block := questionBlock(q, "", now.Add(time.Hour)); !strings.Contains(block, "has expired") {
		t.Errorf("an expired question is not said to be:\n%s", block)
	}
	secret := questionBlock(&uhp.OutputItem{Kind: "secret", Prompt: "Token?"}, "", now)
	if !strings.Contains(secret, "not shown as you type") {
		t.Errorf("secret block:\n%s", secret)
	}
}

// The cache is most of what a Claude Code task reads, and counted apart from
// its input tokens, so a line without it would show a run far cheaper than it
// was; and a server that counts nothing is said to, not shown as free.
func TestTokenLine(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in, out, read, write, metered, unmetered int
		want                                     string
	}{
		{0, 0, 0, 0, 0, 0, ""},
		{100, 5, 0, 0, 2, 0, "tokens: 100 in, 5 out, across the 2 task(s) in this run"},
		{26, 157, 5264, 1050, 2, 0, "tokens: 26 in, 157 out, 5264 read from a cache and 1050 written to one, across the 2 task(s) in this run"},
		{100, 5, 0, 0, 1, 1, "tokens: 100 in, 5 out, from 1 of the 2 task(s) in this run; the server could not count the rest"},
		{0, 0, 0, 0, 0, 3, "tokens: not reported by the server for the 3 task(s) in this run"},
	} {
		if got := tokenLine(tc.in, tc.out, tc.read, tc.write, tc.metered, tc.unmetered); got != tc.want {
			t.Errorf("tokenLine() = %q\nwant         %q", got, tc.want)
		}
	}
}
