package main

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/aenawi/uhp-go/uhp"
)

// fileView is a file as the page lists it. Its id is all the page needs to
// ask for it, and the container it lives in is left out on purpose: codepilot
// works that out from the session (see fileOf).
type fileView struct {
	ID        string `json:"id"`
	Filename  string `json:"filename"`
	Bytes     int64  `json:"bytes"`
	CreatedAt int64  `json:"created_at"`
}

func viewFile(f uhp.File) fileView {
	return fileView{ID: f.ID, Filename: f.Filename, Bytes: f.Bytes, CreatedAt: f.CreatedAt}
}

// filesOff answers a files route on a server that keeps no files.
func filesOff(w http.ResponseWriter) {
	writeError(w, http.StatusNotImplemented, "files_off",
		"The agent server keeps no files (files_output is false). On uhpd, set UHP_WORKSPACE.")
}

// listFiles answers GET /api/sessions/{id}/files: every file the agent wrote
// in the conversation, from any of its turns.
func (a *app) listFiles(w http.ResponseWriter, r *http.Request, user string) {
	id, ok := a.ownSession(w, r, user)
	if !ok {
		return
	}
	if !a.caps.FilesOutput {
		filesOff(w)
		return
	}
	files, err := a.client.SessionFiles(r.Context(), id)
	if err != nil {
		a.upstreamError(w, err)
		return
	}
	out := make([]fileView, 0, len(files))
	for _, f := range files {
		out = append(out, viewFile(f))
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": out})
}

// errNoFile is a file id that is not one of the session's files.
var errNoFile = errors.New("no such file in this conversation")

// fileOf finds a file among the session's own files.
//
// The file is looked up here, not fetched by the id the page sent, and that is
// the ownership check for files. A download names a container as well as a
// file, and the container is the session's. Taking it from the page would let
// bob ask for a file in alice's container through a session of his own. Taken
// from the session he owns, a file of anyone else's is simply not in the list.
func (a *app) fileOf(r *http.Request, session, fileID string) (uhp.File, error) {
	files, err := a.client.SessionFiles(r.Context(), session)
	if err != nil {
		return uhp.File{}, err
	}
	for _, f := range files {
		if f.ID == fileID && f.ContainerID != "" {
			return f, nil
		}
	}
	return uhp.File{}, errNoFile
}

// downloadFile answers GET /api/sessions/{id}/files/{file}.
//
// The bytes are whatever the agent wrote, and the agent read whatever it was
// shown, so they are treated as hostile. They are always sent as
// application/octet-stream and as an attachment, never with the type the
// file's name suggests, so that an .html or .svg the agent was talked into
// writing is saved rather than opened as a page on codepilot's own origin. The
// sandbox policy and nosniff are the second and third lines of that defence.
// A product that wants to show files in the browser should serve them from a
// separate domain.
func (a *app) downloadFile(w http.ResponseWriter, r *http.Request, user string) {
	session, ok := a.ownSession(w, r, user)
	if !ok {
		return
	}
	if !a.caps.FilesOutput {
		filesOff(w)
		return
	}
	f, err := a.fileOf(r, session, r.PathValue("file"))
	if errors.Is(err, errNoFile) {
		writeError(w, http.StatusNotFound, "not_found", "No such file.")
		return
	}
	if err != nil {
		a.upstreamError(w, err)
		return
	}
	body, err := a.client.Download(r.Context(), f.ContainerID, f.ID)
	if err != nil {
		a.upstreamError(w, err)
		return
	}
	defer func() { _ = body.Close() }()
	attachment(w, "application/octet-stream", baseName(f.Filename))
	_, _ = io.Copy(w, body)
}

// downloadArchive answers GET /api/sessions/{id}/archive: all the
// conversation's files as one zip, which the server builds.
func (a *app) downloadArchive(w http.ResponseWriter, r *http.Request, user string) {
	session, ok := a.ownSession(w, r, user)
	if !ok {
		return
	}
	if !a.caps.FilesOutput {
		filesOff(w)
		return
	}
	body, err := a.client.SessionArchive(r.Context(), session)
	if err != nil {
		a.upstreamError(w, err)
		return
	}
	defer func() { _ = body.Close() }()
	attachment(w, "application/zip", "codepilot-"+session+".zip")
	_, _ = io.Copy(w, body)
}

// attachment writes the headers of a download. Nothing after them can change
// the status, so every check has to have happened first.
func attachment(w http.ResponseWriter, contentType, filename string) {
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Content-Disposition", contentDisposition(filename))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}

// baseName is the last part of a file's name. A name in a listing may carry
// its directory within the session, and a download is saved under one name.
// Either slash counts, because the name is the agent's choice.
func baseName(name string) string {
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	return name
}

// contentDisposition names a download so that every browser saves it under
// its real name, and none of them can be made to do anything else with it.
//
// It carries the name twice (RFC 6266 §4.3). `filename*` is the name itself,
// in UTF-8, percent-encoded as RFC 8187 (which replaced RFC 5987) describes,
// and every current browser reads it, so 报告.md is saved as 报告.md.
// `filename` is a plain-ASCII stand-in for any reader that does not: each
// character that is not printable ASCII becomes an underscore, and so do the
// quote and the backslash, which would end or escape the quoted string, and
// the percent sign, which some browsers decode in this parameter. Nothing in
// either form can break the header's line, and a name that is nothing but
// unprintable characters is saved as "download".
func contentDisposition(name string) string {
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == utf8.RuneError {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		name = "download"
	}

	fallback := strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e || r == '"' || r == '\\' || r == '%' {
			return '_'
		}
		return r
	}, name)

	var b strings.Builder
	b.WriteString(`attachment; filename="` + fallback + `"`)
	if fallback != name {
		b.WriteString("; filename*=UTF-8''" + encodeRFC8187(name))
	}
	return b.String()
}

// encodeRFC8187 percent-encodes s as the value of an extended parameter: the
// characters RFC 8187 calls attr-char stand for themselves, and every other
// byte of the UTF-8 encoding is written as %XX.
func encodeRFC8187(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if isAttrChar(c) {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&0x0f])
	}
	return b.String()
}

// isAttrChar is RFC 8187's attr-char: ALPHA, DIGIT and !#$&+-.^_`|~.
func isAttrChar(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	return strings.IndexByte("!#$&+-.^_`|~", c) >= 0
}
