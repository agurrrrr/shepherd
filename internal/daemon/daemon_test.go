package daemon

import (
	"os"
	"testing"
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
