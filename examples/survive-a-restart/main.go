// Command survive-a-restart runs a long job on an agent — an overnight
// refactor, a big batch — and carries it on when the server restarts under it.
//
//	survive-a-restart --harness claude-code "Move every payment handler into payments/."
//
// It follows the job as it runs. When the server stops part-way — a deploy, a
// crash — the turn that was running is cut short, and the server says so on
// the response: failed, with error.detail.reason "interrupted" (Tasks §3.3).
// This program waits for the server to come back, then sends a resume item
// chained on that response. The job carries on in the same session, with the
// agent told it was cut off, rather than starting again. The job's state is
// kept in a file, so this program can be stopped and started again too. See
// README.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

type config struct {
	task, instructions   string
	harness, model, note string
	noteGiven            bool // --note was given on this run, not left at its default
	statePath            string
	maxResumes           int
	wait                 time.Duration
	baseURL, apiKey      string
}

// Exit statuses.
const (
	exitDone     = 0 // the job completed
	exitEnded    = 1 // the job ended without completing, or could not be carried on
	exitSetup    = 2 // nothing was started or followed
	exitDetached = 3 // this program stopped following; the job is still on the server
)

func main() {
	ctx, stop := interrupts(os.Stderr)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr, os.Getenv))
}

// interrupts is the context the first Ctrl-C ends — which stops following the
// job and leaves it running on the server — and a second Ctrl-C exits at once.
func interrupts(stderr io.Writer) (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-signals
		cancel()
		<-signals
		fmt.Fprintln(stderr, "\nsurvive-a-restart: stopped")
		os.Exit(130)
	}()
	return ctx, func() { signal.Stop(signals); cancel() }
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	return runWith(ctx, args, stdout, stderr, getenv, nil)
}

// runWith is run with a hook that adjusts the client and the job before
// anything is sent, which is how a test makes the waits short.
func runWith(
	ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string,
	tune func(*uhp.Client, *job),
) int {
	cfg, err := parseFlags(args, stderr, getenv)
	if errors.Is(err, flag.ErrHelp) {
		return exitDone
	}
	if err != nil {
		fmt.Fprintf(stderr, "survive-a-restart: %v\n", err)
		return exitSetup
	}

	client := uhp.NewClient(cfg.baseURL, cfg.apiKey)
	client.UserAgent = "survive-a-restart (github.com/aenawi/uhp-go/examples)"
	if tune != nil {
		tune(client, nil)
	}
	caps, err := preflight(ctx, client, cfg)
	if err != nil {
		fmt.Fprintf(stderr, "survive-a-restart: %v\n", err)
		return exitSetup
	}
	st, err := openJob(cfg)
	if err != nil {
		fmt.Fprintf(stderr, "survive-a-restart: %v\n", err)
		return exitSetup
	}
	j := newJob(client, cfg, caps, st, stdout, stderr)
	if tune != nil {
		tune(client, j)
	}
	return j.run(ctx)
}

const usage = `survive-a-restart runs a long job on an agent, and carries it on when the
server restarts under it.

  survive-a-restart --harness claude-code "Move every payment handler into payments/."

When the server stops part-way through, the turn it was running is cut short.
This waits for the server to come back and resumes that turn in the same
session, telling the agent it was cut off. The job is kept in a state file
(--state), so this program can be stopped too: Ctrl-C stops following and
leaves the job running, and running it again with no task picks the job up:

  survive-a-restart

The server is $UHP_BASE_URL (default http://localhost:8080), with $UHP_API_KEY.

Flags:
`

// defaultNote is what the person says to the agent on a resume, after the
// server has told it the turn was cut off.
const defaultNote = "Carry on with the job from where you stopped. Check what is already done before you do it again."

func parseFlags(args []string, stderr io.Writer, getenv func(string) string) (config, error) {
	var cfg config
	var taskFile, instructionsFile string
	fs := flag.NewFlagSet("survive-a-restart", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, usage)
		fs.PrintDefaults()
	}
	fs.StringVar(&cfg.harness, "harness", "", "the `id` of the harness to run a new job on (uhpc harnesses lists them)")
	fs.StringVar(&cfg.model, "model", "", "the model `id`, when not the harness's default")
	fs.StringVar(&taskFile, "task-file", "", "read the job from this `file` instead of the argument")
	fs.StringVar(&instructionsFile, "instructions-file", "", "standing guidance for the job, from this `file`, sent with every turn")
	fs.StringVar(&cfg.note, "note", defaultNote, "what to tell the agent when it is resumed")
	fs.StringVar(&cfg.statePath, "state", "survive-a-restart.json", "the `file` the job is kept in")
	fs.IntVar(&cfg.maxResumes, "max-resumes", 5, "how many times to resume the job before giving up")
	fs.DurationVar(&cfg.wait, "wait", 15*time.Minute, "how long to wait for the server to come back")
	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "note" {
			cfg.noteGiven = true
		}
	})

	cfg.task = strings.TrimSpace(strings.Join(fs.Args(), " "))
	switch {
	case cfg.task != "" && taskFile != "":
		return cfg, errors.New("give the job as the argument or with --task-file, not both")
	case cfg.maxResumes < 0:
		return cfg, errors.New("--max-resumes cannot be negative")
	case cfg.wait <= 0:
		return cfg, errors.New("--wait must be a positive duration, such as 15m")
	}
	if taskFile != "" {
		// #nosec G304 -- the user names the task file; it is the program's input.
		text, err := os.ReadFile(taskFile)
		if err != nil {
			return cfg, err
		}
		cfg.task = strings.TrimSpace(string(text))
		if cfg.task == "" {
			return cfg, fmt.Errorf("%s is empty", taskFile)
		}
	}
	if instructionsFile != "" {
		// #nosec G304 -- the user names the instructions file; it is the program's input.
		text, err := os.ReadFile(instructionsFile)
		if err != nil {
			return cfg, err
		}
		cfg.instructions = strings.TrimSpace(string(text))
	}
	starting := cfg.task != ""
	switch {
	case starting && cfg.harness == "":
		return cfg, errors.New("--harness is required for a new job; `uhpc harnesses` lists the server's")
	case !starting && (cfg.harness != "" || cfg.model != "" || instructionsFile != ""):
		return cfg, errors.New("--harness, --model and --instructions-file are for a new job; give the job " +
			"too, or nothing to pick up the one in --state")
	}
	cfg.baseURL = getenv("UHP_BASE_URL")
	if cfg.baseURL == "" {
		cfg.baseURL = "http://localhost:8080"
	}
	cfg.apiKey = getenv("UHP_API_KEY")
	return cfg, nil
}

// preflight reads what the server can do before anything is started, and
// stops with what to do about a capability the job needs.
func preflight(ctx context.Context, c *uhp.Client, cfg config) (uhp.Capabilities, error) {
	d, err := c.Discover(ctx)
	if err != nil {
		return uhp.Capabilities{}, fmt.Errorf("reading %s/v1/uhp: %w", cfg.baseURL, err)
	}
	caps := d.Capabilities
	if !caps.Streaming {
		return caps, errors.New("the server reports streaming: false, which every UHP server offers; " +
			"this program follows a job by its stream")
	}
	if !caps.Resume {
		return caps, errors.New("the server reports resume: false, so a turn it cuts short cannot be carried " +
			"on, only started again. On uhpd, run a version that implements Tasks §3.3")
	}
	if !caps.Sessions {
		return caps, errors.New("the server reports sessions: false, and a resume carries a job on in its session")
	}
	if cfg.harness != "" {
		if _, err := c.GetHarness(ctx, cfg.harness); err != nil {
			if e, ok := uhp.AsError(err); ok && e.Code == uhp.CodeHarnessNotFound {
				return caps, fmt.Errorf("the server has no harness %q; `uhpc harnesses` lists them", cfg.harness)
			}
			return caps, fmt.Errorf("reading harness %q: %w", cfg.harness, err)
		}
	}
	return caps, nil
}
