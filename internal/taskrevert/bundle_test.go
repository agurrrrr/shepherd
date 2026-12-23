package taskrevert

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	entsql "entgo.io/ent/dialect/sql"
	_ "modernc.org/sqlite"

	"github.com/agurrrrr/shepherd/ent"
	entTask "github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/internal/checkpoint"
	"github.com/agurrrrr/shepherd/internal/db"
)

func newTaskRevertTestDB(t *testing.T) *ent.Client {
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

func runTestGit(t *testing.T, dir string, args ...string) {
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

func newBundleRepo(t *testing.T, dir, initial string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, dir, "init", "-q")
	runTestGit(t, dir, "config", "core.autocrlf", "false")
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, dir, "add", "f.txt")
	runTestGit(t, dir, "commit", "-q", "-m", "initial")
}

func takeSnapshot(t *testing.T, dir, message string) *checkpoint.Snapshot {
	t.Helper()
	snap, err := checkpoint.Take(context.Background(), dir, "", message)
	if err != nil {
		t.Fatalf("snapshot %s: %v", dir, err)
	}
	return snap
}

func writeRepoFile(t *testing.T, repo, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readRepoFile(t *testing.T, repo string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repo, "f.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

type bundleFixture struct {
	root   string
	api    string
	docs   string
	web    string
	snaps  []checkpoint.RepositorySnapshot
	client *ent.Client
	taskID int
}

func setupBundleFixture(t *testing.T, change map[string]string) *bundleFixture {
	t.Helper()
	root := t.TempDir()
	f := &bundleFixture{
		root:   root,
		api:    filepath.Join(root, "api"),
		docs:   filepath.Join(root, "docs"),
		web:    filepath.Join(root, "web"),
		client: newTaskRevertTestDB(t),
	}
	for _, repo := range []string{f.api, f.docs, f.web} {
		newBundleRepo(t, repo, "base\n")
	}
	names := []string{"api", "docs", "web"}
	starts := map[string]*checkpoint.Snapshot{}
	for _, name := range names {
		starts[name] = takeSnapshot(t, filepath.Join(root, name), name+" start")
	}
	for name, content := range change {
		writeRepoFile(t, filepath.Join(root, name), content)
	}
	ends := map[string]*checkpoint.Snapshot{}
	for _, name := range names {
		ends[name] = takeSnapshot(t, filepath.Join(root, name), name+" end")
		f.snaps = append(f.snaps, checkpoint.RepositorySnapshot{
			Name:      name,
			Start:     starts[name].Commit,
			End:       ends[name].Commit,
			StartTree: starts[name].Tree,
			StartHead: starts[name].Head,
			EndTree:   ends[name].Tree,
			EndHead:   ends[name].Head,
		})
	}
	ctx := context.Background()
	proj := f.client.Project.Create().SetName("bundle").SetPath(root).SaveX(ctx)
	task := f.client.Task.Create().
		SetPrompt("bundle work").
		SetStatus(entTask.StatusCompleted).
		SetProject(proj).
		SetCheckpointDir(root).
		SetRepositorySnapshots(f.snaps).
		SaveX(ctx)
	f.taskID = task.ID
	return f
}

func (f *bundleFixture) task(t *testing.T) *ent.Task {
	t.Helper()
	task, err := f.client.Task.Get(context.Background(), f.taskID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	return task
}

func TestBundleRevertSkipsMissingUnchangedRepositoryAndUndo(t *testing.T) {
	f := setupBundleFixture(t, map[string]string{"api": "task\n"})
	if err := os.RemoveAll(f.docs); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	preview, err := Revert(ctx, f.task(t), true)
	if err != nil {
		t.Fatalf("dry-run revert: %v", err)
	}
	if !preview.Changed || len(preview.Files) != 1 || preview.Files[0].Path != "api/f.txt" {
		t.Fatalf("preview = %+v, want api/f.txt changed", preview)
	}
	if got := readRepoFile(t, f.api); got != "task\n" {
		t.Fatalf("dry run changed api: %q", got)
	}

	reverted, err := Revert(ctx, f.task(t), false)
	if err != nil {
		t.Fatalf("revert: %v", err)
	}
	if !reverted.Changed {
		t.Fatalf("revert = %+v, want changed", reverted)
	}
	if got := readRepoFile(t, f.api); got != "base\n" {
		t.Fatalf("api after revert = %q, want base", got)
	}
	gotTask := f.task(t)
	for _, snap := range gotTask.RepositorySnapshots {
		if snap.Name == "api" && snap.RevertPre == "" {
			t.Error("api revert_pre was not saved")
		}
		if snap.Name == "docs" && snap.RevertPre != "" {
			t.Errorf("missing unchanged docs got revert_pre %q", snap.RevertPre)
		}
	}

	if _, err := Undo(ctx, gotTask); err != nil {
		t.Fatalf("undo: %v", err)
	}
	if got := readRepoFile(t, f.api); got != "task\n" {
		t.Fatalf("api after undo = %q, want task", got)
	}
	if !f.task(t).RevertedAt.IsZero() {
		t.Error("reverted_at was not cleared by undo")
	}
}

func TestBundleRevertRejectsMissingChangedRepositoryAllOrNothing(t *testing.T) {
	f := setupBundleFixture(t, map[string]string{"api": "api task\n", "docs": "docs task\n"})
	if err := os.RemoveAll(f.docs); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	_, err := Revert(ctx, f.task(t), true)
	var revertErr *Error
	if !errors.As(err, &revertErr) || revertErr.Status != 400 {
		t.Fatalf("dry-run error = %v, want 400", err)
	}
	if !strings.Contains(revertErr.Message, "docs") {
		t.Fatalf("message = %q, want the missing repository name", revertErr.Message)
	}

	_, err = Revert(ctx, f.task(t), false)
	if !errors.As(err, &revertErr) || revertErr.Status != 400 {
		t.Fatalf("revert error = %v, want 400", err)
	}
	if got := readRepoFile(t, f.api); got != "api task\n" {
		t.Fatalf("api after rejected revert = %q, want unchanged", got)
	}
	if !f.task(t).RevertedAt.IsZero() {
		t.Error("rejected revert saved reverted_at")
	}
}

func TestBundleRevertSkipsMissingRepositoryWithSameTreeAndNewHead(t *testing.T) {
	root := t.TempDir()
	api := filepath.Join(root, "api")
	docs := filepath.Join(root, "docs")
	web := filepath.Join(root, "web")
	repos := map[string]string{"api": api, "docs": docs, "web": web}
	for _, dir := range repos {
		newBundleRepo(t, dir, "base\n")
	}
	if err := os.WriteFile(filepath.Join(docs, "f.txt"), []byte("user change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	starts := map[string]*checkpoint.Snapshot{}
	for name, dir := range repos {
		starts[name] = takeSnapshot(t, dir, name+" start")
	}
	runTestGit(t, docs, "add", "f.txt")
	runTestGit(t, docs, "commit", "-q", "-m", "commit user change")
	writeRepoFile(t, api, "api task\n")

	client := newTaskRevertTestDB(t)
	ctx := context.Background()
	proj := client.Project.Create().SetName("bundle").SetPath(root).SaveX(ctx)
	snaps := make([]checkpoint.RepositorySnapshot, 0, len(repos))
	for _, name := range []string{"api", "docs", "web"} {
		dir := repos[name]
		end := takeSnapshot(t, dir, name+" end")
		snaps = append(snaps, checkpoint.RepositorySnapshot{
			Name:      name,
			Start:     starts[name].Commit,
			End:       end.Commit,
			StartTree: starts[name].Tree,
			StartHead: starts[name].Head,
			EndTree:   end.Tree,
			EndHead:   end.Head,
		})
	}
	task := client.Task.Create().
		SetPrompt("bundle work").
		SetStatus(entTask.StatusCompleted).
		SetProject(proj).
		SetCheckpointDir(root).
		SetRepositorySnapshots(snaps).
		SaveX(ctx)
	docsSnap := snaps[1]
	if docsSnap.StartTree != docsSnap.EndTree || docsSnap.StartHead == docsSnap.EndHead {
		t.Fatalf("docs snap = %+v, want same tree and different HEAD", docsSnap)
	}
	if err := os.RemoveAll(docs); err != nil {
		t.Fatal(err)
	}

	preview, err := Revert(ctx, task, true)
	if err != nil {
		t.Fatalf("dry-run revert: %v", err)
	}
	if !preview.Changed || len(preview.Files) != 1 || preview.Files[0].Path != "api/f.txt" {
		t.Fatalf("preview = %+v, want api/f.txt changed", preview)
	}
	if _, err := Revert(ctx, task, false); err != nil {
		t.Fatalf("revert: %v", err)
	}
	if got := readRepoFile(t, api); got != "base\n" {
		t.Fatalf("api after revert = %q, want base", got)
	}
	gotTask := client.Task.GetX(ctx, task.ID)
	if _, err := Undo(ctx, gotTask); err != nil {
		t.Fatalf("undo: %v", err)
	}
	if got := readRepoFile(t, api); got != "api task\n" {
		t.Fatalf("api after undo = %q, want api task", got)
	}
}

func TestBundleRevertConflictChangesNoRepository(t *testing.T) {
	f := setupBundleFixture(t, map[string]string{"api": "api task\n", "web": "web task\n"})
	writeRepoFile(t, f.api, "user edit\n")
	ctx := context.Background()

	_, err := Revert(ctx, f.task(t), true)
	var revertErr *Error
	if !errors.As(err, &revertErr) || revertErr.Status != 409 {
		t.Fatalf("dry-run conflict error = %v, want 409", err)
	}
	if len(revertErr.Conflicts) == 0 {
		t.Errorf("conflicts = %v, want api/f.txt", revertErr.Conflicts)
	}

	_, err = Revert(ctx, f.task(t), false)
	if !errors.As(err, &revertErr) || revertErr.Status != 409 {
		t.Fatalf("revert conflict error = %v, want 409", err)
	}
	if got := readRepoFile(t, f.api); got != "user edit\n" {
		t.Fatalf("api after conflict = %q, want user edit", got)
	}
	if got := readRepoFile(t, f.web); got != "web task\n" {
		t.Fatalf("web after conflict = %q, want unchanged task content", got)
	}
	if !f.task(t).RevertedAt.IsZero() {
		t.Error("conflicting revert saved reverted_at")
	}
}

func TestBundleUndoRejectsMissingRevertedRepositoryAllOrNothing(t *testing.T) {
	f := setupBundleFixture(t, map[string]string{"api": "api task\n", "web": "web task\n"})
	ctx := context.Background()
	if _, err := Revert(ctx, f.task(t), false); err != nil {
		t.Fatalf("revert: %v", err)
	}
	if got := readRepoFile(t, f.api); got != "base\n" {
		t.Fatalf("api after revert = %q", got)
	}
	if err := os.RemoveAll(f.web); err != nil {
		t.Fatal(err)
	}

	_, err := Undo(ctx, f.task(t))
	var revertErr *Error
	if !errors.As(err, &revertErr) || revertErr.Status != 400 {
		t.Fatalf("undo error = %v, want 400", err)
	}
	if !strings.Contains(revertErr.Message, "web") {
		t.Fatalf("message = %q, want the missing repository name", revertErr.Message)
	}
	if got := readRepoFile(t, f.api); got != "base\n" {
		t.Fatalf("api after rejected undo = %q, want still reverted", got)
	}
	if f.task(t).RevertedAt.IsZero() {
		t.Error("rejected undo cleared reverted_at")
	}
}

func TestBundleUndoSkipsMissingRepositoryWithoutRevertChange(t *testing.T) {
	f := setupBundleFixture(t, map[string]string{"api": "api task\n"})
	ctx := context.Background()
	if _, err := Revert(ctx, f.task(t), false); err != nil {
		t.Fatalf("revert: %v", err)
	}
	if err := os.RemoveAll(f.docs); err != nil {
		t.Fatal(err)
	}
	if _, err := Undo(ctx, f.task(t)); err != nil {
		t.Fatalf("undo with missing unchanged repository: %v", err)
	}
	if got := readRepoFile(t, f.api); got != "api task\n" {
		t.Fatalf("api after undo = %q, want task", got)
	}
}
