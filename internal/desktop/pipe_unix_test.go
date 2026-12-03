//go:build !windows

package desktop

import (
	"os"
	"testing"
)

func fakeBrowserPipe() (in, out *os.File, ok bool) {
	return os.NewFile(3, "in"), os.NewFile(4, "out"), true
}

func TestShellPathIgnoresNoise(t *testing.T) {
	if got := shellPath("welcome!\n" + pathMark + "/a:/b" + pathMark + "\nbye"); got != "/a:/b" {
		t.Errorf("got %q", got)
	}
	if got := shellPath("no marks"); got != "" {
		t.Errorf("got %q", got)
	}
}

func TestMergePath(t *testing.T) {
	if got := mergePath("/a:/b", "", "/b:/c"); got != "/a:/b:/c" {
		t.Errorf("got %q", got)
	}
}

func TestLoginShellPathKeepsCurrentEntries(t *testing.T) {
	t.Setenv("SHELL", "/nonexistent/shell")
	t.Setenv("PATH", "/x:/y")
	if got := LoginShellPath(); got != "/x:/y" {
		t.Errorf("got %q", got)
	}
}
