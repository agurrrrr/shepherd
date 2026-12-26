package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"sync"

	"github.com/agurrrrr/shepherd/internal/agentstream"
	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/envutil"
	"github.com/agurrrrr/shepherd/internal/i18n"
)

// This file runs the Codex CLI (OpenAI) and the Antigravity CLI (Google, `agy`).
// Both are Claude-class agents that stream NDJSON and take the prompt on stdin,
// so they share runAgentCLI. The prompt must not be an argument: Linux limits a
// single argument to 128KB, and a full system context can pass that.

// maxAgentStderrBytes bounds the stderr kept to explain a failed run.
const maxAgentStderrBytes = 64 * 1024

// agentCLIRun describes one CLI invocation for runAgentCLI.
type agentCLIRun struct {
	name      string // used in error messages
	loginHint string // how to sign in, added to authentication errors
	binary    string
	args      []string
	stdin     string
	workDir   string
	collector agentstream.Collector
}

// executeWithCodex runs a task via `codex exec --json`.
func executeWithCodex(ctx context.Context, sheepName, projectPath, sessionID, prompt string, opts InteractiveOptions, cancel context.CancelFunc) (*ExecuteResult, error) {
	return runAgentCLI(ctx, sheepName, opts, cancel, agentCLIRun{
		name:      "codex",
		loginHint: "run `codex login` on the daemon host",
		binary:    config.GetCodexBinary(),
		args:      codexArgs(projectPath, sessionID, opts),
		stdin:     buildPromptWithContextUsing(sheepName, prompt, "custom_prompt_codex", opts.TaskID),
		workDir:   projectPath,
		collector: agentstream.NewCodex(sessionID != ""),
	})
}

// codexArgs builds the codex command line. The shepherd MCP server is passed
// with -c, so nothing has to be registered in ~/.codex/config.toml. Codex does
// not hand its own environment to MCP servers, so the run's identity (#597,
// #25) goes in as well.
func codexArgs(projectPath, sessionID string, opts InteractiveOptions) []string {
	args := []string{
		"exec", "--json",
		"--skip-git-repo-check",
		"--dangerously-bypass-approvals-and-sandbox",
		"-C", projectPath,
		"-c", `mcp_servers.shepherd.command="shepherd"`,
		"-c", `mcp_servers.shepherd.args=["mcp"]`,
		"-c", "mcp_servers.shepherd.tool_timeout_sec=600",
	}
	if opts.TaskID > 0 {
		for _, pair := range TaskEnvPairs(opts) {
			args = append(args, "-c", fmt.Sprintf("mcp_servers.shepherd.env.%s=%q", pair[0], pair[1]))
		}
	}
	args = append(args, cliModelArgs("--model", opts.Model, "model_codex")...)
	model := runModel(opts.Model, "model_codex")
	levels := config.CLIModelEffortLevels("codex", model)
	if effort := effortForRun("codex", model, levels, opts.OnOutput); effort != "" {
		args = append(args, "-c", fmt.Sprintf("model_reasoning_effort=%q", effort))
	}
	if sessionID != "" {
		args = append(args, "resume", sessionID)
	}
	return append(args, "-") // read the prompt from stdin
}

// executeWithAntigravity runs a task via `agy` in stream-json mode. The
// shepherd MCP server must be registered in ~/.gemini/config/mcp_config.json
// (Settings → Common → MCP); agy has no flag for it.
func executeWithAntigravity(ctx context.Context, sheepName, projectPath, sessionID, prompt string, opts InteractiveOptions, cancel context.CancelFunc) (*ExecuteResult, error) {
	stdin, err := antigravityUserMessage(buildPromptWithContextUsing(sheepName, prompt, "custom_prompt_antigravity", opts.TaskID))
	if err != nil {
		return nil, err
	}
	return runAgentCLI(ctx, sheepName, opts, cancel, agentCLIRun{
		name:      "antigravity",
		loginHint: "run `agy` once on the daemon host and sign in",
		binary:    config.GetAntigravityBinary(),
		args:      antigravityArgs(sessionID, opts.Model),
		stdin:     stdin,
		workDir:   projectPath,
		collector: agentstream.NewAntigravity(),
	})
}

func antigravityArgs(sessionID, model string) []string {
	args := []string{
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--dangerously-skip-permissions",
		// A prompt that starts with "/" is text, not a CLI command.
		"--disable-slash-commands",
	}
	args = append(args, cliModelArgs("--model", model, "model_antigravity")...)
	if sessionID != "" {
		args = append(args, "--conversation", sessionID)
	}
	return args
}

// antigravityUserMessage wraps the prompt as one stream-json input line.
func antigravityUserMessage(prompt string) (string, error) {
	b, err := json.Marshal(map[string]interface{}{
		"event":   "user",
		"message": map[string]string{"content": prompt},
	})
	if err != nil {
		return "", fmt.Errorf("failed to encode prompt: %w", err)
	}
	return string(b) + "\n", nil
}

// runModel returns the model a run uses: the per-task override, else the global
// config key, else "" for the CLI's own default.
func runModel(override, configKey string) string {
	if m := strings.TrimSpace(override); m != "" {
		return m
	}
	return strings.TrimSpace(config.GetString(configKey))
}

// cliModelArgs returns the model flag of a run, or nil so the CLI uses its own
// default.
func cliModelArgs(flag, override, configKey string) []string {
	m := runModel(override, configKey)
	if m == "" {
		return nil
	}
	return []string{flag, m}
}

// runAgentCLI starts the CLI, streams its output, and turns the collected
// outcome into a result or a classified error.
func runAgentCLI(ctx context.Context, sheepName string, opts InteractiveOptions, cancel context.CancelFunc, run agentCLIRun) (*ExecuteResult, error) {
	cmd := exec.CommandContext(ctx, run.binary, run.args...)
	cmd.Dir = run.workDir
	cmd.Stdin = strings.NewReader(run.stdin)
	envutil.SetCleanEnv(cmd)
	applyTaskEnv(cmd, opts)

	// Unregister with the returned token so a late finish can only remove our
	// own entry, never a newer task's (stop+restart race).
	rt := registerRunningTask(sheepName, cancel, cmd)
	defer unregisterRunningTask(sheepName, rt)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create stderr pipe: %w", err)
	}

	setProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("failed to start %s: %w", run.name, err)
	}

	stderrBuf := NewCappedBuffer(maxAgentStderrBytes)
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		stream := newGrokStreamState(opts.OnOutput)
		forEachStreamLine(ctx, stdout, func(line string) {
			for _, ev := range run.collector.Feed(line) {
				stream.handle(&ev)
			}
		})
		stream.flush()
	}()

	go func() {
		defer wg.Done()
		forEachStreamLine(ctx, stderr, func(line string) {
			if strings.TrimSpace(line) == "" {
				return
			}
			stderrBuf.WriteString(line + "\n")
			if opts.OnOutput != nil {
				opts.OnOutput("⚠️ " + line + "\n")
			}
		})
	}()

	wg.Wait()
	waitErr := cmd.Wait()

	if ctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("%s execution timeout (%v)", run.name, opts.Timeout)
	}

	out := run.collector.Outcome()
	if err := agentCLIFailure(run, out, waitErr, stderrBuf.String()); err != nil {
		return nil, err
	}

	result := &ExecuteResult{
		SessionID:        out.SessionID,
		Result:           out.Result,
		FilesModified:    out.FilesModified,
		PromptTokens:     out.PromptTokens,
		CompletionTokens: out.CompletionTokens,
	}
	if run.name == "codex" {
		result.PromptTokens, result.CompletionTokens = codexRunTokens(out)
	}
	if result.Result == "" {
		// Completed with only tool calls and no final text — treat as success.
		result.Result = i18n.T().Worker.NoTextResponse
	}
	return result, nil
}

// agentCLIFailure returns the error for a failed run, or nil for a good one.
// Only the CLI's own error text is searched for rate limits: tool output can
// hold any number, and a false match would make the queue run the task again.
func agentCLIFailure(run agentCLIRun, out agentstream.Outcome, waitErr error, stderr string) error {
	if out.Finished && !out.Failed {
		return nil // an exit code after a completed turn does not undo it
	}
	detail := out.Error
	if detail == "" {
		detail = strings.TrimSpace(stderr)
	}
	if detail == "" && waitErr == nil {
		detail = "the CLI exited before it finished the turn"
	}

	switch {
	case agentLimitRe.MatchString(detail):
		return fmt.Errorf("rate limit: %s: %s", run.name, truncateStr(detail, 500))
	case agentAuthRe.MatchString(detail):
		return fmt.Errorf("%s is not signed in: %s (%s)", run.name, run.loginHint, truncateStr(detail, 300))
	case waitErr != nil:
		return fmt.Errorf("%s execution failed: %w: %s", run.name, waitErr, truncateStr(detail, 500))
	default:
		return fmt.Errorf("incomplete: %s", truncateStr(detail, 500))
	}
}

var (
	agentLimitRe = regexp.MustCompile(`(?i)rate limit|usage limit|session limit|limit exceeded|too many requests|quota|RESOURCE_EXHAUSTED|\b429\b`)
	agentAuthRe  = regexp.MustCompile(`(?i)authentication required|authentication failed|not logged in|please sign in|API_KEY_INVALID|API key not valid|\b401 Unauthorized\b`)
)

// codexThreadTokens remembers the token totals of each codex thread, because a
// resumed thread reports totals for its whole life.
var codexThreadTokens = struct {
	sync.Mutex
	totals map[string][2]int64
}{totals: map[string][2]int64{}}

// codexRunTokens returns the tokens of this run only. When a resumed thread has
// no known starting point (the daemon restarted), it returns zero instead of
// counting the earlier runs again.
func codexRunTokens(out agentstream.Outcome) (prompt, completion int64) {
	t := &codexThreadTokens
	t.Lock()
	defer t.Unlock()

	base, known := t.totals[out.SessionID]
	t.totals[out.SessionID] = [2]int64{out.PromptTokens, out.CompletionTokens}
	if !out.CumulativeTokens {
		return out.PromptTokens, out.CompletionTokens
	}
	if !known || out.PromptTokens < base[0] || out.CompletionTokens < base[1] {
		return 0, 0
	}
	return out.PromptTokens - base[0], out.CompletionTokens - base[1]
}
