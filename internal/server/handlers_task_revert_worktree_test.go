package server

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	entTask "github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/internal/checkpoint"
	"github.com/agurrrrr/shepherd/internal/db"
)

// Revert of a worktree run (#18): a task whose checkpoint folder differs from
// its project folder ran in a conversation worktree and is refused with a
// clear reason until stage 3 (issue #20). A task that checkpointed in its
// project folder — every task of a parallelism-1 project — reverts as before.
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
