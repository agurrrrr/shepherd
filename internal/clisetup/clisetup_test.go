package clisetup

import (
	"errors"
	"testing"
)

func TestLoginStates(t *testing.T) {
	failed := errors.New("exit status 1")
	first := func(state, _ string) string { return state }

	tests := []struct {
		name, got, want string
	}{
		{"claude in", first(claudeState(`{"loggedIn": true, "authMethod": "claude.ai", "email": "a@b.c"}`)), LoginIn},
		{"claude out", first(claudeState(`{"loggedIn": false, "authMethod": "none"}`)), LoginOut},
		{"claude broken", first(claudeState("command not found")), LoginUnknown},
		{"codex in", first(codexState("WARNING: x\nLogged in using ChatGPT\n", nil)), LoginIn},
		{"codex out", first(codexState("Not logged in\n", failed)), LoginOut},
		{"codex broken", first(codexState("config error", failed)), LoginUnknown},
		{"agy in", antigravityState("gemini-4\tGemini 4", nil), LoginIn},
		{"agy out", antigravityState("Error: Please sign in to view available models.", failed), LoginOut},
		{"agy no network", antigravityState("dial tcp: timeout", failed), LoginUnknown},
		{"grok in", first(grokState([]byte(`{"https://auth.x.ai::b":{"email":"a@b.c"}}`))), LoginIn},
		{"grok no file", first(grokState(nil)), LoginOut},
		{"grok empty", first(grokState([]byte(`{}`))), LoginOut},
		{"opencode v2 out", opencodeState("[]\n"), LoginOut},
		{"opencode v2 in", opencodeState(`[{"id":"openai"}]`), LoginIn},
		{"opencode v1 out", opencodeState("┌  Credentials\n│\n└  0 credentials\n"), LoginOut},
		{"opencode v1 in", opencodeState("└  1 credentials\n"), LoginIn},
		{"opencode v1 ten", opencodeState("└  10 credentials\n"), LoginIn},
		{"opencode broken", opencodeState("panic"), LoginUnknown},
		{"pi out", first(piState([]byte(`{}`))), LoginOut},
		{"pi in", first(piState([]byte(`{"xai":{}}`))), LoginIn},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s: got %q, want %q", tt.name, tt.got, tt.want)
		}
	}

	if _, account := codexState("Logged in using ChatGPT", nil); account != "ChatGPT" {
		t.Errorf("codex account = %q", account)
	}
	if _, account := piState([]byte(`{"xai":{},"anthropic":{}}`)); account != "anthropic, xai" {
		t.Errorf("pi account = %q", account)
	}
}

// Every provider needs an installer for both systems and a login method.
func TestSpecsComplete(t *testing.T) {
	for name, sp := range specs {
		if sp.unix == "" || sp.windows == "" || sp.binary == nil || sp.login == nil || len(sp.methods) == 0 {
			t.Errorf("%s: incomplete spec", name)
		}
		seen := map[string]bool{}
		for _, m := range sp.methods {
			if m.ID == "" || m.Label == "" || seen[m.ID] {
				t.Errorf("%s: bad method %+v", name, m)
			}
			seen[m.ID] = true
		}
	}
	if Known("embedded") || !Known("codex") {
		t.Error("Known is wrong")
	}
}

func TestUnknownLoginMethod(t *testing.T) {
	if _, err := StartLogin("codex", "--with-api-key"); !errors.Is(err, ErrMethod) {
		t.Errorf("err = %v, want ErrMethod", err)
	}
}

func TestVersionLine(t *testing.T) {
	if got := versionLine("WARNING: proceeding in /tmp/1.2\ncodex-cli 0.173.0\n"); got != "codex-cli 0.173.0" {
		t.Errorf("got %q", got)
	}
	if got := versionLine("exec failed"); got != "" {
		t.Errorf("got %q", got)
	}
}
