package worker

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// A CLI that prints its final result and exits immediately must not lose the
// buffered stream-json lines when os/exec's Wait closes the StdoutPipe (#39).
func TestExecuteWithStreamingDrainsOutputBeforeWait(t *testing.T) {
	last := `'{"type":"result","subtype":"success","result":"done","session_id":"s1"}'`
	cases := []struct {
		name            string
		readPrompt      bool
		trailingNewline bool
	}{
		{"newline_reads_prompt", true, true},
		{"no_newline_reads_prompt", true, false},
		{"newline_exits_without_reading_prompt", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			script := filepath.Join(dir, "fake-claude")
			lastCmd := `printf '%s\n' ` + last
			if !tc.trailingNewline {
				lastCmd = `printf '%s' ` + last
			}
			body := "#!/bin/sh\n"
			if tc.readPrompt {
				body += "read _prompt\n"
			}
			body += `printf '%s\n' '{"type":"system","subtype":"init","session_id":"s1"}'` + "\n" +
				`printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"text","text":"hello"}]}}'` + "\n" +
				lastCmd + "\n" +
				"exit 0\n"
			if err := os.WriteFile(script, []byte(body), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CLAUDE_PATH", script)
			for i := 0; i < 40; i++ {
				ctx, cancel := context.WithCancel(context.Background())
				res, err := executeWithStreaming(ctx, "", dir, "", "hi", InteractiveOptions{}, cancel)
				cancel()
				if err != nil {
					t.Fatalf("iter %d err: %v", i, err)
				}
				if res == nil || res.Result != "done" {
					t.Fatalf("iter %d bad result: %+v", i, res)
				}
			}
		})
	}
}
