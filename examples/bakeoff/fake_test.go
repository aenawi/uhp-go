package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/uhp"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

// fakeServer is a UHP server small enough to read in one sitting. It answers
// what bakeoff calls, and keeps the rules bakeoff leans on: a key it has seen
// gets the first request's task back and never a second task, a refused
// request leaves its key free, and a harness's status is uhpd's.
type fakeServer struct {
	t   *testing.T
	srv *httptest.Server

	mu        sync.Mutex
	caps      uhp.Capabilities
	harnesses []*fakeHarness
	tasks     map[string]*fakeRun // by response id
	byKey     map[string]*fakeRun
	uploads   map[string]string // file id → content
	posts     []fakePost
	cancels   []string
	n         int
}

// fakeHarness is one harness, and what it does with a task.
type fakeHarness struct {
	h      uhpgo.Harness
	models []uhp.Model // none listed when nil
	// behave decides what a task does. It is called with the fake's lock
	// held, and input is the task's text, or for the judge its answers.md.
	behave func(input string) fakeTask
}

// fakeTask is what one task does.
type fakeTask struct {
	answer string
	end    uhp.ResponseStatus // completed when empty
	code   string             // a failed task's error code
	reason string             // an incomplete task's reason
	refuse *fakeRefusal       // refused before it starts
	usage  *uhp.Usage         // null when nil
	files  []string
	delay  time.Duration // before its first text
	tool   bool          // it calls a tool before it writes
	block  bool          // it runs until it is cancelled or released
	drop   bool          // its stream stops after the first event
}

type fakeRefusal struct {
	status int
	code   string
	typ    string
}

type fakePost struct {
	harness, model, key string
	req                 uhp.CreateResponseRequest
}

type fakeRun struct {
	task fakeTask
	resp uhp.Response
	done chan struct{}
}

var (
	unavailable = &fakeRefusal{http.StatusServiceUnavailable, uhp.CodeHarnessUnavailable, uhp.ErrorTypeServerError}
	noModel     = &fakeRefusal{http.StatusUnprocessableEntity, uhp.CodeModelUnavailable, uhp.ErrorTypeInvalidRequest}
	quotaSpent  = &fakeRefusal{http.StatusTooManyRequests, uhp.CodeQuotaExhausted, uhp.ErrorTypeRateLimit}
	badInput    = &fakeRefusal{http.StatusBadRequest, uhp.CodeInvalidInput, uhp.ErrorTypeInvalidRequest}
	notFound    = &fakeRefusal{http.StatusNotFound, uhp.CodeHarnessNotFound, uhp.ErrorTypeInvalidRequest}
)

func newFake(t *testing.T, hs ...*fakeHarness) *fakeServer {
	t.Helper()
	f := &fakeServer{
		t: t,
		caps: uhp.Capabilities{
			Streaming: true, Cancellation: true, Idempotency: true, FilesInput: true, FilesOutput: true,
		},
		harnesses: hs,
		tasks:     make(map[string]*fakeRun),
		byKey:     make(map[string]*fakeRun),
		uploads:   make(map[string]string),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/uhp", f.discover)
	mux.HandleFunc("GET /v1/harnesses", f.list)
	mux.HandleFunc("GET /v1/harnesses/{id}", f.harness)
	mux.HandleFunc("GET /v1/harnesses/{id}/models", f.models)
	mux.HandleFunc("POST /v1/responses", f.create)
	mux.HandleFunc("GET /v1/responses/{id}", f.get)
	mux.HandleFunc("POST /v1/responses/{id}/cancel", f.cancel)
	mux.HandleFunc("GET /v1/sessions/{id}/files", f.files)
	mux.HandleFunc("POST /v1/files", f.upload)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(func() {
		f.release()
		f.srv.Close()
	})
	return f
}

// harness makes a ready harness on a base, with the base's name as its alias,
// one default model, and the behaviour given.
func harness(base, model string, behave func(string) fakeTask) *fakeHarness {
	fh := &fakeHarness{
		h: uhpgo.Harness{
			Harness: uhp.Harness{ID: "chrn_" + base, Object: "harness", Name: strings.ToUpper(base[:1]) + base[1:], Base: base},
			Status:  uhpgo.HarnessReady,
		},
		behave: behave,
	}
	if model != "" {
		fh.models = []uhp.Model{{ID: model, Available: true, Default: true}}
		fh.h.DefaultModel = model
	}
	return fh
}

func answers(text string) func(string) fakeTask {
	return func(string) fakeTask {
		return fakeTask{answer: text, usage: &uhp.Usage{InputTokens: 1200, OutputTokens: 34}}
	}
}

func (f *fakeServer) discover(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	writeJSON(w, http.StatusOK, uhp.Discovery{
		Object: "uhp.discovery", Protocol: "uhp", Versions: []string{uhp.Version}, DefaultVersion: uhp.Version,
		ConformanceClass: "full", Capabilities: f.caps,
		Implementation: &uhp.Implementation{Name: "fake", Version: "1"},
	})
}

func (f *fakeServer) list(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	hs := make([]uhpgo.Harness, 0, len(f.harnesses))
	for _, fh := range f.harnesses {
		hs = append(hs, fh.h)
	}
	writeJSON(w, http.StatusOK, map[string]any{"harnesses": hs})
}

// find resolves an id or a base name, the way uhpd resolves an alias.
func (f *fakeServer) find(id string) *fakeHarness {
	for _, fh := range f.harnesses {
		if fh.h.ID == id || fh.h.Base == id {
			return fh
		}
	}
	return nil
}

func (f *fakeServer) harness(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fh := f.find(r.PathValue("id"))
	if fh == nil {
		writeFault(w, notFound)
		return
	}
	writeJSON(w, http.StatusOK, fh.h)
}

func (f *fakeServer) models(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fh := f.find(r.PathValue("id"))
	if fh == nil {
		writeFault(w, notFound)
		return
	}
	models := fh.models
	if models == nil {
		models = []uhp.Model{}
	}
	writeJSON(w, http.StatusOK, uhp.HarnessModels{HarnessID: fh.h.ID, Default: fh.h.DefaultModel, Models: models})
}

func (f *fakeServer) create(w http.ResponseWriter, r *http.Request) {
	var req uhp.CreateResponseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeFault(w, badInput)
		return
	}
	if !req.Stream {
		f.t.Errorf("bakeoff sent a task without stream: true")
	}
	harnessID, _ := req.Metadata["harness_id"].(string)
	key := r.Header.Get("Idempotency-Key")

	f.mu.Lock()
	f.posts = append(f.posts, fakePost{harness: harnessID, model: req.Model, key: key, req: req})
	run, seen := f.byKey[key]
	if !seen {
		fh := f.find(harnessID)
		if fh == nil {
			f.mu.Unlock()
			writeFault(w, notFound)
			return
		}
		task := fh.behave(f.inputOf(req))
		if task.refuse != nil {
			f.mu.Unlock()
			writeFault(w, task.refuse)
			return
		}
		run = f.start(task, req.Model)
		if key != "" {
			f.byKey[key] = run
		}
	}
	first := run.resp
	first.Status = uhp.StatusInProgress
	first.Output = []uhp.OutputItem{}
	f.mu.Unlock()

	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	seq := 0
	emit := func(ev uhp.Event) {
		ev.SequenceNumber = seq
		data, _ := json.Marshal(ev)
		_, _ = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", seq, ev.Type, data)
		w.(http.Flusher).Flush()
		seq++
	}
	emit(uhp.Event{Type: uhp.EventResponseCreated, Response: &first})
	if run.task.drop {
		return
	}
	if !pause(r, run.task.delay) {
		return
	}
	if run.task.tool {
		emit(uhp.Event{Type: uhp.EventOutputItemAdded, Item: &uhp.OutputItem{ID: "fc_1", Type: "function_call", Name: "read"}})
	}
	if run.task.answer != "" {
		emit(uhp.Event{Type: uhp.EventOutputItemAdded, Item: &uhp.OutputItem{ID: "msg_1", Type: "message", Role: "assistant"}})
		emit(uhp.Event{Type: uhp.EventOutputTextDelta, ItemID: "msg_1", Delta: run.task.answer})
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
	emit(uhp.Event{Type: kind, Response: &last})
}

// inputOf is what behave is shown: a task's text, or the content of the file
// a judging task carries. The caller holds mu.
func (f *fakeServer) inputOf(req uhp.CreateResponseRequest) string {
	if s, ok := req.Input.(string); ok {
		return s
	}
	data, _ := json.Marshal(req.Input)
	var msgs []inputMessage
	_ = json.Unmarshal(data, &msgs)
	for _, m := range msgs {
		for _, p := range m.Content {
			if p.Type == "input_file" {
				return f.uploads[p.FileID]
			}
		}
	}
	return ""
}

func pause(r *http.Request, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-r.Context().Done():
		return false
	}
}

// start makes a task. The caller holds mu.
func (f *fakeServer) start(task fakeTask, model string) *fakeRun {
	f.n++
	if model == "" {
		model = "fake-default"
	}
	run := &fakeRun{
		task: task,
		done: make(chan struct{}),
		resp: uhp.Response{
			ID: fmt.Sprintf("resp_%d", f.n), Object: "response", Status: uhp.StatusInProgress,
			Model: model, Output: []uhp.OutputItem{},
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
	if run.task.answer != "" {
		run.resp.Output = []uhp.OutputItem{{
			ID: "msg_1", Type: "message", Role: "assistant",
			Content: []uhp.ContentPart{{Type: "output_text", Text: run.task.answer}},
		}}
	}
	switch end {
	case uhp.StatusIncomplete:
		run.resp.IncompleteDetails = map[string]any{"reason": run.task.reason}
	case uhp.StatusFailed:
		run.resp.Error = &uhp.Error{Type: uhp.ErrorTypeHarness, Code: run.task.code, Message: "the agent fell over"}
	}
	run.resp.Usage = run.task.usage
	close(run.done)
}

// release lets every blocked task complete.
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
	out := []uhp.File{}
	for _, run := range f.tasks {
		if run.resp.Metadata["session_id"] != r.PathValue("id") {
			continue
		}
		for i, name := range run.task.files {
			out = append(out, uhp.File{ID: fmt.Sprintf("file_%d", i), Object: "file", Filename: name})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": out})
}

func (f *fakeServer) upload(w http.ResponseWriter, r *http.Request) {
	file, header, err := r.FormFile("file")
	if err != nil {
		writeFault(w, badInput)
		return
	}
	defer func() { _ = file.Close() }()
	data, _ := io.ReadAll(file)
	f.mu.Lock()
	defer f.mu.Unlock()
	id := fmt.Sprintf("file_up_%d", len(f.uploads)+1)
	f.uploads[id] = string(data)
	writeJSON(w, http.StatusOK, uhp.File{ID: id, Object: "file", Filename: header.Filename, Bytes: int64(len(data))})
}

// Accessors, each under the lock.

func (f *fakeServer) postsSoFar() []fakePost {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakePost(nil), f.posts...)
}

func (f *fakeServer) cancelsSoFar() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cancels...)
}

func (f *fakeServer) taskCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.tasks)
}

func (f *fakeServer) status(id string) uhp.ResponseStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	if run, ok := f.tasks[id]; ok {
		return run.resp.Status
	}
	return ""
}

func (f *fakeServer) set(fn func(f *fakeServer)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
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

// bake runs the command against f in dir, with the waits shortened. It
// returns the exit status, stdout and stderr.
func bake(t *testing.T, f *fakeServer, dir string, signals <-chan os.Signal, args ...string) (int, string, string) {
	t.Helper()
	env := map[string]string{"UHP_BASE_URL": f.srv.URL, "UHP_API_KEY": "test-key"}
	args = append([]string{"--out", dir + "/bakeoff.json", "--summary", dir + "/bakeoff.md"}, args...)
	var stdout, stderr bytes.Buffer
	code := run(args, func(k string) string { return env[k] }, signals, &stdout, &stderr, quick)
	return code, stdout.String(), stderr.String()
}

func quick(b *bakeoff) {
	b.retryBase, b.retryMax, b.pollEvery, b.tick = time.Millisecond, 5*time.Millisecond, time.Millisecond, time.Millisecond
	// The answers in the order the contestants are listed, so that a test
	// knows which answer is A.
	b.shuffle = func([]*contestant) {}
}
