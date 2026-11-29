package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestGitDiffCommandIsFixed(t *testing.T) {
	t.Parallel()
	cmd, err := gitDiffCommand(context.Background(), "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"git", "diff", "--no-color", "--no-ext-diff", "--no-textconv", "--no-relative",
		"--merge-base", "origin/main", "--"}
	if !slices.Equal(cmd.Args, want) {
		t.Errorf("args %q\nwant %q", cmd.Args, want)
	}
	for _, base := range []string{"--output=/tmp/x", "-p", "main\n--output=x", "a\x00b"} {
		if _, err := gitDiffCommand(context.Background(), base); err == nil {
			t.Errorf("--base %q was accepted", base)
		}
	}
}

// gitDiff against a real repository: a branch that left main, main moving on
// after it, and work not yet committed. The diff is what the branch changes,
// committed or not, and none of what main did since.
//
// Not parallel: it moves into the repository, because gitDiff runs git where
// pr-reviewer runs.
func TestGitDiffSeesWhatTheBranchChanges(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// No configuration but this test's, so that nothing a person has set
	// changes what git writes, signs or prints.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "Test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "Test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.com")
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	git("init", "-q", "-b", "main")
	// Before anything is committed: this must be the test's own repository,
	// and never one that git found by climbing out of it.
	if top := git("rev-parse", "--show-toplevel"); top != dir {
		t.Fatalf("git sees the repository at %s, not at %s; stopping before it writes there", top, dir)
	}
	write("upload.go", "package upload\n\nconst tries = 1\n")
	git("add", ".")
	git("commit", "-q", "-m", "first")
	git("switch", "-q", "-c", "retry-upload")
	write("upload.go", "package upload\n\nconst tries = 3\n")
	git("commit", "-q", "-am", "retry")
	git("switch", "-q", "main")
	write("main-only.go", "package upload\n\nconst later = true\n")
	git("add", ".")
	git("commit", "-q", "-m", "main moves on")
	git("switch", "-q", "retry-upload")
	write("notes.md", "uncommitted work\n")
	git("add", "notes.md")

	t.Chdir(dir)
	diff, err := gitDiff(context.Background(), "main", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	got := string(diff)
	for _, part := range []string{"-const tries = 1", "+const tries = 3", "+uncommitted work"} {
		if !strings.Contains(got, part) {
			t.Errorf("the diff lacks %q:\n%s", part, got)
		}
	}
	if strings.Contains(got, "main-only.go") {
		t.Errorf("the diff carries what main did after the branch left it:\n%s", got)
	}
	if strings.Contains(got, "\x1b[") {
		t.Errorf("the diff carries colour codes")
	}

	if _, err := gitDiff(context.Background(), "main", 10); err == nil || !strings.Contains(err.Error(), "over 10 bytes") {
		t.Errorf("a diff over the limit: %v", err)
	}
	if _, err := gitDiff(context.Background(), "no-such-branch", 1<<20); err == nil || !strings.Contains(err.Error(), "no-such-branch") {
		t.Errorf("an unknown base: %v", err)
	}
}
