# Upstream work

Patches and probes aimed at [HarnessRouter/harnessrouter][hr], the repository that holds the
specification, the schema and the conformance suite. They live here rather than in a scratch
directory because the first version of the patch below was written, measured, and then lost
before anyone said the word — see [#66][i66].

Nothing here is built, tested or vetted by this repository's CI. It is not Go, and it is not
part of the server.

## `session-sharing-checks.patch`

Seven Full-class conformance checks (`R-01`…`R-07`) for Sessions §5, session sharing —
the one Full chapter the published suite does not test at all. Proposed upstream as
[harnessrouter#44][i44]; **not yet accepted**, so this is a proposal, not a dependency.

Apply against a checkout of the suite:

```sh
git -C ~/src/harnessrouter apply /path/to/uhp-go/docs/upstream/session-sharing-checks.patch
```

`295 +` to `protocol/conformance/uhp_conformance/checks.py`, no other file touched. If it is
accepted, `full` moves from 52 checks to 59, and `CONFORMANCE_FLOOR` and the recorded scores in
[../conformance.md](../conformance.md) move with it.

Why §5 needs checks that are mostly about refusals, and the four specification gaps that stop
some of them asserting outright, are argued in [#44][i44] and not repeated here.

## `share-defect-stub.py` and `share-defect-matrix.py`

The half that makes the patch worth reading. A check that only ever passes proves nothing —
D-05 passed against this server for months while being vacuous — so the stub is a deliberately
wrong UHP server with one toggleable defect per rule in §5, and the matrix runs the series
against each defect in turn.

```sh
HARNESSROUTER=~/src/harnessrouter python3 docs/upstream/share-defect-matrix.py
```

It needs the patch applied to that checkout. It needs no network, no credentials and no agent
tokens: the stub answers every task itself, so the whole matrix runs in a couple of seconds and
costs nothing. It exits non-zero if the clean server fails any check, or if any defect is not
caught by the check that claims to test it.

Measured at harnessrouter `6fdb96e` and uhp-go `37d8598`: a clean diagonal, and 7/7 against
this server (`claude-code` / `claude-sonnet-5`, with `UHP_API_KEYS` set — an unauthenticated
server cannot exercise R-03 at all).

[hr]: https://github.com/HarnessRouter/harnessrouter
[i44]: https://github.com/HarnessRouter/harnessrouter/issues/44
[i66]: https://github.com/aenawi/uhp-go/issues/66

## Found reading `2026-10-19`, filed as harnessrouter#767–#770

Read against harnessrouter `22077576` (tag `v0.41.29`) on 2026-11-28, while moving this
server to `2026-10-19`. Each is a defect in the specification's own files rather than in any
implementation, and each was filed upstream the same day:
[#767][i767], [#768][i768], [#769][i769] and [#770][i770], in the order below.

1. **A pattern Go cannot compile.** `Plugin.name` and `PluginManifest.name` use
   `^(?!.*(--|\.\.))[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`. The lookahead is valid ECMA-262 and
   invalid RE2, so any validator that compiles patterns with Go's `regexp` (or Rust's `regex`)
   fails on the whole schema, not on those two objects. An equivalent with no lookahead exists
   — `^[a-z0-9]+(?:(?:\.(?:-\.)*-?|-(?:\.-)*\.?)[a-z0-9]+)*$`, checked against the original over
   every string to length ten — and `internal/re2schema` is this repository's workaround.
2. **Nine descriptions split into keys.** Unquoted commas inside flow mappings in the OpenAPI
   YAML turn the end of a description into a key with a null value, and the JSON Schema
   generated from it carries them: `Session.environment` reads
   `{"description": "The environment the session's turns read", "when one did.": null}`. The
   others are `HarnessCreate.environment`, `OutputItem.arguments`, `PluginSkill.name`,
   `Base.statusReason`, `BaseModel.available`, `Environment.version`,
   `EnvironmentFileList.count` and `EnvironmentImportResult.skipped`.
3. **`environment` is in two places.** Tasks §1.1's request table lists a top-level
   `environment` field; the 2026-09-29 patch moved it to `metadata.environment`, and the
   schema has only the `metadata` key.
4. **`Plugin.name` is required and optional.** The schema lists it in `required`; its own
   description says "Optional on write; if sent it must equal the manifest's".

[i767]: https://github.com/HarnessRouter/harnessrouter/issues/767
[i768]: https://github.com/HarnessRouter/harnessrouter/issues/768
[i769]: https://github.com/HarnessRouter/harnessrouter/issues/769
[i770]: https://github.com/HarnessRouter/harnessrouter/issues/770
