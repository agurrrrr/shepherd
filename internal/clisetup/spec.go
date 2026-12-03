// Package clisetup installs the provider CLIs and signs them in from the Web UI.
// Every command it runs is fixed here; a client only picks a provider and a
// login method.
package clisetup

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/envutil"
	"github.com/agurrrrr/shepherd/internal/procutil"
)

// LoginMethod is one way to sign a CLI in.
type LoginMethod struct {
	ID    string   `json:"id"`
	Label string   `json:"label"`
	Args  []string `json:"-"`
	// plainOK: the command also works without a terminal. Windows has no
	// terminal support here, so only these methods run there.
	plainOK bool
}

// Login states.
const (
	LoginIn      = "in"
	LoginOut     = "out"
	LoginUnknown = "unknown"
)

type spec struct {
	binary  func() string
	unix    string // official install command, run by bash
	windows string // official install command, run by PowerShell
	methods []LoginMethod
	// login reports the login state and, if known, the account name.
	login func(ctx context.Context, binary string) (state, account string)
}

var specs = map[string]*spec{
	"claude": {
		binary:  config.GetClaudeBinary,
		unix:    "curl -fsSL https://claude.ai/install.sh | bash",
		windows: "irm https://claude.ai/install.ps1 | iex",
		methods: []LoginMethod{
			{ID: "subscription", Label: "Claude subscription (Pro, Max, Team)", Args: []string{"auth", "login"}},
			{ID: "console", Label: "Anthropic Console (API billing)", Args: []string{"auth", "login", "--console"}},
		},
		login: claudeLogin,
	},
	"codex": {
		binary:  config.GetCodexBinary,
		unix:    "curl -fsSL https://chatgpt.com/codex/install.sh | CODEX_NON_INTERACTIVE=1 sh",
		windows: "$env:CODEX_NON_INTERACTIVE='1'; irm https://chatgpt.com/codex/install.ps1 | iex",
		methods: []LoginMethod{
			{ID: "chatgpt", Label: "ChatGPT account", Args: []string{"login", "--device-auth"}, plainOK: true},
		},
		login: codexLogin,
	},
	"antigravity": {
		binary:  config.GetAntigravityBinary,
		unix:    "curl -fsSL https://antigravity.google/cli/install.sh | bash",
		windows: "irm https://antigravity.google/cli/install.ps1 | iex",
		// agy has no login command; it asks when it starts without arguments.
		methods: []LoginMethod{{ID: "google", Label: "Google account"}},
		login: func(ctx context.Context, binary string) (string, string) {
			// agy keeps its token in the system keyring or a file; only agy
			// itself knows. "agy models" fails with a sign-in message.
			out, err := run(ctx, binary, "models")
			return antigravityState(out, err), ""
		},
	},
	"grok": {
		binary:  config.GetGrokBinary,
		unix:    "curl -fsSL https://x.ai/cli/install.sh | bash",
		windows: "irm https://x.ai/cli/install.ps1 | iex",
		methods: []LoginMethod{
			{ID: "xai", Label: "xAI account", Args: []string{"login", "--device-auth"}, plainOK: true},
		},
		login: func(context.Context, string) (string, string) {
			if os.Getenv("XAI_API_KEY") != "" {
				return LoginIn, "XAI_API_KEY"
			}
			return grokState(readHomeFile(".grok", "auth.json"))
		},
	},
	"opencode": {
		binary:  config.GetOpenCodeBinary,
		unix:    "curl -fsSL https://opencode.ai/install | bash",
		windows: "npm install -g opencode-ai",
		methods: []LoginMethod{
			{ID: "menu", Label: "Pick a service in the terminal", Args: []string{"auth", "login"}},
		},
		login: func(ctx context.Context, binary string) (string, string) {
			// v2 prints JSON; v1 rejects the flag and prints a count.
			if out, err := run(ctx, binary, "auth", "list", "--format", "json"); err == nil {
				return opencodeState(out), ""
			}
			out, err := run(ctx, binary, "auth", "list")
			if err != nil {
				return LoginUnknown, ""
			}
			return opencodeState(out), ""
		},
	},
	"pi": {
		binary:  config.GetPiBinary,
		unix:    "curl -fsSL https://pi.dev/install.sh | sh",
		windows: "irm https://pi.dev/install.ps1 | iex",
		// --no-browser picks a flow that works when the browser runs on
		// another computer than the daemon.
		methods: []LoginMethod{
			{ID: "openai-codex", Label: "OpenAI (ChatGPT Plus, Pro)", Args: []string{"auth", "login", "openai-codex", "--no-browser"}},
			{ID: "anthropic", Label: "Anthropic (Claude Pro, Max)", Args: []string{"auth", "login", "anthropic", "--no-browser"}},
			{ID: "github-copilot", Label: "GitHub Copilot", Args: []string{"auth", "login", "github-copilot", "--no-browser"}},
			{ID: "xai", Label: "xAI", Args: []string{"auth", "login", "xai", "--no-browser"}},
			{ID: "google-key", Label: "Google Gemini (API key)", Args: []string{"auth", "login", "google", "--api-key"}},
			{ID: "openrouter-key", Label: "OpenRouter (API key)", Args: []string{"auth", "login", "openrouter", "--api-key"}},
		},
		login: func(context.Context, string) (string, string) {
			return piState(readHomeFile(".pi", "agent", "auth.json"))
		},
	},
}

// Known reports whether provider has a CLI managed here.
func Known(provider string) bool {
	_, ok := specs[provider]
	return ok
}

// Status describes one provider CLI on this machine.
type Status struct {
	Installed      bool          `json:"installed"`
	Version        string        `json:"version"`
	Path           string        `json:"path"`
	LoginState     string        `json:"login_state"`
	Account        string        `json:"account"`
	InstallCommand string        `json:"install_command"`
	Methods        []LoginMethod `json:"methods"`
	// ManualCommand is set when no login method can run from the Web UI here.
	ManualCommand string `json:"manual_command"`
	// Active is the install or login that is running now, if any.
	Active *Info `json:"active"`
}

// statusTimeout bounds one status check; "agy models" uses the network.
const statusTimeout = 25 * time.Second

// GetStatus checks whether the CLI is installed and signed in.
func GetStatus(provider string) Status {
	sp := specs[provider]
	ctx, cancel := context.WithTimeout(context.Background(), statusTimeout)
	defer cancel()

	st := Status{
		LoginState:     LoginUnknown,
		InstallCommand: installCommand(sp),
		Methods:        usableMethods(sp),
		Active:         active(provider),
	}
	if len(st.Methods) == 0 {
		st.ManualCommand = strings.Join(append([]string{filepath.Base(sp.binary())}, sp.methods[0].Args...), " ")
	}
	path, ok := installedPath(ctx, sp)
	if !ok {
		return st
	}
	st.Installed = true
	st.Path = path

	version := make(chan string, 1)
	go func() {
		out, _ := run(ctx, path, "--version")
		version <- versionLine(out)
	}()
	st.LoginState, st.Account = sp.login(ctx, path)
	st.Version = <-version
	return st
}

// installedPath resolves the CLI. A mise shim whose tool is not downloaded does
// not count: running it would download the tool.
func installedPath(ctx context.Context, sp *spec) (string, bool) {
	path, err := exec.LookPath(sp.binary())
	if err != nil {
		return "", false
	}
	if mise, ok := miseShim(path); ok {
		if _, err := run(ctx, mise, "which", filepath.Base(path)); err != nil {
			return "", false
		}
	}
	return path, true
}

// miseShim reports whether path is a link to mise, and returns mise's path.
func miseShim(path string) (string, bool) {
	target, err := filepath.EvalSymlinks(path)
	if err != nil || target == path || filepath.Base(target) != "mise" {
		return "", false
	}
	return target, true
}

// installCommand is the shell command the install button runs.
func installCommand(sp *spec) string {
	if runtime.GOOS == "windows" {
		return sp.windows
	}
	// A mise shim comes first on PATH, so a vendor install would stay hidden
	// behind it. Running the shim makes mise download the tool.
	if path, err := exec.LookPath(sp.binary()); err == nil {
		if _, ok := miseShim(path); ok {
			return "'" + strings.ReplaceAll(path, "'", `'\''`) + "' --version"
		}
	}
	return sp.unix
}

func usableMethods(sp *spec) []LoginMethod {
	methods := []LoginMethod{}
	for _, m := range sp.methods {
		if hasTerminal || m.plainOK {
			methods = append(methods, m)
		}
	}
	return methods
}

// workDir is an empty folder the commands run in, so that a CLI finds no
// project files there.
func workDir() string {
	dir := filepath.Join(config.GetConfigDir(), "cli-setup")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		dir, _ = os.UserHomeDir()
	}
	return dir
}

func run(ctx context.Context, binary string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir = workDir()
	cmd.WaitDelay = 2 * time.Second
	envutil.SetCleanEnv(cmd)
	procutil.HideWindow(cmd)
	out, err := cmd.CombinedOutput()
	// The CLI itself finished; a background service it left behind still holds
	// the output pipe. That is not a failure.
	if errors.Is(err, exec.ErrWaitDelay) && ctx.Err() == nil {
		err = nil
	}
	return string(out), err
}

var versionRe = regexp.MustCompile(`\d+\.\d+`)

// versionLine picks the version from the output of "--version". Some CLIs print
// warnings first.
func versionLine(out string) string {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "WARN") && versionRe.MatchString(line) {
			return line
		}
	}
	return ""
}

func readHomeFile(parts ...string) []byte {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	data, _ := os.ReadFile(filepath.Join(append([]string{home}, parts...)...))
	return data
}

func claudeLogin(ctx context.Context, binary string) (string, string) {
	// Exit code 1 means "not signed in"; the JSON is printed either way.
	out, _ := run(ctx, binary, "auth", "status")
	return claudeState(out)
}

func claudeState(out string) (string, string) {
	var st struct {
		LoggedIn   *bool  `json:"loggedIn"`
		AuthMethod string `json:"authMethod"`
		Email      string `json:"email"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(out)), &st) != nil || st.LoggedIn == nil {
		return LoginUnknown, ""
	}
	if !*st.LoggedIn {
		return LoginOut, ""
	}
	if st.Email != "" {
		return LoginIn, st.Email
	}
	return LoginIn, st.AuthMethod
}

func codexLogin(ctx context.Context, binary string) (string, string) {
	out, err := run(ctx, binary, "login", "status")
	return codexState(out, err)
}

func codexState(out string, err error) (string, string) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Not logged in") {
			return LoginOut, ""
		}
		if rest, ok := strings.CutPrefix(line, "Logged in using "); ok && err == nil {
			return LoginIn, rest
		}
	}
	if err == nil {
		return LoginIn, ""
	}
	return LoginUnknown, ""
}

func antigravityState(out string, err error) string {
	if err == nil {
		return LoginIn
	}
	if strings.Contains(strings.ToLower(out), "sign in") {
		return LoginOut
	}
	return LoginUnknown // for example, no network
}

func grokState(data []byte) (string, string) {
	var accounts map[string]struct {
		Email string `json:"email"`
	}
	if len(data) == 0 {
		return LoginOut, ""
	}
	if json.Unmarshal(data, &accounts) != nil {
		return LoginUnknown, ""
	}
	if len(accounts) == 0 {
		return LoginOut, ""
	}
	for _, a := range accounts {
		if a.Email != "" {
			return LoginIn, a.Email
		}
	}
	return LoginIn, ""
}

func opencodeState(out string) string {
	var items []json.RawMessage
	if json.Unmarshal([]byte(strings.TrimSpace(out)), &items) == nil {
		if len(items) == 0 {
			return LoginOut
		}
		return LoginIn
	}
	for _, f := range strings.Split(out, "\n") {
		before, ok := strings.CutSuffix(strings.TrimSpace(f), " credentials")
		if !ok {
			before, ok = strings.CutSuffix(strings.TrimSpace(f), " credential")
		}
		if ok {
			if strings.HasSuffix(" "+before, " 0") {
				return LoginOut
			}
			return LoginIn
		}
	}
	return LoginUnknown
}

func piState(data []byte) (string, string) {
	var creds map[string]json.RawMessage
	if len(data) == 0 {
		return LoginOut, ""
	}
	if json.Unmarshal(data, &creds) != nil {
		return LoginUnknown, ""
	}
	if len(creds) == 0 {
		return LoginOut, ""
	}
	names := make([]string, 0, len(creds))
	for name := range creds {
		names = append(names, name)
	}
	return LoginIn, strings.Join(sorted(names), ", ")
}
