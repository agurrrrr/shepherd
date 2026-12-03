package agentstream

import (
	"encoding/json"
	"strings"
)

// Antigravity collects the output of `agy --output-format stream-json` (checked
// with agy 1.5.23, documented at https://antigravity.google/docs/cli/headless):
//
//	{"event":"init","conversation_id":"..."}
//	{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE|DONE|ERROR","step_type":"agent_response","text_delta":"..."}}
//	{"event":"step_update","step_update":{"step_type":"tool","tool_info":{"name":"run_command","parameters":{...}}}}
//	{"event":"result","result":{"status":"SUCCESS","response":"...","error":"..."}}
//
// result.usage covers the whole conversation, so the tokens of this run are the
// sum of the per-step usage instead.
type Antigravity struct {
	out Outcome

	stepIndex int
	step      strings.Builder // text of the agent_response step in progress
	answer    string          // last non-empty agent_response step
	response  string          // result.response, used when no step had text
}

// NewAntigravity returns a Collector for one agy run.
func NewAntigravity() *Antigravity { return &Antigravity{stepIndex: -1} }

type agyStep struct {
	ConversationID string `json:"conversation_id"`
	StepIndex      int    `json:"step_index"`
	State          string `json:"state"`
	StepType       string `json:"step_type"`
	ToolName       string `json:"tool_name"`
	TextDelta      string `json:"text_delta"`
	Usage          *struct {
		InputTokens  int64 `json:"input_tokens"`
		OutputTokens int64 `json:"output_tokens"`
	} `json:"usage"`
	ToolInfo *struct {
		Name       string                 `json:"name"`
		Parameters map[string]interface{} `json:"parameters"`
		Error      *struct {
			Message string `json:"message"`
		} `json:"error"`
	} `json:"tool_info"`
}

// Feed parses one stdout line.
func (a *Antigravity) Feed(line string) []Event {
	if !strings.HasPrefix(line, "{") {
		return nil
	}
	var ev struct {
		Event          string   `json:"event"`
		ConversationID string   `json:"conversation_id"`
		Step           *agyStep `json:"step_update"`
		Result         *struct {
			ConversationID string `json:"conversation_id"`
			Status         string `json:"status"`
			Response       string `json:"response"`
			Error          string `json:"error"`
		} `json:"result"`
	}
	if json.Unmarshal([]byte(line), &ev) != nil {
		return nil
	}

	switch ev.Event {
	case "init":
		a.out.SessionID = ev.ConversationID
	case "step_update":
		if ev.Step != nil {
			return a.feedStep(ev.Step)
		}
	case "result":
		if ev.Result == nil {
			return nil
		}
		a.out.Finished = true
		a.response = ev.Result.Response
		if ev.Result.Status == "SUCCESS" {
			a.out.Failed, a.out.Error = false, ""
			return nil
		}
		a.out.Failed = true
		a.out.Error = cleanError(ev.Result.Error)
		if a.out.Error == "" {
			a.out.Error = "agy ended with status " + ev.Result.Status
		}
		return []Event{{Type: "error", Message: a.out.Error}}
	}
	return nil
}

func (a *Antigravity) feedStep(s *agyStep) []Event {
	if s.Usage != nil && s.State != "ACTIVE" {
		a.out.PromptTokens += s.Usage.InputTokens
		a.out.CompletionTokens += s.Usage.OutputTokens
	}

	switch s.StepType {
	case "agent_response":
		if s.TextDelta == "" {
			return nil
		}
		if s.StepIndex != a.stepIndex {
			a.stepIndex = s.StepIndex
			a.step.Reset()
		}
		a.step.WriteString(s.TextDelta)
		if t := strings.TrimSpace(a.step.String()); t != "" {
			a.answer = t
		}
		return []Event{{Type: "text", Data: s.TextDelta}}
	case "tool":
		return a.feedTool(s)
	}
	return nil
}

func (a *Antigravity) feedTool(s *agyStep) []Event {
	name := s.ToolName
	var params map[string]interface{}
	if s.ToolInfo != nil {
		params = s.ToolInfo.Parameters
		if name == "" {
			name = s.ToolInfo.Name
		}
	}
	switch s.State {
	case "ACTIVE":
		label := name
		if d := agyToolDetail(params); d != "" {
			label += " → " + d
		}
		return []Event{{Type: "tool", Data: label}}
	case "ERROR":
		msg := "failed"
		if s.ToolInfo != nil && s.ToolInfo.Error != nil && s.ToolInfo.Error.Message != "" {
			msg = oneLine(s.ToolInfo.Error.Message)
		}
		return []Event{{Type: "tool", Data: name + " → ❌ " + msg}}
	case "DONE":
		switch name {
		case "write_file", "edit_file", "write_to_file", "replace_file_content", "multi_replace_file_content":
			path := agyString(params, "Path")
			if path == "" {
				path = agyString(params, "TargetFile")
			}
			a.out.FilesModified = appendUnique(a.out.FilesModified, path)
		}
	}
	return nil
}

// agyToolDetail picks the argument that says most about a tool call.
func agyToolDetail(params map[string]interface{}) string {
	if server := agyString(params, "ServerName"); server != "" {
		return server + "." + agyString(params, "ToolName")
	}
	for _, key := range []string{"CommandLine", "Path", "TargetFile", "query", "Url"} {
		if v := agyString(params, key); v != "" {
			return oneLine(v)
		}
	}
	return ""
}

func agyString(params map[string]interface{}, key string) string {
	s, _ := params[key].(string)
	return s
}

// Outcome returns the state of the run so far.
func (a *Antigravity) Outcome() Outcome {
	out := a.out
	out.Result = a.answer
	if out.Result == "" {
		out.Result = strings.TrimSpace(a.response)
	}
	return out
}
