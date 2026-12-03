//go:build windows

package clisetup

import (
	"errors"
	"io"
	"os/exec"

	"github.com/agurrrrr/shepherd/internal/procutil"
)

// hasTerminal: there is no pseudo-terminal support on Windows.
const hasTerminal = false

type terminal struct{ io.ReadWriteCloser }

func (terminal) resize(cols, rows uint16) error { return nil }

func startTerminal(*exec.Cmd) (terminal, error) {
	return terminal{}, errors.New("no terminal support on Windows")
}

func detach(cmd *exec.Cmd) { procutil.HideWindow(cmd) }

func killTree(cmd *exec.Cmd) {
	if !procutil.KillTree(cmd.Process.Pid) {
		_ = cmd.Process.Kill()
	}
}
