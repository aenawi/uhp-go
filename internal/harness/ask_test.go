package harness

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/internal/askuser"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

// `input_requests` follows from the mechanism, the way `cancellation` does:
// claude can be given the question tool (an MCP server) and names the call, so
// Build grants it; no declaration claims it; and no other base has it.
func TestOnlyABaseThatCanBeGivenTheToolAsks(t *testing.T) {
	for _, h := range allCLIHarnesses() {
		// The list Build left, not Info(): Info asks each CLI for its
		// version, and whether a CLI is installed is not the question here.
		asks := uhpgo.HasCapability(h.Capabilities, uhpgo.CapInputRequests)
		if want := h.Base == "claude-code"; asks != want {
			t.Errorf("%s: input_requests = %v, want %v", h.Base, asks, want)
		}
		if uhpgo.HasCapability(h.declared, uhpgo.CapInputRequests) {
			t.Errorf("%s declares input_requests; Build grants it from AskCall", h.Base)
		}
	}
	if NewClaude(nil).AskCall != "mcp__"+askuser.ServerName+"__"+askuser.ToolName {
		t.Errorf("claude names the call %q", NewClaude(nil).AskCall)
	}
}

// A run that carries the tool gets it as one more server in the one
// `--mcp-config`, granted by name in the one `--allowedTools`, and Claude
// Code's own AskUserQuestion is withheld in the one `--disallowedTools` — each
// flag once, because each is variadic and a second would be read as more
// values of whatever came before it.
func TestClaudeIsGivenTheQuestionToolAndNotItsOwn(t *testing.T) {
	h := NewClaude([]string{"m1"})
	args, err := h.argsFor(RunRequest{
		Input:         "hello",
		McpConfigPath: "/w/.uhp/mcp.json",
		McpServers:    []string{"docs", askuser.ServerName},
		DisabledTools: []string{"Bash"},
		Asks:          true,
	})
	if err != nil {
		t.Fatalf("argsFor: %v", err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--mcp-config /w/.uhp/mcp.json",
		"--allowedTools mcp__docs__*,mcp__uhpd__*",
		"--disallowedTools Bash,AskUserQuestion",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("argv lacks %q: %s", want, joined)
		}
	}
	for _, flag := range []string{"--mcp-config", "--allowedTools", "--disallowedTools"} {
		if n := strings.Count(" "+joined+" ", " "+flag+" "); n != 1 {
			t.Errorf("%s appears %d times: %s", flag, n, joined)
		}
	}

	// A run that does not carry the tool keeps Claude Code's own.
	plain, err := h.argsFor(RunRequest{Input: "hello", DisabledTools: []string{"Bash"}})
	if err != nil {
		t.Fatalf("argsFor: %v", err)
	}
	if strings.Contains(strings.Join(plain, " "), "AskUserQuestion") {
		t.Errorf("a run without the tool withheld AskUserQuestion: %v", plain)
	}

	// Nor is it withheld on a base that cannot be given the tool, whatever
	// the request says.
	pi, err := NewPi(nil).argsFor(RunRequest{Input: "hello", Asks: true, DisabledTools: []string{"bash"}})
	if err != nil {
		t.Fatalf("argsFor: %v", err)
	}
	if strings.Contains(strings.Join(pi, " "), "AskUserQuestion") {
		t.Errorf("pi was told to withhold claude's tool: %v", pi)
	}
}

// The call to the question tool is marked with its question, parsed by the
// rules the tool applied; a call whose arguments the tool refused is not, and
// neither is a tool of the same name on another server.
func TestTheCallToTheQuestionToolCarriesItsQuestion(t *testing.T) {
	h := NewClaude([]string{"m1"})
	line := func(name, input string) string {
		return `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"` +
			name + `","input":` + input + `}]}}`
	}

	ups := h.parseLine(line(claudeAskCall, `{"kind":"choice","prompt":"Which colour?","options":["red","blue"]}`))
	if len(ups) != 1 || ups[0].Question == nil {
		t.Fatalf("updates = %+v, want one tool call carrying its question", ups)
	}
	if q := ups[0].Question; q.Kind != askuser.KindChoice || q.Prompt != "Which colour?" || len(q.Options) != 2 {
		t.Errorf("question = %+v", q)
	}

	for name, l := range map[string]string{
		"refused arguments":     line(claudeAskCall, `{"kind":"choice","prompt":"Which?"}`),
		"another server's tool": line("mcp__docs__ask_user", `{"kind":"confirm","prompt":"Sure?"}`),
	} {
		ups := h.parseLine(l)
		if len(ups) != 1 || ups[0].Type != UpdateToolCall || ups[0].Question != nil {
			t.Errorf("%s: updates = %+v, want a plain tool call", name, ups)
		}
	}
}

// A secret answer reaches the harness as a variable on its process (§3.2), and
// a variable of the same name already in the server's environment is replaced
// rather than set twice.
func TestARunsEnvironmentReachesItsProcess(t *testing.T) {
	t.Setenv("UHP_ANSWER_TEST", "from-the-server")
	h := shHarness(t, `printf '%s|%s\n' "$UHP_ANSWER_TEST" "$HOME"`, PromptArgs)
	ch, err := h.Run(context.Background(), RunRequest{
		TaskID: "env", Env: map[string]string{"UHP_ANSWER_TEST": "from-the-person"},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var text strings.Builder
	for _, u := range drain(t, ch) {
		text.WriteString(u.Delta)
	}
	got := strings.TrimSpace(text.String())
	value, home, _ := strings.Cut(got, "|")
	if value != "from-the-person" || home == "" {
		t.Fatalf("the process saw %q; want the run's value, and the server's environment kept", got)
	}

	env := withEnv([]string{"A=1", "B=2", "B=3"}, map[string]string{"B": "x", "C": "y"})
	if strings.Join(env, " ") != "A=1 B=x C=y" {
		t.Errorf("withEnv = %v", env)
	}
}

// A stop asks the process group to stop with a signal the CLI can handle —
// handling one is what makes Claude Code write the rest of its transcript, and
// a kill can leave the answering turn nothing to resume — and kills only a
// group that will not go. Unix only, like the process groups themselves.
func TestAStopIsAskedBeforeItIsForced(t *testing.T) {
	if !unixLike() {
		t.Skip("no process groups here")
	}
	old := stopGrace
	stopGrace = 300 * time.Millisecond
	t.Cleanup(func() { stopGrace = old })

	for name, tc := range map[string]struct {
		script string
		saw    string
		ends   UpdateType
	}{
		// Handles the signal: says so and exits 0, which is the CLI's own
		// ending and reads as a completion; the caller relabels it.
		"a CLI that handles it": {`trap 'echo saved; exit 0' TERM; echo started; while :; do sleep 0.05; done`,
			"saved", UpdateCompleted},
		// Ignores it: killed after the grace, as a cancel would.
		"a CLI that ignores it": {`trap '' TERM; echo started; while :; do sleep 0.05; done`,
			"", UpdateCancelled},
	} {
		t.Run(name, func(t *testing.T) {
			h := shHarness(t, tc.script, PromptArgs)
			ch, err := h.Run(context.Background(), RunRequest{TaskID: "stop"})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if first := <-ch; first.Delta != "started\n" {
				t.Fatalf("first update = %+v", first)
			}
			start := time.Now()
			if err := h.Stop(context.Background(), "stop"); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			got := drain(t, ch)
			var text strings.Builder
			for _, u := range got {
				text.WriteString(u.Delta)
			}
			if !strings.Contains(text.String(), tc.saw) || last(t, got).Type != tc.ends {
				t.Errorf("after the stop: %q, ending %s; want %q and %s", text.String(), last(t, got).Type, tc.saw, tc.ends)
			}
			if took := time.Since(start); took > 3*time.Second {
				t.Errorf("the stop took %v", took)
			}
		})
	}
	if err := NewClaude(nil).Stop(context.Background(), "never-started"); err == nil {
		t.Error("stopping a task that is not running reports nothing")
	}
}

func unixLike() bool { return runtime.GOOS != "windows" && runtime.GOOS != "plan9" }

// A cancel that lands first leaves a stop nothing to do. The two used to meet
// on a missing cancel: the cancel took its entry and left the stop's, and the
// stop then called nil — a panic that took uhpd down with every task in it.
// Cancel then Stop, and Stop on a run already gone, must neither panic nor
// leave a timer behind that does.
func TestAStopAfterACancelDoesNothing(t *testing.T) {
	if !unixLike() {
		t.Skip("no process groups here")
	}
	old := stopGrace
	stopGrace = 100 * time.Millisecond
	t.Cleanup(func() { stopGrace = old })

	// The background job starts before the line that says so, so the cancel
	// below cannot race the shell's fork of it.
	h := shHarness(t, `sleep 30 & echo started; wait`, PromptArgs)
	ch, err := h.Run(context.Background(), RunRequest{TaskID: "both"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	<-ch
	if err := h.Cancel(context.Background(), "both"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	// Either answer is fine — the run is being killed already — as long as
	// nothing panics, now or when a timer would have fired.
	_ = h.Stop(context.Background(), "both")
	if l := last(t, drain(t, ch)); l.Type != UpdateCancelled {
		t.Fatalf("the run ended %s, want cancelled", l.Type)
	}
	// Long enough for a timer scheduled with a nil func to have fired.
	time.Sleep(3 * stopGrace)
	if err := h.Stop(context.Background(), "both"); err == nil {
		t.Error("a stop of a run that has ended reports nothing")
	}
}
