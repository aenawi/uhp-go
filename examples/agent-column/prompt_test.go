package main

import (
	"strings"
	"testing"
)

// A misspelt column stops the run before the first task, and the error names
// the columns there are.
func TestThePromptIsCheckedAgainstTheColumns(t *testing.T) {
	header := []string{"id", "subject"}
	if _, err := parsePrompt("Classify: {{.subjet}}", header); err == nil ||
		!strings.Contains(err.Error(), `"subject"`) {
		t.Errorf("an unknown column = %v, want an error listing the real ones", err)
	}
	// The built-in index would render a missing key as "" and let this pass.
	if _, err := parsePrompt(`Research {{index . "First name"}}`, []string{"first name"}); err == nil {
		t.Error("a misspelt column in index was accepted")
	}
	if _, err := parsePrompt(" \n ", header); err == nil {
		t.Error("an empty prompt was accepted")
	}
	if _, err := parsePrompt("Classify: {{.subject", header); err == nil {
		t.Error("a broken template was accepted")
	}
}

func TestRenderFillsInTheRow(t *testing.T) {
	header := []string{"subject", "first name"}
	tmpl, err := parsePrompt("\n{{.subject}}, from {{index . \"first name\"}}\n", header)
	if err != nil {
		t.Fatal(err)
	}
	got, err := render(tmpl, header, []string{"Refund", "Ada"})
	if err != nil {
		t.Fatal(err)
	}
	// Trimmed: a prompt file's last newline changes neither the prompt nor
	// the row's key.
	if want := "Refund, from Ada"; got != want {
		t.Errorf("render = %q, want %q", got, want)
	}
}

// The key changes whenever the work does, and only then.
func TestTheKeyFollowsTheWork(t *testing.T) {
	base := fingerprint("claude-code", "", "Classify: refund")
	if again := fingerprint("claude-code", "", "Classify: refund"); again != base {
		t.Fatalf("the same work gave two fingerprints: %s, %s", base, again)
	}
	for name, other := range map[string]string{
		"another harness": fingerprint("codex", "", "Classify: refund"),
		"another model":   fingerprint("claude-code", "some-model", "Classify: refund"),
		"another prompt":  fingerprint("claude-code", "", "Classify: refunds"),
		// Without the length prefixes, these two would hash the same bytes.
		"a moved boundary": fingerprint("claude-cod", "e", "Classify: refund"),
	} {
		if other == base {
			t.Errorf("%s gave the same fingerprint", name)
		}
	}

	first, second := idempotencyKey(base, 1), idempotencyKey(base, 2)
	if first == second {
		t.Error("two attempts share a key, so the second would read back the first")
	}
	if len(first) > 255 {
		t.Errorf("the key is %d bytes; uhpd refuses more than 255", len(first))
	}
	if fp, attempt, ok := parseKey(second); !ok || fp != base || attempt != 2 {
		t.Errorf("parseKey(%q) = %q, %d, %v", second, fp, attempt, ok)
	}
	for _, bad := range []string{"", "agent-column:" + base, "other:" + base + ":1",
		"agent-column:" + base + ":0", "agent-column::1", "agent-column:" + base + ":x"} {
		if _, _, ok := parseKey(bad); ok {
			t.Errorf("parseKey(%q) accepted a key agent-column did not make", bad)
		}
	}
}
