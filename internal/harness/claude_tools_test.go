package harness

import (
	"reflect"
	"strings"
	"testing"
)

// claudeUpdates runs every line of a captured stream through parseClaudeLine.
func claudeUpdates(t *testing.T, file string) []RunUpdate {
	t.Helper()
	var out []RunUpdate
	for _, line := range readCaptureLines(t, file) {
		out = append(out, parseClaudeLine(line)...)
	}
	return out
}

// testdata/steps/claude-mcp.jsonl is a real run on Claude Code 2.1.332: a Write,
// then a call to ToolSearch to load the configured MCP server's tool, then three
// calls to that tool, each answered. Every call the agent made is reported with
// its id, name and arguments; ToolSearch is not, because it is Claude Code
// loading a tool definition rather than the agent doing anything — and it is
// not a step either (ADR-0009, amended 2026-11-28).
func TestClaudeReportsEachToolCallItMadeAndNotTheToolLoader(t *testing.T) {
	var calls []string
	var steps int
	results := map[string]string{}
	for _, upd := range claudeUpdates(t, "claude-mcp.jsonl") {
		switch upd.Type {
		case UpdateToolCall:
			steps++
			if upd.ToolCallID == "" {
				t.Errorf("a reported call has no id: %+v", upd)
			}
			calls = append(calls, upd.ToolName+" "+upd.ToolArguments)
		case UpdateToolResult:
			results[upd.ToolCallID] = upd.ToolOutput
		}
	}

	want := []string{
		`Write {"file_path":"/workspace/note.txt","content":"hi"}`,
		`mcp__conformance-fixture__uhp_steps {"nonce":"abc123"}`,
		`mcp__conformance-fixture__uhp_steps {"nonce":"abc123"}`,
		`mcp__conformance-fixture__uhp_steps {"nonce":"abc123"}`,
	}
	if !reflect.DeepEqual(calls, want) {
		t.Errorf("calls =\n  %s\nwant\n  %s", strings.Join(calls, "\n  "), strings.Join(want, "\n  "))
	}
	if steps != 4 {
		t.Errorf("steps = %d, want 4: ToolSearch loads a tool and is not a call the agent made", steps)
	}
	for _, c := range calls {
		if strings.HasPrefix(c, claudeToolSearch) {
			t.Errorf("ToolSearch was reported as a call: %s", c)
		}
	}

	// Every result is emitted, ToolSearch's included: the parser is stateless
	// and cannot tell, and the service drops a result whose call it did not
	// report. Five results: the Write, ToolSearch, and the three steps.
	if len(results) != 5 {
		t.Errorf("%d results, want 5: %v", len(results), results)
	}
	var steps3 int
	for _, out := range results {
		if strings.Contains(out, "UHP-FIXTURE: step") {
			steps3++
		}
	}
	if steps3 != 3 {
		t.Errorf("%d results carry the fixture's answer, want 3: %v", steps3, results)
	}
	if out := results["toolu_01HQiH2scLBLshkNjTQYMWgy"]; out != "[tool_reference]" {
		t.Errorf("ToolSearch's result renders as %q; a block that is not text is named, not dropped", out)
	}
}

// The original capture, five Write calls, is unchanged by reporting: the same
// five steps, now each with its name.
func TestClaudeStillCountsTheCapturedWrites(t *testing.T) {
	n := 0
	for _, upd := range claudeUpdates(t, "claude.jsonl") {
		if upd.Type == UpdateToolCall {
			n++
			if upd.ToolName != "Write" {
				t.Errorf("tool = %q, want Write", upd.ToolName)
			}
		}
	}
	if n != 5 {
		t.Errorf("steps = %d, want the five captured", n)
	}
}

func TestClaudeToolOutputReadsEveryShape(t *testing.T) {
	for raw, want := range map[string]string{
		`"plain text"`: "plain text",
		`[{"type":"text","text":"a"},{"type":"text","text":"b"}]`: "a\nb",
		`[{"type":"image","source":{}}]`:                          "[image]",
		`null`:                                                    "",
		``:                                                        "",
	} {
		if got := claudeToolOutput([]byte(raw)); got != want {
			t.Errorf("claudeToolOutput(%s) = %q, want %q", raw, got, want)
		}
	}
}

// Configuring an MCP server on a harness is the operator letting the agent use
// it, and in `-p` mode Claude Code refuses an MCP tool nobody granted — so the
// configured servers are granted, each by its own rule, and nothing else is.
func TestClaudeGrantsTheConfiguredMCPServersAndNoOthers(t *testing.T) {
	h := NewClaude([]string{"m1"})
	got := h.MCPArgs("/w/mcp.json", []string{"docs", "search"})
	want := []string{"--mcp-config", "/w/mcp.json", "--allowedTools", "mcp__docs__*,mcp__search__*"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("MCPArgs = %v, want %v", got, want)
	}
	if got := h.MCPArgs("/w/mcp.json", nil); !reflect.DeepEqual(got, []string{"--mcp-config", "/w/mcp.json"}) {
		t.Errorf("with no names, MCPArgs = %v; a grant names servers or is not sent", got)
	}

	// Through the composed argv, beside a disabled tool: both flags present,
	// and Claude Code's deny rules are what keep a disabled tool blocked.
	args, err := h.argsFor(RunRequest{
		McpConfigPath: "/w/mcp.json", McpServers: []string{"docs"},
		DisabledTools: []string{"mcp__docs__delete"},
	})
	if err != nil {
		t.Fatalf("argsFor: %v", err)
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--allowedTools mcp__docs__*") ||
		!strings.Contains(joined, "--disallowedTools mcp__docs__delete") {
		t.Errorf("argv = %s", joined)
	}
}
