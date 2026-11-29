package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/uhp"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

// fakeServer is a UHP server small enough to read in one sitting. It answers
// what agent-team calls and keeps the rules agent-team leans on: a key it has
// seen gets the first request's task back, a continuation runs in its
// session and on that session's harness only, input files land in the
// session's directory, and a session lists the files its tasks wrote, by the
// path they were written at.
//
// Two of uhpd's habits are kept on purpose, because agent-team has to cope
// with them: a task's files are recorded when the task ends, not as they are
// written, and a cancel is answered before the task has stopped.
type fakeServer struct {
	t   *testing.T
	srv *httptest.Server

	mu        sync.Mutex
	caps      uhp.Capabilities
	harnesses []*fakeHarness
	tasks     map[string]*fakeRun // by response id
	byKey     map[string]*fakeRun
	sessions  map[string]*fakeSession
	uploads   map[string]fakeUpload
	posts     []fakePost
	created   []uhp.HarnessCreate
	deleted   []string
	cancels   []string
	n         int

	// agent decides what every task does. It is called with the lock held.
	agent func(turn fakeTurn) fakeReply
	// dropCreate makes the n-th harness create (1-based) succeed and then
	// lose its answer, as a broken connection would.
	dropCreate int
	// hangDelete makes every harness delete wait until its request ends.
	hangDelete bool
	deletes    int // deletes asked for, hung or not
	// failCreate makes the n-th harness create (1-based) make the harness and
	// then answer 502, as a proxy in front of the server might.
	failCreate int
	// cancelDelay is how long a cancelled task takes to stop.
	cancelDelay time.Duration
	// failGets makes every read of a task fail with a server error.
	failGets bool
	// maxUpload refuses an upload larger than this many bytes; 0 takes any.
	maxUpload int
	// filesDelay holds every listing of a session's files this long, and
	// filesCalls counts the listings asked for.
	filesDelay time.Duration
	filesCalls int
}

type fakeHarness struct {
	h      uhpgo.Harness
	models []uhp.Model
}

type fakeSession struct {
	id, harness string
	disk        map[string]string // what is in its directory, inputs included
	files       []*fakeFile       // what its tasks wrote, in order
}

type fakeFile struct {
	id, path string
	created  int64
}

type fakeUpload struct{ name, data string }

// fakeTurn is what one task shows its agent.
type fakeTurn struct {
	Teammate     string // the teammate, from its harness's name; "" for the planner
	System       string // the harness's system prompt
	Instructions string
	Text         string
	Files        map[string]string // the input files, by name
	Disk         map[string]string // the session's directory as the task begins
	Continues    bool
	Model        string
}

// fakeReply is what a task does.
type fakeReply struct {
	answer string
	write  map[string]string // files it writes, by path
	end    uhp.ResponseStatus
	code   string
	reason string
	refuse *fakeRefusal
	remove []string // files it deletes, by path; the session still lists them
	block  bool     // it runs until it is cancelled or released
	drop   bool     // its stream stops after the event that names it
	usage  *uhp.Usage
}

type fakeRefusal struct {
	status int
	code   string
	typ    string
}

type fakePost struct {
	key string
	req uhp.CreateResponseRequest
	// files is the input files the request carried, by name, with content.
	files map[string]string
	text  string
}

type fakeRun struct {
	reply fakeReply
	resp  uhp.Response
	sess  *fakeSession
	done  chan struct{}
}

var (
	notFound    = &fakeRefusal{http.StatusNotFound, uhp.CodeHarnessNotFound, uhp.ErrorTypeInvalidRequest}
	badInput    = &fakeRefusal{http.StatusBadRequest, uhp.CodeInvalidInput, uhp.ErrorTypeInvalidRequest}
	mismatch    = &fakeRefusal{http.StatusConflict, uhp.CodeHarnessMismatch, uhp.ErrorTypeInvalidRequest}
	unavailable = &fakeRefusal{http.StatusServiceUnavailable, uhp.CodeHarnessUnavailable, uhp.ErrorTypeServerError}
)

func newFake(t *testing.T, agent func(fakeTurn) fakeReply) *fakeServer {
	t.Helper()
	f := &fakeServer{
		t: t,
		caps: uhp.Capabilities{
			Streaming: true, Sessions: true, Cancellation: true, Idempotency: true,
			FilesInput: true, FilesOutput: true, HarnessManagement: true,
		},
		tasks:       make(map[string]*fakeRun),
		byKey:       make(map[string]*fakeRun),
		cancelDelay: 20 * time.Millisecond,
		sessions:    make(map[string]*fakeSession),
		uploads:     make(map[string]fakeUpload),
		agent:       agent,
	}
	f.harnesses = []*fakeHarness{builtin("claude-code", "Claude Code", "claude-sonnet-5"), builtin("codex", "Codex CLI", "gpt-5.5")}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/uhp", f.discover)
	mux.HandleFunc("GET /v1/harnesses", f.list)
	mux.HandleFunc("POST /v1/harnesses", f.createHarness)
	mux.HandleFunc("GET /v1/harnesses/{id}", f.harness)
	mux.HandleFunc("DELETE /v1/harnesses/{id}", f.deleteHarness)
	mux.HandleFunc("GET /v1/harnesses/{id}/models", f.models)
	mux.HandleFunc("POST /v1/responses", f.create)
	mux.HandleFunc("GET /v1/responses/{id}", f.get)
	mux.HandleFunc("POST /v1/responses/{id}/cancel", f.cancel)
	mux.HandleFunc("GET /v1/sessions", f.listSessions)
	mux.HandleFunc("POST /v1/sessions/{id}/cancel", f.cancelSession)
	mux.HandleFunc("GET /v1/sessions/{id}/files", f.files)
	mux.HandleFunc("GET /v1/containers/{cid}/files/{fid}/content", f.download)
	mux.HandleFunc("POST /v1/files", f.upload)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(func() {
		f.release()
		f.srv.Close()
	})
	return f
}

// builtin is a ready harness the server starts with, with its base as its
// alias, the way uhpd's are.
func builtin(base, name, model string) *fakeHarness {
	return &fakeHarness{
		h: uhpgo.Harness{
			Harness: uhp.Harness{ID: "chrn_" + base, Object: "harness", Name: name, Base: base, DefaultModel: model},
			Status:  uhpgo.HarnessReady,
		},
		models: []uhp.Model{{ID: model, Available: true, Default: true}},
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

// find resolves an id or a base name, the way uhpd resolves an alias. The
// caller holds mu.
func (f *fakeServer) find(id string) *fakeHarness {
	for _, fh := range f.harnesses {
		if fh.h.ID == id {
			return fh
		}
	}
	for _, fh := range f.harnesses {
		if fh.h.Base == id && strings.HasPrefix(fh.h.ID, "chrn_") && !strings.HasPrefix(fh.h.ID, "chrn_made") {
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
	writeJSON(w, http.StatusOK, uhp.HarnessModels{HarnessID: fh.h.ID, Default: fh.h.DefaultModel, Models: fh.models})
}

func (f *fakeServer) createHarness(w http.ResponseWriter, r *http.Request) {
	var spec uhp.HarnessCreate
	if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
		writeFault(w, badInput)
		return
	}
	f.mu.Lock()
	f.created = append(f.created, spec)
	if !slices.Contains([]string{"claude-code", "codex", "pi"}, spec.Base) {
		f.mu.Unlock()
		writeFault(w, &fakeRefusal{http.StatusUnprocessableEntity, uhp.CodeUnsupportedBase, uhp.ErrorTypeInvalidRequest})
		return
	}
	fh := &fakeHarness{h: uhpgo.Harness{
		Harness: uhp.Harness{
			ID: fmt.Sprintf("chrn_made%d", len(f.created)), Object: "harness", Name: spec.Name, Base: spec.Base,
			DefaultModel: spec.DefaultModel, SystemPrompt: spec.SystemPrompt,
		},
		Status: uhpgo.HarnessReady,
	}}
	f.harnesses = append(f.harnesses, fh)
	drop := f.dropCreate == len(f.created)
	fail := f.failCreate == len(f.created)
	f.mu.Unlock()
	if fail {
		writeFault(w, &fakeRefusal{http.StatusBadGateway, "bad_gateway", uhp.ErrorTypeServerError})
		return
	}
	if drop {
		// The harness is made; the answer never arrives.
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
		return
	}
	writeJSON(w, http.StatusOK, fh.h)
}

func (f *fakeServer) deleteHarness(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.deletes++
	if f.hangDelete {
		f.mu.Unlock()
		<-r.Context().Done()
		return
	}
	defer f.mu.Unlock()
	id := r.PathValue("id")
	i := slices.IndexFunc(f.harnesses, func(fh *fakeHarness) bool { return fh.h.ID == id })
	if i < 0 {
		writeFault(w, notFound)
		return
	}
	f.harnesses = slices.Delete(f.harnesses, i, i+1)
	f.deleted = append(f.deleted, id)
	writeJSON(w, http.StatusOK, uhp.Deleted{ID: id, Deleted: true})
}

func (f *fakeServer) create(w http.ResponseWriter, r *http.Request) {
	var req uhp.CreateResponseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeFault(w, badInput)
		return
	}
	harnessID, _ := req.Metadata["harness_id"].(string)
	key := r.Header.Get("Idempotency-Key")

	f.mu.Lock()
	text, files := f.inputOf(req)
	f.posts = append(f.posts, fakePost{key: key, req: req, files: files, text: text})
	run, seen := f.byKey[key]
	if !seen {
		var refusal *fakeRefusal
		run, refusal = f.start(req, harnessID, text, files)
		if refusal != nil {
			f.mu.Unlock()
			writeFault(w, refusal)
			return
		}
		if key != "" {
			f.byKey[key] = run
		}
	}
	first := run.resp
	first.Status = uhp.StatusInProgress
	first.Output = []uhp.OutputItem{}
	f.mu.Unlock()

	if !req.Stream {
		select {
		case <-run.done:
		case <-r.Context().Done():
			return
		}
		f.mu.Lock()
		last := run.resp
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, last)
		return
	}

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
	if run.reply.drop {
		return
	}
	if run.reply.answer != "" {
		emit(uhp.Event{Type: uhp.EventOutputItemAdded, Item: &uhp.OutputItem{ID: "msg_1", Type: "message", Role: "assistant"}})
		emit(uhp.Event{Type: uhp.EventOutputTextDelta, ItemID: "msg_1", Delta: run.reply.answer})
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

// inputOf is a request's text, and the input files it carries resolved to
// their content. The caller holds mu.
func (f *fakeServer) inputOf(req uhp.CreateResponseRequest) (string, map[string]string) {
	if s, ok := req.Input.(string); ok {
		return s, nil
	}
	data, _ := json.Marshal(req.Input)
	var msgs []inputMessage
	if err := json.Unmarshal(data, &msgs); err != nil {
		f.t.Errorf("an input that is neither a string nor messages: %s", data)
	}
	var text strings.Builder
	files := make(map[string]string)
	for _, m := range msgs {
		if m.Role != "user" {
			f.t.Errorf("an input message with role %q; a server refuses anything but user", m.Role)
		}
		for _, p := range m.Content {
			switch p.Type {
			case "input_text":
				text.WriteString(p.Text)
			case "input_file":
				up, ok := f.uploads[p.FileID]
				if !ok {
					f.t.Errorf("an input_file naming %q, which was never uploaded", p.FileID)
				}
				name := p.Filename
				if name == "" {
					name = up.name
				}
				files[name] = up.data
			}
		}
	}
	return text.String(), files
}

// start makes a task, or says why the server refuses it. The caller holds mu.
func (f *fakeServer) start(req uhp.CreateResponseRequest, harnessID, text string, files map[string]string) (*fakeRun, *fakeRefusal) {
	fh := f.find(harnessID)
	if fh == nil {
		return nil, notFound
	}
	var sess *fakeSession
	if req.PreviousResponseID != nil {
		prev, ok := f.tasks[*req.PreviousResponseID]
		if !ok {
			return nil, &fakeRefusal{http.StatusNotFound, uhp.CodeResponseNotFound, uhp.ErrorTypeInvalidRequest}
		}
		sess = f.sessions[prev.resp.Metadata["session_id"].(string)]
		if sess.harness != fh.h.ID {
			return nil, mismatch
		}
	} else {
		f.n++
		sess = &fakeSession{id: fmt.Sprintf("sess_%d", f.n), harness: fh.h.ID, disk: make(map[string]string)}
		f.sessions[sess.id] = sess
	}
	for name, data := range files {
		sess.disk[name] = data
	}
	teammate := ""
	if rest, ok := strings.CutPrefix(fh.h.Name, harnessPrefix); ok {
		teammate = rest[strings.IndexByte(rest, ' ')+1:]
	}
	reply := f.agent(fakeTurn{
		Teammate: teammate, System: fh.h.SystemPrompt, Instructions: req.Instructions, Text: text,
		Files: files, Disk: maps.Clone(sess.disk), Continues: req.PreviousResponseID != nil, Model: req.Model,
	})
	if reply.refuse != nil {
		return nil, reply.refuse
	}
	f.n++
	run := &fakeRun{
		reply: reply,
		sess:  sess,
		done:  make(chan struct{}),
		resp: uhp.Response{
			ID: fmt.Sprintf("resp_%d", f.n), Object: "response", Status: uhp.StatusInProgress,
			Model: "fake-model", Output: []uhp.OutputItem{}, PreviousResponseID: req.PreviousResponseID,
			Metadata: map[string]any{"session_id": sess.id},
		},
	}
	f.tasks[run.resp.ID] = run
	if !reply.block {
		end := reply.end
		if end == "" {
			end = uhp.StatusCompleted
		}
		f.finish(run, end)
	}
	return run, nil
}

// finish ends a task, once, and records the files it wrote, which is when
// uhpd records them too. The caller holds mu.
func (f *fakeServer) finish(run *fakeRun, end uhp.ResponseStatus) {
	select {
	case <-run.done:
		return
	default:
	}
	sess := run.sess
	for _, p := range slices.Sorted(maps.Keys(run.reply.write)) {
		sess.disk[p] = run.reply.write[p]
		i := slices.IndexFunc(sess.files, func(ff *fakeFile) bool { return ff.path == p })
		if i < 0 {
			sess.files = append(sess.files, &fakeFile{id: fmt.Sprintf("file_%s_%d", sess.id, len(sess.files)), path: p})
			i = len(sess.files) - 1
		}
		sess.files[i].created = time.Now().Unix()
	}
	for _, p := range run.reply.remove {
		delete(sess.disk, p)
	}
	run.resp.Status = end
	if run.reply.answer != "" {
		run.resp.Output = []uhp.OutputItem{{
			ID: "msg_1", Type: "message", Role: "assistant",
			Content: []uhp.ContentPart{{Type: "output_text", Text: run.reply.answer}},
		}}
	}
	switch end {
	case uhp.StatusIncomplete:
		run.resp.IncompleteDetails = map[string]any{"reason": run.reply.reason}
	case uhp.StatusFailed:
		run.resp.Error = &uhp.Error{Type: uhp.ErrorTypeHarness, Code: run.reply.code, Message: "the agent fell over"}
	}
	run.resp.Usage = run.reply.usage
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
	if f.failGets {
		writeFault(w, &fakeRefusal{http.StatusInternalServerError, "server_error", uhp.ErrorTypeServerError})
		return
	}
	run, ok := f.tasks[r.PathValue("id")]
	if !ok {
		writeFault(w, &fakeRefusal{http.StatusNotFound, uhp.CodeResponseNotFound, uhp.ErrorTypeInvalidRequest})
		return
	}
	writeJSON(w, http.StatusOK, run.resp)
}

// cancel takes the request at once and answers with the task still running;
// the task stops a little later, the way uhpd's does.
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
	f.stopLater(run)
	writeJSON(w, http.StatusOK, run.resp)
}

func (f *fakeServer) cancelSession(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := r.PathValue("id")
	f.cancels = append(f.cancels, id)
	for _, run := range f.tasks {
		if run.resp.Metadata["session_id"] == id {
			f.stopLater(run)
		}
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `{}`)
}

// listSessions answers GET /v1/sessions, filtered by harness.
func (f *fakeServer) listSessions(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := uhp.SessionList{Sessions: []uhp.Session{}}
	for _, id := range slices.Sorted(maps.Keys(f.sessions)) {
		if sess := f.sessions[id]; r.URL.Query().Get("harness") == "" || sess.harness == r.URL.Query().Get("harness") {
			out.Sessions = append(out.Sessions, uhp.Session{ID: sess.id, Object: "session", HarnessID: sess.harness})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// stopLater cancels a task after cancelDelay. The caller holds mu.
func (f *fakeServer) stopLater(run *fakeRun) {
	time.AfterFunc(f.cancelDelay, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.finish(run, uhp.StatusCancelled)
	})
}

func (f *fakeServer) files(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.filesCalls++
	delay := f.filesDelay
	f.mu.Unlock()
	if !pause(r, delay) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	sess, ok := f.sessions[r.PathValue("id")]
	if !ok {
		writeFault(w, &fakeRefusal{http.StatusNotFound, uhp.CodeSessionNotFound, uhp.ErrorTypeInvalidRequest})
		return
	}
	out := []uhp.File{}
	for _, ff := range sess.files {
		out = append(out, uhp.File{
			ID: ff.id, Object: "file", ContainerID: "cntr_" + strings.TrimPrefix(sess.id, "sess_"),
			Filename: ff.path, Bytes: int64(len(sess.disk[ff.path])), CreatedAt: ff.created,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": out})
}

// download serves a file's bytes as they are now, which is what a server
// that keeps files on disk does: an input written over a file a task wrote
// earlier is what comes back, and a file deleted since is not found.
func (f *fakeServer) download(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sess := f.sessions["sess_"+strings.TrimPrefix(r.PathValue("cid"), "cntr_")]
	if sess != nil {
		for _, ff := range sess.files {
			if _, there := sess.disk[ff.path]; there && ff.id == r.PathValue("fid") {
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = io.WriteString(w, sess.disk[ff.path])
				return
			}
		}
	}
	writeFault(w, &fakeRefusal{http.StatusNotFound, uhp.CodeFileNotFound, uhp.ErrorTypeInvalidRequest})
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
	if f.maxUpload > 0 && len(data) > f.maxUpload {
		writeFault(w, &fakeRefusal{http.StatusRequestEntityTooLarge, uhp.CodeFileTooLarge, uhp.ErrorTypeInvalidRequest})
		return
	}
	id := fmt.Sprintf("file_up_%d", len(f.uploads)+1)
	f.uploads[id] = fakeUpload{name: header.Filename, data: string(data)}
	writeJSON(w, http.StatusOK, uhp.File{ID: id, Object: "file", Filename: header.Filename, Bytes: int64(len(data))})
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

func (f *fakeServer) deletedSoFar() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deleted...)
}

func (f *fakeServer) cancelsSoFar() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cancels...)
}

func (f *fakeServer) set(fn func(f *fakeServer)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// teammatePosts is the task requests sent to one teammate, in order.
func (f *fakeServer) teammatePosts(name string) []fakePost {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakePost
	for _, p := range f.posts {
		id, _ := p.req.Metadata["harness_id"].(string)
		for _, spec := range f.created {
			if strings.HasSuffix(spec.Name, " "+name) && f.idOf(spec.Name) == id {
				out = append(out, p)
			}
		}
	}
	return out
}

// idOf is the id of the harness made with a name, made or since deleted.
// The caller holds mu.
func (f *fakeServer) idOf(name string) string {
	for i, spec := range f.created {
		if spec.Name == name {
			return fmt.Sprintf("chrn_made%d", i+1)
		}
	}
	return ""
}

// pause waits d, or until the request ends, and reports whether it waited.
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

// runTeam runs the command against f, with --out in dir and the waits
// shortened. It returns the exit status, stdout and stderr.
func runTeam(t *testing.T, f *fakeServer, dir, stdin string, signals <-chan os.Signal, args ...string) (int, string, string) {
	t.Helper()
	return runTeamOn(t, f, dir, strings.NewReader(stdin), signals, args...)
}

// runTeamOn is runTeam with the person's input as a reader, for a test that
// holds it open.
func runTeamOn(t *testing.T, f *fakeServer, dir string, stdin io.Reader, signals <-chan os.Signal, args ...string) (int, string, string) {
	t.Helper()
	env := map[string]string{"UHP_BASE_URL": f.srv.URL, "UHP_API_KEY": "test-key"}
	args = append([]string{"--out", dir + "/agent-team.zip"}, args...)
	var stdout, stderr bytes.Buffer
	code := run(args, func(k string) string { return env[k] }, signals, stdin, &stdout, &stderr, quick)
	return code, stdout.String(), stderr.String()
}

// turnCount is how many tasks the fake has started for teammates.
func (f *fakeServer) turnCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, p := range f.posts {
		if id, _ := p.req.Metadata["harness_id"].(string); strings.HasPrefix(id, "chrn_made") {
			n++
		}
	}
	return n
}

func quick(t *team) {
	t.retryBase, t.retryMax, t.pollEvery = time.Millisecond, 5*time.Millisecond, time.Millisecond
	t.client.RetryBase = time.Millisecond // the client retries a server error itself
}
