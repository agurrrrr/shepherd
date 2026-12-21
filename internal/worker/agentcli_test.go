package worker

import (
	"errors"
	"strings"
	"testing"

	"github.com/agurrrrr/shepherd/internal/agentstream"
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
