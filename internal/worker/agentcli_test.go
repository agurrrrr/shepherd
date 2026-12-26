package worker

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/viper"

	"github.com/agurrrrr/shepherd/internal/agentstream"
	"github.com/agurrrrr/shepherd/internal/config"
)

func TestAgentCLIFailure(t *testing.T) {
	exit := errors.New("exit status 1")
	run := agentCLIRun{name: "codex", loginHint: "run `codex login`"}
	cases := []struct {
		name    string
		out     agentstream.Outcome
		waitErr error
		stderr  string
		want    string // prefix of the error, "" = success
	}{
		{"completed", agentstream.Outcome{Finished: true}, nil, "", ""},
		{"completed, late exit code", agentstream.Outcome{Finished: true}, exit, "", ""},
		{"usage limit", agentstream.Outcome{Finished: true, Failed: true, Error: "You've hit your usage limit."}, exit, "", "rate limit: codex"},
		{"google quota", agentstream.Outcome{Finished: true, Failed: true, Error: "Error 429, Status: RESOURCE_EXHAUSTED"}, exit, "", "rate limit: codex"},
		{"signed out", agentstream.Outcome{Finished: true, Failed: true, Error: "unexpected status 401 Unauthorized"}, exit, "", "codex is not signed in: run `codex login`"},
		{"agy signed out", agentstream.Outcome{Finished: true, Failed: true, Error: "authentication failed or timed out"}, exit, "", "codex is not signed in"},
		{"number that only contains 429", agentstream.Outcome{Finished: true, Failed: true, Error: "bad id a4290"}, exit, "", "codex execution failed"},
		{"crash explained on stderr", agentstream.Outcome{}, exit, "no rollout found for thread id x", "codex execution failed: exit status 1: no rollout"},
		{"silent early exit", agentstream.Outcome{}, nil, "", "incomplete: "},
	}
	for _, c := range cases {
		err := agentCLIFailure(run, c.out, c.waitErr, c.stderr)
		if c.want == "" {
			if err != nil {
				t.Errorf("%s: err = %v, want nil", c.name, err)
			}
			continue
		}
		if err == nil || !strings.HasPrefix(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want prefix %q", c.name, err, c.want)
		}
	}
}

func TestAgentCLIStaleSessionMessages(t *testing.T) {
	for _, msg := range []string{
		"codex execution failed: exit status 1: Error: thread/resume failed: no rollout found for thread id 01a2",
		`antigravity execution failed: exit status 1: conversation "01a2" not found`,
	} {
		if !isStaleSessionError(msg) {
			t.Errorf("not seen as a stale session: %s", msg)
		}
	}
	if isStaleSessionError("conversation started; file not found") {
		t.Error("unrelated text seen as a stale session")
	}
}

func TestCodexArgs(t *testing.T) {
	opts := InteractiveOptions{TaskID: 7, Slot: 1, ThreadID: 3, ProjectDir: "/proj", Worktree: "/wt", Model: "gpt-x"}
	got := strings.Join(codexArgs("/r", "sid", opts), " ")
	for _, want := range []string{
		"exec --json", "-C /r", `env.SHEPHERD_TASK_ID="7"`, `env.SHEPHERD_SLOT="1"`,
		`env.SHEPHERD_THREAD_ID="3"`, `env.SHEPHERD_PROJECT_DIR="/proj"`, `env.SHEPHERD_WORKTREE="/wt"`,
		"--model gpt-x", "resume sid -",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("args %q do not contain %q", got, want)
		}
	}
	if !strings.HasSuffix(got, "resume sid -") {
		t.Errorf("resume must come last: %q", got)
	}
}

func TestCodexEffortArgs(t *testing.T) {
	const list = `{"models":[` +
		`{"slug":"gpt-top","display_name":"Top","visibility":"list","priority":1,"supported_reasoning_levels":[{"effort":"low"},{"effort":"medium"},{"effort":"high"}]},` +
		`{"slug":"gpt-low-only","display_name":"Low","visibility":"list","priority":2,"supported_reasoning_levels":[{"effort":"low"}]},` +
		`{"slug":"gpt-no-effort","display_name":"None","visibility":"list","priority":3,"supported_reasoning_levels":[]},` +
		`{"slug":"gpt-old","display_name":"Old","visibility":"list","priority":4}]}`
	script := filepath.Join(t.TempDir(), "fake-codex")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat > /dev/null\necho '"+list+"'\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_PATH", script)
	for _, key := range []string{"provider_enabled_codex", "model_codex", "effort_codex"} {
		prev := viper.Get(key)
		t.Cleanup(func() { viper.Set(key, prev) })
	}
	viper.Set("provider_enabled_codex", true)
	if _, info := config.RefreshCLIModels("codex"); info.Source != "cli" {
		t.Fatalf("model list source = %q (%s), want cli", info.Source, info.Error)
	}

	effortArgs := func(args []string) []string {
		var out []string
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "-c" && strings.HasPrefix(args[i+1], "model_reasoning_effort=") {
				out = append(out, args[i], args[i+1])
			}
		}
		return out
	}

	cases := []struct {
		name        string
		effort      string
		globalModel string
		taskModel   string
		sessionID   string
		want        []string
		wantNote    string
	}{
		{name: "no setting", globalModel: "gpt-top"},
		{name: "global model takes it", effort: "high", globalModel: "gpt-top", want: []string{"-c", `model_reasoning_effort="high"`}},
		{name: "task model takes no effort", effort: "low", globalModel: "gpt-top", taskModel: "gpt-no-effort", wantNote: "gpt-no-effort"},
		{name: "task model lacks the level", effort: "high", globalModel: "gpt-top", taskModel: "gpt-low-only", wantNote: "gpt-low-only"},
		{name: "model is not in the list", effort: "high", taskModel: "gpt-new", want: []string{"-c", `model_reasoning_effort="high"`}},
		{name: "list without levels", effort: "high", taskModel: "gpt-old", want: []string{"-c", `model_reasoning_effort="high"`}},
		{name: "resume keeps the order", effort: "high", globalModel: "gpt-top", sessionID: "sid", want: []string{"-c", `model_reasoning_effort="high"`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			viper.Set("effort_codex", tc.effort)
			viper.Set("model_codex", tc.globalModel)
			var output []string
			args := codexArgs("/r", tc.sessionID, InteractiveOptions{
				Model:    tc.taskModel,
				OnOutput: func(text string) { output = append(output, text) },
			})
			if got := effortArgs(args); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("effort args = %v, want %v (args %v)", got, tc.want, args)
			}
			if tc.sessionID != "" {
				joined := strings.Join(args, " ")
				if !strings.HasSuffix(joined, "resume "+tc.sessionID+" -") {
					t.Errorf("resume must stay last: %q", joined)
				}
				effortIdx, resumeIdx := -1, -1
				for i, a := range args {
					if strings.HasPrefix(a, "model_reasoning_effort=") {
						effortIdx = i
					}
					if a == "resume" {
						resumeIdx = i
					}
				}
				if effortIdx < 0 || resumeIdx < 0 || effortIdx > resumeIdx {
					t.Errorf("effort must come before resume: %v", args)
				}
			} else if args[len(args)-1] != "-" {
				t.Errorf("prompt must stay last: %v", args)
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

func TestCodexRunTokens(t *testing.T) {
	run := func(cumulative bool, p, c int64) (int64, int64) {
		return codexRunTokens(agentstream.Outcome{SessionID: "tok-test", CumulativeTokens: cumulative, PromptTokens: p, CompletionTokens: c})
	}
	if p, c := run(false, 400, 80); p != 400 || c != 80 {
		t.Errorf("first run = %d, %d", p, c)
	}
	if p, c := run(true, 500, 100); p != 100 || c != 20 {
		t.Errorf("resumed run = %d, %d, want only the new tokens", p, c)
	}
	if p, c := codexRunTokens(agentstream.Outcome{SessionID: "unknown", CumulativeTokens: true, PromptTokens: 9, CompletionTokens: 9}); p != 0 || c != 0 {
		t.Errorf("resumed run without a starting point = %d, %d, want 0, 0", p, c)
	}
}
