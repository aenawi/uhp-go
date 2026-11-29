# ADR-0012: A question ends the turn at the tool's result, with a stop the runtime can handle

Date: 2026-11-29
Status: Accepted

## Context

Tasks §3.2 lets a task end on a question for the person: the response ends `incomplete` with
reason `input_required`, the question is its last `input_request` item, and the next task
answers it with an `input_response` item. How a harness asks is the server's to decide. A base
with a question tool of its own maps it. A base without one is given a tool named `ask_user`
that takes the item's fields (`kind`, `prompt`, `options`).

None of the five bases has a question tool a server can use. Claude Code has
`AskUserQuestion`, but in `-p` mode it asks a terminal that nobody is at. Only `claude-code`
takes a per-run MCP configuration, and only its stream names a tool call with its id and
arguments. So it is the one base that can be given a tool and watched calling it.

Three questions had to be answered.

1. **Where the tool runs.** It could be an HTTP endpoint on uhpd's own listener, a separate
   binary, or uhpd itself started as a child.
2. **When the turn ends.** It could end at the call, at the tool's result, or whenever the
   model chooses to stop.
3. **How the runtime is stopped.** A cancel and a budget kill the process group with
   `SIGKILL`, which is the runner's promise that a stop lands however wedged a CLI is.

## Decision

### The tool is uhpd, as a stdio MCP server

`uhpd ask-user-mcp` serves one tool over MCP's stdio transport, and every `claude-code` run
carries it as one more MCP server named `uhpd`, granted by name. Claude Code's own
`AskUserQuestion` is withheld on the same runs. The tool reads no configuration, opens no file
and no socket, and decides one thing: whether a question is well formed. A bad question goes
back to the model as the tool's error, so it asks again properly. A good one gets a fixed
result, `{"status":"input_required", …}`.

An HTTP endpoint would need an address the child can reach (a loopback rewrite of `UHP_ADDR`,
and something else again behind a proxy) and a per-run credential, since an endpoint that
reaches a run is one more thing a stranger could call. A separate binary is one more thing to
install, version and keep beside uhpd. The running binary needs neither, so `os.Executable()`
is the whole of the wiring. With no session directory to write the configuration in, the
document itself goes into `--mcp-config`, which takes a file or a JSON document. Asking needs
nothing from a workspace that files do.

The question is not passed from the tool back to uhpd. uhpd reads it where it already reads
every tool call: the `tool_use` block on the CLI's stream. It parses the question with the same
function the tool used, `askuser.Parse`, so the two cannot disagree about what was asked.

### The turn ends at the tool's result, by the server's hand

The supervisor follows each call to the tool. When the tool's result says it accepted the
question, the supervisor stops the run, the way a budget stops one, and labels it `incomplete`
with reason `input_required`. The question goes into the response twice: as the message's last
words, and as the last `input_request` item.

It stops at the result and not at the call, because the runtime's own transcript should hold
the call and its answer as a pair. The answering turn resumes from that transcript, and a
transcript that ends on a call with no result is one the next turn has to repair. It stops by
the server's hand and not when the model chooses, because a model that goes on after asking is
working on a guess the question existed to avoid.

It is the one stop that also overwrites `completed`. A budget that fires just as the agent
finishes finds whole work. A question followed by the agent finishing finds work done without
the answer it was asked to get.

### The stop is SIGTERM, then a kill

A question stops the process group with `SIGTERM` and kills it with the cancel's `SIGKILL` only
if it has not exited within five seconds. This was measured, not assumed. On Claude Code
2.1.332, a run killed at the tool's result left no transcript at all, so the answering turn's
`--resume` found no conversation and failed, saying only "the run failed without reporting a
reason". The same run stopped with `SIGTERM`, and with `SIGINT`, exited within a tenth of a
second with the call and its result saved, and the resumed model was sent both. Claude Code
writes its transcript some time after the steps it records, and handling the signal is what
makes it write the rest. Cancels and budgets keep the kill. Adapters say whether they can stop
a run gently with `harness.Stopper`, and one that cannot is cancelled.

### What becomes of a question is recorded on the task that asked

A question is pending until a later task in its session runs. That task answers it, passes it
over, or finds it expired, and says so on the asking task (`InputRequestState`). It cannot be
worked out from which task is the session's newest, because the newest can go backwards: a
later task sent with `store: false` is deleted when it ends, and the question it answered would
read as pending again and take a second answer. A continuation holds its session from the
moment it is resolved until its run is registered (`supervisor.claimSession`), so two requests
cannot both find one question pending. It is refused busy before it reads the question, not
after: read while the last task still runs, a question that task then ended on would be run past
without being passed over.

## Consequences

- **One base asks.** `claude-code` lists `input_requests`, and the other four ask in prose and
  complete. A base joins by declaring `AskCall`, which needs per-run MCP and a stream that
  names its calls. `Build` grants the capability from that, and no declaration claims it.
- **The model usually gets one more request in.** Claude Code asks the model for its next step
  the moment the tool answers, so that request is usually sent before the stop lands, and then
  cut short. Text that arrived before the stop stays on the response, ahead of the question,
  as Lifecycle §3 requires of output produced before a task ended. The cut-short reply is not
  in the runtime's transcript, so the resumed agent does not remember writing it.
- **The asking turn often has no token count.** Claude Code reports its totals in the result
  event that ends a turn, and a turn stopped mid-request writes none, so `usage` is `null` —
  the honest answer, never a zero. Counting the turn's model messages one by one would fill it,
  and is a parser change of its own.
- **A secret answer stays out of the conversation.** It reaches the harness in a variable on
  its process (`UHP_ANSWER_…`), named by its prompt and set for that one turn. A redactor
  between the adapter and the supervisor masks it in everything that turn reports, and in
  every later turn of the session, since a value the agent printed is in the transcript they
  resume. The session's secrets are kept in memory only: writing them to the store would be
  one more place to leak them from, so a restart ends the masking of later turns. Files the
  agent writes are not masked.
- **Some tasks are not given the tool.** A task sent with `store: false` is gone the moment it
  ends, so a question it ended on could never be answered. A request served in a version from
  before `2026-10-19` runs as that version's tasks did (ADR-0011).
- **Found on the way, and not changed here.** Claude Code 2.1.332 writes its transcript some
  time after the steps it records, not as it takes them, and a kill loses whatever is not yet
  written. Measured: a run killed within a second of starting, at a tool's result, left no
  transcript at all, while a run cancelled three seconds into a model call kept its prompt and
  was resumed. Cancels and budgets still kill, so a continuation after one may resume a
  conversation that is missing its last steps. A gentle stop for those too would cost every
  cancel up to five more seconds on a runtime that ignores the signal, and that is its own
  decision.
- **The kill is still there.** A runtime that ignores `SIGTERM` is killed five seconds later,
  so a question can never hold a run slot open.
