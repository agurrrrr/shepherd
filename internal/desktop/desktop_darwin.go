//go:build darwin

package desktop

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/term"
)

func browserSpecs() []browserSpec {
	home, _ := os.UserHomeDir()
	app := func(name string) []string {
		bin := filepath.Join(name+".app", "Contents", "MacOS", name)
		return []string{filepath.Join("/Applications", bin), filepath.Join(home, "Applications", bin)}
	}
	return []browserSpec{
		{"chrome", app("Google Chrome")},
		{"edge", app("Microsoft Edge")},
		{"brave", app("Brave Browser")},
		{"chromium", app("Chromium")},
		{"vivaldi", app("Vivaldi")},
	}
}

func openDefaultBrowser(url string) error { return startDetached("/usr/bin/open", url) }

// IsGUILaunch reports whether Finder started the program: as an app bundle, or
// as a bare binary, which Finder opens in a new Terminal window.
func IsGUILaunch(args []string) bool {
	if len(args) == 2 && strings.HasPrefix(args[1], "-psn_") { // old Finder
		return true
	}
	if len(args) != 1 {
		return false
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		exe, err := os.Executable()
		return err == nil && inBundle(exe)
	}
	// Terminal runs a double-clicked binary by its full path in the home
	// directory. A person in a project folder types something else.
	home, _ := os.UserHomeDir()
	wd, _ := os.Getwd()
	return os.Getenv("TERM_PROGRAM") == "Apple_Terminal" && filepath.IsAbs(args[0]) && wd == home
}

func inBundle(exe string) bool { return strings.Contains(exe, ".app/Contents/MacOS/") }

// ShowError shows message in a system dialog. The text goes in as an argument,
// so it cannot become script.
func ShowError(message string) {
	_ = exec.Command("/usr/bin/osascript",
		"-e", "on run argv",
		"-e", `display dialog (item 1 of argv) with title (item 2 of argv) buttons {"OK"} default button 1 with icon stop`,
		"-e", "end run", message, AppName).Run()
}

type shortcut struct {
	exe, stateDir, appID string
	icon                 []byte
}

const bundleID = "io.github.agurrrrr.shepherd.launcher"

func bundlePath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Applications", AppName+".app")
}

// ownBundle reports whether the bundle at p is missing or ours to replace.
func ownBundle(p string) bool {
	data, err := os.ReadFile(filepath.Join(p, "Contents", "Info.plist"))
	if err != nil {
		_, statErr := os.Stat(p)
		return os.IsNotExist(statErr)
	}
	return bytes.Contains(data, []byte(bundleID))
}

// installShortcut writes ~/Applications/Shepherd.app, which runs `shepherd app`.
func installShortcut(s shortcut) error {
	if inBundle(s.exe) {
		return nil // the program is already an app
	}
	root := bundlePath()
	if !ownBundle(root) {
		return fmt.Errorf("%s belongs to another program", root)
	}
	contents := filepath.Join(root, "Contents")
	for _, d := range []string{"MacOS", "Resources"} {
		if err := os.MkdirAll(filepath.Join(contents, d), 0o755); err != nil {
			return err
		}
	}
	script := "#!/bin/sh\nexec '" + strings.ReplaceAll(s.exe, "'", `'\''`) + "' app\n"
	var name bytes.Buffer
	if err := xml.EscapeText(&name, []byte(AppName)); err != nil {
		return err
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleName</key><string>` + name.String() + `</string>
<key>CFBundleIdentifier</key><string>` + bundleID + `</string>
<key>CFBundleExecutable</key><string>launch</string>
<key>CFBundleIconFile</key><string>icon</string>
<key>CFBundlePackageType</key><string>APPL</string>
<key>LSUIElement</key><true/>
</dict></plist>
`
	return errors.Join(
		os.WriteFile(filepath.Join(contents, "Info.plist"), []byte(plist), 0o644),
		os.WriteFile(filepath.Join(contents, "MacOS", "launch"), []byte(script), 0o755),
		os.WriteFile(filepath.Join(contents, "Resources", "icon.icns"), icns(s.icon), 0o644),
	)
}

// icns wraps one 512x512 PNG in Apple's icon container.
func icns(png []byte) []byte {
	var b bytes.Buffer
	b.WriteString("icns")
	_ = binary.Write(&b, binary.BigEndian, uint32(16+len(png)))
	b.WriteString("ic09")
	_ = binary.Write(&b, binary.BigEndian, uint32(8+len(png)))
	b.Write(png)
	return b.Bytes()
}

func removeShortcut(s shortcut) error {
	if !ownBundle(bundlePath()) {
		return nil
	}
	return os.RemoveAll(bundlePath())
}
