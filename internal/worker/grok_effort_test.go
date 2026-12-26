package worker

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/viper"

	"github.com/agurrrrr/shepherd/internal/config"
)

// withFakeGrok points GROK_PATH at a script that answers `grok models` and
// records the arguments of each headless run into argsFile.
func withFakeGrok(t *testing.T, argsFile string) {
	t.Helper()
	script := filepath.Join(t.TempDir(), "fake-grok")
	body := `#!/bin/sh
if [ "$1" = "models" ]; then
  printf 'You are logged in with grok.com.\n\nDefault model: grok-4.7\n\nAvailable models:\n  * grok-4.7 (default)\n  - grok-4.6\n'
  exit 0
fi
if [ -n "` + argsFile + `" ]; then
  : > ` + argsFile + `
  for a in "$@"; do
    printf '%s\0' "$a" >> ` + argsFile + `
  done
fi
printf '%s\n' '{"type":"text","data":"done"}'
printf '%s\n' '{"type":"end","stopReason":"EndTurn","sessionId":"s1"}'
`
	if err := os.WriteFile(script, []byte(body), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GROK_PATH", script)

	for _, key := range []string{"provider_enabled_grok", "model_grok", "effort_grok"} {
		prev := viper.Get(key)
		t.Cleanup(func() { viper.Set(key, prev) })
	}
	viper.Set("provider_enabled_grok", true)
	if models := config.RefreshGrokModels(); len(models) == 0 {
		t.Fatal("fake grok models list is empty")
	}
}

// TestGrokEffortArgs (shepherd#77): effort_grok is passed when the run's model
// takes it, kept for a model the cached list does not name, and dropped with
// one output line for a listed model that does not take the saved level.
func TestGrokEffortArgs(t *testing.T) {
	withFakeGrok(t, "")
	withGrokWaitConfig(t, "90s", "4h")

	cases := []struct {
		name        string
		effort      string
		globalModel string
		taskModel   string
		want        []string
		wantNote    string
	}{
		{name: "no setting", effort: "", globalModel: "grok-4.7"},
		{name: "default model takes it", effort: "high", want: []string{"--effort", "high"}},
		{name: "global model takes it", effort: "high", globalModel: "grok-4.7", want: []string{"--effort", "high"}},
		{name: "task model takes it", effort: "xhigh", globalModel: "grok-4.6", taskModel: "grok-4.7", want: []string{"--effort", "xhigh"}},
		{name: "listed model lacks the level", effort: "turbo", globalModel: "grok-4.7", wantNote: "grok-4.7"},
		{name: "model is not in the list", effort: "turbo", taskModel: "grok-new-9", want: []string{"--effort", "turbo"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			viper.Set("effort_grok", tc.effort)
			viper.Set("model_grok", tc.globalModel)
			var output []string
			got := grokEffortArgs(InteractiveOptions{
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

// TestExecuteWithGrokEffortArgOrder records the real argv of executeWithGrok:
// --effort sits before -p, a resumed session has both --resume and --effort,
// and an empty setting leaves the command line without --effort.
func TestExecuteWithGrokEffortArgOrder(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args.log")
	withFakeGrok(t, argsFile)
	withGrokWaitConfig(t, "90s", "4h")

	run := func(t *testing.T, sessionID string, opts InteractiveOptions) []string {
		t.Helper()
		_ = os.Remove(argsFile)
		ctx, cancel := context.WithCancel(context.Background())
		res, err := executeWithGrok(ctx, "", t.TempDir(), sessionID, "hi", opts, cancel)
		cancel()
		if err != nil {
			t.Fatalf("executeWithGrok: %v", err)
		}
		if res == nil || res.Result != "done" {
			t.Fatalf("result = %+v, want done", res)
		}
		raw, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
	}

	t.Run("empty effort keeps the command line", func(t *testing.T) {
		viper.Set("effort_grok", "")
		viper.Set("model_grok", "grok-4.7")
		args := run(t, "", InteractiveOptions{})
		if slices.Contains(args, "--effort") {
			t.Fatalf("args = %v, want no --effort", args)
		}
		if !slices.Equal(args[:4], []string{"--output-format", "streaming-json", "--always-approve", "-m"}) || args[4] != "grok-4.7" {
			t.Errorf("unexpected head args %v", args)
		}
		if !slices.Equal(args[5:7], []string{"--background-wait-timeout", "90"}) {
			t.Errorf("background-wait args = %v, want [--background-wait-timeout 90]", args[5:])
		}
		if len(args) < 2 || args[len(args)-2] != "-p" {
			t.Errorf("-p is not the last flag: %v", args)
		}
	})

	t.Run("effort goes before -p", func(t *testing.T) {
		viper.Set("effort_grok", "high")
		viper.Set("model_grok", "")
		args := run(t, "", InteractiveOptions{})
		idx := slices.Index(args, "--effort")
		if idx < 0 || idx+1 >= len(args) || args[idx+1] != "high" {
			t.Fatalf("args = %v, want --effort high", args)
		}
		pIdx := len(args) - 2
		if args[pIdx] != "-p" || idx >= pIdx {
			t.Fatalf("--effort at %d, -p at %d: %v", idx, pIdx, args)
		}
	})

	t.Run("resume keeps effort", func(t *testing.T) {
		viper.Set("effort_grok", "low")
		viper.Set("model_grok", "")
		args := run(t, "sess-123", InteractiveOptions{Model: "grok-4.6"})
		idx := slices.Index(args, "--effort")
		if idx < 0 || idx+1 >= len(args) || args[idx+1] != "low" {
			t.Fatalf("args = %v, want --effort low", args)
		}
		rIdx := slices.Index(args, "--resume")
		if rIdx < 0 || rIdx+1 >= len(args) || args[rIdx+1] != "sess-123" {
			t.Fatalf("args = %v, want --resume sess-123", args)
		}
		mIdx := slices.Index(args, "-m")
		if mIdx < 0 || mIdx+1 >= len(args) || args[mIdx+1] != "grok-4.6" {
			t.Fatalf("args = %v, want -m grok-4.6", args)
		}
		pIdx := len(args) - 2
		if args[pIdx] != "-p" || idx >= pIdx || rIdx >= pIdx {
			t.Fatalf("--effort at %d, --resume at %d, -p at %d: %v", idx, rIdx, pIdx, args)
		}
	})
}
