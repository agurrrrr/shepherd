package worktree

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/agurrrrr/shepherd/internal/checkpoint"
)

type bundleRepo struct {
	Name   string
	Dir    string
	Top    string
	Common string
}

func openBundle(ctx context.Context, projectDir string, layout ProjectLayout) ([]bundleRepo, func(), error) {
	repos := make([]bundleRepo, 0, len(layout.Repositories))
	for _, name := range layout.Repositories {
		dir := filepath.Join(projectDir, name)
		top, _, err := checkpoint.Probe(ctx, dir)
		if err != nil {
			return nil, nil, fmt.Errorf("repository %s: %w", name, err)
		}
		common, err := checkpoint.CommonGitDir(ctx, top)
		if err != nil {
			return nil, nil, fmt.Errorf("repository %s: %w", name, err)
		}
		repos = append(repos, bundleRepo{Name: name, Dir: dir, Top: top, Common: common})
	}
	var unlockers []func()
	seen := make(map[string]bool)
	for _, r := range repos {
		if seen[r.Common] {
			continue
		}
		seen[r.Common] = true
		unlockers = append(unlockers, checkpoint.LockRepo(r.Common))
	}
	unlock := func() {
		for i := len(unlockers) - 1; i >= 0; i-- {
			unlockers[i]()
		}
	}
	return repos, unlock, nil
}

func (m Manager) ensureBundle(ctx context.Context, root string, spec Spec, layout ProjectLayout) (Worktree, error) {
	repos, unlock, err := openBundle(ctx, spec.ProjectDir, layout)
	if err != nil {
		return Worktree{}, err
	}
	defer unlock()

	target := filepath.Join(root, spec.Project, spec.Key)
	branch := branchPrefix + spec.Key
	created := false
	recreated := false
	for _, repo := range repos {
		repoCreated, repoRecreated, err := ensureRepoWorktree(ctx, repo.Top, filepath.Join(target, repo.Name),
			branch, spec.Key, "", repo.Dir,
			fmt.Sprintf("shepherd worktree start point for %s", spec.Key))
		if err != nil {
			return Worktree{}, fmt.Errorf("repository %s: %w", repo.Name, err)
		}
		if repoCreated {
			created = true
		}
		if repoRecreated {
			recreated = true
		}
	}
	return worktreeResult(target, "", branch, created, recreated), nil
}

func (m Manager) findBundle(ctx context.Context, root, projectDir string, layout ProjectLayout, key string) (Worktree, error) {
	repos, unlock, err := openBundle(ctx, projectDir, layout)
	if err != nil {
		return Worktree{}, err
	}
	defer unlock()

	branch := branchPrefix + key
	project := ""
	bundleRoot := ""
	for _, repo := range repos {
		entries, err := listWorktrees(ctx, repo.Top)
		if err != nil {
			return Worktree{}, fmt.Errorf("repository %s: %w", repo.Name, err)
		}
		var entry *worktreeEntry
		for i := range entries {
			projectName, entryKey, entryRepo, ok := parseManagedLayout(root, entries[i])
			if !ok || entryRepo != repo.Name || entryKey != key {
				continue
			}
			entry = &entries[i]
			project = projectName
			break
		}
		if entry == nil {
			return Worktree{}, fmt.Errorf("%w: %s", ErrWorktreeNotFound, key)
		}
		if entry.Prunable || !pathIsDir(entry.Path) {
			return Worktree{}, fmt.Errorf("%w: %s", ErrWorktreeNotFound, entry.Path)
		}
		rootForRepo := filepath.Join(root, project, key)
		if bundleRoot == "" {
			bundleRoot = rootForRepo
		}
		if !samePath(bundleRoot, rootForRepo) || !samePath(entry.Path, filepath.Join(bundleRoot, repo.Name)) {
			return Worktree{}, fmt.Errorf("%w: %s", ErrWorktreeNotFound, key)
		}
	}
	return worktreeResult(bundleRoot, "", branch, false, false), nil
}

func (m Manager) listBundle(ctx context.Context, root, projectDir string, layout ProjectLayout) ([]Worktree, error) {
	repos, unlock, err := openBundle(ctx, projectDir, layout)
	if err != nil {
		return nil, err
	}
	defer unlock()

	type groupKey struct {
		project string
		key     string
	}
	groups := make(map[groupKey]map[string]string)
	for _, repo := range repos {
		entries, err := listWorktrees(ctx, repo.Top)
		if err != nil {
			return nil, fmt.Errorf("repository %s: %w", repo.Name, err)
		}
		for _, e := range entries {
			if e.Prunable || !pathIsDir(e.Path) {
				continue
			}
			project, key, entryRepo, ok := parseManagedLayout(root, e)
			if !ok || entryRepo != repo.Name {
				continue
			}
			gk := groupKey{project: project, key: key}
			if groups[gk] == nil {
				groups[gk] = make(map[string]string)
			}
			groups[gk][entryRepo] = e.Path
		}
	}
	var result []Worktree
	for gk, byRepo := range groups {
		if len(byRepo) != len(layout.Repositories) {
			continue
		}
		bundleRoot := filepath.Join(root, gk.project, gk.key)
		complete := true
		for _, name := range layout.Repositories {
			p, ok := byRepo[name]
			if !ok || !samePath(p, filepath.Join(bundleRoot, name)) {
				complete = false
				break
			}
		}
		if !complete {
			continue
		}
		result = append(result, worktreeResult(bundleRoot, "", branchPrefix+gk.key, false, false))
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Root < result[j].Root
	})
	return result, nil
}

func (m Manager) dirtyBundle(ctx context.Context, root, projectDir string, layout ProjectLayout, key string) (bool, error) {
	repos, unlock, err := openBundle(ctx, projectDir, layout)
	if err != nil {
		return false, err
	}
	defer unlock()

	branch := branchPrefix + key
	for _, repo := range repos {
		entries, err := listWorktrees(ctx, repo.Top)
		if err != nil {
			return false, fmt.Errorf("repository %s: %w", repo.Name, err)
		}
		for _, e := range entries {
			if e.Branch != branch {
				continue
			}
			_, entryKey, entryRepo, ok := parseManagedLayout(root, e)
			if !ok || entryRepo != repo.Name || entryKey != key {
				continue
			}
			if e.Prunable || !pathIsDir(e.Path) {
				break
			}
			dirty, err := worktreeDirty(ctx, e.Path, bundleExcludesForRepo(ctx, repo.Name, e.Path))
			if err != nil {
				return false, fmt.Errorf("repository %s: %w", repo.Name, err)
			}
			if dirty {
				return true, nil
			}
			break
		}
	}
	return false, nil
}

func (m Manager) branchesBundle(ctx context.Context, projectDir string, layout ProjectLayout) ([]string, error) {
	repos, unlock, err := openBundle(ctx, projectDir, layout)
	if err != nil {
		return nil, err
	}
	defer unlock()

	seen := make(map[string]bool)
	for _, repo := range repos {
		keys, err := shepherdBranches(ctx, repo.Top)
		if err != nil {
			return nil, fmt.Errorf("repository %s: %w", repo.Name, err)
		}
		for _, key := range keys {
			seen[key] = true
		}
	}
	keys := make([]string, 0, len(seen))
	for key := range seen {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys, nil
}

func (m Manager) removeBundle(ctx context.Context, root, projectDir, key string, layout ProjectLayout, opts RemoveOptions) error {
	repos, unlock, err := openBundle(ctx, projectDir, layout)
	if err != nil {
		return err
	}
	defer unlock()

	branch := branchPrefix + key
	type repoState struct {
		repo    bundleRepo
		entries []worktreeEntry
		managed *worktreeEntry
	}
	states := make([]*repoState, 0, len(repos))
	bundleRootSet := make(map[string]bool)
	for _, repo := range repos {
		entries, err := listWorktrees(ctx, repo.Top)
		if err != nil {
			return fmt.Errorf("repository %s: %w", repo.Name, err)
		}
		st := &repoState{repo: repo, entries: entries}
		for i := range entries {
			_, entryKey, entryRepo, ok := parseManagedLayout(root, entries[i])
			if !ok || entryRepo != repo.Name || entryKey != key {
				continue
			}
			st.managed = &entries[i]
			bundleRootSet[filepath.Dir(entries[i].Path)] = true
			break
		}
		states = append(states, st)
	}

	if !opts.Force {
		for _, st := range states {
			if st.managed == nil || st.managed.Prunable || !pathIsDir(st.managed.Path) {
				continue
			}
			dirty, err := worktreeDirty(ctx, st.managed.Path, bundleExcludesForRepo(ctx, st.repo.Name, st.managed.Path))
			if err != nil {
				return fmt.Errorf("repository %s: %w", st.repo.Name, err)
			}
			if dirty {
				return fmt.Errorf("repository %s: %w: %s", st.repo.Name, ErrDirtyWorktree, st.managed.Path)
			}
		}
	}
	if opts.DeleteBranch {
		for _, st := range states {
			for _, e := range st.entries {
				if e.Branch != branch {
					continue
				}
				if st.managed != nil && samePath(e.Path, st.managed.Path) {
					continue
				}
				if pathIsDir(e.Path) {
					return fmt.Errorf("repository %s: %w: %s", st.repo.Name, ErrBranchInUse, branch)
				}
			}
		}
	}
	if !opts.Force {
		managedPaths := make(map[string]bool)
		for _, st := range states {
			if st.managed != nil && !st.managed.Prunable && pathIsDir(st.managed.Path) {
				managedPaths[evalWithMissing(st.managed.Path)] = true
			}
		}
		roots := make([]string, 0, len(bundleRootSet))
		for br := range bundleRootSet {
			roots = append(roots, br)
		}
		sort.Strings(roots)
		for _, br := range roots {
			if err := checkBundleLeftovers(layout, br, managedPaths); err != nil {
				return err
			}
		}
	}

	for _, st := range states {
		if err := m.removeRepo(ctx, st.repo.Top, root, key, st.repo.Name, opts); err != nil {
			return fmt.Errorf("repository %s: %w", st.repo.Name, err)
		}
	}

	roots := make([]string, 0, len(bundleRootSet))
	for br := range bundleRootSet {
		roots = append(roots, br)
	}
	sort.Strings(roots)
	for _, br := range roots {
		if _, ok := relativeUnder(root, br); !ok {
			continue
		}
		if err := os.RemoveAll(br); err != nil {
			return fmt.Errorf("remove bundle folder %s: %w", br, err)
		}
		pruneEmptyProjectDirs(root, filepath.Dir(br))
	}
	return nil
}

func pathHasContent(p string) bool {
	info, err := os.Lstat(p)
	if err != nil {
		return false
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return true
	}
	f, err := os.Open(p)
	if err != nil {
		return true
	}
	defer f.Close()
	entries, err := f.ReadDir(1)
	if len(entries) > 0 {
		return true
	}
	return err != nil && !errors.Is(err, io.EOF)
}

func repoHasUnmergedChanges(ctx context.Context, top, root, prefix, key, repoName string) (bool, error) {
	entries, err := listWorktrees(ctx, top)
	if err != nil {
		return false, err
	}
	branch := branchPrefix + key
	for _, e := range entries {
		if e.Prunable || !pathIsDir(e.Path) {
			continue
		}
		if e.Branch != branch {
			continue
		}
		_, entryKey, entryRepo, ok := parseManagedLayout(root, e)
		if !ok || entryKey != key || entryRepo != repoName {
			continue
		}
		workDir := e.Path
		if prefix != "" {
			workDir = filepath.Join(workDir, filepath.FromSlash(prefix))
		}
		excludes := setupExcludes(ctx, workDir)
		if repoName != "" {
			excludes = bundleExcludesForRepo(ctx, repoName, workDir)
		}
		dirty, err := worktreeDirty(ctx, workDir, excludes)
		if err != nil {
			return false, err
		}
		if dirty {
			return true, nil
		}
		break
	}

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

func (m Manager) hasUnmergedBundle(ctx context.Context, projectDir string, layout ProjectLayout, key string) (bool, error) {
	repos, unlock, err := openBundle(ctx, projectDir, layout)
	if err != nil {
		return false, err
	}
	defer unlock()
	root, err := m.root()
	if err != nil {
		return false, err
	}
	for _, repo := range repos {
		unmerged, err := repoHasUnmergedChanges(ctx, repo.Top, root, "", key, repo.Name)
		if err != nil {
			return false, fmt.Errorf("repository %s: %w", repo.Name, err)
		}
		if unmerged {
			return true, nil
		}
	}
	return false, nil
}
