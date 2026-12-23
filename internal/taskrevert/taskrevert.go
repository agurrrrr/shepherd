// Package taskrevert reverts a finished task's changes in the working tree
// with a 3-way merge and undoes that revert. It is shared by the REST API and
// the CLI so both paths enforce the same guards. Only the working tree is
// modified: commits, the index, branches, and HEAD are left untouched.
package taskrevert

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/agurrrrr/shepherd/ent"
	entTask "github.com/agurrrrr/shepherd/ent/task"
	entThread "github.com/agurrrrr/shepherd/ent/thread"
	"github.com/agurrrrr/shepherd/internal/checkpoint"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/i18n"
	"github.com/agurrrrr/shepherd/internal/queue"
	"github.com/agurrrrr/shepherd/internal/taskchanges"
)

// Error is a user-facing revert failure with an HTTP status hint.
type Error struct {
	Status    int
	Message   string
	Conflicts []string
}

func (e *Error) Error() string { return e.Message }

// Result is the outcome of a revert or undo call.
type Result struct {
	Changed    bool               `json:"changed"`
	Files      []taskchanges.File `json:"files"`
	Conflicts  []string           `json:"conflicts"`
	Pre        string             `json:"-"`
	Post       string             `json:"-"`
	RevertedAt time.Time          `json:"-"`
}

// revertTarget is the folder a revert or undo changes. projectFolder is true
// when it is the project folder itself (a parallelism-1 task or a merged
// worktree task), false for an unmerged worktree.
type revertTarget struct {
	dir           string
	projectFolder bool
}

// Revert applies the reverse of the task's start-to-end change to the current
// working tree. When dryRun is true it only reports what would change.
func Revert(ctx context.Context, t *ent.Task, dryRun bool) (*Result, error) {
	if t == nil {
		return nil, &Error{Status: 404, Message: "task not found"}
	}
	if t.Status != entTask.StatusCompleted && t.Status != entTask.StatusFailed && t.Status != entTask.StatusStopped {
		return nil, &Error{Status: 400, Message: i18n.T().Revert.NotFinished}
	}
	if !t.RevertedAt.IsZero() {
		return nil, &Error{Status: 409, Message: i18n.T().Revert.AlreadyReverted}
	}
	if len(t.RepositorySnapshots) > 0 {
		return revertBundle(ctx, t, dryRun)
	}
	if t.CheckpointDir == "" || t.CheckpointStart == "" || t.CheckpointEnd == "" {
		return nil, &Error{Status: 400, Message: i18n.T().Revert.NoCheckpoint}
	}
	target, err := resolveTarget(ctx, t)
	if err != nil {
		return nil, err
	}
	if !checkpoint.CommitExists(ctx, target.dir, t.CheckpointStart) ||
		!checkpoint.CommitExists(ctx, target.dir, t.CheckpointEnd) {
		return nil, &Error{Status: 400, Message: i18n.T().Revert.SnapshotPruned}
	}
	if err := ensureRevertAllowed(ctx, t, target); err != nil {
		return nil, err
	}

	preRef, postRef := "", ""
	if !dryRun {
		preRef = checkpoint.TaskRef(t.ID, "pre-revert")
		postRef = checkpoint.TaskRef(t.ID, "reverted")
	}

	tr, err := checkpoint.Transplant(ctx, target.dir,
		t.CheckpointEnd, t.CheckpointStart, preRef, postRef, dryRun)
	if err != nil {
		if preRef != "" {
			_ = checkpoint.DeleteRefs(ctx, target.dir, preRef)
		}
		return nil, mapTransplantError(target.dir, err)
	}

	result := &Result{
		Changed:   tr.Changed,
		Files:     convertFiles(tr.Files),
		Conflicts: []string{},
	}
	if tr.Pre != nil {
		result.Pre = tr.Pre.Commit
	}
	if tr.Post != nil {
		result.Post = tr.Post.Commit
	}

	if dryRun {
		return result, nil
	}
	if !tr.Changed {
		// Transplant returned before taking the post snapshot, so there is
		// nothing to undo. Drop the pre snapshot ref it created.
		_ = checkpoint.DeleteRefs(ctx, target.dir, preRef)
		return result, nil
	}

	now := time.Now()
	if _, err := db.Client().Task.UpdateOneID(t.ID).
		SetRevertedAt(now).
		SetRevertPre(result.Pre).
		Save(ctx); err != nil {
		return nil, &Error{Status: 500, Message: fmt.Sprintf(i18n.T().Revert.SaveResultFailedFmt, err)}
	}
	result.RevertedAt = now
	return result, nil
}

// Undo restores the working tree to the state right before Revert. Changes
// made after the revert on other lines are preserved; conflicts abort without
// touching the working tree.
func Undo(ctx context.Context, t *ent.Task) (*Result, error) {
	if t == nil {
		return nil, &Error{Status: 404, Message: "task not found"}
	}
	if t.RevertedAt.IsZero() {
		return nil, &Error{Status: 400, Message: i18n.T().Revert.NotReverted}
	}
	if len(t.RepositorySnapshots) > 0 {
		return undoBundle(ctx, t)
	}
	if t.RevertPre == "" || t.CheckpointDir == "" {
		return nil, &Error{Status: 400, Message: i18n.T().Revert.MissingRevertSnapshot}
	}
	target, err := resolveTarget(ctx, t)
	if err != nil {
		return nil, err
	}
	if !checkpoint.CommitExists(ctx, target.dir, t.RevertPre) {
		return nil, &Error{Status: 400, Message: i18n.T().Revert.RevertSnapshotPruned}
	}

	base, ok := checkpoint.ResolveRef(ctx, target.dir, checkpoint.TaskRef(t.ID, "reverted"))
	if !ok {
		return nil, &Error{Status: 409, Message: i18n.T().Revert.RevertedSnapshotMissing}
	}

	if err := ensureRevertAllowed(ctx, t, target); err != nil {
		return nil, err
	}

	tr, err := checkpoint.Transplant(ctx, target.dir, base, t.RevertPre, "", "", false)
	if err != nil {
		return nil, mapTransplantError(target.dir, err)
	}

	if _, err := db.Client().Task.UpdateOneID(t.ID).
		ClearRevertedAt().
		ClearRevertPre().
		Save(ctx); err != nil {
		return nil, &Error{Status: 500, Message: fmt.Sprintf(i18n.T().Revert.UndoSaveFailedFmt, err)}
	}
	_ = checkpoint.DeleteRefs(ctx, target.dir,
		checkpoint.TaskRef(t.ID, "pre-revert"),
		checkpoint.TaskRef(t.ID, "reverted"))

	result := &Result{
		Changed:   tr.Changed,
		Files:     convertFiles(tr.Files),
		Conflicts: []string{},
	}
	if tr.Pre != nil {
		result.Pre = tr.Pre.Commit
	}
	if tr.Post != nil {
		result.Post = tr.Post.Commit
	}
	return result, nil
}

// resolveTarget picks the folder a revert or undo changes. A parallelism-1
// task (checkpoint dir equals project folder) and a task merged into the
// project folder both change the project folder. An unmerged worktree task
// changes only its conversation worktree, which must still exist.
func resolveTarget(ctx context.Context, t *ent.Task) (*revertTarget, error) {
	proj := t.Edges.Project
	if proj == nil {
		p, err := t.QueryProject().Only(ctx)
		if err != nil && !ent.IsNotFound(err) {
			return nil, &Error{Status: 500, Message: fmt.Sprintf(i18n.T().Revert.RunningCheckFailedFmt, err)}
		}
		if err == nil {
			proj = p
			t.Edges.Project = p
		}
	}
	if proj == nil || proj.Path == "" {
		if !dirExists(t.CheckpointDir) {
			return nil, &Error{Status: 400, Message: i18n.T().Revert.NotGitRepo}
		}
		return &revertTarget{dir: t.CheckpointDir, projectFolder: true}, nil
	}
	if t.CheckpointDir == "" {
		return nil, &Error{Status: 400, Message: i18n.T().Revert.NoCheckpoint}
	}
	if samePath(t.CheckpointDir, proj.Path) {
		return &revertTarget{dir: t.CheckpointDir, projectFolder: true}, nil
	}
	if taskIsMerged(ctx, t, proj.Path) {
		if !dirExists(proj.Path) {
			return nil, &Error{Status: 400, Message: i18n.T().Revert.NotGitRepo}
		}
		return &revertTarget{dir: proj.Path, projectFolder: true}, nil
	}
	if !dirExists(t.CheckpointDir) {
		return nil, &Error{Status: 400, Message: i18n.T().Revert.WorktreeMissing}
	}
	return &revertTarget{dir: t.CheckpointDir, projectFolder: false}, nil
}

func taskIsMerged(ctx context.Context, t *ent.Task, projectDir string) bool {
	if !t.MergedAt.IsZero() {
		return true
	}
	if projectDir != "" {
		if _, ok := checkpoint.ResolveRef(ctx, projectDir, checkpoint.TaskRef(t.ID, "merge-post")); ok {
			return true
		}
	}
	thread := t.Edges.Thread
	if thread == nil {
		thread, _ = t.QueryThread().Only(ctx)
	}
	return thread != nil && thread.MergeState == entThread.MergeStateMerged
}

func samePath(a, b string) bool {
	aa, errA := filepath.Abs(a)
	bb, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return filepath.Clean(aa) == filepath.Clean(bb)
}

func dirExists(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// ensureRevertAllowed rejects the operation when another task is running in
// the folder being changed. A project-folder revert waits for direct runs and
// an in-progress merge into the project; running tasks in other conversations'
// worktrees do not block it. A worktree revert is refused only while a task of
// the same conversation is running.
func ensureRevertAllowed(ctx context.Context, t *ent.Task, target *revertTarget) error {
	top, _, err := checkpoint.Probe(ctx, target.dir)
	if err != nil {
		return &Error{Status: 400, Message: i18n.T().Revert.NotGitRepo}
	}
	if target.projectFolder && queue.ProjectMergeInProgress(target.dir) {
		return &Error{Status: 409, Message: i18n.T().Revert.MergeInProgress}
	}
	var id int
	var findErr error
	if target.projectFolder {
		id, findErr = findRunningTaskInProjectFolder(ctx, top, t.ID)
	} else {
		id, findErr = findRunningTaskInThread(ctx, t, top, t.ID)
	}
	if findErr != nil {
		return &Error{Status: 500, Message: fmt.Sprintf(i18n.T().Revert.RunningCheckFailedFmt, findErr)}
	}
	if id != 0 {
		return &Error{
			Status:  409,
			Message: fmt.Sprintf(i18n.T().Revert.OtherTaskRunningFmt, id),
		}
	}
	return nil
}

func findRunningTaskInProjectFolder(ctx context.Context, top string, skipTaskID int) (int, error) {
	running, err := queue.ListTasksByStatus(entTask.StatusRunning)
	if err != nil {
		return 0, err
	}
	for _, other := range running {
		if other.ID == skipTaskID || isWorktreeRun(other) {
			continue
		}
		dir := other.CheckpointDir
		if dir == "" && other.Edges.Project != nil {
			dir = other.Edges.Project.Path
		}
		if dir == "" {
			continue
		}
		otherTop, _, probeErr := checkpoint.Probe(ctx, dir)
		if probeErr == nil && otherTop == top {
			return other.ID, nil
		}
	}
	return 0, nil
}

func isWorktreeRun(t *ent.Task) bool {
	if t.Edges.Project == nil || t.Edges.Project.Path == "" {
		return false
	}
	if t.CheckpointDir != "" {
		return !samePath(t.CheckpointDir, t.Edges.Project.Path)
	}
	return t.Edges.Project.Parallelism >= 2 && t.Edges.Thread != nil
}

func findRunningTaskInThread(ctx context.Context, t *ent.Task, top string, skipTaskID int) (int, error) {
	threadID := 0
	if t.Edges.Thread != nil {
		threadID = t.Edges.Thread.ID
	} else if th, err := t.QueryThread().Only(ctx); err == nil {
		threadID = th.ID
	}
	running, err := queue.ListTasksByStatus(entTask.StatusRunning)
	if err != nil {
		return 0, err
	}
	for _, other := range running {
		if other.ID == skipTaskID {
			continue
		}
		otherThreadID := 0
		if other.Edges.Thread != nil {
			otherThreadID = other.Edges.Thread.ID
		}
		if threadID != 0 && otherThreadID == threadID {
			return other.ID, nil
		}
		if threadID != 0 && otherThreadID != 0 {
			continue
		}
		dir := other.CheckpointDir
		if dir == "" && other.Edges.Project != nil {
			dir = other.Edges.Project.Path
		}
		if dir == "" {
			continue
		}
		otherTop, _, probeErr := checkpoint.Probe(ctx, dir)
		if probeErr == nil && otherTop == top {
			return other.ID, nil
		}
	}
	return 0, nil
}

// RunningTaskInRepo returns the ID of a running task whose working directory
// shares a repository top level with dir, or 0 when none is running there.
// Working-tree mutations outside the revert flow (git pull) use it to refuse
// changes while an agent is editing the same folder. A dir that is not inside
// a git working tree has no task in it, so it reports 0 without an error.
func RunningTaskInRepo(ctx context.Context, dir string) (int, error) {
	top, _, err := checkpoint.Probe(ctx, dir)
	if err != nil {
		return 0, nil
	}
	return findRunningTaskInRepo(ctx, top, 0)
}

// findRunningTaskInRepo returns the ID of a running task working in the
// repository whose top level is top, skipping skipTaskID, or 0 when none is.
// A task's working directory is its checkpoint dir, falling back to its
// project path. A task whose folder is not inside a git working tree — a
// bundle folder holding repositories — runs any repository beneath it, so
// folder containment counts as working in the repository.
func findRunningTaskInRepo(ctx context.Context, top string, skipTaskID int) (int, error) {
	running, err := queue.ListTasksByStatus(entTask.StatusRunning)
	if err != nil {
		return 0, err
	}
	for _, other := range running {
		if other.ID == skipTaskID {
			continue
		}
		dir := other.CheckpointDir
		if dir == "" && other.Edges.Project != nil {
			dir = other.Edges.Project.Path
		}
		if dir == "" {
			continue
		}
		otherTop, _, probeErr := checkpoint.Probe(ctx, dir)
		if probeErr == nil {
			if otherTop == top {
				return other.ID, nil
			}
			continue
		}
		if folderContains(dir, top) {
			return other.ID, nil
		}
	}
	return 0, nil
}

// folderContains reports whether parent is the folder child itself or one of
// its ancestors. Symlinks are resolved on both sides, so a symlinked task
// folder and a git-reported top level still compare as the same folder.
func folderContains(parent, child string) bool {
	parent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return false
	}
	child, err = filepath.EvalSymlinks(child)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func mapTransplantError(dir string, err error) error {
	var conflict *checkpoint.ConflictError
	if errors.As(err, &conflict) {
		return &Error{
			Status:    409,
			Message:   i18n.T().Revert.Conflict,
			Conflicts: conflict.Paths,
		}
	}
	return &Error{Status: 400, Message: fmt.Sprintf(i18n.T().Revert.GenericFailFmt, err)}
}

func convertFiles(changes []checkpoint.FileChange) []taskchanges.File {
	files := make([]taskchanges.File, 0, len(changes))
	for _, c := range changes {
		files = append(files, taskchanges.File{
			Path:      c.Path,
			OldPath:   c.OldPath,
			Status:    c.Status,
			Additions: c.Additions,
			Deletions: c.Deletions,
			Binary:    c.Binary,
		})
	}
	return files
}
