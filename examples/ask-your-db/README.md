# ask-your-db

Ask a SQLite database a question and get a dashboard that stays live. An agent reads the
database's schema and writes `dashboard.json`: named SQL queries and the charts to draw from them.
ask-your-db runs the queries itself, read-only and checked, and draws the charts. Opening the
dashboard again runs the SQL again, against the data as it is then, and costs no agent turn.

**The job.** "How did revenue move by region this quarter?" turned into a page that answers it
today, and answers it again next week.

## Run it

Start a server (see [Running a server for the examples](../ROADMAP.md#running-a-server-for-the-examples)):

```bash
go build -o bin/uhpd ./cmd/uhpd
UHP_API_KEYS=devkey UHP_WORKSPACE=$PWD/.scratch/uhp ./bin/uhpd

export UHP_BASE_URL=http://localhost:8080 UHP_API_KEY=devkey
```

Write the sample shop database, then ask it something:

```bash
go run ./examples/ask-your-db sample --out .scratch/shop.db
go run ./examples/ask-your-db ask --db .scratch/shop.db --harness claude-code \
  --out .scratch/dashboard.html "How did revenue move by region this quarter?"
```

A run looks like this. This one was against `pi` with a scripted model, which plants two
mistakes in its first `dashboard.json` to show a repair:

```text
$ ask-your-db ask --db shop.db --harness pi "How did revenue move by region this quarter?"
ask-your-db: harness "ask-your-db pi 3f06be53" (chrn_…): created
ask-your-db: schema.md: 1.0 KB, no rows of data (file_…)
ask-your-db: the question: the agent is working. Ctrl-C stops it.
Writing the dashboard.Done: dashboard.json is written.
ask-your-db: the question: completed in 0s (resp_…)
ask-your-db: dashboard.json: 6 panels, 6 queries
ask-your-db: problem: panel 4 ("Revenue by month"): x names column "mon", and query monthly returns "month", "revenue"
ask-your-db: problem: query cleanup: a query must be a SELECT, optionally starting with WITH, and this one starts with DELETE
ask-your-db: repair 1 of 2: the agent is working. Ctrl-C stops it.
Writing the dashboard.Done: dashboard.json is written.
ask-your-db: repair 1 of 2: completed in 0s (resp_…)
ask-your-db: dashboard.json: 5 panels, 5 queries
ask-your-db: 5 of 5 panels drawn. Wrote dashboard.html.
ask-your-db: to open it again, with fresh data and no agent turn:
  ask-your-db open --db shop.db sess_…
ask-your-db: to change it:
  ask-your-db ask --db shop.db --session sess_… 'Add a panel for orders by month.'
ask-your-db: 2 agent turns; the server did not report tokens
```

The agent's own words are shown as it writes them. The page is one HTML file with the charts drawn
in SVG and no script: open it in a browser.

Then:

- **Open it again.** `ask-your-db open --db .scratch/shop.db sess_…` downloads the dashboard from
  its session, runs its SQL against the database as it is now, and writes the page again. No task
  starts.
- **Serve it live.** `ask-your-db serve --db .scratch/shop.db` lists every dashboard at
  http://127.0.0.1:8091, and each page runs its SQL when it loads. Add an order and reload.
- **Change it.** `ask-your-db ask --db .scratch/shop.db --session sess_… "Add churn by month."` is a
  new turn on the same session, and the agent edits the file it wrote.

### Commands

| Command | |
| --- | --- |
| `sample` | Writes the sample shop: customers in five regions, 21 products, and two years of orders up to today. It never overwrites a file |
| `ask` | Asks a question (`--harness`), or changes a dashboard (`--session`), and draws the result |
| `open` | Draws a dashboard again from its session. No agent turn |
| `serve` | Serves every dashboard as a page that runs its SQL on every load. No agent turn |

| Flag | Commands | Default | |
| --- | --- | --- | --- |
| `--db` | `ask`, `open`, `serve` | (required) | The SQLite file. It is only ever read |
| `--harness` | `ask` | (required for a new dashboard) | The harness to take the agent from; `uhpc harnesses` lists them |
| `--session` | `ask` | | Change this dashboard instead of starting a new one |
| `--model` | `ask` | the harness's | The model |
| `--samples` | `ask` | `0` | Send the agent up to this many rows of each table. `0` sends the schema and no data |
| `--repairs` | `ask` | `2` | How many times a dashboard with problems goes back to the agent |
| `--max-step`, `--timeout` | `ask` | unset | Each turn's tool-call and wall-clock budgets |
| `--out` | `ask`, `open`, `sample` | `dashboard.html`, `shop.db` | Where the page, or the sample, goes |
| `--max-rows` | `ask`, `open`, `serve` | `1000` | The most rows one query may return |
| `--query-timeout` | `ask`, `open`, `serve` | `5s` | How long one query may run |
| `--addr` | `serve` | `127.0.0.1:8091` | Where the pages are served |
| `--seed` | `sample` | `1` | The same seed on the same day gives the same rows |

Flags go before the question. The exit status is 0 when every panel was drawn; 1 when the
dashboard has problems left, a turn stopped short, no dashboard came of it, or Ctrl-C stopped it
(the page is still written when there is a dashboard, with each failed panel saying why); and 2
when no task ran: a bad flag, a database that cannot be opened, a server that lacks something it
needs, or one that refused the first task.

## How it works

**Its own harness.** `--harness claude-code` picks the agent, the way it does in the other
examples, and ask-your-db then runs on a harness of its own on the same base, made with
`CreateHarness`: a system prompt and one skill. Later runs find it by name rather than make
another. The name ends in a digest of the prompt and the skill, so changing either makes a new
harness, and a dashboard made before the change carries on with what it was made with. A server
that does not let clients create harnesses (`harness_management: false`) still works once the
harness exists.

Finding it by name stands in for an `Idempotency-Key` on harness creation, which `uhpd` does not
honour yet (`harness_idempotency` is false). Two first runs at the same moment could make two;
every later run then picks the older one.

**A system prompt and a skill.** The system prompt says who the agent is here and the rules that
hold for every task: write only `dashboard.json`, use only what `schema.md` names, and never look
for the database or run SQL. The skill, [skill/SKILL.md](skill/SKILL.md), is the contract for
`dashboard.json`: its fields, the four chart kinds, and what makes a good dashboard. The server
writes it into each session's working directory as a folder. `pi` loads it with `--skill`; the
other bases are told it is there and to read it.

**The schema as a file.** Each question and each change uploads `schema.md` (`Upload`) and sends
it with the person's words as an `input_file` item. It holds each table's `CREATE` statement as
SQLite records it, so the columns, their types and their constraints arrive as the database has
them, and how many rows each table has. It names no file and no path, so there is nothing in it to
open the database with. `--samples 3` adds each table's first three rows, which helps the agent
pick the right values to filter on, and sends your data to the agent and to whichever model
provider it uses. The question is the input's text and the rest is the turn's `instructions`, so
the session's title is the question.

**`dashboard.json`.** Named SQL queries, and panels that each draw one of them:

```json
{
  "version": 1,
  "title": "Revenue by region, this quarter",
  "queries": {
    "by_region": "SELECT c.region, ROUND(SUM(o.quantity * o.unit_price), 2) AS revenue FROM orders o JOIN customers c ON c.id = o.customer_id WHERE o.status = 'paid' GROUP BY c.region ORDER BY revenue DESC"
  },
  "panels": [
    {"title": "Revenue by region", "query": "by_region", "chart": "bar", "x": "region", "y": ["revenue"], "prefix": "$"}
  ]
}
```

A chart is `number`, `bar`, `line` or `table`, and the skill says what each draws. The file is read
strictly: a field the contract does not have is a problem, so a mistake like `"xaxis"` is sent back
rather than quietly drawing less than was asked for. [testdata/revenue.json](testdata/revenue.json)
is a whole one, written for the sample question.

**Two locks on the database.** The agent writes the SQL, and the agent read whatever it was
shown, so the SQL is treated as hostile.

The first lock is [guard.go](guard.go), which reads each query as SQLite's tokens, never as raw
text: one statement, a `SELECT`, optionally with `WITH` in front of it, and no `PRAGMA`, `pragma_`
function, `ATTACH` or `DETACH` anywhere. A `;` or a `DELETE` inside a string, a quoted name or a
comment is text, and the tokens are SQLite's own wherever text could hide from one and not the
other: SQLite reads `$a(--)` as a single parameter, so to the guard it is not a comment either,
and `SELECT $a(--) ; DELETE FROM orders` is two statements to both. SQLite also takes a string for
a name where it expects one, so `SELECT file FROM 'pragma_database_list'` is refused like the bare
word, and it skips a UTF-8 byte order mark at the start of a token, so the guard does too. A
`WITH` is read by its
grammar rather than searched for a `SELECT`, because every common table expression contains one:
`WITH x AS (SELECT 1) DELETE FROM orders` leads to a `DELETE`, and is refused. The refusal goes
back to the agent in words it can act on. The check is needed even with the second lock: the
driver runs every statement in the text it is given, so `SELECT 1; DELETE FROM orders` would
reach the `DELETE`.

The second lock is the connection, and each of its three settings closes a different door. Opening
the file with `mode=ro` means no statement can change it. It is not enough on its own:
`VACUUM INTO '/anywhere/copy.db'` still writes a whole copy of the database to a path of the
query's choosing, `ATTACH` still creates the file it names, and a `TEMP` table is still writable,
because none of those is the main file. `query_only` refuses every write on every database the
connection has, and a limit of zero attached databases, set through the driver rather than in SQL
so no statement can raise it, stops `ATTACH` and `VACUUM INTO` before either creates a file.
`query_only` is a pragma, so a statement could switch it off again; no connection is ever reused,
so nothing one query does to its connection reaches the next. The tests show each of these on the
connection alone, with the guard out of the way.

Each query also stops after `--query-timeout` and `--max-rows`, and a single value over 1 MB, or a
result over 8 MB, is refused.

**Repairs.** Everything wrong with a dashboard is found in one pass: a file that is missing or not
valid JSON, a field the contract does not have, a query the guard refuses or SQLite rejects or
that runs too long, a panel that names a column its query does not return, a chart value that is
not a number. The list goes back to the agent as a new turn on the same session, chained with
`previous_response_id`, so the agent sees what it wrote and fixes it. That happens at most
`--repairs` times, 2 by default. What is still wrong after that is drawn as failed panels that say
why, and the exit status is 1. The list says where each problem is and what SQLite said, and
never quotes a value from the data. A turn that stops short, at a budget or by failing, gets no
repair: whatever it wrote is drawn as it is.

**The session is the dashboard.** `dashboard.json` lives in the agent's working directory, and
ask-your-db finds it among the session's files (`SessionFiles`) and downloads it (`Download`) every
time it is opened: two GETs, and no `POST /v1/responses`. A change rewrites the file in place, and
the server keeps one entry for it. Nothing about a dashboard is stored anywhere but the server,
which is why `open` and `serve` need nothing but the session's id and the database.

**A change is a turn on the same session.** `ask --session` reads the session's last turn
(`SessionTurns`) and its harness (`GetSession`), and sends the request with `previous_response_id`
on that harness. `schema.md` goes again, in case the database changed. Repairs follow, the same as
for a question.

**The page.** One `html/template`, with every chart worked out in Go as numbers and laid out in
inline SVG by the template, so every title, label and value the agent or the data supplied is
escaped where it lands. There is no script of any kind, and the page's content security policy
forbids one, should escaping ever miss something. A failed panel stays where it would have been,
saying why. Numbers share a row, charts go two to a row, and the SQL behind each panel is one
click away. The file is written through a temporary file and a rename, readable only by its owner,
because it holds what the queries returned.

**Ctrl-C stops the agent,** on the server, which is where stopping it counts: closing the
connection would leave the agent working. The stream's first event names the task, and `Cancel`
stops it by that id. Before that event, or on a server that cannot stream, a change or a repair
is stopped through its session (`CancelSession`); a question has no session yet, and ask-your-db
says that the task may still be running. Nothing is drawn after Ctrl-C, and the session is
printed, to carry on from. A second Ctrl-C ends the program at once.

**`serve`.** `GET /` lists the sessions of every ask-your-db harness (`ListSessions`, by harness),
and `GET /d/{session}` draws one. Each page load downloads `dashboard.json` and runs its SQL, and
is sent with `Cache-Control: no-store`, a content security policy that allows no script, and
`nosniff`. It binds to loopback, and says so when told to bind anywhere else: the pages show what
the queries return to anyone who can reach them, and there is no sign-in.

## What it shows

- **`CreateHarness`** with a `SystemPrompt` and `Skills`, and a harness found again by name.
- **Files in:** `Upload`, then an `input_file` item beside the text.
- **Files out:** `SessionFiles` and `Download`, with the session's working directory as the place
  a document lives, and the session as the document.
- **Continuation for self-repair:** `previous_response_id` on the same session and harness, with
  the turn's own `instructions` saying what kind of turn it is.
- **`Stream`** to show the agent working and learn the task's id, **`Cancel`** and
  **`CancelSession`** on Ctrl-C, **`Get`** when a stream is lost, and **`Create`** on a server that
  cannot stream.
- **Idempotency:** each task is sent under a fresh `Idempotency-Key`, and a retry after a busy or
  unreachable server reuses it.
- **Discovery first,** with a reason when the server cannot take files, keep files or continue a
  session.
- **Go:** `database/sql` with `modernc.org/sqlite` and its connection limits, `html/template` with
  inline SVG, `embed`, a tokenizer, and `net/http`.

## What it costs

A question is one task, plus one per repair: at most three with the default `--repairs 2`. A
change is the same. `open`, `serve`, and reloading a page start no task at all. Each task is a
full agent turn, and the agent reads the skill and the schema before it writes, so even a short
answer costs a good deal more than a bare model call. When the server reports token usage, the
last line adds it up; `uhpd` reports none for `pi` and `opencode`. Tokens read from and written to
a prompt cache are said beside the input tokens, not added to them: Claude Code counts them apart,
and they are most of what its turns read, while Codex counts its cache reads within its input
tokens.

## What it cannot do

- **Keep the agent away from a database on its own machine.** The agent never gets a connection
  or a path, and its prompt tells it not to look. It still runs with a shell on `uhpd`'s machine,
  so if the database is on that machine too, nothing but the instruction stops it opening the file
  itself. Run `uhpd` somewhere else or in its container, or add `DisabledTools` to
  `harnessSpec` to take the shell away, as the planned
  [`pr-reviewer`](../ROADMAP.md#4-pr-reviewer) does for its own harness.
- **Keep data out of the agent's sight completely.** Without `--samples` the agent sees the
  schema and no rows, but a failing query's error goes back to it, and SQLite's messages can quote
  a value.
- **Hide what the file still holds.** Read-only is not the same as the live rows only: a query can
  read SQLite's own tables too, and `sqlite_dbpage` returns the file's raw pages, which can hold
  rows deleted but not yet vacuumed. Results reach the page and never the agent, but anyone who can
  see the page sees them.
- **Other databases.** It is SQLite only: the guard reads SQLite's syntax and the connection uses
  SQLite's own settings. Another database needs both, and a read-only role of its own.
- **Every chart.** Four kinds, up to four series each, up to 12 panels, and the first 50 bars of a
  bar chart. No pies and no maps.
- **Big schemas.** The first 200 tables and views are described, and the rest are named.
- **Sign-in on `serve`.** Anyone who can reach the address can read every dashboard.
- **Reuse an old harness for new instructions.** Changing the skill or the system prompt makes a
  new harness, and the old one stays on the server with its sessions, which keep working.

## Tests

```bash
go test ./examples/ask-your-db
```

Free, with no model anywhere: the tests run against `fake_test.go`, a UHP server small enough to
read in one sitting, whose agent is a function each test writes. They cover the guard's tricky
cases (comments, `;` inside strings and quoted names, a `WITH` that ends in `DELETE`, pragma
functions), each setting of the read-only connection on its own with the guard bypassed, time and
row limits, the schema the agent is sent, the sample database, strict reading of `dashboard.json`
and every problem it can have, the chart geometry, escaping on the page, the harness made once and
found again, repairs on the same session and their limit, a write statement refused, a change on
the session, Ctrl-C cancelling the turn, retries under one key, `open` and `serve` drawing fresh data
with no task, and the server capabilities it needs.

## Idea from

The Dashboards kit in HarnessRouter's
[starter kits](https://github.com/HarnessRouter/starter-kit/tree/2d2bde548c05ba807ee468591922667825a46b9d).
The idea only: the kit is under the HarnessRouter Starter Kit License, which is not an open-source
licence, and none of its code, prompts, skills or schemas is used here. The `dashboard.json`
contract and the skill were written for this repository.
