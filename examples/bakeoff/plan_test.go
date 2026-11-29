package main

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

func TestParseEntries(t *testing.T) {
	got, err := parseEntries("harness", " claude-code=claude-opus-5[1m], pi ,,codex=openai/gpt-5.5:high@2026,")
	if err != nil {
		t.Fatal(err)
	}
	want := []entry{{"claude-code", "claude-opus-5[1m]"}, {"pi", ""}, {"codex", "openai/gpt-5.5:high@2026"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if got, err := parseEntries("harness", ""); err != nil || got != nil {
		t.Errorf("an empty list = %+v, %v; want none", got, err)
	}
	for _, bad := range []string{"=opus", "pi=", " , ,"} {
		if _, err := parseEntries("judge", bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestPickModel(t *testing.T) {
	listed := func(models ...uhp.Model) *uhp.HarnessModels { return &uhp.HarnessModels{Models: models} }
	sonnet := uhp.Model{ID: "sonnet", Available: true}
	opus := uhp.Model{ID: "opus", Available: true, Default: true}
	gone := uhp.Model{ID: "haiku"}

	for _, tc := range []struct {
		name    string
		ms      *uhp.HarnessModels
		asked   string
		model   string
		problem string
	}{
		{name: "nothing listed sends what was asked", ms: listed(), asked: "x", model: "x"},
		{name: "an endpoint that failed sends the default", ms: nil, model: ""},
		{name: "the default named by the list", ms: &uhp.HarnessModels{Default: "sonnet", Models: []uhp.Model{opus, sonnet}}, model: "sonnet"},
		{name: "the default marked on a model", ms: listed(sonnet, opus), model: "opus"},
		{name: "an unavailable default gives way", ms: &uhp.HarnessModels{Default: "haiku", Models: []uhp.Model{gone, sonnet}}, model: "sonnet"},
		{name: "nothing available", ms: listed(gone), problem: "none of its models is available right now"},
		{name: "asked and listed", ms: listed(sonnet, opus), asked: "sonnet", model: "sonnet"},
		{name: "asked and not listed", ms: listed(sonnet, opus), asked: "gpt", problem: `it does not list model "gpt"; it lists sonnet, opus`},
		{name: "asked and unavailable", ms: listed(gone, sonnet), asked: "haiku", problem: `model "haiku" is not available on it right now`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model, problem := pickModel(tc.ms, tc.asked)
			if model != tc.model || problem != tc.problem {
				t.Errorf("got %q, %q; want %q, %q", model, problem, tc.model, tc.problem)
			}
		})
	}
}

func TestAModelListIsCutShort(t *testing.T) {
	var models []uhp.Model
	for _, id := range strings.Fields("a b c d e f g h") {
		models = append(models, uhp.Model{ID: id})
	}
	if got := modelList(models); got != "a, b, c, d, e, f and 2 more" {
		t.Errorf("modelList = %q", got)
	}
}

func TestNumbersAndTimesForAPerson(t *testing.T) {
	ms := func(n int64) *int64 { return &n }
	for in, want := range map[*int64]string{nil: "", ms(400): "0.4s", ms(12_345): "12.3s", ms(245_000): "4m05s"} {
		if got := seconds(in); got != want {
			t.Errorf("seconds(%v) = %q, want %q", ptr(in), got, want)
		}
	}
	for in, want := range map[int]string{0: "0", 999: "999", 1000: "1,000", 1234567: "1,234,567", -4500: "-4,500"} {
		if got := thousands(in); got != want {
			t.Errorf("thousands(%d) = %q, want %q", in, got, want)
		}
	}
	if tokens(nil, true) != "" || tokens(&uhp.Usage{}, true) != "0" {
		t.Error("a server that counted nothing shows a blank, and one that counted zero shows 0")
	}
}

// On a terminal a frame replaces the last one in place, and a log line goes
// above the table, which is drawn again under it.
func TestTheLiveTableIsRedrawnInPlace(t *testing.T) {
	var out bytes.Buffer
	v := &view{w: &out, live: true}
	v.start()
	v.frame("row 1\nrow 2\n")
	v.frame("row 1\nrow 2\n") // unchanged: nothing is written
	v.logf("a note")
	v.close()

	want := escNoWrap + escNoCursor +
		"row 1\nrow 2\n" +
		"\x1b[2A" + escClearDown + "bakeoff: a note\n" + "row 1\nrow 2\n" +
		"\x1b[2A" + escClearDown + escWrap + escCursor
	if got := out.String(); got != want {
		t.Errorf("wrote %q\nwant  %q", got, want)
	}
}

func TestOffATerminalThereAreNoFrames(t *testing.T) {
	var out bytes.Buffer
	v := newView(&out, func(string) string { return "" })
	v.start()
	v.frame("row 1\n")
	v.logf("a note")
	v.close()
	if got := out.String(); got != "bakeoff: a note\n" {
		t.Errorf("wrote %q", got)
	}
}

func TestKeepMovesAnEarlierFileAside(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bakeoff.json")
	if kept, err := keep(path); kept != "" || err != nil {
		t.Fatalf("keep of nothing = %q, %v", kept, err)
	}
	stamp := time.Date(2026, 11, 22, 9, 15, 0, 0, time.Local)
	for i, want := range []string{"bakeoff.20261122-091500.json", "bakeoff.20261122-091500-2.json"} {
		if err := os.WriteFile(path, []byte{byte('0' + i)}, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		kept, err := keep(path)
		if err != nil || kept != filepath.Join(dir, want) {
			t.Fatalf("keep = %q, %v; want %s", kept, err, want)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("%s is still there", path)
	}
	if _, err := keep(dir); err == nil {
		t.Error("keep moved a directory")
	}
}

func TestAMarkdownCellStaysOneCell(t *testing.T) {
	var out bytes.Buffer
	writeRow(&out, []string{"a | b", "two\nlines"})
	if got := out.String(); got != "| a \\| b | two lines |\n" {
		t.Errorf("row = %q", got)
	}
}
