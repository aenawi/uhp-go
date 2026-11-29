package main

import (
	"bytes"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	// No test may let git find this repository. A hook that runs the tests
	// from a linked worktree exports GIT_DIR, and git in a temporary
	// directory would then act on the real repository instead.
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "GIT_") {
			_ = os.Unsetenv(name)
		}
	}
	retryBase, pollEvery = time.Millisecond, 5*time.Millisecond
	os.Exit(m.Run())
}

// syncBuffer is a buffer several goroutines may write to at once.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// eventually waits up to five seconds for ok, and fails the test with what
// otherwise.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("waited five seconds for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// sampleDiff is testdata/sample.diff: a change to review, with problems in it.
func sampleDiff(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("testdata/sample.diff")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// runCmd runs the command against a fake server, with stdin, and returns its
// exit status, stdout and stderr.
func runCmd(t *testing.T, f *fakeUHP, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(args, f.env, strings.NewReader(stdin), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}
