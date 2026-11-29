// Command agent-team splits a job across a team of specialist agents that
// hand their work to each other.
//
// A planner agent answers with the team and the steps, as JSON. agent-team
// makes a harness for each teammate, runs the steps in order, and hands every
// file one teammate writes to the ones after it. What the team made downloads
// as one zip, and the harnesses are deleted. With --group the team works as a
// group chat instead, handing the conversation on with @mentions.
//
//	agent-team --harness claude-code --brief-file examples/agent-team/testdata/launch-kit.md
//	agent-team --harness claude-code,codex --group --brief 'A launch kit for ...'
//
// See README.md.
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
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/aenawi/uhp-go/uhp"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

type config struct {
	brief    string
	entries  []entry // --harness: the agents teammates work on, the planner's first
	group    bool
	planFile string // --plan: run this plan instead of asking for one
	planOnly bool
	keep     bool
	out      string
	maxTeam  int
	maxSteps int
	maxStep  int           // -1: unset
	timeout  time.Duration // 0: unset
}

// Exit statuses.
const (
	exitDone  = 0 // the work completed, the bundle was written, and the harnesses were deleted or kept
	exitShort = 1 // the run started, and something in it did not complete
	exitSetup = 2 // nothing was started
)

// The most a run may ask for. The defaults are lower; these keep a typo in
// --max-team or --max-steps from hiring a crowd.
const (
	mostTeam  = 8
	mostSteps = 16
)

func main() {
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	os.Exit(run(os.Args[1:], os.Getenv, signals, os.Stdin, os.Stdout, os.Stderr))
}

const usage = `agent-team splits a job across a team of agents that hand their work on.

  agent-team --harness claude-code --brief-file examples/agent-team/testdata/launch-kit.md
  agent-team --harness claude-code,codex --group --brief 'A launch kit for ...'

A planner (the first --harness) answers with the team and the steps. A harness
is made for each teammate, the steps run in order, and every file a teammate
writes is handed to the next. What the team made goes to --out as a zip.

The server is $UHP_BASE_URL (default http://localhost:8080), with $UHP_API_KEY.

Flags:
`

// run is the command. env is where $UHP_BASE_URL and the rest come from,
// signals is where Ctrl-C does, and stdin is where group mode reads the
// person's messages: the process's own in main, and a test's in tests. tune
// lets a test shorten the waits.
func run(args []string, env func(string) string, signals <-chan os.Signal, stdin io.Reader, stdout, stderr io.Writer,
	tune ...func(*team),
) int {
	cfg, err := parseFlags(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return exitDone
	}
	if err != nil {
		fmt.Fprintf(stderr, "agent-team: %v\n", err)
		return exitSetup
	}
	stops := listen(signals)
	defer stops.close()

	baseURL := env("UHP_BASE_URL")
	if baseURL == "" {
		baseURL = "http://localhost:8080"
	}
	client := uhp.NewClient(baseURL, env("UHP_API_KEY"))
	client.UserAgent = "agent-team (github.com/aenawi/uhp-go/examples)"
	log := &logger{w: stderr}
	setupFailed := func(err error) int {
		if stops.work.Err() != nil {
			err = errors.New("stopped before anything started")
		}
		log.logf("%v", err)
		return exitSetup
	}

	d, err := preflight(stops.work, client, cfg, baseURL, log)
	if err != nil {
		return setupFailed(err)
	}
	seats, err := seatUp(stops.work, client, cfg.entries)
	if err != nil {
		return setupFailed(err)
	}
	r := rules{group: cfg.group, maxTeam: cfg.maxTeam, maxSteps: cfg.maxSteps}
	for _, s := range seats {
		r.agents = append(r.agents, s.Key)
	}
	var plan *Plan
	if cfg.planFile != "" {
		if plan, err = readPlan(cfg.planFile, r); err != nil {
			return setupFailed(err)
		}
	}
	if !cfg.planOnly {
		if err := prepareOut(cfg.out, log); err != nil {
			return setupFailed(fmt.Errorf("--out %s cannot be written: %w", cfg.out, err))
		}
	}

	t := &team{
		client: client, cfg: cfg, rules: r, caps: d.Capabilities, impl: d.Implementation,
		runID: rand.Text(), log: log, out: stdout, in: stdin, stops: stops,
		seats: seats, plan: plan, folder: newFolder(),
		retries: 4, retryBase: time.Second, retryMax: 30 * time.Second, pollEvery: time.Second,
	}
	for _, fn := range tune {
		fn(t)
	}
	return t.run()
}

func parseFlags(args []string, stderr io.Writer) (config, error) {
	cfg := config{}
	var briefFile, harnesses string
	fs := flag.NewFlagSet("agent-team", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, usage)
		fs.PrintDefaults()
	}
	fs.StringVar(&cfg.brief, "brief", "", "the job, as text")
	fs.StringVar(&briefFile, "brief-file", "", "read the job from this `file` instead")
	fs.StringVar(&harnesses, "harness", "", "the agents teammates work on, as a comma-separated `list` of harness "+
		"or harness=model; the first also plans (required)")
	fs.BoolVar(&cfg.group, "group", false, "work as a group chat, handing the conversation on with @mentions, "+
		"instead of in steps")
	fs.StringVar(&cfg.planFile, "plan", "", "run the plan in this `file` instead of asking the planner for one")
	fs.BoolVar(&cfg.planOnly, "plan-only", false, "ask for a plan, print it as JSON, and stop: no teammates are hired")
	fs.BoolVar(&cfg.keep, "keep", false, "keep the teammates' harnesses at the end instead of deleting them")
	fs.StringVar(&cfg.out, "out", "agent-team.zip", "the `file` the team's work goes to, as a zip")
	fs.IntVar(&cfg.maxTeam, "max-team", 4, fmt.Sprintf("the most teammates a plan may have, up to %d", mostTeam))
	fs.IntVar(&cfg.maxSteps, "max-steps", 6, fmt.Sprintf("the most steps a plan may have, up to %d", mostSteps))
	fs.IntVar(&cfg.maxStep, "max-step", -1, "bound each task's tool calls; 0 permits none, and -1 leaves it to the server")
	fs.DurationVar(&cfg.timeout, "timeout", 0, "bound each task's wall-clock time, such as 20m; 0 leaves it to the server")
	if err := fs.Parse(args); err != nil {
		return cfg, err
	}

	switch {
	case fs.NArg() > 0:
		return cfg, fmt.Errorf("unexpected argument %q; every input is a flag", fs.Arg(0))
	case (cfg.brief == "") == (briefFile == ""):
		return cfg, errors.New("give the job with one of --brief and --brief-file")
	case strings.TrimSpace(harnesses) == "":
		return cfg, errors.New("--harness is required: the agents teammates work on, such as --harness claude-code")
	case cfg.planFile != "" && cfg.planOnly:
		return cfg, errors.New("--plan runs a plan you have, and --plan-only asks for one; give one of them")
	case cfg.maxTeam < 1 || cfg.maxTeam > mostTeam:
		return cfg, fmt.Errorf("--max-team must be 1 to %d", mostTeam)
	case cfg.maxSteps < 1 || cfg.maxSteps > mostSteps:
		return cfg, fmt.Errorf("--max-steps must be 1 to %d", mostSteps)
	case cfg.maxStep < -1:
		return cfg, errors.New("--max-step must be 0 or more")
	case cfg.timeout < 0:
		return cfg, errors.New("--timeout must be positive")
	case cfg.out == "" && !cfg.planOnly:
		return cfg, errors.New("--out needs a file")
	}
	var err error
	if cfg.entries, err = parseEntries(harnesses); err != nil {
		return cfg, err
	}
	if briefFile != "" {
		// #nosec G304 -- the user names the brief file; it is the program's input.
		text, err := os.ReadFile(briefFile)
		if err != nil {
			return cfg, err
		}
		cfg.brief = string(text)
	}
	cfg.brief = strings.TrimSpace(cfg.brief)
	switch {
	case cfg.brief == "":
		return cfg, errors.New("the job is empty")
	case len(cfg.brief) > maxBriefBytes:
		return cfg, fmt.Errorf("the job is %d KB, and a brief is at most %d KB: it goes to the planner and to every "+
			"teammate, so say what the job is, and leave the material for the team to write", len(cfg.brief)>>10,
			maxBriefBytes>>10)
	}
	return cfg, nil
}

// maxBriefBytes bounds the job. The brief is sent to the planner and again
// to each teammate on its first turn, so a large file named by mistake would
// be paid for many times over.
const maxBriefBytes = 64 << 10

// entry is one value of --harness: a harness, and the model to ask it for
// when that is not its default, written harness=model.
type entry struct{ harness, model string }

// parseEntries reads --harness. "=" splits a harness from its model because
// neither ever contains one, where model ids carry "/", ":", "." and "@".
func parseEntries(list string) ([]entry, error) {
	var out []entry
	for part := range strings.SplitSeq(list, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		harness, model, _ := strings.Cut(part, "=")
		harness, model = strings.TrimSpace(harness), strings.TrimSpace(model)
		switch {
		case harness == "":
			return nil, fmt.Errorf("--harness %q names a model and no harness; write harness=model", part)
		case strings.HasSuffix(part, "=") && model == "":
			return nil, fmt.Errorf("--harness %q names no model after the =; leave the = out for the harness's default", part)
		case slices.Contains(out, entry{harness, model}):
			return nil, fmt.Errorf("--harness names %q twice", part)
		}
		out = append(out, entry{harness: harness, model: model})
	}
	if len(out) == 0 {
		return nil, errors.New("--harness names no harness")
	}
	return out, nil
}

// seat is an agent a teammate can work on: a harness --harness named, and the
// model it runs. Teammates are not sent to the harness itself. Each gets a
// harness of its own on the same base, with that model as its default.
type seat struct {
	// Key is what the plan's "agent" field calls it: the --harness entry as it
	// was written, with its model only when the same harness is named twice.
	Key     string
	Harness uhpgo.Harness
	Model   string // empty when the server lists no models for it
}

// describe is the seat for the planner and the log: "Claude Code, model
// claude-sonnet-5".
func (s *seat) describe() string {
	name := printable(s.Harness.Name)
	if name == "" {
		name = s.Harness.Base
	}
	if s.Model == "" {
		return name + ", its default model"
	}
	return name + ", model " + printable(s.Model)
}

// seatUp looks up each harness --harness names, and picks the model each will
// run. A harness the server does not have, or reports not ready, stops the
// run here, before anything is spent: a teammate on it could not work.
//
// The harness is read into uhpgo.Harness for its status, which is uhpd's
// addition to the harness object. Another server sends none, and a harness
// whose readiness nobody reports is used, because nothing says it cannot run.
func seatUp(ctx context.Context, c *uhp.Client, entries []entry) ([]*seat, error) {
	count := make(map[string]int, len(entries))
	for _, e := range entries {
		count[e.harness]++
	}
	seats := make([]*seat, 0, len(entries))
	for _, e := range entries {
		var h uhpgo.Harness
		if err := c.GetHarnessInto(ctx, e.harness, &h); err != nil {
			if apiErr, ok := uhp.AsError(err); ok && apiErr.Code == uhp.CodeHarnessNotFound {
				return nil, fmt.Errorf("the server has no harness %q%s", e.harness, harnessList(ctx, c))
			}
			return nil, fmt.Errorf("reading harness %q: %w", e.harness, err)
		}
		if h.Status != "" && h.Status != uhpgo.HarnessReady {
			return nil, fmt.Errorf("harness %q is not ready: the server reports it %s. On uhpd that means its CLI "+
				"is missing or logged out", e.harness, h.Status)
		}
		ms, err := c.HarnessModels(ctx, h.ID)
		if err != nil {
			// The harness can still be used: the server checks the model when
			// a teammate's harness is made, and says what it runs then.
			ms = nil
		}
		model, problem := pickModel(ms, e.model)
		if problem != "" {
			return nil, fmt.Errorf("harness %q: %s", e.harness, problem)
		}
		key := e.harness
		if count[e.harness] > 1 && e.model != "" {
			key += "=" + e.model
		}
		seats = append(seats, &seat{Key: key, Harness: h, Model: model})
	}
	return seats, nil
}

// pickModel is the model a seat runs, given what the server says the harness
// can run right now, or the reason there is none. asked is the model named
// with harness=model, or empty for the harness's default.
//
// Available is computed by the server for the moment of asking, so a model
// listed as unavailable is not chosen: a teammate on it could only be
// refused. A harness that lists no models is left to its default.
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
			return "", fmt.Sprintf("it does not list model %q", asked)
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
	for _, m := range ms.Models {
		if m.Available {
			return m.ID, ""
		}
	}
	return "", "none of its models is available right now"
}

// harnessList is the server's harnesses, for a message about one it lacks.
// agent-team's own are left out: they belong to runs, not to anyone to pick.
func harnessList(ctx context.Context, c *uhp.Client) string {
	hs, err := c.ListHarnesses(ctx)
	if err != nil {
		return ""
	}
	var names []string
	for _, h := range hs {
		if !strings.HasPrefix(h.Name, harnessPrefix) {
			names = append(names, fmt.Sprintf("%s (%s)", h.ID, printable(h.Name)))
		}
	}
	if len(names) == 0 {
		return ""
	}
	return "; it has " + strings.Join(names, ", ")
}

// preflight reads what the server can do before anything starts, and stops
// with every reason at once when something the run needs is missing.
func preflight(ctx context.Context, c *uhp.Client, cfg config, baseURL string, log *logger) (*uhp.Discovery, error) {
	d, err := c.Discover(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading %s/v1/uhp: %w", strings.TrimSuffix(baseURL, "/"), err)
	}
	caps := d.Capabilities
	var missing []string
	if !caps.Sessions {
		missing = append(missing, "sessions (a teammate keeps one session across its turns, and the planner "+
			"fixes a bad plan in its own)")
	}
	if !cfg.planOnly {
		if !caps.HarnessManagement {
			missing = append(missing, "harness_management (agent-team makes a harness for each teammate)")
		}
		if !caps.FilesOutput {
			missing = append(missing, "files_output (a teammate's files are taken from its session)")
		}
		if !caps.FilesInput {
			missing = append(missing, "files_input (a teammate's files reach the next as input files)")
		}
	}
	if len(missing) > 0 {
		msg := "this server reports false for " + strings.Join(missing, ", and ")
		if !caps.FilesOutput || !caps.FilesInput || !caps.HarnessManagement {
			msg += ". On uhpd, set UHP_WORKSPACE"
		}
		return nil, errors.New(msg)
	}
	if !caps.Idempotency {
		log.logf("warning: the server ignores Idempotency-Key, so a start sent again after a broken connection " +
			"could run a task twice")
	}
	if !caps.Cancellation {
		log.logf("warning: the server cannot cancel tasks, so Ctrl-C stops waiting for a task and not the task")
	}
	if !caps.Streaming {
		log.logf("the server does not stream, so each teammate's words show when its turn ends")
	}
	return d, nil
}

// readPlan reads a plan --plan names, and holds it to the rules a planner's
// plan is held to. A plan that breaks them stops the run before anything is
// spent, with every problem listed.
func readPlan(path string, r rules) (*Plan, error) {
	// #nosec G304 -- the user names the plan file; it is the program's input.
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	text, err := planText(string(data))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	p, problems := decodePlan(text, r)
	if len(problems) > 0 {
		return nil, fmt.Errorf("%s cannot be run:\n  - %s", path, strings.Join(problems, "\n  - "))
	}
	return p, nil
}

// stops turns Ctrl-C into the two things it means here. The first stops the
// run: the running task is cancelled on the server, no task starts after it,
// and agent-team moves on to bundling what the team made and deleting the
// harnesses. The second stops that too, and leaves at once.
//
// One goroutine reads the signals and ends a context for each, so that every
// part of the run sees the same two moments and none of them can take a
// Ctrl-C another was waiting for.
type stops struct {
	first, second chan struct{}
	// work ends at the first Ctrl-C, and is what tasks run under. after ends
	// at the second, and is what the cleaning up after a stop runs under.
	work, after       context.Context
	endWork, endAfter context.CancelFunc
	done              chan struct{}
}

func listen(signals <-chan os.Signal) *stops {
	s := &stops{first: make(chan struct{}), second: make(chan struct{}), done: make(chan struct{})}
	s.work, s.endWork = context.WithCancel(context.Background())
	s.after, s.endAfter = context.WithCancel(context.Background())
	go func() {
		for _, step := range []struct {
			ch  chan struct{}
			end context.CancelFunc
		}{{s.first, s.endWork}, {s.second, s.endAfter}} {
			select {
			case <-signals:
				close(step.ch)
				step.end()
			case <-s.done:
				return
			}
		}
	}()
	return s
}

func (s *stops) close() {
	close(s.done)
	s.endWork()
	s.endAfter()
}

// logger writes agent-team's own lines, on stderr. A line can carry text an
// agent wrote, such as a teammate's name or a file's, so it is made printable
// first.
type logger struct{ w io.Writer }

func (l *logger) logf(format string, args ...any) {
	fmt.Fprintln(l.w, printable("agent-team: "+fmt.Sprintf(format, args...)))
}
