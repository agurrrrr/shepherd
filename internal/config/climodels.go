package config

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/agurrrrr/shepherd/internal/procutil"
	"github.com/spf13/viper"
)

// This file finds the Codex and Antigravity CLIs and caches the model lists
// they report.

// findCLIBinary resolves a CLI in this order: env var, config key, PATH, then
// common install locations. It returns the bare name when nothing is found.
func findCLIBinary(envVar, configKey, name string, unixDirs, windowsPaths []string) string {
	if p := os.Getenv(envVar); p != "" {
		return p
	}
	if p := viper.GetString(configKey); p != "" {
		return p
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	candidates := windowsPaths
	if runtime.GOOS != "windows" {
		candidates = nil
		for _, dir := range unixDirs {
			candidates = append(candidates, filepath.Join(dir, name))
		}
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return name
}

// GetClaudeBinary returns the path to the claude binary (CLAUDE_PATH env var,
// claude_path config key, PATH, common locations).
func GetClaudeBinary() string {
	home, _ := os.UserHomeDir()
	return findCLIBinary("CLAUDE_PATH", "claude_path", "claude",
		[]string{
			filepath.Join(home, ".local/bin"),
			filepath.Join(home, ".local/share/mise/shims"),
			"/opt/homebrew/bin",
			"/usr/local/bin",
		},
		[]string{
			filepath.Join(home, ".local", "bin", "claude.exe"),
			filepath.Join(os.Getenv("APPDATA"), "npm", "claude.cmd"),
		})
}

// GetCodexBinary returns the path to the codex binary (CODEX_PATH env var,
// codex_path config key, PATH, common locations).
func GetCodexBinary() string {
	home, _ := os.UserHomeDir()
	return findCLIBinary("CODEX_PATH", "codex_path", "codex",
		[]string{
			filepath.Join(home, ".local/bin"),
			filepath.Join(home, ".local/share/mise/shims"),
			filepath.Join(home, ".bun/bin"),
			"/opt/homebrew/bin",
			"/usr/local/bin",
		},
		[]string{
			filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "OpenAI", "Codex", "bin", "codex.exe"),
			filepath.Join(os.Getenv("APPDATA"), "npm", "codex.cmd"),
			filepath.Join(home, "scoop", "shims", "codex.exe"),
		})
}

// GetAntigravityBinary returns the path to the Antigravity CLI, `agy`
// (ANTIGRAVITY_PATH env var, antigravity_path config key, PATH, common
// locations).
func GetAntigravityBinary() string {
	home, _ := os.UserHomeDir()
	return findCLIBinary("ANTIGRAVITY_PATH", "antigravity_path", "agy",
		[]string{
			filepath.Join(home, ".local/bin"),
			filepath.Join(home, ".local/share/mise/shims"),
			"/opt/homebrew/bin",
			"/usr/local/bin",
		},
		[]string{
			filepath.Join(os.Getenv("LOCALAPPDATA"), "agy", "bin", "agy.exe"),
			filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "agy", "agy.exe"),
			filepath.Join(home, ".local", "bin", "agy.exe"),
		})
}

// CLIModelOption is one selectable model of a CLI provider.
type CLIModelOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// CLIModelInfo says where a model list came from: "cli" (the CLI reported it),
// "fallback" (the CLI failed; Error says why) or "pending" (not read yet).
type CLIModelInfo struct {
	Source    string    `json:"source"`
	Error     string    `json:"error"`
	FetchedAt time.Time `json:"fetched_at"`
}

// cliModelsTimeout bounds one model-list call, which can use the network.
const cliModelsTimeout = 20 * time.Second

type cliModelSource struct {
	args     func() (binary string, args []string)
	parse    func(stdout string) []CLIModelOption
	fallback []CLIModelOption
	// configured reports whether the CLI was used on this machine before. The
	// daemon does not start a CLI nobody set up.
	configured func(home string) bool

	mu     sync.RWMutex
	models []CLIModelOption
	info   CLIModelInfo
}

var cliModelSources = map[string]*cliModelSource{
	"codex": {
		args:  func() (string, []string) { return GetCodexBinary(), []string{"debug", "models"} },
		parse: parseCodexModels,
		fallback: []CLIModelOption{
			{ID: "gpt-6.2-sol", Label: "GPT-6.2-Sol"},
			{ID: "gpt-6.2-astra", Label: "GPT-6.2-Astra"},
			{ID: "gpt-6.1-terra", Label: "GPT-6.1 Terra"},
		},
		configured: func(home string) bool {
			dir := os.Getenv("CODEX_HOME")
			if dir == "" {
				dir = filepath.Join(home, ".codex")
			}
			_, err := os.Stat(dir)
			return err == nil
		},
	},
	"antigravity": {
		args:  func() (string, []string) { return GetAntigravityBinary(), []string{"models"} },
		parse: parseAntigravityModels,
		fallback: []CLIModelOption{
			{ID: "gemini-4-neon-high", Label: "Gemini 4 Neon (High)"},
			{ID: "gemini-4-carbon-high", Label: "Gemini 4 Carbon (High)"},
			{ID: "gemini-4-hydrogen-high", Label: "Gemini 4 Hydrogen (High)"},
			{ID: "gemini-3.8-flash-high", Label: "Gemini 3.8 Flash (High)"},
		},
		configured: func(home string) bool {
			_, err := os.Stat(filepath.Join(home, ".gemini", "antigravity-cli"))
			return err == nil
		},
	},
}

// HasCLIModelList reports whether provider has a model list served from here.
func HasCLIModelList(provider string) bool {
	_, ok := cliModelSources[provider]
	return ok
}

// InitCLIModelLists reads the model lists in the background at daemon startup,
// for the CLIs that were set up on this machine.
func InitCLIModelLists() {
	home, _ := os.UserHomeDir()
	for provider, src := range cliModelSources {
		if src.configured(home) && IsProviderEnabled(provider) {
			go RefreshCLIModels(provider)
		}
	}
}

// CachedCLIModels returns the cached model list of provider, or a short built-in
// list while the CLI has not reported one. It never starts the CLI.
func CachedCLIModels(provider string) ([]CLIModelOption, CLIModelInfo) {
	src, ok := cliModelSources[provider]
	if !ok {
		return nil, CLIModelInfo{Source: "pending"}
	}
	src.mu.RLock()
	defer src.mu.RUnlock()
	info := src.info
	if info.Source == "" {
		info.Source = "pending"
	}
	if len(src.models) == 0 {
		return src.fallback, info
	}
	return src.models, info
}

// RefreshCLIModels asks the CLI for its models and replaces the cached list.
func RefreshCLIModels(provider string) ([]CLIModelOption, CLIModelInfo) {
	src, ok := cliModelSources[provider]
	if !ok {
		return nil, CLIModelInfo{Source: "pending"}
	}
	models, err := src.fetch()

	info := CLIModelInfo{Source: "cli", FetchedAt: time.Now()}
	if len(models) == 0 {
		info.Source = "fallback"
		info.Error = "the CLI reported no models"
	}
	if err != nil {
		info.Error = err.Error()
		log.Printf("[%s] reading the model list failed: %v", provider, err)
	}

	src.mu.Lock()
	src.models, src.info = models, info
	src.mu.Unlock()
	return CachedCLIModels(provider)
}

func (src *cliModelSource) fetch() ([]CLIModelOption, error) {
	ctx, cancel := context.WithTimeout(context.Background(), cliModelsTimeout)
	defer cancel()

	binary, args := src.args()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir, _ = os.UserHomeDir()
	procutil.HideWindow(cmd)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if text := strings.TrimSpace(stderr.String()); text != "" {
			return nil, errText(err, text)
		}
		return nil, err
	}
	return src.parse(stdout.String()), nil
}

// parseCodexModels reads `codex debug models`, a JSON catalog. Only models that
// codex shows in its own picker are kept.
func parseCodexModels(out string) []CLIModelOption {
	var catalog struct {
		Models []struct {
			Slug        string `json:"slug"`
			DisplayName string `json:"display_name"`
			Visibility  string `json:"visibility"`
			Priority    int    `json:"priority"`
		} `json:"models"`
	}
	if json.Unmarshal([]byte(out), &catalog) != nil {
		return nil
	}
	sort.SliceStable(catalog.Models, func(i, j int) bool {
		return catalog.Models[i].Priority < catalog.Models[j].Priority
	})
	var models []CLIModelOption
	for _, m := range catalog.Models {
		if m.Slug == "" || m.Visibility != "list" {
			continue
		}
		label := m.DisplayName
		if label == "" {
			label = m.Slug
		}
		models = append(models, CLIModelOption{ID: m.Slug, Label: label})
	}
	return models
}

// agyModelLineRe matches "<slug><tab or spaces><label>".
var agyModelLineRe = regexp.MustCompile(`^([a-z0-9][A-Za-z0-9._:/-]*)(?:\t+|\s{2,})(\S.*)$`)

// parseAntigravityModels reads the two-column output of `agy models`.
func parseAntigravityModels(out string) []CLIModelOption {
	var models []CLIModelOption
	for _, line := range strings.Split(ansiEscapeRe.ReplaceAllString(out, ""), "\n") {
		if m := agyModelLineRe.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			models = append(models, CLIModelOption{ID: m[1], Label: m[2]})
		}
	}
	return models
}
