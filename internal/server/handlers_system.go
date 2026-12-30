package server

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/daemon"
	"github.com/agurrrrr/shepherd/internal/embedded"
	"github.com/agurrrrr/shepherd/internal/i18n"
	"github.com/agurrrrr/shepherd/internal/project"
	"github.com/agurrrrr/shepherd/internal/queue"
	"github.com/agurrrrr/shepherd/internal/worker"
)

// GET /api/system/status
func (s *Server) handleSystemStatus(c *fiber.Ctx) error {
	sheepList, err := worker.List()
	if err != nil {
		return fail(c, fiber.StatusInternalServerError, err.Error())
	}

	projects, err := project.List()
	if err != nil {
		return fail(c, fiber.StatusInternalServerError, err.Error())
	}

	counts, err := queue.CountByStatus()
	if err != nil {
		return fail(c, fiber.StatusInternalServerError, err.Error())
	}

	// Count sheep by status
	working := 0
	idle := 0
	errCount := 0
	for _, sh := range sheepList {
		switch sh.Status {
		case "working":
			working++
		case "idle":
			idle++
		case "error":
			errCount++
		}
	}

	return success(c, map[string]interface{}{
		"sheep": map[string]int{
			"total":   len(sheepList),
			"working": working,
			"idle":    idle,
			"error":   errCount,
		},
		"projects": len(projects),
		"tasks": map[string]int{
			"pending":   counts[task.StatusPending],
			"running":   counts[task.StatusRunning],
			"completed": counts[task.StatusCompleted],
			"failed":    counts[task.StatusFailed],
			"stopped":   counts[task.StatusStopped],
		},
		"sse_clients": s.hub.ClientCount(),
	})
}

// GET /api/config
func (s *Server) handleGetConfig(c *fiber.Ctx) error {
	// Return safe config values only (no password hash, jwt secret)
	return success(c, map[string]interface{}{
		"language":                        config.GetString("language"),
		"default_provider":                config.GetString("default_provider"),
		"provider_enabled_claude":         config.GetBool("provider_enabled_claude"),
		"provider_enabled_opencode":       config.GetBool("provider_enabled_opencode"),
		"provider_enabled_pi":             config.GetBool("provider_enabled_pi"),
		"provider_enabled_grok":           config.GetBool("provider_enabled_grok"),
		"provider_enabled_antigravity":    config.GetBool("provider_enabled_antigravity"),
		"provider_enabled_codex":          config.GetBool("provider_enabled_codex"),
		"provider_enabled_embedded":       config.GetBool("provider_enabled_embedded"),
		"workspace_path":                  config.GetString("workspace_path"),
		"server_port":                     config.GetInt("server_port"),
		"server_host":                     config.GetString("server_host"),
		"max_sheep":                       config.GetInt("max_sheep"),
		"max_concurrent_tasks":            config.GetInt("max_concurrent_tasks"),
		"concurrency_limits":              config.GetConcurrencyLimits(),
		"auto_approve":                    config.GetBool("auto_approve"),
		"session_reuse":                   config.GetBool("session_reuse"),
		"include_task_history":            config.GetBool("include_task_history"),
		"include_mcp_guide":               config.GetBool("include_mcp_guide"),
		"include_sheep_memory":            config.GetBool("include_sheep_memory"),
		"sheep_memory_prompt":             config.GetString("sheep_memory_prompt"),
		"enable_file_browser":             config.GetBool("enable_file_browser"),
		"custom_prompt_claude":            config.GetString("custom_prompt_claude"),
		"custom_prompt_opencode":          config.GetString("custom_prompt_opencode"),
		"custom_prompt_pi":                config.GetString("custom_prompt_pi"),
		"custom_prompt_grok":              config.GetString("custom_prompt_grok"),
		"custom_prompt_antigravity":       config.GetString("custom_prompt_antigravity"),
		"custom_prompt_codex":             config.GetString("custom_prompt_codex"),
		"opencode_compact_prompt":         config.GetBool("opencode_compact_prompt"),
		"opencode_thinking_default":       config.GetBool("opencode_thinking_default"),
		"opencode_thinking_proxy_enabled": config.GetBool("opencode_thinking_proxy_enabled"),
		"opencode_thinking_proxy_port":    config.GetInt("opencode_thinking_proxy_port"),
		"opencode_thinking_proxy_target":  config.GetString("opencode_thinking_proxy_target"),
		"opencode_thinking_model":         config.GetString("opencode_thinking_model"),
		"model_claude":                    config.GetString("model_claude"),
		"effort_claude":                   config.GetString("effort_claude"),
		"model_opencode":                  config.GetString("model_opencode"),
		"effort_opencode":                 config.GetString("effort_opencode"),
		"model_pi":                        config.GetString("model_pi"),
		"model_grok":                      config.GetString("model_grok"),
		"effort_grok":                     config.GetString("effort_grok"),
		"model_antigravity":               config.GetString("model_antigravity"),
		"model_codex":                     config.GetString("model_codex"),
		"effort_codex":                    config.GetString("effort_codex"),
		"grok_path":                       config.GetString("grok_path"),
		"antigravity_path":                config.GetString("antigravity_path"),
		"codex_path":                      config.GetString("codex_path"),
		"grok_background_wait":            config.GetString("grok_background_wait"),
		"task_timeout":                    config.GetString("task_timeout"),
		"max_upload_mb":                   config.GetMaxUploadMB(),
		"bash_timeout":                    config.GetBashTimeoutSeconds(),
		"shell":                           config.GetString("shell"),
		"task_checkpoint_enabled":         config.GetBool("task_checkpoint_enabled"),
		"task_checkpoint_retention_days":  config.GetInt("task_checkpoint_retention_days"),
		"worktree_retention_days":         config.GetWorktreeRetentionDays(),
		"wiki_enabled":                    config.GetBool("wiki_enabled"),
		"wiki_auto_ingest":                config.GetBool("wiki_auto_ingest"),
		"wiki_max_context_pages":          config.GetInt("wiki_max_context_pages"),
		"wiki_max_page_content_chars":     config.GetInt("wiki_max_page_content_chars"),
		"discord_notifications_enabled":   config.GetBool("discord_notifications_enabled"),
		"discord_webhook_url":             config.GetString("discord_webhook_url"),
		"discord_notify_on_complete":      config.GetBool("discord_notify_on_complete"),
		"discord_notify_on_fail":          config.GetBool("discord_notify_on_fail"),
		"webpush_enabled":                 config.GetBool("webpush_enabled"),
		"webpush_notify_on_complete":      config.GetBool("webpush_notify_on_complete"),
		"webpush_notify_on_fail":          config.GetBool("webpush_notify_on_fail"),
		"embedded_active_id":              config.GetString("embedded_active_id"),
		"custom_prompt_embedded":          config.GetString("custom_prompt_embedded"),
		"limit_handoff_provider":          config.GetString("limit_handoff_provider"),
		"limit_handoff_model":             config.GetString("limit_handoff_model"),
	})
}

// modelOption is one entry in a provider's model selector. A provider that knows
// the effort levels of a model fills EffortLevels in its modelOptionsFor case.
type modelOption = config.CLIModelOption

// cliDefaultLabels names the empty-ID entry of the lists that
// config.CachedCLIModels serves.
var cliDefaultLabels = map[string]string{
	"claude":      "CLI default",
	"codex":       "Codex default",
	"antigravity": "Antigravity default",
}

// modelOptionsFor builds the selectable model list for a provider. The lists of
// Claude, Codex and Antigravity come from their CLIs (refreshable via
// POST /api/config/cli-models/:provider/refresh), OpenCode's
// comes from `opencode models` captured at daemon startup, Pi's from
// ~/.pi/agent/models.json, Grok's from `grok models` (refreshable via
// POST /api/config/grok-models/refresh), and embedded's from the configured
// endpoints. defaultLabel names the empty-ID entry ("use whatever this
// provider picks when no model is set"). magi has no single model — it
// deliberates over its own three-model consensus config — so it returns false.
//
// handleGetModelOptions (per-provider tabs) and the shepherd tab share this so
// the two selectors can never drift apart.
func modelOptionsFor(provider, defaultLabel string) ([]modelOption, bool) {
	switch provider {
	case "magi":
		return nil, false
	case "claude", "auto", "codex", "antigravity":
		if provider == "auto" { // folds into Claude at exec time
			provider = "claude"
		}
		opts := []modelOption{{ID: "", Label: defaultLabel}}
		models, _ := config.CachedCLIModels(provider)
		for _, m := range models {
			if m.ID == "" { // the CLI describes its own default model
				m.Label = defaultLabel
				opts[0] = m
				continue
			}
			opts = append(opts, m)
		}
		return opts, true
	case "opencode":
		opts := []modelOption{{ID: "", Label: defaultLabel}}
		for _, m := range config.ListOpenCodeModels() {
			opts = append(opts, modelOption{ID: m.ID, Label: m.Label, EffortLevels: m.EffortLevels})
		}
		return opts, true
	case "pi":
		opts := []modelOption{{ID: "", Label: defaultLabel}}
		for _, m := range config.ListPiModels() {
			opts = append(opts, modelOption{ID: m.ID, Label: m.Label})
		}
		return opts, true
	case "grok":
		opts := []modelOption{{ID: "", Label: defaultLabel, EffortLevels: config.GrokEffortLevels("")}}
		for _, m := range config.CachedGrokModels() {
			opts = append(opts, modelOption{ID: m.ID, Label: m.Label, EffortLevels: config.GrokEffortLevels(m.ID)})
		}
		return opts, true
	default: // embedded
		opts := []modelOption{{ID: "", Label: defaultLabel}}
		if cfg, err := config.LoadEmbeddedConfig(); err == nil {
			for _, ep := range cfg.Endpoints {
				if !ep.Enabled {
					continue
				}
				label := ep.Label
				if label == "" {
					label = ep.ID
				}
				if ep.Model != "" {
					label = label + " (" + ep.Model + ")"
				}
				opts = append(opts, modelOption{ID: ep.ID, Label: label})
			}
		}
		return opts, true
	}
}

// GET /api/config/model-options
// Returns selectable models for each provider. See modelOptionsFor.
func (s *Server) handleGetModelOptions(c *fiber.Ctx) error {
	claude, _ := modelOptionsFor("claude", cliDefaultLabels["claude"])
	opencode, _ := modelOptionsFor("opencode", "OpenCode config default")
	pi, _ := modelOptionsFor("pi", "Pi config default")
	grok, _ := modelOptionsFor("grok", grokDefaultLabel())
	codex, _ := modelOptionsFor("codex", cliDefaultLabels["codex"])
	antigravity, _ := modelOptionsFor("antigravity", cliDefaultLabels["antigravity"])
	_, claudeInfo := config.CachedCLIModels("claude")
	_, codexInfo := config.CachedCLIModels("codex")
	_, antigravityInfo := config.CachedCLIModels("antigravity")
	embedded, _ := modelOptionsFor("embedded", "Active endpoint")
	grokSource, grokErr, grokFetchedAt := config.GrokModelsCacheInfo()

	return success(c, map[string]interface{}{
		"claude":           claude,
		"opencode":         opencode,
		"pi":               pi,
		"grok":             grok,
		"codex":            codex,
		"antigravity":      antigravity,
		"claude_info":      claudeInfo,
		"codex_info":       codexInfo,
		"antigravity_info": antigravityInfo,
		"embedded":         embedded,
		"grok_info": map[string]interface{}{
			"source":     grokSource,
			"error":      grokErr,
			"fetched_at": grokFetchedAt,
		},
	})
}

// grokDefaultLabel is the label of the empty-ID "use grok's own default" entry.
// It names the account default model when `grok models` reported one, so the
// selector shows which model an unset model_grok actually resolves to.
func grokDefaultLabel() string {
	if m := config.CachedGrokDefaultModel(); m != "" {
		return "grok default (" + m + ")"
	}
	return "grok default"
}

// POST /api/config/grok-models/refresh
// Re-runs `grok models` and returns the fresh list. xAI ships new models on a
// rolling basis, so the Grok settings tab can pick them up without restarting
// the daemon.
func (s *Server) handleRefreshGrokModels(c *fiber.Ctx) error {
	models := config.RefreshGrokModels()
	source, errText, fetchedAt := config.GrokModelsCacheInfo()

	type option struct {
		ID           string   `json:"id"`
		Label        string   `json:"label"`
		IsDefault    bool     `json:"isDefault"`
		EffortLevels []string `json:"effort_levels,omitempty"`
	}
	out := make([]option, 0, len(models))
	for _, m := range models {
		out = append(out, option{ID: m.ID, Label: m.Label, IsDefault: m.IsDefault, EffortLevels: config.GrokEffortLevels(m.ID)})
	}

	return success(c, map[string]interface{}{
		"grok":      out,
		"source":    source,
		"error":     errText,
		"fetchedAt": fetchedAt,
	})
}

// POST /api/config/cli-models/:provider/refresh
// Asks the Claude, Codex or Antigravity CLI for its models again and returns the
// list as GET /api/config/model-options gives it.
func (s *Server) handleRefreshCLIModels(c *fiber.Ctx) error {
	provider := c.Params("provider")
	if !config.HasCLIModelList(provider) {
		return fail(c, fiber.StatusBadRequest, "unknown provider: "+provider)
	}
	if !config.IsProviderEnabled(provider) {
		return fail(c, fiber.StatusBadRequest, "provider '"+provider+"' is disabled in settings")
	}
	_, info := config.RefreshCLIModels(provider)
	models, _ := modelOptionsFor(provider, cliDefaultLabels[provider])
	return success(c, map[string]interface{}{
		"models":     models,
		"source":     info.Source,
		"error":      info.Error,
		"fetched_at": info.FetchedAt,
	})
}

// GET /api/config/system-prompt-preview?sheep=<name>
// Returns the system prompt that would be injected into task prompts,
// so the user can inspect tool lists, task-history injection, skill summaries,
// and their own custom_prompt all rendered together.
func (s *Server) handleSystemPromptPreview(c *fiber.Ctx) error {
	sheepName := c.Query("sheep", "")
	return success(c, worker.PreviewSystemPrompt(sheepName))
}

// PATCH /api/config
func (s *Server) handleUpdateConfig(c *fiber.Ctx) error {
	var body map[string]interface{}
	if err := c.BodyParser(&body); err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid request body")
	}

	// Whitelist of updatable config keys
	allowed := map[string]bool{
		"language":                        true,
		"default_provider":                true,
		"provider_enabled_claude":         true,
		"provider_enabled_opencode":       true,
		"provider_enabled_pi":             true,
		"provider_enabled_grok":           true,
		"provider_enabled_antigravity":    true,
		"provider_enabled_codex":          true,
		"provider_enabled_embedded":       true,
		"workspace_path":                  true,
		"max_sheep":                       true,
		"max_concurrent_tasks":            true,
		"concurrency_limits":              true,
		"auto_approve":                    true,
		"session_reuse":                   true,
		"include_task_history":            true,
		"include_mcp_guide":               true,
		"include_sheep_memory":            true,
		"sheep_memory_prompt":             true,
		"enable_file_browser":             true,
		"custom_prompt_claude":            true,
		"custom_prompt_opencode":          true,
		"custom_prompt_pi":                true,
		"custom_prompt_grok":              true,
		"custom_prompt_antigravity":       true,
		"custom_prompt_codex":             true,
		"opencode_compact_prompt":         true,
		"opencode_thinking_default":       true,
		"opencode_thinking_proxy_enabled": true,
		"opencode_thinking_proxy_port":    true,
		"opencode_thinking_proxy_target":  true,
		"opencode_thinking_model":         true,
		"model_claude":                    true,
		"effort_claude":                   true,
		"model_opencode":                  true,
		"effort_opencode":                 true,
		"model_pi":                        true,
		"model_grok":                      true,
		"effort_grok":                     true,
		"model_antigravity":               true,
		"model_codex":                     true,
		"effort_codex":                    true,
		"grok_path":                       true,
		"antigravity_path":                true,
		"codex_path":                      true,
		"grok_background_wait":            true,
		"task_timeout":                    true,
		"max_upload_mb":                   true,
		"bash_timeout":                    true,
		"shell":                           true,
		"task_checkpoint_enabled":         true,
		"task_checkpoint_retention_days":  true,
		"worktree_retention_days":         true,
		"wiki_enabled":                    true,
		"wiki_auto_ingest":                true,
		"wiki_max_context_pages":          true,
		"wiki_max_page_content_chars":     true,
		"discord_notifications_enabled":   true,
		"discord_webhook_url":             true,
		"discord_notify_on_complete":      true,
		"discord_notify_on_fail":          true,
		"webpush_enabled":                 true,
		"webpush_notify_on_complete":      true,
		"webpush_notify_on_fail":          true,
		"embedded_active_id":              true,
		"custom_prompt_embedded":          true,
		"limit_handoff_provider":          true,
		"limit_handoff_model":             true,
	}

	for key, value := range body {
		if !allowed[key] {
			continue
		}

		// concurrency_limits is a {group: limit} map. Normalize to a clean
		// map of positive ints so the config file doesn't accumulate zeros,
		// floats, or non-numeric junk from the client.
		if key == "concurrency_limits" {
			value = normalizeConcurrencyLimits(value)
		}

		// workspace_path is shared with the shepherd tab, so it must go through
		// the same validation there: expand "~", make it absolute, require an
		// existing directory, and store the normalized form. (#593)
		if key == "workspace_path" {
			raw, _ := value.(string)
			normalized, err := config.ValidateWorkspacePath(raw)
			if err != nil {
				return fail(c, fiber.StatusBadRequest, err.Error())
			}
			value = normalized
		}

		// limit_handoff_provider is validated and canonicalized before saving
		// (#675): trim, lowercase, "auto" folds to "claude", and unknown names
		// are rejected with 400 so a typo cannot silently disable the feature.
		if key == "limit_handoff_provider" {
			raw, _ := value.(string)
			normalized, err := config.NormalizeHandoffProvider(raw)
			if err != nil {
				return fail(c, fiber.StatusBadRequest, err.Error())
			}
			value = normalized
		}

		// limit_handoff_model is a free-form model id (endpoint ID for
		// embedded); trim only (#675).
		if key == "limit_handoff_model" {
			raw, _ := value.(string)
			value = config.NormalizeHandoffModel(raw)
		}

		// model_claude goes straight to `claude --model`. The settings list used
		// to offer a dotted id ("claude-opus-5.5") that the CLI rejects, and the
		// run was still recorded as completed with the CLI's error sentence as
		// its summary. Reject an impossible shape here so it never gets stored.
		if key == "model_claude" {
			raw, _ := value.(string)
			normalized, err := validateClaudeModel(raw)
			if err != nil {
				return fail(c, fiber.StatusBadRequest, err.Error())
			}
			value = normalized
		}

		if strings.HasPrefix(key, "effort_") {
			raw, _ := value.(string)
			normalized, err := config.NormalizeEffort(raw)
			if err != nil {
				return fail(c, fiber.StatusBadRequest, err.Error())
			}
			value = normalized
		}

		// max_upload_mb is a whole MB count with a hard ceiling. The web form
		// can send a string, and an invalid number must not silently become
		// "unlimited" — reject it with 400 instead.
		if key == "max_upload_mb" {
			mb, err := config.NormalizeUploadMB(value)
			if err != nil {
				return fail(c, fiber.StatusBadRequest, err.Error())
			}
			value = mb
		}

		// bash_timeout accepts whole seconds ("300") or a duration ("5m") and is
		// stored as normalized seconds, so the config file keeps one number format
		// no matter which the form or CLI sent. An invalid value is rejected with
		// 400 — a timeout typo must not silently mean "no timeout".
		if key == "bash_timeout" {
			secs, err := config.NormalizeBashTimeoutSeconds(value)
			if err != nil {
				return fail(c, fiber.StatusBadRequest, err.Error())
			}
			value = secs
		}

		if err := persistConfig(map[string]interface{}{key: value}); err != nil {
			return fail(c, fiber.StatusInternalServerError, "failed to save config: "+err.Error())
		}

		// Apply language change immediately
		if key == "language" {
			if lang, ok := value.(string); ok {
				i18n.Init(lang)
			}
		}
	}

	return success(c, nil)
}

// validateClaudeModel checks a Claude model setting before it is saved. An id
// the CLI itself lists is valid in any shape: on Amazon Bedrock the ids have
// dots. Every other id has to pass config.ValidateClaudeModelID.
func validateClaudeModel(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if opts, _ := modelOptionsFor("claude", ""); modelOptionHas(opts, id) {
		return id, nil
	}
	return config.ValidateClaudeModelID(id)
}

// normalizeConcurrencyLimits coerces a client-supplied {group: limit} map into
// a clean map[string]int containing only positive limits. Non-map input, blank
// keys, and zero/negative/non-numeric values are dropped (a missing or zero
// entry means "no group limit"). Returns an empty map so the stored value is
// always a map, never nil.
func normalizeConcurrencyLimits(value interface{}) map[string]int {
	out := map[string]int{}
	m, ok := value.(map[string]interface{})
	if !ok {
		return out
	}
	for k, v := range m {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		n := 0
		switch t := v.(type) {
		case float64:
			n = int(t)
		case int:
			n = t
		case int64:
			n = int(t)
		case string:
			parsed, err := strconv.Atoi(strings.TrimSpace(t))
			if err != nil {
				continue
			}
			n = parsed
		}
		if n > 0 {
			out[k] = n
		}
	}
	return out
}

// POST /api/system/restart
func (s *Server) handleRestart(c *fiber.Ctx) error {
	// Respond before restarting
	err := success(c, map[string]interface{}{"restarting": true})

	go func() {
		// Wait for response to be sent
		time.Sleep(500 * time.Millisecond)

		exe, exeErr := os.Executable()
		if exeErr != nil {
			return
		}

		// Close all SSE connections first to unblock Shutdown()
		s.hub.CloseAll()

		// Shutdown current server to release the port
		s.Shutdown()

		// Stop dispatching and end the running work before the new process
		// starts. os.Exit below skips the graceful cleanup in
		// runServeForeground, so without this the provider processes kept
		// running as orphans and their task rows stayed "running". The new
		// process could then start its recovery while this process was still
		// alive, skip those rows as "owned by a live process", and leave
		// tasks that no stop request could end (#12455).
		if s.processor != nil {
			s.processor.Stop()
		}
		worker.CancelAllRunningTasks()
		_, _ = worker.RecoverStuckSheep()
		_, _ = queue.RecoverStuckTasks()
		// The new process refuses to start while the PID file names a live
		// shepherd process, and this process is still alive for a moment.
		_ = daemon.RemovePID()

		// Small delay to ensure port is released
		time.Sleep(200 * time.Millisecond)

		// Start new process detached from current session
		child := exec.Command(exe, "serve-foreground")
		child.Stdout = nil
		child.Stderr = nil
		child.Stdin = nil
		detachProcess(child)
		if startErr := child.Start(); startErr != nil {
			// If start fails, exit anyway (user can restart manually)
			os.Exit(1)
		}

		os.Exit(0)
	}()

	return err
}

// POST /api/_internal/shutdown
//
// Graceful daemon shutdown for `shepherd stop`. Authentication mirrors the
// MCP proxy (X-MCP-Token from runtime.json + loopback-only) so the endpoint
// cannot be triggered remotely, and responds before tearing down so the CLI
// gets a clean HTTP 200 instead of a reset connection.
//
// The handler closes SSE clients (unblocks Shutdown), shuts down the HTTP
// listener, then sends os.Interrupt to its own process so runServeForeground
// runs the exact same cleanup path as a console Ctrl+C: CancelAllRunningTasks,
// stuck sheep/task recovery, PID/runtime file removal, db.Close.
func (s *Server) handleInternalShutdown(c *fiber.Ctx) error {
	if !isLoopback(c.IP()) {
		return fail(c, fiber.StatusForbidden, "internal API allowed from loopback only")
	}
	if s.mcpToken == "" {
		return fail(c, fiber.StatusServiceUnavailable, "internal shutdown not configured")
	}
	if c.Get("X-MCP-Token") != s.mcpToken {
		return fail(c, fiber.StatusUnauthorized, "invalid mcp token")
	}

	respErr := success(c, map[string]interface{}{"shutting_down": true})

	go func() {
		// Give the HTTP response time to flush before tearing down listeners.
		time.Sleep(300 * time.Millisecond)
		// Close all SSE connections first so app.Shutdown() does not block on
		// long-lived streams, then release the port.
		s.hub.CloseAll()
		_ = s.Shutdown()
		// Trigger the foreground loop's graceful path (same as Ctrl+C).
		if p, err := os.FindProcess(os.Getpid()); err == nil {
			_ = p.Signal(os.Interrupt)
		}
	}()

	return respErr
}

// GET /api/config/embedded
// Returns all embedded endpoints from embedded.yaml.
func (s *Server) handleGetEmbeddedEndpoints(c *fiber.Ctx) error {
	cfg, err := config.LoadEmbeddedConfig()
	if err != nil {
		return fail(c, fiber.StatusInternalServerError, "failed to load embedded config: "+err.Error())
	}
	activeID := config.GetString("embedded_active_id")

	result := make([]map[string]interface{}, 0, len(cfg.Endpoints))
	for _, ep := range cfg.Endpoints {
		result = append(result, map[string]interface{}{
			"id":             ep.ID,
			"label":          ep.Label,
			"base_url":       ep.BaseURL,
			"api_key":        maskAPIKey(ep.APIKey),
			"model":          ep.Model,
			"enabled":        ep.Enabled,
			"thinking":       ep.Thinking,
			"vision":         ep.Vision,
			"max_iterations": ep.MaxIterations,
			"context_tokens": ep.ContextTokens,
			"max_concurrent": ep.MaxConcurrent,
			"subagent":       ep.Subagent,
			"is_active":      ep.ID == activeID,
			// The edit form is filled from this response; omitting a field
			// here makes the next save write its zero value back.
			"reasoning_budget_tokens": ep.ReasoningBudgetTokens,
			"handoff_no_thinking":     ep.HandoffNoThinking,
			"frequency_penalty":       embedded.ResolveFrequencyPenalty(ep.FrequencyPenalty),
			"presence_penalty":        embedded.ResolvePresencePenalty(ep.PresencePenalty),
			"repetition_penalty":      ep.RepetitionPenalty,
			"auth":                    ep.Auth,
			"github_token":            maskAPIKey(ep.GitHubToken),
		})
	}
	return success(c, map[string]interface{}{
		"endpoints":          result,
		"embedded_active_id": activeID,
	})
}

// POST /api/config/embedded
// Creates a new embedded endpoint.
func (s *Server) handleCreateEmbeddedEndpoint(c *fiber.Ctx) error {
	var body config.EmbeddedEndpointJSON
	if err := c.BodyParser(&body); err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid request body")
	}
	if body.ID == "" || body.Model == "" {
		return fail(c, fiber.StatusBadRequest, "id and model are required")
	}
	if body.Auth == config.EmbeddedAuthCopilot {
		if body.GitHubToken == "" {
			return fail(c, fiber.StatusBadRequest, "github_token is required for copilot auth")
		}
		if body.BaseURL == "" {
			body.BaseURL = embedded.CopilotDefaultAPIBase + "/chat/completions"
		}
	} else if body.BaseURL == "" {
		return fail(c, fiber.StatusBadRequest, "base_url is required")
	}

	cfg, err := config.LoadEmbeddedConfig()
	if err != nil {
		return fail(c, fiber.StatusInternalServerError, "failed to load embedded config: "+err.Error())
	}

	// Check for duplicate ID
	for _, ep := range cfg.Endpoints {
		if ep.ID == body.ID {
			return fail(c, fiber.StatusConflict, "endpoint ID already exists: "+body.ID)
		}
	}

	ep := embeddedEndpointFromJSON(body)
	cfg.Endpoints = append(cfg.Endpoints, ep)

	if err := config.SaveEmbeddedConfig(cfg); err != nil {
		return fail(c, fiber.StatusInternalServerError, "failed to save embedded config: "+err.Error())
	}

	// Sync llmslots registry with the new endpoint configuration.
	syncEndpointSemaphores()

	return success(c, map[string]interface{}{"message": "endpoint created"})
}

// PUT /api/config/embedded/:id
// Updates an existing embedded endpoint.
func (s *Server) handleUpdateEmbeddedEndpoint(c *fiber.Ctx) error {
	id := c.Params("id")
	if id == "" {
		return fail(c, fiber.StatusBadRequest, "endpoint ID is required")
	}

	var body config.EmbeddedEndpointJSON
	if err := c.BodyParser(&body); err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid request body")
	}

	cfg, err := config.LoadEmbeddedConfig()
	if err != nil {
		return fail(c, fiber.StatusInternalServerError, "failed to load embedded config: "+err.Error())
	}

	for i, ep := range cfg.Endpoints {
		if ep.ID == id {
			updated := embeddedEndpointFromJSON(body)
			updated.ID = id
			// Preserve the stored API key when the client sends back the
			// masked placeholder (or an empty value). The edit form is
			// populated from the masked GET response, so without this guard
			// the real key would be overwritten with "Fi2M****243c", causing
			// 401 Invalid API Key at inference time.
			if body.APIKey == "" || body.APIKey == maskAPIKey(ep.APIKey) {
				updated.APIKey = ep.APIKey
			}
			if body.GitHubToken == "" || body.GitHubToken == maskAPIKey(ep.GitHubToken) {
				updated.GitHubToken = ep.GitHubToken
			}
			cfg.Endpoints[i] = updated

			if err := config.SaveEmbeddedConfig(cfg); err != nil {
				return fail(c, fiber.StatusInternalServerError, "failed to save embedded config: "+err.Error())
			}

			// Sync llmslots registry with the updated endpoint configuration.
			syncEndpointSemaphores()

			return success(c, map[string]interface{}{"message": "endpoint updated"})
		}
	}

	return fail(c, fiber.StatusNotFound, "endpoint not found: "+id)
}

// DELETE /api/config/embedded/:id
// Deletes an embedded endpoint.
func (s *Server) handleDeleteEmbeddedEndpoint(c *fiber.Ctx) error {
	id := c.Params("id")
	if id == "" {
		return fail(c, fiber.StatusBadRequest, "endpoint ID is required")
	}

	cfg, err := config.LoadEmbeddedConfig()
	if err != nil {
		return fail(c, fiber.StatusInternalServerError, "failed to load embedded config: "+err.Error())
	}

	activeID := config.GetString("embedded_active_id")
	if activeID == id {
		return fail(c, fiber.StatusBadRequest, "cannot delete the active endpoint")
	}

	for i, ep := range cfg.Endpoints {
		if ep.ID == id {
			cfg.Endpoints = append(cfg.Endpoints[:i], cfg.Endpoints[i+1:]...)

			if err := config.SaveEmbeddedConfig(cfg); err != nil {
				return fail(c, fiber.StatusInternalServerError, "failed to save embedded config: "+err.Error())
			}
			return success(c, map[string]interface{}{"message": "endpoint deleted"})
		}
	}

	return fail(c, fiber.StatusNotFound, "endpoint not found: "+id)
}

// POST /api/config/embedded/:id/set-active
// Sets the active embedded endpoint.
func (s *Server) handleSetActiveEndpoint(c *fiber.Ctx) error {
	id := c.Params("id")
	if id == "" {
		return fail(c, fiber.StatusBadRequest, "endpoint ID is required")
	}

	cfg, err := config.LoadEmbeddedConfig()
	if err != nil {
		return fail(c, fiber.StatusInternalServerError, "failed to load embedded config: "+err.Error())
	}
	found := false
	for _, ep := range cfg.Endpoints {
		if ep.ID == id {
			found = true
			break
		}
	}
	if !found {
		return fail(c, fiber.StatusNotFound, "endpoint not found: "+id)
	}

	if err := config.Set("embedded_active_id", id); err != nil {
		return fail(c, fiber.StatusInternalServerError, "failed to save config: "+err.Error())
	}

	return success(c, map[string]interface{}{"message": "active endpoint set", "id": id})
}

// POST /api/config/embedded/test
// Tests the connection to an embedded endpoint.
func (s *Server) handleTestEmbeddedEndpoint(c *fiber.Ctx) error {
	var body struct {
		ID          string `json:"id"`
		BaseURL     string `json:"base_url"`
		APIKey      string `json:"api_key"`
		Model       string `json:"model"`
		Auth        string `json:"auth"`
		GitHubToken string `json:"github_token"`
	}
	if err := c.BodyParser(&body); err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid request body")
	}
	if body.Model == "" {
		return fail(c, fiber.StatusBadRequest, "model is required")
	}
	// The Web UI sends back masked secrets from the GET response. Resolve them
	// to the stored values so "Test" does not fail on a masked key/token.
	if body.ID != "" {
		if stored, err := config.GetEmbeddedEndpointByID(body.ID); err == nil && stored != nil {
			if body.APIKey == "" || body.APIKey == maskAPIKey(stored.APIKey) {
				body.APIKey = stored.APIKey
			}
			if body.GitHubToken == "" || body.GitHubToken == maskAPIKey(stored.GitHubToken) {
				body.GitHubToken = stored.GitHubToken
			}
			if body.Auth == "" {
				body.Auth = stored.Auth
			}
			if body.BaseURL == "" {
				body.BaseURL = stored.BaseURL
			}
		}
	}
	if body.Auth == config.EmbeddedAuthCopilot {
		if body.GitHubToken == "" {
			return fail(c, fiber.StatusBadRequest, "github_token is required for copilot auth")
		}
		if body.BaseURL == "" {
			body.BaseURL = embedded.CopilotDefaultAPIBase + "/chat/completions"
		}
	} else if body.BaseURL == "" {
		return fail(c, fiber.StatusBadRequest, "base_url is required")
	}

	ep := &embedded.Endpoint{
		ID:          "test",
		BaseURL:     body.BaseURL,
		APIKey:      body.APIKey,
		Model:       body.Model,
		Auth:        body.Auth,
		GitHubToken: body.GitHubToken,
	}

	ctx, cancel := context.WithTimeout(c.Context(), 10*time.Second)
	defer cancel()

	if err := embedded.TestConnection(ctx, ep); err != nil {
		return fail(c, fiber.StatusBadGateway, "connection test failed: "+err.Error())
	}

	return success(c, map[string]interface{}{
		"message":  "connection successful",
		"base_url": body.BaseURL,
	})
}

// maskAPIKey masks an API key for display.
func maskAPIKey(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= 8 {
		return "****"
	}
	return key[:4] + "****" + key[len(key)-4:]
}

// embeddedEndpointFromJSON converts JSON-friendly input to config.EmbeddedEndpoint.
func embeddedEndpointFromJSON(body config.EmbeddedEndpointJSON) config.EmbeddedEndpoint {
	return config.EmbeddedEndpoint{
		ID:            body.ID,
		Label:         body.Label,
		BaseURL:       body.BaseURL,
		APIKey:        body.APIKey,
		Model:         body.Model,
		Enabled:       body.Enabled,
		Thinking:      body.Thinking,
		Vision:        body.Vision,
		MaxIterations: body.MaxIterations,
		ContextTokens: body.ContextTokens,
		MaxConcurrent: body.MaxConcurrent,
		Subagent:      body.Subagent,

		ReasoningBudgetTokens: body.ReasoningBudgetTokens,
		HandoffNoThinking:     body.HandoffNoThinking,
		FrequencyPenalty:      body.FrequencyPenalty,
		PresencePenalty:       body.PresencePenalty,
		RepetitionPenalty:     body.RepetitionPenalty,
		Auth:                  body.Auth,
		GitHubToken:           body.GitHubToken,
	}
}

// GET /api/config/magi
// Returns the magi consensus config from embedded.yaml, plus validation
// errors and warnings (design §7, §2.2).
func (s *Server) handleGetMagiConfig(c *fiber.Ctx) error {
	cfg, err := config.LoadEmbeddedConfig()
	if err != nil {
		return fail(c, fiber.StatusInternalServerError, "failed to load embedded config: "+err.Error())
	}

	errs, warnings := config.ValidateMagiConfig(cfg)

	if cfg.Magi == nil {
		return success(c, fiber.Map{
			"magi":     nil,
			"errors":   errs,
			"warnings": warnings,
		})
	}

	config.ApplyMagiDefaults(cfg.Magi)
	return success(c, fiber.Map{
		"magi":     cfg.Magi,
		"errors":   errs,
		"warnings": warnings,
	})
}

// PUT /api/config/magi
// Updates the magi section of embedded.yaml. Hard validation errors block
// the save (400); warnings are advisory and do not block (design §2.2).
func (s *Server) handleUpdateMagiConfig(c *fiber.Ctx) error {
	var magi config.MagiConfig
	if err := c.BodyParser(&magi); err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid request body")
	}

	config.ApplyMagiDefaults(&magi)

	// Load full embedded config to validate magi in context (endpoints must exist).
	cfg, err := config.LoadEmbeddedConfig()
	if err != nil {
		return fail(c, fiber.StatusInternalServerError, "failed to load embedded config: "+err.Error())
	}
	cfg.Magi = &magi

	errs, warnings := config.ValidateMagiConfig(cfg)
	if len(errs) > 0 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"success": false,
			"message": "magi config validation failed",
			"errors":  errs,
		})
	}

	if err := config.SaveMagiConfig(&magi); err != nil {
		return fail(c, fiber.StatusInternalServerError, "failed to save magi config: "+err.Error())
	}

	return success(c, fiber.Map{
		"ok":       true,
		"warnings": warnings,
	})
}

// GET /api/config/mcp
// Returns the mcp section of embedded.yaml (external MCP transport settings)
// with defaults applied. The section is never null: a missing section still
// has meaningful values (the stdio read timeout default).
func (s *Server) handleGetMCPConfig(c *fiber.Ctx) error {
	m, err := config.GetMCPConfig()
	if err != nil {
		return fail(c, fiber.StatusInternalServerError, "failed to load embedded config: "+err.Error())
	}
	return success(c, fiber.Map{"mcp": m})
}

// PUT /api/config/mcp
// Updates the mcp section of embedded.yaml. An invalid stdio timeout blocks
// the save with 400 (same contract as bash_timeout on /api/config).
func (s *Server) handleUpdateMCPConfig(c *fiber.Ctx) error {
	var body struct {
		StdioTimeoutSeconds interface{} `json:"stdio_timeout_seconds"`
	}
	if err := c.BodyParser(&body); err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid request body")
	}

	secs, err := config.NormalizeMCPStdioTimeoutSeconds(body.StdioTimeoutSeconds)
	if err != nil {
		return fail(c, fiber.StatusBadRequest, err.Error())
	}

	if err := config.SaveMCPConfig(&config.MCPStdioConfig{StdioTimeoutSeconds: secs}); err != nil {
		return fail(c, fiber.StatusInternalServerError, "failed to save mcp config: "+err.Error())
	}

	return success(c, fiber.Map{"ok": true, "stdio_timeout_seconds": secs})
}
