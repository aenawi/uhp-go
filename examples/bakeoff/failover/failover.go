// Package failover sends one task to the first of several harnesses that can
// take it.
//
//	res, err := failover.Run(ctx, client.Create, []failover.Target{
//		{Harness: "claude-code"}, {Harness: "codex"}, {Harness: "pi"},
//	}, uhp.CreateResponseRequest{Input: "Summarise CHANGES.md"}, "nightly-summary/2026-11-29")
//
// A harness can be out of reach for reasons that have nothing to do with the
// task: its CLI is missing or logged out, the server is already running as
// many harness processes as it allows, the model is not one the harness can
// serve today, or the provider's quota is spent. The next harness may well do
// the job, so Run tries it. A task that is wrong is wrong everywhere, so
// invalid_input ends the run at the first harness, and so does every failure
// Run cannot be sure about.
//
// It ships with the bakeoff example, which judges on the first of several
// harnesses that can take the judging, and is a package of its own so that the
// other examples, and anyone copying them, can import it.
package failover

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/aenawi/uhp-go/uhp"
)

// Target is one place to send the task: a harness, and the model to ask it
// for.
type Target struct {
	// Harness is the harness's id, as metadata.harness_id takes it.
	Harness string
	// Model is the model to ask for. Empty asks for the harness's default.
	//
	// A model belongs to the target rather than the request, because a model
	// one harness runs is usually one the next cannot: the request's own
	// Model is replaced by this, empty or not.
	Model string
}

func (t Target) String() string {
	if t.Model == "" {
		return t.Harness
	}
	return t.Harness + " (" + t.Model + ")"
}

// Send runs the task on one target and returns how it ended.
//
// [uhp.Client.Create] is one, as a method value: client.Create. A caller that
// needs the task's id while it runs, to cancel it or to find it again after a
// crash, streams it instead and returns the terminal event's response.
//
// A task that ran and failed is a response, not an error, as it is from
// Create. An error is a request that was refused, or one whose outcome is
// unknown.
type Send func(ctx context.Context, req uhp.CreateResponseRequest, idempotencyKey string) (*uhp.Response, error)

// Attempt is one target tried, and how it went.
type Attempt struct {
	Target Target
	// Key is the Idempotency-Key it was sent with; see [KeyFor].
	Key string
	// Response is the task, or nil when the request was refused.
	Response *uhp.Response
	// Err is why the run moved on from this target or stopped on it. It is
	// nil for the attempt that answered.
	Err error
}

// Result is a run that got an answer.
type Result struct {
	// Response is the answer, whatever its status. It is completed,
	// incomplete or cancelled, or failed for a reason [MovesOn] does not
	// pass over: a task that ran and failed for its own reasons is an
	// answer, and running it again elsewhere is a retry, not a failover.
	Response *uhp.Response
	// Target is where it came from.
	Target Target
	// Attempts is every target tried, in order, this one last.
	Attempts []Attempt
}

// Error is a run that ended without an answer: every target failed in a way
// that moves on, or one failed in a way that does not.
type Error struct {
	// Attempts is every target tried, in order. The last is the one that
	// ended the run.
	Attempts []Attempt
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString("failover: ")
	if MovesOn(e.Unwrap()) {
		b.WriteString("no harness could take the task: ")
	}
	for i, a := range e.Attempts {
		if i > 0 {
			b.WriteString("; ")
		}
		fmt.Fprintf(&b, "%s: %v", a.Target, a.Err)
	}
	return b.String()
}

// Unwrap is the error that ended the run, so that [uhp.AsError] and
// errors.Is see why it stopped.
func (e *Error) Unwrap() error {
	if len(e.Attempts) == 0 {
		return nil
	}
	return e.Attempts[len(e.Attempts)-1].Err
}

// Run sends req to each target in turn, and returns the first answer.
//
// It moves on after the failures [MovesOn] names, whether the server refused
// the request with one or the task ran and failed with one. Anything else
// ends the run. That includes a response of any other status, which is the
// answer; a refusal that would be the same everywhere, such as invalid_input
// or a credential the server does not accept; and an error whose outcome is
// unknown, such as a connection that broke. A broken connection may have left
// the task running, and trying the next harness then could pay for the same
// work twice.
//
// Each target is sent its own Idempotency-Key, derived from key; see
// [KeyFor]. An empty key sends none, and a request without one is never
// retried by [uhp.Client].
//
// A continuation (req.PreviousResponseID) belongs to one harness, its
// session's, so a second target can only refuse it.
//
// A ctx that ends stops the run at the attempt in progress. Check ctx.Err()
// to tell that apart from a failure.
func Run(ctx context.Context, send Send, targets []Target, req uhp.CreateResponseRequest, key string) (*Result, error) {
	if len(targets) == 0 {
		return nil, errors.New("failover: no targets to try")
	}
	attempts := make([]Attempt, 0, len(targets))
	for _, t := range targets {
		a := Attempt{Target: t, Key: KeyFor(key, t)}
		resp, err := send(ctx, requestFor(req, t), a.Key)
		switch {
		case err != nil:
			a.Err = err
		case resp == nil:
			a.Err = errors.New("the request returned neither a response nor an error")
		default:
			a.Response = resp
			if f := failure(resp); f != nil && MovesOn(f) {
				a.Err = f
			}
		}
		attempts = append(attempts, a)
		if a.Err == nil {
			return &Result{Response: resp, Target: t, Attempts: attempts}, nil
		}
		if ctx.Err() != nil || !MovesOn(a.Err) {
			break
		}
	}
	return nil, &Error{Attempts: attempts}
}

// MovesOn reports whether err is a failure [Run] passes over for the next
// target: the harness cannot take the task right now, and another may.
//
//   - harness_unavailable: its CLI is not there, or the server is running as
//     many harness processes as it allows.
//   - model_unavailable: it cannot serve the model asked for.
//   - quota_exhausted: its provider's budget is spent. A 429, but not one to
//     wait out.
//   - timeout: it could not finish in time. This is the error code, which
//     says the work could not be done; a task that stopped at the
//     timeout_seconds budget it was given is incomplete, not failed, and is
//     an answer.
//
// rate_limited is not on the list. It says to send the same request again
// later, which [uhp.Client.Create] already does for a request with a key,
// and invalid_input never will be: a task that is wrong is wrong everywhere.
func MovesOn(err error) bool {
	e, ok := uhp.AsError(err)
	if !ok {
		return false
	}
	switch e.Code {
	case uhp.CodeHarnessUnavailable, uhp.CodeModelUnavailable, uhp.CodeQuotaExhausted, uhp.CodeTimeout:
		return true
	}
	return false
}

// KeyFor is the Idempotency-Key [Run] sends to one target: key, a slash, and
// sixteen hex digits of a digest of the target. An empty key stays empty.
//
// Each target needs a key of its own. A server binds a key to the task it
// started, failed ones included, and hands that task back to any request that
// carries the key again, so a second harness sent the first one's key would
// be handed the first one's failure. Deriving the keys rather than drawing new
// ones keeps the whole run idempotent: run it again with the same key, and a
// target that already has a task gets it back rather than starting another.
//
// Keep key under 200 bytes. Servers bound the header (uhpd at 255 bytes), and
// the derived key is 17 bytes longer.
func KeyFor(key string, t Target) string {
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(t.Harness + "\x00" + t.Model))
	return key + "/" + hex.EncodeToString(sum[:8])
}

// requestFor is req addressed to one target. The metadata is copied, so the
// caller's map is never written to.
func requestFor(req uhp.CreateResponseRequest, t Target) uhp.CreateResponseRequest {
	out := req
	out.Metadata = maps.Clone(req.Metadata)
	if out.Metadata == nil {
		out.Metadata = make(map[string]any, 1)
	}
	out.Metadata["harness_id"] = t.Harness
	out.Model = t.Model
	return out
}

// failure is a failed response's error, or nil for any other status.
func failure(resp *uhp.Response) error {
	if resp.Status != uhp.StatusFailed {
		return nil
	}
	if resp.Error == nil {
		return errors.New("the task failed without saying why")
	}
	return resp.Error
}
