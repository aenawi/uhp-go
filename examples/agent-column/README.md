# agent-column

Run an agent once for every row of a CSV, the way a spreadsheet fills a column from a formula:
one prompt, filled in from each row's values.

**The job.** The same piece of work for every row of a spreadsheet: triage 200 support
tickets, research 50 leads, draft 300 product descriptions.

## Run it

Start a server (see [Running a server for the examples](../ROADMAP.md#running-a-server-for-the-examples)):

```bash
go build -o bin/uhpd ./cmd/uhpd
UHP_API_KEYS=devkey UHP_WORKSPACE=$PWD/.scratch/uhp ./bin/uhpd

export UHP_BASE_URL=http://localhost:8080 UHP_API_KEY=devkey
```

Then classify the 20 sample tickets:

```bash
go run ./examples/agent-column \
  --in examples/agent-column/testdata/tickets.csv \
  --prompt-file examples/agent-column/testdata/classify.txt \
  --harness claude-code --out .scratch/tickets-out.csv
```

```text
agent-column: 20 rows: 20 to start
agent-column: at most 20 new task(s) on "claude-code", 4 at a time. Ctrl-C stops starting rows; a second Ctrl-C cancels the running ones.
row 2: completed  resp_…  "bug"
row 1: completed  resp_…  "billing"
…
agent-column: 20 completed. Wrote .scratch/tickets-out.csv.
```

The prompt is a Go [`text/template`](https://pkg.go.dev/text/template). `{{.subject}}` is the
row's value in the column called `subject`, and a column whose name has a space in it is
`{{index . "first name"}}`. A short prompt can go inline instead of in a file:

```bash
--prompt 'Classify: {{.subject}}. {{.body}} One word: bug, billing or feature.'
```

Add `--dry-run` to see the plan and the first prompt exactly as it would be sent, without
starting anything. A prompt that names a column the CSV does not have is refused before the
first task, with the list of columns it does have.

| Flag | Default | |
| --- | --- | --- |
| `--in` | (required) | The CSV, with a header row |
| `--prompt`, `--prompt-file` | (one required) | The template, inline or from a file |
| `--harness` | (required) | The harness every row runs on; `uhpc harnesses` lists them |
| `--model` | the harness's | The model |
| `--out` | `out.csv` | Where the answers go. Also the checkpoint |
| `--column` | `answer` | The column to fill. The bookkeeping columns are named after it |
| `--concurrency` | `4` | Rows running at once |
| `--max-step` | unset | Each task's tool-call budget. `0` permits none |
| `--timeout` | unset | Each task's wall-clock budget, such as `5m` |
| `--files` | off | Download each completed row's files into a directory per row under `--files-dir` |
| `--files-dir` | `out` | Where `--files` puts them |
| `--dry-run` | off | Say what would happen, and start nothing |

The exit status is 0 when every row has an answer, 1 when some rows have none yet (or out.csv
could not be written), and 2 when the run could not begin: a bad flag, an unreadable CSV, a
prompt that names a missing column, or a server that cannot serve the run.

## out.csv

The input's columns, unchanged, followed by seven of agent-column's own:

| Column | |
| --- | --- |
| `answer` | The agent's answer, for a completed row only |
| `answer_status` | `completed`, `incomplete`, `failed`, `cancelled` or `in_progress` as the server reported it; `error` for a row the server refused before it started; `skipped` for a row whose prompt came out empty, which is never sent; empty for a row not run yet |
| `answer_detail` | Why a row has no answer: the budget that stopped it, the error, the refusal |
| `answer_response_id` | The task, for `uhpc get` |
| `answer_session_id` | Its session, for `uhpc turns` and `uhpc files` |
| `answer_files` | The files `--files` saved, one per line |
| `answer_key` | The `Idempotency-Key` the task was created with |

They are named after `--column`, so a CSV that already has a `status` column keeps it, and a
second column can be run over the first one's output:

```bash
agent-column --in tickets.csv --column category --out step1.csv \
  --prompt 'One word, bug, billing or feature: {{.subject}}. {{.body}}' --harness claude-code
agent-column --in step1.csv --column reply --out step2.csv \
  --prompt 'Draft a short reply to this {{.category}} ticket: {{.body}}' --harness claude-code
```

An `incomplete` row is never written as an answer, whatever text it left behind: the work
stopped short of the end. An answer that starts with `=`, `+`, `-` or `@` gets a leading
apostrophe. The agent read the row, and a ticket that talks it into answering
`=HYPERLINK(…)` would otherwise have put a formula into the file someone opens in a
spreadsheet ([CWE-1236](https://cwe.mitre.org/data/definitions/1236.html)).

## Running it again

out.csv is rewritten after every change, through a temporary file and a rename, so a crash
at any point leaves a whole file behind. Running the same command again reads it back and
decides each row from what it finds:

| Last run left | The re-run |
| --- | --- |
| `completed` | Skips it. Nothing is sent |
| `in_progress` | Reads the task back with `Get` until it ends. Nothing new starts |
| `failed`, `incomplete`, `cancelled`, `error` | Starts it again, under a new key |
| nothing | Starts it |

A row is matched to its result by its key, which is a hash of the harness, the model and the
prompt as rendered for that row, plus an attempt number. So changing the prompt runs every row
again, editing one row runs that row again, and a column the prompt does not use can change
without running anything. Two rows whose prompts come out the same are one task.

Answers that no row of the new run matches were still paid for, so they are not dropped. Before
anything starts, the old out.csv is moved to a dated copy beside it, such as
`out.20261128-142301.csv`, and the run says so. That happens when the prompt, the harness, the
model or the rows changed, and when `--out` names a file another job wrote.

The attempt number is there because `uhpd` binds an answer to its key, not to the request
body ([api.md](../../docs/api.md#idempotency)): sending a failed row's key again would only
hand back the same failure. The checkpoint is needed at all because `uhpd` keeps keys in memory,
for 24 hours after a run ends, and forgets them on restart. A row whose task id is in out.csv is
found again with `Get` even after that, as long as the server keeps its tasks (`UHP_DB`, which
`UHP_WORKSPACE` implies). If the server no longer has the task, the row starts again.

## Stopping it

- **Ctrl-C once:** no more rows start, and the running ones are left to finish.
- **Twice:** the running tasks are cancelled on the server and recorded as `cancelled`.
  Closing the connection would not stop them: an agent keeps working when its client goes away.
- **Three times:** agent-column exits at once. Anything still running carries on, out.csv
  says so, and the next run reads it back.

## When the server says no

| Refusal | What happens |
| --- | --- |
| `invalid_input`, or `file_too_large` for a row over the server's size limit | That row is marked `error`, and the rest carry on |
| `harness_unavailable`, `rate_limited`, a 5xx, a dropped connection | Tried again with the same key after a growing wait, up to 8 times; then the batch stops |
| `quota_exhausted` | The batch stops: waiting will not refill a spent quota |
| anything else, such as `harness_not_found` or `model_unavailable` | The batch stops, before every remaining row is refused the same way |

Retrying with the same key is safe: a key the server has already seen gets that request's task
back, never a second one.

A full server is the one wait that does not use up the 8 tries, as long as a task of this run is
still going. `uhpd` answers `503 harness_unavailable` while it already runs
`UHP_MAX_CONCURRENT_RUNS` harnesses (8 by default), so `--concurrency 10` leaves two rows
waiting, and they wait for as long as the other eight take. When the batch stops, the rows that
were running finish first, and the next run carries on from there.

## What it shows

- **Streaming to learn a task's id.** Each task is created with `Client.Stream` rather than
  `Client.Create`. Both wait for the end, but `Create` says nothing until the task is over, and
  an id that arrives with the answer is no use for cancelling the task, or for finding it again
  after a crash. The stream's first event names the task, the last one carries the result, and
  everything in between is ignored. If the stream drops, the task is read back with `Get`.
- **Idempotency** on every task, with a key derived from the work rather than generated, so that
  a retry, a re-run and a duplicate row all land on one task.
- **`Get`** as the record of a task, `Cancel` for stopping one, and `max_step` and
  `timeout_seconds` as per-task budgets.
- **Errors by class**, with `uhp.AsError` and the error's `Code`, falling back to its `Type`
  for a code it does not know.
- **Discovery first:** it stops with a reason when the server cannot stream, and when `--files`
  asks for files the server does not keep (`files_output: false`, so set `UHP_WORKSPACE`).
- **Files out** with `SessionFiles` and `Download`, into a directory per row named after its
  number and the start of its key, such as `out/07-434a6238/`, so that sorting the CSV between
  runs cannot put one row's files in another's directory. A file's name is the agent's choice,
  so a name that would leave the row's directory is skipped, and every write goes through an
  [`os.Root`](https://pkg.go.dev/os#Root).
- **Go:** a bounded worker pool, `encoding/csv`, `text/template`, `os/signal`.

## What it costs

One task per row that has no answer yet: at most 20 for the sample the first time, and none the
second. Retries reuse the row's key, so a retry never pays twice, and rows with the same prompt
share one task. The plan line says how many new tasks a run can start before it starts any.

Each task is a full agent turn. A harness such as Claude Code sends its own system prompt and
tool definitions with every task, so even a one-word answer costs a good deal more than a bare
model call. When the server reports token usage, the last line of the run adds it up. Tokens read
from and written to a prompt cache are said beside the input tokens, not added to them: Claude Code
counts them apart, and they are most of what its tasks read, while Codex counts its cache reads
within its input tokens.

## What it cannot do

- **One conversation per row.** Rows do not see each other, and a row cannot ask a follow-up.
- **Files for rows done earlier.** `--files` fetches the files of rows completed in this run. A
  re-run does not go back for rows that completed without it; `uhpc files` and `uhpc download`
  can.
- **One harness and one model** for the whole batch.
- **Structured answers.** The answer is the agent's text. Ask for JSON in the prompt if you need
  it, and parse it yourself.
- **Rows run in no particular order.** out.csv keeps the input's order regardless.

## Tests

```bash
go test ./examples/agent-column
```

Free, with no model anywhere: the tests run against `fake_test.go`, a UHP server small enough to
read in one sitting. They cover templating, key derivation, the checkpoint, a kill halfway
through and the re-run after it, a server restart that forgets a task, refusals by class,
waiting on a full server, answers kept when the prompt changes, the second Ctrl-C, and files
whose names try to leave their directory.

## Idea from

The "agent column" in HarnessRouter's
[Sheets starter kit](https://github.com/HarnessRouter/starter-kit/tree/2d2bde548c05ba807ee468591922667825a46b9d).
The idea only: the kit is under the HarnessRouter Starter Kit License, which is not an
open-source licence, and none of its code, prompts or schemas is used here.
