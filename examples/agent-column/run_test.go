package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

// These run agent-column end to end against fakeServer: the published
// uhp.Client over a real socket, the CSV on disk, and no model anywhere.

// The whole job once: every row answered, in the input's order, each under the
// key its work derives.
func TestARunFillsTheColumn(t *testing.T) {
	f := newFake(t, answerEchoes)
	cfg := sample(t, f, "one", "two", "three")

	code, log := runToEnd(t, cfg)
	if code != exitDone {
		t.Fatalf("exit %d, want %d; log:\n%s", code, exitDone, log)
	}
	rows := readOut(t, cfg.out)
	var want []string
	for i, text := range []string{"one", "two", "three"} {
		row := rows[i]
		key := idempotencyKey(fingerprint("fake", "", text), 1)
		want = append(want, key)
		if row["text"] != text || row["answer"] != "re: "+text || row["answer_status"] != "completed" ||
			row["answer_key"] != key || row["answer_response_id"] == "" || row["answer_session_id"] == "" {
			t.Errorf("row %d = %v", i+1, row)
		}
	}
	if got := slices.Sorted(slices.Values(f.postKeys())); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
		t.Errorf("keys sent = %v, want %v", got, want)
	}
}

// Done when: a re-run sends nothing at all for rows that already have their
// answer, and leaves out.csv as it was.
func TestARerunSkipsCompletedRows(t *testing.T) {
	f := newFake(t, answerEchoes)
	cfg := sample(t, f, "one", "two", "three")
	runToEnd(t, cfg)
	before := readFile(t, cfg.out)
	posts, gets := len(f.postKeys()), f.getCount()

	code, log := runToEnd(t, cfg)
	if code != exitDone {
		t.Fatalf("exit %d; log:\n%s", code, log)
	}
	if len(f.postKeys()) != posts || f.getCount() != gets {
		t.Errorf("the re-run sent %d task(s) and %d read(s), want none",
			len(f.postKeys())-posts, f.getCount()-gets)
	}
	if !strings.Contains(log, "0 to start, 3 completed earlier") {
		t.Errorf("the plan does not say so:\n%s", log)
	}
	if after := readFile(t, cfg.out); after != before {
		t.Errorf("out.csv changed:\n%s\nwant:\n%s", after, before)
	}
}

// Done when: killing the process halfway and running it again finishes
// without running any row twice.
//
// The kill is the work context ending, which abandons every request the way a
// dead process does. The tasks it had started carry on on the server and
// finish there, which is what a real kill leaves behind.
func TestAKilledRunPicksUpWithoutRunningAnyRowTwice(t *testing.T) {
	f := newFake(t, func(input string) fakeTask {
		return fakeTask{answer: "re: " + input, block: strings.HasPrefix(input, "slow")}
	})
	cfg := sample(t, f, "one", "two", "slow three", "slow four", "five", "six")

	br := launch(t, cfg)
	eventually(t, "two rows answered and two running", func() bool {
		return br.status(0) == "completed" && br.status(1) == "completed" &&
			br.status(2) == "in_progress" && br.status(3) == "in_progress"
	})
	br.crash()
	br.wait()

	rows := readOut(t, cfg.out)
	for i, want := range []string{"completed", "completed", "in_progress", "in_progress", "", ""} {
		if rows[i]["answer_status"] != want {
			t.Fatalf("after the kill, row %d is %q, want %q", i+1, rows[i]["answer_status"], want)
		}
	}
	if rows[2]["answer_response_id"] == "" {
		t.Fatal("a running row was saved without its task's id, so a re-run cannot find it")
	}

	f.release() // the two agents finish while nothing is watching
	f.setBehave(answerEchoes)
	posts := len(f.postKeys())

	code, log := runToEnd(t, cfg)
	if code != exitDone {
		t.Fatalf("exit %d; log:\n%s", code, log)
	}
	if !strings.Contains(log, "2 to start, 2 completed earlier, 2 left running by an earlier run") {
		t.Errorf("the plan does not say so:\n%s", log)
	}
	if n := f.taskCount(); n != 6 {
		t.Errorf("the server ran %d tasks for 6 rows", n)
	}
	if n := len(f.postKeys()) - posts; n != 2 {
		t.Errorf("the re-run sent %d task(s), want 2: the two rows the kill never reached", n)
	}
	for i, row := range readOut(t, cfg.out) {
		if row["answer_status"] != "completed" || row["answer"] != "re: "+row["text"] {
			t.Errorf("row %d = %v", i+1, row)
		}
	}
}

// A server restart without durable storage forgets the task and its key
// together. The re-run finds the id gone and sends the key again, which now
// starts the work afresh.
func TestARowTheServerForgotStartsAgain(t *testing.T) {
	before := newFake(t, func(string) fakeTask { return fakeTask{block: true} })
	cfg := sample(t, before, "one")
	br := launch(t, cfg)
	eventually(t, "the row running", func() bool { return br.status(0) == "in_progress" })
	br.crash()
	br.wait()

	after := newFake(t, answerEchoes)
	cfg.baseURL = after.srv.URL
	code, log := runToEnd(t, cfg)
	if code != exitDone {
		t.Fatalf("exit %d; log:\n%s", code, log)
	}
	if got, want := after.postKeys(), before.postKeys(); !slices.Equal(got, want) {
		t.Errorf("keys sent after the restart = %v, want the original %v", got, want)
	}
	if row := readOut(t, cfg.out)[0]; row["answer"] != "re: one" {
		t.Errorf("row = %v", row)
	}
}

// A row that ended without an answer runs again on the next run, under a new
// attempt number: its old key would only hand back the old failure.
func TestARerunRetriesAFailedRowUnderANewKey(t *testing.T) {
	f := newFake(t, func(string) fakeTask { return fakeTask{end: uhp.StatusFailed} })
	cfg := sample(t, f, "one")

	if code, log := runToEnd(t, cfg); code != exitUnfinished {
		t.Fatalf("exit %d; log:\n%s", code, log)
	}
	row := readOut(t, cfg.out)[0]
	if row["answer_status"] != "failed" || !strings.Contains(row["answer_detail"], uhp.CodeHarnessError) {
		t.Fatalf("row = %v", row)
	}

	f.setBehave(answerEchoes)
	if code, log := runToEnd(t, cfg); code != exitDone {
		t.Fatalf("exit %d; log:\n%s", code, log)
	}
	fp := fingerprint("fake", "", "one")
	if got, want := f.postKeys(), []string{idempotencyKey(fp, 1), idempotencyKey(fp, 2)}; !slices.Equal(got, want) {
		t.Errorf("keys sent = %v, want %v", got, want)
	}
}

// Refusals are handled by class: a full server is waited out under the same
// key, a row the server calls invalid fails alone, and anything that would
// refuse every row stops the batch before it does.
func TestRefusalsAreHandledByClass(t *testing.T) {
	t.Run("harness_unavailable is retried under the same key", func(t *testing.T) {
		refused := 0
		f := newFake(t, func(input string) fakeTask {
			if refused < 2 {
				refused++
				return fakeTask{refuse: unavailable}
			}
			return answerEchoes(input)
		})
		cfg := sample(t, f, "one")
		if code, log := runToEnd(t, cfg); code != exitDone {
			t.Fatalf("exit %d; log:\n%s", code, log)
		}
		keys := f.postKeys()
		if len(keys) != 3 || keys[0] != keys[1] || keys[1] != keys[2] {
			t.Errorf("keys sent = %v, want one key three times", keys)
		}
		if n := f.taskCount(); n != 1 {
			t.Errorf("%d tasks started, want 1", n)
		}
	})

	t.Run("a refusal the row caused fails that row, and the rest carry on", func(t *testing.T) {
		f := newFake(t, func(input string) fakeTask {
			switch input {
			case "bad":
				return fakeTask{refuse: badInput}
			case "huge":
				return fakeTask{refuse: tooBig} // one cell over the server's size limit
			}
			return answerEchoes(input)
		})
		cfg := sample(t, f, "one", "bad", "huge", "four")
		if code, log := runToEnd(t, cfg); code != exitUnfinished {
			t.Fatalf("exit %d; log:\n%s", code, log)
		}
		rows := readOut(t, cfg.out)
		for i, code := range map[int]string{1: uhp.CodeInvalidInput, 2: uhp.CodeFileTooLarge} {
			if rows[i]["answer_status"] != statusError || !strings.Contains(rows[i]["answer_detail"], code) {
				t.Errorf("the row refused with %s = %v", code, rows[i])
			}
		}
		if rows[0]["answer_status"] != "completed" || rows[3]["answer_status"] != "completed" {
			t.Errorf("the other rows = %v, %v", rows[0], rows[3])
		}
	})

	t.Run("a full server is waited out while a task of ours is running", func(t *testing.T) {
		f := newFake(t, nil)
		// One slot, which the slow row holds until the test releases it.
		f.setBehave(func(input string) fakeTask {
			if input == "slow" {
				return fakeTask{answer: "re: slow", block: true}
			}
			for _, run := range f.tasks {
				if run.task.answer == "re: slow" {
					select {
					case <-run.done:
						return answerEchoes(input)
					default:
					}
				}
			}
			return fakeTask{refuse: unavailable}
		})
		cfg := sample(t, f, "slow", "quick")
		br := launch(t, cfg, func(r *runner) { r.retries = 3 })
		quick := idempotencyKey(fingerprint("fake", "", "quick"), 1)
		eventually(t, "the quick row refused far more often than it has retries", func() bool {
			n := 0
			for _, key := range f.postKeys() {
				if key == quick {
					n++
				}
			}
			return n >= 12
		})
		f.release()
		if code := br.wait(); code != exitDone {
			t.Fatalf("exit %d; log:\n%s", code, br.log)
		}
	})

	t.Run("quota_exhausted stops the batch", func(t *testing.T) {
		f := newFake(t, func(input string) fakeTask {
			if input == "two" {
				return fakeTask{refuse: quotaSpent}
			}
			return answerEchoes(input)
		})
		cfg := sample(t, f, "one", "two", "three")
		cfg.concurrency = 1
		code, log := runToEnd(t, cfg)
		if code != exitUnfinished || !strings.Contains(log, "stopped early") || !strings.Contains(log, uhp.CodeQuotaExhausted) ||
			!strings.Contains(log, "Deal with what stopped the run") {
			t.Fatalf("exit %d; log:\n%s", code, log)
		}
		if n := len(f.postKeys()); n != 2 {
			t.Errorf("%d tasks sent, want 2: none after the quota ran out", n)
		}
		rows := readOut(t, cfg.out)
		if rows[1]["answer_status"] != "" || rows[2]["answer_status"] != "" {
			t.Errorf("rows two and three = %v, %v; want both untouched, to run next time", rows[1], rows[2])
		}
	})

	t.Run("a server that stays unavailable stops the batch", func(t *testing.T) {
		f := newFake(t, func(string) fakeTask { return fakeTask{refuse: unavailable} })
		cfg := sample(t, f, "one", "two")
		cfg.concurrency = 1
		br := launch(t, cfg, func(r *runner) { r.retries = 2 })
		code := br.wait()
		if log := br.log.String(); code != exitUnfinished || !strings.Contains(log, "still failing after 2 retries") {
			t.Fatalf("exit %d; log:\n%s", code, log)
		}
		if n := len(f.postKeys()); n != 3 {
			t.Errorf("%d tasks sent, want 3: one try and two retries of the first row", n)
		}
	})
}

// An incomplete task is not an answer, however much text it left behind. The
// reason goes in the detail column instead. The budgets travel on the request.
func TestAnIncompleteRowHasNoAnswer(t *testing.T) {
	f := newFake(t, func(string) fakeTask {
		return fakeTask{answer: "half a thought", end: uhp.StatusIncomplete, reason: uhp.ReasonMaxSteps}
	})
	cfg := sample(t, f, "one")
	cfg.maxStep, cfg.timeout = 0, 90*time.Second

	if code, log := runToEnd(t, cfg); code != exitUnfinished {
		t.Fatalf("exit %d; log:\n%s", code, log)
	}
	row := readOut(t, cfg.out)[0]
	if row["answer"] != "" || row["answer_status"] != "incomplete" || row["answer_detail"] != "stopped: max_steps" {
		t.Errorf("row = %v", row)
	}
	req := f.lastRequest()
	if req.MaxStep == nil || *req.MaxStep != 0 || req.TimeoutSeconds == nil || *req.TimeoutSeconds != 90 {
		t.Errorf("budgets sent: max_step %v, timeout_seconds %v; want 0 and 90", req.MaxStep, req.TimeoutSeconds)
	}
}

// A stream that stops early has not stopped the task. The stored response
// says how it ended, and the row is not sent a second time.
func TestALostStreamIsReadBack(t *testing.T) {
	f := newFake(t, func(input string) fakeTask {
		task := answerEchoes(input)
		task.drop = true
		return task
	})
	cfg := sample(t, f, "one")
	if code, log := runToEnd(t, cfg); code != exitDone {
		t.Fatalf("exit %d; log:\n%s", code, log)
	}
	if row := readOut(t, cfg.out)[0]; row["answer"] != "re: one" {
		t.Errorf("row = %v", row)
	}
	if posts, gets := len(f.postKeys()), f.getCount(); posts != 1 || gets == 0 {
		t.Errorf("%d task(s) sent and %d read(s); want 1 sent, then reads", posts, gets)
	}
}

// The first Ctrl-C starts nothing more and waits. The second cancels what is
// running, on the server, and those rows say cancelled.
func TestASecondInterruptCancelsTheRunningTasks(t *testing.T) {
	f := newFake(t, func(string) fakeTask { return fakeTask{block: true} })
	cfg := sample(t, f, "one", "two", "three", "four")

	br := launch(t, cfg)
	eventually(t, "two rows running", func() bool {
		return br.status(0) == "in_progress" && br.status(1) == "in_progress"
	})
	br.interrupt()
	time.Sleep(50 * time.Millisecond)
	if len(br.done) > 0 {
		t.Fatal("the first interrupt ended the run instead of waiting for the running rows")
	}
	br.r.cancelRunning()
	if code := br.wait(); code != exitUnfinished {
		t.Fatalf("exit %d; log:\n%s", code, br.log)
	}

	if got := f.cancelled(); len(got) != 2 {
		t.Errorf("cancelled %v, want the two running tasks", got)
	}
	if n := len(f.postKeys()); n != 2 {
		t.Errorf("%d tasks sent, want 2: none after the first interrupt", n)
	}
	rows := readOut(t, cfg.out)
	for i, want := range []string{"cancelled", "cancelled", "", ""} {
		if rows[i]["answer_status"] != want {
			t.Errorf("row %d is %q, want %q", i+1, rows[i]["answer_status"], want)
		}
	}
}

// The agent names its files, so a name is untrusted. One that climbs out of
// the row's directory is skipped and reported, and the rest are saved in it.
func TestFilesStayInTheirRowsDirectory(t *testing.T) {
	f := newFake(t, func(string) fakeTask {
		return fakeTask{answer: "done", files: []fakeFile{
			{"report.md", "# report"},
			{"charts/q3.csv", "a,b"},
			{"../escape.txt", "climbed out"},
			{"/tmp/absolute.txt", "rooted"},
		}}
	})
	cfg := sample(t, f, "one")
	cfg.files = true

	if code, log := runToEnd(t, cfg); code != exitDone {
		t.Fatalf("exit %d; log:\n%s", code, log)
	}
	dir := filepath.Join(cfg.filesDir, "1-"+fingerprint("fake", "", "one")[:8])
	for name, want := range map[string]string{"report.md": "# report", "charts/q3.csv": "a,b"} {
		if got := readFile(t, filepath.Join(dir, filepath.FromSlash(name))); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(cfg.filesDir, "escape.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a file escaped its row's directory: %v", err)
	}
	row := readOut(t, cfg.out)[0]
	wantFiles := filepath.Join(dir, "report.md") + "\n" + filepath.Join(dir, "charts", "q3.csv")
	if row["answer_files"] != wantFiles {
		t.Errorf("files column = %q, want %q", row["answer_files"], wantFiles)
	}
	if !strings.Contains(row["answer_detail"], "escape.txt") || !strings.Contains(row["answer_detail"], "absolute.txt") {
		t.Errorf("the skipped files are not reported: %q", row["answer_detail"])
	}
}

// Answers no row of this run matches were paid for, so they are moved into a
// dated copy rather than dropped: here because the prompt changed, and the
// same goes for an --out another job wrote.
func TestAnswersNoRowMatchesAreKept(t *testing.T) {
	f := newFake(t, answerEchoes)
	cfg := sample(t, f, "one", "two")
	runToEnd(t, cfg)
	before := readFile(t, cfg.out)

	cfg.prompt = "Again: {{.text}}"
	code, log := runToEnd(t, cfg)
	if code != exitDone || !strings.Contains(log, "2 answer(s) that no row of this run matches") {
		t.Fatalf("exit %d; log:\n%s", code, log)
	}
	copies, err := filepath.Glob(filepath.Join(filepath.Dir(cfg.out), "out.*.csv"))
	if err != nil || len(copies) != 1 {
		t.Fatalf("copies of the old file = %v, %v; want one", copies, err)
	}
	if kept := readFile(t, copies[0]); kept != before {
		t.Errorf("the copy holds:\n%s\nwant the old file:\n%s", kept, before)
	}
	if row := readOut(t, cfg.out)[0]; row["answer"] != "re: Again: one" {
		t.Errorf("the new out.csv has %v", row)
	}
}

// A row whose prompt comes out empty is not sent, and is not work left over:
// it cannot be answered by running again.
func TestARowWithAnEmptyPromptIsSkipped(t *testing.T) {
	f := newFake(t, answerEchoes)
	cfg := sample(t, f)
	if err := os.WriteFile(cfg.in, []byte("text,note\none,x\n,y\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, log := runToEnd(t, cfg)
	if code != exitDone || !strings.Contains(log, "1 with an empty prompt, not sent") {
		t.Fatalf("exit %d; log:\n%s", code, log)
	}
	if row := readOut(t, cfg.out)[1]; row["answer_status"] != statusSkipped {
		t.Errorf("the empty row = %v", row)
	}
	if n := len(f.postKeys()); n != 1 {
		t.Errorf("%d tasks sent, want 1", n)
	}
}

// A run never claims a file it could not write. Here --out is a directory, so
// the last save cannot rename over it.
func TestTheReportNeverClaimsAFileItCouldNotWrite(t *testing.T) {
	out := t.TempDir()
	s := &sheet{path: out, cols: columnsFor("answer"),
		in:      &table{header: []string{"text"}, rows: [][]string{{"one"}}},
		results: []result{{Status: "completed", Answer: "re: one"}}}
	var log syncBuffer
	code := report(&log, config{out: out}, s, newRunner(nil, s, config{}, &log))
	if code == exitDone || !strings.Contains(log.String(), "Could not write") ||
		strings.Contains(log.String(), "Wrote") {
		t.Errorf("exit %d; log:\n%s", code, log.String())
	}
}

// Before anything is started, the server is asked what it can do, and a run it
// cannot serve stops with the reason.
func TestPreflightSaysWhatIsMissing(t *testing.T) {
	cases := []struct {
		name  string
		caps  func(*uhp.Capabilities)
		cfg   func(*config)
		wants string
	}{
		{"no streaming", func(c *uhp.Capabilities) { c.Streaming = false }, func(*config) {}, "streaming"},
		{"files without files_output", func(c *uhp.Capabilities) { c.FilesOutput = false },
			func(c *config) { c.files = true }, "UHP_WORKSPACE"},
		{"an unknown harness", func(*uhp.Capabilities) {}, func(c *config) { c.harness = "nope" }, "it has fake"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t, answerEchoes)
			tc.caps(&f.caps)
			cfg := sample(t, f, "one")
			tc.cfg(&cfg)
			err := preflight(context.Background(), uhp.NewClient(cfg.baseURL, ""), cfg, &syncBuffer{})
			if err == nil || !strings.Contains(err.Error(), tc.wants) {
				t.Errorf("preflight = %v, want an error mentioning %q", err, tc.wants)
			}
		})
	}
}

// --- harness for the tests above -------------------------------------------

// sample writes a one-column CSV, "text", holding these values, and returns a
// config that runs it against f.
func sample(t *testing.T, f *fakeServer, texts ...string) config {
	t.Helper()
	dir := t.TempDir()
	var b bytes.Buffer
	w := csv.NewWriter(&b)
	_ = w.Write([]string{"text"})
	for _, text := range texts {
		_ = w.Write([]string{text})
	}
	w.Flush()
	in := filepath.Join(dir, "in.csv")
	if err := os.WriteFile(in, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return config{
		in: in, out: filepath.Join(dir, "out.csv"), column: "answer",
		prompt: "{{.text}}", harness: "fake", concurrency: 2, maxStep: -1,
		filesDir: filepath.Join(dir, "files"), baseURL: f.srv.URL,
	}
}

// batchRun is one invocation of agent-column, wired the way main wires it
// minus the signals: a test calls interrupt and cancelRunning itself, at the
// moment it wants them.
type batchRun struct {
	t         *testing.T
	r         *runner
	b         *batch
	log       *syncBuffer
	interrupt context.CancelFunc // the first Ctrl-C
	crash     context.CancelFunc // the process dying
	done      chan int           // the exit status, once the run is over
}

func launch(t *testing.T, cfg config, tweaks ...func(*runner)) *batchRun {
	t.Helper()
	b, err := prepare(cfg)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	log := &syncBuffer{}
	fmt.Fprintf(log, "agent-column: %s\n", b.plan())
	c := uhp.NewClient(cfg.baseURL, "")
	ctx, interrupt := context.WithCancel(context.Background())
	work, crash := context.WithCancel(context.Background())
	t.Cleanup(func() { interrupt(); crash() })
	if err := preflight(ctx, c, cfg, log); err != nil {
		t.Fatalf("preflight: %v", err)
	}
	if err := b.open(log); err != nil {
		t.Fatal(err)
	}

	r := newRunner(c, b.sheet, cfg, log)
	r.retryBase, r.retryMax, r.pollEvery = time.Millisecond, 4*time.Millisecond, time.Millisecond
	for _, tweak := range tweaks {
		tweak(r)
	}
	br := &batchRun{t: t, r: r, b: b, log: log, interrupt: interrupt, crash: crash, done: make(chan int, 1)}
	go func() {
		r.run(ctx, work, b.jobs, cfg.concurrency)
		br.done <- report(log, cfg, b.sheet, r)
	}()
	return br
}

func (br *batchRun) wait() int {
	br.t.Helper()
	select {
	case code := <-br.done:
		return code
	case <-time.After(10 * time.Second):
		br.t.Fatalf("the run did not end; log:\n%s", br.log)
		return -1
	}
}

func (br *batchRun) status(row int) string {
	br.b.sheet.mu.Lock()
	defer br.b.sheet.mu.Unlock()
	return br.b.sheet.results[row].Status
}

func runToEnd(t *testing.T, cfg config) (int, string) {
	t.Helper()
	br := launch(t, cfg)
	code := br.wait()
	return code, br.log.String()
}

func (f *fakeServer) setBehave(behave func(string) fakeTask) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.behave = behave
}

func readOut(t *testing.T, path string) []map[string]string {
	t.Helper()
	records, err := csv.NewReader(strings.NewReader(readFile(t, path))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]string
	for _, rec := range records[1:] {
		row := make(map[string]string, len(rec))
		for i, h := range records[0] {
			row[h] = rec[i]
		}
		rows = append(rows, row)
	}
	return rows
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
