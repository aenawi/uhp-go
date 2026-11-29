// Command agent-column runs an agent once for every row of a CSV file, the way
// a spreadsheet fills a column from a formula: one prompt, filled in from each
// row's values.
//
//	agent-column --in tickets.csv --harness claude-code \
//	    --prompt 'Classify this ticket. {{.subject}}: {{.body}}. One word: bug, billing or feature.'
//
// Each row is one task on a UHP server, a few at a time. The answers go to
// out.csv, which is also the checkpoint: running the same command again skips
// the rows that completed, reads back the ones still running when the last run
// died, and starts the rest. See README.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

type config struct {
	in, out, column string
	prompt          string
	harness, model  string
	concurrency     int
	maxStep         int           // -1: unset
	timeout         time.Duration // 0: unset
	files           bool
	filesDir        string
	dryRun          bool
	baseURL, apiKey string
}

// Exit statuses.
const (
	exitDone       = 0 // every row has an answer
	exitUnfinished = 1 // some rows have none yet; the same command picks them up
	exitSetup      = 2 // nothing was started
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	cfg, err := parseFlags(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return exitDone
	}
	if err != nil {
		fmt.Fprintf(stderr, "agent-column: %v\n", err)
		return exitSetup
	}

	b, err := prepare(cfg)
	if err != nil {
		fmt.Fprintf(stderr, "agent-column: %v\n", err)
		return exitSetup
	}
	fmt.Fprintf(stderr, "agent-column: %s\n", b.plan())
	if cfg.dryRun {
		b.dryRun(stdout)
		return exitDone
	}
	if b.keys > 0 {
		fmt.Fprintf(stderr, "agent-column: at most %d new task(s) on %q, %d at a time. "+
			"Ctrl-C stops starting rows; a second Ctrl-C cancels the running ones.\n",
			b.keys, cfg.harness, cfg.concurrency)
	}

	client := uhp.NewClient(cfg.baseURL, cfg.apiKey)
	client.UserAgent = "agent-column (github.com/aenawi/uhp-go/examples)"
	r := newRunner(client, b.sheet, cfg, stderr)

	ctx, interrupt := context.WithCancel(context.Background())
	defer interrupt()
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	go interrupts(signals, interrupt, r, done)
	defer close(done)

	if err := preflight(ctx, client, cfg, stderr); err != nil {
		fmt.Fprintf(stderr, "agent-column: %v\n", err)
		return exitSetup
	}
	if err := b.open(stderr); err != nil {
		fmt.Fprintf(stderr, "agent-column: %v\n", err)
		return exitSetup
	}
	r.run(ctx, context.Background(), b.jobs, cfg.concurrency)
	return report(stderr, cfg, b.sheet, r)
}

const usage = `agent-column runs an agent once for every row of a CSV.

  agent-column --in tickets.csv --harness claude-code \
      --prompt 'Classify this ticket. {{.subject}}: {{.body}}. One word: bug, billing or feature.'

The prompt is a Go text/template: {{.subject}} is the row's value in the
column called subject. The answers go to --out, which is also the checkpoint:
run the same command again to carry on where the last run stopped.

The server is $UHP_BASE_URL (default http://localhost:8080), with $UHP_API_KEY.

Flags:
`

func parseFlags(args []string, stderr io.Writer) (config, error) {
	var cfg config
	var promptFile string
	fs := flag.NewFlagSet("agent-column", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, usage)
		fs.PrintDefaults()
	}
	fs.StringVar(&cfg.in, "in", "", "the CSV `file` to read, with a header row (required)")
	fs.StringVar(&cfg.prompt, "prompt", "", "the prompt, a template that names columns: {{.subject}}")
	fs.StringVar(&promptFile, "prompt-file", "", "read the prompt from this `file` instead")
	fs.StringVar(&cfg.harness, "harness", "", "the `id` of the harness to run every row on (required; uhpc harnesses lists them)")
	fs.StringVar(&cfg.model, "model", "", "the model `id`, when not the harness's default")
	fs.StringVar(&cfg.out, "out", "out.csv", "the `file` the answers go to; also the checkpoint a re-run reads")
	fs.StringVar(&cfg.column, "column", "answer", "the `name` of the column to fill; its bookkeeping columns are named after it")
	fs.IntVar(&cfg.concurrency, "concurrency", 4, "how many rows run at once")
	fs.IntVar(&cfg.maxStep, "max-step", -1, "bound each task's tool calls; 0 permits none, and -1 leaves it to the server")
	fs.DurationVar(&cfg.timeout, "timeout", 0, "bound each task's wall-clock time, such as 5m; 0 leaves it to the server")
	fs.BoolVar(&cfg.files, "files", false, "download each completed row's files into a directory per row under --files-dir")
	fs.StringVar(&cfg.filesDir, "files-dir", "out", "the `dir` --files puts them in")
	fs.BoolVar(&cfg.dryRun, "dry-run", false, "say what a run would do, and show the first prompt, without starting anything")
	if err := fs.Parse(args); err != nil {
		return cfg, err
	}

	switch {
	case fs.NArg() > 0:
		return cfg, fmt.Errorf("unexpected argument %q; every input is a flag", fs.Arg(0))
	case cfg.in == "":
		return cfg, errors.New("--in is required: the CSV to read")
	case (cfg.prompt == "") == (promptFile == ""):
		return cfg, errors.New("give the prompt with one of --prompt and --prompt-file")
	case cfg.harness == "":
		return cfg, errors.New("--harness is required; `uhpc harnesses` lists the server's")
	case strings.TrimSpace(cfg.column) == "":
		return cfg, errors.New("--column needs a name")
	case cfg.concurrency < 1:
		return cfg, errors.New("--concurrency must be at least 1")
	case cfg.maxStep < -1:
		return cfg, errors.New("--max-step must be 0 or more")
	case cfg.timeout < 0:
		return cfg, errors.New("--timeout must be positive")
	case sameFile(cfg.in, cfg.out):
		return cfg, errors.New("--out is the input file; write the answers somewhere else")
	}
	if promptFile != "" {
		// #nosec G304 -- the user names the prompt file; it is the program's input.
		text, err := os.ReadFile(promptFile)
		if err != nil {
			return cfg, err
		}
		cfg.prompt = string(text)
	}
	cfg.baseURL = os.Getenv("UHP_BASE_URL")
	if cfg.baseURL == "" {
		cfg.baseURL = "http://localhost:8080"
	}
	cfg.apiKey = os.Getenv("UHP_API_KEY")
	return cfg, nil
}

func sameFile(a, b string) bool {
	ai, errA := os.Stat(a)
	bi, errB := os.Stat(b)
	if errA == nil && errB == nil {
		return os.SameFile(ai, bi)
	}
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	return errA == nil && errB == nil && absA == absB
}

// batch is what a run needs that can be worked out without the server: the
// sheet, and what to do with each of its rows.
type batch struct {
	sheet   *sheet
	jobs    []job
	skipped int // completed by an earlier run
	empty   int // rows whose prompt came out empty, which are never sent
	keys    int // distinct keys among the rows to start: at most that many new tasks
	dropped int // answers in --out that no row of this run matches
}

func prepare(cfg config) (*batch, error) {
	in, err := readTable(cfg.in)
	if err != nil {
		return nil, err
	}
	cols := columnsFor(cfg.column)
	for _, name := range cols.names() {
		if slices.Contains(in.header, name) {
			return nil, fmt.Errorf("%s already has a column called %q; "+
				"give the new one another name with --column", cfg.in, name)
		}
	}
	tmpl, err := parsePrompt(cfg.prompt, in.header)
	if err != nil {
		return nil, fmt.Errorf("prompt: %w", err)
	}
	prev, err := loadResults(cfg.out, cols)
	if err != nil {
		return nil, err
	}

	b := &batch{sheet: &sheet{path: cfg.out, cols: cols, in: in, results: make([]result, len(in.rows))}}
	keys := make(map[string]bool)
	matched := make(map[string]bool)
	for i, row := range in.rows {
		prompt, err := render(tmpl, in.header, row)
		if err != nil {
			return nil, fmt.Errorf("row %d: %w", i+1, err)
		}
		if prompt == "" {
			b.sheet.results[i] = result{Status: statusSkipped, Detail: "the prompt came out empty, so it was not sent"}
			b.empty++
			continue
		}
		fp := fingerprint(cfg.harness, cfg.model, prompt)
		matched[fp] = true
		old, found := prev[fp]
		if found {
			b.sheet.results[i] = old
		}
		act, key := decide(fp, old, found)
		switch act {
		case actSkip:
			b.skipped++
		case actCollect:
			b.jobs = append(b.jobs, job{row: i, prompt: prompt, key: key, act: act, responseID: old.ResponseID})
		case actStart:
			keys[key] = true
			b.jobs = append(b.jobs, job{row: i, prompt: prompt, key: key, act: act})
		}
	}
	b.keys = len(keys)
	for fp, old := range prev {
		if !matched[fp] && old.Status == string(uhp.StatusCompleted) {
			b.dropped++
		}
	}
	return b, nil
}

// open writes the sheet for the first time, before any task starts, so that
// an --out nobody can write to is found out while that is still free.
//
// Answers an earlier run left that no row of this one matches are moved aside
// first, into a dated copy of the file, rather than dropped: they were paid
// for. It happens when the prompt, the harness, the model or the rows changed,
// and when --out is a file another job wrote.
func (b *batch) open(log io.Writer) error {
	if b.dropped > 0 {
		kept, err := moveAside(b.sheet.path)
		if err != nil {
			return err
		}
		fmt.Fprintf(log, "agent-column: %s held %d answer(s) that no row of this run matches; "+
			"they are kept in %s\n", b.sheet.path, b.dropped, kept)
	}
	return b.sheet.saveNow()
}

// moveAside renames path to a dated name beside it that nothing has yet.
func moveAside(path string) (string, error) {
	ext := filepath.Ext(path)
	stem := strings.TrimSuffix(path, ext) + "." + time.Now().Format("20060102-150405")
	kept := stem + ext
	for n := 2; ; n++ {
		_, err := os.Lstat(kept) // #nosec G703 -- --out, which the user named, with a date added.
		if errors.Is(err, fs.ErrNotExist) {
			break
		}
		kept = fmt.Sprintf("%s-%d%s", stem, n, ext)
	}
	return kept, os.Rename(path, kept) // #nosec G703 -- the same two names.
}

// plan says what the run is about to do, before it does any of it.
func (b *batch) plan() string {
	collect := 0
	for _, j := range b.jobs {
		if j.act == actCollect {
			collect++
		}
	}
	parts := []string{fmt.Sprintf("%d to start", len(b.jobs)-collect)}
	if b.skipped > 0 {
		parts = append(parts, fmt.Sprintf("%d completed earlier", b.skipped))
	}
	if collect > 0 {
		parts = append(parts, fmt.Sprintf("%d left running by an earlier run, to read back", collect))
	}
	if b.empty > 0 {
		parts = append(parts, fmt.Sprintf("%d with an empty prompt, not sent", b.empty))
	}
	if b.dropped > 0 {
		parts = append(parts, fmt.Sprintf("%d earlier answer(s) that no row matches, to be kept in a copy", b.dropped))
	}
	return fmt.Sprintf("%d rows: %s", len(b.sheet.in.rows), strings.Join(parts, ", "))
}

func (b *batch) dryRun(w io.Writer) {
	if len(b.jobs) == 0 {
		fmt.Fprintln(w, "Nothing to do.")
		return
	}
	j := b.jobs[0]
	fmt.Fprintf(w, "Row %d would be sent as:\n\n%s\n\nIdempotency-Key: %s\n", j.row+1, j.prompt, j.key)
}

// preflight reads what the server can do before anything starts, and stops
// with a reason when something this run needs is missing.
func preflight(ctx context.Context, c *uhp.Client, cfg config, log io.Writer) error {
	d, err := c.Discover(ctx)
	if err != nil {
		return fmt.Errorf("reading %s/v1/uhp: %w", cfg.baseURL, err)
	}
	caps := d.Capabilities
	if !caps.Streaming {
		return errors.New("the server does not stream (capabilities.streaming is false), " +
			"and agent-column streams each task to learn its id the moment it starts")
	}
	if cfg.files && !caps.FilesOutput {
		return errors.New("--files needs a server that keeps the files a task writes, " +
			"and this one reports files_output: false. On uhpd, set UHP_WORKSPACE")
	}
	if !caps.Idempotency {
		fmt.Fprintln(log, "agent-column: warning: the server ignores Idempotency-Key, "+
			"so a retry after a dropped connection could run a row twice")
	}
	if !caps.Cancellation {
		fmt.Fprintln(log, "agent-column: warning: the server cannot cancel tasks, "+
			"so a second Ctrl-C will not stop the running ones")
	}
	if _, err := c.GetHarness(ctx, cfg.harness); err != nil {
		if e, ok := uhp.AsError(err); ok && e.Code == uhp.CodeHarnessNotFound {
			return fmt.Errorf("the server has no harness %q%s", cfg.harness, harnessList(ctx, c))
		}
		return fmt.Errorf("reading harness %q: %w", cfg.harness, err)
	}
	return nil
}

func harnessList(ctx context.Context, c *uhp.Client) string {
	hs, err := c.ListHarnesses(ctx)
	if err != nil || len(hs) == 0 {
		return ""
	}
	ids := make([]string, len(hs))
	for i, h := range hs {
		ids[i] = h.ID
	}
	return "; it has " + strings.Join(ids, ", ")
}

// interrupts turns Ctrl-C into the three things it means here.
//
// The first stops new rows from starting and leaves the running ones to
// finish: interrupt ends the context the runner feeds rows under. The second
// cancels the running tasks on the server. After that, Ctrl-C is the default
// again and ends the process at once. out.csv is whole at every moment, so all
// a third one loses is the wait.
//
// One channel counts them, so there is no moment, between a first listener
// and a second, when a Ctrl-C reaches neither. Its room for two holds a second
// that arrives while the first is being handled. Two that arrive faster than
// that still count as one: the operating system merges a signal that is
// already pending.
func interrupts(signals chan os.Signal, interrupt context.CancelFunc, r *runner, done <-chan struct{}) {
	defer signal.Stop(signals)
	for n := 1; n <= 2; n++ {
		select {
		case <-signals:
		case <-done:
			return
		}
		if n == 1 {
			interrupt()
			if running := r.runningCount(); running > 0 {
				r.logf("agent-column: no more rows will start; waiting for the %d running. "+
					"Ctrl-C again to cancel them.", running)
			} else {
				r.logf("agent-column: no more rows will start.")
			}
			continue
		}
		signal.Stop(signals)
		r.cancelRunning()
	}
}

// report says how the sheet stands, and returns the exit status.
//
// The sheet is saved once more first, so that a write that failed during the
// run (a full disk, or a file another program held open) gets another try,
// and the run never claims a file it could not write.
func report(w io.Writer, cfg config, s *sheet, r *runner) int {
	saveErr := s.saveNow()
	counts := make(map[string]int)
	s.mu.Lock()
	for _, res := range s.results {
		counts[res.Status]++
	}
	s.mu.Unlock()

	order := []struct{ status, label string }{
		{string(uhp.StatusCompleted), "completed"},
		{string(uhp.StatusIncomplete), "incomplete"},
		{string(uhp.StatusFailed), "failed"},
		{string(uhp.StatusCancelled), "cancelled"},
		{statusError, "refused"},
		{string(uhp.StatusInProgress), "still running"},
		{"", "not run"},
		{statusSkipped, "skipped for an empty prompt"},
	}
	var parts []string
	for _, o := range order {
		if n := counts[o.status]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, o.label))
		}
	}
	if saveErr != nil {
		fmt.Fprintf(w, "agent-column: %s. Could not write %s: %v\n", strings.Join(parts, ", "), cfg.out, saveErr)
	} else {
		fmt.Fprintf(w, "agent-column: %s. Wrote %s.\n", strings.Join(parts, ", "), cfg.out)
	}

	r.mu.Lock()
	line := tokenLine(r.tokensIn, r.tokensOut, r.cacheRead, r.cacheWrite, r.metered, r.unmetered)
	r.mu.Unlock()
	if line != "" {
		fmt.Fprintf(w, "agent-column: %s\n", line)
	}
	stopped := r.stopReason()
	if stopped != nil {
		fmt.Fprintf(w, "agent-column: stopped early: %v\n", stopped)
	}

	left := len(s.results) - counts[string(uhp.StatusCompleted)] - counts[statusSkipped]
	switch {
	case saveErr != nil:
		// What the file lacks is still on the server: a re-run reads the
		// tasks back, or gets them again under the same keys, without paying
		// for them twice.
		fmt.Fprintf(w, "agent-column: once %s can be written, run the same command again; "+
			"it collects the finished tasks without running them again.\n", cfg.out)
		return exitUnfinished
	case left == 0:
		return exitDone
	case stopped != nil:
		fmt.Fprintf(w, "agent-column: %d row(s) have no answer yet. Deal with what stopped the run, "+
			"then run the same command again to carry on.\n", left)
	default:
		fmt.Fprintf(w, "agent-column: %d row(s) have no answer yet. Run the same command again to carry on.\n", left)
	}
	return exitUnfinished
}

// tokenLine says what the tasks that ended in this run cost, as far as the
// server counted, or "" when none ended.
//
// A server that cannot count reports null rather than zero, and adding its
// nulls up as zeros would print a free run that was not. Tokens read from and
// written to a prompt cache are said beside the input tokens, not added to
// them: Claude Code counts them apart, and they are most of what its tasks
// read, while Codex counts its cache reads within its input tokens. The
// protocol does not say which, so they are shown as the server reports them.
func tokenLine(in, out, cacheRead, cacheWrite, metered, unmetered int) string {
	cache := ""
	if cacheRead > 0 || cacheWrite > 0 {
		cache = fmt.Sprintf(", %d read from a cache and %d written to one", cacheRead, cacheWrite)
	}
	switch ended := metered + unmetered; {
	case metered > 0 && unmetered > 0:
		return fmt.Sprintf("tokens: %d in, %d out%s, from %d of the %d task(s) that ended in this run; "+
			"the server could not count the rest", in, out, cache, metered, ended)
	case metered > 0:
		return fmt.Sprintf("tokens: %d in, %d out%s, across the %d task(s) that ended in this run", in, out, cache, ended)
	case unmetered > 0:
		return fmt.Sprintf("tokens: not reported by the server for the %d task(s) that ended in this run", ended)
	}
	return ""
}
