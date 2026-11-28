package uhp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// stubServer is a UHP server that answers whatever a test tells it to. It is
// deliberately not this repository's server: what these tests check is that the
// client follows the protocol, and pointing them at the implementation next
// door would let both halves drift together and stay green.
func stubServer(t *testing.T, h http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := NewClient(srv.URL, "test-key")
	c.RetryBase = time.Millisecond
	return c, srv
}

func TestClientSendsTheProtocolHeaders(t *testing.T) {
	var got *http.Request
	c, _ := stubServer(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(r.Context())
		w.Header().Set("UHP-Version", Version)
		_ = json.NewEncoder(w).Encode(Discovery{Object: "uhp.discovery"})
	})

	if _, err := c.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	if got.Header.Get("UHP-Version") != Version {
		t.Errorf("UHP-Version = %q, want %q", got.Header.Get("UHP-Version"), Version)
	}
	if got.Header.Get("Authorization") != "Bearer test-key" {
		t.Errorf("Authorization = %q", got.Header.Get("Authorization"))
	}
}

// Lifecycle §1: "It MUST NOT silently serve a different version." Silently is
// the operative word — a client that ignores the answer is decoding one
// version's shapes out of another's bytes and will not find out until a field
// is missing.
func TestClientRefusesAVersionItDidNotAskFor(t *testing.T) {
	c, _ := stubServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("UHP-Version", "2029-01-01")
		_ = json.NewEncoder(w).Encode(Discovery{Object: "uhp.discovery"})
	})

	_, err := c.Discover(context.Background())
	var mismatch *VersionMismatchError
	if !errors.As(err, &mismatch) {
		t.Fatalf("expected a VersionMismatchError, got %v", err)
	}
	if mismatch.Served != "2029-01-01" {
		t.Errorf("Served = %q", mismatch.Served)
	}
}

// A server that sends no version header at all is tolerated: the header is a
// MUST on the server, but a proxy that strips unknown headers is a real
// deployment, and failing every request over one is worse than proceeding.
func TestClientToleratesAMissingVersionHeader(t *testing.T) {
	c, _ := stubServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(Discovery{Object: "uhp.discovery"})
	})
	if _, err := c.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
}

func TestClientDecodesTheErrorEnvelope(t *testing.T) {
	c, _ := stubServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("UHP-Version", Version)
		w.WriteHeader(http.StatusConflict)
		param := "previous_response_id"
		_ = json.NewEncoder(w).Encode(ErrorEnvelope{Error: Error{
			Type: ErrorTypeInvalidRequest, Code: CodeSessionBusy,
			Message: "a task is already running in this session", Param: &param,
		}})
	})

	_, err := c.Get(context.Background(), "resp_x")
	e, ok := AsError(err)
	if !ok {
		t.Fatalf("expected a *uhp.Error, got %T: %v", err, err)
	}
	if e.Code != CodeSessionBusy || e.Type != ErrorTypeInvalidRequest {
		t.Errorf("error = %+v", e)
	}
	if e.Param == nil || *e.Param != "previous_response_id" {
		t.Errorf("param = %v", e.Param)
	}
}

// A proxy or load balancer that never read Errors §1 still has to produce
// something a caller can switch on, or every call site needs a second branch
// for "and sometimes it is not the envelope".
func TestClientBuildsAnErrorFromANonEnvelopeBody(t *testing.T) {
	c, _ := stubServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("<html>502 Bad Gateway</html>"))
	})
	c.MaxRetries = -1

	_, err := c.Get(context.Background(), "resp_x")
	e, ok := AsError(err)
	if !ok {
		t.Fatalf("expected a *uhp.Error, got %T: %v", err, err)
	}
	if e.Type != ErrorTypeServerError {
		t.Errorf("type = %q, want %s — the status is the only signal here", e.Type, ErrorTypeServerError)
	}
}

// Errors §4 makes the *class* the retry signal. A 503 is worth retrying
// whatever the server called it, which is what makes an unrecognised code safe.
func TestClientRetriesAServerError(t *testing.T) {
	var calls int32
	c, _ := stubServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("UHP-Version", Version)
		if atomic.AddInt32(&calls, 1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(ErrorEnvelope{Error: Error{
				Type: ErrorTypeServerError, Code: CodeHarnessUnavailable, Message: "no capacity",
			}})
			return
		}
		_ = json.NewEncoder(w).Encode(Response{ID: "resp_ok", Object: "response"})
	})

	resp, err := c.Get(context.Background(), "resp_ok")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if resp.ID != "resp_ok" {
		t.Errorf("id = %q", resp.ID)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Errorf("calls = %d, want 3", got)
	}
}

// `quota_exhausted` arrives as a 429, a status this would otherwise retry, and
// means the opposite of "come back shortly": Errors §4 says retrying unchanged
// will not help. Retrying it burns the caller's own budget on nothing.
func TestClientDoesNotRetryQuotaExhausted(t *testing.T) {
	var calls int32
	c, _ := stubServer(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("UHP-Version", Version)
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(ErrorEnvelope{Error: Error{
			Type: ErrorTypeRateLimit, Code: CodeQuotaExhausted, Message: "budget spent",
		}})
	})

	if _, err := c.Get(context.Background(), "resp_x"); err == nil {
		t.Fatal("expected a failure")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("calls = %d, want 1 — quota_exhausted is not worth retrying", got)
	}
}

// Errors §4: "Retries of POST /v1/responses MUST carry an Idempotency-Key."
// A client that retries one without a key runs expensive, side-effecting work a
// second time while the first attempt may still be going — so this client does
// not retry that request at all.
func TestClientDoesNotRetryATaskWithoutAnIdempotencyKey(t *testing.T) {
	var calls int32
	c, _ := stubServer(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("UHP-Version", Version)
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(ErrorEnvelope{Error: Error{
			Type: ErrorTypeServerError, Code: CodeHarnessUnavailable, Message: "no capacity",
		}})
	})

	if _, err := c.Create(context.Background(), CreateResponseRequest{Input: "hi"}, ""); err == nil {
		t.Fatal("expected a failure")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("calls = %d, want 1 — a keyless task creation must not be retried", got)
	}

	atomic.StoreInt32(&calls, 0)
	if _, err := c.Create(context.Background(), CreateResponseRequest{Input: "hi"}, "key-1"); err == nil {
		t.Fatal("expected a failure")
	}
	if got := atomic.LoadInt32(&calls); got != 4 {
		t.Errorf("calls = %d, want 4 — with a key, the same failure is retried", got)
	}
}

// A retried request has to send its body again. A *http.Request's Body is
// consumed by the first send, so replaying one without rewinding sends an empty
// body — which the server reports as invalid input, on a retry of a request
// that was fine.
func TestClientReplaysTheBodyOnARetry(t *testing.T) {
	var bodies []string
	c, _ := stubServer(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(raw))
		w.Header().Set("UHP-Version", Version)
		if len(bodies) < 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(Response{ID: "resp_ok", Object: "response"})
	})

	if _, err := c.Create(context.Background(),
		CreateResponseRequest{Input: "summarise"}, "key-1"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if len(bodies) != 2 {
		t.Fatalf("got %d requests, want 2", len(bodies))
	}
	if bodies[0] != bodies[1] {
		t.Errorf("the retry sent a different body:\n first: %s\nsecond: %s", bodies[0], bodies[1])
	}
	if !strings.Contains(bodies[1], "summarise") {
		t.Errorf("the retry sent an empty body: %q", bodies[1])
	}
}

// A base URL with a path prefix is a normal deployment, and dropping the prefix
// sends every request to the wrong place.
func TestClientPreservesABaseURLPathPrefix(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		w.Header().Set("UHP-Version", Version)
		_ = json.NewEncoder(w).Encode(Discovery{Object: "uhp.discovery"})
	}))
	defer srv.Close()

	c := NewClient(srv.URL+"/uhp/", "")
	if _, err := c.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	if path != "/uhp/v1/uhp" {
		t.Errorf("path = %q, want /uhp/v1/uhp", path)
	}
}

// The two deletions differ in target as well as in meaning, and the difference
// is the thing a client gets wrong. A session is deleted at /v1/sessions/{id},
// the path Sessions §6 names — not at the older /v1/traces/{id} alias a server
// only MAY keep — and a client that sent /v1/responses/{id} instead would
// delete one turn and believe it had disposed of the conversation.
func TestClientDeletionsTargetTheirOwnPaths(t *testing.T) {
	var method, path string
	c, _ := stubServer(t, func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		w.Header().Set("UHP-Version", Version)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "x", "deleted": true})
	})
	ctx := context.Background()

	if err := c.DeleteSession(ctx, "sess_a"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if method != http.MethodDelete || path != "/v1/sessions/sess_a" {
		t.Errorf("DeleteSession sent %s %s, want DELETE /v1/sessions/sess_a", method, path)
	}

	if err := c.Delete(ctx, "resp_a"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if method != http.MethodDelete || path != "/v1/responses/resp_a" {
		t.Errorf("Delete sent %s %s, want DELETE /v1/responses/resp_a", method, path)
	}
}

// Streaming §2: sequence numbers start at 0 and increase by exactly 1, "so a
// client can detect a dropped event rather than silently rendering a gap".
// Detecting it is worth nothing unless the client reports it.
func TestStreamReportsAGap(t *testing.T) {
	c, _ := stubServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("UHP-Version", Version)
		for _, n := range []int{0, 1, 5} {
			fmt.Fprintf(w, "data: {\"type\":\"response.output_text.delta\",\"sequence_number\":%d,\"delta\":\"x\"}\n\n", n)
		}
	})

	stream, err := c.Stream(context.Background(), CreateResponseRequest{Input: "hi"}, "key-1")
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	defer func() { _ = stream.Close() }()

	for i := 0; i < 2; i++ {
		if _, err := stream.Next(); err != nil {
			t.Fatalf("event %d: %v", i, err)
		}
	}
	_, err = stream.Next()
	var gap *GapError
	if !errors.As(err, &gap) {
		t.Fatalf("expected a GapError, got %v", err)
	}
	if gap.Expected != 2 || gap.Got != 5 {
		t.Errorf("gap = %+v, want expected 2 got 5", gap)
	}
}

// Resumption starts at the event *after* the one named, so a resume point of n
// is sent as `Last-Event-ID: n-1`. Getting this off by one either replays an
// event the client has already rendered or skips one it never saw.
func TestResumingAStreamSendsTheEventBeforeTheResumePoint(t *testing.T) {
	var lastEventID string
	c, _ := stubServer(t, func(w http.ResponseWriter, r *http.Request) {
		lastEventID = r.Header.Get("Last-Event-ID")
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("UHP-Version", Version)
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"sequence_number\":7}\n\n")
	})

	stream, err := c.StreamHarness(context.Background(), "chrn_x", 7)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	defer func() { _ = stream.Close() }()

	if lastEventID != "6" {
		t.Fatalf("Last-Event-ID = %q, want 6 — resumption starts after the id named", lastEventID)
	}
	// And the sequence check starts from the resume point rather than from
	// zero, or the first resumed event would look like a gap.
	ev, err := stream.Next()
	if err != nil {
		t.Fatalf("first resumed event: %v", err)
	}
	if !ev.IsTerminal() {
		t.Errorf("event = %+v, want the terminal event", ev)
	}
}

// A resume point of zero means "from the beginning" and must send no header:
// `Last-Event-ID: -1` is a number no server ever issued.
func TestStreamingFromZeroSendsNoResumeHeader(t *testing.T) {
	var present bool
	c, _ := stubServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, present = r.Header["Last-Event-Id"]
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("UHP-Version", Version)
	})

	stream, err := c.StreamHarness(context.Background(), "chrn_x", 0)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	_ = stream.Close()
	if present {
		t.Error("a stream from the beginning sent a Last-Event-ID")
	}
}

// A harness feed keeps a window, not a history, so one opened with no resume
// point starts at the oldest event the server still holds, which on a busy
// harness is not event zero. The stream takes its numbering from there and
// checks the rest; refusing the first event would make the feed unusable
// exactly when it is busiest, and every reconnection from zero would be refused
// the same way. A task's stream and a resumed feed are still held to their
// starting number.
func TestAFreshFeedStartsWhereTheServerWindowDoes(t *testing.T) {
	serve := func(seqs ...int) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("UHP-Version", Version)
			for _, n := range seqs {
				fmt.Fprintf(w, "id: %d\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":%d,\"delta\":\"x\"}\n\n", n, n)
			}
		}
	}

	c, _ := stubServer(t, serve(512, 513, 515))
	feed, err := c.StreamHarness(context.Background(), "chrn_x", 0)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	for _, want := range []int{512, 513} {
		ev, err := feed.Next()
		if err != nil || ev.SequenceNumber != want {
			t.Fatalf("event %d: %+v, %v", want, ev, err)
		}
	}
	var gap *GapError
	if _, err := feed.Next(); !errors.As(err, &gap) || gap.Expected != 514 {
		t.Errorf("after 513 came 515: err = %v, want a gap expecting 514", err)
	}
	if feed.ResumeFrom() != 514 {
		t.Errorf("ResumeFrom = %d, want 514", feed.ResumeFrom())
	}
	_ = feed.Close()

	c, _ = stubServer(t, serve(7))
	resumed, err := c.StreamHarness(context.Background(), "chrn_x", 5)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if _, err := resumed.Next(); !errors.As(err, &gap) || gap.Expected != 5 {
		t.Errorf("a feed resumed from 5 began at 7: err = %v, want a gap expecting 5", err)
	}
	_ = resumed.Close()

	c, _ = stubServer(t, serve(3))
	task, err := c.Stream(context.Background(), CreateResponseRequest{Input: "hi"}, "key-1")
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if _, err := task.Next(); !errors.As(err, &gap) || gap.Expected != 0 {
		t.Errorf("a task's stream began at 3: err = %v, want a gap expecting 0", err)
	}
	_ = task.Close()
}

// A harness feed carries every task on a harness at once, and a delta names an
// item rather than a response, so a server that wants its feed to be readable
// adds the task's ids to each event. [Event] has no field for them, so NextInto
// has to hand back both halves: the protocol event, sequence-checked and with
// its type repaired as Next would, and the frame decoded into the caller's type.
func TestNextIntoKeepsAnEventsExtensions(t *testing.T) {
	c, _ := stubServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("UHP-Version", Version)
		fmt.Fprint(w, "id: 0\nevent: response.output_text.delta\n"+
			"data: {\"type\":\"response.output_text.delta\",\"sequence_number\":0,\"delta\":\"hi\",\"response_id\":\"resp_a\",\"session_id\":\"sess_a\"}\n\n")
		// No `type` in the payload: Next repairs it from the event line, and
		// the extension type sees the frame as it arrived.
		fmt.Fprint(w, "id: 1\nevent: response.output_text.delta\n"+
			"data: {\"sequence_number\":1,\"delta\":\"yo\",\"response_id\":\"resp_b\"}\n\n")
		// An event whose extension field is the wrong shape for the caller's
		// type: the event still arrives, and so does the error.
		fmt.Fprint(w, "id: 2\nevent: response.output_text.delta\n"+
			"data: {\"type\":\"response.output_text.delta\",\"sequence_number\":2,\"response_id\":7}\n\n")
		fmt.Fprint(w, "id: 3\nevent: response.output_text.delta\n"+
			"data: {\"type\":\"response.output_text.delta\",\"sequence_number\":3,\"response_id\":\"resp_a\"}\n\n")
	})

	type feedEvent struct {
		Event
		ResponseID string `json:"response_id"`
		SessionID  string `json:"session_id"`
	}
	stream, err := c.StreamHarness(context.Background(), "chrn_x", 0)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	defer func() { _ = stream.Close() }()

	var first feedEvent
	ev, err := stream.NextInto(&first)
	if err != nil {
		t.Fatalf("event 0: %v", err)
	}
	if ev.Type != EventOutputTextDelta || ev.Delta != "hi" || ev.SequenceNumber != 0 {
		t.Errorf("event 0 = %+v", ev)
	}
	if first.ResponseID != "resp_a" || first.SessionID != "sess_a" || first.Delta != "hi" {
		t.Errorf("extension 0 = %+v, want resp_a in sess_a saying hi", first)
	}

	var second feedEvent
	ev, err = stream.NextInto(&second)
	if err != nil {
		t.Fatalf("event 1: %v", err)
	}
	if ev.Type != EventOutputTextDelta {
		t.Errorf("event 1 type = %q; Next fills an absent type from the event line", ev.Type)
	}
	if second.ResponseID != "resp_b" || second.Type != "" {
		t.Errorf("extension 1 = %+v, want resp_b decoded from the frame as sent", second)
	}

	var third feedEvent
	ev, err = stream.NextInto(&third)
	var frame *FrameError
	if !errors.As(err, &frame) {
		t.Fatalf("event 2: err = %v, want a FrameError", err)
	}
	if ev.SequenceNumber != 2 {
		t.Errorf("event 2 = %+v; the protocol half still arrives", ev)
	}

	// And the stream moved past it, so the next event is not a gap.
	var fourth feedEvent
	if _, err := stream.NextInto(&fourth); err != nil || fourth.ResponseID != "resp_a" {
		t.Fatalf("event 3: %+v, %v", fourth, err)
	}
	if _, err := stream.NextInto(&fourth); !errors.Is(err, io.EOF) {
		t.Errorf("after the last event: %v, want io.EOF", err)
	}
}

// Every object in the schema is `additionalProperties: true`, so a server is
// entitled to extend the harness object and this repository's does — with
// `status`, `models` and `capabilities`, which is how a client learns whether a
// harness is reachable at all. [Harness] has no field for any of them, and a
// decoder drops what it cannot land, so a client that only ever sees the
// protocol type cannot ask the question.
//
// These two methods are the way out of that, and what they must preserve is
// both halves at once: the protocol fields, decoded exactly as [Client.GetHarness]
// would decode them, and whatever the server sent alongside.
func TestClientDecodesAHarnessIntoAnExtendedType(t *testing.T) {
	const body = `{"id":"chrn_x","object":"harness","name":"X","base":"echo",
		"status":"ready","models":["m-1","m-2"],"capabilities":["streaming"]}`
	c, _ := stubServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("UHP-Version", Version)
		if r.URL.Path == "/v1/harnesses" {
			fmt.Fprintf(w, `{"object":"list","harnesses":[%s]}`, body)
			return
		}
		fmt.Fprint(w, body)
	})
	ctx := context.Background()

	// The extension type a server-aware client declares. uhpgo.Harness is one
	// of these; this package cannot import it, and does not need to — the
	// method's contract is about any type, not that one.
	type extended struct {
		Harness
		Models       []string `json:"models"`
		Capabilities []string `json:"capabilities"`
		Status       string   `json:"status"`
	}

	var one extended
	if err := c.GetHarnessInto(ctx, "chrn_x", &one); err != nil {
		t.Fatalf("GetHarnessInto: %v", err)
	}
	if one.ID != "chrn_x" || one.Base != "echo" {
		t.Errorf("the protocol half came back as %+v", one.Harness)
	}
	if one.Status != "ready" || len(one.Models) != 2 || len(one.Capabilities) != 1 {
		t.Errorf("the extensions came back as status=%q models=%v capabilities=%v",
			one.Status, one.Models, one.Capabilities)
	}

	var all []extended
	if err := c.ListHarnessesInto(ctx, &all); err != nil {
		t.Fatalf("ListHarnessesInto: %v", err)
	}
	if len(all) != 1 {
		t.Fatalf("ListHarnessesInto returned %d harnesses, want 1", len(all))
	}
	if all[0].ID != "chrn_x" || all[0].Status != "ready" || len(all[0].Models) != 2 {
		t.Errorf("listed harness = %+v", all[0])
	}
}

// An empty list is a legitimate answer, and the extended path has its own
// decode of the envelope — so it has its own way to turn one into a failure.
func TestListHarnessesIntoAcceptsAnEmptyList(t *testing.T) {
	c, _ := stubServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("UHP-Version", Version)
		fmt.Fprint(w, `{"object":"list","harnesses":[]}`)
	})

	var all []Harness
	if err := c.ListHarnessesInto(context.Background(), &all); err != nil {
		t.Fatalf("ListHarnessesInto: %v", err)
	}
	if len(all) != 0 {
		t.Errorf("harnesses = %+v, want none", all)
	}
}

// olderServer serves only 2026-08-11, as a server built before the later
// versions were published does: anything else is refused the way Lifecycle §1
// says, with the versions it does serve listed. It records each version asked
// for and each body received.
func olderServer(t *testing.T) (*Client, *[]string, *[]string) {
	t.Helper()
	var asked, bodies []string
	c, _ := stubServer(t, func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Header.Get("UHP-Version"))
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		if v := r.Header.Get("UHP-Version"); v != "" && v != "2026-08-11" {
			w.Header().Set("UHP-Version", "2026-08-11")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(ErrorEnvelope{Error: Error{
				Type: ErrorTypeInvalidRequest, Code: CodeUnsupportedProtocolVersion,
				Message: "this server cannot serve UHP version " + v,
				Detail:  map[string]any{"supported": []string{"2026-08-11"}},
			}})
			return
		}
		w.Header().Set("UHP-Version", "2026-08-11")
		_ = json.NewEncoder(w).Encode(Harness{ID: "chrn_1", Object: "harness", Name: "x", Base: "b"})
	})
	return c, &asked, &bodies
}

// A client built against 2026-10-19 keeps working against a server that has not
// heard of it. The server refuses the version and lists the ones it serves; the
// client asks once more for the newest of those it can decode, with the same
// body, and accepts the answer in that version.
func TestClientFallsBackToAnOlderVersionTheServerLists(t *testing.T) {
	c, asked, bodies := olderServer(t)

	h, err := c.CreateHarness(context.Background(), HarnessCreate{Name: "x", Base: "b"})
	if err != nil {
		t.Fatalf("create against a 2026-08-11 server: %v", err)
	}
	if h.ID != "chrn_1" {
		t.Errorf("harness = %+v", h)
	}
	if len(*asked) != 2 || (*asked)[0] != Version || (*asked)[1] != "2026-08-11" {
		t.Fatalf("versions asked = %v, want [%s 2026-08-11]", *asked, Version)
	}
	if (*bodies)[0] == "" || (*bodies)[1] != (*bodies)[0] {
		t.Errorf("bodies = %q, want the same body sent twice", *bodies)
	}
}

// A caller that named a version asked for exactly that one, and is told the
// server cannot serve it rather than quietly given another.
func TestClientWithAPinnedVersionDoesNotFallBack(t *testing.T) {
	c, asked, _ := olderServer(t)
	c.Version = "2026-10-19"

	_, err := c.CreateHarness(context.Background(), HarnessCreate{Name: "x", Base: "b"})
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Code != CodeUnsupportedProtocolVersion {
		t.Fatalf("err = %v, want unsupported_protocol_version", err)
	}
	if len(*asked) != 1 {
		t.Errorf("versions asked = %v, want one request", *asked)
	}
}

// A server that lists only versions these types cannot decode leaves nothing to
// fall back to, and the refusal is the answer — once, not in a loop.
func TestClientDoesNotFallBackToAVersionItCannotDecode(t *testing.T) {
	var requests atomic.Int32
	c, _ := stubServer(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(ErrorEnvelope{Error: Error{
			Type: ErrorTypeInvalidRequest, Code: CodeUnsupportedProtocolVersion, Message: "no",
			Detail: map[string]any{"supported": []string{"2031-01-01"}},
		}})
	})
	if _, err := c.Discover(context.Background()); err == nil {
		t.Fatal("discover succeeded against a server that serves no version this client knows")
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("requests = %d, want 1", n)
	}
}
