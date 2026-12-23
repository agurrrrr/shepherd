package queue

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/agurrrrr/shepherd/ent"
	entTask "github.com/agurrrrr/shepherd/ent/task"
	entThread "github.com/agurrrrr/shepherd/ent/thread"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/worktree"
)

// mergeResolutionPriority puts a conflict-resolution task ahead of the
// thread's ordinary pending tasks (priority 0) once the thread leaves conflict
// state, so the queued work waits for the resolution instead of running on
// conflict markers.
const mergeResolutionPriority = 10

// mergeResolvePromptPrefix identifies the resolution task so its worktree is
// prepared with conflict markers instead of failing on a sync conflict.
const mergeResolvePromptPrefix = "[Merge conflict resolution]"

var (
	// ErrThreadRunning refuses a conflict action while the thread has a
	// running task.
	ErrThreadRunning = errors.New("thread has a running task")
	// ErrThreadConflictRequired refuses resolve and discard outside conflict
	// state.
	ErrThreadConflictRequired = errors.New("thread is not in merge conflict")
	// ErrThreadNotMergeable refuses merge outside conflict or pending state.
	ErrThreadNotMergeable = errors.New("thread has no unmerged conflict or pending work")
)

// splitMergeDetail turns the stored newline-separated conflict file list into
// clean paths.
func splitMergeDetail(detail string) []string {
	files := make([]string, 0, 2)
	for _, line := range strings.Split(detail, "\n") {
		if p := strings.TrimSpace(line); p != "" {
			files = append(files, p)
		}
	}
	return files
}

// ParseMergeConflictFiles splits a thread's stored merge_detail into clean
// conflicting file paths (#19).
func ParseMergeConflictFiles(detail string) []string {
	return splitMergeDetail(detail)
}

func loadThreadForMergeAction(ctx context.Context, client *ent.Client, threadID int) (*ent.Thread, error) {
	th, err := client.Thread.Query().
		Where(entThread.ID(threadID)).
		WithProject().
		Only(ctx)
	if err != nil {
		return nil, err
	}
	if th.Edges.Project == nil {
		return nil, fmt.Errorf("thread #%d has no project", threadID)
	}
	return th, nil
}

func threadHasRunningTask(ctx context.Context, client *ent.Client, threadID int) (bool, error) {
	n, err := client.Task.Query().
		Where(
			entTask.HasThreadWith(entThread.ID(threadID)),
			entTask.StatusEQ(entTask.StatusRunning),
		).
		Count(ctx)
	if err != nil {
		return false, fmt.Errorf("running task lookup: %w", err)
	}
	return n > 0, nil
}

// mergeResolvePrompt is the task prompt for a sheep resolving a thread's
// merge conflict in the thread worktree.
func mergeResolvePrompt(threadID int, projectName, title string, files []string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s Thread #%d %q (project %s)\n\n", mergeResolvePromptPrefix, threadID, title, projectName)
	sb.WriteString("## Conflicting files\n")
	if len(files) == 0 {
		sb.WriteString("(none listed)\n")
	} else {
		for _, f := range files {
			fmt.Fprintf(&sb, "- %s\n", f)
		}
	}
	sb.WriteString("\nThe conversation worktree has been merged with the project folder and contains conflict markers (<<<<<<<, =======, >>>>>>>).\n")
	sb.WriteString("Remove every conflict marker and keep the intent of both sides — do not discard either change.\n")
	sb.WriteString("When finished, verify the result with the project's build and tests, then summarize what you resolved.\n")
	return sb.String()
}

// isMergeResolutionTask reports whether t is the priority conflict-resolution
// task created by ResolveThreadConflict. Its run start fills the worktree with
// project changes and conflict markers rather than failing as a sync conflict.
func isMergeResolutionTask(t *ent.Task) bool {
	return t != nil && t.Priority == mergeResolutionPriority &&
		strings.HasPrefix(t.Prompt, mergeResolvePromptPrefix)
}

// ResolveThreadConflict queues a high-priority resolution task in the thread's
// worktree (#19). The thread moves conflict → pending so the resolution task
// can run first; at run start its worktree receives the project folder's
// current state with conflict markers. On success the normal merge path
// applies it and on another conflict the thread returns to conflict without
// auto-retrying.
func ResolveThreadConflict(ctx context.Context, threadID int) (*ent.Task, error) {
	client := db.Client()
	th, err := loadThreadForMergeAction(ctx, client, threadID)
	if err != nil {
		return nil, err
	}
	if th.MergeState != entThread.MergeStateConflict {
		return nil, fmt.Errorf("%w: thread #%d is %s", ErrThreadConflictRequired, threadID, th.MergeState)
	}
	if busy, err := threadHasRunningTask(ctx, client, threadID); err != nil {
		return nil, err
	} else if busy {
		return nil, fmt.Errorf("%w: thread #%d", ErrThreadRunning, threadID)
	}
	if th.Status == entThread.StatusClosed {
		return nil, fmt.Errorf("%w: thread #%d is closed", ErrInvalidThread, threadID)
	}

	project := th.Edges.Project
	files := splitMergeDetail(th.MergeDetail)
	task, err := client.Task.Create().
		SetPrompt(mergeResolvePrompt(threadID, project.Name, th.Title, files)).
		SetStatus(entTask.StatusPending).
		SetProjectID(project.ID).
		SetThreadID(threadID).
		SetPriority(mergeResolutionPriority).
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("create merge resolution task: %w", err)
	}
	setThreadMergeState(threadID, entThread.MergeStatePending, "")
	return task, nil
}

// MergeThreadWorktree retries the merge of a thread's worktree into the
// project folder (#19). It is allowed in conflict and pending state, after a
// user fixed the project folder directly, and records the new merge state.
func MergeThreadWorktree(ctx context.Context, threadID int) error {
	client := db.Client()
	th, err := loadThreadForMergeAction(ctx, client, threadID)
	if err != nil {
		return err
	}
	if th.MergeState != entThread.MergeStateConflict && th.MergeState != entThread.MergeStatePending {
		return fmt.Errorf("%w: thread #%d is %s", ErrThreadNotMergeable, threadID, th.MergeState)
	}
	if busy, err := threadHasRunningTask(ctx, client, threadID); err != nil {
		return err
	} else if busy {
		return fmt.Errorf("%w: thread #%d", ErrThreadRunning, threadID)
	}

	project := th.Edges.Project
	release := beginProjectMerge(project.Path)
	defer release()
	res, err := projectWorktreeManager(project.Path).Merge(ctx, worktree.MergeSpec{
		ProjectDir: project.Path,
		Key:        threadWorktreeKey(threadID),
	})
	if err != nil {
		return fmt.Errorf("merge thread worktree: %w", err)
	}
	recordMergeResult(ctx, project.Path, threadID, 0, res)
	return nil
}

// DiscardThreadConflict removes a conflicted thread's worktree and branch
// without touching the project folder, then moves merge_state to none (#19).
// Pending tasks are kept and start from a fresh worktree afterward.
func DiscardThreadConflict(ctx context.Context, threadID int) error {
	client := db.Client()
	th, err := loadThreadForMergeAction(ctx, client, threadID)
	if err != nil {
		return err
	}
	if th.MergeState != entThread.MergeStateConflict {
		return fmt.Errorf("%w: thread #%d is %s", ErrThreadConflictRequired, threadID, th.MergeState)
	}
	if busy, err := threadHasRunningTask(ctx, client, threadID); err != nil {
		return err
	} else if busy {
		return fmt.Errorf("%w: thread #%d", ErrThreadRunning, threadID)
	}

	project := th.Edges.Project
	mgr := projectWorktreeManager(project.Path)
	if err := mgr.Remove(ctx, project.Path, threadWorktreeKey(threadID), worktree.RemoveOptions{
		DeleteBranch: true,
		Force:        true,
	}); err != nil {
		return fmt.Errorf("remove conflicted worktree: %w", err)
	}
	mgr.PruneEmptyRoot(project.Name)
	setThreadMergeState(threadID, entThread.MergeStateNone, "")
	return nil
}
