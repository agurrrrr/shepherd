package server

import (
	"github.com/gofiber/fiber/v2"

	"github.com/agurrrrr/shepherd/ent"
	entsheep "github.com/agurrrrr/shepherd/ent/sheep"
	"github.com/agurrrrr/shepherd/internal/project"
)

// repoURLFor returns the cached repo URL for a project. If empty (e.g. a
// project created before the field existed), it computes the URL from git
// once and lazily persists it so subsequent reads avoid the git call.
func repoURLFor(p *ent.Project) string {
	if p.RepoURL != "" {
		return p.RepoURL
	}
	url := project.GitRepoURL(p.Path)
	if url != "" {
		_ = project.SetRepoURL(p.Name, url)
	}
	return url
}

// GET /api/projects
func (s *Server) handleListProjects(c *fiber.Ctx) error {
	projects, err := project.List()
	if err != nil {
		return fail(c, fiber.StatusInternalServerError, err.Error())
	}

	type projectItem struct {
		Name            string `json:"name"`
		Path            string `json:"path"`
		Description     string `json:"description,omitempty"`
		Sheep           string `json:"sheep,omitempty"`
		RepoURL         string `json:"repo_url,omitempty"`
		DefaultProvider string `json:"default_provider"`
		DefaultModel    string `json:"default_model"`
		Hidden          bool   `json:"hidden"`
	}

	var result []projectItem
	for _, p := range projects {
		item := projectItem{
			Name:        p.Name,
			Path:        p.Path,
			Description: p.Description,
			// Cached only: the list endpoint must not spawn `git` per uncached
			// project. Startup backfill (project.BackfillRepoURLs) fills these.
			RepoURL:         p.RepoURL,
			DefaultProvider: p.DefaultProvider,
			DefaultModel:    p.DefaultModel,
			Hidden:          p.Hidden,
		}
		if p.Edges.Sheep != nil {
			item.Sheep = p.Edges.Sheep.Name
		}
		result = append(result, item)
	}

	return success(c, result)
}

// POST /api/projects
func (s *Server) handleCreateProject(c *fiber.Ctx) error {
	var body struct {
		Name        string `json:"name"`
		Path        string `json:"path"`
		Description string `json:"description"`
	}
	if err := c.BodyParser(&body); err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid request body")
	}

	if body.Name == "" || body.Path == "" {
		return fail(c, fiber.StatusBadRequest, "name and path are required")
	}

	result := project.AddWithResult(body.Name, body.Path, body.Description)
	if result.Project == nil {
		errMsg := "failed to create project"
		if result.AssignError != nil {
			errMsg = result.AssignError.Error()
		}
		return fail(c, fiber.StatusBadRequest, errMsg)
	}

	resp := map[string]interface{}{
		"name": result.Project.Name,
		"path": result.Project.Path,
	}
	if result.AssignedSheep != nil {
		resp["assigned_sheep"] = result.AssignedSheep.Name
		resp["sheep_created"] = result.SheepCreated
	}
	// #638: how the sheep got its name (llm/reused/pool, empty when the LLM
	// naming switch is off) and why an LLM name was not used.
	if result.NameSource != "" {
		resp["name_source"] = result.NameSource
	}
	if result.NameFallbackReason != "" {
		resp["name_fallback_reason"] = result.NameFallbackReason
	}

	return success(c, resp)
}

// GET /api/projects/:name
func (s *Server) handleGetProject(c *fiber.Ctx) error {
	name := paramDecoded(c, "name")
	p, err := project.Get(name)
	if err != nil {
		return fail(c, fiber.StatusNotFound, err.Error())
	}

	result := map[string]interface{}{
		"name":             p.Name,
		"path":             p.Path,
		"description":      p.Description,
		"hidden":           p.Hidden,
		"default_provider": p.DefaultProvider,
		"default_model":    p.DefaultModel,
	}
	if repoURL := repoURLFor(p); repoURL != "" {
		result["repo_url"] = repoURL
	}
	if p.Edges.Sheep != nil {
		result["sheep"] = p.Edges.Sheep.Name
	}

	return success(c, result)
}

// PATCH /api/projects/:name
//
// Body: any of {"hidden": bool, "default_provider": "...", "default_model":
// "..."}. An empty default_provider or default_model clears the field so the
// project follows the global setting. At least one field must be present.
func (s *Server) handleUpdateProject(c *fiber.Ctx) error {
	name := paramDecoded(c, "name")

	var body struct {
		Hidden          *bool   `json:"hidden"`
		DefaultProvider *string `json:"default_provider"`
		DefaultModel    *string `json:"default_model"`
	}
	if err := c.BodyParser(&body); err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid request body")
	}
	if body.Hidden == nil && body.DefaultProvider == nil && body.DefaultModel == nil {
		return fail(c, fiber.StatusBadRequest, "nothing to update")
	}

	if body.DefaultProvider != nil && *body.DefaultProvider != "" {
		if err := entsheep.ProviderValidator(entsheep.Provider(*body.DefaultProvider)); err != nil {
			return fail(c, fiber.StatusBadRequest, "'"+*body.DefaultProvider+"' is not a valid provider (claude, opencode, pi, grok, codex, antigravity, embedded, magi, auto)")
		}
	}

	if err := project.UpdateDefaults(name, body.DefaultProvider, body.DefaultModel); err != nil {
		return fail(c, fiber.StatusNotFound, err.Error())
	}
	if body.Hidden != nil {
		if err := project.SetHidden(name, *body.Hidden); err != nil {
			return fail(c, fiber.StatusNotFound, err.Error())
		}
	}

	p, err := project.Get(name)
	if err != nil {
		return fail(c, fiber.StatusNotFound, err.Error())
	}
	return success(c, map[string]interface{}{
		"name":             name,
		"default_provider": p.DefaultProvider,
		"default_model":    p.DefaultModel,
	})
}

// DELETE /api/projects/:name
func (s *Server) handleDeleteProject(c *fiber.Ctx) error {
	name := paramDecoded(c, "name")
	if err := project.Remove(name); err != nil {
		return fail(c, fiber.StatusNotFound, err.Error())
	}
	return success(c, nil)
}

// POST /api/projects/:name/assign
func (s *Server) handleAssignSheep(c *fiber.Ctx) error {
	projectName := paramDecoded(c, "name")
	var body struct {
		SheepName string `json:"sheep_name"`
	}
	if err := c.BodyParser(&body); err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid request body")
	}

	if body.SheepName == "" {
		return fail(c, fiber.StatusBadRequest, "sheep_name is required")
	}

	if err := project.AssignSheep(projectName, body.SheepName); err != nil {
		return fail(c, fiber.StatusBadRequest, err.Error())
	}

	return success(c, nil)
}
