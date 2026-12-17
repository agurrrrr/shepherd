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

// IsShepherdPID reports whether pid is alive and runs a shepherd binary. Use it
// for task owner_pid checks: IsPIDAlive alone also matches an unrelated process
// that reused the PID after a restart or reboot, and a task owned by such a PID
// was never recovered nor stoppable.
func IsShepherdPID(pid int) bool {
	return isDaemonPID(pid)
}
