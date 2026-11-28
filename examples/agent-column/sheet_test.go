package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Done when: checkpoint skipping. What a re-run does with each row, from what
// the last run left in out.csv for the same work.
func TestDecide(t *testing.T) {
	fp := fingerprint("fake", "", "Classify: refund")
	first, second := idempotencyKey(fp, 1), idempotencyKey(fp, 2)
	cases := []struct {
		name  string
		prev  result
		found bool
		act   action
		key   string
	}{
		{"never run", result{}, false, actStart, first},
		{"completed", result{Status: "completed", ResponseID: "resp_1", Key: first}, true, actSkip, first},
		{"running, with its id", result{Status: "in_progress", ResponseID: "resp_1", Key: first}, true, actCollect, first},
		{"running, never named", result{Status: "in_progress", Key: first}, true, actStart, first},
		{"failed", result{Status: "failed", ResponseID: "resp_1", Key: first}, true, actStart, second},
		{"incomplete", result{Status: "incomplete", ResponseID: "resp_1", Key: first}, true, actStart, second},
		{"cancelled", result{Status: "cancelled", ResponseID: "resp_1", Key: first}, true, actStart, second},
		{"refused", result{Status: statusError, Key: first}, true, actStart, second},
	}
	for _, tc := range cases {
		act, key := decide(fp, tc.prev, tc.found)
		if act != tc.act || key != tc.key {
			t.Errorf("%s: decide = %d %q, want %d %q", tc.name, act, key, tc.act, tc.key)
		}
	}
}

// out.csv is read back by the key column alone, survives the trip, and is
// never overwritten when it turns out to be some other file.
func TestTheSheetIsItsOwnCheckpoint(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "out.csv")
	cols := columnsFor("answer")
	if got, err := loadResults(path, cols); err != nil || len(got) != 0 {
		t.Fatalf("a missing file = %v, %v; want a first run", got, err)
	}

	fp := fingerprint("fake", "", "a prompt")
	key := idempotencyKey(fp, 1)
	s := &sheet{path: path, cols: cols,
		in:      &table{header: []string{"subject"}, rows: [][]string{{"a"}, {"b"}}},
		results: make([]result, 2)}
	want := result{
		Answer: "two lines,\nwith a comma", Status: "completed", ResponseID: "resp_1",
		SessionID: "sess_1", Files: []string{"out/1/a.md", "out/1/b.md"}, Key: key,
	}
	if err := s.set(0, want); err != nil {
		t.Fatal(err)
	}
	got, err := loadResults(path, cols)
	if err != nil {
		t.Fatal(err)
	}
	if r := got[fp]; r.Answer != want.Answer || r.Status != want.Status || r.ResponseID != want.ResponseID ||
		r.SessionID != want.SessionID || strings.Join(r.Files, "|") != strings.Join(want.Files, "|") || r.Key != key {
		t.Errorf("read back %+v, want %+v", r, want)
	}
	if len(got) != 1 {
		t.Errorf("read back %d results; the row that never ran should not be one", len(got))
	}

	other := filepath.Join(dir, "other.csv")
	if err := os.WriteFile(other, []byte("name,total\nada,3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadResults(other, cols); err == nil || !strings.Contains(err.Error(), "agent-column did not write it") {
		t.Errorf("a CSV agent-column did not write = %v, want a refusal", err)
	}
}

// Two rows that render the same prompt are one piece of work, and the
// checkpoint keeps the better of what it has for it.
func TestTheBetterResultWins(t *testing.T) {
	fp := fingerprint("fake", "", "same")
	done := result{Status: "completed", Key: idempotencyKey(fp, 1)}
	failedLater := result{Status: "failed", Key: idempotencyKey(fp, 2)}
	failedEarlier := result{Status: "failed", Key: idempotencyKey(fp, 1)}
	if !better(done, failedLater) || better(failedLater, done) {
		t.Error("a later failure beat an answer")
	}
	if !better(failedLater, failedEarlier) {
		t.Error("an earlier attempt beat a later one")
	}
}

func TestSafeCellDisarmsFormulas(t *testing.T) {
	for in, want := range map[string]string{
		`=HYPERLINK("https://example.com","x")`: `'=HYPERLINK("https://example.com","x")`,
		"+1":                                    "'+1",
		"- a":                                   "'- a",
		"@SUM":                                  "'@SUM",
		"bug":                                   "bug",
		"":                                      "",
	} {
		if got := safeCell(in); got != want {
			t.Errorf("safeCell(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestReadTable(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	bom := string(rune(0xFEFF))
	tbl, err := readTable(write("bom.csv", bom+"subject,body\nhi,there\n"))
	if err != nil {
		t.Fatal(err)
	}
	if tbl.header[0] != "subject" {
		t.Errorf("first column = %q; the byte-order mark was not removed", tbl.header[0])
	}

	if _, err := readTable(write("dup.csv", "a,a\n1,2\n")); err == nil {
		t.Error("two columns with one name were accepted")
	}
	if _, err := readTable(write("bare.csv", "a,b\n")); err == nil {
		t.Error("a header with no rows was accepted")
	}
	if _, err := readTable(write("ragged.csv", "a,b\n1\n")); err == nil {
		t.Error("a short row was accepted")
	}
}

// The new columns are named after --column, and one the CSV already has is a
// clash to refuse rather than a column to overwrite.
func TestPrepareRefusesAColumnTheCSVAlreadyHas(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.csv")
	if err := os.WriteFile(in, []byte("text,answer_status\nhi,open\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config{in: in, out: filepath.Join(dir, "out.csv"), column: "answer", prompt: "{{.text}}",
		harness: "fake", concurrency: 1, maxStep: -1}
	if _, err := prepare(cfg); err == nil || !strings.Contains(err.Error(), "answer_status") {
		t.Errorf("prepare = %v, want a refusal naming the clash", err)
	}
	cfg.column = "category"
	if _, err := prepare(cfg); err != nil {
		t.Errorf("with another --column: %v", err)
	}
}
