// Command pr-reviewer has an agent review a change and say what it finds: a
// diff from stdin or from git, in any CI, or every pull request a GitHub
// webhook announces.
//
//	git diff main | pr-reviewer review --harness claude-code
//	pr-reviewer review --harness claude-code --base origin/main
//	pr-reviewer serve --harness claude-code
//
// The agent runs on a harness of pr-reviewer's own, locked down: on the bases
// that can enforce it, it cannot run commands, edit files or reach the web,
// and budgets bound every review. It comments, and never approves or merges.
// See README.md.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/aenawi/uhp-go/uhp"
)

// Exit statuses.
const (
	exitDone     = 0 // review: the review is printed. serve: stopped by a signal
	exitProblems = 1 // review: no review came of the task. serve: stopped on its own
	exitSetup    = 2 // nothing was reviewed: a bad flag, an empty diff, a server that cannot serve
)

const usage = `pr-reviewer has an agent review a change, and says what it finds.

  git diff main | pr-reviewer review --harness claude-code
      Review a diff from stdin, and print the review as Markdown.
  pr-reviewer review --harness claude-code --base origin/main
      Review what this branch changes since it left origin/main, from git.
  pr-reviewer serve --harness claude-code
      Review every pull request a GitHub webhook announces, and comment on it.

The server is $UHP_BASE_URL (default http://localhost:8080), with $UHP_API_KEY.
serve also reads $GITHUB_WEBHOOK_SECRET and $GITHUB_TOKEN.
pr-reviewer <command> -h lists a command's flags.
`

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stdin, os.Stdout, os.Stderr))
}

// run is the command. env is where $UHP_BASE_URL and the other variables come
// from: the process's environment in main, and a test's own values in tests.
func run(args []string, env func(string) string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitSetup
	}
	switch args[0] {
	case "review":
		return runReview(args[1:], env, stdin, stdout, stderr)
	case "serve":
		return runServe(args[1:], env, stderr)
	case "help", "-h", "-help", "--help":
		fmt.Fprint(stdout, usage)
		return exitDone
	default:
		fmt.Fprintf(stderr, "pr-reviewer: there is no command %q\n\n%s", args[0], usage)
		return exitSetup
	}
}

// options are the flags review and serve share.
type options struct {
	harness  string
	model    string
	maxStep  int           // -1: left to the harness
	timeout  time.Duration // 0: left to the harness
	share    bool
	maxDiff  int64
	unlocked bool
}

func newFlags(name, summary string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("pr-reviewer "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(stderr, "%s\n\nFlags:\n", summary)
		fs.PrintDefaults()
	}
	return fs
}

func (o *options) register(fs *flag.FlagSet) {
	fs.StringVar(&o.harness, "harness", "", "the `id` of the harness to take the agent from (required; uhpc harnesses lists them); "+
		"pr-reviewer runs on a locked-down harness of its own on the same base")
	fs.StringVar(&o.model, "model", "", "the model `id`, when not the harness's default")
	fs.IntVar(&o.maxStep, "max-step", -1, "bound each review's tool calls; the harness allows 40, and -1 leaves it at that")
	fs.DurationVar(&o.timeout, "timeout", 0, "bound each review's wall-clock time, such as 5m; the harness allows 15m, and 0 leaves it at that")
	fs.BoolVar(&o.share, "share", false, "add a link to the whole run (session_sharing). Anyone with the link can read it")
	fs.Int64Var(&o.maxDiff, "max-diff", 1<<20, "refuse a diff of more than this many `bytes`, rather than spend a review on part of one")
	fs.BoolVar(&o.unlocked, "unlocked", false, "run on a base that cannot block tools (codex, opencode), where the block is only an instruction")
}

func (o *options) check() error {
	switch {
	case o.harness == "":
		return errors.New("--harness is required; `uhpc harnesses` lists the server's")
	case o.maxStep < -1:
		return errors.New("--max-step must be 0 or more")
	case o.timeout < 0:
		return errors.New("--timeout must be positive")
	case o.maxDiff < 1:
		return errors.New("--max-diff must be at least 1")
	}
	return nil
}

// needs is what the server must be able to do for these options.
func (o *options) needs() []need {
	n := []need{needFilesIn}
	if o.share {
		n = append(n, needSharing)
	}
	return n
}

// How long a reviewer waits before it sends a refused task again, doubling
// each time, and between reads of a task whose stream was lost. The tests
// shorten them.
var (
	retryBase = 2 * time.Second
	pollEvery = 2 * time.Second
)

// reviewer builds the reviewer these options describe, on harness h.
func (o *options) reviewer(c *uhp.Client, h *uhp.Harness, caps uhp.Capabilities) *reviewer {
	return &reviewer{
		client: c, harness: h, streaming: caps.Streaming, cancels: caps.Cancellation,
		model: o.model, maxStep: o.maxStep, timeout: o.timeout,
		retries: 4, retryBase: retryBase, pollEvery: pollEvery,
	}
}

// client is a UHP client for $UHP_BASE_URL.
func client(env func(string) string) (*uhp.Client, string) {
	base := env("UHP_BASE_URL")
	if base == "" {
		base = "http://localhost:8080"
	}
	c := uhp.NewClient(base, env("UHP_API_KEY"))
	c.UserAgent = "pr-reviewer (github.com/aenawi/uhp-go/examples)"
	return c, base
}

// need is a capability pr-reviewer cannot work without, and what to say when
// the server lacks it.
type need struct {
	has    func(uhp.Capabilities) bool
	reason string
}

var (
	needFilesIn = need{func(c uhp.Capabilities) bool { return c.FilesInput },
		"the server does not take files with a task (capabilities.files_input is false), " +
			"and the diff goes to the agent as one. On uhpd, set UHP_WORKSPACE"}
	needSharing = need{func(c uhp.Capabilities) bool { return c.SessionSharing },
		"--share needs a server that shares sessions (capabilities.session_sharing is false). " +
			"On uhpd, set UHP_SESSION_SHARING=1, and UHP_PUBLIC_URL so the link works for others"}
)

// discover reads what the server can do, and stops with a reason when
// something pr-reviewer needs is missing.
func discover(ctx context.Context, c *uhp.Client, base string, needs ...need) (uhp.Capabilities, error) {
	d, err := c.Discover(ctx)
	if err != nil {
		return uhp.Capabilities{}, fmt.Errorf("reading %s/v1/uhp: %w", base, err)
	}
	for _, n := range needs {
		if !n.has(d.Capabilities) {
			return d.Capabilities, errors.New(n.reason)
		}
	}
	return d.Capabilities, nil
}

// warnAbout says what a server's missing capabilities mean for a review.
func warnAbout(caps uhp.Capabilities, logf func(string, ...any)) {
	if !caps.Idempotency {
		logf("warning: the server ignores Idempotency-Key, so a review retried after a dropped connection could run twice")
	}
	if !caps.Cancellation {
		logf("warning: the server cannot cancel tasks, so a review that is stopped carries on there until it ends")
	}
	if !caps.Streaming {
		logf("warning: the server does not stream, so a review cannot be stopped on the server before it ends")
	}
}

// parse parses a command's flags. It returns false with the exit status when
// the command should stop: -h asked for help, or a flag was wrong, which the
// flag set has already said.
func parse(fs *flag.FlagSet, args []string) (int, bool) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitDone, false
		}
		return exitSetup, false
	}
	return 0, true
}

// logger writes lines of progress to w, each starting "pr-reviewer: " and the
// prefix. Lines can carry text the agent or a pull request's author wrote,
// so they go through printable.
func logger(w io.Writer, prefix string) func(string, ...any) {
	return func(format string, args ...any) {
		fmt.Fprintln(w, printable("pr-reviewer: "+prefix+fmt.Sprintf(format, args...)))
	}
}

// newKey is a fresh Idempotency-Key for one review. A retry of the same
// request reuses it, so the server can tell the retry from new work.
func newKey() string {
	return "pr-reviewer-" + rand.Text()
}

// printable drops what a terminal would act on rather than show: control
// characters, which text the agent wrote could use to move the cursor or
// change the window's title, and the marks that reorder text on screen.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case unicode.IsControl(r), r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069:
			return -1
		}
		return r
	}, s)
}

// size says how big n bytes is, for people.
func size(n int64) string {
	switch {
	case n < 1<<10:
		return plural(int(n), "byte")
	case n < 1<<20:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	}
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// seconds is a duration as the whole seconds a budget takes, never 0.
func seconds(d time.Duration) int {
	return int(math.Ceil(d.Seconds()))
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// short is the first seven characters of a commit, the way git shows one.
func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
