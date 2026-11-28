package main

import (
	"mime"
	"strings"
	"testing"
)

func TestContentDisposition(t *testing.T) {
	cases := []struct {
		name, want string
	}{
		{"report.md", `attachment; filename="report.md"`},
		{"my report.md", `attachment; filename="my report.md"`},
		// The case the issue names: the real name in filename*, an ASCII
		// stand-in in filename.
		{"报告.md", `attachment; filename="__.md"; filename*=UTF-8''%E6%8A%A5%E5%91%8A.md`},
		{"café.txt", `attachment; filename="caf_.txt"; filename*=UTF-8''caf%C3%A9.txt`},
		// A quote would end the quoted string and a backslash would escape
		// the next character; both are replaced in the stand-in.
		{`a"b\c.txt`, `attachment; filename="a_b_c.txt"; filename*=UTF-8''a%22b%5Cc.txt`},
		// Some browsers percent-decode filename, so a % could smuggle in a
		// different name there.
		{"100%.txt", `attachment; filename="100_.txt"; filename*=UTF-8''100%25.txt`},
		{"a;b=c.txt", `attachment; filename="a;b=c.txt"`},
		// Control characters are dropped outright: a line break in a header
		// value would start a header of the attacker's choosing.
		{"evil\r\nSet-Cookie: x=1.txt", `attachment; filename="evilSet-Cookie: x=1.txt"`},
		{"tab\there.txt", `attachment; filename="tabhere.txt"`},
		{"", `attachment; filename="download"`},
		{"\x00\x01", `attachment; filename="download"`},
		{"..", `attachment; filename="download"`},
		{"emoji 🦀.rs", `attachment; filename="emoji _.rs"; filename*=UTF-8''emoji%20%F0%9F%A6%80.rs`},
	}
	for _, c := range cases {
		got := contentDisposition(c.name)
		if got != c.want {
			t.Errorf("contentDisposition(%q)\n got %s\nwant %s", c.name, got, c.want)
		}
		if strings.ContainsAny(got, "\r\n\x00") {
			t.Errorf("contentDisposition(%q) carries a control character: %q", c.name, got)
		}
		// And what a reader makes of it is the name, minus what had to go.
		_, params, err := mime.ParseMediaType(got)
		if err != nil {
			t.Errorf("contentDisposition(%q) does not parse: %v", c.name, err)
			continue
		}
		if strings.Contains(c.want, "filename*") && params["filename"] != strings.TrimSpace(stripControls(c.name)) {
			t.Errorf("contentDisposition(%q) reads back as %q", c.name, params["filename"])
		}
	}
}

func stripControls(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

func TestBaseName(t *testing.T) {
	for in, want := range map[string]string{
		"report.md":          "report.md",
		"out/报告.md":          "报告.md",
		`dir\sub\file.txt`:   "file.txt",
		"a/b\\c/d.txt":       "d.txt",
		"trailing/":          "",
		"../../etc/passwd":   "passwd",
		"no-directory-at-al": "no-directory-at-al",
	} {
		if got := baseName(in); got != want {
			t.Errorf("baseName(%q) = %q, want %q", in, got, want)
		}
	}
}
