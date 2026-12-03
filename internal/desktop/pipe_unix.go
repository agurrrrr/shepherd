//go:build !windows

package desktop

import (
	"os"
	"os/exec"
)

// passDebugPipe hands the pipe ends to the browser as fd 3 and 4, where
// Chromium expects them.
func passDebugPipe(cmd *exec.Cmd, in, out *os.File) error {
	cmd.ExtraFiles = []*os.File{in, out}
	return nil
}
