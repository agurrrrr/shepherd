package config

import (
	"reflect"
	"strings"
	"testing"
)

// claudeReply is the line `claude` 2.1.355 prints for the initialize request,
// cut down to the model list.
func claudeReply(models ...string) string {
	return `{"type":"control_response","response":{"subtype":"success","request_id":"models","response":{"commands":[],"models":[` +
		strings.Join(models, ",") + `]}}}` + "\n"
}

func TestParseClaudeModels(t *testing.T) {
	all := []string{"low", "medium", "high", "xhigh", "max"}
	const allJSON = `"supportsEffort":true,"supportedEffortLevels":["low","medium","high","xhigh","max"]`

	cases := []struct {
		name string
		out  string
		want []CLIModelOption
	}{
		{
			name: "signed in",
			out: `{"type":"system","subtype":"status","response":"text"}` + "\n" + claudeReply(
				`{"value":"default","resolvedModel":"claude-opus-5-5","displayName":"Default (recommended)",`+allJSON+`}`,
				`{"value":"opus","resolvedModel":"claude-opus-5-5","displayName":"Opus",`+allJSON+`}`,
				`{"value":"claude-opus-4-6","resolvedModel":"claude-opus-4-6","displayName":"Opus 4.6","overflow":true,"supportsEffort":true,"supportedEffortLevels":["low","medium","high","max"]}`,
				`{"value":"claude-haiku-4-5-20251001","resolvedModel":"claude-haiku-4-5-20251001","displayName":"Haiku 4.5","overflow":true}`,
			),
			want: []CLIModelOption{
				{ID: "", Label: "default — Default (recommended) · claude-opus-5-5", ResolvedModel: "claude-opus-5-5", EffortLevels: all},
				{ID: "opus", Label: "opus — Opus · claude-opus-5-5", ResolvedModel: "claude-opus-5-5", EffortLevels: all},
				{ID: "claude-opus-4-6", Label: "claude-opus-4-6 — Opus 4.6", ResolvedModel: "claude-opus-4-6", EffortLevels: []string{"low", "medium", "high", "max"}},
				{ID: "claude-haiku-4-5-20251001", Label: "claude-haiku-4-5-20251001 — Haiku 4.5", ResolvedModel: "claude-haiku-4-5-20251001", EffortLevels: []string{}},
			},
		},
		{
			name: "signed out",
			out: claudeReply(
				`{"value":"default","resolvedModel":"claude-opus-5-6","displayName":"Default (recommended)",`+allJSON+`}`,
				`{"value":"claude-fable-5-2[1m]","resolvedModel":"claude-fable-5-2[1m]","displayName":"Fable",`+allJSON+`}`,
			),
			want: []CLIModelOption{
				{ID: "", Label: "default — Default (recommended) · claude-opus-5-6", ResolvedModel: "claude-opus-5-6", EffortLevels: all},
				{ID: "claude-fable-5-2[1m]", Label: "claude-fable-5-2[1m] — Fable", ResolvedModel: "claude-fable-5-2[1m]", EffortLevels: all},
			},
		},
		{name: "no models", out: claudeReply()},
		{name: "refused", out: `{"type":"control_response","response":{"subtype":"error","request_id":"models","error":"unknown request"}}`},
		{name: "not json", out: "Usage: claude [options]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseClaudeModels(tc.out); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

func TestParseCodexModels(t *testing.T) {
	got := parseCodexModels(`{"models":[
		{"slug":"b","display_name":"B","visibility":"list","priority":2},
		{"slug":"hidden","display_name":"H","visibility":"hide","priority":1},
		{"slug":"a","visibility":"list","priority":1}]}`)
	want := []CLIModelOption{{ID: "a", Label: "a"}, {ID: "b", Label: "B"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := parseCodexModels("not json"); got != nil {
		t.Errorf("bad output gave %v", got)
	}
}

func TestParseCodexModelsEffortLevels(t *testing.T) {
	got := parseCodexModels(`{"models":[
		{"slug":"with-levels","display_name":"With Levels","visibility":"list","priority":1,
		 "supported_reasoning_levels":[{"effort":"low","description":"fast"},{"effort":"high","description":"deep"}]},
		{"slug":"no-levels","display_name":"No Levels","visibility":"list","priority":2,
		 "supported_reasoning_levels":[]},
		{"slug":"old","display_name":"Old","visibility":"list","priority":3}]}`)
	want := []CLIModelOption{
		{ID: "with-levels", Label: "With Levels", EffortLevels: []string{"low", "high"}},
		{ID: "no-levels", Label: "No Levels", EffortLevels: []string{}},
		{ID: "old", Label: "Old"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestParseAntigravityModels(t *testing.T) {
	got := parseAntigravityModels("Fetching available models...\n" +
		"gemini-4-neon-high\tGemini 4 Neon (High)\n" +
		"gemini-pro-orchestrator       Orchestrator (Carbon)\n")
	want := []CLIModelOption{
		{ID: "gemini-4-neon-high", Label: "Gemini 4 Neon (High)"},
		{ID: "gemini-pro-orchestrator", Label: "Orchestrator (Carbon)"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
