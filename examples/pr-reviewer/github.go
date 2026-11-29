package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// github is the little of GitHub's REST API pr-reviewer uses, over plain
// net/http: a pull request's state, the diff between two commits, a pull
// request's comments, and one new comment.
type github struct {
	api    *url.URL // https://api.github.com, or a GitHub Enterprise server's /api/v3
	token  string
	client *http.Client
}

func newGitHub(api, token string) (*github, error) {
	u, err := url.Parse(strings.TrimSuffix(api, "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("--github-api %q is not an http or https URL", api)
	}
	return &github{api: u, token: token, client: &http.Client{Timeout: time.Minute}}, nil
}

// githubError is a request GitHub refused.
type githubError struct {
	status  int
	message string
}

func (e *githubError) Error() string {
	hint := ""
	switch e.status {
	case http.StatusUnauthorized:
		hint = "; is GITHUB_TOKEN right?"
	case http.StatusForbidden, http.StatusNotFound:
		hint = "; can GITHUB_TOKEN read the repository and write its pull requests?"
	}
	return fmt.Sprintf("GitHub answered %d: %s%s", e.status, e.message, hint)
}

// get fetches path, with accept as the media type wanted.
func (g *github) get(ctx context.Context, path string, query url.Values, accept string) (*http.Response, error) {
	u := *g.api
	u.Path += path
	u.RawQuery = query.Encode()
	return g.send(ctx, http.MethodGet, u.String(), accept, nil)
}

func (g *github) send(ctx context.Context, method, target, accept string, body []byte) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "pr-reviewer (github.com/aenawi/uhp-go/examples)")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer func() { _ = resp.Body.Close() }()
		var e struct {
			Message string `json:"message"`
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if json.Unmarshal(data, &e) != nil || e.Message == "" {
			e.Message = http.StatusText(resp.StatusCode)
		}
		return nil, &githubError{status: resp.StatusCode, message: e.Message}
	}
	return resp, nil
}

// getJSON fetches path and decodes the JSON answer into out.
func (g *github) getJSON(ctx context.Context, path string, out any) error {
	resp, err := g.get(ctx, path, nil, "application/vnd.github+json")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out)
}

// repoPath is /repos/{owner}/{name}, for a name parsePullRequest checked:
// letters, digits, "_", "." and "-", and neither part "." or "..", so it
// needs no escaping and cannot climb out of /repos.
func repoPath(repo string) string {
	return "/repos/" + repo
}

// pullState is what pr-reviewer reads of a pull request now.
type pullState struct {
	State string `json:"state"`
	Draft bool   `json:"draft"`
	Head  struct {
		SHA string `json:"sha"`
	} `json:"head"`
}

// pull reads a pull request as it is now, which a delivery may no longer be.
func (g *github) pull(ctx context.Context, repo string, number int) (*pullState, error) {
	var st pullState
	if err := g.getJSON(ctx, repoPath(repo)+"/pulls/"+strconv.Itoa(number), &st); err != nil {
		return nil, fmt.Errorf("reading the pull request: %w", err)
	}
	return &st, nil
}

// diff fetches the diff from base to head, the three-dot comparison a pull
// request shows: what head changes since it left base. It refuses one over
// limit bytes.
func (g *github) diff(ctx context.Context, repo, base, head string, limit int64) ([]byte, error) {
	resp, err := g.get(ctx, repoPath(repo)+"/compare/"+base+"..."+head, nil, "application/vnd.github.diff")
	if err != nil {
		return nil, fmt.Errorf("fetching the diff: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("fetching the diff: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, tooLarge(limit)
	}
	return data, nil
}

// maxCommentPages bounds how far hasComment reads: 5,000 comments.
const maxCommentPages = 50

// hasComment reports whether a pull request has a comment containing
// marker. It reads every page of the comments, oldest first, following the
// Link header GitHub sends, and only to the API's own address: the token goes
// with every page.
func (g *github) hasComment(ctx context.Context, repo string, number int, marker string) (bool, error) {
	u := *g.api
	u.Path += repoPath(repo) + "/issues/" + strconv.Itoa(number) + "/comments"
	u.RawQuery = url.Values{"per_page": {"100"}}.Encode()
	next := u.String()
	for page := 0; next != ""; page++ {
		if page == maxCommentPages {
			return false, fmt.Errorf("the pull request has more than %d comments", maxCommentPages*100)
		}
		resp, err := g.send(ctx, http.MethodGet, next, "application/vnd.github+json", nil)
		if err != nil {
			return false, fmt.Errorf("reading the comments: %w", err)
		}
		var comments []struct {
			Body string `json:"body"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&comments)
		_ = resp.Body.Close()
		if err != nil {
			return false, fmt.Errorf("reading the comments: %w", err)
		}
		for _, c := range comments {
			if strings.Contains(c.Body, marker) {
				return true, nil
			}
		}
		if next, err = g.nextPage(resp.Header.Get("Link")); err != nil {
			return false, err
		}
	}
	return false, nil
}

// nextPage is the rel="next" URL of a Link header, or "" when there is none.
func (g *github) nextPage(link string) (string, error) {
	for part := range strings.SplitSeq(link, ",") {
		target, params, ok := strings.Cut(strings.TrimSpace(part), ";")
		if !ok || !strings.Contains(params, `rel="next"`) {
			continue
		}
		target = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(target), "<"), ">")
		u, err := url.Parse(target)
		if err != nil || u.Scheme != g.api.Scheme || u.Host != g.api.Host {
			return "", fmt.Errorf("GitHub sent a next page somewhere else: %q", target)
		}
		return u.String(), nil
	}
	return "", nil
}

// comment posts a comment on a pull request, and returns its address.
func (g *github) comment(ctx context.Context, repo string, number int, body string) (string, error) {
	data, err := json.Marshal(map[string]string{"body": body})
	if err != nil {
		return "", err
	}
	u := *g.api
	u.Path += repoPath(repo) + "/issues/" + strconv.Itoa(number) + "/comments"
	resp, err := g.send(ctx, http.MethodPost, u.String(), "application/vnd.github+json", data)
	if err != nil {
		return "", fmt.Errorf("posting the comment: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var made struct {
		HTMLURL string `json:"html_url"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&made); err != nil {
		return "", fmt.Errorf("reading the posted comment: %w", err)
	}
	return made.HTMLURL, nil
}

// checkToken asks GitHub about the token's rate limit, which any working
// token may read and which costs nothing against it, so a token that is wrong
// is found before the first review rather than after.
func (g *github) checkToken(ctx context.Context) error {
	var limits struct {
		Resources struct {
			Core struct {
				Remaining int `json:"remaining"`
			} `json:"core"`
		} `json:"resources"`
	}
	if err := g.getJSON(ctx, "/rate_limit", &limits); err != nil {
		var ge *githubError
		if errors.As(err, &ge) && ge.status == http.StatusUnauthorized {
			return errors.New("GitHub does not accept GITHUB_TOKEN")
		}
		return fmt.Errorf("checking GITHUB_TOKEN: %w", err)
	}
	return nil
}
