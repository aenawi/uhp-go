#!/usr/bin/env python3
"""Refuse a conformance report that is worse than the recorded result.

`uhp-conformance` already exits non-zero when a check fails or errors, so this
exists for the three ways a run can be worse than the recorded one and still
exit zero:

  * **Skips.** A skip is never a pass — the suite says so, and so does
    docs/conformance.md. A run where every task check skipped because no
    harness was reachable reports "0 failed" and exits 0, which is exactly the
    green summary a gate is supposed to stop.
  * **Fewer checks.** "0 failed" over 12 checks is not the result that
    "0 failed" over 37 checks was. Selecting a narrower class, or pointing the
    suite somewhere that answers less, shrinks the denominator silently.
  * **Another suite.** A run at a revision this repository is not measured at
    is green in exactly the same way, and is the one this file could not see
    until #109: the report names the suite's *version*, and that string did not
    change across either of the two times the denominator moved (#102, #107).
    `--expect-revision` is the pin from the Makefile and `--suite-revision` is
    what the checkout actually was; when they differ the run is refused, and
    the revision is written into the report either way so the evidence says
    which suite produced it.

One kind of skip is not refused, and it is narrow on purpose. Since suite
2026.9.12 the suite carries series for capabilities the specification makes
optional at every class — plugins, environments, memories, branching,
questions for the person, resume, an idempotent harness create — and each
series skips, never fails, on a server that reports its capability false. On
such a server those checks have nothing to measure, and refusing their skips
would make the gate red for ever on a server that is honestly declining an
optional feature. So `--discovery` names the server's own discovery document,
and a skip is accepted as *not claimed* only when the check belongs to one of
those series (OPTIONAL_SERIES, kept by hand against the pinned suite) and that
document reports the capability false. Everything else that skips is still
refused: a capability reported true must be measured, and a check outside the
optional series that skips — X-07 when the agent wrote no file, T-12 when it
never called the tool — is a run to repeat, as it always was.

Usage: check-conformance.py <report.json> <floor>
                            [--suite-revision SHA] [--expect-revision SHA]
                            [--discovery discovery.json]
"""
from __future__ import annotations

import argparse
import json
import sys

# The suite's series for capabilities that are optional at every class, by the
# capability whose `false` makes them skip, at the revision the Makefile pins
# (CONFORMANCE_SUITE_REVISION). Each of these checks opens by reading the
# capability from discovery and skipping when it is not true, so on a server
# that reports it false a skip is the only outcome it has.
#
# Kept by hand, and that is the point: a check that joins the suite is not
# accepted as unclaimed until someone reads it and adds it here, and
# test_conformance_scripts.py pins the list so it cannot grow by accident.
OPTIONAL_SERIES: dict[str, tuple[str, ...]] = {
    "plugins": tuple(f"P-{n:02d}" for n in range(1, 12)),
    "environments": tuple(f"EN-{n:02d}" for n in range(1, 10)),
    "memories": tuple(f"ME-{n:02d}" for n in range(1, 14)),
    "session_branching": tuple(f"B-{n:02d}" for n in range(1, 7)),
    "input_requests": ("T-13", "T-14"),
    "resume": ("T-15",),
    "harness_idempotency": ("F-10",),
}

CAPABILITY_OF = {check: cap for cap, checks in OPTIONAL_SERIES.items() for check in checks}


def unclaimed(skipped: list[str], capabilities: dict) -> tuple[dict[str, list[str]], list[str]]:
    """Split skipped checks into those the server declined by reporting their
    capability false, by capability, and those it did not."""
    declined: dict[str, list[str]] = {}
    other = []
    for check in skipped:
        cap = CAPABILITY_OF.get(check)
        # `is False`, not falsy: Lifecycle §2 has a server report false for a
        # capability it does not implement rather than omit it, so a missing
        # key is a document this gate will not read as a decision.
        if cap is not None and capabilities.get(cap) is False:
            declined.setdefault(cap, []).append(check)
        else:
            other.append(check)
    return declined, other


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(
        prog="check-conformance.py", description=__doc__.splitlines()[0])
    parser.add_argument("report")
    parser.add_argument("floor", type=int)
    parser.add_argument("--suite-revision", default="", metavar="SHA",
                        help="the revision of the checkout that ran, from "
                             "suite-revision.py; recorded in the report")
    parser.add_argument("--expect-revision", default="", metavar="SHA",
                        help="the revision this repository claims to be "
                             "measured at, from CONFORMANCE_SUITE_REVISION")
    parser.add_argument("--discovery", default="", metavar="FILE",
                        help="GET /v1/uhp from the server that was measured; "
                             "without it every skip is refused")
    args = parser.parse_args(argv[1:])

    capabilities: dict = {}
    if args.discovery:
        try:
            with open(args.discovery) as f:
                capabilities = (json.load(f) or {}).get("capabilities") or {}
        except (OSError, ValueError, AttributeError) as e:
            print(f"conformance gate: cannot read {args.discovery}: {e}", file=sys.stderr)
            return 1

    try:
        with open(args.report) as f:
            report = json.load(f)
    except (OSError, ValueError) as e:
        # No report at all is a failure, not an absence. The suite writes one
        # even for a run that failed every check, so a missing file means the
        # run did not happen — and a gate that treats "did not run" as "passed"
        # defends nothing.
        print(f"conformance gate: cannot read {args.report}: {e}", file=sys.stderr)
        return 1

    # Recorded before the verdict, and rewritten even for a run this refuses:
    # the report is evidence first, and a refused run still has to say which
    # suite refused it. The suite does not write this field — it names its
    # version and the moment of the run, neither of which places a revision —
    # so a report carrying one was stamped here.
    if args.suite_revision:
        report["suite_revision"] = args.suite_revision
        try:
            with open(args.report, "w") as f:
                json.dump(report, f, indent=2)
        except OSError as e:
            print(f"conformance gate: cannot record the suite revision in "
                  f"{args.report}: {e}", file=sys.stderr)
            return 1

    summary = report.get("summary") or {}
    passed = summary.get("pass", 0)
    skipped = report.get("skipped_not_verified") or []
    measured = args.suite_revision or report.get("suite_revision") or ""

    declined, other = unclaimed(skipped, capabilities)
    problems = []
    if summary.get("fail") or summary.get("error"):
        problems.append(f"{summary.get('fail', 0)} failed, {summary.get('error', 0)} errored")
    if other:
        problems.append("not verified (a skip is never a pass): " + ", ".join(other))
    if passed < args.floor:
        problems.append(f"{passed} checks passed, the recorded result passed {args.floor}")
    if args.expect_revision and not measured:
        problems.append(
            "the suite revision could not be resolved, so this run cannot be "
            f"shown to have measured {args.expect_revision[:12]} — see "
            "scripts/suite-revision.py")
    elif args.expect_revision and measured != args.expect_revision:
        problems.append(
            f"measured against suite {measured[:12]}, and this repository is "
            f"measured at {args.expect_revision[:12]}")

    where = f"{report.get('target', '?')} · class {report.get('requested_class', '?')}"
    suite = report.get("suite_version", "?")
    if measured:
        suite += f" @ {measured[:12]}"

    if problems:
        print(f"conformance gate FAILED — {where} · suite {suite}")
        for p in problems:
            print(f"  - {p}")
        return 1

    not_claimed = sum(len(v) for v in declined.values())
    print(f"conformance gate ok — {passed}/{summary.get('total', passed)} passed, "
          f"{not_claimed} not claimed, 0 other skips · {where} · suite {suite}")
    for cap in sorted(declined):
        print(f"  not claimed: {cap} false — {', '.join(declined[cap])}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
