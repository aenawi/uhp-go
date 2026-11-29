# Examples roadmap

Runnable Go programs that show what a UHP server does for a real product. Each one is a job
someone would actually hand to an agent, built on `github.com/aenawi/uhp-go/uhp`.

**Status: 8 of 13 built**, [`agent-column`](agent-column/), [`codepilot`](codepilot/), [`ask-your-db`](ask-your-db/), [`pr-reviewer`](pr-reviewer/), [`bakeoff`](bakeoff/) and [`agent-team`](agent-team/), which is all of Phase 1, and [`approval-gate`](approval-gate/) and [`survive-a-restart`](survive-a-restart/), the first two of Phase 2. Phase 1 runs on `uhpd` as it is today. Phase 2
waits on server work, and each entry says what that work is. Each example is a GitHub issue
under the map, [#130](https://github.com/aenawi/uhp-go/issues/130); see [Tracking](#tracking).

## At a glance

| # | Example | The job | Phase | Size | Status | Issue |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | [`agent-column`](#1-agent-column) | Run an agent once per row of a CSV | 1 | S–M | [built](agent-column/) | [#131](https://github.com/aenawi/uhp-go/issues/131) |
| 2 | [`codepilot`](#2-codepilot) | A coding agent inside your own web app | 1 | M | [built](codepilot/) | [#132](https://github.com/aenawi/uhp-go/issues/132) |
| 3 | [`ask-your-db`](#3-ask-your-db) | Ask your database a question, get a live dashboard | 1 | M | [built](ask-your-db/) | [#133](https://github.com/aenawi/uhp-go/issues/133) |
| 4 | [`pr-reviewer`](#4-pr-reviewer) | Review every pull request, or a diff in CI | 1 | M | [built](pr-reviewer/) | [#134](https://github.com/aenawi/uhp-go/issues/134) |
| 5 | [`bakeoff`](#5-bakeoff) | The same task on every harness, compared | 1 | S–M | [built](bakeoff/) | [#135](https://github.com/aenawi/uhp-go/issues/135) |
| 6 | [`agent-team`](#6-agent-team) | A planner hires specialist agents that hand work along | 1 | L | [built](agent-team/) | [#136](https://github.com/aenawi/uhp-go/issues/136) |
| 7 | [`approval-gate`](#7-approval-gate) | An agent that stops and asks before a risky step | 2 | M–L | [built](approval-gate/) | [#137](https://github.com/aenawi/uhp-go/issues/137) |
| 8 | [`survive-a-restart`](#8-survive-a-restart) | A long job that carries on after the server restarts | 2 | M | [built](survive-a-restart/) | [#138](https://github.com/aenawi/uhp-go/issues/138) |
| 9 | [`fork-and-compare`](#9-fork-and-compare) | Try three fixes from the same point, keep the best | 2 | L | blocked: `session_branching` | [#139](https://github.com/aenawi/uhp-go/issues/139) |
| 10 | [`import-a-chat`](#10-import-a-chat) | Start a task from a conversation held elsewhere | 2 | S | blocked: `input_history` | [#140](https://github.com/aenawi/uhp-go/issues/140) |
| 11 | [`toolkit-install`](#11-toolkit-install) | Install skills and MCP servers as one package | 2 | M | blocked: `plugins` | [#141](https://github.com/aenawi/uhp-go/issues/141) |
| 12 | [`repo-fleet`](#12-repo-fleet) | Many agents on one prepared checkout | 2 | XL | blocked: `environments` | [#142](https://github.com/aenawi/uhp-go/issues/142) |
| 13 | [`remembering-support`](#13-remembering-support) | A support agent that remembers each customer | 2 | XL | blocked: `memories` | [#143](https://github.com/aenawi/uhp-go/issues/143) |

S, M, L and XL are relative effort, for ordering only. A Phase 2 size is the server work plus
the example.

## Rules for every example

- **Original code.** Several ideas come from HarnessRouter's
  [starter kits](https://github.com/HarnessRouter/starter-kit). Everything under its `kits/` is
  under the HarnessRouter Starter Kit License, which is not an open-source licence: take the
  idea, never the code, prompts, skills or schemas. Its `demos/` are MIT, and a pattern ported
  from one is credited in that example's README.
- **No new dependencies.** The standard library, `uhp`, and what `go.mod` already has
  (`github.com/google/uuid`, `modernc.org/sqlite`). The README says the module has two
  dependencies outside the standard library, and an example is not a reason to change that.
- **In the main module**, at `examples/<name>/`, so CI's `go build ./...`, `go vet ./...`,
  golangci-lint and gosec cover them and they cannot rot quietly. They are held to the same bar
  as the server, because examples get copied into production.
- **Only free tests in `go test ./...`.** Logic that needs no model (templating, key
  derivation, the SQL guard, mention parsing, webhook signatures) is unit-tested, against an
  `httptest` UHP fake where it needs a server. Anything that runs a real agent costs tokens, so
  it is a manual `go run`, the same way the `make probe-*` targets are
  ([testing.md](../docs/testing.md)).
- **Portable.** Each example speaks UHP only, reads discovery first, and stops with a clear
  message when a capability it needs is false (`files_output: false` → "set `UHP_WORKSPACE` on
  the server"). `uhp/uhpgo` is used only where an example says so, and decodes to zero values
  on other servers.
- **Honest about cost.** Each README says roughly how many tasks a run starts. Every task
  creation carries an `Idempotency-Key`.
- **One command to run**, with `--harness` to pick the agent, and a README per example: the
  job, what it shows, how to run it, what it costs, and what it cannot do.

## Running a server for the examples

```bash
go build -o bin/uhpd ./cmd/uhpd
UHP_API_KEYS=devkey UHP_WORKSPACE=$PWD/.scratch/uhp ./bin/uhpd

export UHP_BASE_URL=http://localhost:8080 UHP_API_KEY=devkey
```

`UHP_WORKSPACE` alone turns on files in and out, harness management (`harnesses.json`) and
durable tasks (`uhp.db`); see [operations.md](../docs/operations.md). `.scratch/` is gitignored.
Add `UHP_SESSION_SHARING=1` for the share links in `pr-reviewer`. At least one harness CLI has to be
installed and logged in on the same machine.

## Phase 1: works on uhpd today

Build in this order. Each one shows something the ones before it did not. Everything Phase 1
uses is already on `main`.

### 1. agent-column

**Built:** [`examples/agent-column`](agent-column/). The plan below is updated to match what
was built, and the example's README has the detail.

**The job.** Do the same piece of work for every row of a spreadsheet: triage 200 support
tickets, research 50 leads, draft 300 product descriptions.

**How it works.**

- Reads a CSV and a `text/template` prompt that names columns:
  `--prompt 'Classify: {{.subject}} — {{.body}}. One word: bug, billing or feature.'`
- One task per row, `--concurrency` at a time (default 4). `uhpd` runs 8 harness processes at
  once by default (`UHP_MAX_CONCURRENT_RUNS`) and answers `503 harness_unavailable` above that,
  which is retried with the same key.
- Each task is created with `Client.Stream` rather than `Client.Create`, for its first event.
  `Create` returns nothing until the task is over, and both the second Ctrl-C and the crash
  checkpoint need the task's id while it is still running. The rest of the stream is ignored,
  and a dropped stream falls back to `Client.Get`.
- Each row's `Idempotency-Key` is a hash of harness, model and the prompt as rendered for that
  row, plus an attempt number. `uhpd` binds an answer to the key, not to the body
  ([api.md](../docs/api.md#idempotency)), so the key has to change when the row or the prompt
  does, and the attempt number goes up when a row that ended without an answer is run again.
- Writes `out.csv`: the input columns plus `answer` and six bookkeeping columns named after it
  (`answer_status`, `answer_detail`, `answer_response_id`, `answer_session_id`, `answer_files`,
  `answer_key`); `--column` renames all seven. A row is saved as `in_progress`, with its task's
  id, the moment the task is named. On a re-run a `completed` row is skipped, an `in_progress`
  one is read back with `Client.Get`, and the rest start. That checkpoint is the example's own,
  because `uhpd` keeps keys in memory for 24 hours after a run ends and forgets them on restart.
- Budgets per task (`--max-step`, `--timeout`). An `incomplete` row is marked as incomplete,
  never written as an answer.
- Errors by class: `quota_exhausted` stops the batch, `rate_limited` and `harness_unavailable`
  back off and retry with the same key, and `invalid_input` fails that row and moves on.
- The first Ctrl-C stops starting rows and waits. A second one cancels the tasks in flight
  (`Client.Cancel`).
- `--files` downloads each completed row's artifacts into a directory of its own under `out/` (`SessionFiles`, `Download`).

**Shows.** `Stream` for a task's id, `Get`, `Cancel`, idempotency, step and time budgets,
`AsError` codes, `SessionFiles`, `Download`.

**Go.** A bounded worker pool, `encoding/csv`, `text/template`, `os/signal`.

**Needs.** `streaming`, plus `files_output` for `--files`.

**Idea from.** The Sheets kit's "agent column" (idea only).

**Done when.**

- A 20-row sample CSV in `testdata/` runs end to end.
- Killing the process halfway and running it again finishes without re-running completed rows.
- Unit tests cover templating, key derivation and checkpoint skipping.

### 2. codepilot

**Built:** [`examples/codepilot`](codepilot/). The plan below is updated to match what was
built, and the example's README has the detail.

**The job.** Put a coding agent inside your own product without giving your users' browsers
your API key.

**How it works.**

- One Go binary: an HTTP server and an embedded single page (`embed`). The UHP key stays on the
  server, and the browser talks only to this server.
- A message becomes `Client.Stream`, re-sent to the browser as Server-Sent Events and flushed
  per event, with keep-alive comments through a silence.
- The page gives each message an id and keeps it for every retry. The `Idempotency-Key` is a
  hash of the user and that id, so a retried message is one task.
- A follow-up carries `previous_response_id`. A second message while one is running gets
  `session_busy`, and the page says the agent is still working.
- Stop calls `Client.Cancel`. Closing the tab does not stop the agent; only Stop does.
- A reload mid-run reattaches with `ResumeStream` (the original key and the last sequence
  seen, never from zero, so a server that forgot the key refuses rather than starting the agent
  again), and falls back to `Client.Get`, which is always authoritative.
- A sidebar lists the user's sessions (`ListSessions`, `SessionTurns`). `uhpd` has one
  principal, so codepilot keeps its own record of who owns which session. Two demo users show
  that one cannot open, cancel or download the other's sessions, because ownership is checked
  on every route.
- Files the agent wrote are listed (`SessionFiles`), downloaded (`Download`) with a safe
  `Content-Disposition` (an ASCII fallback plus RFC 8187 `filename*`, so `报告.md` keeps its
  name), or fetched together as a zip (`SessionArchive`).
- An activity tab follows every task on the harness live (`StreamHarness`, where `uhpgo.Event`
  names the task each event belongs to), with a Stop button per task. `Stream.NextInto` was
  added to `uhp` for this: a stream had no way to keep the fields a server adds to an event.

**Shows.** `Stream`, `ResumeStream`, `Get`, `Cancel`, idempotency, sessions, files out,
`StreamHarness`.

**Go.** `net/http`, `http.ResponseController`, `embed`, request contexts,
`http.CrossOriginProtection`.

**Needs.** `streaming`, `sessions`, `cancellation`, plus `files_output` for the files panel.

**Idea from.** HarnessRouter starter-kit `demos/01-cursor-coding-app` (MIT, credited). That
demo calls HarnessRouter Cloud paths (`/{harness}/v1/responses`, `/v1/containers/…`); this one
uses UHP's (`metadata.harness_id`, `/v1/sessions/{id}/files`).

**Done when.**

- A reload mid-run picks the run back up, and Stop leaves the task `cancelled`.
- The second demo user gets a 404 for the first user's session, files and cancel.
- A file named `报告.md` downloads under its real name.
- Unit tests cover ownership, `Content-Disposition` and SSE framing.

### 3. ask-your-db

**Built:** [`examples/ask-your-db`](ask-your-db/). The plan below is updated to match what
was built, and the example's README has the detail.

**The job.** Ask your database a question ("how did revenue move by region this quarter?")
and get a dashboard that stays live.

**How it works.**

- Four commands: `sample` writes a small shop database (customers, products, two years of
  orders up to today), so it runs with no setup; `ask` asks a question or, with `--session`,
  changes a dashboard; `open` draws a dashboard again; `serve` serves every dashboard as a page.
- `--harness` picks the agent. ask-your-db then runs on a harness of its own on the same base,
  made once with `CreateHarness`: a system prompt and a skill (inline `SKILL.md`) that defines a
  `dashboard.json` contract written for this repository. Later runs find it by name, and the
  name ends in a digest of the prompt and the skill, so changing either makes a new harness.
- Reads the schema (each table's `CREATE` statement and row count, plus `--samples N` rows if
  asked; no path, no connection) and attaches it as a file (`Upload`, then an `input_file`
  item). The question is the input's text and the rest is the turn's `instructions`, so the
  session's title is the question.
- The agent writes `dashboard.json` (named SQL queries and chart specs) in its working
  directory. The example finds it in `SessionFiles` and downloads it, so the session *is* the
  dashboard. The file is read strictly: an unknown field is a problem.
- Go checks every statement before it runs, on SQLite's tokens: one statement, `SELECT` or
  `WITH` … `SELECT` only, no `PRAGMA`, `pragma_` function, `ATTACH` or `DETACH`. The database is
  opened with `mode=ro` and `query_only`, a limit of zero attached databases, and a fresh
  connection per query, with a row cap, a time limit and a size limit. `mode=ro` alone turned out
  not to be enough: `VACUUM INTO` still copies the whole database to any path, and `ATTACH` still
  creates files. The agent never sees a connection string and never runs SQL itself.
- Everything wrong goes back to the agent at once, on the same session with
  `previous_response_id`, for at most two repair rounds (`--repairs`). What is still wrong is drawn
  as a failed panel that says why.
- Opening the dashboard again (`open`, or a page of `serve`) re-runs the SQL with no agent turn
  and no tokens. A follow-up ("add churn by month") is a new turn with `previous_response_id` on
  the session's own harness, `schema.md` is sent again, and the agent edits the same file.
- Charts are `html/template` and inline SVG, with no JavaScript at all: number, bar, line and
  table. Ctrl-C cancels the running turn on the server.

**Shows.** `CreateHarness` with `Skills` and `SystemPrompt`, files in and out, a session as a
document, continuation used for self-repair, `Stream` and `Cancel`.

**Go.** `database/sql` with `modernc.org/sqlite` (already a dependency) and its connection
limits, `html/template`, a tested SQL guard.

**Needs.** `files_input`, `files_output` and `sessions`, plus `harness_management` until its
harness exists.

**Idea from.** The Dashboards kit (idea only).

**Done when.**

- The sample question yields at least three panels that render.
- Reopening a dashboard sends no `POST /v1/responses`.
- A write statement in `dashboard.json` is refused with a clear message.
- The SQL guard has table-driven tests for the tricky cases: comments, `;` inside strings, a
  `WITH` that ends in `DELETE`.

### 4. pr-reviewer

**Built:** [`examples/pr-reviewer`](pr-reviewer/). The plan below is updated to match what
was built, and the example's README has the detail.

**The job.** Have an agent review every pull request, or a `git diff` in any CI, and post what
it finds.

**How it works.**

- `review` reads a diff from stdin, or has git make one with `--base` (`git diff --merge-base`:
  everything the working tree changes since the branch left the base), and prints the review as
  Markdown on stdout. It needs no GitHub.
- `serve` takes GitHub `pull_request` webhooks, checks `X-Hub-Signature-256` before it believes
  anything else about a delivery, answers at once, and posts one comment per commit through the
  REST API (`GITHUB_TOKEN`, plain `net/http`). Opened, reopened, ready for review and synchronize
  start a review, closed stops one, and a draft waits.
- A locked-down reviewer harness (`CreateHarness`): `DisabledTools` takes away the shell, file
  writes, the web and subagents, in each base's own tool names, with `MaxStep` 40 and
  `TimeoutSeconds` 900. `claude-code`, `grok-cli` and `pi` enforce the block, and on `pi` it was
  watched to leave the model one tool, `read`. On `codex` and `opencode` it is an instruction only
  ([harnesses.md](../docs/harnesses.md)), so those need `--unlocked`. A harness that is found is
  checked against the list before it is used.
- The diff is attached as a file (`change.diff`), and a pull request's title and description as
  another (`pull-request.md`), never pasted into the prompt.
- The review is taken from its `### Summary` heading on, because most bases run the agent's
  narration and its review together into one message. Its @mentions are defused.
- The task's `Idempotency-Key` is the webhook's `X-GitHub-Delivery`, beside the harness's id, so
  a redelivery starts nothing new, after a restart too. Each comment carries a marker for its
  commit, with a MAC keyed by the webhook's secret, so a later delivery for a reviewed commit
  starts nothing either, and a comment GitHub refused is posted by a redelivery without running
  the agent again.
- A new push (`synchronize`) cancels the review still running on the old commit. Which review to
  keep is decided by the pull request's head as GitHub has it now, not by the order deliveries
  arrive in, so a redelivered old push cancels nothing.
- `--share` adds a read-only link to the full run (`ShareSession`) when the server reports
  `session_sharing`. It is off by default, because a share link is public.
- The agent comments. It never approves or merges. A diff from a stranger is untrusted text,
  and the locked-down harness is what limits what a hostile one can do.

**Shows.** `CreateHarness` with `DisabledTools` and budgets, `Upload`, idempotency keyed by a
webhook delivery, `Stream`, `Cancel`, `ShareSession`.

**Go.** `crypto/hmac`, `os/exec` with fixed arguments, `net/http`.

**Needs.** `files_input`, plus `harness_management` until its harness exists and
`session_sharing` for `--share`. `streaming` and `cancellation` are what let a new push stop the
old review on the server.

**Idea from.** Not from upstream. It is a common job, and a natural one for Go users.

**Done when.**

- `git diff main | go run ./examples/pr-reviewer review` prints a review.
- Webhook handling is tested offline with a recorded payload and signature.
- A redelivered webhook starts no task, and a `synchronize` cancels the earlier run.

### 5. bakeoff

**Built:** [`examples/bakeoff`](bakeoff/). The plan below is updated to match what was built,
and the example's README has the detail.

**The job.** Choose a harness and model for a job with numbers, or catch the day a CLI update
makes one worse.

**How it works.**

- Reads discovery, then the harness list (`ListHarnessesInto` into `uhpgo.Harness` for
  readiness), or looks up each harness `--harness a,b=model,c` names (`GetHarnessInto`), so a
  typo stops the run before anything is spent. A harness `uhpd` reports unavailable, because its
  CLI is missing or logged out, shows as not ready and is sent nothing. On a server that does not
  report readiness, every harness is tried.
- Picks a model for each (`HarnessModels`): the one `harness=model` names, or the default, or the
  first available one when the default is not. The same harness twice with two models compares
  the models.
- Runs one task on all of them at once with `Client.Stream`, a goroutine each, fanned in over one
  channel to the loop that owns the table, and redraws the table as events arrive: status, time
  to first token, total time, tokens, files written. On a terminal it is drawn in place;
  elsewhere each step is a line.
- The first token is the first text, reasoning summary or tool call. Tokens are blank, not zero,
  where a CLI does not report them: today `claude-code`, `codex` and `grok-cli` report them, and
  `opencode` and `pi` do not. Files are what `SessionFiles` lists for the task's own session.
- Each task's `Idempotency-Key` is the run's random id and its row. A full or rate-limiting
  server's refusal, and a connection broken before the task was named, are sent again under the
  same key; any other refusal ends that contestant alone. A stream that breaks later is followed
  with `Get`.
- Writes `bakeoff.json`, again as each task is named and ends so that a run that dies leaves its
  task ids, and a Markdown summary with every answer. A file an earlier run left is moved aside,
  not written over.
- `--judge <harness,…>` adds one more task that scores the completed answers blind: labelled A,
  B, C in a shuffled order, sent as `answers.md` (`Upload`, `input_file`), each fenced so that an
  answer cannot pass for the file's own text, and read back from a JSON verdict that is checked
  before any letter is matched to a harness.
- Ships a small `failover` package: try harnesses in order, move on after
  `harness_unavailable`, `model_unavailable`, `quota_exhausted` or `timeout`, and never after
  `invalid_input` or a failure whose outcome is unknown. Each target gets its own key, derived
  from the caller's. The judging uses it, and examples 1 and 6 can import it.
- Ctrl-C cancels every running task on the server and starts nothing more; a second stops
  waiting.

**Shows.** `Discover`, `ListHarnessesInto` and `GetHarnessInto` with `uhpgo`, `HarnessModels`,
many streams at once, usage, error classes, `Upload`, `Get`, `Cancel`.

**Go.** Fan-in over channels, `text/tabwriter`, contexts, and a terminal table drawn in place
with the standard library alone.

**Needs.** `streaming`, plus `files_input` for `--judge` and `files_output` for the files column.
It works with one harness and is interesting with two or more.

**Idea from.** HarnessRouter's benchmark of eight harness and model pairs on one task (idea
only).

**Done when.**

- It runs against every ready harness on a sample task.
- A harness whose CLI is missing shows as not ready instead of crashing the run.
- `failover` is tested against an `httptest` fake.

### 6. agent-team

**Built:** [`examples/agent-team`](agent-team/). The plan below is updated to match what was built,
and the example's README has the detail.

**The job.** Split a bigger job across specialist agents that hand work to each other, for
example a launch kit: brief, then copy, then review.

**How it works.**

- A planner, the first `--harness`, answers with JSON: the team (name, role, agent,
  instructions) and the steps. It is read strictly: the object alone or in one fenced block,
  unknown fields refused, nothing after it, and every rule checked, with all the problems listed.
  A plan that breaks a rule goes back to the planner once, on its own session. `--plan-only`
  prints a plan and hires nobody; `--plan` runs one from a file, held to the same rules.
- Go creates one harness per teammate (`CreateHarness`), on the base and model of the agent the
  plan put it on, with its role, its instructions and the team's rules as its system prompt.
  Several `--harness` entries give the planner several agents, so one agent can write and a
  different one review. Each harness is named after the run and the teammate, which is how a
  create whose answer was lost is found again rather than made twice.
- Each teammate works in its own session, continued with `previous_response_id`. After every
  turn its files are listed and downloaded (`SessionFiles`, `Download`) into the team's folder,
  where content decides what is a new version; before every turn, each file it does not have yet
  is uploaded and attached (`Upload`, `input_file`), under a flat name a server writes as it is.
  A step that does not complete ends the run.
- Group mode (`--group`) passes the new part of the transcript around: each teammate keeps its
  session, and each turn passes it the messages since its last one, each fenced under its
  author's name. An @mention picks who goes next (the first one, other than the author, and none
  in code or quotes), a teammate may answer `[skip]`, and one message causes at most three hops.
  The brief is the first message; each line on stdin is another.
- Deletes the harnesses it made (`DeleteHarness`) unless `--keep` is set, however the run ended,
  and then writes the zip: the latest version of every file, `TEAM.md` and `team.json`.
- Every task carries an `Idempotency-Key`. Ctrl-C cancels the running task on the server and
  cleans up; a second stops the cleaning up.

**Shows.** Harness management at run time, many sessions, file hand-off, orchestration.

**Go.** A small state machine of phases, strict JSON decoding with validation, `archive/zip`.

**Needs.** `harness_management`, `files_input`, `files_output` and `sessions`.

**Idea from.** The Harness Bot kit (idea only).

**Done when.**

- A sample brief yields a team, each teammate's files reach the next one, and the bundle
  downloads.
- Mention parsing, `[skip]` and the hop limit are unit-tested.

## Phase 2: waits on server work

`uhpd` reported eight capabilities `false` in `internal/transport/http/discovery.go` when this
plan was written, and six now that `input_requests` and `resume` are built. **None of them is a
setting.**
Each is a feature not built yet, and each is optional at every conformance class. (A ninth,
`harness_retirement`, is false by choice: a deleted harness keeps its sessions.)
HarnessRouter's own server reports all eight `true`, so every one of them can be built. They are
work, not walls.

Each entry says what the capability is, why it is off, what it would take, and the example it
unlocks.

### 7. approval-gate

**Built:** [`examples/approval-gate`](approval-gate/), on `uhpd`'s new `input_requests`. The
plan below is updated to match what was built, and the example's README has the detail.

- **Capability:** `input_requests`. A task ends on a question for the person, and the next task
  answers it with an `input_response` item (Tasks §3.2).
- **The server work:** every `claude-code` run is given an `ask_user` tool, served over stdio MCP
  by `uhpd` itself (`uhpd ask-user-mcp`). The server reads the call off the CLI's stream and
  ends the turn at the tool's result, with `SIGTERM` so Claude Code saves the session the
  answer resumes. The task ends `incomplete` with reason `input_required`, the question as its
  last `input_request` item and as the last words of its message. The answer is checked —
  `409`, `410`, `422` — and given to the harness with the question it answers. A `secret`
  answer reaches the harness in an environment variable for one turn and is masked in
  everything else. The other four bases ask in prose. See
  [ADR-0012](../docs/adr/0012-a-question-ends-the-turn-at-the-tools-result.md) and
  [Questions for the person](../docs/api.md#questions-for-the-person).
- **The example:** an agent that pauses before a risky step (a deploy, a refund, a delete) for a
  person's yes or no. It shows the question and its options and sends the answer as the next
  turn. `--continue` answers a question that outlived the program, and `--log` keeps the
  approval trail.

### 8. survive-a-restart

**Built:** [`examples/survive-a-restart`](survive-a-restart/), on `uhpd`'s new `resume`. The plan
below is updated to match what was built, and the example's README has the detail.

- **Capability:** `resume`. A `resume` item carries on a turn the server cut short (Tasks §3.3).
- **The server work:** on `SIGTERM` or `SIGINT`, `uhpd` drains: it stops every running agent with
  `SIGTERM`, so the CLI saves its session, and settles each task `failed` with
  `error.detail.reason: "interrupted"`, on its stream as well as in the store. After a crash the
  next start settles them, as before. A `resume` chained on such a response runs as a
  continuation of the session, on the base's own resume, and the harness is told it was cut off,
  what survived and the request it was working on, then the person's note. It is refused `409
  resume_not_pending` once the turn was resumed or passed over. See
  [ADR-0013](../docs/adr/0013-a-stop-drains-and-a-resume-carries-the-turn-on.md) and
  [Resuming an interrupted turn](../docs/api.md#resuming-an-interrupted-turn).
- **The example:** an overnight job that carries on after a deploy restarts `uhpd`. It follows the
  job, waits for the server to come back, and resumes the cut turn with a note. The job is kept in
  a state file, so the program can be stopped and pick the job up again too.

### 9. fork-and-compare

- **Capability:** `session_branching`. `branch: true` starts a new session from any earlier
  response and leaves the original alone (Sessions §1.1).
- **Why it is off:** pending, not declined. Branching needs a checkpoint of the working
  directory at every response, and nothing here keeps one yet
  (`internal/transport/http/ignored_fields.go`).
- **What it takes:** a snapshot of the session's directory per response, plus a fork of each
  CLI's own conversation, base by base.
- **The example:** try three fixes from the same point and keep the best one. It pairs with
  `bakeoff`.

### 10. import-a-chat

- **Capability:** `input_history`. On a new task, the user and assistant messages before the
  last user message are the conversation so far (Tasks §2.1).
- **Why it is off:** not built, and refused on purpose today, because an item whose role is not
  `user` would silently become user text ([files.md](../docs/files.md)).
- **What it takes:** read those messages as history and put them in the prompt. HarnessRouter
  caps it at 24,000 characters, because the prompt reaches each CLI as one argument and Linux
  caps an argument at 128 KiB.
- **The example:** `codepilot` continues a conversation that started somewhere else.

### 11. toolkit-install

- **Capability:** `plugins`. Install an Agent Plugins package (skills and MCP servers together)
  on a harness.
- **Why it is off:** not built. `uhpd` already takes skills and MCP servers one by one.
- **What it takes:** unpack a package into those, keep its manifest, and list and export it.
  The `uhp` package already has the types (`uhp/plugin.go`), but `uhp.Client` has no calls
  for the endpoints yet. Per-run MCP still only runs on `claude-code`.
- **The example:** `ask-your-db`'s skill shipped as a package and installed in one call.

### 12. repo-fleet

- **Capability:** `environments`. A project's files and dependencies, built once and mounted
  read-only into many tasks.
- **Why it is off:** not built, and it is the largest piece of infrastructure on this list:
  builds, package installs, runtimes, git import and versions.
- **What it takes:** a build pipeline and read-only mounts per run. The types are in
  `uhp/environment.go`; there are no client calls yet.
- **The example:** fifty agents working on one prepared checkout without fifty installs.

### 13. remembering-support

- **Capability:** `memories`. Memory that outlasts a session: records, recall, grants and a
  graph.
- **Why it is off:** not built, and it is the largest sub-protocol: `uhp/memory.go` models 59
  types. HarnessRouter backs it with pluggable engines (`gateway/memory_*.py`, one of them
  Graphiti).
- **What it takes:** a store, recall and the grant model. A small SQLite-backed engine would be
  the honest first step. There are no client calls yet.
- **The example:** a support agent that remembers each customer across conversations.

### The eighth: `harness_idempotency`

An `Idempotency-Key` on harness create (Harnesses §5.1). It needs no example of its own, but
examples 3, 4 and 6 would use it. Until it exists, 3 and 4 look their harness up by name before
creating one, and 6, which makes new harnesses on every run, looks for one by name after a create
whose answer was lost, so a retried create cannot make two.

### A faster route to Phase 2

The `uhp` client is meant to work against any conformant server, and it can already send
`branch`. So `fork-and-compare` could be written against HarnessRouter Community Edition first,
which reports that capability `true` (`approval-gate` and `survive-a-restart` no longer need this
route: `uhpd` reports `input_requests` and `resume`). `toolkit-install`, `repo-fleet` and `remembering-support` would also
need client calls first. The cost is that none of them could be checked against `uhpd` or in
this repository's CI.

## Server work that would make Phase 1 better

- **Tool calls on every base.** `uhpd` reports tool calls as output items on `claude-code`
  only; the other four bases count their calls for `max_step` without naming them. `codepilot`
  shows each call as it happens wherever one arrives, so elsewhere a live view shows text but
  not "the agent is running grep". `bakeoff` would use them too, and `pr-reviewer` would know
  where the agent's last message begins on every base, not only where the agent wrote the
  heading it was asked for.
- **Idempotency keys that survive a restart.** [api.md](../docs/api.md#idempotency) already
  names this as its own issue. With it, `agent-column` would not need its own checkpoint for
  that case, and a webhook redelivered to `pr-reviewer` after `uhpd` restarted would not run a
  review again.

## Not planned

- **Video and game examples**, after the Videos and Super Mario kits. The first needs a
  media-generation service and the second HarnessRouter's `systemone` base. Neither is
  something a UHP server provides.

## Tracking

The work is tracked on GitHub, which is this repository's convention
([issue-tracker.md](../docs/agents/issue-tracker.md)). The map is
[#130](https://github.com/aenawi/uhp-go/issues/130), and each example is a sub-issue of it,
linked in the table above. A Phase 2 issue holds its server work as well as its example, and is
split in two when work on it starts. `import-a-chat` is blocked by `codepilot`, and
`toolkit-install` by `ask-your-db`.

When this file and an issue disagree, the issue wins. Build Phase 1 in order, off `main`.
