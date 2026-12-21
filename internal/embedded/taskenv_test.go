package embedded

import (
	"context"
	"strings"
	"testing"
)

// The bash tool exports the run's identity variables (#25) to its shell child
// so concurrent tasks of one project can read SHEPHERD_SLOT.
func TestExecBashExportsTaskEnv(t *testing.T) {
	tr := NewToolRegistry(t.TempDir(), "test", nil, nil)
	tr.SetTaskEnv(map[string]string{
		"SHEPHERD_SLOT":        "1",
		"SHEPHERD_TASK_ID":     "7",
		"SHEPHERD_THREAD_ID":   "3",
		"SHEPHERD_PROJECT_DIR": "/proj",
		"SHEPHERD_WORKTREE":    "/wt",
	})

	out, err := tr.execBash(context.Background(), map[string]interface{}{
		"command": "printenv SHEPHERD_SLOT SHEPHERD_TASK_ID SHEPHERD_THREAD_ID SHEPHERD_PROJECT_DIR SHEPHERD_WORKTREE",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"1\n7\n3\n/proj\n/wt"} {
		if !strings.Contains(out, want) {
			t.Errorf("printenv output = %q, want it to contain %q", out, want)
		}
	}
}

// Without TaskEnv the shell child keeps its inherited environment and sees no
// SHEPHERD_* variables from the tool (unchanged behaviour for non-queued runs).
func TestExecBashWithoutTaskEnv(t *testing.T) {
	tr := NewToolRegistry(t.TempDir(), "test", nil, nil)

	out, err := tr.execBash(context.Background(), map[string]interface{}{
		"command": "printenv SHEPHERD_SLOT || true",
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "SHEPHERD_SLOT") {
		t.Errorf("printenv output = %q, want no SHEPHERD_SLOT without TaskEnv", out)
	}
}
