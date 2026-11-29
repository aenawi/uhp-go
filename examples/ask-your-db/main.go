// Command ask-your-db turns a question about a SQLite database into a
// dashboard that stays live.
//
//	ask-your-db sample --out shop.db
//	ask-your-db ask --db shop.db --harness claude-code "How did revenue move by region this quarter?"
//	ask-your-db open --db shop.db sess_…
//	ask-your-db serve --db shop.db
//
// An agent on a UHP server reads the database's schema and writes
// dashboard.json: named SQL queries and the charts to draw from them. This
// program runs the queries itself, read-only and checked, and draws the
// charts. The dashboard lives in the agent's session, so opening it again runs
// the SQL again and costs no agent turn. See README.md.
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
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

// Exit statuses.
const (
	exitDone     = 0 // the dashboard is drawn, every panel of it
	exitProblems = 1 // drawn with problems, or no dashboard came of the turn
	exitSetup    = 2 // nothing was asked: a bad flag, a database or a server that cannot serve
)

const usage = `ask-your-db turns a question about a SQLite database into a dashboard.

  ask-your-db sample [--out shop.db]
      Write a sample shop database to try it on.
  ask-your-db ask --db shop.db --harness claude-code "How did revenue move by region this quarter?"
      Ask a question. An agent writes the dashboard; this program draws it.
  ask-your-db ask --db shop.db --session sess_… "Add churn by month."
      Change a dashboard: a follow-up turn on its session.
  ask-your-db open --db shop.db sess_…
      Draw a dashboard again, with fresh data and no agent turn.
  ask-your-db serve --db shop.db
      Serve every dashboard as a page that runs its SQL on every load.

The server is $UHP_BASE_URL (default http://localhost:8080), with $UHP_API_KEY.
Flags go before the question. ask-your-db <command> -h lists a command's flags.
`

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

// run is the command. env is where $UHP_BASE_URL and $UHP_API_KEY come from:
// the process's environment in main, and a test's own values in tests.
func run(args []string, env func(string) string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitSetup
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	switch args[0] {
	case "sample":
		return runSample(ctx, args[1:], stderr)
	case "ask":
		return runAsk(ctx, stop, args[1:], env, stderr)
	case "open":
		return runOpen(ctx, args[1:], env, stderr)
	case "serve":
		return runServe(ctx, args[1:], env, stderr)
	case "help", "-h", "-help", "--help":
		fmt.Fprint(stdout, usage)
		return exitDone
	default:
		fmt.Fprintf(stderr, "ask-your-db: there is no command %q\n\n%s", args[0], usage)
		return exitSetup
	}
}

// common is what every command that reads the database shares.
type common struct {
	db           string
	maxRows      int
	queryTimeout time.Duration
}

func newFlags(name, summary string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("ask-your-db "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(stderr, "%s\n\nFlags:\n", summary)
		fs.PrintDefaults()
	}
	return fs
}

func (c *common) register(fs *flag.FlagSet) {
	fs.StringVar(&c.db, "db", "", "the SQLite `file` to query; it is only ever read (required)")
	fs.IntVar(&c.maxRows, "max-rows", 1000, "the most rows one query may return")
	fs.DurationVar(&c.queryTimeout, "query-timeout", 5*time.Second, "how long one query may run")
}

func (c *common) check() error {
	switch {
	case c.db == "":
		return errors.New("--db is required: the SQLite file to query (ask-your-db sample writes one)")
	case c.maxRows < 1:
		return errors.New("--max-rows must be at least 1")
	case c.queryTimeout <= 0:
		return errors.New("--query-timeout must be positive")
	}
	return nil
}

func (c *common) open() (*database, error) { return openReadOnly(c.db, c.maxRows, c.queryTimeout) }

// client is a UHP client for $UHP_BASE_URL.
func client(env func(string) string) (*uhp.Client, string) {
	base := env("UHP_BASE_URL")
	if base == "" {
		base = "http://localhost:8080"
	}
	c := uhp.NewClient(base, env("UHP_API_KEY"))
	c.UserAgent = "ask-your-db (github.com/aenawi/uhp-go/examples)"
	return c, base
}

// need is a capability a command cannot work without, and what to say when
// the server lacks it.
type need struct {
	has    func(uhp.Capabilities) bool
	reason string
}

var (
	needFilesIn = need{func(c uhp.Capabilities) bool { return c.FilesInput },
		"the server does not take files with a task (capabilities.files_input is false), " +
			"and the schema goes to the agent as one. On uhpd, set UHP_WORKSPACE"}
	needFilesOut = need{func(c uhp.Capabilities) bool { return c.FilesOutput },
		"the server keeps no files a task writes (capabilities.files_output is false), " +
			"and the dashboard is one. On uhpd, set UHP_WORKSPACE"}
	needSessions = need{func(c uhp.Capabilities) bool { return c.Sessions },
		"the server cannot continue a session (capabilities.sessions is false), and ask-your-db " +
			"sends problems back to the agent, and follow-ups, as more turns of one"}
)

// discover reads what the server can do, and stops with a reason when
// something the command needs is missing.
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

func runSample(ctx context.Context, args []string, stderr io.Writer) int {
	fs := newFlags("sample", "ask-your-db sample writes a small shop database to try ask-your-db on: "+
		"customers, products and two years of orders up to today.", stderr)
	out := fs.String("out", "shop.db", "the `file` to create; one that exists is never overwritten")
	seed := fs.Uint64("seed", 1, "the seed for the invented data; the same seed on the same day gives the same rows")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "ask-your-db: unexpected argument %q\n", fs.Arg(0))
		return exitSetup
	}
	stats, err := writeSample(ctx, *out, *seed, time.Now())
	if err != nil {
		fmt.Fprintf(stderr, "ask-your-db: %v\n", err)
		return exitSetup
	}
	fmt.Fprintf(stderr, "ask-your-db: wrote %s: %d customers, %d products, %d orders.\n",
		*out, stats.customers, stats.products, stats.orders)
	return exitDone
}

func runAsk(ctx context.Context, unhook context.CancelFunc, args []string, env func(string) string, stderr io.Writer) int {
	fs := newFlags("ask", `ask-your-db ask asks an agent for a dashboard, and draws it.

  ask-your-db ask --db shop.db --harness claude-code "How did revenue move by region this quarter?"
  ask-your-db ask --db shop.db --session sess_… "Add churn by month."`, stderr)
	var c common
	c.register(fs)
	harness := fs.String("harness", "", "the `id` of the harness to take the agent from (uhpc harnesses lists them); "+
		"ask-your-db runs on a harness of its own on the same base")
	session := fs.String("session", "", "change the dashboard in this `session` instead of starting a new one")
	model := fs.String("model", "", "the model `id`, when not the harness's default")
	samples := fs.Int("samples", 0, "send the agent up to this many rows of each table as examples; 0 sends no data, only the schema")
	repairs := fs.Int("repairs", 2, "how many times a dashboard with problems goes back to the agent")
	out := fs.String("out", "dashboard.html", "the HTML `file` to write the dashboard to")
	maxStep := fs.Int("max-step", -1, "bound each turn's tool calls; 0 permits none, and -1 leaves it to the server")
	timeout := fs.Duration("timeout", 0, "bound each turn's wall-clock time, such as 10m; 0 leaves it to the server")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	question, err := questionOf(fs.Args())
	switch {
	case err != nil:
	case *harness == "" && *session == "":
		err = errors.New("--harness is required for a new dashboard; `uhpc harnesses` lists the server's")
	case *samples < 0 || *samples > 50:
		err = errors.New("--samples must be from 0 to 50")
	case *repairs < 0 || *repairs > 5:
		err = errors.New("--repairs must be from 0 to 5")
	case *maxStep < -1:
		err = errors.New("--max-step must be 0 or more")
	case *timeout < 0:
		err = errors.New("--timeout must be positive")
	default:
		err = c.check()
	}
	if err != nil {
		fmt.Fprintf(stderr, "ask-your-db: %v\n", err)
		return exitSetup
	}

	db, err := c.open()
	if err != nil {
		fmt.Fprintf(stderr, "ask-your-db: %v\n", err)
		return exitSetup
	}
	defer func() { _ = db.Close() }()
	cl, base := client(env)
	caps, err := discover(ctx, cl, base, needFilesIn, needFilesOut, needSessions)
	if err != nil {
		fmt.Fprintf(stderr, "ask-your-db: %v\n", err)
		return exitSetup
	}
	a := &asker{
		client: cl, db: db, log: stderr, streaming: caps.Streaming,
		model: *model, maxStep: *maxStep, timeout: *timeout, samples: *samples, repairs: *repairs,
		retries: 3, retryBase: time.Second, pollEvery: 2 * time.Second,
	}
	if !caps.Idempotency {
		a.logf("warning: the server ignores Idempotency-Key, so a turn retried after a dropped connection could run twice")
	}
	if !caps.Cancellation {
		a.logf("warning: the server cannot cancel tasks, so Ctrl-C will not stop the agent")
	}

	// From here, the first Ctrl-C cancels the running turn on the server and
	// the second ends the process, as it would anyway.
	go func() {
		<-ctx.Done()
		unhook()
	}()

	var ev *evaluation
	id := *session
	if *session != "" {
		sess, serr := cl.GetSession(ctx, *session)
		if serr != nil {
			if e, ok := uhp.AsError(serr); ok && e.Code == uhp.CodeSessionNotFound {
				serr = errors.New("the server has no such session")
			}
			fmt.Fprintf(stderr, "ask-your-db: %s: %v\n", *session, serr)
			return exitSetup
		}
		if *harness != "" {
			a.logf("--harness is not used with --session: a session carries on on its own harness")
		}
		ev, err = a.change(ctx, sess, question)
	} else {
		var h *uhp.Harness
		var made bool
		h, made, err = ensureHarness(ctx, cl, caps, *harness)
		if err != nil {
			fmt.Fprintf(stderr, "ask-your-db: %v\n", err)
			return exitSetup
		}
		verb := "found"
		if made {
			verb = "created"
		}
		a.logf("harness %q (%s): %s", h.Name, h.ID, verb)
		id, ev, err = a.start(ctx, h.ID, question)
	}
	code := finish(a, ev, err, finished{db: c.db, dbName: db.name, session: id, out: *out})
	a.report()
	return code
}

// finished is what the last lines of a run need to know.
type finished struct {
	db, dbName, session, out string
}

// finish draws what there is, says what happened, and picks the exit status.
func finish(a *asker, ev *evaluation, err error, f finished) int {
	switch {
	case errors.Is(err, errStopped):
		// Stopped on purpose: nothing is drawn, and the session is there to
		// carry on from.
		a.logf("stopped.")
		if f.session != "" {
			a.logf("its session is %s; to carry on:\n  ask-your-db ask --db %s --session %s %s",
				f.session, shellQuote(f.db), f.session, shellQuote("Finish the dashboard."))
		}
		return exitProblems
	case err != nil && a.turns == 0:
		// No task ran: the server refused it, or the schema never got there.
		a.logf("%v", err)
		return exitSetup
	case err != nil:
		a.logf("%v", err)
	}
	if ev == nil || ev.dash == nil {
		if f.session != "" {
			a.logf("no dashboard to draw. To try again on the same session:\n  ask-your-db ask --db %s --session %s %s",
				shellQuote(f.db), f.session, shellQuote("Fix dashboard.json."))
		}
		return exitProblems
	}
	if werr := writePage(f.out, pageFor(ev, f.dbName, f.session, time.Now())); werr != nil {
		a.logf("could not write %s: %v", f.out, werr)
		return exitProblems
	}
	drawn := 0
	for _, p := range ev.panels {
		if p.err == "" {
			drawn++
		}
	}
	a.logf("%d of %s drawn. Wrote %s.", drawn, plural(len(ev.panels), "panel"), f.out)
	a.logf("to open it again, with fresh data and no agent turn:\n  ask-your-db open --db %s %s", shellQuote(f.db), f.session)
	a.logf("to change it:\n  ask-your-db ask --db %s --session %s %s", shellQuote(f.db), f.session,
		shellQuote("Add a panel for orders by month."))
	if err != nil || len(ev.problems) > 0 {
		return exitProblems
	}
	return exitDone
}

// report says how many agent turns ran and what the server says they used.
//
// Tokens read from and written to a prompt cache are said beside the input
// tokens, not added to them: Claude Code counts them apart, and they are most
// of what its turns read, while Codex counts its cache reads within its input
// tokens. The protocol does not say which, so they are shown as reported.
func (a *asker) report() {
	cache := ""
	if a.cacheRead > 0 || a.cacheWrite > 0 {
		cache = fmt.Sprintf(", %s read from a cache and %s written to one",
			formatNumber(float64(a.cacheRead)), formatNumber(float64(a.cacheWrite)))
	}
	switch {
	case a.turns == 0:
	case a.metered > 0 && a.unmetered > 0:
		a.logf("%s; tokens: %s in, %s out%s, from the %d the server counted", plural(a.turns, "agent turn"),
			formatNumber(float64(a.tokensIn)), formatNumber(float64(a.tokensOut)), cache, a.metered)
	case a.metered > 0:
		a.logf("%s; tokens: %s in, %s out%s", plural(a.turns, "agent turn"),
			formatNumber(float64(a.tokensIn)), formatNumber(float64(a.tokensOut)), cache)
	default:
		a.logf("%s; the server did not report tokens", plural(a.turns, "agent turn"))
	}
}

func runOpen(ctx context.Context, args []string, env func(string) string, stderr io.Writer) int {
	fs := newFlags("open", `ask-your-db open draws a dashboard again: it runs the dashboard's SQL against the
database as it is now, and starts no agent turn.

  ask-your-db open --db shop.db sess_…`, stderr)
	var c common
	c.register(fs)
	out := fs.String("out", "dashboard.html", "the HTML `file` to write the dashboard to")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	err := c.check()
	if err == nil && fs.NArg() != 1 {
		err = errors.New("name the dashboard's session: ask-your-db open --db shop.db sess_…")
	}
	if err != nil {
		fmt.Fprintf(stderr, "ask-your-db: %v\n", err)
		return exitSetup
	}
	session := fs.Arg(0)
	db, err := c.open()
	if err != nil {
		fmt.Fprintf(stderr, "ask-your-db: %v\n", err)
		return exitSetup
	}
	defer func() { _ = db.Close() }()
	cl, base := client(env)
	if _, err := discover(ctx, cl, base, needFilesOut); err != nil {
		fmt.Fprintf(stderr, "ask-your-db: %v\n", err)
		return exitSetup
	}
	data, err := fetchDashboard(ctx, cl, session)
	if err != nil {
		if e, ok := uhp.AsError(err); ok && e.Code == uhp.CodeSessionNotFound {
			err = errors.New("the server has no such session")
		} else if errors.Is(err, errNoDashboard) {
			err = fmt.Errorf("%w; ask-your-db ask makes one", err)
		}
		fmt.Fprintf(stderr, "ask-your-db: %s: %v\n", session, err)
		return exitSetup
	}
	ev := db.evaluate(ctx, data)
	a := &asker{log: stderr}
	for _, p := range ev.problems {
		a.logf("problem: %s", p)
	}
	if len(ev.problems) > 0 {
		a.logf("a follow-up can fix them:\n  ask-your-db ask --db %s --session %s %s",
			shellQuote(c.db), session, shellQuote("Fix the panels that fail."))
	}
	if err := writePage(*out, pageFor(ev, db.name, session, time.Now())); err != nil {
		a.logf("could not write %s: %v", *out, err)
		return exitProblems
	}
	a.logf("wrote %s.", *out)
	if len(ev.problems) > 0 {
		return exitProblems
	}
	return exitDone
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

// questionOf is the words after the flags, as one question.
//
// A flag after the question would be read as part of it, because flag stops
// at the first word that is not one; saying so beats asking the agent a
// question that ends in "--harness claude-code".
func questionOf(words []string) (string, error) {
	for _, w := range words {
		if len(w) > 1 && strings.HasPrefix(w, "-") && !strings.ContainsAny(w, " ") {
			return "", fmt.Errorf("%s comes after the question; flags go before it", w)
		}
	}
	q := strings.TrimSpace(strings.Join(words, " "))
	if q == "" {
		return "", errors.New("ask what? Put the question after the flags, in quotes")
	}
	return q, nil
}

// writePage writes the dashboard through a temporary file and a rename, so a
// crash never leaves half a page behind. The page holds query results, which
// are the database's data, so only its owner can read it.
func writePage(path string, p pageView) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".ask-your-db-*.html")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // #nosec G703 -- the temporary file this call made.
	if err := renderPage(tmp, p); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path) // #nosec G703 -- --out, which the user named.
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_./=:,+-]+$`)

// shellQuote quotes a word for the commands this program prints, so that a
// path with a space in it can be pasted back as it is.
func shellQuote(s string) string {
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
