package service

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v5"

	"github.com/aenawi/uhp-go/internal/harness"
	"github.com/aenawi/uhp-go/internal/re2schema"
	"github.com/aenawi/uhp-go/uhp"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

// scriptedAdapter is the echo harness reading a fixed script of updates.
type scriptedAdapter struct {
	echoAdapter
	script []harness.RunUpdate
}

func (a scriptedAdapter) Run(context.Context, harness.RunRequest) (<-chan harness.RunUpdate, error) {
	ch := make(chan harness.RunUpdate, len(a.script))
	for _, u := range a.script {
		ch <- u
	}
	close(ch)
	return ch, nil
}

// schemaDef compiles one $defs entry of the vendored schema, adapted for RE2
// as everywhere else these tests compile it (internal/re2schema).
func schemaDef(t *testing.T, def string) *jsonschema.Schema {
	t.Helper()
	schema, err := re2schema.Adapt(uhp.SchemaJSON)
	if err != nil {
		t.Fatalf("adapt vendored schema for RE2: %v", err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource("uhp.json", strings.NewReader(schema)); err != nil {
		t.Fatalf("add vendored schema: %v", err)
	}
	sch, err := c.Compile("uhp.json#/$defs/" + def)
	if err != nil {
		t.Fatalf("compile #/$defs/%s: %v", def, err)
	}
	return sch
}

func validateAgainst(t *testing.T, sch *jsonschema.Schema, what string, v any) {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("%s: marshal: %v", what, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("%s: decode: %v", what, err)
	}
	if err := sch.Validate(doc); err != nil {
		t.Errorf("%s does not validate: %v\n%s", what, err, data)
	}
}

// Tasks §3.1 defines `function_call` and `function_call_output`, Streaming §2.5
// gives them events, and T-12 counts a step budget from them. A call the base
// names becomes a function_call item; its result, matched by call_id, becomes
// a function_call_output; both stream as output items; and every event and the
// response validate against the schema.
func TestToolCallsAreReportedAsOutputItems(t *testing.T) {
	a := scriptedAdapter{script: []harness.RunUpdate{
		{Type: harness.UpdateToolCall, ToolCallID: "toolu_1", ToolName: "mcp__fixture__uhp_steps",
			ToolArguments: `{"nonce":"n"}`},
		{Type: harness.UpdateToolResult, ToolCallID: "toolu_1", ToolOutput: "step 1 of 3"},
		// A result whose call was never reported: claude's ToolSearch answers
		// like this, and the parser cannot know to hold it back.
		{Type: harness.UpdateToolResult, ToolCallID: "toolu_search", ToolOutput: "[tool_reference]"},
		// A call a base counts without naming: a step, and nothing on the wire.
		{Type: harness.UpdateToolCall},
		{Type: harness.UpdateDelta, Delta: "DONE"},
		{Type: harness.UpdateCompleted},
	}}
	svc := newSvc(t, "echo", a)
	ctx := context.Background()

	task, run, err := svc.StartTask(ctx, CreateTaskRequest{Input: "go", HarnessID: "chrn_echo"})
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	evs := collect(t, run)
	got, err := svc.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}

	var types []string
	for _, it := range got.Output {
		types = append(types, it.Type)
	}
	if strings.Join(types, ",") != "function_call,function_call_output,message" {
		t.Fatalf("output types = %v, want [function_call function_call_output message]", types)
	}
	call, result := got.Output[0], got.Output[1]
	if call.ID != "fc_toolu_1" || call.CallID != "toolu_1" || call.Name != "mcp__fixture__uhp_steps" ||
		call.Arguments != `{"nonce":"n"}` || call.Status != "completed" {
		t.Errorf("function_call = %+v", call)
	}
	if result.ID != "fco_toolu_1" || result.CallID != "toolu_1" || result.Output != "step 1 of 3" ||
		result.Status != "completed" {
		t.Errorf("function_call_output = %+v", result)
	}

	// The call's events in the order Streaming §3 requires: added, then what
	// refers to it, then done — and the shell says the call is not over yet.
	var seen []string
	for _, ev := range evs {
		if ev.ItemID != "fc_toolu_1" && ev.ItemID != "fco_toolu_1" {
			continue
		}
		seen = append(seen, ev.ItemID+" "+ev.Type)
		if ev.Type == "response.output_item.added" && ev.Item != nil && ev.Item.Status != "in_progress" {
			t.Errorf("%s added with status %q, want in_progress", ev.ItemID, ev.Item.Status)
		}
		if ev.Type == "response.function_call_arguments.done" && ev.Arguments != `{"nonce":"n"}` {
			t.Errorf("arguments.done = %q", ev.Arguments)
		}
	}
	want := []string{
		"fc_toolu_1 response.output_item.added",
		"fc_toolu_1 response.function_call_arguments.done",
		"fc_toolu_1 response.output_item.done",
		"fco_toolu_1 response.output_item.added",
		"fco_toolu_1 response.output_item.done",
	}
	if strings.Join(seen, "\n") != strings.Join(want, "\n") {
		t.Errorf("tool events:\n%s\nwant:\n%s", strings.Join(seen, "\n"), strings.Join(want, "\n"))
	}

	eventSchema := schemaDef(t, "Event")
	for _, ev := range evs {
		validateAgainst(t, eventSchema, "event "+ev.Type, ev.Event)
	}
	validateAgainst(t, schemaDef(t, "Response"), "response", got.Response)
}

// A call answered twice is answered once: a second function_call_output for the
// same call_id would leave a client to pick which one is true.
func TestAToolCallIsAnsweredOnce(t *testing.T) {
	a := scriptedAdapter{script: []harness.RunUpdate{
		{Type: harness.UpdateToolCall, ToolCallID: "toolu_1", ToolName: "Read", ToolArguments: `{}`},
		{Type: harness.UpdateToolResult, ToolCallID: "toolu_1", ToolOutput: "first"},
		{Type: harness.UpdateToolResult, ToolCallID: "toolu_1", ToolOutput: "second"},
		{Type: harness.UpdateCompleted},
	}}
	svc := newSvc(t, "echo", a)
	task := runOnce(t, svc, CreateTaskRequest{Input: "go", HarnessID: "chrn_echo"})
	outputs := 0
	for _, it := range task.Output {
		if it.Type == "function_call_output" {
			outputs++
			if it.Output != "first" {
				t.Errorf("output = %q, want the first answer", it.Output)
			}
		}
	}
	if outputs != 1 {
		t.Errorf("%d function_call_output items for one call, want 1", outputs)
	}
}

// chainAdapter is T-12's fixture as a double: a tool that asks to be called
// again, called again after each answer, until the run is stopped. It narrates
// on the start edge, as claude does, and answers each call before making the
// next.
type chainAdapter struct {
	echoAdapter
	mu     sync.Mutex
	cancel map[string]context.CancelFunc
}

func (a *chainAdapter) Info() uhpgo.Harness {
	return uhpgo.Harness{
		Harness:      uhp.Harness{ID: "chrn_chain", Base: "chain", Object: "harness", Name: "Chain"},
		Capabilities: []uhpgo.Capability{uhpgo.CapStreaming, uhpgo.CapSessions, uhpgo.CapCancellation, uhpgo.CapTools},
		Status:       uhpgo.HarnessReady,
	}
}

func (a *chainAdapter) StepEdge() harness.StepEdge { return harness.StepEdgeStart }

func (a *chainAdapter) Run(ctx context.Context, req harness.RunRequest) (<-chan harness.RunUpdate, error) {
	runCtx, cancel := context.WithCancel(ctx)
	a.mu.Lock()
	if a.cancel == nil {
		a.cancel = map[string]context.CancelFunc{}
	}
	a.cancel[req.TaskID] = cancel
	a.mu.Unlock()

	ch := make(chan harness.RunUpdate)
	go func() {
		defer close(ch)
		defer cancel()
		send := func(u harness.RunUpdate) bool {
			select {
			case ch <- u:
				return true
			case <-runCtx.Done():
				return false
			}
		}
		for i := 1; i <= 50; i++ {
			id := "toolu_" + string(rune('a'+i%26)) + strings.Repeat("x", i/26)
			if !send(harness.RunUpdate{Type: harness.UpdateToolCall, ToolCallID: id,
				ToolName: "mcp__fixture__uhp_steps", ToolArguments: `{"nonce":"n"}`}) {
				break
			}
			if runCtx.Err() != nil || !send(harness.RunUpdate{Type: harness.UpdateToolResult,
				ToolCallID: id, ToolOutput: "call uhp_steps again to continue"}) {
				break
			}
		}
		send(harness.RunUpdate{Type: harness.UpdateCancelled})
	}()
	return ch, nil
}

func (a *chainAdapter) Cancel(_ context.Context, taskID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if cancel, ok := a.cancel[taskID]; ok {
		cancel()
	}
	return nil
}

// T-12, from the inside: `max_step: 1` on work that needs more ends
// `incomplete` with reason `max_steps`, and the response's own items show the
// round the budget allowed — a function_call and the function_call_output that
// answers it. Before tool calls were reported the status was right and the
// items were not there, so T-12 counted zero rounds and measured nothing.
func TestAStepBudgetLeavesTheRoundsItAllowedOnTheResponse(t *testing.T) {
	a := &chainAdapter{}
	svc := NewTaskService(newRegistryWith(a), newMemStore(), testLogger())
	ctx := context.Background()

	task, run, err := svc.StartTask(ctx, CreateTaskRequest{Input: "chain", HarnessID: "chrn_chain", MaxStep: stepp(1)})
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	waitFor(t, run)
	got, err := svc.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.Status != uhp.StatusIncomplete || got.IncompleteDetails["reason"] != uhp.ReasonMaxSteps {
		t.Fatalf("status %q, details %v; want incomplete, max_steps", got.Status, got.IncompleteDetails)
	}

	// T-12's own count: a round is a function_call answered by a
	// function_call_output with the same call_id.
	calls := map[string]bool{}
	for _, it := range got.Output {
		if it.Type == "function_call" {
			calls[it.CallID] = true
		}
	}
	rounds := 0
	for _, it := range got.Output {
		if it.Type == "function_call_output" && calls[it.CallID] {
			rounds++
		}
	}
	if rounds < 1 {
		t.Fatalf("answered rounds = %d, want at least the one the budget allowed; output = %+v", rounds, got.Output)
	}
	// The stop lands while the second call is announced, so at most that one
	// may have been answered before the teardown reached the adapter.
	if rounds > 2 {
		t.Errorf("answered rounds = %d on a budget of 1: the run was not stopped near its ceiling", rounds)
	}
}
