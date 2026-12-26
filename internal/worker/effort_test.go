package worker

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/viper"

	"github.com/agurrrrr/shepherd/internal/config"
)

// The effort setting is chosen for the global model, but a run can use another
// one. The model list, read here from a fake CLI, decides whether it goes along.
func TestClaudeEffortArgs(t *testing.T) {
	const list = `{"type":"control_response","response":{"response":{"models":[` +
		`{"value":"default","resolvedModel":"claude-opus-5-5","supportsEffort":true,"supportedEffortLevels":["low","high","xhigh"]},` +
		`{"value":"opus","resolvedModel":"claude-opus-5-5","supportsEffort":true,"supportedEffortLevels":["low","high","xhigh"]},` +
		`{"value":"claude-sonnet-4-6","supportsEffort":true,"supportedEffortLevels":["low","high"]},` +
		`{"value":"claude-haiku-4-5"}]}}}`
	script := filepath.Join(t.TempDir(), "fake-claude")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat > /dev/null\necho '"+list+"'\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_PATH", script)
	for _, key := range []string{"provider_enabled_claude", "model_claude", "effort_claude"} {
		prev := viper.Get(key)
		t.Cleanup(func() { viper.Set(key, prev) })
	}
	viper.Set("provider_enabled_claude", true)
	if _, info := config.RefreshCLIModels("claude"); info.Source != "cli" {
		t.Fatalf("model list source = %q (%s), want cli", info.Source, info.Error)
	}

	cases := []struct {
		name        string
		effort      string
		globalModel string
		taskModel   string
		want        []string
		wantNote    string
	}{
		{name: "no setting", effort: "", globalModel: "opus"},
		{name: "CLI default model", effort: "xhigh", want: []string{"--effort", "xhigh"}},
		{name: "global model takes it", effort: "xhigh", globalModel: "opus", want: []string{"--effort", "xhigh"}},
		{name: "full id of an alias", effort: "xhigh", globalModel: "claude-opus-5-5", want: []string{"--effort", "xhigh"}},
		{name: "task model lacks the level", effort: "xhigh", globalModel: "opus", taskModel: "claude-sonnet-4-6", wantNote: "claude-sonnet-4-6"},
		{name: "task model takes no effort", effort: "low", globalModel: "opus", taskModel: "claude-haiku-4-5", wantNote: "claude-haiku-4-5"},
		{name: "model is not in the list", effort: "xhigh", taskModel: "claude-new-9", want: []string{"--effort", "xhigh"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			viper.Set("effort_claude", tc.effort)
			viper.Set("model_claude", tc.globalModel)
			var output []string
			got := claudeEffortArgs(InteractiveOptions{
				Model:    tc.taskModel,
				OnOutput: func(text string) { output = append(output, text) },
			})
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("args = %v, want %v", got, tc.want)
			}
			if tc.wantNote == "" {
				if len(output) != 0 {
					t.Errorf("unexpected output %q", output)
				}
				return
			}
			if len(output) != 1 || !strings.Contains(output[0], tc.wantNote) || !strings.Contains(output[0], tc.effort) || !strings.HasSuffix(output[0], "\n") {
				t.Errorf("output = %q, want one line naming %s and %s", output, tc.wantNote, tc.effort)
			}
		})
	}
}
