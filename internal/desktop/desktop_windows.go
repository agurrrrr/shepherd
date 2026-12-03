//go:build windows

package desktop

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"github.com/agurrrrr/shepherd/internal/procutil"
)

var (
	kernel32              = syscall.NewLazyDLL("kernel32.dll")
	procConsoleProcList   = kernel32.NewProc("GetConsoleProcessList")
	procFreeConsole       = kernel32.NewProc("FreeConsole")
	procMessageBoxW       = syscall.NewLazyDLL("user32.dll").NewProc("MessageBoxW")
	detachedProcess       = uint32(0x00000008)
	createNewProcessGroup = uint32(0x00000200)
)

func browserSpecs() []browserSpec {
	in := func(rel string) []string {
		var out []string
		for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)", "ProgramW6432", "LOCALAPPDATA"} {
			if root := os.Getenv(env); root != "" {
				out = append(out, filepath.Join(root, rel))
			}
		}
		return out
	}
	return []browserSpec{
		{"chrome", in(`Google\Chrome\Application\chrome.exe`)},
		{"edge", in(`Microsoft\Edge\Application\msedge.exe`)},
		{"brave", in(`BraveSoftware\Brave-Browser\Application\brave.exe`)},
		{"vivaldi", in(`Vivaldi\Application\vivaldi.exe`)},
		{"chromium", in(`Chromium\Application\chrome.exe`)},
	}
}

func openDefaultBrowser(url string) error {
	return startDetached(filepath.Join(os.Getenv("SystemRoot"), "System32", "rundll32.exe"),
		"url.dll,FileProtocolHandler", url)
}

func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: detachedProcess | createNewProcessGroup}
}

// ownsConsole reports whether no other program shares our console. Explorer
// makes a new console for a double-clicked program; a shell shares its own.
func ownsConsole() bool {
	var pids [2]uint32
	n, _, _ := procConsoleProcList.Call(uintptr(unsafe.Pointer(&pids[0])), uintptr(len(pids)))
	return n <= 1
}

// IsGUILaunch reports whether Explorer started the program. A script or an
// agent that redirects input or output is not a double click.
func IsGUILaunch(args []string) bool {
	if len(args) > 1 || !ownsConsole() {
		return false
	}
	for _, f := range []*os.File{os.Stdin, os.Stdout} {
		t, err := syscall.GetFileType(syscall.Handle(f.Fd()))
		if err == nil && (t == syscall.FILE_TYPE_PIPE || t == syscall.FILE_TYPE_DISK) {
			return false
		}
	}
	return true
}

// HideConsole closes the console window that Explorer opened for us. It never
// touches the console of a shell.
func HideConsole() {
	if ownsConsole() {
		_, _, _ = procFreeConsole.Call()
	}
}

// LoginShellPath returns PATH: Explorer already gives programs the full one.
func LoginShellPath() string { return os.Getenv("PATH") }

// ShowError shows message in a message box.
func ShowError(message string) {
	const mbIconError = 0x10
	text, err := syscall.UTF16PtrFromString(strings.ReplaceAll(message, "\x00", ""))
	if err != nil {
		return
	}
	title, _ := syscall.UTF16PtrFromString(AppName)
	_, _, _ = procMessageBoxW.Call(0, uintptr(unsafe.Pointer(text)), uintptr(unsafe.Pointer(title)), mbIconError)
}

type shortcut struct {
	exe, stateDir, appID string
	icon                 []byte
}

// The shortcut the browser made for the PWA opens a dead page while the server
// is off, so it is pointed at `shepherd app`. Editing it in place keeps the
// taskbar identity the browser stored in it. Without one, a Start menu
// shortcut is created. WindowStyle 7 (minimized) hides the console flash.
const shortcutScript = `
$ErrorActionPreference = 'Stop'
$sh = New-Object -ComObject WScript.Shell
$programs = [Environment]::GetFolderPath('Programs')
$own = Join-Path $programs 'Shepherd.lnk'
$found = $false
$dirs = @($programs, [Environment]::GetFolderPath('Desktop')) | Where-Object { $_ -and (Test-Path -LiteralPath $_) }
foreach ($f in Get-ChildItem -LiteralPath $dirs -Filter '*.lnk' -Recurse -ErrorAction SilentlyContinue) {
  try { $l = $sh.CreateShortcut($f.FullName) } catch { continue }
  $browser = $l.Arguments.Contains('--app-id=' + $env:SHEPHERD_APP_ID) -and $l.Arguments.Contains($env:SHEPHERD_STATE)
  $ours = $l.Description -eq 'Shepherd app' -and $f.FullName -ne $own
  if ($env:SHEPHERD_REMOVE) {
    if ($browser -or $l.Description -eq 'Shepherd app') { Remove-Item -LiteralPath $f.FullName }
    continue
  }
  if (-not ($browser -or $ours)) { continue }
  $found = $true
  if ($l.TargetPath -eq $env:SHEPHERD_EXE -and $l.Arguments -eq 'app') { continue }
  $icon = $l.IconLocation
  $l.TargetPath = $env:SHEPHERD_EXE
  $l.Arguments = 'app'
  $l.WorkingDirectory = $env:USERPROFILE
  if ($icon) { $l.IconLocation = $icon }
  $l.Description = 'Shepherd app'
  $l.WindowStyle = 7
  $l.Save()
}
if ($env:SHEPHERD_REMOVE) { exit 0 }
if ($found) { if (Test-Path -LiteralPath $own) { Remove-Item -LiteralPath $own }; exit 0 }
$l = $sh.CreateShortcut($own)
$l.TargetPath = $env:SHEPHERD_EXE
$l.Arguments = 'app'
$l.WorkingDirectory = $env:USERPROFILE
$l.IconLocation = $env:SHEPHERD_EXE + ',0'
$l.Description = 'Shepherd app'
$l.WindowStyle = 7
$l.Save()
`

func installShortcut(s shortcut) error { return runShortcutScript(s, false) }

func removeShortcut(s shortcut) error { return runShortcutScript(s, true) }

// runShortcutScript passes values as environment variables: they reach
// PowerShell unchanged, whatever characters the path has.
func runShortcutScript(s shortcut, remove bool) error {
	cmd := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe"),
		"-NoProfile", "-NonInteractive", "-Command", shortcutScript)
	cmd.Env = append(os.Environ(), "SHEPHERD_EXE="+s.exe, "SHEPHERD_APP_ID="+s.appID, "SHEPHERD_STATE="+s.stateDir)
	if remove {
		cmd.Env = append(cmd.Env, "SHEPHERD_REMOVE=1")
	}
	procutil.HideWindow(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
