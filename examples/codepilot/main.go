// Command codepilot puts a coding agent inside a web app of your own: one Go
// binary that serves a page and relays it to a UHP server, so the browser
// talks only to codepilot and never holds the server's API key.
//
//	codepilot --harness claude-code
//
// Open the address it prints, sign in as one of the two demo users, and ask
// the agent for something. The answer streams in as it is written, a reload
// picks a running answer back up, Stop stops the agent, and the files it wrote
// can be downloaded. See README.md.
package main

import (
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

//go:embed web
var webFiles embed.FS

type config struct {
	addr            string
	harness, model  string
	state           string
	maxStep         int           // -1: unset
	timeout         time.Duration // 0: unset
	baseURL, apiKey string
}

// Exit statuses.
const (
	exitDone  = 0 // stopped by a signal, cleanly
	exitServe = 1 // the server stopped on its own
	exitSetup = 2 // never started serving
)

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

func run(args []string, stderr io.Writer) int {
	cfg, err := parseFlags(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return exitDone
	}
	if err != nil {
		fmt.Fprintf(stderr, "codepilot: %v\n", err)
		return exitSetup
	}
	logger := log.New(stderr, "codepilot: ", 0)

	// A signal ends this context, and with it every request in flight: it is
	// the BaseContext of every connection below. A page following an answer
	// loses its relay, and the agent carries on, since nothing here cancels
	// tasks on the way out.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	client := uhp.NewClient(cfg.baseURL, cfg.apiKey)
	client.UserAgent = "codepilot (github.com/aenawi/uhp-go/examples)"
	caps, err := preflight(ctx, client, cfg, logger)
	if err != nil {
		fmt.Fprintf(stderr, "codepilot: %v\n", err)
		return exitSetup
	}
	owners, err := openOwners(cfg.state)
	if err != nil {
		fmt.Fprintf(stderr, "codepilot: %v\n", err)
		return exitSetup
	}
	if cfg.state == "" {
		logger.Printf("who owns which conversation is kept in memory; pass --state to keep it across restarts")
	}
	static, err := fs.Sub(webFiles, "web")
	if err != nil {
		fmt.Fprintf(stderr, "codepilot: %v\n", err)
		return exitSetup
	}

	a := &app{
		client: client, caps: caps, harness: cfg.harness, model: cfg.model,
		maxStep: cfg.maxStep, timeout: cfg.timeout,
		owners: owners, signins: newSignins(), static: static, log: logger,
		keepAlive: 15 * time.Second, pollEvery: 2 * time.Second, namingWait: time.Minute,
	}
	ln, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		fmt.Fprintf(stderr, "codepilot: %v\n", err)
		return exitSetup
	}
	srv := &http.Server{
		Handler:           a.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// No WriteTimeout: an answer is streamed for as long as the agent
		// works, which can be many minutes.
		BaseContext: func(net.Listener) context.Context { return ctx },
		ErrorLog:    logger,
	}
	logger.Printf("open http://%s and sign in as %s. Tasks run on %q.",
		ln.Addr(), strings.Join(demoUsers, " or "), cfg.harness)

	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	select {
	case err := <-served:
		fmt.Fprintf(stderr, "codepilot: %v\n", err)
		return exitServe
	case <-ctx.Done():
	}
	logger.Printf("stopping; running tasks carry on on the server")
	shutdown, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	if err := srv.Shutdown(shutdown); err != nil {
		_ = srv.Close()
	}
	return exitDone
}

const usage = `codepilot serves a page with a coding agent in it, relayed to a UHP server.

  codepilot --harness claude-code

Open the address it prints and sign in as one of the two demo users. The
browser talks only to codepilot; the server's key stays here.

The server is $UHP_BASE_URL (default http://localhost:8080), with $UHP_API_KEY.

Flags:
`

func parseFlags(args []string, stderr io.Writer) (config, error) {
	var cfg config
	fs := flag.NewFlagSet("codepilot", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, usage)
		fs.PrintDefaults()
	}
	fs.StringVar(&cfg.harness, "harness", "", "the `id` of the harness new conversations run on (required; uhpc harnesses lists them)")
	fs.StringVar(&cfg.model, "model", "", "the model `id`, when not the harness's default")
	fs.StringVar(&cfg.addr, "addr", "127.0.0.1:8090", "the `address` to serve the page on")
	fs.StringVar(&cfg.state, "state", "", "keep who owns which conversation in this JSON `file`, so a restart remembers")
	fs.IntVar(&cfg.maxStep, "max-step", -1, "bound each task's tool calls; 0 permits none, and -1 leaves it to the server")
	fs.DurationVar(&cfg.timeout, "timeout", 0, "bound each task's wall-clock time, such as 10m; 0 leaves it to the server")
	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	switch {
	case fs.NArg() > 0:
		return cfg, fmt.Errorf("unexpected argument %q; every input is a flag", fs.Arg(0))
	case cfg.harness == "":
		return cfg, errors.New("--harness is required; `uhpc harnesses` lists the server's")
	case cfg.maxStep < -1:
		return cfg, errors.New("--max-step must be 0 or more")
	case cfg.timeout < 0:
		return cfg, errors.New("--timeout must be positive")
	}
	cfg.baseURL = os.Getenv("UHP_BASE_URL")
	if cfg.baseURL == "" {
		cfg.baseURL = "http://localhost:8080"
	}
	cfg.apiKey = os.Getenv("UHP_API_KEY")
	return cfg, nil
}

// preflight reads what the server can do before the page is served, and stops
// with a reason when something codepilot cannot work without is missing.
func preflight(ctx context.Context, c *uhp.Client, cfg config, logger *log.Logger) (uhp.Capabilities, error) {
	d, err := c.Discover(ctx)
	if err != nil {
		return uhp.Capabilities{}, fmt.Errorf("reading %s/v1/uhp: %w", cfg.baseURL, err)
	}
	caps := d.Capabilities
	switch {
	case !caps.Streaming:
		return caps, errors.New("the server does not stream (capabilities.streaming is false), " +
			"and codepilot shows each answer as the agent writes it")
	case !caps.Sessions:
		return caps, errors.New("the server has no sessions (capabilities.sessions is false), " +
			"and a follow-up message in codepilot continues the conversation")
	case !caps.Cancellation:
		return caps, errors.New("the server cannot cancel tasks (capabilities.cancellation is false), " +
			"and codepilot's Stop button is the only thing that stops an agent")
	}
	if !caps.FilesOutput {
		logger.Printf("the files panel is off: the server reports files_output: false. On uhpd, set UHP_WORKSPACE")
	}
	if !caps.Idempotency {
		logger.Printf("warning: the server ignores Idempotency-Key, so a reload shows a running answer only " +
			"when it is done, and a message retried after a dropped connection could run twice")
	}
	if _, err := c.GetHarness(ctx, cfg.harness); err != nil {
		if e, ok := uhp.AsError(err); ok && e.Code == uhp.CodeHarnessNotFound {
			return caps, fmt.Errorf("the server has no harness %q%s", cfg.harness, harnessList(ctx, c))
		}
		return caps, fmt.Errorf("reading harness %q: %w", cfg.harness, err)
	}
	return caps, nil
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
