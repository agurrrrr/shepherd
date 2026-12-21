package worktree

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agurrrrr/shepherd/internal/checkpoint"
)

func TestValidateSetupStepsRejectsEscapesAndBadShapes(t *testing.T) {
	dir := newRepo(t)
	writeFile(t, dir, "inside.txt", "ok")
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, "escape")); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		steps []SetupStep
		want  string
	}{
		{"parent escape", []SetupStep{{Kind: SetupCopy, Path: "../outside"}}, ".."},
		{"nested parent escape", []SetupStep{{Kind: SetupLink, Path: "a/../../outside"}}, ".."},
		{"absolute", []SetupStep{{Kind: SetupCopy, Path: "/etc/passwd"}}, "relative"},
		{"windows drive", []SetupStep{{Kind: SetupCopy, Path: "C:/secret"}}, "relative"},
		{"backslash", []SetupStep{{Kind: SetupCopy, Path: "a\\b"}}, "forward slashes"},
		{"git path", []SetupStep{{Kind: SetupCopy, Path: ".git/config"}}, ".git"},
		{"unknown kind", []SetupStep{{Kind: "shell", Command: "ls"}}, "unknown kind"},
		{"copy missing path", []SetupStep{{Kind: SetupCopy}}, "path is required"},
		{"link command", []SetupStep{{Kind: SetupLink, Path: "inside.txt", Command: "ls"}}, "command is not allowed"},
		{"copy timeout", []SetupStep{{Kind: SetupCopy, Path: "inside.txt", TimeoutSeconds: 5}}, "only allowed for run"},
		{"run missing command", []SetupStep{{Kind: SetupRun, Command: "  "}}, "command is required"},
		{"run path", []SetupStep{{Kind: SetupRun, Command: "true", Path: "x"}}, "path is not allowed"},
		{"run timeout", []SetupStep{{Kind: SetupRun, Command: "true", TimeoutSeconds: MaxSetupTimeoutSeconds + 1}}, "timeout_seconds"},
		{"symlink escape", []SetupStep{{Kind: SetupCopy, Path: "escape/secret"}}, "escapes the project folder"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateSetupSteps(tc.steps, dir)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ValidateSetupSteps(%+v) = %v, want error containing %q", tc.steps, err, tc.want)
			}
		})
	}
	if err := ValidateSetupSteps([]SetupStep{
		{Kind: SetupCopy, Path: "inside.txt"},
		{Kind: SetupLink, Path: "dir/link"},
		{Kind: SetupRun, Command: "true", TimeoutSeconds: 10},
	}, dir); err != nil {
		t.Fatalf("valid steps rejected: %v", err)
	}
	many := make([]SetupStep, MaxSetupSteps+1)
	for i := range many {
		many[i] = SetupStep{Kind: SetupRun, Command: "true"}
	}
	if err := ValidateSetupSteps(many, dir); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("too many steps = %v, want limit error", err)
	}
}

func TestRunSetupCopyLinkRunAndSkip(t *testing.T) {
	requireGit(t)
	dir := newRepo(t)
	writeFile(t, dir, ".gitignore", ".env\nnode_modules/\n")
	writeFile(t, dir, "base.txt", "base\n")
	commitAll(t, dir, "initial")
	writeFile(t, dir, ".env", "SECRET=1\n")
	writeFile(t, dir, "node_modules/pkg/index.js", "module.exports=1\n")

	m := newManager(t)
	wt := ensureThread(t, m, dir, "proj", "thread-1", gitRun(t, dir, "rev-parse", "HEAD"))
	var out strings.Builder
	steps := []SetupStep{
		{Kind: SetupCopy, Path: ".env"},
		{Kind: SetupLink, Path: "node_modules"},
		{Kind: SetupRun, Command: `printf '%s' "$SHEPHERD_TASK_ID" > task-id.txt && echo hello-setup`},
		{Kind: SetupCopy, Path: "missing.txt"},
	}
	ran, err := RunSetup(context.Background(), SetupOptions{
		ProjectDir: dir,
		WorkDir:    wt.WorkDir,
		Steps:      steps,
		TaskID:     42,
		Emit:       func(s string) { out.WriteString(s) },
	})
	if err != nil {
		t.Fatalf("RunSetup: %v\noutput:\n%s", err, out.String())
	}
	if !ran {
		t.Fatal("RunSetup ran = false, want true")
	}
	if got := readFile(t, wt.WorkDir, ".env"); got != "SECRET=1\n" {
		t.Errorf(".env = %q", got)
	}
	link, err := os.Readlink(filepath.Join(wt.WorkDir, "node_modules"))
	if err != nil {
		t.Fatalf("node_modules link: %v", err)
	}
	realProject, _ := filepath.EvalSymlinks(dir)
	if link != filepath.Join(realProject, "node_modules") {
		t.Errorf("node_modules link -> %q, want %q", link, filepath.Join(realProject, "node_modules"))
	}
	if got := readFile(t, wt.WorkDir, "task-id.txt"); got != "42" {
		t.Errorf("SHEPHERD_TASK_ID = %q, want 42", got)
	}
	text := out.String()
	for _, want := range []string{
		"worktree setup: [1/4] copy .env",
		"worktree setup: [2/4] link node_modules",
		"worktree setup: [3/4] run ",
		"hello-setup",
		"copy missing.txt skipped (source not found)",
		"worktree setup complete (4 steps)",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("setup output missing %q:\n%s", want, text)
		}
	}

	out.Reset()
	ran, err = RunSetup(context.Background(), SetupOptions{
		ProjectDir: dir,
		WorkDir:    wt.WorkDir,
		Steps:      steps,
		Emit:       func(s string) { out.WriteString(s) },
	})
	if err != nil || ran || out.Len() != 0 {
		t.Fatalf("second RunSetup = ran %v err %v output %q, want skipped", ran, err, out.String())
	}
}

func TestRunSetupFailureRetriesFromFirstStep(t *testing.T) {
	requireGit(t)
	dir := newRepo(t)
	writeFile(t, dir, "base.txt", "base\n")
	commitAll(t, dir, "initial")
	writeFile(t, dir, "source.txt", "fresh\n")
	m := newManager(t)
	wt := ensureThread(t, m, dir, "proj", "thread-1", gitRun(t, dir, "rev-parse", "HEAD"))

	steps := []SetupStep{
		{Kind: SetupCopy, Path: "source.txt"},
		{Kind: SetupRun, Command: "echo partial > partial.txt; exit 7"},
	}
	var out strings.Builder
	_, err := RunSetup(context.Background(), SetupOptions{
		ProjectDir: dir, WorkDir: wt.WorkDir, Steps: steps,
		Emit: func(s string) { out.WriteString(s) },
	})
	if err == nil || !strings.Contains(err.Error(), "step 2/2 (run)") || !strings.Contains(err.Error(), "exit status 7") {
		t.Fatalf("RunSetup error = %v, want step 2 exit status 7", err)
	}
	if got := readFile(t, wt.WorkDir, "source.txt"); got != "fresh\n" {
		t.Errorf("first step output = %q, want copied file", got)
	}
	if _, err := os.Stat(filepath.Join(wt.WorkDir, "partial.txt")); err != nil {
		t.Fatalf("failed run output partial.txt missing: %v", err)
	}
	paths := setupExcludes(context.Background(), wt.WorkDir)
	if !containsPath(paths, "source.txt") || !containsPath(paths, "partial.txt") {
		t.Errorf("setup manifest = %v, want source.txt and partial.txt", paths)
	}

	steps[1] = SetupStep{Kind: SetupRun, Command: "echo fixed > fixed.txt"}
	out.Reset()
	if _, err := RunSetup(context.Background(), SetupOptions{
		ProjectDir: dir, WorkDir: wt.WorkDir, Steps: steps,
		Emit: func(s string) { out.WriteString(s) },
	}); err != nil {
		t.Fatalf("retry RunSetup: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "[1/2] copy source.txt") {
		t.Errorf("retry did not rerun step 1:\n%s", out.String())
	}
	if got := readFile(t, wt.WorkDir, "fixed.txt"); got != "fixed\n" {
		t.Errorf("fixed.txt = %q", got)
	}
}

func TestRunSetupStopsRunStepProcessGroup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process group check is Unix-only")
	}
	requireGit(t)
	dir := newRepo(t)
	writeFile(t, dir, "base.txt", "base\n")
	commitAll(t, dir, "initial")
	m := newManager(t)
	wt := ensureThread(t, m, dir, "proj", "thread-1", gitRun(t, dir, "rev-parse", "HEAD"))

	stop := make(chan struct{})
	pidFile := filepath.Join(wt.WorkDir, "child.pid")
	command := "sleep 30 & echo $! > child.pid; wait"
	done := make(chan error, 1)
	go func() {
		_, err := RunSetup(context.Background(), SetupOptions{
			ProjectDir: dir,
			WorkDir:    wt.WorkDir,
			Steps:      []SetupStep{{Kind: SetupRun, Command: command, TimeoutSeconds: 60}},
			Stop:       stop,
		})
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(pidFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("run step did not start child process")
		}
		time.Sleep(20 * time.Millisecond)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(readFile(t, wt.WorkDir, "child.pid")))
	if err != nil || pid <= 0 {
		t.Fatalf("child pid = %q err %v", readFile(t, wt.WorkDir, "child.pid"), err)
	}
	close(stop)
	select {
	case err := <-done:
		if !errors.Is(err, ErrSetupStopped) {
			t.Fatalf("RunSetup error = %v, want ErrSetupStopped", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunSetup did not stop after stop request")
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("child process %d is still alive after stop", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestRunSetupTimeout(t *testing.T) {
	requireGit(t)
	dir := newRepo(t)
	writeFile(t, dir, "base.txt", "base\n")
	commitAll(t, dir, "initial")
	m := newManager(t)
	wt := ensureThread(t, m, dir, "proj", "thread-1", gitRun(t, dir, "rev-parse", "HEAD"))
	start := time.Now()
	_, err := RunSetup(context.Background(), SetupOptions{
		ProjectDir: dir,
		WorkDir:    wt.WorkDir,
		Steps:      []SetupStep{{Kind: SetupRun, Command: "sleep 10", TimeoutSeconds: 1}},
	})
	if err == nil || !strings.Contains(err.Error(), "timed out after 1s") {
		t.Fatalf("RunSetup error = %v, want timeout", err)
	}
	if time.Since(start) > 8*time.Second {
		t.Fatalf("timeout took %s, want about 1s", time.Since(start))
	}
}

// Preparation outputs (copy, link, run) never enter the project folder through
// Merge, even when the paths are not gitignored.
func TestMergeExcludesSetupOutputs(t *testing.T) {
	requireGit(t)
	dir := newRepo(t)
	writeFile(t, dir, "base.txt", "base\n")
	commitAll(t, dir, "initial")
	m := newManager(t)
	wt := ensureThread(t, m, dir, "proj", "thread-1", gitRun(t, dir, "rev-parse", "HEAD"))

	// Created after the worktree start, and not ignored by git.
	writeFile(t, dir, ".env", "SECRET=1\n")
	writeFile(t, dir, "shared/data.txt", "shared\n")

	steps := []SetupStep{
		{Kind: SetupCopy, Path: ".env"},
		{Kind: SetupLink, Path: "shared"},
		{Kind: SetupRun, Command: "echo ok > .setup-ok"},
	}
	if _, err := RunSetup(context.Background(), SetupOptions{
		ProjectDir: dir, WorkDir: wt.WorkDir, Steps: steps,
	}); err != nil {
		t.Fatalf("RunSetup: %v", err)
	}
	if dirty, err := m.Dirty(context.Background(), dir, "thread-1"); err != nil || dirty {
		t.Errorf("worktree with only setup outputs: dirty=%v err=%v, want clean", dirty, err)
	}
	writeFile(t, wt.WorkDir, "agent.txt", "agent change\n")
	res := mergeThread(t, m, dir, "thread-1")
	if res.State != Merged {
		t.Fatalf("Merge state = %s, want merged", res.State)
	}
	for _, f := range res.Files {
		switch f.Path {
		case ".env", "shared", "shared/data.txt", ".setup-ok":
			t.Errorf("setup output %q was merged", f.Path)
		}
	}
	if got := readFile(t, dir, "agent.txt"); got != "agent change\n" {
		t.Errorf("agent.txt = %q, want merged agent change", got)
	}
	if got := readFile(t, dir, ".env"); got != "SECRET=1\n" {
		t.Errorf("project .env = %q, want unchanged", got)
	}
	if info, err := os.Lstat(filepath.Join(dir, "shared")); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		t.Errorf("project shared should remain a real folder: info=%v err=%v", info, err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".setup-ok")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("project .setup-ok exists (err %v), want setup output excluded", err)
	}
}

// A copy or link target already in the worktree baseline tree (from tracked
// files or from the project folder snapshot) is skipped and never excluded, so
// an agent edit to the same path still merges into the project folder.
func TestSetupSkipsCopyAndLinkOfBaselinePaths(t *testing.T) {
	requireGit(t)
	for _, tc := range []struct {
		name string
		step SetupStep
		path string
	}{
		{"link tracked folder", SetupStep{Kind: SetupLink, Path: "shared"}, "shared"},
		{"copy tracked file", SetupStep{Kind: SetupCopy, Path: "config/app.ini"}, "config/app.ini"},
		{"copy untracked snapshot file", SetupStep{Kind: SetupCopy, Path: ".env"}, ".env"},
		{"link untracked snapshot folder", SetupStep{Kind: SetupLink, Path: "vendor"}, "vendor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := newRepo(t)
			writeFile(t, dir, "shared/data.txt", "project data\n")
			writeFile(t, dir, "config/app.ini", "mode=1\n")
			commitAll(t, dir, "initial")
			// Untracked and not gitignored: the project folder snapshot puts
			// them into the worktree baseline tree.
			writeFile(t, dir, ".env", "SECRET=1\n")
			writeFile(t, dir, "vendor/pkg/readme.txt", "vendor\n")
			m := newManager(t)
			start, err := checkpoint.Take(context.Background(), dir, "", "snapshot")
			if err != nil {
				t.Fatalf("checkpoint.Take: %v", err)
			}
			wt := ensureThread(t, m, dir, "proj", "thread-1", start.Commit)
			agentFile := tc.path
			if tc.path == "shared" {
				agentFile = "shared/data.txt"
			} else if tc.path == "vendor" {
				agentFile = "vendor/pkg/readme.txt"
			}
			original := readFile(t, wt.WorkDir, agentFile)
			// The project folder changed after the snapshot: skip must keep
			// the worktree baseline value, not overwrite it.
			writeFile(t, dir, agentFile, "changed\n")

			var out strings.Builder
			if _, err := RunSetup(context.Background(), SetupOptions{
				ProjectDir: dir,
				WorkDir:    wt.WorkDir,
				Steps:      []SetupStep{tc.step},
				Emit:       func(s string) { out.WriteString(s) },
			}); err != nil {
				t.Fatalf("RunSetup: %v\n%s", err, out.String())
			}
			wantSkip := "skipped (already in the worktree from the project folder snapshot)"
			if !strings.Contains(out.String(), tc.path) || !strings.Contains(out.String(), wantSkip) {
				t.Errorf("setup output = %q, want skip line for %s", out.String(), tc.path)
			}
			if paths := setupExcludes(context.Background(), wt.WorkDir); containsPath(paths, tc.path) {
				t.Errorf("setup excludes = %v, must not exclude baseline %s", paths, tc.path)
			}
			if tc.step.Kind == SetupLink {
				info, err := os.Lstat(filepath.Join(wt.WorkDir, "shared"))
				if tc.path == "shared" && (err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0) {
					t.Errorf("worktree shared = %v err %v, want unchanged real folder", info, err)
				}
				if tc.path == "vendor" {
					if info, err := os.Lstat(filepath.Join(wt.WorkDir, "vendor")); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
						t.Errorf("worktree vendor = %v err %v, want snapshot folder, not a link", info, err)
					}
				}
			}

			if got := readFile(t, wt.WorkDir, agentFile); got != original {
				t.Errorf("worktree %s = %q, want baseline %q unchanged by skip", agentFile, got, original)
			}
			// Put the project folder back to the baseline value so only the
			// agent edit differs: the merge must keep that edit.
			writeFile(t, dir, agentFile, original)
			writeFile(t, wt.WorkDir, agentFile, "agent edit\n")
			res := mergeThread(t, m, dir, "thread-1")
			if res.State != Merged {
				t.Fatalf("Merge state = %s, want merged", res.State)
			}
			if got := readFile(t, dir, agentFile); got != "agent edit\n" {
				t.Errorf("project %s = %q, want agent edit merged", agentFile, got)
			}
		})
	}
}

// A run step that changes a tracked baseline file fails the setup with the path
// in the reason and never adds it to the excludes, so an agent edit to the same
// file still merges into the project folder.
func TestRunSetupRejectsTrackedFileChange(t *testing.T) {
	requireGit(t)
	dir := newRepo(t)
	writeFile(t, dir, "lock.txt", "v1\n")
	writeFile(t, dir, "base.txt", "base\n")
	commitAll(t, dir, "initial")
	m := newManager(t)
	wt := ensureThread(t, m, dir, "proj", "thread-1", gitRun(t, dir, "rev-parse", "HEAD"))

	var out strings.Builder
	ran, err := RunSetup(context.Background(), SetupOptions{
		ProjectDir: dir,
		WorkDir:    wt.WorkDir,
		Steps:      []SetupStep{{Kind: SetupRun, Command: "echo v2 > lock.txt"}},
		Emit:       func(s string) { out.WriteString(s) },
	})
	if err == nil || !strings.Contains(err.Error(), "tracked") || !strings.Contains(err.Error(), "lock.txt") {
		t.Fatalf("RunSetup error = %v (ran=%v), want tracked lock.txt rejected\n%s", err, ran, out.String())
	}
	if !ran {
		t.Errorf("RunSetup ran = false, want true")
	}
	if !strings.Contains(out.String(), "lock.txt") {
		t.Errorf("setup output missing lock.txt reason:\n%s", out.String())
	}
	st, err := loadSetupState(context.Background(), wt.WorkDir)
	if err != nil {
		t.Fatalf("load setup state: %v", err)
	}
	if st.Done {
		t.Errorf("setup state Done = true after tracked change, want false")
	}
	if paths := setupExcludes(context.Background(), wt.WorkDir); containsPath(paths, "lock.txt") {
		t.Errorf("setup excludes = %v, must not exclude tracked lock.txt", paths)
	}
	if got := readFile(t, wt.WorkDir, "lock.txt"); got != "v2\n" {
		t.Errorf("worktree lock.txt = %q, want run output v2", got)
	}

	writeFile(t, wt.WorkDir, "lock.txt", "agent edit\n")
	writeFile(t, wt.WorkDir, "base.txt", "agent base\n")
	res := mergeThread(t, m, dir, "thread-1")
	if res.State != Merged {
		t.Fatalf("Merge state = %s, want merged", res.State)
	}
	mergedLock := false
	for _, f := range res.Files {
		if f.Path == "lock.txt" {
			mergedLock = true
		}
	}
	if !mergedLock {
		t.Errorf("merge files = %+v, want lock.txt included", res.Files)
	}
	if got := readFile(t, dir, "lock.txt"); got != "agent edit\n" {
		t.Errorf("project lock.txt = %q, want agent edit merged", got)
	}
	if got := readFile(t, dir, "base.txt"); got != "agent base\n" {
		t.Errorf("project base.txt = %q, want agent base merged", got)
	}
}

func containsPath(paths []string, want string) bool {
	for _, p := range paths {
		if p == want {
			return true
		}
	}
	return false
}
