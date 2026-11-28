package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/aenawi/uhp-go/uhp"
)

// saveFiles downloads the artifacts of one row's session into a directory of
// its own under filesDir (see rowDir), and returns the paths it wrote.
//
// A file's name is whatever the agent called it, which makes the name as
// attacker-influenced as the bytes are (Client.Download says so of those). A
// name like ../../.ssh/authorized_keys, joined onto a directory, is a write
// outside it. So a name has to be local to pass at all, and every write then
// goes through an os.Root opened on the row's directory, which refuses any
// path that would leave it, symlinks included. The check that matters is the
// operating system's, not a string comparison this program could get wrong.
//
// A file that is refused is reported and skipped; the row's other files are
// still saved.
func (r *runner) saveFiles(ctx context.Context, j job, sessionID string) ([]string, error) {
	files, err := r.client.SessionFiles(ctx, sessionID)
	if err != nil || len(files) == 0 {
		return nil, err
	}
	dir := filepath.Join(r.filesDir, r.rowDir(j))
	// #nosec G703 -- the user picks this directory with --files-dir, and the
	// row number is ours. The agent's names are the untrusted part, and they
	// go through the os.Root below.
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	var saved []string
	var problems []error
	for _, f := range files {
		name := filepath.FromSlash(f.Filename)
		switch {
		case !filepath.IsLocal(name):
			problems = append(problems, fmt.Errorf("skipped %q: the name leaves the row's directory", f.Filename))
			continue
		case f.ContainerID == "":
			problems = append(problems, fmt.Errorf("skipped %q: the server did not say which container holds it", f.Filename))
			continue
		}
		if err := r.saveFile(ctx, root, f, name); err != nil {
			problems = append(problems, fmt.Errorf("%q: %w", f.Filename, err))
			continue
		}
		saved = append(saved, filepath.Join(dir, name))
	}
	return saved, errors.Join(problems...)
}

func (r *runner) saveFile(ctx context.Context, root *os.Root, f uhp.File, name string) error {
	body, err := r.client.Download(ctx, f.ContainerID, f.ID)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()

	if sub := filepath.Dir(name); sub != "." {
		if err := root.MkdirAll(sub, 0o750); err != nil {
			return err
		}
	}
	out, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, body)
	return errors.Join(err, out.Close())
}

// rowDir names a row's directory: its one-based number, zero-padded so that a
// listing sorts in row order, and the start of its work's fingerprint.
//
// The number is for finding it. The fingerprint is what keeps two rows apart
// when the CSV is sorted or a row is inserted between runs: results follow the
// work, not the position, so a directory named by position alone would hand a
// row that moved to whichever row took its place, files and all.
func (r *runner) rowDir(j job) string {
	width := len(strconv.Itoa(len(r.sheet.in.rows)))
	fp, _, _ := parseKey(j.key)
	return fmt.Sprintf("%0*d-%.8s", width, j.row+1, fp)
}
