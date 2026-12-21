package server

import (
	"context"
	"net/http"
	"strconv"
	"testing"

	"github.com/gofiber/fiber/v2"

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

	// PATCH clears the provider (follow project default); model stays.
	code, out = sheepJSON(t, app, http.MethodPatch, "/api/projects/목장/issues/"+strconv.Itoa(id), map[string]any{"provider": ""})
	if code != fiber.StatusOK {
		t.Fatalf("patch clear: code=%d out=%v", code, out)
	}
	data = out["data"].(map[string]any)
	if data["provider"] != "" || data["model"] != "kimi-k2" {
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
