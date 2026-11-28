package main

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/uhp"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

// fakeUHP is a UHP server small enough to read in one sitting. It answers the
// endpoints codepilot calls, and keeps the rules codepilot leans on: a key it
// has seen gets that key's task back, a Last-Event-ID with a known key carries
// on from the event after it, a second task in a busy session is refused, and
// its harness feed names the task and session of every event.
//
// Tasks do nothing on their own. A test moves them along with say and finish,
// which is what lets it look at codepilot between any two events.
type fakeUHP struct {
	t   *testing.T
	srv *httptest.Server

	mu        sync.Mutex
	caps      uhp.Capabilities
	resumable bool // false: refuse every Last-Event-ID, as a server that forgot the key would
	pageSize  int  // the most sessions one page of the list holds
	tasks     map[string]*fakeTask
	byKey     map[string]*fakeTask
	sessions  map[string]*fakeSession
	order     []string // session ids, oldest first
	feed      []uhpgo.Event
	oldest    int           // the first feed event still held
	wake      chan struct{} // closed and replaced on every change
	posts     []fakePost
	cancels   []string
	n         int
}

type fakePost struct {
	key, lastEventID string
	req              uhp.CreateResponseRequest
}

type fakeTask struct {
	resp    uhp.Response
	session string
	input   string
	text    string
	events  []uhp.Event
}

type fakeSession struct {
	sess  uhp.Session
	turns []string // response ids, oldest first
	files []fakeFile
}

type fakeFile struct{ id, name, content string }

const fakeHarnessID = "chrn_fake"

func newFakeUHP(t *testing.T) *fakeUHP {
	t.Helper()
	f := &fakeUHP{
		t: t,
		caps: uhp.Capabilities{
			Streaming: true, Sessions: true, Cancellation: true, Idempotency: true,
			FilesOutput: true, SessionListing: true,
		},
		resumable: true,
		pageSize:  100,
		tasks:     map[string]*fakeTask{},
		byKey:     map[string]*fakeTask{},
		sessions:  map[string]*fakeSession{},
		wake:      make(chan struct{}),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/uhp", f.discover)
	mux.HandleFunc("GET /v1/harnesses", f.harnesses)
	mux.HandleFunc("GET /v1/harnesses/{id}", f.harness)
	mux.HandleFunc("GET /v1/harnesses/{id}/events", f.feedEvents)
	mux.HandleFunc("POST /v1/responses", f.create)
	mux.HandleFunc("GET /v1/responses/{id}", f.get)
	mux.HandleFunc("POST /v1/responses/{id}/cancel", f.cancel)
	mux.HandleFunc("GET /v1/sessions", f.listSessions)
	mux.HandleFunc("GET /v1/sessions/{id}", f.session)
	mux.HandleFunc("GET /v1/sessions/{id}/turns", f.turns)
	mux.HandleFunc("GET /v1/sessions/{id}/files", f.files)
	mux.HandleFunc("GET /v1/sessions/{id}/files/archive", f.archive)
	mux.HandleFunc("GET /v1/containers/{cid}/files/{fid}/content", f.content)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// changed wakes every stream waiting for something new. The caller holds mu.
func (f *fakeUHP) changed() {
	close(f.wake)
	f.wake = make(chan struct{})
}

func (f *fakeUHP) discover(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	writeFakeJSON(w, http.StatusOK, uhp.Discovery{
		Object: "uhp.discovery", Protocol: "uhp",
		Versions: []string{uhp.Version}, DefaultVersion: uhp.Version,
		ConformanceClass: "extended", Capabilities: f.caps,
	})
}

var theFakeHarness = uhp.Harness{ID: fakeHarnessID, Object: "harness", Name: "Fake", Base: "fake"}

func (f *fakeUHP) harnesses(w http.ResponseWriter, _ *http.Request) {
	writeFakeJSON(w, http.StatusOK, map[string]any{"object": "list", "harnesses": []uhp.Harness{theFakeHarness}})
}

func (f *fakeUHP) harness(w http.ResponseWriter, r *http.Request) {
	if id := r.PathValue("id"); id != fakeHarnessID && id != "fake" {
		writeFakeFault(w, http.StatusNotFound, uhp.CodeHarnessNotFound, uhp.ErrorTypeInvalidRequest)
		return
	}
	writeFakeJSON(w, http.StatusOK, theFakeHarness)
}

func (f *fakeUHP) create(w http.ResponseWriter, r *http.Request) {
	var req uhp.CreateResponseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeFakeFault(w, http.StatusBadRequest, uhp.CodeInvalidInput, uhp.ErrorTypeInvalidRequest)
		return
	}
	if !req.Stream {
		f.t.Errorf("codepilot sent a task without stream: true")
	}
	key, last := r.Header.Get("Idempotency-Key"), r.Header.Get("Last-Event-ID")

	f.mu.Lock()
	f.posts = append(f.posts, fakePost{key: key, lastEventID: last, req: req})
	task, seen := f.byKey[key]
	from := 0
	if last != "" {
		n, err := strconv.Atoi(last)
		if !f.resumable || !seen || err != nil || n+1 > len(task.events) {
			f.mu.Unlock()
			writeFakeFault(w, http.StatusBadRequest, uhp.CodeInvalidInput, uhp.ErrorTypeInvalidRequest)
			return
		}
		from = n + 1
	}
	if !seen {
		session := ""
		if req.PreviousResponseID != nil {
			prev, ok := f.tasks[*req.PreviousResponseID]
			if !ok {
				f.mu.Unlock()
				writeFakeFault(w, http.StatusNotFound, uhp.CodeResponseNotFound, uhp.ErrorTypeInvalidRequest)
				return
			}
			session = prev.session
			if f.busy(session) {
				f.mu.Unlock()
				writeFakeFault(w, http.StatusConflict, uhp.CodeSessionBusy, uhp.ErrorTypeInvalidRequest)
				return
			}
		}
		task = f.start(req, session)
		if key != "" {
			f.byKey[key] = task
		}
	}
	f.mu.Unlock()
	f.streamTask(w, r, task, from)
}

// busy reports whether a session has a task running. The caller holds mu.
func (f *fakeUHP) busy(session string) bool {
	for _, id := range f.sessions[session].turns {
		if !ended(f.tasks[id].resp.Status) {
			return true
		}
	}
	return false
}

// start makes a task, and a session for it when it continues none. The
// caller holds mu.
func (f *fakeUHP) start(req uhp.CreateResponseRequest, session string) *fakeTask {
	f.n++
	input, _ := req.Input.(string)
	now := time.Now().Unix() + int64(f.n) // distinct, so the order is certain
	if session == "" {
		session = fmt.Sprintf("sess_%d", f.n)
		f.sessions[session] = &fakeSession{sess: uhp.Session{
			ID: session, Object: "session", HarnessID: fakeHarnessID, Title: input,
			Status: string(uhp.StatusInProgress), CreatedAt: now, UpdatedAt: now,
		}}
		f.order = append(f.order, session)
	}
	s := f.sessions[session]
	s.sess.UpdatedAt = now
	task := &fakeTask{
		session: session,
		input:   input,
		resp: uhp.Response{
			ID: fmt.Sprintf("resp_%d", f.n), Object: "response", CreatedAt: now,
			Status: uhp.StatusInProgress, Model: "fake-model", Output: []uhp.OutputItem{},
			PreviousResponseID: req.PreviousResponseID,
			Metadata:           map[string]any{"session_id": session, "harness_id": fakeHarnessID},
		},
	}
	f.tasks[task.resp.ID] = task
	s.turns = append(s.turns, task.resp.ID)
	resp := task.resp
	f.emit(task, uhp.Event{Type: uhp.EventResponseCreated, Response: &resp})
	return task
}

// emit adds an event to a task's stream and to the harness feed. The caller
// holds mu.
func (f *fakeUHP) emit(task *fakeTask, ev uhp.Event) {
	ev.SequenceNumber = len(task.events)
	task.events = append(task.events, ev)
	on := ev
	on.SequenceNumber = len(f.feed)
	f.feed = append(f.feed, uhpgo.Event{Event: on, ResponseID: task.resp.ID, SessionID: task.session})
	f.changed()
}

// say has a task write some text.
func (f *fakeUHP) say(id, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	task := f.tasks[id]
	task.text += text
	f.emit(task, uhp.Event{Type: uhp.EventOutputTextDelta, Delta: text, ItemID: "msg_" + id})
}

// finish ends a task. Ending one twice changes nothing.
func (f *fakeUHP) finish(id string, status uhp.ResponseStatus) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.finishLocked(f.tasks[id], status)
}

func (f *fakeUHP) finishLocked(task *fakeTask, status uhp.ResponseStatus) {
	if ended(task.resp.Status) {
		return
	}
	task.resp.Status = status
	if task.text != "" {
		task.resp.Output = []uhp.OutputItem{{
			ID: "msg_" + task.resp.ID, Type: "message", Role: "assistant",
			Content: []uhp.ContentPart{{Type: "output_text", Text: task.text}},
		}}
	}
	f.sessions[task.session].sess.Status = string(status)
	resp := task.resp
	f.emit(task, uhp.Event{Type: terminalEvent(status), Response: &resp})
}

// addFile puts a file in a session, as if the agent had written it.
func (f *fakeUHP) addFile(session, name, content string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	id := fmt.Sprintf("file_%d", f.n)
	s := f.sessions[session]
	s.files = append(s.files, fakeFile{id: id, name: name, content: content})
	return id
}

// streamTask writes a task's stream from `from` until its terminal event.
func (f *fakeUHP) streamTask(w http.ResponseWriter, r *http.Request, task *fakeTask, from int) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	w.(http.Flusher).Flush()
	next := from
	for {
		f.mu.Lock()
		evs := slices.Clone(task.events[next:])
		wake := f.wake
		f.mu.Unlock()
		for _, ev := range evs {
			writeFakeSSE(w, strconv.Itoa(ev.SequenceNumber), ev)
			next++
			if ev.IsTerminal() {
				return
			}
		}
		select {
		case <-wake:
		case <-r.Context().Done():
			return
		}
	}
}

// feedEvents is the harness feed: every task's events, numbered by the feed.
func (f *fakeUHP) feedEvents(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	next := f.oldest
	if last := r.Header.Get("Last-Event-ID"); last != "" {
		n, err := strconv.Atoi(last)
		if err != nil || n+1 < f.oldest {
			f.mu.Unlock()
			writeFakeFault(w, http.StatusBadRequest, uhpgo.CodeEventGap, uhp.ErrorTypeInvalidRequest)
			return
		}
		next = n + 1
	}
	f.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	w.(http.Flusher).Flush()
	for {
		f.mu.Lock()
		var evs []uhpgo.Event
		if next < len(f.feed) {
			evs = slices.Clone(f.feed[next:])
		}
		wake := f.wake
		f.mu.Unlock()
		for _, ev := range evs {
			writeFakeSSE(w, strconv.Itoa(ev.SequenceNumber), ev)
			next++
		}
		select {
		case <-wake:
		case <-r.Context().Done():
			return
		}
	}
}

func (f *fakeUHP) get(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	task, ok := f.tasks[r.PathValue("id")]
	if !ok {
		writeFakeFault(w, http.StatusNotFound, uhp.CodeResponseNotFound, uhp.ErrorTypeInvalidRequest)
		return
	}
	writeFakeJSON(w, http.StatusOK, task.resp)
}

func (f *fakeUHP) cancel(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := r.PathValue("id")
	f.cancels = append(f.cancels, id)
	task, ok := f.tasks[id]
	if !ok {
		writeFakeFault(w, http.StatusNotFound, uhp.CodeResponseNotFound, uhp.ErrorTypeInvalidRequest)
		return
	}
	f.finishLocked(task, uhp.StatusCancelled)
	writeFakeJSON(w, http.StatusOK, task.resp)
}

func (f *fakeUHP) listSessions(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	start, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	limit = min(cmpOr(limit, 20), f.pageSize)
	newest := slices.Clone(f.order)
	slices.Reverse(newest)
	page := uhp.SessionList{Sessions: []uhp.Session{}}
	for i := start; i < len(newest) && i < start+limit; i++ {
		page.Sessions = append(page.Sessions, f.sessions[newest[i]].sess)
	}
	if start+limit < len(newest) {
		next := strconv.Itoa(start + limit)
		page.NextCursor = &next
	}
	writeFakeJSON(w, http.StatusOK, page)
}

func cmpOr(v, fallback int) int {
	if v > 0 {
		return v
	}
	return fallback
}

func (f *fakeUHP) session(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sessions[r.PathValue("id")]
	if !ok {
		writeFakeFault(w, http.StatusNotFound, uhp.CodeSessionNotFound, uhp.ErrorTypeInvalidRequest)
		return
	}
	writeFakeJSON(w, http.StatusOK, s.sess)
}

func (f *fakeUHP) turns(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sessions[r.PathValue("id")]
	if !ok {
		writeFakeFault(w, http.StatusNotFound, uhp.CodeSessionNotFound, uhp.ErrorTypeInvalidRequest)
		return
	}
	turns := []uhp.TurnItem{}
	for _, id := range s.turns {
		task := f.tasks[id]
		turns = append(turns, uhp.TurnItem{
			ID: id, Status: task.resp.Status, Model: "fake-model", User: task.input,
			Assistant: task.text, CreatedAt: task.resp.CreatedAt,
		})
	}
	writeFakeJSON(w, http.StatusOK, map[string]any{"turns": turns})
}

func (f *fakeUHP) files(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	session := r.PathValue("id")
	s, ok := f.sessions[session]
	if !ok {
		writeFakeFault(w, http.StatusNotFound, uhp.CodeSessionNotFound, uhp.ErrorTypeInvalidRequest)
		return
	}
	out := []uhp.File{}
	for _, file := range s.files {
		out = append(out, uhp.File{
			ID: file.id, Object: "file", ContainerID: "cntr_" + session,
			Filename: file.name, Bytes: int64(len(file.content)),
		})
	}
	writeFakeJSON(w, http.StatusOK, map[string]any{"files": out})
}

func (f *fakeUHP) archive(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	s, ok := f.sessions[r.PathValue("id")]
	var files []fakeFile
	if ok {
		files = slices.Clone(s.files)
	}
	f.mu.Unlock()
	if !ok {
		writeFakeFault(w, http.StatusNotFound, uhp.CodeSessionNotFound, uhp.ErrorTypeInvalidRequest)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	zw := zip.NewWriter(w)
	for _, file := range files {
		entry, _ := zw.Create(file.name)
		_, _ = entry.Write([]byte(file.content))
	}
	_ = zw.Close()
}

func (f *fakeUHP) content(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	session := strings.TrimPrefix(r.PathValue("cid"), "cntr_")
	if s, ok := f.sessions[session]; ok {
		for _, file := range s.files {
			if file.id == r.PathValue("fid") {
				// The type the name suggests, the way a real server sends it,
				// so the test can see codepilot not pass it on.
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte(file.content))
				return
			}
		}
	}
	writeFakeFault(w, http.StatusNotFound, uhp.CodeFileNotFound, uhp.ErrorTypeInvalidRequest)
}

// Accessors, each under the lock.

func (f *fakeUHP) postList() []fakePost {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.posts)
}

func (f *fakeUHP) cancelList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.cancels)
}

func (f *fakeUHP) taskCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.tasks)
}

func (f *fakeUHP) status(id string) uhp.ResponseStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tasks[id].resp.Status
}

func (f *fakeUHP) set(change func(f *fakeUHP)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

func writeFakeSSE(w http.ResponseWriter, id string, ev any) {
	data, _ := json.Marshal(ev)
	var kind string
	switch e := ev.(type) {
	case uhp.Event:
		kind = e.Type
	case uhpgo.Event:
		kind = e.Type
	}
	_, _ = fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", id, kind, data)
	w.(http.Flusher).Flush()
}

func writeFakeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeFakeFault(w http.ResponseWriter, status int, code, typ string) {
	writeFakeJSON(w, status, uhp.ErrorEnvelope{Error: uhp.Error{Type: typ, Code: code, Message: "the fake says " + code}})
}
