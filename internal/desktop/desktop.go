// Package desktop turns a double click on the shepherd binary into an app
// window: it finds a Chromium-family browser, installs the Web UI as a PWA,
// opens it, and registers a menu shortcut that points back at the binary so
// that the shortcut also starts the server.
package desktop

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// AppName is the name shown in menus, docks and dialogs.
const AppName = "Shepherd"

// installRetryAfter is how long a failed PWA install is remembered. Without
// it, a browser that cannot install would add the full timeout to every start.
const installRetryAfter = 24 * time.Hour

// Options describes one app start.
type Options struct {
	URL      string   // origin of the running server, no trailing slash
	StateDir string   // holds the browser profiles of the app
	Exe      string   // binary the menu shortcut starts
	IconPNG  []byte   // app icon for shortcuts the browser did not create
	Browser  *Browser // nil: search for one
	Log      func(format string, args ...any)
}

// Open shows the Web UI in an app window and refreshes the menu shortcut.
// It degrades in steps: installed PWA, then a plain app window, then a tab in
// the default browser.
func Open(o Options) error {
	if o.Log == nil {
		o.Log = func(string, ...any) {}
	}
	b := o.Browser
	if b == nil {
		b = FindBrowser()
	}
	sc := shortcut{exe: o.Exe, stateDir: o.StateDir, icon: o.IconPNG, appID: AppID(o.URL)}

	var openErr error
	if b == nil {
		o.Log("no Chromium-family browser found; using the default browser")
		openErr = openDefaultBrowser(o.URL)
	} else {
		openErr = openInBrowser(o, b, sc.appID)
	}

	if sc.exe != "" && !isTemporary(sc.exe) {
		if err := installShortcut(sc); err != nil {
			o.Log("could not create the menu shortcut: %v", err)
		}
	}
	return openErr
}

func openInBrowser(o Options, b *Browser, appID string) error {
	profile := filepath.Join(o.StateDir, b.Name)
	if !isInstalled(profile, appID) && !installFailedRecently(profile) {
		o.Log("installing the app with %s", b.Path)
		if err := installPWA(b.Path, profile, o.URL); err != nil {
			o.Log("app install failed, using a plain app window: %v", err)
			markInstallFailed(profile)
		}
	}

	args := []string{"--app=" + o.URL}
	if isInstalled(profile, appID) {
		args = append(profileArgs(profile), "--profile-directory=Default", "--app-id="+appID)
	}
	return startDetached(b.Path, args...)
}

// Remove deletes the menu shortcuts and the app's browser profiles.
func Remove(exe, stateDir, url string) error {
	err := removeShortcut(shortcut{exe: exe, stateDir: stateDir, appID: AppID(url)})
	if rmErr := os.RemoveAll(stateDir); err == nil {
		err = rmErr
	}
	return err
}

// AppID returns the id Chromium gives the PWA at this origin: the first 16
// bytes of SHA-256(SHA-256(manifest id)) in hex, with 0-f written as a-p. The
// manifest id is the origin's root URL.
func AppID(origin string) string {
	sum := sha256.Sum256([]byte(strings.TrimSuffix(origin, "/") + "/"))
	sum = sha256.Sum256(sum[:])
	var sb strings.Builder
	for _, c := range sum[:16] {
		sb.WriteByte('a' + c>>4)
		sb.WriteByte('a' + c&0x0f)
	}
	return sb.String()
}

func profileArgs(profile string) []string {
	return []string{"--user-data-dir=" + profile, "--no-first-run", "--no-default-browser-check"}
}

// isInstalled asks the profile itself, so an app the user removed inside the
// browser is installed again on the next start.
func isInstalled(profile, appID string) bool {
	_, err := os.Stat(filepath.Join(profile, "Default", "Web Applications", "Manifest Resources", appID))
	return err == nil
}

func failMarker(profile string) string { return profile + ".install-failed" }

func installFailedRecently(profile string) bool {
	st, err := os.Stat(failMarker(profile))
	return err == nil && time.Since(st.ModTime()) < installRetryAfter
}

func markInstallFailed(profile string) {
	_ = os.MkdirAll(filepath.Dir(profile), 0o755)
	_ = os.WriteFile(failMarker(profile), nil, 0o644)
}

// isTemporary reports whether exe is in the temp directory (`go run`, or a
// double click inside a zip on Windows). A shortcut to it would soon break.
func isTemporary(exe string) bool {
	tmp, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		tmp = os.TempDir()
	}
	rel, err := filepath.Rel(tmp, exe)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// startDetached starts a program that outlives this one.
func startDetached(path string, args ...string) error {
	cmd := exec.Command(path, args...)
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", path, err)
	}
	return cmd.Process.Release()
}

// Lock makes impatient extra double clicks wait for the first one, so that
// they cannot start two servers. It gives up waiting after staleAfter, which
// also covers a launcher that died without unlocking.
func Lock(path string, staleAfter time.Duration) (unlock func()) {
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	deadline := time.Now().Add(staleAfter)
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			f.Close()
			return func() { _ = os.Remove(path) }
		}
		if st, statErr := os.Stat(path); statErr == nil && time.Since(st.ModTime()) > staleAfter {
			_ = os.Remove(path)
			continue
		}
		if time.Now().After(deadline) {
			return func() {}
		}
		time.Sleep(200 * time.Millisecond)
	}
}
