package server

import (
	"context"
	"net/http"
	"strconv"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/spf13/viper"

	entIssue "github.com/agurrrrr/shepherd/ent/issue"
)

// Issue provider/model overrides (#11): create and update carry them, the
// detail response returns them, and an invalid provider is 400.
func issueProviderApp(t *testing.T) *fiber.App {
	t.Helper()
	s := &Server{hub: NewSSEHub()}
	app := fiber.New()
	app.Post("/api/projects/:name/issues", s.handleCreateIssue)
	app.Get("/api/projects/:name/issues/:id", s.handleGetIssue)
	app.Patch("/api/projects/:name/issues/:id", s.handleUpdateIssue)
	return app
}

func TestIssueProviderModelRoundTrip(t *testing.T) {
	client := withSheepTestEnv(t)
	ctx := context.Background()
	client.Project.Create().SetName("목장").SetPath("/tmp/목장").SaveX(ctx)

	app := issueProviderApp(t)

	// Create with provider and model.
	code, out := sheepJSON(t, app, http.MethodPost, "/api/projects/목장/issues", map[string]any{
		"title": "울타리 고치기", "provider": "opencode", "model": "kimi-k2",
	})
	if code != fiber.StatusCreated {
		t.Fatalf("create: code=%d out=%v", code, out)
	}
	data := out["data"].(map[string]any)
	if data["provider"] != "opencode" || data["model"] != "kimi-k2" {
		t.Fatalf("create response = %v", data)
	}
	id := int(data["id"].(float64))

	// Invalid provider → 400.
	code, _ = sheepJSON(t, app, http.MethodPost, "/api/projects/목장/issues", map[string]any{
		"title": "없는 프로바이더", "provider": "nope",
	})
	if code != fiber.StatusBadRequest {
		t.Fatalf("invalid provider: code = %d, want 400", code)
	}

	// GET returns them.
	code, out = sheepJSON(t, app, http.MethodGet, "/api/projects/목장/issues/"+strconv.Itoa(id), nil)
	if code != fiber.StatusOK {
		t.Fatalf("get: code=%d out=%v", code, out)
	}
	data = out["data"].(map[string]any)
	if data["provider"] != "opencode" || data["model"] != "kimi-k2" {
		t.Fatalf("GET = %v", data)
	}

	// PATCH clears the provider (follow project default). The model was
	// picked for opencode, so it goes with it.
	code, out = sheepJSON(t, app, http.MethodPatch, "/api/projects/목장/issues/"+strconv.Itoa(id), map[string]any{"provider": ""})
	if code != fiber.StatusOK {
		t.Fatalf("patch clear: code=%d out=%v", code, out)
	}
	data = out["data"].(map[string]any)
	if data["provider"] != "" || data["model"] != "" {
		t.Fatalf("after clear = %v", data)
	}

	// Invalid provider on update → 400 and the row is unchanged.
	code, _ = sheepJSON(t, app, http.MethodPatch, "/api/projects/목장/issues/"+strconv.Itoa(id), map[string]any{"provider": "nope"})
	if code != fiber.StatusBadRequest {
		t.Fatalf("invalid provider on update: code = %d, want 400", code)
	}
	iss, err := client.Issue.Query().Where(entIssue.ID(id)).Only(ctx)
	if err != nil || iss.Provider != "" {
		t.Fatalf("provider should stay cleared: iss=%v err=%v", iss, err)
	}
}

// The issue model is stored with the provider it was picked for (shepherd #79).
// An issue that names no provider follows its project, then the global default.
func TestIssueModelStaysWithItsProvider(t *testing.T) {
	client := withSheepTestEnv(t)
	ctx := context.Background()
	client.Project.Create().SetName("목장").SetPath("/tmp/목장").SetDefaultProvider("embedded").SaveX(ctx)
	client.Project.Create().SetName("들판").SetPath("/tmp/들판").SaveX(ctx)
	viper.Set("default_provider", "opencode")
	t.Cleanup(func() { viper.Set("default_provider", nil) })

	app := issueProviderApp(t)

	// A model without a provider fixes the issue to the provider it follows.
	code, out := sheepJSON(t, app, http.MethodPost, "/api/projects/목장/issues", map[string]any{
		"title": "울타리", "model": "qwen3.8-flash-next2",
	})
	if code != fiber.StatusCreated {
		t.Fatalf("create: code=%d out=%v", code, out)
	}
	data := out["data"].(map[string]any)
	if data["provider"] != "embedded" || data["model"] != "qwen3.8-flash-next2" {
		t.Fatalf("create in a project with a default provider = %v/%v, want embedded/qwen3.8-flash-next2", data["provider"], data["model"])
	}
	path := "/api/projects/목장/issues/" + strconv.Itoa(int(data["id"].(float64)))

	steps := []struct {
		name         string
		patch        map[string]any
		wantProvider string
		wantModel    string
	}{
		{"another provider drops the model", map[string]any{"provider": "claude"}, "claude", ""},
		{"a model of the new provider is kept", map[string]any{"model": "opus"}, "claude", "opus"},
		{"auto runs on claude and keeps its model", map[string]any{"provider": "auto"}, "auto", "opus"},
		{"title alone leaves the pair", map[string]any{"title": "울타리 고치기"}, "auto", "opus"},
		{"following the project drops the model", map[string]any{"provider": ""}, "", ""},
		{"a model picked while following fixes the project provider", map[string]any{"model": "gemma"}, "embedded", "gemma"},
	}
	for _, step := range steps {
		code, out := sheepJSON(t, app, http.MethodPatch, path, step.patch)
		if code != fiber.StatusOK {
			t.Fatalf("%s: code=%d out=%v", step.name, code, out)
		}
		data := out["data"].(map[string]any)
		if data["provider"] != step.wantProvider || data["model"] != step.wantModel {
			t.Fatalf("%s: answer = %v/%v, want %s/%s", step.name, data["provider"], data["model"], step.wantProvider, step.wantModel)
		}
	}

	code, out = sheepJSON(t, app, http.MethodPost, "/api/projects/들판/issues", map[string]any{
		"title": "물통", "model": "local-llm/kimi",
	})
	if code != fiber.StatusCreated {
		t.Fatalf("create: code=%d out=%v", code, out)
	}
	data = out["data"].(map[string]any)
	if data["provider"] != "opencode" || data["model"] != "local-llm/kimi" {
		t.Fatalf("create in a project without a default provider = %v/%v, want the global opencode", data["provider"], data["model"])
	}
	if n := client.Issue.Query().Where(entIssue.ModelNEQ(""), entIssue.Or(entIssue.ProviderIsNil(), entIssue.ProviderEQ(""))).CountX(ctx); n != 0 {
		t.Fatalf("%d issues keep a model without a provider", n)
	}
}
