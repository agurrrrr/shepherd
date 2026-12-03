//go:build !windows

package clisetup

import (
	"os"
	"os/exec"
	"syscall"

	"github.com/creack/pty"
)

// hasTerminal: logins run in a pseudo-terminal on this system.
const hasTerminal = true

type terminal struct{ *os.File }

func (t terminal) resize(cols, rows uint16) error {
	return pty.Setsize(t.File, &pty.Winsize{Cols: cols, Rows: rows})
}

// startTerminal starts cmd in a new session with its own pseudo-terminal.
func startTerminal(cmd *exec.Cmd) (terminal, error) {
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 100, Rows: 30})
	return terminal{f}, err
}

// detach starts cmd in a new session: killTree can stop all its children, and
// it cannot ask questions on the daemon's terminal.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func killTree(cmd *exec.Cmd) {
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
