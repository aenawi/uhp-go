package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/template"
)

// parsePrompt parses the prompt template and tries it on the CSV's header
// before any row is rendered, so that a misspelt column stops the run before
// the first task rather than at row 57, after 56 paid ones.
//
// missingkey=error is what makes the trial mean something: without it,
// {{.subjet}} renders as "<no value>" and the agent is asked about nothing.
// It does not reach the index function, though, so that is replaced too.
func parsePrompt(text string, header []string) (*template.Template, error) {
	if strings.TrimSpace(text) == "" {
		return nil, errors.New("the prompt is empty")
	}
	t, err := template.New("prompt").
		Option("missingkey=error").
		Funcs(template.FuncMap{"index": column}).
		Parse(text)
	if err != nil {
		return nil, err
	}
	blank := make(map[string]string, len(header))
	for _, h := range header {
		blank[h] = ""
	}
	if err := t.Execute(io.Discard, blank); err != nil {
		return nil, fmt.Errorf("%w (the CSV's columns are %s)", err, strings.Join(quote(header), ", "))
	}
	return t, nil
}

// column stands in for text/template's index, for the one kind of value a
// prompt is given: a row. The built-in hands back "" for a key the map does not
// have, so {{index . "First name"}} against a "first name" column would pass
// the trial in parsePrompt and send every row with a hole where the name
// should be.
func column(row map[string]string, name string) (string, error) {
	v, ok := row[name]
	if !ok {
		return "", fmt.Errorf("no column called %q", name)
	}
	return v, nil
}

// render fills the template with one row: each value under its column's
// name, so {{.subject}} is this row's subject. A column whose name is not a
// Go identifier is still reachable, as {{index . "first name"}}.
//
// Surrounding whitespace is trimmed, so that a prompt file's final newline
// neither reaches the agent nor changes the row's key.
func render(t *template.Template, header, row []string) (string, error) {
	data := make(map[string]string, len(header))
	for i, h := range header {
		data[h] = row[i]
	}
	var b strings.Builder
	if err := t.Execute(&b, data); err != nil {
		return "", err
	}
	return strings.TrimSpace(b.String()), nil
}

// fingerprint names the work a row asks for: the harness, the model and the
// prompt as the agent will read it.
//
// The rendered prompt stands in for "the template and the row's values"
// because it is exactly the part of them the agent sees. A column the template
// does not name can change without invalidating anything, and two rows whose
// prompts come out the same are the same work and share one task.
//
// The budgets are left out on purpose. A row that completed under -max-step 10
// has its answer, and raising the budget is no reason to pay for it again; a
// row that ran out of budget gets a new attempt number on a re-run anyway (see
// decide).
func fingerprint(harness, model, prompt string) string {
	h := sha256.New()
	for _, part := range []string{harness, model, prompt} {
		// Length-prefixed, so that no two different triples encode alike:
		// ("ab", "c") and ("a", "bc") would otherwise hash the same.
		fmt.Fprintf(h, "%d:%s,", len(part), part)
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

const keyPrefix = "agent-column"

// idempotencyKey is the Idempotency-Key for one attempt at a piece of work.
//
// uhpd binds an answer to the key, not to the body (docs/api.md#idempotency),
// so the key has to change whenever the work does, which the fingerprint
// takes care of. It also has to change when an attempt that ended without an
// answer is to be run again rather than handed back, which is what the attempt
// number is for. The whole key is about 50 bytes, well under the 255 uhpd
// accepts.
func idempotencyKey(fp string, attempt int) string {
	return keyPrefix + ":" + fp + ":" + strconv.Itoa(attempt)
}

// parseKey splits a key that idempotencyKey made. ok is false for anything
// else, including a key someone edited into out.csv by hand.
func parseKey(key string) (fp string, attempt int, ok bool) {
	rest, found := strings.CutPrefix(key, keyPrefix+":")
	if !found {
		return "", 0, false
	}
	fp, n, found := strings.Cut(rest, ":")
	if !found || fp == "" {
		return "", 0, false
	}
	attempt, err := strconv.Atoi(n)
	if err != nil || attempt < 1 {
		return "", 0, false
	}
	return fp, attempt, true
}

func quote(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = strconv.Quote(n)
	}
	return out
}
