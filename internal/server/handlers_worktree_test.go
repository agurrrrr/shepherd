package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/gofiber/fiber/v2"

	"github.com/agurrrrr/shepherd/ent"
	entThread "github.com/agurrrrr/shepherd/ent/thread"
	"github.com/agurrrrr/shepherd/internal/checkpoint"
	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/worktree"
)

func worktreeAPIApp(t *testing.T) *fiber.App {
	t.Helper()
	withServerTestDB(t)
	s := &Server{hub: NewSSEHub()}
	app := fiber.New()
	app.Get("/api/projects/:name/worktrees", s.handleListProjectWorktrees)
	app.Post("/api/projects/:name/worktrees/prune", s.handlePruneProjectWorktrees)
	app.Delete("/api/projects/:name", s.handleDeleteProject)
	app.Delete("/api/threads/:id", s.handleDeleteThread)
	return app
}

func deleteJSON(t *testing.T, app *fiber.App, url string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodDelete, url, nil)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test DELETE %s: %v", url, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("decode DELETE %s: %s", url, out)
	}
	return resp.StatusCode, payload
}

func apiThreadWorktree(t *testing.T, proj *ent.Project, th *ent.Thread) worktree.Worktree {
	t.Helper()
	ctx := context.Background()
	snap, err := checkpoint.Take(ctx, proj.Path, "", "api test start")
	if err != nil {
		t.Fatal(err)
	}
	wt, err := worktree.ManagerForNewWorktree(proj.Path, filepath.Join(config.GetConfigDir(), "worktrees")).Ensure(ctx, worktree.Spec{
		Project:    proj.Name,
		ProjectDir: proj.Path,
		Key:        "thread-" + strconv.Itoa(th.ID),
		StartPoint: snap.Commit,
	})
	if err != nil {
		t.Fatal(err)
	}
	return wt
}

func apiBranchExists(t *testing.T, projectDir, branch string) bool {
	t.Helper()
	keys, err := worktree.ManagerForProject(projectDir, filepath.Join(config.GetConfigDir(), "worktrees")).Branches(context.Background(), projectDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if "shepherd/"+k == branch {
			return true
		}
	}
	return false
}

func TestWorktreeListAndPruneAPI(t *testing.T) {
	app := worktreeAPIApp(t)
	ctx := context.Background()
	client := db.Client()
	dir := newGitProjectFolder(t)
	proj := client.Project.Create().SetName("wtapi").SetPath(dir).SetParallelism(2).SaveX(ctx)
	th := client.Thread.Create().SetKind(entThread.KindChat).SetTitle("finished").
		SetStatus(entThread.StatusClosed).SetMergeState(entThread.MergeStateMerged).SetProject(proj).SaveX(ctx)
	wt := apiThreadWorktree(t, proj, th)
	if err := os.WriteFile(filepath.Join(wt.WorkDir, "note.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out := getJSON(t, app, "/api/projects/wtapi/worktrees")
	if code != http.StatusOK {
		t.Fatalf("list worktrees: %d %v", code, out)
	}
	rows, _ := out["data"].([]any)
	if len(rows) != 1 {
		t.Fatalf("worktrees = %v, want 1", rows)
	}
	row := rows[0].(map[string]any)
	if intField(row, "thread_id") != th.ID || strField(row, "merge_state") != "merged" ||
		strField(row, "path") != wt.Root || intField(row, "size_bytes") <= 0 ||
		strField(row, "last_activity") == "" {
		t.Errorf("worktree row = %v, want thread, merge_state, path, size and last_activity", row)
	}

	code, out = postJSON(t, app, "/api/projects/wtapi/worktrees/prune", nil)
	if code != http.StatusOK {
		t.Fatalf("prune worktrees: %d %v", code, out)
	}
	if intField(dataMap(out), "removed") != 1 {
		t.Errorf("prune response = %v, want removed=1", out)
	}
	if _, err := os.Stat(wt.Root); !os.IsNotExist(err) {
		t.Errorf("worktree path still exists after prune: %v", err)
	}
	if apiBranchExists(t, dir, wt.Branch) {
		t.Error("shepherd branch remains after prune")
	}
}

func TestDeleteThreadAPIForceAndStates(t *testing.T) {
	app := worktreeAPIApp(t)
	ctx := context.Background()
	client := db.Client()
	dir := newGitProjectFolder(t)
	proj := client.Project.Create().SetName("delapi").SetPath(dir).SetParallelism(2).SaveX(ctx)

	open := client.Thread.Create().SetKind(entThread.KindChat).SetTitle("open").SetProject(proj).SaveX(ctx)
	code, _ := deleteJSON(t, app, "/api/threads/"+strconv.Itoa(open.ID)+"?force=true")
	if code != http.StatusConflict {
		t.Errorf("delete open thread: code = %d, want 409", code)
	}
	defID, err := client.Thread.Query().Where(entThread.KindEQ(entThread.KindDefault), entThread.HasProjectWith()).FirstID(ctx)
	if err != nil {
		// default thread is created on demand; make one
		def := client.Thread.Create().SetKind(entThread.KindDefault).SetProject(proj).SaveX(ctx)
		defID = def.ID
	}
	code, _ = deleteJSON(t, app, "/api/threads/"+strconv.Itoa(defID)+"?force=true")
	if code != http.StatusConflict {
		t.Errorf("delete default thread: code = %d, want 409", code)
	}

	conflict := client.Thread.Create().SetKind(entThread.KindChat).SetTitle("conflict").
		SetStatus(entThread.StatusClosed).SetMergeState(entThread.MergeStateConflict).SetProject(proj).SaveX(ctx)
	apiThreadWorktree(t, proj, conflict)
	url := "/api/threads/" + strconv.Itoa(conflict.ID)
	code, _ = deleteJSON(t, app, url)
	if code != http.StatusConflict {
		t.Errorf("delete unmerged thread without force: code = %d, want 409", code)
	}
	if _, err := client.Thread.Get(ctx, conflict.ID); err != nil {
		t.Errorf("unmerged thread deleted without force: %v", err)
	}
	code, _ = deleteJSON(t, app, url+"?force=true")
	if code != http.StatusOK {
		t.Errorf("delete unmerged thread with force: code = %d, want 200", code)
	}
	if _, err := client.Thread.Get(ctx, conflict.ID); !ent.IsNotFound(err) {
		t.Errorf("thread still exists after forced delete: %v", err)
	}
}

func TestDeleteProjectAPIForce(t *testing.T) {
	app := worktreeAPIApp(t)
	ctx := context.Background()
	client := db.Client()
	dir := newGitProjectFolder(t)
	proj := client.Project.Create().SetName("delproj").SetPath(dir).SetParallelism(2).SaveX(ctx)
	th := client.Thread.Create().SetKind(entThread.KindChat).SetTitle("pending").
		SetMergeState(entThread.MergeStatePending).SetProject(proj).SaveX(ctx)
	apiThreadWorktree(t, proj, th)

	code, out := deleteJSON(t, app, "/api/projects/delproj")
	if code != http.StatusConflict {
		t.Fatalf("delete project with unmerged thread: code = %d %v, want 409", code, out)
	}
	if _, err := client.Project.Get(ctx, proj.ID); err != nil {
		t.Fatalf("project gone despite missing force: %v", err)
	}
	code, out = deleteJSON(t, app, "/api/projects/delproj?force=true")
	if code != http.StatusOK {
		t.Fatalf("delete project with force: code = %d %v, want 200", code, out)
	}
	if _, err := client.Project.Get(ctx, proj.ID); !ent.IsNotFound(err) {
		t.Errorf("project still exists after force delete: %v", err)
	}
	if apiBranchExists(t, dir, "shepherd/thread-"+strconv.Itoa(th.ID)) {
		t.Error("project shepherd branch remains after delete")
	}
}

func TestConfigWorktreeRetentionDays(t *testing.T) {
	withShepherdTestEnv(t)
	s := &Server{hub: NewSSEHub()}
	app := fiber.New()
	app.Get("/api/config", s.handleGetConfig)
	app.Patch("/api/config", s.handleUpdateConfig)

	data := configGet(t, app)
	if v, ok := data["worktree_retention_days"]; !ok || toInt(v) != 7 {
		t.Fatalf("GET default worktree_retention_days = %v (present=%v), want 7", v, ok)
	}
	code, payload := configPatch(t, app, map[string]interface{}{"worktree_retention_days": 3})
	if code != http.StatusOK {
		t.Fatalf("patch: status = %d payload=%v", code, payload)
	}
	if got := config.GetInt("worktree_retention_days"); got != 3 {
		t.Errorf("stored worktree_retention_days = %d, want 3", got)
	}
	if data = configGet(t, app); toInt(data["worktree_retention_days"]) != 3 {
		t.Errorf("GET after patch = %v, want 3", data["worktree_retention_days"])
	}
}

func TestListWorktreesDoesNotCreateRoot(t *testing.T) {
	app := worktreeAPIApp(t)
	ctx := context.Background()
	client := db.Client()
	dir := newGitProjectFolder(t)
	client.Project.Create().SetName("solo").SetPath(dir).SetParallelism(1).SaveX(ctx)
	root := filepath.Join(filepath.Dir(dir), filepath.Base(dir)+".worktrees")

	code, out := getJSON(t, app, "/api/projects/solo/worktrees")
	if code != http.StatusOK {
		t.Fatalf("list worktrees: %d %v", code, out)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Errorf("GET worktrees created root %s", root)
	}
}
