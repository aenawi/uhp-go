package service

import (
	"context"
	"errors"
	"time"
)

// errInterrupted is the failure a run is relabelled with when this server cut it
// short to shut down. applyUpdate turns it into the interrupted error a client
// reads (Tasks §3.3); it never reaches a client as itself.
var errInterrupted = errors.New("service: the server cut this run short")

// Drain cuts short every run this process has, so that the process can exit
// without leaving one behind (Tasks §3.3, a shutdown that drains its running
// turns): each run is stopped gently and settled `failed`, with
// `error.detail.reason: "interrupted"`, which a client can carry on with a
// `resume` item once the server is back. It reports how many runs it cut short
// and how many were still going when ctx ended.
//
// A run lives in the process that started it — its supervisor, its event log
// and the pipes to its harness all do — so a process that exits with runs in
// flight cannot finish them. Before this one drained them, those runs were
// left to the next process to find at boot (SettleInterrupted), and their
// CLIs, each in a process group of its own, were left running unsupervised
// until they next wrote to a pipe nobody read: an agent still at work in a
// directory a resumed turn was about to use, and a Claude Code that died on
// that write without saving its last steps, so the resume found less of the
// conversation than there had been. The gentle stop is SIGTERM, which a CLI
// handles by saving its state; the kill follows only if it does not exit.
//
// Drain does not stop the HTTP server, and does not need it stopped first. A
// request still starting a task when the drain begins starts it, and the run
// is cut short as it registers (supervisor.add). Drain waits for such a run
// too: a run being started holds a run slot from the moment its request takes
// one, so Drain returns only once no slot is held — every run registered,
// stopped and settled, and every start either registered or given up. It may
// be called again, and the caller does call it again once the HTTP server has
// finished its requests, when nothing is left that could start one. What
// bounds the waiting is the caller's ctx: a run that outlasts it is settled by
// the next process at boot, as before.
func (s *TaskService) Drain(ctx context.Context) (interrupted, left int) {
	s.runs.interruptAll()
	for {
		runs, live, drained := s.runs.running()
		if live == 0 {
			return drained, 0
		}
		if len(runs) == 0 {
			// Only starts are left. Each registers, and is cut short as it
			// does, or fails and gives its slot back, so look again shortly.
			if pauseFor(ctx, drainPoll) != nil {
				_, live, drained := s.runs.running()
				return drained, live
			}
			continue
		}
		for _, r := range runs {
			if err := r.Wait(ctx); err != nil {
				_, live, drained := s.runs.running()
				return drained, live
			}
		}
	}
}

// drainPoll is how often Drain looks again while a run is still starting.
const drainPoll = 10 * time.Millisecond

// pauseFor sleeps for d, or until ctx is done, which it reports.
func pauseFor(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
