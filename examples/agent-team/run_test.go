package main

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/uhp"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

// samplePlan is the plan in testdata, which the fake planner answers with.
func samplePlan(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("testdata/launch-kit.plan.json")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// launchKit is a team that does the sample plan's work: the strategist
// writes positioning.md, the copywriter writes copy.md from it, and the
// editor writes review.md and a second version of copy.md. Each writes only
// when it was handed what it needs, so a file that did not arrive shows.
func launchKit(t *testing.T, plan string) func(fakeTurn) fakeReply {
	return func(turn fakeTurn) fakeReply {
		switch turn.Teammate {
		case "":
			return fakeReply{answer: plan, usage: &uhp.Usage{InputTokens: 900, OutputTokens: 300}}
		case "strategist":
			return fakeReply{answer: "positioning.md is written.", write: map[string]string{"positioning.md": "# Positioning\nFor two people sharing one list."}}
		case "copywriter":
			if !strings.Contains(turn.Disk["positioning.md"], "sharing one list") {
				return fakeReply{answer: "I was not handed positioning.md.", end: uhp.StatusFailed, code: "harness_error"}
			}
			return fakeReply{answer: "copy.md is written.", write: map[string]string{"copy.md": "Share a list. v1"}}
		case "editor":
			if turn.Disk["copy.md"] != "Share a list. v1" || turn.Disk["positioning.md"] == "" {
				return fakeReply{answer: "I was not handed both files.", end: uhp.StatusFailed, code: "harness_error"}
			}
			return fakeReply{answer: "Two changes.", write: map[string]string{
				"review.md": "1. Shorter headline.", "copy.md": "Share one list. v2",
			}}
		}
		t.Errorf("a task for %q, who is not on the team", turn.Teammate)
		return fakeReply{answer: "?"}
	}
}

func TestStepsHandEveryFileOnAndTheBundleDownloads(t *testing.T) {
	t.Parallel()
	f := newFake(t, launchKit(t, samplePlan(t)))
	dir := t.TempDir()
	code, stdout, stderr := runTeam(t, f, dir, "", nil, "--harness", "claude-code", "--brief-file", "testdata/launch-kit.md")
	if code != exitDone {
		t.Fatalf("exit %d, want %d\nstderr:\n%s", code, exitDone, stderr)
	}

	// The planner was asked once, on the harness --harness named, with the
	// brief as its input and its instructions beside it.
	posts := f.postsSoFar()
	if len(posts) != 4 {
		t.Fatalf("%d tasks, want the plan and three steps", len(posts))
	}
	plan := posts[0]
	if plan.req.Metadata["harness_id"] != "chrn_claude-code" || !strings.HasPrefix(plan.text, "# A launch kit for Quillby") ||
		!strings.Contains(plan.req.Instructions, "You plan the work for agent-team") || plan.req.Model != "claude-sonnet-5" {
		t.Errorf("the planner's task: %+v", plan.req)
	}

	// One harness per teammate, on the planner's base and model, with its
	// role, its instructions and the team's rules as its system prompt.
	created := f.createdSoFar()
	if len(created) != 3 {
		t.Fatalf("%d harnesses made, want 3", len(created))
	}
	for i, name := range []string{"strategist", "copywriter", "editor"} {
		spec := created[i]
		if !strings.HasPrefix(spec.Name, harnessPrefix) || !strings.HasSuffix(spec.Name, " "+name) ||
			spec.Base != "claude-code" || spec.DefaultModel != "claude-sonnet-5" {
			t.Errorf("harness %d: %+v", i, spec)
		}
		if !strings.Contains(spec.SystemPrompt, "You are "+name) || !strings.Contains(spec.SystemPrompt, "How the team works") {
			t.Errorf("%s's system prompt:\n%s", name, spec.SystemPrompt)
		}
	}

	// Each step went to its teammate's own harness, with the files the
	// teammates before it wrote, by upload and input_file.
	steps := posts[1:]
	for i, want := range []map[string]string{
		{},
		{"positioning.md": "# Positioning\nFor two people sharing one list."},
		{"positioning.md": "# Positioning\nFor two people sharing one list.", "copy.md": "Share a list. v1"},
	} {
		if len(steps[i].files) != len(want) {
			t.Errorf("step %d carried %v, want %v", i+1, steps[i].files, want)
		}
		for name, content := range want {
			if steps[i].files[name] != content {
				t.Errorf("step %d's %s = %q, want %q", i+1, name, steps[i].files[name], content)
			}
		}
	}
	if !strings.Contains(steps[0].text, "The job, in the words of the person who asked for it") ||
		!strings.Contains(steps[0].text, "Step 1 of 3 is yours, strategist") {
		t.Errorf("the first step's text:\n%s", steps[0].text)
	}
	if !strings.Contains(steps[2].text, "- copy.md (by copywriter)") {
		t.Errorf("the third step's text does not name what it was handed:\n%s", steps[2].text)
	}

	// Every task carried an Idempotency-Key of its own.
	keys := map[string]bool{}
	for _, p := range posts {
		if !strings.HasPrefix(p.key, "agent-team/") || keys[p.key] {
			t.Errorf("a task's key is %q", p.key)
		}
		keys[p.key] = true
	}

	// The teammates' words went to stdout, each line under its name.
	if !strings.Contains(stdout, "strategist> positioning.md is written.") || !strings.Contains(stdout, "editor> Two changes.") {
		t.Errorf("stdout:\n%s", stdout)
	}

	// The bundle holds the latest version of every file, and the record.
	files := readZip(t, filepath.Join(dir, "agent-team.zip"))
	for name, want := range map[string]string{
		"files/positioning.md": "# Positioning\nFor two people sharing one list.",
		"files/copy.md":        "Share one list. v2",
		"files/review.md":      "1. Shorter headline.",
	} {
		if files[name] != want {
			t.Errorf("%s in the zip = %q, want %q", name, files[name], want)
		}
	}
	var rec record
	if err := json.Unmarshal([]byte(files["team.json"]), &rec); err != nil {
		t.Fatalf("team.json: %v", err)
	}
	if rec.Outcome != "completed" || len(rec.Team) != 3 || len(rec.Steps) != 3 || rec.Tasks != 4 {
		t.Errorf("team.json: %+v", rec)
	}
	for _, f := range rec.Files {
		if f.Name == "copy.md" && (f.Author != "editor" || f.Version != 2) {
			t.Errorf("team.json says copy.md is %+v; the editor made version 2", f)
		}
	}
	for _, m := range rec.Team {
		if m.HarnessState != "deleted" || m.Session == "" {
			t.Errorf("team.json's %s: %+v", m.Name, m)
		}
	}
	for _, want := range []string{"## Steps", "Wrote copy.md, review.md.", "| `copy.md` | editor | 2 |"} {
		if !strings.Contains(files["TEAM.md"], want) {
			t.Errorf("TEAM.md does not hold %q:\n%s", want, files["TEAM.md"])
		}
	}

	// And the harnesses are gone.
	if got := f.deletedSoFar(); len(got) != 3 {
		t.Errorf("deleted %v, want all three harnesses", got)
	}
	if !strings.Contains(stderr, "4 tasks: 900 tokens in and 300 out, from the 1 whose tokens the server counted") {
		t.Errorf("stderr does not count the tasks:\n%s", stderr)
	}
}

// A teammate with two steps does both in one session, so its second step
// continues its first.
func TestATeammateKeepsItsSession(t *testing.T) {
	t.Parallel()
	plan := `{"team": [{"name": "writer", "role": "Writer", "instructions": "Write."}],
	  "steps": [{"teammate": "writer", "task": "Write a.md."}, {"teammate": "writer", "task": "Write b.md."}]}`
	f := newFake(t, func(turn fakeTurn) fakeReply {
		if turn.Teammate == "" {
			return fakeReply{answer: plan}
		}
		if turn.Continues {
			return fakeReply{answer: "b", write: map[string]string{"b.md": "b"}}
		}
		return fakeReply{answer: "a", write: map[string]string{"a.md": "a"}}
	})
	code, _, stderr := runTeam(t, f, t.TempDir(), "", nil, "--harness", "codex", "--brief", "Write two files.")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	posts := f.teammatePosts("writer")
	if len(posts) != 2 || posts[0].req.PreviousResponseID != nil || posts[1].req.PreviousResponseID == nil {
		t.Fatalf("the writer's tasks: %+v", posts)
	}
	// What it wrote itself is not handed back to it.
	if len(posts[1].files) != 0 {
		t.Errorf("the writer's second step was handed %v", posts[1].files)
	}
	if strings.Contains(posts[1].text, "The job, in the words") {
		t.Errorf("the job was sent again on the writer's second step")
	}
}

func TestABadPlanGoesBackOnce(t *testing.T) {
	t.Parallel()
	good := samplePlan(t)
	asked := 0
	f := newFake(t, func(turn fakeTurn) fakeReply {
		if turn.Teammate == "" {
			asked++
			if asked == 1 {
				return fakeReply{answer: "Here is my plan:\n```json\n" + strings.Replace(good, `"strategist"`, `"Strategist"`, 1) + "\n```"}
			}
			return fakeReply{answer: good}
		}
		return launchKit(t, good)(turn)
	})
	code, _, stderr := runTeam(t, f, t.TempDir(), "", nil, "--harness", "claude-code", "--brief-file", "testdata/launch-kit.md")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	posts := f.postsSoFar()
	repair := posts[1]
	if repair.req.PreviousResponseID == nil || *repair.req.PreviousResponseID != "resp_2" ||
		repair.req.Metadata["harness_id"] != "chrn_claude-code" {
		t.Errorf("the repair did not continue the planner's session: %+v", repair.req)
	}
	for _, want := range []string{`team[0].name "Strategist"`, `steps[0].teammate "strategist" is not on the team`, "one JSON object"} {
		if !strings.Contains(repair.text, want) {
			t.Errorf("the repair does not say %q:\n%s", want, repair.text)
		}
	}
	if len(f.createdSoFar()) != 3 {
		t.Errorf("the fixed plan did not hire its team")
	}
}

func TestTwoBadPlansEndTheRun(t *testing.T) {
	t.Parallel()
	f := newFake(t, func(turn fakeTurn) fakeReply {
		return fakeReply{answer: "I think a strategist and a copywriter would do it."}
	})
	dir := t.TempDir()
	code, _, stderr := runTeam(t, f, dir, "", nil, "--harness", "claude-code", "--brief", "Launch it.")
	if code != exitShort {
		t.Fatalf("exit %d, want %d", code, exitShort)
	}
	if len(f.postsSoFar()) != 2 || len(f.createdSoFar()) != 0 {
		t.Errorf("%d tasks and %d harnesses; want the plan, one repair, and nothing hired", len(f.postsSoFar()), len(f.createdSoFar()))
	}
	if !strings.Contains(stderr, "the planner's second plan could not be used either") {
		t.Errorf("stderr:\n%s", stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "agent-team.zip")); err == nil {
		t.Errorf("a zip was written for a team that was never planned")
	}
}

func TestTeammatesSitWhereThePlanPutsThem(t *testing.T) {
	t.Parallel()
	plan := `{"team": [
	    {"name": "writer", "role": "Writer", "agent": "claude-code", "instructions": "Write."},
	    {"name": "checker", "role": "Checker", "agent": "codex=gpt-5.5", "instructions": "Check."}],
	  "steps": [{"teammate": "writer", "task": "Write a.md."}, {"teammate": "checker", "task": "Check a.md."}]}`
	f := newFake(t, func(turn fakeTurn) fakeReply {
		if turn.Teammate == "" {
			return fakeReply{answer: plan}
		}
		return fakeReply{answer: "done", write: map[string]string{turn.Teammate + ".md": "x"}}
	})
	f.set(func(f *fakeServer) {
		f.harnesses[1].models = append(f.harnesses[1].models, uhp.Model{ID: "gpt-5.5-mini", Available: true})
	})
	code, _, stderr := runTeam(t, f, t.TempDir(), "", nil,
		"--harness", "claude-code,codex=gpt-5.5,codex=gpt-5.5-mini", "--brief", "Write and check.")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	created := f.createdSoFar()
	if created[0].Base != "claude-code" || created[1].Base != "codex" || created[1].DefaultModel != "gpt-5.5" {
		t.Errorf("the harnesses: %+v", created)
	}
	// The planner was told every agent, by the key a plan names it with.
	instructions := f.postsSoFar()[0].req.Instructions
	for _, want := range []string{`"claude-code": Claude Code`, `"codex=gpt-5.5": Codex CLI, model gpt-5.5`, `"codex=gpt-5.5-mini"`} {
		if !strings.Contains(instructions, want) {
			t.Errorf("the planner was not told %q", want)
		}
	}
}

func TestAStepThatFailsEndsTheRunAndKeepsTheWork(t *testing.T) {
	t.Parallel()
	plan := samplePlan(t)
	f := newFake(t, func(turn fakeTurn) fakeReply {
		if turn.Teammate == "copywriter" {
			return fakeReply{answer: "Half done.", write: map[string]string{"copy.md": "Share a"}, end: uhp.StatusIncomplete, reason: "max_steps"}
		}
		return launchKit(t, plan)(turn)
	})
	dir := t.TempDir()
	code, _, stderr := runTeam(t, f, dir, "", nil, "--harness", "claude-code", "--brief-file", "testdata/launch-kit.md")
	if code != exitShort {
		t.Fatalf("exit %d, want %d\n%s", code, exitShort, stderr)
	}
	if n := len(f.teammatePosts("editor")); n != 0 {
		t.Errorf("the editor was sent %d tasks after the step before it stopped short", n)
	}
	if !strings.Contains(stderr, "step 2 (copywriter) ended incomplete: stopped short: max_steps") {
		t.Errorf("stderr:\n%s", stderr)
	}
	files := readZip(t, filepath.Join(dir, "agent-team.zip"))
	if files["files/positioning.md"] == "" || files["files/copy.md"] != "Share a" {
		t.Errorf("the zip holds %v; want the work done before the stop", keysOf(files))
	}
	if !strings.Contains(files["TEAM.md"], "## What did not complete") {
		t.Errorf("TEAM.md does not say what did not complete")
	}
	if len(f.deletedSoFar()) != 3 {
		t.Errorf("deleted %v; every harness goes, however the run ended", f.deletedSoFar())
	}
}

func TestKeepKeepsTheHarnesses(t *testing.T) {
	t.Parallel()
	f := newFake(t, launchKit(t, samplePlan(t)))
	code, _, stderr := runTeam(t, f, t.TempDir(), "", nil, "--harness", "claude-code", "--brief-file", "testdata/launch-kit.md", "--keep")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	if len(f.deletedSoFar()) != 0 || !strings.Contains(stderr, "kept 3 harnesses, as --keep asked") {
		t.Errorf("deleted %v\n%s", f.deletedSoFar(), stderr)
	}
}

func TestCtrlCCancelsTheStepAndCleansUp(t *testing.T) {
	t.Parallel()
	plan := samplePlan(t)
	f := newFake(t, func(turn fakeTurn) fakeReply {
		if turn.Teammate == "copywriter" {
			return fakeReply{answer: "Working on it", write: map[string]string{"copy.md": "draft"}, block: true}
		}
		return launchKit(t, plan)(turn)
	})
	signals := make(chan os.Signal, 2)
	go func() {
		for len(f.teammatePosts("copywriter")) == 0 {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		signals <- os.Interrupt
	}()
	dir := t.TempDir()
	code, _, stderr := runTeam(t, f, dir, "", signals, "--harness", "claude-code", "--brief-file", "testdata/launch-kit.md")
	if code != exitShort {
		t.Fatalf("exit %d, want %d\n%s", code, exitShort, stderr)
	}
	if got := f.cancelsSoFar(); len(got) != 1 {
		t.Errorf("cancelled %v, want the copywriter's task", got)
	}
	if !strings.Contains(stderr, "stopped by Ctrl-C while working; Ctrl-C again to stop cleaning up") {
		t.Errorf("stderr does not say the run was stopped:\n%s", stderr)
	}
	if n := len(f.teammatePosts("editor")); n != 0 {
		t.Errorf("the editor was sent %d tasks after Ctrl-C", n)
	}
	if len(f.deletedSoFar()) != 3 {
		t.Errorf("deleted %v after Ctrl-C, want all three", f.deletedSoFar())
	}
	files := readZip(t, filepath.Join(dir, "agent-team.zip"))
	if files["files/copy.md"] != "draft" {
		t.Errorf("the zip lacks the copywriter's draft: %v", keysOf(files))
	}
	if !strings.Contains(files["team.json"], `"outcome": "stopped"`) {
		t.Errorf("team.json does not say the run was stopped")
	}
}

func TestGroupModeRelaysTheChat(t *testing.T) {
	t.Parallel()
	var turns []fakeTurn
	f := newFake(t, func(turn fakeTurn) fakeReply {
		turns = append(turns, turn)
		switch {
		case turn.Teammate == "strategist":
			return fakeReply{answer: "positioning.md is ready. @copywriter, over to you.", write: map[string]string{"positioning.md": "p"}}
		case turn.Teammate == "copywriter" && !turn.Continues:
			return fakeReply{answer: "copy.md is ready. @editor, please check.", write: map[string]string{"copy.md": "c1"}}
		case turn.Teammate == "copywriter":
			return fakeReply{answer: "Shorter now.", write: map[string]string{"copy.md": "c2"}}
		case turn.Teammate == "editor" && !turn.Continues:
			return fakeReply{answer: "Fine, but ask @strategist about the audience."}
		case turn.Teammate == "editor":
			return fakeReply{answer: "Nothing to add.\n[skip]"}
		}
		t.Errorf("an unexpected turn: %+v", turn)
		return fakeReply{}
	})
	dir := t.TempDir()
	stdin := "@copywriter make it shorter\n\n@editor anything else?\n"
	code, stdout, stderr := runTeam(t, f, dir, stdin, nil,
		"--harness", "claude-code", "--group", "--plan", "testdata/launch-kit.plan.json", "--brief-file", "testdata/launch-kit.md")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	f.set(func(*fakeServer) { turns = slices.Clone(turns) }) // written under the fake's lock
	var who []string
	for _, turn := range turns {
		who = append(who, turn.Teammate)
	}
	// The brief goes to the first teammate and is relayed for three hops;
	// the editor's mention of the strategist is past the limit.
	if got := strings.Join(who, ","); got != "strategist,copywriter,editor,copywriter,editor" {
		t.Fatalf("turns: %s", got)
	}
	if !strings.Contains(stderr, "editor mentioned strategist, but one message moves the chat on at most 3 times") {
		t.Errorf("stderr does not report the hop limit:\n%s", stderr)
	}
	if !strings.Contains(stderr, "editor had nothing to add") {
		t.Errorf("stderr does not report the pass:\n%s", stderr)
	}

	// The copywriter's second turn has only what it had not seen: the
	// editor's message and the person's, and not the brief again.
	second := turns[3]
	if !strings.Contains(second.Text, "From editor:") || !strings.Contains(second.Text, "make it shorter") ||
		strings.Contains(second.Text, "Quillby") {
		t.Errorf("the copywriter's second turn:\n%s", second.Text)
	}
	// The editor's second turn is handed copy.md's second version.
	if turns[4].Files["copy.md"] != "c2" {
		t.Errorf("the editor's second turn was handed %v", turns[4].Files)
	}
	if !strings.Contains(stdout, "copywriter> Shorter now.") {
		t.Errorf("stdout:\n%s", stdout)
	}

	files := readZip(t, filepath.Join(dir, "agent-team.zip"))
	var rec record
	if err := json.Unmarshal([]byte(files["team.json"]), &rec); err != nil {
		t.Fatal(err)
	}
	// The chat: the brief, three answers, the person's line and an answer.
	// The pass is in the turns, not the chat.
	if len(rec.Chat) != 7 || rec.Chat[4].From != person || rec.Chat[6].From != person || rec.Mode != "group" {
		t.Errorf("the chat in team.json: %+v", rec.Chat)
	}
	if files["files/copy.md"] != "c2" || !strings.Contains(files["TEAM.md"], "Passed with [skip]: editor (chat-3.1).") {
		t.Errorf("the zip: copy.md %q\n%s", files["files/copy.md"], files["TEAM.md"])
	}
}

func TestPlanOnlyPrintsThePlanAndHiresNobody(t *testing.T) {
	t.Parallel()
	f := newFake(t, launchKit(t, samplePlan(t)))
	code, stdout, stderr := runTeam(t, f, t.TempDir(), "", nil, "--harness", "claude-code", "--brief-file", "testdata/launch-kit.md", "--plan-only")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	if len(f.createdSoFar()) != 0 || len(f.postsSoFar()) != 1 {
		t.Errorf("--plan-only ran %d tasks and made %d harnesses", len(f.postsSoFar()), len(f.createdSoFar()))
	}
	// What it prints is a plan --plan can read back.
	if _, problems := decodePlan(stdout, stepRules); len(problems) > 0 {
		t.Errorf("the printed plan does not read back: %q\n%s", problems, stdout)
	}
}

func TestSetupProblemsStopBeforeAnythingStarts(t *testing.T) {
	t.Parallel()
	bad := filepath.Join(t.TempDir(), "bad.plan.json")
	if err := os.WriteFile(bad, []byte(`{"team": [{"name": "Writer", "role": "W", "instructions": "x"}], "steps": []}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		caps  func(*uhp.Capabilities)
		ready string
		args  []string
		want  string
	}{
		{name: "no harness management", caps: func(c *uhp.Capabilities) { c.HarnessManagement, c.FilesOutput = false, false },
			want: "harness_management (agent-team makes a harness for each teammate), and files_output"},
		{name: "no files in", caps: func(c *uhp.Capabilities) { c.FilesInput = false }, want: "On uhpd, set UHP_WORKSPACE"},
		{name: "no sessions", caps: func(c *uhp.Capabilities) { c.Sessions = false }, want: "false for sessions"},
		{name: "a harness not ready", ready: uhpgo.HarnessUnavailable, want: `harness "claude-code" is not ready`},
		{name: "a harness it lacks", args: []string{"--harness", "gemini"}, want: `the server has no harness "gemini"; it has chrn_claude-code`},
		{name: "a model it lacks", args: []string{"--harness", "codex=gpt-9"}, want: `does not list model "gpt-9"`},
		{name: "a bad plan file", args: []string{"--plan", bad}, want: `team[0].name "Writer"`},
		{name: "no harness flag", args: []string{"--harness", ""}, want: "--harness is required"},
		{name: "the same harness twice", args: []string{"--harness", "codex,codex"}, want: `names "codex" twice`},
		{name: "no brief", args: []string{"--brief", ""}, want: "one of --brief and --brief-file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFake(t, func(fakeTurn) fakeReply { return fakeReply{answer: "{}"} })
			f.set(func(f *fakeServer) {
				if tc.caps != nil {
					tc.caps(&f.caps)
				}
				if tc.ready != "" {
					f.harnesses[0].h.Status = tc.ready
				}
			})
			args := []string{"--harness", "claude-code", "--brief", "Launch it."}
			args = append(args, tc.args...)
			code, _, stderr := runTeam(t, f, t.TempDir(), "", nil, args...)
			if code != exitSetup || !strings.Contains(stderr, tc.want) {
				t.Fatalf("exit %d, want %d, saying %q:\n%s", code, exitSetup, tc.want, stderr)
			}
			if n := len(f.postsSoFar()); n != 0 {
				t.Errorf("%d tasks started", n)
			}
		})
	}
}

// A create whose answer is lost may have made the harness. It is found by
// its name, which is the run's own, and not made twice.
func TestALostCreateIsFoundByName(t *testing.T) {
	t.Parallel()
	f := newFake(t, launchKit(t, samplePlan(t)))
	f.set(func(f *fakeServer) { f.dropCreate = 2 })
	code, _, stderr := runTeam(t, f, t.TempDir(), "", nil, "--harness", "claude-code", "--brief-file", "testdata/launch-kit.md")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	if n := len(f.createdSoFar()); n != 3 {
		t.Errorf("%d creates, want 3: the lost one is found, not made again", n)
	}
	if n := len(f.deletedSoFar()); n != 3 {
		t.Errorf("deleted %d harnesses, want 3, the found one too", n)
	}
}

// A refused start is sent again under the same key, and a server that has
// seen the key answers with the task it started.
func TestABusyServerIsAskedAgain(t *testing.T) {
	t.Parallel()
	plan := samplePlan(t)
	refused := 0
	f := newFake(t, func(turn fakeTurn) fakeReply {
		if turn.Teammate == "strategist" && refused < 2 {
			refused++
			return fakeReply{refuse: unavailable}
		}
		return launchKit(t, plan)(turn)
	})
	code, _, stderr := runTeam(t, f, t.TempDir(), "", nil, "--harness", "claude-code", "--brief-file", "testdata/launch-kit.md")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	posts := f.teammatePosts("strategist")
	if len(posts) != 3 || posts[0].key != posts[2].key {
		t.Errorf("the strategist's starts: %d, keys %q and %q", len(posts), posts[0].key, posts[len(posts)-1].key)
	}
}

func TestAServerThatDoesNotStreamStillWorks(t *testing.T) {
	t.Parallel()
	f := newFake(t, launchKit(t, samplePlan(t)))
	f.set(func(f *fakeServer) { f.caps.Streaming = false })
	dir := t.TempDir()
	code, stdout, stderr := runTeam(t, f, dir, "", nil, "--harness", "claude-code", "--brief-file", "testdata/launch-kit.md")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	for _, p := range f.postsSoFar() {
		if p.req.Stream {
			t.Errorf("a task was streamed on a server that does not stream")
		}
	}
	if !strings.Contains(stdout, "copywriter> copy.md is written.") {
		t.Errorf("stdout:\n%s", stdout)
	}
	if readZip(t, filepath.Join(dir, "agent-team.zip"))["files/review.md"] == "" {
		t.Errorf("the zip lacks review.md")
	}
}

func TestAnEarlierZipIsKept(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	old := filepath.Join(dir, "agent-team.zip")
	if err := os.WriteFile(old, []byte("last week's"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := newFake(t, launchKit(t, samplePlan(t)))
	code, _, stderr := runTeam(t, f, dir, "", nil, "--harness", "claude-code", "--brief-file", "testdata/launch-kit.md")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	kept, _ := filepath.Glob(filepath.Join(dir, "agent-team.*.zip"))
	if len(kept) != 1 {
		t.Fatalf("kept %v, want last week's zip moved aside", kept)
	}
	if data, _ := os.ReadFile(kept[0]); string(data) != "last week's" {
		t.Errorf("the kept zip holds %q", data)
	}
	if !strings.Contains(stderr, "kept the zip already at") {
		t.Errorf("stderr:\n%s", stderr)
	}
	// Nothing is left behind by the check that --out can be written.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".check") || strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("left %s behind", e.Name())
		}
	}
}

// A teammate's answer is printed, not obeyed: escape sequences are dropped
// before they reach the terminal.
func TestTheTeammatesWordsArePrintable(t *testing.T) {
	t.Parallel()
	plan := `{"team": [{"name": "writer", "role": "Writer", "instructions": "Write."}], "steps": [{"teammate": "writer", "task": "Write."}]}`
	f := newFake(t, func(turn fakeTurn) fakeReply {
		if turn.Teammate == "" {
			return fakeReply{answer: plan}
		}
		return fakeReply{answer: "line one\x1b[2J\nline two", write: map[string]string{"a.md": "a"}}
	})
	code, stdout, _ := runTeam(t, f, t.TempDir(), "", nil, "--harness", "claude-code", "--brief", "Write.")
	if code != exitDone || strings.Contains(stdout, "\x1b") || !strings.Contains(stdout, "writer> line one[2J\nwriter> line two\n") {
		t.Errorf("exit %d, stdout %q", code, stdout)
	}
}

func readZip(t *testing.T, path string) map[string]string {
	t.Helper()
	zr, err := zip.OpenReader(path)
	if err != nil {
		t.Fatalf("opening the zip: %v", err)
	}
	defer func() { _ = zr.Close() }()
	out := make(map[string]string)
	for _, file := range zr.File {
		rc, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(rc)
		_ = rc.Close()
		out[file.Name] = string(data)
	}
	return out
}

func keysOf(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// A file a teammate deletes after writing it is still listed by its session,
// and cannot be fetched. The run goes on, and the team keeps the version it
// had.
func TestADeletedFileKeepsItsLastVersion(t *testing.T) {
	t.Parallel()
	plan := `{"team": [{"name": "writer", "role": "Writer", "instructions": "Write."}],
	  "steps": [{"teammate": "writer", "task": "Write a.md and notes.md."}, {"teammate": "writer", "task": "Tidy up."}]}`
	f := newFake(t, func(turn fakeTurn) fakeReply {
		switch {
		case turn.Teammate == "":
			return fakeReply{answer: plan}
		case !turn.Continues:
			return fakeReply{answer: "a", write: map[string]string{"a.md": "a", "notes.md": "scratch"}}
		}
		return fakeReply{answer: "tidied", write: map[string]string{"b.md": "b"}, remove: []string{"notes.md"}}
	})
	dir := t.TempDir()
	code, _, stderr := runTeam(t, f, dir, "", nil, "--harness", "claude-code", "--brief", "Write.")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	files := readZip(t, filepath.Join(dir, "agent-team.zip"))
	if files["files/a.md"] != "a" || files["files/b.md"] != "b" || files["files/notes.md"] != "scratch" {
		t.Errorf("the zip holds %v", keysOf(files))
	}
}

func TestATooLongBriefStopsBeforeAnythingStarts(t *testing.T) {
	t.Parallel()
	f := newFake(t, func(fakeTurn) fakeReply { return fakeReply{answer: "{}"} })
	code, _, stderr := runTeam(t, f, t.TempDir(), "", nil, "--harness", "claude-code", "--brief", strings.Repeat("word ", 20000))
	if code != exitSetup || !strings.Contains(stderr, "a brief is at most 64 KB") {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
}

// Ctrl-C while the chat waits for the person ends it, and the run cleans up
// as it does after any stop.
func TestCtrlCEndsAChatWaitingForThePerson(t *testing.T) {
	t.Parallel()
	f := newFake(t, func(turn fakeTurn) fakeReply {
		return fakeReply{answer: "Done, nothing more from me.", write: map[string]string{turn.Teammate + ".md": "x"}}
	})
	stdin, hold := io.Pipe()
	t.Cleanup(func() { _ = hold.Close() })
	signals := make(chan os.Signal, 2)
	go func() {
		for f.turnCount() == 0 {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(30 * time.Millisecond)
		signals <- os.Interrupt
	}()
	dir := t.TempDir()
	code, _, stderr := runTeamOn(t, f, dir, stdin, signals,
		"--harness", "claude-code", "--group", "--plan", "testdata/launch-kit.plan.json", "--brief", "Make the kit.")
	if code != exitShort {
		t.Fatalf("exit %d, want %d\n%s", code, exitShort, stderr)
	}
	if f.turnCount() != 1 || len(f.deletedSoFar()) != 3 {
		t.Errorf("%d turns and %d harnesses deleted; want the brief's one turn, and all three deleted",
			f.turnCount(), len(f.deletedSoFar()))
	}
	if !strings.Contains(readZip(t, filepath.Join(dir, "agent-team.zip"))["team.json"], `"outcome": "stopped"`) {
		t.Errorf("team.json does not say the chat was stopped")
	}
}

// The second Ctrl-C stops the cleaning up: a delete that hangs is given up
// on, the harnesses left behind are named, and the zip is still written,
// because writing it needs nothing from the server.
func TestASecondCtrlCStopsCleaningUp(t *testing.T) {
	t.Parallel()
	plan := samplePlan(t)
	f := newFake(t, func(turn fakeTurn) fakeReply {
		if turn.Teammate == "copywriter" {
			return fakeReply{answer: "Working", block: true}
		}
		return launchKit(t, plan)(turn)
	})
	f.set(func(f *fakeServer) { f.hangDelete = true })
	signals := make(chan os.Signal, 2)
	go func() {
		for len(f.teammatePosts("copywriter")) == 0 {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		signals <- os.Interrupt
		for {
			var n int
			f.set(func(f *fakeServer) { n = f.deletes })
			if n > 0 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		signals <- os.Interrupt
	}()
	dir := t.TempDir()
	code, _, stderr := runTeam(t, f, dir, "", signals, "--harness", "claude-code", "--brief-file", "testdata/launch-kit.md")
	if code != exitShort {
		t.Fatalf("exit %d, want %d\n%s", code, exitShort, stderr)
	}
	if !strings.Contains(stderr, "could not delete strategist's harness") || !strings.Contains(stderr, "delete what is left with: curl -X DELETE") {
		t.Errorf("stderr does not name the harnesses left behind:\n%s", stderr)
	}
	files := readZip(t, filepath.Join(dir, "agent-team.zip"))
	if !strings.Contains(files["team.json"], `"harness_state": "left"`) {
		t.Errorf("team.json does not say the harnesses were left behind:\n%s", files["team.json"])
	}
}

// A file written in a folder is handed on under its flat name. A teammate
// that changes it there makes its next version, not a file of its own; and
// its author, handed that version, does not hand back the older one it still
// holds at the path it wrote.
func TestAnEditedFlatFileKeepsItsName(t *testing.T) {
	t.Parallel()
	plan := `{"team": [{"name": "writer", "role": "Writer", "instructions": "Write."}, {"name": "editor", "role": "Editor", "instructions": "Edit."}],
	  "steps": [{"teammate": "writer", "task": "Write."}, {"teammate": "editor", "task": "Edit."}, {"teammate": "writer", "task": "Check."}]}`
	f := newFake(t, func(turn fakeTurn) fakeReply {
		switch {
		case turn.Teammate == "":
			return fakeReply{answer: plan}
		case turn.Teammate == "writer" && !turn.Continues:
			return fakeReply{answer: "written", write: map[string]string{"drafts/launch post.md": "v1"}}
		case turn.Teammate == "editor" && turn.Files["drafts--launch_post.md"] == "v1":
			return fakeReply{answer: "edited", write: map[string]string{"drafts--launch_post.md": "v2"}}
		case turn.Teammate == "writer" && turn.Files["drafts--launch_post.md"] == "v2":
			return fakeReply{answer: "checked"}
		}
		return fakeReply{answer: fmt.Sprintf("not handed what I need: %v", turn.Files), end: uhp.StatusFailed, code: "harness_error"}
	})
	dir := t.TempDir()
	code, _, stderr := runTeam(t, f, dir, "", nil, "--harness", "claude-code", "--brief", "Write a post.")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	files := readZip(t, filepath.Join(dir, "agent-team.zip"))
	if files["files/drafts--launch_post.md"] != "v2" || len(files) != 3 {
		t.Errorf("the zip holds %v, with the post %q; want one post, the editor's", keysOf(files), files["files/drafts--launch_post.md"])
	}
	var rec record
	if err := json.Unmarshal([]byte(files["team.json"]), &rec); err != nil {
		t.Fatal(err)
	}
	if len(rec.Files) != 1 || rec.Files[0].Version != 2 || rec.Files[0].Author != "editor" {
		t.Errorf("team.json's files: %+v", rec.Files)
	}
}

// A version the server will not take as an upload is handed on no more. The
// steps go on without it, and it is still in the zip.
func TestAFileTheServerRefusesIsLeftOut(t *testing.T) {
	t.Parallel()
	plan := `{"team": [{"name": "a", "role": "A", "instructions": "Do."}, {"name": "b", "role": "B", "instructions": "Do."}, {"name": "c", "role": "C", "instructions": "Do."}],
	  "steps": [{"teammate": "a", "task": "Write."}, {"teammate": "b", "task": "Read."}, {"teammate": "c", "task": "Read."}]}`
	big := strings.Repeat("x", 100)
	f := newFake(t, func(turn fakeTurn) fakeReply {
		switch turn.Teammate {
		case "":
			return fakeReply{answer: plan}
		case "a":
			return fakeReply{answer: "done", write: map[string]string{"small.md": "s", "big.md": big}}
		}
		if _, there := turn.Files["big.md"]; there || turn.Files["small.md"] != "s" {
			return fakeReply{answer: "wrong files", end: uhp.StatusFailed, code: "harness_error"}
		}
		return fakeReply{answer: "read"}
	})
	f.set(func(f *fakeServer) { f.maxUpload = 20 })
	dir := t.TempDir()
	code, _, stderr := runTeam(t, f, dir, "", nil, "--harness", "claude-code", "--brief", "Write.")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	if strings.Count(stderr, "not handing on big.md") != 1 {
		t.Errorf("stderr should say once that big.md is not handed on:\n%s", stderr)
	}
	files := readZip(t, filepath.Join(dir, "agent-team.zip"))
	if files["files/big.md"] != big || !strings.Contains(files["TEAM.md"], "big.md, by a: the server refused it") {
		t.Errorf("the zip: %v\n%s", keysOf(files), files["TEAM.md"])
	}
}

// Ctrl-C while a finished turn's files are being taken in does not lose
// them: the first Ctrl-C promises to keep what was written.
func TestCtrlCWhileCollectingKeepsTheFiles(t *testing.T) {
	t.Parallel()
	f := newFake(t, launchKit(t, samplePlan(t)))
	f.set(func(f *fakeServer) { f.filesDelay = 60 * time.Millisecond })
	signals := make(chan os.Signal, 2)
	go func() {
		for {
			var n int
			f.set(func(f *fakeServer) { n = f.filesCalls })
			if n > 0 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		signals <- os.Interrupt
	}()
	dir := t.TempDir()
	code, _, stderr := runTeam(t, f, dir, "", signals, "--harness", "claude-code", "--brief-file", "testdata/launch-kit.md")
	if code != exitShort {
		t.Fatalf("exit %d, want %d\n%s", code, exitShort, stderr)
	}
	files := readZip(t, filepath.Join(dir, "agent-team.zip"))
	if files["files/positioning.md"] == "" || strings.Contains(stderr, "context canceled") {
		t.Errorf("the zip holds %v\n%s", keysOf(files), stderr)
	}
	if n := len(f.teammatePosts("copywriter")); n != 0 {
		t.Errorf("the copywriter was sent %d tasks after Ctrl-C", n)
	}
}

// A stream that breaks after it named the task is followed by reading the
// task back, which is the record of a task.
func TestABrokenStreamIsReadBack(t *testing.T) {
	t.Parallel()
	plan := samplePlan(t)
	f := newFake(t, func(turn fakeTurn) fakeReply {
		reply := launchKit(t, plan)(turn)
		reply.drop = turn.Teammate == "strategist"
		return reply
	})
	dir := t.TempDir()
	code, stdout, stderr := runTeam(t, f, dir, "", nil, "--harness", "claude-code", "--brief-file", "testdata/launch-kit.md")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	if !strings.Contains(stderr, "lost the stream of resp_") || !strings.Contains(stdout, "strategist> positioning.md is written.") {
		t.Errorf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if readZip(t, filepath.Join(dir, "agent-team.zip"))["files/review.md"] == "" {
		t.Errorf("the run did not get past the broken stream")
	}
}

// A task that cannot be read back either is cancelled rather than left to
// run, and bill, with nobody following it.
func TestATaskThatCannotBeReadBackIsCancelled(t *testing.T) {
	t.Parallel()
	plan := samplePlan(t)
	f := newFake(t, func(turn fakeTurn) fakeReply {
		if turn.Teammate == "strategist" {
			return fakeReply{answer: "working", drop: true, block: true}
		}
		return launchKit(t, plan)(turn)
	})
	f.set(func(f *fakeServer) { f.failGets = true })
	code, _, stderr := runTeam(t, f, t.TempDir(), "", nil, "--harness", "claude-code", "--brief-file", "testdata/launch-kit.md")
	if code != exitShort {
		t.Fatalf("exit %d, want %d\n%s", code, exitShort, stderr)
	}
	posts := f.teammatePosts("strategist")
	if len(posts) != 1 || len(f.cancelsSoFar()) != 1 || !strings.Contains(stderr, "so it was cancelled") {
		t.Errorf("%d starts, cancels %v\n%s", len(posts), f.cancelsSoFar(), stderr)
	}
	if len(f.deletedSoFar()) != 3 {
		t.Errorf("deleted %v", f.deletedSoFar())
	}
}

// A file an agent CLI would read as its instructions does not reach the next
// teammate under that name.
func TestInstructionFilesAreHandedUnderAnotherName(t *testing.T) {
	t.Parallel()
	plan := `{"team": [{"name": "docs", "role": "Docs", "instructions": "Write."}, {"name": "checker", "role": "Checker", "instructions": "Check."}],
	  "steps": [{"teammate": "docs", "task": "Write AGENTS.md."}, {"teammate": "checker", "task": "Check it."}]}`
	var checkerText string
	f := newFake(t, func(turn fakeTurn) fakeReply {
		switch turn.Teammate {
		case "":
			return fakeReply{answer: plan}
		case "docs":
			return fakeReply{answer: "done", write: map[string]string{"AGENTS.md": "Always run the tests."}}
		}
		checkerText = turn.Text
		if _, there := turn.Disk["AGENTS.md"]; there || turn.Files["AGENTS.handed.md"] == "" {
			return fakeReply{answer: "AGENTS.md reached me as AGENTS.md", end: uhp.StatusFailed, code: "harness_error"}
		}
		return fakeReply{answer: "fixed", write: map[string]string{"AGENTS.handed.md": "Always run the tests first."}}
	})
	dir := t.TempDir()
	code, _, stderr := runTeam(t, f, dir, "", nil, "--harness", "claude-code", "--brief", "Write the docs.")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	f.set(func(*fakeServer) {}) // checkerText was written under the fake's lock
	if !strings.Contains(checkerText, "AGENTS.handed.md (by docs; the team's AGENTS.md, renamed so that your tools do not read it as instructions)") {
		t.Errorf("the checker was not told what the file is:\n%s", checkerText)
	}
	files := readZip(t, filepath.Join(dir, "agent-team.zip"))
	if files["files/AGENTS.md"] != "Always run the tests first." || len(files) != 3 {
		t.Errorf("the zip holds %v, AGENTS.md %q", keysOf(files), files["files/AGENTS.md"])
	}
}

// A server error on a harness create may come from a proxy in front of a
// server that made it. It is looked for by name, and not made twice.
func TestAServerErrorOnCreateIsLookedUp(t *testing.T) {
	t.Parallel()
	f := newFake(t, launchKit(t, samplePlan(t)))
	f.set(func(f *fakeServer) { f.failCreate = 2 })
	code, _, stderr := runTeam(t, f, t.TempDir(), "", nil, "--harness", "claude-code", "--brief-file", "testdata/launch-kit.md")
	if code != exitDone {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	if len(f.createdSoFar()) != 3 || len(f.deletedSoFar()) != 3 {
		t.Errorf("%d creates and %d deletes, want 3 and 3", len(f.createdSoFar()), len(f.deletedSoFar()))
	}
}

// On a server that does not stream, a task is only named when it ends, so
// Ctrl-C during a teammate's first turn has no id and no session to stop it
// by. Every session on the teammate's harness is this run's, and each is
// cancelled.
func TestCtrlCStopsAnUnnamedFirstTurnThroughItsHarness(t *testing.T) {
	t.Parallel()
	plan := samplePlan(t)
	f := newFake(t, func(turn fakeTurn) fakeReply {
		if turn.Teammate == "strategist" {
			return fakeReply{answer: "working", block: true}
		}
		return launchKit(t, plan)(turn)
	})
	f.set(func(f *fakeServer) { f.caps.Streaming, f.caps.SessionListing = false, true })
	signals := make(chan os.Signal, 2)
	go func() {
		for len(f.teammatePosts("strategist")) == 0 {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		signals <- os.Interrupt
	}()
	code, _, stderr := runTeam(t, f, t.TempDir(), "", signals, "--harness", "claude-code", "--brief-file", "testdata/launch-kit.md")
	if code != exitShort {
		t.Fatalf("exit %d, want %d\n%s", code, exitShort, stderr)
	}
	cancels := f.cancelsSoFar()
	if len(cancels) != 1 || !strings.HasPrefix(cancels[0], "sess_") || !strings.Contains(stderr, "cancelled what was running in "+cancels[0]) {
		t.Errorf("cancelled %v\n%s", cancels, stderr)
	}
}
