package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/aenawi/uhp-go/uhp"
)

// fakeServer is a UHP server that can stop and start again under a running
// job, as a deploy or a crash does. Each new turn plays the next script, in
// one session, and a script can end with the process dying mid-stream or
// draining its turns. While it is down every request it gets is dropped; when
// it is back it reports the turn it cut short as interrupted, and has forgotten
// every idempotency key, as uhpd does.
type fakeServer struct {
	t   *testing.T
	srv *httptest.Server

	mu        sync.Mutex
	caps      uhp.Capabilities
	scripts   []fakeTurn
	responses map[string]*uhp.Response
	plans     map[string]fakeTurn
	order     []string
	keys      map[string]string
	posts     []fakePost
	gets      map[string]int
	resumed   map[string]bool
	cancels   int
	n         int

	// down is how many more requests are dropped before the server answers
	// again: a process stopped, then started.
	down int
	// busy is how many more turn starts are refused 503, as a server with
	// every run slot taken refuses them. A refused start keeps no key.
	busy int
}

// fakeTurn is how one turn goes.
type fakeTurn struct {
	text  string // the agent's words, streamed in two halves
	end   string // how it ends: "" completes, or crash, drain, fail, running, hold
	down  int    // after a crash or a drain, how many requests the stopped server drops
	usage *uhp.Usage
	// polls is, for a running turn, how many reads answer in_progress before
	// it completes.
	polls int
}

type fakePost struct {
	key  string
	body map[string]any
}

func newFakeServer(t *testing.T, scripts ...fakeTurn) *fakeServer {
	t.Helper()
	f := &fakeServer{
		t: t,
		caps: uhp.Capabilities{Streaming: true, Sessions: true, Cancellation: true, Idempotency: true,
			Resume: true, FilesOutput: true},
		scripts: scripts, responses: map[string]*uhp.Response{}, plans: map[string]fakeTurn{},
		keys: map[string]string{}, gets: map[string]int{}, resumed: map[string]bool{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/uhp", f.discovery)
	mux.HandleFunc("GET /v1/harnesses/{id}", f.harness)
	mux.HandleFunc("POST /v1/responses", f.create)
	mux.HandleFunc("GET /v1/responses/{id}", f.get)
	mux.HandleFunc("POST /v1/responses/{id}/cancel", f.cancel)
	mux.HandleFunc("GET /v1/sessions/{id}/turns", f.turns)
	mux.HandleFunc("GET /v1/sessions/{id}/files", f.files)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeServer) env(name string) string {
	switch name {
	case "UHP_BASE_URL":
		return f.srv.URL
	case "UHP_API_KEY":
		return "test-key"
	}
	return ""
}

// dropped reports whether the server is down for this request, counting it.
// The caller drops the connection, with f.mu released.
func (f *fakeServer) dropped() bool {
	if f.down > 0 {
		f.down--
		return true
	}
	return false
}

// hangUp drops the connection without an answer, as a process that is not
// there does.
func hangUp() { panic(http.ErrAbortHandler) }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func refuse(w http.ResponseWriter, status int, e uhp.Error) {
	writeJSON(w, status, map[string]any{"error": e})
}

func (f *fakeServer) discovery(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	if f.dropped() {
		f.mu.Unlock()
		hangUp()
	}
	caps := f.caps
	f.mu.Unlock()
	writeJSON(w, 200, uhp.Discovery{Object: "uhp.discovery", Protocol: "uhp", Versions: []string{uhp.Version},
		DefaultVersion: uhp.Version, ConformanceClass: "core", Capabilities: caps})
}

func (f *fakeServer) harness(w http.ResponseWriter, r *http.Request) {
	if r.PathValue("id") == "missing" {
		refuse(w, 404, uhp.Error{Type: uhp.ErrorTypeInvalidRequest, Code: uhp.CodeHarnessNotFound, Message: "no such harness"})
		return
	}
	writeJSON(w, 200, uhp.Harness{ID: r.PathValue("id"), Object: "harness", Base: "fake", Name: "Fake"})
}

// seed puts a turn on the server as a previous run of the program left it.
func (f *fakeServer) seed(resp uhp.Response, plan fakeTurn) {
	f.mu.Lock()
	defer f.mu.Unlock()
	resp.Object = "response"
	if resp.Metadata == nil {
		resp.Metadata = map[string]any{"session_id": "sess_1"}
	}
	f.n++
	f.responses[resp.ID] = &resp
	f.plans[resp.ID] = plan
	f.order = append(f.order, resp.ID)
}

// interruptedResponse is a turn the server cut short, as uhpd reports one.
func interruptedResponse(id, text string) uhp.Response {
	repeat := true
	resp := uhp.Response{
		ID: id, Status: uhp.StatusFailed, Model: "m1",
		Error: &uhp.Error{Type: uhp.ErrorTypeHarness, Code: uhp.CodeHarnessError,
			Message: "This task stopped before it finished because the server running it stopped or restarted.",
			Detail: uhp.InterruptedDetail{Reason: uhp.ReasonInterrupted, Workspace: uhp.WorkspaceKept,
				EffectsMayRepeat: &repeat}.Map()},
		Metadata: map[string]any{"session_id": "sess_1"},
	}
	if text != "" {
		resp.Output = []uhp.OutputItem{message(id, text)}
	}
	return resp
}

func message(id, text string) uhp.OutputItem {
	return uhp.OutputItem{ID: "msg_" + id, Type: "message", Role: "assistant", Status: "completed",
		Content: []uhp.ContentPart{{Type: "output_text", Text: text}}}
}

func (f *fakeServer) create(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	key := r.Header.Get("Idempotency-Key")

	f.mu.Lock()
	if f.dropped() {
		f.mu.Unlock()
		hangUp()
	}
	f.posts = append(f.posts, fakePost{key: key, body: body})
	if f.busy > 0 {
		f.busy--
		f.mu.Unlock()
		refuse(w, 503, uhp.Error{Type: uhp.ErrorTypeServerError, Code: "server_busy",
			Message: "every run slot is taken; retry"})
		return
	}
	if id, ok := f.keys[key]; key != "" && ok {
		// The first request's turn, as Tasks §6 has a repeated key answered.
		resp := *f.responses[id]
		f.mu.Unlock()
		stream(w, []uhp.Event{{Type: uhp.EventResponseCreated, Response: &resp}, *terminalEvent(&resp)})
		return
	}
	prev, _ := body["previous_response_id"].(string)
	if isResume(body) {
		if e := f.refuseResume(prev); e != nil {
			f.mu.Unlock()
			refuse(w, 409, *e)
			return
		}
		f.resumed[prev] = true
	}
	if len(f.scripts) == 0 {
		f.mu.Unlock()
		f.t.Errorf("an unscripted turn was started: %s", raw)
		refuse(w, 500, uhp.Error{Type: uhp.ErrorTypeServerError, Code: "server_error", Message: "unscripted"})
		return
	}
	plan := f.scripts[0]
	f.scripts = f.scripts[1:]
	f.n++
	id := fmt.Sprintf("resp_%d", f.n)
	var previous *string
	if prev != "" {
		previous = &prev
	}
	created := uhp.Response{ID: id, Object: "response", Status: uhp.StatusInProgress, Model: "m1",
		PreviousResponseID: previous, Output: []uhp.OutputItem{}, Metadata: map[string]any{"session_id": "sess_1"}}
	final := created
	final.Output = []uhp.OutputItem{message(id, plan.text)}
	final.Usage = plan.usage
	switch plan.end {
	case "":
		final.Status = uhp.StatusCompleted
	case "fail":
		final.Status = uhp.StatusFailed
		final.Error = &uhp.Error{Type: uhp.ErrorTypeHarness, Code: uhp.CodeHarnessError, Message: "the agent gave up"}
	case "crash", "drain":
		final = interruptedResponse(id, plan.text)
		final.PreviousResponseID = previous
	case "running", "hold":
		final.Status = uhp.StatusInProgress
	}
	f.responses[id] = &final
	f.plans[id] = plan
	f.order = append(f.order, id)
	if key != "" {
		f.keys[key] = id
	}
	if plan.end == "crash" || plan.end == "drain" {
		// The process stops: what it knew of idempotency keys goes with it.
		f.down = plan.down
		f.keys = map[string]string{}
	}
	f.mu.Unlock()

	half := len(plan.text) / 2
	evs := []uhp.Event{
		{Type: uhp.EventResponseCreated, Response: &created},
		{Type: uhp.EventOutputTextDelta, ItemID: "msg_" + id, Delta: plan.text[:half]},
		{Type: uhp.EventOutputTextDelta, ItemID: "msg_" + id, Delta: plan.text[half:]},
	}
	switch plan.end {
	case "crash":
		stream(w, evs)
		hangUp()
	case "running":
		// The stream breaks while the server goes on running the turn.
		stream(w, evs)
		hangUp()
	case "hold":
		// The turn runs on, and its stream stays open, until the client
		// goes.
		stream(w, evs)
		<-r.Context().Done()
	default:
		stream(w, append(evs, *terminalEvent(&final)))
	}
}

func isResume(body map[string]any) bool {
	items, _ := body["input"].([]any)
	if len(items) != 1 {
		return false
	}
	item, _ := items[0].(map[string]any)
	return item["type"] == "resume"
}

// refuseResume is the 409 a resume of a turn that cannot be carried on gets,
// or nil.
func (f *fakeServer) refuseResume(prev string) *uhp.Error {
	resp := f.responses[prev]
	state := ""
	switch {
	case resp == nil || resp.Error == nil || resp.Error.Detail["reason"] != uhp.ReasonInterrupted:
		state = "not_interrupted"
	case f.resumed[prev]:
		state = "resumed"
	case f.order[len(f.order)-1] != prev:
		state = "passed_over"
	default:
		return nil
	}
	return &uhp.Error{Type: uhp.ErrorTypeInvalidRequest, Code: uhp.CodeResumeNotPending,
		Message: "that response cannot be resumed", Detail: map[string]any{"previous_response_id": prev, "state": state}}
}

func terminalEvent(resp *uhp.Response) *uhp.Event {
	switch resp.Status {
	case uhp.StatusCompleted:
		return &uhp.Event{Type: uhp.EventResponseCompleted, Response: resp}
	case uhp.StatusIncomplete:
		return &uhp.Event{Type: uhp.EventResponseIncomplete, Response: resp}
	}
	return &uhp.Event{Type: uhp.EventResponseFailed, Response: resp}
}

func stream(w http.ResponseWriter, evs []uhp.Event) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(200)
	for i, ev := range evs {
		ev.SequenceNumber = i
		data, _ := json.Marshal(ev)
		_, _ = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", i, ev.Type, data)
		w.(http.Flusher).Flush()
	}
}

func (f *fakeServer) get(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	if f.dropped() {
		f.mu.Unlock()
		hangUp()
	}
	id := r.PathValue("id")
	resp, ok := f.responses[id]
	if !ok {
		f.mu.Unlock()
		refuse(w, 404, uhp.Error{Type: uhp.ErrorTypeInvalidRequest, Code: uhp.CodeResponseNotFound, Message: "no such response"})
		return
	}
	f.gets[id]++
	if plan := f.plans[id]; resp.Status == uhp.StatusInProgress && plan.end == "running" && f.gets[id] > plan.polls {
		resp.Status = uhp.StatusCompleted
		resp.Usage = plan.usage
	}
	out := *resp
	f.mu.Unlock()
	writeJSON(w, 200, out)
}

func (f *fakeServer) cancel(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.cancels++
	resp := f.responses[r.PathValue("id")]
	f.mu.Unlock()
	writeJSON(w, 200, resp)
}

func (f *fakeServer) turns(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	turns := make([]map[string]any, 0, len(f.order))
	for _, id := range f.order {
		turns = append(turns, map[string]any{"id": id, "status": f.responses[id].Status})
	}
	writeJSON(w, 200, map[string]any{"object": "list", "turns": turns})
}

func (f *fakeServer) files(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, map[string]any{"object": "list", "files": []uhp.File{
		{ID: "file_1", Object: "file", ContainerID: "cntr_1", Filename: "progress-1.md", Bytes: 10},
		{ID: "file_2", Object: "file", ContainerID: "cntr_1", Filename: "progress-2.md", Bytes: 10},
	}})
}

func (f *fakeServer) postsSnapshot() []fakePost {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakePost(nil), f.posts...)
}
