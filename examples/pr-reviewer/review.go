package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/aenawi/uhp-go/uhp"
)

// reviewText is what a review task asks, beside the diff.
const reviewText = "Review the change in " + diffFile + "."

func runReview(args []string, env func(string) string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := newFlags("review", `pr-reviewer review has an agent review a diff, and prints the review as Markdown.

  git diff main | pr-reviewer review --harness claude-code
  pr-reviewer review --harness claude-code --base origin/main

The review goes to stdout and everything else to stderr, so the review can be
saved or posted as it is.`, stderr)
	var o options
	o.register(fs)
	base := fs.String("base", "", "have git diff what this branch changes since it left this `revision`, instead of reading a diff on stdin")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	logf := logger(stderr, "")
	err := o.check()
	if err == nil && fs.NArg() > 0 {
		err = fmt.Errorf("unexpected argument %q; the diff comes on stdin, or from git with --base", fs.Arg(0))
	}
	if err != nil {
		logf("%v", err)
		return exitSetup
	}

	ctx, unhook := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer unhook()
	diff, err := readDiff(ctx, stdin, *base, o.maxDiff)
	if err == nil && len(bytes.TrimSpace(diff)) == 0 {
		err = errors.New("the diff is empty: there is nothing to review")
	}
	if err != nil {
		logf("%v", err)
		return exitSetup
	}

	cl, baseURL := client(env)
	caps, err := discover(ctx, cl, baseURL, o.needs()...)
	if err != nil {
		logf("%v", err)
		return exitSetup
	}
	h, made, err := ensureHarness(ctx, cl, caps, o.harness, o.unlocked)
	if err != nil {
		logf("%v", err)
		return exitSetup
	}
	verb := "found"
	if made {
		verb = "created"
	}
	logf("harness %q (%s): %s", h.Name, h.ID, verb)
	if instructionOnly[h.Base] {
		logf("warning: %s cannot block tools, so the agent is only told not to run commands or edit files", h.Base)
	}
	warnAbout(caps, logf)

	// From here, the first Ctrl-C stops the review on the server, and the
	// second ends the process, as it would anyway.
	go func() {
		<-ctx.Done()
		unhook()
	}()
	logf("reviewing %s. Ctrl-C stops it.", size(int64(len(diff))))
	r := o.reviewer(cl, h, caps)
	res, err := r.run(ctx, change{diff: diff, text: reviewText, key: newKey()}, logf)
	switch {
	case errors.Is(err, errStopped):
		logf("stopped.")
		return exitProblems
	case err != nil && res.resp == nil:
		logf("%v", err) // no task ran: the server refused it, or the diff never got there
		return exitSetup
	case err != nil:
		logf("%v", err)
		logf("%s", tokens(res.resp))
		return exitProblems
	}

	shareURL := ""
	if o.share {
		shareURL, err = share(ctx, cl, baseURL, res.session)
		if err != nil {
			logf("could not share the run: %v", err)
		}
	}
	fmt.Fprint(stdout, reviewMarkdown(res, h, shareURL))
	logf("reviewed in %s (%s); %s", res.took, res.resp.ID, tokens(res.resp))
	return exitDone
}

// share publishes a read-only view of a review's session and returns its
// link. A server that has not been told the address it is reached on sends a
// link relative to its base URL, which is joined onto $UHP_BASE_URL, path
// prefix and all, the way the uhp client joins every endpoint.
func share(ctx context.Context, c *uhp.Client, baseURL, session string) (string, error) {
	if session == "" {
		return "", errors.New("the server did not say which session the review ran in")
	}
	sh, err := c.ShareSession(ctx, session)
	if err != nil {
		return "", err
	}
	link, err := url.Parse(sh.URL)
	if err != nil || sh.URL == "" {
		return "", fmt.Errorf("the server sent a share link that is not a URL: %q", sh.URL)
	}
	if link.IsAbs() {
		return link.String(), nil
	}
	return strings.TrimSuffix(baseURL, "/") + "/" + strings.TrimPrefix(sh.URL, "/"), nil
}
