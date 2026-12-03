package apiclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/agurrrrr/shepherd/internal/config"
)

// Client communicates with the Shepherd daemon REST API.
type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

// New creates a new API client using config values.
func New() *Client {
	host := config.GetString("server_host")
	port := config.GetInt("server_port")
	// For TUI client connecting locally, use localhost instead of 0.0.0.0
	if host == "0.0.0.0" {
		host = "127.0.0.1"
	}
	return &Client{
		baseURL: fmt.Sprintf("http://%s:%d", host, port),
		http:    &http.Client{Timeout: 30 * time.Second},
	}
}

// --- Response types ---

type SheepInfo struct {
	Name     string `json:"name"`
	Status   string `json:"status"`
	Provider string `json:"provider"`
	Project  string `json:"project,omitempty"`
}

type StatusInfo struct {
	Sheep struct {
		Total   int `json:"total"`
		Working int `json:"working"`
		Idle    int `json:"idle"`
		Error   int `json:"error"`
	} `json:"sheep"`
	Projects   int `json:"projects"`
	SSEClients int `json:"sse_clients"`
	Tasks      struct {
		Pending   int `json:"pending"`
		Running   int `json:"running"`
		Completed int `json:"completed"`
		Failed    int `json:"failed"`
	} `json:"tasks"`
}

type SSEEvent struct {
	Type string
	Data json.RawMessage
}

// --- Auth ---

// SetToken sets the access token for API requests.
func (c *Client) SetToken(token string) {
	c.token = token
}

// --- API methods ---

// PostCommand (natural-language routing via POST /api/command) was removed in
// issue #598: dashboard instructions now go to the shepherd console endpoint
// POST /api/shepherd/tasks, and the manager agent decides what to do. apiclient
// has no dashboard-style callers, so the old CreateTask wrapper (which shared
// the CommandResult shape) left with it.

// RunEmbedded runs the embedded coding agent in projectPath through the
// daemon's dedicated /api/embedded/run endpoint. Output is delivered to
// onEvent as SSE events ("output", "done", "error"). It returns when the
// stream ends or ctx is cancelled. This is the thin-client path that bypasses
// project/sheep/queue orchestration.
func (c *Client) RunEmbedded(ctx context.Context, projectPath, prompt, model string, onEvent func(eventType string, data json.RawMessage)) error {
	body, _ := json.Marshal(map[string]string{
		"project_path": projectPath,
		"prompt":       prompt,
		"model":        model,
	})

	req, err := http.NewRequestWithContext(ctx, "POST", c.baseURL+"/api/embedded/run", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	// No client timeout: an agent run can be long-lived. Cancellation is
	// handled through ctx (Ctrl+C in the CLI).
	streamClient := &http.Client{}
	resp, err := streamClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("embedded run failed (status %d): %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	// SSE frames can carry long single lines (streamed markdown), so allow up
	// to 1 MB per line instead of bufio.Scanner's 64 KB default.
	if err := parseSSEStream(resp.Body, onEvent); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

// parseSSEStream reads an SSE body and invokes onEvent per complete frame.
// It understands the "event: <type>" / "data: <payload>" framing emitted by
// the daemon. Comment and blank lines are ignored.
func parseSSEStream(r io.Reader, onEvent func(eventType string, data json.RawMessage)) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	var eventType string
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			eventType = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			data := strings.TrimPrefix(line, "data: ")
			if eventType != "" && onEvent != nil {
				onEvent(eventType, json.RawMessage(data))
			}
			eventType = ""
		}
	}
	return scanner.Err()
}

// --- SSE ---

// --- HTTP helpers ---

// --- Task revert ---

// RevertFile is one path a revert would change.
type RevertFile struct {
	Path      string `json:"path"`
	OldPath   string `json:"old_path,omitempty"`
	Status    string `json:"status"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Binary    bool   `json:"binary"`
}

// RevertResult is the response of /api/tasks/:id/revert and its undo.
type RevertResult struct {
	Changed   bool         `json:"changed"`
	Files     []RevertFile `json:"files"`
	Conflicts []string     `json:"conflicts"`
}

// RevertError is a structured revert failure. Conflicts holds the paths that
// blocked the 3-way merge.
type RevertError struct {
	StatusCode int
	Message    string
	Conflicts  []string
}

func (e *RevertError) Error() string { return e.Message }

// RevertTask asks the daemon to revert a task. When dryRun is true nothing in
// the working tree changes.
func (c *Client) RevertTask(id int, dryRun bool) (*RevertResult, error) {
	body, _ := json.Marshal(map[string]bool{"dry_run": dryRun})
	return c.postRevert(fmt.Sprintf("/api/tasks/%d/revert", id), body)
}

// UndoRevertTask asks the daemon to undo a previous revert.
func (c *Client) UndoRevertTask(id int) (*RevertResult, error) {
	return c.postRevert(fmt.Sprintf("/api/tasks/%d/revert/undo", id), []byte("{}"))
}

func (c *Client) postRevert(path string, body []byte) (*RevertResult, error) {
	req, err := http.NewRequest("POST", c.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var envelope struct {
		Success   bool         `json:"success"`
		Data      RevertResult `json:"data"`
		Message   string       `json:"message"`
		Conflicts []string     `json:"conflicts"`
	}
	if err := json.Unmarshal(respBody, &envelope); err != nil {
		if resp.StatusCode >= 400 {
			return nil, &RevertError{StatusCode: resp.StatusCode, Message: strings.TrimSpace(string(respBody))}
		}
		return nil, fmt.Errorf("decode revert response: %w", err)
	}

	if resp.StatusCode >= 400 || !envelope.Success {
		msg := envelope.Message
		if msg == "" {
			msg = fmt.Sprintf("revert failed (status %d)", resp.StatusCode)
		}
		return nil, &RevertError{
			StatusCode: resp.StatusCode,
			Message:    msg,
			Conflicts:  envelope.Conflicts,
		}
	}
	result := envelope.Data
	if result.Files == nil {
		result.Files = []RevertFile{}
	}
	if result.Conflicts == nil {
		result.Conflicts = []string{}
	}
	return &result, nil
}
