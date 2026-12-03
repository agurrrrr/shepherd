package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
)

const (
	MCPVersion = "2024-11-05"
	ServerName = "shepherd"
	ServerVer  = "0.1.0"
)

// JSON-RPC 2.0 structures
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      interface{}     `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      interface{}     `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type RPCError struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    interface{} `json:"data,omitempty"`
}

// MCP Protocol structures
type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type InitializeResult struct {
	ProtocolVersion string       `json:"protocolVersion"`
	ServerInfo      ServerInfo   `json:"serverInfo"`
	Capabilities    Capabilities `json:"capabilities"`
}

type Capabilities struct {
	Tools *ToolsCapability `json:"tools,omitempty"`
}

type ToolsCapability struct {
	ListChanged bool `json:"listChanged,omitempty"`
}

type Tool struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	InputSchema InputSchema `json:"inputSchema"`
}

type InputSchema struct {
	Type       string              `json:"type"`
	Properties map[string]Property `json:"properties,omitempty"`
	Required   []string            `json:"required,omitempty"`
}

type Property struct {
	Type        string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Enum        []string `json:"enum,omitempty"` // #7797: mode/status/type 환각 감소
	// Items is the raw JSON Schema of array elements. External MCP servers
	// send it for array parameters; OpenAI-style validators (GitHub Copilot)
	// reject an array schema without items.
	Items json.RawMessage `json:"items,omitempty"`
}

// UnmarshalJSON decodes a property schema from an external MCP server
// leniently. Real servers send JSON Schema forms that a plain struct decode
// rejects: "type": ["string","null"] (Python Optional fields), a type only
// inside anyOf/oneOf, or a non-string enum. A decode error here used to fail
// the whole tools/list, so the server was silently dropped from the session.
func (p *Property) UnmarshalJSON(data []byte) error {
	var raw struct {
		Type        json.RawMessage   `json:"type"`
		Description string            `json:"description"`
		Enum        []json.RawMessage `json:"enum"`
		Items       json.RawMessage   `json:"items"`
		AnyOf       []json.RawMessage `json:"anyOf"`
		OneOf       []json.RawMessage `json:"oneOf"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*p = Property{Description: raw.Description, Items: raw.Items}
	p.Type = schemaTypeName(raw.Type)
	if p.Type == "" {
		for _, alt := range append(raw.AnyOf, raw.OneOf...) {
			var sub struct {
				Type  json.RawMessage `json:"type"`
				Items json.RawMessage `json:"items"`
			}
			if json.Unmarshal(alt, &sub) != nil {
				continue
			}
			if t := schemaTypeName(sub.Type); t != "" && t != "null" {
				p.Type = t
				if p.Items == nil {
					p.Items = sub.Items
				}
				break
			}
		}
	}
	// Keep enum only when every value is a string; Enum is []string.
	for _, e := range raw.Enum {
		var s string
		if json.Unmarshal(e, &s) != nil {
			p.Enum = nil
			break
		}
		p.Enum = append(p.Enum, s)
	}
	return nil
}

// schemaTypeName returns the first non-"null" JSON Schema type from a "type"
// value that is either a string or an array of strings.
func schemaTypeName(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var list []string
	if json.Unmarshal(raw, &list) == nil {
		for _, t := range list {
			if t != "null" {
				return t
			}
		}
	}
	return ""
}

type ToolsListResult struct {
	Tools []Tool `json:"tools"`
}

type CallToolParams struct {
	Name string `json:"name"`
	// Arguments must always be emitted, even when empty: many external MCP
	// servers validate `arguments` with a strict object schema (zod, pydantic)
	// and reject a missing field as `undefined` (task #6211, mobile-mcp). With
	// `omitempty` an empty/no-arg tool call dropped the field entirely and the
	// server returned -32602. CallTool guarantees a non-nil map so this marshals
	// as `{}` rather than `null`.
	Arguments map[string]interface{} `json:"arguments"`
}

type CallToolResult struct {
	Content []ContentBlock `json:"content"`
	// StructuredContent carries a tool's typed result when it declares an
	// outputSchema. Servers built on the official MCP SDKs (e.g. nagar-mcp) put
	// the payload here and leave Content empty, only SHOULD-duplicating it into a
	// text block. The client must read it as a fallback or such results look empty
	// (task #6350).
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
	IsError           bool            `json:"isError,omitempty"`
}

type ContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	// Data / MIMEType carry an image content block (type=="image"), e.g. a
	// screenshot from mobile_take_screenshot or a browser screenshot. Data is
	// the base64-encoded image bytes. Without these fields the image was
	// unmarshaled into a Type-only block and silently dropped, so a vision model
	// saw nothing when a tool returned a picture (task #6684).
	Data     string `json:"data,omitempty"`
	MIMEType string `json:"mimeType,omitempty"`
}

// Server represents the MCP server
type Server struct {
	reader  *bufio.Reader
	writer  io.Writer
	tools   map[string]ToolHandler
	minimal bool
}

// ToolHandler is a function that handles a tool call
type ToolHandler func(args map[string]interface{}) (string, error)

// NewServer creates a daemon-side MCP server with all handlers registered
// in-process. Browser sessions are kept in this process's memory, so this
// constructor must only be used by the long-running shepherd daemon.
//
// If minimal is true, browser tools are not registered.
func NewServer(minimal bool) *Server {
	s := &Server{
		reader:  bufio.NewReader(os.Stdin),
		writer:  os.Stdout,
		tools:   make(map[string]ToolHandler),
		minimal: minimal,
	}
	s.registerTools()
	return s
}

// NewClient creates an MCP server intended to run as a stateless child of
// `claude` / Grok / another MCP host. Read-oriented core tools (task_*,
// get_*, skill_load, wiki_read_*, issue_list/get) run in-process.
//
// Tools that must not open ~/.shepherd for write from a short-lived or
// sandboxed process forward over HTTP to the running shepherd daemon:
//   - browser_*  — chrome sessions live in daemon memory
//   - wiki_create / wiki_edit, issue_upsert / issue_execute — SQLite owner is
//     the daemon (sandbox cannot write ~/.shepherd; task #7864 / #7865)
//
// If minimal is true, browser tools are not registered (the OpenCode/CLI
// minimal contract is unchanged). DB-write forwarders are always registered.
func NewClient(minimal bool) *Server {
	s := &Server{
		reader:  bufio.NewReader(os.Stdin),
		writer:  os.Stdout,
		tools:   make(map[string]ToolHandler),
		minimal: minimal,
	}
	s.registerCoreTools()
	// Override write handlers installed by registerCoreTools so the client
	// never mutates shepherd.db itself.
	s.registerDBWriteForwarders()
	if !minimal {
		s.registerBrowserForwarders()
	}
	return s
}

// ExecuteTool runs a registered tool by name. Used by the daemon's
// /api/_internal/mcp/call proxy endpoint to dispatch forwarded calls.
func (s *Server) ExecuteTool(name string, args map[string]interface{}) (result string, err error) {
	handler, ok := s.tools[name]
	if !ok {
		return "", fmt.Errorf("unknown tool: %s", name)
	}
	// Recover from panics in tool handlers so a single bad handler cannot
	// crash the entire shepherd process. Without this, a nil-pointer or
	// index-out-of-range in any handler propagates through the goroutine in
	// dispatchTool and kills the daemon (task #6887/#6888).
	defer func() {
		if r := recover(); r != nil {
			result = ""
			err = fmt.Errorf("tool %s panicked: %v", name, r)
		}
	}()
	return handler(args)
}

// Run starts the MCP server
func (s *Server) Run() error {
	for {
		line, err := s.reader.ReadBytes('\n')
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return fmt.Errorf("읽기 실패: %w", err)
		}

		var req Request
		if err := json.Unmarshal(line, &req); err != nil {
			s.sendError(nil, -32700, "Parse error", nil)
			continue
		}

		s.handleRequest(&req)
	}
}

func (s *Server) handleRequest(req *Request) {
	// A message without an id is a notification, and JSON-RPC forbids answering
	// one. Strict clients (agy) drop the server's tools when they get an error
	// reply to notifications/initialized.
	if req.ID == nil {
		return
	}
	switch req.Method {
	case "initialize":
		s.handleInitialize(req)
	case "tools/list":
		s.handleToolsList(req)
	case "tools/call":
		s.handleToolsCall(req)
	case "ping":
		s.sendResult(req.ID, map[string]string{})
	default:
		s.sendError(req.ID, -32601, "Method not found", nil)
	}
}

func (s *Server) handleInitialize(req *Request) {
	result := InitializeResult{
		ProtocolVersion: MCPVersion,
		ServerInfo: ServerInfo{
			Name:    ServerName,
			Version: ServerVer,
		},
		Capabilities: Capabilities{
			Tools: &ToolsCapability{},
		},
	}
	s.sendResult(req.ID, result)
}

func (s *Server) handleToolsList(req *Request) {
	tools := ListCoreToolDefs()

	// 위키 도구 추가 (모든 모드에서 사용 가능)
	tools = append(tools, getWikiToolsList()...)

	// 브라우저 도구 추가 (minimal 모드에서는 제외)
	if !s.minimal {
		tools = append(tools, getBrowserToolsList()...)
	}

	s.sendResult(req.ID, ToolsListResult{Tools: tools})
}

func (s *Server) handleToolsCall(req *Request) {
	var params CallToolParams
	if err := json.Unmarshal(req.Params, &params); err != nil {
		s.sendError(req.ID, -32602, "Invalid params", nil)
		return
	}

	handler, ok := s.tools[params.Name]
	if !ok {
		s.sendToolResult(req.ID, fmt.Sprintf("Unknown tool: %s", params.Name), true)
		return
	}

	// Normalize the caller identity (#597) on a copy so the raw JSON args
	// are never mutated: drop any internal keys the host sent, then inject
	// the reserved caller key from SHEPHERD_TASK_ID (set by the worker on
	// provider children — `shepherd mcp` inherits it). The DB-write
	// forwarders read it and move it to the daemon proxy body.
	args := make(map[string]interface{}, len(params.Arguments)+1)
	for k, v := range params.Arguments {
		args[k] = v
	}
	StripInternalArgs(args)
	SetCallerTaskID(args, CallerTaskIDFromEnv())

	result, err := handler(args)
	if err != nil {
		s.sendToolResult(req.ID, err.Error(), true)
		return
	}

	s.sendToolResult(req.ID, result, false)
}

func (s *Server) sendResult(id interface{}, result interface{}) {
	rawResult, _ := json.Marshal(result)
	resp := Response{
		JSONRPC: "2.0",
		ID:      id,
		Result:  rawResult,
	}
	s.send(resp)
}

func (s *Server) sendError(id interface{}, code int, message string, data interface{}) {
	resp := Response{
		JSONRPC: "2.0",
		ID:      id,
		Error: &RPCError{
			Code:    code,
			Message: message,
			Data:    data,
		},
	}
	s.send(resp)
}

func (s *Server) sendToolResult(id interface{}, text string, isError bool) {
	result := CallToolResult{
		Content: []ContentBlock{
			{Type: "text", Text: text},
		},
		IsError: isError,
	}
	s.sendResult(id, result)
}

func (s *Server) send(resp Response) {
	data, _ := json.Marshal(resp)
	fmt.Fprintln(s.writer, string(data))
}
