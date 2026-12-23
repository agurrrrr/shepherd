package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"

	"github.com/agurrrrr/shepherd/internal/db"
)

// newMultiRepoFolder builds a project folder that is not a repository itself
// but holds three repositories (api, docs, web) plus decoys discovery must
// skip: folders named node_modules, a hidden folder, and a shepherd worktree
// root (each a repository itself), a non-repo folder, and a symlink to a
// repository outside the folder.
func newMultiRepoFolder(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	root := t.TempDir()
	for _, name := range []string{"api", "docs", "web"} {
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", name, err)
		}
		gitOutputAt(t, dir, "init", "-q", "-b", "main")
		gitOutputAt(t, dir, "config", "user.name", "test")
		gitOutputAt(t, dir, "config", "user.email", "test@example.com")
		commitFile(t, dir, "file.txt", name+"\n", "initial "+name)
	}
	// Decoys that are repositories themselves: discovery must skip them by
	// name, so removing the skip rule from the scan fails these tests.
	for _, decoy := range []string{"node_modules", ".hidden", "proj.worktrees"} {
		dir := filepath.Join(root, decoy)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", decoy, err)
		}
		gitOutputAt(t, dir, "init", "-q", "-b", "main")
		gitOutputAt(t, dir, "config", "user.name", "test")
		gitOutputAt(t, dir, "config", "user.email", "test@example.com")
		commitFile(t, dir, "file.txt", decoy+"\n", "initial "+decoy)
	}
	// A plain folder without .git never enters the list.
	if err := os.Mkdir(filepath.Join(root, "plain"), 0o755); err != nil {
		t.Fatalf("mkdir plain: %v", err)
	}
	// A repository outside the project folder, linked in by a symlink.
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}
	gitOutputAt(t, outside, "init", "-q", "-b", "main")
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	return root
}

func newMultiRepoApp() *fiber.App {
	s := &Server{hub: NewSSEHub()}
	app := fiber.New()
	app.Get("/api/projects/:name/git/repos", s.handleGitRepos)
	app.Get("/api/projects/:name/git/log", s.handleGitLog)
	app.Get("/api/projects/:name/git/branches", s.handleGitBranches)
	app.Get("/api/projects/:name/git/changes", s.handleGitChanges)
	app.Post("/api/projects/:name/git/stage", s.handleGitStage)
	app.Post("/api/projects/:name/git/commit", s.handleGitCommit)
	return app
}

func setupMultiRepoProject(t *testing.T, root string) *fiber.App {
	t.Helper()
	withServerTestDB(t)
	if _, err := db.Client().Project.Create().SetName("demo").SetPath(root).Save(context.Background()); err != nil {
		t.Fatalf("create project: %v", err)
	}
	return newMultiRepoApp()
}

func decodeJSON(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	var raw bytes.Buffer
	if _, err := raw.ReadFrom(resp.Body); err != nil {
		t.Fatalf("read body: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw.Bytes(), &payload); err != nil {
		t.Fatalf("decode %s: %v", raw.String(), err)
	}
	return payload
}

func gitGet(t *testing.T, app *fiber.App, path string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	resp, err := app.Test(req, 30_000)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer resp.Body.Close()
	return resp.StatusCode, decodeJSON(t, resp)
}

func gitPost(t *testing.T, app *fiber.App, path, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req, 30_000)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer resp.Body.Close()
	return resp.StatusCode, decodeJSON(t, resp)
}

func TestGitReposList(t *testing.T) {
	root := newMultiRepoFolder(t)
	app := setupMultiRepoProject(t, root)

	code, payload := gitGet(t, app, "/api/projects/demo/git/repos")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	got := repoPaths(t, payload)
	want := []string{"api", "docs", "web"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("repos = %v, want %v", got, want)
	}
}

func TestGitReposRootIsRepo(t *testing.T) {
	dir := t.TempDir()
	gitOutputAt(t, dir, "init", "-q", "-b", "main")
	commitFile(t, dir, "a.txt", "one\n", "initial")
	app := setupMultiRepoProject(t, dir)

	code, payload := gitGet(t, app, "/api/projects/demo/git/repos")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	got := repoPaths(t, payload)
	if len(got) != 1 || got[0] != "" {
		t.Fatalf("repos = %q, want [\"\"]", got)
	}
}

// The project folder is a subfolder of a repository (a layout documented in
// docs/parallel-worktrees.md): the git tab acts on the repository containing
// the folder, like before the repository picker existed.
func TestGitReposProjectInsideRepository(t *testing.T) {
	mono := t.TempDir()
	gitOutputAt(t, mono, "init", "-q", "-b", "main")
	gitOutputAt(t, mono, "config", "user.name", "test")
	gitOutputAt(t, mono, "config", "user.email", "test@example.com")
	commitFile(t, mono, "a.txt", "one\n", "initial")
	backend := filepath.Join(mono, "backend")
	if err := os.Mkdir(backend, 0o755); err != nil {
		t.Fatal(err)
	}
	commitFile(t, mono, "backend/b.txt", "two\n", "second")
	app := setupMultiRepoProject(t, backend)

	code, payload := gitGet(t, app, "/api/projects/demo/git/repos")
	if code != http.StatusOK {
		t.Fatalf("repos: status = %d, want 200", code)
	}
	if got := repoPaths(t, payload); len(got) != 1 || got[0] != "" {
		t.Fatalf("repos = %q, want [\"\"]", got)
	}
	code, payload = gitGet(t, app, "/api/projects/demo/git/log")
	if code != http.StatusOK {
		t.Fatalf("log: status = %d, want 200", code)
	}
	data, _ := payload["data"].(map[string]any)
	if total := data["total"]; total != float64(2) {
		t.Fatalf("log total = %v, want 2", total)
	}
	code, _ = gitGet(t, app, "/api/projects/demo/git/log?repo=backend")
	if code != http.StatusBadRequest {
		t.Fatalf("log repo=backend: status = %d, want 400", code)
	}
}

func TestGitReposNone(t *testing.T) {
	app := setupMultiRepoProject(t, t.TempDir())
	code, payload := gitGet(t, app, "/api/projects/demo/git/repos")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if got := repoPaths(t, payload); len(got) != 0 {
		t.Fatalf("repos = %q, want empty", got)
	}
}

func TestGitRepoSelection(t *testing.T) {
	root := newMultiRepoFolder(t)
	app := setupMultiRepoProject(t, root)

	for repo, subject := range map[string]string{"api": "initial api", "web": "initial web"} {
		code, payload := gitGet(t, app, "/api/projects/demo/git/log?repo="+repo)
		if code != http.StatusOK {
			t.Fatalf("log repo=%s: status = %d, want 200", repo, code)
		}
		data, _ := payload["data"].(map[string]any)
		commits, _ := data["commits"].([]any)
		if len(commits) != 1 {
			t.Fatalf("log repo=%s: %d commits, want 1", repo, len(commits))
		}
		first, _ := commits[0].(map[string]any)
		if first["subject"] != subject {
			t.Fatalf("log repo=%s: subject = %v, want %q", repo, first["subject"], subject)
		}
	}

	// branches and changes honor the selection too.
	code, payload := gitGet(t, app, "/api/projects/demo/git/branches?repo=docs")
	if code != http.StatusOK {
		t.Fatalf("branches: status = %d, want 200", code)
	}
	if err := os.WriteFile(filepath.Join(root, "api", "dirty.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatalf("write dirty: %v", err)
	}
	code, payload = gitGet(t, app, "/api/projects/demo/git/changes?repo=api")
	if code != http.StatusOK {
		t.Fatalf("changes api: status = %d, want 200", code)
	}
	data, _ := payload["data"].(map[string]any)
	files, _ := data["files"].([]any)
	if len(files) != 1 {
		t.Fatalf("changes api: %d files, want 1", len(files))
	}
	if f, _ := files[0].(map[string]any); f["path"] != "dirty.txt" {
		t.Fatalf("changes api: path = %v, want dirty.txt", f["path"])
	}
	code, payload = gitGet(t, app, "/api/projects/demo/git/changes?repo=docs")
	if code != http.StatusOK {
		t.Fatalf("changes docs: status = %d, want 200", code)
	}
	data, _ = payload["data"].(map[string]any)
	if files, _ := data["files"].([]any); len(files) != 0 {
		t.Fatalf("changes docs: %d files, want 0", len(files))
	}
}

func TestGitRepoSelectionRejections(t *testing.T) {
	root := newMultiRepoFolder(t)
	app := setupMultiRepoProject(t, root)

	bad := []string{
		"../x",
		"api/../docs",
		filepath.Join(t.TempDir(), "abs"),
		"escape",       // symlink to a repo outside the project folder
		"plain",        // listed folder shapes only: non-repo dir
		"node_modules", // skipped by discovery even though it is a repo
		".hidden",      // hidden folders are never listed, even as a repo
		"nosuch",       // not inside the project folder at all
	}
	for _, sel := range bad {
		code, _ := gitGet(t, app, "/api/projects/demo/git/log?repo="+sel)
		if code != http.StatusBadRequest {
			t.Fatalf("log repo=%q: status = %d, want 400", sel, code)
		}
		code, _ = gitPost(t, app, "/api/projects/demo/git/stage?repo="+sel, `{"paths":["file.txt"]}`)
		if code != http.StatusBadRequest {
			t.Fatalf("stage repo=%q: status = %d, want 400", sel, code)
		}
	}
}

func TestGitStageCommitScopedToRepo(t *testing.T) {
	root := newMultiRepoFolder(t)
	app := setupMultiRepoProject(t, root)

	if err := os.WriteFile(filepath.Join(root, "api", "new.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, _ := gitPost(t, app, "/api/projects/demo/git/stage?repo=api", `{"paths":["new.txt"]}`)
	if code != http.StatusOK {
		t.Fatalf("stage: status = %d, want 200", code)
	}
	code, payload := gitPost(t, app, "/api/projects/demo/git/commit?repo=api", `{"message":"add new"}`)
	if code != http.StatusOK {
		t.Fatalf("commit: status = %d, want 200 (%v)", code, payload)
	}

	// The commit landed in api only: docs still has one commit and no new file.
	code, payload = gitGet(t, app, "/api/projects/demo/git/log?repo=docs")
	if code != http.StatusOK {
		t.Fatalf("log docs: status = %d", code)
	}
	data, _ := payload["data"].(map[string]any)
	if total := data["total"]; total != float64(1) {
		t.Fatalf("docs total = %v, want 1", total)
	}
	if _, err := os.Stat(filepath.Join(root, "docs", "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("docs/new.txt exists: %v", err)
	}
	apiLog := gitOutputAt(t, filepath.Join(root, "api"), "log", "--format=%s")
	if !strings.Contains(apiLog, "add new") {
		t.Fatalf("api log missing the commit:\n%s", apiLog)
	}
}

// repoPaths extracts the "path" values of the repos list response.
func repoPaths(t *testing.T, payload map[string]any) []string {
	t.Helper()
	list, _ := payload["data"].([]any)
	paths := make([]string, 0, len(list))
	for _, item := range list {
		m, _ := item.(map[string]any)
		path, _ := m["path"].(string)
		paths = append(paths, path)
	}
	return paths
}
