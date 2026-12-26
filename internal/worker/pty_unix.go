//go:build !windows

package worker

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/envutil"
	"github.com/creack/pty"
)

// executeInteractiveWithPty runs Claude Code using a pseudo-terminal.
func executeInteractiveWithPty(ctx context.Context, sheepName, projectPath, sessionID, prompt string, opts InteractiveOptions, cancel context.CancelFunc) (*ExecuteResult, error) {
	args := []string{
		"--mcp-config", GetMCPConfigJSON(opts),
	}
	args = append(args, claudeModelArgs(opts.Model)...)
	args = append(args, claudeEffortArgs(opts)...)

	// Auto-approve mode
	if config.GetBool("auto_approve") {
		args = append(args, "--dangerously-skip-permissions")
	}

	// Resume session (with specific session ID)
	if sessionID != "" {
		args = append(args, "--resume", sessionID)
	}

	cmd := exec.CommandContext(ctx, config.GetClaudeBinary(), args...)
	cmd.Dir = projectPath
	cmd.Env = append(envutil.CleanEnv(),
		"TERM=xterm-256color",
		"LANG=en_US.UTF-8",
		"LC_ALL=en_US.UTF-8",
		// Pin PWD to the real working dir; CleanEnv() strips the daemon's stale PWD.
		"PWD="+projectPath,
	)
	applyTaskEnv(cmd, opts)

	// Start PTY
	ptmx, err := pty.Start(cmd)
	if err != nil {
		return nil, fmt.Errorf("failed to start PTY: %w", err)
	}
	defer ptmx.Close()

	// Register running task. unregister with the returned token so a late finish
	// can only remove our own entry, never a newer task's (stop+restart race).
	rt := registerRunningTask(sheepName, cancel, cmd)
	defer unregisterRunningTask(sheepName, rt)

	// Send prompt. claude TUI enables paste-bracketed input mode
	// (`\x1b[?2004h`); inside that mode a bare \n is treated as an embedded
	// newline within the input box and does NOT submit. We have to send the
	// body, give the TUI a moment to render it, and then submit with \r
	// (carriage return, which the TUI maps to Enter).
	if _, err = ptmx.WriteString(buildPromptWithContext(sheepName, prompt, opts.TaskID)); err != nil {
		return nil, fmt.Errorf("failed to send prompt body: %w", err)
	}
	time.Sleep(300 * time.Millisecond)
	if _, err = ptmx.WriteString("\r"); err != nil {
		return nil, fmt.Errorf("failed to submit prompt: %w", err)
	}

	// Collect output
	outputBuilder := NewCappedBuffer(maxOutputBuilderBytes)
	var recentOutput strings.Builder // Recent output buffer (for menu detection)
	var mu sync.Mutex
	done := make(chan struct{})
	bypassAccepted := false // Whether Bypass menu has already been handled

	// Output reading goroutine
	go func() {
		defer close(done)
		reader := bufio.NewReader(ptmx)
		var lineBuffer strings.Builder

		for {
			select {
			case <-ctx.Done():
				return
			default:
			}

			// Read rune by rune (supports UTF-8 multi-byte characters)
			r, _, err := reader.ReadRune()
			if err != nil {
				if err != io.EOF {
					// PTY closed
				}
				return
			}

			char := string(r)
			lineBuffer.WriteString(char)

			mu.Lock()
			outputBuilder.WriteString(char)
			recentOutput.WriteString(char)
			// Limit recent output buffer to 2000 chars
			if recentOutput.Len() > 2000 {
				recent := recentOutput.String()
				recentOutput.Reset()
				recentOutput.WriteString(recent[1000:])
			}
			recentText := recentOutput.String()
			mu.Unlock()

			// Output on newline
			if r == '\n' {
				line := lineBuffer.String()
				lineBuffer.Reset()

				// Output after stripping ANSI codes
				cleanLine := stripAnsi(line)
				if opts.OnOutput != nil && strings.TrimSpace(cleanLine) != "" {
					opts.OnOutput(cleanLine)
				}
			}

			// Detect and auto-approve Bypass Permissions menu
			cleanRecent := stripAnsi(recentText)
			if !bypassAccepted &&
				strings.Contains(cleanRecent, "Bypass Permissions mode") &&
				strings.Contains(cleanRecent, "Yes, I accept") {
				bypassAccepted = true
				time.Sleep(100 * time.Millisecond) // Wait for menu rendering
				ptmx.WriteString("2\n")            // Select "Yes, I accept"
				mu.Lock()
				recentOutput.Reset()
				mu.Unlock()
				lineBuffer.Reset()
				continue
			}

			// Auto-handle Enter to confirm prompt
			if strings.Contains(cleanRecent, "Enter to confirm") ||
				strings.Contains(cleanRecent, "to confirm · Esc") {
				time.Sleep(50 * time.Millisecond)
				ptmx.WriteString("\n")
				mu.Lock()
				recentOutput.Reset()
				mu.Unlock()
				lineBuffer.Reset()
				continue
			}

			// Detect regular input prompts (when Claude asks a question)
			currentLine := lineBuffer.String()
			if isInputPrompt(currentLine) && !strings.Contains(cleanRecent, "Bypass Permissions") {
				cleanLine := stripAnsi(currentLine)

				if opts.OnOutput != nil {
					opts.OnOutput(cleanLine)
				}

				// Request user input
				if opts.OnInput != nil {
					userInput, err := opts.OnInput(currentLine)
					if err != nil {
						return
					}
					ptmx.WriteString(userInput + "\n")
					lineBuffer.Reset()
				}
			}
		}
	}()

	// Wait for completion
	select {
	case <-done:
	case <-ctx.Done():
		return nil, fmt.Errorf("execution timeout")
	}

	// Wait for process exit. The exit code matters: in PTY mode there is no
	// stream-json result event to read a verdict from, so the code is the only
	// structured signal that the run failed at all.
	waitErr := cmd.Wait()

	mu.Lock()
	fullOutput := outputBuilder.String()
	mu.Unlock()

	// A rejected --model id makes the TUI print "There's an issue with the
	// selected model" and exit non-zero. Without this check that sentence became
	// the task summary and the task was recorded as completed, exactly like the
	// streaming path did before it learned to read the result event. Requiring a
	// non-zero exit keeps a model that merely quotes the phrase from failing a
	// healthy run.
	if waitErr != nil && strings.Contains(fullOutput, "issue with the selected model") {
		return nil, fmt.Errorf("claude reported an error: the configured Claude model was rejected by the CLI (%v) — pick a model id from the settings list (model_claude / shepherd_model)", waitErr)
	}
	if waitErr != nil && claudeSuggestsQuotaStop(fullOutput) {
		return nil, fmt.Errorf("rate limit: claude CLI hit rate limit (%v)", waitErr)
	}

	// Parse result from PTY output
	promptTokens, completionTokens, costUSD := extractTokensFromOutput(fullOutput)
	result := &ExecuteResult{
		Result:           extractResultFromOutput(fullOutput),
		FilesModified:    extractFilesFromOutput(fullOutput),
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		CostUSD:          costUSD,
	}

	return result, nil
}
