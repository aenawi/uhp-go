package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aenawi/uhp-go/uhp"
)

// fakeServer is a UHP server small enough to read in one sitting. It answers
// the endpoints agent-column calls, and keeps the one rule the checkpoint
// leans on: a key it has seen gets the first request's task back, never a
// second task. A refused request leaves its key free, as uhpd's does.
type fakeServer struct {
	t   *testing.T
	srv *httptest.Server

	mu sync.Mutex
	// behave decides what a new task does, from its input. It is called with
	// mu held, so a test's closure can count calls without a lock of its own.
	behave func(input string) fakeTask
	caps   uhp.Capabilities

	tasks   map[string]*fakeRun // by response id
	byKey   map[string]*fakeRun // by Idempotency-Key
	posts   []string            // the key of every POST /v1/responses
	reqs    []uhp.CreateResponseRequest
	gets    int      // reads of GET /v1/responses/{id}
	cancels []string // ids POSTed to .../cancel
	n       int
}

// fakeTask is what one task does.
type fakeTask struct {
	answer string
	end    uhp.ResponseStatus // how it ends; completed when empty
	reason string             // incomplete_details.reason, for an incomplete end
	block  bool               // runs until it is cancelled or released
	drop   bool               // its stream stops after the first event
	files  []fakeFile
	refuse *fakeRefusal // refused before it starts
}

type fakeFile struct{ name, content string }

type fakeRefusal struct {
	status int
	code   string
	typ    string
}

type fakeRun struct {
	task fakeTask
	resp uhp.Response
	done chan struct{}
}

var (
	unavailable  = &fakeRefusal{http.StatusServiceUnavailable, uhp.CodeHarnessUnavailable, uhp.ErrorTypeServerError}
	badInput     = &fakeRefusal{http.StatusBadRequest, uhp.CodeInvalidInput, uhp.ErrorTypeInvalidRequest}
	quotaSpent   = &fakeRefusal{http.StatusTooManyRequests, uhp.CodeQuotaExhausted, uhp.ErrorTypeRateLimit}
	tooBig       = &fakeRefusal{http.StatusRequestEntityTooLarge, uhp.CodeFileTooLarge, uhp.ErrorTypeInvalidRequest}
	answerEchoes = func(input string) fakeTask { return fakeTask{answer: "re: " + input} }
)

func newFake(t *testing.T, behave func(string) fakeTask) *fakeServer {
	t.Helper()
	f := &fakeServer{
		t:      t,
		behave: behave,
		caps: uhp.Capabilities{
			Streaming: true, Sessions: true, Cancellation: true, Idempotency: true, FilesOutput: true,
		},
		tasks: make(map[string]*fakeRun),
		byKey: make(map[string]*fakeRun),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/uhp", f.discover)
	mux.HandleFunc("GET /v1/harnesses", f.harnesses)
	mux.HandleFunc("GET /v1/harnesses/{id}", f.harness)
	mux.HandleFunc("POST /v1/responses", f.create)
	mux.HandleFunc("GET /v1/responses/{id}", f.get)
	mux.HandleFunc("POST /v1/responses/{id}/cancel", f.cancel)
	mux.HandleFunc("GET /v1/sessions/{id}/files", f.files)
	mux.HandleFunc("GET /v1/containers/{cid}/files/{fid}/content", f.content)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeServer) discover(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	writeJSON(w, http.StatusOK, uhp.Discovery{
		Object: "uhp.discovery", Protocol: "uhp",
		Versions: []string{uhp.Version}, DefaultVersion: uhp.Version,
		ConformanceClass: "core", Capabilities: f.caps,
	})
}

var fakeHarness = uhp.Harness{ID: "fake", Object: "harness", Name: "Fake", Base: "fake"}

func (f *fakeServer) harnesses(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "harnesses": []uhp.Harness{fakeHarness}})
}

func (f *fakeServer) harness(w http.ResponseWriter, r *http.Request) {
	if r.PathValue("id") != fakeHarness.ID {
		writeFault(w, &fakeRefusal{http.StatusNotFound, uhp.CodeHarnessNotFound, uhp.ErrorTypeInvalidRequest})
		return
	}
	writeJSON(w, http.StatusOK, fakeHarness)
}

func (f *fakeServer) create(w http.ResponseWriter, r *http.Request) {
	var req uhp.CreateResponseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeFault(w, badInput)
		return
	}
	if !req.Stream {
		f.t.Errorf("agent-column sent a task without stream: true")
	}
	key := r.Header.Get("Idempotency-Key")
	input, _ := req.Input.(string)

	f.mu.Lock()
	f.posts = append(f.posts, key)
	f.reqs = append(f.reqs, req)
	run, seen := f.byKey[key]
	if !seen {
		task := f.behave(input)
		if task.refuse != nil {
			f.mu.Unlock()
			writeFault(w, task.refuse)
			return
		}
		run = f.start(task)
		if key != "" {
			f.byKey[key] = run
		}
	}
	first := run.resp
	first.Status = uhp.StatusInProgress
	f.mu.Unlock()

	// A repeat of a key gets the original's stream from its first event,
	// which is what uhpd does and what lets a retry learn the task's id.
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	sse(w, 0, uhp.EventResponseCreated, first)
	if run.task.drop {
		return
	}
	select {
	case <-run.done:
	case <-r.Context().Done():
		return
	}
	f.mu.Lock()
	last := run.resp
	f.mu.Unlock()
	kind := uhp.EventResponseCompleted
	switch last.Status {
	case uhp.StatusIncomplete:
		kind = uhp.EventResponseIncomplete
	case uhp.StatusFailed, uhp.StatusCancelled:
		kind = uhp.EventResponseFailed
	}
	sse(w, 1, kind, last)
}

// start makes a task. The caller holds mu.
func (f *fakeServer) start(task fakeTask) *fakeRun {
	f.n++
	run := &fakeRun{
		task: task,
		done: make(chan struct{}),
		resp: uhp.Response{
			ID: fmt.Sprintf("resp_%d", f.n), Object: "response", Status: uhp.StatusInProgress,
			Model: "fake-model", Output: []uhp.OutputItem{},
			Metadata: map[string]any{"session_id": fmt.Sprintf("sess_%d", f.n)},
		},
	}
	f.tasks[run.resp.ID] = run
	if !task.block {
		end := task.end
		if end == "" {
			end = uhp.StatusCompleted
		}
		f.finish(run, end)
	}
	return run
}

// finish ends a task, once. The caller holds mu.
func (f *fakeServer) finish(run *fakeRun, end uhp.ResponseStatus) {
	select {
	case <-run.done:
		return
	default:
	}
	run.resp.Status = end
	// Text whatever the ending, because a task that stops short can still
	// have said something, and agent-column must not take it for an answer.
	if run.task.answer != "" {
		run.resp.Output = []uhp.OutputItem{{
			ID: "msg_" + run.resp.ID, Type: "message", Role: "assistant",
			Content: []uhp.ContentPart{{Type: "output_text", Text: run.task.answer}},
		}}
	}
	switch end {
	case uhp.StatusIncomplete:
		run.resp.IncompleteDetails = map[string]any{"reason": run.task.reason}
	case uhp.StatusFailed:
		run.resp.Error = &uhp.Error{Type: uhp.ErrorTypeHarness, Code: uhp.CodeHarnessError, Message: "the agent fell over"}
	}
	run.resp.Usage = &uhp.Usage{InputTokens: 100, OutputTokens: 5, TotalTokens: 105}
	close(run.done)
}

// release lets every blocked task complete, as if the agents finished while
// nobody was watching.
func (f *fakeServer) release() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, run := range f.tasks {
		f.finish(run, uhp.StatusCompleted)
	}
}

func (f *fakeServer) get(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets++
	run, ok := f.tasks[r.PathValue("id")]
	if !ok {
		writeFault(w, &fakeRefusal{http.StatusNotFound, uhp.CodeResponseNotFound, uhp.ErrorTypeInvalidRequest})
		return
	}
	writeJSON(w, http.StatusOK, run.resp)
}

func (f *fakeServer) cancel(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := r.PathValue("id")
	f.cancels = append(f.cancels, id)
	run, ok := f.tasks[id]
	if !ok {
		writeFault(w, &fakeRefusal{http.StatusNotFound, uhp.CodeResponseNotFound, uhp.ErrorTypeInvalidRequest})
		return
	}
	f.finish(run, uhp.StatusCancelled)
	writeJSON(w, http.StatusOK, run.resp)
}

func (f *fakeServer) files(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	session := r.PathValue("id")
	out := []uhp.File{}
	for _, run := range f.tasks {
		if run.resp.Metadata["session_id"] != session {
			continue
		}
		for i, file := range run.task.files {
			out = append(out, uhp.File{
				ID: fmt.Sprintf("file_%d", i), Object: "file", ContainerID: "cntr_" + session,
				Filename: file.name, Bytes: int64(len(file.content)),
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": out})
}

func (f *fakeServer) content(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	session := strings.TrimPrefix(r.PathValue("cid"), "cntr_")
	for _, run := range f.tasks {
		if run.resp.Metadata["session_id"] != session {
			continue
		}
		for i, file := range run.task.files {
			if r.PathValue("fid") == fmt.Sprintf("file_%d", i) {
				_, _ = w.Write([]byte(file.content))
				return
			}
		}
	}
	writeFault(w, &fakeRefusal{http.StatusNotFound, uhp.CodeFileNotFound, uhp.ErrorTypeInvalidRequest})
}

// Accessors, each under the lock.

func (f *fakeServer) postKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.posts...)
}

func (f *fakeServer) lastRequest() uhp.CreateResponseRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reqs[len(f.reqs)-1]
}

func (f *fakeServer) taskCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.tasks)
}

func (f *fakeServer) getCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gets
}

func (f *fakeServer) cancelled() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cancels...)
}

func sse(w http.ResponseWriter, seq int, kind string, resp uhp.Response) {
	data, _ := json.Marshal(uhp.Event{Type: kind, SequenceNumber: seq, Response: &resp})
	_, _ = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", seq, kind, data)
	w.(http.Flusher).Flush()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeFault(w http.ResponseWriter, r *fakeRefusal) {
	writeJSON(w, r.status, uhp.ErrorEnvelope{Error: uhp.Error{
		Type: r.typ, Code: r.code, Message: "the fake says " + r.code,
	}})
}
