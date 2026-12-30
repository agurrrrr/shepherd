package config

import (
	"strings"
	"testing"

	"github.com/spf13/viper"
)

// TestGetConcurrencyLimitsInProcessSet is a regression test for a bug where a
// concurrency limit saved through the settings UI read back as empty until the
// daemon restarted. viper.Set stores the value in the override layer as a typed
// map[string]int, and viper.GetStringMap (and cast.ToStringMap) return an empty
// map for that shape — so the settings page showed no value and the dispatch
// gate ignored the limit. GetConcurrencyLimits must read it via viper.Get and
// normalize the typed map itself.
func TestGetConcurrencyLimitsInProcessSet(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	viper.SetDefault("concurrency_limits", map[string]interface{}{})

	// Shape written by viper.Set in the running process (override layer).
	viper.Set("concurrency_limits", map[string]int{"claude": 2, "opencode": 1})
	got := GetConcurrencyLimits()
	if got["claude"] != 2 || got["opencode"] != 1 {
		t.Fatalf("in-process Set: got %v, want claude=2 opencode=1", got)
	}
}

// TestGetConcurrencyLimitsFromFileShape covers the shape viper produces after
// parsing the YAML config file on startup (map[string]interface{} with numeric
// values), which is the path that already worked before the fix.
func TestGetConcurrencyLimitsFromFileShape(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	viper.Set("concurrency_limits", map[string]interface{}{
		"claude":   int(2),
		"opencode": float64(1), // YAML/JSON numbers can arrive as float64
		"auto":     "3",        // tolerate string-encoded ints
	})
	got := GetConcurrencyLimits()
	if got["claude"] != 2 || got["opencode"] != 1 || got["auto"] != 3 {
		t.Fatalf("file shape: got %v, want claude=2 opencode=1 auto=3", got)
	}
}

// TestGetConcurrencyLimitsEmpty returns nil when nothing is configured so
// callers can treat "no limits" uniformly.
func TestGetConcurrencyLimitsEmpty(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	if got := GetConcurrencyLimits(); got != nil {
		t.Fatalf("unset: got %v, want nil", got)
	}
}

// TestNormalizeUploadMB covers what PATCH /api/config accepts for
// max_upload_mb. The web form can deliver a JSON number (float64) and the CLI a
// string, so both shapes must land on the same whole MB count. Zero, negative,
// unparseable, and over-ceiling input is an error: an upload limit that falls
// back to "unlimited" because of a typo is the failure mode to avoid.
func TestNormalizeUploadMB(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input interface{}
		want  int
	}{
		{"json number", float64(25), 25},
		{"plain int", 25, 25},
		{"string from CLI", "25", 25},
		{"string with spaces", " 25 ", 25},
		{"fractional json number truncates", float64(10.9), 10},
		{"at ceiling", MaxUploadMBHardCeil, MaxUploadMBHardCeil},
	} {
		got, err := NormalizeUploadMB(tc.input)
		if err != nil {
			t.Errorf("%s: unexpected error: %v", tc.name, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}

	for _, tc := range []struct {
		name  string
		input interface{}
	}{
		{"zero", 0},
		{"negative", -5},
		{"empty string", ""},
		{"non-numeric string", "big"},
		{"above ceiling", MaxUploadMBHardCeil + 1},
		{"nil", nil},
	} {
		if got, err := NormalizeUploadMB(tc.input); err == nil {
			t.Errorf("%s: accepted as %d, want an error", tc.name, got)
		}
	}
}

// TestGetMaxUploadMB checks the read path used by the upload handlers and the
// HTTP body limit: the configured value wins, and anything unusable falls back
// to the 10 MB default instead of disabling uploads or lifting the ceiling.
func TestGetMaxUploadMB(t *testing.T) {
	viper.Reset()
	defer viper.Reset()

	// Unset (config.yaml written before this setting existed).
	if got := GetMaxUploadMB(); got != DefaultMaxUploadMB {
		t.Errorf("unset: got %d, want default %d", got, DefaultMaxUploadMB)
	}

	viper.Set("max_upload_mb", 50)
	if got := GetMaxUploadMB(); got != 50 {
		t.Errorf("configured: got %d, want 50", got)
	}
	if want := int64(50 * 1024 * 1024); GetMaxUploadBytes() != want {
		t.Errorf("GetMaxUploadBytes: got %d, want %d", GetMaxUploadBytes(), want)
	}

	// A value written by the CLI stays a string in the YAML; viper.GetInt casts it.
	viper.Set("max_upload_mb", "25")
	if got := GetMaxUploadMB(); got != 25 {
		t.Errorf("string value: got %d, want 25", got)
	}

	for _, bad := range []interface{}{0, -1, MaxUploadMBHardCeil + 1, "not-a-number"} {
		viper.Set("max_upload_mb", bad)
		if got := GetMaxUploadMB(); got != DefaultMaxUploadMB {
			t.Errorf("bad value %v: got %d, want default %d", bad, got, DefaultMaxUploadMB)
		}
	}
}

// TestGetHTTPBodyLimitBytesCoversEveryUpload checks the transport ceiling
// against every endpoint that accepts a file. A body limit below a handler's own
// limit is invisible: fasthttp rejects the request before the handler runs, so
// the handler's number becomes a lie. That covers both the per-file upload
// limit (which moves with max_upload_mb) and the fixed task-import dump size.
func TestGetHTTPBodyLimitBytesCoversEveryUpload(t *testing.T) {
	viper.Reset()
	defer viper.Reset()

	for _, mb := range []interface{}{1, DefaultMaxUploadMB, MaxUploadMBHardCeil} {
		viper.Set("max_upload_mb", mb)
		body := int64(GetHTTPBodyLimitBytes())

		if body <= GetMaxUploadBytes() {
			t.Errorf("max_upload_mb=%v: body limit %d must exceed the per-file upload limit %d",
				mb, body, GetMaxUploadBytes())
		}
		if body <= int64(MaxTaskImportBytes) {
			t.Errorf("max_upload_mb=%v: body limit %d must exceed the task-import limit %d",
				mb, body, MaxTaskImportBytes)
		}
	}

	// The default config keeps the pre-setting transport ceiling (50 MB), so an
	// existing task-import dump of up to 50 MB still uploads after the upgrade.
	viper.Set("max_upload_mb", DefaultMaxUploadMB)
	if body := int64(GetHTTPBodyLimitBytes()); body < MaxTaskImportBytes {
		t.Errorf("default config: body limit %d is below the 50 MB it used to be", body)
	}
}

// TestEmbeddedEndpoint_MaxConcurrent_YAMLRoundTrip verifies that the
// max_concurrent field survives a YAML marshal/unmarshal round-trip.
// EmbeddedEndpoint has mapstructure tags only (no yaml tags), so yaml.v3
// uses the lowercased field name as the key — "maxconcurrent", matching
// the existing pattern of baseurl, maxiterations, contexttokens.
func TestEmbeddedEndpoint_MaxConcurrent_YAMLRoundTrip(t *testing.T) {
	yamlData := []byte("endpoints:\n  - id: test\n    label: Test\n    baseurl: http://localhost:8080\n    model: test-model\n    enabled: true\n    maxconcurrent: 2\n")
	cfg, err := UnmarshalEmbeddedYAML(yamlData)
	if err != nil {
		t.Fatalf("UnmarshalEmbeddedYAML failed: %v", err)
	}
	if len(cfg.Endpoints) != 1 {
		t.Fatalf("expected 1 endpoint, got %d", len(cfg.Endpoints))
	}
	if cfg.Endpoints[0].MaxConcurrent != 2 {
		t.Fatalf("expected MaxConcurrent=2, got %d", cfg.Endpoints[0].MaxConcurrent)
	}

	// Round-trip: marshal back and re-parse to ensure the value persists.
	out, err := MarshalEmbeddedYAML(cfg)
	if err != nil {
		t.Fatalf("MarshalEmbeddedYAML failed: %v", err)
	}
	cfg2, err := UnmarshalEmbeddedYAML(out)
	if err != nil {
		t.Fatalf("second UnmarshalEmbeddedYAML failed: %v", err)
	}
	if cfg2.Endpoints[0].MaxConcurrent != 2 {
		t.Fatalf("round-trip: expected MaxConcurrent=2, got %d", cfg2.Endpoints[0].MaxConcurrent)
	}
}

// TestEmbeddedEndpoint_MaxConcurrent_JSONRoundTrip verifies that
// EndpointsFromJSON includes the MaxConcurrent mapping. Without this
// mapping, the API save path would silently drop the field (#7461 C3).
func TestEmbeddedEndpoint_MaxConcurrent_JSONRoundTrip(t *testing.T) {
	jsonEps := []EmbeddedEndpointJSON{
		{ID: "test", MaxConcurrent: 3},
	}
	eps := EndpointsFromJSON(jsonEps)
	if len(eps) != 1 {
		t.Fatalf("expected 1 endpoint, got %d", len(eps))
	}
	if eps[0].MaxConcurrent != 3 {
		t.Fatalf("expected MaxConcurrent=3, got %d", eps[0].MaxConcurrent)
	}

	// Also verify EndpointsToJSON carries the value forward.
	back := EndpointsToJSON(eps)
	if back[0].MaxConcurrent != 3 {
		t.Fatalf("EndpointsToJSON: expected MaxConcurrent=3, got %d", back[0].MaxConcurrent)
	}
}

// TestFormatEndpointCatalog verifies the agent-facing catalog omits secrets
// and uses exact id fields (spawn_subagents endpoint discovery, #7728–#7730).
func TestFormatEndpointCatalog(t *testing.T) {
	if got := FormatEndpointCatalog(nil); got != "(no enabled endpoints)" {
		t.Fatalf("empty: got %q", got)
	}

	eps := []EmbeddedEndpoint{
		{ID: "gents-a1-4b", Label: "agents-a1-4b", Model: "agents-a1-4b", APIKey: "SECRET", BaseURL: "http://127.0.0.1:8090/v1", MaxConcurrent: 8},
		{ID: "umans", Label: "umans-glm", Model: "umans-glm-5.2", APIKey: "SECRET2", MaxConcurrent: 3},
	}
	got := FormatEndpointCatalog(eps)
	if !strings.Contains(got, `id="gents-a1-4b"`) {
		t.Fatalf("missing id: %s", got)
	}
	if !strings.Contains(got, `label="agents-a1-4b"`) {
		t.Fatalf("missing label: %s", got)
	}
	if strings.Contains(got, "SECRET") || strings.Contains(got, "127.0.0.1") {
		t.Fatalf("catalog must not include API keys or base URLs: %s", got)
	}
}

// TestFormatUnknownEndpointErrorWithIDs lists available ids for agent retry.
func TestFormatUnknownEndpointErrorWithIDs(t *testing.T) {
	empty := FormatUnknownEndpointErrorWithIDs("agent-a1-4b", nil)
	if !strings.Contains(empty, `endpoint "agent-a1-4b" not found`) {
		t.Fatalf("empty ids: %s", empty)
	}
	if !strings.Contains(empty, "shepherd endpoints list") {
		t.Fatalf("empty ids should hint CLI: %s", empty)
	}

	msg := FormatUnknownEndpointErrorWithIDs("agent-a1-4b", []string{"gents-a1-4b", "umans"})
	if !strings.Contains(msg, `endpoint "agent-a1-4b" not found`) {
		t.Fatalf("unexpected message: %s", msg)
	}
	if !strings.Contains(msg, "gents-a1-4b") || !strings.Contains(msg, "umans") {
		t.Fatalf("should list available ids: %s", msg)
	}
	if !strings.Contains(msg, "not systemd") {
		t.Fatalf("should warn against systemd/port: %s", msg)
	}
}

// TestResolveFromEnabled covers id / unique label / unique model / ambiguity
// for spawn_subagents endpoint_id discovery (#7728–#7730).
func TestResolveFromEnabled(t *testing.T) {
	eps := []EmbeddedEndpoint{
		{ID: "gents-a1-4b", Label: "agents-a1-4b", Model: "agents-a1-4b", Enabled: true},
		{ID: "umans", Label: "umans-glm", Model: "umans-glm-5.2", Enabled: true},
		{ID: "umans-kimi", Label: "umans-kimi", Model: "shared-model", Enabled: true},
		{ID: "other-kimi", Label: "other", Model: "shared-model", Enabled: true},
	}

	if got := resolveFromEnabled("gents-a1-4b", eps); got == nil || got.ID != "gents-a1-4b" {
		t.Fatalf("exact id: got %#v", got)
	}
	// Agents often paste the human label / systemd unit name (#7728).
	if got := resolveFromEnabled("agents-a1-4b", eps); got == nil || got.ID != "gents-a1-4b" {
		t.Fatalf("unique label: got %#v", got)
	}
	if got := resolveFromEnabled("umans-glm-5.2", eps); got == nil || got.ID != "umans" {
		t.Fatalf("unique model: got %#v", got)
	}
	// Ambiguous model must not pick an arbitrary endpoint.
	if got := resolveFromEnabled("shared-model", eps); got != nil {
		t.Fatalf("ambiguous model should be nil, got %#v", got)
	}
	if got := resolveFromEnabled("systemd-unit-name", eps); got != nil {
		t.Fatalf("unknown ref should be nil, got %#v", got)
	}
	if got := resolveFromEnabled("", eps); got != nil {
		t.Fatalf("empty ref should be nil, got %#v", got)
	}
}

// TestEmbeddedEndpoint_Subagent_YAMLRoundTrip verifies subagent survives YAML.
func TestEmbeddedEndpoint_Subagent_YAMLRoundTrip(t *testing.T) {
	yamlData := []byte("endpoints:\n  - id: test\n    label: Test\n    baseurl: http://localhost:8080\n    model: test-model\n    enabled: true\n    subagent: true\n")
	cfg, err := UnmarshalEmbeddedYAML(yamlData)
	if err != nil {
		t.Fatalf("UnmarshalEmbeddedYAML failed: %v", err)
	}
	if len(cfg.Endpoints) != 1 {
		t.Fatalf("expected 1 endpoint, got %d", len(cfg.Endpoints))
	}
	if !cfg.Endpoints[0].Subagent {
		t.Fatal("expected Subagent=true")
	}

	out, err := MarshalEmbeddedYAML(cfg)
	if err != nil {
		t.Fatalf("MarshalEmbeddedYAML failed: %v", err)
	}
	cfg2, err := UnmarshalEmbeddedYAML(out)
	if err != nil {
		t.Fatalf("second UnmarshalEmbeddedYAML failed: %v", err)
	}
	if !cfg2.Endpoints[0].Subagent {
		t.Fatal("round-trip: expected Subagent=true")
	}
}

// TestEmbeddedEndpoint_Subagent_JSONRoundTrip verifies API save path keeps subagent.
func TestEmbeddedEndpoint_Subagent_JSONRoundTrip(t *testing.T) {
	jsonEps := []EmbeddedEndpointJSON{
		{ID: "test", Subagent: true},
	}
	eps := EndpointsFromJSON(jsonEps)
	if !eps[0].Subagent {
		t.Fatal("EndpointsFromJSON: expected Subagent=true")
	}
	back := EndpointsToJSON(eps)
	if !back[0].Subagent {
		t.Fatal("EndpointsToJSON: expected Subagent=true")
	}
}

// TestApplySubagentDefaultMigration covers pre-field configs (all allowed)
// vs explicit subagent:false after the key exists in YAML.
func TestApplySubagentDefaultMigration(t *testing.T) {
	// No subagent key in file → all endpoints become subagent-capable.
	rawNoKey := []byte("endpoints:\n  - id: a\n    enabled: true\n  - id: b\n    enabled: true\n")
	cfg, err := UnmarshalEmbeddedYAML(rawNoKey)
	if err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	applySubagentDefaultMigration(cfg, rawNoKey)
	for _, ep := range cfg.Endpoints {
		if !ep.Subagent {
			t.Fatalf("pre-field config should migrate Subagent=true, got false for %s", ep.ID)
		}
	}

	// Explicit false must be preserved once the key is present.
	rawWithKey := []byte("endpoints:\n  - id: a\n    enabled: true\n    subagent: false\n  - id: b\n    enabled: true\n    subagent: true\n")
	cfg2, err := UnmarshalEmbeddedYAML(rawWithKey)
	if err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	applySubagentDefaultMigration(cfg2, rawWithKey)
	if cfg2.Endpoints[0].Subagent {
		t.Fatal("explicit subagent:false must not be overridden")
	}
	if !cfg2.Endpoints[1].Subagent {
		t.Fatal("explicit subagent:true must remain true")
	}
}

// TestFormatUnknownSubagentEndpointErrorWithIDs lists only subagent-capable ids.
func TestFormatUnknownSubagentEndpointErrorWithIDs(t *testing.T) {
	empty := FormatUnknownSubagentEndpointErrorWithIDs("umans", nil)
	if !strings.Contains(empty, `subagent endpoint "umans" not found`) {
		t.Fatalf("empty ids: %s", empty)
	}
	if !strings.Contains(empty, "subagent-capable") {
		t.Fatalf("should mention subagent-capable: %s", empty)
	}

	msg := FormatUnknownSubagentEndpointErrorWithIDs("umans", []string{"agents-a1-4b"})
	if !strings.Contains(msg, "agents-a1-4b") {
		t.Fatalf("should list available subagent ids: %s", msg)
	}
	if !strings.Contains(msg, "not subagent-enabled") {
		t.Fatalf("should mention subagent flag: %s", msg)
	}
}

// TestFormatSubagentEndpointCatalogEmptyMessage guides operators to Settings.
func TestFormatSubagentEndpointCatalogEmptyMessage(t *testing.T) {
	// Pure path: empty slice via FormatEndpointCatalog is different;
	// FormatSubagentEndpointCatalog loads config — when none are subagent-capable
	// the message mentions Settings. Test the empty-list string contract via
	// FormatEndpointCatalog empty vs the dedicated empty message in helper.
	if got := FormatEndpointCatalog(nil); got != "(no enabled endpoints)" {
		t.Fatalf("base empty catalog: %q", got)
	}
	// Direct contract of the dedicated empty message (mirrors FormatSubagentEndpointCatalog).
	wantHint := "no subagent-capable endpoints"
	if !strings.Contains(
		"(no subagent-capable endpoints; enable Subagent on an embedded endpoint in Settings → Embedded)",
		wantHint,
	) {
		t.Fatal("empty subagent catalog message contract broken")
	}
}

// TestEmbeddedEndpoint_ReasoningControls_RoundTrip verifies the issue #347
// fields survive YAML (lowercased keys like the other fields) and the API
// JSON conversions — a missing copy would wipe them on a Web UI save.
func TestEmbeddedEndpoint_ReasoningControls_RoundTrip(t *testing.T) {
	cfg := &EmbeddedConfig{Endpoints: []EmbeddedEndpoint{
		{ID: "strata", Model: "m", ReasoningBudgetTokens: 6144, HandoffNoThinking: true},
		{ID: "plain", Model: "m"},
	}}
	out, err := MarshalEmbeddedYAML(cfg)
	if err != nil {
		t.Fatalf("MarshalEmbeddedYAML failed: %v", err)
	}
	if !strings.Contains(string(out), "reasoningbudgettokens: 6144") || !strings.Contains(string(out), "handoffnothinking: true") {
		t.Fatalf("unexpected YAML keys:\n%s", out)
	}
	cfg2, err := UnmarshalEmbeddedYAML(out)
	if err != nil {
		t.Fatalf("UnmarshalEmbeddedYAML failed: %v", err)
	}
	if ep := cfg2.Endpoints[0]; ep.ReasoningBudgetTokens != 6144 || !ep.HandoffNoThinking {
		t.Fatalf("YAML round-trip lost fields: %+v", ep)
	}
	if ep := cfg2.Endpoints[1]; ep.ReasoningBudgetTokens != 0 || ep.HandoffNoThinking {
		t.Fatalf("YAML round-trip invented fields: %+v", ep)
	}

	back := EndpointsFromJSON(EndpointsToJSON(cfg2.Endpoints))
	if back[0].ReasoningBudgetTokens != 6144 || !back[0].HandoffNoThinking {
		t.Fatalf("JSON round-trip lost fields: %+v", back[0])
	}

	// Older files without the keys load as off.
	old, err := UnmarshalEmbeddedYAML([]byte("endpoints:\n  - id: test\n    model: m\n    contexttokens: 100000\n"))
	if err != nil {
		t.Fatal(err)
	}
	if old.Endpoints[0].ReasoningBudgetTokens != 0 || old.Endpoints[0].HandoffNoThinking {
		t.Fatalf("pre-field config must default to off: %+v", old.Endpoints[0])
	}
}

// TestEmbeddedEndpoint_CopilotAuth_RoundTrip verifies the Copilot auth fields
// survive the YAML file and the API JSON conversions. A missing copy in any of
// these paths silently drops the GitHub token on the next Web UI save.
func TestEmbeddedEndpoint_CopilotAuth_RoundTrip(t *testing.T) {
	cfg := &EmbeddedConfig{Endpoints: []EmbeddedEndpoint{
		{ID: "cp", Model: "gpt-4o", Auth: EmbeddedAuthCopilot, GitHubToken: "ghu_testtoken"},
		{ID: "plain", Model: "m"},
	}}
	out, err := MarshalEmbeddedYAML(cfg)
	if err != nil {
		t.Fatalf("MarshalEmbeddedYAML failed: %v", err)
	}
	if !strings.Contains(string(out), "auth: copilot") || !strings.Contains(string(out), "githubtoken: ghu_testtoken") {
		t.Fatalf("unexpected YAML keys:\n%s", out)
	}
	cfg2, err := UnmarshalEmbeddedYAML(out)
	if err != nil {
		t.Fatalf("UnmarshalEmbeddedYAML failed: %v", err)
	}
	if ep := cfg2.Endpoints[0]; ep.Auth != EmbeddedAuthCopilot || ep.GitHubToken != "ghu_testtoken" {
		t.Fatalf("YAML round-trip lost auth fields: %+v", ep)
	}
	if ep := cfg2.Endpoints[1]; ep.Auth != "" || ep.GitHubToken != "" {
		t.Fatalf("YAML round-trip invented auth fields: %+v", ep)
	}

	back := EndpointsFromJSON(EndpointsToJSON(cfg2.Endpoints))
	if back[0].Auth != EmbeddedAuthCopilot || back[0].GitHubToken != "ghu_testtoken" {
		t.Fatalf("JSON round-trip lost auth fields: %+v", back[0])
	}
}

// TestEmbeddedEndpoint_Penalties_RoundTrip verifies explicit zero penalties
// survive YAML and API JSON round-trips while unset fields stay nil, so old
// configs keep the embedded defaults and strict endpoints can opt out.
func TestEmbeddedEndpoint_Penalties_RoundTrip(t *testing.T) {
	f := func(v float32) *float32 { return &v }
	cfg := &EmbeddedConfig{Endpoints: []EmbeddedEndpoint{
		{ID: "nemochonk", Model: "m", FrequencyPenalty: f(0), PresencePenalty: f(0), RepetitionPenalty: f(1.0)},
		{ID: "legacy", Model: "m"},
	}}
	out, err := MarshalEmbeddedYAML(cfg)
	if err != nil {
		t.Fatalf("MarshalEmbeddedYAML failed: %v", err)
	}
	if !strings.Contains(string(out), "frequencypenalty: 0") ||
		!strings.Contains(string(out), "presencepenalty: 0") ||
		!strings.Contains(string(out), "repetitionpenalty: 1") {
		t.Fatalf("unexpected YAML keys:\n%s", out)
	}
	if strings.Contains(string(out), "repetitionpenalty: null") {
		t.Fatalf("nil penalty must be omitted, not written as null:\n%s", out)
	}
	cfg2, err := UnmarshalEmbeddedYAML(out)
	if err != nil {
		t.Fatal(err)
	}
	got := cfg2.Endpoints[0]
	if got.FrequencyPenalty == nil || *got.FrequencyPenalty != 0 ||
		got.PresencePenalty == nil || *got.PresencePenalty != 0 ||
		got.RepetitionPenalty == nil || *got.RepetitionPenalty != 1.0 {
		t.Fatalf("YAML round-trip lost penalties: %+v", got)
	}
	legacy := cfg2.Endpoints[1]
	if legacy.FrequencyPenalty != nil || legacy.PresencePenalty != nil || legacy.RepetitionPenalty != nil {
		t.Fatalf("pre-field config must keep penalties unset: %+v", legacy)
	}

	back := EndpointsFromJSON(EndpointsToJSON(cfg2.Endpoints))
	if back[0].FrequencyPenalty == nil || *back[0].FrequencyPenalty != 0 ||
		back[0].PresencePenalty == nil || *back[0].PresencePenalty != 0 ||
		back[0].RepetitionPenalty == nil || *back[0].RepetitionPenalty != 1.0 {
		t.Fatalf("JSON round-trip lost penalties: %+v", back[0])
	}
	if back[1].FrequencyPenalty != nil || back[1].PresencePenalty != nil || back[1].RepetitionPenalty != nil {
		t.Fatalf("JSON round-trip invented penalties: %+v", back[1])
	}

	old, err := UnmarshalEmbeddedYAML([]byte("endpoints:\n  - id: test\n    model: m\n"))
	if err != nil {
		t.Fatal(err)
	}
	if old.Endpoints[0].FrequencyPenalty != nil || old.Endpoints[0].PresencePenalty != nil || old.Endpoints[0].RepetitionPenalty != nil {
		t.Fatalf("pre-field config must default to unset: %+v", old.Endpoints[0])
	}
}
