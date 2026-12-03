package desktop

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// installTimeout covers a first browser start on a slow disk.
var installTimeout = 30 * time.Second

// installPWA installs the Web UI as an app into profile, without a window.
//
// A web page may only offer an install; the click is the user's. The DevTools
// command PWA.install has no such rule, but Chromium only accepts it over
// --remote-debugging-pipe, and only for a profile that is not the default one.
// That is why the app has its own profile.
func installPWA(browser, profile, origin string) error {
	if err := os.MkdirAll(filepath.Dir(profile), 0o755); err != nil {
		return err
	}
	args := append(profileArgs(profile), "--headless=new", "--remote-debugging-pipe", "about:blank")
	cmd := exec.Command(browser, args...)

	// Browser reads commands from inR and writes replies to outW.
	inR, inW, err := os.Pipe()
	if err != nil {
		return err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return err
	}
	defer inW.Close()
	defer outR.Close()

	err = passDebugPipe(cmd, inR, outW)
	if err == nil {
		err = cmd.Start()
	}
	inR.Close()
	outW.Close()
	if err != nil {
		return err
	}

	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()

	done := make(chan error, 1)
	go func() { done <- runInstall(inW, outR, origin) }()

	select {
	case err = <-done:
	case <-time.After(installTimeout):
		err = errors.New("timed out")
	}

	// The profile must be free before the app window opens, or the window
	// would join this headless instance and stay invisible.
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		<-exited
	}
	return err
}

func runInstall(w io.Writer, r io.Reader, origin string) error {
	replies := bufio.NewReader(r)
	call := func(id int, method string, params any) error {
		msg, err := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
		if err != nil {
			return err
		}
		if _, err := w.Write(append(msg, 0)); err != nil {
			return fmt.Errorf("%s: %w", method, err)
		}
		for {
			raw, err := replies.ReadBytes(0)
			if err != nil {
				return fmt.Errorf("%s: %w", method, err)
			}
			var reply struct {
				ID    int `json:"id"`
				Error *struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(raw[:len(raw)-1], &reply); err != nil {
				return fmt.Errorf("%s: %w", method, err)
			}
			if reply.ID != id {
				continue // an event, not our reply
			}
			if reply.Error != nil {
				return fmt.Errorf("%s: %s", method, reply.Error.Message)
			}
			return nil
		}
	}

	err := call(1, "PWA.install", map[string]string{
		"manifestId":            origin + "/",
		"installUrlOrBundleUrl": origin + "/",
	})
	if err == nil {
		// An app installed this way opens in a tab unless told otherwise.
		err = call(3, "PWA.changeAppUserSettings", map[string]string{
			"manifestId":  origin + "/",
			"displayMode": "standalone",
		})
		if err != nil {
			// Without it the plain app window is the better view.
			_ = call(4, "PWA.uninstall", map[string]string{"manifestId": origin + "/"})
		}
	}
	// The browser may close the pipe before it replies to this.
	_ = call(2, "Browser.close", map[string]string{})
	return err
}
