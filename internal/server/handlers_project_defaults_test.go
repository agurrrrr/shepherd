package server

import (
	"context"
	"net/http"
	"testing"

	"github.com/gofiber/fiber/v2"

	entProject "github.com/agurrrrr/shepherd/ent/project"
)

// Project default provider/model (#11): GET returns them, PATCH writes them,
// an invalid provider is 400, and "" clears the field back to the global
// default.
func projectDefaultsApp(t *testing.T) *fiber.App {
	t.Helper()
	s := &Server{hub: NewSSEHub()}
	app := fiber.New()
	app.Get("/api/projects", s.handleListProjects)
	app.Get("/api/projects/:name", s.handleGetProject)
	app.Patch("/api/projects/:name", s.handleUpdateProject)
	return app
}

func TestProjectDefaultsRoundTrip(t *testing.T) {
	client := withSheepTestEnv(t)
	ctx := context.Background()
	client.Project.Create().SetName("목장").SetPath("/tmp/목장").SaveX(ctx)

	app := projectDefaultsApp(t)

	// GET list carries the fields (empty = follow global).
	code, out := sheepJSON(t, app, http.MethodGet, "/api/projects", nil)
	if code != fiber.StatusOK {
		t.Fatalf("list: code=%d out=%v", code, out)
	}
	item := out["data"].([]any)[0].(map[string]any)
	if item["default_provider"] != "" || item["default_model"] != "" {
		t.Errorf("fresh project should have empty defaults: %v", item)
	}

	// PATCH sets both.
	code, out = sheepJSON(t, app, http.MethodPatch, "/api/projects/목장", map[string]any{
		"default_provider": "opencode", "default_model": "kimi-k2",
	})
	if code != fiber.StatusOK {
		t.Fatalf("patch: code=%d out=%v", code, out)
	}
	data := out["data"].(map[string]any)
	if data["default_provider"] != "opencode" || data["default_model"] != "kimi-k2" {
		t.Fatalf("patch response = %v", data)
	}

	p, err := client.Project.Query().Where(entProject.Name("목장")).Only(ctx)
	if err != nil || p.DefaultProvider != "opencode" || p.DefaultModel != "kimi-k2" {
		t.Fatalf("defaults not persisted: project=%v err=%v", p, err)
	}

	// GET detail returns them.
	code, out = sheepJSON(t, app, http.MethodGet, "/api/projects/목장", nil)
	if code != fiber.StatusOK {
		t.Fatalf("get: code=%d out=%v", code, out)
	}
	data = out["data"].(map[string]any)
	if data["default_provider"] != "opencode" || data["default_model"] != "kimi-k2" {
		t.Fatalf("GET defaults = %v", data)
	}

	// Invalid provider → 400 and the stored value stays.
	code, _ = sheepJSON(t, app, http.MethodPatch, "/api/projects/목장", map[string]any{"default_provider": "nope"})
	if code != fiber.StatusBadRequest {
		t.Fatalf("invalid provider: code = %d, want 400", code)
	}

	// Empty provider clears it (follow global default); the model stays.
	code, out = sheepJSON(t, app, http.MethodPatch, "/api/projects/목장", map[string]any{"default_provider": ""})
	if code != fiber.StatusOK {
		t.Fatalf("clear: code=%d out=%v", code, out)
	}
	p, _ = client.Project.Query().Where(entProject.Name("목장")).Only(ctx)
	if p.DefaultProvider != "" {
		t.Errorf("default_provider = %q after clear, want empty", p.DefaultProvider)
	}
	if p.DefaultModel != "kimi-k2" {
		t.Errorf("default_model should be untouched by a provider-only patch, got %q", p.DefaultModel)
	}

	// Nothing to update → 400.
	code, _ = sheepJSON(t, app, http.MethodPatch, "/api/projects/목장", map[string]any{})
	if code != fiber.StatusBadRequest {
		t.Errorf("empty patch: code = %d, want 400", code)
	}
}

// hidden keeps working next to the new fields.
func TestProjectHiddenPatchStillWorks(t *testing.T) {
	client := withSheepTestEnv(t)
	ctx := context.Background()
	client.Project.Create().SetName("숨김이").SetPath("/tmp/숨김이").SaveX(ctx)

	app := projectDefaultsApp(t)
	code, out := sheepJSON(t, app, http.MethodPatch, "/api/projects/숨김이", map[string]any{"hidden": true})
	if code != fiber.StatusOK {
		t.Fatalf("hidden patch: code=%d out=%v", code, out)
	}
	p, _ := client.Project.Query().Where(entProject.Name("숨김이")).Only(ctx)
	if !p.Hidden {
		t.Errorf("project should be hidden after patch")
	}
}
