package queue

import (
	"context"
	"errors"
	"fmt"
	"log"

	"github.com/agurrrrr/shepherd/ent"
	entTask "github.com/agurrrrr/shepherd/ent/task"
	entThread "github.com/agurrrrr/shepherd/ent/thread"
	"github.com/agurrrrr/shepherd/internal/worktree"
)

var (
	// ErrThreadNotDeletable means the thread is not a closed, deletable chat or
	// schedule thread (default threads and active threads cannot be deleted).
	ErrThreadNotDeletable = errors.New("thread cannot be deleted")
	// ErrThreadUnmerged means the thread still holds changes not merged into
	// the project folder; DELETE /api/threads/:id requires force=true.
	ErrThreadUnmerged = errors.New("thread has unmerged changes")
)

// DeleteThread removes a closed thread, its worktree and shepherd/ branch.
// Task history is kept: the tasks' thread link is cleared in the same
// transaction instead of deleting rows or leaving a dangling reference. A
// thread with pending/conflict merge state (or an unmerged worktree when its
// state is none) needs force. Default threads, open threads and threads with a
// pending or running task are refused.
func DeleteThread(ctx context.Context, client *ent.Client, threadID int, force bool) error {
	th, err := client.Thread.Query().
		Where(entThread.ID(threadID), entThread.HasProject()).
		WithProject().
		Only(ctx)
	if err != nil {
		return err
	}
	if th.Kind == entThread.KindDefault || th.Kind == entThread.KindShepherd {
		return fmt.Errorf("%w: the default thread cannot be deleted", ErrThreadNotDeletable)
	}
	if th.Status != entThread.StatusClosed {
		return fmt.Errorf("%w: only closed threads can be deleted", ErrThreadNotDeletable)
	}
	active, err := client.Task.Query().
		Where(
			entTask.HasThreadWith(entThread.ID(threadID)),
			entTask.StatusIn(entTask.StatusPending, entTask.StatusRunning),
		).
		Exist(ctx)
	if err != nil {
		return fmt.Errorf("check thread tasks: %w", err)
	}
	if active {
		return fmt.Errorf("%w: thread #%d has a pending or running task", ErrThreadNotDeletable, threadID)
	}

	project := th.Edges.Project
	unmerged := th.MergeState == entThread.MergeStatePending || th.MergeState == entThread.MergeStateConflict
	if !unmerged && th.MergeState == entThread.MergeStateNone {
		if ok, _ := worktree.Supported(ctx, project.Path); ok {
			u, err := projectWorktreeManager(project.Path).HasUnmergedChanges(ctx, project.Path, threadWorktreeKey(threadID))
			if err != nil {
				return fmt.Errorf("check thread worktree: %w", err)
			}
			unmerged = u
		}
	}
	if unmerged && !force {
		return fmt.Errorf("%w: thread #%d; pass force=true to delete it anyway", ErrThreadUnmerged, threadID)
	}

	if ok, _ := worktree.Supported(ctx, project.Path); ok {
		mgr := projectWorktreeManager(project.Path)
		if err := mgr.Remove(ctx, project.Path, threadWorktreeKey(threadID), worktree.RemoveOptions{
			DeleteBranch: true,
			Force:        true,
		}); err != nil {
			if !errors.Is(err, worktree.ErrBranchInUse) {
				return fmt.Errorf("remove thread worktree: %w", err)
			}
			log.Printf("[worktree] thread #%d branch is checked out in a user worktree; keeping the branch", threadID)
		}
		mgr.PruneEmptyRoot(project.Name)
	}

	tx, err := client.Tx(ctx)
	if err != nil {
		return fmt.Errorf("failed to start transaction: %w", err)
	}
	if _, err := tx.Task.Update().
		Where(entTask.HasThreadWith(entThread.ID(threadID))).
		ClearThread().
		Save(ctx); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("failed to detach thread tasks: %w", err)
	}
	if err := tx.Thread.DeleteOneID(threadID).Exec(ctx); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("failed to delete thread: %w", err)
	}
	return tx.Commit()
}
