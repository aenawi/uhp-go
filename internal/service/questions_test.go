package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/internal/askuser"
	"github.com/aenawi/uhp-go/internal/domain"
	"github.com/aenawi/uhp-go/internal/harness"
	"github.com/aenawi/uhp-go/uhp"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

// waitForStop, in an askingAdapter script, runs until the run's own Cancel and
// then reports `cancelled`, the way the shared runner reports a killed CLI.
const waitForStop harness.UpdateType = "test:wait-for-stop"

// askingAdapter models claude given ask_user: each run plays the next script,
// the last one again once they run out, and records the request it was given.
type askingAdapter struct {
	echoAdapter

	mu      sync.Mutex
	scripts [][]harness.RunUpdate
	runs    []harness.RunRequest
	cancel  map[string]context.CancelFunc
	// failStart, when set, refuses to start the run of that number (0-based),
	// the way a CLI that is not installed does.
	failStart map[int]bool
}

func newAskingAdapter(scripts ...[]harness.RunUpdate) *askingAdapter {
	return &askingAdapter{scripts: scripts, cancel: make(map[string]context.CancelFunc)}
}

func (a *askingAdapter) Info() uhpgo.Harness {
	h := echoAdapter{}.Info()
	h.Capabilities = append(h.Capabilities, uhpgo.CapInputRequests)
	return h
}

func (a *askingAdapter) Run(ctx context.Context, req harness.RunRequest) (<-chan harness.RunUpdate, error) {
	runCtx, cancel := context.WithCancel(ctx)
	a.mu.Lock()
	if a.failStart[len(a.runs)] {
		a.runs = append(a.runs, req)
		a.mu.Unlock()
		cancel()
		return nil, errors.New("start claude: executable file not found in $PATH")
	}
	script := a.scripts[min(len(a.runs), len(a.scripts)-1)]
	a.runs = append(a.runs, req)
	a.cancel[req.TaskID] = cancel
	a.mu.Unlock()

	ch := make(chan harness.RunUpdate)
	go func() {
		defer close(ch)
		defer cancel()
		for _, u := range script {
			if u.Type == waitForStop {
				<-runCtx.Done()
				u = harness.RunUpdate{Type: harness.UpdateCancelled}
			}
			select {
			case ch <- u:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}

func (a *askingAdapter) Cancel(_ context.Context, taskID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c, ok := a.cancel[taskID]; ok {
		c()
		delete(a.cancel, taskID)
		return nil
	}
	return errNoSuchTask
}

func (a *askingAdapter) request(t *testing.T, i int) harness.RunRequest {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	if i >= len(a.runs) {
		t.Fatalf("run %d was never started; %d were", i, len(a.runs))
	}
	return a.runs[i]
}

// askCall is a call to ask_user as the harness layer reports one: named as
// claude names it, with its question parsed.
func askCall(id, args string) harness.RunUpdate {
	q, err := askuser.Parse(args, time.Now())
	if err != nil {
		panic(err)
	}
	return harness.RunUpdate{
		Type: harness.UpdateToolCall, ToolCallID: id, ToolName: "mcp__uhpd__ask_user",
		ToolArguments: args, Question: &q,
	}
}

// accepted is the tool saying yes to a call.
func accepted(id string) harness.RunUpdate {
	return harness.RunUpdate{Type: harness.UpdateToolResult, ToolCallID: id, ToolOutput: `{"status":"input_required"}`}
}

const (
	confirmArgs = `{"kind":"confirm","prompt":"Delete the 14 old logs?"}`
	choiceArgs  = `{"kind":"choice","prompt":"Which colour?","options":[{"id":"red","label":"Red"},{"id":"blue","label":"Blue"}]}`
	secretArgs  = `{"kind":"secret","prompt":"The deploy token?"}`
)

var testAskTool = AskTool{Command: "/opt/uhpd", Args: []string{askuser.ServeArg}}

func newAskSvc(t *testing.T, a harness.Adapter, opts ...Option) *TaskService {
	t.Helper()
	opts = append([]Option{WithAskTool(testAskTool)}, opts...)
	return NewTaskService(newRegistryWith(a), newMemStore(), testLogger(), opts...)
}

// run starts a task and waits for it to end, returning the stored task and the
// run's events.
func run(t *testing.T, svc *TaskService, req CreateTaskRequest) (*domain.Task, []uhpgo.Event) {
	t.Helper()
	if req.HarnessID == "" {
		req.HarnessID = "chrn_echo"
	}
	task, r, err := svc.StartTask(context.Background(), req)
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	evs := collect(t, r)
	got, err := svc.GetTask(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	return got, evs
}

func answer(id, text string) *Answer { return &Answer{RequestID: id, Text: text, IsText: true} }

func outputTypes(task *domain.Task) string {
	types := make([]string, 0, len(task.Output))
	for _, it := range task.Output {
		types = append(types, it.Type)
	}
	return strings.Join(types, ",")
}

// Tasks §3.2: the task ends `incomplete` with reason `input_required`, the
// question is its last `input_request` item, and the turn's message carries the
// question as text too. The run is stopped at the tool's result rather than
// left to the model: this adapter would run until it was told to stop.
func TestATaskEndsOnTheQuestionItsAgentAsked(t *testing.T) {
	a := newAskingAdapter([]harness.RunUpdate{
		{Type: harness.UpdateDelta, Delta: "I found 14 logs older than 30 days."},
		askCall("toolu_1", confirmArgs),
		accepted("toolu_1"),
		{Type: waitForStop},
	})
	svc := newAskSvc(t, a)
	got, evs := run(t, svc, CreateTaskRequest{Input: "clean up the logs"})

	if got.Status != uhp.StatusIncomplete || got.IncompleteDetails["reason"] != uhp.ReasonInputRequired {
		t.Fatalf("status = %s, details %v; want incomplete, input_required", got.Status, got.IncompleteDetails)
	}
	if got.Error != nil {
		t.Errorf("a question is not an error: %+v", got.Error)
	}
	if types := outputTypes(got); types != "message,function_call,function_call_output,input_request" {
		t.Fatalf("output = %s", types)
	}
	item := got.Output[len(got.Output)-1]
	if !strings.HasPrefix(item.ID, "inreq_") || item.Status != "completed" || item.Kind != askuser.KindConfirm ||
		item.Prompt != "Delete the 14 old logs?" || len(item.Options) != 2 || item.Options[0].ID != "yes" {
		t.Errorf("input_request = %+v", item)
	}
	if want := "I found 14 logs older than 30 days.\n\nDelete the 14 old logs?\n- Yes (yes)\n- No (no)"; got.Text() != want {
		t.Errorf("message = %q, want %q", got.Text(), want)
	}
	if got.InputRequest() == nil || got.InputRequest().ID != item.ID {
		t.Errorf("InputRequest() = %+v", got.InputRequest())
	}

	// A client following the stream sees what a client reading the result
	// sees: the question's text as deltas, the item added then done, and the
	// terminal event's response holding both.
	var text strings.Builder
	var seen []string
	var terminal *uhp.Response
	for _, ev := range evs {
		switch {
		case ev.Type == "response.output_text.delta":
			text.WriteString(ev.Delta)
		case ev.ItemID == item.ID:
			seen = append(seen, ev.Type+" "+ev.Item.Status)
			if ev.Type == "response.output_item.added" && ev.Item.Prompt != "" {
				t.Errorf("the shell carries the question: %+v", ev.Item)
			}
		case ev.Type == "response.incomplete":
			terminal = ev.Response
		}
	}
	if text.String() != got.Text() {
		t.Errorf("deltas = %q, message = %q", text.String(), got.Text())
	}
	if strings.Join(seen, ",") != "response.output_item.added in_progress,response.output_item.done completed" {
		t.Errorf("input_request events = %v", seen)
	}
	if terminal == nil || terminal.Status != uhp.StatusIncomplete || len(terminal.Output) != len(got.Output) {
		t.Fatalf("terminal event = %+v", terminal)
	}

	eventSchema := schemaDef(t, "Event")
	for _, ev := range evs {
		validateAgainst(t, eventSchema, "event "+ev.Type, ev.Event)
	}
	validateAgainst(t, schemaDef(t, "Response"), "response", got.Response)

	// The run carried the tool: the question server is in its MCP
	// configuration, granted by name, and the run knows it asks.
	req := a.request(t, 0)
	if !req.Asks || strings.Join(req.McpServers, ",") != askuser.ServerName {
		t.Errorf("Asks = %v, McpServers = %v", req.Asks, req.McpServers)
	}
	var doc mcpDocument
	if err := json.Unmarshal([]byte(req.McpConfigPath), &doc); err != nil {
		t.Fatalf("with no session directory the config travels inline, and this is not it: %q", req.McpConfigPath)
	}
	entry := doc.McpServers[askuser.ServerName]
	if entry.Type != "stdio" || entry.Command != testAskTool.Command || strings.Join(entry.Args, " ") != askuser.ServeArg {
		t.Errorf("question server = %+v", entry)
	}
}

// The model that goes on and finishes after asking still ended its turn on the
// question: `completed` is the one terminal a budget leaves alone and a
// question does not.
func TestAQuestionEndsTheTurnEvenWhenTheAgentFinishesFirst(t *testing.T) {
	svc := newAskSvc(t, newAskingAdapter([]harness.RunUpdate{
		askCall("toolu_1", choiceArgs),
		accepted("toolu_1"),
		{Type: harness.UpdateDelta, Delta: "Waiting for your pick."},
		{Type: harness.UpdateCompleted},
	}))
	got, _ := run(t, svc, CreateTaskRequest{Input: "paint it"})
	if got.Status != uhp.StatusIncomplete || got.InputRequest() == nil {
		t.Fatalf("status = %s, output = %s; want incomplete on the question", got.Status, outputTypes(got))
	}
}

// A call the tool refused is the model's to fix, and a result that only looks
// like the tool's yes, on a call that was not the question, is nothing at all.
// Neither ends the turn.
func TestOnlyAnAcceptedQuestionEndsTheTurn(t *testing.T) {
	svc := newAskSvc(t, newAskingAdapter([]harness.RunUpdate{
		{Type: harness.UpdateToolCall, ToolCallID: "toolu_1", ToolName: "mcp__uhpd__ask_user",
			ToolArguments: `{"kind":"choice","prompt":"Which?"}`},
		{Type: harness.UpdateToolResult, ToolCallID: "toolu_1",
			ToolOutput: "ask_user did not accept the question: a choice needs at least two options."},
		{Type: harness.UpdateToolCall, ToolCallID: "toolu_2", ToolName: "Bash", ToolArguments: `{}`},
		{Type: harness.UpdateToolResult, ToolCallID: "toolu_2", ToolOutput: `{"status":"input_required"}`},
		{Type: harness.UpdateDelta, Delta: "Done without asking."},
		{Type: harness.UpdateCompleted},
	}))
	got, _ := run(t, svc, CreateTaskRequest{Input: "go"})
	if got.Status != uhp.StatusCompleted || strings.Contains(outputTypes(got), "input_request") {
		t.Fatalf("status = %s, output = %s; want completed with no question", got.Status, outputTypes(got))
	}
}

// First to stop a run wins: a question accepted after the step budget fired is
// not one the turn ended on.
func TestAQuestionAfterABudgetIsNotTheEnding(t *testing.T) {
	svc := newAskSvc(t, newAskingAdapter([]harness.RunUpdate{
		{Type: harness.UpdateToolCall, ToolCallID: "toolu_0", ToolName: "Bash", ToolArguments: `{}`},
		askCall("toolu_1", confirmArgs),
		accepted("toolu_1"),
		{Type: waitForStop},
	}))
	zero := 1
	got, _ := run(t, svc, CreateTaskRequest{Input: "go", MaxStep: &zero})
	if got.Status != uhp.StatusIncomplete || got.IncompleteDetails["reason"] != uhp.ReasonMaxSteps ||
		got.InputRequest() != nil {
		t.Fatalf("status = %s, details %v, output %s; want the step budget's stop", got.Status,
			got.IncompleteDetails, outputTypes(got))
	}
}

// The answer is a normal continuation, given to the harness as the person's
// reply with the question it answers, so the harness does not depend on its own
// record of having asked (§3.2). It is answered once.
func TestTheAnswerContinuesTheSessionWithItsQuestion(t *testing.T) {
	a := newAskingAdapter(
		[]harness.RunUpdate{
			{Type: harness.UpdateSessionID, SessionID: "native-1"},
			askCall("toolu_1", choiceArgs), accepted("toolu_1"), {Type: waitForStop},
		},
		[]harness.RunUpdate{{Type: harness.UpdateDelta, Delta: "ANSWERED red"}, {Type: harness.UpdateCompleted}},
	)
	svc := newAskSvc(t, a)
	first, _ := run(t, svc, CreateTaskRequest{Input: "paint it"})
	q := first.InputRequest()

	second, _ := run(t, svc, CreateTaskRequest{
		PreviousResponseID: first.ID, Answer: answer(q.ID, "red"),
		InputItems: []json.RawMessage{json.RawMessage(`{"type":"input_response","input_request_id":"` + q.ID + `","answer":"red"}`)},
	})
	if second.Status != uhp.StatusCompleted || *second.PreviousResponseID != first.ID || second.SessionID != first.SessionID {
		t.Fatalf("second = %s, previous %v, session %s", second.Status, second.PreviousResponseID, second.SessionID)
	}
	req := a.request(t, 1)
	if req.NativeSessionID != "native-1" {
		t.Errorf("the answer did not resume the harness's session: %q", req.NativeSessionID)
	}
	want := "You asked the person: \"Which colour?\"\nThey answered: \"red\" (\"Red\")"
	if req.Input != want {
		t.Errorf("the harness was given %q, want %q", req.Input, want)
	}
	if len(second.InputItems) != 1 || !strings.Contains(string(second.InputItems[0]), `"answer":"red"`) {
		t.Errorf("input_items = %s; an answer that is not a secret is kept as it was sent", second.InputItems)
	}

	asked, err := svc.GetTask(context.Background(), first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if asked.InputRequestState != domain.InputRequestAnswered {
		t.Errorf("the asking task records %q", asked.InputRequestState)
	}

	_, _, err = svc.StartTask(context.Background(), CreateTaskRequest{
		HarnessID: "chrn_echo", PreviousResponseID: first.ID, Answer: answer(q.ID, "blue"),
	})
	var notPending *InputNotPendingError
	if !errors.As(err, &notPending) || notPending.State != domain.InputRequestAnswered {
		t.Fatalf("a second answer: %v, want input_not_pending, answered", err)
	}
}

// The refusals, in the order §3.2 gives them, and a 422 that leaves the
// question standing for the answer that fits.
func TestAnAnswerIsRefusedForWhatIsWrongWithIt(t *testing.T) {
	a := newAskingAdapter(
		[]harness.RunUpdate{askCall("toolu_1", choiceArgs), accepted("toolu_1"), {Type: waitForStop}},
		[]harness.RunUpdate{{Type: harness.UpdateCompleted}},
	)
	svc := newAskSvc(t, a)
	ctx := context.Background()
	first, _ := run(t, svc, CreateTaskRequest{Input: "paint it"})
	q := first.InputRequest()
	start := func(ans *Answer, prev string) error {
		_, r, err := svc.StartTask(ctx, CreateTaskRequest{HarnessID: "chrn_echo", PreviousResponseID: prev, Answer: ans})
		if r != nil {
			collect(t, r)
		}
		return err
	}

	var notPending *InputNotPendingError
	if err := start(answer("inreq_nope", "red"), first.ID); !errors.As(err, &notPending) || notPending.State != "" {
		t.Errorf("an unknown id: %v, want input_not_pending", err)
	}
	var invalid *InputResponseInvalidError
	if err := start(answer(q.ID, "green"), first.ID); !errors.As(err, &invalid) ||
		strings.Join(invalid.Options, ",") != "red,blue" || invalid.Kind != askuser.KindChoice {
		t.Errorf("an answer outside the options: %v, want input_response_invalid", err)
	}
	if err := start(&Answer{RequestID: q.ID}, first.ID); !errors.As(err, &invalid) {
		t.Errorf("an answer that is not a string: %v, want input_response_invalid", err)
	}
	if err := start(answer(q.ID, "red"), ""); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("an answer with no response to answer: %v, want invalid_input", err)
	}
	if len(a.runs) != 1 {
		t.Fatalf("a refused answer started a run: %d runs", len(a.runs))
	}
	if err := start(answer(q.ID, "red"), first.ID); err != nil {
		t.Fatalf("after the refusals the question still stands, and the answer that fits is taken: %v", err)
	}
}

// Nothing runs during the wait, so an expiry is a check at answer time (§3.2).
func TestAnAnswerAfterTheQuestionExpiredIsRefused(t *testing.T) {
	a := newAskingAdapter(
		[]harness.RunUpdate{askCall("toolu_1", `{"kind":"free_text","prompt":"Which branch?","expires_in_seconds":60}`),
			accepted("toolu_1"), {Type: waitForStop}},
		[]harness.RunUpdate{{Type: harness.UpdateCompleted}},
	)
	svc := newAskSvc(t, a)
	ctx := context.Background()
	first, _ := run(t, svc, CreateTaskRequest{Input: "merge it"})
	if first.InputRequest().ExpiresAt == 0 {
		t.Fatal("the question carries no expiry")
	}
	// An hour passes.
	first.InputRequest().ExpiresAt = time.Now().Add(-time.Hour).Unix()
	if err := svc.store.UpdateTask(ctx, first); err != nil {
		t.Fatal(err)
	}

	_, _, err := svc.StartTask(ctx, CreateTaskRequest{
		HarnessID: "chrn_echo", PreviousResponseID: first.ID, Answer: answer(first.InputRequest().ID, "main"),
	})
	var gone *InputRequestExpiredError
	if !errors.As(err, &gone) || gone.ExpiresAt != first.InputRequest().ExpiresAt {
		t.Fatalf("a late answer: %v, want input_request_expired", err)
	}

	// Anything else after it runs, and names nothing: there was no pending
	// question to pass over.
	later, _ := run(t, svc, CreateTaskRequest{PreviousResponseID: first.ID, Input: "use main"})
	if len(later.VoidedInputRequests) != 0 || later.Metadata["voided_input_requests"] != nil {
		t.Errorf("an expired question was named voided: %v", later.Metadata)
	}
	asked, _ := svc.GetTask(ctx, first.ID)
	if asked.InputRequestState != domain.InputRequestExpired {
		t.Errorf("the asking task records %q", asked.InputRequestState)
	}
}

// Anything but the answer is a normal task that passes the question over, and
// says so on the new response (§3.2). The same question answered later is not
// pending.
func TestAnythingButTheAnswerPassesTheQuestionOver(t *testing.T) {
	a := newAskingAdapter(
		[]harness.RunUpdate{askCall("toolu_1", confirmArgs), accepted("toolu_1"), {Type: waitForStop}},
		[]harness.RunUpdate{{Type: harness.UpdateDelta, Delta: "ok"}, {Type: harness.UpdateCompleted}},
	)
	svc := newAskSvc(t, a)
	first, _ := run(t, svc, CreateTaskRequest{Input: "clean up"})
	q := first.InputRequest()

	second, _ := run(t, svc, CreateTaskRequest{PreviousResponseID: first.ID, Input: "actually, keep them"})
	if strings.Join(second.VoidedInputRequests, ",") != q.ID {
		t.Fatalf("voided = %v, want [%s]", second.VoidedInputRequests, q.ID)
	}
	if voided, _ := second.Metadata["voided_input_requests"].([]string); len(voided) != 1 || voided[0] != q.ID {
		t.Errorf("metadata.voided_input_requests = %#v", second.Metadata["voided_input_requests"])
	}
	if req := a.request(t, 1); req.Input != "actually, keep them" {
		t.Errorf("a plain continuation reached the harness as %q", req.Input)
	}

	_, _, err := svc.StartTask(context.Background(), CreateTaskRequest{
		HarnessID: "chrn_echo", PreviousResponseID: first.ID, Answer: answer(q.ID, "yes"),
	})
	var notPending *InputNotPendingError
	if !errors.As(err, &notPending) || notPending.State != domain.InputRequestVoided {
		t.Fatalf("answering a passed-over question: %v, want input_not_pending, voided", err)
	}

	third, _ := run(t, svc, CreateTaskRequest{PreviousResponseID: second.ID, Input: "thanks"})
	if len(third.VoidedInputRequests) != 0 {
		t.Errorf("a task after the void names it again: %v", third.VoidedInputRequests)
	}
}

// A later task with `store: false` is deleted when it ends. The question it
// answered must not come back to life with it, or it could be answered twice.
func TestAQuestionAnsweredByAnUnstoredTaskStaysAnswered(t *testing.T) {
	a := newAskingAdapter(
		[]harness.RunUpdate{askCall("toolu_1", confirmArgs), accepted("toolu_1"), {Type: waitForStop}},
		[]harness.RunUpdate{{Type: harness.UpdateCompleted}},
	)
	svc := newAskSvc(t, a)
	first, _ := run(t, svc, CreateTaskRequest{Input: "clean up"})
	q := first.InputRequest()
	no := false
	_, r, err := svc.StartTask(context.Background(), CreateTaskRequest{
		HarnessID: "chrn_echo", PreviousResponseID: first.ID, Answer: answer(q.ID, "yes"), Store: &no,
	})
	if err != nil {
		t.Fatal(err)
	}
	collect(t, r)

	_, _, err = svc.StartTask(context.Background(), CreateTaskRequest{
		HarnessID: "chrn_echo", PreviousResponseID: first.ID, Answer: answer(q.ID, "yes"),
	})
	var notPending *InputNotPendingError
	if !errors.As(err, &notPending) {
		t.Fatalf("a second answer after an unstored first: %v, want input_not_pending", err)
	}
}

// §3.2: a secret answer reaches the harness by a reference of the server's own
// and appears in no event, not in the stored response, not in a read, not in
// input_items. The run below echoes it every way it can, split across text
// fragments too, and none of it comes back.
func TestASecretAnswerReachesTheHarnessAndNothingAClientReads(t *testing.T) {
	const secret = "s3cr3t-deploy-token-9f81"
	a := newAskingAdapter(
		[]harness.RunUpdate{askCall("toolu_1", secretArgs), accepted("toolu_1"), {Type: waitForStop}},
		[]harness.RunUpdate{
			{Type: harness.UpdateDelta, Delta: "Using s3cr"},
			{Type: harness.UpdateDelta, Delta: "3t-deploy-tok"},
			{Type: harness.UpdateDelta, Delta: "en-9f81 now."},
			{Type: harness.UpdateToolCall, ToolCallID: "toolu_2", ToolName: "Bash",
				ToolArguments: `{"command":"deploy --token ` + secret + `"}`},
			{Type: harness.UpdateToolResult, ToolCallID: "toolu_2", ToolOutput: "deployed with " + secret},
			{Type: harness.UpdateDelta, Delta: " RECEIVED s3cr3t"},
			{Type: harness.UpdateCompleted},
		},
	)
	svc := newAskSvc(t, a)
	first, _ := run(t, svc, CreateTaskRequest{Input: "deploy"})
	q := first.InputRequest()

	item := json.RawMessage(`{"type":"input_response","input_request_id":"` + q.ID + `","answer":"` + secret + `"}`)
	second, evs := run(t, svc, CreateTaskRequest{
		PreviousResponseID: first.ID, Answer: answer(q.ID, secret), InputItems: []json.RawMessage{item},
	})

	req := a.request(t, 1)
	var name string
	for k, v := range req.Env {
		if v == secret {
			name = k
		}
	}
	if !strings.HasPrefix(name, "UHP_ANSWER_") || len(req.Env) != 1 {
		t.Fatalf("the harness environment = %v; the secret should be in one UHP_ANSWER_ variable", req.Env)
	}
	if strings.Contains(req.Input, secret) || !strings.Contains(req.Input, name) {
		t.Errorf("the prompt %q should name %s and never hold the value", req.Input, name)
	}

	stored, err := json.Marshal(second)
	if err != nil {
		t.Fatal(err)
	}
	events, err := json.Marshal(evs)
	if err != nil {
		t.Fatal(err)
	}
	turns, err := svc.SessionTurns(context.Background(), second.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	turnsJSON, _ := json.Marshal(turns)
	for where, body := range map[string]string{
		"the response": string(stored), "the events": string(events), "the turns": string(turnsJSON),
		"input_items": string(second.InputItems[0]), "the task's input": second.Input,
	} {
		if strings.Contains(body, secret) {
			t.Errorf("the secret is in %s: %s", where, body)
		}
	}
	if !strings.Contains(string(second.InputItems[0]), `"answer":"[redacted]"`) {
		t.Errorf("input_items = %s", second.InputItems[0])
	}
	if want := "Using [redacted] now. RECEIVED s3cr3t"; second.Text() != want {
		t.Errorf("message = %q, want %q: masked, and what only looked like the start of it let through", second.Text(), want)
	}
}

// A run that could never be answered is not given the tool: a response sent
// with `store: false` is gone once it ends, a request in a version from before
// questions runs as that version did, a server without the tool has nothing to
// give, and a base that cannot be given it asks in prose.
func TestARunThatCannotBeAnsweredIsNotGivenTheTool(t *testing.T) {
	no := false
	for name, tc := range map[string]struct {
		adapter harness.Adapter
		opts    []Option
		ask     bool
		req     CreateTaskRequest
	}{
		"store false":           {req: CreateTaskRequest{Store: &no}, ask: true},
		"an older version":      {req: CreateTaskRequest{WithoutQuestions: true}, ask: true},
		"no tool on the server": {ask: false},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAskingAdapter([]harness.RunUpdate{{Type: harness.UpdateCompleted}})
			var svc *TaskService
			if tc.ask {
				svc = newAskSvc(t, a, tc.opts...)
			} else {
				svc = NewTaskService(newRegistryWith(a), newMemStore(), testLogger())
			}
			req := tc.req
			req.Input, req.HarnessID = "go", "chrn_echo"
			// Not run(): a response sent with store: false cannot be read back.
			_, r, err := svc.StartTask(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			collect(t, r)
			got := a.request(t, 0)
			if got.Asks || len(got.McpServers) != 0 || got.McpConfigPath != "" {
				t.Errorf("Asks = %v, McpServers = %v, config %q", got.Asks, got.McpServers, got.McpConfigPath)
			}
		})
	}

	// A base without the capability: echoAdapter lists no input_requests.
	rec := &requestRecorder{}
	svc := newAskSvc(t, rec)
	if _, r, err := svc.StartTask(context.Background(), CreateTaskRequest{Input: "go", HarnessID: "chrn_echo"}); err != nil {
		t.Fatal(err)
	} else {
		collect(t, r)
	}
	if rec.got.Asks || rec.got.McpConfigPath != "" {
		t.Errorf("a base that cannot ask was given the tool: %+v", rec.got)
	}
}

// With a session directory the question tool is written into the run's MCP
// file beside the harness's own servers, and the names granted include it.
func TestTheQuestionToolJoinsTheHarnessesOwnServers(t *testing.T) {
	svc := newAskSvc(t, echoAdapter{})
	dir := t.TempDir()
	cfg := domain.HarnessConfig{McpServers: []uhp.McpServer{{Name: "docs", URL: "https://docs.example/mcp"}}}
	rt, err := svc.prepareRuntime(cfg, echoAdapter{}, dir, true)
	if err != nil {
		t.Fatal(err)
	}
	if rt.McpConfigPath != filepath.Join(dir, filepath.FromSlash(mcpConfigName)) {
		t.Fatalf("config path = %q", rt.McpConfigPath)
	}
	if strings.Join(rt.McpServerNames, ",") != "docs,"+askuser.ServerName {
		t.Errorf("names = %v", rt.McpServerNames)
	}
	data, err := os.ReadFile(rt.McpConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc mcpDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.McpServers["docs"].URL == "" || doc.McpServers[askuser.ServerName].Command != testAskTool.Command {
		t.Errorf("config = %s", data)
	}
	if strings.Contains(string(data), `"url":""`) {
		t.Errorf("the stdio entry carries an empty url: %s", data)
	}
}

// A harness may not name an MCP server after the question tool's, or the two
// would be one entry to the runtime.
func TestTheQuestionToolsServerNameIsReserved(t *testing.T) {
	_, err := normalizeMcpServers([]uhp.McpServer{{Name: askuser.ServerName, URL: "https://x.example/mcp"}})
	if !errors.Is(err, ErrInvalidMcpServer) || !strings.Contains(err.Error(), "ask_user") {
		t.Fatalf("normalizeMcpServers = %v, want a refusal naming the tool", err)
	}
}

// `input_requests` on a harness is the base's to claim and the deployment's to
// withdraw: without the tool, no harness lists it.
func TestAHarnessListsQuestionsOnlyWhenTheServerCanAsk(t *testing.T) {
	h := (&askingAdapter{}).Info()
	with := newAskSvc(t, echoAdapter{}).withRouterCapabilities(h)
	without := NewTaskService(newRegistryWith(echoAdapter{}), newMemStore(), testLogger()).withRouterCapabilities(h)
	if !with.HasCapability(uhpgo.CapInputRequests) || without.HasCapability(uhpgo.CapInputRequests) {
		t.Fatalf("with the tool: %v; without: %v", with.Capabilities, without.Capabilities)
	}
	if !newAskSvc(t, echoAdapter{}).InputRequestsEnabled() ||
		NewTaskService(newRegistryWith(echoAdapter{}), newMemStore(), testLogger()).InputRequestsEnabled() {
		t.Fatal("InputRequestsEnabled does not follow the tool")
	}
}

// Two requests cannot both start in one session: the second finds it claimed
// and is told the session is busy, which is what keeps two answers to one
// question from both being taken.
func TestAContinuationWaitsForTheSessionsClaim(t *testing.T) {
	svc := newAskSvc(t, newAskingAdapter([]harness.RunUpdate{{Type: harness.UpdateCompleted}}))
	first, _ := run(t, svc, CreateTaskRequest{Input: "one"})

	release, ok := svc.runs.claimSession(first.SessionID)
	if !ok {
		t.Fatal("the session should be free")
	}
	_, _, err := svc.StartTask(context.Background(), CreateTaskRequest{
		HarnessID: "chrn_echo", PreviousResponseID: first.ID, Input: "two",
	})
	var busy *SessionBusyError
	if !errors.As(err, &busy) || busy.SessionID != first.SessionID {
		t.Fatalf("a start while the session is claimed: %v, want session_busy", err)
	}
	release()
	release() // idempotent
	if _, again := svc.runs.claimSession(first.SessionID); !again {
		t.Fatal("a released claim stays held")
	}
}

func TestTheRedactorMasksASecretWhereverItFalls(t *testing.T) {
	const secret = "abc-123"
	// Every way to cut the text in two.
	text := "pre " + secret + " post"
	for cut := 0; cut <= len(text); cut++ {
		r := newRedactor([]string{secret})
		var out strings.Builder
		for _, part := range []string{text[:cut], text[cut:]} {
			for _, u := range r.updates(harness.RunUpdate{Type: harness.UpdateDelta, Delta: part}) {
				out.WriteString(u.Delta)
			}
		}
		for _, u := range r.updates(harness.RunUpdate{Type: harness.UpdateCompleted}) {
			out.WriteString(u.Delta)
		}
		if got := out.String(); got != "pre [redacted] post" {
			t.Errorf("cut at %d: %q", cut, got)
		}
	}

	// As it reads inside a JSON string, and in a failure's words.
	r := newRedactor([]string{`a"b\c`})
	call := r.updates(harness.RunUpdate{Type: harness.UpdateToolCall, ToolCallID: "t", ToolArguments: `{"x":"a\"b\\c"}`})
	if call[0].ToolArguments != `{"x":"[redacted]"}` {
		t.Errorf("arguments = %s", call[0].ToolArguments)
	}
	failed := r.updates(harness.RunUpdate{Type: harness.UpdateFailed, Err: errors.New(`exit 1: a"b\c`)})
	if failed[0].Err.Error() != "exit 1: [redacted]" {
		t.Errorf("failure = %v", failed[0].Err)
	}

	// Text that only begins like the secret is held, then let through.
	r = newRedactor([]string{secret})
	if got := r.updates(harness.RunUpdate{Type: harness.UpdateDelta, Delta: "abc"}); len(got) != 0 {
		t.Errorf("a possible start was sent: %v", got)
	}
	got := r.updates(harness.RunUpdate{Type: harness.UpdateCancelled})
	if len(got) != 2 || got[0].Delta != "abc" || got[1].Type != harness.UpdateCancelled {
		t.Errorf("at the end the held text goes out before the terminal update: %+v", got)
	}
}

// stoppingAdapter is an askingAdapter whose runs can also be stopped gently,
// and that records which of the two ways each was ended.
type stoppingAdapter struct {
	*askingAdapter
	mu      sync.Mutex
	stopped []string
}

func (a *stoppingAdapter) Stop(ctx context.Context, taskID string) error {
	a.mu.Lock()
	a.stopped = append(a.stopped, taskID)
	a.mu.Unlock()
	return a.askingAdapter.Cancel(ctx, taskID)
}

// A question ends the turn with the adapter's gentle stop, not its cancel: the
// answer resumes the runtime's own session, and a kill can lose Claude Code's
// last steps where a signal it handles does not.
func TestAQuestionStopsTheRunGently(t *testing.T) {
	a := &stoppingAdapter{askingAdapter: newAskingAdapter(
		[]harness.RunUpdate{askCall("toolu_1", confirmArgs), accepted("toolu_1"), {Type: waitForStop}},
	)}
	svc := newAskSvc(t, a)
	got, _ := run(t, svc, CreateTaskRequest{Input: "clean up"})
	if got.InputRequest() == nil {
		t.Fatalf("output = %s", outputTypes(got))
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.stopped) != 1 || a.stopped[0] != got.ID {
		t.Fatalf("stopped = %v; the question should have stopped %s gently", a.stopped, got.ID)
	}
}

// The answer's item is replaced whole for a secret, however its keys are
// spelled: the transport reads them as encoding/json does, without regard to
// case and with the last of two duplicates winning, so a patch of the one key
// spelled "answer" would store the real one as it was sent.
func TestASecretAnswersItemIsReplacedWhole(t *testing.T) {
	const secret = "hunter2-secret"
	for _, raw := range []string{
		`{"type":"input_response","input_request_id":"inreq_1","Answer":"` + secret + `"}`,
		`{"Type":"input_response","input_request_id":"inreq_1","answer":"` + secret + `"}`,
		`{"type":"input_response","input_request_id":"inreq_1","answer":"decoy","ANSWER":"` + secret + `"}`,
	} {
		items := redactAnswer([]json.RawMessage{json.RawMessage(`{"type":"input_text","text":"hi"}`), json.RawMessage(raw)}, "inreq_1")
		if strings.Contains(string(items[1]), secret) || string(items[0]) != `{"type":"input_text","text":"hi"}` {
			t.Errorf("%s was stored as %s", raw, items[1])
		}
		if string(items[1]) != `{"answer":"[redacted]","input_request_id":"inreq_1","type":"input_response"}` {
			t.Errorf("the redacted item = %s", items[1])
		}
	}
}

// A question asked after a secret was answered goes through the same mask as
// the rest of the turn: its options too, which the harness parsed from the
// arguments before they were masked.
func TestASecretInAFollowUpQuestionIsMasked(t *testing.T) {
	const secret = "s3cr3t-in-an-option"
	follow := `{"kind":"confirm","prompt":"Use ` + secret + `?","options":[{"id":"ok","label":"Yes, use ` + secret + `"},{"id":"stop","label":"No"}]}`
	a := newAskingAdapter(
		[]harness.RunUpdate{askCall("toolu_1", secretArgs), accepted("toolu_1"), {Type: waitForStop}},
		[]harness.RunUpdate{askCall("toolu_2", follow), accepted("toolu_2"), {Type: waitForStop}},
	)
	svc := newAskSvc(t, a)
	first, _ := run(t, svc, CreateTaskRequest{Input: "deploy"})
	second, evs := run(t, svc, CreateTaskRequest{
		PreviousResponseID: first.ID, Answer: answer(first.InputRequest().ID, secret),
	})
	if second.InputRequest() == nil {
		t.Fatalf("the follow-up did not end on its question: %s", outputTypes(second))
	}
	stored, _ := json.Marshal(second)
	events, _ := json.Marshal(evs)
	for where, body := range map[string]string{"the response": string(stored), "the events": string(events)} {
		if strings.Contains(body, secret) {
			t.Errorf("the secret is in %s: %s", where, body)
		}
	}
}

// A secret answered in a session is masked in every later turn of it, not
// only the one that answered: the agent may have saved it in the transcript
// those turns resume. A deleted session's secrets are forgotten.
func TestASecretIsMaskedInLaterTurnsToo(t *testing.T) {
	const secret = "tok-later-turns-77"
	a := newAskingAdapter(
		[]harness.RunUpdate{askCall("toolu_1", secretArgs), accepted("toolu_1"), {Type: waitForStop}},
		[]harness.RunUpdate{{Type: harness.UpdateDelta, Delta: "RECEIVED"}, {Type: harness.UpdateCompleted}},
		[]harness.RunUpdate{{Type: harness.UpdateDelta, Delta: "You gave me " + secret + "."}, {Type: harness.UpdateCompleted}},
	)
	svc := newAskSvc(t, a)
	first, _ := run(t, svc, CreateTaskRequest{Input: "deploy"})
	second, _ := run(t, svc, CreateTaskRequest{PreviousResponseID: first.ID, Answer: answer(first.InputRequest().ID, secret)})
	third, _ := run(t, svc, CreateTaskRequest{PreviousResponseID: second.ID, Input: "which token did I give you?"})
	if third.Text() != "You gave me [redacted]." {
		t.Fatalf("a later turn repeated the secret: %q", third.Text())
	}
	if len(a.request(t, 2).Env) != 0 {
		t.Errorf("a later turn was given the secret again: %v", a.request(t, 2).Env)
	}
	if err := svc.DeleteSession(context.Background(), third.SessionID); err != nil {
		t.Fatal(err)
	}
	if left := svc.secrets.of(third.SessionID); len(left) != 0 {
		t.Errorf("a deleted session's secrets are kept: %d", len(left))
	}
}

// A continuation that fails to start passed nothing over: its response does
// not say it voided the question, and the question can still be answered.
func TestAContinuationThatFailsToStartVoidsNothing(t *testing.T) {
	a := newAskingAdapter(
		[]harness.RunUpdate{askCall("toolu_1", confirmArgs), accepted("toolu_1"), {Type: waitForStop}},
		[]harness.RunUpdate{{Type: harness.UpdateCompleted}},
	)
	a.failStart = map[int]bool{1: true}
	svc := newAskSvc(t, a)
	first, _ := run(t, svc, CreateTaskRequest{Input: "clean up"})
	q := first.InputRequest()

	failed, _, err := svc.StartTask(context.Background(), CreateTaskRequest{
		HarnessID: "chrn_echo", PreviousResponseID: first.ID, Input: "never mind",
	})
	if err == nil {
		t.Fatal("the failing start was not reported")
	}
	stored, err := svc.GetTask(context.Background(), failed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.VoidedInputRequests) != 0 || stored.Metadata["voided_input_requests"] != nil {
		t.Errorf("a task that never ran says it voided %v", stored.Metadata["voided_input_requests"])
	}
	if _, _, err := svc.StartTask(context.Background(), CreateTaskRequest{
		HarnessID: "chrn_echo", PreviousResponseID: first.ID, Answer: answer(q.ID, "yes"),
	}); err != nil {
		t.Fatalf("the question should still stand: %v", err)
	}
}

// listCounter counts reads of a session's tasks, which is how a continuation
// finds its session's question.
type listCounter struct {
	Store
	mu    sync.Mutex
	lists int
}

func (c *listCounter) ListSessionTasks(ctx context.Context, id string) ([]*domain.Task, error) {
	c.mu.Lock()
	c.lists++
	c.mu.Unlock()
	return c.Store.ListSessionTasks(ctx, id)
}

// A continuation is refused busy before it reads the session's question. Read
// first, it could miss a question the running task ends on in the meantime,
// and run past it without passing it over.
func TestABusySessionIsRefusedBeforeItsQuestionIsRead(t *testing.T) {
	a := newAskingAdapter(
		[]harness.RunUpdate{{Type: harness.UpdateCompleted}},
		[]harness.RunUpdate{{Type: harness.UpdateDelta, Delta: "working"}, {Type: waitForStop}},
	)
	counter := &listCounter{Store: newMemStore()}
	svc := NewTaskService(newRegistryWith(a), counter, testLogger(), WithAskTool(testAskTool))
	first, _ := run(t, svc, CreateTaskRequest{Input: "one"})
	busyTask, r, err := svc.StartTask(context.Background(), CreateTaskRequest{
		HarnessID: "chrn_echo", PreviousResponseID: first.ID, Input: "two",
	})
	if err != nil {
		t.Fatal(err)
	}
	counter.mu.Lock()
	before := counter.lists
	counter.mu.Unlock()

	_, _, err = svc.StartTask(context.Background(), CreateTaskRequest{
		HarnessID: "chrn_echo", PreviousResponseID: busyTask.ID, Input: "three",
	})
	var busy *SessionBusyError
	if !errors.As(err, &busy) || busy.TaskID != busyTask.ID {
		t.Fatalf("a continuation of a busy session: %v", err)
	}
	counter.mu.Lock()
	after := counter.lists
	counter.mu.Unlock()
	if after != before {
		t.Errorf("the busy session's question was read %d time(s) before the refusal", after-before)
	}
	_ = svc.CancelTask(context.Background(), busyTask.ID)
	collect(t, r)
}

// A secret reaches the harness in an environment variable, which cannot hold a
// NUL byte: such an answer is the client's to fix (422), not a run that fails
// to start.
func TestASecretWithANulByteIsRefused(t *testing.T) {
	a := newAskingAdapter([]harness.RunUpdate{askCall("toolu_1", secretArgs), accepted("toolu_1"), {Type: waitForStop}})
	svc := newAskSvc(t, a)
	first, _ := run(t, svc, CreateTaskRequest{Input: "deploy"})
	_, _, err := svc.StartTask(context.Background(), CreateTaskRequest{
		HarnessID: "chrn_echo", PreviousResponseID: first.ID, Answer: answer(first.InputRequest().ID, "to\x00ken"),
	})
	var invalid *InputResponseInvalidError
	if !errors.As(err, &invalid) || !strings.Contains(invalid.Reason, "NUL") {
		t.Fatalf("a NUL in a secret: %v, want input_response_invalid", err)
	}
}
