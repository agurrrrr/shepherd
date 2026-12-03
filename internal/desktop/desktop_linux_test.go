//go:build linux

package desktop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestShortcutRetargetsBrowserEntry(t *testing.T) {
	data, state := t.TempDir(), t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	apps := filepath.Join(data, "applications")
	if err := os.MkdirAll(apps, 0o755); err != nil {
		t.Fatal(err)
	}
	s := shortcut{exe: "/home/a b/shepherd", stateDir: state, appID: "abc", icon: []byte("png")}

	// No browser entry yet: we write our own.
	if err := installShortcut(s); err != nil {
		t.Fatal(err)
	}
	own, err := os.ReadFile(ownDesktopFile())
	if err != nil || !strings.Contains(string(own), `Exec="/home/a b/shepherd" app`) {
		t.Fatalf("%v\n%s", err, own)
	}

	browserEntry := filepath.Join(apps, "chrome-abc-Default.desktop")
	foreign := filepath.Join(apps, "brave-abc-Default.desktop")
	content := "[Desktop Entry]\nName=Shepherd\nExec=chromium --user-data-dir=" + state + "/chromium --app-id=abc\nStartupWMClass=crx_abc\n"
	foreignContent := "[Desktop Entry]\nExec=brave --app-id=abc\n" // the user's own install
	for p, c := range map[string]string{browserEntry: content, foreign: foreignContent} {
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 { // the second run must not change anything
		if err := installShortcut(s); err != nil {
			t.Fatal(err)
		}
		got, _ := os.ReadFile(browserEntry)
		want := "[Desktop Entry]\nName=Shepherd\nExec=\"/home/a b/shepherd\" app\n" + desktopMarker + "\nStartupWMClass=crx_abc\n"
		if string(got) != want {
			t.Fatalf("got\n%s", got)
		}
	}
	if _, err := os.Stat(ownDesktopFile()); !os.IsNotExist(err) {
		t.Error("two menu entries")
	}

	if err := removeShortcut(s); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(browserEntry); !os.IsNotExist(err) {
		t.Error("entry left behind")
	}
	if got, _ := os.ReadFile(foreign); string(got) != foreignContent {
		t.Error("the user's own install was changed")
	}
}

func TestQuoteExec(t *testing.T) {
	if got := quoteExec(`/a/50%$x`); got != `"/a/50%%\\$x"` {
		t.Errorf("got %s", got)
	}
}

func TestPipeIsNotADoubleClick(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	if !hasReader(r) {
		t.Error("pipe")
	}
	if hasReader(null) {
		t.Error("/dev/null")
	}
}
