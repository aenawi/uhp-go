package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/aenawi/uhp-go/uhp"
)

// owners is codepilot's own record of whose conversation is whose, and of the
// task each conversation last started.
//
// A UHP server cannot keep it. uhpd has one principal: every API key is the
// same identity, so a session belongs to whoever holds a key, and alice and
// bob, who never hold one, are not anybody it has heard of. Telling them
// apart is the product's job, the same way it is for any other row a product
// stores for its users. In a real product this would be a table next to the
// users table.
//
// Two things are kept:
//
//   - sessions: who owns each one. Every route that names a session, a task or
//     a file checks it before calling the server.
//   - runs: the key and the request each conversation's latest task was
//     started with. Rejoining a task's stream means sending that request again
//     with that key (see app.events), and nothing else holds them. Only the
//     latest task of a session can still be running, so older ones are
//     dropped, and the record grows with the number of conversations rather
//     than the number of messages.
//
// With a path, every change is written to a JSON file through a temporary file
// and a rename, so a crash leaves the old file or the new one and never half of
// one. Without a path it lives in memory, and a restart forgets it: the
// conversations are still on the server, and nobody can open them through
// codepilot, which is the safe way for that to fail.
type owners struct {
	mu   sync.Mutex
	path string
	data ownersFile
}

type ownersFile struct {
	Sessions map[string]sessionRecord `json:"sessions"`
	Runs     map[string]runRecord     `json:"runs"`
}

type sessionRecord struct {
	User    string `json:"user"`
	LastRun string `json:"last_run,omitempty"`
}

// runRecord is what rejoining a task's stream takes: the request that started
// it and the Idempotency-Key it was sent with.
type runRecord struct {
	Session string                    `json:"session"`
	Key     string                    `json:"key"`
	Request uhp.CreateResponseRequest `json:"request"`
}

// errNotYours is a session that a task was recorded against for one user while
// another already owns it. Keys are derived per user (see idempotencyKey), so
// it cannot happen through codepilot. It is checked anyway, because what it
// would mean is relaying one person's conversation to another.
var errNotYours = errors.New("the conversation belongs to another user")

func openOwners(path string) (*owners, error) {
	o := &owners{path: path, data: ownersFile{
		Sessions: map[string]sessionRecord{},
		Runs:     map[string]runRecord{},
	}}
	if path == "" {
		return o, nil
	}
	// #nosec G304 -- the operator names the state file with --state.
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return o, nil
	}
	if err != nil {
		return nil, err
	}
	// A file that does not parse stops the start rather than being replaced
	// with an empty one: it is the only record of whose conversation is
	// whose, and starting over would orphan every one of them.
	if err := json.Unmarshal(raw, &o.data); err != nil {
		return nil, fmt.Errorf("%s: %w; move it aside to start with no conversations", path, err)
	}
	if o.data.Sessions == nil {
		o.data.Sessions = map[string]sessionRecord{}
	}
	if o.data.Runs == nil {
		o.data.Runs = map[string]runRecord{}
	}
	return o, nil
}

// owner is the user a session belongs to, or "" for one codepilot did not
// start.
func (o *owners) owner(session string) string {
	if session == "" {
		return ""
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.data.Sessions[session].User
}

// sessionsOf is the set of sessions a user owns.
func (o *owners) sessionsOf(user string) map[string]bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make(map[string]bool)
	for id, rec := range o.data.Sessions {
		if rec.User == user {
			out[id] = true
		}
	}
	return out
}

// run is the record of a task codepilot started.
func (o *owners) run(id string) (runRecord, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	run, ok := o.data.Runs[id]
	return run, ok
}

// recordRun notes that user started task id in session, which makes the
// session theirs if it is new. A task already recorded keeps the request it was
// first recorded with: a retry of a message sends the same key with a request
// built afresh, and the first one is what the key was bound to.
//
// The record is kept in memory even when the file cannot be written, and the
// error is returned for the caller to report. The next change tries the write
// again.
func (o *owners) recordRun(user, id string, run runRecord) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	rec, known := o.data.Sessions[run.Session]
	if known && rec.User != user {
		return errNotYours
	}
	if _, seen := o.data.Runs[id]; !seen {
		o.data.Runs[id] = run
	}
	if rec.LastRun != "" && rec.LastRun != id {
		delete(o.data.Runs, rec.LastRun)
	}
	o.data.Sessions[run.Session] = sessionRecord{User: user, LastRun: id}
	return o.saveLocked()
}

// saveLocked writes the record to its file, if it has one. The caller holds mu.
func (o *owners) saveLocked() error {
	if o.path == "" {
		return nil
	}
	raw, err := json.MarshalIndent(o.data, "", "  ")
	if err != nil {
		return err
	}
	// The temporary file sits beside the real one, so the rename never
	// crosses a filesystem, and it is created 0600: the requests in it are
	// the users' own messages.
	tmp, err := os.CreateTemp(filepath.Dir(o.path), ".codepilot-*.json")
	if err != nil {
		return err
	}
	_, err = tmp.Write(raw)
	err = errors.Join(err, tmp.Sync(), tmp.Close())
	if err == nil {
		err = os.Rename(tmp.Name(), o.path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}
