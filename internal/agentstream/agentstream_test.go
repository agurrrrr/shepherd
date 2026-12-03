package agentstream

import (
	"reflect"
	"strings"
	"testing"
)

func feed(c Collector, lines string) (events []Event) {
	for _, l := range strings.Split(strings.TrimSpace(lines), "\n") {
		events = append(events, c.Feed(l)...)
	}
	return events
}

func labels(events []Event) (out []string) {
	for _, e := range events {
		out = append(out, e.Type+":"+strings.TrimSpace(e.Data+e.Message))
	}
	return out
}

// Captured from codex-cli 0.173.0.
const codexRun = `
WARNING: not json
{"type":"thread.started","thread_id":"t-1"}
{"type":"turn.started"}
{"type":"error","message":"Reconnecting... 1/5 (unexpected status 500)"}
{"type":"item.completed","item":{"id":"item_0","type":"reasoning","text":"**Thinking** about it"}}
{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"I will look first."}}
{"type":"item.started","item":{"id":"item_2","type":"command_execution","command":"/usr/bin/bash -lc 'echo hello; exit 3'","aggregated_output":"","exit_code":null,"status":"in_progress"}}
{"type":"item.completed","item":{"id":"item_2","type":"command_execution","command":"/usr/bin/bash -lc 'echo hello; exit 3'","aggregated_output":"hello\n","exit_code":3,"status":"failed"}}
{"type":"item.completed","item":{"id":"item_3","type":"file_change","changes":[{"path":"/r/a.txt","kind":"add"}],"status":"completed"}}
{"type":"item.completed","item":{"id":"item_5","type":"agent_message","text":"Done. Final."}}
{"type":"turn.completed","usage":{"input_tokens":400,"cached_input_tokens":160,"output_tokens":80,"reasoning_output_tokens":20}}`

func TestCodexRun(t *testing.T) {
	c := NewCodex(false)
	got := labels(feed(c, codexRun))
	want := []string{
		"thought:**Thinking** about it",
		"text:I will look first.",
		"tool:Bash → echo hello; exit 3",
		"tool:Edit → /r/a.txt",
		"text:Done. Final.",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("events = %q, want %q", got, want)
	}
	out := c.Outcome()
	if !reflect.DeepEqual(out, Outcome{
		SessionID: "t-1", Result: "Done. Final.", FilesModified: []string{"/r/a.txt"},
		PromptTokens: 400, CompletionTokens: 80, Finished: true,
	}) {
		t.Errorf("outcome = %+v", out)
	}
}

// The ids in an OpenAI error can contain "429", which the queue would read as a
// rate limit and retry forever.
func TestCodexFailureDropsRequestIDs(t *testing.T) {
	c := NewCodex(false)
	feed(c, `{"type":"turn.failed","error":{"message":"unexpected status 401 Unauthorized: Missing bearer, url: https://api.openai.com/v1/responses, cf-ray: 429a-ICN, request id: req_429"}}`)
	out := c.Outcome()
	if !out.Failed || strings.Contains(out.Error, "429") || !strings.Contains(out.Error, "401 Unauthorized") {
		t.Errorf("outcome = %+v", out)
	}
}

// Captured from agy 1.5.23.
const agyRun = `
{"event":"init","conversation_id":"c-1","init":{"cwd":"/r","permission_mode":"always-proceed"}}
{"event":"step_update","step_update":{"conversation_id":"c-1","step_index":0,"state":"DONE","step_type":"user_input"}}
{"event":"step_update","step_update":{"conversation_id":"c-1","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"Let me look. \n","usage":{"input_tokens":100,"output_tokens":20}}}
{"event":"step_update","step_update":{"conversation_id":"c-1","step_index":2,"state":"ACTIVE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"echo hi"}}}}
{"event":"step_update","step_update":{"conversation_id":"c-1","step_index":2,"state":"ERROR","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"echo hi"},"error":{"type":"TOOL_ERROR","message":"invalid\narguments"}}}}
{"event":"step_update","step_update":{"conversation_id":"c-1","step_index":3,"state":"DONE","step_type":"tool","tool_name":"write_file","tool_info":{"name":"write_file","parameters":{"Path":"/r/g.txt"}}}}
{"event":"step_update","step_update":{"conversation_id":"c-1","step_index":5,"state":"ACTIVE","step_type":"agent_response","text_delta":"All "}}
{"event":"step_update","step_update":{"conversation_id":"c-1","step_index":5,"state":"DONE","step_type":"agent_response","text_delta":"done.\n","usage":{"input_tokens":100,"output_tokens":20}}}
{"event":"result","result":{"conversation_id":"c-1","status":"SUCCESS","response":"Let me look. \nAll done.\n","usage":{"input_tokens":900,"output_tokens":90}}}`

func TestAntigravityRun(t *testing.T) {
	a := NewAntigravity()
	got := labels(feed(a, agyRun))
	want := []string{
		"text:Let me look.",
		"tool:run_command → echo hi",
		"tool:run_command → ❌ invalid arguments",
		"text:All",
		"text:done.",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("events = %q, want %q", got, want)
	}
	out := a.Outcome()
	// Tokens are the sum of the steps: result.usage covers the whole conversation.
	if !reflect.DeepEqual(out, Outcome{
		SessionID: "c-1", Result: "All done.", FilesModified: []string{"/r/g.txt"},
		PromptTokens: 200, CompletionTokens: 40, Finished: true,
	}) {
		t.Errorf("outcome = %+v", out)
	}
}

func TestAntigravityFailure(t *testing.T) {
	a := NewAntigravity()
	feed(a, `{"event":"result","result":{"status":"ERROR","error":"boom"}}`)
	if out := a.Outcome(); !out.Failed || out.Error != "boom" {
		t.Errorf("outcome = %+v", out)
	}
}
