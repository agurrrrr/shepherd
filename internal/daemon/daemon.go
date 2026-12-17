package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/agurrrrr/shepherd/internal/config"
)

func pidFilePath() string {
	return filepath.Join(config.GetConfigDir(), "shepherd.pid")
}

// WritePID writes the current process PID to the PID file.
func WritePID() error {
	pid := os.Getpid()
	return os.WriteFile(pidFilePath(), []byte(strconv.Itoa(pid)), 0644)
}

// RemovePID removes the PID file.
func RemovePID() error {
	return os.Remove(pidFilePath())
}

// ReadPID reads the PID from the PID file.
func ReadPID() (int, error) {
	data, err := os.ReadFile(pidFilePath())
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0, fmt.Errorf("invalid PID file: %w", err)
	}
	return pid, nil
}

// isShepherdName reports whether a process image name can be a shepherd daemon.
// An empty name means the OS did not tell, and the process gets the benefit of
// the doubt.
func isShepherdName(name string) bool {
	if name == "" {
		return true
	}
	name = strings.ToLower(filepath.Base(name))
	if strings.Contains(name, "shepherd") {
		return true
	}
	exe, err := os.Executable()
	return err == nil && name == strings.ToLower(filepath.Base(exe))
}

// isDaemonPID reports whether pid is alive and can be a shepherd daemon. After
// a reboot the PID file can name a process that is not ours; trusting it would
// block every start, and `serve stop` would kill that process.
func isDaemonPID(pid int) bool {
	return IsPIDAlive(pid) && isShepherdName(processImage(pid))
}

// IsLiveTaskOwner reports whether pid is the shepherd daemon that runs now.
// Use it for task owner_pid checks. Only the daemon runs the task queue, so
// only the daemon named in the PID file can own a running task row. Every
// other PID means the row is an orphan: a dead process, a PID that an
// unrelated program or a `shepherd mcp` child reused, or an old daemon that
// shuts down after a restart. A check of "alive and runs a shepherd binary"
// matched those processes too, and a stop then failed with "owned by another
// shepherd process" until a manual DB edit (#12457).
func IsLiveTaskOwner(pid int) bool {
	if pid <= 0 {
		return false
	}
	filePID, err := ReadPID()
	if err != nil || filePID != pid {
		return false
	}
	return isDaemonPID(pid)
}
