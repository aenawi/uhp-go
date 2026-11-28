package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/uhp"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

// rig is codepilot in front of a fake UHP server, with a browser per user.
type rig struct {
	t    *testing.T
	fake *fakeUHP
	app  *app
	srv  *httptest.Server
	logs *syncBuffer
}

// syncBuffer is a log that the race detector does not mind being written by
// handlers and read by the test.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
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

// rigOption changes the fake server or codepilot before either serves a
// request, so that no test changes a setting a handler might be reading.
type rigOption struct {
	fake func(*fakeUHP)
	app  func(*app)
}

func onFake(change func(*fakeUHP)) rigOption { return rigOption{fake: change} }
func onApp(change func(*app)) rigOption      { return rigOption{app: change} }

func newRig(t *testing.T, opts ...rigOption) *rig {
	t.Helper()
	f := newFakeUHP(t)
	for _, o := range opts {
		if o.fake != nil {
			f.set(o.fake)
		}
	}
	client := uhp.NewClient(f.srv.URL, "uhp-secret-key")
	client.RetryBase = time.Millisecond
	owners, err := openOwners("")
	if err != nil {
		t.Fatal(err)
	}
	static, err := fs.Sub(webFiles, "web")
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	f.mu.Lock()
	caps := f.caps
	f.mu.Unlock()
	a := &app{
		client: client, caps: caps, harness: "fake", maxStep: -1,
		owners: owners, signins: newSignins(), static: static, log: log.New(logs, "", 0),
		keepAlive: time.Hour, pollEvery: 5 * time.Millisecond, namingWait: 5 * time.Second,
	}
	for _, o := range opts {
		if o.app != nil {
			o.app(a)
		}
	}
	srv := httptest.NewServer(a.handler())
	t.Cleanup(srv.Close)
	return &rig{t: t, fake: f, app: a, srv: srv, logs: logs}
}

// browser is one signed-in user.
type browser struct {
	t      *testing.T
	base   string
	cookie string
	client *http.Client
}

func (r *rig) signIn(user string) *browser {
	r.t.Helper()
	b := &browser{t: r.t, base: r.srv.URL, client: &http.Client{Timeout: 10 * time.Second}}
	resp := b.do(http.MethodPost, "/api/login", map[string]string{"user": user}, nil)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		r.t.Fatalf("signing in as %s: %s", user, resp.Status)
	}
	for _, c := range resp.Cookies() {
		if c.Name == cookieName {
			if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode {
				r.t.Errorf("sign-in cookie %+v: want HttpOnly and SameSite=Strict", c)
			}
			b.cookie = c.Value
		}
	}
	if b.cookie == "" {
		r.t.Fatal("signing in set no cookie")
	}
	return b
}

func (b *browser) do(method, path string, body any, header map[string]string) *http.Response {
	b.t.Helper()
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			b.t.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, b.base+path, rd)
	if err != nil {
		b.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if b.cookie != "" {
		req.AddCookie(&http.Cookie{Name: cookieName, Value: b.cookie})
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := b.client.Do(req)
	if err != nil {
		b.t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

// status sends a request and returns its status, reading and closing the body.
func (b *browser) status(method, path string, body any) int {
	b.t.Helper()
	resp := b.do(method, path, body, nil)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

func (b *browser) getJSON(path string, out any) int {
	b.t.Helper()
	resp := b.do(http.MethodGet, path, nil, nil)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusOK && out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			b.t.Fatalf("GET %s: %v", path, err)
		}
	}
	return resp.StatusCode
}

// send posts a message and returns codepilot's answer, an open event stream
// when it was accepted.
func (b *browser) send(text, session, messageID string) *http.Response {
	b.t.Helper()
	return b.do(http.MethodPost, "/api/messages",
		map[string]string{"text": text, "session_id": session, "message_id": messageID}, nil)
}

// stream is an event stream from codepilot, read frame by frame.
type stream struct {
	t    *testing.T
	resp *http.Response
	br   *bufio.Reader
}

func openStream(t *testing.T, resp *http.Response) *stream {
	t.Helper()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("want an event stream, got %s: %s", resp.Status, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type %q, want text/event-stream", ct)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return &stream{t: t, resp: resp, br: bufio.NewReader(resp.Body)}
}

// rawFrame is one frame as it was written, comments included.
type rawFrame struct {
	id      string
	hasID   bool
	event   string
	data    string
	comment string
}

// frame reads the next frame, or returns io.EOF at the end of the stream.
func (s *stream) frame() (rawFrame, error) {
	var f rawFrame
	var data []string
	seen := false
	for {
		line, err := s.br.ReadString('\n')
		if err != nil {
			if seen {
				return f, io.ErrUnexpectedEOF
			}
			return f, err
		}
		line = strings.TrimSuffix(line, "\n")
		if line == "" {
			if !seen {
				continue
			}
			f.data = strings.Join(data, "\n")
			return f, nil
		}
		seen = true
		if strings.HasPrefix(line, ":") {
			f.comment = strings.TrimSpace(strings.TrimPrefix(line, ":"))
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "id":
			f.id, f.hasID = value, true
		case "event":
			f.event = value
		case "data":
			data = append(data, value)
		default:
			s.t.Errorf("unexpected field %q in %q", field, line)
		}
	}
}

// next reads the next event, skipping keep-alives.
func (s *stream) next() rawFrame {
	s.t.Helper()
	for {
		f, err := s.frame()
		if err != nil {
			s.t.Fatalf("reading the stream: %v", err)
		}
		if f.comment == "" {
			return f
		}
	}
}

// event reads the next event and decodes its data.
func (s *stream) event() (rawFrame, uhpgo.Event) {
	s.t.Helper()
	f := s.next()
	var ev uhpgo.Event
	if err := json.Unmarshal([]byte(f.data), &ev); err != nil {
		s.t.Fatalf("event %q: %v: %s", f.event, err, f.data)
	}
	return f, ev
}

// ends checks the stream ends here.
func (s *stream) ends() {
	s.t.Helper()
	for {
		f, err := s.frame()
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			s.t.Fatalf("reading the stream: %v", err)
		}
		if f.comment == "" {
			s.t.Fatalf("expected the end of the stream, got %+v", f)
		}
	}
}

const (
	msgA = "aaaaaaaaaaaaaaaaaaaaaaaa"
	msgB = "bbbbbbbbbbbbbbbbbbbbbbbb"
	msgC = "cccccccccccccccccccccccc"
)

// start sends a message in a new conversation and reads its first event,
// returning the stream, the task and the session.
func start(t *testing.T, b *browser, text, messageID string) (*stream, string, string) {
	t.Helper()
	s := openStream(t, b.send(text, "", messageID))
	f, ev := s.event()
	if f.event != uhp.EventResponseCreated || f.id != "0" || ev.Response == nil {
		t.Fatalf("first frame = %+v, want response.created with id 0", f)
	}
	return s, ev.Response.ID, sessionOf(ev.Response)
}

func TestAnAnswerStreamsAsItIsWritten(t *testing.T) {
	r := newRig(t)
	alice := r.signIn("alice")
	s, id, session := start(t, alice, "write a haiku", msgA)

	// Each event reaches the page while the task is still running, which is
	// the difference between a stream and one late reply.
	r.fake.say(id, "Autumn ")
	if f, ev := s.event(); f.event != uhp.EventOutputTextDelta || ev.Delta != "Autumn " || f.id != "1" {
		t.Fatalf("frame = %+v, want the first delta, id 1", f)
	}
	r.fake.say(id, "moon")
	if f, ev := s.event(); ev.Delta != "moon" || f.id != "2" {
		t.Fatalf("frame = %+v, want the second delta, id 2", f)
	}
	r.fake.finish(id, uhp.StatusCompleted)
	f, ev := s.event()
	if f.event != uhp.EventResponseCompleted || ev.Response.Status != uhp.StatusCompleted {
		t.Fatalf("frame = %+v, want response.completed", f)
	}
	s.ends()

	posts := r.fake.postList()
	if len(posts) != 1 {
		t.Fatalf("%d POSTs, want 1", len(posts))
	}
	if posts[0].key != idempotencyKey("alice", msgA) {
		t.Errorf("Idempotency-Key %q, want the one derived from alice and her message id", posts[0].key)
	}
	if h, _ := posts[0].req.Metadata["harness_id"].(string); h != "fake" {
		t.Errorf("harness_id %q, want fake", h)
	}

	var list struct{ Sessions []sessionView }
	alice.getJSON("/api/sessions", &list)
	if len(list.Sessions) != 1 || list.Sessions[0].ID != session || list.Sessions[0].Title != "write a haiku" {
		t.Errorf("alice's sessions = %+v, want the one she started", list.Sessions)
	}
}

func TestAFollowUpContinuesTheConversation(t *testing.T) {
	r := newRig(t)
	alice := r.signIn("alice")
	s, id, session := start(t, alice, "first", msgA)
	r.fake.finish(id, uhp.StatusCompleted)
	s.event()
	s.ends()

	s2 := openStream(t, alice.send("second", session, msgB))
	_, ev := s2.event()
	if got := sessionOf(ev.Response); got != session {
		t.Errorf("the follow-up ran in %q, want %q", got, session)
	}
	posts := r.fake.postList()
	last := posts[len(posts)-1].req
	if last.PreviousResponseID == nil || *last.PreviousResponseID != id {
		t.Errorf("previous_response_id = %v, want %s", last.PreviousResponseID, id)
	}
	if h, _ := last.Metadata["harness_id"].(string); h != fakeHarnessID {
		t.Errorf("harness_id %q, want the session's own, %s", h, fakeHarnessID)
	}
}

func TestASecondMessageWhileTheAgentWorksIsRefused(t *testing.T) {
	r := newRig(t)
	alice := r.signIn("alice")
	_, _, session := start(t, alice, "a long job", msgA)

	resp := alice.send("are you done?", session, msgB)
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		Error struct{ Code, Message string }
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if resp.StatusCode != http.StatusConflict || body.Error.Code != uhp.CodeSessionBusy {
		t.Fatalf("got %s %+v, want 409 session_busy", resp.Status, body.Error)
	}
	if !strings.Contains(body.Error.Message, "still working") {
		t.Errorf("message %q does not say the agent is still working", body.Error.Message)
	}
	if n := r.fake.taskCount(); n != 1 {
		t.Errorf("%d tasks, want 1", n)
	}
}

// The page keeps a message's id for every retry, so a retry after a dropped
// connection is answered with the task the first attempt started.
func TestARetriedMessageIsOneTask(t *testing.T) {
	r := newRig(t)
	alice := r.signIn("alice")
	s, id, _ := start(t, alice, "hello", msgA)
	_ = s.resp.Body.Close()

	again, id2, _ := start(t, alice, "hello", msgA)
	if id2 != id {
		t.Errorf("the retry named %s, want the first attempt's %s", id2, id)
	}
	_ = again
	if n := r.fake.taskCount(); n != 1 {
		t.Errorf("%d tasks, want 1", n)
	}

	// The same message id from somebody else is a different message.
	bob := r.signIn("bob")
	_, id3, _ := start(t, bob, "hello", msgA)
	if id3 == id {
		t.Error("bob's message with alice's message id was answered with alice's task")
	}
	if idempotencyKey("alice", msgA) == idempotencyKey("bob", msgA) {
		t.Error("two users share a key for the same message id")
	}
}

func TestAReloadPicksTheAnswerBackUp(t *testing.T) {
	r := newRig(t)
	alice := r.signIn("alice")
	s, id, _ := start(t, alice, "count to five", msgA)
	r.fake.say(id, "one ")
	r.fake.say(id, "two ")
	s.event()
	s.event()
	_ = s.resp.Body.Close() // the page is reloaded

	r.fake.say(id, "three ") // while nobody is watching

	// The page comes back with the last event it saw.
	back := openStream(t, alice.do(http.MethodGet, "/api/responses/"+id+"/events", nil,
		map[string]string{"Last-Event-ID": "2"}))
	f, ev := back.event()
	if f.id != "3" || ev.Delta != "three " {
		t.Fatalf("first frame after the reload = %+v, want event 3, \"three \"", f)
	}
	posts := r.fake.postList()
	resume := posts[len(posts)-1]
	if resume.key != idempotencyKey("alice", msgA) || resume.lastEventID != "2" {
		t.Errorf("the rejoin sent key %q and Last-Event-ID %q; want the original key and 2",
			resume.key, resume.lastEventID)
	}

	// A page with nothing to show (a fresh tab) is sent everything but
	// response.created, and the server is asked with a Last-Event-ID even so.
	fresh := openStream(t, alice.do(http.MethodGet, "/api/responses/"+id+"/events", nil, nil))
	if f, _ := fresh.event(); f.id != "1" {
		t.Errorf("a fresh rejoin started at %+v, want event 1", f)
	}
	posts = r.fake.postList()
	if got := posts[len(posts)-1].lastEventID; got != "0" {
		t.Errorf("a fresh rejoin sent Last-Event-ID %q, want 0, so a server that forgot the key refuses", got)
	}

	r.fake.finish(id, uhp.StatusCompleted)
	if f, _ := back.event(); f.event != uhp.EventResponseCompleted {
		t.Errorf("frame = %+v, want the end", f)
	}
	back.ends()
	if n := r.fake.taskCount(); n != 1 {
		t.Errorf("%d tasks, want 1: rejoining must never start one", n)
	}
}

// A server that cannot rejoin the stream still answers Get, which is always
// right, so the page gets the whole answer at the end instead of as it is
// written.
func TestARejoinThatIsRefusedWaitsForTheResult(t *testing.T) {
	r := newRig(t, onFake(func(f *fakeUHP) { f.resumable = false }))
	alice := r.signIn("alice")
	s, id, _ := start(t, alice, "think hard", msgA)
	_ = s.resp.Body.Close()

	back := openStream(t, alice.do(http.MethodGet, "/api/responses/"+id+"/events", nil,
		map[string]string{"Last-Event-ID": "0"}))
	if f := back.next(); f.event != "codepilot.waiting" {
		t.Fatalf("frame = %+v, want codepilot.waiting", f)
	}
	r.fake.say(id, "forty-two")
	r.fake.finish(id, uhp.StatusCompleted)
	f, ev := back.event()
	if f.event != uhp.EventResponseCompleted || f.hasID {
		t.Fatalf("frame = %+v, want response.completed with no id", f)
	}
	if got := ev.Response.Output[0].Content[0].Text; got != "forty-two" {
		t.Errorf("answer %q, want forty-two", got)
	}
	if strings.Contains(f.data, "sequence_number") {
		t.Errorf("the stand-in for the terminal event claims a place in the stream: %s", f.data)
	}
	back.ends()
	if n := r.fake.taskCount(); n != 1 {
		t.Errorf("%d tasks, want 1", n)
	}
}

// A server that cannot be reached at all is not a refusal: the page is told to
// try again, so it can rejoin the live stream once the server is back, rather
// than settling for the result at the end.
func TestARejoinWhileTheServerIsDownAsksThePageToTryAgain(t *testing.T) {
	r := newRig(t)
	alice := r.signIn("alice")
	s, id, _ := start(t, alice, "hello", msgA)
	_ = s.resp.Body.Close()
	r.fake.srv.Close() // waits for codepilot's relay to let go of the task's stream

	resp := alice.do(http.MethodGet, "/api/responses/"+id+"/events", nil, map[string]string{"Last-Event-ID": "0"})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("rejoining with the server down = %s, want 502 so the page tries again", resp.Status)
	}
}

// A server that ignores Idempotency-Key would take the rejoin for a new
// message, so codepilot never sends it one.
func TestAServerWithoutIdempotencyIsNeverSentARejoin(t *testing.T) {
	r := newRig(t, onFake(func(f *fakeUHP) { f.caps.Idempotency = false }))
	alice := r.signIn("alice")
	s, id, _ := start(t, alice, "hello", msgA)
	_ = s.resp.Body.Close()

	back := openStream(t, alice.do(http.MethodGet, "/api/responses/"+id+"/events", nil, nil))
	if f := back.next(); f.event != "codepilot.waiting" {
		t.Fatalf("frame = %+v, want codepilot.waiting", f)
	}
	r.fake.finish(id, uhp.StatusCompleted)
	back.event()
	if n := len(r.fake.postList()); n != 1 {
		t.Errorf("%d POSTs, want 1", n)
	}
}

func TestStopLeavesTheTaskCancelled(t *testing.T) {
	r := newRig(t)
	alice := r.signIn("alice")
	s, id, _ := start(t, alice, "refactor everything", msgA)

	var out struct{ ID, Status string }
	resp := alice.do(http.MethodPost, "/api/responses/"+id+"/cancel", nil, nil)
	_ = json.NewDecoder(resp.Body).Decode(&out)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || out.ID != id {
		t.Fatalf("cancel: %s %+v", resp.Status, out)
	}
	f, ev := s.event()
	if f.event != uhp.EventResponseFailed || ev.Response.Status != uhp.StatusCancelled {
		t.Fatalf("frame = %+v, want response.failed with status cancelled", f)
	}
	s.ends()
	if got := r.fake.cancelList(); len(got) != 1 || got[0] != id {
		t.Errorf("cancels = %v, want [%s]", got, id)
	}
}

func TestClosingThePageLeavesTheAgentWorking(t *testing.T) {
	r := newRig(t)
	alice := r.signIn("alice")
	s, id, session := start(t, alice, "a long job", msgA)
	_ = s.resp.Body.Close()

	time.Sleep(50 * time.Millisecond)
	if got := r.fake.cancelList(); len(got) != 0 {
		t.Errorf("closing the page cancelled %v", got)
	}
	if st := r.fake.status(id); st != uhp.StatusInProgress {
		t.Errorf("status %s, want in_progress", st)
	}
	var view struct{ Running string }
	if code := alice.getJSON("/api/sessions/"+session, &view); code != http.StatusOK || view.Running != id {
		t.Errorf("opening the conversation: %d, running %q; want 200 and %s", code, view.Running, id)
	}
}

// The second demo user gets a 404 for the first user's session, files and
// cancel, and the server is asked nothing on their behalf.
func TestAnotherUserCannotReachYourConversation(t *testing.T) {
	r := newRig(t)
	alice := r.signIn("alice")
	s, id, session := start(t, alice, "write the report", msgA)
	file := r.fake.addFile(session, "报告.md", "# report")

	bob := r.signIn("bob")
	_, _, bobSession := start(t, bob, "something else", msgB)
	postsBefore := len(r.fake.postList())

	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/api/sessions/" + session},
		{http.MethodGet, "/api/sessions/" + session + "/files"},
		{http.MethodGet, "/api/sessions/" + session + "/files/" + file},
		{http.MethodGet, "/api/sessions/" + session + "/archive"},
		{http.MethodGet, "/api/responses/" + id + "/events"},
		{http.MethodPost, "/api/responses/" + id + "/cancel"},
		// alice's file, asked for through a conversation bob does own
		{http.MethodGet, "/api/sessions/" + bobSession + "/files/" + file},
	} {
		if code := bob.status(route.method, route.path, nil); code != http.StatusNotFound {
			t.Errorf("bob: %s %s = %d, want 404", route.method, route.path, code)
		}
	}
	if code := bob.status(http.MethodPost, "/api/messages",
		map[string]string{"text": "hi", "session_id": session, "message_id": msgC}); code != http.StatusNotFound {
		t.Errorf("bob posting into alice's conversation = %d, want 404", code)
	}
	if got := r.fake.cancelList(); len(got) != 0 {
		t.Errorf("bob's cancel reached the server: %v", got)
	}
	if n := len(r.fake.postList()); n != postsBefore {
		t.Errorf("bob's message reached the server: %d POSTs, want %d", n, postsBefore)
	}
	var list struct{ Sessions []sessionView }
	bob.getJSON("/api/sessions", &list)
	for _, s := range list.Sessions {
		if s.ID == session {
			t.Error("alice's conversation is in bob's sidebar")
		}
	}

	// And alice can do every one of those things.
	for _, path := range []string{
		"/api/sessions/" + session,
		"/api/sessions/" + session + "/files",
		"/api/sessions/" + session + "/files/" + file,
		"/api/sessions/" + session + "/archive",
	} {
		if code := alice.status(http.MethodGet, path, nil); code != http.StatusOK {
			t.Errorf("alice: GET %s = %d, want 200", path, code)
		}
	}
	if code := alice.status(http.MethodPost, "/api/responses/"+id+"/cancel", nil); code != http.StatusOK {
		t.Errorf("alice: cancel = %d, want 200", code)
	}
	s.event()
}

func TestSignedOutAndCrossSiteRequestsAreRefused(t *testing.T) {
	r := newRig(t)
	stranger := &browser{t: t, base: r.srv.URL, client: &http.Client{Timeout: 10 * time.Second}}
	if code := stranger.status(http.MethodGet, "/api/sessions", nil); code != http.StatusUnauthorized {
		t.Errorf("signed out: GET /api/sessions = %d, want 401", code)
	}
	if code := stranger.status(http.MethodPost, "/api/login", map[string]string{"user": "mallory"}); code != http.StatusBadRequest {
		t.Errorf("signing in as nobody = %d, want 400", code)
	}

	alice := r.signIn("alice")
	resp := alice.do(http.MethodPost, "/api/messages",
		map[string]string{"text": "hi", "message_id": msgA},
		map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("a cross-site POST = %d, want 403", resp.StatusCode)
	}
	if n := len(r.fake.postList()); n != 0 {
		t.Errorf("the cross-site POST reached the server")
	}

	if code := alice.status(http.MethodPost, "/api/logout", nil); code != http.StatusNoContent {
		t.Errorf("logout = %d", code)
	}
	if code := alice.status(http.MethodGet, "/api/sessions", nil); code != http.StatusUnauthorized {
		t.Errorf("after logout: %d, want 401", code)
	}
}

func TestTheActivityFeedShowsOnlyYourTasks(t *testing.T) {
	r := newRig(t)
	alice, bob := r.signIn("alice"), r.signIn("bob")
	sa, ida, sessionA := start(t, alice, "alice's job", msgA)
	sb, idb, sessionB := start(t, bob, "bob's job", msgB)
	r.fake.say(ida, "secret")
	r.fake.say(idb, "mine")
	r.fake.finish(ida, uhp.StatusCompleted)
	r.fake.finish(idb, uhp.StatusCompleted)
	_, _ = sa, sb

	feed := openStream(t, bob.do(http.MethodGet, "/api/activity", nil, nil))
	last := -1
	for {
		f, ev := feed.event()
		if ev.SessionID != sessionB || ev.ResponseID != idb {
			t.Fatalf("bob's feed carried %+v, which is not his", ev)
		}
		if strings.Contains(f.data, "secret") || strings.Contains(f.data, sessionA) {
			t.Fatalf("bob's feed carried alice's text: %s", f.data)
		}
		n := mustAtoi(t, f.id)
		if n <= last {
			t.Fatalf("feed ids went from %d to %d", last, n)
		}
		last = n
		if f.event == uhp.EventResponseCompleted {
			break
		}
	}
	_ = feed.resp.Body.Close()

	// Coming back with the last id carries on after it.
	r.fake.set(func(f *fakeUHP) {})
	next, idc, _ := start(t, bob, "another", msgC)
	_ = next
	again := openStream(t, bob.do(http.MethodGet, "/api/activity", nil,
		map[string]string{"Last-Event-ID": itoa(last)}))
	_, ev := again.event()
	if ev.ResponseID != idc || ev.Type != uhp.EventResponseCreated {
		t.Errorf("after resuming, the first event is %+v, want %s being created", ev, idc)
	}
}

// When the page's resume point is older than anything the server still
// holds, codepilot starts the feed again and tells the page to clear first.
func TestTheActivityFeedStartsAgainAfterAGap(t *testing.T) {
	r := newRig(t)
	bob := r.signIn("bob")
	s, id, _ := start(t, bob, "job", msgA)
	r.fake.say(id, "x")
	r.fake.say(id, "y")
	_ = s
	r.fake.set(func(f *fakeUHP) { f.oldest = 2 })

	feed := openStream(t, bob.do(http.MethodGet, "/api/activity", nil, map[string]string{"Last-Event-ID": "0"}))
	f := feed.next()
	if f.event != "codepilot.reset" || !f.hasID || f.id != "" {
		t.Fatalf("frame = %+v, want codepilot.reset with an empty id", f)
	}
	if f, _ := feed.event(); f.id != "2" {
		t.Errorf("the feed began again at %+v, want event 2, the oldest held", f)
	}
}

// A file named 报告.md downloads under its real name, and never as a page.
func TestAFileDownloadsUnderItsRealName(t *testing.T) {
	r := newRig(t)
	alice := r.signIn("alice")
	_, _, session := start(t, alice, "write the report", msgA)
	file := r.fake.addFile(session, "out/报告.md", "<script>alert(1)</script>")

	var list struct{ Files []fileView }
	if code := alice.getJSON("/api/sessions/"+session+"/files", &list); code != http.StatusOK || len(list.Files) != 1 {
		t.Fatalf("files: %d %+v", code, list.Files)
	}

	resp := alice.do(http.MethodGet, "/api/sessions/"+session+"/files/"+file, nil, nil)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	want := map[string]string{
		"Content-Disposition":     `attachment; filename="__.md"; filename*=UTF-8''%E6%8A%A5%E5%91%8A.md`,
		"Content-Type":            "application/octet-stream",
		"X-Content-Type-Options":  "nosniff",
		"Content-Security-Policy": "default-src 'none'; sandbox",
	}
	for k, v := range want {
		if got := resp.Header.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if string(body) != "<script>alert(1)</script>" {
		t.Errorf("body = %q", body)
	}

	resp = alice.do(http.MethodGet, "/api/sessions/"+session+"/archive", nil, nil)
	zipped, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if got := resp.Header.Get("Content-Disposition"); got != `attachment; filename="codepilot-`+session+`.zip"` {
		t.Errorf("archive Content-Disposition = %q", got)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipped), int64(len(zipped)))
	if err != nil || len(zr.File) != 1 || zr.File[0].Name != "out/报告.md" {
		t.Fatalf("archive: %v %v", err, zr)
	}
}

func TestAQuietStreamGetsKeepAlives(t *testing.T) {
	r := newRig(t, onApp(func(a *app) { a.keepAlive = 10 * time.Millisecond }))
	alice := r.signIn("alice")
	s, _, _ := start(t, alice, "think", msgA)
	f, err := s.frame()
	if err != nil || f.comment != "keep-alive" {
		t.Fatalf("frame = %+v, %v; want a keep-alive comment", f, err)
	}
}

func TestTheSidebarReadsEveryPage(t *testing.T) {
	r := newRig(t, onFake(func(f *fakeUHP) { f.pageSize = 1 }))
	alice := r.signIn("alice")
	var mine []string
	for _, id := range []string{msgA, msgB, msgC} {
		s, task, session := start(t, alice, "job "+id[:1], id)
		r.fake.finish(task, uhp.StatusCompleted)
		s.event()
		mine = append(mine, session)
	}
	bob := r.signIn("bob")
	start(t, bob, "bob's", "dddddddddddddddddddddddd")

	var list struct{ Sessions []sessionView }
	alice.getJSON("/api/sessions", &list)
	if len(list.Sessions) != 3 {
		t.Fatalf("alice's sidebar has %d conversations, want 3: %+v", len(list.Sessions), list.Sessions)
	}
	if list.Sessions[0].ID != mine[2] || list.Sessions[2].ID != mine[0] {
		t.Errorf("order %v, want newest first", list.Sessions)
	}

	// A server that cannot list is asked for each of alice's by id. A second
	// codepilot with the same state stands in for one started against it.
	noListing := *r.app
	noListing.caps.SessionListing = false
	srv := httptest.NewServer(noListing.handler())
	defer srv.Close()
	same := &browser{t: t, base: srv.URL, cookie: alice.cookie, client: alice.client}
	list.Sessions = nil
	same.getJSON("/api/sessions", &list)
	if len(list.Sessions) != 3 {
		t.Errorf("without listing, alice's sidebar has %d, want 3", len(list.Sessions))
	}
}

func TestPreflightStopsOnWhatCodepilotNeeds(t *testing.T) {
	cases := []struct {
		name    string
		change  func(*fakeUHP)
		harness string
		want    string
	}{
		{"no streaming", func(f *fakeUHP) { f.caps.Streaming = false }, "fake", "does not stream"},
		{"no cancellation", func(f *fakeUHP) { f.caps.Cancellation = false }, "fake", "cannot cancel"},
		{"no such harness", func(*fakeUHP) {}, "nope", `no harness "nope"; it has chrn_fake`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeUHP(t)
			f.set(c.change)
			_, err := preflight(t.Context(), uhp.NewClient(f.srv.URL, ""), config{harness: c.harness},
				log.New(io.Discard, "", 0))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want it to say %q", err, c.want)
			}
		})
	}

	f := newFakeUHP(t)
	f.set(func(f *fakeUHP) { f.caps.FilesOutput = false })
	var logs bytes.Buffer
	if _, err := preflight(t.Context(), uhp.NewClient(f.srv.URL, ""), config{harness: "fake"},
		log.New(&logs, "", 0)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "UHP_WORKSPACE") {
		t.Errorf("no files: log %q does not say how to turn them on", logs.String())
	}
}

func TestThePageIsServed(t *testing.T) {
	r := newRig(t)
	resp, err := http.Get(r.srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "codepilot") {
		t.Fatalf("GET / = %s", resp.Status)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") {
		t.Errorf("Content-Security-Policy = %q", csp)
	}
	// The key is codepilot's, and nothing the page is sent carries it.
	if strings.Contains(string(body), "uhp-secret-key") {
		t.Error("the page carries the UHP key")
	}
}

func mustAtoi(t *testing.T, s string) int {
	t.Helper()
	n, ok := resumePoint(s)
	if !ok {
		t.Fatalf("id %q is not a sequence number", s)
	}
	return n - 1
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// The longest message allowed, in the widest characters, fits the body limit,
// and one character more is refused for its length.
func TestALongMessageIsRefusedForItsLength(t *testing.T) {
	r := newRig(t)
	alice := r.signIn("alice")
	resp := alice.send(strings.Repeat("🦀", maxMessageRunes+1), "", msgA)
	var body struct{ Error struct{ Code string } }
	_ = json.NewDecoder(resp.Body).Decode(&body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || body.Error.Code != "message_too_long" {
		t.Errorf("got %s %q, want 400 message_too_long", resp.Status, body.Error.Code)
	}
	if n := len(r.fake.postList()); n != 0 {
		t.Errorf("%d POSTs reached the server", n)
	}
}
