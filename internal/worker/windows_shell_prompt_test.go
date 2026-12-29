package worker

import (
	"strings"
	"testing"

	"github.com/spf13/viper"
)

// Every provider that runs a shell must read on Windows how to discard output:
// the agent CLIs run their own Git Bash, where Shepherd cannot correct `2>nul`.
// Prompts on other hosts stay as they were.
func TestWindowsShellNoticeInPrompts(t *testing.T) {
	newWorkerTestClient(t)
	viper.Set("include_mcp_guide", false)
	viper.Set("include_task_history", false)
	viper.Set("include_sheep_memory", false)
	viper.Set("wiki_enabled", false)
	orig := hostIsWindows
	t.Cleanup(func() {
		hostIsWindows = orig
		for _, key := range []string{"include_mcp_guide", "include_task_history", "include_sheep_memory", "wiki_enabled"} {
			viper.Set(key, nil)
		}
	})

	for _, windows := range []bool{true, false} {
		hostIsWindows = windows
		for name, out := range map[string]string{
			"claude":           buildSystemContext("양순이", "p", 0),
			"opencode compact": buildPromptCompact("양순이", "p", 0),
			"other CLIs":       buildPromptWithContextUsing("양순이", "p", "custom_prompt_codex", 0),
			"embedded":         BuildSystemPromptForEmbedded("양순이", "/ws/bori", "", 0),
		} {
			if got := strings.Contains(out, "[Windows Shell Notice]"); got != windows {
				t.Errorf("windows=%v %s: notice present = %v\n---\n%s", windows, name, got, out)
			}
		}
	}
}
