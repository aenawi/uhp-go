package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aenawi/uhp-go/uhp"
)

// fakeServer is a UHP server small enough to read in one sitting. It keeps
// harnesses, uploads, sessions and the files of each session, and its "agent"
// is a function the test gives it: each turn is handed what the agent would
// see, and says what it writes.
type fakeServer struct {
	t   *testing.T
	srv *httptest.Server

	mu    sync.Mutex
	caps  uhp.Capabilities
	agent func(fakeTurn) fakeReply

	harnesses      []uhp.Harness
	created        []uhp.HarnessCreate
	uploads        map[string]fakeUpload // by file id
	sessions       map[string]*fakeSession
	responses      map[string]*fakeResponse
	byKey          map[string]*fakeResponse
	posts          []fakePost // every POST /v1/responses, in order
	cancels        []string
	sessionCancels []string
	refuse         []fakeRefusal // answers for the next POSTs, in order
	n              int
}

type fakeRefusal struct {
	status int
	code   string
}

type fakeUpload struct{ name, content string }

type fakeSession struct {
	id, harness, title string
	created            int64
	turns              []string          // response ids, oldest first
	files              map[string]string // what the agent wrote, by name
	gone               map[string]bool   // files still listed whose bytes are gone
}

type fakeResponse struct {
	resp      uhp.Response
	block     bool
	cancelled chan struct{}
}

// fakeTurn is what the agent is shown.
type fakeTurn struct {
	number       int // the turn's place in its session, from 1
	session      string
	harness      string
	previous     string
	input        string            // the text of the input
	instructions string            // the turn's own instructions
	attached     map[string]string // files that came with it, by name
	files        map[string]string // what the session holds before the turn
}

// fakeReply is what the agent does.
type fakeReply struct {
	write  map[string]string  // files to write, by name
	text   string             // what it says
	status uhp.ResponseStatus // completed when empty
	block  bool               // runs until cancelled
}

type fakePost struct {
	key  string
	req  uhp.CreateResponseRequest
	turn fakeTurn
}

var fakeBuiltIn = uhp.Harness{ID: "claude-code", Object: "harness", Name: "Claude Code", Base: "claude-code"}

func newFake(t *testing.T, agent func(fakeTurn) fakeReply) *fakeServer {
	t.Helper()
	f := &fakeServer{
		t:     t,
		agent: agent,
		caps: uhp.Capabilities{Streaming: true, Sessions: true, Cancellation: true, Idempotency: true,
			FilesInput: true, FilesOutput: true, SessionListing: true, HarnessManagement: true},
		harnesses: []uhp.Harness{fakeBuiltIn},
		uploads:   make(map[string]fakeUpload),
		sessions:  make(map[string]*fakeSession),
		responses: make(map[string]*fakeResponse),
		byKey:     make(map[string]*fakeResponse),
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
	mux.HandleFunc("GET /v1/sessions", f.listSessions)
	mux.HandleFunc("GET /v1/sessions/{id}", f.getSession)
	mux.HandleFunc("GET /v1/sessions/{id}/turns", f.turns)
	mux.HandleFunc("GET /v1/sessions/{id}/files", f.files)
	mux.HandleFunc("POST /v1/sessions/{id}/cancel", f.cancelSession)
	mux.HandleFunc("GET /v1/containers/{cid}/files/{fid}/content", f.content)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// env is the environment a command run against the fake sees.
func (f *fakeServer) env(name string) string {
	switch name {
	case "UHP_BASE_URL":
		return f.srv.URL
	case "UHP_API_KEY":
		return "test-key"
	}
	return ""
}

func (f *fakeServer) client() *uhp.Client {
	c := uhp.NewClient(f.srv.URL, "test-key")
	c.RetryBase = 0
	return c
}

func (f *fakeServer) discover(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	writeJSON(w, http.StatusOK, uhp.Discovery{
		Object: "uhp.discovery", Protocol: "uhp", Versions: []string{uhp.Version}, DefaultVersion: uhp.Version,
		ConformanceClass: "extended", Capabilities: f.caps,
	})
}

func (f *fakeServer) listHarnesses(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "harnesses": f.harnesses})
}

func (f *fakeServer) getHarness(w http.ResponseWriter, r *http.Request) {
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

func (f *fakeServer) createHarness(w http.ResponseWriter, r *http.Request) {
	var spec uhp.HarnessCreate
	if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
		writeFault(w, http.StatusBadRequest, uhp.CodeInvalidInput)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	h := uhp.Harness{ID: fmt.Sprintf("chrn_%d", f.n), Object: "harness", Name: spec.Name, Base: spec.Base,
		SystemPrompt: spec.SystemPrompt, Skills: spec.Skills, CreatedAt: int64(f.n)}
	f.harnesses = append(f.harnesses, h)
	f.created = append(f.created, spec)
	writeJSON(w, http.StatusCreated, h)
}

func (f *fakeServer) upload(w http.ResponseWriter, r *http.Request) {
	file, header, err := r.FormFile("file")
	if err != nil {
		writeFault(w, http.StatusBadRequest, uhp.CodeInvalidInput)
		return
	}
	body, _ := io.ReadAll(file)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	id := fmt.Sprintf("file_up%d", f.n)
	f.uploads[id] = fakeUpload{name: header.Filename, content: string(body)}
	writeJSON(w, http.StatusOK, uhp.File{ID: id, Object: "file", Filename: header.Filename, Bytes: int64(len(body))})
}

// create runs one turn of the agent. A key it has seen gets the first
// request's task back.
func (f *fakeServer) create(w http.ResponseWriter, r *http.Request) {
	var raw struct {
		uhp.CreateResponseRequest
		Input json.RawMessage `json:"input"`
	}
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		writeFault(w, http.StatusBadRequest, uhp.CodeInvalidInput)
		return
	}
	req := raw.CreateResponseRequest
	req.Input = raw.Input
	key := r.Header.Get("Idempotency-Key")

	f.mu.Lock()
	if len(f.refuse) > 0 {
		r := f.refuse[0]
		f.refuse = f.refuse[1:]
		f.posts = append(f.posts, fakePost{key: key, req: req})
		f.mu.Unlock()
		writeFault(w, r.status, r.code)
		return
	}
	run, seen := f.byKey[key]
	if !seen {
		var status int
		var code string
		run, status, code = f.start(req, key)
		if run == nil {
			f.mu.Unlock()
			writeFault(w, status, code)
			return
		}
	}
	first := run.resp
	f.mu.Unlock()

	if !req.Stream {
		f.waitFor(r, run)
		f.mu.Lock()
		resp := run.resp
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, resp)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	first.Status = uhp.StatusInProgress
	sse(w, uhp.Event{Type: uhp.EventResponseCreated, SequenceNumber: 0, Response: &first})
	if !f.waitFor(r, run) {
		return
	}
	f.mu.Lock()
	last := run.resp
	f.mu.Unlock()
	sse(w, uhp.Event{Type: uhp.EventOutputTextDelta, SequenceNumber: 1, Delta: "Working on it.\n"})
	kind := uhp.EventResponseCompleted
	switch last.Status {
	case uhp.StatusIncomplete:
		kind = uhp.EventResponseIncomplete
	case uhp.StatusFailed, uhp.StatusCancelled:
		kind = uhp.EventResponseFailed
	}
	sse(w, uhp.Event{Type: kind, SequenceNumber: 2, Response: &last})
}

// waitFor holds a blocking task until it is cancelled. It reports false when
// the client went away first.
func (f *fakeServer) waitFor(r *http.Request, run *fakeResponse) bool {
	if !run.block {
		return true
	}
	select {
	case <-run.cancelled:
		return true
	case <-r.Context().Done():
		return false
	}
}

// start makes a task and runs the agent's turn. The caller holds mu.
func (f *fakeServer) start(req uhp.CreateResponseRequest, key string) (*fakeResponse, int, string) {
	harness, _ := req.Metadata["harness_id"].(string)
	var sess *fakeSession
	previous := ""
	if req.PreviousResponseID != nil {
		previous = *req.PreviousResponseID
		prev, ok := f.responses[previous]
		if !ok {
			return nil, http.StatusNotFound, uhp.CodeResponseNotFound
		}
		sess = f.sessions[sessionOf(&prev.resp)]
		if harness != sess.harness {
			return nil, http.StatusConflict, uhp.CodeHarnessMismatch
		}
	} else {
		f.n++
		sess = &fakeSession{id: fmt.Sprintf("sess_%d", f.n), harness: harness, files: make(map[string]string),
			created: int64(1_800_000_000 + f.n)}
		f.sessions[sess.id] = sess
	}

	turn := fakeTurn{number: len(sess.turns) + 1, session: sess.id, harness: harness, previous: previous,
		instructions: req.Instructions, attached: make(map[string]string), files: make(map[string]string)}
	for name, content := range sess.files {
		turn.files[name] = content
	}
	turn.input = f.readInput(req.Input, turn.attached)
	if sess.title == "" {
		sess.title = turn.input
	}
	f.posts = append(f.posts, fakePost{key: key, req: req, turn: turn})

	reply := f.agent(turn)
	for name, content := range reply.write {
		sess.files[name] = content
	}
	f.n++
	run := &fakeResponse{block: reply.block, cancelled: make(chan struct{}), resp: uhp.Response{
		ID: fmt.Sprintf("resp_%d", f.n), Object: "response", Status: uhp.StatusCompleted, Model: "fake-model",
		Metadata: map[string]any{"session_id": sess.id},
		Usage:    &uhp.Usage{InputTokens: 1000, OutputTokens: 50, TotalTokens: 1050},
		Output: []uhp.OutputItem{{Type: "message", Role: "assistant",
			Content: []uhp.ContentPart{{Type: "output_text", Text: reply.text}}}},
	}}
	if reply.status != "" {
		run.resp.Status = reply.status
	}
	if reply.block {
		run.resp.Status = uhp.StatusInProgress
	}
	if previous != "" {
		run.resp.PreviousResponseID = &previous
	}
	sess.turns = append(sess.turns, run.resp.ID)
	f.responses[run.resp.ID] = run
	if key != "" {
		f.byKey[key] = run
	}
	return run, 0, ""
}

// readInput gathers the text of an input and the files attached to it.
func (f *fakeServer) readInput(raw any, attached map[string]string) string {
	data, _ := raw.(json.RawMessage)
	var text string
	if json.Unmarshal(data, &text) == nil {
		return text
	}
	var items []inputMessage
	if err := json.Unmarshal(data, &items); err != nil {
		f.t.Errorf("the input is neither a string nor items: %s", data)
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
				attached[cmpOr(p.Filename, up.name)] = up.content
			default:
				f.t.Errorf("an input part has type %q", p.Type)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func (f *fakeServer) get(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	run, ok := f.responses[r.PathValue("id")]
	if !ok {
		writeFault(w, http.StatusNotFound, uhp.CodeResponseNotFound)
		return
	}
	writeJSON(w, http.StatusOK, run.resp)
}

func (f *fakeServer) cancel(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := r.PathValue("id")
	f.cancels = append(f.cancels, id)
	run, ok := f.responses[id]
	if !ok {
		writeFault(w, http.StatusNotFound, uhp.CodeResponseNotFound)
		return
	}
	if run.resp.Status == uhp.StatusInProgress {
		run.resp.Status = uhp.StatusCancelled
		close(run.cancelled)
	}
	writeJSON(w, http.StatusOK, run.resp)
}

// cancelSession stops whatever runs in a session, and succeeds when nothing
// does, as uhpd's does.
func (f *fakeServer) cancelSession(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.session(w, r)
	if !ok {
		return
	}
	f.sessionCancels = append(f.sessionCancels, s.id)
	for _, id := range s.turns {
		if run := f.responses[id]; run.resp.Status == uhp.StatusInProgress {
			run.resp.Status = uhp.StatusCancelled
			close(run.cancelled)
		}
	}
	writeJSON(w, http.StatusOK, uhp.Session{ID: s.id, Object: "session", HarnessID: s.harness, Title: s.title})
}

func (f *fakeServer) session(w http.ResponseWriter, r *http.Request) (*fakeSession, bool) {
	sess, ok := f.sessions[r.PathValue("id")]
	if !ok {
		writeFault(w, http.StatusNotFound, uhp.CodeSessionNotFound)
	}
	return sess, ok
}

func (f *fakeServer) listSessions(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []uhp.Session{}
	for _, s := range f.sessions {
		if h := r.URL.Query().Get("harness"); h == "" || h == s.harness {
			out = append(out, uhp.Session{ID: s.id, Object: "session", HarnessID: s.harness, Title: s.title, CreatedAt: s.created})
		}
	}
	writeJSON(w, http.StatusOK, uhp.SessionList{Sessions: out})
}

func (f *fakeServer) getSession(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.session(w, r); ok {
		writeJSON(w, http.StatusOK, uhp.Session{ID: s.id, Object: "session", HarnessID: s.harness, Title: s.title})
	}
}

func (f *fakeServer) turns(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.session(w, r)
	if !ok {
		return
	}
	out := []uhp.TurnItem{}
	for _, id := range s.turns {
		out = append(out, uhp.TurnItem{ID: id, Status: f.responses[id].resp.Status})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "turns": out})
}

func (f *fakeServer) files(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.session(w, r)
	if !ok {
		return
	}
	out := []uhp.File{}
	for name, content := range s.files {
		out = append(out, uhp.File{ID: "file_" + strings.ReplaceAll(name, "/", "_"), Object: "file",
			ContainerID: "cntr_" + s.id, Filename: name, Bytes: int64(len(content))})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "files": out})
}

func (f *fakeServer) content(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sessions[strings.TrimPrefix(r.PathValue("cid"), "cntr_")]
	if ok {
		for name, content := range s.files {
			if r.PathValue("fid") == "file_"+strings.ReplaceAll(name, "/", "_") && !s.gone[name] {
				_, _ = io.WriteString(w, content)
				return
			}
		}
	}
	writeFault(w, http.StatusNotFound, uhp.CodeFileNotFound)
}

// Accessors, each under the lock.

func (f *fakeServer) postsSoFar() []fakePost {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakePost(nil), f.posts...)
}

func (f *fakeServer) createdSoFar() []uhp.HarnessCreate {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]uhp.HarnessCreate(nil), f.created...)
}

func (f *fakeServer) sessionCancelsSoFar() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sessionCancels...)
}

func (f *fakeServer) cancelsSoFar() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cancels...)
}

func (f *fakeServer) setCaps(change func(*uhp.Capabilities)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(&f.caps)
}

func (f *fakeServer) only() *fakeSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sessions) != 1 {
		f.t.Fatalf("the fake has %d sessions, want 1", len(f.sessions))
	}
	for _, s := range f.sessions {
		return s
	}
	return nil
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
