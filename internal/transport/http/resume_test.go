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

	"github.com/aenawi/uhp-go/internal/domain"
	"github.com/aenawi/uhp-go/internal/harness"
	"github.com/aenawi/uhp-go/internal/service"
	"github.com/aenawi/uhp-go/internal/store"
	"github.com/aenawi/uhp-go/uhp"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

// Tasks §3.3 refusals that the body alone decides are 400 invalid_input, and
// none of them reaches the service: a resume with no previous_response_id, with
// anything beside it, twice, with content, inside a message, with a note that is
// not text, or in a version before resuming existed.
func TestAResumeWithTheWrongShapeIsRefused(t *testing.T) {
	srv := newFakeServer(&fakeService{startTask: func(context.Context, service.CreateTaskRequest) (*domain.Task, *service.Run, error) {
		t.Error("a malformed resume reached the service")
		return nil, nil, errors.New("unreachable")
	}})
	for _, c := range []struct {
		name, body, version, param string
	}{
		{"no previous_response_id", `{"input":[{"type":"resume","note":"go on"}]}`, "", "previous_response_id"},
		{"a message beside it", `{"previous_response_id":"resp_x","input":[{"type":"resume"},{"role":"user","content":"go on"}]}`, "", "input"},
		{"a message before it", `{"previous_response_id":"resp_x","input":[{"role":"user","content":"go on"},{"type":"resume"}]}`, "", "input"},
		{"an answer beside it", `{"previous_response_id":"resp_x","input":[{"type":"resume"},{"type":"input_response","input_request_id":"inreq_1","answer":"yes"}]}`, "", "input"},
		{"two resumes", `{"previous_response_id":"resp_x","input":[{"type":"resume"},{"type":"resume"}]}`, "", "input[1]"},
		{"content", `{"previous_response_id":"resp_x","input":[{"type":"resume","content":"go on"}]}`, "", "input[0]"},
		{"inside a message", `{"previous_response_id":"resp_x","input":[{"role":"user","content":[{"type":"resume"}]}]}`, "", "input[0].content[0]"},
		{"a note that is not text", `{"previous_response_id":"resp_x","input":[{"type":"resume","note":7}]}`, "", "input[0].note"},
		{"an older version", `{"previous_response_id":"resp_x","input":[{"type":"resume"}]}`, "2026-10-04", "input[0]"},
	} {
		req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(c.body))
		if c.version != "" {
			req.Header.Set("UHP-Version", c.version)
		}
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		if w.Code != 400 {
			t.Errorf("%s: status = %d, want 400: %s", c.name, w.Code, w.Body.String())
			continue
		}
		var env uhp.ErrorEnvelope
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatalf("%s: decode: %v", c.name, err)
		}
		if env.Error.Code != "invalid_input" || env.Error.Param == nil || *env.Error.Param != c.param {
			t.Errorf("%s: error = %s param %v, want invalid_input at %s (%s)",
				c.name, env.Error.Code, env.Error.Param, c.param, env.Error.Message)
		}
		if c.version != "" && !strings.Contains(env.Error.Message, "2026-10-19") {
			t.Errorf("%s: the refusal does not say which version resuming arrived in: %s", c.name, env.Error.Message)
		}
	}
}

// A well-formed resume reaches the service with the person's note and nothing
// else to run, and the service's refusal is 409 resume_not_pending, naming the
// response and saying why — read the session, Errors §4 says, not retry.
func TestAResumeTheServiceRefusesIsResumeNotPending(t *testing.T) {
	var got service.CreateTaskRequest
	state := ""
	srv := newFakeServer(&fakeService{startTask: func(_ context.Context, req service.CreateTaskRequest) (*domain.Task, *service.Run, error) {
		got = req
		return nil, nil, &service.ResumeNotPendingError{ResponseID: req.PreviousResponseID, State: state}
	}})
	for _, state = range []string{"not_interrupted", "resumed", "passed_over"} {
		w := do(t, srv, "POST", "/v1/responses", strings.NewReader(
			`{"previous_response_id":"resp_cut","input":[{"type":"resume","note":"skip the tests"}]}`))
		if w.Code != 409 {
			t.Fatalf("%s: status = %d, want 409: %s", state, w.Code, w.Body.String())
		}
		var env uhp.ErrorEnvelope
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if env.Error.Code != "resume_not_pending" || env.Error.Param == nil || *env.Error.Param != "previous_response_id" {
			t.Errorf("%s: error = %+v", state, env.Error)
		}
		if env.Error.Detail["state"] != state || env.Error.Detail["previous_response_id"] != "resp_cut" {
			t.Errorf("%s: detail = %v", state, env.Error.Detail)
		}
	}
	if got.Resume == nil || got.Resume.Note != "skip the tests" {
		t.Errorf("the service was handed resume %+v, want the note", got.Resume)
	}
	if got.Input != "" || len(got.Attachments) != 0 || got.Answer != nil || len(got.InputItems) != 1 {
		t.Errorf("a resume carried more than itself: input %q, %d files, answer %v, %d items",
			got.Input, len(got.Attachments), got.Answer, len(got.InputItems))
	}
}

// resumingAdapter's first run names its session, says something, and runs until
// it is cancelled — the run a restart cuts short. Every later run answers with
// the prompt it was given, so a test can read what the harness was told.
type resumingAdapter struct {
	echoAdapter

	mu     sync.Mutex
	runs   int
	native []string
	cancel map[string]context.CancelFunc
	first  chan struct{}
}

func newResumingAdapter() *resumingAdapter {
	return &resumingAdapter{cancel: make(map[string]context.CancelFunc), first: make(chan struct{})}
}

func (a *resumingAdapter) Info() uhpgo.Harness {
	h := echoAdapter{}.Info()
	h.Capabilities = []uhpgo.Capability{uhpgo.CapSessions, uhpgo.CapCancellation}
	return h
}

func (a *resumingAdapter) Run(ctx context.Context, req harness.RunRequest) (<-chan harness.RunUpdate, error) {
	runCtx, cancel := context.WithCancel(ctx)
	a.mu.Lock()
	first := a.runs == 0
	a.runs++
	a.native = append(a.native, req.NativeSessionID)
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
		ch <- harness.RunUpdate{Type: harness.UpdateSessionID, SessionID: "native-1"}
		ch <- harness.RunUpdate{Type: harness.UpdateDelta, Delta: "Halfway."}
		close(a.first)
		<-runCtx.Done()
		ch <- harness.RunUpdate{Type: harness.UpdateCancelled}
	}()
	return ch, nil
}

func (a *resumingAdapter) Cancel(_ context.Context, taskID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c, ok := a.cancel[taskID]; ok {
		c()
		delete(a.cancel, taskID)
	}
	return nil
}

// The whole of §3.3 over HTTP: a turn running when its process died is settled
// interrupted by the next one, a resume chained on it carries the session on
// — the base's own resume, the server's words, the person's note — and is
// stored as it was sent; a second resume is 409 resume_not_pending.
func TestAnInterruptedTurnIsResumedOverHTTP(t *testing.T) {
	ctx := context.Background()
	shared := store.NewMemoryStore()
	root := t.TempDir()
	a := newResumingAdapter()
	reg := harness.NewRegistry()
	reg.Register(a)
	before := service.NewTaskService(reg, shared, slog.Default(), service.WithWorkspace(root))
	cut, r, err := before.StartTask(ctx, service.CreateTaskRequest{
		Input: "Rename every handler.", HarnessID: "chrn_echo",
		InputItems: []json.RawMessage{json.RawMessage(`{"type":"message","role":"user","content":"Rename every handler."}`)},
	})
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	<-a.first
	t.Cleanup(func() {
		_ = a.Cancel(ctx, cut.ID)
		wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_ = r.Wait(wctx)
	})
	// The session's own id is persisted as the harness names it.
	deadline := time.Now().Add(5 * time.Second)
	for {
		sess, err := before.GetSession(ctx, cut.SessionID)
		if err == nil && sess.NativeSessionID != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the harness's session id was never stored")
		}
		time.Sleep(5 * time.Millisecond)
	}

	after := service.NewTaskService(reg, shared, slog.Default(), service.WithWorkspace(root))
	if _, err := after.SettleInterrupted(ctx); err != nil {
		t.Fatalf("SettleInterrupted: %v", err)
	}
	srv := NewServer(after, slog.Default(), nil, 0)

	resume := `{"previous_response_id":"` + cut.ID + `","metadata":{"harness_id":"chrn_echo"},` +
		`"input":[{"type":"resume","note":"skip the slow tests"}]}`
	code, body := callJSON(t, srv, "POST", "/v1/responses", resume)
	if code != 200 || body["status"] != "completed" {
		t.Fatalf("resume = %d %v", code, body)
	}
	if body["previous_response_id"] != cut.ID {
		t.Errorf("previous_response_id = %v, want %s", body["previous_response_id"], cut.ID)
	}
	if meta, _ := body["metadata"].(map[string]any); meta["session_id"] != cut.SessionID {
		t.Errorf("session = %v, want %s", meta["session_id"], cut.SessionID)
	}
	text := responseText(body)
	for _, want := range []string{"cut off before it finished", "Rename every handler.", "The person adds:\nskip the slow tests"} {
		if !strings.Contains(text, want) {
			t.Errorf("the harness was not told %q; it was given:\n%s", want, text)
		}
	}
	a.mu.Lock()
	native := append([]string(nil), a.native...)
	a.mu.Unlock()
	if len(native) != 2 || native[1] != "native-1" {
		t.Errorf("native sessions = %v; the resume must carry on the harness's own session", native)
	}

	id, _ := body["id"].(string)
	code, items := callJSON(t, srv, "GET", "/v1/responses/"+id+"/input_items", "")
	data, _ := items["data"].([]any)
	if code != 200 || len(data) != 1 {
		t.Fatalf("input_items = %d %v", code, items)
	}
	if item, _ := data[0].(map[string]any); item["type"] != "resume" || item["note"] != "skip the slow tests" {
		t.Errorf("input_items[0] = %v, want the resume as it was sent", data[0])
	}

	code, again := callJSON(t, srv, "POST", "/v1/responses", resume)
	if code != 409 {
		t.Fatalf("second resume = %d %v, want 409", code, again)
	}
	if e, _ := again["error"].(map[string]any); e["code"] != "resume_not_pending" {
		t.Errorf("second resume error = %v", again["error"])
	}
	code, cutNow := callJSON(t, srv, "GET", "/v1/responses/"+cut.ID, "")
	if code != 200 || cutNow["status"] != "failed" {
		t.Errorf("the cut response now reads %d %v; a resume must not change it", code, cutNow["status"])
	}
}

// responseText is the assistant text of a response body.
func responseText(body map[string]any) string {
	var b strings.Builder
	out, _ := body["output"].([]any)
	for _, it := range out {
		item, _ := it.(map[string]any)
		content, _ := item["content"].([]any)
		for _, c := range content {
			part, _ := c.(map[string]any)
			s, _ := part["text"].(string)
			b.WriteString(s)
		}
	}
	return b.String()
}
