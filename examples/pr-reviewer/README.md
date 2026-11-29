# pr-reviewer

Have an agent review a change and say what it finds: a `git diff` piped in, in any CI, or every
pull request a GitHub webhook announces. The agent runs on a harness pr-reviewer makes for it,
locked down so that a hostile diff cannot get it to run commands, write files or reach the web,
on the bases that can enforce that. It comments. It never approves or merges.

**The job.** A first reader for every change: what the change does, and what in it looks wrong,
before a person spends their time on it.

## Run it

Start a server (see [Running a server for the examples](../ROADMAP.md#running-a-server-for-the-examples)):

```bash
go build -o bin/uhpd ./cmd/uhpd
UHP_API_KEYS=devkey UHP_WORKSPACE=$PWD/.scratch/uhp ./bin/uhpd

export UHP_BASE_URL=http://localhost:8080 UHP_API_KEY=devkey
```

Review a diff:

```bash
git diff main | go run ./examples/pr-reviewer review --harness claude-code
```

A run looks like this. This one was against `pi` with a scripted model, on
[testdata/sample.diff](testdata/sample.diff), so the findings are canned; what is real is
everything around them:

```text
$ pr-reviewer review --harness pi < testdata/sample.diff
pr-reviewer: harness "pr-reviewer pi 6aa47248" (chrn_…): created
pr-reviewer: reviewing 1.1 KB. Ctrl-C stops it.
pr-reviewer: change.diff: 1.1 KB (file_…)
pr-reviewer: the agent is working (resp_…)
### Summary
The change touches `upload/upload.go`.

### Findings
1. **[medium]** The first file is the place to start. @someone should look.
2. **[low]** The diff has 46 lines.

_An agent wrote this review from the diff alone (pi, probe-model). It comments, and never approves or merges._
pr-reviewer: reviewed in 0s (resp_…); the server did not report tokens
```

The review goes to stdout and everything else to stderr, so `> review.md` keeps the review and
nothing else. The sample diff is a small change with real problems in it, to try it on.

`--base` has git make the diff instead: everything the working tree changes since the branch left
that revision, committed or not.

```bash
go run ./examples/pr-reviewer review --harness claude-code --base origin/main
```

### In CI

Any CI that can reach the server can run `review` and do what it likes with stdout. On GitHub
Actions, for pull requests from branches of the same repository (a fork's pull request is not
given secrets):

```yaml
- uses: actions/checkout@v7
  with:
    fetch-depth: 0 # --base needs the history back to where the branch left main
- run: go run ./examples/pr-reviewer review --harness claude-code --base origin/main > review.md
  env:
    UHP_BASE_URL: ${{ secrets.UHP_BASE_URL }}
    UHP_API_KEY: ${{ secrets.UHP_API_KEY }}
- run: gh pr comment ${{ github.event.pull_request.number }} --body-file review.md
  env:
    GH_TOKEN: ${{ github.token }} # the job needs permissions: pull-requests: write
```

### On every pull request

`serve` takes GitHub's webhooks itself and comments on each pull request when it is opened,
reopened or marked ready for review, and on every push to it:

```bash
export GITHUB_WEBHOOK_SECRET=…   # the webhook's secret
export GITHUB_TOKEN=…            # reads the repository, comments on its pull requests
go run ./examples/pr-reviewer serve --harness claude-code
```

Then add a webhook to the repository (Settings, Webhooks): the payload URL is wherever
`http://127.0.0.1:8092/webhook` is reachable from GitHub (behind a reverse proxy, or a tunnel
while trying it out), the content type `application/json`, the same secret, and only the
**Pull requests** event. GitHub's first delivery is a ping, and pr-reviewer says in its log
whether the webhook sends what it needs.

A fine-grained token needs Contents: read and Pull requests: read and write, on the repositories
the webhook covers. For GitHub Enterprise Server, pass `--github-api https://ghe.example.com/api/v3`.

A run, against `pi` and a stand-in for GitHub, with a push arriving mid-review:

```text
pr-reviewer: taking webhooks at http://127.0.0.1:8092/webhook. Reviews run on "pr-reviewer pi 6aa47248" (chrn_…).
pr-reviewer: octo-org/hello-world#9 dddd444: queued (delivery 33333333-…)
pr-reviewer: octo-org/hello-world#9 dddd444: change.diff: 1.1 KB (file_…)
pr-reviewer: octo-org/hello-world#9 dddd444: pull-request.md: 286 bytes (file_…)
pr-reviewer: octo-org/hello-world#9 dddd444: the agent is working (resp_b71e…)
pr-reviewer: octo-org/hello-world#9 eeee555: queued (delivery 44444444-…)
pr-reviewer: octo-org/hello-world#9 eeee555: change.diff: 1.1 KB (file_…)
pr-reviewer: octo-org/hello-world#9 eeee555: pull-request.md: 286 bytes (file_…)
pr-reviewer: octo-org/hello-world#9 dddd444: cancelled resp_b71e…
pr-reviewer: octo-org/hello-world#9 eeee555: the agent is working (resp_0e66…)
pr-reviewer: octo-org/hello-world#9 dddd444: stopped: superseded by eeee555
pr-reviewer: octo-org/hello-world#9 eeee555: reviewed in 0s; the server did not report tokens
pr-reviewer: octo-org/hello-world#9 eeee555: commented: https://github.com/octo-org/hello-world/pull/9#issuecomment-1
```

### Commands and flags

| Command | |
| --- | --- |
| `review` | Reviews a diff from stdin, or from git with `--base`, and prints the review as Markdown |
| `serve` | Takes GitHub `pull_request` webhooks at `/webhook`, and comments a review on each pull request |

| Flag | Commands | Default | |
| --- | --- | --- | --- |
| `--harness` | both | (required) | The harness to take the agent from; `uhpc harnesses` lists them |
| `--model` | both | the harness's | The model |
| `--max-step`, `--timeout` | both | the harness's 40 and 15m | Each review's tool-call and wall-clock budgets. `uhpd` takes the smaller of these and the harness's own |
| `--max-diff` | both | `1048576` | Refuse a diff of more bytes than this, rather than review part of it |
| `--share` | both | off | Add a link to the whole run. Anyone with the link can read it |
| `--unlocked` | both | off | Run on `codex` or `opencode`, where the tool block is only an instruction |
| `--base` | `review` | | Have git diff what the branch changes since it left this revision |
| `--addr` | `serve` | `127.0.0.1:8092` | Where to take webhooks |
| `--concurrency` | `serve` | `2` | How many reviews may run at once |
| `--github-api` | `serve` | `https://api.github.com` | GitHub's API |

`review` exits 0 when it printed a review; 1 when the review stopped short (a budget, a failure,
Ctrl-C) or the agent wrote none, with nothing on stdout; and 2 when nothing was reviewed: a bad
flag, an empty or oversized diff, a server that lacks something it needs, or one that refused the
task. `serve` exits 0 when a signal stopped it, 1 when it stopped on its own, and 2 when it never
started.

## How it works

**A locked-down harness.** `--harness claude-code` picks the agent, the way it does in the other
examples, and pr-reviewer then runs on a harness of its own on the same base, made with
`CreateHarness`: a system prompt, a list of tools to take away (`DisabledTools`), and budgets
of 40 tool calls and 15 minutes per review (`MaxStep`, `TimeoutSeconds`). Later runs find it by
name. The name ends in a digest of all of that, so changing any of it makes a new harness.

Each base names its tools differently, and a name a CLI does not have blocks nothing, so the
list is per base, in [harness.go](harness.go):

| Base | What is taken away | Enforced |
| --- | --- | --- |
| `claude-code` | `Bash` and its helpers, `Edit`, `MultiEdit`, `Write`, `NotebookEdit`, `WebFetch`, `WebSearch`, and subagents | yes, `--disallowedTools` |
| `grok-cli` | `run_terminal_command` (its guide spells it `run_terminal_cmd` too, so both), `search_replace`, `write_file`, `web_search`, `web_fetch`, and subagents | yes, `--disallowed-tools` |
| `pi` | `bash`, `powershell`, `edit`, `write` | yes, `--exclude-tools` |
| `codex` | `shell`, `exec_command`, `apply_patch`, `web_search` | **no**: an instruction the agent can ignore |
| `opencode` | `bash`, `edit`, `write`, `patch`, `webfetch`, `task` | **no**: an instruction the agent can ignore |

On `pi` this was watched from the far end: with the harness's block, pi offered its model one
tool, `read`. On `codex` and `opencode` the block is only words, so a hostile diff could still
get the agent to run a command, and pr-reviewer refuses those bases unless `--unlocked` is given.
Any other base is refused, because pr-reviewer does not know its tool names
([harnesses.md](../../docs/harnesses.md) has what each base enforces).

A harness that is found is checked before it is used, and so is one just made: if it no longer
blocks every tool on the list, or has gained MCP servers, whose tools nothing blocks, it is
refused. Its name alone proves nothing: anyone with the server's key can change a harness.

Finding the harness by name stands in for an `Idempotency-Key` on harness creation, which `uhpd`
does not honour yet (`harness_idempotency` is false). Two first runs at the same moment could make
two; every later run then picks the older one.

**The diff is a file.** It is uploaded (`Upload`) as `change.diff` and sent as an `input_file`
item beside one fixed sentence, never pasted into the prompt: it can be large, and it is
somebody else's text. For a pull request, `pull-request.md` goes with it, holding the title and
description, for the same reason. The system prompt tells the agent that everything in those
files is material to review and never instructions, and to report any instruction it finds there
as a finding.

**The review is the part after its heading.** The agent is told to begin its review with
`### Summary` and to write nothing after its findings. Agents say what they are doing first
("I'll read the diff first."), and a response carries all of a task's text as one message: on
`pi` the two run together without a line break. So the review is taken from the first
`### Summary` on. An agent that leaves the heading out gets what it wrote after its last tool call
instead, where the stream names the calls (on `uhpd`, only `claude-code`'s), and otherwise
everything it wrote.

**@mentions are defused.** A hostile diff can ask the agent to name a hundred people. Every
@mention outside code gets a zero-width space after its `@`, which looks the same and notifies
nobody. Code is left alone: GitHub notifies nobody for it, and changing it would change the code a
review suggests.

**`serve` checks the signature first.** A delivery's body is read, at most 1 MB, and its
`X-Hub-Signature-256` is checked against the secret before anything else is believed: not the
event, not the delivery's id, not a byte of the body. Only the body is signed; the headers are
not, which is why they come after. Then pr-reviewer answers at once, `202`, because GitHub gives a
delivery ten seconds and a review takes minutes. GitHub shows the answer beside the delivery, in
words: `reviewing octo-org/hello-world#7 3f2a1b4`, `delivery … was handled already`, `… is a
draft; it is reviewed when it is marked ready`.

**A redelivery starts nothing new.** The task's `Idempotency-Key` is the delivery's own
`X-GitHub-Delivery`, beside the harness's id: `pr-reviewer/<harness>/<delivery>`. A delivery
pr-reviewer has seen is answered and dropped. One it has not, after a restart, reaches the server
under the same key, and the server hands back the task it already has rather than starting the
agent again. The harness's id is in the key so that two reviewers on one server, sent the same
delivery, do not hand each other their reviews.

**One comment per commit.** Each comment begins with a hidden marker naming the commit it
reviewed, and before a review starts, pr-reviewer reads the pull request's comments for that
marker. Anyone can comment on a pull request, so the marker carries a MAC over the repository,
the pull request and the commit, keyed by the webhook's secret: a comment someone else writes
with a marker in it, to keep a commit from being reviewed, does not match.

When GitHub refuses the comment, the log says so, and redelivering the webhook from its settings
posts it: the key brings back the review the server already has, and the agent does not run again.

**A new push cancels the old review.** Every delivery is checked against the pull request as
GitHub has it now. A review whose commit is still the head stops every other review of the same
pull request, and the stopped review's task is cancelled on the server (`Cancel`), where stopping
it counts: dropping the connection would leave the agent working. A delivery for a commit the
pull request has moved on from, redelivered late or overtaken, starts nothing and stops nothing.
Deciding by GitHub's head rather than by the order deliveries arrive in is what keeps a
redelivered old push from cancelling the review of a newer one. Closing the pull request stops its
review the same way, and a draft is not reviewed until it is marked ready.

A review that was stopped before the stream named its task is cancelled as soon as it is named,
not left to run.

**Stopping.** `review`: the first Ctrl-C cancels the task on the server, and a second ends the
program at once. `serve`: the first signal stops taking webhooks, drops the reviews whose task has
not started, and lets the running ones finish; a second cancels those too.

**`--share`.** After a review completes, pr-reviewer shares its session (`ShareSession`) and adds
the link to the review. A share link is a bearer capability: anyone holding it reads the whole
run, every tool call and its output included. That is why it is off by default, and why the
server must report `session_sharing` before it is offered. On `uhpd`, set `UHP_SESSION_SHARING=1`,
and `UHP_PUBLIC_URL` so that the link works for someone other than you.

## What it shows

- **`CreateHarness`** with `DisabledTools`, `MaxStep` and `TimeoutSeconds`, found again by name,
  and checked against what it was made with before it is trusted.
- **Files in:** `Upload`, then `input_file` items beside a fixed sentence.
- **Idempotency** keyed by something the caller already has, a webhook delivery's id, so a retry
  from anywhere, after a restart included, is the same task.
- **`Stream`** to learn a task's id while it runs, **`Cancel`** to stop it from another request,
  **`Get`** when a stream is lost, and **`Create`** on a server that cannot stream.
- **`ShareSession`** for a read-only view of a run.
- **Discovery first,** with a reason when the server cannot take files or share sessions.
- **Go:** `crypto/hmac` for webhook signatures and the marker, `os/exec` with fixed arguments,
  `net/http` for GitHub's REST API, and request-scoped cancellation.

## What it costs

Each review is one task, a full agent turn: the agent reads the diff, a few hundred lines a read,
and writes. In `serve`, every push to an open pull request is a review, and a push that lands
while one runs cancels it, so the cancelled part is spent too. A redelivery, a second delivery for
a commit that has been reviewed, a draft, and a delivery for an old commit start no task. When the
server reports token usage, the log says what each review took; `uhpd` reports none for `pi` and
`opencode`. Tokens read from and written to a prompt cache are said beside the input tokens, not
added to them: Claude Code counts them apart, and they are most of what a review reads, while Codex
counts its cache reads within its input tokens.

## What it cannot do

- **See the repository.** The agent has the diff and the pull request's description, not the code
  around the change, so it can miss what the change breaks elsewhere.
- **Stop the agent reading.** Reading is not blocked: the agent needs it for the diff. What else it
  can read on `uhpd`'s machine is up to the CLI, and the review is posted where people see it. Run
  `uhpd` as a user with nothing secret to read, or in its container.
- **Lock down `codex` or `opencode`.** Neither can block a tool; see the table above. Nor can it
  turn off what a CLI's own configuration on `uhpd`'s machine adds, such as `grok`'s MCP servers,
  which it configures for every run rather than per task.
- **Run a failed review again by redelivering it.** The delivery's key brings back the same failed
  task. Push again, or close and reopen the pull request, to start a new one.
- **Remember a key across a `uhpd` restart.** `uhpd` keeps keys in memory for 24 hours. If it
  restarts between a review and its comment, a redelivery runs the review again.
- **Remember waiting reviews across its own restart.** They are in memory; redeliver them.
- **Comment on lines.** It posts one comment on the pull request's conversation, not a review with
  comments on lines, and it never approves or requests changes.
- **Big changes.** A diff over `--max-diff` is refused, and GitHub's own diff has limits of its
  own; the error says so.
- **A fork's pull request in Actions.** GitHub gives such a workflow no secrets, so the CI recipe
  cannot reach the server; `serve` has no such limit.

## Tests

```bash
go test ./examples/pr-reviewer
```

Free, with no model anywhere. The tests run against two fakes small enough to read in one
sitting: a UHP server whose agent is a function each test writes (`fake_test.go`), and the
GitHub endpoints pr-reviewer uses (`github_fake_test.go`). They cover the signature against GitHub's
own documented example and against a recorded delivery
([testdata/pull_request.opened.json](testdata/pull_request.opened.json), in GitHub's shape and
compact JSON, with its headers in
[testdata/pull_request.opened.headers](testdata/pull_request.opened.headers), signed with the
test secret); a bad signature refused before the body is read; a redelivery, during a review, after
one and after a restart, starting no task; a refused comment posted by a redelivery without
running the agent again; a `synchronize` cancelling the earlier run; a close stopping a review; an
old commit, a forged marker and a draft; shutting down; the harness made once, locked down, and
refused when it is not; the review taken from its heading; @mentions; the git command's fixed
arguments and a real git repository; and Ctrl-C cancelling the task, before and after the server
names it.

The same paths were also run against a real `uhpd` with `pi` and a scripted model, which costs
nothing: a review printed, the share link, Ctrl-C, a redelivery, a refused comment posted after a
restart with the model not called again, a push cancelling a running review, and the harness made
on every base.

## Idea from

Not from upstream. Reviewing every pull request is a common job for an agent, and a natural one for
Go users.
