package daemon

import (
	"os"
	"testing"

	"github.com/agurrrrr/shepherd/internal/config"
)

func TestIsShepherdName(t *testing.T) {
	for name, want := range map[string]bool{
		"/usr/local/bin/shepherd":   true,
		"Shepherd_0.5_windows.exe":  true,
		"":                          true, // the OS did not tell
		"/usr/lib/systemd/systemd":  false,
		"/usr/bin/some-other-thing": false,
	} {
		if got := isShepherdName(name); got != want {
			t.Errorf("isShepherdName(%q) = %v", name, got)
		}
	}
}

func TestIsDaemonPID(t *testing.T) {
	if !isDaemonPID(os.Getpid()) {
		t.Error("a process that runs our own binary counts")
	}
	if image := processImage(os.Getpid()); image == "" {
		t.Error("no image name for our own process")
	}
	// A reused PID: alive, but another program.
	if parent := os.Getppid(); isShepherdName(processImage(parent)) == false && isDaemonPID(parent) {
		t.Error("another program must not count")
	}
}

// Only the daemon named in the PID file can own a running task. A live
// process that the PID file does not name is not an owner (#12457).
func TestIsLiveTaskOwner(t *testing.T) {
	prev := config.UseTempConfigDir(t.TempDir())
	t.Cleanup(func() { config.UseTempConfigDir(prev) })
	self := os.Getpid()

	if IsLiveTaskOwner(self) {
		t.Error("no PID file: want false")
	}
	if err := WritePID(); err != nil {
		t.Fatalf("WritePID: %v", err)
	}
	if !IsLiveTaskOwner(self) {
		t.Error("PID file names this live process: want true")
	}
	if IsLiveTaskOwner(os.Getppid()) {
		t.Error("live process that the PID file does not name: want false")
	}
	if IsLiveTaskOwner(0) {
		t.Error("PID 0: want false")
	}
}
