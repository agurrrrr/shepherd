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

	entTask "github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/internal/db"
)

// newFetchPullRepo builds a bare remote plus two clones: cloneDir is the
// project folder the handlers act on, otherDir plays the "elsewhere" clone
// that pushes new commits. All repos use branch main and a fixed identity.
func newFetchPullRepo(t *testing.T) (cloneDir, otherDir string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	base := t.TempDir()
	remoteDir := filepath.Join(base, "remote.git")
	cloneDir = filepath.Join(base, "clone")
	otherDir = filepath.Join(base, "clone2")

	gitOutputAt(t, base, "init", "-q", "--bare", "-b", "main", remoteDir)
	gitOutputAt(t, base, "clone", "-q", remoteDir, cloneDir)
	gitOutputAt(t, cloneDir, "config", "user.name", "test")
	gitOutputAt(t, cloneDir, "config", "user.email", "test@example.com")
	commitFile(t, cloneDir, "a.txt", "one\n", "initial")
	gitOutputAt(t, cloneDir, "push", "-q", "-u", "origin", "main")
	gitOutputAt(t, base, "clone", "-q", remoteDir, otherDir)
	gitOutputAt(t, otherDir, "config", "user.name", "test")
	gitOutputAt(t, otherDir, "config", "user.email", "test@example.com")
	return cloneDir, otherDir
}

func commitFile(t *testing.T, dir, file, content, msg string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0644); err != nil {
		t.Fatalf("write %s: %v", file, err)
	}
	gitOutputAt(t, dir, "add", file)
	gitOutputAt(t, dir, "commit", "-q", "-m", msg)
}

func newGitSyncApp() *fiber.App {
	s := &Server{hub: NewSSEHub()}
	app := fiber.New()
	app.Post("/api/projects/:name/git/fetch", s.handleGitFetch)
	app.Post("/api/projects/:name/git/pull", s.handleGitPull)
	app.Get("/api/projects/:name/git/changes", s.handleGitChanges)
	return app
}

func postGitSync(t *testing.T, app *fiber.App, path, body string) (int, map[string]any, []byte) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	// fetch/pull run git against a local remote; app.Test's default 1s timeout
	// is too tight on loaded runners.
	resp, err := app.Test(req, 30_000)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer resp.Body.Close()
	var raw bytes.Buffer
	if _, err := raw.ReadFrom(resp.Body); err != nil {
		t.Fatalf("read body: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw.Bytes(), &payload); err != nil {
		t.Fatalf("decode %s: %v", raw.String(), err)
	}
	return resp.StatusCode, payload, raw.Bytes()
}

func getGitChanges(t *testing.T, app *fiber.App) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/projects/demo/git/changes", nil)
	resp, err := app.Test(req, 30_000)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer resp.Body.Close()
	var raw bytes.Buffer
	if _, err := raw.ReadFrom(resp.Body); err != nil {
		t.Fatalf("read body: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw.Bytes(), &payload); err != nil {
		t.Fatalf("decode %s: %v", raw.String(), err)
	}
	data, _ := payload["data"].(map[string]any)
	if data == nil {
		t.Fatalf("no data in %s", raw.String())
	}
	return data
}

func setupGitSyncProject(t *testing.T, cloneDir string) *fiber.App {
	t.Helper()
	withServerTestDB(t)
	if _, err := db.Client().Project.Create().SetName("demo").SetPath(cloneDir).Save(context.Background()); err != nil {
		t.Fatalf("create project: %v", err)
	}
	return newGitSyncApp()
}

func gitStatus(t *testing.T, dir string) string {
	t.Helper()
	// Plain porcelain: file entries only. The branch header carries ahead/behind
	// counts that move when pull updates the remote-tracking ref, which is not
	// a working-tree change.
	out, err := exec.Command("git", "-C", dir, "status", "--porcelain").CombinedOutput()
	if err != nil {
		t.Fatalf("git status: %v\n%s", err, out)
	}
	return string(out)
}

// divergeState makes clone and other each add one different commit.
func divergeState(t *testing.T, cloneDir, otherDir string) {
	t.Helper()
	commitFile(t, cloneDir, "local.txt", "local\n", "local commit")
	commitFile(t, otherDir, "remote.txt", "remote\n", "remote commit")
	gitOutputAt(t, otherDir, "push", "-q", "origin", "main")
}

// conflictState makes both sides edit the same line of a.txt, so a merge or
// rebase stops on a conflict in that file.
func conflictState(t *testing.T, cloneDir, otherDir string) {
	t.Helper()
	commitFile(t, cloneDir, "a.txt", "local version\n", "local edit")
	commitFile(t, otherDir, "a.txt", "remote version\n", "remote edit")
	gitOutputAt(t, otherDir, "push", "-q", "origin", "main")
}

func TestGitFetchUpdatesBehindCount(t *testing.T) {
	cloneDir, otherDir := newFetchPullRepo(t)
	app := setupGitSyncProject(t, cloneDir)

	before := getGitChanges(t, app)
	if before["behind"].(float64) != 0 {
		t.Fatalf("initial behind = %v, want 0", before["behind"])
	}

	commitFile(t, otherDir, "b.txt", "remote\n", "remote commit")
	gitOutputAt(t, otherDir, "push", "-q", "origin", "main")

	code, payload, body := postGitSync(t, app, "/api/projects/demo/git/fetch", `{}`)
	if code != http.StatusOK || payload["success"] != true {
		t.Fatalf("fetch status = %d body=%s", code, body)
	}

	after := getGitChanges(t, app)
	if after["behind"].(float64) != 1 {
		t.Errorf("behind after fetch = %v, want 1", after["behind"])
	}
}

func TestGitFetchRejectsInvalidRemote(t *testing.T) {
	cloneDir, _ := newFetchPullRepo(t)
	app := setupGitSyncProject(t, cloneDir)

	for _, remote := range []string{"--upload-pack=evil", "origin;rm -rf /", "refs/heads/main"} {
		code, payload, body := postGitSync(t, app, "/api/projects/demo/git/fetch",
			`{"remote": "`+remote+`"}`)
		if code != http.StatusBadRequest {
			t.Errorf("remote %q: status = %d, want 400 (body=%s)", remote, code, body)
		}
		if _, ok := payload["message"]; !ok {
			t.Errorf("remote %q: no message in %s", remote, body)
		}
	}
}

func TestGitPullFFOnly(t *testing.T) {
	cloneDir, otherDir := newFetchPullRepo(t)
	app := setupGitSyncProject(t, cloneDir)

	commitFile(t, otherDir, "b.txt", "remote\n", "remote commit")
	gitOutputAt(t, otherDir, "push", "-q", "origin", "main")

	code, payload, body := postGitSync(t, app, "/api/projects/demo/git/pull", `{}`)
	if code != http.StatusOK || payload["success"] != true {
		t.Fatalf("pull status = %d body=%s", code, body)
	}

	remoteHead := gitOutputAt(t, otherDir, "rev-parse", "main")
	cloneHead := gitOutputAt(t, cloneDir, "rev-parse", "HEAD")
	if cloneHead != remoteHead {
		t.Errorf("clone HEAD = %s, want %s", cloneHead, remoteHead)
	}
	if got := readFile(t, filepath.Join(cloneDir, "b.txt")); got != "remote\n" {
		t.Errorf("b.txt after pull = %q", got)
	}
	changes := getGitChanges(t, app)
	if changes["behind"].(float64) != 0 || changes["ahead"].(float64) != 0 {
		t.Errorf("after pull ahead/behind = %v/%v, want 0/0", changes["ahead"], changes["behind"])
	}
}

func TestGitPullDivergedFFOnlyRefuses(t *testing.T) {
	cloneDir, otherDir := newFetchPullRepo(t)
	app := setupGitSyncProject(t, cloneDir)

	divergeState(t, cloneDir, otherDir)

	headBefore := gitOutputAt(t, cloneDir, "rev-parse", "HEAD")
	code, payload, body := postGitSync(t, app, "/api/projects/demo/git/pull", `{}`)
	if code != http.StatusConflict {
		t.Fatalf("pull status = %d, want 409 (body=%s)", code, body)
	}
	if payload["diverged"] != true {
		t.Errorf("diverged = %v, want true (body=%s)", payload["diverged"], body)
	}
	if gitOutputAt(t, cloneDir, "rev-parse", "HEAD") != headBefore {
		t.Error("HEAD moved on a refused ff-only pull")
	}
}

func TestGitPullRebaseDiverged(t *testing.T) {
	cloneDir, otherDir := newFetchPullRepo(t)
	app := setupGitSyncProject(t, cloneDir)

	divergeState(t, cloneDir, otherDir)

	code, payload, body := postGitSync(t, app, "/api/projects/demo/git/pull", `{"mode": "rebase"}`)
	if code != http.StatusOK || payload["success"] != true {
		t.Fatalf("rebase pull status = %d body=%s", code, body)
	}

	log := gitOutputAt(t, cloneDir, "log", "--format=%s")
	if !strings.Contains(log, "local commit") || !strings.Contains(log, "remote commit") {
		t.Errorf("log after rebase = %q", log)
	}
	if subject := gitOutputAt(t, cloneDir, "log", "-1", "--format=%s"); subject != "local commit" {
		t.Errorf("top commit = %q, want the rebased local commit", subject)
	}
	if op := operationInProgress(cloneDir); op != "" {
		t.Errorf("%s left in progress after a successful pull", op)
	}
}

func TestGitPullMergeDiverged(t *testing.T) {
	cloneDir, otherDir := newFetchPullRepo(t)
	app := setupGitSyncProject(t, cloneDir)

	divergeState(t, cloneDir, otherDir)

	code, payload, body := postGitSync(t, app, "/api/projects/demo/git/pull", `{"mode": "merge"}`)
	if code != http.StatusOK || payload["success"] != true {
		t.Fatalf("merge pull status = %d body=%s", code, body)
	}

	parents := strings.Fields(gitOutputAt(t, cloneDir, "log", "-1", "--format=%P"))
	if len(parents) != 2 {
		t.Errorf("merge commit parents = %v, want 2", parents)
	}
	if op := operationInProgress(cloneDir); op != "" {
		t.Errorf("%s left in progress after a successful pull", op)
	}
}

func TestGitPullConflictRestoresWorkingTree(t *testing.T) {
	for _, mode := range []string{"merge", "rebase"} {
		t.Run(mode, func(t *testing.T) {
			cloneDir, otherDir := newFetchPullRepo(t)
			app := setupGitSyncProject(t, cloneDir)

			conflictState(t, cloneDir, otherDir)

			statusBefore := gitStatus(t, cloneDir)
			headBefore := gitOutputAt(t, cloneDir, "rev-parse", "HEAD")

			code, payload, body := postGitSync(t, app, "/api/projects/demo/git/pull",
				`{"mode": "`+mode+`"}`)
			if code != http.StatusConflict {
				t.Fatalf("pull status = %d, want 409 (body=%s)", code, body)
			}
			conflicts, _ := payload["conflicts"].([]any)
			if len(conflicts) != 1 || conflicts[0] != "a.txt" {
				t.Errorf("conflicts = %v, want [a.txt]", payload["conflicts"])
			}

			if got := gitStatus(t, cloneDir); got != statusBefore {
				t.Errorf("working tree changed after conflict:\nbefore:\n%s\nafter:\n%s", statusBefore, got)
			}
			if gitOutputAt(t, cloneDir, "rev-parse", "HEAD") != headBefore {
				t.Error("HEAD moved after a conflicted pull")
			}
			if got := readFile(t, filepath.Join(cloneDir, "a.txt")); got != "local version\n" {
				t.Errorf("a.txt after abort = %q, want the pre-pull content", got)
			}
			if op := operationInProgress(cloneDir); op != "" {
				t.Errorf("%s left in progress after abort", op)
			}
		})
	}
}

func TestGitPullRefusedWhileTaskRunning(t *testing.T) {
	cloneDir, otherDir := newFetchPullRepo(t)
	app := setupGitSyncProject(t, cloneDir)

	commitFile(t, otherDir, "b.txt", "remote\n", "remote commit")
	gitOutputAt(t, otherDir, "push", "-q", "origin", "main")

	db.Client().Task.Create().
		SetPrompt("work in the project").
		SetStatus(entTask.StatusRunning).
		SetCheckpointDir(cloneDir).
		SaveX(context.Background())

	code, payload, body := postGitSync(t, app, "/api/projects/demo/git/pull", `{}`)
	if code != http.StatusConflict {
		t.Fatalf("pull with running task status = %d, want 409 (body=%s)", code, body)
	}
	if msg, _ := payload["message"].(string); !strings.Contains(msg, "running") {
		t.Errorf("message = %q, want it to name the running task", msg)
	}

	// fetch only updates remote-tracking refs, so it stays allowed.
	code, payload, body = postGitSync(t, app, "/api/projects/demo/git/fetch", `{}`)
	if code != http.StatusOK || payload["success"] != true {
		t.Fatalf("fetch with running task status = %d body=%s", code, body)
	}
}

// A task running in a bundle folder (the project path, not a git repository
// itself) also guards a pull into one of the bundle's repositories.
func TestGitPullRefusedWhileBundleTaskRunning(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	base := t.TempDir()
	remoteDir := filepath.Join(base, "remote.git")
	bundleDir := filepath.Join(base, "bundle")
	apiDir := filepath.Join(bundleDir, "api")
	elsewhereDir := filepath.Join(base, "elsewhere")

	gitOutputAt(t, base, "init", "-q", "--bare", "-b", "main", remoteDir)
	if err := os.MkdirAll(bundleDir, 0o755); err != nil {
		t.Fatalf("mkdir bundle: %v", err)
	}
	gitOutputAt(t, base, "clone", "-q", remoteDir, apiDir)
	gitOutputAt(t, apiDir, "config", "user.name", "test")
	gitOutputAt(t, apiDir, "config", "user.email", "test@example.com")
	commitFile(t, apiDir, "a.txt", "one\n", "initial")
	gitOutputAt(t, apiDir, "push", "-q", "-u", "origin", "main")
	gitOutputAt(t, base, "clone", "-q", remoteDir, elsewhereDir)
	gitOutputAt(t, elsewhereDir, "config", "user.name", "test")
	gitOutputAt(t, elsewhereDir, "config", "user.email", "test@example.com")
	commitFile(t, elsewhereDir, "b.txt", "remote\n", "remote commit")
	gitOutputAt(t, elsewhereDir, "push", "-q", "origin", "main")

	app := setupGitSyncProject(t, bundleDir)
	db.Client().Task.Create().
		SetPrompt("work in the bundle folder").
		SetStatus(entTask.StatusRunning).
		SetCheckpointDir(bundleDir).
		SaveX(context.Background())

	headBefore := gitOutputAt(t, apiDir, "rev-parse", "HEAD")
	code, payload, body := postGitSync(t, app, "/api/projects/demo/git/pull?repo=api", `{}`)
	if code != http.StatusConflict {
		t.Fatalf("bundle pull with running task status = %d, want 409 (body=%s)", code, body)
	}
	if msg, _ := payload["message"].(string); !strings.Contains(msg, "running") {
		t.Errorf("message = %q, want it to name the running task", msg)
	}
	if gitOutputAt(t, apiDir, "rev-parse", "HEAD") != headBefore {
		t.Error("api HEAD moved after a refused pull")
	}
}

func TestGitPullDetachedOrNoUpstream(t *testing.T) {
	cloneDir, _ := newFetchPullRepo(t)
	app := setupGitSyncProject(t, cloneDir)

	gitOutputAt(t, cloneDir, "checkout", "-q", "--detach", "HEAD")
	code, payload, body := postGitSync(t, app, "/api/projects/demo/git/pull", `{}`)
	if code != http.StatusBadRequest {
		t.Errorf("detached HEAD pull status = %d, want 400 (body=%s)", code, body)
	}
	if msg, _ := payload["message"].(string); !strings.Contains(msg, "detached") {
		t.Errorf("message = %q, want it to mention detached HEAD", msg)
	}

	gitOutputAt(t, cloneDir, "checkout", "-q", "-b", "feature")
	code, payload, body = postGitSync(t, app, "/api/projects/demo/git/pull", `{}`)
	if code != http.StatusBadRequest {
		t.Errorf("no-upstream pull status = %d, want 400 (body=%s)", code, body)
	}
	if msg, _ := payload["message"].(string); !strings.Contains(msg, "upstream") {
		t.Errorf("message = %q, want it to mention the missing upstream", msg)
	}
}

func TestGitPullRejectsInvalidMode(t *testing.T) {
	cloneDir, _ := newFetchPullRepo(t)
	app := setupGitSyncProject(t, cloneDir)

	code, _, body := postGitSync(t, app, "/api/projects/demo/git/pull", `{"mode": "squash"}`)
	if code != http.StatusBadRequest {
		t.Errorf("invalid mode status = %d, want 400 (body=%s)", code, body)
	}
}
