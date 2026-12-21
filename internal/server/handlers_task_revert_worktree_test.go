package server

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"

	"github.com/agurrrrr/shepherd/ent"
	entSheep "github.com/agurrrrr/shepherd/ent/sheep"
	entTask "github.com/agurrrrr/shepherd/ent/task"
	entThread "github.com/agurrrrr/shepherd/ent/thread"
	"github.com/agurrrrr/shepherd/internal/checkpoint"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/queue"
	"github.com/agurrrrr/shepherd/internal/worker"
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

func waitServerTaskSettled(t *testing.T, id int) *ent.Task {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		row, err := db.Client().Task.Get(context.Background(), id)
		if err == nil && (row.Status == entTask.StatusCompleted ||
			row.Status == entTask.StatusFailed || row.Status == entTask.StatusStopped) {
			return row
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("task #%d did not settle", id)
	return nil
}

// A failed task leaves its change in the worktree; the next task of the same
// conversation merges both. The earlier task gets merged_at and a revert after
// the conversation state changes still changes the project folder only.
func TestHandleRevertTask_EarlierFailedTaskMergedByNextRevertsProject(t *testing.T) {
	withServerTestDB(t)
	ctx := context.Background()
	for key, val := range map[string]any{
		"default_provider":          "embedded",
		"max_concurrent_tasks":      0,
		"concurrency_limits":        map[string]int{},
		"provider_enabled_embedded": true,
		"task_checkpoint_enabled":   true,
		"wiki_auto_ingest":          false,
	} {
		prev := viper.Get(key)
		viper.Set(key, val)
		t.Cleanup(func() { viper.Set(key, prev) })
	}

	repo := newWorktreeTaskRepo(t)
	client := db.Client()
	proj := client.Project.Create().
		SetName("failed-next-merged").SetPath(repo).SetParallelism(2).SaveX(ctx)
	client.Sheep.Create().
		SetName("양순이").SetStatus(entSheep.StatusIdle).
		SetProvider(entSheep.ProviderEmbedded).SaveX(ctx)
	th := client.Thread.Create().
		SetKind(entThread.KindChat).SetTitle("A").SetProject(proj).SaveX(ctx)
	first := client.Task.Create().SetPrompt("will fail").
		SetStatus(entTask.StatusPending).SetProject(proj).SetThread(th).SaveX(ctx)
	second := client.Task.Create().SetPrompt("will merge").
		SetStatus(entTask.StatusPending).SetProject(proj).SetThread(th).SaveX(ctx)

	worker.SetEmbeddedExecutor(func(ctx context.Context, sheepName, projectPath, prompt string, opts worker.InteractiveOptions, _ context.CancelFunc, _ <-chan string) (*worker.ExecuteResult, error) {
		switch opts.TaskID {
		case first.ID:
			if err := os.WriteFile(filepath.Join(projectPath, "a.txt"), []byte("a1\n"), 0o644); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("first failed")
		case second.ID:
			if err := os.WriteFile(filepath.Join(projectPath, "b.txt"), []byte("b1\n"), 0o644); err != nil {
				return nil, err
			}
		}
		return &worker.ExecuteResult{Result: "done"}, nil
	})
	t.Cleanup(func() { worker.SetEmbeddedExecutor(nil) })

	p := queue.NewProcessor(time.Second)
	p.ProcessPendingNow()
	firstRow := waitServerTaskSettled(t, first.ID)
	if firstRow.Status != entTask.StatusFailed {
		t.Fatalf("first task status = %s, want failed", firstRow.Status)
	}
	if !firstRow.MergedAt.IsZero() {
		t.Fatalf("failed task merged_at = %v before any merge, want unset", firstRow.MergedAt)
	}

	p.ProcessPendingNow()
	secondRow := waitServerTaskSettled(t, second.ID)
	if secondRow.Status != entTask.StatusCompleted {
		t.Fatalf("second task status = %s (err %q), want completed", secondRow.Status, secondRow.Error)
	}
	firstRow = client.Task.GetX(ctx, first.ID)
	secondRow = client.Task.GetX(ctx, second.ID)
	for _, row := range []*ent.Task{firstRow, secondRow} {
		if row.MergedAt.IsZero() || row.MergePre == "" || row.MergePost == "" {
			t.Errorf("task #%d merge record = merged_at:%v pre:%q post:%q, want all set",
				row.ID, row.MergedAt, row.MergePre, row.MergePost)
		}
	}
	if got := readFile(t, filepath.Join(repo, "a.txt")); got != "a1\n" {
		t.Fatalf("project a.txt before revert = %q, want a1", got)
	}
	if got := readFile(t, filepath.Join(repo, "b.txt")); got != "b1\n" {
		t.Fatalf("project b.txt before revert = %q, want b1", got)
	}

	app := newRevertApp(t)
	for _, state := range []entThread.MergeState{entThread.MergeStateNone, entThread.MergeStateConflict} {
		update := client.Thread.UpdateOneID(th.ID).SetMergeState(state)
		if state == entThread.MergeStateConflict {
			update = update.SetMergeDetail("b.txt")
		} else {
			update = update.ClearMergeDetail()
		}
		update.ExecX(ctx)

		code, _, body := postRevert(t, app, first.ID, "revert", `{"dry_run":false}`)
		if code != http.StatusOK {
			t.Fatalf("revert with thread state %s: status = %d body=%s", state, code, body)
		}
		if got := readFile(t, filepath.Join(repo, "a.txt")); got != "a0\n" {
			t.Errorf("thread state %s: project a.txt after revert = %q, want a0", state, got)
		}
		if got := readFile(t, filepath.Join(repo, "b.txt")); got != "b1\n" {
			t.Errorf("thread state %s: project b.txt after revert = %q, want the later task's change kept", state, got)
		}

		code, _, body = postRevert(t, app, first.ID, "revert/undo", `{}`)
		if code != http.StatusOK {
			t.Fatalf("undo with thread state %s: status = %d body=%s", state, code, body)
		}
		if got := readFile(t, filepath.Join(repo, "a.txt")); got != "a1\n" {
			t.Errorf("thread state %s: project a.txt after undo = %q, want a1", state, got)
		}
	}
}
