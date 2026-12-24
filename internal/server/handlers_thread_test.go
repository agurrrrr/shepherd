package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/gofiber/fiber/v2"

	entTask "github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/internal/db"
)

func threadApp(t *testing.T) *fiber.App {
	t.Helper()
	withServerTestDB(t)
	s := &Server{hub: NewSSEHub()}
	app := fiber.New()
	app.Get("/api/projects/:name/threads", s.handleListThreads)
	app.Post("/api/projects/:name/threads", s.handleCreateThread)
	app.Get("/api/threads/:id", s.handleGetThread)
	app.Patch("/api/threads/:id", s.handleUpdateThread)
	app.Delete("/api/threads/:id", s.handleDeleteThread)
	app.Get("/api/tasks", s.handleListTasks)
	app.Post("/api/tasks", s.handleCreateTask)
	app.Get("/api/tasks/:id", s.handleGetTask)
	app.Post("/api/projects/:name/issues/:id/execute", s.handleExecuteIssue)
	app.Delete("/api/projects/:name/issues/:id", s.handleDeleteIssue)
	return app
}

func patchJSON(t *testing.T, app *fiber.App, url string, body map[string]any) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPatch, url, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test %s: %v", url, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("decode %s: %s", url, out)
	}
	return resp.StatusCode, payload
}

func dataMap(payload map[string]any) map[string]any {
	m, _ := payload["data"].(map[string]any)
	return m
}

func intField(m map[string]any, key string) int {
	f, _ := m[key].(float64)
	return int(f)
}

// TestIssueThreadDeleteAPI (#37, #72): a live issue's thread closes by hand,
// and after the issue is deleted the remaining thread can be closed and removed.
func TestIssueThreadDeleteAPI(t *testing.T) {
	app := threadApp(t)
	ctx := context.Background()
	client := db.Client()
	proj := client.Project.Create().SetName("alpha").SetPath("/ws/alpha").SaveX(ctx)
	iss := client.Issue.Create().SetTitle("Issue to delete").SetProject(proj).SaveX(ctx)
	issueID := iss.ID

	if code, out := postJSON(t, app, "/api/projects/alpha/issues/"+strconv.Itoa(issueID)+"/execute", nil); code != http.StatusOK {
		t.Fatalf("execute issue: %d %v", code, out)
	}
	client.Task.Update().SetStatus(entTask.StatusCompleted).ExecX(ctx)

	code, out := getJSON(t, app, "/api/projects/alpha/threads")
	if code != http.StatusOK {
		t.Fatalf("list threads after execute: %d %v", code, out)
	}
	var issueThreadID int
	for _, row := range out["data"].([]any) {
		rowMap := row.(map[string]any)
		if rowMap["kind"] == "issue" && intField(rowMap, "issue_id") == issueID {
			issueThreadID = intField(rowMap, "id")
		}
	}
	if issueThreadID == 0 {
		t.Fatalf("issue thread not listed: %v", out)
	}

	code, out = patchJSON(t, app, "/api/threads/"+strconv.Itoa(issueThreadID), map[string]any{"status": "closed"})
	if got := dataMap(out); code != http.StatusOK || got["status"] != "closed" {
		t.Fatalf("close live issue thread: %d %v, want 200 with status closed", code, out)
	}

	code, out = deleteJSON(t, app, "/api/projects/alpha/issues/"+strconv.Itoa(issueID))
	if code != http.StatusOK {
		t.Fatalf("delete issue: %d %v", code, out)
	}
	code, out = patchJSON(t, app, "/api/threads/"+strconv.Itoa(issueThreadID), map[string]any{"status": "closed"})
	if code != http.StatusOK {
		t.Fatalf("close deleted issue thread: %d %v", code, out)
	}
	code, out = deleteJSON(t, app, "/api/threads/"+strconv.Itoa(issueThreadID))
	if code != http.StatusOK {
		t.Fatalf("delete deleted issue thread: %d %v", code, out)
	}
	if code, _ := getJSON(t, app, "/api/threads/"+strconv.Itoa(issueThreadID)); code != http.StatusNotFound {
		t.Errorf("deleted issue thread still readable: %d, want 404", code)
	}
}

func TestThreadAPI(t *testing.T) {
	app := threadApp(t)
	ctx := context.Background()
	client := db.Client()
	client.Project.Create().SetName("alpha").SetPath("/ws/alpha").SaveX(ctx)
	client.Project.Create().SetName("beta").SetPath("/ws/beta").SaveX(ctx)

	code, out := postJSON(t, app, "/api/projects/alpha/threads", map[string]any{"title": "Refactor"})
	if code != http.StatusOK {
		t.Fatalf("create thread: %d %v", code, out)
	}
	refactor := intField(dataMap(out), "id")
	code, out = postJSON(t, app, "/api/projects/alpha/threads", nil)
	if code != http.StatusOK {
		t.Fatalf("create untitled thread: %d %v", code, out)
	}
	untitled := intField(dataMap(out), "id")
	if code, _ := postJSON(t, app, "/api/projects/nope/threads", nil); code != http.StatusNotFound {
		t.Errorf("thread in a missing project: %d, want 404", code)
	}

	code, out = postJSON(t, app, "/api/tasks", map[string]any{
		"prompt": "first", "project_name": "alpha", "thread_id": refactor,
	})
	if code != http.StatusOK || intField(dataMap(out), "thread_id") != refactor {
		t.Fatalf("task in thread: %d %v, want thread_id %d", code, out, refactor)
	}
	taskID := intField(dataMap(out), "task_id")

	code, out = postJSON(t, app, "/api/tasks", map[string]any{"prompt": "plain", "project_name": "alpha"})
	if code != http.StatusOK {
		t.Fatalf("task without thread: %d %v", code, out)
	}
	defaultID := intField(dataMap(out), "thread_id")
	if defaultID == 0 || defaultID == refactor || defaultID == untitled {
		t.Errorf("task without thread_id joined thread %d, want the default thread", defaultID)
	}

	code, out = getJSON(t, app, "/api/projects/alpha/threads")
	if code != http.StatusOK {
		t.Fatalf("list: %d %v", code, out)
	}
	rows, _ := out["data"].([]any)
	if len(rows) != 3 {
		t.Fatalf("threads = %v, want refactor, untitled and default", rows)
	}
	first := rows[0].(map[string]any)
	if first["title"] != "Refactor" || first["status"] != "open" || first["merge_state"] != "none" ||
		first["kind"] != "chat" || intField(first, "pending_count") != 1 || intField(first, "running_task_id") != 0 {
		t.Errorf("listed thread = %v, want open chat Refactor with one pending task", first)
	}

	client.Task.UpdateOneID(taskID).SetStatus(entTask.StatusRunning).
		SetSheep(client.Sheep.Create().SetName("양순이").SaveX(ctx)).ExecX(ctx)
	code, out = getJSON(t, app, "/api/threads/"+strconv.Itoa(refactor))
	if got := dataMap(out); code != http.StatusOK || intField(got, "running_task_id") != taskID ||
		got["running_sheep"] != "양순이" || got["project"] != "alpha" {
		t.Errorf("thread detail = %d %v, want running task #%d on 양순이", code, out, taskID)
	}

	code, out = getJSON(t, app, "/api/tasks?thread="+strconv.Itoa(refactor))
	if items, _ := out["data"].([]any); code != http.StatusOK || len(items) != 1 ||
		intField(items[0].(map[string]any), "thread_id") != refactor {
		t.Errorf("task list filtered by thread = %d %v, want only task #%d", code, out, taskID)
	}
	code, out = getJSON(t, app, "/api/tasks/"+strconv.Itoa(taskID))
	if code != http.StatusOK || intField(dataMap(out), "thread_id") != refactor {
		t.Errorf("task detail = %d %v, want thread_id %d", code, out, refactor)
	}

	t.Run("task creation refuses foreign and closed threads", func(t *testing.T) {
		code, out := postJSON(t, app, "/api/tasks", map[string]any{
			"prompt": "x", "project_name": "beta", "thread_id": refactor,
		})
		if code != http.StatusBadRequest {
			t.Errorf("thread of another project: %d %v, want 400", code, out)
		}
		if code, out := patchJSON(t, app, "/api/threads/"+strconv.Itoa(untitled), map[string]any{"status": "closed"}); code != http.StatusOK {
			t.Fatalf("close idle thread: %d %v", code, out)
		}
		code, out = postJSON(t, app, "/api/tasks", map[string]any{
			"prompt": "x", "project_name": "alpha", "thread_id": untitled,
		})
		if code != http.StatusBadRequest {
			t.Errorf("closed thread: %d %v, want 400", code, out)
		}
		code, out = postJSON(t, app, "/api/tasks", map[string]any{
			"prompt": "x", "project_name": "alpha", "thread_id": 99999,
		})
		if code != http.StatusBadRequest {
			t.Errorf("missing thread: %d %v, want 400", code, out)
		}
	})

	t.Run("patch", func(t *testing.T) {
		code, out := patchJSON(t, app, "/api/threads/"+strconv.Itoa(refactor), map[string]any{"title": "Rename"})
		if code != http.StatusOK || dataMap(out)["title"] != "Rename" {
			t.Errorf("rename: %d %v", code, out)
		}
		if code, out := patchJSON(t, app, "/api/threads/"+strconv.Itoa(refactor), map[string]any{"status": "closed"}); code != http.StatusConflict {
			t.Errorf("close with a running task: %d %v, want 409", code, out)
		}
		if code, out := patchJSON(t, app, "/api/threads/"+strconv.Itoa(defaultID), map[string]any{"status": "closed"}); code != http.StatusConflict {
			t.Errorf("close the default thread: %d %v, want 409", code, out)
		}
		if code, out := patchJSON(t, app, "/api/threads/"+strconv.Itoa(refactor), map[string]any{"status": "gone"}); code != http.StatusBadRequest {
			t.Errorf("bad status: %d %v, want 400", code, out)
		}
		code, out = patchJSON(t, app, "/api/threads/"+strconv.Itoa(untitled), map[string]any{"status": "open"})
		if got := dataMap(out); code != http.StatusOK || got["status"] != "open" || got["closed_at"] != "" {
			t.Errorf("reopen: %d %v", code, out)
		}
		if code, _ := getJSON(t, app, "/api/threads/99999"); code != http.StatusNotFound {
			t.Errorf("missing thread detail: %d, want 404", code)
		}
	})
}
