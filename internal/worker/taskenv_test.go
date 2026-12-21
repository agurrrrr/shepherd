package worker

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"github.com/spf13/viper"

	"github.com/agurrrrr/shepherd/ent/task"
)

// The run's identity variables (#25) reach every provider child: the slot,
// the task and thread ids when known, and the project and worktree folders
// when known.
func TestApplyTaskEnv(t *testing.T) {
	envOf := func(cmd *exec.Cmd) map[string]string {
		m := map[string]string{}
		for _, e := range cmd.Env {
			if i := strings.IndexByte(e, '='); i >= 0 {
				m[e[:i]] = e[i+1:]
			}
		}
		return m
	}

	cmd := exec.Command("true")
	applyTaskEnv(cmd, InteractiveOptions{TaskID: 7, Slot: 1, ThreadID: 3, ProjectDir: "/proj", Worktree: "/wt"})
	env := envOf(cmd)
	for key, want := range map[string]string{
		"SHEPHERD_TASK_ID":     "7",
		"SHEPHERD_SLOT":        "1",
		"SHEPHERD_THREAD_ID":   "3",
		"SHEPHERD_PROJECT_DIR": "/proj",
		"SHEPHERD_WORKTREE":    "/wt",
	} {
		if env[key] != want {
			t.Errorf("%s = %q, want %q", key, env[key], want)
		}
	}

	// A run without task, thread, project or worktree still carries the slot.
	cmd = exec.Command("true")
	applyTaskEnv(cmd, InteractiveOptions{})
	env = envOf(cmd)
	if env["SHEPHERD_SLOT"] != "0" {
		t.Errorf("SHEPHERD_SLOT = %q, want 0", env["SHEPHERD_SLOT"])
	}
	for _, key := range []string{"SHEPHERD_TASK_ID", "SHEPHERD_THREAD_ID", "SHEPHERD_PROJECT_DIR", "SHEPHERD_WORKTREE"} {
		if _, ok := env[key]; ok {
			t.Errorf("%s should be omitted for an unqueued run, got %q", key, env[key])
		}
	}
}

// Tasks of a project running 2+ tasks at once carry the parallel-work notice
// (#25); single-task projects and previews keep the prompt unchanged.
func TestParallelRunSectionInPrompts(t *testing.T) {
	client := newWorkerTestClient(t)
	ctx := context.Background()

	single := client.Project.Create().SetName("single").SetPath("/ws/single").SetParallelism(1).SaveX(ctx)
	parallel := client.Project.Create().SetName("parallel").SetPath("/ws/parallel").SetParallelism(2).SaveX(ctx)
	singleTask := client.Task.Create().SetPrompt("x").SetStatus(task.StatusRunning).SetProject(single).SaveX(ctx)
	parallelTask := client.Task.Create().SetPrompt("x").SetStatus(task.StatusRunning).SetProject(parallel).SaveX(ctx)

	viper.Set("include_mcp_guide", false)
	viper.Set("include_task_history", false)
	viper.Set("include_sheep_memory", false)
	viper.Set("wiki_enabled", false)
	t.Cleanup(func() {
		viper.Set("include_mcp_guide", nil)
		viper.Set("include_task_history", nil)
		viper.Set("include_sheep_memory", nil)
		viper.Set("wiki_enabled", nil)
	})

	const notice = "[Parallel Work Notice]"
	builders := map[string]func(int) string{
		"claude streaming": func(id int) string { return buildSystemContext("양순이", "p", id) },
		"claude full":      func(id int) string { return buildPromptWithContext("양순이", "p", id) },
		"opencode compact": func(id int) string { return buildPromptCompact("양순이", "p", id) },
		"opencode full": func(id int) string {
			return buildPromptWithContextUsing("양순이", "p", "custom_prompt_opencode", id)
		},
		"embedded": func(id int) string { return BuildSystemPromptForEmbedded("양순이", "/ws/parallel", "", id) },
	}

	for name, build := range builders {
		if out := build(parallelTask.ID); !strings.Contains(out, notice) {
			t.Errorf("%s: parallel-project prompt missing the notice\n---\n%s", name, out)
		}
		if out := build(singleTask.ID); strings.Contains(out, notice) {
			t.Errorf("%s: single-task project prompt carries the notice:\n---\n%s", name, out)
		}
		if out := build(0); strings.Contains(out, notice) {
			t.Errorf("%s: preview prompt (taskID 0) carries the notice:\n---\n%s", name, out)
		}
	}
}
