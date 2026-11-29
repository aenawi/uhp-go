// Command approval-gate runs an agent that stops before a step that cannot be
// undone — a delete, a deploy, a payment, a message sent — and waits for a
// person's yes or no.
//
//	approval-gate --harness claude-code --file logs/old-1.log --file logs/app.log \
//	    "Delete the log files older than 30 days."
//
// The agent is told which steps to ask about. When it asks, the task ends on
// the question (Tasks §3.2): nothing waits on the server, the question stands,
// and the person's answer is sent as the next task in the same session. A run
// that stops before the person answers can be picked up later with
// --continue. See README.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/aenawi/uhp-go/uhp"
)

type config struct {
	task, harness, model string
	policy               string
	files                []string
	logPath              string
	resume               string // --continue: the response whose question to answer
	baseURL, apiKey      string
}

// Exit statuses.
const (
	exitDone    = 0 // the task completed
	exitEnded   = 1 // the task ended without completing, or could not go on
	exitSetup   = 2 // nothing was started
	exitWaiting = 3 // a question is waiting for an answer; --continue picks it up
)

func main() {
	ctx, stop := interrupts(os.Stderr)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, os.Getenv))
}

// interrupts is the context the first Ctrl-C ends — which stops the running
// task on the server, or stops waiting for an answer — and a second Ctrl-C
// exits at once.
func interrupts(stderr io.Writer) (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-signals
		cancel()
		<-signals
		fmt.Fprintln(stderr, "\napproval-gate: stopped without cleaning up")
		os.Exit(130)
	}()
	return ctx, func() { signal.Stop(signals); cancel() }
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	cfg, err := parseFlags(args, stderr, getenv)
	if errors.Is(err, flag.ErrHelp) {
		return exitDone
	}
	if err != nil {
		fmt.Fprintf(stderr, "approval-gate: %v\n", err)
		return exitSetup
	}

	client := uhp.NewClient(cfg.baseURL, cfg.apiKey)
	client.UserAgent = "approval-gate (github.com/aenawi/uhp-go/examples)"
	caps, err := preflight(ctx, client, cfg, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "approval-gate: %v\n", err)
		return exitSetup
	}
	audit, err := openAudit(cfg.logPath)
	if err != nil {
		fmt.Fprintf(stderr, "approval-gate: %v\n", err)
		return exitSetup
	}
	defer func() { _ = audit.close() }()

	g := newGate(client, cfg, caps, stdin, stdout, stderr, audit)
	return g.run(ctx)
}

const usage = `approval-gate runs an agent that asks before any step it cannot undo.

  approval-gate --harness claude-code --file logs/old-1.log --file logs/app.log \
      "Delete the log files older than 30 days."

When the agent asks, its question and options are shown and your answer is
sent back as the next turn. Answer by number, by option id, or with the text
the question asks for; a secret is read without being shown. Answers can also
be piped in, one line per question.

If the run stops before you answer, the question still stands on the server:
  approval-gate --continue resp_…

The server is $UHP_BASE_URL (default http://localhost:8080), with $UHP_API_KEY.

Flags:
`

func parseFlags(args []string, stderr io.Writer, getenv func(string) string) (config, error) {
	var cfg config
	var taskFile, policyFile string
	var files fileList
	fs := flag.NewFlagSet("approval-gate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, usage)
		fs.PrintDefaults()
	}
	fs.StringVar(&cfg.harness, "harness", "", "the `id` of the harness to run the task on (uhpc harnesses lists them)")
	fs.StringVar(&cfg.model, "model", "", "the model `id`, when not the harness's default")
	fs.StringVar(&taskFile, "task-file", "", "read the task from this `file` instead of the argument")
	fs.StringVar(&policyFile, "policy-file", "", "replace the built-in list of steps to ask about with this `file`")
	fs.Var(&files, "file", "a `file` to hand the agent, in its working directory (repeatable)")
	fs.StringVar(&cfg.logPath, "log", "", "append each question and its answer to this JSON-lines `file`")
	fs.StringVar(&cfg.resume, "continue", "", "answer the question this `response` ended on, and carry on from there")
	if err := fs.Parse(args); err != nil {
		return cfg, err
	}

	cfg.task = strings.TrimSpace(strings.Join(fs.Args(), " "))
	switch {
	case cfg.resume != "" && (cfg.task != "" || taskFile != "" || len(files) > 0 || policyFile != ""):
		return cfg, errors.New("--continue carries on a task that already has its instructions; give it nothing else")
	case cfg.resume != "":
	case cfg.task != "" && taskFile != "":
		return cfg, errors.New("give the task as the argument or with --task-file, not both")
	case cfg.harness == "":
		return cfg, errors.New("--harness is required; `uhpc harnesses` lists the server's")
	}
	if taskFile != "" {
		// #nosec G304 -- the user names the task file; it is the program's input.
		text, err := os.ReadFile(taskFile)
		if err != nil {
			return cfg, err
		}
		cfg.task = strings.TrimSpace(string(text))
	}
	if cfg.resume == "" && cfg.task == "" {
		return cfg, errors.New("say what the agent should do, as the argument or with --task-file")
	}
	cfg.policy = defaultPolicy
	if policyFile != "" {
		// #nosec G304 -- the user names the policy file; it is the program's input.
		text, err := os.ReadFile(policyFile)
		if err != nil {
			return cfg, err
		}
		cfg.policy = strings.TrimSpace(string(text))
	}
	cfg.files = files
	cfg.baseURL = getenv("UHP_BASE_URL")
	if cfg.baseURL == "" {
		cfg.baseURL = "http://localhost:8080"
	}
	cfg.apiKey = getenv("UHP_API_KEY")
	return cfg, nil
}

// fileList is a repeatable --file.
type fileList []string

func (f *fileList) String() string { return strings.Join(*f, ",") }

func (f *fileList) Set(v string) error {
	if strings.TrimSpace(v) == "" {
		return errors.New("--file needs a path")
	}
	if fi, err := os.Stat(v); err != nil {
		return err
	} else if fi.IsDir() {
		return fmt.Errorf("%s is a directory; hand the agent its files one by one", v)
	}
	*f = append(*f, v)
	return nil
}

// defaultPolicy is what the agent is told to ask about, as the task's own
// instructions. It is an instruction and not an enforcement: the agent decides
// what counts. README.md says how to make a step impossible rather than asked
// about.
const defaultPolicy = `A person approves every step you take that cannot be undone, before you take it.

Before any such step — deleting, overwriting or moving a file, deploying or publishing anything, sending a message or an email, spending or refunding money, changing permissions, or running a migration — stop and call the ask_user tool with kind "confirm" and a prompt that says exactly what you are about to do: which files, which service, which amount. Ask once for each step, and always before it.

If the answer is yes, take exactly that step and nothing more. If it is no, do not take it; say what you did instead, and stop.

Reading, listing and dry runs undo nothing: do them without asking. When a choice is the person's to make, ask with kind "choice". When you need a value you must not guess, ask with kind "free_text". For a password, a token or a key, ask with kind "secret", and never print what you are given.`

// preflight reads what the server can do before anything is started, and says
// what this run cannot have.
func preflight(ctx context.Context, c *uhp.Client, cfg config, note io.Writer) (uhp.Capabilities, error) {
	d, err := c.Discover(ctx)
	if err != nil {
		return uhp.Capabilities{}, fmt.Errorf("reading %s/v1/uhp: %w", cfg.baseURL, err)
	}
	caps := d.Capabilities
	if !caps.InputRequests {
		return caps, errors.New("the server reports input_requests: false, so no task on it can stop and " +
			"ask — its agents ask in prose and carry on. On uhpd, run a version that implements Tasks §3.2")
	}
	if !caps.Sessions {
		return caps, errors.New("the server reports sessions: false, and an answer is sent as the next turn of a session")
	}
	if len(cfg.files) > 0 && !caps.FilesInput {
		return caps, errors.New("--file needs a server that takes files, and this one reports files_input: false. " +
			"On uhpd, set UHP_WORKSPACE")
	}
	if !caps.Idempotency {
		fmt.Fprintln(note, "approval-gate: warning: the server ignores Idempotency-Key, so a turn sent "+
			"again after a dropped connection could run twice")
	}
	if cfg.harness != "" {
		if err := checkHarness(ctx, c, cfg.harness, note); err != nil {
			return caps, err
		}
	}
	return caps, nil
}

// checkHarness finds the harness, and warns when it says it cannot ask.
//
// Which harnesses can ask is this server's to say beside the capability, and
// uhpd says it on each harness object as `capabilities` (an extension, in
// uhp/uhpgo). A server that does not say decodes to an empty list, and gets no
// warning: an empty list is no evidence either way.
func checkHarness(ctx context.Context, c *uhp.Client, id string, note io.Writer) error {
	var h struct {
		ID           string   `json:"id"`
		Capabilities []string `json:"capabilities"`
	}
	if err := c.GetHarnessInto(ctx, id, &h); err != nil {
		if e, ok := uhp.AsError(err); ok && e.Code == uhp.CodeHarnessNotFound {
			return fmt.Errorf("the server has no harness %q", id)
		}
		return fmt.Errorf("reading harness %q: %w", id, err)
	}
	if len(h.Capabilities) > 0 && !contains(h.Capabilities, "input_requests") {
		fmt.Fprintf(note, "approval-gate: warning: harness %q does not list input_requests, so its agent "+
			"cannot stop to ask: it will ask in prose and its task will complete without waiting. "+
			"On uhpd, claude-code is the harness that asks.\n", id)
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// tokenLine says what the run's tasks cost, as far as the server counted, or
// "" when none ended. A server that cannot count reports null rather than
// zero, so its tasks are named as uncounted rather than added as free. Cache
// reads and writes are shown beside the input tokens, as the server reports
// them: Claude Code counts them apart, and they are most of what it reads.
func tokenLine(in, out, cacheRead, cacheWrite, metered, unmetered int) string {
	cache := ""
	if cacheRead > 0 || cacheWrite > 0 {
		cache = fmt.Sprintf(", %d read from a cache and %d written to one", cacheRead, cacheWrite)
	}
	switch ended := metered + unmetered; {
	case metered > 0 && unmetered > 0:
		return fmt.Sprintf("tokens: %d in, %d out%s, from %d of the %d task(s) in this run; "+
			"the server could not count the rest", in, out, cache, metered, ended)
	case metered > 0:
		return fmt.Sprintf("tokens: %d in, %d out%s, across the %d task(s) in this run", in, out, cache, ended)
	case unmetered > 0:
		return fmt.Sprintf("tokens: not reported by the server for the %d task(s) in this run", ended)
	}
	return ""
}

func base(path string) string { return filepath.Base(path) }
