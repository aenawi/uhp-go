package failover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aenawi/uhp-go/uhp"
)

// fake is a UHP server that answers POST /v1/responses and nothing else. Each
// harness does what its outcome says, and a key the server has seen gets the
// first task back, as Tasks §6 has it. A refused request leaves its key free.
type fake struct {
	t        *testing.T
	srv      *httptest.Server
	outcomes map[string]outcome // by harness id; a harness not listed completes

	mu    sync.Mutex
	sent  []sent
	byKey map[string]uhp.Response
	n     int
	// onSend runs as each request arrives, before it is answered.
	onSend func(harness string)
}

// outcome is what one harness does with a task.
type outcome struct {
	refuse int                // the HTTP status of a refusal; 0 runs the task
	code   string             // the refusal's code, or a failed task's
	end    uhp.ResponseStatus // how a task that runs ends; completed when empty
	hangUp bool               // the connection breaks before any answer
}

type sent struct {
	harness, model, key string
	metadata            map[string]any
}

func newFake(t *testing.T, outcomes map[string]outcome) *fake {
	t.Helper()
	f := &fake{t: t, outcomes: outcomes, byKey: make(map[string]uhp.Response)}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/responses", f.create)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// client is a client for the fake that never retries, so that each request
// the server counts is one Run sent.
func (f *fake) client() *uhp.Client {
	c := uhp.NewClient(f.srv.URL, "key")
	c.MaxRetries = -1
	return c
}

func (f *fake) create(w http.ResponseWriter, r *http.Request) {
	var req uhp.CreateResponseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		f.t.Errorf("decode request: %v", err)
		return
	}
	harness, _ := req.Metadata["harness_id"].(string)
	key := r.Header.Get("Idempotency-Key")

	f.mu.Lock()
	f.sent = append(f.sent, sent{harness: harness, model: req.Model, key: key, metadata: req.Metadata})
	hook := f.onSend
	f.mu.Unlock()
	if hook != nil {
		hook(harness)
	}

	o := f.outcomes[harness]
	switch {
	case o.hangUp:
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_ = conn.Close()
		}
		return
	case o.refuse != 0:
		writeJSON(w, o.refuse, uhp.ErrorEnvelope{Error: uhp.Error{
			Type: errorType(o.refuse), Code: o.code, Message: harness + " says " + o.code,
		}})
		return
	}

	f.mu.Lock()
	resp, seen := f.byKey[key]
	if !seen {
		f.n++
		resp = uhp.Response{
			ID: fmt.Sprintf("resp_%d", f.n), Object: "response", Status: uhp.StatusCompleted,
			Model: req.Model, Output: []uhp.OutputItem{}, Metadata: map[string]any{"harness_id": harness},
		}
		if o.end != "" {
			resp.Status = o.end
		}
		if resp.Status == uhp.StatusFailed {
			resp.Error = &uhp.Error{Type: uhp.ErrorTypeHarness, Code: o.code, Message: harness + " failed: " + o.code}
		}
		if key != "" {
			f.byKey[key] = resp
		}
	}
	f.mu.Unlock()
	writeJSON(w, http.StatusOK, resp)
}

func (f *fake) requests() []sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sent(nil), f.sent...)
}

func (f *fake) harnessesAsked() []string {
	var out []string
	for _, s := range f.requests() {
		out = append(out, s.harness)
	}
	return out
}

func errorType(status int) string {
	switch {
	case status == http.StatusTooManyRequests:
		return uhp.ErrorTypeRateLimit
	case status >= 500:
		return uhp.ErrorTypeServerError
	}
	return uhp.ErrorTypeInvalidRequest
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

var three = []Target{{Harness: "claude-code", Model: "opus"}, {Harness: "codex"}, {Harness: "pi"}}

func task() uhp.CreateResponseRequest { return uhp.CreateResponseRequest{Input: "say hello"} }

func TestMovesOnFromAHarnessThatRefusesForAReasonOnTheList(t *testing.T) {
	for _, tc := range []struct {
		code   string
		status int
	}{
		{uhp.CodeHarnessUnavailable, http.StatusServiceUnavailable}, // the server is full
		{uhp.CodeHarnessUnavailable, http.StatusBadGateway},         // the CLI is not there
		{uhp.CodeModelUnavailable, http.StatusUnprocessableEntity},
		{uhp.CodeQuotaExhausted, http.StatusTooManyRequests},
		{uhp.CodeTimeout, http.StatusGatewayTimeout},
	} {
		t.Run(fmt.Sprintf("%s %d", tc.code, tc.status), func(t *testing.T) {
			f := newFake(t, map[string]outcome{"claude-code": {refuse: tc.status, code: tc.code}})
			res, err := Run(t.Context(), f.client().Create, three, task(), "job-1")
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if res.Target.Harness != "codex" || res.Response.Status != uhp.StatusCompleted {
				t.Fatalf("answered by %s with %s, want codex completed", res.Target, res.Response.Status)
			}
			if len(res.Attempts) != 2 {
				t.Fatalf("%d attempts, want 2", len(res.Attempts))
			}
			first := res.Attempts[0]
			if e, ok := uhp.AsError(first.Err); !ok || e.Code != tc.code || first.Response != nil {
				t.Errorf("first attempt = %+v, want refused with %s", first, tc.code)
			}
			if got := f.harnessesAsked(); strings.Join(got, ",") != "claude-code,codex" {
				t.Errorf("asked %v, want claude-code then codex, and never pi", got)
			}
		})
	}
}

func TestMovesOnFromATaskThatFailedForAReasonOnTheList(t *testing.T) {
	f := newFake(t, map[string]outcome{
		"claude-code": {end: uhp.StatusFailed, code: uhp.CodeTimeout},
		"codex":       {end: uhp.StatusFailed, code: uhp.CodeQuotaExhausted},
	})
	res, err := Run(t.Context(), f.client().Create, three, task(), "job-1")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Target.Harness != "pi" {
		t.Fatalf("answered by %s, want pi", res.Target)
	}
	for i, a := range res.Attempts[:2] {
		if a.Response == nil || a.Response.Status != uhp.StatusFailed {
			t.Errorf("attempt %d kept %+v, want the failed task", i, a.Response)
		}
	}
}

func TestNeverMovesOnAfterInvalidInput(t *testing.T) {
	f := newFake(t, map[string]outcome{"claude-code": {refuse: http.StatusBadRequest, code: uhp.CodeInvalidInput}})
	res, err := Run(t.Context(), f.client().Create, three, task(), "job-1")
	if res != nil {
		t.Fatalf("Run answered %+v; invalid input is wrong everywhere", res)
	}
	if e, ok := uhp.AsError(err); !ok || e.Code != uhp.CodeInvalidInput {
		t.Fatalf("err = %v, want the invalid_input refusal", err)
	}
	var fe *Error
	if !errors.As(err, &fe) || len(fe.Attempts) != 1 {
		t.Fatalf("err = %#v, want a failover.Error with one attempt", err)
	}
	if got := f.harnessesAsked(); len(got) != 1 {
		t.Errorf("asked %v; nothing after the first harness should have been tried", got)
	}
}

// A task that ran and failed for its own reasons is an answer. Sending it to
// the next harness would be running it again, which is the caller's call.
func TestAFailureOffTheListIsTheAnswer(t *testing.T) {
	f := newFake(t, map[string]outcome{"claude-code": {end: uhp.StatusFailed, code: uhp.CodeHarnessError}})
	res, err := Run(t.Context(), f.client().Create, three, task(), "job-1")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Target.Harness != "claude-code" || res.Response.Status != uhp.StatusFailed {
		t.Fatalf("answered by %s with %s, want claude-code's failure", res.Target, res.Response.Status)
	}
	if got := f.harnessesAsked(); len(got) != 1 {
		t.Errorf("asked %v, want claude-code alone", got)
	}
}

func TestAnIncompleteOrCancelledTaskIsTheAnswer(t *testing.T) {
	for _, end := range []uhp.ResponseStatus{uhp.StatusIncomplete, uhp.StatusCancelled} {
		f := newFake(t, map[string]outcome{"claude-code": {end: end}})
		res, err := Run(t.Context(), f.client().Create, three, task(), "job-1")
		if err != nil || res.Target.Harness != "claude-code" || res.Response.Status != end {
			t.Errorf("%s: got %+v, %v; want claude-code's %s task", end, res, err, end)
		}
	}
}

func TestEveryTargetRefusingIsAnErrorNamingEachOne(t *testing.T) {
	f := newFake(t, map[string]outcome{
		"claude-code": {refuse: http.StatusBadGateway, code: uhp.CodeHarnessUnavailable},
		"codex":       {refuse: http.StatusUnprocessableEntity, code: uhp.CodeModelUnavailable},
		"pi":          {end: uhp.StatusFailed, code: uhp.CodeTimeout},
	})
	_, err := Run(t.Context(), f.client().Create, three, task(), "job-1")
	var fe *Error
	if !errors.As(err, &fe) || len(fe.Attempts) != 3 {
		t.Fatalf("err = %v, want a failover.Error with three attempts", err)
	}
	msg := err.Error()
	for _, want := range []string{"no harness could take the task", "claude-code (opus): harness_unavailable",
		"codex: model_unavailable", "pi: timeout"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not say %q", msg, want)
		}
	}
	if e, ok := uhp.AsError(err); !ok || e.Code != uhp.CodeTimeout {
		t.Errorf("AsError = %v, want the last attempt's timeout", e)
	}
}

// A connection that breaks may have left the task running. Trying the next
// harness could pay for the same work twice, so the run stops there.
func TestABrokenConnectionEndsTheRun(t *testing.T) {
	f := newFake(t, map[string]outcome{"claude-code": {hangUp: true}})
	res, err := Run(t.Context(), f.client().Create, three, task(), "job-1")
	if res != nil || err == nil {
		t.Fatalf("Run = %+v, %v; want an error", res, err)
	}
	if MovesOn(err) {
		t.Errorf("a broken connection counts as a failure to move on from: %v", err)
	}
	if got := f.harnessesAsked(); len(got) != 1 {
		t.Errorf("asked %v, want claude-code alone", got)
	}
}

func TestACancelledContextEndsTheRun(t *testing.T) {
	f := newFake(t, map[string]outcome{"claude-code": {refuse: http.StatusBadGateway, code: uhp.CodeHarnessUnavailable}})
	ctx, cancel := context.WithCancel(t.Context())
	f.onSend = func(string) { cancel() }

	_, err := Run(ctx, f.client().Create, three, task(), "job-1")
	if err == nil {
		t.Fatal("Run answered after its context was cancelled")
	}
	if got := f.harnessesAsked(); len(got) != 1 {
		t.Errorf("asked %v; a cancelled run should not try the next harness", got)
	}
}

func TestEachTargetGetsItsOwnKeyModelAndHarness(t *testing.T) {
	f := newFake(t, map[string]outcome{
		"claude-code": {refuse: http.StatusBadGateway, code: uhp.CodeHarnessUnavailable},
		"codex":       {refuse: http.StatusBadGateway, code: uhp.CodeHarnessUnavailable},
	})
	req := task()
	req.Model = "a model no target asked for"
	req.Metadata = map[string]any{"ticket": "T-7"}
	if _, err := Run(t.Context(), f.client().Create, three, req, "job-1"); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := f.requests()
	if len(got) != 3 {
		t.Fatalf("%d requests, want 3", len(got))
	}
	keys := map[string]bool{}
	for i, s := range got {
		want := three[i]
		if s.harness != want.Harness || s.model != want.Model {
			t.Errorf("request %d went to %s (%q), want %s", i, s.harness, s.model, want)
		}
		if s.metadata["ticket"] != "T-7" {
			t.Errorf("request %d lost the caller's metadata: %v", i, s.metadata)
		}
		if s.key != KeyFor("job-1", want) || !strings.HasPrefix(s.key, "job-1/") {
			t.Errorf("request %d carried key %q, want %q", i, s.key, KeyFor("job-1", want))
		}
		keys[s.key] = true
	}
	if len(keys) != 3 {
		t.Errorf("keys %v are not one per target", keys)
	}
	if len(req.Metadata) != 1 {
		t.Errorf("Run wrote into the caller's metadata: %v", req.Metadata)
	}
}

// The keys are derived, not drawn, so running the same job again collects
// the tasks it already has instead of starting new ones.
func TestARunRepeatedUnderTheSameKeyGetsTheSameTask(t *testing.T) {
	f := newFake(t, map[string]outcome{"claude-code": {end: uhp.StatusFailed, code: uhp.CodeTimeout}})
	first, err := Run(t.Context(), f.client().Create, three, task(), "job-1")
	if err != nil {
		t.Fatalf("first Run: %v", err)
	}
	again, err := Run(t.Context(), f.client().Create, three, task(), "job-1")
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if first.Response.ID != again.Response.ID {
		t.Errorf("the second run got %s, want %s again", again.Response.ID, first.Response.ID)
	}
	if f.n != 2 {
		t.Errorf("the server started %d tasks, want 2: claude-code's failure and codex's answer, once each", f.n)
	}
}

func TestNoKeyMeansNoKey(t *testing.T) {
	f := newFake(t, nil)
	if _, err := Run(t.Context(), f.client().Create, three[:1], task(), ""); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if k := f.requests()[0].key; k != "" {
		t.Errorf("sent key %q, want none", k)
	}
}

func TestNoTargetsIsAnError(t *testing.T) {
	if _, err := Run(t.Context(), newFake(t, nil).client().Create, nil, task(), "job-1"); err == nil {
		t.Error("Run with no targets succeeded")
	}
}
