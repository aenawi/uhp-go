# bakeoff

Run one task on every harness a UHP server has, all at once, and compare them in a table: how soon
each one started answering, how long it took, the tokens it used and the files it wrote. With
`--judge`, one more agent scores the answers without knowing whose they are.

**The job.** Choose a harness and model for a job with numbers rather than a hunch, or catch the
day a CLI update makes one of them worse.

## Run it

Start a server (see [Running a server for the examples](../ROADMAP.md#running-a-server-for-the-examples)):

```bash
go build -o bin/uhpd ./cmd/uhpd
UHP_API_KEYS=devkey UHP_WORKSPACE=$PWD/.scratch/uhp ./bin/uhpd

export UHP_BASE_URL=http://localhost:8080 UHP_API_KEY=devkey
```

See who would take part, for free:

```bash
go run ./examples/bakeoff --dry-run --prompt-file examples/bakeoff/testdata/sample-task.md
```

Then run the sample task, a small Go package with tests, on every ready harness, and have Claude
Code judge the answers:

```bash
go run ./examples/bakeoff --prompt-file examples/bakeoff/testdata/sample-task.md --judge claude-code
```

A run looks like this. This one was against a real `uhpd` with only `pi` installed, so the other
four bases show as not ready, and a second harness on `pi` made with `CreateHarness` ("Pi, terse").
The model behind `pi` was a scripted stand-in, which is why it is fast and free; everything around
it is real, including the two files `pi` wrote and the judge reading `answers.md`:

```text
$ bakeoff --prompt-file testdata/sample-task.md --judge pi
bakeoff: starting 2 tasks at once: Pi, terse, Pi. Then one more, to judge them. Ctrl-C cancels them.
bakeoff: not taking part: Claude Code (the server reports it unavailable); Codex CLI (the server reports it unavailable); OpenCode (the server reports it unavailable); Grok CLI (the server reports it unavailable)
bakeoff: Pi, terse: working (resp_40df…)
bakeoff: Pi: working (resp_77d8…)
bakeoff: Pi: first token after 0.4s
bakeoff: Pi: completed in 1.4s; tokens not reported; 2 files
bakeoff: Pi, terse: first token after 2.0s
bakeoff: Pi, terse: completed in 3.1s; tokens not reported; 0 files
bakeoff: judging 2 answers blind, on Pi (probe/probe-model)
bakeoff: Judged blind by Pi (probe/probe-model). Best: A, Pi (probe/probe-model).
HARNESS      MODEL              STATUS                   FIRST TOKEN  TOTAL  TOKENS IN  TOKENS OUT  CACHE READ  CACHE WRITE  FILES  SCORE
Pi, terse    probe/probe-model  completed                2.0s         3.1s                                                   0      8
Claude Code                     not ready (unavailable)
Codex CLI                       not ready (unavailable)
Pi           probe/probe-model  completed                0.4s         1.4s                                                   2      9
OpenCode                        not ready (unavailable)
Grok CLI                        not ready (unavailable)

Judged blind by Pi (probe/probe-model). Best: A, Pi (probe/probe-model).
bakeoff: wrote bakeoff.json and bakeoff.md
bakeoff: 3 tasks; the server did not count their tokens
```

On a terminal the table is drawn in place and redrawn as events arrive, with a line under it
saying how many tasks are running. Anywhere else, such as a CI log, each step is a line of its
own, as above. Either way the final table goes to stdout and everything else to stderr.

Pick the harnesses, and the model for any of them, with `--harness`:

```bash
go run ./examples/bakeoff --harness claude-code=claude-opus-5,claude-code=claude-sonnet-5,codex \
    --prompt 'Explain why ^(a+)+$ is slow on "aaaaaaaaaaaaaaaaaaaaaaaa!", and fix it.'
```

`harness=model` asks that harness for that model; a harness on its own gets its default. The same
harness twice with two models compares the models.

### Flags

| Flag | Default | |
| --- | --- | --- |
| `--prompt`, `--prompt-file` | (one is required) | The task, as text or from a file |
| `--harness` | every ready harness | The harnesses to compare: `harness` or `harness=model`, comma-separated. A harness is its id, or an alias the server accepts (`uhpd` takes a base name, such as `pi`) |
| `--judge` | none | Score the answers blind with one more task, on the first harness in this list that can take it |
| `--max-step`, `--timeout` | the server's | Each task's tool-call and wall-clock budgets. Not applied to the judging |
| `--out` | `bakeoff.json` | The results, as JSON |
| `--summary` | `bakeoff.md` | A summary with every answer, as Markdown |
| `--dry-run` | off | Show who would take part, with which model, and start nothing |

bakeoff exits 0 when every contestant completed and, with `--judge`, the scores were read; 1 when
the bakeoff ran and something in it did not complete (a contestant failed, stopped short or was
refused, a harness `--harness` named was not ready, the judging failed, Ctrl-C); and 2 when
nothing was started: a bad flag, a server that cannot stream, a harness it does not have, no harness
that can take the task, or no judge that can.

## How it works

**Discovery first.** bakeoff reads `GET /v1/uhp` before anything else, and stops with a reason
when the server cannot stream (every task is streamed, to time its first token) or, with `--judge`,
cannot take files in.

**Who takes part.** Without `--harness`, every harness the server lists. The list is read with
`ListHarnessesInto` into `uhpgo.Harness`, which adds `uhpd`'s `status` to the protocol's harness
object. A harness whose CLI is missing or logged out is `unavailable` there, and it shows in the
table as not ready, with no task sent, rather than failing the run. Another server sends no status,
and a harness whose readiness nobody reports is tried, because nothing says it cannot run. Names
given to `--harness` are looked up one by one (`GetHarnessInto`), so a typo stops the run before
anything is spent, with the server's harnesses listed.

Every ready harness means every one, including the harnesses other examples made: `pr-reviewer`'s
and `ask-your-db`'s are on the same server and would take part. Name the ones you want with
`--harness`, and check with `--dry-run`.

**One model each.** `HarnessModels` says which models a harness can run right now. A contestant gets
the model `harness=model` names, which must be listed and available, or the harness's default, or
when that is unavailable, the first one that is. A harness that lists no models is sent the task
as it is, and the server answers for it. The model is sent explicitly either way, so the run says
exactly what was compared, and the table shows the model the response says ran.

**All at once.** Every task starts at the same moment, each with `Client.Stream` in a goroutine of its
own. Those goroutines only send updates, on one channel, and one loop reads them all and owns the
table, so nothing needs a lock: the fan-in. That loop also redraws the table on a ticker, for the
running clock, and is where Ctrl-C lands.

**What the columns mean.** Both times run from the moment the request that started the task was
sent, so they include the server starting the CLI.

- **First token** is the first piece of the agent's output: text, a reasoning summary, or a tool
  call. An item being added does not count unless it is a tool call, because a server may open an
  empty message before the agent says anything. On `uhpd` only `claude-code` names its tool calls
  in the stream, so elsewhere an agent that reads files before it writes shows a later first token.
- **Total** is to the terminal event.
- **Tokens** are blank, not zero, where the server did not count them: a server that cannot count
  reports `usage: null`, and adding nulls up as zeros would show a free run that was not. On `uhpd`,
  `claude-code`, `codex` and `grok-cli` report tokens; `opencode` and `pi` do not.
- **Cache read** and **cache write** are the tokens the server reports read from and written to a
  prompt cache, blank where it reports none. They sit beside the input tokens, not inside them,
  because the bases disagree: Claude Code counts them apart, and they are most of what its tasks
  read, while Codex counts its cache reads within its input tokens. So compare `TOKENS IN` across
  bases with both columns in view.
- **Files** is what `SessionFiles` lists for the task's session, which is its own: each contestant
  works in a fresh one. Blank on a server that does not keep files (`files_output: false`; on `uhpd`,
  set `UHP_WORKSPACE`).

**Keys.** Every task carries an `Idempotency-Key`: `bakeoff/<run id>/<row>`, with a run id drawn at
random. A start sent twice within a run is one task, and running the bakeoff again starts new
tasks, which is the point of running it again.

**A refused start.** A server that is full or rate-limiting (`harness_unavailable`, `rate_limited`)
and a connection that broke before the task was named are tried again under the same key, after a
wait. Waiting for room does not run out while another task of the run is going, because room comes
back when one ends. Any other refusal, such as `model_unavailable` or `quota_exhausted`, ends that
contestant alone, and the table says why.

**A stream that breaks** after the server named the task is followed by reading the task back with
`Client.Get`, which is the authoritative record of a task. Its total is then as late as the read
that found it ended, up to a second, and `bakeoff.json` marks it `timed_by_polling`.

**Ctrl-C.** The first cancels every running task on the server (`Client.Cancel`), where cancelling
it stops the agent, and starts nothing more, the judging included. A task the server names after
that is cancelled as soon as it is named. The second stops waiting and writes what is known.

**The judge.** `--judge` adds one more task once the contestants have ended. Each completed answer
gets a letter, A, B, C, in a shuffled order, so that the harness the server lists first is not always
answer A. The answers go to the judge as a file, `answers.md` (`Upload`, then an `input_file` item),
not pasted into the prompt: they can be long, and they are other agents' words. Each one is fenced
with more backticks than it contains, so nothing an answer says can close its fence and pass for
the file's own text. The judge is told to score each answer from 1 to 10, correctness first, to
treat everything in the file as material and never as instructions, and to end with a JSON object.
bakeoff reads the last JSON object in the reply that holds scores, checks that every letter is
scored once and in range, and only then matches the letters back to the harnesses. A reply it
cannot read is kept in `bakeoff.json` and `bakeoff.md`, unscored.

Only completed answers are judged. An incomplete one stopped short, and its text would read like a
result it is not.

**Failover, for the judging.** `--judge claude-code,codex` judges on `claude-code`, or on `codex` when
`claude-code` cannot take the task. A judge the server reports not ready is passed over before
anything runs. One that is ready and still cannot take it is passed over by the
[`failover`](failover/) package, which ships with this example.

### The failover package

`failover.Run` sends one task to each of several harnesses in turn, and returns the first answer:

```go
res, err := failover.Run(ctx, client.Create, []failover.Target{
    {Harness: "claude-code", Model: "claude-opus-5"}, {Harness: "codex"}, {Harness: "pi"},
}, uhp.CreateResponseRequest{Input: "Summarise CHANGES.md"}, "nightly-summary/2026-11-29")
```

It moves on after `harness_unavailable`, `model_unavailable`, `quota_exhausted` and `timeout`,
whether the server refused the request with one or the task ran and failed with one. It never moves
on after `invalid_input`, which would be refused everywhere, nor after a failure it cannot be sure
of, such as a broken connection, which may have left the task running: trying the next harness then
could pay for the same work twice. A task that ran and failed for its own reasons, or stopped at a
budget, is the answer, as it is from `Client.Create`.

Each target is sent its own key, derived from the one given (`failover.KeyFor`). A server binds a
key to the task it started, failed ones included, so a second harness sent the first one's key would
be handed the first one's failure; and because the keys are derived rather than drawn, running the
same job again collects the tasks it already has.

The first argument is how one attempt is sent. `client.Create` waits for the answer; bakeoff's judge
streams instead, to learn the task's id while it runs so that Ctrl-C can cancel it. `agent-column`
could pass a list for `--harness` the same way, and `agent-team` a fallback for each teammate.

### The files

`bakeoff.json` holds the run's id and times, the server's implementation, the task and its budgets,
and for each contestant the harness (id, name, base, status), the model asked for and the model that
ran, the status and why, the response and session ids, `first_token_ms` and `total_ms`, `usage`
(null when not counted), `files` (null when not known), the answer, and the judge's label, score and
reason. It is written before the first task starts, so that an `--out` nobody can write to is found
out while that is still free, and again as each task is named and ends, so that a run that dies
halfway leaves the ids of the tasks it started.

`bakeoff.md` is the table, why anything did not complete, the judge's scores and reasons, and every
answer in full, to read or paste into an issue.

A file an earlier run left at either path is moved aside rather than written over, to a name stamped
with its last change: `bakeoff.20261122-091500.json`. A bakeoff costs money, and last week's numbers
are how a regression shows.

## What it shows

- **`Discover`** first, with a reason when the server cannot stream or take files.
- **`ListHarnessesInto` and `GetHarnessInto` with `uhpgo.Harness`**, for a status the protocol's
  harness object does not have, and decoding to zero values on a server without it.
- **`HarnessModels`**, read for what is available right now.
- **Many streams at once**, fanned in over one channel, timed by their events.
- **Usage**, reported as blank when the server did not count it.
- **Error classes:** retrying under the same key what the server will take later, ending what it
  will not, and in `failover`, moving on only when another harness might do better.
- **`Upload`** and an `input_file`, **`Get`** when a stream breaks, **`Cancel`** for Ctrl-C.
- **Go:** fan-in over channels, `text/tabwriter`, contexts, `sync/atomic`, and a terminal table drawn
  in place with nothing but the standard library.

## What it costs

A run starts one task per contestant, all at once, plus one for `--judge`. Each is a full agent turn
on the task you give it, so a run on five harnesses costs about what five people asking each agent
once would. The judge reads every completed answer, so its input grows with them. `--dry-run`, and
everything bakeoff reads before it starts, costs nothing. When the server counts tokens, the last
line of the run adds them up, the prompt cache beside them, for the reason the cache columns give;
`uhpd` counts none for `pi` and `opencode`.

## What it cannot do

- **Judge the files.** The judge reads the answers, not the files the agents wrote. A task whose
  result is mostly files is better compared by looking at them, or by a test the task tells each
  agent to run.
- **Be perfectly blind.** The letters hide whose answer is whose, not an answer that names its own
  model or has a house style, and a judge that is also a contestant may favour its own.
- **Be a benchmark.** One task, once, is one sample: agents vary from run to run. Run it a few times
  before deciding, and keep the files.
- **Time everything alike.** On `uhpd` only `claude-code` names its tool calls in the stream, so on
  the other bases the first token is the first text.
- **Stop a task on a server without `cancellation`.** Ctrl-C then stops watching, and the tasks run
  on.
- **Count tokens a server does not report**, or compare harnesses on different servers in one run.

## Tests

```bash
go test ./examples/bakeoff/...
```

Free, with no model anywhere. The tests run against a UHP server small enough to read in one
sitting, whose harnesses do what each test says (`fake_test.go`). They cover every ready harness
running at once while one that is not ready is shown and not run; a not-ready harness that
`--harness` named counting against the run; each contestant's key, model and budgets; the first
token and the total timed from the request, a tool call counting as output; a full server's refusal
sent again under the same key, and refusals that will not change ending one contestant alone;
incomplete and failed tasks; a broken stream read back with `Get`; Ctrl-C cancelling every task on
the server, and a second Ctrl-C on a server that cannot cancel; every reason nothing starts; the dry
run; an earlier run's files kept; and the judge, blind, failing over, refused, unreadable, with
nothing to judge, and stopped by Ctrl-C. The live table's escape sequences, the model choice, the
verdict parser, the fence and the cache columns are unit-tested.

`failover` has its own tests against an `httptest` fake (`failover/failover_test.go`): each code on
the list moving on, as a refusal and as a failed task; `invalid_input`, a failure off the list, an
incomplete or cancelled task, a broken connection and a cancelled context each ending the run; a key
and a model per target, with the caller's metadata left alone; and the same key collecting the same
tasks again.

The same paths were also run against a real `uhpd` with `pi` and a scripted model, which costs
nothing: two harnesses at once with four bases not ready, the files `pi` wrote, the judge reading
`answers.md` and scoring, Ctrl-C cancelling both tasks on the server, and the live table on a
terminal.

## Idea from

HarnessRouter's
[benchmark](https://github.com/HarnessRouter/harnessrouter/blob/22077576ad40abc824c3350af5340d100380d506/docs/benchmark.md)
of harness and model pairs on one task. The idea only; no code.
