package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// readDiff is the diff to review: what git says the branch changes since it
// left base, when base is set, and otherwise whatever arrives on stdin. It
// refuses a diff over limit bytes rather than cut one short, because a review
// of part of a change reads like a review of all of it.
func readDiff(ctx context.Context, stdin io.Reader, base string, limit int64) ([]byte, error) {
	if base != "" {
		return gitDiff(ctx, base, limit)
	}
	if f, ok := stdin.(*os.File); ok {
		if st, err := f.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
			return nil, errors.New("pipe a diff in (git diff main | pr-reviewer review --harness …), " +
				"or name a --base to have git make one")
		}
	}
	data, err := io.ReadAll(io.LimitReader(stdin, limit+1))
	if err != nil {
		return nil, fmt.Errorf("reading the diff: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, tooLarge(limit)
	}
	return data, nil
}

func tooLarge(limit int64) error {
	return fmt.Errorf("the diff is over %s, the most --max-diff lets through; review a smaller change, or raise it", size(limit))
}

// gitDiff runs git for the diff of everything the working tree changes since
// it left base: committed or not, against the commit where the branch and
// base last met. Comparing with base itself would show every change base has
// had since then as one this branch undoes.
func gitDiff(ctx context.Context, base string, limit int64) ([]byte, error) {
	cmd, err := gitDiffCommand(ctx, base)
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &limitedWriter{w: &stderr, n: 4 << 10}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("running git: %w", err)
	}
	data, readErr := io.ReadAll(io.LimitReader(out, limit+1))
	over := int64(len(data)) > limit
	if over {
		_ = cmd.Process.Kill() // the rest is not wanted, and git would block writing it
	}
	waitErr := cmd.Wait()
	switch {
	case over:
		return nil, tooLarge(limit)
	case readErr != nil:
		return nil, fmt.Errorf("reading git's output: %w", readErr)
	case waitErr != nil:
		msg := strings.TrimSpace(printable(stderr.String()))
		if msg == "" {
			msg = waitErr.Error()
		}
		return nil, fmt.Errorf("git diff --merge-base %s: %s", base, msg)
	}
	return data, nil
}

// gitDiffCommand is the one git command pr-reviewer runs. Its program and
// flags are fixed, and base is the only argument that varies. A base that
// starts with "-" would be read as an option, so it is refused, and the "--"
// after it means git takes it as a revision and never as a path.
//
//   - --merge-base compares with where the branch left base (git 2.30).
//   - --no-color, --no-ext-diff and --no-textconv keep out what a user's own
//     settings would otherwise put in: colour codes, an external diff
//     program, and text conversions.
//   - --no-relative keeps paths relative to the top of the repository when
//     diff.relative is set, so the file names in a review match the diff.
func gitDiffCommand(ctx context.Context, base string) (*exec.Cmd, error) {
	switch {
	case strings.HasPrefix(base, "-"):
		return nil, fmt.Errorf("--base %q looks like an option; name a branch, a tag or a commit", base)
	case strings.ContainsAny(base, "\x00\n\r"):
		return nil, errors.New("--base names no revision")
	}
	// #nosec G204 -- a fixed program and fixed flags; base is checked above not
	// to be an option, and the "--" after it ends the revisions.
	return exec.CommandContext(ctx, "git", "diff", "--no-color", "--no-ext-diff", "--no-textconv",
		"--no-relative", "--merge-base", base, "--"), nil
}

// limitedWriter keeps the first n bytes written to it, and accepts the rest
// without keeping it, so a command that writes a lot to stderr never blocks.
type limitedWriter struct {
	w io.Writer
	n int64
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.n > 0 {
		keep := p
		if int64(len(keep)) > l.n {
			keep = keep[:l.n]
		}
		k, err := l.w.Write(keep)
		l.n -= int64(k)
		if err != nil {
			return k, err
		}
	}
	return len(p), nil
}
