package service

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/internal/harness"
	"github.com/aenawi/uhp-go/uhp"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

// stoppableAdapter runs until it is told to stop, and records how it was told:
// its gentle stop (harness.Stopper, the SIGTERM a CLI saves its state on) or its
// cancel (the kill). A stopped run ends with onStop, the way a CLI that exits on
// the signal is reported. With ignore set a stop does nothing, as a CLI that
// will not exit does, and the run ends only when the test releases it.
type stoppableAdapter struct {
	echoAdapter

	onStop  harness.UpdateType
	ignore  bool
	prelude []harness.RunUpdate

	mu      sync.Mutex
	end     map[string]chan harness.UpdateType
	gentle  []string
	cancels []string
	started chan string
}

func newStoppableAdapter(onStop harness.UpdateType) *stoppableAdapter {
	return &stoppableAdapter{
		onStop: onStop, end: make(map[string]chan harness.UpdateType), started: make(chan string, 8),
	}
}

func (a *stoppableAdapter) Info() uhpgo.Harness {
	h := echoAdapter{}.Info()
	h.Capabilities = append(h.Capabilities, uhpgo.CapInputRequests)
	return h
}

func (a *stoppableAdapter) Run(ctx context.Context, req harness.RunRequest) (<-chan harness.RunUpdate, error) {
	end := make(chan harness.UpdateType, 4)
	a.mu.Lock()
	a.end[req.TaskID] = end
	a.mu.Unlock()
	ch := make(chan harness.RunUpdate)
	go func() {
		defer close(ch)
		send := func(u harness.RunUpdate) bool {
			select {
			case ch <- u:
				return true
			case <-ctx.Done():
				return false
			}
		}
		for _, u := range append([]harness.RunUpdate{{Type: harness.UpdateDelta, Delta: "Working on it."}}, a.prelude...) {
			if !send(u) {
				return
			}
		}
		a.started <- req.TaskID
		t := <-end
		u := harness.RunUpdate{Type: t}
		if t == harness.UpdateFailed {
			u.Err = errors.New("harness: claude: the run failed without reporting a reason")
		}
		send(u)
	}()
	return ch, nil
}

func (a *stoppableAdapter) finish(taskID string, t harness.UpdateType) {
	a.mu.Lock()
	end := a.end[taskID]
	a.mu.Unlock()
	end <- t
}

func (a *stoppableAdapter) Stop(_ context.Context, taskID string) error {
	a.mu.Lock()
	a.gentle = append(a.gentle, taskID)
	a.mu.Unlock()
	if !a.ignore {
		a.finish(taskID, a.onStop)
	}
	return nil
}

func (a *stoppableAdapter) Cancel(_ context.Context, taskID string) error {
	a.mu.Lock()
	a.cancels = append(a.cancels, taskID)
	a.mu.Unlock()
	if !a.ignore {
		a.finish(taskID, harness.UpdateCancelled)
	}
	return nil
}

func (a *stoppableAdapter) stops() (gentle, cancels []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.gentle...), append([]string(nil), a.cancels...)
}

// startRunning starts a task on the adapter and waits until it is running.
func startRunning(t *testing.T, svc *TaskService, a *stoppableAdapter) (string, *Run) {
	t.Helper()
	task, r, err := svc.StartTask(context.Background(),
		CreateTaskRequest{Input: jobRequest, InputItems: userItem(jobRequest), HarnessID: "chrn_echo"})
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	select {
	case <-a.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the run never started")
	}
	return task.ID, r
}

func drainWithin(t *testing.T, svc *TaskService, d time.Duration) (int, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return svc.Drain(ctx)
}

// Tasks §3.3, a shutdown that drains its running turns: the run is stopped
// gently — the signal a CLI saves its conversation on, not the kill — and
// settled failed with error.detail.reason "interrupted", on the stream as well
// as in the store, so the next process can resume it.
func TestDrainCutsShortARunningTaskAsInterrupted(t *testing.T) {
	root := t.TempDir()
	shared := newMemStore()
	a := newStoppableAdapter(harness.UpdateFailed)
	svc := NewTaskService(newRegistryWith(a), shared, testLogger(), WithWorkspace(root))
	id, r := startRunning(t, svc, a)

	interrupted, left := drainWithin(t, svc, 5*time.Second)
	if interrupted != 1 || left != 0 {
		t.Fatalf("Drain = %d interrupted, %d left; want 1, 0", interrupted, left)
	}
	gentle, cancels := a.stops()
	if len(gentle) != 1 || gentle[0] != id || len(cancels) != 0 {
		t.Errorf("stops: gentle %v, cancels %v; want the one gentle stop: a kill can lose the CLI's last steps",
			gentle, cancels)
	}

	got, err := svc.GetTask(context.Background(), id)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if !got.Interrupted() {
		t.Fatalf("task = %s %+v, want failed with reason interrupted", got.Status, got.Error)
	}
	if got.Error.Detail["workspace"] != uhp.WorkspaceKept || got.Error.Detail["effects_may_repeat"] != true {
		t.Errorf("error.detail = %v, want workspace kept and effects_may_repeat true", got.Error.Detail)
	}
	if !strings.Contains(got.Error.Message, "resume") {
		t.Errorf("error.message = %q; it should say how to carry the task on", got.Error.Message)
	}
	if got.Text() != "Working on it." {
		t.Errorf("text = %q; Lifecycle §3 keeps what was produced before the end", got.Text())
	}
	evs := collect(t, r)
	last := evs[len(evs)-1]
	if last.Type != "response.failed" || last.Response == nil || last.Response.Error == nil ||
		last.Response.Error.Detail["reason"] != uhp.ReasonInterrupted {
		t.Errorf("last event = %s %+v, want response.failed carrying the interrupted error", last.Type, last.Response)
	}
	sess, err := svc.GetSession(context.Background(), got.SessionID)
	if err != nil || sess.Status != string(uhp.StatusFailed) {
		t.Errorf("session status = %v (%v), want failed", sess, err)
	}

	// The next process carries it on.
	next := NewTaskService(newRegistryWith(newAskingAdapter(doneScript)), shared, testLogger(), WithWorkspace(root))
	resumed, _ := run(t, next, resumeReq(id, "carry on"))
	if resumed.Status != uhp.StatusCompleted {
		t.Fatalf("resume after the drain = %s %+v, want completed", resumed.Status, resumed.Error)
	}
}

// A CLI that handles the drain's SIGTERM by exiting 0 is read by the runner as a
// completion. That is truncated work, so it is reported interrupted, as a
// question's stop relabels it too: a run that really had finished costs one
// resume, where `completed` would have reported half a job as done.
func TestARunThatExitsCleanlyOnTheDrainsStopIsInterrupted(t *testing.T) {
	a := newStoppableAdapter(harness.UpdateCompleted)
	svc := NewTaskService(newRegistryWith(a), newMemStore(), testLogger())
	id, _ := startRunning(t, svc, a)
	if interrupted, left := drainWithin(t, svc, 5*time.Second); interrupted != 1 || left != 0 {
		t.Fatalf("Drain = %d, %d; want 1, 0", interrupted, left)
	}
	got, err := svc.GetTask(context.Background(), id)
	if err != nil || !got.Interrupted() {
		t.Fatalf("task = %s %+v (%v), want interrupted", got.Status, got.Error, err)
	}
}

// A request that was already past every check when the drain began still
// starts its run, and the run is cut short as it registers: nothing escapes
// the drain to run on unsupervised.
func TestARunStartedDuringTheDrainIsCutShortAtOnce(t *testing.T) {
	a := newStoppableAdapter(harness.UpdateFailed)
	svc := NewTaskService(newRegistryWith(a), newMemStore(), testLogger())
	if interrupted, left := drainWithin(t, svc, time.Second); interrupted != 0 || left != 0 {
		t.Fatalf("Drain of an idle service = %d, %d; want 0, 0", interrupted, left)
	}
	id, r := startRunning(t, svc, a)
	collect(t, r)
	got, err := svc.GetTask(context.Background(), id)
	if err != nil || !got.Interrupted() {
		t.Fatalf("a run started during the drain = %v (%v), want interrupted", got, err)
	}
	if gentle, _ := a.stops(); len(gentle) != 1 {
		t.Errorf("gentle stops = %v, want one", gentle)
	}
}

// A cancel somebody asked for outranks the drain, as it outranks a budget: the
// task is cancelled, not interrupted, and a client will not resume a stop it
// asked for.
func TestACancelDuringTheDrainOutranksIt(t *testing.T) {
	a := newStoppableAdapter(harness.UpdateFailed)
	a.ignore = true
	svc := NewTaskService(newRegistryWith(a), newMemStore(), testLogger())
	id, _ := startRunning(t, svc, a)

	done := make(chan [2]int, 1)
	go func() {
		i, l := drainWithin(t, svc, 5*time.Second)
		done <- [2]int{i, l}
	}()
	eventually(t, "the drain's gentle stop", func() bool { g, _ := a.stops(); return len(g) == 1 })
	if err := svc.CancelTask(context.Background(), id); err != nil {
		t.Fatalf("CancelTask: %v", err)
	}
	a.finish(id, harness.UpdateFailed)
	if got := <-done; got != [2]int{1, 0} {
		t.Errorf("Drain = %v, want [1 0]", got)
	}
	got, err := svc.GetTask(context.Background(), id)
	if err != nil || got.Status != uhp.StatusCancelled {
		t.Fatalf("task = %v (%v), want cancelled", got, err)
	}
}

// A question already ending the turn is what the turn ends on: the drain finds
// the run being stopped for it and leaves it be.
func TestADrainLeavesATurnEndingOnAQuestionToTheQuestion(t *testing.T) {
	a := newStoppableAdapter(harness.UpdateCancelled)
	a.ignore = true
	a.prelude = []harness.RunUpdate{askCall("toolu_1", confirmArgs), accepted("toolu_1")}
	svc := NewTaskService(newRegistryWith(a), newMemStore(), testLogger(), WithAskTool(testAskTool))
	id, _ := startRunning(t, svc, a)
	eventually(t, "the question's gentle stop", func() bool { g, _ := a.stops(); return len(g) == 1 })

	done := make(chan struct{})
	go func() {
		defer close(done)
		drainWithin(t, svc, 5*time.Second)
	}()
	a.finish(id, harness.UpdateCancelled)
	<-done
	got, err := svc.GetTask(context.Background(), id)
	if err != nil || got.Status != uhp.StatusIncomplete || got.InputRequest() == nil {
		t.Fatalf("task = %v (%v), want incomplete on its question", got, err)
	}
	if g, _ := a.stops(); len(g) != 1 {
		t.Errorf("gentle stops = %v; the drain stopped a run already stopping", g)
	}
}

// A run that will not stop is not waited on past the caller's deadline; Drain
// says how many are still going, for the next process to settle at boot.
func TestADrainThatRunsOutOfTimeSaysWhatIsLeft(t *testing.T) {
	a := newStoppableAdapter(harness.UpdateFailed)
	a.ignore = true
	svc := NewTaskService(newRegistryWith(a), newMemStore(), testLogger())
	id, r := startRunning(t, svc, a)
	t.Cleanup(func() {
		a.finish(id, harness.UpdateFailed)
		_ = r.Wait(context.Background())
	})
	if interrupted, left := drainWithin(t, svc, 100*time.Millisecond); interrupted != 1 || left != 1 {
		t.Fatalf("Drain = %d interrupted, %d left; want 1, 1", interrupted, left)
	}
}

// The ranking of the stops in one table: a cancel outranks every stop of this
// server's own, a shutdown is the one that is `failed`, and a budget or a
// question is `incomplete`.
func TestStoppedByRanksTheStops(t *testing.T) {
	for _, c := range []struct {
		budgetStop  string
		cancelAsked bool
		want        uhp.ResponseStatus
	}{
		{"", false, ""},
		{"", true, ""},
		{reasonTimeout, false, uhp.StatusIncomplete},
		{uhp.ReasonInputRequired, false, uhp.StatusIncomplete},
		{uhp.ReasonInterrupted, false, uhp.StatusFailed},
		{uhp.ReasonInterrupted, true, uhp.StatusCancelled},
		{reasonTimeout, true, uhp.StatusCancelled},
	} {
		if got := stoppedBy(c.budgetStop, c.cancelAsked); got != c.want {
			t.Errorf("stoppedBy(%q, %v) = %q, want %q", c.budgetStop, c.cancelAsked, got, c.want)
		}
	}
}

// endsAtOnce is a harness whose every run ends the moment it starts, as a CLI
// does that a process manager sent the same SIGTERM it sent uhpd: failed for
// one that exits 143, completed for one that handles the signal and exits 0.
type endsAtOnce struct {
	echoAdapter
	ending harness.UpdateType
}

func (a endsAtOnce) Run(context.Context, harness.RunRequest) (<-chan harness.RunUpdate, error) {
	ch := make(chan harness.RunUpdate, 1)
	u := harness.RunUpdate{Type: a.ending}
	if a.ending == harness.UpdateFailed {
		u.Err = errors.New("harness: pi exited: exit status 143")
	}
	ch <- u
	close(ch)
	return ch, nil
}

// A run whose harness ended as the drain began is reported interrupted, though
// its ending and the drain's signal were both waiting and the supervisor's
// select picks between them at random. Thirty runs make a supervisor that
// believed whichever came first fail this nearly every time.
func TestARunThatEndsAsTheDrainBeginsIsInterrupted(t *testing.T) {
	for _, ending := range []harness.UpdateType{harness.UpdateFailed, harness.UpdateCompleted} {
		svc := NewTaskService(newRegistryWith(endsAtOnce{ending: ending}), newMemStore(), testLogger(),
			WithMaxConcurrentRuns(64))
		drainWithin(t, svc, time.Second)
		for i := range 30 {
			task, r, err := svc.StartTask(context.Background(), CreateTaskRequest{Input: "job", HarnessID: "chrn_echo"})
			if err != nil {
				t.Fatalf("%s: StartTask %d: %v", ending, i, err)
			}
			collect(t, r)
			got, err := svc.GetTask(context.Background(), task.ID)
			if err != nil || !got.Interrupted() {
				t.Fatalf("%s: run %d = %s %+v (%v), want interrupted", ending, i, got.Status, got.Error, err)
			}
		}
	}
}

// slowStart is a harness whose start takes a while — a CLI being forked — and
// whose run then lasts until it is stopped.
type slowStart struct {
	echoAdapter
	entered, proceed chan struct{}
	once             sync.Once

	mu   sync.Mutex
	stop map[string]context.CancelFunc
}

func newSlowStart() *slowStart {
	return &slowStart{entered: make(chan struct{}), proceed: make(chan struct{}), stop: map[string]context.CancelFunc{}}
}

func (a *slowStart) Run(ctx context.Context, req harness.RunRequest) (<-chan harness.RunUpdate, error) {
	a.once.Do(func() { close(a.entered) })
	<-a.proceed
	runCtx, cancel := context.WithCancel(ctx)
	a.mu.Lock()
	a.stop[req.TaskID] = cancel
	a.mu.Unlock()
	ch := make(chan harness.RunUpdate, 1)
	go func() {
		defer close(ch)
		<-runCtx.Done()
		ch <- harness.RunUpdate{Type: harness.UpdateCancelled}
	}()
	return ch, nil
}

func (a *slowStart) Cancel(_ context.Context, taskID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c, ok := a.stop[taskID]; ok {
		c()
	}
	return nil
}

// A run still being started when the drain looks — its request holds a run
// slot, and its CLI is not forked yet — is waited for: it is cut short as it
// registers, and Drain returns once it has ended. Returning before it would let
// uhpd exit with that CLI still starting, unsupervised.
func TestDrainWaitsForARunStillStarting(t *testing.T) {
	a := newSlowStart()
	svc := NewTaskService(newRegistryWith(a), newMemStore(), testLogger())
	started := make(chan string, 1)
	go func() {
		task, _, err := svc.StartTask(context.Background(), CreateTaskRequest{Input: "job", HarnessID: "chrn_echo"})
		if err != nil {
			t.Errorf("StartTask: %v", err)
			started <- ""
			return
		}
		started <- task.ID
	}()
	<-a.entered

	drained := make(chan [2]int, 1)
	go func() {
		i, l := drainWithin(t, svc, 5*time.Second)
		drained <- [2]int{i, l}
	}()
	select {
	case got := <-drained:
		t.Fatalf("Drain returned %v while a run was still starting", got)
	case <-time.After(50 * time.Millisecond):
	}
	close(a.proceed)
	if got := <-drained; got != [2]int{1, 0} {
		t.Errorf("Drain = %v, want [1 0]", got)
	}
	id := <-started
	got, err := svc.GetTask(context.Background(), id)
	if err != nil || !got.Interrupted() {
		t.Fatalf("the run started during the drain = %v (%v), want interrupted", got, err)
	}
}

// A start that outlasts the drain's deadline is counted as left, not dropped.
func TestADrainThatRunsOutOfTimeCountsAStartAsLeft(t *testing.T) {
	a := newSlowStart()
	svc := NewTaskService(newRegistryWith(a), newMemStore(), testLogger())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, r, err := svc.StartTask(context.Background(), CreateTaskRequest{Input: "job", HarnessID: "chrn_echo"})
		if err == nil {
			collect(t, r)
		}
	}()
	<-a.entered
	t.Cleanup(func() {
		close(a.proceed)
		<-done
	})
	if interrupted, left := drainWithin(t, svc, 50*time.Millisecond); interrupted != 0 || left != 1 {
		t.Fatalf("Drain = %d, %d; want 0 interrupted and the start left", interrupted, left)
	}
}
