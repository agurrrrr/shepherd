package server

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"

	"github.com/agurrrrr/shepherd/ent"
	entProject "github.com/agurrrrr/shepherd/ent/project"
	entThread "github.com/agurrrrr/shepherd/ent/thread"
	"github.com/agurrrrr/shepherd/internal/db"
)

// Per-project parallelism (#18): GET reports the setting and whether the
// project folder can run worktrees; PATCH accepts it only within 1..8, needs
// a git repository for 2 or more, and refuses lowering to 1 while a thread
// holds unmerged changes.

func projectParallelApp(t *testing.T) *fiber.App {
	t.Helper()
	withServerTestDB(t)
	s := &Server{hub: NewSSEHub()}
	app := fiber.New()
	app.Get("/api/projects/:name", s.handleGetProject)
	app.Patch("/api/projects/:name", s.handleUpdateProject)
	return app
}

func newGitProjectFolder(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cmd := func(args ...string) {
		c := exec.Command("git", args...)
		c.Dir = dir
		c.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=tester", "GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=tester", "GIT_COMMITTER_EMAIL=tester@example.com")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	cmd("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("line one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd("add", "base.txt")
	cmd("commit", "-m", "initial")
	return dir
}

func strField(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// GET reports parallelism 1 by default and parallel_supported with a reason
// when the folder is not a git repository.
func TestProjectGetReportsParallelismAndSupport(t *testing.T) {
	app := projectParallelApp(t)
	ctx := context.Background()
	db.Client().Project.Create().SetName("plain").SetPath(t.TempDir()).SaveX(ctx)
	db.Client().Project.Create().SetName("git").SetPath(newGitProjectFolder(t)).SaveX(ctx)

	code, out := getJSON(t, app, "/api/projects/plain")
	if code != http.StatusOK {
		t.Fatalf("get plain: %d %v", code, out)
	}
	data := dataMap(out)
	if intField(data, "parallelism") != 1 {
		t.Errorf("parallelism = %v, want the default 1", data["parallelism"])
	}
	if supported, _ := data["parallel_supported"].(bool); supported {
		t.Error("parallel_supported = true for a non-git folder, want false")
	}
	if strField(data, "parallel_unsupported_reason") == "" {
		t.Error("parallel_unsupported_reason is empty, want the reason")
	}

	code, out = getJSON(t, app, "/api/projects/git")
	if code != http.StatusOK {
		t.Fatalf("get git: %d %v", code, out)
	}
	data = dataMap(out)
	if intField(data, "parallelism") != 1 {
		t.Errorf("parallelism = %v, want 1", data["parallelism"])
	}
	if supported, _ := data["parallel_supported"].(bool); !supported {
		t.Error("parallel_supported = false for a git repository, want true")
	}
}

// PATCH refuses parallelism outside 1..8 and 2 or more without a git
// repository; a git project accepts it and the change round-trips.
func TestProjectPatchParallelismValidation(t *testing.T) {
	app := projectParallelApp(t)
	ctx := context.Background()
	db.Client().Project.Create().SetName("plain").SetPath(t.TempDir()).SaveX(ctx)
	db.Client().Project.Create().SetName("git").SetPath(newGitProjectFolder(t)).SaveX(ctx)

	for _, body := range []map[string]any{
		{"parallelism": 0},
		{"parallelism": 9},
	} {
		code, out := patchJSON(t, app, "/api/projects/plain", body)
		if code != http.StatusBadRequest {
			t.Errorf("PATCH %v: code = %d, want 400", body, code)
		}
		if msg := strField(out, "message"); !strings.Contains(msg, "between 1 and 8") {
			t.Errorf("PATCH %v message = %q, want the range reason", body, msg)
		}
	}

	code, out := patchJSON(t, app, "/api/projects/plain", map[string]any{"parallelism": 2})
	if code != http.StatusBadRequest {
		t.Fatalf("PATCH plain parallelism 2: code = %d, want 400", code)
	}
	if msg := strField(out, "message"); !strings.Contains(msg, "git repository") {
		t.Errorf("message = %q, want the git repository reason", msg)
	}
	code, out = patchJSON(t, app, "/api/projects/git", map[string]any{"parallelism": 2})
	if code != http.StatusOK {
		t.Fatalf("PATCH git parallelism 2: code = %d %v", code, out)
	}
	if intField(dataMap(out), "parallelism") != 2 {
		t.Errorf("response parallelism = %v, want 2", dataMap(out)["parallelism"])
	}
	got, err := db.Client().Project.Query().
		Where(entProject.Name("git")).
		Only(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got.Parallelism != 2 {
		t.Errorf("stored parallelism = %d, want 2", got.Parallelism)
	}
}

// Lowering parallelism to 1 is refused while a thread holds unmerged changes
// (pending or conflict), with the thread list in the message; once every
// thread merged, the lowering succeeds.
func TestProjectPatchParallelismLoweringBlockedByUnmergedThreads(t *testing.T) {
	app := projectParallelApp(t)
	ctx := context.Background()
	dir := newGitProjectFolder(t)
	proj := db.Client().Project.Create().SetName("git").SetPath(dir).SetParallelism(2).SaveX(ctx)
	pending := db.Client().Thread.Create().SetKind(entThread.KindChat).SetTitle("남은 변경").
		SetProject(proj).SetMergeState(entThread.MergeStatePending).SaveX(ctx)
	conflicted := db.Client().Thread.Create().SetKind(entThread.KindChat).SetTitle("충돌 대화").
		SetProject(proj).SetMergeState(entThread.MergeStateConflict).SaveX(ctx)

	code, out := patchJSON(t, app, "/api/projects/git", map[string]any{"parallelism": 1})
	if code != http.StatusBadRequest {
		t.Fatalf("PATCH parallelism 1 with unmerged threads: code = %d, want 400", code)
	}
	msg := strField(out, "message")
	if !strings.Contains(msg, "unmerged") {
		t.Errorf("message = %q, want the unmerged-changes reason", msg)
	}
	for _, th := range []*ent.Thread{pending, conflicted} {
		if !strings.Contains(msg, th.Title) {
			t.Errorf("message = %q, want thread %q listed", msg, th.Title)
		}
	}

	db.Client().Thread.UpdateOneID(pending.ID).SetMergeState(entThread.MergeStateMerged).ExecX(ctx)
	db.Client().Thread.UpdateOneID(conflicted.ID).SetMergeState(entThread.MergeStateMerged).ExecX(ctx)

	if code, _ := patchJSON(t, app, "/api/projects/git", map[string]any{"parallelism": 1}); code != http.StatusOK {
		t.Fatalf("PATCH parallelism 1 after merges: code = %d, want 200", code)
	}
	got, err := db.Client().Project.Get(ctx, proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Parallelism != 1 {
		t.Errorf("stored parallelism = %d, want 1", got.Parallelism)
	}
}
