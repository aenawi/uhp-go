package main

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/aenawi/uhp-go/uhp"
)

// reviewMarkdown is what review prints: the agent's review, its @mentions
// defused, and a line saying where it came from.
func reviewMarkdown(res *result, h *uhp.Harness, shareURL string) string {
	return defuseMentions(res.review) + "\n\n" + footer(h, res.resp, shareURL) + "\n"
}

// commentBody is the comment serve posts on a pull request: the marker that
// says this commit has been reviewed, a heading naming the commit, the
// review, and where it came from. It fits in one GitHub comment.
func commentBody(marker, head string, res *result, h *uhp.Harness, shareURL string) string {
	top := marker + "\n**pr-reviewer** reviewed " + head + "\n\n"
	bottom := "\n\n" + footer(h, res.resp, shareURL) + "\n"
	room := maxComment - utf8.RuneCountInString(top) - utf8.RuneCountInString(bottom)
	return top + fit(defuseMentions(res.review), room) + bottom
}

// footer says that an agent wrote the review, from what, on what, and what it
// does not do.
func footer(h *uhp.Harness, resp *uhp.Response, shareURL string) string {
	on := h.Base
	if resp != nil && resp.Model != "" {
		on += ", " + resp.Model
	}
	s := fmt.Sprintf("_An agent wrote this review from the diff alone (%s). It comments, and never approves or merges._", on)
	if shareURL != "" {
		s += fmt.Sprintf(" [The whole run](%s) is public to anyone with the link.", shareURL)
	}
	return s
}

// maxComment is the most characters GitHub takes in one comment.
const maxComment = 65536

// fit cuts a review to n characters, closing a code block the cut leaves open
// and saying it was cut.
func fit(review string, n int) string {
	const note = "\n\n_The review was cut here to fit in one GitHub comment._"
	if utf8.RuneCountInString(review) <= n {
		return review
	}
	keep := n - utf8.RuneCountInString(note) - len("\n```")
	cut := []rune(review)[:max(keep, 0)]
	out := string(cut)
	if inFence(out) {
		out += "\n```"
	}
	return out + note
}

// inFence reports whether text ends inside a fenced code block.
func inFence(text string) bool {
	open := false
	for line := range strings.SplitSeq(text, "\n") {
		if isFence(line) {
			open = !open
		}
	}
	return open
}

func isFence(line string) bool {
	t := strings.TrimLeft(line, " ")
	return len(line)-len(t) <= 3 && (strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~"))
}

// mention is an @mention as GitHub reads one, of a user or of a team: an @
// and a name, at the start of the text or after a character that cannot be
// part of an email address or a URL's path.
var mention = regexp.MustCompile(`(^|[^A-Za-z0-9_/])@([A-Za-z0-9])`)

// defuseMentions puts a zero-width space after the @ of every mention outside
// code. The text looks the same, and GitHub notifies nobody.
//
// The review is an agent's words after reading someone else's diff, and a
// hostile diff can ask it to name a hundred people. Text in code is left
// alone: GitHub notifies nobody for it, and changing it would change the code
// a review suggests.
func defuseMentions(review string) string {
	lines := strings.Split(review, "\n")
	fenced := false
	for i, line := range lines {
		if isFence(line) {
			fenced = !fenced
			continue
		}
		if fenced || strings.HasPrefix(line, "    ") || strings.HasPrefix(line, "\t") {
			continue // a code block, fenced or indented
		}
		lines[i] = outsideCode(line, func(text string) string {
			return mention.ReplaceAllString(text, "$1@\u200b$2")
		})
	}
	return strings.Join(lines, "\n")
}

// outsideCode applies change to the parts of a line that are not code spans.
// A span opens with a run of backticks and closes with a run as long; a run
// that never closes is text.
func outsideCode(line string, change func(string) string) string {
	var out strings.Builder
	rest := line
	for {
		open := strings.IndexByte(rest, '`')
		if open < 0 {
			out.WriteString(change(rest))
			return out.String()
		}
		ticks := open
		for ticks < len(rest) && rest[ticks] == '`' {
			ticks++
		}
		run := rest[open:ticks]
		closeAt := closingRun(rest[ticks:], len(run))
		if closeAt < 0 {
			out.WriteString(change(rest[:ticks]))
			rest = rest[ticks:]
			continue
		}
		end := ticks + closeAt + len(run)
		out.WriteString(change(rest[:open]))
		out.WriteString(rest[open:end])
		rest = rest[end:]
	}
}

// closingRun finds the first run of exactly n backticks in s.
func closingRun(s string, n int) int {
	for i := 0; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		j := i
		for j < len(s) && s[j] == '`' {
			j++
		}
		if j-i == n {
			return i
		}
		i = j
	}
	return -1
}
