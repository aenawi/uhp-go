package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/aenawi/uhp-go/internal/domain"
	"github.com/aenawi/uhp-go/uhp"
)

// interruptedMessage is the error message of a turn this server cut short. It
// says what happened and what to do about it, which is what Errors §1 asks a
// message to be, and it names no path or host.
//
// "Stopped or restarted" because the message is written at two moments: by a
// process draining its runs as it shuts down, which cannot know whether it will
// be started again, and by the next process at boot, for the runs a crash left.
const interruptedMessage = "This task stopped before it finished because the server running it " +
	"stopped or restarted. Send a resume item chained on this response to carry it on, or a new " +
	"task with previous_response_id to continue the session."

// SettleInterrupted ends every task a previous process left in_progress, and
// reports how many it ended.
//
// A run lives in the process that started it: the supervisor, the harness
// subprocess and the event log are all memory. When that process stops — a
// crash, a deploy, a signal — every task it was running stays in_progress in
// the store, with nothing left that will ever settle it. Before this, such a
// task read as running for ever, and a cancel sent to it was answered by
// settling it `cancelled`, which told the client it had asked for a stop it
// never asked for.
//
// Lifecycle §3 (2026-10-19) names the answer: a turn the server itself cut
// short is reported `failed`, with `error.detail.reason: "interrupted"`
// ([uhp.InterruptedDetail]). Not `incomplete`, which means a budget or a
// question stopped the work, and not `cancelled`, which means someone asked.
// Tasks §3.3 adds what the cut left behind, which a client deciding whether to
// carry on — with a `resume` item, see resume.go — needs exactly:
//
//   - workspace: `kept` when the session's working directory is still on disk,
//     which it is unless something removed it, because UHP_WORKSPACE is a
//     directory the operator owns and nothing here deletes a live session's;
//     `lost` when it is gone. Absent without a workspace root, because then
//     there is no per-session directory to describe.
//   - effects_may_repeat: always true. Nothing records whether a tool call was
//     in flight at the cut, and §3.3 makes true the answer unless a server
//     knows otherwise.
//
// A task the client asked not to keep (`store: false`) is deleted instead of
// settled. Its record existed only for the run, and the one delivery it was
// owed — the POST's answer or the stream's terminal event — went with the
// process; keeping it now would make the first read of it the first time it
// was retained.
//
// # One process per database
//
// This runs at boot, before anything is served, and treats every in_progress
// row as orphaned. That is right only if no other process is running tasks
// against the same store — which this server already assumes everywhere
// else: session_busy, idempotency keys, event replay and cancellation all
// live in one process's memory, and Cancel already settles a task it finds no
// run for. Two uhpd processes sharing one SQLite file are not a supported
// deployment, and this is one more thing that would go wrong if they were.
func (s *TaskService) SettleInterrupted(ctx context.Context) (int, error) {
	tasks, err := s.store.ListUnfinishedTasks(ctx)
	if err != nil {
		return 0, fmt.Errorf("%w: list unfinished tasks: %w", ErrStorage, err)
	}
	settled := 0
	for _, task := range tasks {
		// A task this process is running is not orphaned. At boot there are
		// none; the check keeps the method honest if it is ever called later.
		if _, running := s.runs.get(task.ID); running {
			continue
		}
		if !task.Store {
			if _, err := s.store.DeleteTask(ctx, task.ID); err != nil {
				return settled, fmt.Errorf("%w: drop interrupted unstored task %s: %w", ErrStorage, task.ID, err)
			}
			settled++
			continue
		}
		task.Status = uhp.StatusFailed
		task.IncompleteDetails = nil
		task.Error = s.interruptedError(task)
		task.UpdatedAt = time.Now().UTC()
		if err := s.store.UpdateTask(ctx, task); err != nil {
			return settled, fmt.Errorf("%w: settle interrupted task %s: %w", ErrStorage, task.ID, err)
		}
		s.markSessionStatus(ctx, task.SessionID, task.Status, task.ID)
		settled++
	}
	return settled, nil
}

// interruptedError is the error a turn this server cut short is reported with:
// harness_error, because the protocol has no code of its own for it, told apart
// from a harness that failed by its detail's reason (Tasks §3.3).
func (s *TaskService) interruptedError(task *domain.Task) *uhp.Error {
	return &uhp.Error{
		Type:    uhp.ErrorTypeHarness,
		Code:    uhp.CodeHarnessError,
		Message: interruptedMessage,
		Detail:  s.interruptedDetail(task).Map(),
	}
}

// interruptedDetail says what the cut left of a task's working directory.
func (s *TaskService) interruptedDetail(task *domain.Task) uhp.InterruptedDetail {
	repeat := true
	d := uhp.InterruptedDetail{Reason: uhp.ReasonInterrupted, EffectsMayRepeat: &repeat}
	dir, err := s.workspace.sessionPath(task.SessionID)
	if err != nil || dir == "" {
		return d
	}
	if _, err := os.Stat(dir); err == nil {
		d.Workspace = uhp.WorkspaceKept
	} else if errors.Is(err, fs.ErrNotExist) {
		d.Workspace = uhp.WorkspaceLost
	}
	// Any other error leaves Workspace unsaid: a directory this process cannot
	// stat is one it cannot vouch for in either direction.
	return d
}
