package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aenawi/uhp-go/uhp"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

// entry is one value of --harness or --judge: a harness, and the model to ask
// it for when that is not its default, written harness=model.
type entry struct{ harness, model string }

// parseEntries reads a comma-separated list of entries. "=" splits a harness
// from its model because neither ever contains one, where model ids carry
// "/", ":", "." and "@".
func parseEntries(flagName, list string) ([]entry, error) {
	var out []entry
	for _, part := range strings.Split(list, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		harness, model, _ := strings.Cut(part, "=")
		harness, model = strings.TrimSpace(harness), strings.TrimSpace(model)
		if harness == "" {
			return nil, fmt.Errorf("--%s %q names a model and no harness; write harness=model", flagName, part)
		}
		if strings.HasSuffix(part, "=") && model == "" {
			return nil, fmt.Errorf("--%s %q names no model after the =; leave the = out for the harness's default",
				flagName, part)
		}
		out = append(out, entry{harness: harness, model: model})
	}
	if len(out) == 0 && strings.TrimSpace(list) != "" {
		return nil, fmt.Errorf("--%s names no harness", flagName)
	}
	return out, nil
}

// contestant is one harness in the bakeoff and how it did, and it is what
// bakeoff.json records for it. The unexported fields are the run's own
// bookkeeping and stay out of the file.
type contestant struct {
	Harness harnessInfo `json:"harness"`
	// Model is the model asked for. Empty asks for the harness's default,
	// which happens only when the server lists no models for it.
	Model string `json:"model"`
	// Ran is the model the response says ran, which a server may report
	// differently from the one asked for.
	Ran string `json:"model_ran,omitempty"`

	Status string `json:"status"`
	// Detail says why it stopped, failed, was refused or never ran.
	Detail string `json:"detail,omitempty"`
	Code   string `json:"code,omitempty"`

	ResponseID string `json:"response_id,omitempty"`
	SessionID  string `json:"session_id,omitempty"`

	// FirstToken and Total are milliseconds from sending the request that
	// started the task: to its first output, and to its end. Null when there
	// was none.
	FirstToken *int64 `json:"first_token_ms"`
	Total      *int64 `json:"total_ms"`
	// Polled says the stream broke, so Total runs to the read of the task
	// that found it ended, which can be a second late.
	Polled bool `json:"timed_by_polling,omitempty"`

	// Usage is null when the server did not count the tokens, never zeros.
	Usage *uhp.Usage `json:"usage"`
	// Files is what the task wrote, or null when the server does not keep
	// files or the list could not be read.
	Files []string `json:"files"`

	Answer string `json:"answer,omitempty"`

	// Label is the name the judge knew this answer by, and Score and Reason
	// are what it said. Absent when it was not judged.
	Label  string   `json:"label,omitempty"`
	Score  *float64 `json:"score,omitempty"`
	Reason string   `json:"score_reason,omitempty"`

	explicit bool      // named with --harness
	runnable bool      // will be, or was, sent a task
	sentAt   time.Time // when the request that started its task was sent
}

// harnessInfo is the part of the harness object bakeoff.json keeps. Status is
// uhpd's word for whether the harness can run, and empty on a server that
// does not say.
type harnessInfo struct {
	ID     string `json:"id"`
	Name   string `json:"name,omitempty"`
	Base   string `json:"base,omitempty"`
	Status string `json:"status,omitempty"`
}

func (c *contestant) name() string {
	if c.Harness.Name != "" {
		return c.Harness.Name
	}
	return c.Harness.ID
}

// counts reports whether the run's exit status depends on this contestant.
// A harness that was not ready is shown and not counted, unless --harness
// named it: then it was asked for and did not run.
func (c *contestant) counts() bool { return c.runnable || c.explicit }

// Statuses of a contestant, beside the four terminal statuses of a response.
const (
	statusNotReady   = "not ready"  // the server says the harness cannot run
	statusNotRun     = "not run"    // ready, and still not sent a task
	statusWaiting    = "waiting"    // about to be sent its task
	statusRetrying   = "retrying"   // refused for now, and waiting to try again
	statusRunning    = "running"    // the server has named its task
	statusCancelling = "cancelling" // Ctrl-C asked the server to stop it
	statusRefused    = "refused"    // the server would not start its task
	statusLost       = "lost"       // its task started and could not be followed to its end
)

// planned is who takes part in the bakeoff, and who judges it.
type planned struct {
	contestants []*contestant
	judges      []*contestant // ready, in the order to try them
}

// plan works out who takes part: every harness the server lists, or the ones
// --harness names; whether each one is ready; and which model each will be
// asked for. A harness --harness or --judge names that the server does not
// have stops the run here, before anything is spent.
func plan(ctx context.Context, c *uhp.Client, cfg config) (*planned, error) {
	var p planned
	var err error
	if len(cfg.harnesses) == 0 {
		p.contestants, err = everyHarness(ctx, c)
	} else {
		p.contestants, err = named(ctx, c, cfg.harnesses)
	}
	if err != nil {
		return nil, err
	}
	for _, ct := range p.contestants {
		chooseModel(ctx, c, ct)
	}

	if len(cfg.judges) == 0 {
		return &p, nil
	}
	judges, err := named(ctx, c, cfg.judges)
	if err != nil {
		return nil, fmt.Errorf("--judge: %w", err)
	}
	var why []string
	for _, j := range judges {
		chooseModel(ctx, c, j)
		if j.runnable {
			p.judges = append(p.judges, j)
		} else {
			why = append(why, j.name()+": "+j.Detail)
		}
	}
	if len(p.judges) == 0 {
		return nil, fmt.Errorf("no harness --judge names can judge: %s", strings.Join(why, "; "))
	}
	return &p, nil
}

// everyHarness is the default: every harness the server lists, each ready
// one to be sent the task.
//
// The list is decoded into uhpgo.Harness for its status, which is uhpd's
// addition to the harness object. Another server sends no status, and a
// harness whose readiness is not reported is tried, because nothing says it
// cannot run.
func everyHarness(ctx context.Context, c *uhp.Client) ([]*contestant, error) {
	var hs []uhpgo.Harness
	if err := c.ListHarnessesInto(ctx, &hs); err != nil {
		return nil, fmt.Errorf("listing the server's harnesses: %w", err)
	}
	if len(hs) == 0 {
		return nil, errors.New("the server has no harnesses")
	}
	out := make([]*contestant, 0, len(hs))
	for _, h := range hs {
		out = append(out, newContestant(h, "", false))
	}
	return out, nil
}

// named looks up each harness an entry names. The server resolves the name,
// so an alias it accepts (uhpd takes a base name, such as pi) works here as
// it does in a task. Two entries for the same harness and model are one.
func named(ctx context.Context, c *uhp.Client, entries []entry) ([]*contestant, error) {
	type seenKey struct{ id, model string }
	seen := make(map[seenKey]bool)
	var out []*contestant
	for _, e := range entries {
		var h uhpgo.Harness
		if err := c.GetHarnessInto(ctx, e.harness, &h); err != nil {
			if apiErr, ok := uhp.AsError(err); ok && apiErr.Code == uhp.CodeHarnessNotFound {
				return nil, fmt.Errorf("the server has no harness %q%s", e.harness, harnessList(ctx, c))
			}
			return nil, fmt.Errorf("reading harness %q: %w", e.harness, err)
		}
		if seen[seenKey{h.ID, e.model}] {
			continue
		}
		seen[seenKey{h.ID, e.model}] = true
		out = append(out, newContestant(h, e.model, true))
	}
	return out, nil
}

func newContestant(h uhpgo.Harness, model string, explicit bool) *contestant {
	ct := &contestant{
		Harness:  harnessInfo{ID: h.ID, Name: h.Name, Base: h.Base, Status: h.Status},
		Model:    model,
		Status:   statusWaiting,
		explicit: explicit,
		runnable: true,
	}
	if h.Status != "" && h.Status != uhpgo.HarnessReady {
		ct.Status, ct.Detail, ct.runnable = statusNotReady, "the server reports it "+h.Status, false
	}
	return ct
}

// harnessList is the server's harnesses, for a message about one it lacks.
func harnessList(ctx context.Context, c *uhp.Client) string {
	hs, err := c.ListHarnesses(ctx)
	if err != nil || len(hs) == 0 {
		return ""
	}
	names := make([]string, 0, len(hs))
	for _, h := range hs {
		names = append(names, fmt.Sprintf("%s (%s)", h.ID, h.Name))
	}
	return "; it has " + strings.Join(names, ", ")
}

// chooseModel settles the model a ready contestant is asked for, or why it
// will not run.
func chooseModel(ctx context.Context, c *uhp.Client, ct *contestant) {
	if !ct.runnable {
		return
	}
	ms, err := c.HarnessModels(ctx, ct.Harness.ID)
	if err != nil {
		// The task can still be sent: the server checks the model when it
		// arrives, and a refusal then is shown like any other.
		ms = nil
	}
	model, problem := pickModel(ms, ct.Model)
	if problem != "" {
		ct.Status, ct.Detail, ct.runnable = statusNotRun, problem, false
		return
	}
	ct.Model = model
}

// pickModel is the model to ask a harness for, given what the server says it
// can run right now, or the reason there is none. asked is the model named
// with harness=model, or empty for the harness's default.
//
// Available is computed by the server for the moment of asking, so a model
// listed as unavailable is not sent: the task could only be refused. A
// harness that lists no models at all is sent what was asked, and the server
// answers for it.
func pickModel(ms *uhp.HarnessModels, asked string) (model, problem string) {
	if ms == nil || len(ms.Models) == 0 {
		return asked, ""
	}
	find := func(id string) (uhp.Model, bool) {
		i := slices.IndexFunc(ms.Models, func(m uhp.Model) bool { return m.ID == id })
		if i < 0 {
			return uhp.Model{}, false
		}
		return ms.Models[i], true
	}

	if asked != "" {
		m, ok := find(asked)
		switch {
		case !ok:
			return "", fmt.Sprintf("it does not list model %q; it lists %s", asked, modelList(ms.Models))
		case !m.Available:
			return "", fmt.Sprintf("model %q is not available on it right now", asked)
		}
		return asked, ""
	}

	def := ms.Default
	if def == "" {
		if i := slices.IndexFunc(ms.Models, func(m uhp.Model) bool { return m.Default }); i >= 0 {
			def = ms.Models[i].ID
		}
	}
	if m, ok := find(def); ok && m.Available {
		return def, ""
	}
	// The default cannot be served right now. Another model the harness can
	// serve keeps it in the bakeoff, and the table says which one ran.
	for _, m := range ms.Models {
		if m.Available {
			return m.ID, ""
		}
	}
	return "", "none of its models is available right now"
}

// modelList is a short list of model ids for a message.
func modelList(models []uhp.Model) string {
	const most = 6
	ids := make([]string, 0, most)
	for i, m := range models {
		if i == most {
			return strings.Join(ids, ", ") + fmt.Sprintf(" and %d more", len(models)-most)
		}
		ids = append(ids, m.ID)
	}
	return strings.Join(ids, ", ")
}
