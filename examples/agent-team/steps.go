package main

import (
	"fmt"
	"strings"

	"github.com/aenawi/uhp-go/uhp"
)

// stepRecord is one step of the plan, as the record keeps it.
type stepRecord struct {
	Number   int         `json:"number"`
	Teammate string      `json:"teammate"`
	Task     string      `json:"task"`
	Turn     *turnRecord `json:"turn"`
}

// runSteps is steps mode: each step of the plan, in order, on its teammate's
// harness. A step that does not complete ends the run, because the steps
// after it were planned to build on its work.
func (t *team) runSteps() error {
	n := len(t.plan.Steps)
	for i, st := range t.plan.Steps {
		if t.stopped() {
			return errStopped
		}
		m := t.member(st.Teammate)
		text := fmt.Sprintf("Step %d of %d is yours, %s:\n\n%s", i+1, n, m.Name, st.Task)
		if m.turns == 0 {
			text = jobText(t.cfg.brief) + "\n\n" + text
		}
		t.log.logf("step %d of %d: %s, %s", i+1, n, m.Name, clip(oneLine(st.Task), 80))
		tr, err := t.turn(m, fmt.Sprintf("step-%d", i+1), text)
		t.steps = append(t.steps, &stepRecord{Number: i + 1, Teammate: m.Name, Task: st.Task, Turn: tr})
		if err != nil {
			return fmt.Errorf("step %d (%s): %w", i+1, m.Name, err)
		}
		if tr.Status != string(uhp.StatusCompleted) {
			return fmt.Errorf("step %d (%s) ended %s: %s. The steps after it build on its work, so the run "+
				"stops here", i+1, m.Name, tr.Status, tr.Detail)
		}
	}
	t.log.logf("all %s completed", plural(n, "step"))
	return nil
}

// jobText is the job as a teammate first meets it in steps mode: the person's
// own words, fenced, so that nothing in them can pass for agent-team's.
func jobText(brief string) string {
	return "The job, in the words of the person who asked for it:\n\n" + fenced(brief)
}

// turn runs one turn for a teammate. The files it does not have yet are
// handed to it, its task runs on its own harness, continuing its session,
// and what it wrote is taken into the folder. That happens even when the turn
// did not complete, so that the bundle holds the work done before it stopped.
func (t *team) turn(m *member, label, text string) (*turnRecord, error) {
	tr := &turnRecord{Who: m.Name, Label: label}
	t.turns = append(t.turns, tr)
	input, handing, err := t.input(t.stops.work, text, t.folder.newFor(m))
	if len(handing) > 0 {
		t.log.logf("handing %s %s", m.Name, describeFiles(handing))
	}
	if err != nil {
		if t.stopped() {
			tr.Status = statusStopped
			return tr, errStopped
		}
		tr.Status, tr.Detail = statusRefused, err.Error()
		return tr, err
	}
	req := uhp.CreateResponseRequest{
		Input: input,
		// The teammate's own harness: a server refuses a continuation on any
		// other (harness_mismatch).
		Metadata: map[string]any{"harness_id": m.harness.ID},
	}
	if m.last != "" {
		last := m.last
		req.PreviousResponseID = &last
	}

	own := owner{session: m.session}
	if m.made {
		own.harness = m.harness.ID
	}
	resp, err := t.task(tr, own, req, newVoice(t.out, m.Name))
	if resp == nil {
		return tr, err
	}
	m.last = resp.ID
	if m.session == "" {
		m.session = sessionOf(resp)
	}
	m.turns++
	tr.Handed = names(handing)
	for _, f := range handing {
		m.have[f.Name] = max(m.have[f.Name], f.Version)
	}
	if m.session == "" {
		if err == nil {
			err = fmt.Errorf("the server did not say which session %s is in, so its files cannot be found", resp.ID)
		}
		return tr, err
	}

	// Under the context only the second Ctrl-C ends: a turn that has ended
	// has written what it wrote, and the first Ctrl-C promises to take that
	// in, whether it came before this or lands during it.
	wrote, cerr := t.collect(t.stops.after, m)
	if cerr != nil && t.stops.after.Err() != nil {
		cerr = errStopped
	}
	tr.Wrote = wrote
	switch {
	case len(wrote) > 0:
		t.log.logf("%s wrote %s", m.Name, strings.Join(wrote, ", "))
	case cerr == nil && tr.Status == string(uhp.StatusCompleted) && !t.cfg.group:
		// A step is planned to write a file, so one that wrote none is worth
		// a line. In the chat, a turn that only talks is the usual kind.
		t.log.logf("%s wrote no files", m.Name)
	}
	if cerr != nil && err == nil {
		err = cerr
	}
	return tr, err
}

// describeFiles names files for the log: "positioning.md (by strategist),
// copy.md (by reviewer, version 2)".
func describeFiles(files []*teamFile) string {
	parts := make([]string, len(files))
	for i, f := range files {
		name := f.Name
		if as := handName(f.Name); as != f.Name {
			name += " as " + as
		}
		parts[i] = fmt.Sprintf("%s (by %s", name, f.Author)
		if f.Version > 1 {
			parts[i] += fmt.Sprintf(", version %d", f.Version)
		}
		parts[i] += ")"
	}
	return strings.Join(parts, ", ")
}
