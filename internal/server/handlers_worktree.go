package server

import (
	"context"
	"log"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/project"
	"github.com/agurrrrr/shepherd/internal/queue"
)

// GET /api/projects/:name/worktrees — existing thread worktrees of the project
// with path, on-disk size, last activity and merge state.
func (s *Server) handleListProjectWorktrees(c *fiber.Ctx) error {
	ctx := context.Background()
	name := paramDecoded(c, "name")
	p, err := project.Get(name)
	if err != nil {
		return fail(c, fiber.StatusNotFound, err.Error())
	}
	items, err := queue.ListProjectWorktrees(ctx, db.Client(), p)
	if err != nil {
		return fail(c, fiber.StatusInternalServerError, err.Error())
	}
	out := make([]map[string]interface{}, 0, len(items))
	for _, wt := range items {
		out = append(out, map[string]interface{}{
			"thread_id":     wt.ThreadID,
			"title":         wt.Title,
			"kind":          wt.Kind,
			"status":        wt.Status,
			"merge_state":   wt.MergeState,
			"branch":        wt.Branch,
			"path":          wt.Path,
			"size_bytes":    wt.SizeBytes,
			"last_activity": wt.LastActivity.Format(threadTimeLayout),
		})
	}
	return success(c, out)
}

// POST /api/projects/:name/worktrees/prune — clean this project's finished and
// orphan worktrees now using the shared cleanup rules.
func (s *Server) handlePruneProjectWorktrees(c *fiber.Ctx) error {
	ctx := context.Background()
	name := paramDecoded(c, "name")
	p, err := project.Get(name)
	if err != nil {
		return fail(c, fiber.StatusNotFound, err.Error())
	}
	days := config.GetWorktreeRetentionDays()
	removed, pruneErr := queue.PruneProjectWorktrees(ctx, p, time.Now(), days)
	resp := map[string]interface{}{"removed": removed}
	if pruneErr != nil {
		log.Printf("[worktree] prune %s: %v", name, pruneErr)
		resp["error"] = pruneErr.Error()
	}
	return success(c, resp)
}
