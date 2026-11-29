package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aenawi/uhp-go/uhp"
)

// fakeUHP is a UHP server small enough to read in one sitting. It keeps
// harnesses, uploads and tasks, and its "agent" is a function the test gives
// it: each task is handed what the agent would see, and says what it does.
type fakeUHP struct {
	t   *testing.T
	srv *httptest.Server

	mu     sync.Mutex
	caps   uhp.Capabilities
	agent  func(fakeTask) fakeReply
	tamper func(*uhp.Harness) // changes a harness as it is created

	harnesses []uhp.Harness
	created   []uhp.HarnessCreate
	uploads   map[string]fakeUpload // by file id
	tasks     map[string]*fakeRun   // by response id
	byKey     map[string]*fakeRun
	started   []fakeTask // every task the agent was asked to do, in order
	posts     []string   // the Idempotency-Key of every POST /v1/responses, in order
	cancels   []string
	shares    []string      // sessions shared
	refuse    []int         // statuses for the next POSTs, in order
	gate      chan struct{} // when set, a stream names its task only once this is closed
	n         int
}

type fakeUpload struct{ name, content string }

// fakeTask is what the agent is shown.
type fakeTask struct {
	key      string
	harness  string
	model    string
	text     string            // the input's text
	attached map[string]string // files that came with it, by name
	maxStep  *int
	timeout  *int
}

// fakeReply is what the agent does: write and call tools in order, then end.
type fakeReply struct {
	steps  []fakeStep
	status uhp.ResponseStatus // completed when empty
	reason string             // incomplete_details.reason
	block  bool               // after its steps, runs until cancelled
}

type fakeStep struct {
	text string // part of a message
	call string // a tool call, by name
}

type fakeRun struct {
	resp  uhp.Response
	task  fakeTask
	reply fakeReply
	done  chan struct{} // closed when the task has ended
	over  bool
}

var fakeBuiltIn = uhp.Harness{ID: "claude-code", Object: "harness", Name: "Claude Code", Base: "claude-code"}

func newFakeUHP(t *testing.T, agent func(fakeTask) fakeReply) *fakeUHP {
	t.Helper()
	f := &fakeUHP{
		t:     t,
		agent: agent,
		caps: uhp.Capabilities{Streaming: true, Sessions: true, Cancellation: true, Idempotency: true,
			FilesInput: true, FilesOutput: true, HarnessManagement: true, SessionSharing: true},
		harnesses: []uhp.Harness{fakeBuiltIn,
			{ID: "pi", Object: "harness", Name: "pi", Base: "pi"},
			{ID: "codex", Object: "harness", Name: "Codex", Base: "codex"},
			{ID: "hermes", Object: "harness", Name: "Hermes", Base: "hermes"}},
		uploads: make(map[string]fakeUpload),
		tasks:   make(map[string]*fakeRun),
		byKey:   make(map[string]*fakeRun),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/uhp", f.discover)
	mux.HandleFunc("GET /v1/harnesses", f.listHarnesses)
	mux.HandleFunc("GET /v1/harnesses/{id}", f.getHarness)
	mux.HandleFunc("POST /v1/harnesses", f.createHarness)
	mux.HandleFunc("POST /v1/files", f.upload)
	mux.HandleFunc("POST /v1/responses", f.create)
	mux.HandleFunc("GET /v1/responses/{id}", f.get)
	mux.HandleFunc("POST /v1/responses/{id}/cancel", f.cancel)
	mux.HandleFunc("POST /v1/sessions/{id}/share", f.share)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// says is an agent that reads the diff and answers with text.
func says(text string) func(fakeTask) fakeReply {
	return func(fakeTask) fakeReply {
		return fakeReply{steps: []fakeStep{{text: "I'll read the diff."}, {call: "Read"}, {text: text}}}
	}
}

// env is the environment a command run against the fake sees.
func (f *fakeUHP) env(name string) string {
	switch name {
	case "UHP_BASE_URL":
		return f.srv.URL
	case "UHP_API_KEY":
		return "test-key"
	}
	return ""
}

func (f *fakeUHP) client() *uhp.Client {
	c := uhp.NewClient(f.srv.URL, "test-key")
	c.RetryBase = 0
	return c
}

func (f *fakeUHP) discover(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	writeJSON(w, http.StatusOK, uhp.Discovery{
		Object: "uhp.discovery", Protocol: "uhp", Versions: []string{uhp.Version}, DefaultVersion: uhp.Version,
		ConformanceClass: "full", Capabilities: f.caps,
	})
}

func (f *fakeUHP) listHarnesses(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "harnesses": f.harnesses})
}

func (f *fakeUHP) getHarness(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, h := range f.harnesses {
		if h.ID == r.PathValue("id") {
			writeJSON(w, http.StatusOK, h)
			return
		}
	}
	writeFault(w, http.StatusNotFound, uhp.CodeHarnessNotFound)
}

func (f *fakeUHP) createHarness(w http.ResponseWriter, r *http.Request) {
	var spec uhp.HarnessCreate
	if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
		writeFault(w, http.StatusBadRequest, uhp.CodeInvalidInput)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	h := uhp.Harness{ID: fmt.Sprintf("chrn_%d", f.n), Object: "harness", Name: spec.Name, Base: spec.Base,
		SystemPrompt: spec.SystemPrompt, McpServers: spec.McpServers, DisabledTools: spec.DisabledTools,
		MaxStep: spec.MaxStep, TimeoutSeconds: spec.TimeoutSeconds, CreatedAt: int64(f.n)}
	if f.tamper != nil {
		f.tamper(&h)
	}
	f.harnesses = append(f.harnesses, h)
	f.created = append(f.created, spec)
	writeJSON(w, http.StatusCreated, h)
}

func (f *fakeUHP) upload(w http.ResponseWriter, r *http.Request) {
	file, header, err := r.FormFile("file")
	if err != nil {
		writeFault(w, http.StatusBadRequest, uhp.CodeInvalidInput)
		return
	}
	body, _ := io.ReadAll(file)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	id := fmt.Sprintf("file_%d", f.n)
	f.uploads[id] = fakeUpload{name: header.Filename, content: string(body)}
	writeJSON(w, http.StatusOK, uhp.File{ID: id, Object: "file", Filename: header.Filename, Bytes: int64(len(body))})
}

// create runs one task of the agent. A key it has seen gets the first
// request's task back, and starts nothing.
func (f *fakeUHP) create(w http.ResponseWriter, r *http.Request) {
	var raw struct {
		uhp.CreateResponseRequest
		Input json.RawMessage `json:"input"`
	}
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		writeFault(w, http.StatusBadRequest, uhp.CodeInvalidInput)
		return
	}
	req := raw.CreateResponseRequest
	key := r.Header.Get("Idempotency-Key")

	f.mu.Lock()
	f.posts = append(f.posts, key)
	if len(f.refuse) > 0 {
		status := f.refuse[0]
		f.refuse = f.refuse[1:]
		f.mu.Unlock()
		writeFault(w, status, uhp.CodeHarnessUnavailable)
		return
	}
	run, seen := f.byKey[key]
	if !seen || key == "" {
		run = f.start(req, raw.Input, key)
	}
	f.mu.Unlock()

	if !req.Stream {
		if !f.waitFor(r, run) {
			return
		}
		f.mu.Lock()
		resp := run.resp
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, resp)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	w.(http.Flusher).Flush()
	f.mu.Lock()
	gate := f.gate
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
	}
	f.mu.Lock()
	first := run.resp
	steps := slices.Clone(f.stepsOf(run))
	f.mu.Unlock()
	first.Status = uhp.StatusInProgress
	first.Output = nil
	seq := 0
	send := func(ev uhp.Event) {
		ev.SequenceNumber = seq
		seq++
		sse(w, ev)
	}
	send(uhp.Event{Type: uhp.EventResponseCreated, Response: &first})
	for _, st := range steps {
		if st.call != "" {
			send(uhp.Event{Type: uhp.EventOutputItemAdded, Item: &uhp.OutputItem{Type: "function_call", Name: st.call}})
		} else {
			send(uhp.Event{Type: uhp.EventOutputTextDelta, Delta: st.text})
		}
	}
	if !f.waitFor(r, run) {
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
	send(uhp.Event{Type: kind, Response: &last})
}

// stepsOf is what a task's stream shows. The caller holds mu.
func (f *fakeUHP) stepsOf(run *fakeRun) []fakeStep {
	return run.reply.steps
}

// waitFor holds a request until its task has ended. It reports false when
// the client went away first.
func (f *fakeUHP) waitFor(r *http.Request, run *fakeRun) bool {
	select {
	case <-run.done:
		return true
	case <-r.Context().Done():
		return false
	}
}

// start makes a task and runs the agent. The caller holds mu.
func (f *fakeUHP) start(req uhp.CreateResponseRequest, input json.RawMessage, key string) *fakeRun {
	task := fakeTask{key: key, model: req.Model, attached: make(map[string]string),
		maxStep: req.MaxStep, timeout: req.TimeoutSeconds}
	task.harness, _ = req.Metadata["harness_id"].(string)
	task.text = f.readInput(input, task.attached)
	f.started = append(f.started, task)

	reply := f.agent(task)
	f.n++
	id := fmt.Sprintf("resp_%d", f.n)
	session := fmt.Sprintf("sess_%d", f.n)
	var text strings.Builder
	output := []uhp.OutputItem{{Type: "message", Role: "assistant", Content: []uhp.ContentPart{{Type: "output_text"}}}}
	for _, st := range reply.steps {
		if st.call != "" {
			output = append(output, uhp.OutputItem{Type: "function_call", Name: st.call, Arguments: "{}"})
		}
		text.WriteString(st.text)
	}
	output[0].Content[0].Text = text.String()
	run := &fakeRun{task: task, reply: reply, done: make(chan struct{}), resp: uhp.Response{
		ID: id, Object: "response", Status: uhp.StatusCompleted, Model: "fake-model",
		Metadata: map[string]any{"session_id": session},
		Usage:    &uhp.Usage{InputTokens: 1000, OutputTokens: 50, TotalTokens: 1050},
		Output:   output,
	}}
	if reply.status != "" {
		run.resp.Status = reply.status
	}
	if reply.reason != "" {
		run.resp.IncompleteDetails = map[string]any{"reason": reply.reason}
	}
	if reply.block {
		run.resp.Status = uhp.StatusInProgress
	} else {
		run.over = true
		close(run.done)
	}
	f.tasks[id] = run
	if key != "" {
		f.byKey[key] = run
	}
	return run
}

// readInput gathers the text of an input and the files attached to it.
func (f *fakeUHP) readInput(raw json.RawMessage, attached map[string]string) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var items []inputMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		f.t.Errorf("the input is neither a string nor items: %s", raw)
		return ""
	}
	var parts []string
	for _, item := range items {
		if item.Role != "user" {
			f.t.Errorf("an input item has role %q", item.Role)
		}
		for _, p := range item.Content {
			switch p.Type {
			case "input_text":
				parts = append(parts, p.Text)
			case "input_file":
				up, ok := f.uploads[p.FileID]
				if !ok {
					f.t.Errorf("input_file names %q, which was never uploaded", p.FileID)
					continue
				}
				attached[p.Filename] = up.content
			default:
				f.t.Errorf("an input part has type %q", p.Type)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func (f *fakeUHP) get(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	run, ok := f.tasks[r.PathValue("id")]
	if !ok {
		writeFault(w, http.StatusNotFound, uhp.CodeResponseNotFound)
		return
	}
	writeJSON(w, http.StatusOK, run.resp)
}

func (f *fakeUHP) cancel(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := r.PathValue("id")
	f.cancels = append(f.cancels, id)
	run, ok := f.tasks[id]
	if !ok {
		writeFault(w, http.StatusNotFound, uhp.CodeResponseNotFound)
		return
	}
	if !run.over {
		run.over = true
		run.resp.Status = uhp.StatusCancelled
		close(run.done)
	}
	writeJSON(w, http.StatusOK, run.resp)
}

func (f *fakeUHP) share(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := r.PathValue("id")
	f.shares = append(f.shares, id)
	writeJSON(w, http.StatusOK, uhp.SessionShare{ID: "shr_" + id, Object: "session.share", SessionID: id,
		URL: "/v1/shares/shr_" + id})
}

// Accessors, each under the lock.

func (f *fakeUHP) startedSoFar() []fakeTask {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.started)
}

func (f *fakeUHP) postsSoFar() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.posts)
}

func (f *fakeUHP) createdSoFar() []uhp.HarnessCreate {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.created)
}

func (f *fakeUHP) cancelsSoFar() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.cancels)
}

func (f *fakeUHP) sharesSoFar() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.shares)
}

func (f *fakeUHP) setCaps(change func(*uhp.Capabilities)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(&f.caps)
}

func (f *fakeUHP) refuseNext(statuses ...int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refuse = append(f.refuse, statuses...)
}

// running is the id of the task the agent is working on, once there is
// exactly one, or "" before there is.
func (f *fakeUHP) running() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := ""
	for _, run := range f.tasks {
		if !run.over {
			if id != "" {
				f.t.Fatalf("more than one task is running")
			}
			id = run.resp.ID
		}
	}
	return id
}

func (f *fakeUHP) status(id string) uhp.ResponseStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	if run, ok := f.tasks[id]; ok {
		return run.resp.Status
	}
	return ""
}

func sse(w http.ResponseWriter, ev uhp.Event) {
	data, _ := json.Marshal(ev)
	_, _ = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.SequenceNumber, ev.Type, data)
	w.(http.Flusher).Flush()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeFault(w http.ResponseWriter, status int, code string) {
	typ := uhp.ErrorTypeInvalidRequest
	if status >= 500 {
		typ = uhp.ErrorTypeServerError
	}
	writeJSON(w, status, uhp.ErrorEnvelope{Error: uhp.Error{Type: typ, Code: code, Message: "the fake says " + code}})
}
