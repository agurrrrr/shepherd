package worktree

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/agurrrrr/shepherd/internal/checkpoint"
)

// ManagerForProject returns the manager for a project folder's existing
// worktrees. Its root sits beside the project folder
// (<parent>/<project>.worktrees, docs/parallel-worktrees.md) when that folder
// exists; otherwise it is fallbackRoot. It never creates the root folder, so
// read, cleanup and removal paths treat a missing root as empty. Use
// ManagerForNewWorktree before adding a worktree.
func ManagerForProject(projectDir, fallbackRoot string) Manager {
	if candidate, ok := besideProjectRoot(projectDir); ok {
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			return Manager{Root: candidate}
		}
	}
	return Manager{Root: fallbackRoot}
}

// ManagerForNewWorktree returns the manager to add a missing worktree with.
// Its root sits beside the project folder when that folder already exists or
// can be created, and is fallbackRoot otherwise (for example when the parent
// is not writable). The root is never inside the project.
func ManagerForNewWorktree(projectDir, fallbackRoot string) Manager {
	if candidate, ok := besideProjectRoot(projectDir); ok {
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			return Manager{Root: candidate}
		}
		if err := os.MkdirAll(candidate, 0o755); err == nil {
			return Manager{Root: candidate}
		}
	}
	return Manager{Root: fallbackRoot}
}

func besideProjectRoot(projectDir string) (string, bool) {
	clean := filepath.Clean(projectDir)
	parent, base := filepath.Dir(clean), filepath.Base(clean)
	if parent == "" || parent == clean {
		return "", false
	}
	return filepath.Join(parent, base+".worktrees"), true
}

// PruneEmptyRoot removes <Root>/<project> and Root itself when they are empty
// directories. A non-empty folder, a symlink or a file is left untouched.
func (m Manager) PruneEmptyRoot(project string) {
	root, err := m.root()
	if err != nil || validateProject(project) != nil {
		return
	}
	pruneEmptyProjectDirs(root, filepath.Join(root, project))
}

func pruneEmptyProjectDirs(root, projectDir string) {
	if _, ok := relativeUnder(root, projectDir); !ok {
		return
	}
	if !removeDirIfEmpty(projectDir) {
		return
	}
	removeDirIfEmpty(root)
}

func removeDirIfEmpty(dir string) bool {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) > 0 {
		return false
	}
	return os.Remove(dir) == nil
}

// ProjectRoot returns the directory holding project's managed worktrees below
// Root (<Root>/<Project>).
func (m Manager) ProjectRoot(project string) (string, error) {
	root, err := m.root()
	if err != nil {
		return "", err
	}
	if err := validateProject(project); err != nil {
		return "", err
	}
	return filepath.Join(root, project), nil
}

// Branches returns the keys of the repository's shepherd/ branches. For a
// repository bundle it returns the sorted union of the keys found in its
// repositories.
func (m Manager) Branches(ctx context.Context, projectDir string) ([]string, error) {
	if projectDir == "" {
		return nil, errors.New("worktree: project directory is required")
	}
	layout, top, _, err := classify(ctx, projectDir)
	if err != nil {
		return nil, err
	}
	if layout.Kind == ProjectRepositoryBundle {
		return m.branchesBundle(ctx, projectDir, layout)
	}
	common, err := checkpoint.CommonGitDir(ctx, top)
	if err != nil {
		return nil, err
	}
	unlock := checkpoint.LockRepo(common)
	defer unlock()
	return shepherdBranches(ctx, top)
}

func shepherdBranches(ctx context.Context, top string) ([]string, error) {
	out, err := checkpoint.GitOutput(ctx, top, nil, nil,
		"for-each-ref", "--format=%(refname)", "refs/heads/"+branchPrefix)
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, line := range strings.Split(string(out), "\n") {
		ref := strings.TrimSpace(line)
		if !strings.HasPrefix(ref, "refs/heads/"+branchPrefix) {
			continue
		}
		key := strings.TrimPrefix(ref, "refs/heads/"+branchPrefix)
		if validateKey(key) != nil {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys, nil
}

// HasUnmergedChanges reports whether key's worktree or shepherd/ branch holds
// work that is not recorded in its baseline (or, without a baseline, not in the
// project's HEAD). It is meant for orphan cleanup, where no thread merge state
// exists: uncommitted or untracked worktree changes and committed branch
// changes both count. For a repository bundle any repository with unmerged
// work makes it true.
func (m Manager) HasUnmergedChanges(ctx context.Context, projectDir, key string) (bool, error) {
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
		return m.hasUnmergedBundle(ctx, projectDir, layout, key)
	}
	common, err := checkpoint.CommonGitDir(ctx, top)
	if err != nil {
		return false, err
	}
	unlock := checkpoint.LockRepo(common)
	defer unlock()
	return repoHasUnmergedChanges(ctx, top, root, prefix, key, "")
}

func treeOf(ctx context.Context, top, rev string) (string, bool, error) {
	out, _, code, err := checkpoint.RunGit(ctx, top, nil, nil,
		"rev-parse", "--verify", "-q", rev+"^{tree}")
	if err != nil {
		return "", false, err
	}
	if code != 0 {
		return "", false, nil
	}
	return strings.TrimSpace(string(out)), true, nil
}

func (m Manager) resetBranchToBaseline(ctx context.Context, top, root, key, repoName string) error {
	baseline, ok := checkpoint.ResolveRef(ctx, top, baselineRef(key))
	if !ok {
		return nil
	}
	branch := branchPrefix + key
	ref := "refs/heads/" + branch
	_, exists, err := treeOf(ctx, top, ref)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	entries, err := listWorktrees(ctx, top)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Branch == branch && pathIsDir(e.Path) {
			if _, entryKey, entryRepo, ok := parseManagedLayout(root, e); !ok || entryKey != key || entryRepo != repoName {
				return nil
			}
		}
	}
	_, stderr, code, err := checkpoint.RunGit(ctx, top, nil, nil, "update-ref", ref, baseline)
	if err != nil {
		return err
	}
	if code != 0 {
		return errors.New("reset branch " + branch + ": " + strings.TrimSpace(string(stderr)))
	}
	return nil
}
