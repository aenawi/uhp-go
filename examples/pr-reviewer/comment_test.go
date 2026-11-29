package main

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/aenawi/uhp-go/uhp"
)

func TestDefuseMentions(t *testing.T) {
	t.Parallel()
	const z = "​"
	for _, c := range []struct{ in, want string }{
		{"@alice, look", "@" + z + "alice, look"},
		{"ask @octo-org/security", "ask @" + z + "octo-org/security"},
		{"(@bob) and [@carol]", "(@" + z + "bob) and [@" + z + "carol]"},
		{"mail bob@example.com", "mail bob@example.com"},
		{"see https://medium.com/@dave", "see https://medium.com/@dave"},
		{"annotate with `@Override`", "annotate with `@Override`"},
		{"``code with @x`` and @y", "``code with @x`` and @" + z + "y"},
		{"an open `@x", "an open `@" + z + "x"},
		{"```java\n@Override\n```\n@erin", "```java\n@Override\n```\n@" + z + "erin"},
		{"    @Indented code\n@frank", "    @Indented code\n@" + z + "frank"},
		{"a lone @ sign", "a lone @ sign"},
	} {
		if got := defuseMentions(c.in); got != c.want {
			t.Errorf("defuseMentions(%q) =\n%q\nwant\n%q", c.in, got, c.want)
		}
	}
}

func TestFitCutsAReviewToTheCommentLimit(t *testing.T) {
	t.Parallel()
	if got := fit("short", 100); got != "short" {
		t.Errorf("a short review was changed: %q", got)
	}
	long := strings.Repeat("word ", 100)
	got := fit(long, 120)
	if utf8.RuneCountInString(got) > 120 || !strings.HasSuffix(got, "to fit in one GitHub comment._") {
		t.Errorf("cut to %d characters:\n%s", utf8.RuneCountInString(got), got)
	}
	inCode := "Findings:\n```go\n" + strings.Repeat("x := 1\n", 50)
	got = fit(inCode, 150)
	if utf8.RuneCountInString(got) > 150 || !strings.Contains(got, "\n```\n\n_The review was cut") {
		t.Errorf("a cut inside a code block left it open:\n%s", got)
	}
	multibyte := strings.Repeat("报告", 100)
	if got := fit(multibyte, 90); !utf8.ValidString(got) || utf8.RuneCountInString(got) > 90 {
		t.Errorf("a cut through multibyte text: %q", got)
	}
}

func TestACommentFitsWhateverTheReview(t *testing.T) {
	t.Parallel()
	res := &result{review: strings.Repeat("A long review. ", 10_000), resp: &uhp.Response{Model: "m"}}
	body := commentBody("<!-- pr-reviewer x y -->", headA, res, &uhp.Harness{Base: "pi"}, "https://uhp.example.com/v1/shares/shr_1")
	if n := utf8.RuneCountInString(body); n > maxComment {
		t.Errorf("the comment is %d characters, over GitHub's %d", n, maxComment)
	}
	for _, part := range []string{"<!-- pr-reviewer x y -->\n", "(pi, m)", "shr_1"} {
		if !strings.Contains(body, part) {
			t.Errorf("the comment lacks %q", part)
		}
	}
}

func TestFooter(t *testing.T) {
	t.Parallel()
	h := &uhp.Harness{Base: "claude-code"}
	if got := footer(h, nil, ""); got != "_An agent wrote this review from the diff alone (claude-code). It comments, and never approves or merges._" {
		t.Errorf("footer without a model: %q", got)
	}
	got := footer(h, &uhp.Response{Model: "claude-opus-5"}, "https://x/s")
	if !strings.Contains(got, "(claude-code, claude-opus-5)") || !strings.HasSuffix(got, "[The whole run](https://x/s) is public to anyone with the link.") {
		t.Errorf("footer: %q", got)
	}
}

func TestReviewOf(t *testing.T) {
	t.Parallel()
	const review = "### Summary\nIt retries.\n\n### Findings\n1. A leak."
	for _, c := range []struct{ text, last, want string }{
		// pi: the narration and the review in one run of text.
		{"I'll read the diff first." + review, "", review},
		// The heading wins over the last message, which may be a closing word.
		{"Reading." + review + "Done.", "Done.", review + "Done."},
		// No heading: the text after the last tool call, where it is known.
		{"I'll read it.Fine as it is.", "Fine as it is.", "Fine as it is."},
		// No heading and no stream: all of it.
		{"I'll read it.Fine as it is.", "", "I'll read it.Fine as it is."},
	} {
		if got := reviewOf(c.text, c.last); got != c.want {
			t.Errorf("reviewOf(%q, %q) = %q, want %q", c.text, c.last, got, c.want)
		}
	}
}
