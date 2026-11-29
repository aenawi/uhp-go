.PHONY: build run test test-scripts vet fmt fmt-check tidy hooks docker docker-check conformance conformance-gate conformance-drift capture-claude probe-claude-delivery probe-pi probe-codex probe-grok probe-steps probe-pi-steps probe-grok-max-turns probes tools tools-lint lint security security-push security-strict verify gitleaks-version

# Pinned so a laptop and a CI runner see the same rule set. A linter that
# changes its mind between two machines turns a green build into an argument,
# and @latest is how that happens. Bump here; CI reads these.
#
# golangci-lint went from v2.13.2 to v2.15.0 on 2026-11-28 because v2.13.2
# cannot read the export data Go 1.27 writes ("export data version 5 is
# greater than maximum supported version 4"), so on a laptop with Go 1.27 every
# package failed to type-check and the pre-push hook could not pass. v2.15.0
# reads both, builds with Go 1.26 as CI does, and reports 0 issues on 1.26.6
# and on 1.27.4. gosec moved from v2.22.10 to v2.30.0 the same day, for the
# same reason ("package without types was imported" on Go 1.27); v2.30.0 builds
# with Go 1.26 and reports 0 issues on both.
GOLANGCI_VERSION ?= v2.15.0
GOSEC_VERSION    ?= v2.30.0
GOVULNCHECK_VERSION ?= v1.7.0
GITLEAKS_VERSION ?= 8.30.1

# Both binaries, because a server nobody can call is half a delivery: uhpc is
# how the surface gets exercised over a socket rather than against a handler.
build:
	go build -o bin/uhpd ./cmd/uhpd
	go build -o bin/uhpc ./cmd/uhpc

run: build
	./bin/uhpd

test:
	go test ./... -race -cover

vet:
	go vet ./...

# Rewrites files in place.
fmt:
	gofmt -w .

# Gate for CI: lists offending files and exits non-zero if there are any.
fmt-check:
	@out="$$(gofmt -l .)"; \
	if [ -n "$$out" ]; then \
		echo "gofmt needs to run on:"; echo "$$out"; exit 1; \
	fi

tidy:
	go mod tidy

# Point git at the hooks this repository ships. One command per clone; there is
# no hook manager and no dependency to install, because `core.hooksPath` is the
# whole feature and this is a Go repository with no package manager to borrow.
hooks:
	@git config core.hooksPath .githooks
	@echo "git hooks enabled: $$(ls .githooks | tr '\n' ' ')"

# --- lint and security ---------------------------------------------------
#
# Three security targets rather than one, because they answer three different
# questions. `security` reports and never fails: it is what you run while
# working. `security-push` is the gate a push has to clear — gosec and gitleaks
# hard-fail, govulncheck warns, because a Go CVE is usually fixed by upgrading
# the toolchain rather than by anything in this repository, and a gate nobody
# can pass is a gate people bypass. `security-strict` fails on all three, and
# is what to run before cutting a release.

# CI reads the pin from here rather than repeating it, for the same reason
# #109 exists: a version written in two places is a version that disagrees.
gitleaks-version:
	@echo $(GITLEAKS_VERSION)

# The lint job needs one of the three, and installing the other two to run a
# linter is thirty seconds a push nobody gets back.
tools-lint:
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_VERSION)

tools:
	go install github.com/securego/gosec/v2/cmd/gosec@$(GOSEC_VERSION)
	go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_VERSION)
	@echo "gitleaks is not a Go module install: brew install gitleaks (or see github.com/gitleaks/gitleaks)"
	@echo "tools installed; ensure $$(go env GOPATH)/bin is on PATH"

lint:
	@command -v golangci-lint >/dev/null 2>&1 || { echo "golangci-lint missing. Run: make tools"; exit 1; }
	golangci-lint run ./...

security:
	@echo "=== security: gosec (Go SAST) ==="
	@command -v gosec >/dev/null 2>&1 && gosec -quiet -exclude-generated -fmt=text ./... || echo "  (gosec missing or found issues — see above; make tools)"
	@echo "=== security: govulncheck (Go CVEs) ==="
	@command -v govulncheck >/dev/null 2>&1 && govulncheck ./... || echo "  (govulncheck missing or found vulnerabilities — see above)"
	@echo "=== security: gitleaks (secrets) ==="
	@command -v gitleaks >/dev/null 2>&1 && gitleaks detect --no-banner --redact --exit-code 0 --config .gitleaks.toml --source . || echo "  (gitleaks missing — brew install gitleaks)"

security-push:
	@echo "=== security-push: gosec ==="
	@command -v gosec >/dev/null 2>&1 || { echo "gosec missing. Run: make tools"; exit 1; }
	gosec -quiet -exclude-generated -fmt=text ./...
	@echo "=== security-push: gitleaks ==="
	@command -v gitleaks >/dev/null 2>&1 || { echo "gitleaks missing. Run: brew install gitleaks"; exit 1; }
	gitleaks detect --no-banner --redact --config .gitleaks.toml --source .
	@echo "=== security-push: govulncheck (reported, not gating) ==="
	@command -v govulncheck >/dev/null 2>&1 || { echo "govulncheck missing. Run: make tools"; exit 1; }
	@if [ "$$GOVULNCHECK_STRICT" = "1" ]; then \
		govulncheck ./...; \
	else \
		govulncheck ./... || echo "  govulncheck reported issues (often fixed by a toolchain upgrade). GOVULNCHECK_STRICT=1 to gate on it."; \
	fi
	@echo "security-push: ok"

security-strict: lint
	@command -v gosec >/dev/null 2>&1 || { echo "gosec missing. Run: make tools"; exit 1; }
	gosec -quiet -exclude-generated -fmt=text ./...
	@command -v govulncheck >/dev/null 2>&1 || { echo "govulncheck missing. Run: make tools"; exit 1; }
	govulncheck ./...
	@command -v gitleaks >/dev/null 2>&1 || { echo "gitleaks missing. Run: brew install gitleaks"; exit 1; }
	gitleaks detect --no-banner --redact --config .gitleaks.toml --source .
	@echo "security-strict: ok"

# Everything CI checks, in one command, for use before opening a PR.
verify: fmt-check vet lint test test-scripts build


docker:
	docker build -t uhp-go:local .

# Gate for CI: asserts what the image promises but a green build alone does not
# prove — nothing runs as uid 0, uhpd and every harness CLI actually execute as
# the runtime user, and the workspace that user was handed is one it can write.
#
# The CLI list mirrors the npm install in the Dockerfile; a CLI added there and
# not here is simply one this gate stops covering.
docker-check: docker
	@docker run --rm --entrypoint sh uhp-go:local -c '\
		[ "$$(id -u)" -ne 0 ] || { echo "image runs as root"; exit 1; }; \
		[ -x /usr/local/bin/uhpd ] || { echo "uhpd missing or not executable"; exit 1; }; \
		for cli in claude opencode; do \
			"$$cli" --version >/dev/null 2>&1 || { echo "harness CLI does not run: $$cli"; exit 1; }; \
		done; \
		touch "$$UHP_WORKSPACE/.probe" || { echo "workspace $$UHP_WORKSPACE not writable"; exit 1; }; \
	'
	@echo "image ok: non-root, uhpd and harness CLIs run, workspace writable"

# Runs the published UHP conformance suite against a locally running uhpd.
# Requires: pip install -e <harnessrouter>/protocol/conformance
conformance:
	uhp-conformance --base-url $${UHP_BASE_URL:-http://localhost:8080} \
		--api-key "$$UHP_API_KEY" --class $${UHP_CLASS:-full} --plain

# The recorded core score (docs/conformance.md), and the report the gate reads.
# Raise the floor when a run raises the score; it is the number the gate
# defends, so leaving it behind lets the score fall back to it unnoticed.
#
# The floor and UHP_CLASS move together, and this is the one place that says so.
# The gate below defaults to `core`, which is 41 checks at suite
# 2026.10.19.post11: harnessrouter#46 added T-08/T-09/T-10 and 2026.10.19.post1
# added T-11. Full is 111 checks, and the floor for it is 70 rather than 111:
# 41 core, 9 extended (X-09 joined in 2026.9.12) and 20 of the 61 full checks.
# The other 41 full checks belong to capabilities the specification makes
# optional at every class — plugins, environments, memories, branching, resume,
# an idempotent harness create — which this server reports false, so each skips
# on it; check-conformance.py accepts exactly those skips, as not claimed, when
# it is given the server's discovery document.
# Point UHP_CLASS at a higher class without raising this and the gate keeps
# defending 41 while reporting on 111, which is a gate that cannot fail.
#
# Questions (`input_requests`, T-13 and T-14) are reported true since ADR-0012,
# so those two are measured and a skip of either is refused. The floor stayed
# at 68 until a full run measured 70, on 2026-11-29, because moving the floor is
# the last step of re-measuring, never the first. `resume` (T-15) is reported
# true since ADR-0013 and passed on its own the same day; the floor stays at 70
# until a full run measures 71, for the same reason.
#
#   UHP_CLASS=full  →  CONFORMANCE_FLOOR=70
#
# Both denominators moved under a floor that did not, which is the failure this
# comment now exists to prevent. The suite grew by ten checks upstream and the
# floors here kept the old counts, so `37` went on defending a class of 37 that
# no longer existed. A floor is a number about the suite, not only about this
# server: re-read it when the suite moves, not only when the score does.
#
# Do not set a floor of 45 for `extended`. X-06 and X-07 only test something if
# the agent writes a file, and whether it does is the model's choice on the day:
# the 2026-08-23 extended run skipped X-07 and the full run passed it, same
# server, ninety seconds apart. check-conformance.py refuses those skips — the
# only ones it accepts are the optional series above — which is the right
# answer, but it means `extended` is not a class to gate on.
#
# This gate was red at 36/37 and is now green: 2026-08-24 scored 37/37 with no
# skips, T-03 reading `claude-opus-5[1m]` off a task that named no model (#43).
# It went green because the bug was fixed, not because the floor moved — the
# proposal at the time was to lower this to 36, which would have retired the
# finding instead of the defect. The number is a floor, not a description.
#
# Keep this gate the one place the suite runs without `--model`. That is the
# configuration that found #43 while three pinned runs walked straight past it,
# and it stops being worth anything the moment someone adds `--model` here to
# make a run reproducible.
CONFORMANCE_FLOOR ?= 41
CONFORMANCE_REPORT ?= conformance-report.json
CONFORMANCE_DISCOVERY ?= conformance-discovery.json

# Which suite those numbers are about. The floor says how many checks passed;
# this says how many there were to pass, by naming the revision the count came
# from — and the two are useless apart. A floor of 63 against a suite that has
# grown to 70 is the failure #102 and #107 both were, and it is invisible to
# every check that reads only the report: a run at an old pin is perfectly
# green, because the floor and the report agree with each other and both
# disagree with upstream.
#
# The suite's own `suite_version` cannot stand in for this. It read
# `2026.8.11.post1` before and after both moves, so a version comparison would
# have caught neither.
#
# Two things use it, and they answer different questions:
#
#   make conformance-drift   has upstream moved past this pin? Advisory: a
#                            revision moving is a reason to re-measure, not a
#                            defect. One GitHub API call, no server, no tokens.
#   make conformance-gate    is the suite about to run *this* revision? Fails,
#                            before the six agent tasks rather than after them.
#
# Moving it is the last step of re-measuring, not the first: run the gate at
# the new revision, record the result in docs/conformance.md, then move this
# and CONFORMANCE_FLOOR together. `make test-scripts` refuses a pin that
# docs/conformance.md does not name, so the two cannot drift apart quietly the
# way the floor and the prose score still can.
#
# The move to 22077576 (tag v0.41.29, suite 2026.10.19.post11) broke that order,
# and docs/conformance.md says so: the previous pin had been rewritten out of
# upstream's history, so the gate could not be run at it either. The full gate
# ran the same day, twice: 67 with T-12 skipped and refused, then — once tool
# calls were reported and claude's MCP servers granted — 68 passed, 0 failed,
# 43 not claimed, and the gate green.
CONFORMANCE_SUITE_REVISION ?= 22077576ad40abc824c3350af5340d100380d506
CONFORMANCE_UPSTREAM ?= HarnessRouter/harnessrouter

# Gate for CI: the same suite, but its result is asserted rather than read.
#
# UHP_HARNESS_ID is required and not defaulted. The suite runs real agent tasks
# and takes "the first harness listed" when it is not told which to use, so a
# gate that left it out would measure whichever harness happens to sort first
# on the machine it ran on — and the answer depends on which CLIs are installed
# there. See docs/conformance.md for which harness this repository's gate picks
# and why.
#
# The suite's exit code is not the whole verdict, which is why the report is
# read afterwards: skips exit zero, and a skip is never a pass.
#
# UHP_CLASS=full needs the *server* started with UHP_SESSION_SHARING=1, and with
# UHP_WORKSPACE and a harness store. The capability is off by default, so a
# full-class gate against a server without it is measuring one that reports
# `session_sharing: false` — the same shape of mistake as #43, where the
# configuration that exercises the feature was the one nothing ran. Nothing here
# can check that: this target points at a server it did not start.
#
# What it is no longer invisible in is the document. Since #65 the server
# computes `conformance_class` from those same capabilities, so a server
# misconfigured for a full-class run says so in `GET /v1/uhp` — it answers
# `core` or `extended`, not `full` — instead of claiming a class it cannot
# defend. Read the class off discovery before trusting a UHP_CLASS=full score.
conformance-gate:
	@test -n "$$UHP_HARNESS_ID" || { echo "UHP_HARNESS_ID is required: the gate must name the harness it measures"; exit 1; }
	# Before the run, not after it. The suite spends about six real agent tasks
	# and a few minutes, and a checkout at the wrong revision produces a green
	# report about a suite this repository is not measured at — so the cheapest
	# moment to refuse it is the one where nothing has been spent yet. The same
	# comparison happens again below against the report, which is what makes the
	# report readable by somebody who did not run it.
	@python3 scripts/suite-revision.py --expect $(CONFORMANCE_SUITE_REVISION) >/dev/null
	# Removed before the run, not after it. The suite writes this file only if
	# it got far enough to have a result, so a run that fails to launch would
	# otherwise leave the previous run's report in place for the check below to
	# read — and yesterday's pass reported as today's is the exact failure this
	# gate exists to catch. CI is safe on a fresh checkout; a developer's
	# working copy is not.
	@rm -f $(CONFORMANCE_REPORT)
	-uhp-conformance --base-url $${UHP_BASE_URL:-http://localhost:8080} \
		--api-key "$$UHP_API_KEY" --class $${UHP_CLASS:-core} \
		--harness-id "$$UHP_HARNESS_ID" \
		--json $(CONFORMANCE_REPORT) --plain
	# The server's own discovery document, read from the server just measured
	# and written over whatever the last run left: a skip is accepted as not
	# claimed only for a capability this says is false. Unauthenticated, as
	# Lifecycle §2 requires of GET /v1/uhp.
	@python3 -c 'import sys, urllib.request; sys.stdout.write(urllib.request.urlopen(sys.argv[1].rstrip("/") + "/v1/uhp", timeout=10).read().decode())' \
		"$${UHP_BASE_URL:-http://localhost:8080}" > $(CONFORMANCE_DISCOVERY)
	@python3 scripts/check-conformance.py $(CONFORMANCE_REPORT) $(CONFORMANCE_FLOOR) \
		--suite-revision "$$(python3 scripts/suite-revision.py)" \
		--expect-revision $(CONFORMANCE_SUITE_REVISION) \
		--discovery $(CONFORMANCE_DISCOVERY)

# Has the suite moved on without us? Advisory, and deliberately so: a revision
# moving upstream is not a defect here, only a reason to re-run the gate and
# re-record the result. It costs one unauthenticated GitHub API call — no
# server, no harness, no tokens — so it is safe to run whenever you wonder.
#
# The same script runs weekly in .github/workflows/conformance-drift.yml with
# --fail-on-drift, because a target nobody runs is the mechanism this repository
# was already missing. That is the job that goes red; this one tells you.
conformance-drift:
	@python3 scripts/check-suite-drift.py \
		--pin $(CONFORMANCE_SUITE_REVISION) \
		--repo $(CONFORMANCE_UPSTREAM) \
		--doc docs/conformance.md $(DRIFT_FLAGS)

# The scripts that defend the score, checked the way the server is. Stdlib
# unittest and no dependency to install, for the same reason `make hooks` is one
# line of `git config`: a test suite that needs a package manager first is one
# that does not run in a Go repository.
test-scripts:
	@python3 -m unittest discover -s scripts -p "test_*.py"

# Probe for a maintainer's machine: run the Claude Code invocation uhpd ships
# against a logged-in CLI and check the stream against what parseClaudeLine
# assumes. `go test` cannot do this — it has no logged-in CLI — and that gap is
# how the delta shape came to be read out of the binary instead of off the wire
# (#32). Run it after every Claude Code upgrade.
#
# Needs a logged-in `claude` and nothing else — nested inside a Claude Code
# session is fine. An earlier note here said otherwise; the "Not logged in" that
# claim was built on came from `--bare` in the invocation discarding OAuth, not
# from the nesting. See the comment in the probe.
CLAUDE_CAPTURE ?= claude-capture.jsonl

capture-claude:
	@python3 scripts/capture-claude-stream.py --out $(CLAUDE_CAPTURE)

# The second Claude Code probe, and the other half of what `go test` cannot
# reach: `capture-claude` checks what the CLI says back, this checks what it
# does with the configuration uhpd hands it (#19). Five runs against a logged-in
# CLI — a tool block with its control, an MCP server that must be reached, one
# that must not be, and the control proving the isolation is this invocation's
# doing. It starts its own MCP endpoints on loopback and needs no network.
#
# Run it after every Claude Code upgrade, alongside `capture-claude`.
probe-claude-delivery:
	@python3 scripts/probe-claude-delivery.py

# The pi probe (#33), and the one that costs nothing to run: pi's models.json
# can declare a provider outright, base URL included, so this answers from a
# loopback server of its own and needs no credentials, no network and no
# logged-in CLI — only `pi` on PATH.
#
# It checks the two things pi.go used to declare rather than observe — that the
# answer arrives as streamed `message_update`/`text_delta` events, and that
# `--session-id` really resumes — plus the exit-0-on-failure claim
# harnessFailure rests on. Run it after every pi upgrade.
#
# Nothing it does touches the machine's own pi: PI_CODING_AGENT_DIR points at a
# temporary directory for the run.
probe-pi:
	@python3 scripts/probe-pi-session.py

# The codex and grok probes (#34), and the two that cost real money: neither
# CLI takes a per-run base URL, so unlike `probe-pi` they cannot answer from a
# loopback provider and must be run against the maintainer's logged-in account.
# The prompts are one sentence each for that reason.
#
# They are the renewal for claims that never expired on paper. Nothing in
# codex.go or grok.go was ever marked UNVERIFIED — every claim said "verified by
# execution" and none said against what — and #13 is why that is not the same
# thing: two of opencode's execution-verified claims were true when written and
# false one minor version later, with nothing in the tests to notice.
#
# `probe-codex` runs seven checks against codex-cli: the four the issue asks for
# (stdin delivery, argv injectability, what `--` does, session discovery and
# resume) plus the two that turned out to matter more — two agent messages per
# run with no separator, and a failure whose reason is on stdout — and the
# `--skip-git-repo-check` claim the router cannot do without.
#
# `probe-grok` runs six against grok: the same four, plus the streaming format
# and the failure envelope, neither of which the adapter had before 1.0.5. Its
# resume evidence is `grok export <id>` rather than the model's answer, because
# a control run in the same directory as the probe's own captures will find the
# answer by reading them off disk.
#
# Run both after every codex or grok upgrade.
probe-codex:
	@python3 scripts/probe-codex-session.py

probe-grok:
	@python3 scripts/probe-grok-session.py

# The step probe (#72), and the one that answers a question rather than renewing
# an answer. `max_step` is a budget on agent steps, and ADR-0007's rule is that a
# bound holds on every base or is not claimed at all — so what this establishes,
# per base, is whether every tool call a run takes is one the CLI narrates. A
# counter fed by a partial narration is a ceiling that never fires.
#
# Ground truth is on disk, never in the stream: each base is asked for five
# files, one tool call each, and its narration has to match what it produced.
# Under-counting fails the run; over-counting warns, because stopping early is
# survivable and stopping never is not.
#
# Re-run it whenever a base is upgraded, and whenever one is added — a base
# nobody has probed cannot be counted, and a base that cannot be counted takes
# `max_step` down with it.
probe-steps:
	@python3 scripts/probe-steps.py

# pi's half of the step question, and the one that needed a probe of its own
# (#91). probe-steps asks a real model for five files; it could not ask pi,
# because pi routes through whichever provider the machine is logged in to and
# the only one reachable capped at 8,000 tokens per minute against a 71,166-token
# request. That is a fact about an API key, and it blocked #72 for a week.
#
# This asks the same question with the key removed: pi's models.json can declare
# a provider outright, so the run answers from a loopback OpenAI-compatible
# server that returns five tool calls and then an answer. The same trick
# probe-pi-session.py uses, for the same reason — what is measured is pi's own
# layer, above whatever generated the tokens — and ground truth is on disk
# either way: pi runs its own `write` tool five times and five files appear.
#
# What it does not show is stated in the probe: a model did not choose to call
# those tools, the provider did. What a counter reads is what pi narrates about
# the calls it executes, and that is exactly what this measures.
#
# Costs nothing and needs no login, so unlike the four below it can be re-run
# freely — do, after every pi upgrade.
probe-pi-steps:
	@python3 scripts/probe-pi-steps.py

# The other half of the step-budget question, and the half only grok owes (#90).
# grok is the one base uhpd would not count, because it bounds its own steps with
# `--max-turns` — and an exemption on that basis holds only if a run the flag
# stopped is distinguishable from one that finished. If it is not, a truncated
# run reaches the client as `completed` and the router cannot repair it, having
# neither done the stopping nor anything to relabel.
#
# Ground truth is on disk here too: the task is chained so it cannot be collapsed
# into one turn, and fewer files than it asked for is what makes the run a
# truncation rather than an early finish. It spends real tokens — grok takes no
# per-run base URL — which is why the ceiling is one turn.
#
# Re-run it after every grok upgrade. A release that collapsed the stop into the
# success subtype would take grok's exemption from #72 down with it.
probe-grok-max-turns:
	@python3 scripts/probe-grok-max-turns.py

# Every probe that needs a logged-in CLI, in one command. Not part of `test`:
# `go test` has no logged-in CLI, which is the whole gap these fill.
probes: capture-claude probe-claude-delivery probe-pi probe-pi-steps probe-codex probe-grok probe-steps probe-grok-max-turns
