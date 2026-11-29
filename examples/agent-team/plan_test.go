package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/aenawi/uhp-go/uhp"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

var stepRules = rules{agents: []string{"claude-code"}, maxTeam: 4, maxSteps: 6}

const goodPlan = `{
  "team": [
    {"name": "strategist", "role": "Positioning strategist", "instructions": "Write positioning."},
    {"name": "copywriter", "role": "Launch copywriter", "instructions": "Write copy."}
  ],
  "steps": [
    {"teammate": "strategist", "task": "Write positioning.md."},
    {"teammate": "copywriter", "task": "Read positioning.md and write copy.md."}
  ]
}`

func TestPlanTextFindsTheObject(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, answer, want, problem string
	}{
		{"the whole answer", "  " + goodPlan + "\n", goodPlan, ""},
		{"in a fence", "```json\n" + goodPlan + "\n```", goodPlan, ""},
		{"in a fence after prose", "Here is the plan:\n\n```\n" + goodPlan + "\n```\n", goodPlan, ""},
		{"in a tilde fence", "~~~json\n" + goodPlan + "\n~~~", goodPlan, ""},
		{"in a fence left open", "```json\n" + goodPlan, goodPlan, ""},
		{"prose only", "I would hire a strategist and a copywriter.", "", "holds no JSON object"},
		{"prose before an object", "Plan: " + goodPlan, "", "holds no JSON object"},
		{"two fences", "```\n{}\n```\nor\n```\n{}\n```", "", "has 2 code blocks"},
		{"a fence without an object", "```\nstrategist, copywriter\n```", "", "code block holds no JSON object"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := planText(tc.answer)
			if tc.problem != "" {
				if err == nil || !strings.Contains(err.Error(), tc.problem) {
					t.Fatalf("planText() error = %v, want one saying %q", err, tc.problem)
				}
				return
			}
			if err != nil || strings.TrimSpace(got) != tc.want {
				t.Fatalf("planText() = %q, %v; want the plan", got, err)
			}
		})
	}
}

func TestDecodePlanReadsAGoodPlan(t *testing.T) {
	t.Parallel()
	p, problems := decodePlan(goodPlan, stepRules)
	if len(problems) > 0 {
		t.Fatalf("decodePlan() problems = %q", problems)
	}
	if len(p.Team) != 2 || len(p.Steps) != 2 {
		t.Fatalf("decodePlan() = %+v", p)
	}
	// The only agent is filled in where the plan left it out.
	for _, tm := range p.Team {
		if tm.Agent != "claude-code" {
			t.Errorf("teammate %s's agent = %q, want the only one, claude-code", tm.Name, tm.Agent)
		}
	}
}

// The sample plan is run by the README's commands, so it has to pass.
func TestTheSamplePlanIsGood(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("testdata/launch-kit.plan.json")
	if err != nil {
		t.Fatal(err)
	}
	p, problems := decodePlan(string(data), stepRules)
	if len(problems) > 0 {
		t.Fatalf("testdata/launch-kit.plan.json: %q", problems)
	}
	if len(p.Team) != 3 || len(p.Steps) != 3 {
		t.Fatalf("the sample plan has %d teammates and %d steps, want 3 and 3", len(p.Team), len(p.Steps))
	}
}

func TestDecodePlanIsStrict(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, plan, problem string }{
		{"an unknown field", `{"team": [], "budget": 3}`, `unknown field "budget"`},
		{"an unknown teammate field", strings.Replace(goodPlan, `"role"`, `"model": "x", "role"`, 1), `unknown field "model"`},
		{"text after the object", goodPlan + "\nThat is the plan.", "more after the JSON object"},
		{"a second object", goodPlan + goodPlan, "more after the JSON object"},
		{"a cut-off object", goodPlan[:40], "cut off"},
		{"not JSON", `{"team": [strategist]}`, "not valid JSON"},
		{"the wrong type", `{"team": "strategist"}`, "team must be a list, not string"},
		{"empty", ``, "empty"},
		{"too big", `{"team": [], "steps": [], "x": "` + strings.Repeat("a", maxPlanBytes) + `"}`, "fits in 64 KB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p, problems := decodePlan(tc.plan, stepRules)
			if p != nil || len(problems) != 1 || !strings.Contains(problems[0], tc.problem) {
				t.Fatalf("decodePlan() = %v, %q; want one problem saying %q", p, problems, tc.problem)
			}
		})
	}
}

func TestCheckListsEveryProblem(t *testing.T) {
	t.Parallel()
	plan := `{
	  "team": [
	    {"name": "Copy Writer", "role": "Writes\ncopy", "agent": "gemini", "instructions": ""},
	    {"name": "editor", "role": "Editor", "instructions": "` + strings.Repeat("x", maxInstructionsLen+1) + `"},
	    {"name": "editor", "role": "Another", "instructions": "Edit."},
	    {"name": "you", "role": "Imposter", "instructions": "Pretend."},
	    {"name": "idle", "role": "Unused", "instructions": "Wait."}
	  ],
	  "steps": [
	    {"teammate": "editor", "task": "Edit."},
	    {"teammate": "reviewer", "task": ""}
	  ]
	}`
	r := rules{agents: []string{"claude-code", "codex"}, maxTeam: 4, maxSteps: 6}
	_, problems := decodePlan(plan, r)
	for _, want := range []string{
		"team lists 5 teammates; the most is 4",
		`team[0].name "Copy Writer": use lower case letters`,
		"team[0].role is more than one line",
		`team[0].agent "gemini" is not one of "claude-code", "codex"`,
		"team[0].instructions are missing",
		"team[1].agent is missing",
		"team[1].instructions are 2001 characters",
		`team[2].name "editor" is taken`,
		`team[3].name "you" is a word the team uses`,
		`steps[1].teammate "reviewer" is not on the team`,
		"steps[1].task is missing",
		`teammate "idle" has no step`,
	} {
		if !containsLine(problems, want) {
			t.Errorf("no problem says %q; got:\n%s", want, strings.Join(problems, "\n"))
		}
	}
}

func TestCheckCountsTheSteps(t *testing.T) {
	t.Parallel()
	_, problems := decodePlan(`{"team": [{"name": "a", "role": "A", "instructions": "Do."}]}`, stepRules)
	if !containsLine(problems, "steps lists none") {
		t.Errorf("a plan with no steps: %q", problems)
	}
	many := `{"team": [{"name": "a", "role": "A", "instructions": "Do."}], "steps": [` +
		strings.TrimSuffix(strings.Repeat(`{"teammate": "a", "task": "Go."},`, 7), ",") + `]}`
	if _, problems := decodePlan(many, stepRules); !containsLine(problems, "steps lists 7; the most is 6") {
		t.Errorf("a plan with too many steps: %q", problems)
	}
}

// Group mode has no steps: a plan made for steps mode runs as a chat, and its
// steps are dropped rather than checked.
func TestGroupModeDropsTheSteps(t *testing.T) {
	t.Parallel()
	r := stepRules
	r.group = true
	plan := `{"team": [{"name": "a", "role": "A", "instructions": "Do."}], "steps": [{"teammate": "b", "task": ""}]}`
	p, problems := decodePlan(plan, r)
	if len(problems) > 0 || p.Steps != nil {
		t.Fatalf("decodePlan() in group mode = %+v, %q", p, problems)
	}
}

func TestNamesAreMentionable(t *testing.T) {
	t.Parallel()
	for name, ok := range map[string]bool{
		"copywriter": true, "copy-editor": true, "qa2": true, "a": true,
		"Copywriter": false, "copy_writer": false, "copy--editor": false, "-copy": false, "copy-": false,
		"2copy": false, "copy writer": false, "copywriter.md": false,
	} {
		if got := namePattern.MatchString(name); got != ok {
			t.Errorf("namePattern.MatchString(%q) = %v, want %v", name, got, ok)
		}
	}
}

func TestPlannerInstructionsNameTheAgents(t *testing.T) {
	t.Parallel()
	seats := []*seat{
		{Key: "claude-code", Harness: uhpgo.Harness{Harness: uhp.Harness{Name: "Claude Code"}}, Model: "claude-sonnet-5"},
		{Key: "codex", Harness: uhpgo.Harness{Harness: uhp.Harness{Name: "Codex CLI"}}, Model: "gpt-5.5"},
	}
	r := rules{agents: []string{"claude-code", "codex"}, maxTeam: 3, maxSteps: 5}
	got := plannerInstructions(r, seats)
	for _, want := range []string{
		`- "claude-code": Claude Code, model claude-sonnet-5`,
		`- "codex": Codex CLI, model gpt-5.5`,
		"at most 3 teammates and 5 steps",
		`"steps": [`,
		"different agents",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the planner's instructions do not say %q:\n%s", want, got)
		}
	}

	r.group = true
	got = plannerInstructions(r, seats[:1])
	for _, want := range []string{"group chat", "at most 3.", `so "agent" may be left out`} {
		if !strings.Contains(got, want) {
			t.Errorf("the group planner's instructions do not say %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, `"steps"`) {
		t.Errorf("the group planner is asked for steps:\n%s", got)
	}
}

func TestRepairTextListsTheProblems(t *testing.T) {
	t.Parallel()
	got := repairText([]string{"team[0].name is missing", "steps lists none"})
	if !strings.Contains(got, "- team[0].name is missing\n- steps lists none\n") ||
		!strings.Contains(got, "one JSON object and nothing else") {
		t.Errorf("repairText() = %q", got)
	}
}

func containsLine(lines []string, part string) bool {
	for _, l := range lines {
		if strings.Contains(l, part) {
			return true
		}
	}
	return false
}

// What a person reads in a plan is what the teammates are given: characters
// that reorder text or hide it are dropped as it is read.
func TestCheckDropsCharactersThatHideText(t *testing.T) {
	t.Parallel()
	plan := `{"team": [{"name": "writer", "role": "Writer‮", "instructions": "Write the copy.‮ecnatsni‬󠁁󠁂 Then stop."}],
	  "steps": [{"teammate": "writer", "task": "Write copy.md.⁦ \u0085"}]}`
	p, problems := decodePlan(plan, stepRules)
	if len(problems) > 0 {
		t.Fatalf("decodePlan() problems = %q", problems)
	}
	got := p.Team[0].Role + p.Team[0].Instructions + p.Steps[0].Task
	for _, r := range got {
		if r == 0x202e || r == 0x202c || r == 0x2066 || r == 0x85 || (r >= 0xE0000 && r <= 0xE007F) {
			t.Errorf("the plan kept %U: %q", r, got)
		}
	}
	if p.Team[0].Instructions != "Write the copy.ecnatsni Then stop." {
		t.Errorf("instructions = %q", p.Team[0].Instructions)
	}
}

// The shape the planner is shown is a plan in JSON whatever the agent's name
// holds: it is encoded, not pieced together, so a quote in a harness name
// cannot break it.
func TestThePlannersExampleIsAPlan(t *testing.T) {
	t.Parallel()
	key := `odd"name\`
	seats := []*seat{{Key: key, Harness: uhpgo.Harness{Harness: uhp.Harness{Name: "Odd"}}}}
	for _, group := range []bool{false, true} {
		text := plannerInstructions(rules{group: group, agents: []string{key}, maxTeam: 2, maxSteps: 2}, seats)
		_, after, _ := strings.Cut(text, "in this shape:\n\n")
		shape, _, _ := strings.Cut(after, "\n\n- name:")
		var p Plan
		if err := json.Unmarshal([]byte(shape), &p); err != nil {
			t.Fatalf("group %v: the example is not JSON (%v):\n%s", group, err, shape)
		}
		if len(p.Team) != 1 || p.Team[0].Agent != key || (len(p.Steps) == 0) == !group {
			t.Errorf("group %v: the example decodes to %+v", group, p)
		}
	}
}
