// Package worktree manages one git worktree per conversation (thread).
//
// It uses git plumbing commands and imports only internal/checkpoint and the
// standard library. A Manager owns a Root directory; worktrees are created at
// <Root>/<Project>/<Key> on branch shepherd/<Key>. Per
// docs/parallel-worktrees.md, callers put Root beside the project folder
// when that folder exists or can be created (for example
// <parent>/<project>.worktrees; ManagerForProject and ManagerForNewWorktree
// choose it) and fall back to a config directory otherwise.
// Root must not be inside the project working tree.
//
// Example:
//
//	m := worktree.Manager{Root: filepath.Join(configDir, "worktrees")}
//
//	ok, reason := worktree.Supported(ctx, projectDir) // false and a reason when worktrees cannot be used
//
//	layout, err := worktree.Classify(ctx, projectDir)
//	switch layout.Kind {
//	case worktree.ProjectSingleRepository:
//		// projectDir is inside one git working tree
//	case worktree.ProjectRepositoryBundle:
//		// projectDir contains repositories directly inside it; layout.Repositories
//		// lists them sorted. Ensure puts one worktree per repository at
//		// <Root>/<Project>/<Key>/<repo> and returns <Root>/<Project>/<Key> as the
//		// run folder.
//	case worktree.ProjectNotRepository:
//		// err.Error() is a one-line reason
//	}
//
//	wt, err := m.Ensure(ctx, worktree.Spec{
//		Project:    "myapp",     // project name (path segment)
//		ProjectDir: projectDir,  // project folder (may be a subfolder of the repo)
//		Key:        "thread-12", // conversation key
//		StartPoint: snapshotSHA, // commit to start a new worktree from
//	})
//	// wt.Root is the worktree top level.
//	// wt.WorkDir is the folder to run the agent in (Root plus the project's subfolder).
//	// wt.Branch is "shepherd/thread-12".
//	// wt.Created reports whether this call created the worktree.
//
//	list, err := m.List(ctx, projectDir) // only worktrees created by shepherd
//
//	err = m.Remove(ctx, projectDir, "thread-12", worktree.RemoveOptions{DeleteBranch: true})
//
//	res, err := m.Merge(ctx, worktree.MergeSpec{ProjectDir: projectDir, Key: "thread-12", DryRun: false})
//	switch res.State {
//	case worktree.Merged: // res.Files: applied files; res.Pre/res.Post: project snapshots
//	case worktree.UpToDate: // nothing to merge
//	case worktree.Conflict: // res.Conflicts: conflicting files; project folder unchanged
//	}
//
//	res, err = m.Sync(ctx, worktree.SyncSpec{ProjectDir: projectDir, Key: "thread-12"})
//	// brings the project folder's current state into the worktree; same states
//
//	// Repository bundle: the same Ensure, Merge and Sync calls work for a
//	// project folder whose child folders are repositories.
//	res, err = m.Merge(ctx, worktree.MergeSpec{ProjectDir: projectDir, Key: "thread-12"})
//	// res.Files and res.Conflicts use project-folder paths: "api/src/a.txt".
//	// res.Repositories holds per-repository Pre/Post snapshots in name order;
//	// res.Pre and res.Post are empty for a bundle. Every repository is checked
//	// first; a conflict leaves all repositories unchanged. If an apply step
//	// fails, the error names the applied and not-applied repositories, only the
//	// applied repositories' baselines moved, and calling Merge again applies the rest.
//	res, err = m.Sync(ctx, worktree.SyncSpec{ProjectDir: projectDir, Key: "thread-12"})
//	// brings the project folder into every repository worktree; a repository
//	// added to the project folder later is added to the bundle at its snapshot.
//	res, err = m.SyncWithMarkers(ctx, worktree.SyncSpec{ProjectDir: projectDir, Key: "thread-12"})
//	// on conflict writes git conflict markers into conflicting repositories and
//	// brings clean project changes into the rest; resolve the markers and Merge.
//
//	ran, err := worktree.RunSetup(ctx, worktree.SetupOptions{
//		ProjectDir: projectDir, WorkDir: wt.WorkDir, Steps: steps,
//	})
//	// copy/link paths are relative to projectDir and land at the same path in
//	// wt.WorkDir (inside a repository worktree or outside every repository);
//	// run steps execute in wt.WorkDir. In a repository bundle the setup state
//	// lives in <bundle>/.shepherd-setup and is removed with the bundle.
//
//	outside, err := m.OutsideChanges(ctx, projectDir, "thread-12")
//	// outside.Files lists project-folder paths outside every repository that
//	// the conversation created or changed after a copy step; unchanged copies,
//	// link paths (while still symbolic links) and run outputs are left out.
//	// outside.Truncated reports that a scan stopped at its entry limit or
//	// could not read a folder or file because of permissions.
//	// These files are never merged.
package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"unicode"

	"github.com/agurrrrr/shepherd/internal/checkpoint"
)

const branchPrefix = "shepherd/"

var (
	// ErrInvalidKey is returned when a worktree key is not a safe path segment
	// and git branch component.
	ErrInvalidKey = errors.New("invalid worktree key")
	// ErrInvalidProject is returned when a project name is not a safe path segment.
	ErrInvalidProject = errors.New("invalid worktree project")
	// ErrInvalidStartPoint is returned when a new worktree has no usable start commit.
	ErrInvalidStartPoint = errors.New("invalid worktree start point")
	// ErrDirtyWorktree is returned by Remove when the worktree has uncommitted
	// or untracked changes and Force is false.
	ErrDirtyWorktree = errors.New("worktree has uncommitted changes")
	// ErrPathOccupied is returned when the worktree path exists but is not the
	// managed worktree for this key.
	ErrPathOccupied = errors.New("worktree path is already occupied")
	// ErrBranchInUse is returned when a shepherd branch is checked out by a
	// worktree outside this manager.
	ErrBranchInUse = errors.New("worktree branch is checked out elsewhere")
)

// Manager creates, lists and removes worktrees below Root.
type Manager struct {
	Root string
}

// Spec describes the worktree for one project key.
type Spec struct {
	Project    string
	ProjectDir string
	Key        string
	StartPoint string
}

// Worktree is a managed worktree and the folder an agent should run in.
type Worktree struct {
	Root    string
	WorkDir string
	Branch  string
	Created bool
	// Recreated reports that the branch already existed while its folder was
	// missing, so the worktree was recreated from the recorded baseline.
	Recreated bool
}

// RemoveOptions controls Remove.
type RemoveOptions struct {
	DeleteBranch bool
	Force        bool
	// ResetBranchToBaseline points shepherd/<key> at the recorded baseline when
	// the worktree is removed but the branch is kept, so a recreated worktree
	// starts from the merged state instead of the branch's stale start point.
	ResetBranchToBaseline bool
}

// Supported reports whether the project's conversations can run in their own
// worktrees: projectDir is inside a git working tree or is a repository bundle
// whose every repository passes checkpoint.Probe and has its own common git
// directory, and git is new enough to merge them back. When they cannot,
// reason says why on one line; for a bundle repository that fails the probe
// the reason names that repository, and for two child folders that are working
// trees of the same repository it names both folders.
func Supported(ctx context.Context, projectDir string) (bool, string) {
	if projectDir == "" {
		return false, "project directory is empty"
	}
	layout, err := Classify(ctx, projectDir)
	switch layout.Kind {
	case ProjectSingleRepository:
		if err := checkpoint.CheckGitVersion(ctx); err != nil {
			return false, err.Error()
		}
		return true, ""
	case ProjectRepositoryBundle:
		if err := checkpoint.CheckGitVersion(ctx); err != nil {
			return false, err.Error()
		}
		for _, name := range layout.Repositories {
			if _, _, err := checkpoint.Probe(ctx, filepath.Join(projectDir, name)); err != nil {
				return false, fmt.Sprintf("repository %s: %v", name, err)
			}
		}
		reason, err := SharedRepositoryReason(ctx, projectDir, layout.Repositories)
		if err != nil {
			return false, err.Error()
		}
		if reason != "" {
			return false, reason
		}
		return true, ""
	default:
		if err != nil {
			return false, err.Error()
		}
		return false, layout.Reason
	}
}

// SharedRepositoryReason returns a one-line reason when two bundle
// repositories share one common git directory (working trees of the same
// repository), naming both folders. It returns "" when every repository has
// its own common git directory.
func SharedRepositoryReason(ctx context.Context, projectDir string, repos []string) (string, error) {
	seen := make(map[string]string, len(repos))
	for _, name := range repos {
		common, err := checkpoint.CommonGitDir(ctx, filepath.Join(projectDir, name))
		if err != nil {
			return "", fmt.Errorf("repository %s: %w", name, err)
		}
		if first, ok := seen[common]; ok {
			return fmt.Sprintf("repositories %s and %s are working trees of the same repository", first, name), nil
		}
		seen[common] = name
	}
	return "", nil
}

// Ensure returns the worktree for spec.Key, creating it when missing from
// spec.StartPoint. An existing worktree is reused unchanged and StartPoint is
// ignored. When the branch exists but its folder was removed, stale metadata
// is pruned, the branch is moved to the recorded baseline when there is one,
// and the worktree is recreated from it; due to that reset any unmerged
// commits on the branch are discarded along with the missing folder.
//
// For a repository bundle, Ensure creates one worktree per repository at
// <Root>/<Project>/<Key>/<repo> and returns <Root>/<Project>/<Key> as Root and
// WorkDir. Each missing repository worktree starts from a snapshot of that
// repository's current working state, including uncommitted changes;
// StartPoint is used only for a single-repository project. Repositories added
// to the project folder later are added on the next call, and a bundle whose
// creation failed partway is completed by the next call.
func (m Manager) Ensure(ctx context.Context, spec Spec) (Worktree, error) {
	root, err := m.root()
	if err != nil {
		return Worktree{}, err
	}
	if err := validateProject(spec.Project); err != nil {
		return Worktree{}, err
	}
	if err := validateKey(spec.Key); err != nil {
		return Worktree{}, err
	}
	if spec.ProjectDir == "" {
		return Worktree{}, errors.New("worktree: project directory is required")
	}
	layout, top, prefix, err := classify(ctx, spec.ProjectDir)
	if err != nil {
		return Worktree{}, err
	}
	if layout.Kind == ProjectRepositoryBundle {
		return m.ensureBundle(ctx, root, spec, layout)
	}

	common, err := checkpoint.CommonGitDir(ctx, top)
	if err != nil {
		return Worktree{}, err
	}
	unlock := checkpoint.LockRepo(common)
	defer unlock()

	target := filepath.Join(root, spec.Project, spec.Key)
	branch := branchPrefix + spec.Key
	created, recreated, err := ensureRepoWorktree(ctx, top, target, branch, spec.Key, spec.StartPoint, "", "")
	if err != nil {
		return Worktree{}, err
	}
	return worktreeResult(target, prefix, branch, created, recreated), nil
}

func ensureRepoWorktree(ctx context.Context, top, target, branch, key, startPoint, snapshotDir, snapshotMessage string) (bool, bool, error) {
	entries, err := listWorktrees(ctx, top)
	if err != nil {
		return false, false, err
	}

	var atTarget *worktreeEntry
	for i := range entries {
		if samePath(entries[i].Path, target) {
			atTarget = &entries[i]
			break
		}
	}

	if atTarget != nil && !atTarget.Prunable && pathIsDir(atTarget.Path) {
		if atTarget.Branch != branch {
			return false, false, fmt.Errorf("%w: %s is not on %s", ErrPathOccupied, target, branch)
		}
		return false, false, nil
	}

	// The target entry (if any) is stale: clear its metadata before reusing
	// the branch or creating a new worktree.
	if atTarget != nil {
		if err := pruneWorktrees(ctx, top); err != nil {
			return false, false, err
		}
		entries, err = listWorktrees(ctx, top)
		if err != nil {
			return false, false, err
		}
	}

	for _, e := range entries {
		if e.Branch == branch && !samePath(e.Path, target) {
			return false, false, fmt.Errorf("%w: %s is checked out at %s", ErrBranchInUse, branch, e.Path)
		}
	}

	if _, err := os.Lstat(target); err == nil {
		return false, false, fmt.Errorf("%w: %s", ErrPathOccupied, target)
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, false, fmt.Errorf("check worktree path %s: %w", target, err)
	}

	branchRef := "refs/heads/" + branch
	_, _, code, err := checkpoint.RunGit(ctx, top, nil, nil, "rev-parse", "--verify", "-q", branchRef+"^{commit}")
	if err != nil {
		return false, false, err
	}
	branchExists := code == 0

	if branchExists {
		// Prune once more so a stale entry for another path cannot block the add.
		if err := pruneWorktrees(ctx, top); err != nil {
			return false, false, err
		}
		entries, err = listWorktrees(ctx, top)
		if err != nil {
			return false, false, err
		}
		for _, e := range entries {
			if e.Branch == branch {
				return false, false, fmt.Errorf("%w: %s is checked out at %s", ErrBranchInUse, branch, e.Path)
			}
		}
		if baseline, ok := checkpoint.ResolveRef(ctx, top, baselineRef(key)); ok {
			if err := setBranchRef(ctx, top, branch, baseline); err != nil {
				return false, false, err
			}
		}
		if err := runWorktreeAdd(ctx, top, target, branch, ""); err != nil {
			return false, false, err
		}
		if err := ensureBaseline(ctx, top, key, branch); err != nil {
			return false, false, err
		}
		return true, true, nil
	}

	if strings.TrimSpace(startPoint) == "" && snapshotDir != "" {
		snap, err := checkpoint.TakeLocked(ctx, snapshotDir, "", snapshotMessage)
		if err != nil {
			return false, false, fmt.Errorf("snapshot repository for worktree start: %w", err)
		}
		startPoint = snap.Commit
	}
	if strings.TrimSpace(startPoint) == "" || strings.HasPrefix(startPoint, "-") {
		return false, false, fmt.Errorf("%w: %q", ErrInvalidStartPoint, startPoint)
	}
	if !checkpoint.CommitExists(ctx, top, startPoint) {
		return false, false, fmt.Errorf("%w: %q is not a commit", ErrInvalidStartPoint, startPoint)
	}
	if err := runWorktreeAdd(ctx, top, target, branch, startPoint); err != nil {
		return false, false, err
	}
	if err := recordBaseline(ctx, top, key, branch); err != nil {
		return false, false, err
	}
	return true, false, nil
}

// Find returns the managed worktree for key without creating it. A missing
// worktree is reported as ErrWorktreeNotFound. For a repository bundle the
// bundle is found only when every repository in the project folder has the
// managed worktree for key.
func (m Manager) Find(ctx context.Context, projectDir, key string) (Worktree, error) {
	root, err := m.root()
	if err != nil {
		return Worktree{}, err
	}
	if err := validateKey(key); err != nil {
		return Worktree{}, err
	}
	if projectDir == "" {
		return Worktree{}, errors.New("worktree: project directory is required")
	}
	layout, top, prefix, err := classify(ctx, projectDir)
	if err != nil {
		return Worktree{}, err
	}
	if layout.Kind == ProjectRepositoryBundle {
		return m.findBundle(ctx, root, projectDir, layout, key)
	}
	common, err := checkpoint.CommonGitDir(ctx, top)
	if err != nil {
		return Worktree{}, err
	}
	unlock := checkpoint.LockRepo(common)
	defer unlock()
	return findSingleWorktree(ctx, root, top, prefix, key)
}

func findSingleWorktree(ctx context.Context, root, top, prefix, key string) (Worktree, error) {
	entries, err := listWorktrees(ctx, top)
	if err != nil {
		return Worktree{}, err
	}
	branch := branchPrefix + key
	for _, e := range entries {
		if e.Branch != branch {
			continue
		}
		_, entryKey, entryRepo, ok := parseManagedLayout(root, e)
		if !ok || entryRepo != "" || entryKey != key {
			continue
		}
		if e.Prunable || !pathIsDir(e.Path) {
			return Worktree{}, fmt.Errorf("%w: %s", ErrWorktreeNotFound, e.Path)
		}
		return worktreeResult(e.Path, prefix, branch, false, false), nil
	}
	return Worktree{}, fmt.Errorf("%w: %s", ErrWorktreeNotFound, key)
}

// Dirty reports whether the managed worktree for key holds uncommitted or
// untracked changes in its run folder. A missing worktree is not dirty. For a
// repository bundle it is dirty when any repository's worktree is dirty.
func (m Manager) Dirty(ctx context.Context, projectDir, key string) (bool, error) {
	root, err := m.root()
	if err != nil {
		return false, err
	}
	if err := validateKey(key); err != nil {
		return false, err
	}
	if projectDir == "" {
		return false, errors.New("worktree: project directory is required")
	}
	layout, top, prefix, err := classify(ctx, projectDir)
	if err != nil {
		return false, err
	}
	if layout.Kind == ProjectRepositoryBundle {
		return m.dirtyBundle(ctx, root, projectDir, layout, key)
	}
	common, err := checkpoint.CommonGitDir(ctx, top)
	if err != nil {
		return false, err
	}
	unlock := checkpoint.LockRepo(common)
	defer unlock()
	wt, err := findSingleWorktree(ctx, root, top, prefix, key)
	if errors.Is(err, ErrWorktreeNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return worktreeDirty(ctx, wt.WorkDir, setupExcludes(ctx, wt.WorkDir))
}

// List returns the shepherd-managed worktrees of projectDir's repository.
// Worktrees and branches created by users are not included. For a repository
// bundle one bundle is one item, not one item per repository.
func (m Manager) List(ctx context.Context, projectDir string) ([]Worktree, error) {
	root, err := m.root()
	if err != nil {
		return nil, err
	}
	if projectDir == "" {
		return nil, errors.New("worktree: project directory is required")
	}
	layout, top, prefix, err := classify(ctx, projectDir)
	if err != nil {
		return nil, err
	}
	if layout.Kind == ProjectRepositoryBundle {
		return m.listBundle(ctx, root, projectDir, layout)
	}
	common, err := checkpoint.CommonGitDir(ctx, top)
	if err != nil {
		return nil, err
	}
	unlock := checkpoint.LockRepo(common)
	defer unlock()

	entries, err := listWorktrees(ctx, top)
	if err != nil {
		return nil, err
	}
	result := make([]Worktree, 0, len(entries))
	for _, e := range entries {
		if e.Prunable || !pathIsDir(e.Path) {
			continue
		}
		project, key, entryRepo, ok := parseManagedLayout(root, e)
		if !ok || entryRepo != "" {
			continue
		}
		target := filepath.Join(root, project, key)
		result = append(result, worktreeResult(target, prefix, e.Branch, false, false))
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Root < result[j].Root
	})
	return result, nil
}

// Remove deletes the managed worktree for key. A missing worktree is not an
// error. When the worktree has uncommitted or untracked changes it is removed
// only with Force; otherwise ErrDirtyWorktree is returned. With DeleteBranch,
// the branch shepherd/<key> is deleted once no worktree uses it.
//
// For a repository bundle Remove removes every repository's worktree, the
// optional branch and baseline ref, and the bundle folder itself (including
// files left outside the repositories). Without Force nothing is removed and
// ErrDirtyWorktree is returned when a repository is dirty, when OutsideChanges
// reports a file or an incomplete scan (the entry limit or an unreadable
// folder), or when the bundle folder holds other content that neither a
// repository worktree nor a setup step put there. What the setup steps left in
// the bundle does not block Remove. With Force, repository worktrees, branches
// and baseline refs are removed before the bundle folder; if the bundle folder
// cannot be removed (for example an unreadable folder or file remains), the error names
// the remaining path and the folder stays.
func (m Manager) Remove(ctx context.Context, projectDir, key string, opts RemoveOptions) error {
	root, err := m.root()
	if err != nil {
		return err
	}
	if err := validateKey(key); err != nil {
		return err
	}
	if projectDir == "" {
		return errors.New("worktree: project directory is required")
	}
	layout, top, _, err := classify(ctx, projectDir)
	if err != nil {
		return err
	}
	if layout.Kind == ProjectRepositoryBundle {
		return m.removeBundle(ctx, root, projectDir, key, layout, opts)
	}
	common, err := checkpoint.CommonGitDir(ctx, top)
	if err != nil {
		return err
	}
	unlock := checkpoint.LockRepo(common)
	defer unlock()
	return m.removeRepo(ctx, top, root, key, "", opts)
}

func (m Manager) removeRepo(ctx context.Context, top, root, key, repoName string, opts RemoveOptions) error {
	branch := branchPrefix + key
	entries, err := listWorktrees(ctx, top)
	if err != nil {
		return err
	}

	var managed *worktreeEntry
	project := ""
	for i := range entries {
		projectName, entryKey, entryRepo, ok := parseManagedLayout(root, entries[i])
		if ok && entryRepo == repoName && entryKey == key {
			managed = &entries[i]
			project = projectName
			break
		}
	}

	if managed != nil {
		if managed.Prunable || !pathIsDir(managed.Path) {
			if err := pruneWorktrees(ctx, top); err != nil {
				return err
			}
		} else {
			var excludes []string
			if repoName != "" {
				excludes = bundleExcludesForRepo(ctx, repoName, managed.Path)
			}
			if !opts.Force {
				dirty, err := worktreeDirty(ctx, managed.Path, excludes)
				if err != nil {
					return err
				}
				if dirty {
					return fmt.Errorf("%w: %s", ErrDirtyWorktree, managed.Path)
				}
			}
			args := []string{"worktree", "remove"}
			if opts.Force || (repoName != "" && len(excludes) > 0) {
				args = append(args, "--force")
			}
			args = append(args, managed.Path)
			_, stderr, code, err := checkpoint.RunGit(ctx, top, nil, nil, args...)
			if err != nil {
				return err
			}
			if code != 0 {
				msg := strings.TrimSpace(string(stderr))
				if !opts.Force && strings.Contains(msg, "--force") {
					return fmt.Errorf("%w: %s: %s", ErrDirtyWorktree, managed.Path, msg)
				}
				// Git has dropped the worktree when it reports a file it could
				// not delete. Git for Windows cannot delete one called nul, so
				// finish the folder here.
				if !strings.Contains(msg, "failed to delete") || os.RemoveAll(managed.Path) != nil {
					return fmt.Errorf("remove worktree %s: %s", managed.Path, msg)
				}
			}
		}
	}

	if managed != nil {
		projectDir := filepath.Join(root, project)
		pruneEmptyProjectDirs(root, projectDir)
	}

	if !opts.DeleteBranch {
		if opts.ResetBranchToBaseline {
			return m.resetBranchToBaseline(ctx, top, root, key, repoName)
		}
		return nil
	}

	entries, err = listWorktrees(ctx, top)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Branch == branch {
			if e.Prunable || !pathIsDir(e.Path) {
				if err := pruneWorktrees(ctx, top); err != nil {
					return err
				}
				if err := m.removeBranch(ctx, top, branch); err != nil {
					return err
				}
				return deleteBaseline(ctx, top, key)
			}
			return fmt.Errorf("%w: %s", ErrBranchInUse, branch)
		}
	}
	if err := m.removeBranch(ctx, top, branch); err != nil {
		return err
	}
	return deleteBaseline(ctx, top, key)
}

func (m Manager) removeBranch(ctx context.Context, top, branch string) error {
	entries, err := listWorktrees(ctx, top)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Branch == branch && pathIsDir(e.Path) {
			return fmt.Errorf("%w: %s", ErrBranchInUse, branch)
		}
	}
	ref := "refs/heads/" + branch
	_, _, code, err := checkpoint.RunGit(ctx, top, nil, nil, "rev-parse", "--verify", "-q", ref+"^{commit}")
	if err != nil {
		return err
	}
	if code != 0 {
		return nil
	}
	_, stderr, code, err := checkpoint.RunGit(ctx, top, nil, nil, "update-ref", "-d", ref)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("delete branch %s: %s", branch, strings.TrimSpace(string(stderr)))
	}
	return nil
}

func (m Manager) root() (string, error) {
	if strings.TrimSpace(m.Root) == "" {
		return "", errors.New("worktree: manager root is required")
	}
	abs, err := filepath.Abs(m.Root)
	if err != nil {
		return "", fmt.Errorf("resolve worktree root: %w", err)
	}
	return filepath.Clean(abs), nil
}

func worktreeResult(root, prefix, branch string, created, recreated bool) Worktree {
	workDir := root
	if prefix != "" {
		workDir = filepath.Join(root, filepath.FromSlash(prefix))
	}
	return Worktree{Root: root, WorkDir: workDir, Branch: branch, Created: created, Recreated: recreated}
}

func runWorktreeAdd(ctx context.Context, top, target, branch, startPoint string) error {
	args := []string{"worktree", "add"}
	if startPoint == "" {
		args = append(args, target, branch)
	} else {
		args = append(args, "-b", branch, target, startPoint)
	}
	_, stderr, code, err := checkpoint.RunGit(ctx, top, nil, nil, args...)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("add worktree %s: %s", target, strings.TrimSpace(string(stderr)))
	}
	return nil
}

func setBranchRef(ctx context.Context, top, branch, sha string) error {
	_, stderr, code, err := checkpoint.RunGit(ctx, top, nil, nil, "update-ref", "refs/heads/"+branch, sha)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("reset branch %s: %s", branch, strings.TrimSpace(string(stderr)))
	}
	return nil
}

func pruneWorktrees(ctx context.Context, top string) error {
	_, stderr, code, err := checkpoint.RunGit(ctx, top, nil, nil, "worktree", "prune", "--expire=now")
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("prune worktrees: %s", strings.TrimSpace(string(stderr)))
	}
	return nil
}

func worktreeDirty(ctx context.Context, dir string, excludes []string) (bool, error) {
	out, stderr, code, err := checkpoint.RunGit(ctx, dir, nil, nil,
		"status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=none")
	if err != nil {
		return false, err
	}
	if code != 0 {
		return false, fmt.Errorf("git status in %s failed: %s", dir, strings.TrimSpace(string(stderr)))
	}
	if len(out) == 0 {
		return false, nil
	}
	if len(excludes) == 0 {
		for _, token := range strings.Split(string(out), "\x00") {
			if token != "" && !(hostIsWindows && isNulStatusEntry(token)) {
				return true, nil
			}
		}
		return false, nil
	}
	for _, token := range strings.Split(string(out), "\x00") {
		if token == "" || (hostIsWindows && isNulStatusEntry(token)) {
			continue
		}
		entryPath := token
		if len(token) >= 3 && token[2] == ' ' {
			entryPath = token[3:]
		}
		if !excludedWorktreePath(entryPath, excludes) {
			return true, nil
		}
	}
	return false, nil
}

func excludedWorktreePath(p string, excludes []string) bool {
	p = strings.TrimSuffix(filepath.ToSlash(p), "/")
	for _, ex := range excludes {
		ex = strings.TrimSuffix(filepath.ToSlash(ex), "/")
		if ex == "" {
			continue
		}
		if p == ex || strings.HasPrefix(p, ex+"/") || strings.HasPrefix(ex, p+"/") {
			return true
		}
	}
	return false
}

type worktreeEntry struct {
	Path     string
	Branch   string
	Prunable bool
}

func listWorktrees(ctx context.Context, top string) ([]worktreeEntry, error) {
	out, err := checkpoint.GitOutput(ctx, top, nil, nil, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, fmt.Errorf("list worktrees: %w", err)
	}
	entries := parseWorktreeList(string(out))
	for i := range entries {
		p := nativePath(entries[i].Path)
		if !filepath.IsAbs(p) {
			if abs, err := filepath.Abs(filepath.Join(top, p)); err == nil {
				p = abs
			}
		}
		entries[i].Path = p
	}
	return entries, nil
}

func parseWorktreeList(text string) []worktreeEntry {
	var entries []worktreeEntry
	var cur *worktreeEntry
	flush := func() {
		if cur != nil {
			entries = append(entries, *cur)
			cur = nil
		}
	}
	for _, token := range strings.Split(text, "\x00") {
		if token == "" {
			flush()
			continue
		}
		switch {
		case strings.HasPrefix(token, "worktree "):
			flush()
			cur = &worktreeEntry{Path: strings.TrimPrefix(token, "worktree ")}
		case cur == nil:
		case strings.HasPrefix(token, "branch "):
			ref := strings.TrimPrefix(token, "branch ")
			if strings.HasPrefix(ref, "refs/heads/") {
				cur.Branch = strings.TrimPrefix(ref, "refs/heads/")
			} else {
				cur.Branch = ref
			}
		case token == "prunable" || strings.HasPrefix(token, "prunable "):
			cur.Prunable = true
		}
	}
	flush()
	return entries
}

func validateProject(project string) error {
	if project == "" || project == "." || project == ".." ||
		strings.Contains(project, "..") ||
		strings.ContainsAny(project, "/\\") ||
		strings.ContainsAny(project, `:*?"<>|`) ||
		strings.HasSuffix(project, ".") || strings.HasSuffix(project, " ") {
		return fmt.Errorf("%w: %q", ErrInvalidProject, project)
	}
	for _, r := range project {
		if r == 0 || r == 0x7f || unicode.IsControl(r) {
			return fmt.Errorf("%w: %q", ErrInvalidProject, project)
		}
	}
	if project[0] == ' ' {
		return fmt.Errorf("%w: %q", ErrInvalidProject, project)
	}
	return nil
}

func validateKey(key string) error {
	if key == "" || key == "." ||
		strings.Contains(key, "..") ||
		strings.ContainsAny(key, "/\\") ||
		strings.HasPrefix(key, ".") ||
		strings.HasSuffix(key, ".") ||
		strings.HasSuffix(key, ".lock") ||
		strings.Contains(key, "@{") {
		return fmt.Errorf("%w: %q", ErrInvalidKey, key)
	}
	for _, r := range key {
		if r == 0 || r == 0x7f || unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("%w: %q", ErrInvalidKey, key)
		}
		switch r {
		case '~', '^', ':', '?', '*', '[', '\\':
			return fmt.Errorf("%w: %q", ErrInvalidKey, key)
		}
	}
	return nil
}

func pathIsDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func nativePath(p string) string {
	return filepath.Clean(filepath.FromSlash(p))
}

// hostIsWindows is a variable so Linux tests can check Windows-only rules.
var hostIsWindows = runtime.GOOS == "windows"

func samePath(a, b string) bool {
	ca := evalWithMissing(a)
	cb := evalWithMissing(b)
	if ca == cb {
		return true
	}
	if runtime.GOOS == "windows" && strings.EqualFold(ca, cb) {
		return true
	}
	ai, aerr := os.Stat(ca)
	bi, berr := os.Stat(cb)
	if aerr == nil && berr == nil {
		return os.SameFile(ai, bi)
	}
	return false
}

// evalWithMissing resolves symlinks (and Windows short names) in the longest
// existing ancestor and reattaches the missing tail.
func evalWithMissing(p string) string {
	p = nativePath(p)
	var tail []string
	cur := p
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func relativeUnder(root, p string) (string, bool) {
	rel, err := filepath.Rel(evalWithMissing(root), evalWithMissing(p))
	if err != nil {
		return "", false
	}
	if rel == "." || rel == ".." || filepath.IsAbs(rel) ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}
