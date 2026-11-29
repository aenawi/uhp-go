package main

import (
	"cmp"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

//go:embed index.html
var indexHTML string

var indexTemplate = template.Must(template.New("index").Parse(indexHTML))

// pagePolicy is the content security policy every page is served with: no
// script, no outside resource, no form, no frame. The pages have no script of
// their own, so this costs nothing, and it is what keeps a title or a value
// the agent or the data supplied from ever running as code, should escaping
// miss one.
const pagePolicy = "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// maxListed bounds the index: sessions are read a page of 100 at a time, per
// harness, and this many pages at most.
const maxListed = 10

type server struct {
	client *uhp.Client
	db     *database
	caps   uhp.Capabilities
	log    *log.Logger
	now    func() time.Time
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("GET /d/{session}", s.dashboard)
	return mux
}

// dashboard answers GET /d/{session}: the dashboard, drawn from the database
// as it is now. Every load downloads dashboard.json and runs its SQL again,
// and starts no agent turn.
func (s *server) dashboard(w http.ResponseWriter, r *http.Request) {
	session := r.PathValue("session")
	data, err := fetchDashboard(r.Context(), s.client, session)
	switch {
	case errors.Is(err, errNoDashboard):
		s.message(w, http.StatusNotFound, "No dashboard here", "Session "+session+" has no dashboard.json.")
		return
	case err != nil:
		if e, ok := uhp.AsError(err); ok && e.Code == uhp.CodeSessionNotFound {
			s.message(w, http.StatusNotFound, "No dashboard here", "There is no session "+session+".")
			return
		}
		s.log.Printf("%q: %v", session, err)
		s.message(w, http.StatusBadGateway, "The agent server did not answer",
			"Reading the dashboard failed: "+err.Error())
		return
	}
	ev := s.db.evaluate(r.Context(), data)
	headers(w)
	if err := renderPage(w, pageFor(ev, s.db.name, session, s.now())); err != nil {
		s.log.Printf("%q: drawing: %v", session, err)
	}
}

type listed struct {
	Session, Title, Harness, Created string
	created                          int64
}

// index answers GET /: every session on an ask-your-db harness, newest
// first, each of which is a dashboard.
func (s *server) index(w http.ResponseWriter, r *http.Request) {
	view := struct {
		Title      string
		Lines      []string
		Dashboards []listed
	}{Title: "Dashboards"}
	if !s.caps.SessionListing {
		view.Lines = []string{"The agent server cannot list sessions (session_listing is false), " +
			"so open a dashboard by its session: /d/sess_…"}
		s.render(w, http.StatusOK, view)
		return
	}
	found, err := s.dashboards(r.Context())
	if err != nil {
		s.log.Printf("listing dashboards: %v", err)
		view.Lines = []string{"Listing the dashboards failed: " + err.Error()}
		s.render(w, http.StatusBadGateway, view)
		return
	}
	view.Dashboards = found
	switch len(found) {
	case 0:
		view.Lines = []string{"None yet. Ask for one with ask-your-db ask."}
	default:
		view.Lines = []string{fmt.Sprintf("%s on %s. Each one runs its SQL again every time it is opened.",
			plural(len(found), "dashboard"), s.db.name)}
	}
	s.render(w, http.StatusOK, view)
}

// dashboards lists the sessions of every harness ask-your-db made. A session
// is a dashboard only once the agent has written dashboard.json in it, which
// the list cannot say; opening one that has none says so.
func (s *server) dashboards(ctx context.Context) ([]listed, error) {
	hs, err := s.client.ListHarnesses(ctx)
	if err != nil {
		return nil, err
	}
	var out []listed
	for _, h := range hs {
		if !strings.HasPrefix(h.Name, harnessPrefix) {
			continue
		}
		cursor := ""
		for range maxListed {
			page, err := s.client.ListSessions(ctx, uhp.SessionFilter{Harness: h.ID, Limit: 100, Cursor: cursor})
			if err != nil {
				return nil, err
			}
			for _, sess := range page.Sessions {
				out = append(out, listed{
					Session: sess.ID,
					Title:   cmpOr(sess.Title, sess.ID),
					Harness: strings.TrimPrefix(h.Name, harnessPrefix),
					Created: time.Unix(sess.CreatedAt, 0).Format("2 Jan 2006 15:04"),
					created: sess.CreatedAt,
				})
			}
			if page.NextCursor == nil || *page.NextCursor == "" {
				break
			}
			cursor = *page.NextCursor
		}
	}
	// One list, newest first, whichever harness each came from.
	slices.SortStableFunc(out, func(a, b listed) int { return cmp.Compare(b.created, a.created) })
	return out, nil
}

func (s *server) message(w http.ResponseWriter, status int, title, line string) {
	s.render(w, status, struct {
		Title      string
		Lines      []string
		Dashboards []listed
	}{Title: title, Lines: []string{line}})
}

func (s *server) render(w http.ResponseWriter, status int, view any) {
	headers(w)
	w.WriteHeader(status)
	if err := indexTemplate.Execute(w, view); err != nil {
		s.log.Printf("drawing the index: %v", err)
	}
}

// headers are sent with every page. Cache-Control is no-store because the
// point of the page is that it is drawn from the data as it is now.
func headers(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", pagePolicy)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func runServe(ctx context.Context, args []string, env func(string) string, stderr io.Writer) int {
	fs := newFlags("serve", `ask-your-db serve serves every dashboard as a page that runs its SQL
again on every load, and starts no agent turn.

  ask-your-db serve --db shop.db`, stderr)
	var c common
	c.register(fs)
	addr := fs.String("addr", "127.0.0.1:8091", "the `address` to serve on")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	err := c.check()
	if err == nil && fs.NArg() > 0 {
		err = fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if err != nil {
		fmt.Fprintf(stderr, "ask-your-db: %v\n", err)
		return exitSetup
	}
	logger := log.New(stderr, "ask-your-db: ", 0)
	db, err := c.open()
	if err != nil {
		logger.Print(err)
		return exitSetup
	}
	defer func() { _ = db.Close() }()
	cl, base := client(env)
	caps, err := discover(ctx, cl, base, needFilesOut)
	if err != nil {
		logger.Print(err)
		return exitSetup
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		logger.Print(err)
		return exitSetup
	}
	if host, _, err := net.SplitHostPort(ln.Addr().String()); err == nil {
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
			logger.Printf("warning: %s is reachable from other machines, and the pages show what the "+
				"dashboards' queries return to anyone who can reach them, with no sign-in", ln.Addr())
		}
	}
	s := &server{client: cl, db: db, caps: caps, log: logger, now: time.Now}
	srv := &http.Server{
		Handler:           s.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ErrorLog:          logger,
	}
	logger.Printf("open http://%s. Each page runs its dashboard's SQL against %s when it loads.", ln.Addr(), c.db)
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	select {
	case err := <-served:
		logger.Print(err)
		return exitProblems
	case <-ctx.Done():
	}
	shutdown, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	if err := srv.Shutdown(shutdown); err != nil {
		_ = srv.Close()
	}
	return exitDone
}
