package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

// fakeUHP is a UHP server with a script: each POST /v1/responses takes the
// next reply, which streams some text, maybe some tool calls, and ends —
// completed, on a question, or refused before it starts.
type fakeUHP struct {
	t   *testing.T
	srv *httptest.Server

	mu          sync.Mutex
	caps        uhp.Capabilities
	harnessCaps []string
	replies     []fakeReply
	posts       []fakePost
	responses   map[string]*uhp.Response
	uploads     []string
	cancelled   map[string]chan struct{}
	n           int

	// hangUps is how many of the next task starts are cut off before the
	// server takes them, as a connection that breaks on the way would be.
	hangUps int
	// emptyStreams is how many of the next ones open a stream that ends
	// before it names a task.
	emptyStreams int
	// stalls is how many of the next ones never answer at all, until the
	// client gives up on them.
	stalls int
	// sessionCancels is every session a client cancelled.
	sessionCancels []string
}

// fakeReply is how one task goes.
type fakeReply struct {
	refuse     *uhp.Error // refused before it starts, with this error
	httpStatus int        // the refusal's status

	text  string          // the agent's words, streamed in two fragments
	calls []string        // tool calls, by name, streamed as function_call items
	ask   *uhp.OutputItem // end on this question
	fail  string          // end failed, with this message
	usage *uhp.Usage

	block bool // run until cancelled
	drop  bool // name the task, then drop the connection; it ends as scripted
}

type fakePost struct {
	key  string
	body map[string]any
}

func newFake(t *testing.T, replies ...fakeReply) *fakeUHP {
	t.Helper()
	f := &fakeUHP{
		t:           t,
		caps:        uhp.Capabilities{Streaming: true, Sessions: true, Cancellation: true, Idempotency: true, InputRequests: true, FilesInput: true, FilesOutput: true},
		harnessCaps: []string{"streaming", "sessions", "cancellation", "input_requests"},
		replies:     replies,
		responses:   map[string]*uhp.Response{},
		cancelled:   map[string]chan struct{}{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/uhp", f.discovery)
	mux.HandleFunc("GET /v1/harnesses/{id}", f.harness)
	mux.HandleFunc("POST /v1/files", f.upload)
	mux.HandleFunc("POST /v1/responses", f.create)
	mux.HandleFunc("GET /v1/responses/{id}", f.get)
	mux.HandleFunc("POST /v1/responses/{id}/cancel", f.cancel)
	mux.HandleFunc("POST /v1/sessions/{id}/cancel", f.cancelSession)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeUHP) env(name string) string {
	switch name {
	case "UHP_BASE_URL":
		return f.srv.URL
	case "UHP_API_KEY":
		return "test-key"
	}
	return ""
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeUHP) discovery(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	writeJSON(w, 200, uhp.Discovery{Object: "uhp.discovery", Protocol: "uhp", Versions: []string{uhp.Version},
		DefaultVersion: uhp.Version, ConformanceClass: "core", Capabilities: f.caps})
}

func (f *fakeUHP) harness(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.PathValue("id") == "missing" {
		writeJSON(w, 404, map[string]any{"error": uhp.Error{Type: uhp.ErrorTypeInvalidRequest, Code: uhp.CodeHarnessNotFound, Message: "no such harness"}})
		return
	}
	writeJSON(w, 200, map[string]any{"id": r.PathValue("id"), "object": "harness", "capabilities": f.harnessCaps})
}

func (f *fakeUHP) upload(w http.ResponseWriter, r *http.Request) {
	file, header, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, 400, map[string]any{"error": uhp.Error{Code: uhp.CodeInvalidInput}})
		return
	}
	defer func() { _ = file.Close() }()
	data, _ := io.ReadAll(file)
	f.mu.Lock()
	defer f.mu.Unlock()
	id := fmt.Sprintf("file_%d", len(f.uploads)+1)
	f.uploads = append(f.uploads, header.Filename+"="+string(data))
	writeJSON(w, 200, uhp.File{ID: id, Object: "file", Filename: header.Filename, Bytes: int64(len(data))})
}

func (f *fakeUHP) create(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)

	f.mu.Lock()
	f.posts = append(f.posts, fakePost{key: r.Header.Get("Idempotency-Key"), body: body})
	if f.hangUps > 0 {
		f.hangUps--
		f.mu.Unlock()
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
		return
	}
	if f.stalls > 0 {
		f.stalls--
		f.mu.Unlock()
		<-r.Context().Done()
		return
	}
	if f.emptyStreams > 0 {
		f.emptyStreams--
		f.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		return
	}
	if len(f.replies) == 0 {
		f.mu.Unlock()
		f.t.Errorf("an unscripted task was started: %s", raw)
		writeJSON(w, 500, map[string]any{"error": uhp.Error{Type: uhp.ErrorTypeServerError, Code: "server_error"}})
		return
	}
	reply := f.replies[0]
	f.replies = f.replies[1:]
	if reply.refuse != nil {
		f.mu.Unlock()
		writeJSON(w, reply.httpStatus, map[string]any{"error": reply.refuse})
		return
	}
	f.n++
	id := fmt.Sprintf("resp_%d", f.n)
	session := "sess_1"
	var prev *string
	if p, ok := body["previous_response_id"].(string); ok {
		prev = &p
		if before := f.responses[p]; before != nil {
			session, _ = before.Metadata["session_id"].(string)
		}
	}
	harness, _ := body["metadata"].(map[string]any)["harness_id"].(string)
	resp := &uhp.Response{
		ID: id, Object: "response", Status: uhp.StatusInProgress, Model: "m1", PreviousResponseID: prev,
		Output: []uhp.OutputItem{}, Metadata: map[string]any{"session_id": session, "harness_id": harness},
	}
	final := finish(*resp, reply)
	stop := make(chan struct{})
	f.cancelled[id] = stop
	f.responses[id] = resp
	if !reply.block {
		f.responses[id] = &final
	}
	f.mu.Unlock()

	stream, _ := body["stream"].(bool)
	if !stream {
		writeJSON(w, 200, final)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(200)
	seq := 0
	emit := func(ev uhp.Event) {
		ev.SequenceNumber = seq
		data, _ := json.Marshal(ev)
		_, _ = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", seq, ev.Type, data)
		w.(http.Flusher).Flush()
		seq++
	}
	created := *resp
	emit(uhp.Event{Type: uhp.EventResponseCreated, Response: &created})
	if reply.drop {
		return
	}
	text := messageOf(reply)
	if text != "" {
		half := len(text) / 2
		emit(uhp.Event{Type: uhp.EventOutputTextDelta, ItemID: "msg_" + id, Delta: text[:half]})
		emit(uhp.Event{Type: uhp.EventOutputTextDelta, ItemID: "msg_" + id, Delta: text[half:]})
	}
	for i, name := range reply.calls {
		item := uhp.OutputItem{ID: fmt.Sprintf("fc_%d", i), Type: "function_call", Name: name, Arguments: "{}"}
		emit(uhp.Event{Type: uhp.EventOutputItemDone, Item: &item})
	}
	if reply.block {
		select {
		case <-stop:
		case <-r.Context().Done():
			return
		}
		f.mu.Lock()
		final = *f.responses[id]
		f.mu.Unlock()
		emit(uhp.Event{Type: uhp.EventResponseFailed, Response: &final})
		return
	}
	switch final.Status {
	case uhp.StatusCompleted:
		emit(uhp.Event{Type: uhp.EventResponseCompleted, Response: &final})
	case uhp.StatusIncomplete:
		emit(uhp.Event{Type: uhp.EventResponseIncomplete, Response: &final})
	default:
		emit(uhp.Event{Type: uhp.EventResponseFailed, Response: &final})
	}
}

// messageOf is the reply's message text: its words, then the question as
// prose, the way §3.2 has a server put it there.
func messageOf(reply fakeReply) string {
	text := reply.text
	if reply.ask != nil {
		text += "\n\n" + reply.ask.Prompt
		for _, o := range reply.ask.Options {
			text += fmt.Sprintf("\n- %s (%s)", o.Label, o.ID)
		}
	}
	return text
}

// finish is how a reply's task ends.
func finish(resp uhp.Response, reply fakeReply) uhp.Response {
	resp.Usage = reply.usage
	if text := messageOf(reply); text != "" {
		resp.Output = append(resp.Output, uhp.OutputItem{ID: "msg_" + resp.ID, Type: "message", Role: "assistant",
			Status: "completed", Content: []uhp.ContentPart{{Type: "output_text", Text: text}}})
	}
	switch {
	case reply.ask != nil:
		resp.Status = uhp.StatusIncomplete
		resp.IncompleteDetails = map[string]any{"reason": uhp.ReasonInputRequired}
		resp.Output = append(resp.Output, *reply.ask)
	case reply.fail != "":
		resp.Status = uhp.StatusFailed
		resp.Error = &uhp.Error{Type: uhp.ErrorTypeHarness, Code: uhp.CodeHarnessError, Message: reply.fail}
	default:
		resp.Status = uhp.StatusCompleted
	}
	return resp
}

func (f *fakeUHP) get(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	resp, ok := f.responses[r.PathValue("id")]
	if !ok {
		writeJSON(w, 404, map[string]any{"error": uhp.Error{Type: uhp.ErrorTypeInvalidRequest, Code: uhp.CodeResponseNotFound, Message: "no such response"}})
		return
	}
	writeJSON(w, 200, resp)
}

func (f *fakeUHP) cancel(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := r.PathValue("id")
	resp, ok := f.responses[id]
	if !ok {
		writeJSON(w, 404, map[string]any{"error": uhp.Error{Code: uhp.CodeResponseNotFound}})
		return
	}
	if resp.Status == uhp.StatusInProgress {
		done := *resp
		done.Status = uhp.StatusCancelled
		f.responses[id] = &done
		close(f.cancelled[id])
	}
	writeJSON(w, 200, f.responses[id])
}

func (f *fakeUHP) cancelSession(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessionCancels = append(f.sessionCancels, r.PathValue("id"))
	writeJSON(w, 200, map[string]any{"id": r.PathValue("id"), "object": "session", "status": "cancelled"})
}

// store puts a response on the server, as an earlier run would have left it.
func (f *fakeUHP) store(resp *uhp.Response) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.responses[resp.ID] = resp
	f.cancelled[resp.ID] = make(chan struct{})
}

func (f *fakeUHP) postsSoFar() []fakePost {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakePost(nil), f.posts...)
}

// result is one run of the program.
type result struct {
	code      int
	out, note string
}

// runGate runs the program against the fake with the given stdin, as run()
// does, but with a gate that polls quickly.
func runGate(ctx context.Context, t *testing.T, f *fakeUHP, stdin io.Reader, args ...string) result {
	t.Helper()
	var out, note syncBuffer
	cfg, err := parseFlags(args, &note, f.env)
	if err != nil {
		t.Fatalf("parseFlags(%v): %v", args, err)
	}
	client := uhp.NewClient(cfg.baseURL, cfg.apiKey)
	client.RetryBase = time.Millisecond
	caps, err := preflight(ctx, client, cfg, &note)
	if err != nil {
		return result{code: exitSetup, note: note.String() + err.Error()}
	}
	a, err := openAudit(cfg.logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.close() }()
	g := newGate(client, cfg, caps, stdin, &out, &note, a)
	g.pollEvery = 5 * time.Millisecond
	g.stopWait = 2 * time.Second
	code := g.run(ctx)
	return result{code: code, out: out.String(), note: note.String()}
}

// syncBuffer is a buffer the program and a test can share across goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func confirmQuestion(id string) *uhp.OutputItem {
	return &uhp.OutputItem{ID: id, Type: "input_request", Status: "completed", Kind: "confirm",
		Prompt:  "Delete old-1.log, old-2.log and old-3.log?",
		Options: []uhp.InputRequestOption{{ID: "yes", Label: "Yes"}, {ID: "no", Label: "No"}}}
}

// answerOf is the input_response item a turn sent, or nil.
func answerOf(p fakePost) map[string]any {
	items, _ := p.body["input"].([]any)
	for _, it := range items {
		if m, ok := it.(map[string]any); ok && m["type"] == "input_response" {
			return m
		}
	}
	return nil
}
