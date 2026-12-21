package queue

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agurrrrr/shepherd/ent/sheep"
	entTask "github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/internal/worktree"
)

func addGitignore(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".env\nnode_modules/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", ".gitignore")
	gitRun(t, dir, "commit", "-m", "gitignore")
}

// Worktree setup runs before the first task in a new worktree: copy/link/run
// outputs are visible to the run, their output lines land in the task output,
// and the setup artifacts never merge into the project folder.
func TestWorktreeSetupRunsBeforeTaskAndExcludesArtifacts(t *testing.T) {
	client := assignTestEnv(t)
	fake := installWorktreeExecutors(t, false)
	ctx := context.Background()

	proj := newGitProject(t, client, "setup", 2)
	addGitignore(t, proj.Path)
	if err := os.WriteFile(filepath.Join(proj.Path, ".env"), []byte("SECRET=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(proj.Path, "node_modules", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj.Path, "node_modules", "pkg", "index.js"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	steps := []worktree.SetupStep{
		{Kind: worktree.SetupCopy, Path: ".env"},
		{Kind: worktree.SetupLink, Path: "node_modules"},
		{Kind: worktree.SetupRun, Command: `printf '%s' "$SHEPHERD_TASK_ID" > task-id.txt && echo setup-ran`},
	}
	client.Project.UpdateOneID(proj.ID).SetWorktreeSetup(steps).ExecX(ctx)

	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	th := newThread(t, client, proj, "one")
	task := newPendingInThread(t, client, "do work", proj, th)
	fake.acts[task.ID] = func(runDir string) {
		if b, err := os.ReadFile(filepath.Join(runDir, ".env")); err != nil || string(b) != "SECRET=1\n" {
			t.Errorf("worktree .env = %q err %v; setup copy did not run before task", b, err)
		}
		if link, err := os.Readlink(filepath.Join(runDir, "node_modules")); err != nil || !strings.HasSuffix(link, "node_modules") {
			t.Errorf("worktree node_modules link = %q err %v", link, err)
		}
		if b, err := os.ReadFile(filepath.Join(runDir, "task-id.txt")); err != nil || string(b) != strconv.Itoa(task.ID) {
			t.Errorf("task-id.txt = %q err %v, want %d", b, err, task.ID)
		}
		if err := os.WriteFile(filepath.Join(runDir, "agent.txt"), []byte("agent change\n"), 0o644); err != nil {
			t.Errorf("write agent.txt: %v", err)
		}
	}

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	row := waitTaskSettled(t, client, assignedSheep(t, client, task.ID), task.ID)
	if row.Status != entTask.StatusCompleted {
		t.Fatalf("task status = %s (err %q), want completed", row.Status, row.Error)
	}
	out := strings.Join(row.Output, "\n")
	for _, want := range []string{
		"worktree setup: [1/3] copy .env",
		"worktree setup: [2/3] link node_modules",
		"worktree setup: [3/3] run ",
		"setup-ran",
		"worktree setup complete (3 steps)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("task output missing %q:\n%s", want, out)
		}
	}
	if b, err := os.ReadFile(filepath.Join(proj.Path, "agent.txt")); err != nil || string(b) != "agent change\n" {
		t.Errorf("project agent.txt = %q err %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(proj.Path, ".env")); err != nil || string(b) != "SECRET=1\n" {
		t.Errorf("project .env = %q err %v, want unchanged", b, err)
	}
	for _, name := range []string{"task-id.txt", ".setup-ok"} {
		if _, err := os.Stat(filepath.Join(proj.Path, name)); !os.IsNotExist(err) {
			t.Errorf("setup output %s appeared in the project folder (err %v)", name, err)
		}
	}
	if info, err := os.Lstat(filepath.Join(proj.Path, "node_modules")); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		t.Errorf("project node_modules should remain a real folder: info=%v err=%v", info, err)
	}
}

// A failing run step fails the task with the step reason; the worktree stays,
// and the next task reruns the setup from step 1.
func TestWorktreeSetupFailureAndRerunNextTask(t *testing.T) {
	client := assignTestEnv(t)
	fake := installWorktreeExecutors(t, false)
	ctx := context.Background()

	proj := newGitProject(t, client, "setupfail", 2)
	addGitignore(t, proj.Path)
	if err := os.WriteFile(filepath.Join(proj.Path, ".env"), []byte("A=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	client.Project.UpdateOneID(proj.ID).SetWorktreeSetup([]worktree.SetupStep{
		{Kind: worktree.SetupCopy, Path: ".env"},
		{Kind: worktree.SetupRun, Command: "exit 5"},
	}).ExecX(ctx)

	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	th := newThread(t, client, proj, "one")
	first := newPendingInThread(t, client, "first", proj, th)
	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	row := waitTaskSettled(t, client, assignedSheep(t, client, first.ID), first.ID)
	if row.Status != entTask.StatusFailed {
		t.Fatalf("first task status = %s, want failed", row.Status)
	}
	if !strings.Contains(row.Error, "worktree setup failed at step 2/2 (run)") || !strings.Contains(row.Error, "exit status 5") {
		t.Errorf("first task error = %q, want step 2 exit status 5", row.Error)
	}
	if len(fake.seen()) != 0 {
		t.Errorf("provider ran despite setup failure: %+v", fake.seen())
	}
	// Worktree remains for the thread.
	wt, err := projectWorktreeManager(proj.Path).Find(ctx, proj.Path, fmt.Sprintf("thread-%d", th.ID))
	if err != nil {
		t.Fatalf("worktree was removed after setup failure: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wt.WorkDir, ".env")); err != nil {
		t.Errorf("worktree .env missing after failure: %v", err)
	}

	client.Project.UpdateOneID(proj.ID).SetWorktreeSetup([]worktree.SetupStep{
		{Kind: worktree.SetupCopy, Path: ".env"},
		{Kind: worktree.SetupRun, Command: "echo fixed > fixed.txt"},
	}).ExecX(ctx)
	second := newPendingInThread(t, client, "second", proj, th)
	fake.acts[second.ID] = func(runDir string) {
		if _, err := os.Stat(filepath.Join(runDir, "fixed.txt")); err != nil {
			t.Errorf("rerun did not produce fixed.txt before task: %v", err)
		}
		_ = os.WriteFile(filepath.Join(runDir, "second.txt"), []byte("two\n"), 0o644)
	}
	p.checkAndExecutePendingTasks()
	row = waitTaskSettled(t, client, assignedSheep(t, client, second.ID), second.ID)
	if row.Status != entTask.StatusCompleted {
		t.Fatalf("second task status = %s (err %q), want completed", row.Status, row.Error)
	}
	out := strings.Join(row.Output, "\n")
	if !strings.Contains(out, "[1/2] copy .env") || !strings.Contains(out, "[2/2] run echo fixed") {
		t.Errorf("second task did not rerun setup from step 1:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(proj.Path, "fixed.txt")); !os.IsNotExist(err) {
		t.Errorf("setup output fixed.txt merged into project (err %v)", err)
	}
	if b, err := os.ReadFile(filepath.Join(proj.Path, "second.txt")); err != nil || string(b) != "two\n" {
		t.Errorf("project second.txt = %q err %v", b, err)
	}
}

// Stopping the task kills the process group of an in-flight run step.
func TestWorktreeSetupStopKillsRunProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process group check is Unix-only")
	}
	client := assignTestEnv(t)
	installWorktreeExecutors(t, false)
	ctx := context.Background()

	proj := newGitProject(t, client, "setupstop", 2)
	pidFile := filepath.Join(t.TempDir(), "setup.pid")
	command := fmt.Sprintf("echo $$ > '%s'; sleep 30", pidFile)
	client.Project.UpdateOneID(proj.ID).SetWorktreeSetup([]worktree.SetupStep{
		{Kind: worktree.SetupRun, Command: command, TimeoutSeconds: 60},
	}).ExecX(ctx)

	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	th := newThread(t, client, proj, "one")
	task := newPendingInThread(t, client, "stop setup", proj, th)
	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()

	deadline := time.Now().Add(10 * time.Second)
	var pid int
	for {
		b, err := os.ReadFile(pidFile)
		if err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
			if pid > 0 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("run step did not start (pid file err %v)", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Wait until the task row is running and has a sheep so StopTaskByID accepts it.
	for {
		row := client.Task.GetX(ctx, task.ID)
		if row.Status == entTask.StatusRunning && assignedSheep(t, client, task.ID) != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("task did not reach running status: %s", row.Status)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := StopTaskByID(task.ID, "stopped by user"); err != nil {
		t.Fatalf("StopTaskByID: %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		row := client.Task.GetX(ctx, task.ID)
		if row.Status == entTask.StatusStopped && strings.Contains(row.Error, "worktree setup stopped") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stopped setup task did not settle: status=%s err=%q", row.Status, row.Error)
		}
		time.Sleep(20 * time.Millisecond)
	}
	row := waitTaskSettled(t, client, assignedSheep(t, client, task.ID), task.ID)
	if row.Status != entTask.StatusStopped {
		t.Fatalf("task status = %s (err %q), want stopped", row.Status, row.Error)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("setup run process %d is still alive after task stop", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Empty setup steps leave the existing behavior: no setup output.
func TestWorktreeSetupEmptyDoesNothing(t *testing.T) {
	client := assignTestEnv(t)
	fake := installWorktreeExecutors(t, false)

	proj := newGitProject(t, client, "setupempty", 2)
	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	th := newThread(t, client, proj, "one")
	task := newPendingInThread(t, client, "plain", proj, th)
	fake.acts[task.ID] = func(runDir string) {
		_ = os.WriteFile(filepath.Join(runDir, "plain.txt"), []byte("ok\n"), 0o644)
	}
	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	row := waitTaskSettled(t, client, assignedSheep(t, client, task.ID), task.ID)
	if row.Status != entTask.StatusCompleted {
		t.Fatalf("task status = %s (err %q), want completed", row.Status, row.Error)
	}
	if strings.Contains(strings.Join(row.Output, "\n"), "worktree setup") {
		t.Errorf("empty setup steps emitted setup output:\n%s", strings.Join(row.Output, "\n"))
	}
}

// The worktree starts from a snapshot of the project folder, so an untracked,
// not-gitignored .env already lives in the baseline tree. copy .env must skip
// with a log line instead of failing, and an agent edit to .env must still
// merge back into the project folder.
func TestWorktreeSetupSkipsCopyFromProjectSnapshot(t *testing.T) {
	client := assignTestEnv(t)
	fake := installWorktreeExecutors(t, false)
	ctx := context.Background()

	proj := newGitProject(t, client, "setupsnap", 2)
	if err := os.WriteFile(filepath.Join(proj.Path, ".env"), []byte("SECRET=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	client.Project.UpdateOneID(proj.ID).SetWorktreeSetup([]worktree.SetupStep{
		{Kind: worktree.SetupCopy, Path: ".env"},
		{Kind: worktree.SetupRun, Command: "echo ok > .setup-ok"},
	}).ExecX(ctx)

	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	th := newThread(t, client, proj, "one")
	task := newPendingInThread(t, client, "do work", proj, th)
	fake.acts[task.ID] = func(runDir string) {
		if b, err := os.ReadFile(filepath.Join(runDir, ".env")); err != nil || string(b) != "SECRET=1\n" {
			t.Errorf("worktree .env = %q err %v, want snapshot value before task", b, err)
		}
		if _, err := os.Stat(filepath.Join(runDir, ".setup-ok")); err != nil {
			t.Errorf("run step did not run before task: %v", err)
		}
		if err := os.WriteFile(filepath.Join(runDir, ".env"), []byte("SECRET=2\n"), 0o644); err != nil {
			t.Errorf("write .env: %v", err)
		}
		if err := os.WriteFile(filepath.Join(runDir, "agent.txt"), []byte("agent change\n"), 0o644); err != nil {
			t.Errorf("write agent.txt: %v", err)
		}
	}

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	row := waitTaskSettled(t, client, assignedSheep(t, client, task.ID), task.ID)
	if row.Status != entTask.StatusCompleted {
		t.Fatalf("task status = %s (err %q), want completed", row.Status, row.Error)
	}
	out := strings.Join(row.Output, "\n")
	wantSkip := "copy .env skipped (already in the worktree from the project folder snapshot)"
	if !strings.Contains(out, wantSkip) {
		t.Errorf("task output missing %q:\n%s", wantSkip, out)
	}
	if !strings.Contains(out, "worktree setup complete (2 steps)") {
		t.Errorf("task output missing setup completion:\n%s", out)
	}
	if b, err := os.ReadFile(filepath.Join(proj.Path, ".env")); err != nil || string(b) != "SECRET=2\n" {
		t.Errorf("project .env = %q err %v, want agent edit merged", b, err)
	}
	if _, err := os.Stat(filepath.Join(proj.Path, ".setup-ok")); !os.IsNotExist(err) {
		t.Errorf("setup output .setup-ok appeared in the project folder (err %v)", err)
	}
}
