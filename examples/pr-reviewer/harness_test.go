package main

import (
	"slices"
	"strings"
	"testing"
)

func TestEveryKnownBaseHasALockedDownHarness(t *testing.T) {
	t.Parallel()
	for base := range blocked {
		spec, ok := harnessSpec(base)
		if !ok || spec.Base != base || len(spec.DisabledTools) == 0 {
			t.Errorf("%s: %+v, %v", base, spec, ok)
		}
		if !strings.HasPrefix(spec.Name, harnessPrefix+base+" ") || len(spec.Name) != len(harnessPrefix+base+" ")+8 {
			t.Errorf("%s: named %q", base, spec.Name)
		}
	}
	if _, ok := harnessSpec("hermes"); ok {
		t.Error("a base with unknown tool names got a harness")
	}
	// Every base that can block a tool blocks its shell and its file writes.
	for base, tools := range map[string][]string{
		"claude-code": {"Bash", "Write", "Edit"},
		"grok-cli":    {"run_terminal_command", "run_terminal_cmd", "search_replace", "write_file"},
		"pi":          {"bash", "write", "edit"},
	} {
		for _, tool := range tools {
			if !slices.Contains(blocked[base], tool) {
				t.Errorf("%s does not block %s", base, tool)
			}
		}
	}
}

// The name carries a digest of everything the harness is made with, so a
// change to any of it makes a new harness rather than finding the old one.
func TestTheHarnessNameFollowsWhatItIsMadeWith(t *testing.T) {
	t.Parallel()
	spec, _ := harnessSpec("pi")
	again, _ := harnessSpec("pi")
	if spec.Name != again.Name {
		t.Fatalf("the name is not stable: %q, %q", spec.Name, again.Name)
	}
	changes := map[string]func(){
		"prompt": func() { spec.SystemPrompt += " " },
		"tools":  func() { spec.DisabledTools = spec.DisabledTools[1:] },
		"steps":  func() { n := *spec.MaxStep + 1; spec.MaxStep = &n },
		"time":   func() { n := *spec.TimeoutSeconds + 1; spec.TimeoutSeconds = &n },
	}
	for what, change := range changes {
		spec, _ = harnessSpec("pi")
		change()
		if harnessName(spec) == again.Name {
			t.Errorf("changing the %s kept the name", what)
		}
	}
}
