package server

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"

	entTask "github.com/agurrrrr/shepherd/ent/task"
	entThread "github.com/agurrrrr/shepherd/ent/thread"
	"github.com/agurrrrr/shepherd/internal/checkpoint"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/worktree"
)

func setupApp(t *testing.T) *fiber.App {
	t.Helper()
	withServerTestDB(t)
	s := &Server{hub: NewSSEHub()}
	app := fiber.New()
	app.Get("/api/projects/:name", s.handleGetProject)
	app.Patch("/api/projects/:name", s.handleUpdateProject)
	app.Post("/api/threads/:id/setup", s.handleThreadSetup)
	return app
}

func TestProjectWorktreeSetupValidationAndRoundTrip(t *testing.T) {
	app := setupApp(t)
	ctx := context.Background()
	dir := newGitProjectFolder(t)
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, "escape")); err != nil {
		t.Fatal(err)
	}
	db.Client().Project.Create().SetName("git").SetPath(dir).SaveX(ctx)

	code, out := getJSON(t, app, "/api/projects/git")
	if code != http.StatusOK {
		t.Fatalf("GET project: %d %v", code, out)
	}
	if steps, ok := dataMap(out)["worktree_setup"].([]any); !ok || len(steps) != 0 {
		t.Errorf("default worktree_setup = %v, want empty list", dataMap(out)["worktree_setup"])
	}

	bad := []map[string]any{
		{"worktree_setup": []map[string]any{{"kind": "copy", "path": "../outside"}}},
		{"worktree_setup": []map[string]any{{"kind": "link", "path": "/etc/passwd"}}},
		{"worktree_setup": []map[string]any{{"kind": "copy", "path": "escape/secret"}}},
		{"worktree_setup": []map[string]any{{"kind": "run"}}},
		{"worktree_setup": []map[string]any{{"kind": "nope", "command": "ls"}}},
	}
	for _, body := range bad {
		code, out := patchJSON(t, app, "/api/projects/git", body)
		if code != http.StatusBadRequest {
			t.Errorf("PATCH %v: code = %d, want 400 (%v)", body, code, out)
		}
	}

	steps := []map[string]any{
		{"kind": "copy", "path": ".env"},
		{"kind": "link", "path": "node_modules"},
		{"kind": "run", "command": "npm ci"},
	}
	code, out = patchJSON(t, app, "/api/projects/git", map[string]any{"worktree_setup": steps})
	if code != http.StatusOK {
		t.Fatalf("PATCH worktree_setup: %d %v", code, out)
	}
	code, out = getJSON(t, app, "/api/projects/git")
	if code != http.StatusOK {
		t.Fatalf("GET after PATCH: %d %v", code, out)
	}
	got, _ := dataMap(out)["worktree_setup"].([]any)
	if len(got) != 3 {
		t.Fatalf("stored worktree_setup = %v, want 3 steps", got)
	}
	first := got[0].(map[string]any)
	if first["kind"] != "copy" || first["path"] != ".env" {
		t.Errorf("first step = %v, want copy .env", first)
	}
	last := got[2].(map[string]any)
	if last["kind"] != "run" || last["command"] != "npm ci" {
		t.Errorf("last step = %v, want run npm ci", last)
	}

	code, out = patchJSON(t, app, "/api/projects/git", map[string]any{"worktree_setup": []any{}})
	if code != http.StatusOK {
		t.Fatalf("clear worktree_setup: %d %v", code, out)
	}
	got, _ = dataMap(out)["worktree_setup"].([]any)
	if len(got) != 0 {
		t.Errorf("cleared worktree_setup = %v, want empty", got)
	}
}

func TestThreadSetupRerunAndRefusals(t *testing.T) {
	app := setupApp(t)
	ctx := context.Background()
	dir := newGitProjectFolder(t)
	proj := db.Client().Project.Create().
		SetName("git").SetPath(dir).SetParallelism(2).
		SetWorktreeSetup([]worktree.SetupStep{{Kind: worktree.SetupCopy, Path: ".env"}}).
		SaveX(ctx)
	th := db.Client().Thread.Create().
		SetKind(entThread.KindChat).SetTitle("t").SetProject(proj).SaveX(ctx)

	// No worktree yet: 400.
	if code, out := postJSON(t, app, fmt.Sprintf("/api/threads/%d/setup", th.ID), nil); code != http.StatusBadRequest {
		t.Errorf("setup without worktree: code = %d, want 400 (%v)", code, out)
	}

	clean, _ := filepath.Abs(dir)
	mgr := worktree.Manager{Root: filepath.Join(filepath.Dir(clean), filepath.Base(clean)+".worktrees")}
	snap, err := checkpoint.Take(ctx, dir, "", "start")
	if err != nil {
		t.Fatal(err)
	}
	wt, err := mgr.Ensure(ctx, worktree.Spec{
		Project: "git", ProjectDir: dir, Key: fmt.Sprintf("thread-%d", th.ID), StartPoint: snap.Commit,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("A=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out := postJSON(t, app, fmt.Sprintf("/api/threads/%d/setup", th.ID), nil)
	if code != http.StatusOK {
		t.Fatalf("setup rerun: %d %v", code, out)
	}
	lines, _ := dataMap(out)["output"].([]any)
	joined := fmt.Sprint(lines)
	if !strings.Contains(joined, "copy .env") {
		t.Errorf("setup output = %v, want copy .env line", lines)
	}
	if b, err := os.ReadFile(filepath.Join(wt.WorkDir, ".env")); err != nil || string(b) != "A=1\n" {
		t.Errorf("worktree .env = %q err %v", b, err)
	}

	// A pending task in the thread blocks rerunning.
	task := db.Client().Task.Create().SetPrompt("busy").SetStatus(entTask.StatusPending).
		SetProject(proj).SetThread(th).SaveX(ctx)
	if code, out := postJSON(t, app, fmt.Sprintf("/api/threads/%d/setup", th.ID), nil); code != http.StatusConflict {
		t.Errorf("setup with pending task: code = %d, want 409 (%v)", code, out)
	}
	task = task.Update().SetStatus(entTask.StatusCompleted).SaveX(ctx)

	// Parallelism 1 refuses the worktree setup endpoint.
	db.Client().Project.UpdateOneID(proj.ID).SetParallelism(1).ExecX(ctx)
	if code, out := postJSON(t, app, fmt.Sprintf("/api/threads/%d/setup", th.ID), nil); code != http.StatusBadRequest {
		t.Errorf("setup with parallelism 1: code = %d, want 400 (%v)", code, out)
	}
	// Unknown thread is 404.
	if code, _ := postJSON(t, app, "/api/threads/99999/setup", nil); code != http.StatusNotFound {
		t.Errorf("setup for missing thread: code = %d, want 404", code)
	}
}
