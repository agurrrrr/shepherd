package worktree

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/agurrrrr/shepherd/internal/checkpoint"
)

// State is the outcome of Merge or Sync.
type State string

const (
	// Merged means changes were applied to the destination folder.
	Merged State = "merged"
	// UpToDate means the destination already contains every source change.
	UpToDate State = "up_to_date"
	// Conflict means the 3-way merge conflicted and no folder was changed.
	Conflict State = "conflict"
)

// FileChange describes one changed path in a Merge or Sync result.
type FileChange = checkpoint.FileChange

var (
	// ErrWorktreeNotFound is returned when Merge or Sync cannot find the
	// managed worktree for the given key.
	ErrWorktreeNotFound = errors.New("worktree not found")
	// ErrMissingBaseline is returned when the worktree has no recorded base
	// snapshot to use as the 3-way merge base.
	ErrMissingBaseline = errors.New("worktree baseline not found")
)

// MergeSpec describes a Merge of a conversation worktree into the project
// folder.
type MergeSpec struct {
	ProjectDir string
	Key        string
	DryRun     bool
}

// SyncSpec describes a Sync of the project folder into a conversation
// worktree.
type SyncSpec struct {
	ProjectDir string
	Key        string
	DryRun     bool
}

// Result is the outcome of Merge or Sync.
type Result struct {
	State     State
	Files     []FileChange
	Conflicts []string
	// Pre is the snapshot commit of the destination folder before the
	// operation (project folder for Merge, worktree for Sync).
	Pre string
	// Post is the snapshot commit of the destination folder after changes
	// were applied. It is empty for UpToDate, Conflict and DryRun.
	Post string
	// Repositories holds per-repository snapshots when the project is a
	// repository bundle, in repository-name order. It is nil for a single
	// repository, whose snapshots are Pre and Post; for a bundle Pre and Post
	// are empty.
	Repositories []RepositoryResult
}

// Merge applies the changes a conversation made in its worktree to the
// project folder with a 3-way merge based on the conversation's baseline.
// It never changes HEAD, branches or the user's index. On conflict it returns
// State Conflict with the conflicting paths and leaves both folders untouched.
// On success it advances the baseline so the next Merge does not reapply the
// same changes. DryRun only reports the outcome.
//
// For a repository bundle every repository is snapshotted and checked with
// MergeTree and "git apply --check" first. Any conflict returns State Conflict
// with project-folder paths such as "api/src/a.txt" and applies nothing. When
// all repositories are clean, only repositories with changes are applied and
// their baselines move; Result.Repositories carries each repository's Pre and
// Post snapshot, while Result.Pre and Result.Post are empty. If applying fails
// partway, Result.Repositories is returned with the error and carries the
// snapshots collected so far, the error lists the applied and not-applied
// repositories, and the applied repositories keep their moved baselines, so
// calling Merge again applies only the remaining repositories without
// reapplying the earlier ones.
func (m Manager) Merge(ctx context.Context, spec MergeSpec) (Result, error) {
	if layout, ok := bundleProjectLayout(ctx, spec.ProjectDir); ok {
		return m.mergeBundle(ctx, spec, layout)
	}
	top, workDir, unlock, err := m.openWorktree(ctx, spec.ProjectDir, spec.Key)
	if err != nil {
		return Result{}, err
	}
	defer unlock()

	base, err := resolveBaseline(ctx, top, spec.Key)
	if err != nil {
		return Result{}, err
	}
	excludes := setupExcludes(ctx, workDir)
	pre, err := checkpoint.TakeLockedWithOptions(ctx, spec.ProjectDir, checkpoint.TakeOptions{
		Message:  "shepherd worktree merge pre",
		Excludes: excludes,
	})
	if err != nil {
		return Result{}, err
	}
	end, err := checkpoint.TakeLockedWithOptions(ctx, workDir, checkpoint.TakeOptions{
		Message:  "shepherd worktree merge end",
		Excludes: excludes,
	})
	if err != nil {
		return Result{}, err
	}

	resultTree, conflicts, mergeErr := checkpoint.MergeTree(ctx, spec.ProjectDir, base, pre.Commit, end.Commit)
	if mergeErr != nil {
		if isConflict(mergeErr) {
			return conflictResult(pre.Commit, conflicts), nil
		}
		return Result{}, mergeErr
	}
	if resultTree == pre.Tree {
		return upToDateResult(pre.Commit), nil
	}
	files, err := checkpoint.Changes(ctx, spec.ProjectDir, pre.Commit, resultTree)
	if err != nil {
		return Result{}, err
	}
	if len(files) == 0 {
		return upToDateResult(pre.Commit), nil
	}
	if spec.DryRun {
		return Result{State: Merged, Files: files, Conflicts: []string{}, Pre: pre.Commit}, nil
	}

	if err := applyTree(ctx, spec.ProjectDir, pre.Commit, resultTree); err != nil {
		return Result{}, err
	}
	post, err := checkpoint.TakeLockedWithOptions(ctx, spec.ProjectDir, checkpoint.TakeOptions{
		Message:  "shepherd worktree merge post",
		Excludes: excludes,
	})
	if err != nil {
		return Result{}, err
	}
	applied, err := checkpoint.Changes(ctx, spec.ProjectDir, pre.Commit, post.Commit)
	if err != nil {
		return Result{}, err
	}
	if err := setBaseline(ctx, top, spec.Key, end.Commit); err != nil {
		return Result{}, err
	}
	return Result{
		State:     Merged,
		Files:     applied,
		Conflicts: []string{},
		Pre:       pre.Commit,
		Post:      post.Commit,
	}, nil
}

// Sync brings the project folder's current state into the conversation
// worktree with a 3-way merge based on the conversation's baseline. Existing
// unmerged worktree changes are kept and merged; conflicts leave the worktree
// untouched and return State Conflict with the conflicting paths. DryRun only
// reports the outcome.
func (m Manager) Sync(ctx context.Context, spec SyncSpec) (Result, error) {
	if layout, ok := bundleProjectLayout(ctx, spec.ProjectDir); ok {
		return m.syncBundle(ctx, spec, layout)
	}
	top, workDir, unlock, err := m.openWorktree(ctx, spec.ProjectDir, spec.Key)
	if err != nil {
		return Result{}, err
	}
	defer unlock()

	base, err := resolveBaseline(ctx, top, spec.Key)
	if err != nil {
		return Result{}, err
	}
	excludes := setupExcludes(ctx, workDir)
	pre, err := checkpoint.TakeLockedWithOptions(ctx, workDir, checkpoint.TakeOptions{
		Message:  "shepherd worktree sync pre",
		Excludes: excludes,
	})
	if err != nil {
		return Result{}, err
	}
	project, err := checkpoint.TakeLockedWithOptions(ctx, spec.ProjectDir, checkpoint.TakeOptions{
		Message:  "shepherd worktree sync project",
		Excludes: excludes,
	})
	if err != nil {
		return Result{}, err
	}

	resultTree, conflicts, mergeErr := checkpoint.MergeTree(ctx, workDir, base, pre.Commit, project.Commit)
	if mergeErr != nil {
		if isConflict(mergeErr) {
			return conflictResult(pre.Commit, conflicts), nil
		}
		return Result{}, mergeErr
	}
	if resultTree == pre.Tree {
		return upToDateResult(pre.Commit), nil
	}
	files, err := checkpoint.Changes(ctx, workDir, pre.Commit, resultTree)
	if err != nil {
		return Result{}, err
	}
	if len(files) == 0 {
		return upToDateResult(pre.Commit), nil
	}
	if spec.DryRun {
		return Result{State: Merged, Files: files, Conflicts: []string{}, Pre: pre.Commit}, nil
	}

	if err := applyTree(ctx, workDir, pre.Commit, resultTree); err != nil {
		return Result{}, err
	}
	post, err := checkpoint.TakeLockedWithOptions(ctx, workDir, checkpoint.TakeOptions{
		Message:  "shepherd worktree sync post",
		Excludes: excludes,
	})
	if err != nil {
		return Result{}, err
	}
	applied, err := checkpoint.Changes(ctx, workDir, pre.Commit, post.Commit)
	if err != nil {
		return Result{}, err
	}
	if err := setBaseline(ctx, top, spec.Key, project.Commit); err != nil {
		return Result{}, err
	}
	return Result{
		State:     Merged,
		Files:     applied,
		Conflicts: []string{},
		Pre:       pre.Commit,
		Post:      post.Commit,
	}, nil
}

// SyncWithMarkers brings the project folder's current state into the
// conversation worktree like Sync, but a conflict does not stop it: the merge
// result is applied with git's conflict markers in the conflicting files so an
// agent can resolve them in place. The baseline advances to the project
// snapshot afterward, so a later Merge carries only the resolved worktree
// changes. The project folder is never changed. DryRun reports the outcome
// without touching folders or refs.
//
// For a repository bundle conflicting repositories receive conflict markers
// and the remaining repositories receive clean project changes; Conflicts
// uses project-folder paths. All repository patches are applied before any
// baseline advances, so a failed apply leaves every baseline unchanged and a
// retry still reports the conflicts. Result.Repositories carries the
// per-repository snapshots, including snapshots collected so far when an apply
// fails.
func (m Manager) SyncWithMarkers(ctx context.Context, spec SyncSpec) (Result, error) {
	if layout, ok := bundleProjectLayout(ctx, spec.ProjectDir); ok {
		return m.syncBundleWithMarkers(ctx, spec, layout)
	}
	top, workDir, unlock, err := m.openWorktree(ctx, spec.ProjectDir, spec.Key)
	if err != nil {
		return Result{}, err
	}
	defer unlock()

	base, err := resolveBaseline(ctx, top, spec.Key)
	if err != nil {
		return Result{}, err
	}
	pre, err := checkpoint.TakeLocked(ctx, workDir, "", "shepherd worktree sync markers pre")
	if err != nil {
		return Result{}, err
	}
	project, err := checkpoint.TakeLocked(ctx, spec.ProjectDir, "", "shepherd worktree sync markers project")
	if err != nil {
		return Result{}, err
	}

	resultTree, conflicts, mergeErr := checkpoint.MergeTree(ctx, workDir, base, pre.Commit, project.Commit)
	if mergeErr != nil && !isConflict(mergeErr) {
		return Result{}, mergeErr
	}
	if conflicts == nil {
		conflicts = []string{}
	}
	files, err := checkpoint.Changes(ctx, workDir, pre.Commit, resultTree)
	if err != nil {
		return Result{}, err
	}
	if files == nil {
		files = []FileChange{}
	}
	state := Merged
	switch {
	case len(conflicts) > 0:
		state = Conflict
	case resultTree == pre.Tree:
		state = UpToDate
	}
	if spec.DryRun {
		return Result{State: state, Files: files, Conflicts: conflicts, Pre: pre.Commit}, nil
	}

	if resultTree != pre.Tree {
		if err := applyTree(ctx, workDir, pre.Commit, resultTree); err != nil {
			return Result{}, err
		}
	}
	if err := setBaseline(ctx, top, spec.Key, project.Commit); err != nil {
		return Result{}, err
	}
	post, err := checkpoint.TakeLocked(ctx, workDir, "", "shepherd worktree sync markers post")
	if err != nil {
		return Result{}, err
	}
	return Result{
		State:     state,
		Files:     files,
		Conflicts: conflicts,
		Pre:       pre.Commit,
		Post:      post.Commit,
	}, nil
}

func (m Manager) openWorktree(ctx context.Context, projectDir, key string) (top, workDir string, unlock func(), err error) {
	root, err := m.root()
	if err != nil {
		return "", "", nil, err
	}
	if err := validateKey(key); err != nil {
		return "", "", nil, err
	}
	if projectDir == "" {
		return "", "", nil, errors.New("worktree: project directory is required")
	}
	top, prefix, err := checkpoint.Probe(ctx, projectDir)
	if err != nil {
		return "", "", nil, err
	}
	common, err := checkpoint.CommonGitDir(ctx, top)
	if err != nil {
		return "", "", nil, err
	}
	unlock = checkpoint.LockRepo(common)
	workDir, err = m.findWorktree(ctx, root, top, prefix, key)
	if err != nil {
		unlock()
		return "", "", nil, err
	}
	return top, workDir, unlock, nil
}

func (m Manager) findWorktree(ctx context.Context, root, top, prefix, key string) (string, error) {
	branch := branchPrefix + key
	entries, err := listWorktrees(ctx, top)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if e.Branch != branch {
			continue
		}
		_, entryKey, entryRepo, ok := parseManagedLayout(root, e)
		if !ok || entryRepo != "" || entryKey != key {
			continue
		}
		if e.Prunable || !pathIsDir(e.Path) {
			return "", fmt.Errorf("%w: %s", ErrWorktreeNotFound, e.Path)
		}
		workDir := e.Path
		if prefix != "" {
			workDir = filepath.Join(workDir, filepath.FromSlash(prefix))
		}
		if !pathIsDir(workDir) {
			return "", fmt.Errorf("%w: %s", ErrWorktreeNotFound, workDir)
		}
		return workDir, nil
	}
	return "", fmt.Errorf("%w: %s", ErrWorktreeNotFound, key)
}

func applyTree(ctx context.Context, dir, from, to string) error {
	patch, _, err := checkpoint.Patch(ctx, dir, from, to, 0)
	if err != nil {
		return fmt.Errorf("build worktree patch: %w", err)
	}
	body := []byte(patch)
	if _, err := checkpoint.GitOutput(ctx, dir, nil, body, "apply", "--check", "-"); err != nil {
		return fmt.Errorf("check worktree patch: %w", err)
	}
	if _, err := checkpoint.GitOutput(ctx, dir, nil, body, "apply", "-"); err != nil {
		return fmt.Errorf("apply worktree patch: %w", err)
	}
	return nil
}

func isConflict(err error) bool {
	var conflict *checkpoint.ConflictError
	return errors.As(err, &conflict)
}

func upToDateResult(pre string) Result {
	return Result{State: UpToDate, Files: []FileChange{}, Conflicts: []string{}, Pre: pre}
}

func conflictResult(pre string, conflicts []string) Result {
	if conflicts == nil {
		conflicts = []string{}
	}
	return Result{State: Conflict, Files: []FileChange{}, Conflicts: conflicts, Pre: pre}
}

func baselineRef(key string) string {
	return "refs/shepherd/worktrees/" + key + "/base"
}

func resolveBaseline(ctx context.Context, top, key string) (string, error) {
	if sha, ok := checkpoint.ResolveRef(ctx, top, baselineRef(key)); ok {
		return sha, nil
	}
	return "", fmt.Errorf("%w: %s", ErrMissingBaseline, key)
}

func recordBaseline(ctx context.Context, top, key, branch string) error {
	sha, ok := checkpoint.ResolveRef(ctx, top, "refs/heads/"+branch)
	if !ok {
		return fmt.Errorf("resolve worktree branch %s", branch)
	}
	return setBaseline(ctx, top, key, sha)
}

func ensureBaseline(ctx context.Context, top, key, branch string) error {
	if _, ok := checkpoint.ResolveRef(ctx, top, baselineRef(key)); ok {
		return nil
	}
	return recordBaseline(ctx, top, key, branch)
}

func setBaseline(ctx context.Context, top, key, sha string) error {
	if sha == "" {
		return errors.New("worktree baseline commit is empty")
	}
	ref := baselineRef(key)
	if _, err := checkpoint.GitOutput(ctx, top, nil, nil, "update-ref", ref, sha); err != nil {
		return fmt.Errorf("record worktree baseline %s: %w", ref, err)
	}
	return nil
}

func deleteBaseline(ctx context.Context, top, key string) error {
	ref := baselineRef(key)
	if _, ok := checkpoint.ResolveRef(ctx, top, ref); !ok {
		return nil
	}
	_, stderr, code, err := checkpoint.RunGit(ctx, top, nil, nil, "update-ref", "-d", ref)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("delete worktree baseline %s: %s", ref, strings.TrimSpace(string(stderr)))
	}
	return nil
}
