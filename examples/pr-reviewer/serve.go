package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"
)

func runServe(args []string, env func(string) string, stderr io.Writer) int {
	fs := newFlags("serve", `pr-reviewer serve takes GitHub's pull_request webhooks and comments a review on each
pull request: when it is opened, reopened or marked ready, and on every push to it.

  GITHUB_WEBHOOK_SECRET=… GITHUB_TOKEN=… pr-reviewer serve --harness claude-code

GitHub posts to /webhook. Point the webhook there, with content type
application/json, the same secret, and the "Pull requests" event.`, stderr)
	var o options
	o.register(fs)
	addr := fs.String("addr", "127.0.0.1:8092", "the `address` to take webhooks on")
	concurrency := fs.Int("concurrency", 2, "how many reviews may run at once")
	api := fs.String("github-api", "https://api.github.com", "GitHub's API `URL`; a GitHub Enterprise server's ends in /api/v3")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	logf := logger(stderr, "")
	err := o.check()
	switch {
	case err != nil:
	case fs.NArg() > 0:
		err = fmt.Errorf("unexpected argument %q; every input is a flag", fs.Arg(0))
	case *concurrency < 1:
		err = errors.New("--concurrency must be at least 1")
	case env("GITHUB_WEBHOOK_SECRET") == "":
		err = errors.New("GITHUB_WEBHOOK_SECRET is not set: the secret the webhook signs deliveries with")
	case env("GITHUB_TOKEN") == "":
		err = errors.New("GITHUB_TOKEN is not set: a token that can read the repository and comment on its pull requests")
	}
	if err != nil {
		logf("%v", err)
		return exitSetup
	}

	setup, cancelSetup := context.WithTimeout(context.Background(), time.Minute)
	defer cancelSetup()
	gh, err := newGitHub(*api, env("GITHUB_TOKEN"))
	if err == nil {
		err = gh.checkToken(setup)
	}
	if err != nil {
		logf("%v", err)
		return exitSetup
	}
	cl, baseURL := client(env)
	caps, err := discover(setup, cl, baseURL, o.needs()...)
	if err != nil {
		logf("%v", err)
		return exitSetup
	}
	h, _, err := ensureHarness(setup, cl, caps, o.harness, o.unlocked)
	if err != nil {
		logf("%v", err)
		return exitSetup
	}
	warnAbout(caps, logf)

	hard, stopAll := context.WithCancel(context.Background())
	defer stopAll()
	s := newServer(serverConfig{
		secret: []byte(env("GITHUB_WEBHOOK_SECRET")), gh: gh, rev: o.reviewer(cl, h, caps),
		uhpBase: baseURL, share: o.share, maxDiff: o.maxDiff, concurrency: *concurrency,
		log: stderr, hard: hard,
	})
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		logf("%v", err)
		return exitSetup
	}
	mux := http.NewServeMux()
	mux.Handle("/webhook", s)
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	logf("taking webhooks at http://%s/webhook. Reviews run on %q (%s).", ln.Addr(), h.Name, h.ID)
	if instructionOnly[h.Base] {
		logf("warning: %s cannot block tools, so the agent is only told not to run commands or edit files", h.Base)
	}

	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	select {
	case err := <-served:
		logf("%v", err)
		stopAll()
		s.wait(sigs, 30*time.Second)
		return exitProblems
	case <-sigs:
	}

	// The first signal stops taking webhooks and lets the running reviews
	// finish; the second stops them on the server too.
	shutdown, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	if err := srv.Shutdown(shutdown); err != nil {
		_ = srv.Close()
	}
	n := s.close()
	if n == 0 {
		s.wait(sigs, 5*time.Second) // the reviews that never started, saying so
		return exitDone
	}
	logf("waiting for %s to finish. Ctrl-C again stops them.", plural(n, "review"))
	select {
	case <-s.idle():
	case <-sigs:
		logf("stopping the running reviews")
		s.stopEverything("pr-reviewer was stopped; redeliver the webhook to review it")
		s.wait(nil, 30*time.Second)
	}
	return exitDone
}

// serverConfig is what a server is made with.
type serverConfig struct {
	secret      []byte
	gh          *github
	rev         *reviewer
	uhpBase     string // for share links
	share       bool
	maxDiff     int64
	concurrency int
	log         io.Writer
	hard        context.Context // ending it stops every review
}

// server takes GitHub webhook deliveries and reviews the pull requests they
// announce.
type server struct {
	serverConfig
	markerKey []byte
	slots     chan struct{}
	settle    time.Duration // how long to give GitHub to catch up with a push it announced
	wg        sync.WaitGroup

	mu         sync.Mutex
	closing    bool
	deliveries map[string]deliveryState
	order      []string            // delivery ids, oldest first, to forget the oldest
	runs       map[string][]*prRun // the reviews of each pull request, by pull.key
}

// deliveryState is what became of a delivery. An unfinished one, stopped or
// failed, may be redelivered and tried again; the others are not.
type deliveryState int

const (
	running deliveryState = iota
	finished
	unfinished
)

// maxDeliveries is how many delivery ids a server remembers.
const maxDeliveries = 10_000

// prRun is one review of a pull request at one commit.
type prRun struct {
	p        pull
	delivery string
	stop     context.CancelFunc
	why      string // why it was stopped; "" while it has not been
	started  bool   // its task has been sent
}

func newServer(cfg serverConfig) *server {
	key := hmac.New(sha256.New, cfg.secret)
	key.Write([]byte("pr-reviewer comment marker"))
	return &server{
		serverConfig: cfg,
		markerKey:    key.Sum(nil),
		slots:        make(chan struct{}, cfg.concurrency),
		settle:       3 * time.Second,
		deliveries:   make(map[string]deliveryState),
		runs:         make(map[string][]*prRun),
	}
}

// maxPayload bounds a delivery. A pull_request payload is tens of kilobytes;
// GitHub caps any payload at 25 MB, and none of the larger ones is wanted.
const maxPayload = 1 << 20

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		reply(w, http.StatusMethodNotAllowed, "pr-reviewer takes GitHub webhook deliveries, which are POSTs")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPayload))
	if err != nil {
		reply(w, http.StatusRequestEntityTooLarge, "the delivery is larger than pr-reviewer reads")
		return
	}
	// Nothing about a delivery is believed before its signature is checked:
	// not its event, not its id, and not a byte of its body.
	if !signed(s.secret, body, r.Header.Get("X-Hub-Signature-256")) {
		reply(w, http.StatusUnauthorized, "the signature does not match this webhook's secret")
		return
	}
	payload, err := payloadOf(r.Header.Get("Content-Type"), body)
	if err != nil {
		reply(w, http.StatusBadRequest, err.Error())
		return
	}
	id := r.Header.Get("X-GitHub-Delivery")
	if !deliveryID.MatchString(id) {
		reply(w, http.StatusBadRequest, "the delivery has no X-GitHub-Delivery id")
		return
	}
	switch event := r.Header.Get("X-GitHub-Event"); event {
	case "ping":
		s.ping(w, payload)
	case "pull_request":
		s.pullRequest(w, id, payload)
	default:
		reply(w, http.StatusOK, fmt.Sprintf("pr-reviewer does not act on %q events", event))
	}
}

// ping answers the delivery GitHub sends when a webhook is made, and says in
// the log when the webhook will not send what pr-reviewer reviews.
func (s *server) ping(w http.ResponseWriter, payload []byte) {
	var p pingEvent
	_ = json.Unmarshal(payload, &p)
	logf := logger(s.log, "")
	if slices.Contains(p.Hook.Events, "pull_request") || slices.Contains(p.Hook.Events, "*") {
		logf("GitHub says hello: the webhook sends pull_request events")
	} else {
		logf("warning: GitHub says hello, but the webhook does not send pull_request events; tick \"Pull requests\" in its settings")
	}
	reply(w, http.StatusOK, "pong")
}

func (s *server) pullRequest(w http.ResponseWriter, id string, payload []byte) {
	action, p, err := parsePullRequest(payload)
	if err != nil {
		reply(w, http.StatusBadRequest, err.Error())
		return
	}
	switch action {
	case "opened", "reopened", "synchronize", "ready_for_review":
	case "closed":
		if n := s.stopAll(p.key(), "the pull request was closed"); n > 0 {
			reply(w, http.StatusOK, fmt.Sprintf("stopped the review of %s", p.key()))
		} else {
			reply(w, http.StatusOK, fmt.Sprintf("no review of %s was running", p.key()))
		}
		return
	default:
		reply(w, http.StatusOK, fmt.Sprintf("pr-reviewer does not act on a pull request being %s", action))
		return
	}
	switch {
	case !p.open:
		reply(w, http.StatusOK, fmt.Sprintf("%s is not open", p.key()))
	case p.draft:
		reply(w, http.StatusOK, fmt.Sprintf("%s is a draft; it is reviewed when it is marked ready", p.key()))
	default:
		status, msg := s.start(id, p)
		reply(w, status, msg)
	}
}

// start begins the review a delivery asks for, unless that delivery was
// handled already or the same commit is being reviewed. It answers at once:
// GitHub gives a delivery ten seconds, and a review takes minutes.
func (s *server) start(id string, p pull) (int, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return http.StatusServiceUnavailable, "pr-reviewer is shutting down; redeliver this later"
	}
	if st, seen := s.deliveries[id]; seen && st != unfinished {
		return http.StatusOK, fmt.Sprintf("delivery %s was handled already; it starts nothing new", id)
	}
	for _, other := range s.runs[p.key()] {
		if other.p.head == p.head && other.why == "" {
			// Nothing started, so a redelivery may start it, should that
			// review not finish.
			s.remember(id, unfinished)
			return http.StatusOK, fmt.Sprintf("%s is being reviewed already", p)
		}
	}
	ctx, cancel := context.WithCancel(s.hard)
	run := &prRun{p: p, delivery: id, stop: cancel}
	s.runs[p.key()] = append(s.runs[p.key()], run)
	s.remember(id, running)
	logger(s.log, p.String()+": ")("queued (delivery %s)", id)
	s.wg.Add(1)
	go s.review(ctx, run)
	return http.StatusAccepted, fmt.Sprintf("reviewing %s", p)
}

// remember records what became of a delivery, and forgets the oldest past
// maxDeliveries. The caller holds mu.
func (s *server) remember(id string, st deliveryState) {
	if _, seen := s.deliveries[id]; !seen {
		s.order = append(s.order, id)
		if len(s.order) > maxDeliveries {
			delete(s.deliveries, s.order[0])
			s.order = s.order[1:]
		}
	}
	s.deliveries[id] = st
}

// review reviews one pull request at one commit and comments what the agent
// found, unless the commit has moved on, the pull request is closed, or the
// commit was reviewed already.
func (s *server) review(ctx context.Context, run *prRun) {
	defer s.wg.Done()
	logf := logger(s.log, run.p.String()+": ")
	err := s.reviewOne(ctx, run, logf)
	s.mu.Lock()
	defer s.mu.Unlock()
	st := finished
	switch {
	case errors.Is(err, errStopped):
		st = unfinished
		why := run.why
		if why == "" {
			why = "pr-reviewer was stopped; redeliver the webhook to review it"
		}
		logf("stopped: %s", why)
	case err != nil:
		st = unfinished
		logf("%v", err)
	}
	run.stop()
	runs := s.runs[run.p.key()]
	s.runs[run.p.key()] = slices.DeleteFunc(runs, func(r *prRun) bool { return r == run })
	if len(s.runs[run.p.key()]) == 0 {
		delete(s.runs, run.p.key())
	}
	s.remember(run.delivery, st)
}

// reviewOne is the whole of one review. It returns nil when the review was
// posted or was not needed, and errStopped when it was stopped.
func (s *server) reviewOne(ctx context.Context, run *prRun, logf func(string, ...any)) error {
	p := run.p
	// The delivery may be old: redelivered, or overtaken by a later push. What
	// GitHub says now decides whether it is still worth a review, and which of
	// two reviews of one pull request to keep.
	now, err := s.gh.pull(ctx, p.repo, p.number)
	if err == nil && now.Head.SHA != p.head && now.State == "open" {
		// GitHub may announce a push a moment before its API shows it.
		if sleep(ctx, s.settle) != nil {
			return errStopped
		}
		now, err = s.gh.pull(ctx, p.repo, p.number)
	}
	switch {
	case ctx.Err() != nil:
		return errStopped
	case err != nil:
		return err
	case now.State != "open":
		logf("not reviewed: the pull request is %s", now.State)
		return nil
	case now.Head.SHA != p.head:
		logf("not reviewed: the pull request is at %s now", short(now.Head.SHA))
		return nil
	case now.Draft:
		logf("not reviewed: the pull request is a draft again")
		return nil
	}
	s.supersede(run)

	mark := s.marker(p)
	found, err := s.gh.hasComment(ctx, p.repo, p.number, mark)
	switch {
	case ctx.Err() != nil:
		return errStopped
	case err != nil:
		return err
	case found:
		logf("not reviewed: this commit has a review already")
		return nil
	}

	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return errStopped
	}
	if !s.begin(run) {
		return errStopped
	}
	diff, err := s.gh.diff(ctx, p.repo, p.base, p.head, s.maxDiff)
	switch {
	case ctx.Err() != nil:
		return errStopped
	case err != nil:
		return err
	case len(bytes.TrimSpace(diff)) == 0:
		logf("not reviewed: the diff is empty")
		return nil
	}
	res, err := s.rev.run(ctx, change{diff: diff, about: p.about(), text: p.text(), key: s.key(run)}, logf)
	switch {
	case errors.Is(err, errStopped) || ctx.Err() != nil:
		return errStopped
	case err != nil && res.resp != nil:
		return fmt.Errorf("%w (%s)", err, tokens(res.resp))
	case err != nil:
		return err
	}
	logf("reviewed in %s; %s", res.took, tokens(res.resp))

	shareURL := ""
	if s.share {
		if shareURL, err = share(ctx, s.rev.client, s.uhpBase, res.session); err != nil {
			logf("could not share the run: %v", err)
		}
	}
	if ctx.Err() != nil {
		return errStopped
	}
	// The comment is posted on a context of its own, so a stop cannot leave
	// it half sent: a POST is made, or it is not.
	post, done := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer done()
	link, err := s.gh.comment(post, p.repo, p.number, commentBody(mark, p.head, res, s.rev.harness, shareURL))
	if err != nil {
		return fmt.Errorf("%w. Redeliver the webhook to post it: the review is not run again", err)
	}
	logf("commented: %s", link)
	return nil
}

// supersede stops every other review of run's pull request, now that run's
// commit is known to be the pull request's head.
func (s *server) supersede(run *prRun) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, other := range s.runs[run.p.key()] {
		if other != run && other.p.head != run.p.head {
			s.stopLocked(other, "superseded by "+short(run.p.head))
		}
	}
}

// begin marks run's task as about to be sent, unless the server is closing,
// in which case a review that has not started does not start.
func (s *server) begin(run *prRun) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		s.stopLocked(run, "pr-reviewer was shutting down; redeliver the webhook to review it")
		return false
	}
	run.started = true
	return true
}

// stopAll stops every review of a pull request, and says how many there were.
func (s *server) stopAll(key, why string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, run := range s.runs[key] {
		s.stopLocked(run, why)
	}
	return len(s.runs[key])
}

// stopLocked stops a review, saying why. A review whose task is running is
// cancelled on the server by the reviewer. The caller holds mu.
func (s *server) stopLocked(run *prRun, why string) {
	if run.why == "" {
		run.why = why
	}
	run.stop()
}

// stopEverything stops every review, saying why: the second signal.
func (s *server) stopEverything(why string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, runs := range s.runs {
		for _, run := range runs {
			s.stopLocked(run, why)
		}
	}
}

// close stops taking reviews, stops the ones that have not started, and says
// how many are running.
func (s *server) close() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closing = true
	n := 0
	for _, runs := range s.runs {
		for _, run := range runs {
			if run.started {
				n++
			} else {
				s.stopLocked(run, "pr-reviewer was shutting down; redeliver the webhook to review it")
			}
		}
	}
	return n
}

// idle is closed when no review is running.
func (s *server) idle() <-chan struct{} {
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	return done
}

// wait waits for the reviews to end, for at most limit, or until a signal.
func (s *server) wait(sigs <-chan os.Signal, limit time.Duration) {
	t := time.NewTimer(limit)
	defer t.Stop()
	select {
	case <-s.idle():
	case <-sigs:
	case <-t.C:
	}
}

// key is the Idempotency-Key of a review: the delivery's own id, so that a
// redelivered webhook is the same task to the server and starts nothing new,
// beside the harness it runs on, so that two reviewers on one server that are
// sent the same delivery do not hand each other their reviews.
func (s *server) key(run *prRun) string {
	return "pr-reviewer/" + s.rev.harness.ID + "/" + run.delivery
}

// marker is the line that opens a review's comment and says which commit it
// reviewed. A later delivery for the same commit finds it and starts nothing.
//
// It carries a MAC keyed by the webhook's secret over the repository, the
// pull request and the commit, so only this program can write one: a comment
// anyone else writes with a marker in it, to keep a commit from being
// reviewed, does not match.
func (s *server) marker(p pull) string {
	mac := hmac.New(sha256.New, s.markerKey)
	fmt.Fprintf(mac, "%s\x00%d\x00%s", p.repo, p.number, p.head)
	return fmt.Sprintf("<!-- pr-reviewer %s %x -->", p.head, mac.Sum(nil)[:16])
}

// reply answers a delivery in plain text, which GitHub shows beside the
// delivery in the webhook's settings.
func reply(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	// #nosec G705 -- plain text with nosniff, which no browser renders as a page.
	_, _ = io.WriteString(w, printable(msg)+"\n")
}
