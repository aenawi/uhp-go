package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Plan is what the planner answers with: the team, and the steps it works
// through. It is also the file --plan reads and --plan-only prints, so a plan
// can be read, changed by hand and run without asking for another.
type Plan struct {
	Team []Teammate `json:"team"`
	// Steps run in order. Group mode has none: the team talks instead.
	Steps []Step `json:"steps,omitempty"`
}

// Teammate is one specialist on the team.
type Teammate struct {
	// Name is how the others mention it, as @name, and what its harness is
	// named after.
	Name string `json:"name"`
	// Role is a few words: what it is on the team for.
	Role string `json:"role"`
	// Agent is the --harness entry its harness is made on. It may be left
	// out when --harness names one.
	Agent string `json:"agent,omitempty"`
	// Instructions are written to it, and become part of its harness's
	// system prompt.
	Instructions string `json:"instructions"`
}

// Step is one piece of the work, for one teammate.
type Step struct {
	Teammate string `json:"teammate"`
	Task     string `json:"task"`
}

// rules are what a plan is checked against: the mode, the agents a teammate
// may work on, and how big the team and the plan may be.
type rules struct {
	group    bool
	agents   []string // the --harness keys, the planner's first
	maxTeam  int
	maxSteps int
}

// The limits on what a plan says. They keep a plan readable, and they keep
// what the planner writes, which becomes each teammate's standing
// instructions, to the size of a page.
const (
	maxNameLen         = 24
	maxRoleLen         = 80
	maxInstructionsLen = 2000
	maxTaskLen         = 1000
	maxPlanBytes       = 64 << 10
)

// namePattern is a teammate's name: lower case words joined by single
// hyphens. That is what an @mention can find in running text without
// guessing where the name stops, and what a harness name and a file name can
// carry as it is.
var namePattern = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

// reserved are names a teammate cannot have: the words the chat and the
// record use for someone else.
var reserved = []string{"you", "person", "all", "everyone", "team", "planner", "agent-team"}

// planText is the JSON object in a planner's answer: the whole answer when it
// starts with "{", or the inside of its one fenced code block. Anything else
// is refused rather than searched for an object, because agents like to put a
// plan in a fence, and a plan that has to be dug out of prose is one the
// planner did not settle on.
func planText(answer string) (string, error) {
	s := strings.TrimSpace(answer)
	if strings.HasPrefix(s, "{") {
		return s, nil
	}
	blocks := fencedBlocks(s)
	switch len(blocks) {
	case 0:
		return "", errors.New("the answer holds no JSON object; answer with the plan alone, as one JSON object")
	case 1:
		inner := strings.TrimSpace(blocks[0])
		if strings.HasPrefix(inner, "{") {
			return inner, nil
		}
		return "", errors.New("the answer's code block holds no JSON object")
	}
	return "", fmt.Errorf("the answer has %d code blocks; answer with one JSON object and nothing else", len(blocks))
}

// fencedBlocks is the content of each fenced code block in s, opened by a line
// of three or more backticks or tildes and closed by a line of at least as
// many of the same. A block left open runs to the end.
func fencedBlocks(s string) []string {
	var blocks []string
	var cur strings.Builder
	fence := ""
	for line := range strings.Lines(s) {
		trimmed := strings.TrimSpace(line)
		if fence == "" {
			if f := fenceOf(trimmed); f != "" {
				fence = f
				cur.Reset()
			}
			continue
		}
		if strings.HasPrefix(trimmed, fence) && strings.Trim(trimmed, fence[:1]) == "" {
			blocks = append(blocks, cur.String())
			fence = ""
			continue
		}
		cur.WriteString(line)
	}
	if fence != "" {
		blocks = append(blocks, cur.String())
	}
	return blocks
}

// fenceOf is the fence a line opens, such as "```", or "" when it opens none.
// A run of backticks followed by another backtick on the same line is inline
// code that starts the line, such as "```x``` then", and opens nothing.
func fenceOf(line string) string {
	for _, c := range []string{"`", "~"} {
		n := len(line) - len(strings.TrimLeft(line, c))
		if n >= 3 {
			if c == "`" && strings.Contains(line[n:], "`") {
				return ""
			}
			return line[:n]
		}
	}
	return ""
}

// decodePlan reads a plan strictly, and checks it. Strictly means one JSON
// object, no field a plan does not have, values of the right types and
// nothing after it; then every rule the planner was given is checked. All the
// problems come back together, so that one repair turn can fix them all.
func decodePlan(text string, r rules) (*Plan, []string) {
	if len(text) > maxPlanBytes {
		return nil, []string{fmt.Sprintf("the plan is %d KB; a plan fits in %d KB", len(text)>>10, maxPlanBytes>>10)}
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.DisallowUnknownFields()
	var p Plan
	if err := dec.Decode(&p); err != nil {
		return nil, []string{jsonProblem(err)}
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, []string{"there is more after the JSON object; send the object alone"}
	}
	if problems := p.check(r); len(problems) > 0 {
		return nil, problems
	}
	return &p, nil
}

// jsonProblem says what is wrong with JSON that did not decode into a plan, in
// words a planner can act on.
func jsonProblem(err error) string {
	var syntax *json.SyntaxError
	var typ *json.UnmarshalTypeError
	switch {
	case errors.Is(err, io.EOF):
		return "the answer is empty"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "the JSON object is cut off before its end"
	case errors.As(err, &syntax):
		return fmt.Sprintf("it is not valid JSON at byte %d: %s", syntax.Offset, strings.TrimPrefix(syntax.Error(), "json: "))
	case errors.As(err, &typ):
		field := typ.Field
		if field == "" {
			field = "the plan"
		}
		return fmt.Sprintf("%s must be %s, not %s", field, kindOf(typ.Type.Kind().String()), typ.Value)
	case strings.HasPrefix(err.Error(), "json: unknown field "):
		return fmt.Sprintf("%s: a plan has only team and steps, a teammate only name, role, agent and "+
			"instructions, and a step only teammate and task", strings.TrimPrefix(err.Error(), "json: "))
	}
	return strings.TrimPrefix(err.Error(), "json: ")
}

func kindOf(kind string) string {
	switch kind {
	case "slice":
		return "a list"
	case "struct":
		return "an object"
	case "string":
		return "a string"
	}
	return kind
}

// check holds a decoded plan to the rules the planner was given, and returns
// every problem it finds. It also tidies the plan as it goes: it trims the
// text, gives each teammate the only agent when --harness names one, and
// drops the steps in group mode, which has none.
//
// It drops the characters printable drops, too: controls, and the ones that
// reorder text or hide it on screen. A plan is read by a person, with
// --plan-only, before it is run, and what they read has to be what the
// teammates are given.
func (p *Plan) check(r rules) []string {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	switch {
	case len(p.Team) == 0:
		add("team lists no teammates; it needs 1 to %d", r.maxTeam)
	case len(p.Team) > r.maxTeam:
		add("team lists %d teammates; the most is %d", len(p.Team), r.maxTeam)
	}
	names := make(map[string]bool, len(p.Team))
	for i := range p.Team {
		tm := &p.Team[i]
		at := fmt.Sprintf("team[%d]", i)
		tm.Name, tm.Role = tidy(tm.Name), tidy(tm.Role)
		tm.Agent, tm.Instructions = tidy(tm.Agent), tidy(tm.Instructions)

		switch {
		case tm.Name == "":
			add("%s.name is missing", at)
		case utf8.RuneCountInString(tm.Name) > maxNameLen:
			add("%s.name %s is longer than %d characters", at, quote(tm.Name), maxNameLen)
		case !namePattern.MatchString(tm.Name):
			add("%s.name %s: use lower case letters and digits, with single hyphens between words, "+
				"starting with a letter", at, quote(tm.Name))
		case slices.Contains(reserved, tm.Name):
			add("%s.name %q is a word the team uses for someone else; choose another", at, tm.Name)
		case names[tm.Name]:
			add("%s.name %q is taken by another teammate; names are unique", at, tm.Name)
		}
		names[tm.Name] = true

		switch {
		case tm.Role == "":
			add("%s.role is missing", at)
		case strings.ContainsAny(tm.Role, "\r\n"):
			add("%s.role is more than one line", at)
		case utf8.RuneCountInString(tm.Role) > maxRoleLen:
			add("%s.role is longer than %d characters", at, maxRoleLen)
		}

		switch {
		case tm.Agent == "" && len(r.agents) == 1:
			tm.Agent = r.agents[0]
		case tm.Agent == "":
			add("%s.agent is missing; it is one of %s", at, quoteAll(r.agents))
		case !slices.Contains(r.agents, tm.Agent):
			add("%s.agent %s is not one of %s", at, quote(tm.Agent), quoteAll(r.agents))
		}

		switch {
		case tm.Instructions == "":
			add("%s.instructions are missing", at)
		case utf8.RuneCountInString(tm.Instructions) > maxInstructionsLen:
			add("%s.instructions are %d characters; the most is %d", at,
				utf8.RuneCountInString(tm.Instructions), maxInstructionsLen)
		}
	}

	if r.group {
		p.Steps = nil
		return problems
	}
	switch {
	case len(p.Steps) == 0:
		add("steps lists none; it needs 1 to %d", r.maxSteps)
	case len(p.Steps) > r.maxSteps:
		add("steps lists %d; the most is %d", len(p.Steps), r.maxSteps)
	}
	used := make(map[string]bool, len(p.Team))
	for i := range p.Steps {
		st := &p.Steps[i]
		at := fmt.Sprintf("steps[%d]", i)
		st.Teammate, st.Task = tidy(st.Teammate), tidy(st.Task)
		switch {
		case st.Teammate == "":
			add("%s.teammate is missing", at)
		case !names[st.Teammate]:
			add("%s.teammate %s is not on the team", at, quote(st.Teammate))
		}
		used[st.Teammate] = true
		switch {
		case st.Task == "":
			add("%s.task is missing", at)
		case utf8.RuneCountInString(st.Task) > maxTaskLen:
			add("%s.task is %d characters; the most is %d", at, utf8.RuneCountInString(st.Task), maxTaskLen)
		}
	}
	for _, tm := range p.Team {
		if tm.Name != "" && !used[tm.Name] && len(p.Steps) > 0 {
			add("teammate %q has no step; give it one, or leave it off the team", tm.Name)
		}
	}
	return problems
}

// tidy is a plan's text as it is used: printable, and trimmed.
func tidy(s string) string { return strings.TrimSpace(printable(s)) }

// quote is a value from a plan for a message about it: quoted, on one line,
// printable and short, because it is model output and may be anything.
func quote(s string) string {
	s = oneLine(printable(s))
	if utf8.RuneCountInString(s) > 40 {
		s = string([]rune(s)[:39]) + "…"
	}
	return fmt.Sprintf("%q", s)
}

func quoteAll(list []string) string {
	quoted := make([]string, len(list))
	for i, s := range list {
		quoted[i] = fmt.Sprintf("%q", s)
	}
	return strings.Join(quoted, ", ")
}

// plannerInstructions are the planner's instructions for this run: what a
// plan is in this mode, the agents a teammate may work on, and the shape and
// rules of the answer. They travel as the task's instructions, beside the
// person's words as its input.
func plannerInstructions(r rules, seats []*seat) string {
	var b strings.Builder
	b.WriteString("You plan the work for agent-team, which puts together a team of AI agents for one job. " +
		"The job is in this message, in the words of the person who asked for it. Do not do the job yourself, " +
		"write no files and run no commands: answer with a plan.\n\n")
	if r.group {
		fmt.Fprintf(&b, "The team works as a group chat. The person's messages go to the first teammate on the team "+
			"unless they mention another by name, and teammates hand the conversation to each other the same way, "+
			"by writing @name. So put first the teammate who should take the person's messages, and give every "+
			"teammate a clear reason to be asked. Each teammate is a separate agent with its own working directory, "+
			"and agent-team copies into it the files the others have written before each of its turns. Use as few "+
			"teammates as the job needs, and at most %d.\n\n", r.maxTeam)
	} else {
		fmt.Fprintf(&b, "A plan is the team, and the steps it works through, in order. Each teammate is a separate "+
			"agent with its own working directory. Before each step, agent-team copies every file the team has "+
			"written so far into that teammate's directory, so the steps build on each other through files: make "+
			"every step write at least one file, and say in its task which files to read and which to write, by "+
			"name. Give each teammate one clear specialism, and use as few as the job needs: at most %d teammates "+
			"and %d steps. A teammate may take more than one step, and every teammate takes at least one.\n\n",
			r.maxTeam, r.maxSteps)
	}

	if len(seats) == 1 {
		fmt.Fprintf(&b, "Every teammate works on the same agent, %q (%s), so \"agent\" may be left out.\n\n",
			seats[0].Key, seats[0].describe())
	} else {
		b.WriteString("Each teammate works on one of these agents, named in its \"agent\" field:\n\n")
		for _, s := range seats {
			fmt.Fprintf(&b, "- %q: %s\n", s.Key, s.describe())
		}
		b.WriteString("\nWhere one teammate checks another's work, put the two on different agents.\n\n")
	}

	b.WriteString("Answer with one JSON object and nothing else, in this shape:\n\n")
	b.WriteString(`{
  "team": [
    {
      "name": "researcher",
      "role": "Market researcher",
      "agent": ` + jsonString(seats[0].Key) + `,
      "instructions": "Written to the teammate, as you: who it is, what it is good at, how it works, and what good work looks like."
    }
  ]`)
	if r.group {
		b.WriteString("\n}\n\n")
	} else {
		b.WriteString(`,
  "steps": [
    {"teammate": "researcher", "task": "What to do, which files to read, and which files to write, by name."}
  ]
}

`)
	}
	fmt.Fprintf(&b, "- name: lower case letters and digits, with single hyphens between words, starting with a "+
		"letter, at most %d characters, and different for each teammate. Not %s.\n", maxNameLen,
		strings.Join(reserved, ", "))
	fmt.Fprintf(&b, "- role: a few words, on one line, at most %d characters.\n", maxRoleLen)
	fmt.Fprintf(&b, "- instructions: at most %d characters.\n", maxInstructionsLen)
	if !r.group {
		fmt.Fprintf(&b, "- task: at most %d characters.\n", maxTaskLen)
	}
	return b.String()
}

// jsonString is s as a JSON string, quotes and all.
func jsonString(s string) string {
	data, _ := json.Marshal(s) // a string always marshals
	return string(data)
}

// repairText is the one repair turn: what was wrong with the plan, sent back
// to the planner on its own session.
func repairText(problems []string) string {
	var b strings.Builder
	b.WriteString("agent-team could not use that plan:\n\n")
	for _, p := range problems {
		fmt.Fprintf(&b, "- %s\n", p)
	}
	b.WriteString("\nAnswer again with the whole plan, corrected, as one JSON object and nothing else.")
	return b.String()
}
