package embedded

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/agurrrrr/shepherd/internal/llmslots"
)

// Endpoint represents a configured LLM endpoint (OpenAI-compatible).
type Endpoint struct {
	ID    string `mapstructure:"id"`
	Label string `mapstructure:"label"`
	// BaseURL is the full chat-completions URL (e.g.
	// "http://127.0.0.1:8080/v1/chat/completions"). It is requested verbatim,
	// so gateways that don't follow the OpenAI path layout work too; a legacy
	// value ending in "/v1" is still expanded (see ResolveChatURL).
	BaseURL string `mapstructure:"base_url"`
	APIKey  string `mapstructure:"api_key"`
	Model   string `mapstructure:"model"`
	Enabled bool   `mapstructure:"enabled"`
	// Thinking is stored in the endpoint CRUD settings but the embedded agent
	// loop does not consume it — reasoning is handled natively via the model's
	// reasoning_content field (see ChatMessage.ReasoningContent).
	Thinking      bool `mapstructure:"thinking"`
	MaxIterations int  `mapstructure:"max_iterations"`
	ContextTokens int  `mapstructure:"context_tokens"`
	// ReasoningBudgetTokens / HandoffNoThinking are opt-in server extensions
	// (Strata, llama.cpp-style chat_template_kwargs). See ExecuteOptions.
	ReasoningBudgetTokens int  `mapstructure:"reasoning_budget_tokens"`
	HandoffNoThinking     bool `mapstructure:"handoff_no_thinking"`
	// Sampling penalties. Nil frequency/presence use the defaults (0.3); an
	// explicit 0 omits the field. Nil repetition_penalty omits the field.
	FrequencyPenalty  *float32 `mapstructure:"frequency_penalty"`
	PresencePenalty   *float32 `mapstructure:"presence_penalty"`
	RepetitionPenalty *float32 `mapstructure:"repetition_penalty"`
	// Auth is "" for a static API key or AuthCopilot for GitHub Copilot.
	Auth string `mapstructure:"auth"`
	// GitHubToken is the long-lived GitHub token exchanged for Copilot API
	// tokens when Auth == AuthCopilot.
	GitHubToken string `mapstructure:"github_token"`
}

// Config holds embedded provider settings loaded from embedded.yaml.
type Config struct {
	Endpoints []Endpoint `mapstructure:"endpoints"`
}

// ChatRole is the message role in chat completions.
type ChatRole string

const (
	ChatRoleSystem    ChatRole = "system"
	ChatRoleUser      ChatRole = "user"
	ChatRoleAssistant ChatRole = "assistant"
	ChatRoleTool      ChatRole = "tool"
)

// ChatMessage represents a message in the chat history.
type ChatMessage struct {
	Role       ChatRole   `json:"role"`
	Content    string     `json:"content"`
	Name       string     `json:"name,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	// ReasoningContent holds the model's "thinking" (reasoning_content) for the
	// turn. It is surfaced to live output but never sent back to the server
	// (json:"-"), so it does not pollute the chat history.
	ReasoningContent string `json:"-"`
	// ContentParts, when non-empty, replaces the plain string Content with an
	// OpenAI multimodal content array (text + image_url parts) at marshal time.
	// Used to attach images for vision-capable models. It is never populated by
	// unmarshaling a response (json:"-"); only the marshaler consults it.
	ContentParts []ContentPart `json:"-"`
	// streamNote describes the raw stream of a turn with no visible content
	// and no tool calls (finish reason, chunk count, first/last chunk). The
	// loop adds it to "empty response loop detected" so the server's actual
	// reply is visible. It is never sent (unexported).
	streamNote string
}

// ContentPart is one element of a multimodal message content array (OpenAI
// vision format): either a text part or an image_url part.
type ContentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *ImageURL `json:"image_url,omitempty"`
}

// ImageURL carries an image as a data URL ("data:<mime>;base64,<...>") for
// vision-capable models.
type ImageURL struct {
	URL string `json:"url"`
}

// MarshalJSON renders a ChatMessage. When ContentParts is set, the "content"
// field is emitted as a multimodal array instead of the plain string Content,
// so images reach vision-capable models in OpenAI format.
func (m ChatMessage) MarshalJSON() ([]byte, error) {
	type alias ChatMessage
	if len(m.ContentParts) == 0 {
		return json.Marshal(alias(m))
	}
	raw, err := json.Marshal(alias(m))
	if err != nil {
		return nil, err
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	parts, err := json.Marshal(m.ContentParts)
	if err != nil {
		return nil, err
	}
	obj["content"] = parts
	return json.Marshal(obj)
}

// ToolCall represents a tool call from the model.
type ToolCall struct {
	ID   string           `json:"id"`
	Type string           `json:"type"`
	Func ToolCallFunction `json:"function"`
}

// ToolCallFunction is the function details in a tool call.
type ToolCallFunction struct {
	Name string `json:"name"`
	Args string `json:"arguments"`
}

// OpenAIToolDef is an OpenAI-format tool definition.
type OpenAIToolDef struct {
	Type     string         `json:"type"`
	Function OpenAIFunction `json:"function"`
}

// OpenAIFunction is the function definition within a tool.
type OpenAIFunction struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	Parameters  map[string]interface{} `json:"parameters"`
}

// ChatRequest is the request body for /chat/completions.
type ChatRequest struct {
	Model       string          `json:"model"`
	Messages    []ChatMessage   `json:"messages"`
	Tools       []OpenAIToolDef `json:"tools,omitempty"`
	ToolChoice  interface{}     `json:"tool_choice,omitempty"`
	Temperature float32         `json:"temperature,omitempty"`
	// FrequencyPenalty / PresencePenalty discourage the model from looping on
	// the same token/phrase. Local models (llama.cpp) are prone to degenerate
	// repetition when given an open-ended task ("keep testing"), spinning out
	// the same sentence until they hit max_tokens (task #6008).
	FrequencyPenalty float32 `json:"frequency_penalty,omitempty"`
	PresencePenalty  float32 `json:"presence_penalty,omitempty"`
	// RepetitionPenalty is sent only when the endpoint configured one. Nil is
	// omitted so servers that don't know the field keep a byte-identical body.
	RepetitionPenalty *float32       `json:"repetition_penalty,omitempty"`
	MaxTokens         int            `json:"max_tokens,omitempty"`
	Stream            bool           `json:"stream"`
	StreamOptions     *StreamOptions `json:"stream_options,omitempty"`
	// Ollama-specific
	Options map[string]interface{} `json:"options,omitempty"`
	// ReasoningBudgetTokens caps the thinking phase (Strata: the server closes
	// </think> at N tokens and the model continues with the answer/tool call in
	// the same request). Zero is omitted so endpoints that never opted in get a
	// byte-identical body — unknown fields may be rejected with 400 (#347).
	ReasoningBudgetTokens int `json:"reasoning_budget_tokens,omitempty"`
	// ChatTemplateKwargs is forwarded to the chat template (llama.cpp / vLLM /
	// Strata convention), e.g. {"enable_thinking": false}. Nil is omitted.
	ChatTemplateKwargs map[string]interface{} `json:"chat_template_kwargs,omitempty"`
}

// StreamOptions requests usage statistics in the final streaming chunk.
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// ChatDelta is a streaming delta from the model.
type ChatDelta struct {
	Role      string          `json:"role,omitempty"`
	Content   string          `json:"content,omitempty"`
	ToolCalls []DeltaToolCall `json:"tool_calls,omitempty"`
	// Reasoning models
	ReasoningContent string `json:"reasoning_content,omitempty"`
	// ReasoningText is GitHub Copilot's name for the same field (Claude
	// thinking). The stream parser moves it into ReasoningContent.
	ReasoningText string `json:"reasoning_text,omitempty"`
}

// DeltaToolCall is a streaming tool-call fragment. OpenAI-compatible providers
// split a single tool call across many chunks keyed by Index: only the first
// chunk carries ID/Type/Name, later chunks carry argument fragments with empty
// ID and Name. Accumulation must therefore key on Index, not ID+Name.
type DeltaToolCall struct {
	Index int              `json:"index"`
	ID    string           `json:"id"`
	Type  string           `json:"type"`
	Func  ToolCallFunction `json:"function"`
}

// ChatChoice is a choice in the response.
type ChatChoice struct {
	Index        int         `json:"index"`
	Delta        ChatDelta   `json:"delta"`
	Message      ChatMessage `json:"message"`
	FinishReason string      `json:"finish_reason,omitempty"`
}

// ChatUsage is token usage from a response.
type ChatUsage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
}

// ChatResponse is the complete response from /chat/completions.
type ChatResponse struct {
	ID      string       `json:"id"`
	Model   string       `json:"model"`
	Choices []ChatChoice `json:"choices"`
	Usage   ChatUsage    `json:"usage"`
}

// ExecuteResult is the result of an embedded execution, matching the worker
// package's ExecuteResult contract.
type ExecuteResult struct {
	Result           string
	SessionID        string
	FilesModified    []string
	PromptTokens     int64
	CompletionTokens int64
	CostUSD          float64
	Incomplete       bool
	IncompleteReason string
}

// SubagentResult is the return value of a single sub-agent execution.
// It carries the final text result and token/cost usage for parent task
// aggregation.
type SubagentResult struct {
	Content          string
	PromptTokens     int64
	CompletionTokens int64
	CostUSD          float64
}

// SubagentSpawnResult is the combined return value of executeSpawnSubagents.
// It carries the assembled tool-result string and aggregated token/cost usage
// for parent task accumulation. Using a struct from the start avoids a
// return-type mismatch between step-04 and step-05 (#7463 review: Critical #2).
type SubagentSpawnResult struct {
	Content          string
	PromptTokens     int64
	CompletionTokens int64
	CostUSD          float64
}

// SubagentSpawner is the callback that executes a single read-only sub-agent.
// The wiring layer (server.go) provides the implementation. When nil on a
// ToolRegistry, spawn_subagents is unavailable (e.g. for MAGI proposers
// and sub-agents themselves — depth 1 enforcement).
//
// onOutput is the parent's live output sink for [SUB:name] progress lines.
// The spawner should emit complete lines (ending with \n) with [SUB:name]
// prefix for each progress update.
type SubagentSpawner func(ctx context.Context, name, prompt, endpointID string, maxIterations int, onOutput func(string)) (*SubagentResult, error)

// ExecuteOptions contains options for embedded execution.
type ExecuteOptions struct {
	SheepName     string
	ProjectPath   string
	BaseURL       string // Full chat-completions URL, called verbatim (ResolveChatURL)
	APIKey        string // API key (empty allowed for local servers)
	Auth          string // "" (static API key) or AuthCopilot
	GitHubToken   string // GitHub token for AuthCopilot
	Model         string // Model name
	SystemPrompt  string
	UserPrompt    string
	Tools         []OpenAIToolDef
	OnOutput      func(output string)
	MaxIterations int
	ContextTokens int

	// ReasoningBudgetTokens, when > 0, is sent as reasoning_budget_tokens on
	// every agent-loop request, clamped to half of max_tokens so the answer and
	// tool-call arguments always keep at least the other half (#347: thinking
	// alone used the whole 12,288 output cap and the turn ended with no tool
	// call). Zero sends nothing (default; body unchanged).
	ReasoningBudgetTokens int
	// HandoffNoThinking sends chat_template_kwargs {"enable_thinking": false}
	// on the handoff summary request, so the summary cannot be eaten by
	// reasoning (#10023). Default false leaves the summary request unchanged
	// apart from ReasoningBudgetTokens.
	HandoffNoThinking bool

	// FrequencyPenalty / PresencePenalty / RepetitionPenalty configure the
	// sampling penalties sent on requests. Nil frequency/presence use the
	// package defaults (0.3); explicit 0 omits the field. Nil
	// RepetitionPenalty omits repetition_penalty; set 1.0 for a neutral value
	// or another value when the server supports it. Some engines reject
	// non-zero penalties with 400 (for example NemoChonk).
	FrequencyPenalty  *float32
	PresencePenalty   *float32
	RepetitionPenalty *float32

	// Vision marks the configured model as vision-capable. When true, read_file
	// surfaces image files (including screenshots the model captures at runtime)
	// as real images instead of a "cannot read binary" notice — independent of
	// whether the task had attached files. See loop.go's SetVision call.
	Vision bool

	// MCPDefs / MCPDispatch wire external MCP tools into the agent loop. Without
	// MCPDispatch set, the loop can only execute native tools and any MCP tool
	// call (e.g. browser_session_start) fails with "unknown tool".
	MCPDefs     []MCPToolDef
	MCPDispatch MCPDispatcher

	// InjectCh receives user prompts to inject mid-execution. Each string is
	// appended as a {role: user} message to the chat history at the next safe
	// point (after the current turn completes). Nil or closed means no injection.
	InjectCh <-chan string

	// TaskEnv carries the run's SHEPHERD_* identity variables (#25). The bash
	// tool exports them to its shell child so concurrent tasks of one project
	// can keep ports and database names apart. Empty (default) exports nothing.
	TaskEnv map[string]string

	// ShouldHandoff is consulted when the conversation no longer fits the
	// context window. Returning true means: instead of trimming old turns
	// (which degrades the model), finish this task with a handoff summary and
	// queue the remaining work as a follow-up task via EnqueueFollowUp.
	// The follow-up is queued at a higher priority than ordinary pending tasks,
	// so it runs next regardless of an existing backlog; the caller therefore
	// returns true in the normal case and only returns false as a runaway guard
	// (handoff chain already too deep). Nil (or EnqueueFollowUp nil) → always trim.
	ShouldHandoff func() bool

	// EnqueueFollowUp queues a continuation task with the given prompt.
	EnqueueFollowUp func(prompt string) error

	// Semaphore limits concurrent LLM calls to the same endpoint. When nil,
	// concurrency is unlimited. Set by the wiring layer (server.go) from
	// EmbeddedEndpoint.max_concurrent via llmslots.Global().Get().
	// The semaphore is acquired in the Client before each streaming call
	// and released after, so a parent waiting for spawn_subagents results
	// automatically releases its slot (no explicit release needed).
	Semaphore *llmslots.Semaphore

	// SubagentSpawner enables the spawn_subagents tool for this task. When
	// non-nil, Run() sets it on its internal ToolRegistry so that the tool
	// is both visible in OpenAIToolDefs and dispatchable via HasSubagentSpawner.
	// The wiring layer (server.go) provides the implementation; sub-agents
	// and MAGI proposers leave this nil (depth 1 enforcement).
	SubagentSpawner SubagentSpawner

	// TodoGateEnabled is opt-in (default false). When true, Run exposes
	// todo_write and runs a bounded turn-end nudge if pending/in_progress
	// todos remain on a content-only completion (Phase 3-2 / task #7547).
	// Existing regex false-completion guards stay active regardless.
	// Wire from config embedded_todo_gate; leave false for MAGI/sub-agents.
	TodoGateEnabled bool
}

// DefaultMaxIterations is the default maximum number of agent loop iterations.
const DefaultMaxIterations = 40

// DefaultContextTokens is the default context window size.
const DefaultContextTokens = 32768

// TestConnection checks if an endpoint is reachable. OpenAI-layout endpoints
// are probed via their /models listing; endpoints with a custom path are probed
// on the configured URL itself (see Client.HealthCheck). The API key is sent, so
// authenticated gateways don't report a false failure.
func TestConnection(ctx context.Context, ep *Endpoint) error {
	if ep.Auth == AuthCopilot && ep.GitHubToken == "" {
		return fmt.Errorf("github_token is required for copilot auth")
	}
	if err := NewClientWithAuth(ep.BaseURL, ep.APIKey, ep.Model, ep.Auth, ep.GitHubToken).HealthCheck(ctx, 5*time.Second); err != nil {
		return fmt.Errorf("connection failed: %w", err)
	}
	return nil
}
