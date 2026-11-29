package askuser

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

var asked = time.Unix(1_800_000_000, 0)

func TestParseReadsEachKind(t *testing.T) {
	yesNo := []uhp.InputRequestOption{{ID: "yes", Label: "Yes"}, {ID: "no", Label: "No"}}
	cases := []struct {
		name string
		args string
		want Question
	}{
		{
			name: "a choice",
			args: `{"kind":"choice","prompt":" Which colour? ","options":[{"id":"red","label":"Red"},{"id":"blue","label":"Blue"}]}`,
			want: Question{Kind: KindChoice, Prompt: "Which colour?", Options: []uhp.InputRequestOption{
				{ID: "red", Label: "Red"}, {ID: "blue", Label: "Blue"}}},
		},
		{
			name: "a choice written as strings",
			args: `{"kind":"choice","prompt":"Which colour?","options":["red","blue"]}`,
			want: Question{Kind: KindChoice, Prompt: "Which colour?", Options: []uhp.InputRequestOption{
				{ID: "red", Label: "red"}, {ID: "blue", Label: "blue"}}},
		},
		{
			name: "a confirm with no options is yes or no",
			args: `{"kind":"confirm","prompt":"Delete 14 files?"}`,
			want: Question{Kind: KindConfirm, Prompt: "Delete 14 files?", Options: yesNo},
		},
		{
			name: "a confirm with options of its own keeps them",
			args: `{"kind":"confirm","prompt":"Deploy?","options":[{"id":"go","label":"Go"},{"id":"wait","label":"Wait"}]}`,
			want: Question{Kind: KindConfirm, Prompt: "Deploy?", Options: []uhp.InputRequestOption{
				{ID: "go", Label: "Go"}, {ID: "wait", Label: "Wait"}}},
		},
		{
			name: "free text, with an unknown field ignored",
			args: `{"kind":"free_text","prompt":"Which branch?","urgency":"high"}`,
			want: Question{Kind: KindFreeText, Prompt: "Which branch?"},
		},
		{
			name: "a secret that expires",
			args: `{"kind":"secret","prompt":"The deploy token?","expires_in_seconds":600}`,
			want: Question{Kind: KindSecret, Prompt: "The deploy token?", ExpiresAt: asked.Unix() + 600},
		},
		{
			name: "an expiry in fractions of a second is rounded down",
			args: `{"kind":"free_text","prompt":"Name?","expires_in_seconds":90.9}`,
			want: Question{Kind: KindFreeText, Prompt: "Name?", ExpiresAt: asked.Unix() + 90},
		},
		{
			name: "a null options and expiry are absent",
			args: `{"kind":"free_text","prompt":"Name?","options":null,"expires_in_seconds":null}`,
			want: Question{Kind: KindFreeText, Prompt: "Name?"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Parse(tc.args, asked)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

// Every refusal names what to change, because it goes back to the model as the
// tool's error and the model asks again from it.
func TestParseRefusesWithAReasonTheModelCanActOn(t *testing.T) {
	long := strings.Repeat("x", maxPromptRunes+1)
	many := `[` + strings.Repeat(`"a",`, maxOptions) + `"z"]`
	cases := []struct {
		name, args, says string
	}{
		{"not JSON", `kind: choice`, "JSON object"},
		{"a JSON array", `[1,2]`, "JSON object"},
		{"empty", ``, "JSON object"},
		{"no kind", `{"prompt":"Which?"}`, "kind must be one of"},
		{"an unknown kind", `{"kind":"vote","prompt":"Which?"}`, "kind must be one of"},
		{"a kind that is not a string", `{"kind":3,"prompt":"Which?"}`, "kind must be one of"},
		{"no prompt", `{"kind":"free_text"}`, "prompt must be"},
		{"a blank prompt", `{"kind":"free_text","prompt":"   "}`, "prompt must be"},
		{"a prompt too long", `{"kind":"free_text","prompt":"` + long + `"}`, "longer than"},
		{"a choice of one", `{"kind":"choice","prompt":"Which?","options":["a"]}`, "at least two"},
		{"a choice of none", `{"kind":"choice","prompt":"Which?"}`, "at least two"},
		{"a confirm of one", `{"kind":"confirm","prompt":"Sure?","options":["a"]}`, "two answers"},
		{"options on free text", `{"kind":"free_text","prompt":"Name?","options":["a","b"]}`, "takes no options"},
		{"options on a secret", `{"kind":"secret","prompt":"Key?","options":["a","b"]}`, "takes no options"},
		{"options not a list", `{"kind":"choice","prompt":"Which?","options":"a,b"}`, "list of"},
		{"an option with no label", `{"kind":"choice","prompt":"Which?","options":[{"id":"a"},{"id":"b","label":"B"}]}`, "id and a label"},
		{"an option of the wrong shape", `{"kind":"choice","prompt":"Which?","options":[1,2]}`, "id and a label"},
		{"two options with one id", `{"kind":"choice","prompt":"Which?","options":["a","a"]}`, "appears twice"},
		{"too many options", `{"kind":"choice","prompt":"Which?","options":` + many + `}`, "at most"},
		{"an expiry of zero", `{"kind":"free_text","prompt":"Name?","expires_in_seconds":0}`, "expires_in_seconds"},
		{"an expiry that is a string", `{"kind":"free_text","prompt":"Name?","expires_in_seconds":"60"}`, "expires_in_seconds"},
		{"an expiry past any sane wait", `{"kind":"free_text","prompt":"Name?","expires_in_seconds":1e12}`, "expires_in_seconds"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(tc.args, asked)
			if err == nil {
				t.Fatalf("Parse(%s) accepted it", tc.args)
			}
			if !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("the refusal %q does not say %q", err, tc.says)
			}
		})
	}
}

func TestAnAnswerFitsItsQuestion(t *testing.T) {
	choice := Question{Kind: KindChoice, Prompt: "Which?", Options: []uhp.InputRequestOption{
		{ID: "red", Label: "Red"}, {ID: "blue", Label: "Blue"}}}
	confirm, err := Parse(`{"kind":"confirm","prompt":"Sure?"}`, asked)
	if err != nil {
		t.Fatal(err)
	}
	text := Question{Kind: KindFreeText, Prompt: "Name?"}
	secret := Question{Kind: KindSecret, Prompt: "Key?"}

	for _, tc := range []struct {
		q      Question
		answer string
		fits   bool
	}{
		{choice, "red", true},
		{choice, "Red", false}, // the id, not the label
		{choice, "green", false},
		{choice, "", false},
		{confirm, "yes", true},
		{confirm, "no", true},
		{confirm, "y", false},
		{text, "main", true},
		{text, " ", false},
		{secret, "s3cr3t", true},
		{secret, "", false},
		{secret, "to\x00ken", false}, // an environment variable cannot hold it
	} {
		err := tc.q.Fits(tc.answer)
		if (err == nil) != tc.fits {
			t.Errorf("%s question, answer %q: fits=%v, want %v (%v)", tc.q.Kind, tc.answer, err == nil, tc.fits, err)
		}
	}
	if err := choice.Fits("green"); !strings.Contains(err.Error(), `"red", "blue"`) {
		t.Errorf("a refused choice should list the ids it takes: %v", err)
	}
}

func TestTheQuestionAsProseListsItsOptions(t *testing.T) {
	q := Question{Kind: KindChoice, Prompt: "Which colour?", Options: []uhp.InputRequestOption{
		{ID: "red", Label: "Red"}, {ID: "blue", Label: "Blue"}}}
	if got, want := q.Text(), "Which colour?\n- Red (red)\n- Blue (blue)"; got != want {
		t.Fatalf("Text() = %q, want %q", got, want)
	}
	if got := (Question{Kind: KindFreeText, Prompt: "Name?"}).Text(); got != "Name?" {
		t.Fatalf("free text Text() = %q", got)
	}
	if got := q.Label("blue"); got != "Blue" {
		t.Fatalf(`Label("blue") = %q`, got)
	}
	if got := q.Label("green"); got != "" {
		t.Fatalf(`Label("green") = %q, want ""`, got)
	}
}

// The supervisor ends a turn only on a result that is the tool saying yes. Its
// refusals, and a runtime's own words for a call it never made, do not.
func TestOnlyAnAcceptedResultEndsATurn(t *testing.T) {
	if !Accepted(acceptedResult) {
		t.Fatal("the tool's own accepted result is not read as accepted")
	}
	for _, out := range []string{
		"",
		"ask_user did not accept the question: a choice needs at least two options. Correct it and call ask_user again.",
		"Claude requested permissions to use mcp__uhpd__ask_user, but you haven't granted it yet.",
		`{"status":"ok"}`,
	} {
		if Accepted(out) {
			t.Errorf("Accepted(%q) = true", out)
		}
	}
}
