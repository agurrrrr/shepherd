package worker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/viper"

	"github.com/agurrrrr/shepherd/internal/config"
)

func TestOpenCodeEffortArgs(t *testing.T) {
	const list = `opencode/a
{
  "id": "a",
  "variants": {
    "low": {},
    "high": {},
    "max": {}
  }
}
opencode/b
{
  "id": "b",
  "variants": {}
}
opencode/c
{
  "id": "c",
  "variants": {
    "minimal": {},
    "low": {},
    "high": {}
  }
}
`
	script := filepath.Join(t.TempDir(), "fake-opencode")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat <<'EOF'\n"+list+"EOF\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENCODE_PATH", script)
	for _, key := range []string{"provider_enabled_opencode", "model_opencode", "effort_opencode", "opencode_thinking_model"} {
		prev := viper.Get(key)
		t.Cleanup(func() { viper.Set(key, prev) })
	}
	viper.Set("provider_enabled_opencode", true)
	config.InitOpenCodeModelList()

	cases := []struct {
		name          string
		effort        string
		globalModel   string
		taskModel     string
		thinking      bool
		thinkingModel string
		wantModel     string
		wantVariant   string
		wantNote      string
	}{
		{name: "no setting", globalModel: "opencode/a", wantModel: "opencode/a"},
		{name: "global model takes it", effort: "high", globalModel: "opencode/a", wantModel: "opencode/a", wantVariant: "high"},
		{name: "model takes no variant", effort: "high", globalModel: "opencode/b", wantModel: "opencode/b", wantNote: "opencode/b"},
		{name: "task model lacks the level", effort: "max", globalModel: "opencode/a", taskModel: "opencode/c", wantModel: "opencode/c", wantNote: "opencode/c"},
		{name: "model is not in the list", effort: "high", globalModel: "opencode/unknown", wantModel: "opencode/unknown", wantVariant: "high"},
		{name: "opencode default model", effort: "high", wantVariant: "high"},
		{name: "thinking model takes it", effort: "minimal", globalModel: "opencode/a", thinking: true, thinkingModel: "opencode/c", wantModel: "opencode/c", wantVariant: "minimal"},
		{name: "thinking model lacks the level", effort: "minimal", globalModel: "opencode/c", thinking: true, thinkingModel: "opencode/a", wantModel: "opencode/a", wantNote: "opencode/a"},
		{name: "task model overrides thinking model", effort: "minimal", globalModel: "opencode/c", taskModel: "opencode/a", thinking: true, thinkingModel: "opencode/c", wantModel: "opencode/a", wantNote: "opencode/a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			viper.Set("effort_opencode", tc.effort)
			viper.Set("model_opencode", tc.globalModel)
			viper.Set("opencode_thinking_model", tc.thinkingModel)
			var output []string
			opts := InteractiveOptions{
				Model:    tc.taskModel,
				Thinking: tc.thinking,
				OnOutput: func(text string) { output = append(output, text) },
			}
			r := &opencodeRun{
				ctx:         context.Background(),
				projectPath: t.TempDir(),
				opts:        opts,
				modelArgs:   opencodeModelArgs(opts.Thinking, opts.Model),
				effortArgs:  opencodeEffortArgs(opts),
				out:         newOpenCodeOutput(opts.OnOutput),
			}
			for _, sid := range []string{"", "ses_1"} {
				args := r.command(sid, "hello").Args[1:]
				if got := variantArg(args); got != tc.wantVariant {
					t.Errorf("session %q: --variant = %q, want %q (args %v)", sid, got, tc.wantVariant, args)
				}
				if tc.wantModel == "" {
					if modelArg(args) != "" {
						t.Errorf("session %q: model = %q, want none (args %v)", sid, modelArg(args), args)
					}
				} else if modelArg(args) != tc.wantModel {
					t.Errorf("session %q: model = %q, want %q (args %v)", sid, modelArg(args), tc.wantModel, args)
				}
				if tc.thinking && !containsArg(args, "--thinking") {
					t.Errorf("session %q: --thinking missing (args %v)", sid, args)
				}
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

func variantArg(args []string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--variant" {
			return args[i+1]
		}
	}
	return ""
}

func modelArg(args []string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-m" {
			return args[i+1]
		}
	}
	return ""
}

func containsArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}
