package server

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/gofiber/fiber/v2"

	"github.com/agurrrrr/shepherd/ent"
	entsheep "github.com/agurrrrr/shepherd/ent/sheep"
	"github.com/agurrrrr/shepherd/internal/project"
	"github.com/agurrrrr/shepherd/internal/queue"
	"github.com/agurrrrr/shepherd/internal/worktree"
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

	projectSheep, _ := queue.ProjectSheepNames()

	result := make([]projectItem, 0, len(projects))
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
		if sh := projectSheep[p.ID]; sh != "" {
			item.Sheep = sh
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
		if result.Err != nil {
			errMsg = result.Err.Error()
		}
		return fail(c, fiber.StatusBadRequest, errMsg)
	}

	resp := map[string]interface{}{
		"name": result.Project.Name,
		"path": result.Project.Path,
	}
	if notice := noSheepNotice(); notice != "" {
		resp["notice"] = notice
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

	steps := p.WorktreeSetup
	if steps == nil {
		steps = []worktree.SetupStep{}
	}
	result := map[string]interface{}{
		"name":             p.Name,
		"path":             p.Path,
		"description":      p.Description,
		"hidden":           p.Hidden,
		"default_provider": p.DefaultProvider,
		"default_model":    p.DefaultModel,
		"parallelism":      p.Parallelism,
		"parallelism_max":  project.MaxParallelism,
		"worktree_setup":   steps,
		"repositories":     []string{},
	}
	if layout, err := worktree.Classify(c.Context(), p.Path); err == nil && layout.Kind == worktree.ProjectRepositoryBundle {
		result["repositories"] = layout.Repositories
	}
	if ok, reason := worktree.Supported(c.Context(), p.Path); ok {
		result["parallel_supported"] = true
	} else {
		result["parallel_supported"] = false
		result["parallel_unsupported_reason"] = reason
	}
	if repoURL := repoURLFor(p); repoURL != "" {
		result["repo_url"] = repoURL
	}
	if projectSheep, err := queue.ProjectSheepNames(); err == nil {
		if sh := projectSheep[p.ID]; sh != "" {
			result["sheep"] = sh
		}
	}

	return success(c, result)
}

// PATCH /api/projects/:name
//
// Body: any of {"hidden": bool, "default_provider": "...", "default_model":
// "...", "parallelism": int, "worktree_setup": [steps]}. An empty
// default_provider or default_model clears the field so the project follows
// the global setting. The model is stored with its provider: a provider change
// that names no model clears the model, and a model named while the project
// follows the global provider sets default_provider to that provider (the
// answer carries the stored pair). parallelism 2 or more needs
// worktree.Supported for the project folder, and lowering it to 1 needs every
// thread to have merged its changes. worktree_setup steps are validated here:
// relative paths that stay inside the project folder, kind-specific fields and
// the step limit. At least one field must be present.
func (s *Server) handleUpdateProject(c *fiber.Ctx) error {
	name := paramDecoded(c, "name")

	var body struct {
		Hidden          *bool                 `json:"hidden"`
		DefaultProvider *string               `json:"default_provider"`
		DefaultModel    *string               `json:"default_model"`
		Parallelism     *int                  `json:"parallelism"`
		WorktreeSetup   *[]worktree.SetupStep `json:"worktree_setup"`
	}
	if err := c.BodyParser(&body); err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid request body")
	}
	if body.Hidden == nil && body.DefaultProvider == nil && body.DefaultModel == nil && body.Parallelism == nil && body.WorktreeSetup == nil {
		return fail(c, fiber.StatusBadRequest, "nothing to update")
	}

	if body.WorktreeSetup != nil {
		p, err := project.Get(name)
		if err != nil {
			return fail(c, fiber.StatusNotFound, err.Error())
		}
		if err := worktree.ValidateSetupSteps(*body.WorktreeSetup, p.Path); err != nil {
			return fail(c, fiber.StatusBadRequest, err.Error())
		}
		if err := project.SetWorktreeSetup(name, *body.WorktreeSetup); err != nil {
			return fail(c, fiber.StatusInternalServerError, err.Error())
		}
	}

	if body.Parallelism != nil {
		p, err := project.Get(name)
		if err != nil {
			return fail(c, fiber.StatusNotFound, err.Error())
		}
		if reason := checkParallelism(p, *body.Parallelism); reason != "" {
			return fail(c, fiber.StatusBadRequest, reason)
		}
		if err := project.SetParallelism(name, *body.Parallelism); err != nil {
			return fail(c, fiber.StatusInternalServerError, err.Error())
		}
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
	steps := p.WorktreeSetup
	if steps == nil {
		steps = []worktree.SetupStep{}
	}
	return success(c, map[string]interface{}{
		"name":             name,
		"default_provider": p.DefaultProvider,
		"default_model":    p.DefaultModel,
		"parallelism":      p.Parallelism,
		"worktree_setup":   steps,
	})
}

// checkParallelism validates a parallelism change on p; it returns the reason
// to answer 400 with, or "" when the change is allowed (#18).
func checkParallelism(p *ent.Project, parallelism int) string {
	if parallelism < 1 || parallelism > project.MaxParallelism {
		return fmt.Sprintf("parallelism must be between 1 and %d", project.MaxParallelism)
	}
	if parallelism >= 2 {
		if ok, reason := worktree.Supported(context.Background(), p.Path); !ok {
			return "parallelism 2 or more is not available: " + reason
		}
		return ""
	}
	if p.Parallelism >= 2 {
		awaiting, err := project.ThreadsAwaitingMerge(p.Name)
		if err == nil && len(awaiting) > 0 {
			items := make([]string, 0, len(awaiting))
			for _, th := range awaiting {
				title := th.Title
				if title == "" {
					title = string(th.Kind)
				}
				items = append(items, fmt.Sprintf("#%d %q", th.ID, title))
			}
			return "threads with unmerged changes block lowering parallelism to 1: " + strings.Join(items, ", ")
		}
	}
	return ""
}

// DELETE /api/projects/:name?force=true — deletes the project and its thread
// worktrees and shepherd/ branches. Without force=true, a project with threads
// that still have unmerged changes is refused with 409.
func (s *Server) handleDeleteProject(c *fiber.Ctx) error {
	name := paramDecoded(c, "name")
	force := c.Query("force") == "true" || c.Query("force") == "1"
	if !force && len(c.Body()) > 0 {
		var body struct {
			Force bool `json:"force"`
		}
		if err := c.BodyParser(&body); err == nil {
			force = body.Force
		}
	}
	if err := project.Remove(name, force); err != nil {
		if errors.Is(err, project.ErrUnmergedChanges) {
			return fail(c, fiber.StatusConflict, err.Error())
		}
		return fail(c, fiber.StatusNotFound, err.Error())
	}
	return success(c, nil)
}
