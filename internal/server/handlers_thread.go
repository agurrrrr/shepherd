package server

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v2"

	"github.com/agurrrrr/shepherd/ent"
	entProject "github.com/agurrrrr/shepherd/ent/project"
	entThread "github.com/agurrrrr/shepherd/ent/thread"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/queue"
	"github.com/agurrrrr/shepherd/internal/worktree"
)

const threadTimeLayout = "2006-01-02 15:04:05"

// threadJSON renders one thread with what it is doing now.
func threadJSON(projectName string, t queue.ThreadSummary) map[string]interface{} {
	th := t.Thread
	out := map[string]interface{}{
		"id":               th.ID,
		"project":          projectName,
		"title":            th.Title,
		"kind":             string(th.Kind),
		"issue_id":         t.IssueID,
		"schedule_id":      t.ScheduleID,
		"status":           string(th.Status),
		"merge_state":      string(th.MergeState),
		"merge_detail":     th.MergeDetail,
		"session_id":       th.SessionID,
		"session_provider": th.SessionProvider,
		"last_activity":    t.LastActivity.Format(threadTimeLayout),
		"running_task_id":  t.RunningTaskID,
		"running_sheep":    t.RunningSheep,
		"pending_count":    t.PendingCount,
		"created_at":       th.CreatedAt.Format(threadTimeLayout),
		"updated_at":       th.UpdatedAt.Format(threadTimeLayout),
		"closed_at":        "",
	}
	if th.ClosedAt != nil {
		out["closed_at"] = th.ClosedAt.Format(threadTimeLayout)
	}
	return out
}

// GET /api/projects/:name/threads
func (s *Server) handleListThreads(c *fiber.Ctx) error {
	ctx := context.Background()
	name := paramDecoded(c, "name")
	p, err := db.ReadClient().Project.Query().Where(entProject.Name(name)).Only(ctx)
	if err != nil {
		return fail(c, fiber.StatusNotFound, "project not found")
	}
	threads, err := queue.ListThreads(ctx, db.ReadClient(), p.ID)
	if err != nil {
		return fail(c, fiber.StatusInternalServerError, err.Error())
	}
	items := make([]map[string]interface{}, 0, len(threads))
	for _, t := range threads {
		items = append(items, threadJSON(p.Name, t))
	}
	return success(c, items)
}

// POST /api/projects/:name/threads — open a new conversation. Body (optional):
// {"title": "..."}.
func (s *Server) handleCreateThread(c *fiber.Ctx) error {
	ctx := context.Background()
	name := paramDecoded(c, "name")

	var body struct {
		Title string `json:"title"`
	}
	if len(c.Body()) > 0 {
		if err := c.BodyParser(&body); err != nil {
			return fail(c, fiber.StatusBadRequest, "invalid request body")
		}
	}

	p, err := db.Client().Project.Query().Where(entProject.Name(name)).Only(ctx)
	if err != nil {
		return fail(c, fiber.StatusNotFound, "project not found")
	}
	th, err := queue.CreateChatThread(ctx, db.Client(), p.ID, strings.TrimSpace(body.Title))
	if err != nil {
		return fail(c, fiber.StatusInternalServerError, err.Error())
	}
	return s.respondThread(c, th.ID)
}

// GET /api/threads/:id
func (s *Server) handleGetThread(c *fiber.Ctx) error {
	id, err := strconv.Atoi(c.Params("id"))
	if err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid thread ID")
	}
	return s.respondThread(c, id)
}

// PATCH /api/threads/:id — body {"title": "...", "status": "open"|"closed"},
// both optional. Default and issue threads, and threads with a pending or
// running task, cannot be closed (409).
func (s *Server) handleUpdateThread(c *fiber.Ctx) error {
	ctx := context.Background()
	id, err := strconv.Atoi(c.Params("id"))
	if err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid thread ID")
	}
	var body struct {
		Title  *string `json:"title"`
		Status *string `json:"status"`
	}
	if err := c.BodyParser(&body); err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid request body")
	}
	if body.Status != nil && entThread.StatusValidator(entThread.Status(*body.Status)) != nil {
		return fail(c, fiber.StatusBadRequest, "status must be open or closed")
	}

	client := db.Client()
	th, err := client.Thread.Query().Where(entThread.ID(id), entThread.HasProject()).Only(ctx)
	if ent.IsNotFound(err) {
		return fail(c, fiber.StatusNotFound, "thread not found")
	}
	if err != nil {
		return fail(c, fiber.StatusInternalServerError, err.Error())
	}

	changed := false
	if body.Title != nil {
		if err := client.Thread.UpdateOneID(id).SetTitle(strings.TrimSpace(*body.Title)).Exec(ctx); err != nil {
			return fail(c, fiber.StatusInternalServerError, err.Error())
		}
		changed = true
	}
	if body.Status != nil && entThread.Status(*body.Status) != th.Status {
		if entThread.Status(*body.Status) == entThread.StatusClosed {
			err = queue.CloseThread(ctx, client, th)
		} else {
			err = client.Thread.UpdateOneID(id).SetStatus(entThread.StatusOpen).ClearClosedAt().Exec(ctx)
		}
		if errors.Is(err, queue.ErrThreadNotClosable) {
			return fail(c, fiber.StatusConflict, err.Error())
		}
		if err != nil {
			return fail(c, fiber.StatusInternalServerError, err.Error())
		}
		changed = true
	}
	if changed {
		queue.NotifyThreadUpdated(ctx, client, id)
	}
	return s.respondThread(c, id)
}

// POST /api/threads/:id/setup — rerun the project's worktree preparation
// steps in this thread's worktree. Refused while the thread has a running or
// pending task (409), when parallelism is 1 (400), or when the worktree does
// not exist yet (400).
func (s *Server) handleThreadSetup(c *fiber.Ctx) error {
	id, err := strconv.Atoi(c.Params("id"))
	if err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid thread ID")
	}
	lines, err := queue.RerunThreadSetup(context.Background(), id)
	if err != nil {
		switch {
		case ent.IsNotFound(err):
			return fail(c, fiber.StatusNotFound, "thread not found")
		case errors.Is(err, queue.ErrThreadHasActiveTask):
			return fail(c, fiber.StatusConflict, err.Error())
		case errors.Is(err, queue.ErrParallelismTooLow), errors.Is(err, worktree.ErrWorktreeNotFound):
			return fail(c, fiber.StatusBadRequest, err.Error())
		default:
			return fail(c, fiber.StatusInternalServerError, err.Error())
		}
	}
	return success(c, map[string]interface{}{"output": lines})
}

// respondThread answers with the current state of one thread.
func (s *Server) respondThread(c *fiber.Ctx, id int) error {
	ctx := context.Background()
	client := db.Client()
	p, err := client.Thread.Query().Where(entThread.ID(id)).QueryProject().Only(ctx)
	if ent.IsNotFound(err) {
		return fail(c, fiber.StatusNotFound, "thread not found")
	}
	if err != nil {
		return fail(c, fiber.StatusInternalServerError, err.Error())
	}
	threads, err := queue.ListThreads(ctx, client, p.ID)
	if err != nil {
		return fail(c, fiber.StatusInternalServerError, err.Error())
	}
	for _, t := range threads {
		if t.Thread.ID == id {
			return success(c, threadJSON(p.Name, t))
		}
	}
	return fail(c, fiber.StatusNotFound, "thread not found")
}
