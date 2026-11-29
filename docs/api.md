# The HTTP surface

Every endpoint this server answers, which request fields it reads, and how a client picks a dropped stream back up.

## UHP surface implemented

| Endpoint | Purpose |
|---|---|
| `GET /v1/uhp` | Capability discovery. Unauthenticated by design |
| `GET /v1/harnesses` | List configured harnesses |
| `POST /v1/harnesses` | Create a harness — `422 unsupported_base` if the base cannot be run; see [Harness writes](#harness-writes) for what else is refused |
| `GET /v1/harnesses/{id}` | One harness |
| `PUT /v1/harnesses/{id}` | Replace a harness's mutable configuration; `id`, `base` and `createdAt` are immutable. A harness read and sent back saves |
| `PATCH /v1/harnesses/{id}` | Merge into it, leaving unsent fields alone. An extension; §5.2 defines only the PUT |
| `DELETE /v1/harnesses/{id}` | Delete a harness; its sessions and responses are kept |
| `GET /v1/harnesses/{id}/skills/{skill_id}/files` | A skill's complete folder, nested and binary members included |
| `GET /v1/harnesses/{id}/models` | Models for one harness, with computed availability |
| `GET /v1/harnesses/{id}/events` | Live SSE feed of every task on that harness; resumable with `Last-Event-ID` |
| `GET /v1/models` | Model catalogue by backend |
| `GET /v1/sessions` | List sessions; cursor paging via `limit`, `cursor`, `harness` |
| `GET /v1/sessions/{id}` | One session |
| `GET /v1/sessions/{id}/turns` | A session's ordered task history |
| `GET /v1/sessions/{id}/files` | Every artifact of a session, including earlier tasks' |
| `GET /v1/sessions/{id}/files/archive` | The same artifacts as one zip |
| `POST /v1/sessions/{id}/cancel` | Stop whatever is running in a session |
| `POST /v1/sessions/{id}/share` | Publish a read-only link to a session. Idempotent: a second call returns the same share |
| `GET /v1/sessions/{id}/share` | The share this session has, or `404 uhpgo_share_not_found` |
| `DELETE /v1/sessions/{id}/share` | Revoke the link. §5 requires revocation and names no endpoint; this path is ours |
| `GET /v1/shares/{share_id}` | The shared session and the harness that ran it. **Unauthenticated** |
| `GET /v1/shares/{share_id}/turns` | The shared session's history. **Unauthenticated** |
| `GET /v1/shares/{share_id}/files` | The shared session's artifacts. **Unauthenticated** |
| `GET /v1/shares/{share_id}/files/{fid}/content` | One shared artifact's bytes. **Unauthenticated** |
| `DELETE /v1/sessions/{id}` | Dispose of a session: its turns, its working directory, and any run in flight. **Does** stop the work. Revokes its share |
| `DELETE /v1/traces/{id}` | The older path for the same operation (Sessions §6 keeps it as an alias); same handler |
| `POST /v1/responses` | Create a task (`stream:true` for SSE, else blocks until terminal). Honours `Idempotency-Key` |
| `GET /v1/responses/{id}` | Retrieve a task's current state and output |
| `GET /v1/responses/{id}/input_items` | The input a task was created with, verbatim |
| `DELETE /v1/responses/{id}` | Forget a task. Does **not** stop one that is running |
| `POST /v1/responses/{id}/cancel` | Cancel an in-flight task |
| `POST /v1/files` | Upload a file for use as task input (`multipart/form-data`) |
| `GET /v1/containers/{cid}/files/{fid}/content` | Download an artifact as raw bytes |
| `GET /v1/containers/{cid}/files/{fid}/pdf` | Rendered preview — always `501 preview_unavailable` |
| `GET /healthz` | Liveness probe |

Every capability of `2026-08-11` is implemented ([#57](https://github.com/aenawi/uhp-go/issues/57)
was the last one absent). Of the nine that `2026-09-12` through `2026-10-19` added, two are:
`input_requests`, a task that ends on a question for the person — see
[Questions for the person](#questions-for-the-person) — and `resume`, carrying on a task the
server cut short — see [Resuming an interrupted turn](#resuming-an-interrupted-turn). The
other seven are not — `plugins`, `environments`, `memories`, `session_branching`,
`input_history`, `harness_idempotency`, and `harness_retirement`, which is `false` because a
deleted harness's sessions are kept — and discovery reports each of them `false` rather than
leaving it out.
Each is optional at every class; see
[ADR-0011](adr/0011-every-published-version-from-one-code-path.md). Three of the implemented
ones are computed from configuration rather than asserted, so
what discovery reports depends on how the server was started: `files_input` and
`files_output` are `true` only when `UHP_WORKSPACE` is set, because both need a per-session
working directory, and `session_sharing` is `true` only when `UHP_SESSION_SHARING` is,
because it is the one capability that makes this server answer a request carrying no
credential. See [Files](files.md), [Harness management](harnesses.md) and
[Session sharing](session-sharing.md).

## Versions

`GET /v1/uhp` lists every published version — `2026-10-19`, `2026-10-04`, `2026-09-28`,
`2026-09-12` and `2026-08-11` — and a request is answered in the one its `UHP-Version` header
names, or in `2026-10-19` when it names none. Every response says which in its own
`UHP-Version` header; a version this server does not know is `400
unsupported_protocol_version` with `detail.supported`. All five come from one code path,
because each is additive to the one before. The two rules `2026-10-19` tightened — the harness
writes below — apply to requests in `2026-10-19` and not to earlier ones.

## Harness writes

A create, a replace and a patch take the `HarnessCreate` names (`default_model`,
`system_prompt`, `mcp_servers`, `disabled_tools`, `max_step`, `timeout_seconds`) and also the
camelCase names the harness comes back with (`defaultModel`, `systemPrompt`, …); when a body
carries both spellings of one field, the snake_case one wins. What a harness comes back with
and a write cannot change — `id`, `object`, `createdAt`, `baseLabel`, and this server's
`models`, `capabilities` and `status` — is accepted and ignored. So a harness read with `GET`
and sent back with `PUT` saves, as Harnesses §5.1 requires; before, it answered `200` and
quietly reset every field whose name differs between the two shapes.

On `2026-10-19`, two more things are refused with `422` and nothing is written:

| Sent | Answer |
|---|---|
| a field the harness object does not have | `invalid_input`, `param` naming it, the message naming the nearest field (`'system_promt' (did you mean 'system_prompt'?)`). The value is never repeated |
| a `default_model` its base does not run | `model_not_available`, `param: "default_model"`, `detail.offered` listing what the base does run. An update that leaves the model as it was is not checked again, so a harness on a model its base has since dropped can still be renamed |
| a non-empty `plugins` or `environment` | `invalid_input`: fields the object has and this server cannot keep, because it reports `plugins` and `environments` false. Empty is accepted |

A request that names an earlier version gets that version's answers: an unknown field is
ignored, and a default model the base does not run is `422 model_unavailable`, the code that
version has for it.

Harness ids are `chrn_`-prefixed. The ones this server is started with derive theirs
deterministically from the base name, so they survive a restart; a harness created over
the API is given a random one and kept in the harness store, so it survives a restart too.
The friendly base name is accepted as an alias wherever a harness id is expected, so
`{"harness_id": "claude-code"}` works as well as the canonical form.

Request body is intentionally OpenAI-Responses-shaped (`input`, `model`, `stream`,
`previous_response_id`, `instructions`, `store`, `timeout_seconds`, `metadata`), with
`metadata.harness_id` as the UHP extension that
selects which harness runs the task. It is optional: Tasks §1.2 requires a server to pick a
default when it is absent and to report which one it picked, so `{"input":"hi"}` is a
complete request and the response names the harness that served it. The default is
`UHP_DEFAULT_HARNESS` if set, otherwise the sole *ready* harness. With several ready and
none configured there is no honest guess, and the refusal lists the ids to choose from. Continuing a conversation is done by setting
`previous_response_id` to a prior task's `id` — the router resolves the underlying session
and, where the harness supports it, its native session/thread id (`--resume`, `--session`, etc.).
A follow-up that names no harness runs on its session's, whatever the default: Sessions §1
says a continuation uses the same harness, so there is nothing to choose.

`model` is optional, and the response names one either way. Omit it and the harness runs on
its own default; the response reports that default rather than an empty string, because a
client that pinned nothing has no other way to learn what served it. Where the runtime says
which model it is running — `claude-code`, `grok-cli` and `pi` each do, on their own output
— the response carries what was read rather than what was assumed. No captured line of
`codex` or `opencode` names a model, so for those two it stays the advertised default, and
a harness advertising no models at all reports no model rather than a guessed one. Naming a
model leaves it untouched: `model` comes back as you spelled it, and
`metadata.requested_model` is absent because there was no substitution to report.

### Which request fields are read

The schema's `CreateResponseRequest` has fourteen properties since `2026-10-19` added
`branch`. This server reads ten and drops four, which is what Tasks §1.1 asks of it: every
field but `input` is optional, and a server MUST ignore one it does not implement rather than
reject it.

| Field | What it does here |
|---|---|
| `input` | The work. A string, or the item array — `input_text`, `input_file`, `input_image` |
| `model` | Optional; the response names one either way — see above |
| `metadata` | Yours, plus `harness_id` on the way in and this server's own keys on the way out |
| `stream` | SSE instead of one JSON object |
| `previous_response_id` | Continues that response's session |
| `instructions` | Appended to the harness's standing instructions, for this task only — never replaces them |
| `store` | `false` drops the response once the run is terminal; the answer still arrives once |
| `timeout_seconds` | Narrows the wall-clock budget, never widens it — see [Task budgets](operations.md#task-budgets) |
| `max_step` | Narrows the step budget, never widens it — see [Step budgets](operations.md#step-budgets) |
| `background` | `true` answers the POST as soon as the task is accepted, instead of holding it open |
| `max_output_tokens`, `tools`, `include` | Accepted and **declined** — this server will not implement them, and each is named in `metadata.ignored_fields`. See [ADR-0007](adr/0007-a-declined-field-is-not-a-pending-one.md) |
| `branch` | Accepted and **pending**: it asks for `session_branching`, which this server reports `false` and has not decided against. Sessions §1.1 lets such a server continue the original session, which it does, and `branch: true` is named in `metadata.ignored_fields` so the client is told. `false` and `null` ask for nothing and are not named |

`input` also takes the two items `2026-10-19` added: an `input_response`, the answer to a
question the previous response ended on — see [Questions for the person](#questions-for-the-person)
— and a `resume`, carrying on a response the server cut short — see
[Resuming an interrupted turn](#resuming-an-interrupted-turn).

The declined row is the one worth reading twice. A *declined* field is a decision that will
not be revisited without a reason, not work somebody has yet to do. `max_step` left the list
by being implemented ([ADR-0009](adr/0009-a-step-is-one-tool-call.md)); `background` did the
same before it (ADR-0005); `branch` is the one *pending* entry, and leaves the same way if
branching is built. All of them look identical to a caller, which is why the distinction
lives in the code and in ADR-0007 rather than on the wire.

Dropping a field at all is specified behaviour;
dropping it silently was not, and a caller that set `max_output_tokens` to cap its spend got
uncapped work and no way to learn why. So a response now says which of its fields were
dropped:

```json
{ "metadata": { "session_id": "sess_…", "ignored_fields": ["max_output_tokens", "tools"] } }
```

The key is absent when nothing was dropped, so its presence is the signal. Only fields this
server knows and does not act on appear: an unrecognised field is ignored without being
named, because §1.1's ignore-don't-reject rule is what lets a newer client talk to an older
server and naming every unknown field would turn that into a stream of warnings about valid
protocol. A `null` value asks for nothing and is not reported. This is an extension rather
than protocol — see [ADR-0004](adr/0004-ignored-fields-are-declared-in-metadata.md) —
so a client must not read its absence from some other conformant server as "nothing was
dropped".

**The same caveat covers `metadata.timeout_seconds` and `metadata.max_step`**, which report
the budgets actually applied. All three keys are this server's own: the schema has nowhere on
a response to put them, `metadata` is the open object they fit in, and none of the three is
something another conformant server owes you. Read their absence elsewhere as "this server
does not say", never as "there was no bound". Naming one extension key and leaving two
undisclosed would make the inconsistency the rule.

**`background: true` answers the POST at acceptance and leaves the run going.** The body is
the response object as it stands — normally `status: "in_progress"`, with an empty `output`
and its `id`, `metadata.session_id` and `metadata.timeout_seconds` already filled in (plus
`metadata.max_step`, when the task asked for a step ceiling). Two
ways to collect the result, both of which the server already had:

```bash
# start it, and carry a key — the second recipe below needs one, and Errors §4 asks for
# one on every POST /v1/responses anyway
curl -H 'Idempotency-Key: k1' -d '{"input":"…","background":true}' "$UHP/v1/responses"

# 1. poll the read endpoint, which answers mid-run and every read after
curl "$UHP/v1/responses/resp_…"

# 2. or repeat the POST with that same key and stream: true — the retry is handed the
#    first request's own run, so the stream replays from response.created
curl -N -H 'Idempotency-Key: k1' -d '{"input":"…","background":true,"stream":true}' \
  "$UHP/v1/responses"
```

The key is what makes the second recipe follow the first task rather than start a second one:
without it, or with one this server has forgotten, that curl is a fresh POST — a second CLI
run, or `session_busy` if it lands in the same session.

With `stream: true` it streams exactly as it always did, and the field is honoured rather
than dropped: a stream is a held-open POST by construction, and everything else `background`
asks for is already true of one — the run is detached and survives a disconnect, the response
is readable by id while it runs, and the stream is rejoinable from a `Last-Event-ID`.

**A background POST is refused when the response it names will not be retained and it is not
streaming**, `400 invalid_input` with `param: "background"`: the record is dropped when the
run ends and the request will not be there to receive it, so the answer would be delivered
nowhere. Sending `background: true` with `store: false` and no `stream` is the direct way to
get that. The rule is about the *accepted task* rather than the body, which matters in one
place: an idempotent retry need not repeat `store: false`, so `{"background": true}` against
a key naming an unretained run is refused too — and a retry whose run has already finished is
answered with the result instead, because Tasks §6 owes it that. See
[ADR-0005](adr/0005-background-answers-at-acceptance.md).

**`instructions` are added to the harness's, not swapped for them.** The prompt is composed
standing-block, then the task's instructions, then the input. A harness's standing block is
where a tool restriction lands when the runtime cannot enforce it natively, and Harnesses
§4.3 forbids dropping such a restriction — so a request able to replace the block would be a
request able to switch off an operator's configuration by sending one field. They apply to
the task that sent them and do not carry into the next turn of a session.

**`store: false` means the response is not kept, not that it is not delivered.** The record
lives while the run needs it and is dropped when the run reaches a terminal state, so the
client is answered in full exactly once — in the POST body, or in the terminal stream event
— and after that `GET /v1/responses/{id}` is `404 response_not_found`, the response is not
one of its session's turns, and it cannot be a `previous_response_id`. Tasks §4 makes that
`404` a MAY, which is what permits honouring the field at all. The session survives, because
it owns the working directory and the harness binding; the run's artifacts survive on disk,
because `store` is about response retention and not about erasing files. An `Idempotency-Key`
retry is the one read that still answers, because Tasks §6 requires a retry to be given the
first request's answer.

### What a turn item carries

`GET /v1/sessions/{id}/turns` — and `GET /v1/shares/{share_id}/turns`, which renders the
same objects to whoever holds the link — answers items shaped by Sessions §3:

| Field | |
| --- | --- |
| `id` | the turn's response id. **Required by §3.** `GET /v1/responses/{id}` returns the turn in full; everything else here is a summary |
| `status` | the response's status. **Required by §3** |
| `user` | the input that opened the turn |
| `assistant` | the text the agent answered with |
| `files` | what the turn wrote, as the schema's six-property file object. Always an array, empty when the turn wrote nothing |
| `model` | what served the turn. An extension, kept because a session may span models |
| `created_at` | when the turn began, Unix seconds |
| `completed_at` | when it ended, Unix seconds; `null` while it runs. A SHOULD since `2026-10-19` |

`tools` is not answered. §3 asks for it as a SHOULD. On `claude-code` a turn's tool calls are
on its response instead — see [Tool calls](#tool-calls) — and the other four bases count calls
without naming them, so the field would be full on one base and an empty array, which says
"called no tools", on the rest. A turn is also what a share publishes, and a tool's arguments
and output are the agent's working material rather than the conversation.

`files` carries `id`, `container_id`, `filename`, `bytes` and `created_at` but not the
`download_url` and `mime_type` that `GET /v1/sessions/{id}/files` adds. The ids are enough
to ask that endpoint, and rendering one file two ways would leave a client deciding which
is authoritative.

**Three fields are deprecated and still answered.** `response_id`, `input` and `output` are
the names this server used before Sessions §3 described the shape — its items were
`object` with `additionalProperties: true`, so there was nothing to mirror. They hold
exactly what `id`, `user` and `assistant` hold, and they go in a later release: `uhpc` is
installed separately from `uhpd`, so a client is routinely a version behind a server, and
the rename that added the specified names is not the release to remove the old ones in.
Which release, and what removing them touches, is
[#105](https://github.com/aenawi/uhp-go/issues/105).

### Tool calls

On `claude-code` a task's response carries each tool call the agent made as a
`function_call` item — `call_id`, `name`, `arguments` as a JSON string — and its result as a
`function_call_output` with the same `call_id` (Tasks §3.1). A stream carries both as output
items, the call's arguments in one `response.function_call_arguments.done` (Streaming §2.5).
The answer text stays one `message` item, which may finish after the calls it mentions:
Streaming §3 lets items complete out of order. Claude Code's `ToolSearch`, which only loads
a deferred tool's definition, is neither reported nor counted. The other four bases count
their calls for `max_step` and report none of them yet.

A harness's MCP servers are granted on `claude-code`: their tools are allowed for the run
(`--allowedTools mcp__<server>__*`) and nothing else is, because in `-p` mode Claude Code
refuses a tool nobody granted. Before this, a configured server connected and then had every
call refused on a host whose own settings did not already allow it.

### Questions for the person

A task can end on a question for the person, and the next task answers it (Tasks §3.2,
capability `input_requests`). On `claude-code` the agent is given a tool named `ask_user`,
and calling it is how it asks: a choice between options, a yes or no before a step that cannot
be undone, a value it must not guess, or a secret. The harnesses that can ask list
`input_requests` in their `capabilities`; on the other four bases an agent that needs to ask
does so in prose and its task completes, as it always has.

A task that asks ends `incomplete`, with `incomplete_details.reason: "input_required"`. Its
last output item is the question:

```json
{ "id": "inreq_5c0f…", "type": "input_request", "status": "completed",
  "kind": "confirm", "prompt": "Delete the 14 logs older than 30 days?",
  "options": [ { "id": "yes", "label": "Yes" }, { "id": "no", "label": "No" } ] }
```

and its message ends with the same question as text, options and all, so a client that
renders only messages still shows it. `kind` is `choice`, `confirm`, `free_text` or `secret`.
A `confirm` the agent asked without options is given `yes` and `no`, so a choice and a
confirm always carry the ids an answer is one of. `expires_at` is there when the agent gave
the question a lifetime.

The answer is an `input_response` item, chained on the response that asked:

```json
{ "previous_response_id": "resp_…",
  "input": [ { "type": "input_response", "input_request_id": "inreq_5c0f…", "answer": "yes" } ] }
```

It runs as a normal continuation of the session. The harness is given the question with the
answer, as the person's reply, so it does not depend on remembering that it asked. Text items
beside the answer reach it too, after the answer. An answer is refused for what is wrong with
it, and nothing runs:

| Status | Code | When | `param` |
|---|---|---|---|
| `400` | `invalid_input` | no `previous_response_id`, a second `input_response`, no `input_request_id`, the item inside a message or carrying `content`, or a request served in a version before `2026-10-19` | the field |
| `409` | `input_not_pending` | the response asked no question by that id, or it was answered, passed over or let expire. `detail.state` says which | `input[i].input_request_id` |
| `410` | `input_request_expired` | the answer came after `expires_at`. Send a new task and the agent asks again | `input[i].input_request_id` |
| `422` | `input_response_invalid` | the answer does not fit: not one of the option ids, blank text, or not a string. `detail.options` lists the ids. The question is still waiting | `input[i].answer` |

Anything else chained on a response with a pending question is a normal task that passes the
question over, and the new response names it in `metadata.voided_input_requests`. The same
question answered afterwards is `409 input_not_pending`. A question is answered once: a
continuation holds its session from the moment it is resolved until its run is registered,
so two requests cannot both take one question, and the second one is told `409 session_busy`.

**A `secret` answer is kept out of the conversation.** It reaches the agent in an environment
variable its prompt names (`UHP_ANSWER_…`), set for that one turn and gone afterwards. The
answer's item is `"[redacted]"` in the task's `input_items`, replaced whole whatever its keys
look like. The prompt carries only the variable's name. Should the agent print the value anyway,
every occurrence in a turn's text, tool calls, tool results, errors and any later question is
masked before it reaches an event, the stored response, a read or a share — including one split
across two streamed fragments. That holds for the answering turn and for every later turn in the
session, because a value the agent printed is in the transcript those turns resume. The server
remembers a session's secrets in memory and nowhere else, so after a restart a later turn is no
longer masked, and a deleted session's secrets are forgotten. What the agent writes into a file,
its name or its contents, is the agent's and is not masked.

Two kinds of task are not given the tool, and an agent on one asks in prose. A task sent with
`store: false` is gone the moment it ends, so a question it ended on could never be answered.
A request served in a protocol version from before `2026-10-19`, which is where questions
arrived, runs as that version's tasks did ([ADR-0011](adr/0011-every-published-version-from-one-code-path.md)).

How the turn ends, and what it costs: the server, not the model, ends the turn, at the tool's
result rather than at the call. It stops `claude` with `SIGTERM`, which Claude Code handles by
saving its session, and kills it only if it has not exited within five seconds. A kill would
leave the answering turn nothing to resume — see
[ADR-0012](adr/0012-a-question-ends-the-turn-at-the-tools-result.md). Claude Code usually asks
the model for its next step the moment the tool answers, so that one request is usually sent
and then cut short. Text that arrived before the stop stays on the response, ahead of the
question. The asking turn's `usage` is often `null`: Claude Code reports its totals when it
finishes a turn, and this one is stopped first.

### Resuming an interrupted turn

A task that was running when the server stopped — a deploy, a restart, a crash — is not
lost: it can be carried on (Tasks §3.3, capability `resume`).

A turn comes to be interrupted one of two ways. On `SIGTERM` or `SIGINT`, `uhpd` closes its
listener and **drains**: every running task's harness is sent `SIGTERM`, which a CLI handles
by saving its own session, and is killed only if it has not exited within five seconds. Each
of those tasks ends `failed` with the error below, on its stream as well as in the store, and
`uhpd` exits once they have, waiting at most 15 seconds. After a **crash** nothing runs at
the moment the process dies, so the next `uhpd` marks those tasks the same way at boot,
before it serves anything. See [operations.md](operations.md#when-the-server-restarts-mid-task).

```jsonc
{ "status": "failed",
  "error": { "type": "harness_error", "code": "harness_error",
             "message": "This task stopped before it finished because the server running it stopped or restarted. …",
             "detail": { "reason": "interrupted", "workspace": "kept", "effects_may_repeat": true } } }
```

`workspace` is `kept` when the session's working directory is on disk, which it is unless
something removed it, `lost` when it is gone, and absent without `UHP_WORKSPACE`.
`effects_may_repeat` is always `true`: nothing records whether a tool call was in flight at
the cut, so a tool with an outside effect may have run.

To carry it on, chain a `resume` item on it, alone in `input`:

```json
{ "previous_response_id": "resp_…",
  "input": [ { "type": "resume", "note": "carry on, but skip the slow tests" } ] }
```

It runs as a continuation of the session, on the session's harness, and the harness is
resumed into its own session the way every follow-up is (`--resume`, `--session-id`, …). It
is told, in the server's words, that its last turn was cut off; what the interruption says of
its files; that the step it was on may have happened, so it checks before repeating anything
with an outside effect; and to carry on rather than start again. Then comes the request the
cut turn was working on, up to 4,000 characters of it, because the harness's own record of
the conversation may not have survived; a turn that was itself a resume is reminded of the
request the job began with. Last comes the note, as the person wrote it. A resume takes
`model`, `instructions` and budgets from its own request, as any follow-up does; the cut
turn's are not carried over.

A resume is single-use, and is refused for what is wrong with it; nothing runs:

| Status | Code | When | `param` |
|---|---|---|---|
| `400` | `invalid_input` | no `previous_response_id`, anything beside the `resume` in `input`, a second `resume`, the item inside a message or carrying `content`, a `note` that is not a string, or a request served in a version before `2026-10-19` | the field |
| `404` | `response_not_found` | `previous_response_id` names no response | — |
| `409` | `resume_not_pending` | the response was not interrupted (`detail.state: "not_interrupted"`), or a later task already resumed it (`"resumed"`) or ran after it (`"passed_over"`). Read the session: retrying will not help | `previous_response_id` |

Anything else chained on an interrupted response is a normal task, and passes the cut turn
over: a resume after it is `409`. A resume that never started — the CLI would not run —
resumed nothing, and the turn can still be resumed. An `Idempotency-Key` on a resume is
honoured as on any task: a retry with the same key is answered with the first resume's
response rather than refused. Keys live in memory, so one does not outlive a second restart.

A task sent with `store: false` cannot be resumed: its record goes when it ends, and an
interruption is an ending. The drain delivers its interrupted ending on its stream first. After
a crash, the files the cut turn wrote are on disk and in front of the resumed agent, but not in
`GET /v1/sessions/{id}/files`: a turn's files are recorded when it ends, which a drain does and a
crash does not.

### Capabilities are enforced, not decorative

Every harness object carries a `capabilities` list, and discovery hands that list to a
client before it sends anything. That makes it a promise, so the router keeps it or refuses
the request that takes it up:

- `previous_response_id` on a harness that does not advertise `sessions` is refused with
  `422 uhpgo_capability_unsupported`. It used to be accepted, and the harness was then
  started with no resume flag and no memory of the previous turn — a fresh conversation
  answered `200` and presented to the client as a continuation.
- A cancel for a harness that does not advertise `cancellation` is refused the same way,
  rather than answering `200` while the agent keeps running and keeps spending money.

Both refusals name the capability in `error.detail`, so a client can match them against the
list it already holds. Cancelling an already-terminal task or an idle session still
succeeds whatever the harness advertises (Sessions §4): there is no work to stop, so
nothing is being promised that cannot be delivered.

Every base shipped here advertises `sessions`. `grok-cli` was the last holdout and
stopped being one in issue #34: grok 1.0.5 puts a `session_id` on every line of
`--output-format streaming-messages-json` and resumes it with `--resume`, so both halves
of the capability now exist where before neither did.
That is the only entry in the list a declaration decides. Four of the seven capabilities are
not the CLI's to claim and no declaration names them:

- `cancellation` belongs to the shared runner — every harness runs in its own process group
  and is stopped by killing it — so every base advertises it, including any you add.
- `files_in` and `files_out` belong to the router. It writes a task's attachments into the
  session working directory before the run and diffs that directory afterwards for
  artifacts, and neither step asks the adapter anything. So every base advertises both,
  wherever both are true. The declarations used to say otherwise — `pi` claimed neither and
  `grok-cli` claimed no output, while both did both.
- `input_requests` follows from the mechanism being wired: a base that can be given the
  `ask_user` tool and names the call in its output gets it, which today is `claude-code`
  alone. The router takes it off again on a server that cannot start the tool, so a harness
  never lists it while discovery reports `input_requests: false`.

**The per-harness list and the discovery document answer the same question.** `files_in` and
`files_out` on a harness are computed from the same configured workspace that
`files_input`/`files_output` are computed from in `GET /v1/uhp`, so the two cannot disagree:
start `uhpd` without `UHP_WORKSPACE` and no harness advertises either, discovery reports both
`false`, and a task carrying a file is refused with `501` rather than having its attachment
silently dropped. A harness never claims a file capability the deployment it is running on
would refuse.

A stream that has gone 15 seconds with nothing to send writes an SSE comment line
(`: keep-alive`). UHP tells clients to time a stream out on inactivity rather than on total
duration, and an agent that thinks for two minutes before its first token would otherwise
look exactly like a dropped connection. A comment carries no data and is discarded by any
conformant SSE client, so nothing downstream has to know about it.

## Reconnecting

A dropped connection never aborts a task — the supervisor owns the run, and a disconnect
only unsubscribes. Getting the rest of the answer afterwards is what this section is about.

Every event on every stream carries an SSE `id:` line holding its `sequence_number`. Send
that back as `Last-Event-ID` and the stream resumes at the event *after* it; nothing the
client already saw is replayed.

**Following a harness.** `GET /v1/harnesses/{id}/events` is a live feed of every task
running on one harness, not just the one you started:

```bash
curl -N http://localhost:8080/v1/harnesses/claude-code/events \
  -H "Authorization: Bearer devkey" -H "Last-Event-ID: 41"
```

A feed numbers its own stream, because it multiplexes many tasks and each task numbers
from zero — so the ids on a feed are the feed's, not any task's. Each event carries
`response_id` and `session_id` so it can be attributed; a `response.output_text.delta`
names an item, not a response, and two tasks writing at once would otherwise be one
interleaved text with no way to separate them.

A feed keeps a **reconnection window, not a history**: at least the last 512 events per
harness. That covers the seconds between noticing a dead socket and dialling again. Omit
`Last-Event-ID` and you get everything still in the window; send one older than it and the
request is refused with `400 uhpgo_event_gap` and `detail.oldest_retained`, rather than
answered from wherever the log now starts — a silently later event is a gap the client has
no way to see. A subscriber that falls behind *while reading* gets the same thing as an
`error` event before its stream ends — that one carries an empty `id:`, which clears the
client's resume point so its automatic reconnection is served from the window rather than
refused for the same gap forever. An id past the end of the stream is refused too, with
`detail.next_sequence_number`: nobody can have seen an event that was never produced.
Deleting a harness ends the streams following it.

**Following one task.** A task's own log is retained in full for the life of the task, so
there is no window to fall out of. Reconnect by repeating the `POST /v1/responses` with the
original request's `Idempotency-Key` plus a `Last-Event-ID`; the retry starts nothing and
resumes the first request's stream. A `Last-Event-ID` whose key this server does not
remember — absent, or expired — is refused, because that request would start a fresh task
whose stream begins at 0 and skipping into it would swallow the beginning of a stream the
client has never seen.

There is no capability flag for any of this. The capability vocabulary is the
specification's, and inventing a key for it would be a dialect no other implementation
speaks; the `id:` lines on the wire are how a client discovers resumption is on offer,
which is how SSE answers that question everywhere else.

## Idempotency

**Put an `Idempotency-Key` on every retry of `POST /v1/responses`.** Without one, a retry
after a timeout runs the task a second time — and the first may still be running, editing
the same files in the same working directory. Errors §4 calls this the single most damaging
mistake a UHP client can make.

```bash
KEY=$(uuidgen)
curl -s http://localhost:8080/v1/responses -H "Authorization: Bearer devkey" \
  -H "Content-Type: application/json" -H "Idempotency-Key: $KEY" \
  -d '{"input":"refactor the parser","metadata":{"harness_id":"codex"}}'
# time out, retry with the same $KEY → the same response, not a second run
```

A repeat of a key returns the first request's response and starts nothing. If the first
request is still running, the repeat **waits for it** rather than being refused: Tasks §6 is
explicit that a slow answer beats running expensive, side-effecting work twice, so a retry
arriving into its own in-flight first attempt is answered with that attempt rather than with
`409 session_busy`. Both forms work — a non-streaming retry blocks until the original is
terminal, and a streaming one replays the original's events, with the same sequence numbers,
from the beginning.

The answer is bound to the key, not to the body. A key sent with different input still gets
the first request's response, which is what §6 requires and is the reason to generate a
fresh key per logical request rather than per client.

Keys are kept for 24 hours **after the run they started is terminal**, not after the request
that sent them. An agent can work for longer than a day, and dating the key from the request
would mean the retry that finally came to collect the result is the one that finds the key
expired and starts the work again. Keys live in memory and do not survive a restart, so a
retry that arrives after one runs the work again. That is now the weaker half: with `UHP_DB`
set the response the key would have pointed at is still there, and only the key is missing.
Moving keys into the same store is its own issue.

A request that never started anything — an unknown `harness_id`, a full server answering
`503` — leaves its key free. Errors §4 tells a client to retry those *with the same key*,
and a key bound to the refusal would answer the retry with the same refusal for a day.
