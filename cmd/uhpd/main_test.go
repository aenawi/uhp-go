package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/internal/askuser"
	"github.com/aenawi/uhp-go/internal/domain"
	"github.com/aenawi/uhp-go/internal/harness"
	"github.com/aenawi/uhp-go/internal/service"
	"github.com/aenawi/uhp-go/internal/store"
	"github.com/aenawi/uhp-go/uhp"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

// capture returns a logger and the lines it wrote, decoded.
func capture() (*slog.Logger, func(t *testing.T) []map[string]any) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	return log, func(t *testing.T) []map[string]any {
		t.Helper()
		var out []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			if line == "" {
				continue
			}
			var rec map[string]any
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatalf("log line is not JSON: %q", line)
			}
			out = append(out, rec)
		}
		return out
	}
}

func seedShare(t *testing.T, s service.Store, sessionID, shareID string) {
	t.Helper()
	ctx := context.Background()
	sess := &domain.Session{Session: uhp.Session{
		ID: sessionID, Object: "session", HarnessID: "chrn_echo", CreatedAt: 1,
	}}
	if err := s.CreateSession(ctx, sess); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, _, err := s.CreateShare(ctx, &domain.Share{ID: shareID, SessionID: sessionID, CreatedAt: 1}); err != nil {
		t.Fatalf("create share: %v", err)
	}
}

// The line #68 is about: a server started without UHP_SESSION_SHARING that is
// still holding shares says so, because turning the capability off suspends
// them rather than revoking them.
func TestSuspendedSharesAreReportedAtStartup(t *testing.T) {
	s := store.NewMemoryStore()
	seedShare(t, s, "sess_a", "shr_a")
	seedShare(t, s, "sess_b", "shr_b")

	log, lines := capture()
	warnSuspendedShares(context.Background(), s, log)

	recs := lines(t)
	if len(recs) != 1 {
		t.Fatalf("wrote %d lines, want one: %v", len(recs), recs)
	}
	rec := recs[0]
	if rec["level"] != "WARN" {
		t.Errorf("level = %v, want WARN", rec["level"])
	}
	if n, _ := rec["shares"].(float64); n != 2 {
		t.Errorf("shares = %v, want 2", rec["shares"])
	}
	msg, _ := rec["msg"].(string)
	// The distinction the message exists to draw. An operator who reads this
	// and hears "revoked" has been told the opposite of what happened.
	if !strings.Contains(msg, "suspended") || !strings.Contains(msg, "not revoked") {
		t.Errorf("msg does not say the shares are suspended rather than revoked: %q", msg)
	}
	if hint, _ := rec["hint"].(string); !strings.Contains(hint, "UHP_SESSION_SHARING") {
		t.Errorf("hint does not name the way back to revoking them: %q", rec["hint"])
	}
}

// Silence when there is nothing suspended, which is nearly every deployment.
// A line on every start is a line nobody reads on the start that mattered.
func TestNoSuspendedSharesIsSilent(t *testing.T) {
	log, lines := capture()
	warnSuspendedShares(context.Background(), store.NewMemoryStore(), log)
	if recs := lines(t); len(recs) != 0 {
		t.Fatalf("a store with no shares logged %v", recs)
	}
}

// failingShares is a store whose count cannot be read. The embedded interface
// is nil: nothing else is called on this path, and a method that is would
// panic here rather than quietly do something.
type failingShares struct{ service.Store }

func (failingShares) CountShares(context.Context) (int, error) {
	return 0, errors.New("disk went away")
}

// A store that will not answer is a warning, not an exit. This is a courtesy
// about state the server does not serve; refusing to start over it would make
// a read that nothing depends on into a boot dependency.
func TestAnUnreadableShareCountIsNotFatal(t *testing.T) {
	log, lines := capture()
	warnSuspendedShares(context.Background(), failingShares{}, log)

	recs := lines(t)
	if len(recs) != 1 || recs[0]["level"] != "WARN" {
		t.Fatalf("an unreadable count logged %v", recs)
	}
	if msg, _ := recs[0]["error"].(string); !strings.Contains(msg, "disk went away") {
		t.Errorf("the failure is not in the line: %v", recs[0])
	}
}

// `uhpd ask-user-mcp` is the question tool a harness CLI starts (Tasks §3.2):
// MCP on stdin and stdout, and nothing else on stdout. Any other first argument
// is not it, and uhpd goes on to serve HTTP.
func TestUhpdServesTheQuestionToolWhenAskedTo(t *testing.T) {
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n")
	var out, errs bytes.Buffer
	handled, code := serveAskUser([]string{askuser.ServeArg}, in, &out, &errs)
	if !handled || code != 0 {
		t.Fatalf("handled=%v code=%d stderr=%q", handled, code, errs.String())
	}
	var resp struct {
		Result struct {
			Tools []struct{ Name string } `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil || len(resp.Result.Tools) != 1 ||
		resp.Result.Tools[0].Name != askuser.ToolName {
		t.Fatalf("stdout = %q (%v); want one MCP response listing ask_user", out.String(), err)
	}

	for _, args := range [][]string{nil, {"--help"}, {"ask-user"}} {
		if handled, _ := serveAskUser(args, strings.NewReader(""), &out, &errs); handled {
			t.Errorf("serveAskUser(%v) took over", args)
		}
	}
}

// untilStopped is a harness whose run lasts until it is stopped, as a long job
// does when the process supervising it is told to shut down.
type untilStopped struct {
	mu      sync.Mutex
	stop    map[string]context.CancelFunc
	started chan struct{}
}

func (a *untilStopped) Info() uhpgo.Harness {
	return uhpgo.Harness{
		Harness:      uhp.Harness{ID: "chrn_long", Base: "long", Object: "harness", Name: "Long"},
		Capabilities: []uhpgo.Capability{uhpgo.CapSessions, uhpgo.CapCancellation},
		Status:       uhpgo.HarnessReady,
	}
}

func (a *untilStopped) HealthCheck(context.Context) error { return nil }

func (a *untilStopped) Run(ctx context.Context, req harness.RunRequest) (<-chan harness.RunUpdate, error) {
	runCtx, cancel := context.WithCancel(ctx)
	a.mu.Lock()
	a.stop[req.TaskID] = cancel
	a.mu.Unlock()
	ch := make(chan harness.RunUpdate, 1)
	go func() {
		defer close(ch)
		close(a.started)
		<-runCtx.Done()
		ch <- harness.RunUpdate{Type: harness.UpdateCancelled}
	}()
	return ch, nil
}

func (a *untilStopped) Cancel(_ context.Context, taskID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c, ok := a.stop[taskID]; ok {
		c()
	}
	return nil
}

// httpStopped is an HTTP server's shutdown that has already finished.
func httpStopped() <-chan error {
	done := make(chan error, 1)
	done <- nil
	return done
}

// A stopping uhpd cuts its running tasks short and says so, once, at WARN: an
// operator reading the log after a deploy is looking for that line. Nothing is
// said when nothing was running.
func TestStoppingCutsRunningTasksShortAndSaysSo(t *testing.T) {
	log, lines := capture()
	idle := service.NewTaskService(harness.NewRegistry(), store.NewMemoryStore(), log)
	drainRuns(context.Background(), idle, httpStopped(), log)
	if got := lines(t); len(got) != 0 {
		t.Fatalf("an idle drain logged %v", got)
	}

	a := &untilStopped{stop: make(map[string]context.CancelFunc), started: make(chan struct{})}
	reg := harness.NewRegistry()
	reg.Register(a)
	s := store.NewMemoryStore()
	tasks := service.NewTaskService(reg, s, log)
	task, _, err := tasks.StartTask(context.Background(), service.CreateTaskRequest{Input: "a long job", HarnessID: "chrn_long"})
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	<-a.started
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	drainRuns(ctx, tasks, httpStopped(), log)

	var warned bool
	for _, rec := range lines(t) {
		if rec["level"] == "WARN" && strings.Contains(rec["msg"].(string), "can be resumed") && rec["count"] == float64(1) {
			warned = true
		}
	}
	if !warned {
		t.Errorf("no WARN line counting the cut task: %v", lines(t))
	}
	got, err := tasks.GetTask(context.Background(), task.ID)
	if err != nil || got.Status != uhp.StatusFailed || got.Error == nil || got.Error.Detail["reason"] != uhp.ReasonInterrupted {
		t.Errorf("the task reads %v (%v), want failed and interrupted", got, err)
	}
}
