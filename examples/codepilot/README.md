# codepilot

A coding agent inside a web app of your own. One Go binary serves a page and relays it to a UHP
server, so the browser talks only to codepilot and never holds the server's API key.

**The job.** Put a coding agent inside your own product without giving your users' browsers your
API key.

## Run it

Start a server (see [Running a server for the examples](../ROADMAP.md#running-a-server-for-the-examples)):

```bash
go build -o bin/uhpd ./cmd/uhpd
UHP_API_KEYS=devkey UHP_WORKSPACE=$PWD/.scratch/uhp ./bin/uhpd

export UHP_BASE_URL=http://localhost:8080 UHP_API_KEY=devkey
```

Then start codepilot and open the address it prints:

```bash
go run ./examples/codepilot --harness claude-code --state .scratch/codepilot.json
```

```text
codepilot: open http://127.0.0.1:8090 and sign in as alice or bob. Tasks run on "claude-code".
```

Sign in as one of the two demo users and ask for something. The answer appears as the agent
writes it. Some things to try:

- **Reload the page while an answer is still coming.** It picks the answer back up.
- **Press Stop.** The agent stops, and the conversation says so.
- **Send a second message while the agent works.** It is refused, and the page says the agent is
  still working.
- **Ask for a file named `报告.md`.** It appears under Files and downloads under that name.
- **Open a private window, sign in as the other user, and paste the first user's address.** The
  page says there is no such conversation. Every route answers 404 for another user's
  conversation, task or file.
- **Open the Activity tab.** Every task of yours on the harness, live, whichever tab started it,
  each with its own Stop button.

| Flag | Default | |
| --- | --- | --- |
| `--harness` | (required) | The harness new conversations run on; `uhpc harnesses` lists them |
| `--model` | the harness's | The model |
| `--addr` | `127.0.0.1:8090` | Where the page is served |
| `--state` | in memory | A JSON file to keep who owns which conversation in, so a restart remembers |
| `--max-step` | unset | Each task's tool-call budget. `0` permits none |
| `--timeout` | unset | Each task's wall-clock budget, such as `10m` |

codepilot reads discovery before it serves anything, and stops with a reason when the server
cannot stream, has no sessions or cannot cancel. Without `files_output` it still runs, and says
the files panel is off until the server is started with `UHP_WORKSPACE`. The exit status is 0
after Ctrl-C, 1 when the server stopped on its own, and 2 when it never started.

## How it works

The page calls codepilot's own routes. Each one checks who is signed in, checks the thing it
names belongs to them, and only then calls the UHP server:

| Route | UHP calls |
| --- | --- |
| `POST /api/messages` | `GetSession` and `SessionTurns` for a follow-up, then `Stream`, relayed as it arrives |
| `GET /api/responses/{id}/events` | `ResumeStream`, or `Get` until the task ends |
| `POST /api/responses/{id}/cancel` | `Cancel` |
| `GET /api/sessions` | `ListSessions` (or `GetSession` per conversation, without `session_listing`) |
| `GET /api/sessions/{id}` | `GetSession`, `SessionTurns` |
| `GET /api/sessions/{id}/files` | `SessionFiles` |
| `GET /api/sessions/{id}/files/{file}` | `SessionFiles`, then `Download` |
| `GET /api/sessions/{id}/archive` | `SessionArchive` |
| `GET /api/activity` | `StreamHarness` |

**The key stays on the server.** codepilot reads `$UHP_API_KEY` and holds it in its `uhp.Client`.
Nothing it sends the page carries it, so a user who opens the browser's developer tools finds a
sign-in cookie for codepilot and nothing that reaches the UHP server directly.

**A message is a stream.** `POST /api/messages` creates the task with `Client.Stream` and copies
each event to the page as a Server-Sent Event, flushed as it arrives, with the event's sequence
number as its SSE id. A comment line every 15 seconds keeps a quiet connection open while the
agent thinks. The page reads the stream with `fetch`, because the message goes in a POST body,
which `EventSource` cannot send. A follow-up carries `previous_response_id`, the conversation's
last turn as the server records it, on the harness the conversation started on.

**A retry is the same task.** The page gives each message a random id and keeps it for every
retry. codepilot sends the task with an `Idempotency-Key` that is a hash of the user and that id,
so a message retried after a dropped connection gets the task the first attempt started, and the
agent runs once. The user is part of the hash because a key the server has seen gets that key's
task back, stream and all, whoever sends it.

**One answer at a time per conversation.** A message sent while the agent is still working is
refused by the server with `409 session_busy`. codepilot passes the 409 on, and the page says the
agent is still working, keeps streaming the answer in progress, and marks the new message as not
sent.

**Stop stops the agent. Closing the tab does not.** Stop calls `Client.Cancel`, under a context of
its own, so pressing Stop and then closing the tab still stops it. A page that goes away only
ends codepilot's relay; the agent carries on, and the conversation shows the result when it is
next opened. A task is started under a context the page cannot cancel and is recorded as the
user's before its first event is relayed, so even a page closed a moment after sending leaves a
task its user can open.

**A reload picks the answer back up.** The page asks `GET /api/responses/{id}/events`, sending the
last event it saw as `Last-Event-ID` after a dropped connection, or nothing after a reload.
codepilot repeats the request that started the task with its original key and a `Last-Event-ID`,
which is how UHP rejoins a task's stream: the server starts nothing and carries on from the event
after the one named. After a reload that is event 1, everything but `response.created`, and the
page draws the answer again from the start.

It never rejoins from 0. A rejoin from 0 sends no `Last-Event-ID`, which makes it a plain repeat of
the POST, and a server that has forgotten the key would take it for a new message and start the
agent again. `uhpd` keeps keys in memory, so after a restart it would. With a `Last-Event-ID` it
refuses instead, and codepilot reads the task with `Get` until it ends and sends the page the
final response, saying first that the live text cannot be replayed. A server that cannot be
reached at all gets a 502, and the page tries again. A server that ignores `Idempotency-Key` is
never sent the request again; codepilot goes straight to `Get`.

**Whose conversation is whose is codepilot's to know.** `uhpd` has one principal: every API key
is the same identity, so to the server every conversation belongs to codepilot. codepilot keeps
its own record of which user owns which session, and every route checks it before calling the
server. A conversation that does not exist and one that is somebody else's get the same 404, so
nobody can learn which ids are real by trying them. With `--state` the record is a JSON file,
written through a temporary file and a rename, mode 0600; without it, a restart forgets it, and
the conversations are still on the server but nobody can open them through codepilot. A product
would keep this in a table next to its users.

A file is found among its own conversation's files before it is downloaded, never fetched by the
container and file ids the page sends. A download names a container, and the container is the
session's, so a file of anyone else's is simply not in the list. A task is checked through its
session too, which codepilot reads from its own record or with `Get`, so a task id from the
Activity tab is checked the same way as one from a chat.

**Files are downloads, never pages.** The bytes are whatever the agent wrote, and the agent read
whatever it was shown, so they are always sent as `application/octet-stream` and as an attachment,
with `X-Content-Type-Options: nosniff` and a `sandbox` content security policy. An `.html` or
`.svg` the agent was talked into writing is saved rather than opened on codepilot's origin. The
`Content-Disposition` carries the name twice: `filename*`, the name itself in UTF-8 as
[RFC 8187](https://www.rfc-editor.org/rfc/rfc8187) encodes it, which every current browser reads,
and `filename`, an ASCII stand-in for any reader that does not:

```text
Content-Disposition: attachment; filename="__.md"; filename*=UTF-8''%E6%8A%A5%E5%91%8A.md
```

Quotes, backslashes, percent signs and control characters cannot get through either form. The
zip of every file comes from the server, built by `SessionArchive`.

**The Activity tab follows the harness.** `StreamHarness` is one feed of every task on the
harness, other people's included. A text delta names an item and not a task, so the server has to
say which task each event belongs to: `uhpd` adds `response_id` and `session_id`, and
`Stream.NextInto` decodes them into `uhpgo.Event`. codepilot passes on an event only when its
session belongs to the user. The page comes back after a dropped connection with the last feed id
it saw; when that is older than the server still holds, codepilot opens the feed again from the
start and tells the page to clear what it shows first.

**The rest of the security is small and standard.** The sign-in cookie is 128 random bits, kept
server-side, `HttpOnly` and `SameSite=Strict`, and `Secure` everywhere but on a loopback address,
where the demo runs over plain HTTP. Go 1.25's `http.CrossOriginProtection` refuses a POST another
site's page started. The page loads its script and style from codepilot and nothing else, its
content security policy forbids inline script, and everything the agent says is put into the page
as text, never as markup.

## What it shows

- **`Stream`** relayed to a browser as it arrives, with `http.ResponseController` flushing each
  event, and keep-alive comments through a silence.
- **`ResumeStream`** with the original key and the last sequence number seen, and **`Get`** as
  the record that is always right when a stream cannot be rejoined.
- **`Cancel`**, and the difference between cancelling a task and closing a connection.
- **Idempotency** across a browser, a Go server and a UHP server, with a key derived per user from
  the page's own message id.
- **Sessions:** `ListSessions` with its cursor, `GetSession`, `SessionTurns`, and
  `previous_response_id` for a follow-up. `session_busy` as an answer to show, not an error to
  retry.
- **Files out:** `SessionFiles`, `Download` and `SessionArchive`, with a safe `Content-Disposition`.
- **`StreamHarness`** with `uhpgo.Event`, decoded by `Stream.NextInto`, and attributed per user.
- **Discovery first,** with a reason when a capability codepilot needs is false.
- **Go:** `net/http` with the 1.22 route patterns, `http.ResponseController`, `embed`, request
  contexts and `context.WithoutCancel`, `http.CrossOriginProtection`.

## What it costs

One task per message sent. A retry of the same message, a reload, a rejoin, a second tab, the
Activity tab, the sidebar and the files cost nothing more: none of them starts a task. Each task
is a full agent turn, and a harness such as Claude Code sends its own system prompt and tool
definitions with every one, so even a short answer costs a good deal more than a bare model call.
`--max-step` and `--timeout` bound each task.

## What it cannot do

- **Real sign-in.** Anyone who can reach the page can sign in as either demo user. The sign-in is
  the one part meant to be replaced, by your product's own. Sign-ins are kept in memory, so a
  restart signs everyone out. Over plain HTTP the cookie works only on a loopback address;
  anywhere else, serve codepilot over HTTPS.
- **Conversations started elsewhere.** A session started with `uhpc` or another client belongs
  to no codepilot user, so nobody can open it here.
- **Files in.** The agent writes files and the page downloads them. Attaching a file to a message
  (`files_input`) is not built.
- **Tool calls on every harness.** The page shows each tool call as it happens where the server
  reports them as output items: on `uhpd`, that is `claude-code` only. On the rest the answer
  arrives as text alone.
- **Markdown.** Answers are shown as plain text. Rendering markdown safely needs a sanitiser, and
  the example takes on no dependencies.
- **More than one harness for new conversations.** A follow-up stays on the harness its
  conversation started on, even after codepilot is restarted with a different `--harness`.
- **A big shared server's whole history.** The sidebar reads the server's session list and keeps
  the user's, stopping after 50 pages of 100. A product would keep the list in its own database.
- **Live text after the server restarts.** `uhpd` settles a task that was running when it stopped
  as `failed`, with reason `interrupted`, and forgets its keys, so the page gets that result
  rather than the rest of the answer.

## Tests

```bash
go test ./examples/codepilot
```

Free, with no model anywhere: the tests run against `fake_test.go`, a UHP server small enough to
read in one sitting, whose tasks move only when a test says so. They cover ownership on every
route, `Content-Disposition`, SSE framing, an answer streamed while it is written, a reload and a
fresh tab rejoining it, the fallback to `Get` when a rejoin is refused, a server that ignores
idempotency, a server that is down, Stop, a closed page, `session_busy`, retried messages,
cross-site and signed-out requests, the Activity tab's filtering and its gap, keep-alives, a
paged sidebar, discovery, and the state file.

## Idea from

HarnessRouter's
[Cursor-style coding app demo](https://github.com/HarnessRouter/starter-kit/tree/2d2bde548c05ba807ee468591922667825a46b9d/demos/01-cursor-coding-app),
which is MIT-licensed. The idea of a coding agent behind your own web app is that demo's, and is
credited here. The code is this repository's own. The demo calls HarnessRouter Cloud's paths
(`/{harness}/v1/responses`, `/v1/containers/…`); codepilot speaks plain UHP
(`metadata.harness_id`, `/v1/sessions/{id}/files`), so it runs against any UHP server.
