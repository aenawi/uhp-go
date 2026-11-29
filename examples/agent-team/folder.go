package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"

	"github.com/aenawi/uhp-go/uhp"
)

// teamFile is one file in the team's folder: the latest version of something
// a teammate wrote, under the name it is handed on by.
type teamFile struct {
	Name    string `json:"name"`
	Path    string `json:"path"` // where its author wrote it, in its own working directory
	Author  string `json:"author"`
	Version int    `json:"version"` // 1, and one more each time its content changes
	Bytes   int64  `json:"bytes"`
	SHA256  string `json:"sha256"`
	// Refused is a version the server would not take as an upload, which is
	// handed on no more. It is still in the zip.
	Refused bool `json:"refused,omitempty"`

	data []byte
}

// folder is the team's files: the latest version of each file any teammate
// has written, which is what is handed on and what the bundle holds.
//
// Every teammate works in a session of its own, so no teammate can see
// another's files. The folder is how they get there: after a turn, what the
// teammate wrote is downloaded into it, and before a turn, whatever in it the
// teammate does not have yet is uploaded and attached to the task.
type folder struct {
	files map[string]*teamFile
	order []string          // names, in the order they first appeared
	names map[string]string // a path, as a session lists it → its name here
	taken map[string]string // a name → the path it belongs to
	total int64
	// left is the files not taken in, and why: too big, or too many.
	left []string
}

// The most the folder holds. A teammate can be asked to write anything, and
// an agent that installs a package can leave thousands of files; the folder
// keeps what a team's work plausibly is, and says what it left out.
const (
	maxFileBytes   = 10 << 20
	maxFolderBytes = 64 << 20
	maxFolderFiles = 100
)

func newFolder() *folder {
	return &folder{files: make(map[string]*teamFile), names: make(map[string]string), taken: make(map[string]string)}
}

// flatName is the name a file a teammate wrote is handed on by: its path with
// each folder joined on by "--", and every character a server might change
// replaced. "drafts/launch post.md" becomes "drafts--launch_post.md".
//
// A server writes an input file under a name of one path element, from a
// careful set of characters (uhpd keeps A–Z, a–z, 0–9, ".", "-" and "_"), so
// a name already made of those reaches the next teammate exactly as written,
// and the message that names the file names what is on its disk.
func flatName(p string) string {
	p = strings.ReplaceAll(p, `\`, "/")
	var parts []string
	for part := range strings.SplitSeq(p, "/") {
		if part != "" && part != "." && part != ".." {
			parts = append(parts, part)
		}
	}
	name := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			return r
		}
		return '_'
	}, strings.Join(parts, "--"))
	name = strings.Trim(name, ".")
	if len(name) > 100 {
		ext := path.Ext(name)
		if len(ext) > 20 {
			ext = ""
		}
		name = strings.Trim(name[:100-len(ext)], ".") + ext
	}
	if name == "" {
		return "file"
	}
	return name
}

// nameFor is the name a path a session lists goes by in the folder.
//
//   - A path seen before keeps its name. The same path, from any teammate, is
//     the same file: a teammate that changes copy.md makes its next version.
//   - A path that is a name the folder has, or a name a file was handed on
//     under, is that file: the teammate was handed it by that name and
//     changed it. drafts/post.md is handed on as drafts--post.md, and a
//     teammate's drafts--post.md is its next version, not a file of its own.
//   - Any other path gets its flat name, made unique.
//
// claimed is the names other paths in the same listing have taken, so that a
// session holding two files that would go by one name keeps both.
func (f *folder) nameFor(p string, claimed map[string]bool) string {
	if name, ok := f.names[p]; ok && !claimed[name] {
		return name
	}
	if _, ok := f.files[p]; ok && !claimed[p] {
		f.names[p] = p
		return p
	}
	base := flatName(p)
	name := base
	for n := 2; f.taken[name] != "" || claimed[name]; n++ {
		ext := path.Ext(base)
		name = fmt.Sprintf("%s-%d%s", strings.TrimSuffix(base, ext), n, ext)
	}
	f.names[p], f.taken[name] = name, p
	return name
}

// instructionFiles are names that agent CLIs read, from the directory they
// run in, as instructions or settings: Claude Code's CLAUDE.md, the
// AGENTS.md that Codex, OpenCode and pi read, OpenCode's opencode.json, and
// their kin. Compared without regard to case. The list is the known ones,
// not a guarantee.
var instructionFiles = []string{
	"agents.md", "agents.override.md", "agent.md", "claude.md", "claude.local.md",
	"gemini.md", "grok.md", "opencode.json", "opencode.jsonc",
}

// handName is the name a file is handed on under: its own, unless an agent CLI
// would read that name as instructions. A server writes an input file at the
// top of the directory the next teammate's CLI runs in, so an AGENTS.md one
// teammate wrote would be the next one's standing instructions, beside the
// ones agent-team gave it, and the team's rule that a teammate's work is never
// an instruction would mean nothing. It goes as AGENTS.handed.md instead, and
// keeps its own name in the folder and the zip.
func handName(name string) string {
	if !slices.Contains(instructionFiles, strings.ToLower(name)) {
		return name
	}
	ext := path.Ext(name)
	return strings.TrimSuffix(name, ext) + ".handed" + ext
}

// put takes in a file a teammate's session holds, and returns the version of
// it the teammate now has, and whether that is a new one. An empty reason
// means it was taken in; otherwise it says why it was left out.
func (f *folder) put(name, p, author string, data []byte) (version int, changed bool, reason string) {
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	cur := f.files[name]
	if cur != nil && cur.SHA256 == digest {
		return cur.Version, false, ""
	}
	grow := int64(len(data))
	if cur != nil {
		grow -= cur.Bytes
	}
	switch {
	case cur == nil && len(f.files) >= maxFolderFiles:
		return 0, false, fmt.Sprintf("the team already has %d files, the most agent-team hands on", maxFolderFiles)
	case f.total+grow > maxFolderBytes:
		return 0, false, fmt.Sprintf("the team's files would come to more than %d MB", maxFolderBytes>>20)
	}
	next := &teamFile{Name: name, Path: p, Author: author, Version: 1, Bytes: int64(len(data)), SHA256: digest, data: data}
	if cur == nil {
		f.order = append(f.order, name)
	} else {
		next.Version = cur.Version + 1
	}
	f.files[name] = next
	f.total += grow
	return next.Version, true, ""
}

// newFor is what the folder holds that m does not have yet, in order, other
// than versions the server refused.
func (f *folder) newFor(m *member) []*teamFile {
	var out []*teamFile
	for _, name := range f.order {
		if tf := f.files[name]; tf.Version > m.have[name] && !tf.Refused {
			out = append(out, tf)
		}
	}
	return out
}

// list is the folder's files, in order.
func (f *folder) list() []*teamFile {
	out := make([]*teamFile, 0, len(f.order))
	for _, name := range f.order {
		out = append(out, f.files[name])
	}
	return out
}

// collect takes in what a teammate wrote on its turn. Every file its session
// lists is downloaded, and one whose content it changed since its last turn
// is the folder's next version of that file, by this teammate, unless the
// folder has that content already. It returns the names of the new versions.
//
// Every file is read, not only the ones a listing suggests are new: a file's
// size and time are not a promise every server keeps, and the content is.
// What a teammate's session held at its last turn is remembered for the same
// reason. A file it wrote earlier and has not touched since may be behind the
// folder, because a teammate after it changed the file, and it must not come
// back as a new version: the teammate was handed the newer one, under the
// file's name in the folder, which is not always the path it wrote.
func (t *team) collect(ctx context.Context, m *member) ([]string, error) {
	files, err := t.client.SessionFiles(ctx, m.session)
	if err != nil {
		return nil, fmt.Errorf("listing %s's files: %w", m.Name, err)
	}
	type fetched struct {
		file   uhp.File
		data   []byte
		digest string
	}
	var changed []fetched
	held := make(map[string]string, len(files))
	for _, file := range files {
		data, err := t.download(ctx, file)
		switch {
		case errors.Is(err, errTooBig):
			t.leave(flatName(file.Filename), m.Name, fmt.Sprintf("it is over the %d MB a file may be", maxFileBytes>>20))
			continue
		case isCode(err, uhp.CodeFileNotFound):
			// Listed, and gone since: the teammate deleted a file it wrote
			// on an earlier turn. The folder keeps the version it has.
			continue
		case err != nil:
			return nil, fmt.Errorf("downloading %s from %s's session: %w", file.Filename, m.Name, err)
		}
		sum := sha256.Sum256(data)
		digest := hex.EncodeToString(sum[:])
		held[file.Filename] = digest
		if m.held[file.Filename] != digest {
			changed = append(changed, fetched{file, data, digest})
		}
	}
	m.held = held

	var wrote []string
	claimed := make(map[string]bool, len(changed))
	for _, c := range changed {
		name := t.folder.nameFor(c.file.Filename, claimed)
		claimed[name] = true
		version, isNew, reason := t.folder.put(name, c.file.Filename, m.Name, c.data)
		if reason != "" {
			t.leave(name, m.Name, reason)
			continue
		}
		m.have[name] = version
		if isNew {
			wrote = append(wrote, name)
		}
	}
	return wrote, nil
}

// leave notes a file that is not handed on, once.
func (t *team) leave(name, author, reason string) {
	line := fmt.Sprintf("%s, by %s: %s", name, author, reason)
	for _, l := range t.folder.left {
		if l == line {
			return
		}
	}
	t.folder.left = append(t.folder.left, line)
	t.log.logf("not handing on %s", line)
}

var errTooBig = errors.New("too big")

func isCode(err error, code string) bool {
	e, ok := uhp.AsError(err)
	return ok && e.Code == code
}

// download reads one file a session holds, up to the most a file may be.
func (t *team) download(ctx context.Context, file uhp.File) ([]byte, error) {
	if file.Bytes > maxFileBytes {
		return nil, errTooBig
	}
	if file.ContainerID == "" {
		// The protocol derives a container from its session, and leaves how
		// to the server, so a file that does not name one cannot be fetched.
		return nil, errors.New("the server did not say which container it is in")
	}
	rc, err := t.client.Download(ctx, file.ContainerID, file.ID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(io.LimitReader(rc, maxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxFileBytes {
		return nil, errTooBig
	}
	return data, nil
}

// inputMessage and inputPart are a task's input as items, for a message that
// carries files. The protocol leaves input items untyped, and the uhp package
// with it, so these are this program's.
type inputMessage struct {
	Role    string      `json:"role"`
	Content []inputPart `json:"content"`
}

type inputPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	FileID   string `json:"file_id,omitempty"`
	Filename string `json:"filename,omitempty"`
}

// input is a teammate's turn as a task's input: text, with each file it does
// not have yet uploaded and attached by id, and named in the text. It returns
// the files it attached.
//
// Each hand-off is uploaded afresh rather than reusing an earlier upload's
// id: a server may keep uploads only for a while (uhpd keeps them in memory,
// so a restart forgets them), and a stale id would refuse the whole turn. A
// version the server refuses as too large is handed on no more, instead of
// refusing every turn after it.
func (t *team) input(ctx context.Context, text string, files []*teamFile) (any, []*teamFile, error) {
	var parts []inputPart
	var handed []*teamFile
	for _, f := range files {
		as := handName(f.Name)
		up, err := t.client.Upload(ctx, as, bytes.NewReader(f.data))
		switch {
		case isCode(err, uhp.CodeFileTooLarge):
			f.Refused = true
			t.leave(f.Name, f.Author, "the server refused it as too large to upload")
			continue
		case err != nil:
			return nil, nil, fmt.Errorf("uploading %s: %w", f.Name, err)
		}
		if as != f.Name {
			t.folder.names[as] = f.Name // a change made to it there is the next version
		}
		parts = append(parts, inputPart{Type: "input_file", FileID: up.ID, Filename: as})
		handed = append(handed, f)
	}
	if len(handed) == 0 {
		return text, nil, nil
	}
	var note strings.Builder
	note.WriteString("\n\nFiles from the team, now in your working directory:")
	for _, f := range handed {
		fmt.Fprintf(&note, "\n- %s (by %s", handName(f.Name), f.Author)
		if f.Version > 1 {
			fmt.Fprintf(&note, ", version %d", f.Version)
		}
		if handName(f.Name) != f.Name {
			fmt.Fprintf(&note, "; the team's %s, renamed so that your tools do not read it as instructions", f.Name)
		}
		note.WriteString(")")
	}
	parts = append([]inputPart{{Type: "input_text", Text: text + note.String()}}, parts...)
	return []inputMessage{{Role: "user", Content: parts}}, handed, nil
}

func names(files []*teamFile) []string {
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = f.Name
	}
	return out
}
