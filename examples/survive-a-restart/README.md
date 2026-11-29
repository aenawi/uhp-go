# survive-a-restart

A long job — an overnight refactor, a big batch — that carries on when the server restarts under
it, rather than starting again.

**The job.** Hand an agent work that takes hours, and deploy the server in the middle of it. The
turn that was running is cut short; the job is not lost.

When a UHP server stops part-way through a turn, it says so on the response: `failed`, with
`error.detail.reason: "interrupted"`, and what the cut left behind (Tasks §3.3). This program
follows the job, waits for the server to come back, and sends a `resume` item chained on the cut
turn. The job carries on in the same session: the agent is told, in the server's words, that it
was cut off, and gets the person's note after that. The job's own state is kept in a file, so this
program can be stopped and started again too.

## Run it

Start a server (see [Running a server for the examples](../ROADMAP.md#running-a-server-for-the-examples)):

```bash
go build -o bin/uhpd ./cmd/uhpd
UHP_API_KEYS=devkey UHP_WORKSPACE=$PWD/.scratch/uhp ./bin/uhpd

export UHP_BASE_URL=http://localhost:8080 UHP_API_KEY=devkey
```

Give it a job. From the repository's root:

```bash
go run ./examples/survive-a-restart --harness claude-code \
    "Move every payment handler into payments/, one file per handler, and update the imports."
```

While it runs, restart the server: press Ctrl-C in its terminal, or send it `SIGTERM` as a deploy
would, and start it again. A run looks like this. This one was against a real `uhpd` and a real
`pi` 0.84.3; the model behind it was a scripted stand-in that writes `progress-1.md`, then answers
slowly, and writes `progress-2.md` once it is told it was cut off. Everything around it is real,
including the restart. Ids are shortened:

```text
survive-a-restart: started resp_4df7f4fc… in session sess_ee63047f…
working working working working working working working working working working working working
survive-a-restart: resp_4df7f4fc… was cut short by the server: its files are as it left them; the step it was on may run again
survive-a-restart: the server is not answering (… connect: connection refused); waiting up to 15m0s for it to come back
survive-a-restart: the server is back
survive-a-restart: resuming it in session sess_ee63047f… (resume 1 of at most 5), with the note: "Carry on with the job from where you stopped. Check what is already done before you do it again."
survive-a-restart: resumed the job as resp_12f0f178… in session sess_ee63047f…
RESUMED-DONE: the job carried on after the restart and is finished.
survive-a-restart: the job is done: 2 turns in session sess_ee63047f…, resumed once
  1  resp_4df7f4fc…  cut short by the server, then resumed
  2  resp_12f0f178…  completed
survive-a-restart: the session's files: progress-1.md, progress-2.md
survive-a-restart: tokens: no turn reported its usage
```

On the stand-in's side, the resumed turn was sent the whole conversation so far — the request, the
call that wrote `progress-1.md` and its result — and then the server's words:

```text
Your previous turn in this conversation was cut off before it finished, because the server running
you stopped or restarted. The files in your working directory are as you left them. The step you
were taking when it stopped may or may not have finished: check what it already did before you
repeat anything that changes something outside your working directory. Carry on from where you
stopped; do not start the work again.

The request you were working on:
Run the long job: write progress-1.md, then progress-2.md.

The person adds:
Carry on with the job from where you stopped. Check what is already done before you do it again.
```

A stop and a crash look a little different. `uhpd` drains when it is told to stop: it stops each
agent gently, records the turn as interrupted, and tells the stream before it closes, so the
program reads the cut on the stream, as above. After a crash (`kill -9`) the stream just breaks.
The program reads the turn back once the server is up, and the next `uhpd` has marked it
interrupted at boot.

### Stop this program, and pick the job up

Ctrl-C stops following. It does not stop the job:

```text
survive-a-restart: stopped following. The job is still running on the server, and costs while it runs.
  pick it up again:  survive-a-restart --state survive-a-restart.json
  stop it:           uhpc cancel resp_5fb3d72e…
```

Run it again with no job, and it picks up the job in its state file. It follows the turn it was
following, or resumes it if the server cut it short in the meantime:

```bash
go run ./examples/survive-a-restart
```

A second Ctrl-C exits at once.

### Flags

| Flag | |
|---|---|
| `--harness` | the harness to run a new job on (required for one; `uhpc harnesses` lists them) |
| `--model` | a model other than the harness's default |
| `--task-file` | read the job from a file instead of the argument |
| `--instructions-file` | standing guidance for the job, sent with every turn, the resumes included |
| `--note` | what to tell the agent when it is resumed (a default is built in) |
| `--state` | the file the job is kept in (default `survive-a-restart.json`) |
| `--max-resumes` | how many times to resume the job before giving up (default 5) |
| `--wait` | how long to wait for the server to come back (default 15m) |

The exit status says how the run ended: 0 the job completed, 1 it ended another way or could not be
carried on, 2 nothing was started or followed, 3 this program stopped following and the job is
still running.

## How it works

1. **Discovery first.** The server must report `resume`; one that does not would only start a cut
   turn again, and the program says so before anything runs. It also needs `sessions` and
   `streaming`.
2. **The state file is written before anything is sent.** It holds a job id that names every
   idempotency key the job uses, so a request sent again — after a lost connection, or by this
   program after its own restart — is the same request. The file is replaced whole on every
   change.
3. **The first turn is streamed** under the key `survive-a-restart/<job>/start`, and the agent's
   text is printed as it arrives. Once the server names the turn, its id goes in the state file.
   A start the server does not answer — a connection that broke first, or a server error such as
   a `503` from a server with no free run slot — is sent again under the same key until `--wait`
   runs out. A refusal of the request itself is not sent again.
4. **When the turn ends, the program reads why.** `completed` ends the job. `failed` with
   `error.detail.reason: "interrupted"` is the server's cut, and is resumed. Anything else —
   `failed` for its own reasons, `cancelled`, `incomplete` — is the work's answer, and the program
   stops and says so.
5. **A broken stream is read back** with `GET /v1/responses/{id}`, as often as the server answers.
   A server that does not answer is waited for, up to `--wait`, by asking for its discovery
   document again.
6. **The resume** is chained on the cut turn, with the job's own model and instructions — a resume,
   like any follow-up, takes those from its request — and the note, under the key
   `survive-a-restart/<job>/resume/<cut turn>`. That key is the same however many times it is sent,
   by however many runs of this program.
7. **A resume the server refuses `409 resume_not_pending`** is read for why. `resumed` means a run
   of this program resumed it already and did not hear back, since a server that restarts forgets
   idempotency keys, so the program follows the turn that resume started: the newest turn after
   the cut that ran, passing by a record of a start that failed. `passed_over` means somebody
   else's task ran in the session after the cut, and the program stops rather than adopt it.
8. **At the end,** every turn in order, the session's files and the tokens the turns reported.

## What it shows

- **`Discover`** first, with a reason for each capability the job cannot do without.
- **`uhp.Resume`**, sent alone in `input` beside `PreviousResponseID`, and the two fields of
  `error.detail` a client reads before it resumes: `workspace` and `effects_may_repeat`
  (`uhp.InterruptedDetail`).
- **`uhp.CodeResumeNotPending`** and its `detail.state`, handled the two ways they need.
- **A job that outlives two processes:** the server's, which cuts the turn and settles it, and this
  program's, which keeps the job in a file and picks it up again.
- **Idempotency keys derived from the job,** not random per request, so a retry after any restart
  is recognised wherever the server still holds the key.
- **`Stream`** with **`Get`** when the stream breaks, and **`SessionTurns`** and **`SessionFiles`**
  to show the job carried on in one session.
- **Go:** a state file written to a temporary file and renamed over the old one, a second Ctrl-C
  that exits at once, and nothing outside the standard library and `uhp`.

## What it costs

A job with no restart starts one task. Each restart adds one: the resume, which carries on from
where the cut turn's conversation stopped rather than doing the job again. What the cut turn did
before the cut is paid for once; the model call that was running when it was cut is usually paid
for and lost, because a reply cut short is not in the agent's record. Reading a job back, waiting
for the server and picking a job up cost nothing.

The last line adds up the tokens the server counted for each turn. A turn cut short usually has no
count: Claude Code reports its totals when it finishes a turn, and this one was stopped first. The
line says how many turns reported one.

## What it cannot do

- **Resume a turn whose record is gone.** A task sent with `store: false` cannot be resumed, so this
  program never sends one. A job whose server lost its database cannot be resumed either.
- **Tell whether the last step ran.** `effects_may_repeat: true` means a tool that was running at
  the cut may run again: an email sent twice, a payment made twice. `uhpd` always says true. The
  agent is told to check before it repeats such a step; it cannot be made to.
- **List the files a crashed turn wrote.** `uhpd` records a turn's files when the turn ends. A stop
  that drains ends it, so its files are listed; after a crash they are on disk, and in front of the
  resumed agent, but listed as nobody's until a later turn changes them.
- **Always tell a repeat from a new request.** `uhpd` keeps idempotency keys in memory, so a
  restart forgets them. A resume sent again after one is refused `409` because the first ran, and
  the program follows that one instead (step 7). The first turn has no such check. It is sent
  again only when the server never named it, but if the server restarted in that moment the
  repeat starts the job again in a new session, while the first sits interrupted with whatever it
  had already done. The window is the time between the request and the server's first event.
- **Carry a job across servers.** The session, its files and the cut turn are on one server; a
  resume names a response on that server.

## Tests

```bash
go test ./examples/survive-a-restart/...
```

Free, with no model anywhere. The tests run against a small UHP server that can stop and start
again under a running job (`fake_test.go`): while it is down it drops every request, and when it is
back it reports the cut turn interrupted and has forgotten its idempotency keys, as `uhpd` does.
They cover:

- a crash mid-stream: waiting for the server, the resume chained on the cut turn with the note,
  the job's model, instructions and harness, under the key derived from the cut turn, and the job
  finished in one session, with each turn's words printed once;
- a stop that drains, read off the stream rather than a broken connection;
- this program picking up a job it was following, and resuming one the server cut while it was
  stopped, with the note given on that run;
- a resume an earlier run sent followed rather than refused, past a resume that never started, and
  a job passed over by another task stopping;
- a resume refused `503` by a busy server sent again under its key, and the job's own note kept
  when it is picked up without one;
- a turn that failed on its own not resumed, `--max-resumes`, and a server that does not come back
  within `--wait`;
- a first turn whose request never arrived, sent again under its key;
- Ctrl-C leaving the job running, on a broken stream and on an open one;
- a server without `resume` refused up front, a new job that would overwrite an unfinished one,
  and every flag that stops a run before it starts.

The same paths were run against a real `uhpd` and a real `pi` 0.84.3, with the model played by a
loopback stand-in, which costs nothing: a restart with `SIGTERM`, a `kill -9`, and Ctrl-C on this
program followed by picking the job up. Each finished with exit 0, after one resume in the first
two.

## Idea from

Tasks §3.3 of the specification, and the overnight jobs it was written for. The code is written
from the specification.
