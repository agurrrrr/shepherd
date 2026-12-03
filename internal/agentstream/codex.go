package agentstream

import (
	"encoding/json"
	"regexp"
	"strings"
)

// Codex collects the output of `codex exec --json` (checked with codex-cli
// 0.173.0):
//
//	{"type":"thread.started","thread_id":"..."}
//	{"type":"item.completed","item":{"type":"reasoning","text":"..."}}
//	{"type":"item.started","item":{"type":"command_execution","command":"..."}}
//	{"type":"item.completed","item":{"type":"agent_message","text":"..."}}
//	{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}
//	{"type":"turn.failed","error":{"message":"..."}}
//
// Messages arrive whole, not as token deltas. A turn can hold several
// agent_message items; the last one is the final answer.
type Codex struct {
	out       Outcome
	lastError string
}

// NewCodex returns a Collector for one codex run. resumed must be true when the
// run continues an earlier thread: codex then reports token totals of the whole
// thread.
func NewCodex(resumed bool) *Codex {
	return &Codex{out: Outcome{CumulativeTokens: resumed}}
}

type codexItem struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Text     string `json:"text"`
	Message  string `json:"message"`
	Command  string `json:"command"`
	ExitCode *int   `json:"exit_code"`
	Status   string `json:"status"`
	Server   string `json:"server"`
	Tool     string `json:"tool"`
	Query    string `json:"query"`
	Changes  []struct {
		Path string `json:"path"`
		Kind string `json:"kind"`
	} `json:"changes"`
	Error json.RawMessage `json:"error"`
}

// Feed parses one stdout line.
func (c *Codex) Feed(line string) []Event {
	if !strings.HasPrefix(line, "{") {
		return nil
	}
	var ev struct {
		Type     string     `json:"type"`
		ThreadID string     `json:"thread_id"`
		Message  string     `json:"message"`
		Item     *codexItem `json:"item"`
		Usage    *struct {
			InputTokens  int64 `json:"input_tokens"`
			OutputTokens int64 `json:"output_tokens"`
		} `json:"usage"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(line), &ev) != nil {
		return nil
	}

	switch ev.Type {
	case "thread.started":
		c.out.SessionID = ev.ThreadID
	case "turn.completed":
		c.out.Finished = true
		// Codex retries on its own; an error it recovered from is not a failure.
		c.out.Failed, c.out.Error, c.lastError = false, "", ""
		if ev.Usage != nil {
			// input_tokens already includes the cached part.
			c.out.PromptTokens = ev.Usage.InputTokens
			c.out.CompletionTokens = ev.Usage.OutputTokens
		}
	case "turn.failed":
		c.out.Finished = true
		c.out.Failed = true
		c.out.Error = c.lastError
		if ev.Error != nil && ev.Error.Message != "" {
			c.out.Error = cleanError(ev.Error.Message)
		}
		return []Event{{Type: "error", Message: c.out.Error}}
	case "error":
		// Also used for "Reconnecting... 2/5", so it does not fail the run by
		// itself: turn.failed or the exit code does.
		c.lastError = cleanError(ev.Message)
		c.out.Error = c.lastError
	case "item.started":
		if ev.Item != nil {
			return c.itemStarted(ev.Item)
		}
	case "item.completed":
		if ev.Item != nil {
			return c.itemCompleted(ev.Item)
		}
	}
	return nil
}

func (c *Codex) itemStarted(it *codexItem) []Event {
	switch it.Type {
	case "command_execution":
		return []Event{{Type: "tool", Data: "Bash → " + oneLine(unwrapShell(it.Command))}}
	case "mcp_tool_call":
		return []Event{{Type: "tool", Data: it.Server + "." + it.Tool}}
	}
	return nil
}

func (c *Codex) itemCompleted(it *codexItem) []Event {
	switch it.Type {
	case "agent_message", "assistant_message":
		if strings.TrimSpace(it.Text) == "" {
			return nil
		}
		c.out.Result = strings.TrimSpace(it.Text)
		return []Event{{Type: "text", Data: strings.TrimRight(it.Text, "\n") + "\n"}}
	case "reasoning":
		if strings.TrimSpace(it.Text) == "" {
			return nil
		}
		return []Event{{Type: "thought", Data: strings.TrimSpace(it.Text) + "\n"}}
	case "file_change":
		if it.Status == "failed" {
			return []Event{{Type: "tool", Data: "Edit → failed"}}
		}
		var events []Event
		for _, ch := range it.Changes {
			c.out.FilesModified = appendUnique(c.out.FilesModified, ch.Path)
			events = append(events, Event{Type: "tool", Data: "Edit → " + ch.Path})
		}
		return events
	case "mcp_tool_call":
		if it.Status == "failed" {
			return []Event{{Type: "tool", Data: it.Server + "." + it.Tool + " → failed"}}
		}
	case "web_search":
		return []Event{{Type: "tool", Data: "WebSearch → " + oneLine(it.Query)}}
	}
	return nil
}

// shellWrapRe matches the login-shell wrapper codex puts around every command.
var shellWrapRe = regexp.MustCompile(`(?s)^\S*(?:bash|zsh|sh) -l?c (.*)$`)

func unwrapShell(cmd string) string {
	m := shellWrapRe.FindStringSubmatch(cmd)
	if m == nil {
		return cmd
	}
	inner := m[1]
	if len(inner) >= 2 && (inner[0] == '\'' || inner[0] == '"') && inner[len(inner)-1] == inner[0] {
		inner = inner[1 : len(inner)-1]
	}
	return inner
}

// Outcome returns the state of the run so far.
func (c *Codex) Outcome() Outcome { return c.out }
