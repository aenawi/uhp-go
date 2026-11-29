# ADR-0011: Every published version is served from one code path, and an optional capability is declined in the open

Date: 2026-11-28
Status: Accepted

## Context

This server implemented UHP `2026-08-11` and was pinned to the conformance suite at harnessrouter
`ae233fd`. By 2026-11-28 upstream had published four more versions — `2026-09-12`,
`2026-09-28`, `2026-10-04` and `2026-10-19` — and rewritten the pinned commit out of its
history, so `make conformance-drift` reported the pin `diverged`. The suite had grown from 64
checks to 111 and now validates every object against the `2026-10-19` schema, whichever version
a server says it serves.

Reading the four versions against this server found three kinds of change:

1. **Additions behind a capability.** Plugins, Environments and Memories are whole chapters;
   session branching, questions for the person (`input_requests`), `resume`, imported history
   (`input_history`), an idempotent harness create and harness retirement are capabilities
   inside existing chapters. Each is optional at every class. Together they are 43 of the
   suite's 111 checks, and every one of those checks opens by reading its capability from
   discovery and skips when it is not true.
2. **Changes every server meets.** Lifecycle §3 names the `incomplete` reasons (`max_steps`,
   not this server's `max_step`) and says a turn the server cut short is `failed` with
   `error.detail.reason: "interrupted"` — this server left such a task `in_progress` for ever.
   Lifecycle §2 requires every capability reported, false included. Sessions §3 asks turn items
   for `completed_at`. Errors §3 has twenty-nine new codes.
3. **Two tightenings.** Harnesses §5.1 makes a harness write refuse a field the object does not
   have and a default model its base does not run — both previously accepted behind a `200` —
   and requires that a harness read and sent back saves. VERSIONING reserves a tightening for a
   new version; upstream applied both to every version it serves and recorded that as a known
   compromise.

## Decision

### All five versions, from one code path, `2026-10-19` by default

Discovery lists `2026-10-19`, `2026-10-04`, `2026-09-28`, `2026-09-12` and `2026-08-11`, and a
request is answered in whichever it names. That is honest only because each is additive to the
one before, and every obligation the later ones add either sits behind a capability this server
reports false or is met by this server for every version. `uhp.Versions()` is the list; it is a
fact about the protocol — these types decode a document written to any of the five — and the
server serves exactly that list.

### A tightening applies from the version that made it

The two harness-write refusals apply to requests served at `2026-10-19` or later. A request
that names an earlier version is answered as that version was: an unknown field ignored, a bad
default model refused with the task-time code `model_unavailable` (this server already refused
it; only the code is new). The negotiated version travels in the request context
(`servedAtLeast`), so the rule is one comparison where it is applied.

Accepting the camelCase names a harness comes back with is not gated. It is a relaxation —
input that used to be ignored is now honoured — which VERSIONING allows within a version, and
gating it would keep the defect it fixes (a harness read and sent back silently reset) alive for
every client that names an older version.

### An optional capability is reported false, modelled anyway, and not claimed

This server implements none of the optional capabilities 2026-09-12 through 2026-10-19 added.
Each is reported `false` explicitly, as Lifecycle §2 requires. The `uhp` package models their
objects regardless — all ninety-nine — because it models the protocol, not this server
(ADR-0002), and a client of another UHP server is entitled to them.

The gate (`scripts/check-conformance.py`) accepts a skip as **not claimed** only when the check
belongs to one of those series, kept by hand in `OPTIONAL_SERIES` against the pinned suite, and
the measured server's own discovery document reports the capability `false`. Every other skip is
refused as before: a capability reported true must be measured, and a skip outside the optional
series — X-07 when the agent wrote no file — is a run to repeat. The floor counts passes, so
`full` is defended at 68 of 111, and the 43 not claimed are listed by capability in the gate's
output. (Those were the counts when this was decided. Since questions for the person were
claimed they are 70 and 41; [docs/conformance.md](../conformance.md) keeps the current ones.)

## Consequences

- **The headline changes shape.** "`full` 64/64, zero skipped" becomes "`full`: every check a
  `full` server must pass, passed; 43 optional checks not claimed". The suite's own JSON says
  `conformant: false` for any run with skips and `highest_class_passed: "extended"`; the
  difference between the suite's verdict and this gate's is exactly the 43, and
  docs/conformance.md says so rather than leaving a reader to reconcile them.
- **The gate has a list to maintain.** A new optional check is refused as a skip until someone
  reads it and adds it to `OPTIONAL_SERIES`; `test_conformance_scripts.py` pins the list at 43
  so it cannot grow by accident. That is the intended cost.
- **A client pinned to `2026-08-11` sees no tightening** and no new code, and the Go client asks
  for `2026-10-19` and falls back once to the newest version a refusing server lists, so
  `uhpc` keeps working against servers that never heard of the later versions.
- **Restarting is no longer silent.** Tasks a dead process left running are settled at boot,
  which assumes one `uhpd` per database — already true of session_busy, idempotency and
  cancellation, and now written down in docs/operations.md.

## Considered options

- **Stay on `2026-08-11`.** Permitted — VERSIONING keeps a published version servable — and
  the suite would still grade it against `2026-10-19`'s schema. Rejected because the
  every-server changes above are corrections this server needed anyway, and serving the newer
  version costs nothing once they are made.
- **Apply the tightenings to every version, as upstream did.** Simpler, one rule. Rejected
  because this server knows which version each request is in, so it can keep VERSIONING's rule
  instead of recording an exception to it.
- **Keep refusing every skip.** The gate would be red until all seven optional capabilities
  were built — Memories alone is a fifty-six-kilobyte chapter that needs an external provider —
  and a gate that is always red is one nobody runs.
- **Implement the optional capabilities first.** Each is a project in its own right, and none
  is required at any class. They stay open, as features, rather than as conditions on being
  current.

## Amendment, 2026-11-29: one optional capability is implemented, from the version that added it

Questions for the person (`input_requests`, Tasks §3.2) are implemented — see
[ADR-0012](0012-a-question-ends-the-turn-at-the-tools-result.md) — and discovery reports
the capability `true`. T-13 and T-14 are therefore measured, and the gate refuses them as it
refuses any skip of a capability reported true. The other eight stay as this record describes.

The rule above for tightenings is applied to the feature too, because a question changes what
`incomplete` means to a client. In `2026-08-11` an `incomplete` response says a budget stopped
the work, and only `2026-10-19` adds `input_required`. So a request served in a version from
before `2026-10-19` is not given the question tool. Its agent asks in prose and its task
completes, the way every task did in that version. The negotiated version reaches the service
as `CreateTaskRequest.WithoutQuestions`, the same comparison (`servedAtLeast`) the harness-write
refusals use. Such a request is refused an `input_response` item with `400 invalid_input`, as
every request was before this server asked anything. It still passes over a question an earlier
turn left standing, as any later turn does, so that question cannot be answered after a turn
has run past it.

## Amendment, 2026-11-29: a second one, `resume`

Resuming an interrupted turn (`resume`, Tasks §3.3) is implemented — see
[ADR-0013](0013-a-stop-drains-and-a-resume-carries-the-turn-on.md) — and discovery reports it
`true`, so T-15 is measured and the gate refuses a skip of it. The other seven stay as this
record describes.

The same rule applies to the item that asks for one: a request served in a version before
`2026-10-19` is refused a `resume` item with `400 invalid_input`, as every request was before
this server could resume anything. Nothing else depends on the version. An interrupted response
reads `failed` with a reason in every version, which is how this server already reported one,
and a client that never sends the item never meets the capability.
