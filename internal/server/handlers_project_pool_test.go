package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/spf13/viper"

	"github.com/agurrrrr/shepherd/ent/sheep"
	"github.com/agurrrrr/shepherd/internal/db"
)

// Creating a project never creates or assigns a sheep. With an empty pool the
// response carries first-run guidance naming both ways to create one.
func TestCreateProjectDoesNotCreateSheepAndReturnsNotice(t *testing.T) {
	withServerTestDB(t)
	ctx := context.Background()

	s := &Server{hub: NewSSEHub()}
	app := fiber.New()
	app.Post("/api/projects", s.handleCreateProject)
	app.Get("/api/sheep", s.handleListSheep)

	code, out := sheepJSON(t, app, http.MethodPost, "/api/projects", map[string]any{
		"name": "demo", "path": t.TempDir(),
	})
	if code != fiber.StatusOK {
		t.Fatalf("create project: code=%d out=%v", code, out)
	}
	data := out["data"].(map[string]any)
	if _, ok := data["assigned_sheep"]; ok {
		t.Errorf("project create response still carries assigned_sheep: %v", data)
	}
	notice, _ := data["notice"].(string)
	if !strings.Contains(notice, "shepherd spawn --provider") || !strings.Contains(notice, "설정 → 양") {
		t.Errorf("first-run notice missing spawn/settings guidance: %q", notice)
	}

	n, err := db.Client().Sheep.Query().Count(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("project creation created %d sheep, want 0", n)
	}
}

// Adding the first task while the pool is empty still queues it and shows the
// same guidance in the response.
func TestCreateTaskWithEmptyPoolReturnsNotice(t *testing.T) {
	withServerTestDB(t)
	ctx := context.Background()

	project := db.Client().Project.Create().SetName("demo").SetPath(t.TempDir()).SaveX(ctx)
	_ = project

	s := &Server{hub: NewSSEHub()}
	app := fiber.New()
	app.Post("/api/tasks", s.handleCreateTask)

	code, out := sheepJSON(t, app, http.MethodPost, "/api/tasks", map[string]any{
		"prompt": "first work", "project_name": "demo",
	})
	if code != fiber.StatusOK {
		t.Fatalf("create task: code=%d out=%v", code, out)
	}
	data := out["data"].(map[string]any)
	notice, _ := data["notice"].(string)
	if !strings.Contains(notice, "shepherd spawn --provider") {
		t.Errorf("task create notice missing spawn guidance: %q", notice)
	}
}

// /api/sheep no longer exposes the removed sheep→project edge field.
func TestSheepListOmitsRemovedProjectField(t *testing.T) {
	client := withSheepTestEnv(t)
	ctx := context.Background()
	app := sheepPoolApp(t)

	client.Sheep.Create().SetName("양순이").SetStatus(sheep.StatusIdle).SaveX(ctx)
	code, out := sheepJSON(t, app, http.MethodGet, "/api/sheep", nil)
	if code != fiber.StatusOK {
		t.Fatalf("list: code=%d out=%v", code, out)
	}
	item := out["data"].([]any)[0].(map[string]any)
	if _, ok := item["project"]; ok {
		t.Errorf("GET /api/sheep still exposes project: %v", item)
	}
}

// The removed project→sheep assign endpoint must not be registered: an
// authenticated POST reaches Fiber's 404 handler instead of a sheep handler.
func TestRemovedAssignEndpointReturns404(t *testing.T) {
	withShepherdTestEnv(t)
	viper.Set("auth_jwt_secret", "test-secret")
	srv := New(nil, nil, nil, "")
	token, err := GenerateAccessToken("verify", "test-secret", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/projects/demo/assign", strings.NewReader(`{"sheep_name":"x"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := srv.app.Test(req, -1)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST /api/projects/:name/assign status = %d, want 404 (%s)", resp.StatusCode, raw)
	}
}
