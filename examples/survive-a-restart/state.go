package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// state is the job as this program keeps it between runs: what it asked, where
// it runs, and every turn it has been, oldest first. The newest turn is the one
// being followed. Written after every change, so a program stopped at any point
// starts again where it was.
type state struct {
	// Job names this job's idempotency keys, so a request sent again after a
	// lost connection — or by this program after its own restart — is
	// recognised by the server as the one it already has.
	Job          string `json:"job"`
	Harness      string `json:"harness"`
	Model        string `json:"model,omitempty"`
	Task         string `json:"task"`
	Instructions string `json:"instructions,omitempty"`
	Note         string `json:"note"`

	Session string   `json:"session,omitempty"`
	Turns   []string `json:"turns"`
	Resumes int      `json:"resumes"`
	Done    bool     `json:"done,omitempty"`

	Started time.Time `json:"started"`

	path string
}

// openJob is the job this run follows: a new one when a task was given, or the
// one the state file holds.
//
// A new job does not overwrite one that is still going, which would lose the
// only record of where it runs. A finished one is replaced.
func openJob(cfg config) (*state, error) {
	old, err := loadState(cfg.statePath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if cfg.task == "" {
		if old == nil {
			return nil, fmt.Errorf("no job to pick up: %s does not exist. Give the job as the argument to start one",
				cfg.statePath)
		}
		if old.Done {
			return nil, fmt.Errorf("the job in %s is already done; give a new job as the argument to start one",
				cfg.statePath)
		}
		// The note is the person's to change between runs, when they give
		// one; everything else is the job's.
		if cfg.noteGiven {
			old.Note = cfg.note
		}
		return old, nil
	}
	if old != nil && !old.Done {
		return nil, fmt.Errorf("%s holds a job that is not finished (%s); run with no job to pick it up, or "+
			"give --state a different file", cfg.statePath, old.current())
	}
	st := &state{
		Job: newJobID(), Harness: cfg.harness, Model: cfg.model, Task: cfg.task,
		Instructions: cfg.instructions, Note: cfg.note, Turns: []string{},
		Started: time.Now().UTC().Truncate(time.Second), path: cfg.statePath,
	}
	// Saved before anything is sent, so the job's key exists before the
	// first request does: a program stopped between sending it and hearing
	// back sends the same request again, under the same key.
	return st, st.save()
}

func newJobID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail on any platform Go supports.
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

func loadState(path string) (*state, error) {
	// #nosec G304 -- the user names the state file; it is the program's own.
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var st state
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("%s is not a job this program wrote: %w", path, err)
	}
	if st.Job == "" || st.Harness == "" {
		return nil, fmt.Errorf("%s is not a job this program wrote", path)
	}
	st.path = path
	return &st, nil
}

// save writes the state whole, or not at all: to a file beside it that is then
// renamed over it, so a program stopped mid-write leaves the last good state.
func (s *state) save() error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), "."+filepath.Base(s.path)+".*")
	if err != nil {
		return err
	}
	// #nosec G703 -- the temporary file this function just created beside the state file.
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path) // #nosec G703 -- the user names the state file; it is the program's own.
}

// current is the turn being followed, or "" before the first is named.
func (s *state) current() string {
	if len(s.Turns) == 0 {
		return ""
	}
	return s.Turns[len(s.Turns)-1]
}

// startKey is the first turn's idempotency key.
func (s *state) startKey() string { return "survive-a-restart/" + s.Job + "/start" }

// resumeKey is the idempotency key of the resume of one cut turn. It is the
// same however many times it is sent, by however many runs of this program, so
// a resume sent again after a lost connection is the same resume.
func (s *state) resumeKey(cut string) string { return "survive-a-restart/" + s.Job + "/resume/" + cut }
