//go:build !windows

package desktop

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

// HideConsole does nothing here: only Windows opens a console for a program.
func HideConsole() {}

const pathMark = "__SHEPHERD_PATH__"

// LoginShellPath returns the PATH of the user's shell, with the entries of the
// current PATH added at the end. A program started from a desktop gets a short
// PATH, and the server would not find claude, node or gh with it.
func LoginShellPath() string {
	current := os.Getenv("PATH")
	shell := os.Getenv("SHELL")
	if shell == "" {
		return current
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, "-ilc", `printf '%s%s%s' `+pathMark+` "$PATH" `+pathMark)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = time.Second // a background job in an rc file can hold stdout
	out, _ := cmd.Output()
	return mergePath(shellPath(string(out)), current)
}

// shellPath cuts PATH out of output that rc files may have added text to.
func shellPath(out string) string {
	_, rest, ok := strings.Cut(out, pathMark)
	if !ok {
		return ""
	}
	path, _, ok := strings.Cut(rest, pathMark)
	if !ok {
		return ""
	}
	return path
}

func mergePath(lists ...string) string {
	seen := map[string]bool{}
	var out []string
	for _, l := range lists {
		for _, p := range strings.Split(l, ":") {
			if p != "" && !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	return strings.Join(out, ":")
}
