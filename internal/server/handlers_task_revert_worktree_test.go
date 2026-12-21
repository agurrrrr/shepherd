package server

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	entTask "github.com/agurrrrr/shepherd/ent/task"
	entThread "github.com/agurrrrr/shepherd/ent/thread"
	"github.com/agurrrrr/shepherd/internal/checkpoint"
	"github.com/agurrrrr/shepherd/internal/db"
)

// An unmerged worktree task whose worktree was already removed has nothing
// left to revert, so it fails with a clear worktree reason. A task that
// checkpointed in its project folder — every task of a parallelism-1 project —
// reverts as before.
func TestHandleRevertTaskWorktreeRunRejected(t *testing.T) {
	withServerTestDB(t)
	ctx := context.Background()

	repo := t.TempDir()
	gitOutputAt(t, repo, "init", "-q", "-b", "main")
	gitOutputAt(t, repo, "config", "user.name", "test")
	gitOutputAt(t, repo, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("line one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOutputAt(t, repo, "add", "base.txt")
	gitOutputAt(t, repo, "commit", "-m", "initial")

	snap, err := checkpoint.Take(ctx, repo, "", "test snapshot")
	if err != nil {
		t.Fatal(err)
	}
	proj := db.Client().Project.Create().SetName("wt").SetPath(repo).SaveX(ctx)

	// The worktree stand-in: a folder that is not the project folder.
	worktreeDir := filepath.Join(t.TempDir(), "thread-1-worktree")
	task := db.Client().Task.Create().
		SetPrompt("worktree run").
		SetStatus(entTask.StatusCompleted).
		SetProject(proj).
		SetCheckpointDir(worktreeDir).
		SetCheckpointStart(snap.Commit).
		SetCheckpointEnd(snap.Commit).
		SaveX(ctx)

	app := newRevertApp(t)
	code, payload, _ := postRevert(t, app, task.ID, "revert", "")
	if code != http.StatusBadRequest {
		t.Fatalf("revert of a worktree task: code = %d, want 400", code)
	}
	if msg, _ := payload["message"].(string); !strings.Contains(msg, "worktree") {
		t.Errorf("message = %q, want the worktree reason", msg)
	}
}

func TestHandleRevertTaskProjectFolderRunStillWorks(t *testing.T) {
	withServerTestDB(t)
	ctx := context.Background()

	repo := t.TempDir()
	gitOutputAt(t, repo, "init", "-q", "-b", "main")
	gitOutputAt(t, repo, "config", "user.name", "test")
	gitOutputAt(t, repo, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("line one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOutputAt(t, repo, "add", "base.txt")
	gitOutputAt(t, repo, "commit", "-m", "initial")

	snap, err := checkpoint.Take(ctx, repo, "", "test snapshot")
	if err != nil {
		t.Fatal(err)
	}
	proj := db.Client().Project.Create().SetName("plain").SetPath(repo).SetParallelism(1).SaveX(ctx)
	task := db.Client().Task.Create().
		SetPrompt("project folder run").
		SetStatus(entTask.StatusCompleted).
		SetProject(proj).
		SetCheckpointDir(repo).
		SetCheckpointStart(snap.Commit).
		SetCheckpointEnd(snap.Commit).
		SaveX(ctx)

	app := newRevertApp(t)
	code, _, _ := postRevert(t, app, task.ID, "revert", `{"dry_run":true}`)
	if code != http.StatusOK {
		t.Fatalf("revert preview of a project-folder task: code = %d, want 200", code)
	}
}

func newWorktreeTaskRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	gitOutputAt(t, repo, "init", "-q", "-b", "main")
	gitOutputAt(t, repo, "config", "user.name", "test")
	gitOutputAt(t, repo, "config", "user.email", "test@example.com")
	for name, body := range map[string]string{"a.txt": "a0\n", "b.txt": "b0\n"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitOutputAt(t, repo, "add", ".")
	gitOutputAt(t, repo, "commit", "-qm", "initial")
	return repo
}

func addTestWorktree(t *testing.T, repo, branch string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "wt")
	gitOutputAt(t, repo, "worktree", "add", "-q", "-b", branch, path, "HEAD")
	return path
}

func setupMergedWorktreeTask(t *testing.T, name string) (repo string, projID, threadID, taskID int) {
	t.Helper()
	ctx := context.Background()
	repo = newWorktreeTaskRepo(t)
	proj := db.Client().Project.Create().
		SetName(name).SetPath(repo).SetParallelism(2).SaveX(ctx)
	thread := db.Client().Thread.Create().
		SetKind(entThread.KindChat).SetTitle("A").SetProject(proj).SaveX(ctx)

	wt := addTestWorktree(t, repo, "shepherd/thread-a")
	start, err := checkpoint.Take(ctx, wt, "", "start")
	if err != nil {
		t.Fatalf("start snapshot: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt, "a.txt"), []byte("a1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	end, err := checkpoint.Take(ctx, wt, "", "end")
	if err != nil {
		t.Fatalf("end snapshot: %v", err)
	}
	pre, err := checkpoint.Take(ctx, repo, "", "merge pre")
	if err != nil {
		t.Fatalf("merge pre: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	post, err := checkpoint.Take(ctx, repo, "", "merge post")
	if err != nil {
		t.Fatalf("merge post: %v", err)
	}
	task := db.Client().Task.Create().
		SetPrompt("merged worktree task").
		SetStatus(entTask.StatusCompleted).
		SetProject(proj).
		SetThread(thread).
		SetCheckpointDir(wt).
		SetCheckpointStart(start.Commit).
		SetCheckpointEnd(end.Commit).
		SetMergedAt(time.Now()).
		SetMergePre(pre.Commit).
		SetMergePost(post.Commit).
		SaveX(ctx)
	if err := checkpoint.RecordTaskRef(ctx, repo, task.ID, "merge-pre", pre.Commit); err != nil {
		t.Fatalf("record merge-pre: %v", err)
	}
	if err := checkpoint.RecordTaskRef(ctx, repo, task.ID, "merge-post", post.Commit); err != nil {
		t.Fatalf("record merge-post: %v", err)
	}
	gitOutputAt(t, repo, "worktree", "remove", "--force", wt)
	return repo, proj.ID, thread.ID, task.ID
}

func TestHandleRevertTask_MergedWorktreeRevertsOnlyTaskChangeAndUndo(t *testing.T) {
	withServerTestDB(t)
	repo, _, _, taskID := setupMergedWorktreeTask(t, "merged-wt")

	// Another conversation merged its change after this task, and the user
	// has an uncommitted file: both must survive the revert.
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("b1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "user.txt"), []byte("user\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	app := newRevertApp(t)
	code, _, body := postRevert(t, app, taskID, "revert", `{"dry_run":false}`)
	if code != http.StatusOK {
		t.Fatalf("revert status = %d body=%s", code, body)
	}
	if got := readFile(t, filepath.Join(repo, "a.txt")); got != "a0\n" {
		t.Errorf("a.txt after revert = %q, want a0", got)
	}
	if got := readFile(t, filepath.Join(repo, "b.txt")); got != "b1\n" {
		t.Errorf("b.txt after revert = %q, want the other conversation's merge kept", got)
	}
	if got := readFile(t, filepath.Join(repo, "user.txt")); got != "user\n" {
		t.Errorf("user.txt after revert = %q, want the uncommitted file kept", got)
	}

	code, _, body = postRevert(t, app, taskID, "revert/undo", `{}`)
	if code != http.StatusOK {
		t.Fatalf("undo status = %d body=%s", code, body)
	}
	if got := readFile(t, filepath.Join(repo, "a.txt")); got != "a1\n" {
		t.Errorf("a.txt after undo = %q, want a1", got)
	}
	if got := readFile(t, filepath.Join(repo, "b.txt")); got != "b1\n" {
		t.Errorf("b.txt after undo = %q, want b1", got)
	}
	if got := readFile(t, filepath.Join(repo, "user.txt")); got != "user\n" {
		t.Errorf("user.txt after undo = %q, want user", got)
	}
}

func TestHandleRevertTask_UnmergedWorktreeRevertsOnlyWorktree(t *testing.T) {
	withServerTestDB(t)
	ctx := context.Background()
	repo := newWorktreeTaskRepo(t)
	proj := db.Client().Project.Create().
		SetName("unmerged-wt").SetPath(repo).SetParallelism(2).SaveX(ctx)
	thread := db.Client().Thread.Create().
		SetKind(entThread.KindChat).SetTitle("A").SetProject(proj).SaveX(ctx)
	otherThread := db.Client().Thread.Create().
		SetKind(entThread.KindChat).SetTitle("B").SetProject(proj).SaveX(ctx)
	wt := addTestWorktree(t, repo, "shepherd/thread-u")

	start, err := checkpoint.Take(ctx, wt, "", "start")
	if err != nil {
		t.Fatalf("start snapshot: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt, "a.txt"), []byte("a1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	end, err := checkpoint.Take(ctx, wt, "", "end")
	if err != nil {
		t.Fatalf("end snapshot: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "user.txt"), []byte("user\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	task := db.Client().Task.Create().
		SetPrompt("unmerged worktree task").
		SetStatus(entTask.StatusFailed).
		SetProject(proj).
		SetThread(thread).
		SetCheckpointDir(wt).
		SetCheckpointStart(start.Commit).
		SetCheckpointEnd(end.Commit).
		SaveX(ctx)

	// A task of another conversation running in its own worktree does not
	// block a revert in this conversation's worktree.
	running := db.Client().Task.Create().
		SetPrompt("other thread running").
		SetStatus(entTask.StatusRunning).
		SetProject(proj).
		SetThread(otherThread).
		SetCheckpointDir(filepath.Join(t.TempDir(), "other-worktree")).
		SaveX(ctx)

	app := newRevertApp(t)
	code, _, body := postRevert(t, app, task.ID, "revert", `{"dry_run":false}`)
	if code != http.StatusOK {
		t.Fatalf("revert status = %d body=%s", code, body)
	}
	if got := readFile(t, filepath.Join(wt, "a.txt")); got != "a0\n" {
		t.Errorf("worktree a.txt = %q, want a0", got)
	}
	if got := readFile(t, filepath.Join(repo, "a.txt")); got != "a0\n" {
		t.Errorf("project a.txt = %q, want the project folder untouched", got)
	}
	if got := readFile(t, filepath.Join(repo, "user.txt")); got != "user\n" {
		t.Errorf("project user.txt = %q, want untouched", got)
	}

	code, _, body = postRevert(t, app, task.ID, "revert/undo", `{}`)
	if code != http.StatusOK {
		t.Fatalf("undo status = %d body=%s", code, body)
	}
	if got := readFile(t, filepath.Join(wt, "a.txt")); got != "a1\n" {
		t.Errorf("worktree a.txt after undo = %q, want a1", got)
	}

	// Now a task of the same conversation is running: the worktree revert is
	// refused and leaves the worktree unchanged.
	db.Client().Task.UpdateOneID(running.ID).
		SetThread(thread).ExecX(ctx)
	code, payload, body := postRevert(t, app, task.ID, "revert", `{"dry_run":false}`)
	if code != http.StatusConflict {
		t.Fatalf("same-thread running revert status = %d body=%s, want 409", code, body)
	}
	if msg, _ := payload["message"].(string); !strings.Contains(msg, "실행 중") && !strings.Contains(strings.ToLower(msg), "running") {
		t.Errorf("message = %q, want a running-task hint", msg)
	}
	if got := readFile(t, filepath.Join(wt, "a.txt")); got != "a1\n" {
		t.Errorf("blocked revert changed worktree a.txt = %q", got)
	}
}

func TestHandleRevertTask_MergedWorktreeAllowedWhileOtherConversationRuns(t *testing.T) {
	withServerTestDB(t)
	ctx := context.Background()
	repo, projID, _, taskID := setupMergedWorktreeTask(t, "merged-running")
	threadB := db.Client().Thread.Create().
		SetKind(entThread.KindChat).SetTitle("B").SetProjectID(projID).SaveX(ctx)
	db.Client().Task.Create().
		SetPrompt("other conversation running").
		SetStatus(entTask.StatusRunning).
		SetProjectID(projID).
		SetThreadID(threadB.ID).
		SetCheckpointDir(filepath.Join(t.TempDir(), "thread-b-worktree")).
		SaveX(ctx)

	code, _, body := postRevert(t, newRevertApp(t), taskID, "revert", `{"dry_run":false}`)
	if code != http.StatusOK {
		t.Fatalf("revert status = %d body=%s, want 200 while another conversation runs", code, body)
	}
	if got := readFile(t, filepath.Join(repo, "a.txt")); got != "a0\n" {
		t.Errorf("a.txt after revert = %q, want a0", got)
	}
}

func TestHandleRevertTask_MergedWorktreeBlockedByProjectFolderRun(t *testing.T) {
	withServerTestDB(t)
	ctx := context.Background()
	repo, projID, _, taskID := setupMergedWorktreeTask(t, "merged-direct-running")
	threadB := db.Client().Thread.Create().
		SetKind(entThread.KindChat).SetTitle("B").SetProjectID(projID).SaveX(ctx)
	db.Client().Task.Create().
		SetPrompt("direct project folder run").
		SetStatus(entTask.StatusRunning).
		SetProjectID(projID).
		SetThreadID(threadB.ID).
		SetCheckpointDir(repo).
		SaveX(ctx)

	code, _, body := postRevert(t, newRevertApp(t), taskID, "revert", `{"dry_run":false}`)
	if code != http.StatusConflict {
		t.Fatalf("revert status = %d body=%s, want 409", code, body)
	}
	if got := readFile(t, filepath.Join(repo, "a.txt")); got != "a1\n" {
		t.Errorf("blocked revert changed a.txt = %q", got)
	}
}
