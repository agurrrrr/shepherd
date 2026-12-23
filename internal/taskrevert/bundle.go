package taskrevert

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/agurrrrr/shepherd/ent"
	entTask "github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/internal/checkpoint"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/i18n"
	"github.com/agurrrrr/shepherd/internal/queue"
	"github.com/agurrrrr/shepherd/internal/taskchanges"
)

type bundleRepoOp struct {
	Name   string
	Dir    string
	Base   string
	Target string
}

func bundleRepoDir(root, name string) (string, error) {
	dir := filepath.Join(root, name)
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("repository %s: directory not found", name)
	}
	return dir, nil
}

func bundleTargetDirs(ctx context.Context, root string, snaps []checkpoint.RepositorySnapshot) ([]string, error) {
	dirs := make([]string, len(snaps))
	for i, snap := range snaps {
		dir, err := bundleRepoDir(root, snap.Name)
		if err != nil {
			return nil, &Error{Status: 400, Message: fmt.Sprintf("repository %s: %s", snap.Name, i18n.T().Revert.NotGitRepo)}
		}
		if _, _, err := checkpoint.Probe(ctx, dir); err != nil {
			return nil, &Error{Status: 400, Message: fmt.Sprintf("repository %s: %s", snap.Name, i18n.T().Revert.NotGitRepo)}
		}
		dirs[i] = dir
	}
	return dirs, nil
}

func activeCheckpointSnapshots(snaps []checkpoint.RepositorySnapshot) ([]checkpoint.RepositorySnapshot, bool) {
	active := []checkpoint.RepositorySnapshot{}
	for _, snap := range snaps {
		if snap.Start == "" && snap.End == "" {
			continue
		}
		if snap.Start == "" || snap.End == "" {
			return nil, false
		}
		active = append(active, snap)
	}
	return active, len(active) > 0
}

func cleanupBundleRefs(ctx context.Context, ops []bundleRepoOp, refs ...string) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, op := range ops {
		_ = checkpoint.DeleteRefs(cleanupCtx, op.Dir, refs...)
	}
}

func prefixedFiles(files []checkpoint.FileChange, name string) []taskchanges.File {
	out := make([]taskchanges.File, 0, len(files))
	for _, c := range files {
		f := taskchanges.File{
			Path:      name + "/" + c.Path,
			Status:    c.Status,
			Additions: c.Additions,
			Deletions: c.Deletions,
			Binary:    c.Binary,
		}
		if c.OldPath != "" {
			f.OldPath = name + "/" + c.OldPath
		}
		out = append(out, f)
	}
	return out
}

func runBundleTransfer(ctx context.Context, ops []bundleRepoOp, dryRun bool, preRef, postRef string) ([]taskchanges.File, map[string]*checkpoint.TransplantResult, *Error) {
	files := []taskchanges.File{}
	conflicts := []string{}
	changed := make([]bool, len(ops))
	for i, op := range ops {
		if op.Base == "" || op.Target == "" || op.Base == op.Target {
			continue
		}
		tr, err := checkpoint.Transplant(ctx, op.Dir, op.Base, op.Target, "", "", true)
		if err != nil {
			var conflict *checkpoint.ConflictError
			if errors.As(err, &conflict) {
				for _, p := range conflict.Paths {
					conflicts = append(conflicts, op.Name+"/"+p)
				}
				continue
			}
			return nil, nil, &Error{Status: 400, Message: fmt.Sprintf(i18n.T().Revert.GenericFailFmt, fmt.Errorf("repository %s: %w", op.Name, err))}
		}
		if tr.Changed {
			changed[i] = true
			files = append(files, prefixedFiles(tr.Files, op.Name)...)
		}
	}
	if len(conflicts) > 0 {
		return nil, nil, &Error{
			Status:    409,
			Message:   i18n.T().Revert.Conflict,
			Conflicts: conflicts,
		}
	}
	if dryRun {
		return files, nil, nil
	}

	results := make(map[string]*checkpoint.TransplantResult)
	appliedFiles := []taskchanges.File{}
	for i, op := range ops {
		if !changed[i] {
			continue
		}
		tr, err := checkpoint.Transplant(ctx, op.Dir, op.Base, op.Target, preRef, postRef, false)
		if err != nil {
			if preRef != "" || postRef != "" {
				refs := []string{}
				if preRef != "" {
					refs = append(refs, preRef)
				}
				if postRef != "" {
					refs = append(refs, postRef)
				}
				cleanupBundleRefs(ctx, ops, refs...)
			}
			var conflict *checkpoint.ConflictError
			if errors.As(err, &conflict) {
				cs := make([]string, 0, len(conflict.Paths))
				for _, p := range conflict.Paths {
					cs = append(cs, op.Name+"/"+p)
				}
				return nil, nil, &Error{Status: 409, Message: i18n.T().Revert.Conflict, Conflicts: cs}
			}
			return nil, nil, &Error{Status: 400, Message: fmt.Sprintf(i18n.T().Revert.GenericFailFmt, fmt.Errorf("repository %s: %w", op.Name, err))}
		}
		if tr.Changed {
			results[op.Name] = tr
			appliedFiles = append(appliedFiles, prefixedFiles(tr.Files, op.Name)...)
		}
	}
	return appliedFiles, results, nil
}

func revertBundle(ctx context.Context, t *ent.Task, dryRun bool) (*Result, error) {
	if t.CheckpointDir == "" {
		return nil, &Error{Status: 400, Message: i18n.T().Revert.NoCheckpoint}
	}
	snaps := append([]checkpoint.RepositorySnapshot(nil), t.RepositorySnapshots...)
	active, ok := activeCheckpointSnapshots(snaps)
	if !ok {
		return nil, &Error{Status: 400, Message: i18n.T().Revert.NoCheckpoint}
	}
	target, err := resolveTarget(ctx, t)
	if err != nil {
		return nil, err
	}
	dirs, err := bundleTargetDirs(ctx, target.dir, active)
	if err != nil {
		return nil, err
	}
	ops := make([]bundleRepoOp, len(active))
	for i, snap := range active {
		if !checkpoint.CommitExists(ctx, dirs[i], snap.Start) || !checkpoint.CommitExists(ctx, dirs[i], snap.End) {
			return nil, &Error{Status: 400, Message: i18n.T().Revert.SnapshotPruned}
		}
		ops[i] = bundleRepoOp{Name: snap.Name, Dir: dirs[i], Base: snap.End, Target: snap.Start}
	}
	if err := ensureBundleRevertAllowed(ctx, t, target, dirs); err != nil {
		return nil, err
	}
	preRef, postRef := "", ""
	if !dryRun {
		preRef = checkpoint.TaskRef(t.ID, "pre-revert")
		postRef = checkpoint.TaskRef(t.ID, "reverted")
	}
	files, results, opErr := runBundleTransfer(ctx, ops, dryRun, preRef, postRef)
	if opErr != nil {
		return nil, opErr
	}
	result := &Result{
		Changed:   len(files) > 0,
		Files:     files,
		Conflicts: []string{},
	}
	if dryRun {
		return result, nil
	}
	if len(results) == 0 {
		cleanupBundleRefs(ctx, ops, preRef, postRef)
		return result, nil
	}
	for i := range snaps {
		if tr, ok := results[snaps[i].Name]; ok && tr != nil {
			if tr.Pre != nil {
				snaps[i].RevertPre = tr.Pre.Commit
			}
			if tr.Post != nil {
				snaps[i].Reverted = tr.Post.Commit
			}
		}
	}
	now := time.Now()
	if _, err := db.Client().Task.UpdateOneID(t.ID).
		SetRevertedAt(now).
		SetRepositorySnapshots(snaps).
		Save(ctx); err != nil {
		return nil, &Error{Status: 500, Message: fmt.Sprintf(i18n.T().Revert.SaveResultFailedFmt, err)}
	}
	result.RevertedAt = now
	return result, nil
}

func undoBundle(ctx context.Context, t *ent.Task) (*Result, error) {
	if t.CheckpointDir == "" {
		return nil, &Error{Status: 400, Message: i18n.T().Revert.MissingRevertSnapshot}
	}
	snaps := append([]checkpoint.RepositorySnapshot(nil), t.RepositorySnapshots...)
	active := []checkpoint.RepositorySnapshot{}
	for _, snap := range snaps {
		if snap.RevertPre != "" {
			active = append(active, snap)
		}
	}
	if len(active) == 0 {
		return nil, &Error{Status: 400, Message: i18n.T().Revert.MissingRevertSnapshot}
	}
	target, err := resolveTarget(ctx, t)
	if err != nil {
		return nil, err
	}
	dirs, err := bundleTargetDirs(ctx, target.dir, active)
	if err != nil {
		return nil, err
	}
	ops := []bundleRepoOp{}
	for i, snap := range active {
		if !checkpoint.CommitExists(ctx, dirs[i], snap.RevertPre) {
			return nil, &Error{Status: 400, Message: i18n.T().Revert.RevertSnapshotPruned}
		}
		reverted := snap.Reverted
		if reverted == "" {
			sha, ok := checkpoint.ResolveRef(ctx, dirs[i], checkpoint.TaskRef(t.ID, "reverted"))
			if !ok {
				return nil, &Error{Status: 409, Message: i18n.T().Revert.RevertedSnapshotMissing}
			}
			reverted = sha
		} else if !checkpoint.CommitExists(ctx, dirs[i], reverted) {
			return nil, &Error{Status: 409, Message: i18n.T().Revert.RevertedSnapshotMissing}
		}
		ops = append(ops, bundleRepoOp{Name: snap.Name, Dir: dirs[i], Base: reverted, Target: snap.RevertPre})
	}
	if err := ensureBundleRevertAllowed(ctx, t, target, dirs); err != nil {
		return nil, err
	}
	files, _, opErr := runBundleTransfer(ctx, ops, false, "", "")
	if opErr != nil {
		return nil, opErr
	}
	for i := range snaps {
		snaps[i].RevertPre = ""
		snaps[i].Reverted = ""
	}
	if _, err := db.Client().Task.UpdateOneID(t.ID).
		ClearRevertedAt().
		ClearRevertPre().
		SetRepositorySnapshots(snaps).
		Save(ctx); err != nil {
		return nil, &Error{Status: 500, Message: fmt.Sprintf(i18n.T().Revert.UndoSaveFailedFmt, err)}
	}
	cleanupBundleRefs(ctx, ops, checkpoint.TaskRef(t.ID, "pre-revert"), checkpoint.TaskRef(t.ID, "reverted"))
	return &Result{
		Changed:   len(files) > 0,
		Files:     files,
		Conflicts: []string{},
	}, nil
}

func ensureBundleRevertAllowed(ctx context.Context, t *ent.Task, target *revertTarget, repoDirs []string) error {
	if target.projectFolder && queue.ProjectMergeInProgress(target.dir) {
		return &Error{Status: 409, Message: i18n.T().Revert.MergeInProgress}
	}
	var id int
	var findErr error
	if target.projectFolder {
		id, findErr = findRunningBundleTaskInProjectFolder(ctx, target.dir, repoDirs, t.ID)
	} else {
		id, findErr = findRunningBundleTaskInThread(ctx, t, target.dir, repoDirs, t.ID)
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

func bundleSharesRepo(ctx context.Context, dir string, repoDirs []string) bool {
	otherTop, _, err := checkpoint.Probe(ctx, dir)
	if err != nil {
		return false
	}
	for _, repoDir := range repoDirs {
		top, _, err := checkpoint.Probe(ctx, repoDir)
		if err == nil && top == otherTop {
			return true
		}
	}
	return false
}

func findRunningBundleTaskInProjectFolder(ctx context.Context, projectDir string, repoDirs []string, skipTaskID int) (int, error) {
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
		if samePath(dir, projectDir) || folderContains(projectDir, dir) {
			return other.ID, nil
		}
		if bundleSharesRepo(ctx, dir, repoDirs) {
			return other.ID, nil
		}
	}
	return 0, nil
}

func findRunningBundleTaskInThread(ctx context.Context, t *ent.Task, targetDir string, repoDirs []string, skipTaskID int) (int, error) {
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
		if samePath(dir, targetDir) || folderContains(targetDir, dir) || folderContains(dir, targetDir) {
			return other.ID, nil
		}
		if bundleSharesRepo(ctx, dir, repoDirs) {
			return other.ID, nil
		}
	}
	return 0, nil
}
