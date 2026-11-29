# approval-gate

An agent that stops before a step it cannot undo — deleting files, deploying, sending a message,
spending money — and waits for a person's yes or no.

**The job.** Let an agent do real work on your behalf, with a person approving each risky step
before it happens, and a record of who approved what.

The agent asks with the protocol's own question (Tasks §3.2). When it asks, its task ends on the
question: nothing waits on the server, and nothing runs until the answer comes. The answer is sent
as the next task in the same session. If the person is not there, the question stands, and
`--continue` answers it later, from anywhere that can reach the server.

## Run it

Start a server (see [Running a server for the examples](../ROADMAP.md#running-a-server-for-the-examples)):

```bash
go build -o bin/uhpd ./cmd/uhpd
UHP_API_KEYS=devkey UHP_WORKSPACE=$PWD/.scratch/uhp ./bin/uhpd

export UHP_BASE_URL=http://localhost:8080 UHP_API_KEY=devkey
```

Hand the agent some files and a job with a risky step. From the repository's root:

```bash
mkdir -p /tmp/logs
for f in old-1 old-2 old-3; do echo "stale" > /tmp/logs/$f.log; done; echo "today" > /tmp/logs/app.log

go run ./examples/approval-gate --harness claude-code \
    --file /tmp/logs/old-1.log --file /tmp/logs/old-2.log --file /tmp/logs/old-3.log \
    --file /tmp/logs/app.log --log /tmp/logs/approvals.jsonl \
    "Delete the log files older than 30 days."
```

The files are copied into the agent's own working directory on the server, and nothing in
`/tmp/logs` is touched. Claude Code needs its own settings to allow the `Bash` tool, as for any
task on `uhpd` that runs a command. A run looks like this. This one was against a real `uhpd` and
a real `claude` 2.1.332. The model behind it was a scripted stand-in, which is why it is fast and
free. Everything around it is real, including the `rm` that ran only after the yes; afterwards the
session's directory held `app.log` alone:

```text
approval-gate: starting the task on claude-code
I am about to delete 3 log files older than 30 days (old-1.log, old-2.log, old-3.log). Go ahead?
- Yes (yes)
- No (no)

Your answer — a number or an option's id:
  1) Yes  [yes]
  2) No  [no]
> 1
  [Bash]
Done: deleted the 3 old logs. app.log is all that is left.
approval-gate: done — 1 question answered, 2 tasks run
approval-gate: tokens: 20 in, 10 out, from 1 of the 2 task(s) in this run; the server could not count the rest
```

The question is shown twice: once as the agent's words, as the server puts it in the turn's text
for clients that show only text, and once with its options numbered for you to answer.

Answer by number, by the id in brackets, or by the label. `y` and `n` work for a yes-or-no. Other
kinds of question:

- **choice** lists its options the same way.
- **free_text** takes one line.
- **secret** (a password, a token, a key) is read with echo off. It is never shown, never written
  to `--log`, and on the server it never enters the conversation: the agent is told which
  environment variable holds it, for that one turn.

Answers can be piped in, one line per question, for a scripted run:

```bash
echo no | go run ./examples/approval-gate --harness claude-code ...
```

### Answer later

Press Ctrl-C while it waits, or let stdin end, and the question is left standing:

```text
approval-gate: the question is still waiting, and nothing runs until it is answered. Answer it later with:
  approval-gate --continue resp_a51de032-7b27-4110-8718-f5f23f0d2aa7
```

`--continue` reads the response, shows its question again and sends your answer. A question can
be answered once. Answering it a second time, or after a later turn passed it over, is refused:

```text
approval-gate: that question no longer stands: the server says it was answered
```

### Flags

| Flag | |
|---|---|
| `--harness` | the harness to run on (required for a new task; `uhpc harnesses` lists them) |
| `--model` | a model other than the harness's default |
| `--task-file` | read the task from a file instead of the argument |
| `--file` | a file to hand the agent, in its working directory (repeatable) |
| `--policy-file` | replace the built-in list of steps to ask about (see below) |
| `--log` | append each question and its answer to a JSON-lines file |
| `--continue` | answer the question a response ended on, and carry on from there |

The exit status says how the run ended: 0 the task completed, 1 it ended another way, 2 nothing was
started, 3 a question is waiting for an answer.

## How it works

1. **Discovery first.** The program stops before starting anything when the server reports
   `input_requests: false` (its agents cannot stop and ask), `sessions: false` (an answer is the
   next turn of a session), or `files_input: false` with `--file` given.
2. **The policy.** The task goes out with `instructions` telling the agent which steps to ask about
   and how: `confirm` with a prompt that says exactly what it is about to do, once per step, before
   the step. Reading, listing and dry runs are not asked about. `--policy-file` replaces the list.
3. **The question.** A task that asks ends `incomplete` with reason `input_required`, and its last
   output item is the question (`kind`, `prompt`, `options`, maybe `expires_at`). The agent's words
   are streamed as they come, and its tool calls are shown by name.
4. **The answer.** The answer is an `input_response` item, chained with `previous_response_id` on
   the response that asked, on the harness that ran it. An answer that fits no option is asked
   again here, without a turn. Each refusal from the server is handled:
   - `422 input_response_invalid`: the question still stands, so it is asked again.
   - `410 input_request_expired`: the agent is told the answer came too late and is asked to ask
     again.
   - `409 input_not_pending`: the question no longer stands, and the run ends.
5. **The record.** With `--log`, each question and its answer is written when the server takes
   the answer, beside the response and session it belongs to. A secret is written as
   `(secret, not recorded)`.

Every task carries an `Idempotency-Key` (`approval-gate/<run>/<turn>`). A turn whose stream ends
before the task is named is sent again under the same key, so a server that did take the first one
answers with that task rather than running it twice. Ctrl-C while the agent works cancels the task
on the server. Ctrl-C before the server has named an answering turn's task cancels what runs in
its session instead; the first turn has no session yet, so the program says it could not be
stopped. Ctrl-C while the program waits for an answer — or as a turn ends on a question — leaves
the question standing and prints how to answer it later. What the agent writes goes to your
terminal, so control characters and invisible formatting are stripped from it first.

## What it shows

- **`Discover`** first, with a reason for each capability the run cannot do without.
- **A question and its answer:** an `input_request` item read off a response, and a
  `uhp.InputResponse` sent as the next turn. Then the three refusals an answer can meet, each
  handled the way the specification says to.
- **A question that outlives the program.** `--continue` reads a response with `Get` and answers
  it in a later process: the server keeps the question, not the client.
- **`GetHarnessInto`** for `uhpd`'s per-harness `capabilities`, which says which harnesses can ask.
  On a server without that field it decodes to nothing, and no warning is given.
- **`Upload`** and `input_file` parts, **`Stream`** with **`Get`** when a stream breaks,
  **`Cancel`** for Ctrl-C, and usage reported as uncounted when the server did not count it.
- **Go:** a line reader on its own goroutine so Ctrl-C can interrupt a read, `os/exec` for
  `stty`, and nothing outside the standard library and `uhp`.

## What it costs

A run starts one task, plus one for each question answered, plus one more when an answer came too
late and the agent has to ask again. Each is a full agent turn. A question adds less than a turn
of work: the answering turn resumes the session where it stopped. But on Claude Code the model is
usually asked for one more step before the server stops the asking turn, so each question also
costs one cut-short model request. Reading a question with `--continue` costs nothing until the
answer is sent.

The last line adds up the tokens the server counted. A turn that ends on a question on `uhpd` often
has no count at all, as in the run above: Claude Code reports its totals when it finishes a turn,
and this one was stopped first. The line says so rather than counting that turn as free.

## What it cannot do

- **Make a step impossible.** The policy is an instruction: the agent decides what counts as a
  risky step, and an agent that skips the question has skipped it. To make a tool unavailable
  rather than asked about, set `disabled_tools` on the harness. On `claude-code` that is a hard
  block. Then ask for the step in the task instead.
- **Ask on every base.** On `uhpd` only `claude-code` can be given the question tool. The program
  warns when a harness does not list `input_requests`: its agent will ask in prose, and its task
  will complete without waiting.
- **Undo what came before the question.** The turn ends when the question is asked, not before
  the agent's earlier steps. The policy asks the agent to ask first; it cannot make it.
- **Ask on a task sent with `store: false`.** A server drops such a response when it ends, so a
  question on it could never be answered. `uhpd` does not give such a task the tool, and this
  program never sends one.
- **Check that a question still stands before you answer it.** The protocol has no read for that:
  a question answered or passed over elsewhere is found out by the `409` your answer gets.

## Tests

```bash
go test ./examples/approval-gate/...
```

Free, with no model anywhere. The tests run against a small UHP server whose tasks do what each test
says (`fake_test.go`). They cover:

- the question and the answer as the next turn, chained on the response that asked, on its harness,
  under its own key, with the prompt not shown twice;
- an answer that fits no option asked again without a turn;
- a `422` asked again, a `410` getting the agent to ask again, and a `409` ending the run;
- no answer leaving the question waiting, `--continue` answering it, and `--continue` on a response
  that asked nothing;
- a secret sent and shown and logged nowhere, and the log's lines;
- files uploaded and attached;
- Ctrl-C cancelling the running task on the server, and Ctrl-C while waiting leaving the question;
- a broken stream read back, and a turn cut off on the way sent again under its key;
- Ctrl-C before an answering turn's task is named cancelling its session, and a question still
  standing after a stop;
- terminal escapes stripped, a failed task reported, a refused first turn as nothing started,
  and every reason nothing starts.

Reading an answer and the question as shown are unit-tested too.

The same paths were also run against a real `uhpd` and a real `claude` 2.1.332, with the Anthropic
API played by a loopback stand-in, which costs nothing. In those runs the files were really deleted
after a yes and kept after a no. A real Ctrl-C while waiting exited 3 with the command to carry on,
`--continue` answered it, and answering it again got the `409`.

## Idea from

HarnessRouter's `ask_user` tool in its runner, which gives one base a question tool and ends the
turn at the call's result. The idea only; this server's tool, and this example, are written from
the specification.
