package taskchanges

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	entsql "entgo.io/ent/dialect/sql"
	_ "modernc.org/sqlite"

	"github.com/agurrrrr/shepherd/ent"
	"github.com/agurrrrr/shepherd/internal/checkpoint"
	"github.com/agurrrrr/shepherd/internal/db"
)

func newTaskChangesTestDB(t *testing.T) *ent.Client {
	t.Helper()
	name := strings.ReplaceAll(t.Name(), "/", "_")
	sqlDB, err := sql.Open("sqlite", "file:"+name+"?mode=memory&cache=shared&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB("sqlite3", sqlDB)))
	if err := client.Schema.Create(context.Background()); err != nil {
		t.Fatalf("schema: %v", err)
	}
	prevClient := db.ReplaceClient(client)
	prevRaw := db.ReplaceRawDB(sqlDB)
	t.Cleanup(func() {
		db.ReplaceClient(prevClient)
		db.ReplaceRawDB(prevRaw)
		client.Close()
	})
	return client
}

func runChangesTestGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func newChangesBundleRepo(t *testing.T, dir, initial string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	runChangesTestGit(t, dir, "init", "-q")
	runChangesTestGit(t, dir, "config", "core.autocrlf", "false")
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}
	runChangesTestGit(t, dir, "add", "f.txt")
	runChangesTestGit(t, dir, "commit", "-q", "-m", "initial")
}

func takeChangesSnapshot(t *testing.T, dir, message string) *checkpoint.Snapshot {
	t.Helper()
	snap, err := checkpoint.Take(context.Background(), dir, "", message)
	if err != nil {
		t.Fatalf("snapshot %s: %v", dir, err)
	}
	return snap
}

func buildBundleFixture(t *testing.T, change map[string]string, withTree bool) (string, *ent.Task) {
	t.Helper()
	root := t.TempDir()
	names := []string{"api", "docs", "web"}
	starts := map[string]*checkpoint.Snapshot{}
	for _, name := range names {
		dir := filepath.Join(root, name)
		newChangesBundleRepo(t, dir, "base\n")
		starts[name] = takeChangesSnapshot(t, dir, name+" start")
	}
	for name, content := range change {
		if err := os.WriteFile(filepath.Join(root, name, "f.txt"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	snaps := make([]checkpoint.RepositorySnapshot, 0, len(names))
	for _, name := range names {
		dir := filepath.Join(root, name)
		end := takeChangesSnapshot(t, dir, name+" end")
		snap := checkpoint.RepositorySnapshot{
			Name:  name,
			Start: starts[name].Commit,
			End:   end.Commit,
		}
		if withTree {
			snap.StartTree = starts[name].Tree
			snap.StartHead = starts[name].Head
			snap.EndTree = end.Tree
			snap.EndHead = end.Head
		}
		snaps = append(snaps, snap)
	}
	client := newTaskChangesTestDB(t)
	ctx := context.Background()
	proj := client.Project.Create().SetName("bundle").SetPath(root).SaveX(ctx)
	task := client.Task.Create().
		SetPrompt("bundle work").
		SetStatus("completed").
		SetProject(proj).
		SetCheckpointDir(root).
		SetRepositorySnapshots(snaps).
		SaveX(ctx)
	return root, task
}

func TestBuildBundleSkipsMissingUnchangedRepository(t *testing.T) {
	root, task := buildBundleFixture(t, map[string]string{"api": "task\n"}, true)
	if err := os.RemoveAll(filepath.Join(root, "docs")); err != nil {
		t.Fatal(err)
	}

	cs := Build(context.Background(), task, false)
	if !cs.Available {
		t.Fatalf("changes unavailable: %q (%s)", cs.Reason, cs.CheckpointError)
	}
	if len(cs.Files) != 1 || cs.Files[0].Path != "api/f.txt" {
		t.Fatalf("files = %+v, want only api/f.txt", cs.Files)
	}
	if len(cs.RepositoriesMissing) != 0 {
		t.Errorf("missing = %v, want none", cs.RepositoriesMissing)
	}
	names := map[string]bool{}
	for _, repo := range cs.Repositories {
		names[repo.Name] = true
	}
	if names["docs"] {
		t.Errorf("repositories = %+v, want missing unchanged docs skipped", cs.Repositories)
	}
	if !names["api"] || !names["web"] {
		t.Errorf("repositories = %+v, want api and web", cs.Repositories)
	}
	diff, err := cs.FileDiff(context.Background(), "api/f.txt")
	if err != nil {
		t.Fatalf("FileDiff: %v", err)
	}
	if !strings.Contains(diff, "+task") {
		t.Errorf("diff = %q, want the api change", diff)
	}
}

func TestBuildBundleShowsRemainingFilesAndMissingChangedRepository(t *testing.T) {
	root, task := buildBundleFixture(t, map[string]string{"api": "api task\n", "docs": "docs task\n"}, true)
	if err := os.RemoveAll(filepath.Join(root, "docs")); err != nil {
		t.Fatal(err)
	}

	cs := Build(context.Background(), task, false)
	if !cs.Available {
		t.Fatalf("changes unavailable: %q (%s)", cs.Reason, cs.CheckpointError)
	}
	if len(cs.Files) != 1 || cs.Files[0].Path != "api/f.txt" {
		t.Fatalf("files = %+v, want the remaining api/f.txt", cs.Files)
	}
	if len(cs.RepositoriesMissing) != 1 || cs.RepositoriesMissing[0] != "docs" {
		t.Fatalf("missing = %v, want [docs]", cs.RepositoriesMissing)
	}
}

func TestBuildBundleExcludesMissingRepositoryFromFilesModifiedMismatch(t *testing.T) {
	root, task := buildBundleFixture(t, map[string]string{"api": "api task\n", "docs": "docs task\n"}, true)
	ctx := context.Background()
	if _, err := db.Client().Task.UpdateOneID(task.ID).
		SetFilesModified([]string{"api/f.txt", "docs/f.txt"}).
		Save(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "docs")); err != nil {
		t.Fatal(err)
	}
	updated, err := db.Client().Task.Get(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}

	cs := Build(ctx, updated, false)
	if !cs.Available {
		t.Fatalf("changes unavailable: %q (%s)", cs.Reason, cs.CheckpointError)
	}
	if len(cs.RepositoriesMissing) != 1 || cs.RepositoriesMissing[0] != "docs" {
		t.Fatalf("missing = %v, want [docs]", cs.RepositoriesMissing)
	}
	if len(cs.FilesModifiedMismatch) != 0 {
		t.Fatalf("mismatch = %v, want none for the missing repository's path", cs.FilesModifiedMismatch)
	}
}

func TestBuildBundlePatchWhenAllRepositoriesAreGone(t *testing.T) {
	root, task := buildBundleFixture(t, map[string]string{"docs": "docs task\n"}, true)
	for _, name := range []string{"api", "docs", "web"} {
		if err := os.RemoveAll(filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}

	cs := Build(context.Background(), task, false)
	if !cs.Available {
		t.Fatalf("changes unavailable: %q (%s)", cs.Reason, cs.CheckpointError)
	}
	if len(cs.RepositoriesMissing) != 1 || cs.RepositoriesMissing[0] != "docs" {
		t.Fatalf("missing = %v, want [docs]", cs.RepositoriesMissing)
	}
	patch, truncated, err := cs.Patch(context.Background(), 0)
	if err != nil {
		t.Fatalf("Patch: %v", err)
	}
	if truncated || patch != "" {
		t.Fatalf("patch = %q truncated=%v, want empty patch", patch, truncated)
	}
}

func TestBuildBundleTreatsUnknownSnapshotMetadataAsMissing(t *testing.T) {
	root, task := buildBundleFixture(t, map[string]string{"api": "api task\n"}, false)
	if err := os.RemoveAll(filepath.Join(root, "docs")); err != nil {
		t.Fatal(err)
	}

	cs := Build(context.Background(), task, false)
	if !cs.Available {
		t.Fatalf("changes unavailable: %q (%s)", cs.Reason, cs.CheckpointError)
	}
	if len(cs.Files) != 1 || cs.Files[0].Path != "api/f.txt" {
		t.Fatalf("files = %+v, want api/f.txt", cs.Files)
	}
	if len(cs.RepositoriesMissing) != 1 || cs.RepositoriesMissing[0] != "docs" {
		t.Fatalf("missing = %v, want [docs] when tree metadata is absent", cs.RepositoriesMissing)
	}
}
