# ADR-0013: A stop drains its running turns, and a resume carries a cut turn on

Date: 2026-11-29
Status: Accepted

## Context

Tasks §3.3 lets a client carry on a turn the server itself cut short. Such a response is
**interrupted**: `failed`, with `error.detail.reason: "interrupted"`, plus what the cut left of
the working directory (`workspace`) and whether the step that was running may run again
(`effects_may_repeat`). On a server that reports `resume`, a `resume` item chained on it runs
as a continuation of the session. The harness is told, in the server's words, that its last
turn was cut off, using the base's own resume where it has one, and the item's `note` reaches
it as the person's words. A resume is single-use: one naming a response that is not
interrupted, or one a later task already resumed or passed over, is `409 resume_not_pending`.
Anything else chained on an interrupted response is a normal task.

This server already settled interrupted turns, at boot: a run lives in the process that
started it, so the next process marked every `in_progress` task the last one left behind. It
reported `resume` false and refused the item.

Building it raised four questions.

1. **How a turn comes to be interrupted.** On `SIGTERM` or `SIGINT`, `uhpd` stopped its HTTP
   server and exited. Its runs were not stopped: each harness CLI runs in a process group of
   its own, so no signal reached them. Measured on 2026-11-29: a `pi` run outlived `uhpd` by
   about a second, until it next wrote to a pipe nobody read; a Claude Code run killed out from
   under (`SIGKILL` of `uhpd`) ran on for about 40 seconds, finished its model call, saved it
   and only then exited. A CLI still at work in the directory a resumed turn is about to use is
   two agents in one session. Claude Code also writes its transcript late, and a run that dies
   without handling a signal can lose its last steps (ADR-0012).
2. **What the harness is told.** Every base here resumes its own session on every follow-up
   (`--resume`, `--session-id`, `codex exec resume`, `--session`). That record may not have
   survived the cut: a session's first turn cut before the CLI named its session has none.
3. **How single-use is kept.** The session's newest task can go backwards, when a later task
   sent with `store: false` is deleted as it ends (the same trap ADR-0012 found for a question).
4. **What a resume inherits from the turn it carries on.** The model it asked for, its
   instructions, its budgets.

## Decision

### A stop drains: every run is cut short by the server and settled before the process exits

On `SIGTERM` or `SIGINT`, `uhpd` starts its HTTP server's shutdown, which closes the listener,
and drains its runs (`TaskService.Drain`). Every run is stopped gently, with ADR-0012's stop:
`SIGTERM` to its process group, which a CLI handles by saving its session, and the kill only
if it has not exited within five seconds. The supervisor settles the run from the adapter's
terminal update, as it does after a budget, so a task is never reported over while its process
is still writing into the session's directory. The task ends `failed` and interrupted, on its
stream as well as in the store, so a client following it is told before its connection closes.
`uhpd` waits up to 15 seconds, then exits. A run still going then is settled by the next start,
as before.

A request already past every check when the drain begins still starts its run, and the run is
cut short as it registers (`supervisor.add`). The drain waits for it: a run being started holds a
run slot from the moment its request takes one, and `Drain` returns only once no slot is held.
It runs twice, once while the HTTP server finishes its requests — a stream following a run ends
only when the run does — and once after, when no request is left that could start a run, so a
`background` request answered at once cannot leave a CLI behind. Nothing escapes the drain to run
on unsupervised.

The interruption is one more of the server's own stops, ranked like the others: first to stop a
run wins, so a run a budget or a question is already stopping ends as that stop says, and a
cancel somebody asked for outranks all of them (`stoppedBy`). A run that ends `completed` as it
is stopped is interrupted too, as after a question: a CLI that handles `SIGTERM` by exiting 0 is
read by the runner as a completion, which is truncated work that reads as done. A run that really
had finished at that instant costs one resume that finds nothing to do, the cheaper mistake. A
run whose harness ends as the drain begins counts as interrupted as well, because a process
manager that signals the whole group sends the CLI the same `SIGTERM` it sends `uhpd`, and the
supervisor's `select` may read the CLI's ending first.

### A resume is a continuation told it was cut off, and reminded of its request

A resume runs on the session's harness and native session, like any follow-up. Before the
person's note, the harness is told that its last turn was cut off because the server stopped or
restarted; what the interruption says of its files (`kept`, `checkpoint`, `lost`, or nothing
without a workspace); that the step it was on may or may not have finished, so it checks before
repeating anything with an outside effect; and to carry on rather than start again. Then comes
the cut turn's request, the text of its input items, up to 4,000 characters, because the CLI's
own record may not have survived. A turn that was itself a resume asked nothing of its own, so
the reminder is the request the job began with, followed back through the chain. The note comes
last, as the person wrote it.

### What became of an interrupted turn is recorded on it

A resume is accepted only for the session's newest task that ran, when that task is interrupted
and nothing has resumed it or passed it over (`pendingInterruption`). A task refused at its
start ran nothing and is looked past. Once a later task is running, the interrupted one records
what became of it, `resumed` or `passed_over` (`Task.ResumeState`), and not before: a resume that
failed to start leaves the turn resumable. A continuation holds its session from the moment it
is resolved until its run is registered, so two resumes cannot both be accepted, and the record
outlives a later `store: false` task being deleted. An interrupted task from before the record
existed, with a later task after it, reads as passed over.

### A resume inherits nothing but the session

`model`, `instructions` and budgets come from the resume's own request, as they do for any
follow-up. The cut turn's instructions reached its harness as prompt text (ADR-0010) and are not
kept apart from it, so they could not be carried over without storing a new field. A rule with
exceptions for one kind of follow-up would be harder to state than "send them again".

## Consequences

- **`resume` is reported `true` on every deployment.** A resume needs only a continuation,
  which every base here can run. Without `UHP_WORKSPACE` the interrupted response says nothing
  about a working directory, and the resume carries on from the conversation.
- **The step in flight is assumed to repeat.** `effects_may_repeat` is always `true`. Claude
  Code's stream names each call and its result, so this server could tell whether one was in
  flight on that base. Not done: four of the five bases count calls without naming them, and a
  `false` that holds on one base is a claim a client cannot rely on knowing about.
- **A crash still leaves CLIs running.** A `SIGKILL` of `uhpd`, an out-of-memory kill or a
  power cut drains nothing, and a CLI in its own process group runs on, unsupervised, until it
  next writes to a pipe nobody reads. The next start cannot see it. `docs/operations.md` says to
  resume once it has stopped; a `systemd` unit or a container stops it for the operator.
- **A crash loses the cut turn's file list.** A turn's files are recorded when it ends, which a
  drain does and a crash does not. After a crash the files are on disk and in front of the
  resumed agent, but `GET /v1/sessions/{id}/files` lists them as nobody's until a later turn
  changes them. Recording them at boot needs the run's starting snapshot of the directory, which
  lives in memory; keeping it on disk for every run, for the crash alone, was left for later.
- **Process managers should signal `uhpd` alone.** Under `systemd`, `KillMode=mixed`. With the
  default `control-group`, every process gets `SIGTERM` at once, and a CLI that exits before
  the drain begins is reported as a harness failure, not interrupted.
- **A `store: false` task cannot be resumed.** Its record goes when it ends, and an
  interruption is an ending. The drain delivers it on the task's stream first.
- **Idempotency keys still do not survive a restart.** A resume honours an `Idempotency-Key`
  as any task does, but the keys live in memory, so a retry after a second restart is a second
  resume, and refused `409` because the first one ran.

## Alternatives considered

- **Leave runs to the next start, as before.** Rejected: a CLI that outlives its supervisor
  is still working in the session's directory when a resume starts there, and one that dies
  without handling a signal may lose its last steps.
- **Kill runs at shutdown (`SIGKILL`, as a cancel does).** Simpler, and as quick. Rejected for
  ADR-0012's reason: Claude Code 2.1.332 writes its transcript late, so a resume of a killed run
  may find the conversation without its last steps, or without any of it.
- **Refuse new tasks while draining.** The listener closes first, so only a request already in
  flight can start one, and refusing it after its run has started would leave a process nobody
  supervises. Cutting it short at once settles it like the rest.
- **Check single-use against the session's newest task alone.** Rejected because the newest
  task can go backwards when an unstored one is deleted, which would let a turn be resumed
  twice.
- **Carry the cut turn's model over.** Considered, since a job usually wants the model it
  started on. Rejected for the instructions' reason above: a follow-up takes its fields from
  its own request, and a resume is a follow-up.
