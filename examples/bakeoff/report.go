package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

// report is bakeoff.json: the run, the task, every contestant and the judge.
type report struct {
	RunID     string     `json:"run_id"`
	StartedAt time.Time  `json:"started_at"`
	EndedAt   *time.Time `json:"ended_at"` // null until the run ends
	// Implementation names the server software, when it says.
	Implementation *uhp.Implementation `json:"implementation"`

	Prompt         string `json:"prompt"`
	MaxStep        *int   `json:"max_step"`
	TimeoutSeconds *int   `json:"timeout_seconds"`
	// FilesKept says whether the server keeps the files tasks write, and so
	// whether each contestant's "files" could be listed at all.
	FilesKept bool `json:"files_kept"`

	Contestants []*contestant `json:"contestants"`
	Judge       *judgement    `json:"judge"`
}

func (b *bakeoff) report() report {
	r := report{
		RunID: b.runID, StartedAt: b.started.UTC(), Implementation: b.impl,
		Prompt: b.cfg.prompt, FilesKept: b.caps.FilesOutput,
		Contestants: b.all, Judge: b.judged,
	}
	r.MaxStep, r.TimeoutSeconds = b.budgets()
	if !b.ended.IsZero() {
		end := b.ended.UTC()
		r.EndedAt = &end
	}
	return r
}

// open makes room for this run's files before anything starts, so that an
// --out nobody can write to is found out while that is still free. A file an
// earlier run left at either path is moved aside, not written over: a
// bakeoff costs money, and last week's numbers are how a regression shows.
func (b *bakeoff) open() error {
	for _, path := range []string{b.cfg.out, b.cfg.summary} {
		kept, err := keep(path)
		if err != nil {
			return err
		}
		if kept != "" {
			b.view.logf("kept the last run's %s as %s", path, kept)
		}
	}
	return b.save()
}

// checkpoint saves bakeoff.json as the run stands, so that a run that dies
// halfway leaves the ids of the tasks it started. A write that fails is
// logged and tried again at the next checkpoint; the last one is checked.
func (b *bakeoff) checkpoint() {
	if err := b.save(); err != nil {
		b.view.logf("could not write %s: %v", b.cfg.out, err)
	}
}

func (b *bakeoff) save() error {
	data, err := json.MarshalIndent(b.report(), "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(b.cfg.out, func(w io.Writer) error {
		_, err := w.Write(append(data, '\n'))
		return err
	})
}

// writeSummary writes bakeoff.md: the table, why anything did not complete,
// the judge's scores, and every answer, for a person to read or to paste into
// an issue.
func (b *bakeoff) writeSummary() error {
	return writeAtomic(b.cfg.summary, func(w io.Writer) error {
		_, err := io.WriteString(w, b.markdown())
		return err
	})
}

func (b *bakeoff) markdown() string {
	var s strings.Builder
	fmt.Fprintf(&s, "# Bakeoff %s\n\n", b.started.UTC().Format("2006-01-02 15:04 MST"))
	fmt.Fprintf(&s, "Run `%s`", b.runID)
	if b.impl != nil && b.impl.Name != "" {
		fmt.Fprintf(&s, ", on %s %s", b.impl.Name, b.impl.Version)
	}
	if maxStep, timeout := b.budgets(); maxStep != nil || timeout != nil {
		var limits []string
		if maxStep != nil {
			limits = append(limits, plural(*maxStep, "tool call"))
		}
		if timeout != nil {
			limits = append(limits, seconds(millis(time.Duration(*timeout)*time.Second)))
		}
		fmt.Fprintf(&s, ", with each task held to %s", strings.Join(limits, " and "))
	}
	fmt.Fprintf(&s, ".\n\n## The task\n\n%s\n\n## Results\n\n", fence(b.cfg.prompt))

	scored := b.judged != nil && b.judged.scored()
	head := []string{"Harness", "Model", "Status", "First token", "Total", "Tokens in", "Tokens out", "Cache read",
		"Cache write", "Files"}
	if scored {
		head = append(head, "Score")
	}
	writeRow(&s, head)
	sep := make([]string, len(head))
	for i := range sep {
		sep[i] = "---"
		if i >= 3 {
			sep[i] = "---:"
		}
	}
	writeRow(&s, sep)
	unmetered := false
	for _, c := range b.all {
		row := []string{
			c.name(), c.modelCell(), c.statusCell(),
			seconds(c.FirstToken), c.totalCell(b.ended, true),
			tokens(c.Usage, true), tokens(c.Usage, false), cached(c.Usage, true), cached(c.Usage, false),
			c.filesCell(),
		}
		if scored {
			row = append(row, score(c.Score))
		}
		writeRow(&s, row)
		unmetered = unmetered || (c.Usage == nil && c.ResponseID != "")
	}

	var notes []string
	if unmetered {
		notes = append(notes, "Tokens are blank where the server did not count them.")
	}
	if !b.caps.FilesOutput {
		notes = append(notes, "Files are blank because the server does not keep the files tasks write.")
	}
	if len(notes) > 0 {
		fmt.Fprintf(&s, "\n%s\n", strings.Join(notes, " "))
	}
	var why []string
	for _, c := range b.all {
		if c.why() {
			why = append(why, fmt.Sprintf("- **%s:** %s", c.name(), oneLine(c.Detail)))
		}
	}
	if len(why) > 0 {
		fmt.Fprintf(&s, "\n%s\n", strings.Join(why, "\n"))
	}

	if j := b.judged; j != nil {
		fmt.Fprintf(&s, "\n## The judge\n\n%s\n", j.sentence(b.all))
		if scored {
			s.WriteString("\n")
			writeRow(&s, []string{"Answer", "Harness", "Score", "Why"})
			writeRow(&s, []string{"---", "---", "---:", "---"})
			for _, c := range byLabel(b.all) {
				writeRow(&s, []string{c.Label, c.name(), score(c.Score), c.Reason})
			}
		}
		for _, p := range j.Passed {
			fmt.Fprintf(&s, "\nPassed over %s\n", oneLine(p))
		}
		if j.Reply != "" {
			fmt.Fprintf(&s, "\nIts reply:\n\n%s\n", fence(j.Reply))
		}
	}

	for _, c := range b.all {
		if c.Answer == "" {
			continue
		}
		fmt.Fprintf(&s, "\n## %s (%s)\n\n%s\n", c.name(), c.modelCell(), c.Answer)
	}
	return s.String()
}

// byLabel is the judged contestants in the order the judge read them.
func byLabel(all []*contestant) []*contestant {
	var out []*contestant
	for _, c := range all {
		if c.Label != "" {
			out = append(out, c)
		}
	}
	// As they were handed out: Z comes before AA.
	slices.SortFunc(out, func(a, b *contestant) int {
		if n := cmp.Compare(len(a.Label), len(b.Label)); n != 0 {
			return n
		}
		return strings.Compare(a.Label, b.Label)
	})
	return out
}

// writeRow writes one row of a Markdown table. A cell is one line, and a pipe
// in it is escaped so that it cannot start another cell.
func writeRow(w io.Writer, cells []string) {
	for i, c := range cells {
		cells[i] = strings.ReplaceAll(oneLine(c), "|", `\|`)
	}
	fmt.Fprintf(w, "| %s |\n", strings.Join(cells, " | "))
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// keep moves an existing file aside, to a name beside it stamped with its
// last change: bakeoff.json becomes bakeoff.20261128-091500.json. It returns
// the new name, or "" when there was nothing to move.
func keep(path string) (string, error) {
	info, err := os.Lstat(path) // #nosec G703 -- --out or --summary, which the user named.
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file; name another with --out or --summary", path)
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
func writeAtomic(path string, write func(io.Writer) error) (err error) {
	// #nosec G703 -- the user names --out and --summary, and making their
	// directory is part of writing where they asked.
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
