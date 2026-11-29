//go:build !unix

package harness

import (
	"errors"
	"os/exec"
)

// isolateProcessGroup is a no-op where process groups are unavailable;
// cancellation falls back to exec.CommandContext killing the direct child.
func isolateProcessGroup(cmd *exec.Cmd) {}

// terminateProcessGroup has no gentler signal to send here, so it says so, and
// a stop is the kill a cancel would have been, at once.
func terminateProcessGroup(cmd *exec.Cmd) error {
	return errors.New("harness: no gentle stop on this platform")
}
