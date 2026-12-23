package queue

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	_ "modernc.org/sqlite"

	"github.com/agurrrrr/shepherd/ent"
	entTask "github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/worktree"
)

func TestBeginFinishBundleCheckpointRecordsTreesAndHeads(t *testing.T) {
	setCheckpointEnabled(t, true)
	client := withTestDB(t)
	ctx := context.Background()
	root := t.TempDir()
	for _, name := range []string{"api", "docs"} {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		newCheckpointGit(t, dir, "init", "-q")
		if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("base\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		newCheckpointGit(t, dir, "add", "f.txt")
		newCheckpointGit(t, dir, "commit", "-q", "-m", "initial")
	}
	layout, err := worktree.Classify(ctx, root)
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	created := client.Task.Create().
		SetPrompt("bundle task").
		SetStatus(entTask.StatusRunning).
		SaveX(ctx)
	if _, err := beginBundleCheckpoint(ctx, created.ID, root, layout, nil); err != nil {
		t.Fatalf("beginBundleCheckpoint: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "api", "f.txt"), []byte("task\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	task := client.Task.GetX(ctx, created.ID)
	if err := finishBundleCheckpoint(ctx, created.ID, root, task.RepositorySnapshots, nil); err != nil {
		t.Fatalf("finishBundleCheckpoint: %v", err)
	}
	task = client.Task.GetX(ctx, created.ID)
	if len(task.RepositorySnapshots) != 2 {
		t.Fatalf("snapshots = %+v, want api and docs", task.RepositorySnapshots)
	}
	for _, snap := range task.RepositorySnapshots {
		if snap.StartTree == "" || snap.EndTree == "" || snap.Start == "" || snap.End == "" {
			t.Errorf("snapshot %s missing metadata: %+v", snap.Name, snap)
			continue
		}
		unchanged, known := snap.StartEndUnchanged()
		wantUnchanged := snap.Name == "docs"
		if !known || unchanged != wantUnchanged {
			t.Errorf("%s unchanged=%v known=%v, want %v/true", snap.Name, unchanged, known, wantUnchanged)
		}
	}
}

func newCheckpointGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestRecordTaskMergeBundleKeepsSnapshotsWhenTaskReadFails(t *testing.T) {
	ctx := context.Background()
	name := strings.ReplaceAll(t.Name(), "/", "_")
	sqlDB, err := sql.Open("sqlite", "file:"+name+"?mode=memory&cache=shared&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB("sqlite3", sqlDB)))
	if err := client.Schema.Create(ctx); err != nil {
		t.Fatalf("schema: %v", err)
	}
	prevClient := db.ReplaceClient(client)
	prevRaw := db.ReplaceRawDB(sqlDB)
	t.Cleanup(func() {
		db.ReplaceClient(prevClient)
		db.ReplaceRawDB(prevRaw)
		client.Close()
	})

	task := client.Task.Create().
		SetPrompt("merged task").
		SetStatus(entTask.StatusCompleted).
		SaveX(ctx)
	if _, err := sqlDB.ExecContext(ctx,
		`UPDATE tasks SET repository_snapshots = ? WHERE id = ?`, "{not json", task.ID); err != nil {
		t.Fatalf("corrupt snapshots column: %v", err)
	}
	var before string
	if err := sqlDB.QueryRowContext(ctx,
		`SELECT repository_snapshots FROM tasks WHERE id = ?`, task.ID).Scan(&before); err != nil {
		t.Fatalf("read before: %v", err)
	}

	recordTaskMergeBundle(ctx, t.TempDir(), task.ID,
		[]worktree.RepositoryResult{{Name: "api", Pre: "aaaa", Post: "bbbb"}}, time.Now())

	var after string
	var mergedAt sql.NullString
	if err := sqlDB.QueryRowContext(ctx,
		`SELECT repository_snapshots, merged_at FROM tasks WHERE id = ?`, task.ID).Scan(&after, &mergedAt); err != nil {
		t.Fatalf("read after: %v", err)
	}
	if after != before {
		t.Fatalf("repository_snapshots = %q, want unchanged %q", after, before)
	}
	if mergedAt.Valid {
		t.Errorf("merged_at = %q, want unset after a failed task read", mergedAt.String)
	}
}
