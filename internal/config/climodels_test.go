package config

import (
	"reflect"
	"testing"
)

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
