// Command bakeoff runs one task on every harness a UHP server has, all at
// once, and compares them: how soon each one started answering, how long it
// took, the tokens it used and the files it wrote, and, with --judge, what
// another agent makes of each answer when it does not know whose it is.
//
//	bakeoff --prompt-file examples/bakeoff/testdata/sample-task.md
//	bakeoff --harness claude-code,codex,pi --prompt 'Explain ^(a+)+$' --judge claude-code
//
// The table is redrawn as the tasks run. The results go to bakeoff.json, and
// a summary to bakeoff.md. See README.md.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

type config struct {
	prompt    string
	harnesses []entry       // --harness; none means every ready harness
	judges    []entry       // --judge, in the order to try them
	out       string        // the JSON results
	summary   string        // the Markdown summary
	maxStep   int           // -1: unset
	timeout   time.Duration // 0: unset
	dryRun    bool
}

// Exit statuses.
const (
	exitDone  = 0 // every contestant completed, and the judge scored them if asked
	exitShort = 1 // the bakeoff ran, and something in it did not complete
	exitSetup = 2 // nothing was started
)

func main() {
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	os.Exit(run(os.Args[1:], os.Getenv, signals, os.Stdout, os.Stderr))
}

const usage = `bakeoff runs one task on every harness a UHP server has, all at once, and
compares them.

  bakeoff --prompt-file examples/bakeoff/testdata/sample-task.md
  bakeoff --harness claude-code,codex=gpt-5.5 --prompt 'Explain ^(a+)+$' --judge claude-code

A table shows each harness's status, time to its first token, total time,
tokens and the files it wrote. The results go to --out as JSON, and a summary
to --summary as Markdown.

The server is $UHP_BASE_URL (default http://localhost:8080), with $UHP_API_KEY.

Flags:
`

// run is the command. env is where $UHP_BASE_URL and the rest come from, and
// signals is where Ctrl-C does: the process's own in main, and a test's in
// tests. tune lets a test shorten the waits.
func run(args []string, env func(string) string, signals <-chan os.Signal, stdout, stderr io.Writer,
	tune ...func(*bakeoff),
) int {
	cfg, err := parseFlags(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return exitDone
	}
	if err != nil {
		fmt.Fprintf(stderr, "bakeoff: %v\n", err)
		return exitSetup
	}
	stops := listen(signals)
	defer stops.close()

	baseURL := env("UHP_BASE_URL")
	if baseURL == "" {
		baseURL = "http://localhost:8080"
	}
	client := uhp.NewClient(baseURL, env("UHP_API_KEY"))
	client.UserAgent = "bakeoff (github.com/aenawi/uhp-go/examples)"
	v := newView(stderr, env)
	setupFailed := func(err error) int {
		if stops.setup.Err() != nil {
			err = errors.New("stopped before anything started")
		}
		v.logf("%v", err)
		return exitSetup
	}

	d, err := preflight(stops.setup, client, cfg, baseURL, v)
	if err != nil {
		return setupFailed(err)
	}
	p, err := plan(stops.setup, client, cfg)
	if err != nil {
		return setupFailed(err)
	}
	b := &bakeoff{
		client: client, cfg: cfg, caps: d.Capabilities, impl: d.Implementation,
		runID: rand.Text(), view: v, all: p.contestants, judges: p.judges,
		retries: 4, retryBase: time.Second, retryMax: 30 * time.Second,
		pollEvery: time.Second, tick: 250 * time.Millisecond, shuffle: shuffleAnswers,
	}
	for _, t := range tune {
		t(b)
	}
	if cfg.dryRun {
		b.dryRun(stdout)
		return exitDone
	}
	if err := b.announce(); err != nil {
		return setupFailed(err)
	}
	b.started = time.Now()
	if err := b.open(); err != nil {
		return setupFailed(err)
	}

	v.start()
	b.race(stops)
	if len(b.judges) > 0 && !b.abandoned {
		b.judge(stops)
	}
	return b.finish(stdout)
}

func parseFlags(args []string, stderr io.Writer) (config, error) {
	var cfg config
	var promptFile, harnesses, judges string
	fs := flag.NewFlagSet("bakeoff", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, usage)
		fs.PrintDefaults()
	}
	fs.StringVar(&cfg.prompt, "prompt", "", "the task, as text")
	fs.StringVar(&promptFile, "prompt-file", "", "read the task from this `file` instead")
	fs.StringVar(&harnesses, "harness", "",
		"the harnesses to compare, as a comma-separated `list` of harness or harness=model; every ready one when left out")
	fs.StringVar(&judges, "judge", "",
		"score the answers blind with one more task, on the first harness in this `list` that can take it")
	fs.StringVar(&cfg.out, "out", "bakeoff.json", "the `file` the results go to, as JSON")
	fs.StringVar(&cfg.summary, "summary", "bakeoff.md", "the `file` a summary goes to, as Markdown")
	fs.IntVar(&cfg.maxStep, "max-step", -1, "bound each task's tool calls; 0 permits none, and -1 leaves it to the server")
	fs.DurationVar(&cfg.timeout, "timeout", 0, "bound each task's wall-clock time, such as 10m; 0 leaves it to the server")
	fs.BoolVar(&cfg.dryRun, "dry-run", false, "show who would take part, with which model, and start nothing")
	if err := fs.Parse(args); err != nil {
		return cfg, err
	}

	switch {
	case fs.NArg() > 0:
		return cfg, fmt.Errorf("unexpected argument %q; every input is a flag", fs.Arg(0))
	case (cfg.prompt == "") == (promptFile == ""):
		return cfg, errors.New("give the task with one of --prompt and --prompt-file")
	case cfg.maxStep < -1:
		return cfg, errors.New("--max-step must be 0 or more")
	case cfg.timeout < 0:
		return cfg, errors.New("--timeout must be positive")
	case cfg.out == "" || cfg.summary == "":
		return cfg, errors.New("--out and --summary each need a file")
	case cfg.out == cfg.summary:
		return cfg, errors.New("--out and --summary name the same file")
	}
	var err error
	if cfg.harnesses, err = parseEntries("harness", harnesses); err != nil {
		return cfg, err
	}
	if cfg.judges, err = parseEntries("judge", judges); err != nil {
		return cfg, err
	}
	if promptFile != "" {
		// #nosec G304 -- the user names the prompt file; it is the program's input.
		text, err := os.ReadFile(promptFile)
		if err != nil {
			return cfg, err
		}
		cfg.prompt = string(text)
	}
	if strings.TrimSpace(cfg.prompt) == "" {
		return cfg, errors.New("the task is empty")
	}
	return cfg, nil
}

// stops turns Ctrl-C into the two things it means here. The first stops the
// run: no task starts after it, and the running ones are cancelled on the
// server. The second stops waiting for them. Before anything starts, the
// first also ends setup, the requests that read the server.
//
// One goroutine reads the signals and closes a channel for each, so that
// every part of the run sees the same two moments and none of them can take
// a Ctrl-C another was waiting for.
type stops struct {
	first, second chan struct{}
	setup         context.Context
	endSetup      context.CancelFunc
	done          chan struct{}
}

func listen(signals <-chan os.Signal) *stops {
	s := &stops{first: make(chan struct{}), second: make(chan struct{}), done: make(chan struct{})}
	s.setup, s.endSetup = context.WithCancel(context.Background())
	go func() {
		for _, ch := range []chan struct{}{s.first, s.second} {
			select {
			case <-signals:
				close(ch)
				s.endSetup()
			case <-s.done:
				return
			}
		}
	}()
	return s
}

func (s *stops) close() {
	close(s.done)
	s.endSetup()
}

// preflight reads what the server can do before anything starts, and stops
// with a reason when something the run needs is missing.
func preflight(ctx context.Context, c *uhp.Client, cfg config, baseURL string, v *view) (*uhp.Discovery, error) {
	d, err := c.Discover(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading %s/v1/uhp: %w", strings.TrimSuffix(baseURL, "/"), err)
	}
	caps := d.Capabilities
	if !caps.Streaming {
		return nil, errors.New("this server does not stream (capabilities.streaming is false), " +
			"and bakeoff streams every task to time its first token")
	}
	if len(cfg.judges) > 0 && !caps.FilesInput {
		return nil, errors.New("--judge hands the judge the answers as a file, and this server reports " +
			"files_input: false. On uhpd, set UHP_WORKSPACE")
	}
	if cfg.dryRun {
		return d, nil
	}
	if !caps.Idempotency {
		v.logf("warning: the server ignores Idempotency-Key, so a start sent again after a broken " +
			"connection could run a task twice")
	}
	if !caps.Cancellation {
		v.logf("warning: the server cannot cancel tasks, so Ctrl-C stops watching them and not the tasks")
	}
	if !caps.FilesOutput {
		v.logf("the server does not keep the files tasks write, so FILES stays blank. On uhpd, set UHP_WORKSPACE")
	}
	return d, nil
}

// announce says what is about to start, and what will not, before anything
// does. It is an error when nothing can.
func (b *bakeoff) announce() error {
	var going, waiting []string
	for _, c := range b.all {
		if c.runnable {
			going = append(going, c.name())
		} else {
			waiting = append(waiting, fmt.Sprintf("%s (%s)", c.name(), c.Detail))
		}
	}
	if len(going) == 0 {
		return fmt.Errorf("no harness can take the task: %s", strings.Join(waiting, "; "))
	}
	msg := fmt.Sprintf("starting %s at once: %s", plural(len(going), "task"), strings.Join(going, ", "))
	them := "them"
	if len(going) == 1 {
		msg, them = "starting 1 task: "+going[0], "it"
	}
	if len(b.judges) > 0 {
		msg += ". Then one more, to judge " + them
	}
	b.view.logf("%s. Ctrl-C cancels %s.", msg, them)
	if len(waiting) > 0 {
		b.view.logf("not taking part: %s", strings.Join(waiting, "; "))
	}
	return nil
}

// dryRun shows who would take part, and with which model, and starts nothing.
// Reading discovery, the harnesses and their models is free.
func (b *bakeoff) dryRun(w io.Writer) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "HARNESS\tID\tBASE\tMODEL\tTAKES PART")
	for _, c := range b.all {
		part := "yes"
		if !c.runnable {
			part = "no: " + c.Detail
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", c.name(), c.Harness.ID, c.Harness.Base, c.modelCell(), part)
	}
	_ = tw.Flush()
	n := 0
	for _, c := range b.all {
		if c.runnable {
			n++
		}
	}
	fmt.Fprintf(w, "\nA run would start %s at once", plural(n, "task"))
	if len(b.judges) > 0 {
		fmt.Fprintf(w, ", then one to judge them on %s", judgesPhrase(b.judges))
	}
	fmt.Fprintln(w, ".")
}

// finish writes the results, prints the final table on stdout, and returns
// the exit status.
func (b *bakeoff) finish(stdout io.Writer) int {
	b.ended = time.Now()
	b.view.close()
	saveErr := b.save()
	summaryErr := b.writeSummary()

	b.table(stdout, b.ended, true)
	var notes strings.Builder
	b.details(&notes)
	if notes.Len() > 0 {
		fmt.Fprintf(stdout, "\n%s", notes.String())
	}

	code := exitDone
	switch {
	case saveErr != nil:
		b.view.logf("could not write %s: %v", b.cfg.out, saveErr)
		code = exitShort
	case summaryErr != nil:
		b.view.logf("wrote %s; could not write %s: %v", b.cfg.out, b.cfg.summary, summaryErr)
		code = exitShort
	default:
		b.view.logf("wrote %s and %s", b.cfg.out, b.cfg.summary)
	}
	if line := b.cost(); line != "" {
		b.view.logf("%s", line)
	}

	if b.interrupted || b.abandoned {
		code = exitShort
	}
	for _, c := range b.all {
		if c.counts() && c.Status != string(uhp.StatusCompleted) {
			code = exitShort
		}
	}
	if len(b.judges) > 0 && (b.judged == nil || !b.judged.scored()) {
		code = exitShort
	}
	return code
}

// cost says how many tasks the run started and what the server says they
// used. A task whose server could not count its tokens is not added up as
// zero. The prompt cache is said beside the input tokens, for the reason
// cached gives.
func (b *bakeoff) cost() string {
	tasks, metered, in, out, read, wrote := 0, 0, 0, 0, 0, 0
	add := func(id string, u *uhp.Usage) {
		if id == "" {
			return
		}
		tasks++
		if u != nil {
			metered++
			in, out = in+u.InputTokens, out+u.OutputTokens
			read, wrote = read+u.CacheReadTokens, wrote+u.CacheWriteTokens
		}
	}
	for _, c := range b.all {
		add(c.ResponseID, c.Usage)
	}
	if j := b.judged; j != nil {
		add(j.ResponseID, j.Usage)
	}
	switch {
	case tasks == 0:
		return ""
	case metered == 0 && tasks == 1:
		return "1 task; the server did not count its tokens"
	case metered == 0:
		return fmt.Sprintf("%d tasks; the server did not count their tokens", tasks)
	}
	line := fmt.Sprintf("%s: %s tokens in and %s out", plural(tasks, "task"), thousands(in), thousands(out))
	if metered < tasks {
		line += fmt.Sprintf(", from the %d whose tokens the server counted", metered)
	}
	if read > 0 || wrote > 0 {
		line += fmt.Sprintf("; the server also reports %s read from a cache and %s written to one",
			thousands(read), thousands(wrote))
	}
	return line
}
