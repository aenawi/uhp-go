# agent-team

Split a job across a team of specialist agents that hand their work to each other. A planner agent
answers with the team and the steps. agent-team makes a harness for each teammate, runs the steps
in order, and hands every file one teammate writes to the ones after it. What the team made
downloads as one zip, and the harnesses it made are deleted. With `--group`, the team works as a
group chat instead, handing the conversation on with @mentions.

**The job.** A piece of work that wants more than one specialist, such as a launch kit: a
positioning brief, then the copy written from it, then a review of the copy against the brief.

## Run it

Start a server (see [Running a server for the examples](../ROADMAP.md#running-a-server-for-the-examples)):

```bash
go build -o bin/uhpd ./cmd/uhpd
UHP_API_KEYS=devkey UHP_WORKSPACE=$PWD/.scratch/uhp ./bin/uhpd

export UHP_BASE_URL=http://localhost:8080 UHP_API_KEY=devkey
```

See the team first. This asks the planner for a plan and prints it, and hires nobody. It costs one
task, or two when the plan needs fixing:

```bash
go run ./examples/agent-team --harness claude-code \
    --brief-file examples/agent-team/testdata/launch-kit.md --plan-only > plan.json
```

Then run the job:

```bash
go run ./examples/agent-team --harness claude-code --brief-file examples/agent-team/testdata/launch-kit.md
```

A run looks like this. This one was against a real `uhpd` with `pi`, and the model behind `pi` was a
scripted stand-in, which is why it is fast and free. Everything around the model is real: the
planner's first plan breaking a rule and its fixed one, the three harnesses, `pi` writing and
reading the files, each file reaching the next teammate's session, and the zip.

```text
$ agent-team --harness pi --brief-file testdata/launch-kit.md
agent-team: asking Pi, model probe/probe-model for a plan; Ctrl-C stops it
agent-team: the planner answered in 0.2s (resp_15eb1f5b-96ad-4ee0-9e8a-c4cef9d27815)
agent-team: the plan cannot be used as it is:
agent-team:   - team[0].name "Strategist": use lower case letters and digits, with single hyphens between words, starting with a letter
agent-team:   - steps[0].teammate "strategist" is not on the team
agent-team:   - teammate "Strategist" has no step; give it one, or leave it off the team
agent-team: sending it back to the planner to fix, once (1 more task)
agent-team: the planner answered in 0.2s (resp_791a602e-625d-42d9-9961-b492f45bce67)
agent-team: the plan: 3 teammates and 3 steps
  strategist  Positioning strategist  on Pi, model probe/probe-model
  copywriter  Launch copywriter       on Pi, model probe/probe-model
  editor      Copy editor             on Pi, model probe/probe-model
  1. strategist: Write positioning.md.
  2. copywriter: Read positioning.md. Write copy.md.
  3. editor: Read positioning.md and copy.md. Write review.md, then change copy.md.
agent-team: hired strategist (Positioning strategist) on Pi, model probe/probe-model: chrn_2f4ae68b32bf414689a86f56a8534bef
agent-team: hired copywriter (Launch copywriter) on Pi, model probe/probe-model: chrn_8d015af8a02547158ceaf13d9bd1f4d7
agent-team: hired editor (Copy editor) on Pi, model probe/probe-model: chrn_5e25ee5702364ebaa6edd72af9e94c83
agent-team: step 1 of 3: strategist, Write positioning.md.
strategist> positioning.md is written.
agent-team: strategist wrote positioning.md
agent-team: step 2 of 3: copywriter, Read positioning.md. Write copy.md.
agent-team: handing copywriter positioning.md (by strategist)
copywriter> copy.md is written.
agent-team: copywriter wrote copy.md
agent-team: step 3 of 3: editor, Read positioning.md and copy.md. Write review.md, then change copy.md.
agent-team: handing editor positioning.md (by strategist), copy.md (by copywriter)
editor> review.md lists one change, made in copy.md.
agent-team: editor wrote copy.md, review.md
agent-team: all 3 steps completed
agent-team: deleted the 3 harnesses this run made
agent-team: wrote agent-team.zip: 3 files from the team, with TEAM.md and team.json
agent-team: 5 tasks; the server did not count their tokens
```

The teammates' words go to stdout, each line under its name, and agent-team's own lines to stderr.
The editor changed `copy.md`, so the zip holds that second version, and `TEAM.md` says who wrote
which version.

Put teammates on different agents by naming more than one. The first plans; the planner puts each
teammate on one of them, and is asked to put a teammate who checks work on a different agent from
the one who did it:

```bash
go run ./examples/agent-team --harness claude-code,codex --brief-file examples/agent-team/testdata/launch-kit.md
```

`harness=model` picks a model, and the same harness twice with two models gives the planner two
agents to choose between: `--harness claude-code=claude-opus-5,claude-code=claude-sonnet-5`.

Run a plan you have, such as the one `--plan-only` printed, changed by hand, or the sample one, with
no planner at all:

```bash
go run ./examples/agent-team --harness claude-code \
    --plan examples/agent-team/testdata/launch-kit.plan.json --brief-file examples/agent-team/testdata/launch-kit.md
```

### Group mode

```bash
go run ./examples/agent-team --harness claude-code --group --brief-file examples/agent-team/testdata/launch-kit.md
```

The brief is the first message. It goes to the first teammate on the team, and each answer that
mentions a teammate hands the chat to them. After that, each line you type is another message, until
Ctrl-D. Here a line came in on stdin after the brief, from the same real `uhpd` and scripted `pi`:

```text
$ printf '@editor anything else?\n' | agent-team --harness pi --group --plan testdata/launch-kit.plan.json \
    --brief-file testdata/launch-kit.md --out chat.zip
agent-team: the brief goes to strategist; the team hands it on with @mentions
strategist> positioning.md is written. @copywriter, over to you.
agent-team: strategist wrote positioning.md
agent-team: handing copywriter positioning.md (by strategist)
copywriter> copy.md is written. @editor, please check it.
agent-team: copywriter wrote copy.md
agent-team: handing editor positioning.md (by strategist), copy.md (by copywriter)
editor> review.md lists one change, made in copy.md. @strategist, is the audience right?
agent-team: editor wrote copy.md, review.md
agent-team: editor mentioned strategist, but one message moves the chat on at most 3 times; say something to carry on
editor> Nothing more from me.
editor> [skip]
agent-team: editor had nothing to add
agent-team: the chat is over
agent-team: deleted the 3 harnesses this run made
agent-team: wrote chat.zip: 3 files from the team, with TEAM.md and team.json
agent-team: 4 tasks; the server did not count their tokens
```

(The lines that plan and hire the team are left out.)

### Flags

| Flag | Default | |
| --- | --- | --- |
| `--brief`, `--brief-file` | (one is required) | The job, as text or from a file, up to 64 KB |
| `--harness` | (required) | The agents teammates work on: `harness` or `harness=model`, comma-separated. The first also plans. A harness is its id, or an alias the server accepts (`uhpd` takes a base name, such as `pi`) |
| `--group` | off | Work as a group chat instead of in steps |
| `--plan` | none | Run the plan in this file instead of asking for one |
| `--plan-only` | off | Ask for a plan, print it as JSON on stdout, and stop |
| `--keep` | off | Keep the teammates' harnesses at the end instead of deleting them |
| `--out` | `agent-team.zip` | The zip the team's work goes to |
| `--max-team`, `--max-steps` | 4, 6 | The most teammates and steps a plan may have, up to 8 and 16 |
| `--max-step`, `--timeout` | the server's | Each task's tool-call and wall-clock budgets |

agent-team exits 0 when the work completed (every step, or a chat that ended at the end of your
input), the zip was written and the harnesses were deleted or kept; 1 when it started and something
in it did not complete (the planner's plan could not be used, a step or a chat turn did not
complete, Ctrl-C, a harness that could not be deleted, a zip that could not be written); and 2 when
nothing was started: a bad flag or plan file, a server without a capability it needs, a harness it
does not have or reports not ready, or an `--out` it cannot write.

## How it works

**Discovery first.** agent-team reads `GET /v1/uhp` before anything else, and stops with every
reason at once when the server lacks something it needs: `harness_management` to make the
teammates, `files_input` and `files_output` to hand their files on, and `sessions`, because a
teammate keeps one session across its turns and the planner fixes a bad plan in its own. On `uhpd`,
`UHP_WORKSPACE` turns on all four.

**The agents.** Each `--harness` is looked up (`GetHarnessInto`, into `uhpgo.Harness` for `uhpd`'s
`status`), so a typo or a CLI that is missing or logged out stops the run before anything is spent.
`HarnessModels` picks each one's model: the one `harness=model` names, or the default, or the first
available. A teammate is never sent to the harness you named. It gets a harness of its own on the
same base, running that model.

**The plan.** The planner, the first `--harness`, is sent the brief as its input, with instructions
beside it: what a plan is in this mode, the agents and how to name them, the limits, and the JSON
shape:

```json
{
  "team": [
    {"name": "strategist", "role": "Positioning strategist", "agent": "claude-code",
     "instructions": "Written to the teammate, as you."}
  ],
  "steps": [
    {"teammate": "strategist", "task": "Write positioning.md: ..."}
  ]
}
```

The answer is read strictly. It must be the JSON object alone, or inside one fenced code block, the
way agents like to send JSON; an object buried in prose is refused rather than dug out. Then it is
decoded with unknown fields refused and nothing allowed after the object, and every rule is checked:
names are lower-case words joined by hyphens, so that an @mention can find them in running text, and
unique, and not a word the chat uses for someone else (`you`, `all`, `planner`…); roles are one
line; every agent named is one of `--harness`; text has a length limit; every step names a teammate
on the team, and every teammate has a step. All the problems come back together, and they go back to
the planner once, on its own session (`previous_response_id`), asking for the whole plan again. A
second plan that fails ends the run: a third ask is unlikely to do better, and every ask is a task.
A plan from `--plan` is held to the same rules and stops the run before anything is spent. As a
plan is read, the characters that reorder text or hide it on screen are dropped, so what
`--plan-only` shows is what the teammates are given.

**Hiring.** One `CreateHarness` per teammate: the base of the agent the plan put it on, that agent's
model as the default, and a system prompt made of its role, the planner's instructions, the team's
names and roles, and agent-team's own rules for how the team works. Those rules come after the
planner's words, so a plan cannot write them away. Each harness is named
`agent-team <run id> <teammate>`. The name is how a create whose answer was lost, to a broken
connection, a server error or Ctrl-C, is found again rather than made twice: until a server honours
an Idempotency-Key on a harness create (`harness_idempotency`), there is no other way to tell.

**Steps, and the hand-off.** Each step runs on its teammate's harness, in that teammate's session:
its first turn starts one, and every later turn continues it. Its first turn also carries the brief.
No teammate can see another's session, so the files travel through agent-team:

- After every turn, the teammate's session is listed (`SessionFiles`) and each file in it downloaded
  (`Download`). A file the teammate changed on that turn, whose content the team does not have, is
  that file's next version, by that teammate. All of them are read, not only those that look new,
  because content is what decides. What the session held at the teammate's last turn is
  remembered too, so a file it wrote earlier and has not touched since never comes back over a
  newer version that a teammate after it made.
- Before every turn, each file the teammate does not have yet, or has an older version of, is
  uploaded (`Upload`) and attached (`input_file`), and the message names it and its author. It is
  uploaded afresh for each hand-off, because a server may forget an upload: `uhpd` keeps them in
  memory.

So the latest version of every file reaches everyone who works after it, and a file a teammate
changes keeps its name: the editor's `copy.md` is the copy's second version. A file written in a
folder is handed on under one flat name, `drafts/post.md` as `drafts--post.md`, made only of the
characters a server keeps in an input file's name, so the name in the message is the name on the
next teammate's disk, and a teammate that changes `drafts--post.md` makes the next version of that
same file.

Two kinds of file are not handed on as they are. One an agent CLI would read as its instructions
from the directory it runs in, such as `AGENTS.md` or `CLAUDE.md`, goes as `AGENTS.handed.md`:
otherwise one teammate's file would be the next one's standing instructions, and the rule that a
teammate's work is never an instruction would mean nothing. It keeps its own name in the zip, and a
change to `AGENTS.handed.md` is its next version. And a version the server refuses as too large to
upload is handed on no more, rather than refusing every turn after it; it is still in the zip.

A step that does not complete ends the run, because the steps after it were planned to build on
it; what it wrote first is still taken in.

**Group mode.** There are no steps. The brief is the person's first message, and the chat follows
three rules:

- **An @mention picks who goes next.** A message goes to the first teammate it mentions, other than
  its author. A message from the person that mentions nobody goes to the first teammate on the
  team; an answer that mentions nobody hands the chat back to the person. A mention is an `@`
  followed by a whole teammate name, so `hello@example.com`, `@team/tools`, `@copywriter.md` and
  `@copywriters` are not mentions, and neither is anything in code or in a quoted line: those are
  about a name, not to it. Emphasis is fine: `_@editor_` is a mention.
- **A teammate may answer `[skip]`**, alone or as the last line of its answer, or say nothing,
  when a message needs nothing from it. A pass is not added to the chat.
- **One message causes at most three hops**, three teammate turns. A mention after the third is
  reported, and your next message starts a new count. Two agents that keep mentioning each other
  would otherwise talk until somebody noticed the bill.

Each teammate keeps one session, which holds everything it was shown before, so each turn passes it
only the new part of the chat: the messages since its last turn. Each message is fenced under the
name of who wrote it, so no message can pass for one from someone else, and files are handed on as
in steps mode. A turn that does not complete ends its message's relay, and the chat goes on; Ctrl-C
ends it.

**Keys.** Every task carries an `Idempotency-Key`, `agent-team/<run id>/<label>`, where the label
names the turn: `plan`, `plan-repair`, `step-2`, `chat-3.1`. A start the server refuses for now
(`harness_unavailable`, `rate_limited`), and one whose connection broke before the task was named,
is sent again under the same key, which a server answers with the task it already started. A stream
that breaks after that is followed by reading the task back with `Get`, and a task that cannot be
read back either is cancelled, rather than left to run, and bill, with nobody following it.

**Ctrl-C.** The first cancels the running task on the server (`Cancel`), where stopping it counts,
and starts nothing more. It waits for the task to end before taking in what the teammate wrote,
because a server records a task's files when the task ends, and answers a cancel before that
(`uhpd` does both). Then it deletes the harnesses and writes the zip. A task caught before it was
named is cancelled through its session, or on a teammate's first turn through every session on the
teammate's harness, which are all this run's. The second Ctrl-C stops the cleaning up and leaves,
naming any harness it could not delete.

**The end.** The harnesses this run made are deleted (`DeleteHarness`), unless `--keep`. The
sessions stay on the server: on `uhpd`, and on any server that does not retire a deleted harness's
sessions with it (`harness_retirement: false`). Then the zip is written:

- `files/`: the latest version of each file the team wrote.
- `TEAM.md`: the job, the team and each teammate's instructions, the steps or the chat, who wrote
  which version of every file, and what the run cost. Everything an agent wrote is fenced.
- `team.json`: the same for a program, with every response, session and harness id, each turn's
  status, time, usage and the files handed to it and written by it, and what became of each
  harness.

A zip an earlier run left at `--out` is moved aside to a name stamped with its last change, not
written over: it is work that was paid for. Whether `--out` can be written is checked before
anything starts.

## What it shows

- **Harness management at run time:** `CreateHarness` from a plan a model wrote, with a base, a
  default model and a system prompt; a lost create found by name; `DeleteHarness` however the run
  ends.
- **Many sessions:** one per teammate, continued with `previous_response_id`, on its own harness.
- **File hand-off between sessions:** `SessionFiles`, `Download`, `Upload` and `input_file`, with
  versions decided by content.
- **Orchestration:** a small state machine of phases (planning, hiring, working, dismissing,
  bundling) where the last two run however the run got there, and a relay with three rules.
- **Strict JSON decoding** (`DisallowUnknownFields`, nothing after the object) with every rule
  checked, and one repair turn on the planner's own session.
- **`Discover`** first, `GetHarnessInto` with `uhpgo.Harness`, `HarnessModels`, streaming with
  `Get` as the fallback, `Cancel`, and an `Idempotency-Key` on every task.
- **Go:** `encoding/json`, `archive/zip`, `regexp`, `text/tabwriter`, contexts, channels, and a
  terminal kept safe from what agents write.

## What it costs

A run in steps mode starts one planner task, two when its plan needs fixing, and one task per step:
the sample plan is three steps, so four or five tasks. Group mode starts the planner's one or two,
and up to three tasks per message, the brief included. `--plan` saves the planner's tasks, and
`--plan-only` spends only those. Making and deleting harnesses costs nothing. Each teammate reads
the files it is handed, so a team that writes long files pays to read them again at each step.

When the server counts tokens, the last line of the run adds them up, with the tokens read from and
written to a prompt cache beside them. Those are not added to the input tokens: Claude Code counts
them apart, and they are most of what its turns read, while Codex counts its cache reads within its
input tokens, and the protocol does not say which. One run of the sample brief on Claude Code with
`claude-sonnet-5` was 4 tasks and about three and a quarter minutes of agent time, and the server
reported 26 tokens in, 15,723 out, 526,421 read from a cache and 105,043 written to one. `uhpd`
counts no tokens for `pi` and `opencode`.

## What it cannot do

- **Carry the picked harness's setup over.** A teammate's harness has the base, the model and
  agent-team's system prompt, and none of the skills, MCP servers or tool blocks of the harness you
  named. A server never returns an MCP credential, so those could not be copied anyway.
- **Keep teammates off their tools.** Each teammate runs with its base's own tools, in its own
  working directory on the server's machine: it can run commands there. The planner writes each
  teammate's instructions from your brief, so give agent-team briefs you would give the agents
  yourself.
- **Work in parallel.** One task runs at a time, and the steps run in the order the plan gives.
- **Hand on folders or deletions.** Files are handed on under flat names, and a file a teammate
  deletes stays in the team's folder at its last version. A file over 10 MB is not handed on, nor
  one the server refuses as too large to upload (`uhpd` takes 8 MB by default), nor more than 100
  files or 64 MB in all; the log and `TEAM.md` say what was left out.
- **Rename every instruction file.** The names that are renamed on the way to the next teammate
  are the ones agent CLIs are known to read: `AGENTS.md`, `CLAUDE.md`, `opencode.json` and their
  kin. A CLI that reads another name from its working directory would read that one.
- **Pick up a run where it stopped.** A run killed with `kill -9` leaves its harnesses behind; their
  names start with `agent-team` and the run's id, and the log named each one as it was made.
- **Broadcast in group mode.** A message goes to one teammate at a time, and Ctrl-C ends the chat
  rather than one turn.
- **Choose a good team.** The planner does. Look with `--plan-only`, change the plan, and run it
  with `--plan`.
- **Stop a turn exactly on a server that does not stream.** Words show when a turn ends there, and
  Ctrl-C can only stop a turn through its session, without waiting for the files it wrote last.

## Tests

```bash
go test ./examples/agent-team/...
```

Free, with no model anywhere. The chat's three rules are unit-tested: mention parsing, from the
first mention to addresses, paths, files, code and quotes; `[skip]` in its forms; the hop limit, and
the new count each message starts; each turn passing only the new part of the chat; and a turn that
fails showing the same messages next time. So are the plan's strict reading and every rule, the
planner's instructions, flat names, versions and the folder's limits.

The whole program runs against a UHP server small enough to read in one sitting (`fake_test.go`),
whose sessions keep their files on a pretend disk the way `uhpd`'s working directories do. Those tests
cover a sample brief yielding a team whose files reach each next teammate, by upload and
`input_file`, and a zip holding the latest version of each; a teammate keeping its session; a bad
plan going back once on the planner's session, and two bad plans ending the run with nothing hired;
teammates on two agents and two models; a step stopping short and ending the run with its work kept;
`--keep`; Ctrl-C cancelling the running task, waiting for it to end and keeping what it wrote, and
a second Ctrl-C giving up on a delete that hangs; Ctrl-C while a finished turn's files are being
taken in; group mode relaying the chat with the hop limit and a pass; Ctrl-C while the chat waits
for you; `--plan-only` printing a plan `--plan` reads back; every reason nothing starts; a harness
create lost to a broken connection or a server error, found by name; a busy server asked again under
the same key; a broken stream read back, and a task that cannot be read back cancelled; a server
that does not stream; an edit to a file handed on under a flat name; an instruction file handed on
under another name; an upload the server refuses; a deleted file; an earlier zip kept; and escape
sequences kept off the terminal. The fake keeps two of `uhpd`'s habits on purpose: a task's files are
recorded when it ends, and a cancel is answered before the task has stopped. Which errors are tried
again, the waits between tries, the characters dropped from a plan, and the cost line with a cache
are unit-tested.

The same paths were also run against a real `uhpd` with `pi` and a scripted model, which costs
nothing: the planner's repair turn on a real session, three harnesses made and deleted, each file
read by the next teammate's `pi` from its own session, a team on two agents with `--keep`, group mode
with the hop limit and a `[skip]`, and Ctrl-C mid-turn leaving the task `cancelled` on the server
with the file it wrote before the stop in the zip. An `AGENTS.md` one teammate wrote reached the
next as `AGENTS.handed.md`, readable and out of its `pi`'s system prompt, while the writer's own
next turn showed that `pi` does load an `AGENTS.md` from the directory it runs in.

## Idea from

HarnessRouter's Harness Bot kit, a team of agents working in a chat. The idea only; no code, prompts
or schemas.
