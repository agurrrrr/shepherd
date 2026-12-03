package desktop

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The test binary also plays the browser: it speaks the DevTools pipe protocol
// on the pipe the code under test hands over, the same way Chromium does.
func TestMain(m *testing.M) {
	if mode := os.Getenv("FAKE_BROWSER"); mode != "" {
		fakeBrowser(mode)
		return
	}
	os.Exit(m.Run())
}

func fakeBrowser(mode string) {
	in, out, ok := fakeBrowserPipe()
	if !ok {
		os.Exit(3)
	}
	var profile string
	for _, a := range os.Args {
		if v, found := strings.CutPrefix(a, "--user-data-dir="); found {
			profile = v
		}
	}
	if mode == "hang" {
		time.Sleep(time.Minute)
	}
	r := bufio.NewReader(in)
	for {
		raw, err := r.ReadBytes(0)
		if err != nil {
			os.Exit(0)
		}
		var msg struct {
			ID     int
			Method string
			Params map[string]string
		}
		_ = json.Unmarshal(raw[:len(raw)-1], &msg)
		reply := map[string]any{"id": msg.ID, "result": map[string]any{}}
		switch {
		case msg.Method == "Browser.close":
			os.Exit(0)
		case mode == "reject":
			reply = map[string]any{"id": msg.ID, "error": map[string]any{"message": "wasn't found"}}
		case msg.Method == "PWA.install":
			id := AppID(msg.Params["manifestId"])
			_ = os.MkdirAll(filepath.Join(profile, "Default", "Web Applications", "Manifest Resources", id), 0o755)
		}
		// An event first: the client must skip it.
		_, _ = out.Write([]byte("{\"method\":\"Target.created\"}\x00"))
		data, _ := json.Marshal(reply)
		_, _ = out.Write(append(data, 0))
	}
}

// The expected id is the one Chromium 155 gave the real PWA.
func TestAppIDMatchesChromium(t *testing.T) {
	for _, origin := range []string{"http://127.0.0.1:8585", "http://127.0.0.1:8585/"} {
		if got := AppID(origin); got != "ppohoenmcnmdnpjckcbklfaeffiffgdg" {
			t.Errorf("AppID(%q) = %s", origin, got)
		}
	}
}

func TestInstallPWA(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const origin = "http://127.0.0.1:8585"

	t.Run("installs", func(t *testing.T) {
		t.Setenv("FAKE_BROWSER", "ok")
		profile := filepath.Join(t.TempDir(), "with space", "chrome")
		if err := installPWA(exe, profile, origin); err != nil {
			t.Fatal(err)
		}
		if !isInstalled(profile, AppID(origin)) {
			t.Fatal("the app is not in the profile")
		}
	})
	t.Run("reports a refusal", func(t *testing.T) {
		t.Setenv("FAKE_BROWSER", "reject")
		err := installPWA(exe, filepath.Join(t.TempDir(), "chrome"), origin)
		if err == nil || !strings.Contains(err.Error(), "wasn't found") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("gives up on a browser that hangs", func(t *testing.T) {
		t.Setenv("FAKE_BROWSER", "hang")
		old := installTimeout
		installTimeout = 300 * time.Millisecond
		defer func() { installTimeout = old }()
		if err := installPWA(exe, filepath.Join(t.TempDir(), "chrome"), origin); err == nil {
			t.Fatal("no error")
		}
	})
}

func TestInstallFailureIsRemembered(t *testing.T) {
	profile := filepath.Join(t.TempDir(), "chrome")
	if installFailedRecently(profile) {
		t.Fatal("no failure yet")
	}
	markInstallFailed(profile)
	if !installFailedRecently(profile) {
		t.Fatal("failure forgotten")
	}
	old := time.Now().Add(-2 * installRetryAfter)
	if err := os.Chtimes(failMarker(profile), old, old); err != nil {
		t.Fatal(err)
	}
	if installFailedRecently(profile) {
		t.Fatal("an old failure must be retried")
	}
}

func TestIsTemporary(t *testing.T) {
	// The app resolves its own path first. On Windows this also turns a short
	// name such as RUNNER~1 into the long name.
	tmp, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !isTemporary(filepath.Join(tmp, "go-build1", "shepherd")) {
		t.Error("a binary in the temp directory is temporary")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip(err)
	}
	if isTemporary(filepath.Join(home, "Downloads", "shepherd")) {
		t.Error("a downloaded binary is not temporary")
	}
}

func TestLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.lock")
	unlock := Lock(path, time.Minute)
	got := make(chan struct{})
	go func() {
		Lock(path, time.Minute)()
		close(got)
	}()
	select {
	case <-got:
		t.Fatal("two holders")
	case <-time.After(400 * time.Millisecond):
	}
	unlock()
	select {
	case <-got:
	case <-time.After(3 * time.Second):
		t.Fatal("the waiter never got the lock")
	}

	// Left behind by a launcher that died.
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	Lock(path, time.Minute)()
	if time.Since(start) > 5*time.Second {
		t.Fatal("a stale lock blocked the start")
	}
}

func TestArgumentsAreNeverADoubleClick(t *testing.T) {
	for _, args := range [][]string{{"shepherd", "serve"}, {"shepherd", "serve", "-d"}, {"shepherd", "fix the bug"}} {
		if IsGUILaunch(args) {
			t.Errorf("%v", args)
		}
	}
}
