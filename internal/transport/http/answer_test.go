package http

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/internal/askuser"
	"github.com/aenawi/uhp-go/internal/domain"
	"github.com/aenawi/uhp-go/internal/harness"
	"github.com/aenawi/uhp-go/internal/service"
	"github.com/aenawi/uhp-go/internal/store"
	"github.com/aenawi/uhp-go/uhp"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

// askingAdapter asks on its first run — the call to ask_user and the tool's
// yes, then nothing until it is stopped, as a CLI would — and answers every run
// after it with the input it was given.
type askingAdapter struct {
	echoAdapter
	args string

	mu     sync.Mutex
	runs   int
	cancel map[string]context.CancelFunc
}

func (a *askingAdapter) Info() uhpgo.Harness {
	h := echoAdapter{}.Info()
	h.Capabilities = []uhpgo.Capability{uhpgo.CapSessions, uhpgo.CapCancellation, uhpgo.CapInputRequests}
	return h
}

func (a *askingAdapter) Run(ctx context.Context, req harness.RunRequest) (<-chan harness.RunUpdate, error) {
	runCtx, cancel := context.WithCancel(ctx)
	a.mu.Lock()
	first := a.runs == 0
	a.runs++
	a.cancel[req.TaskID] = cancel
	a.mu.Unlock()

	ch := make(chan harness.RunUpdate, 4)
	go func() {
		defer close(ch)
		defer cancel()
		if !first {
			ch <- harness.RunUpdate{Type: harness.UpdateDelta, Delta: req.Input}
			ch <- harness.RunUpdate{Type: harness.UpdateCompleted}
			return
		}
		q, err := askuser.Parse(a.args, time.Now())
		if err != nil {
			panic(err)
		}
		ch <- harness.RunUpdate{Type: harness.UpdateToolCall, ToolCallID: "toolu_1",
			ToolName: "mcp__uhpd__ask_user", ToolArguments: a.args, Question: &q}
		ch <- harness.RunUpdate{Type: harness.UpdateToolResult, ToolCallID: "toolu_1",
			ToolOutput: `{"status":"input_required"}`}
		<-runCtx.Done()
		ch <- harness.RunUpdate{Type: harness.UpdateCancelled}
	}()
	return ch, nil
}

func (a *askingAdapter) Cancel(_ context.Context, taskID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c, ok := a.cancel[taskID]; ok {
		c()
		delete(a.cancel, taskID)
	}
	return nil
}

func newAskingServer(args string) *Server {
	reg := harness.NewRegistry()
	reg.Register(&askingAdapter{args: args, cancel: map[string]context.CancelFunc{}})
	svc := service.NewTaskService(reg, store.NewMemoryStore(), slog.Default(),
		service.WithAskTool(service.AskTool{Command: "/opt/uhpd", Args: []string{askuser.ServeArg}}))
	return NewServer(svc, slog.Default(), nil, 0)
}

type wireError struct {
	Error struct {
		Type, Code, Message string
		Param               *string
		Detail              map[string]any
	}
}

func decodeError(t *testing.T, w *httptest.ResponseRecorder) wireError {
	t.Helper()
	var e wireError
	if err := json.Unmarshal(w.Body.Bytes(), &e); err != nil {
		t.Fatalf("not an error envelope: %s", w.Body.String())
	}
	return e
}

func answerBody(prev, requestID, answer string) string {
	item, _ := json.Marshal(map[string]any{"type": "input_response", "input_request_id": requestID, "answer": answer})
	return `{"previous_response_id":"` + prev + `","input":[` + string(item) + `]}`
}

// What T-13 asks of a server, over HTTP: the question, three refusals and an
// answer that continues the session, then the same answer refused again.
func TestAQuestionAndItsAnswerOverHTTP(t *testing.T) {
	srv := newAskingServer(`{"kind":"choice","prompt":"Which colour?","options":[{"id":"red","label":"Red"},{"id":"blue","label":"Blue"}]}`)

	w := do(t, srv, "POST", "/v1/responses", strings.NewReader(`{"input":"paint it","metadata":{"harness_id":"chrn_echo"}}`))
	if w.Code != 200 {
		t.Fatalf("POST = %d: %s", w.Code, w.Body.String())
	}
	var asked uhp.Response
	if err := json.Unmarshal(w.Body.Bytes(), &asked); err != nil {
		t.Fatal(err)
	}
	last := asked.Output[len(asked.Output)-1]
	if asked.Status != uhp.StatusIncomplete || asked.IncompleteDetails["reason"] != uhp.ReasonInputRequired ||
		last.Type != "input_request" || !strings.HasPrefix(last.ID, "inreq_") {
		t.Fatalf("asked = %s %v, last item %+v", asked.Status, asked.IncompleteDetails, last)
	}

	for _, tc := range []struct {
		name, body, code, param string
		status                  int
	}{
		{"outside the options", answerBody(asked.ID, last.ID, "green"), "input_response_invalid", "input[0].answer", 422},
		{"a stale id", answerBody(asked.ID, "inreq_stale", "red"), "input_not_pending", "input[0].input_request_id", 409},
		{"no response to answer", `{"input":[{"type":"input_response","input_request_id":"` + last.ID + `","answer":"red"}]}`,
			"invalid_input", "previous_response_id", 400},
	} {
		w := do(t, srv, "POST", "/v1/responses", strings.NewReader(tc.body))
		e := decodeError(t, w)
		if w.Code != tc.status || e.Error.Code != tc.code || e.Error.Param == nil || *e.Error.Param != tc.param {
			t.Errorf("%s: %d %s param %v, want %d %s param %s: %s", tc.name, w.Code, e.Error.Code,
				e.Error.Param, tc.status, tc.code, tc.param, w.Body.String())
		}
	}
	w = do(t, srv, "POST", "/v1/responses", strings.NewReader(answerBody(asked.ID, last.ID, "green")))
	if e := decodeError(t, w); e.Error.Detail["kind"] != "choice" || len(e.Error.Detail["options"].([]any)) != 2 {
		t.Errorf("the 422 does not say what fits: %s", w.Body.String())
	}

	w = do(t, srv, "POST", "/v1/responses", strings.NewReader(answerBody(asked.ID, last.ID, "red")))
	if w.Code != 200 {
		t.Fatalf("the answer = %d: %s", w.Code, w.Body.String())
	}
	var next uhp.Response
	if err := json.Unmarshal(w.Body.Bytes(), &next); err != nil {
		t.Fatal(err)
	}
	if next.Status != uhp.StatusCompleted || next.PreviousResponseID == nil || *next.PreviousResponseID != asked.ID ||
		next.Metadata["session_id"] != asked.Metadata["session_id"] {
		t.Fatalf("the continuation = %s, previous %v, session %v", next.Status, next.PreviousResponseID, next.Metadata["session_id"])
	}

	w = do(t, srv, "POST", "/v1/responses", strings.NewReader(answerBody(asked.ID, last.ID, "blue")))
	e := decodeError(t, w)
	if w.Code != 409 || e.Error.Code != "input_not_pending" || e.Error.Detail["state"] != "answered" {
		t.Errorf("a second answer = %d %s %v: %s", w.Code, e.Error.Code, e.Error.Detail, w.Body.String())
	}
}

// T-14's half that this layer can see: a secret answer is in no body a client
// reads afterwards.
func TestASecretAnswerIsInNothingAClientReads(t *testing.T) {
	srv := newAskingServer(`{"kind":"secret","prompt":"The deploy token?"}`)
	w := do(t, srv, "POST", "/v1/responses", strings.NewReader(`{"input":"deploy","metadata":{"harness_id":"chrn_echo"}}`))
	var asked uhp.Response
	if err := json.Unmarshal(w.Body.Bytes(), &asked); err != nil {
		t.Fatal(err)
	}
	q := asked.Output[len(asked.Output)-1]
	const secret = "uhp-secret-7d0c1e"

	w = do(t, srv, "POST", "/v1/responses", strings.NewReader(answerBody(asked.ID, q.ID, secret)))
	if w.Code != 200 {
		t.Fatalf("the answer = %d: %s", w.Code, w.Body.String())
	}
	var next uhp.Response
	if err := json.Unmarshal(w.Body.Bytes(), &next); err != nil {
		t.Fatal(err)
	}
	bodies := map[string]string{"the answer's response": w.Body.String()}
	for _, path := range []string{
		"/v1/responses/" + next.ID, "/v1/responses/" + next.ID + "/input_items", "/v1/responses/" + asked.ID,
		"/v1/sessions/" + next.Metadata["session_id"].(string) + "/turns",
	} {
		bodies[path] = do(t, srv, "GET", path, nil).Body.String()
	}
	for where, body := range bodies {
		if strings.Contains(body, secret) {
			t.Errorf("the secret is in %s: %s", where, body)
		}
	}
	if !strings.Contains(bodies["/v1/responses/"+next.ID], "UHP_ANSWER_") {
		t.Errorf("the harness was not told where the secret is: %s", bodies["/v1/responses/"+next.ID])
	}
}

func TestTheInputResponseItemIsRead(t *testing.T) {
	got, err := parseInput(json.RawMessage(`[{"type":"input_text","text":"and hurry"},` +
		`{"type":"input_response","input_request_id":"inreq_1","answer":"yes"}]`))
	if err != nil {
		t.Fatalf("parseInput: %v", err)
	}
	if got.Answer == nil || got.Answer.RequestID != "inreq_1" || got.Answer.Text != "yes" || !got.Answer.IsText {
		t.Fatalf("answer = %+v", got.Answer)
	}
	if got.AnswerParam != "input[1]" || got.Text != "and hurry" || len(got.Items) != 2 {
		t.Errorf("param %q, text %q, %d items: the answer adds no text and is kept as sent",
			got.AnswerParam, got.Text, len(got.Items))
	}

	alone, err := parseInput(json.RawMessage(`[{"type":"input_response","input_request_id":"inreq_1","answer":7}]`))
	if err != nil {
		t.Fatalf("an answer alone is a whole input: %v", err)
	}
	if alone.Answer.IsText {
		t.Errorf("a number was read as text: %+v", alone.Answer)
	}

	for name, raw := range map[string]string{
		"two answers": `[{"type":"input_response","input_request_id":"inreq_1","answer":"a"},` +
			`{"type":"input_response","input_request_id":"inreq_1","answer":"b"}]`,
		"no id":            `[{"type":"input_response","answer":"a"}]`,
		"inside a message": `[{"role":"user","content":[{"type":"input_response","input_request_id":"inreq_1","answer":"a"}]}]`,
	} {
		_, err := parseInput(json.RawMessage(raw))
		var bad badInputError
		if !errors.As(err, &bad) {
			t.Errorf("%s: %v, want invalid_input", name, err)
		}
	}
}

// Questions arrived in 2026-10-19, and a request served in an earlier version
// runs as that version's did.
func TestARequestInAnOlderVersionIsNotGivenTheQuestionTool(t *testing.T) {
	var got []bool
	f := &fakeService{startTask: func(_ context.Context, req service.CreateTaskRequest) (*domain.Task, *service.Run, error) {
		got = append(got, req.WithoutQuestions)
		return nil, nil, service.ErrHarnessNotFound
	}}
	srv := newFakeServer(f)
	for _, version := range []string{"", "2026-10-19", "2026-08-11"} {
		req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"input":"hi"}`))
		if version != "" {
			req.Header.Set("UHP-Version", version)
		}
		srv.Handler().ServeHTTP(httptest.NewRecorder(), req)
	}
	if len(got) != 3 || got[0] || got[1] || !got[2] {
		t.Fatalf("WithoutQuestions by version (default, 2026-10-19, 2026-08-11) = %v", got)
	}
}

func TestDiscoveryReportsQuestionsWhenTheServerCanAsk(t *testing.T) {
	for _, on := range []bool{true, false} {
		w := do(t, newFakeServer(&fakeService{inputRequestsEnabled: on}), "GET", "/v1/uhp", nil)
		var d uhp.Discovery
		if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil {
			t.Fatal(err)
		}
		if d.Capabilities.InputRequests != on {
			t.Errorf("enabled %v: input_requests = %v", on, d.Capabilities.InputRequests)
		}
	}
}

// A session another request is still starting in has no task id to offer yet,
// and the refusal says nothing rather than an empty one.
func TestABusySessionWithNoTaskYetNamesNone(t *testing.T) {
	f := &fakeService{startTask: func(context.Context, service.CreateTaskRequest) (*domain.Task, *service.Run, error) {
		return nil, nil, &service.SessionBusyError{SessionID: "sess_1"}
	}}
	w := do(t, newFakeServer(f), "POST", "/v1/responses", strings.NewReader(`{"input":"hi","previous_response_id":"resp_1"}`))
	e := decodeError(t, w)
	if w.Code != 409 || e.Error.Code != "session_busy" {
		t.Fatalf("%d %s", w.Code, e.Error.Code)
	}
	if _, named := e.Error.Detail["response_id"]; named {
		t.Errorf("detail = %v; no task id, no key", e.Error.Detail)
	}
}

func TestAnExpiredQuestionIsGone(t *testing.T) {
	f := &fakeService{startTask: func(context.Context, service.CreateTaskRequest) (*domain.Task, *service.Run, error) {
		return nil, nil, &service.InputRequestExpiredError{RequestID: "inreq_1", ExpiresAt: 1_800_000_000}
	}}
	w := do(t, newFakeServer(f), "POST", "/v1/responses", strings.NewReader(answerBody("resp_1", "inreq_1", "x")))
	e := decodeError(t, w)
	if w.Code != 410 || e.Error.Code != "input_request_expired" || e.Error.Detail["expires_at"] != float64(1_800_000_000) ||
		e.Error.Param == nil || *e.Error.Param != "input[0].input_request_id" {
		t.Fatalf("%d %s %v %v", w.Code, e.Error.Code, e.Error.Detail, e.Error.Param)
	}
}

// A secret answer whose keys are spelled otherwise is still the answer, and
// still kept out of input_items.
func TestASecretAnsweredWithOddKeysIsKeptOutOfInputItems(t *testing.T) {
	srv := newAskingServer(`{"kind":"secret","prompt":"The deploy token?"}`)
	w := do(t, srv, "POST", "/v1/responses", strings.NewReader(`{"input":"deploy","metadata":{"harness_id":"chrn_echo"}}`))
	var asked uhp.Response
	if err := json.Unmarshal(w.Body.Bytes(), &asked); err != nil {
		t.Fatal(err)
	}
	q := asked.Output[len(asked.Output)-1]
	const secret = "uhp-secret-0dd-keys"
	body := `{"previous_response_id":"` + asked.ID + `","input":[{"Type":"input_response",` +
		`"input_request_id":"` + q.ID + `","Answer":"` + secret + `"}]}`
	w = do(t, srv, "POST", "/v1/responses", strings.NewReader(body))
	if w.Code != 200 {
		t.Fatalf("the answer = %d: %s", w.Code, w.Body.String())
	}
	var next uhp.Response
	if err := json.Unmarshal(w.Body.Bytes(), &next); err != nil {
		t.Fatal(err)
	}
	items := do(t, srv, "GET", "/v1/responses/"+next.ID+"/input_items", nil).Body.String()
	if strings.Contains(items, secret) || !strings.Contains(items, "[redacted]") {
		t.Fatalf("input_items = %s", items)
	}
}

// The item that answers a question arrived with questions, in 2026-10-19, and
// a request served in an earlier version is refused it as before.
func TestAnAnswerInAnOlderVersionIsRefused(t *testing.T) {
	srv := newAskingServer(`{"kind":"confirm","prompt":"Sure?"}`)
	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(answerBody("resp_1", "inreq_1", "yes")))
	req.Header.Set("UHP-Version", "2026-08-11")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	e := decodeError(t, w)
	if w.Code != 400 || e.Error.Code != "invalid_input" || e.Error.Param == nil || *e.Error.Param != "input[0]" ||
		!strings.Contains(e.Error.Message, "2026-08-11") {
		t.Fatalf("%d %s %v: %s", w.Code, e.Error.Code, e.Error.Param, w.Body.String())
	}
}

// An answer is read by its type before its content, so one carrying content
// is refused rather than read as a message.
func TestAnAnswerWithContentIsRefused(t *testing.T) {
	_, err := parseInput(json.RawMessage(`[{"type":"input_response","input_request_id":"inreq_1",` +
		`"answer":"s3cret","content":"hello"}]`))
	var bad badInputError
	if !errors.As(err, &bad) || bad.param != "input[0]" {
		t.Fatalf("parseInput = %v, want invalid_input at input[0]", err)
	}
}
