package main

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/aenawi/uhp-go/uhp"
)

// table is the input CSV: a header, and rows of the same width.
type table struct {
	header []string
	rows   [][]string
}

// readTable reads the input CSV whole. A spreadsheet is small next to what
// it costs to run an agent on every row of it.
func readTable(path string) (*table, error) {
	// #nosec G304 -- the user names the CSV to read; it is the program's input.
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	records, err := csv.NewReader(f).ReadAll()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(records) < 2 {
		return nil, fmt.Errorf("%s: needs a header row and at least one row under it", path)
	}
	header := records[0]
	// A spreadsheet exported as "CSV UTF-8" starts with a byte-order mark,
	// which would otherwise make the first column "\ufeffsubject" and
	// {{.subject}} an unknown column.
	header[0] = strings.TrimPrefix(header[0], "\ufeff")
	seen := make(map[string]bool, len(header))
	for _, h := range header {
		if seen[h] {
			return nil, fmt.Errorf("%s: two columns are called %q, and a prompt could name only one of them", path, h)
		}
		seen[h] = true
	}
	return &table{header: header, rows: records[1:]}, nil
}

// columns names what agent-column adds to the CSV. Everything is named after
// -column, so a CSV that already has a "status" column keeps it, and a second
// agent column can run over the output of the first.
type columns struct {
	answer, status, detail, responseID, sessionID, files, key string
}

func columnsFor(name string) columns {
	return columns{
		answer:     name,
		status:     name + "_status",
		detail:     name + "_detail",
		responseID: name + "_response_id",
		sessionID:  name + "_session_id",
		files:      name + "_files",
		key:        name + "_key",
	}
}

func (c columns) names() []string {
	return []string{c.answer, c.status, c.detail, c.responseID, c.sessionID, c.files, c.key}
}

// Two statuses are this program's: statusError, a row the server refused
// before any task started, and statusSkipped, a row whose prompt came out
// empty and was never sent. Every other status is the protocol's own, written
// as the server reported it.
const (
	statusError   = "error"
	statusSkipped = "skipped"
)

// result is what agent-column knows about one row's task. It is the part of
// out.csv this program writes; the input columns are carried through as read.
type result struct {
	Answer     string
	Status     string
	Detail     string
	ResponseID string
	SessionID  string
	Files      []string
	Key        string
}

// values renders a result as cells, in the order columns.names gives.
func (r result) values() []string {
	return []string{
		safeCell(r.Answer),
		r.Status,
		safeCell(r.Detail),
		r.ResponseID,
		r.SessionID,
		safeCell(strings.Join(r.Files, "\n")),
		r.Key,
	}
}

// safeCell keeps a spreadsheet from running a cell as a formula.
//
// The answer is whatever the agent wrote, and the agent read the row: a
// support ticket, say, that a stranger typed. A ticket that talks the agent
// into answering =HYPERLINK("https://…") or =IMPORTXML(…) has put a formula
// into the file someone is about to open in a spreadsheet (CWE-1236). A
// leading apostrophe makes such a cell text. It is the mitigation OWASP gives,
// and its cost is a visible apostrophe on an answer that starts with "-".
func safeCell(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	}
	return s
}

// loadResults reads what an earlier run left in path, by fingerprint.
//
// Only this program's own columns are read. The input columns in that file
// are whatever the CSV held last time, and matching rows on them would tie the
// checkpoint to columns the prompt may not even use. The key column alone says
// which work a row's result belongs to.
//
// A missing or empty file is a first run. A file without this column's key was
// not written by agent-column for this -column, and is refused rather than
// overwritten: it might be anything, including someone's only copy of it.
func loadResults(path string, cols columns) (map[string]result, error) {
	// #nosec G304 -- the user names the output file; reading it back is the checkpoint.
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]result{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	records, err := csv.NewReader(f).ReadAll()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(records) == 0 {
		return map[string]result{}, nil
	}
	at := make(map[string]int, len(records[0]))
	for i, h := range records[0] {
		at[h] = i
	}
	for _, name := range cols.names() {
		if _, ok := at[name]; !ok {
			return nil, fmt.Errorf("%s exists and has no %q column, so agent-column did not write it "+
				"for --column %q; pass --out to write somewhere else", path, name, cols.answer)
		}
	}

	out := make(map[string]result)
	for _, rec := range records[1:] {
		fp, _, ok := parseKey(rec[at[cols.key]])
		if !ok {
			continue // a row that never ran
		}
		r := result{
			Answer:     rec[at[cols.answer]],
			Status:     rec[at[cols.status]],
			Detail:     rec[at[cols.detail]],
			ResponseID: rec[at[cols.responseID]],
			SessionID:  rec[at[cols.sessionID]],
			Files:      splitLines(rec[at[cols.files]]),
			Key:        rec[at[cols.key]],
		}
		if old, dup := out[fp]; !dup || better(r, old) {
			out[fp] = r
		}
	}
	return out, nil
}

// better picks between two results for the same work, which happens when two
// rows rendered the same prompt: an answer beats no answer, and otherwise the
// later attempt wins.
func better(a, b result) bool {
	aDone, bDone := a.Status == string(uhp.StatusCompleted), b.Status == string(uhp.StatusCompleted)
	if aDone != bDone {
		return aDone
	}
	_, an, _ := parseKey(a.Key)
	_, bn, _ := parseKey(b.Key)
	return an > bn
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// action is what a run does with one row.
type action int

const (
	actSkip    action = iota // completed in an earlier run: nothing is sent
	actCollect               // started by a run that died: read back by its id
	actStart                 // a task to start, under the job's key
)

// decide picks what to do with a row, given what an earlier run left for the
// same work, and which Idempotency-Key to do it under.
func decide(fp string, prev result, found bool) (action, string) {
	_, attempt, ok := parseKey(prev.Key)
	if !found || !ok {
		return actStart, idempotencyKey(fp, 1)
	}
	switch prev.Status {
	case string(uhp.StatusCompleted):
		return actSkip, prev.Key
	case string(uhp.StatusInProgress), "":
		// The run that started it died before it ended. With an id, it is
		// read back with Get, which works even after a server restart that
		// forgot the key. Without one, the same key is sent again, which joins
		// the task if it is still running rather than starting a second.
		if prev.ResponseID != "" {
			return actCollect, prev.Key
		}
		return actStart, prev.Key
	default:
		// It ended without an answer: failed, incomplete, cancelled or
		// refused. The same key would only hand back the same ending for the
		// next 24 hours, so running it again is a new attempt under a new key.
		return actStart, idempotencyKey(fp, attempt+1)
	}
}

// sheet is out.csv: the input rows with this program's columns beside them.
//
// It is rewritten whole after every change, through a temporary file and a
// rename, so that a crash at any moment leaves the last complete version
// behind. That is what lets it double as the checkpoint.
type sheet struct {
	path string
	cols columns
	in   *table

	mu      sync.Mutex
	results []result
}

func (s *sheet) set(row int, r result) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.results[row] = r
	return s.save()
}

// saveNow writes the sheet as it stands, making --out's directory if need be.
func (s *sheet) saveNow() error {
	// #nosec G703 -- the user names --out, and making its directory is part
	// of writing where they asked.
	if err := os.MkdirAll(filepath.Dir(s.path), 0o750); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.save()
}

// save writes the sheet. The caller holds s.mu.
func (s *sheet) save() error {
	return writeAtomic(s.path, func(w io.Writer) error {
		cw := csv.NewWriter(w)
		if err := cw.Write(append(slices.Clone(s.in.header), s.cols.names()...)); err != nil {
			return err
		}
		for i, row := range s.in.rows {
			if err := cw.Write(append(slices.Clone(row), s.results[i].values()...)); err != nil {
				return err
			}
		}
		cw.Flush()
		return cw.Error()
	})
}

// writeAtomic replaces path with what write produces, or leaves it as it was.
func writeAtomic(path string, write func(io.Writer) error) (err error) {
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
