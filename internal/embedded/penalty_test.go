package embedded

import (
	"context"
	"strings"
	"testing"
)

func ptrF32(v float32) *float32 { return &v }

func TestPenaltyDefaultsPreserveLegacyBody(t *testing.T) {
	srv, bodies := multiRoundSSEServer(t, [][]string{buildSSELines(nil, "done", "stop")})
	defer srv.Close()
	if _, err := Run(context.Background(), ExecuteOptions{
		BaseURL:       srv.URL + "/chat/completions",
		Model:         "m",
		SystemPrompt:  "sys",
		UserPrompt:    "hi",
		MaxIterations: 2,
		ContextTokens: 100000,
	}); err != nil {
		t.Fatal(err)
	}
	body := (*bodies)[0]
	if !strings.Contains(body, `"frequency_penalty":0.3`) || !strings.Contains(body, `"presence_penalty":0.3`) {
		t.Fatalf("default penalties missing: %s", truncateForTest(body, 600))
	}
	if strings.Contains(body, `"repetition_penalty"`) {
		t.Fatalf("unset repetition_penalty must not be sent: %s", truncateForTest(body, 600))
	}
}

func TestPenaltyZeroOmitsFieldsAndRepetitionIsConfigurable(t *testing.T) {
	srv, bodies := multiRoundSSEServer(t, [][]string{buildSSELines(nil, "done", "stop")})
	defer srv.Close()
	if _, err := Run(context.Background(), ExecuteOptions{
		BaseURL:           srv.URL + "/chat/completions",
		Model:             "nemochonk",
		SystemPrompt:      "sys",
		UserPrompt:        "hi",
		MaxIterations:     2,
		ContextTokens:     100000,
		FrequencyPenalty:  ptrF32(0),
		PresencePenalty:   ptrF32(0),
		RepetitionPenalty: ptrF32(1.0),
	}); err != nil {
		t.Fatal(err)
	}
	body := (*bodies)[0]
	if strings.Contains(body, `"frequency_penalty"`) || strings.Contains(body, `"presence_penalty"`) {
		t.Fatalf("zero penalties must be omitted: %s", truncateForTest(body, 600))
	}
	if !strings.Contains(body, `"repetition_penalty":1`) {
		t.Fatalf("configured repetition_penalty missing: %s", truncateForTest(body, 600))
	}
}
