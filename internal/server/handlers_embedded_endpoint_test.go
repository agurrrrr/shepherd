package server

import (
	"encoding/json"
	"testing"

	"github.com/agurrrrr/shepherd/internal/config"
)

// TestEmbeddedEndpointFromJSON_ReasoningControls: the Web UI save body
// (snake_case keys) must reach the stored endpoint, or saving the edit form
// silently resets the issue #347 settings.
func TestEmbeddedEndpointFromJSON_ReasoningControls(t *testing.T) {
	raw := `{"id":"strata","base_url":"http://127.0.0.1:8084/v1","model":"m","enabled":true,
		"context_tokens":100000,"reasoning_budget_tokens":6144,"handoff_no_thinking":true}`
	var body config.EmbeddedEndpointJSON
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatal(err)
	}
	ep := embeddedEndpointFromJSON(body)
	if ep.ReasoningBudgetTokens != 6144 || !ep.HandoffNoThinking {
		t.Fatalf("fields dropped: %+v", ep)
	}

	var plain config.EmbeddedEndpointJSON
	if err := json.Unmarshal([]byte(`{"id":"plain","base_url":"x","model":"m"}`), &plain); err != nil {
		t.Fatal(err)
	}
	if ep := embeddedEndpointFromJSON(plain); ep.ReasoningBudgetTokens != 0 || ep.HandoffNoThinking {
		t.Fatalf("defaults must be off: %+v", ep)
	}
}

// TestEmbeddedEndpointFromJSON_CopilotAuth ensures the Web UI save body keeps
// the Copilot auth mode and GitHub token.
func TestEmbeddedEndpointFromJSON_CopilotAuth(t *testing.T) {
	raw := `{"id":"cp","base_url":"https://api.githubcopilot.com/chat/completions",
		"model":"gpt-4o","auth":"copilot","github_token":"ghu_test"}`
	var body config.EmbeddedEndpointJSON
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatal(err)
	}
	ep := embeddedEndpointFromJSON(body)
	if ep.Auth != config.EmbeddedAuthCopilot || ep.GitHubToken != "ghu_test" {
		t.Fatalf("auth fields dropped: %+v", ep)
	}
}

// TestEmbeddedEndpointFromJSON_Penalties ensures the Web UI save body keeps
// explicit zero penalties and omits repetition when it is null/absent.
func TestEmbeddedEndpointFromJSON_Penalties(t *testing.T) {
	raw := `{"id":"nemochonk","base_url":"http://127.0.0.1:122/v1","model":"m","enabled":true,
		"frequency_penalty":0,"presence_penalty":0,"repetition_penalty":1.0}`
	var body config.EmbeddedEndpointJSON
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatal(err)
	}
	ep := embeddedEndpointFromJSON(body)
	if ep.FrequencyPenalty == nil || *ep.FrequencyPenalty != 0 ||
		ep.PresencePenalty == nil || *ep.PresencePenalty != 0 ||
		ep.RepetitionPenalty == nil || *ep.RepetitionPenalty != 1.0 {
		t.Fatalf("penalty fields dropped: %+v", ep)
	}

	var plain config.EmbeddedEndpointJSON
	if err := json.Unmarshal([]byte(`{"id":"plain","base_url":"x","model":"m"}`), &plain); err != nil {
		t.Fatal(err)
	}
	if ep := embeddedEndpointFromJSON(plain); ep.FrequencyPenalty != nil || ep.PresencePenalty != nil || ep.RepetitionPenalty != nil {
		t.Fatalf("absent penalties must stay nil: %+v", ep)
	}
}
