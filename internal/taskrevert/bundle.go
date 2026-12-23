package taskrevert

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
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

type bundleTargetRepo struct {
	snap checkpoint.RepositorySnapshot
	dir  string
}

func bundleTargetRepos(ctx context.Context, root string, snaps []checkpoint.RepositorySnapshot, requireAll bool) ([]bundleTargetRepo, error) {
	repos := make([]bundleTargetRepo, 0, len(snaps))
	missing := []string{}
	for _, snap := range snaps {
		dir := filepath.Join(root, snap.Name)
		_, _, probeErr := checkpoint.Probe(ctx, dir)
		if probeErr != nil {
			if checkpoint.RepositoryFolderGone(dir) {
				if !requireAll {
					if unchanged, ok := snap.StartEndUnchanged(); ok && unchanged {
						continue
					}
				}
				missing = append(missing, snap.Name)
				continue
			}
			return nil, &Error{Status: 400, Message: fmt.Sprintf("repository %s: %s", snap.Name, i18n.T().Revert.NotGitRepo)}
		}
		repos = append(repos, bundleTargetRepo{snap: snap, dir: dir})
	}
	if len(missing) > 0 {
		return nil, &Error{Status: 400, Message: fmt.Sprintf("repository %s: %s", strings.Join(missing, ", "), i18n.T().Revert.NotGitRepo)}
	}
	return repos, nil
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

type bundleTransferPlan struct {
	op    bundleRepoOp
	pre   *checkpoint.Snapshot
	patch []byte
	files []taskchanges.File
}

type bundleTransferError struct {
	Repo       string
	Applied    []string
	NotApplied []string
	Err        error
}

func (e *bundleTransferError) Error() string {
	applied := "none"
	if len(e.Applied) > 0 {
		applied = strings.Join(e.Applied, ", ")
	}
	notApplied := "none"
	if len(e.NotApplied) > 0 {
		notApplied = strings.Join(e.NotApplied, ", ")
	}
	return fmt.Sprintf("repository %s: %v (applied: %s; not applied: %s)", e.Repo, e.Err, applied, notApplied)
}

func (e *bundleTransferError) Unwrap() error { return e.Err }

func lockBundleTransferRepos(ctx context.Context, ops []bundleRepoOp) (func(), error) {
	var unlockers []func()
	seen := make(map[string]bool)
	unlock := func() {
		for i := len(unlockers) - 1; i >= 0; i-- {
			unlockers[i]()
		}
	}
	for _, op := range ops {
		common, err := checkpoint.CommonGitDir(ctx, op.Dir)
		if err != nil {
			unlock()
			return nil, fmt.Errorf("repository %s: %w", op.Name, err)
		}
		if seen[common] {
			continue
		}
		seen[common] = true
		unlockers = append(unlockers, checkpoint.LockRepo(common))
	}
	return unlock, nil
}

func bundleTransferFail(repo string, err error) *Error {
	return &Error{Status: 400, Message: fmt.Sprintf(i18n.T().Revert.GenericFailFmt, fmt.Errorf("repository %s: %w", repo, err))}
}

func bundleTransferPartial(repo string, applied, notApplied []string, err error) *Error {
	return &Error{Status: 400, Message: fmt.Sprintf(i18n.T().Revert.GenericFailFmt, &bundleTransferError{
		Repo:       repo,
		Applied:    applied,
		NotApplied: notApplied,
		Err:        err,
	})}
}

func bundleTransferPlanNames(plans []bundleTransferPlan) []string {
	names := make([]string, len(plans))
	for i, plan := range plans {
		names[i] = plan.op.Name
	}
	return names
}

func runBundleTransfer(ctx context.Context, taskID int, ops []bundleRepoOp, dryRun bool, preKind, postKind string) ([]taskchanges.File, map[string]*checkpoint.TransplantResult, *Error) {
	work := make([]bundleRepoOp, 0, len(ops))
	for _, op := range ops {
		if op.Base == "" || op.Target == "" || op.Base == op.Target {
			continue
		}
		work = append(work, op)
	}
	sort.Slice(work, func(i, j int) bool { return work[i].Name < work[j].Name })
	if len(work) == 0 {
		return []taskchanges.File{}, nil, nil
	}

	unlock, err := lockBundleTransferRepos(ctx, work)
	if err != nil {
		return nil, nil, &Error{Status: 400, Message: fmt.Sprintf(i18n.T().Revert.GenericFailFmt, err)}
	}
	defer unlock()

	plans := make([]bundleTransferPlan, 0, len(work))
	conflicts := []string{}
	for _, op := range work {
		pre, err := checkpoint.TakeLockedWithOptions(ctx, op.Dir, checkpoint.TakeOptions{
			Message: "shepherd checkpoint pre-transplant",
		})
		if err != nil {
			return nil, nil, bundleTransferFail(op.Name, err)
		}
		resultTree, _, err := checkpoint.MergeTree(ctx, op.Dir, op.Base, pre.Commit, op.Target)
		if err != nil {
			var conflict *checkpoint.ConflictError
			if errors.As(err, &conflict) {
				for _, p := range conflict.Paths {
					conflicts = append(conflicts, op.Name+"/"+p)
				}
				continue
			}
			return nil, nil, bundleTransferFail(op.Name, err)
		}
		if resultTree == pre.Tree {
			continue
		}
		changes, err := checkpoint.Changes(ctx, op.Dir, pre.Commit, resultTree)
		if err != nil {
			return nil, nil, bundleTransferFail(op.Name, err)
		}
		patch, _, err := checkpoint.Patch(ctx, op.Dir, pre.Commit, resultTree, 0)
		if err != nil {
			return nil, nil, bundleTransferFail(op.Name, err)
		}
		if _, err := checkpoint.GitOutput(ctx, op.Dir, nil, []byte(patch), "apply", "--check", "-"); err != nil {
			return nil, nil, bundleTransferFail(op.Name, fmt.Errorf("check transplant patch: %w", err))
		}
		plans = append(plans, bundleTransferPlan{
			op:    op,
			pre:   pre,
			patch: []byte(patch),
			files: prefixedFiles(changes, op.Name),
		})
	}
	if len(conflicts) > 0 {
		return nil, nil, &Error{
			Status:    409,
			Message:   i18n.T().Revert.Conflict,
			Conflicts: conflicts,
		}
	}
	if dryRun {
		files := []taskchanges.File{}
		for _, plan := range plans {
			files = append(files, plan.files...)
		}
		return files, nil, nil
	}

	results := make(map[string]*checkpoint.TransplantResult)
	appliedFiles := []taskchanges.File{}
	applied := []string{}
	for i, plan := range plans {
		if _, err := checkpoint.GitOutput(ctx, plan.op.Dir, nil, plan.patch, "apply", "-"); err != nil {
			return nil, results, bundleTransferPartial(plan.op.Name, applied, bundleTransferPlanNames(plans[i:]), err)
		}
		applied = append(applied, plan.op.Name)
		result := &checkpoint.TransplantResult{Pre: plan.pre, Changed: true}
		results[plan.op.Name] = result
		var refErr error
		if preKind != "" {
			if err := checkpoint.RecordTaskRef(ctx, plan.op.Dir, taskID, preKind, plan.pre.Commit); err != nil {
				refErr = err
			}
		}
		post, err := checkpoint.TakeLockedWithOptions(ctx, plan.op.Dir, checkpoint.TakeOptions{
			Message: "shepherd checkpoint post-transplant",
		})
		if err != nil {
			return nil, results, bundleTransferPartial(plan.op.Name, applied, bundleTransferPlanNames(plans[i+1:]), fmt.Errorf("take post snapshot: %w", err))
		}
		result.Post = post
		if postKind != "" {
			if err := checkpoint.RecordTaskRef(ctx, plan.op.Dir, taskID, postKind, post.Commit); err != nil && refErr == nil {
				refErr = err
			}
		}
		changes, err := checkpoint.Changes(ctx, plan.op.Dir, plan.pre.Commit, post.Commit)
		if err != nil {
			return nil, results, bundleTransferPartial(plan.op.Name, applied, bundleTransferPlanNames(plans[i+1:]), fmt.Errorf("list applied changes: %w", err))
		}
		result.Files = changes
		appliedFiles = append(appliedFiles, prefixedFiles(changes, plan.op.Name)...)
		if refErr != nil {
			return nil, results, bundleTransferPartial(plan.op.Name, applied, bundleTransferPlanNames(plans[i+1:]), refErr)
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
	targets, err := bundleTargetRepos(ctx, target.dir, active, false)
	if err != nil {
		return nil, err
	}
	dirs := make([]string, len(targets))
	ops := make([]bundleRepoOp, len(targets))
	for i, targetRepo := range targets {
		snap, dir := targetRepo.snap, targetRepo.dir
		if !checkpoint.CommitExists(ctx, dir, snap.Start) || !checkpoint.CommitExists(ctx, dir, snap.End) {
			return nil, &Error{Status: 400, Message: i18n.T().Revert.SnapshotPruned}
		}
		dirs[i] = dir
		ops[i] = bundleRepoOp{Name: snap.Name, Dir: dir, Base: snap.End, Target: snap.Start}
	}
	if err := ensureBundleRevertAllowed(ctx, t, target, dirs); err != nil {
		return nil, err
	}
	preKind, postKind := "", ""
	if !dryRun {
		preKind = "pre-revert"
		postKind = "reverted"
	}
	files, results, opErr := runBundleTransfer(ctx, t.ID, ops, dryRun, preKind, postKind)
	if dryRun {
		if opErr != nil {
			return nil, opErr
		}
		return &Result{
			Changed:   len(files) > 0,
			Files:     files,
			Conflicts: []string{},
		}, nil
	}
	if len(results) == 0 {
		if opErr != nil {
			return nil, opErr
		}
		cleanupBundleRefs(ctx, ops, checkpoint.TaskRef(t.ID, "pre-revert"), checkpoint.TaskRef(t.ID, "reverted"))
		return &Result{
			Changed:   len(files) > 0,
			Files:     files,
			Conflicts: []string{},
		}, nil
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
		if opErr != nil {
			return nil, &Error{Status: 500, Message: fmt.Sprintf(i18n.T().Revert.SaveResultFailedFmt, fmt.Errorf("%v (after %v)", err, opErr))}
		}
		return nil, &Error{Status: 500, Message: fmt.Sprintf(i18n.T().Revert.SaveResultFailedFmt, err)}
	}
	if opErr != nil {
		return nil, opErr
	}
	return &Result{
		Changed:    len(files) > 0,
		Files:      files,
		Conflicts:  []string{},
		RevertedAt: now,
	}, nil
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
	targets, err := bundleTargetRepos(ctx, target.dir, active, true)
	if err != nil {
		return nil, err
	}
	dirs := make([]string, len(targets))
	ops := make([]bundleRepoOp, 0, len(targets))
	for i, targetRepo := range targets {
		snap, dir := targetRepo.snap, targetRepo.dir
		if !checkpoint.CommitExists(ctx, dir, snap.RevertPre) {
			return nil, &Error{Status: 400, Message: i18n.T().Revert.RevertSnapshotPruned}
		}
		reverted := snap.Reverted
		if reverted == "" {
			sha, ok := checkpoint.ResolveRef(ctx, dir, checkpoint.TaskRef(t.ID, "reverted"))
			if !ok {
				return nil, &Error{Status: 409, Message: i18n.T().Revert.RevertedSnapshotMissing}
			}
			reverted = sha
		} else if !checkpoint.CommitExists(ctx, dir, reverted) {
			return nil, &Error{Status: 409, Message: i18n.T().Revert.RevertedSnapshotMissing}
		}
		dirs[i] = dir
		ops = append(ops, bundleRepoOp{Name: snap.Name, Dir: dir, Base: reverted, Target: snap.RevertPre})
	}
	if err := ensureBundleRevertAllowed(ctx, t, target, dirs); err != nil {
		return nil, err
	}
	files, _, opErr := runBundleTransfer(ctx, t.ID, ops, false, "", "")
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
