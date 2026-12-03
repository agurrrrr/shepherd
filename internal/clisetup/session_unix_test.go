//go:build !windows

package clisetup

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agurrrrr/shepherd/internal/config"
)

func isolate(t *testing.T) {
	t.Helper()
	prev := config.UseTempConfigDir(t.TempDir())
	t.Cleanup(func() {
		StopAll()
		config.UseTempConfigDir(prev)
	})
}

// readUntil reads a session until it ends or its output contains want.
func readUntil(t *testing.T, id, want string) (string, Output) {
	t.Helper()
	var text string
	var offset int64
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		out, err := Read(id, offset, 200*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		text += string(out.Data)
		offset = out.Next
		if out.Done || (want != "" && strings.Contains(text, want)) {
			return text, out
		}
	}
	t.Fatalf("timeout; output so far: %q", text)
	return "", Output{}
}

func TestTerminalSession(t *testing.T) {
	isolate(t)
	cmd := exec.Command("sh", "-c", `[ -t 0 ] && echo terminal; printf 'code> '; read x; echo "got $x"; stty size; exit 3`)
	info, err := start("test-tty", KindLogin, cmd, true)
	if err != nil {
		t.Fatal(err)
	}
	if text, _ := readUntil(t, info.ID, "code> "); !strings.Contains(text, "terminal") {
		t.Errorf("the login has no terminal: %q", text)
	}
	if a := active("test-tty"); a == nil || a.ID != info.ID {
		t.Errorf("active = %+v", a)
	}
	if _, err := start("test-tty", KindInstall, exec.Command("true"), false); !errors.Is(err, ErrBusy) {
		t.Errorf("second start: err = %v, want ErrBusy", err)
	}
	if err := Resize(info.ID, 77, 22); err != nil {
		t.Fatal(err)
	}
	if err := Input(info.ID, []byte("1234\r")); err != nil {
		t.Fatal(err)
	}
	text, out := readUntil(t, info.ID, "")
	if !strings.Contains(text, "got 1234") || !strings.Contains(text, "22 77") {
		t.Errorf("output = %q", text)
	}
	if !out.Done || out.ExitCode != 3 || out.Stopped {
		t.Errorf("out = %+v", out)
	}
	if active("test-tty") != nil {
		t.Error("a finished session is still active")
	}
	if err := Input(info.ID, []byte("x")); !errors.Is(err, ErrEnded) {
		t.Errorf("input after the end: %v", err)
	}
}

func TestInstallSession(t *testing.T) {
	isolate(t)
	// A failed download must fail the whole install.
	cmd := exec.Command("bash", "-o", "pipefail", "-c", "[ -t 1 ] && echo tty; (: </dev/tty) 2>/dev/null && echo devtty; echo log; false | bash")
	info, err := start("test-install", KindInstall, cmd, false)
	if err != nil {
		t.Fatal(err)
	}
	text, out := readUntil(t, info.ID, "")
	if text != "log\n" || out.ExitCode == 0 {
		t.Errorf("text = %q, exit = %d", text, out.ExitCode)
	}
}

// Stop must also end the children of the command.
func TestStopKillsChildren(t *testing.T) {
	isolate(t)
	for _, terminal := range []bool{false, true} {
		pidFile := filepath.Join(t.TempDir(), "pid")
		cmd := exec.Command("sh", "-c", "sleep 300 & echo $! > "+pidFile+"; echo ready; wait")
		info, err := start("test-stop", KindInstall, cmd, terminal)
		if err != nil {
			t.Fatal(err)
		}
		readUntil(t, info.ID, "ready")
		if err := Stop(info.ID); err != nil {
			t.Fatal(err)
		}
		if _, out := readUntil(t, info.ID, ""); !out.Stopped {
			t.Errorf("terminal=%v: out = %+v", terminal, out)
		}
		data, _ := os.ReadFile(pidFile)
		pid := 0
		for _, c := range strings.TrimSpace(string(data)) {
			pid = pid*10 + int(c-'0')
		}
		alive := true
		for i := 0; i < 50 && alive; i++ {
			alive = pid > 0 && syscall.Kill(pid, 0) == nil
			if alive {
				time.Sleep(20 * time.Millisecond)
			}
		}
		if pid == 0 || alive {
			t.Errorf("terminal=%v: child %d is still alive", terminal, pid)
		}
	}
}

func TestBufferLimit(t *testing.T) {
	isolate(t)
	cmd := exec.Command("sh", "-c", "head -c 2000000 /dev/zero | tr '\\0' x; echo END")
	info, err := start("test-buffer", KindInstall, cmd, false)
	if err != nil {
		t.Fatal(err)
	}
	for !func() bool { o, _ := Read(info.ID, 1<<40, time.Millisecond); return o.Done }() {
		time.Sleep(10 * time.Millisecond)
	}
	out, err := Read(info.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Reset || len(out.Data) > maxBuffer || !strings.HasSuffix(string(out.Data), "END\n") {
		t.Errorf("reset=%v len=%d", out.Reset, len(out.Data))
	}
	if _, err := Read("nope", 0, 0); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v", err)
	}
}

// A mise shim whose tool is not downloaded counts as "not installed", and the
// install runs the shim.
func TestMiseShim(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	mise := filepath.Join(dir, "mise")
	if err := os.WriteFile(mise, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	shim := filepath.Join(dir, "codex")
	if err := os.Symlink(mise, shim); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_PATH", shim)
	st := GetStatus("codex")
	if st.Installed || st.InstallCommand != "'"+shim+"' --version" {
		t.Errorf("status = %+v", st)
	}
}
