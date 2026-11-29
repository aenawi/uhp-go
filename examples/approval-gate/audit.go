package main

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

// audit appends each question and its answer to a JSON-lines file: who was
// asked what, and what they said, beside the response that asked. It is the
// approval trail, so it is written when the server takes the answer and not
// before. A secret answer is never written.
type audit struct {
	f *os.File
}

// auditEntry is one line of the file.
type auditEntry struct {
	AnsweredAt string                   `json:"answered_at"`
	ResponseID string                   `json:"response_id"`
	SessionID  string                   `json:"session_id,omitempty"`
	RequestID  string                   `json:"input_request_id"`
	Kind       string                   `json:"kind"`
	Prompt     string                   `json:"prompt"`
	Options    []uhp.InputRequestOption `json:"options,omitempty"`
	Answer     string                   `json:"answer"`
	Label      string                   `json:"label,omitempty"`
}

// secretInAudit stands in for a secret answer in the file.
const secretInAudit = "(secret, not recorded)"

func openAudit(path string) (*audit, error) {
	if path == "" {
		return &audit{}, nil
	}
	// #nosec G304 -- the user names the log file; it is the program's output.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening --log: %w", err)
	}
	return &audit{f: f}, nil
}

func (a *audit) record(resp *uhp.Response, q *uhp.OutputItem, answer string) {
	if a == nil || a.f == nil {
		return
	}
	e := auditEntry{
		AnsweredAt: time.Now().UTC().Format(time.RFC3339),
		ResponseID: resp.ID, RequestID: q.ID, Kind: q.Kind, Prompt: q.Prompt, Options: q.Options,
		Answer: answer,
	}
	e.SessionID, _ = resp.Metadata["session_id"].(string)
	for _, o := range q.Options {
		if o.ID == answer {
			e.Label = o.Label
		}
	}
	if q.Kind == "secret" {
		e.Answer = secretInAudit
	}
	line, err := json.Marshal(e)
	if err != nil {
		return
	}
	_, _ = a.f.Write(append(line, '\n'))
}

func (a *audit) close() error {
	if a == nil || a.f == nil {
		return nil
	}
	return a.f.Close()
}
