package server

import (
	"errors"
	"strings"

	"github.com/gofiber/fiber/v2"

	"github.com/agurrrrr/shepherd/ent"
	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/names"
	"github.com/agurrrrr/shepherd/internal/worker"
)

// GET /api/sheep
func (s *Server) handleListSheep(c *fiber.Ctx) error {
	sheepList, err := worker.List()
	if err != nil {
		return fail(c, fiber.StatusInternalServerError, err.Error())
	}

	running := map[string]*ent.Task{}
	if m, err := worker.RunningTaskBySheep(); err == nil {
		running = m
	}

	type sheepItem struct {
		Name        string            `json:"name"`
		Status      string            `json:"status"`
		Provider    string            `json:"provider"`
		Model       string            `json:"model,omitempty"`
		Project     string            `json:"project,omitempty"`
		CurrentTask *sheepCurrentTask `json:"current_task,omitempty"`
	}

	var result []sheepItem
	for _, s := range sheepList {
		item := sheepItem{
			Name:     s.Name,
			Status:   string(s.Status),
			Provider: string(s.Provider),
			Model:    s.Model,
		}
		if s.Edges.Project != nil {
			item.Project = s.Edges.Project.Name
		}
		if t := running[s.Name]; t != nil {
			item.CurrentTask = &sheepCurrentTask{ID: t.ID, Project: projectNameOf(t)}
		}
		result = append(result, item)
	}

	return success(c, result)
}

// sheepCurrentTask describes the task a sheep is running right now.
type sheepCurrentTask struct {
	ID      int    `json:"task_id"`
	Project string `json:"project,omitempty"`
}

// projectNameOf reads the task's project name from its eager-loaded edge.
func projectNameOf(t *ent.Task) string {
	if t.Edges.Project != nil {
		return t.Edges.Project.Name
	}
	return ""
}

// POST /api/sheep
func (s *Server) handleCreateSheep(c *fiber.Ctx) error {
	var body struct {
		Name     string `json:"name"`
		Provider string `json:"provider"`
		Model    string `json:"model"`
	}
	if err := c.BodyParser(&body); err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid request body")
	}

	opts := worker.CreateOptions{
		Name:     body.Name,
		Provider: body.Provider,
		Model:    body.Model,
	}
	if opts.Provider == "" {
		opts.Provider = "claude"
	}
	if !config.IsProviderEnabled(opts.Provider) {
		return fail(c, fiber.StatusBadRequest, "provider '"+opts.Provider+"' is disabled in settings")
	}

	newSheep, err := worker.CreateWithOptions(opts)
	if err != nil {
		return fail(c, fiber.StatusBadRequest, err.Error())
	}

	return success(c, map[string]interface{}{
		"name":     newSheep.Name,
		"status":   string(newSheep.Status),
		"provider": string(newSheep.Provider),
		"model":    newSheep.Model,
	})
}

// GET /api/sheep/:name
func (s *Server) handleGetSheep(c *fiber.Ctx) error {
	name := paramDecoded(c, "name")
	sheep, err := worker.Get(name)
	if err != nil {
		return fail(c, fiber.StatusNotFound, err.Error())
	}

	result := map[string]interface{}{
		"name":     sheep.Name,
		"status":   string(sheep.Status),
		"provider": string(sheep.Provider),
		"model":    sheep.Model,
	}
	if sheep.Edges.Project != nil {
		result["project"] = sheep.Edges.Project.Name
	}
	if running, err := worker.RunningTaskBySheep(); err == nil {
		if t := running[sheep.Name]; t != nil {
			result["current_task"] = sheepCurrentTask{ID: t.ID, Project: projectNameOf(t)}
		}
	}

	return success(c, result)
}

// DELETE /api/sheep/:name
func (s *Server) handleDeleteSheep(c *fiber.Ctx) error {
	name := paramDecoded(c, "name")
	if err := worker.Delete(name); err != nil {
		return fail(c, fiber.StatusNotFound, err.Error())
	}
	return success(c, nil)
}

// PATCH /api/sheep/:name/name — rename a sheep (#638 §6).
// Body: {"name": "새이름"}. worker.Rename owns the rules; this handler only
// maps its sentinel errors to HTTP codes:
//
//	400 validation failure / manager sheep, 404 unknown sheep,
//	409 name taken or sheep currently working.
func (s *Server) handleRenameSheep(c *fiber.Ctx) error {
	oldName := paramDecoded(c, "name")
	var body struct {
		Name string `json:"name"`
	}
	if err := c.BodyParser(&body); err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid request body")
	}

	if names.IsManager(oldName) {
		return fail(c, fiber.StatusBadRequest, "the manager sheep cannot be renamed")
	}
	if err := names.ValidateCustom(body.Name); err != nil {
		return fail(c, fiber.StatusBadRequest, err.Error())
	}

	if err := worker.Rename(oldName, body.Name); err != nil {
		switch {
		case errors.Is(err, worker.ErrSheepNotFound):
			return fail(c, fiber.StatusNotFound, err.Error())
		case errors.Is(err, worker.ErrSheepNameExists), errors.Is(err, worker.ErrSheepWorking):
			return fail(c, fiber.StatusConflict, err.Error())
		default:
			return fail(c, fiber.StatusBadRequest, err.Error())
		}
	}

	if strings.TrimSpace(body.Name) == oldName {
		return success(c, map[string]interface{}{"old_name": oldName, "new_name": oldName})
	}

	// Find the project the renamed sheep serves so every store on the web can
	// patch its sheep field from one event (sidebar dots key by project name).
	projectName := ""
	if sh, err := worker.Get(body.Name); err == nil && sh.Edges.Project != nil {
		projectName = sh.Edges.Project.Name
	}

	s.hub.Broadcast(SSEEvent{Type: "sheep_renamed", Data: map[string]interface{}{
		"old_name": oldName,
		"new_name": body.Name,
		"project":  projectName,
	}})

	return success(c, map[string]interface{}{"old_name": oldName, "new_name": body.Name})
}

// PATCH /api/sheep/:name/provider
func (s *Server) handleUpdateSheepProvider(c *fiber.Ctx) error {
	name := paramDecoded(c, "name")
	var body struct {
		Provider string `json:"provider"`
	}
	if err := c.BodyParser(&body); err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid request body")
	}

	if !config.IsProviderEnabled(body.Provider) {
		return fail(c, fiber.StatusBadRequest, "provider '"+body.Provider+"' is disabled in settings")
	}

	if err := worker.UpdateProvider(name, body.Provider); err != nil {
		return fail(c, fiber.StatusBadRequest, err.Error())
	}

	// Notify all SSE clients of provider change
	s.hub.Broadcast(SSEEvent{Type: "provider_change", Data: map[string]interface{}{
		"sheep_name": name, "provider": body.Provider,
	}})

	return success(c, nil)
}

// PATCH /api/sheep/:name/model — set the sheep's model. Body: {"model": "..."}.
// An empty model clears it so the sheep follows its provider's default model.
// Provider validity is not re-checked here; the model value is free text.
func (s *Server) handleUpdateSheepModel(c *fiber.Ctx) error {
	name := paramDecoded(c, "name")
	var body struct {
		Model string `json:"model"`
	}
	if err := c.BodyParser(&body); err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid request body")
	}

	if err := worker.UpdateModel(name, body.Model); err != nil {
		if errors.Is(err, worker.ErrSheepNotFound) || strings.Contains(err.Error(), "not found") {
			return fail(c, fiber.StatusNotFound, err.Error())
		}
		return fail(c, fiber.StatusBadRequest, err.Error())
	}

	return success(c, map[string]interface{}{"name": name, "model": body.Model})
}
