// Package askuser is how a harness here puts a question to the person (Tasks
// §3.2): the `ask_user` tool's definition, the rules a question follows, and a
// stdio MCP server that serves the tool.
//
// The tool does nothing but accept a question. Nothing waits inside it, because
// a wait can last days and a process held open that long is a run slot and a
// sandbox held open that long. The supervisor reads the call and its result off
// the harness's own stream and ends the turn at the result — see
// service.supervise and ADR-0012 — so the turn ends on this server's decision
// rather than on the model choosing to stop.
//
// The package imports the standard library and uhp only. It runs in two
// processes: in uhpd, which checks a question the stream reports, and in the
// short-lived `uhpd ask-user-mcp` child a runtime starts for the tool, which
// checks the same question before accepting it. One Parse for both is what
// keeps the two from disagreeing about what a valid question is.
package askuser

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aenawi/uhp-go/uhp"
)

const (
	// ToolName is the tool's name. §3.2 fixes it: a base with no question tool
	// of its own "is given a tool, and that tool MUST be named ask_user", so a
	// client — and the conformance suite — can ask any harness to put one.
	ToolName = "ask_user"

	// ServerName is the MCP server the tool is served under, which is how a
	// runtime that prefixes MCP tools spells it: Claude Code calls it
	// `mcp__uhpd__ask_user`. A harness may not configure an MCP server of its
	// own under this name, or the two would be one entry in the run's MCP
	// configuration and the question tool would vanish behind the operator's.
	ServerName = "uhpd"

	// ServeArg is the argument that makes uhpd serve the tool over stdin and
	// stdout instead of serving HTTP.
	ServeArg = "ask-user-mcp"
)

// The four kinds of question §3.2 defines.
const (
	KindChoice   = "choice"
	KindConfirm  = "confirm"
	KindFreeText = "free_text"
	KindSecret   = "secret"
)

// Bounds on a question. A model that writes past one is told which, and asks
// again; nothing is cut short silently, because a truncated question is a
// different question.
const (
	maxPromptRunes = 4000
	maxOptions     = 20
	maxOptionRunes = 200
)

// Question is a question a harness asked, in the input_request item's terms.
type Question struct {
	Kind   string
	Prompt string
	// Options are a choice's alternatives, or a confirm's. A confirm asked
	// without any is given yes and no, so every choice and confirm carries the
	// ids its answer is one of.
	Options []uhp.InputRequestOption
	// ExpiresAt is Unix seconds, or zero for a question that stands until it
	// is answered or passed over.
	ExpiresAt int64
}

// Parse checks a call's arguments, a JSON object, and returns the question they
// ask. An error says, in words the model can act on, what to change.
//
// Each field is read on its own rather than into one struct, so a field of the
// wrong type is named as that field rather than reported as an object that
// would not decode. Fields it does not know are ignored.
//
// `now` is when the question was asked, which an `expires_in_seconds` counts
// from.
func Parse(raw string, now time.Time) (Question, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fields); err != nil || fields == nil {
		return Question{}, errors.New("the arguments must be a JSON object")
	}
	// A field that is missing or not a string reads as "", which the checks
	// below refuse by value.
	var kind, prompt string
	_ = json.Unmarshal(fields["kind"], &kind)
	_ = json.Unmarshal(fields["prompt"], &prompt)

	q := Question{Kind: strings.TrimSpace(kind)}
	switch q.Kind {
	case KindChoice, KindConfirm, KindFreeText, KindSecret:
	default:
		return Question{}, fmt.Errorf("kind must be one of %s, %s, %s or %s",
			KindChoice, KindConfirm, KindFreeText, KindSecret)
	}
	q.Prompt = strings.TrimSpace(prompt)
	if q.Prompt == "" {
		return Question{}, errors.New("prompt must be the question, as the person will read it")
	}
	if utf8.RuneCountInString(q.Prompt) > maxPromptRunes {
		return Question{}, fmt.Errorf("prompt is longer than %d characters; ask something shorter", maxPromptRunes)
	}

	options, err := parseOptions(fields["options"])
	if err != nil {
		return Question{}, err
	}
	switch q.Kind {
	case KindChoice:
		if len(options) < 2 {
			return Question{}, errors.New("a choice needs at least two options")
		}
		q.Options = options
	case KindConfirm:
		switch len(options) {
		case 0:
			q.Options = []uhp.InputRequestOption{{ID: "yes", Label: "Yes"}, {ID: "no", Label: "No"}}
		case 1:
			return Question{}, errors.New("a confirm offers two answers, or none for yes and no")
		default:
			q.Options = options
		}
	default:
		if len(options) > 0 {
			return Question{}, fmt.Errorf("a %s question takes no options", q.Kind)
		}
	}

	if ttl := bytes.TrimSpace(fields["expires_in_seconds"]); len(ttl) > 0 && string(ttl) != "null" {
		var n float64
		if err := json.Unmarshal(ttl, &n); err != nil || n < 1 || n > math.MaxInt32 {
			return Question{}, errors.New("expires_in_seconds must be a number of seconds, 1 or more")
		}
		// Whole seconds, rounded down: the wire field is Unix seconds.
		q.ExpiresAt = now.Add(time.Duration(n) * time.Second).Unix()
	}
	return q, nil
}

// parseOptions reads `options`: absent, null, or a list of {id, label}
// objects. A bare string is read as an option whose id and label are both the
// string, since a model that writes ["red", "blue"] has said exactly that.
func parseOptions(raw json.RawMessage) ([]uhp.InputRequestOption, error) {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, errors.New("options must be a list of {id, label} objects")
	}
	if len(items) > maxOptions {
		return nil, fmt.Errorf("a question offers at most %d options", maxOptions)
	}
	out := make([]uhp.InputRequestOption, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		var o uhp.InputRequestOption
		var s string
		if json.Unmarshal(item, &s) == nil {
			o = uhp.InputRequestOption{ID: s, Label: s}
		} else if err := json.Unmarshal(item, &o); err != nil {
			return nil, errors.New("each option is an object with an id and a label")
		}
		o.ID, o.Label = strings.TrimSpace(o.ID), strings.TrimSpace(o.Label)
		if o.ID == "" || o.Label == "" {
			return nil, errors.New("each option needs an id and a label")
		}
		if utf8.RuneCountInString(o.ID) > maxOptionRunes || utf8.RuneCountInString(o.Label) > maxOptionRunes {
			return nil, fmt.Errorf("an option's id and label are at most %d characters each", maxOptionRunes)
		}
		if seen[o.ID] {
			return nil, fmt.Errorf("option id %q appears twice; each id names one answer", o.ID)
		}
		seen[o.ID] = true
		out = append(out, o)
	}
	return out, nil
}

// Fits reports whether an answer fits a question: one of the option ids for a
// choice or a confirm, and any text that is not blank for free_text and
// secret. A failure says why, for `input_response_invalid`.
func (q Question) Fits(answer string) error {
	switch q.Kind {
	case KindChoice, KindConfirm:
		for _, o := range q.Options {
			if answer == o.ID {
				return nil
			}
		}
		ids := make([]string, 0, len(q.Options))
		for _, o := range q.Options {
			ids = append(ids, fmt.Sprintf("%q", o.ID))
		}
		return fmt.Errorf("the answer to a %s question is one of its option ids: %s", q.Kind, strings.Join(ids, ", "))
	default:
		if strings.TrimSpace(answer) == "" {
			return fmt.Errorf("the answer to a %s question is text, and this one is blank", q.Kind)
		}
		// A secret reaches the harness in an environment variable, which no
		// operating system lets hold a NUL byte; refused here, it is an answer
		// to fix rather than a run that fails to start.
		if q.Kind == KindSecret && strings.ContainsRune(answer, 0) {
			return errors.New("a secret answer cannot contain a NUL byte")
		}
		return nil
	}
}

// Label is the label of the option an answer names, or "" when it names none.
func (q Question) Label(answer string) string {
	for _, o := range q.Options {
		if o.ID == answer {
			return o.Label
		}
	}
	return ""
}

// Text is the question in prose, for the turn's last message: §3.2 has the
// question there as well as in its item, so a client that renders only message
// items still shows the person what they are asked. A choice or a confirm
// lists its options with the id an answer names.
func (q Question) Text() string {
	var b strings.Builder
	b.WriteString(q.Prompt)
	for _, o := range q.Options {
		fmt.Fprintf(&b, "\n- %s (%s)", o.Label, o.ID)
	}
	return b.String()
}

// acceptedMarker is in the result of a call the tool accepted and in no other
// result: the tool's refusals and a runtime's own (a permission it was not
// given, a tool it could not reach) are prose without it.
const acceptedMarker = `"status":"input_required"`

// acceptedResult is the whole result of an accepted call. The turn is ended by
// the supervisor at this result, not by the model reading it; the note is for a
// model that gets one more step in before the stop lands, so that it spends it
// stopping.
const acceptedResult = `{` + acceptedMarker +
	`,"note":"The question is with the person. End your turn now; their answer will be your next message."}`

// Accepted reports whether a tool result is the tool accepting a question. A
// call that was refused is the model's to fix, and does not end the turn.
func Accepted(output string) bool { return strings.Contains(output, acceptedMarker) }
