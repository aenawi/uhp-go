package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
)

// testSecret is the secret testdata/pull_request.opened.headers was signed
// with.
const testSecret = "pr-reviewer test secret"

// delivery is one webhook delivery: its headers and its body, byte for byte.
type delivery struct {
	header http.Header
	body   []byte
}

// recorded is testdata/pull_request.opened.json with the headers in
// testdata/pull_request.opened.headers: a pull_request delivery in GitHub's
// shape, as GitHub sends it, compact JSON and all, signed with testSecret.
func recorded(t *testing.T) delivery {
	t.Helper()
	body, err := os.ReadFile("testdata/pull_request.opened.json")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("testdata/pull_request.opened.headers")
	if err != nil {
		t.Fatal(err)
	}
	h := http.Header{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		name, value, _ := strings.Cut(line, ":")
		h.Set(strings.TrimSpace(name), strings.TrimSpace(value))
	}
	return delivery{h, body}
}

// The commits of the recorded pull request.
const (
	headA = "3f2a1b4c5d6e7f8091a2b3c4d5e6f708192a3b4c" // the recorded head
	headB = "b0b1b2b3b4b5b6b7b8b9c0c1c2c3c4c5c6c7c8c9" // a later push
	base  = "9c8d7e6f5a4b3c2d1e0f9a8b7c6d5e4f3a2b1c0d"
)

// variant is the recorded delivery with another id, action and head, signed
// again: what GitHub would send for the same pull request later.
func (d delivery) variant(t *testing.T, id, action, head string) delivery {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(d.body, &m); err != nil {
		t.Fatal(err)
	}
	m["action"] = action
	pr := m["pull_request"].(map[string]any)
	pr["head"].(map[string]any)["sha"] = head
	if action == "closed" {
		pr["state"] = "closed"
	}
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	h := d.header.Clone()
	h.Set("X-GitHub-Delivery", id)
	h.Set("X-Hub-Signature-256", sign(body))
	return delivery{h, body}
}

func sign(body []byte) string {
	mac := hmac.New(sha256.New, []byte(testSecret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// GitHub's own example, from its page on validating webhook deliveries: this
// secret and this body give this signature.
func TestSignatureMatchesGitHubsExample(t *testing.T) {
	t.Parallel()
	secret := []byte("It's a Secret to Everybody")
	body := []byte("Hello, World!")
	const sig = "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"
	if !signed(secret, body, sig) {
		t.Fatal("GitHub's example signature does not verify")
	}
	for _, c := range []struct {
		name         string
		secret, body string
		sig          string
	}{
		{"another secret", "It's a secret to everybody", "Hello, World!", sig},
		{"another body", "It's a Secret to Everybody", "Hello, World?", sig},
		{"no prefix", "It's a Secret to Everybody", "Hello, World!", strings.TrimPrefix(sig, "sha256=")},
		{"the SHA-1 header's prefix", "It's a Secret to Everybody", "Hello, World!", "sha1=" + strings.TrimPrefix(sig, "sha256=")},
		{"cut short", "It's a Secret to Everybody", "Hello, World!", sig[:len(sig)-2]},
		{"not hex", "It's a Secret to Everybody", "Hello, World!", "sha256=" + strings.Repeat("zz", 32)},
		{"empty", "It's a Secret to Everybody", "Hello, World!", ""},
	} {
		if signed([]byte(c.secret), []byte(c.body), c.sig) {
			t.Errorf("%s: verified", c.name)
		}
	}
}

func TestRecordedDeliveryVerifiesAndParses(t *testing.T) {
	t.Parallel()
	d := recorded(t)
	if !signed([]byte(testSecret), d.body, d.header.Get("X-Hub-Signature-256")) {
		t.Fatal("the recorded delivery's signature does not verify")
	}
	// One byte changed anywhere breaks it.
	tampered := []byte(strings.Replace(string(d.body), `"number":7`, `"number":8`, 1))
	if signed([]byte(testSecret), tampered, d.header.Get("X-Hub-Signature-256")) {
		t.Fatal("a changed body still verifies")
	}

	action, p, err := parsePullRequest(d.body)
	if err != nil {
		t.Fatal(err)
	}
	want := pull{repo: "octo-org/hello-world", number: 7, head: headA, base: base, open: true,
		title: "Retry the upload when the server is busy", author: "octocat", from: "retry-upload", into: "main",
		body: "The upload gave up on the first 503. It now retries three times, waiting longer each time.\r\n\r\nCloses #6."}
	if action != "opened" || p != want {
		t.Fatalf("parsed %q %+v\nwant opened %+v", action, p, want)
	}
	if p.String() != "octo-org/hello-world#7 3f2a1b4" {
		t.Errorf("logged as %q", p.String())
	}
	about := string(p.about())
	for _, part := range []string{"# Retry the upload when the server is busy", "Pull request 7 in octo-org/hello-world, by octocat",
		"merging retry-upload into main", headA, "Closes #6."} {
		if !strings.Contains(about, part) {
			t.Errorf("pull-request.md lacks %q:\n%s", part, about)
		}
	}
}

func TestPayloadsThatCannotBeUsed(t *testing.T) {
	t.Parallel()
	var good map[string]any
	if err := json.Unmarshal(recorded(t).body, &good); err != nil {
		t.Fatal(err)
	}
	change := func(edit func(m map[string]any)) []byte {
		var m map[string]any
		data, _ := json.Marshal(good)
		_ = json.Unmarshal(data, &m)
		edit(m)
		out, _ := json.Marshal(m)
		return out
	}
	pr := func(m map[string]any) map[string]any { return m["pull_request"].(map[string]any) }
	for name, body := range map[string][]byte{
		"not JSON":       []byte("payload"),
		"no action":      change(func(m map[string]any) { delete(m, "action") }),
		"a path":         change(func(m map[string]any) { m["repository"].(map[string]any)["full_name"] = "../../user" }),
		"a dot segment":  change(func(m map[string]any) { m["repository"].(map[string]any)["full_name"] = "octo-org/.." }),
		"three parts":    change(func(m map[string]any) { m["repository"].(map[string]any)["full_name"] = "a/b/c" }),
		"no number":      change(func(m map[string]any) { pr(m)["number"] = 0 }),
		"a branch name":  change(func(m map[string]any) { pr(m)["head"].(map[string]any)["sha"] = "main" }),
		"a short commit": change(func(m map[string]any) { pr(m)["base"].(map[string]any)["sha"] = "9c8d7e6" }),
	} {
		if _, _, err := parsePullRequest(body); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestFormEncodedPayload(t *testing.T) {
	t.Parallel()
	d := recorded(t)
	form := url.Values{"payload": {string(d.body)}}.Encode()
	got, err := payloadOf("application/x-www-form-urlencoded", []byte(form))
	if err != nil || string(got) != string(d.body) {
		t.Fatalf("payloadOf(form) = %d bytes, %v", len(got), err)
	}
	got, err = payloadOf("application/json", d.body)
	if err != nil || string(got) != string(d.body) {
		t.Fatalf("payloadOf(json) = %d bytes, %v", len(got), err)
	}
}
