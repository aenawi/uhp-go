package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aenawi/uhp-go/uhp"
)

// app is codepilot: the page, and the routes the page calls. Every route that
// reaches the UHP server goes through client, which holds the API key, so the
// key never leaves this process.
type app struct {
	client  *uhp.Client
	caps    uhp.Capabilities
	harness string
	model   string
	maxStep int           // -1: not sent
	timeout time.Duration // 0: not sent

	owners  *owners
	signins *signins
	static  fs.FS
	log     *log.Logger

	// How often things happen. Tests shorten them.
	keepAlive  time.Duration // a comment on a stream that has been quiet this long
	pollEvery  time.Duration // between reads of a task whose stream cannot be rejoined
	namingWait time.Duration // for the server to name a task it accepted
}

// Limits on what the page may send. The body limit leaves room for a message
// at the character limit made of the widest characters JSON can carry, so a
// long message is refused for its length, which says what to do about it.
const (
	maxBody         = 128 << 10 // bytes in a JSON request
	maxMessageRunes = 20_000    // characters in one message
)

func (a *app) handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(a.static))
	mux.HandleFunc("GET /api/me", a.me)
	mux.HandleFunc("POST /api/login", a.login)
	mux.HandleFunc("POST /api/logout", a.logout)
	mux.HandleFunc("GET /api/sessions", a.signedIn(a.listSessions))
	mux.HandleFunc("GET /api/sessions/{id}", a.signedIn(a.openSession))
	mux.HandleFunc("GET /api/sessions/{id}/files", a.signedIn(a.listFiles))
	mux.HandleFunc("GET /api/sessions/{id}/files/{file}", a.signedIn(a.downloadFile))
	mux.HandleFunc("GET /api/sessions/{id}/archive", a.signedIn(a.downloadArchive))
	mux.HandleFunc("POST /api/messages", a.signedIn(a.postMessage))
	mux.HandleFunc("GET /api/responses/{id}/events", a.signedIn(a.events))
	mux.HandleFunc("POST /api/responses/{id}/cancel", a.signedIn(a.cancel))
	mux.HandleFunc("GET /api/activity", a.signedIn(a.activity))

	// Refuses a POST that another site's page started (Go 1.25), which is
	// what a SameSite cookie alone does not cover in an older browser.
	return securityHeaders(http.NewCrossOriginProtection().Handler(mux))
}

// securityHeaders are set on every response. The page loads its script and
// style from this origin and nothing else, so the policy can forbid inline
// script outright: the agent's text is untrusted, and if any of it were ever
// put into the page as markup rather than text, this is what stops it running.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; "+
			"connect-src 'self'; img-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// me answers GET /api/me: who is signed in, and what the page can offer.
func (a *app) me(w http.ResponseWriter, r *http.Request) {
	var user *string
	if u := a.userOf(r); u != "" {
		user = &u
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"user":    user,
		"users":   demoUsers,
		"harness": a.harness,
		"files":   a.caps.FilesOutput,
	})
}

// owns reports whether a session is user's. It is the check every route that
// names a session, a task or a file makes before the server is asked anything.
func (a *app) owns(user, session string) bool {
	return session != "" && a.owners.owner(session) == user
}

// ownSession reads the session a route names and checks it is the user's. A
// session that does not exist and one that is somebody else's get the same
// 404, so that nobody can learn which ids are real by trying them.
func (a *app) ownSession(w http.ResponseWriter, r *http.Request, user string) (string, bool) {
	id := r.PathValue("id")
	if !a.owns(user, id) {
		writeError(w, http.StatusNotFound, "not_found", "No such conversation.")
		return "", false
	}
	return id, true
}

// errNoTask is a task that does not exist, or is not the user's.
var errNoTask = errors.New("no such task")

// taskOf checks a task is the user's, and returns the record of how it was
// started when codepilot has one. A task codepilot started is checked against
// its own record; any other is read from the server to learn its session, so a
// task id from the activity feed is checked the same way as one from a chat.
func (a *app) taskOf(ctx context.Context, user, id string) (*runRecord, error) {
	if run, ok := a.owners.run(id); ok {
		if !a.owns(user, run.Session) {
			return nil, errNoTask
		}
		return &run, nil
	}
	resp, err := a.client.Get(ctx, id)
	if e, ok := uhp.AsError(err); ok && e.Code == uhp.CodeResponseNotFound {
		return nil, errNoTask
	}
	if err != nil {
		return nil, err
	}
	if !a.owns(user, sessionOf(resp)) {
		return nil, errNoTask
	}
	return nil, nil
}

// sessionView is a conversation as the sidebar shows it.
type sessionView struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Status    string `json:"status"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
}

func viewSession(s uhp.Session) sessionView {
	return sessionView{ID: s.ID, Title: s.Title, Status: s.Status, CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt}
}

// maxListPages bounds how much of the server's session list one sidebar load
// reads. See listSessions.
const maxListPages = 50

// listSessions answers GET /api/sessions: the user's conversations, newest
// first.
//
// The server lists every session of its one principal, so the list is read
// and filtered here. It stops as soon as every session the user owns has been
// seen, and after maxListPages pages of 100 whatever happens: on a server
// shared with many other clients, a product would keep the list in its own
// database rather than read the server's on every page load. A server that
// cannot list sessions (session_listing: false) is asked for each of the
// user's sessions by id instead.
func (a *app) listSessions(w http.ResponseWriter, r *http.Request, user string) {
	mine := a.owners.sessionsOf(user)
	out := []sessionView{}
	if a.caps.SessionListing {
		cursor := ""
		for page := 0; page < maxListPages && len(out) < len(mine); page++ {
			list, err := a.client.ListSessions(r.Context(), uhp.SessionFilter{Limit: 100, Cursor: cursor})
			if err != nil {
				a.upstreamError(w, err)
				return
			}
			for _, s := range list.Sessions {
				if mine[s.ID] {
					out = append(out, viewSession(s))
				}
			}
			if list.NextCursor == nil || *list.NextCursor == "" {
				break
			}
			cursor = *list.NextCursor
		}
	} else {
		for id := range mine {
			s, err := a.client.GetSession(r.Context(), id)
			if err != nil {
				continue // deleted on the server; it is not anybody's to show
			}
			out = append(out, viewSession(*s))
		}
	}
	slices.SortFunc(out, func(x, y sessionView) int {
		return cmp.Or(cmp.Compare(y.UpdatedAt, x.UpdatedAt), cmp.Compare(y.CreatedAt, x.CreatedAt),
			strings.Compare(x.ID, y.ID))
	})
	writeJSON(w, http.StatusOK, map[string]any{"sessions": out})
}

// turnView is one turn of a conversation as the page shows it.
type turnView struct {
	ID          string     `json:"id"`
	Status      string     `json:"status"`
	User        string     `json:"user"`
	Assistant   string     `json:"assistant"`
	Files       []fileView `json:"files"`
	CreatedAt   int64      `json:"created_at"`
	CompletedAt *int64     `json:"completed_at"`
}

// openSession answers GET /api/sessions/{id}: the conversation so far, and
// the task still running in it, if one is, for the page to rejoin.
func (a *app) openSession(w http.ResponseWriter, r *http.Request, user string) {
	id, ok := a.ownSession(w, r, user)
	if !ok {
		return
	}
	sess, err := a.client.GetSession(r.Context(), id)
	if err != nil {
		a.upstreamError(w, err)
		return
	}
	raw, err := a.client.SessionTurns(r.Context(), id)
	if err != nil {
		a.upstreamError(w, err)
		return
	}
	turns := make([]turnView, 0, len(raw))
	running := ""
	for _, item := range raw {
		t, ok := decodeTurn(item)
		if !ok {
			continue
		}
		v := turnView{
			ID: t.ID, Status: string(t.Status), User: t.User, Assistant: t.Assistant,
			Files: make([]fileView, 0, len(t.Files)), CreatedAt: t.CreatedAt, CompletedAt: t.CompletedAt,
		}
		for _, f := range t.Files {
			v.Files = append(v.Files, viewFile(f))
		}
		turns = append(turns, v)
		if !ended(t.Status) {
			running = t.ID
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"session": viewSession(*sess), "turns": turns, "running": running})
}

// decodeTurn reads one item of GET /v1/sessions/{id}/turns. The items arrive
// untyped (see Client.SessionTurns); since Sessions §3 described them, every
// one carries `id` and `status`, and an item without an id is skipped.
func decodeTurn(raw json.RawMessage) (uhp.TurnItem, bool) {
	var t uhp.TurnItem
	if err := json.Unmarshal(raw, &t); err != nil {
		return t, false
	}
	return t, t.ID != ""
}

// messageIn is what the page posts to send a message.
type messageIn struct {
	Text string `json:"text"`
	// SessionID continues that conversation; empty starts a new one.
	SessionID string `json:"session_id"`
	// MessageID is the page's own id for this message, the same on every
	// retry of it. See idempotencyKey.
	MessageID string `json:"message_id"`
}

var messageIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)

// postMessage answers POST /api/messages: one task on the UHP server, whose
// stream is relayed to the page as it arrives.
//
// The task is started under a context the page cannot cancel. A POST that
// reached the server has started an agent, whatever the page does next, and
// the task has to be recorded as this user's before anything else happens, or
// it would run with nobody able to open it. Once it is recorded, the page
// leaving only stops this relay: the agent carries on, the way closing a tab
// should leave work running, and Stop is what ends it.
func (a *app) postMessage(w http.ResponseWriter, r *http.Request, user string) {
	var in messageIn
	if !readJSON(w, r, &in) {
		return
	}
	text := strings.TrimSpace(in.Text)
	switch {
	case text == "":
		writeError(w, http.StatusBadRequest, "empty_message", "Write a message first.")
		return
	case utf8.RuneCountInString(text) > maxMessageRunes:
		writeError(w, http.StatusBadRequest, "message_too_long",
			"That message is longer than "+strconv.Itoa(maxMessageRunes)+" characters.")
		return
	case !messageIDPattern.MatchString(in.MessageID):
		writeError(w, http.StatusBadRequest, "bad_message_id",
			"message_id must be 16 to 64 letters, digits, dashes or underscores.")
		return
	}

	req := a.request(text)
	if in.SessionID != "" {
		if !a.owns(user, in.SessionID) {
			writeError(w, http.StatusNotFound, "not_found", "No such conversation.")
			return
		}
		if err := a.continuing(r.Context(), &req, in.SessionID); err != nil {
			a.upstreamError(w, err)
			return
		}
	}
	key := idempotencyKey(user, in.MessageID)

	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	defer cancel()
	// Without the page's cancellation, nothing would end a request to a
	// server that accepted it and never named the task. This does.
	naming := time.AfterFunc(a.namingWait, cancel)
	st, err := a.client.Stream(ctx, req, key)
	if err != nil {
		naming.Stop()
		if ctx.Err() != nil {
			writeError(w, http.StatusGatewayTimeout, "timeout", "The agent server did not answer in time.")
			return
		}
		a.upstreamError(w, err)
		return
	}
	defer func() { _ = st.Close() }()
	first, err := st.Next()
	naming.Stop()
	if err != nil || first.Response == nil || first.Response.ID == "" || sessionOf(first.Response) == "" {
		a.log.Printf("the server accepted a message and did not name its task: %v", err)
		writeError(w, http.StatusBadGateway, "unnamed",
			"The agent server accepted the message but did not say which task it started.")
		return
	}

	id, session := first.Response.ID, sessionOf(first.Response)
	switch err := a.owners.recordRun(user, id, runRecord{Session: session, Key: key, Request: req}); {
	case errors.Is(err, errNotYours):
		a.log.Printf("task %s is in session %s, which is not %s's; not relayed", id, session, user)
		writeError(w, http.StatusInternalServerError, "not_yours",
			"The agent server answered with somebody else's conversation.")
		return
	case err != nil:
		a.log.Printf("saving %s: %v (kept in memory)", a.owners.path, err)
	}

	stop := context.AfterFunc(r.Context(), cancel)
	defer stop()
	out := startSSE(w)
	data, err := json.Marshal(first)
	if err != nil {
		return
	}
	if out.send(frame{id: strconv.Itoa(first.SequenceNumber), event: first.Type, data: data}) != nil {
		return
	}
	// A stream that ends without its terminal event lost its connection to
	// the server. The page rejoins through events, which is the one place
	// that knows how.
	relayTask(ctx, st, out, a.keepAlive)
}

// request is the task for one message, on the harness codepilot was started
// with. The budgets are sent only when they are set, so that --max-step 0,
// which permits no tool calls at all, is not mistaken for "no limit".
func (a *app) request(text string) uhp.CreateResponseRequest {
	req := uhp.CreateResponseRequest{
		Input:    text,
		Model:    a.model,
		Metadata: map[string]any{"harness_id": a.harness},
	}
	if a.maxStep >= 0 {
		n := a.maxStep
		req.MaxStep = &n
	}
	if a.timeout > 0 {
		s := int(math.Ceil(a.timeout.Seconds()))
		req.TimeoutSeconds = &s
	}
	return req
}

// errNothingToContinue is a conversation with no turn to follow on from.
var errNothingToContinue = errors.New("this conversation has no turn to continue from")

// continuing turns req into the next turn of a session: previous_response_id
// is the session's last turn, as the server records it, and the harness is the
// session's own. A session that ran on another harness (codepilot restarted
// with a different --harness) carries on there, because the server refuses a
// continuation on a harness other than the one the session was started on.
func (a *app) continuing(ctx context.Context, req *uhp.CreateResponseRequest, session string) error {
	sess, err := a.client.GetSession(ctx, session)
	if err != nil {
		return err
	}
	if sess.HarnessID != "" {
		req.Metadata["harness_id"] = sess.HarnessID
	}
	raw, err := a.client.SessionTurns(ctx, session)
	if err != nil {
		return err
	}
	for i := len(raw) - 1; i >= 0; i-- {
		if t, ok := decodeTurn(raw[i]); ok {
			req.PreviousResponseID = &t.ID
			return nil
		}
	}
	return errNothingToContinue
}

// idempotencyKey is the Idempotency-Key a message is sent under: a hash of who
// sent it and the id the page gave it.
//
// The page makes the id when the message is written and keeps it for every
// retry, so a retry after a dropped connection carries the same key and the
// server hands back the task the first attempt started rather than running the
// agent twice. The user is part of the hash, so two people's messages never
// share a key even if their pages pick the same id. That matters more than it
// looks: a key the server has seen gets that key's task back, and the task's
// stream with it, whoever sends it.
func idempotencyKey(user, messageID string) string {
	sum := sha256.Sum256([]byte("codepilot\x00" + user + "\x00" + messageID))
	return "codepilot-" + hex.EncodeToString(sum[:16])
}

// resumePoint reads the page's Last-Event-ID for a task's stream, and returns
// the sequence number to start at, which is one past it.
//
// Without one the answer is 1, not 0, which replays everything but the task's
// response.created. The page knows the task already, so it loses nothing, and
// the point is what gets sent upstream. A resume from 0 sends no Last-Event-ID
// at all, which makes the request a plain repeat of the POST, and a server
// that has forgotten the key (uhpd keeps them in memory) would take that as a
// new message and start the agent again. With a Last-Event-ID it refuses
// instead, and codepilot falls back to reading the result.
func resumePoint(header string) (int, bool) {
	if header == "" {
		return 1, true
	}
	n, err := strconv.Atoi(header)
	if err != nil || n < 0 || n >= 1<<30 {
		return 0, false
	}
	return n + 1, true
}

// events answers GET /api/responses/{id}/events: the stream of a task that is
// already running, for a page that was reloaded, lost its connection, or was
// opened in a second tab.
//
// It sends the server the request that started the task again, with the same
// key and a Last-Event-ID, which is how UHP rejoins a task's stream: the server
// starts nothing and carries on from the event after the one named. When that
// is refused (the server has forgotten the key, or cannot resume at all), the
// task is read back with Get until it ends, which is slower and always right.
// A server that ignores Idempotency-Key is never sent the request again: it
// would start the agent a second time.
func (a *app) events(w http.ResponseWriter, r *http.Request, user string) {
	id := r.PathValue("id")
	from, ok := resumePoint(r.Header.Get("Last-Event-ID"))
	if !ok {
		writeError(w, http.StatusBadRequest, "bad_last_event_id",
			"Last-Event-ID must be a sequence number this page was sent.")
		return
	}
	run, err := a.taskOf(r.Context(), user, id)
	if errors.Is(err, errNoTask) {
		writeError(w, http.StatusNotFound, "not_found", "No such task.")
		return
	}
	if err != nil {
		a.upstreamError(w, err)
		return
	}

	if run != nil && a.caps.Idempotency {
		st, err := a.client.ResumeStream(r.Context(), run.Request, run.Key, from)
		if err == nil {
			defer func() { _ = st.Close() }()
			relayTask(r.Context(), st, startSSE(w), a.keepAlive)
			return
		}
		if r.Context().Err() != nil {
			return
		}
		if _, refused := uhp.AsError(err); !refused {
			// The server was not reached at all. The page asks again after a
			// pause and rejoins the live stream once it can, which reading
			// the task back now would give up for the rest of the answer.
			a.upstreamError(w, err)
			return
		}
		a.log.Printf("rejoining %s: %v; reading it back instead", id, err)
	}
	a.await(r.Context(), startSSE(w), id)
}

// await follows a task by reading it with Get until it ends, and sends the
// page the final response as the terminal event a stream would have ended
// with. The page is told first that the text will arrive at the end rather
// than as it is written.
//
// The synthetic event carries no id and no sequence number, because it has no
// place in the task's stream, and the page keeps whatever resume point it had.
func (a *app) await(ctx context.Context, out *sse, id string) {
	if out.sendJSON("codepilot.waiting", map[string]string{
		"message": "The live text of this answer cannot be replayed. It appears here when the agent is done.",
	}) != nil {
		return
	}
	failures := 0
	for {
		resp, err := a.client.Get(ctx, id)
		switch {
		case err == nil && ended(resp.Status):
			kind := terminalEvent(resp.Status)
			_ = out.sendJSON(kind, map[string]any{"type": kind, "response": resp})
			return
		case err == nil:
			failures = 0
		case ctx.Err() != nil:
			return
		default:
			if e, ok := uhp.AsError(err); ok && e.Code == uhp.CodeResponseNotFound {
				_ = out.sendJSON("codepilot.gone", map[string]string{"message": "The server no longer has this task."})
				return
			}
			if failures++; failures > 5 {
				a.log.Printf("reading %s back: %v", id, err)
				_ = out.sendJSON("codepilot.gone", map[string]string{"message": "The agent server cannot be reached."})
				return
			}
		}
		if out.keepAlive() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(a.pollEvery):
		}
	}
}

// cancel answers POST /api/responses/{id}/cancel: the Stop button.
//
// Stopping is done on the server, which is where it stops the agent. The page
// closing its connection would not: a disconnect only stops the relay. The
// cancel is sent under a context of its own, so that pressing Stop and then
// closing the tab still stops the agent.
func (a *app) cancel(w http.ResponseWriter, r *http.Request, user string) {
	id := r.PathValue("id")
	if _, err := a.taskOf(r.Context(), user, id); err != nil {
		if errors.Is(err, errNoTask) {
			writeError(w, http.StatusNotFound, "not_found", "No such task.")
		} else {
			a.upstreamError(w, err)
		}
		return
	}
	ctx, done := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
	defer done()
	resp, err := a.client.Cancel(ctx, id)
	if err != nil {
		a.upstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": resp.ID, "status": resp.Status})
}

// upstreamError answers the page for a call to the UHP server that failed. The
// page gets a sentence it can show, and this process's log gets the detail.
func (a *app) upstreamError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errNothingToContinue):
		writeError(w, http.StatusConflict, "nothing_to_continue", "This conversation has no turn to continue from.")
		return
	case errors.Is(err, context.Canceled):
		return // the page went away; there is nobody to answer
	}
	e, ok := uhp.AsError(err)
	if !ok {
		a.log.Printf("the agent server: %v", err)
		writeError(w, http.StatusBadGateway, "unreachable", "The agent server cannot be reached.")
		return
	}
	switch e.Code {
	case uhp.CodeSessionBusy:
		writeError(w, http.StatusConflict, e.Code,
			"The agent is still working on the last message. Wait for it to finish, or press Stop.")
		return
	case uhp.CodeSessionNotFound, uhp.CodeResponseNotFound, uhp.CodeFileNotFound:
		writeError(w, http.StatusNotFound, e.Code, "The agent server has no such thing any more.")
		return
	case uhp.CodeQuotaExhausted:
		writeError(w, http.StatusTooManyRequests, e.Code, "The agent's quota is used up.")
		return
	case uhp.CodeInvalidInput, uhp.CodeFileTooLarge:
		writeError(w, http.StatusBadRequest, e.Code, "The agent server refused this: "+e.Message)
		return
	}
	// A code this program does not know is judged by its type, which is
	// UHP's rule for codes a client does not recognise.
	a.log.Printf("the agent server refused: %v", e)
	switch e.Type {
	case uhp.ErrorTypeRateLimit:
		writeError(w, http.StatusServiceUnavailable, e.Code, "The agent server is busy. Try again in a moment.")
	case uhp.ErrorTypeServerError:
		if e.Code == uhp.CodeHarnessUnavailable {
			writeError(w, http.StatusServiceUnavailable, e.Code, "The agent server is busy. Try again in a moment.")
			return
		}
		writeError(w, http.StatusBadGateway, e.Code, "The agent server had a problem: "+e.Message)
	case uhp.ErrorTypeAuthentication, uhp.ErrorTypePermission:
		writeError(w, http.StatusBadGateway, e.Code, "The agent server refused codepilot's key.")
	default:
		writeError(w, http.StatusBadGateway, e.Code, "The agent server refused: "+e.Message)
	}
}

// readJSON decodes a request body that must be one small JSON object.
func readJSON(w http.ResponseWriter, r *http.Request, out any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "The request is not the JSON this route takes.")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError is the one shape every refusal takes:
// {"error": {"code": "…", "message": "…"}}. The message is for a person.
func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}
