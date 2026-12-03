//go:build !windows && !darwin

package desktop

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/term"
)

func browserSpecs() []browserSpec {
	home, _ := os.UserHomeDir()
	flatpak := func(id string) []string {
		return []string{
			"/var/lib/flatpak/exports/bin/" + id,
			filepath.Join(home, ".local/share/flatpak/exports/bin", id),
		}
	}
	return []browserSpec{
		{"chrome", append([]string{"google-chrome-stable", "google-chrome"}, flatpak("com.google.Chrome")...)},
		{"chromium", append([]string{"chromium", "chromium-browser"}, flatpak("org.chromium.Chromium")...)},
		{"edge", append([]string{"microsoft-edge-stable", "microsoft-edge"}, flatpak("com.microsoft.Edge")...)},
		{"brave", append([]string{"brave", "brave-browser"}, flatpak("com.brave.Browser")...)},
		{"vivaldi", append([]string{"vivaldi-stable", "vivaldi"}, flatpak("com.vivaldi.Vivaldi")...)},
	}
}

func openDefaultBrowser(url string) error { return startDetached("xdg-open", url) }

// IsGUILaunch reports whether a file manager started the program. Scripts and
// agents also run shepherd without arguments, so a pipe, a socket that is not
// the journal, or a terminal all count as "not a double click".
func IsGUILaunch(args []string) bool {
	if len(args) > 1 {
		return false
	}
	if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return false
	}
	for _, f := range []*os.File{os.Stdin, os.Stdout, os.Stderr} {
		if term.IsTerminal(int(f.Fd())) {
			return false
		}
	}
	if tty, err := os.Open("/dev/tty"); err == nil { // a terminal further up
		tty.Close()
		return false
	}
	return !hasReader(os.Stdin) && !hasReader(os.Stdout)
}

// hasReader reports whether another program is on the other end of f.
func hasReader(f *os.File) bool {
	st, err := f.Stat()
	if err != nil {
		return false // closed
	}
	switch {
	case st.Mode()&os.ModeNamedPipe != 0:
		return true
	case st.Mode()&os.ModeSocket != 0:
		sys, ok := st.Sys().(*syscall.Stat_t)
		return !ok || os.Getenv("JOURNAL_STREAM") != fmt.Sprintf("%d:%d", sys.Dev, sys.Ino)
	}
	return false
}

// ShowError shows message in whatever dialog program the desktop has.
func ShowError(message string) {
	for _, c := range [][]string{
		{"zenity", "--error", "--no-markup", "--title=" + AppName, "--text=" + message},
		{"kdialog", "--title", AppName, "--error", message},
		{"notify-send", "-u", "critical", "--", AppName, message},
		{"xmessage", message},
	} {
		if p, err := exec.LookPath(c[0]); err == nil && exec.Command(p, c[1:]...).Run() == nil {
			return
		}
	}
}

type shortcut struct {
	exe, stateDir, appID string
	icon                 []byte
}

const desktopMarker = "X-Shepherd-App=true"

func dataHome() string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share")
}

func ownDesktopFile() string {
	return filepath.Join(dataHome(), "applications", "shepherd-app.desktop")
}

// installShortcut points the launcher entry the browser created for the PWA at
// `shepherd app`, because the browser's own command opens a dead page while the
// server is off. The file name stays: desktops match the window icon with it.
// Without a browser entry it writes one.
func installShortcut(s shortcut) error {
	execLine := "Exec=" + quoteExec(s.exe) + " app"
	found := false
	for _, path := range browserEntries(s) {
		found = true
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if updated := retargetEntry(string(data), execLine); updated != string(data) {
			if err := os.WriteFile(path, []byte(updated), 0o755); err != nil {
				return err
			}
		}
	}
	if found {
		if err := os.Remove(ownDesktopFile()); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}

	iconPath := filepath.Join(s.stateDir, "icon.png")
	if err := os.MkdirAll(s.stateDir, 0o755); err != nil {
		return err
	}
	if len(s.icon) > 0 {
		if err := os.WriteFile(iconPath, s.icon, 0o644); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(ownDesktopFile()), 0o755); err != nil {
		return err
	}
	entry := strings.Join([]string{
		"[Desktop Entry]", "Version=1.0", "Type=Application", "Name=" + AppName,
		"Comment=AI Task Orchestration Platform", execLine, "Icon=" + iconPath,
		"Terminal=false", "Categories=Development;", desktopMarker, "",
	}, "\n")
	return os.WriteFile(ownDesktopFile(), []byte(entry), 0o755)
}

// browserEntries lists the entries browsers made for the app in our profiles,
// also after we changed their command.
func browserEntries(s shortcut) []string {
	matches, _ := filepath.Glob(filepath.Join(dataHome(), "applications", "*-"+s.appID+"-*.desktop"))
	var out []string
	for _, m := range matches {
		data, err := os.ReadFile(m)
		if err != nil {
			continue
		}
		if strings.Contains(string(data), s.stateDir) || strings.Contains(string(data), desktopMarker) {
			out = append(out, m)
		}
	}
	return out
}

func retargetEntry(entry, execLine string) string {
	lines := strings.Split(strings.TrimRight(entry, "\n"), "\n")
	out := make([]string, 0, len(lines)+2)
	inMain := false
	for _, l := range lines {
		if strings.HasPrefix(l, "[") {
			inMain = l == "[Desktop Entry]"
		}
		if l == desktopMarker {
			continue
		}
		if inMain && strings.HasPrefix(l, "Exec=") {
			out = append(out, execLine, desktopMarker)
			continue
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n") + "\n"
}

// quoteExec quotes a path for the Exec key of the desktop entry spec.
func quoteExec(p string) string {
	r := strings.NewReplacer(`\`, `\\\\`, `"`, `\\"`, "`", "\\\\`", `$`, `\\$`, `%`, `%%`)
	return `"` + r.Replace(p) + `"`
}

func removeShortcut(s shortcut) error {
	var errs []error
	for _, p := range append(browserEntries(s), ownDesktopFile()) {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
