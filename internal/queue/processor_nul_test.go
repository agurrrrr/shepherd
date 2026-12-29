package queue

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agurrrrr/shepherd/ent/sheep"
	enttask "github.com/agurrrrr/shepherd/ent/task"
	entThread "github.com/agurrrrr/shepherd/ent/thread"
)

// A provider CLI on Windows can leave a file called nul in the run folder. It
// must be gone after the run whatever its outcome, with a line in the task
// output, and a run that only left that file has nothing to merge.
func TestRunRemovesNulFiles(t *testing.T) {
	orig := hostIsWindows
	hostIsWindows = true
	t.Cleanup(func() { hostIsWindows = orig })

	for _, tc := range []struct {
		name        string
		parallelism int
		fail        error
		status      enttask.Status
	}{
		{"project folder", 1, nil, enttask.StatusCompleted},
		{"worktree", 2, nil, enttask.StatusCompleted},
		{"failed worktree run", 2, errFake, enttask.StatusFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := assignTestEnv(t)
			fake := installWorktreeExecutors(t, false)
			proj := newGitProject(t, client, "cleanup", tc.parallelism)
			newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
			th := newThread(t, client, proj, "one")
			task := newPendingInThread(t, client, "work", proj, th)

			var runDir string
			fake.fails[task.ID] = tc.fail
			fake.acts[task.ID] = func(dir string) {
				runDir = dir
				name := filepath.Join(dir, "nul")
				if runtime.GOOS == "windows" {
					name = `\\?\` + name
				}
				if err := os.WriteFile(name, []byte("export const labels = {}\n"), 0o644); err != nil {
					t.Errorf("write nul: %v", err)
				}
			}

			NewProcessor(time.Second).checkAndExecutePendingTasks()
			row := waitTaskSettled(t, client, assignedSheep(t, client, task.ID), task.ID)
			if row.Status != tc.status {
				t.Fatalf("task status = %s (err %q), want %s", row.Status, row.Error, tc.status)
			}
			for _, dir := range []string{runDir, proj.Path} {
				entries, err := os.ReadDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range entries {
					if strings.EqualFold(e.Name(), "nul") {
						t.Errorf("%s still holds %s", dir, e.Name())
					}
				}
			}
			if out := strings.Join(row.Output, ""); strings.Count(out, "🧹 removed 1 file(s) called nul") != 1 {
				t.Errorf("task output lacks the cleanup line: %q", out)
			}
			if got := client.Thread.GetX(t.Context(), th.ID).MergeState; got != entThread.MergeStateNone {
				t.Errorf("thread merge_state = %q, want none", got)
			}
		})
	}
}
