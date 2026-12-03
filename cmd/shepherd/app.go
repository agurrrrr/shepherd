package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/daemon"
	"github.com/agurrrrr/shepherd/internal/desktop"
	"github.com/agurrrrr/shepherd/internal/i18n"
	"github.com/agurrrrr/shepherd/internal/server"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// daemonStartTimeout covers a database migration after an upgrade.
const daemonStartTimeout = 60 * time.Second

var (
	appBrowser string
	appRemove  bool
)

var appCmd = &cobra.Command{
	Use:   "app",
	Short: "Start the server if needed and open Shepherd as an app",
	Long: `Starts the Shepherd daemon if it is not running, installs the Web UI as an app
(PWA), opens it in its own window, and adds Shepherd to the system's app menu.

A double click on the shepherd binary does the same.`,
	Args:          cobra.NoArgs,
	SilenceErrors: true,
	SilenceUsage:  true,
	Run: func(cmd *cobra.Command, args []string) {
		run := openApp
		if appRemove {
			run = removeApp
		}
		if err := run(); err != nil {
			appFail(err)
		}
	},
}

func init() {
	appCmd.Flags().StringVar(&appBrowser, "browser", "", "Path of the Chromium-family browser to use")
	appCmd.Flags().BoolVar(&appRemove, "remove", false, "Remove the app menu entry and the app's browser profile")
}

func appDir() string { return filepath.Join(config.GetConfigDir(), "app") }

// appFail reports err where the user can see it: a double click has no terminal.
func appFail(err error) {
	fmt.Fprintf(os.Stderr, "❌ %v\n", err)
	if !term.IsTerminal(int(os.Stderr.Fd())) {
		desktop.ShowError(err.Error())
	}
	os.Exit(1)
}

func openApp() error {
	unlock := desktop.Lock(filepath.Join(config.GetConfigDir(), "app.lock"), 2*daemonStartTimeout)
	defer unlock()

	url, err := ensureDaemon()
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	opts := desktop.Options{
		URL:      url,
		StateDir: appDir(),
		Exe:      exe,
		Log:      func(format string, args ...any) { fmt.Printf(format+"\n", args...) },
	}
	if appBrowser != "" {
		opts.Browser = &desktop.Browser{
			Name: strings.TrimSuffix(filepath.Base(appBrowser), ".exe"),
			Path: appBrowser,
		}
	}
	if web := server.WebDistFS(); web != nil {
		opts.IconPNG, _ = fs.ReadFile(web, "icon-512.png")
	}
	return desktop.Open(opts)
}

func removeApp() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := desktop.Remove(exe, appDir(), localURL()); err != nil {
		return err
	}
	fmt.Println(i18n.T().CLIAppRemoved)
	return nil
}

// localURL is the address of the daemon on this computer. A running daemon
// knows best: the configured port can have changed since it started.
func localURL() string {
	if daemon.IsRunning() {
		if info, err := daemon.ReadRuntime(); err == nil && info.Addr != "" {
			return info.Addr
		}
	}
	return fmt.Sprintf("http://127.0.0.1:%d", config.GetInt("server_port"))
}

// ensureDaemon returns the URL of a daemon that answers, and starts one when
// none is running.
func ensureDaemon() (string, error) {
	if url := localURL(); isHealthy(url) {
		return url, nil
	}

	exited := make(chan error, 1)
	if !daemon.IsRunning() {
		child, err := startDaemonProcess(func(c *exec.Cmd) {
			// Not the folder of the binary: Windows could not delete it.
			if home, err := os.UserHomeDir(); err == nil {
				c.Dir = home
				c.Env = append(c.Env, "PWD="+home)
			}
			c.Env = append(c.Env, "PATH="+desktop.LoginShellPath())
		})
		if err != nil {
			return "", fmt.Errorf(i18n.T().CLIAppStartFailFmt, err, daemonLogPath())
		}
		go func() {
			err := child.Wait()
			if err == nil {
				err = errors.New("exit status 0")
			}
			exited <- err
		}()
	}

	deadline := time.After(daemonStartTimeout)
	for {
		if url := localURL(); isHealthy(url) {
			return url, nil
		}
		select {
		case err := <-exited:
			// Another launcher can have won the race to start it.
			time.Sleep(time.Second)
			if url := localURL(); isHealthy(url) {
				return url, nil
			}
			return "", fmt.Errorf(i18n.T().CLIAppStartFailFmt, err, daemonLogPath())
		case <-deadline:
			return "", fmt.Errorf(i18n.T().CLIAppStartFailFmt, "no answer from "+localURL(), daemonLogPath())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// isHealthy reports whether a shepherd daemon answers at url, so that another
// program on the same port is not opened as the app.
func isHealthy(url string) bool {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(url + "/api/health")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var body struct {
		Status  string `json:"status"`
		Version string `json:"version"`
	}
	return resp.StatusCode == http.StatusOK &&
		json.NewDecoder(resp.Body).Decode(&body) == nil &&
		body.Status == "ok" && body.Version != ""
}
