package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/spf13/viper"

	"github.com/agurrrrr/shepherd/ent/sheep"
	"github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/internal/names"
)

// Sheep pool API (#11): POST /api/sheep carries model, GET returns model and
// the task the sheep is running, PATCH /api/sheep/:name/model sets and clears it.
// sheepPoolApp builds the sheep endpoints and seeds the provider_enabled_*
// defaults (config.Init only runs for a real daemon, so handler tests must
// set them themselves — same as withSheepNamingTestEnv). The seeded defaults
// stay set after the test: "all providers enabled" is the daemon default.
func sheepPoolApp(t *testing.T) *fiber.App {
	t.Helper()
	for _, p := range []string{"claude", "opencode", "pi", "grok", "codex", "antigravity", "embedded", "magi"} {
		viper.SetDefault("provider_enabled_"+p, true)
	}
	s := &Server{hub: NewSSEHub()}
	app := fiber.New()
	app.Get("/api/sheep", s.handleListSheep)
	app.Post("/api/sheep", s.handleCreateSheep)
	app.Get("/api/sheep/:name", s.handleGetSheep)
	app.Patch("/api/sheep/:name/provider", s.handleUpdateSheepProvider)
	app.Patch("/api/sheep/:name/model", s.handleUpdateSheepModel)
	return app
}

func sheepJSON(t *testing.T, app *fiber.App, method, path string, body map[string]any) (int, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rdr = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, rdr)
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	data, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(data, &out)
	return resp.StatusCode, out
}

func TestCreateSheepWithModel(t *testing.T) {
	client := withSheepTestEnv(t)
	ctx := context.Background()
	app := sheepPoolApp(t)

	code, out := sheepJSON(t, app, http.MethodPost, "/api/sheep", map[string]any{
		"name": "양동이", "provider": "claude", "model": "sonnet",
	})
	if code != fiber.StatusOK {
		t.Fatalf("create: code=%d out=%v", code, out)
	}
	data := out["data"].(map[string]any)
	if data["model"] != "sonnet" {
		t.Errorf("response model = %v, want sonnet", data["model"])
	}

	s, err := client.Sheep.Query().Where(sheep.Name("양동이")).Only(ctx)
	if err != nil {
		t.Fatalf("sheep not persisted: %v", err)
	}
	if s.Model != "sonnet" {
		t.Errorf("stored model = %q, want sonnet", s.Model)
	}
}

func TestCreateSheepRejectsDisabledProvider(t *testing.T) {
	withSheepTestEnv(t)
	app := sheepPoolApp(t)

	viper.Set("provider_enabled_grok", false)
	t.Cleanup(func() { viper.Set("provider_enabled_grok", true) })

	code, out := sheepJSON(t, app, http.MethodPost, "/api/sheep", map[string]any{
		"name": "양말이", "provider": "grok",
	})
	if code != fiber.StatusBadRequest {
		t.Fatalf("code = %d, want 400 (out %v)", code, out)
	}
}

func TestSheepModelPatchAndRead(t *testing.T) {
	client := withSheepTestEnv(t)
	ctx := context.Background()
	app := sheepPoolApp(t)

	_, err := client.Sheep.Create().SetName("메에롱").SetStatus(sheep.StatusIdle).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Set a model.
	code, out := sheepJSON(t, app, http.MethodPatch, "/api/sheep/메에롱/model", map[string]any{"model": "opus"})
	if code != fiber.StatusOK {
		t.Fatalf("patch model: code=%d out=%v", code, out)
	}
	s, err := client.Sheep.Query().Where(sheep.Name("메에롱")).Only(ctx)
	if err != nil || s.Model != "opus" {
		t.Fatalf("model not persisted: sheep=%v err=%v", s, err)
	}

	// GET returns the model.
	code, out = sheepJSON(t, app, http.MethodGet, "/api/sheep/메에롱", nil)
	if code != fiber.StatusOK {
		t.Fatalf("get: code=%d out=%v", code, out)
	}
	if out["data"].(map[string]any)["model"] != "opus" {
		t.Errorf("GET model = %v, want opus", out["data"].(map[string]any)["model"])
	}

	// Empty model clears it.
	code, _ = sheepJSON(t, app, http.MethodPatch, "/api/sheep/메에롱/model", map[string]any{"model": ""})
	if code != fiber.StatusOK {
		t.Fatalf("clear model: code=%d", code)
	}
	s, _ = client.Sheep.Query().Where(sheep.Name("메에롱")).Only(ctx)
	if s.Model != "" {
		t.Errorf("model = %q after clear, want empty", s.Model)
	}

	// Unknown sheep → 404.
	code, _ = sheepJSON(t, app, http.MethodPatch, "/api/sheep/없는양/model", map[string]any{"model": "opus"})
	if code != fiber.StatusNotFound {
		t.Errorf("unknown sheep: code = %d, want 404", code)
	}
}

// A sheep's model was picked for its provider (shepherd #79): an embedded
// endpoint left on a sheep that moved to Claude reached `claude --model`.
func TestSheepProviderChangeDropsModel(t *testing.T) {
	client := withSheepTestEnv(t)
	ctx := context.Background()
	app := sheepPoolApp(t)

	client.Sheep.Create().SetName("메에롱").SetProvider("embedded").SetModel("qwen3.8-flash-next2").SaveX(ctx)

	steps := []struct {
		name      string
		provider  string
		setModel  string
		wantModel string
	}{
		{"same provider keeps the model", "embedded", "", "qwen3.8-flash-next2"},
		{"another provider drops it", "claude", "", ""},
		{"auto runs on claude and keeps a claude model", "auto", "opus", "opus"},
		{"back to claude keeps it too", "claude", "", "opus"},
		{"embedded drops the claude model", "embedded", "", ""},
	}
	for _, step := range steps {
		if step.setModel != "" {
			if code, out := sheepJSON(t, app, http.MethodPatch, "/api/sheep/메에롱/model", map[string]any{"model": step.setModel}); code != fiber.StatusOK {
				t.Fatalf("%s: set model: code=%d out=%v", step.name, code, out)
			}
		}
		code, out := sheepJSON(t, app, http.MethodPatch, "/api/sheep/메에롱/provider", map[string]any{"provider": step.provider})
		if code != fiber.StatusOK {
			t.Fatalf("%s: code=%d out=%v", step.name, code, out)
		}
		s := client.Sheep.Query().Where(sheep.Name("메에롱")).OnlyX(ctx)
		if string(s.Provider) != step.provider || s.Model != step.wantModel {
			t.Fatalf("%s: stored = %s/%q, want %s/%q", step.name, s.Provider, s.Model, step.provider, step.wantModel)
		}
	}

	if code, _ := sheepJSON(t, app, http.MethodPatch, "/api/sheep/없는양/provider", map[string]any{"provider": "claude"}); code != fiber.StatusBadRequest {
		t.Errorf("unknown sheep: code = %d, want 400", code)
	}
}

// The manager's tasks run on the shepherd_model setting. It follows the
// manager's provider on this endpoint too, the one `shepherd set-provider`
// and API callers use instead of the shepherd settings.
func TestManagerProviderChangeDropsShepherdModel(t *testing.T) {
	client := withSheepTestEnv(t)
	app := sheepPoolApp(t)
	client.Sheep.Create().SetName(names.ManagerName).SetProvider("embedded").SaveX(context.Background())
	t.Cleanup(func() { viper.Set("shepherd_model", nil) })

	steps := []struct {
		name      string
		setting   string
		provider  string
		wantModel string
	}{
		{"same provider keeps the setting", "qwen3.8-flash-next2", "embedded", "qwen3.8-flash-next2"},
		{"another provider drops it", "qwen3.8-flash-next2", "claude", ""},
		{"auto runs on claude and keeps a claude model", "opus", "auto", "opus"},
		{"embedded drops the claude model", "opus", "embedded", ""},
	}
	for _, step := range steps {
		viper.Set("shepherd_model", step.setting)
		code, out := sheepJSON(t, app, http.MethodPatch, "/api/sheep/"+names.ManagerName+"/provider", map[string]any{"provider": step.provider})
		if code != fiber.StatusOK {
			t.Fatalf("%s: code=%d out=%v", step.name, code, out)
		}
		if got := viper.GetString("shepherd_model"); got != step.wantModel {
			t.Fatalf("%s: shepherd_model = %q, want %q", step.name, got, step.wantModel)
		}
	}
}

func TestListSheepReportsCurrentTask(t *testing.T) {
	client := withSheepTestEnv(t)
	ctx := context.Background()
	app := sheepPoolApp(t)

	proj := client.Project.Create().SetName("목장").SetPath("/tmp/목장").SaveX(ctx)
	busy := client.Sheep.Create().SetName("양철이").SetStatus(sheep.StatusWorking).SaveX(ctx)
	client.Sheep.Create().SetName("양순이").SetStatus(sheep.StatusIdle).SetModel("haiku").SaveX(ctx)

	client.Task.Create().
		SetPrompt("running work").
		SetStatus(task.StatusRunning).
		SetSheep(busy).
		SetProject(proj).
		SaveX(ctx)

	code, out := sheepJSON(t, app, http.MethodGet, "/api/sheep", nil)
	if code != fiber.StatusOK {
		t.Fatalf("list: code=%d out=%v", code, out)
	}
	items := out["data"].([]any)
	if len(items) != 2 {
		t.Fatalf("expected 2 sheep, got %d", len(items))
	}

	var busyItem, idleItem map[string]any
	for _, raw := range items {
		item := raw.(map[string]any)
		if item["name"] == "양철이" {
			busyItem = item
		} else {
			idleItem = item
		}
	}
	if busyItem == nil || idleItem == nil {
		t.Fatalf("sheep rows missing: %v", items)
	}

	cur, ok := busyItem["current_task"].(map[string]any)
	if !ok {
		t.Fatalf("busy sheep has no current_task: %v", busyItem)
	}
	if cur["project"] != "목장" {
		t.Errorf("current_task project = %v, want 목장", cur["project"])
	}
	if _, hasID := cur["task_id"]; !hasID {
		t.Errorf("current_task has no task_id: %v", cur)
	}
	if idleItem["current_task"] != nil {
		t.Errorf("idle sheep should have no current_task: %v", idleItem)
	}
	if idleItem["model"] != "haiku" {
		t.Errorf("idle sheep model = %v, want haiku", idleItem["model"])
	}
}
