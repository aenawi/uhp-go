package main

import (
	"strings"
	"testing"
)

func TestFlatName(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"copy.md":                        "copy.md",
		"drafts/launch post.md":          "drafts--launch_post.md",
		`drafts\copy.md`:                 "drafts--copy.md",
		"./a/../b.md":                    "a--b.md",
		".env":                           "env",
		"notes.":                         "notes",
		"résumé.md":                      "r_sum_.md",
		"":                               "file",
		"...":                            "file",
		strings.Repeat("a", 150) + ".md": strings.Repeat("a", 97) + ".md",
	} {
		if got := flatName(in); got != want {
			t.Errorf("flatName(%q) = %q, want %q", in, got, want)
		}
	}
}

// A name made of the characters a server keeps, which is every name
// flatName makes, reaches the next teammate exactly as it is written.
func TestFlatNamesSurviveAServer(t *testing.T) {
	t.Parallel()
	for _, in := range []string{"drafts/launch post.md", "a b/c d/e.txt", "ü.md", "x/.y"} {
		name := flatName(in)
		for _, r := range name {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(".-_", r)) {
				t.Errorf("flatName(%q) = %q holds %q, which a server may change", in, name, r)
			}
		}
		if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") || strings.Contains(name, "/") {
			t.Errorf("flatName(%q) = %q", in, name)
		}
	}
}

func TestNameFor(t *testing.T) {
	t.Parallel()
	// Two paths that flatten alike are two files, while the folder holds
	// neither.
	f := newFolder()
	if a, b := f.nameFor("drafts/copy.md", nil), f.nameFor("drafts--copy.md", nil); a != "drafts--copy.md" || b != "drafts--copy-2.md" {
		t.Errorf("nameFor() = %q, %q; want two names", a, b)
	}
	if again := f.nameFor("drafts/copy.md", nil); again != "drafts--copy.md" {
		t.Errorf("the same path again = %q", again)
	}

	// Once the folder holds a file, a path that is its name is that file: a
	// teammate it was handed to, by that name, changed it.
	g := newFolder()
	name := g.nameFor("drafts/launch post.md", nil)
	g.put(name, "drafts/launch post.md", "strategist", []byte("one"))
	if got := g.nameFor("drafts--launch_post.md", nil); got != name {
		t.Errorf("the handed name came back as %q, want %q", got, name)
	}
	// Unless another path in the same listing already took that name.
	if got := g.nameFor("drafts--launch_post.md", map[string]bool{name: true}); got == name {
		t.Errorf("two paths in one listing both went by %q", got)
	}

	// A file handed on under another name maps back to its own.
	h := newFolder()
	h.put(h.nameFor("AGENTS.md", nil), "AGENTS.md", "docs", []byte("rules"))
	h.names[handName("AGENTS.md")] = "AGENTS.md"
	if got := h.nameFor("AGENTS.handed.md", nil); got != "AGENTS.md" {
		t.Errorf("AGENTS.handed.md went by %q, want AGENTS.md", got)
	}
}

func TestHandNameKeepsInstructionsAway(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"AGENTS.md":       "AGENTS.handed.md",
		"claude.md":       "claude.handed.md",
		"CLAUDE.local.md": "CLAUDE.local.handed.md",
		"opencode.json":   "opencode.handed.json",
		"copy.md":         "copy.md",
		"my-AGENTS.md":    "my-AGENTS.md",
	} {
		if got := handName(in); got != want {
			t.Errorf("handName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPutKeepsTheLatestVersion(t *testing.T) {
	t.Parallel()
	f := newFolder()
	if v, changed, why := f.put("copy.md", "copy.md", "copywriter", []byte("one")); v != 1 || !changed || why != "" {
		t.Fatalf("the first put = %d, %v, %q", v, changed, why)
	}
	// The same content back, from someone who was handed it, is no new version.
	if v, changed, _ := f.put("copy.md", "copy.md", "editor", []byte("one")); v != 1 || changed {
		t.Fatalf("the same content = %d, %v; want version 1, unchanged", v, changed)
	}
	if v, changed, _ := f.put("copy.md", "copy.md", "editor", []byte("two!")); v != 2 || !changed {
		t.Fatalf("new content = %d, %v; want version 2", v, changed)
	}
	got := f.files["copy.md"]
	if got.Author != "editor" || string(got.data) != "two!" || f.total != 4 {
		t.Errorf("the folder holds %+v, %d bytes", got, f.total)
	}
}

func TestPutHasLimits(t *testing.T) {
	t.Parallel()
	f := newFolder()
	for i := range maxFolderFiles {
		if _, _, why := f.put(strings.Repeat("x", i+1), "p", "a", []byte{byte(i)}); why != "" {
			t.Fatalf("put %d: %s", i, why)
		}
	}
	if _, _, why := f.put("one-more", "p", "a", []byte("x")); !strings.Contains(why, "100 files") {
		t.Errorf("a file past the most = %q", why)
	}
	// A new version of a file the folder has still fits.
	if _, changed, why := f.put("x", "p", "a", []byte("changed")); !changed || why != "" {
		t.Errorf("a new version past the most files = %v, %q", changed, why)
	}

	g := newFolder()
	big := make([]byte, maxFileBytes)
	for i := range maxFolderBytes / maxFileBytes {
		if _, _, why := g.put(strings.Repeat("y", i+1), "p", "a", big); why != "" {
			t.Fatalf("put %d: %s", i, why)
		}
	}
	if _, _, why := g.put("z", "p", "a", big); !strings.Contains(why, "64 MB") {
		t.Errorf("a file past the most bytes = %q", why)
	}
}

func TestNewForIsWhatAMemberDoesNotHave(t *testing.T) {
	t.Parallel()
	f := newFolder()
	f.put("positioning.md", "positioning.md", "strategist", []byte("p1"))
	f.put("copy.md", "copy.md", "copywriter", []byte("c1"))
	m := &member{have: map[string]int{"copy.md": 1}}
	if got := names(f.newFor(m)); strings.Join(got, ",") != "positioning.md" {
		t.Fatalf("newFor() = %v, want positioning.md alone", got)
	}
	f.put("copy.md", "copy.md", "editor", []byte("c2"))
	if got := names(f.newFor(m)); strings.Join(got, ",") != "positioning.md,copy.md" {
		t.Fatalf("after copy.md changed, newFor() = %v", got)
	}
}
