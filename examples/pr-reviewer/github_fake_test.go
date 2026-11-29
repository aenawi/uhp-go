package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeGitHub is the part of GitHub's REST API pr-reviewer uses: one
// repository's pull requests, the diff between two commits, and comments.
type fakeGitHub struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	pulls    map[int]*fakePull
	diffs    map[string]string // by "base...head"
	comments map[int][]string  // by pull request
	perPage  int               // comments per page
	failPost int               // how many comment posts to refuse with a 502
	requests []string          // "METHOD path", in order
	auth     []string          // the Authorization header of every request
}

type fakePull struct {
	state string
	draft bool
	head  string
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	g := &fakeGitHub{t: t, pulls: make(map[int]*fakePull), diffs: make(map[string]string),
		comments: make(map[int][]string), perPage: 100}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /rate_limit", g.rateLimit)
	mux.HandleFunc("GET /repos/octo-org/hello-world/pulls/{n}", g.pull)
	mux.HandleFunc("GET /repos/octo-org/hello-world/compare/{range}", g.compare)
	mux.HandleFunc("GET /repos/octo-org/hello-world/issues/{n}/comments", g.listComments)
	mux.HandleFunc("POST /repos/octo-org/hello-world/issues/{n}/comments", g.postComment)
	g.srv = httptest.NewServer(g.record(mux))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGitHub) record(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.requests = append(g.requests, r.Method+" "+r.URL.Path)
		g.auth = append(g.auth, r.Header.Get("Authorization"))
		g.mu.Unlock()
		if r.Header.Get("User-Agent") == "" || r.Header.Get("X-GitHub-Api-Version") == "" {
			g.t.Errorf("%s %s came without a User-Agent or an API version", r.Method, r.URL.Path)
		}
		next.ServeHTTP(w, r)
	})
}

func (g *fakeGitHub) client(t *testing.T) *github {
	t.Helper()
	gh, err := newGitHub(g.srv.URL, "gh-test-token")
	if err != nil {
		t.Fatal(err)
	}
	return gh
}

// setPull says what GitHub reports for a pull request now.
func (g *fakeGitHub) setPull(n int, state, head string, draft bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pulls[n] = &fakePull{state: state, head: head, draft: draft}
}

func (g *fakeGitHub) setDiff(base, head, diff string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.diffs[base+"..."+head] = diff
}

func (g *fakeGitHub) addComment(n int, body string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.comments[n] = append(g.comments[n], body)
}

func (g *fakeGitHub) refusePosts(n int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.failPost = n
}

func (g *fakeGitHub) commentsOn(n int) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.comments[n])
}

func (g *fakeGitHub) requestsSoFar() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.requests)
}

func (g *fakeGitHub) rateLimit(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer gh-test-token" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"resources": map[string]any{"core": map[string]int{"remaining": 4999}}})
}

func (g *fakeGitHub) pull(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.Atoi(r.PathValue("n"))
	g.mu.Lock()
	defer g.mu.Unlock()
	p, ok := g.pulls[n]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"number": n, "state": p.state, "draft": p.draft,
		"head": map[string]string{"sha": p.head, "ref": "retry-upload"}})
}

func (g *fakeGitHub) compare(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Accept") != "application/vnd.github.diff" {
		g.t.Errorf("the diff was asked for as %q", r.Header.Get("Accept"))
	}
	g.mu.Lock()
	diff, ok := g.diffs[r.PathValue("range")]
	g.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	w.Header().Set("Content-Type", "application/vnd.github.diff; charset=utf-8")
	_, _ = fmt.Fprint(w, diff)
}

func (g *fakeGitHub) listComments(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.Atoi(r.PathValue("n"))
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = max(page, 1)
	g.mu.Lock()
	all := g.comments[n]
	per := g.perPage
	g.mu.Unlock()
	from, to := min((page-1)*per, len(all)), min(page*per, len(all))
	if to < len(all) {
		next := fmt.Sprintf("%s%s?per_page=%d&page=%d", g.srv.URL, r.URL.Path, per, page+1)
		w.Header().Set("Link", fmt.Sprintf(`<%s>; rel="next", <%s>; rel="last"`, next, next))
	}
	out := []map[string]any{}
	for i, body := range all[from:to] {
		out = append(out, map[string]any{"id": from + i + 1, "body": body, "user": map[string]string{"login": "someone"}})
	}
	writeJSON(w, http.StatusOK, out)
}

func (g *fakeGitHub) postComment(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.Atoi(r.PathValue("n"))
	var in struct {
		Body string `json:"body"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || strings.TrimSpace(in.Body) == "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "Validation Failed"})
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.failPost > 0 {
		g.failPost--
		writeJSON(w, http.StatusBadGateway, map[string]string{"message": "Server Error"})
		return
	}
	g.comments[n] = append(g.comments[n], in.Body)
	id := len(g.comments[n])
	writeJSON(w, http.StatusCreated, map[string]any{"id": id,
		"html_url": fmt.Sprintf("https://github.com/octo-org/hello-world/pull/%d#issuecomment-%d", n, id)})
}
