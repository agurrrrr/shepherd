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

// ManagerForProject returns the manager for a project folder. Its root sits
// beside the project folder when the parent is writable
// (<parent>/<project>.worktrees, docs/parallel-worktrees.md); otherwise it
// falls back to fallbackRoot. The root is never inside the project.
func ManagerForProject(projectDir, fallbackRoot string) Manager {
	clean := filepath.Clean(projectDir)
	parent, base := filepath.Dir(clean), filepath.Base(clean)
	if parent != "" && parent != clean {
		candidate := filepath.Join(parent, base+".worktrees")
		if err := os.MkdirAll(candidate, 0o755); err == nil {
			return Manager{Root: candidate}
		}
	}
	return Manager{Root: fallbackRoot}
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

// Branches returns the keys of the repository's shepherd/ branches.
func (m Manager) Branches(ctx context.Context, projectDir string) ([]string, error) {
	if projectDir == "" {
		return nil, errors.New("worktree: project directory is required")
	}
	top, _, err := checkpoint.Probe(ctx, projectDir)
	if err != nil {
		return nil, err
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
// changes both count.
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
	top, prefix, err := checkpoint.Probe(ctx, projectDir)
	if err != nil {
		return false, err
	}
	common, err := checkpoint.CommonGitDir(ctx, top)
	if err != nil {
		return false, err
	}
	unlock := checkpoint.LockRepo(common)
	defer unlock()

	entries, err := listWorktrees(ctx, top)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if e.Prunable || !pathIsDir(e.Path) {
			continue
		}
		_, entryKey, ok := managedLayout(root, e)
		if !ok || entryKey != key {
			continue
		}
		workDir := e.Path
		if prefix != "" {
			workDir = filepath.Join(workDir, filepath.FromSlash(prefix))
		}
		dirty, err := worktreeDirty(ctx, workDir, setupExcludes(ctx, workDir))
		if err != nil {
			return false, err
		}
		if dirty {
			return true, nil
		}
		break
	}

	branch := branchPrefix + key
	branchTree, branchExists, err := treeOf(ctx, top, "refs/heads/"+branch)
	if err != nil {
		return false, err
	}
	if !branchExists {
		return false, nil
	}
	if baseSHA, ok := checkpoint.ResolveRef(ctx, top, baselineRef(key)); ok {
		baseTree, ok, err := treeOf(ctx, top, baseSHA)
		if err != nil {
			return false, err
		}
		if !ok {
			return true, nil
		}
		return branchTree != baseTree, nil
	}
	headTree, headExists, err := treeOf(ctx, top, "HEAD")
	if err != nil {
		return false, err
	}
	if !headExists {
		return true, nil
	}
	return branchTree != headTree, nil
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

func (m Manager) resetBranchToBaseline(ctx context.Context, top, root, key string) error {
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
			if _, entryKey, ok := managedLayout(root, e); !ok || entryKey != key {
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
