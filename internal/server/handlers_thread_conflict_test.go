package server

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/gofiber/fiber/v2"

	"github.com/agurrrrr/shepherd/ent"
	entTask "github.com/agurrrrr/shepherd/ent/task"
	entThread "github.com/agurrrrr/shepherd/ent/thread"
	"github.com/agurrrrr/shepherd/internal/checkpoint"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/worktree"
)

func threadConflictApp(t *testing.T) *fiber.App {
	t.Helper()
	withServerTestDB(t)
	s := &Server{hub: NewSSEHub()}
	app := fiber.New()
	app.Get("/api/threads/:id", s.handleGetThread)
	app.Patch("/api/threads/:id", s.handleUpdateThread)
	app.Post("/api/threads/:id/merge", s.handleMergeThread)
	app.Post("/api/threads/:id/resolve", s.handleResolveThread)
	app.Post("/api/threads/:id/discard", s.handleDiscardThread)
	app.Get("/api/tasks/:id", s.handleGetTask)
	return app
}

// serverConflictFixture creates a git project with one thread whose worktree
// and project folder edit base.txt differently, in conflict state.
func serverConflictFixture(t *testing.T, name string) (*ent.Project, *ent.Thread) {
	t.Helper()
	ctx := context.Background()
	client := db.Client()
	dir := newGitProjectFolder(t)
	proj := client.Project.Create().SetName(name).SetPath(dir).SetParallelism(2).SaveX(ctx)
	th := client.Thread.Create().SetKind("chat").SetTitle("Conflict convo").
		SetProject(proj).SaveX(ctx)

	root := filepath.Join(filepath.Dir(dir), filepath.Base(dir)+".worktrees")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	snap, err := checkpoint.Take(ctx, dir, "", "conflict test start")
	if err != nil {
		t.Fatal(err)
	}
	key := fmt.Sprintf("thread-%d", th.ID)
	wt, err := (worktree.Manager{Root: root}).Ensure(ctx, worktree.Spec{
		Project: proj.Name, ProjectDir: dir, Key: key, StartPoint: snap.Commit,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.WorkDir, "base.txt"), []byte("thread change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("project change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	client.Thread.UpdateOneID(th.ID).
		SetMergeState(entThread.MergeStateConflict).
		SetMergeDetail("base.txt").ExecX(ctx)
	return proj, th
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestThreadConflictMergeAPI(t *testing.T) {
	app := threadConflictApp(t)
	ctx := context.Background()
	proj, th := serverConflictFixture(t, "mergeapi")
	url := "/api/threads/" + strconv.Itoa(th.ID)

	// Still conflicting: the state comes back unchanged and the folder is
	// untouched.
	code, out := postJSON(t, app, url+"/merge", nil)
	if code != http.StatusOK || strField(dataMap(out), "merge_state") != "conflict" {
		t.Fatalf("merge still conflicting: %d %v", code, out)
	}
	if got := readFileString(t, filepath.Join(proj.Path, "base.txt")); got != "project change\n" {
		t.Errorf("project folder changed on unresolved merge: %q", got)
	}

	// The user fixes the project folder; merge applies the worktree change.
	if err := os.WriteFile(filepath.Join(proj.Path, "base.txt"), []byte("line one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out = postJSON(t, app, url+"/merge", nil)
	if code != http.StatusOK || strField(dataMap(out), "merge_state") != "merged" {
		t.Fatalf("merge after manual fix: %d %v", code, out)
	}
	if got := readFileString(t, filepath.Join(proj.Path, "base.txt")); got != "thread change\n" {
		t.Errorf("project folder = %q, want merged worktree content", got)
	}
	if got := db.Client().Thread.GetX(ctx, th.ID).MergeState; got != entThread.MergeStateMerged {
		t.Errorf("stored merge_state = %s, want merged", got)
	}
}

// A manual merge records merged_at and the merge snapshots on every finished
// task of the conversation that left its changes in that worktree, so the
// task detail reports the merge.
func TestThreadConflictMergeRecordsTaskMergedAt(t *testing.T) {
	app := threadConflictApp(t)
	ctx := context.Background()
	proj, th := serverConflictFixture(t, "mergerecord")
	root := filepath.Join(filepath.Dir(proj.Path), filepath.Base(proj.Path)+".worktrees")
	key := fmt.Sprintf("thread-%d", th.ID)
	wt, err := (worktree.Manager{Root: root}).Find(ctx, proj.Path, key)
	if err != nil {
		t.Fatalf("find worktree: %v", err)
	}
	completed := db.Client().Task.Create().SetPrompt("completed in worktree").
		SetStatus(entTask.StatusCompleted).SetProject(proj).SetThread(th).
		SetCheckpointDir(wt.WorkDir).SaveX(ctx)
	failed := db.Client().Task.Create().SetPrompt("failed in worktree").
		SetStatus(entTask.StatusFailed).SetProject(proj).SetThread(th).
		SetCheckpointDir(wt.WorkDir).SaveX(ctx)
	if err := os.WriteFile(filepath.Join(proj.Path, "base.txt"), []byte("line one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	url := "/api/threads/" + strconv.Itoa(th.ID)
	code, out := postJSON(t, app, url+"/merge", nil)
	if code != http.StatusOK || strField(dataMap(out), "merge_state") != "merged" {
		t.Fatalf("merge after manual fix: %d %v", code, out)
	}
	for _, id := range []int{completed.ID, failed.ID} {
		code, out := getJSON(t, app, "/api/tasks/"+strconv.Itoa(id))
		if code != http.StatusOK {
			t.Fatalf("task #%d detail: %d %v", id, code, out)
		}
		data := dataMap(out)
		if strField(data, "merged_at") == "" || strField(data, "merge_pre") == "" || strField(data, "merge_post") == "" {
			t.Errorf("task #%d merge fields = merged_at:%q pre:%q post:%q, want all set",
				id, strField(data, "merged_at"), strField(data, "merge_pre"), strField(data, "merge_post"))
		}
		if _, ok := checkpoint.ResolveRef(ctx, proj.Path, checkpoint.TaskRef(id, "merge-post")); !ok {
			t.Errorf("task #%d missing merge-post ref", id)
		}
	}
}

func TestThreadConflictResolveAPI(t *testing.T) {
	app := threadConflictApp(t)
	ctx := context.Background()
	proj, th := serverConflictFixture(t, "resolveapi")
	url := "/api/threads/" + strconv.Itoa(th.ID)

	code, out := postJSON(t, app, url+"/resolve", nil)
	if code != http.StatusOK {
		t.Fatalf("resolve: %d %v", code, out)
	}
	data := dataMap(out)
	taskID := intField(data, "task_id")
	if taskID == 0 || strField(data, "merge_state") != "pending" {
		t.Fatalf("resolve response = %v, want task_id and pending", data)
	}
	task := db.Client().Task.GetX(ctx, taskID)
	if task.Status != entTask.StatusPending || task.Priority <= 0 {
		t.Errorf("resolution task = %+v, want pending with priority", task)
	}
	if thEdge, err := task.QueryThread().Only(ctx); err != nil || thEdge.ID != th.ID {
		t.Errorf("resolution task thread = %v (err %v), want %d", thEdge, err, th.ID)
	}

	// A pending thread merges too: prepare the markers as task start does,
	// resolve them, then call merge on the pending thread.
	root := filepath.Join(filepath.Dir(proj.Path), filepath.Base(proj.Path)+".worktrees")
	key := fmt.Sprintf("thread-%d", th.ID)
	mgr := worktree.Manager{Root: root}
	if _, err := mgr.SyncWithMarkers(ctx, worktree.SyncSpec{ProjectDir: proj.Path, Key: key}); err != nil {
		t.Fatalf("prepare conflict markers: %v", err)
	}
	wt, err := mgr.Find(ctx, proj.Path, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.WorkDir, "base.txt"), []byte("resolved\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out = postJSON(t, app, url+"/merge", nil)
	if code != http.StatusOK || strField(dataMap(out), "merge_state") != "merged" {
		t.Fatalf("merge pending thread: %d %v", code, out)
	}
	if got := readFileString(t, filepath.Join(proj.Path, "base.txt")); got != "resolved\n" {
		t.Errorf("project folder = %q, want resolved content", got)
	}
}

func TestThreadConflictDiscardAPI(t *testing.T) {
	app := threadConflictApp(t)
	ctx := context.Background()
	proj, th := serverConflictFixture(t, "discardapi")
	url := "/api/threads/" + strconv.Itoa(th.ID)

	if code, out := postJSON(t, app, url+"/discard", nil); code != http.StatusBadRequest {
		t.Fatalf("discard without body: %d %v, want 400", code, out)
	}
	if code, out := postJSON(t, app, url+"/discard", map[string]any{"confirm": false}); code != http.StatusBadRequest {
		t.Fatalf("discard confirm=false: %d %v, want 400", code, out)
	}
	if got := db.Client().Thread.GetX(ctx, th.ID).MergeState; got != entThread.MergeStateConflict {
		t.Fatalf("state = %s after refused discard, want conflict", got)
	}

	code, out := postJSON(t, app, url+"/discard", map[string]any{"confirm": true})
	if code != http.StatusOK || strField(dataMap(out), "merge_state") != "none" {
		t.Fatalf("discard: %d %v, want none", code, out)
	}
	if got := readFileString(t, filepath.Join(proj.Path, "base.txt")); got != "project change\n" {
		t.Errorf("project folder = %q, want unchanged by discard", got)
	}
	root := filepath.Join(filepath.Dir(proj.Path), filepath.Base(proj.Path)+".worktrees")
	if _, err := (worktree.Manager{Root: root}).Find(ctx, proj.Path, fmt.Sprintf("thread-%d", th.ID)); err == nil {
		t.Error("worktree still exists after discard")
	}
}

func TestThreadConflictActionsRejectWrongStateAndRunningTask(t *testing.T) {
	app := threadConflictApp(t)
	ctx := context.Background()

	// Wrong state: every action is refused with 409.
	_, idle := serverConflictFixture(t, "idle")
	db.Client().Thread.UpdateOneID(idle.ID).SetMergeState(entThread.MergeStateNone).ExecX(ctx)
	url := "/api/threads/" + strconv.Itoa(idle.ID)
	for _, action := range []struct {
		path string
		body map[string]any
	}{
		{"/merge", nil},
		{"/resolve", nil},
		{"/discard", map[string]any{"confirm": true}},
	} {
		if code, out := postJSON(t, app, url+action.path, action.body); code != http.StatusConflict {
			t.Errorf("wrong state %s: %d %v, want 409", action.path, code, out)
		}
	}

	// Running task: every action on a conflicted thread is refused with 409.
	proj, busy := serverConflictFixture(t, "busy")
	db.Client().Task.Create().SetPrompt("running").SetStatus(entTask.StatusRunning).
		SetProject(proj).SetThread(busy).SaveX(ctx)
	busyURL := "/api/threads/" + strconv.Itoa(busy.ID)
	for _, action := range []struct {
		path string
		body map[string]any
	}{
		{"/merge", nil},
		{"/resolve", nil},
		{"/discard", map[string]any{"confirm": true}},
	} {
		if code, out := postJSON(t, app, busyURL+action.path, action.body); code != http.StatusConflict {
			t.Errorf("running task %s: %d %v, want 409", action.path, code, out)
		}
	}
}
