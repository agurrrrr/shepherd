package server

import (
	"context"
	"net/http"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/spf13/viper"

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

	// Empty provider clears it (follow global default). The model was picked
	// for opencode, so it goes with it.
	code, out = sheepJSON(t, app, http.MethodPatch, "/api/projects/목장", map[string]any{"default_provider": ""})
	if code != fiber.StatusOK {
		t.Fatalf("clear: code=%d out=%v", code, out)
	}
	p, _ = client.Project.Query().Where(entProject.Name("목장")).Only(ctx)
	if p.DefaultProvider != "" || p.DefaultModel != "" {
		t.Errorf("after clear = %q/%q, want both empty", p.DefaultProvider, p.DefaultModel)
	}

	// Nothing to update → 400.
	code, _ = sheepJSON(t, app, http.MethodPatch, "/api/projects/목장", map[string]any{})
	if code != fiber.StatusBadRequest {
		t.Errorf("empty patch: code = %d, want 400", code)
	}
}

// The default model is stored with the provider it was picked for (shepherd
// #79): an embedded endpoint left on a project that moved to Claude reached
// `claude --model`.
func TestProjectDefaultModelStaysWithItsProvider(t *testing.T) {
	client := withSheepTestEnv(t)
	ctx := context.Background()
	client.Project.Create().SetName("목장").SetPath("/tmp/목장").SaveX(ctx)
	viper.Set("default_provider", "embedded")
	t.Cleanup(func() { viper.Set("default_provider", nil) })

	app := projectDefaultsApp(t)
	steps := []struct {
		name         string
		patch        map[string]any
		wantProvider string
		wantModel    string
	}{
		{"model on a project that follows the global provider fixes that provider",
			map[string]any{"default_model": "qwen3.8-flash-next2"}, "embedded", "qwen3.8-flash-next2"},
		{"another provider drops the model",
			map[string]any{"default_provider": "claude"}, "claude", ""},
		{"a model of the new provider is kept",
			map[string]any{"default_model": "opus"}, "claude", "opus"},
		{"auto runs on claude and keeps its model",
			map[string]any{"default_provider": "auto"}, "auto", "opus"},
		{"provider and model together are stored as sent",
			map[string]any{"default_provider": "embedded", "default_model": "qwen3.8-flash-next2"}, "embedded", "qwen3.8-flash-next2"},
		{"hidden alone leaves the pair",
			map[string]any{"hidden": false}, "embedded", "qwen3.8-flash-next2"},
	}
	for _, step := range steps {
		code, out := sheepJSON(t, app, http.MethodPatch, "/api/projects/목장", step.patch)
		if code != fiber.StatusOK {
			t.Fatalf("%s: code=%d out=%v", step.name, code, out)
		}
		data := out["data"].(map[string]any)
		if data["default_provider"] != step.wantProvider || data["default_model"] != step.wantModel {
			t.Fatalf("%s: answer = %v/%v, want %s/%s", step.name, data["default_provider"], data["default_model"], step.wantProvider, step.wantModel)
		}
		p := client.Project.Query().Where(entProject.Name("목장")).OnlyX(ctx)
		if p.DefaultProvider != step.wantProvider || p.DefaultModel != step.wantModel {
			t.Fatalf("%s: stored = %s/%s, want %s/%s", step.name, p.DefaultProvider, p.DefaultModel, step.wantProvider, step.wantModel)
		}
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
