package envutil

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// CleanEnv returns os.Environ() with CLAUDECODE and PWD removed.
//
// CLAUDECODE is stripped to prevent "nested session" errors when spawning the
// claude CLI from within a Claude Code session.
//
// PWD is stripped because Go's exec.Cmd.Dir changes the child's working
// directory via chdir but does NOT update the inherited PWD env var — it keeps
// pointing at the daemon's launch directory. Tools that resolve their project
// root from $PWD (e.g. opencode) would otherwise operate on the wrong
// directory. Callers should re-add PWD matching cmd.Dir; SetCleanEnv does this.
func CleanEnv() []string {
	env := os.Environ()
	cleaned := make([]string, 0, len(env))
	for _, e := range env {
		if strings.HasPrefix(e, "CLAUDECODE=") || strings.HasPrefix(e, "PWD=") {
			continue
		}
		cleaned = append(cleaned, e)
	}
	return cleaned
}

// SetCleanEnv sets cmd.Env to CleanEnv() and pins PWD to the command's working
// directory so subprocesses that trust $PWD see the same path as the real
// chdir. cmd.Dir must be set before calling this; when empty, the current
// working directory is used.
func SetCleanEnv(cmd *exec.Cmd) {
	env := CleanEnv()
	dir := cmd.Dir
	if dir == "" {
		if wd, err := os.Getwd(); err == nil {
			dir = wd
		}
	}
	if dir != "" {
		env = append(env, "PWD="+dir)
	}
	cmd.Env = env
}

// ShepherdTaskEnv builds the SHEPHERD_* identity variables a queued run
// exposes to its child processes (#25): the task id, the per-project slot
// number, the thread id, the original project folder, and the worktree folder
// when the run works in one. Task id, thread id, project dir and worktree are
// omitted when unknown (0 or empty); the slot is always present so single-task
// projects see 0. The order is fixed so callers can compare output.
func ShepherdTaskEnv(taskID, slot, threadID int, projectDir, worktree string) [][2]string {
	pairs := [][2]string{{"SHEPHERD_SLOT", strconv.Itoa(slot)}}
	if taskID > 0 {
		pairs = append(pairs, [2]string{"SHEPHERD_TASK_ID", strconv.Itoa(taskID)})
	}
	if threadID > 0 {
		pairs = append(pairs, [2]string{"SHEPHERD_THREAD_ID", strconv.Itoa(threadID)})
	}
	if projectDir != "" {
		pairs = append(pairs, [2]string{"SHEPHERD_PROJECT_DIR", projectDir})
	}
	if worktree != "" {
		pairs = append(pairs, [2]string{"SHEPHERD_WORKTREE", worktree})
	}
	return pairs
}
