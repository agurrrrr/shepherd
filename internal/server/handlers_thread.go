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

// threadJSON renders one thread with what it is doing now. wait is why its
// next pending task waits (queue.Wait), or null.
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
	if w := t.Wait; w != nil {
		out["wait"] = map[string]interface{}{
			"task_id": w.TaskID,
			"reason":  string(w.Reason),
			"limit":   w.Limit,
			"detail":  w.Detail,
		}
	} else {
		out["wait"] = nil
	}
	return out
}

// maxThreadPage caps the conversation list page size.
const maxThreadPage = 100

// GET /api/projects/:name/threads — the project's conversations, in one of
// three shapes:
//
//	GET /api/projects/shepherd/threads
//	    every thread, oldest first (CLI and scripts, the Task History filter)
//	GET /api/projects/shepherd/threads?view=active&include=57,90
//	    the tab row: the default thread, threads with a running or pending
//	    task, threads whose merge is pending or in conflict, and the threads
//	    named in include (a ?thread= link, picks from the conversation list)
//	GET /api/projects/shepherd/threads?limit=30&page=2&q=login
//	    one page of every thread, most recently active first; q keeps titles
//	    containing it and the thread of that issue number. The response adds
//	    total, page, limit and total_pages next to data.
func (s *Server) handleListThreads(c *fiber.Ctx) error {
	ctx := context.Background()
	name := paramDecoded(c, "name")
	client := db.ReadClient()
	p, err := client.Project.Query().Where(entProject.Name(name)).Only(ctx)
	if err != nil {
		return fail(c, fiber.StatusNotFound, "project not found")
	}
	render := func(threads []queue.ThreadSummary) []map[string]interface{} {
		items := make([]map[string]interface{}, 0, len(threads))
		for _, t := range threads {
			items = append(items, threadJSON(p.Name, t))
		}
		return items
	}

	switch view := c.Query("view"); {
	case view == "active":
		var include []int
		for _, raw := range strings.Split(c.Query("include"), ",") {
			if raw == "" {
				continue
			}
			id, err := strconv.Atoi(raw)
			if err != nil {
				return fail(c, fiber.StatusBadRequest, "include must be a comma-separated list of thread IDs")
			}
			include = append(include, id)
		}
		if len(include) > maxThreadPage {
			return fail(c, fiber.StatusBadRequest, "include takes at most "+strconv.Itoa(maxThreadPage)+" thread IDs")
		}
		threads, err := queue.ListActiveThreads(ctx, client, p.ID, include)
		if err != nil {
			return fail(c, fiber.StatusInternalServerError, err.Error())
		}
		return success(c, render(threads))
	case view != "":
		return fail(c, fiber.StatusBadRequest, "view must be active")
	case c.Query("limit") != "":
		limit := min(max(c.QueryInt("limit"), 1), maxThreadPage)
		page := max(c.QueryInt("page", 1), 1)
		threads, total, err := queue.ListThreadPage(ctx, client, p.ID, queue.ThreadPage{
			Query:  c.Query("q"),
			Limit:  limit,
			Offset: (page - 1) * limit,
		})
		if err != nil {
			return fail(c, fiber.StatusInternalServerError, err.Error())
		}
		return c.JSON(fiber.Map{
			"success":     true,
			"data":        render(threads),
			"total":       total,
			"page":        page,
			"limit":       limit,
			"total_pages": (total + limit - 1) / limit,
		})
	default:
		threads, err := queue.ListThreads(ctx, client, p.ID)
		if err != nil {
			return fail(c, fiber.StatusInternalServerError, err.Error())
		}
		return success(c, render(threads))
	}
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
// both optional. Default and shepherd threads, live-issue threads, and threads
// with a pending or running task, cannot be closed (409).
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

// POST /api/threads/:id/resolve — let a sheep resolve a merge conflict (#19).
// The thread worktree gets conflict markers from the project folder and a
// high-priority resolution task is queued in that worktree. Returns the thread
// state plus task_id.
func (s *Server) handleResolveThread(c *fiber.Ctx) error {
	id, err := strconv.Atoi(c.Params("id"))
	if err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid thread ID")
	}
	ctx := context.Background()
	task, err := queue.ResolveThreadConflict(ctx, id)
	if err != nil {
		return failThreadAction(c, err)
	}
	if s.processor != nil {
		s.processor.ProcessPendingNow()
	}
	data, err := s.threadData(ctx, id)
	if err != nil {
		return fail(c, fiber.StatusInternalServerError, err.Error())
	}
	data["task_id"] = task.ID
	return success(c, data)
}

// POST /api/threads/:id/merge — retry merging a conflict or pending thread
// worktree into the project folder (#19), e.g. after the user fixed the
// project folder directly.
func (s *Server) handleMergeThread(c *fiber.Ctx) error {
	id, err := strconv.Atoi(c.Params("id"))
	if err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid thread ID")
	}
	ctx := context.Background()
	if err := queue.MergeThreadWorktree(ctx, id); err != nil {
		return failThreadAction(c, err)
	}
	if s.processor != nil {
		s.processor.ProcessPendingNow()
	}
	return s.respondThread(c, id)
}

// POST /api/threads/:id/discard — discard a conflicted thread's worktree and
// branch (#19). The body must carry {"confirm": true}; the project folder is
// never changed.
func (s *Server) handleDiscardThread(c *fiber.Ctx) error {
	id, err := strconv.Atoi(c.Params("id"))
	if err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid thread ID")
	}
	var body struct {
		Confirm bool `json:"confirm"`
	}
	if len(c.Body()) > 0 {
		if err := c.BodyParser(&body); err != nil {
			return fail(c, fiber.StatusBadRequest, "invalid request body")
		}
	}
	if !body.Confirm {
		return fail(c, fiber.StatusBadRequest, "confirm must be true to discard a thread's changes")
	}
	ctx := context.Background()
	if err := queue.DiscardThreadConflict(ctx, id); err != nil {
		return failThreadAction(c, err)
	}
	if s.processor != nil {
		s.processor.ProcessPendingNow()
	}
	return s.respondThread(c, id)
}

// DELETE /api/threads/:id?force=true — deletes a closed thread, its worktree
// and shepherd/ branch. Task history stays (the thread link is cleared). An
// open thread or the default thread is refused with 409; unmerged changes need
// force=true.
func (s *Server) handleDeleteThread(c *fiber.Ctx) error {
	id, err := strconv.Atoi(c.Params("id"))
	if err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid thread ID")
	}
	force := c.Query("force") == "true" || c.Query("force") == "1"
	if !force && len(c.Body()) > 0 {
		var body struct {
			Force bool `json:"force"`
		}
		if err := c.BodyParser(&body); err == nil {
			force = body.Force
		}
	}
	if err := queue.DeleteThread(context.Background(), db.Client(), id, force); err != nil {
		switch {
		case ent.IsNotFound(err):
			return fail(c, fiber.StatusNotFound, "thread not found")
		case errors.Is(err, queue.ErrThreadNotDeletable), errors.Is(err, queue.ErrThreadUnmerged):
			return fail(c, fiber.StatusConflict, err.Error())
		default:
			return fail(c, fiber.StatusInternalServerError, err.Error())
		}
	}
	return success(c, map[string]interface{}{"deleted": id})
}

func failThreadAction(c *fiber.Ctx, err error) error {
	switch {
	case ent.IsNotFound(err):
		return fail(c, fiber.StatusNotFound, "thread not found")
	case errors.Is(err, queue.ErrThreadRunning),
		errors.Is(err, queue.ErrThreadConflictRequired),
		errors.Is(err, queue.ErrThreadNotMergeable):
		return fail(c, fiber.StatusConflict, err.Error())
	case errors.Is(err, queue.ErrInvalidThread):
		return fail(c, fiber.StatusBadRequest, err.Error())
	default:
		return fail(c, fiber.StatusInternalServerError, err.Error())
	}
}

// respondThread answers with the current state of one thread.
func (s *Server) respondThread(c *fiber.Ctx, id int) error {
	data, err := s.threadData(context.Background(), id)
	if err != nil {
		if ent.IsNotFound(err) {
			return fail(c, fiber.StatusNotFound, "thread not found")
		}
		return fail(c, fiber.StatusInternalServerError, err.Error())
	}
	return success(c, data)
}

func (s *Server) threadData(ctx context.Context, id int) (map[string]interface{}, error) {
	t, err := queue.GetThreadSummary(ctx, db.Client(), id)
	if err != nil {
		return nil, err
	}
	return threadJSON(t.Thread.Edges.Project.Name, t), nil
}
