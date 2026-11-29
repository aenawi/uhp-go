package main

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

// record is the run as team.json keeps it: enough to see what happened, find
// every task and session on the server again, and know which file came from
// whom.
type record struct {
	RunID    string              `json:"run_id"`
	Mode     string              `json:"mode"`    // steps, or group
	Outcome  string              `json:"outcome"` // completed, stopped, or did not complete
	Started  time.Time           `json:"started"`
	Ended    time.Time           `json:"ended"`
	Server   *uhp.Implementation `json:"server,omitempty"`
	Brief    string              `json:"brief"`
	PlanFile string              `json:"plan_file,omitempty"`
	Planner  []*turnRecord       `json:"planner,omitempty"`
	Plan     *Plan               `json:"plan"`
	Team     []memberRecord      `json:"team"`
	Steps    []*stepRecord       `json:"steps,omitempty"`
	Chat     []message           `json:"chat,omitempty"`
	Turns    []*turnRecord       `json:"turns"`
	Files    []*teamFile         `json:"files"`
	Left     []string            `json:"files_left_out,omitempty"`
	Problems []string            `json:"problems,omitempty"`
	Tasks    int                 `json:"tasks"`
	Cost     string              `json:"cost,omitempty"`
}

// memberRecord is one teammate, as the record keeps it.
type memberRecord struct {
	Name    string `json:"name"`
	Role    string `json:"role"`
	Agent   string `json:"agent"`
	Base    string `json:"base"`
	Model   string `json:"model,omitempty"`
	Harness string `json:"harness_id,omitempty"`
	// HarnessState is what became of its harness: deleted, kept, or left
	// behind when the delete failed.
	HarnessState string `json:"harness_state,omitempty"`
	Session      string `json:"session_id,omitempty"`
	Turns        int    `json:"turns"`
}

func (t *team) record() *record {
	r := &record{
		RunID: t.runID, Mode: "steps", Started: t.started, Ended: t.ended, Server: t.impl,
		Brief: t.cfg.brief, PlanFile: t.cfg.planFile, Planner: t.planner, Plan: t.plan,
		Steps: t.steps, Turns: t.turns, Files: t.folder.list(), Left: t.folder.left,
		Problems: t.problems, Tasks: t.tasks, Cost: t.cost(),
	}
	if t.cfg.group {
		r.Mode = "group"
	}
	if t.room != nil {
		r.Chat = t.room.log
	}
	switch {
	case t.stopped():
		r.Outcome = "stopped"
	case len(t.problems) > 0:
		r.Outcome = "did not complete"
	default:
		r.Outcome = "completed"
	}
	for _, m := range t.members {
		mr := memberRecord{
			Name: m.Name, Role: m.Role, Agent: m.Agent, Base: m.seat.Harness.Base, Model: m.seat.Model,
			HarnessState: m.state, Session: m.session, Turns: m.turns,
		}
		if m.harness != nil {
			mr.Harness = m.harness.ID
		}
		r.Team = append(r.Team, mr)
	}
	if r.Turns == nil {
		r.Turns = []*turnRecord{}
	}
	return r
}

// writeBundle writes --out: every file in the team's folder, at its latest
// version, under files/, and beside them TEAM.md, the run told for a person,
// and team.json, the same for a program.
//
// A zip that an earlier run left there is moved aside first, not written
// over: it is work that was paid for.
func (t *team) writeBundle() error {
	kept, err := keep(t.cfg.out)
	if err != nil {
		return err
	}
	if kept != "" {
		t.log.logf("kept the zip already at %s as %s", t.cfg.out, kept)
	}
	t.ended = time.Now()
	rec := t.record()
	data, err := marshalIndent(rec)
	if err != nil {
		return err
	}
	files := t.folder.list()
	err = writeAtomic(t.cfg.out, func(w io.Writer) error {
		zw := zip.NewWriter(w)
		for _, f := range files {
			if err := addToZip(zw, "files/"+f.Name, f.data, t.ended); err != nil {
				return err
			}
		}
		if err := addToZip(zw, "TEAM.md", []byte(teamMarkdown(rec)), t.ended); err != nil {
			return err
		}
		if err := addToZip(zw, "team.json", data, t.ended); err != nil {
			return err
		}
		return zw.Close()
	})
	if err != nil {
		return err
	}
	t.log.logf("wrote %s: %s from the team, with TEAM.md and team.json", t.cfg.out, plural(len(files), "file"))
	return nil
}

// addToZip adds one file. The names are agent-team's own: files/ and a name
// flatName made, which has no folder in it to climb out of.
func addToZip(zw *zip.Writer, name string, data []byte, at time.Time) error {
	w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: at})
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

// teamMarkdown is TEAM.md: the job, the team, the steps or the chat, where
// every file came from, and what the run cost. Everything an agent wrote is
// fenced, so that none of it can pass for the record's own words.
func teamMarkdown(r *record) string {
	var b strings.Builder
	title := clip(oneLine(firstLine(r.Brief)), 70)
	fmt.Fprintf(&b, "# agent-team: %s\n\n", title)
	server := "the server"
	if r.Server != nil {
		server = r.Server.Name + " " + r.Server.Version
	}
	fmt.Fprintf(&b, "Run `%s`, in %s mode, on %s, from %s to %s. Outcome: %s.\n\n", r.RunID, r.Mode, server,
		r.Started.Format("2006-01-02 15:04:05"), r.Ended.Format("15:04:05"), r.Outcome)

	fmt.Fprintf(&b, "## The job\n\n%s\n\n", fenced(r.Brief))
	if r.PlanFile != "" {
		fmt.Fprintf(&b, "The plan was read from `%s`.\n\n", r.PlanFile)
	}

	b.WriteString("## The team\n\n| Teammate | Role | Agent | Harness |\n| --- | --- | --- | --- |\n")
	for _, m := range r.Team {
		agent := m.Base
		if m.Model != "" {
			agent += ", " + m.Model
		}
		harness := "`" + m.Harness + "`"
		if m.HarnessState != "" {
			harness += " " + m.HarnessState
		}
		writeRow(&b, []string{m.Name, m.Role, agent, harness})
	}
	if r.Plan != nil {
		for _, tm := range r.Plan.Team {
			fmt.Fprintf(&b, "\n### %s\n\n%s\n", tm.Name, fenced(tm.Instructions))
		}
	}

	if len(r.Steps) > 0 {
		b.WriteString("\n## Steps\n")
		for _, s := range r.Steps {
			fmt.Fprintf(&b, "\n### %d. %s\n\n%s\n\n%s\n", s.Number, s.Teammate, fenced(s.Task), turnLine(s.Turn))
			if s.Turn != nil && s.Turn.Answer != "" {
				fmt.Fprintf(&b, "\n%s\n", fenced(s.Turn.Answer))
			}
		}
	}

	if len(r.Chat) > 0 {
		b.WriteString("\n## The chat\n")
		for _, msg := range r.Chat {
			who := msg.From
			if who == person {
				who = "you"
			}
			fmt.Fprintf(&b, "\n**%s:**\n\n%s\n", who, fenced(msg.Text))
		}
		var passes []string
		for _, tr := range r.Turns {
			if tr.Status == "completed" && isSkip(tr.Answer) {
				passes = append(passes, fmt.Sprintf("%s (%s)", tr.Who, tr.Label))
			}
		}
		if len(passes) > 0 {
			fmt.Fprintf(&b, "\nPassed with %s: %s.\n", skipWord, strings.Join(passes, ", "))
		}
	}

	b.WriteString("\n## Files\n\n")
	if len(r.Files) == 0 {
		b.WriteString("The team wrote no files.\n")
	} else {
		b.WriteString("The latest version of each, under `files/`.\n\n| File | By | Version | Bytes |\n| --- | --- | --- | --- |\n")
		for _, f := range r.Files {
			writeRow(&b, []string{"`" + f.Name + "`", f.Author, fmt.Sprint(f.Version), thousands(int(f.Bytes))})
		}
	}
	if len(r.Left) > 0 {
		b.WriteString("\nLeft out:\n\n")
		for _, l := range r.Left {
			fmt.Fprintf(&b, "- %s\n", l)
		}
	}

	if len(r.Problems) > 0 {
		b.WriteString("\n## What did not complete\n\n")
		for _, p := range r.Problems {
			fmt.Fprintf(&b, "- %s\n", oneLine(p))
		}
	}
	if r.Cost != "" {
		fmt.Fprintf(&b, "\n## Cost\n\n%s.\n", r.Cost)
	}
	return printable(b.String())
}

// turnLine is how a turn went, on one line.
func turnLine(tr *turnRecord) string {
	if tr == nil {
		return "Not run."
	}
	line := tr.Status + " in " + seconds(tr.Seconds)
	if tr.Response != "" {
		line += " (`" + tr.Response + "`)"
	}
	line += "."
	if tr.Detail != "" {
		line += " " + oneLine(tr.Detail) + "."
	}
	if len(tr.Handed) > 0 {
		line += " Handed " + strings.Join(tr.Handed, ", ") + "."
	}
	if len(tr.Wrote) > 0 {
		line += " Wrote " + strings.Join(tr.Wrote, ", ") + "."
	}
	return line
}

func writeRow(w io.Writer, cells []string) {
	for i, c := range cells {
		cells[i] = strings.ReplaceAll(oneLine(c), "|", `\|`)
	}
	fmt.Fprintf(w, "| %s |\n", strings.Join(cells, " | "))
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return strings.TrimLeft(line, "# ")
}

// prepareOut makes sure --out can be written before anything is spent: a zip
// an earlier run left there is moved aside, and the directory is tried.
func prepareOut(path string, log *logger) error {
	kept, err := keep(path)
	if err != nil {
		return err
	}
	if kept != "" {
		log.logf("kept the zip already at %s as %s", path, kept)
	}
	return writeAtomic(path+".check", func(io.Writer) error { return errCheckOnly })
}

// errCheckOnly ends a write that only checked the directory can be written.
var errCheckOnly = errors.New("check only")

// keep moves an existing file aside, to a name beside it stamped with its
// last change: agent-team.zip becomes agent-team.20261129-091500.zip. It
// returns the new name, or "" when there was nothing to move.
func keep(path string) (string, error) {
	info, err := os.Lstat(path) // #nosec G703 -- --out, which the user named.
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file; name another with --out", path)
	}
	ext := filepath.Ext(path)
	stem := strings.TrimSuffix(path, ext) + "." + info.ModTime().Format("20060102-150405")
	kept := stem + ext
	for n := 2; ; n++ {
		_, err := os.Lstat(kept) // #nosec G703 -- the same name, with a date added.
		if errors.Is(err, fs.ErrNotExist) {
			break
		}
		kept = fmt.Sprintf("%s-%d%s", stem, n, ext)
	}
	return kept, os.Rename(path, kept) // #nosec G703 -- the same two names.
}

// writeAtomic replaces path with what write produces, or leaves it as it was.
// A write that returns errCheckOnly leaves nothing, and reports success: the
// directory can be written.
func writeAtomic(path string, write func(io.Writer) error) (err error) {
	// #nosec G703 -- the user names --out, and making its directory is part
	// of writing where they asked.
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
			if errors.Is(err, errCheckOnly) {
				err = nil
			}
		}
	}()
	if err = write(tmp); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
