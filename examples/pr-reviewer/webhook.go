package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/url"
	"regexp"
	"strings"
)

// signed reports whether signature is the X-Hub-Signature-256 GitHub sends
// with body: "sha256=" and the hex HMAC-SHA256 of the body, keyed with the
// webhook's secret. The comparison takes the same time however much of the
// signature matches.
//
// Only the body is signed. The headers beside it, X-GitHub-Event and
// X-GitHub-Delivery among them, are not, so they are read only after this.
func signed(secret, body []byte, signature string) bool {
	hexSig, ok := strings.CutPrefix(signature, "sha256=")
	if !ok || len(hexSig) != 2*sha256.Size {
		return false
	}
	got, err := hex.DecodeString(hexSig)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

// payloadOf is the JSON of a delivery. A webhook set to
// application/x-www-form-urlencoded sends it as the form's payload field, and
// signs the form.
func payloadOf(contentType string, body []byte) ([]byte, error) {
	media, _, _ := mime.ParseMediaType(contentType)
	if media != "application/x-www-form-urlencoded" {
		return body, nil
	}
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, fmt.Errorf("reading the form: %w", err)
	}
	return []byte(form.Get("payload")), nil
}

// pullRequestEvent is what pr-reviewer reads of a pull_request delivery. The
// payload carries far more; the rest is not needed.
type pullRequestEvent struct {
	Action      string `json:"action"`
	PullRequest struct {
		Number int    `json:"number"`
		State  string `json:"state"`
		Draft  bool   `json:"draft"`
		Title  string `json:"title"`
		Body   string `json:"body"`
		User   struct {
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			SHA string `json:"sha"`
			Ref string `json:"ref"`
		} `json:"head"`
		Base struct {
			SHA string `json:"sha"`
			Ref string `json:"ref"`
		} `json:"base"`
	} `json:"pull_request"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

// pull is one pull request at one commit: the thing a review is of.
type pull struct {
	repo   string // owner/name
	number int
	head   string // the commit to review
	base   string // the commit it is compared with
	open   bool
	draft  bool
	title  string
	body   string
	author string
	from   string // the head branch
	into   string // the base branch
}

// key names the pull request, whatever its commit, for the runs map.
func (p pull) key() string { return fmt.Sprintf("%s#%d", p.repo, p.number) }

// String names the pull request at its commit, for the log.
func (p pull) String() string { return fmt.Sprintf("%s#%d %s", p.repo, p.number, short(p.head)) }

var (
	repoName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}/[A-Za-z0-9_.-]{1,100}$`)
	commitID = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
)

// parsePullRequest reads a pull_request delivery, and checks what will go
// into a URL or a log line before anything uses it.
func parsePullRequest(payload []byte) (string, pull, error) {
	var ev pullRequestEvent
	if err := json.Unmarshal(payload, &ev); err != nil {
		return "", pull{}, fmt.Errorf("the payload is not a pull_request event: %w", err)
	}
	pr := ev.PullRequest
	p := pull{
		repo: ev.Repository.FullName, number: pr.Number, head: pr.Head.SHA, base: pr.Base.SHA,
		open: pr.State == "open", draft: pr.Draft,
		title: pr.Title, body: pr.Body, author: pr.User.Login, from: pr.Head.Ref, into: pr.Base.Ref,
	}
	switch {
	case ev.Action == "":
		return "", p, errors.New("the payload names no action")
	case !repoName.MatchString(p.repo) || hasDotSegment(p.repo):
		return "", p, fmt.Errorf("the payload's repository %q is not owner/name", p.repo)
	case p.number < 1:
		return "", p, errors.New("the payload names no pull request")
	case !commitID.MatchString(p.head) || !commitID.MatchString(p.base):
		return "", p, errors.New("the payload's head or base is not a commit id")
	}
	return ev.Action, p, nil
}

// hasDotSegment reports whether either half of owner/name is "." or "..",
// which no GitHub name is and which would move a URL's path.
func hasDotSegment(repo string) bool {
	owner, name, _ := strings.Cut(repo, "/")
	return owner == "." || owner == ".." || name == "." || name == ".."
}

// pingEvent is what pr-reviewer reads of the ping GitHub sends when a webhook
// is made.
type pingEvent struct {
	Hook struct {
		Events []string `json:"events"`
	} `json:"hook"`
}

// deliveryID is the shape of an X-GitHub-Delivery: a GUID.
var deliveryID = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// about is pull-request.md: what the pull request says of itself, for the
// agent to read beside the diff. Its author wrote the title and description,
// so it is a file, like the diff, and not part of the prompt.
func (p pull) about() []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", strings.TrimSpace(p.title))
	fmt.Fprintf(&b, "Pull request %d in %s, by %s, merging %s into %s, at commit %s.\n\n",
		p.number, p.repo, p.author, p.from, p.into, p.head)
	if body := strings.TrimSpace(p.body); body != "" {
		b.WriteString(body)
		b.WriteString("\n")
	} else {
		b.WriteString("It has no description.\n")
	}
	return []byte(b.String())
}

// text is what a review of the pull request asks, beside its files.
func (p pull) text() string {
	return fmt.Sprintf("Review the change in %s: pull request %d in %s, at commit %s. %s has its title and description.",
		diffFile, p.number, p.repo, short(p.head), aboutFile)
}
