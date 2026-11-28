package main

import (
	"strings"
	"testing"
)

func TestWriteFrame(t *testing.T) {
	cases := []struct {
		name string
		f    frame
		want string
	}{
		{
			"an event with its sequence number",
			frame{id: "7", event: "response.output_text.delta", data: []byte(`{"delta":"hi"}`)},
			"id: 7\nevent: response.output_text.delta\ndata: {\"delta\":\"hi\"}\n\n",
		},
		{
			"no id: the reader keeps its resume point",
			frame{event: "codepilot.waiting", data: []byte(`{}`)},
			"event: codepilot.waiting\ndata: {}\n\n",
		},
		{
			"a cleared id: the reader forgets its resume point",
			frame{clearID: true, id: "9", event: "codepilot.reset", data: []byte(`{}`)},
			"id:\nevent: codepilot.reset\ndata: {}\n\n",
		},
		{
			"data with line breaks becomes one data line each",
			frame{event: "x", data: []byte("a\nb\r\nc\rd")},
			"event: x\ndata: a\ndata: b\ndata: c\ndata: d\n\n",
		},
		{
			"empty data is still one data line, so the frame is dispatched",
			frame{event: "x"},
			"event: x\ndata: \n\n",
		},
		{
			"an id that is not a sequence number is left out",
			frame{id: "3\ndata: injected", event: "x", data: []byte(`{}`)},
			"event: x\ndata: {}\n\n",
		},
		{
			"an event name that could break its line is not written at all",
			frame{id: "1", event: "x\ndata: {\"injected\":true}", data: []byte(`{}`)},
			"",
		},
		{
			"nor is a frame with no event name",
			frame{id: "1", data: []byte(`{}`)},
			"",
		},
	}
	for _, c := range cases {
		var b strings.Builder
		if err := writeFrame(&b, c.f); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if b.String() != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, b.String(), c.want)
		}
	}
}

func TestSafeID(t *testing.T) {
	for id, want := range map[string]bool{
		"0": true, "41": true, "1073741823": true,
		"": false, "-1": false, "01": false, "+1": false, "1 ": false, "x": false, "1\n": false,
	} {
		if got := safeID(id); got != want {
			t.Errorf("safeID(%q) = %v, want %v", id, got, want)
		}
	}
}

// A page's Last-Event-ID is the last event it saw, and a stream resumes at the
// one after it. With none, a task's stream starts at 1, never 0: see
// resumePoint for why.
func TestResumePoints(t *testing.T) {
	for header, want := range map[string]int{"": 1, "0": 1, "5": 6} {
		if got, ok := resumePoint(header); !ok || got != want {
			t.Errorf("resumePoint(%q) = %d, %v; want %d", header, got, ok, want)
		}
	}
	for header, want := range map[string]int{"": 0, "0": 1, "5": 6} {
		if got, ok := feedPoint(header); !ok || got != want {
			t.Errorf("feedPoint(%q) = %d, %v; want %d", header, got, ok, want)
		}
	}
	for _, bad := range []string{"-1", "x", "1e3", "1073741824"} {
		if _, ok := resumePoint(bad); ok {
			t.Errorf("resumePoint(%q) accepted", bad)
		}
		if _, ok := feedPoint(bad); ok {
			t.Errorf("feedPoint(%q) accepted", bad)
		}
	}
}
