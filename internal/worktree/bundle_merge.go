package worktree

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/agurrrrr/shepherd/internal/checkpoint"
)

// RepositoryResult holds one repository's snapshots in a bundle Merge or Sync.
type RepositoryResult struct {
	Name string
	// Pre is the destination snapshot of this repository before the
	// operation (the project repository for Merge, the bundle worktree
	// repository for Sync). It is empty for a repository added by Sync.
	Pre string
	// Post is the destination snapshot after changes were applied to this
	// repository. It is empty when nothing was applied (UpToDate, Conflict or
	// DryRun, and for a repository added by Sync).
	Post string
}

type bundleWorktree struct {
	Repo    bundleRepo
	WorkDir string
}

type bundleSyncRepo struct {
	Repo    bundleRepo
	WorkDir string
	// New is a repository that appeared in the project folder after the
	// bundle was created; it has no worktree or branch yet.
	New bool
}

type bundlePlan struct {
	RepoName    string
	Top         string
	Dir         string
	ResultIdx   int
	Pre         string
	Source      string
	Patch       []byte
	Files       []FileChange
	Excludes    []string
	PostMessage string
}

type bundleApplyError struct {
	Repo       string
	Applied    []string
	NotApplied []string
	Err        error
}

func (e *bundleApplyError) Error() string {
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

func (e *bundleApplyError) Unwrap() error { return e.Err }

// bundleRepoExcludes supplies the bundle preparation excludes for one
// repository (#60): setup paths inside the repository become repo-relative
// paths and baseline-tree paths are filtered out.
func bundleRepoExcludes(ctx context.Context, repo bundleRepo, workDir string) []string {
	return bundleExcludesForRepo(ctx, repo.Name, workDir)
}

func bundleProjectLayout(ctx context.Context, projectDir string) (ProjectLayout, bool) {
	if projectDir == "" {
		return ProjectLayout{}, false
	}
	layout, err := Classify(ctx, projectDir)
	if err != nil || layout.Kind != ProjectRepositoryBundle {
		return ProjectLayout{}, false
	}
	return layout, true
}

func findBundleEntries(ctx context.Context, root, key string, repos []bundleRepo) (string, map[string]worktreeEntry, error) {
	branch := branchPrefix + key
	project := ""
	entries := make(map[string]worktreeEntry, len(repos))
	for _, repo := range repos {
		list, err := listWorktrees(ctx, repo.Top)
		if err != nil {
			return "", nil, fmt.Errorf("repository %s: %w", repo.Name, err)
		}
		for _, e := range list {
			if e.Branch != branch {
				continue
			}
			p, entryKey, entryRepo, ok := parseManagedLayout(root, e)
			if !ok || entryKey != key || entryRepo != repo.Name {
				continue
			}
			if project != "" && project != p {
				return "", nil, fmt.Errorf("%w: %s", ErrWorktreeNotFound, key)
			}
			project = p
			entries[repo.Name] = e
			break
		}
	}
	return project, entries, nil
}

func (m Manager) openBundleForMerge(ctx context.Context, projectDir string, layout ProjectLayout, key string) (string, []bundleWorktree, func(), error) {
	root, err := m.root()
	if err != nil {
		return "", nil, nil, err
	}
	if err := validateKey(key); err != nil {
		return "", nil, nil, err
	}
	rawRepos, unlock, err := openBundle(ctx, projectDir, layout)
	if err != nil {
		return "", nil, nil, err
	}
	ok := false
	defer func() {
		if !ok {
			unlock()
		}
	}()

	project, entries, err := findBundleEntries(ctx, root, key, rawRepos)
	if err != nil {
		return "", nil, nil, err
	}
	if project == "" {
		return "", nil, nil, fmt.Errorf("%w: %s", ErrWorktreeNotFound, key)
	}
	bundleRoot := filepath.Join(root, project, key)
	worktrees := make([]bundleWorktree, 0, len(rawRepos))
	for _, repo := range rawRepos {
		e, found := entries[repo.Name]
		if !found || e.Prunable || !pathIsDir(e.Path) || !samePath(e.Path, filepath.Join(bundleRoot, repo.Name)) {
			if found && (e.Prunable || !pathIsDir(e.Path)) {
				return "", nil, nil, fmt.Errorf("%w: %s", ErrWorktreeNotFound, e.Path)
			}
			return "", nil, nil, fmt.Errorf("%w: %s", ErrWorktreeNotFound, key)
		}
		worktrees = append(worktrees, bundleWorktree{Repo: repo, WorkDir: e.Path})
	}
	ok = true
	return bundleRoot, worktrees, unlock, nil
}

func (m Manager) openBundleForSync(ctx context.Context, projectDir string, layout ProjectLayout, key string) (string, []bundleSyncRepo, func(), error) {
	root, err := m.root()
	if err != nil {
		return "", nil, nil, err
	}
	if err := validateKey(key); err != nil {
		return "", nil, nil, err
	}
	rawRepos, unlock, err := openBundle(ctx, projectDir, layout)
	if err != nil {
		return "", nil, nil, err
	}
	ok := false
	defer func() {
		if !ok {
			unlock()
		}
	}()

	project, entries, err := findBundleEntries(ctx, root, key, rawRepos)
	if err != nil {
		return "", nil, nil, err
	}
	if project == "" {
		return "", nil, nil, fmt.Errorf("%w: %s", ErrWorktreeNotFound, key)
	}
	bundleRoot := filepath.Join(root, project, key)
	branch := branchPrefix + key
	repos := make([]bundleSyncRepo, 0, len(rawRepos))
	for _, repo := range rawRepos {
		expected := filepath.Join(bundleRoot, repo.Name)
		e, found := entries[repo.Name]
		if found && !e.Prunable && pathIsDir(e.Path) {
			if !samePath(e.Path, expected) {
				return "", nil, nil, fmt.Errorf("%w: %s", ErrWorktreeNotFound, e.Path)
			}
			repos = append(repos, bundleSyncRepo{Repo: repo, WorkDir: e.Path})
			continue
		}
		_, branchExists, err := treeOf(ctx, repo.Top, "refs/heads/"+branch)
		if err != nil {
			return "", nil, nil, fmt.Errorf("repository %s: %w", repo.Name, err)
		}
		if found {
			return "", nil, nil, fmt.Errorf("%w: %s", ErrWorktreeNotFound, e.Path)
		}
		if branchExists {
			return "", nil, nil, fmt.Errorf("%w: %s", ErrWorktreeNotFound, key)
		}
		repos = append(repos, bundleSyncRepo{Repo: repo, New: true})
	}
	ok = true
	return bundleRoot, repos, unlock, nil
}

func prefixPaths(paths []string, repo string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		out = append(out, repo+"/"+p)
	}
	return out
}

func prefixFileChanges(files []FileChange, repo string) []FileChange {
	out := make([]FileChange, len(files))
	for i, c := range files {
		c.Path = repo + "/" + c.Path
		if c.OldPath != "" {
			c.OldPath = repo + "/" + c.OldPath
		}
		out[i] = c
	}
	return out
}

func planNames(plans []bundlePlan) []string {
	names := make([]string, len(plans))
	for i, p := range plans {
		names[i] = p.RepoName
	}
	return names
}

func bundleConflictResult(results []RepositoryResult, conflicts []string) Result {
	if conflicts == nil {
		conflicts = []string{}
	}
	return Result{State: Conflict, Files: []FileChange{}, Conflicts: conflicts, Repositories: results}
}

func bundleUpToDateResult(results []RepositoryResult) Result {
	return Result{State: UpToDate, Files: []FileChange{}, Conflicts: []string{}, Repositories: results}
}

func buildWorktreePatch(ctx context.Context, dir, from, to string) ([]byte, error) {
	patch, _, err := checkpoint.Patch(ctx, dir, from, to, 0)
	if err != nil {
		return nil, fmt.Errorf("build worktree patch: %w", err)
	}
	return []byte(patch), nil
}

func checkWorktreePatch(ctx context.Context, dir string, patch []byte) error {
	if _, err := checkpoint.GitOutput(ctx, dir, nil, patch, "apply", "--check", "-"); err != nil {
		return fmt.Errorf("check worktree patch: %w", err)
	}
	return nil
}

func applyWorktreePatch(ctx context.Context, dir string, patch []byte) error {
	if _, err := checkpoint.GitOutput(ctx, dir, nil, patch, "apply", "-"); err != nil {
		return fmt.Errorf("apply worktree patch: %w", err)
	}
	return nil
}

func applyBundlePlans(ctx context.Context, key string, plans []bundlePlan, results []RepositoryResult, advanceBaseline bool) ([]FileChange, error) {
	files := []FileChange{}
	applied := []string{}
	for i, p := range plans {
		if err := applyWorktreePatch(ctx, p.Dir, p.Patch); err != nil {
			return nil, &bundleApplyError{
				Repo:       p.RepoName,
				Applied:    applied,
				NotApplied: planNames(plans[i:]),
				Err:        err,
			}
		}
		next := append(append([]string{}, applied...), p.RepoName)
		if advanceBaseline {
			if err := setBaseline(ctx, p.Top, key, p.Source); err != nil {
				return nil, &bundleApplyError{
					Repo:       p.RepoName,
					Applied:    next,
					NotApplied: planNames(plans[i+1:]),
					Err:        err,
				}
			}
		}
		applied = next
		post, err := checkpoint.TakeLockedWithOptions(ctx, p.Dir, checkpoint.TakeOptions{
			Message:  p.PostMessage,
			Excludes: p.Excludes,
		})
		if err != nil {
			return nil, &bundleApplyError{
				Repo:       p.RepoName,
				Applied:    applied,
				NotApplied: planNames(plans[i+1:]),
				Err:        fmt.Errorf("take post snapshot: %w", err),
			}
		}
		results[p.ResultIdx].Post = post.Commit
		appliedFiles, err := checkpoint.Changes(ctx, p.Dir, p.Pre, post.Commit)
		if err != nil {
			return nil, &bundleApplyError{
				Repo:       p.RepoName,
				Applied:    applied,
				NotApplied: planNames(plans[i+1:]),
				Err:        fmt.Errorf("list applied changes: %w", err),
			}
		}
		files = append(files, prefixFileChanges(appliedFiles, p.RepoName)...)
	}
	return files, nil
}

func (m Manager) mergeBundle(ctx context.Context, spec MergeSpec, layout ProjectLayout) (Result, error) {
	_, repos, unlock, err := m.openBundleForMerge(ctx, spec.ProjectDir, layout, spec.Key)
	if err != nil {
		return Result{}, err
	}
	defer unlock()

	results := make([]RepositoryResult, len(repos))
	for i, r := range repos {
		results[i] = RepositoryResult{Name: r.Repo.Name}
	}
	var plans []bundlePlan
	var conflicts []string
	var checkErr error

	for i, r := range repos {
		base, err := resolveBaseline(ctx, r.Repo.Top, spec.Key)
		if err != nil {
			return Result{}, fmt.Errorf("repository %s: %w", r.Repo.Name, err)
		}
		excludes := bundleRepoExcludes(ctx, r.Repo, r.WorkDir)
		pre, err := checkpoint.TakeLockedWithOptions(ctx, r.Repo.Dir, checkpoint.TakeOptions{
			Message:  "shepherd worktree merge pre",
			Excludes: excludes,
		})
		if err != nil {
			return Result{}, fmt.Errorf("repository %s: %w", r.Repo.Name, err)
		}
		results[i].Pre = pre.Commit
		end, err := checkpoint.TakeLockedWithOptions(ctx, r.WorkDir, checkpoint.TakeOptions{
			Message:  "shepherd worktree merge end",
			Excludes: excludes,
		})
		if err != nil {
			return Result{}, fmt.Errorf("repository %s: %w", r.Repo.Name, err)
		}
		baseTree, ok, err := treeOf(ctx, r.Repo.Top, base)
		if err != nil {
			return Result{}, fmt.Errorf("repository %s: resolve baseline %s: %w", r.Repo.Name, base, err)
		}
		if !ok {
			return Result{}, fmt.Errorf("repository %s: %w: %s", r.Repo.Name, ErrMissingBaseline, spec.Key)
		}
		if end.Tree == baseTree {
			continue
		}

		resultTree, repoConflicts, mergeErr := checkpoint.MergeTree(ctx, r.Repo.Dir, base, pre.Commit, end.Commit)
		if mergeErr != nil {
			if isConflict(mergeErr) {
				conflicts = append(conflicts, prefixPaths(repoConflicts, r.Repo.Name)...)
				continue
			}
			return Result{}, fmt.Errorf("repository %s: %w", r.Repo.Name, mergeErr)
		}
		if resultTree == pre.Tree {
			continue
		}
		files, err := checkpoint.Changes(ctx, r.Repo.Dir, pre.Commit, resultTree)
		if err != nil {
			return Result{}, fmt.Errorf("repository %s: %w", r.Repo.Name, err)
		}
		if len(files) == 0 {
			continue
		}
		patch, err := buildWorktreePatch(ctx, r.Repo.Dir, pre.Commit, resultTree)
		if err != nil {
			return Result{}, fmt.Errorf("repository %s: %w", r.Repo.Name, err)
		}
		if err := checkWorktreePatch(ctx, r.Repo.Dir, patch); err != nil {
			if checkErr == nil {
				checkErr = fmt.Errorf("repository %s: %w", r.Repo.Name, err)
			}
			continue
		}
		plans = append(plans, bundlePlan{
			RepoName:    r.Repo.Name,
			Top:         r.Repo.Top,
			Dir:         r.Repo.Dir,
			ResultIdx:   i,
			Pre:         pre.Commit,
			Source:      end.Commit,
			Patch:       patch,
			Files:       prefixFileChanges(files, r.Repo.Name),
			Excludes:    excludes,
			PostMessage: "shepherd worktree merge post",
		})
	}
	if len(conflicts) > 0 {
		return bundleConflictResult(results, conflicts), nil
	}
	if checkErr != nil {
		return Result{}, checkErr
	}
	if len(plans) == 0 {
		return bundleUpToDateResult(results), nil
	}

	files := []FileChange{}
	for _, p := range plans {
		files = append(files, p.Files...)
	}
	if spec.DryRun {
		return Result{State: Merged, Files: files, Conflicts: []string{}, Repositories: results}, nil
	}
	appliedFiles, err := applyBundlePlans(ctx, spec.Key, plans, results, true)
	if err != nil {
		return Result{Repositories: results}, err
	}
	return Result{
		State:        Merged,
		Files:        appliedFiles,
		Conflicts:    []string{},
		Repositories: results,
	}, nil
}

func (m Manager) syncBundle(ctx context.Context, spec SyncSpec, layout ProjectLayout) (Result, error) {
	bundleRoot, repos, unlock, err := m.openBundleForSync(ctx, spec.ProjectDir, layout, spec.Key)
	if err != nil {
		return Result{}, err
	}
	defer unlock()

	results := make([]RepositoryResult, len(repos))
	for i, r := range repos {
		results[i] = RepositoryResult{Name: r.Repo.Name}
	}
	var plans []bundlePlan
	var conflicts []string
	var checkErr error
	var newRepos []int

	for i, r := range repos {
		if r.New {
			newRepos = append(newRepos, i)
			continue
		}
		base, err := resolveBaseline(ctx, r.Repo.Top, spec.Key)
		if err != nil {
			return Result{}, fmt.Errorf("repository %s: %w", r.Repo.Name, err)
		}
		excludes := bundleRepoExcludes(ctx, r.Repo, r.WorkDir)
		pre, err := checkpoint.TakeLockedWithOptions(ctx, r.WorkDir, checkpoint.TakeOptions{
			Message:  "shepherd worktree sync pre",
			Excludes: excludes,
		})
		if err != nil {
			return Result{}, fmt.Errorf("repository %s: %w", r.Repo.Name, err)
		}
		results[i].Pre = pre.Commit
		project, err := checkpoint.TakeLockedWithOptions(ctx, r.Repo.Dir, checkpoint.TakeOptions{
			Message:  "shepherd worktree sync project",
			Excludes: excludes,
		})
		if err != nil {
			return Result{}, fmt.Errorf("repository %s: %w", r.Repo.Name, err)
		}
		baseTree, ok, err := treeOf(ctx, r.Repo.Top, base)
		if err != nil {
			return Result{}, fmt.Errorf("repository %s: resolve baseline %s: %w", r.Repo.Name, base, err)
		}
		if !ok {
			return Result{}, fmt.Errorf("repository %s: %w: %s", r.Repo.Name, ErrMissingBaseline, spec.Key)
		}
		if project.Tree == baseTree {
			continue
		}

		resultTree, repoConflicts, mergeErr := checkpoint.MergeTree(ctx, r.WorkDir, base, pre.Commit, project.Commit)
		if mergeErr != nil {
			if isConflict(mergeErr) {
				conflicts = append(conflicts, prefixPaths(repoConflicts, r.Repo.Name)...)
				continue
			}
			return Result{}, fmt.Errorf("repository %s: %w", r.Repo.Name, mergeErr)
		}
		if resultTree == pre.Tree {
			continue
		}
		files, err := checkpoint.Changes(ctx, r.WorkDir, pre.Commit, resultTree)
		if err != nil {
			return Result{}, fmt.Errorf("repository %s: %w", r.Repo.Name, err)
		}
		if len(files) == 0 {
			continue
		}
		patch, err := buildWorktreePatch(ctx, r.WorkDir, pre.Commit, resultTree)
		if err != nil {
			return Result{}, fmt.Errorf("repository %s: %w", r.Repo.Name, err)
		}
		if err := checkWorktreePatch(ctx, r.WorkDir, patch); err != nil {
			if checkErr == nil {
				checkErr = fmt.Errorf("repository %s: %w", r.Repo.Name, err)
			}
			continue
		}
		plans = append(plans, bundlePlan{
			RepoName:    r.Repo.Name,
			Top:         r.Repo.Top,
			Dir:         r.WorkDir,
			ResultIdx:   i,
			Pre:         pre.Commit,
			Source:      project.Commit,
			Patch:       patch,
			Files:       prefixFileChanges(files, r.Repo.Name),
			Excludes:    excludes,
			PostMessage: "shepherd worktree sync post",
		})
	}
	if len(conflicts) > 0 {
		return bundleConflictResult(results, conflicts), nil
	}
	if checkErr != nil {
		return Result{}, checkErr
	}

	files := []FileChange{}
	for _, p := range plans {
		files = append(files, p.Files...)
	}
	if spec.DryRun {
		if len(plans) == 0 {
			return bundleUpToDateResult(results), nil
		}
		return Result{State: Merged, Files: files, Conflicts: []string{}, Repositories: results}, nil
	}

	branch := branchPrefix + spec.Key
	for _, i := range newRepos {
		r := repos[i].Repo
		target := filepath.Join(bundleRoot, r.Name)
		if _, _, err := ensureRepoWorktree(ctx, r.Top, target, branch, spec.Key, "", r.Dir,
			fmt.Sprintf("shepherd worktree start point for %s", spec.Key)); err != nil {
			return Result{}, fmt.Errorf("repository %s: %w", r.Name, err)
		}
	}
	if len(plans) == 0 {
		return bundleUpToDateResult(results), nil
	}
	appliedFiles, err := applyBundlePlans(ctx, spec.Key, plans, results, true)
	if err != nil {
		return Result{Repositories: results}, err
	}
	return Result{
		State:        Merged,
		Files:        appliedFiles,
		Conflicts:    []string{},
		Repositories: results,
	}, nil
}

func (m Manager) syncBundleWithMarkers(ctx context.Context, spec SyncSpec, layout ProjectLayout) (Result, error) {
	bundleRoot, repos, unlock, err := m.openBundleForSync(ctx, spec.ProjectDir, layout, spec.Key)
	if err != nil {
		return Result{}, err
	}
	defer unlock()

	results := make([]RepositoryResult, len(repos))
	for i, r := range repos {
		results[i] = RepositoryResult{Name: r.Repo.Name}
	}
	var plans []bundlePlan
	var conflicts []string
	var checkErr error
	var newRepos []int
	changed := false
	baselineTargets := make([]string, len(repos))

	for i, r := range repos {
		if r.New {
			newRepos = append(newRepos, i)
			continue
		}
		base, err := resolveBaseline(ctx, r.Repo.Top, spec.Key)
		if err != nil {
			return Result{}, fmt.Errorf("repository %s: %w", r.Repo.Name, err)
		}
		excludes := bundleRepoExcludes(ctx, r.Repo, r.WorkDir)
		pre, err := checkpoint.TakeLockedWithOptions(ctx, r.WorkDir, checkpoint.TakeOptions{
			Message:  "shepherd worktree sync markers pre",
			Excludes: excludes,
		})
		if err != nil {
			return Result{}, fmt.Errorf("repository %s: %w", r.Repo.Name, err)
		}
		results[i].Pre = pre.Commit
		project, err := checkpoint.TakeLockedWithOptions(ctx, r.Repo.Dir, checkpoint.TakeOptions{
			Message:  "shepherd worktree sync markers project",
			Excludes: excludes,
		})
		if err != nil {
			return Result{}, fmt.Errorf("repository %s: %w", r.Repo.Name, err)
		}
		baselineTargets[i] = project.Commit

		resultTree, repoConflicts, mergeErr := checkpoint.MergeTree(ctx, r.WorkDir, base, pre.Commit, project.Commit)
		if mergeErr != nil && !isConflict(mergeErr) {
			return Result{}, fmt.Errorf("repository %s: %w", r.Repo.Name, mergeErr)
		}
		if repoConflicts == nil {
			repoConflicts = []string{}
		}
		conflicts = append(conflicts, prefixPaths(repoConflicts, r.Repo.Name)...)
		if resultTree == pre.Tree {
			continue
		}
		changed = true
		files, err := checkpoint.Changes(ctx, r.WorkDir, pre.Commit, resultTree)
		if err != nil {
			return Result{}, fmt.Errorf("repository %s: %w", r.Repo.Name, err)
		}
		if files == nil {
			files = []FileChange{}
		}
		patch, err := buildWorktreePatch(ctx, r.WorkDir, pre.Commit, resultTree)
		if err != nil {
			return Result{}, fmt.Errorf("repository %s: %w", r.Repo.Name, err)
		}
		if err := checkWorktreePatch(ctx, r.WorkDir, patch); err != nil {
			if checkErr == nil {
				checkErr = fmt.Errorf("repository %s: %w", r.Repo.Name, err)
			}
			continue
		}
		plans = append(plans, bundlePlan{
			RepoName:    r.Repo.Name,
			Top:         r.Repo.Top,
			Dir:         r.WorkDir,
			ResultIdx:   i,
			Pre:         pre.Commit,
			Source:      project.Commit,
			Patch:       patch,
			Files:       prefixFileChanges(files, r.Repo.Name),
			Excludes:    excludes,
			PostMessage: "shepherd worktree sync markers post",
		})
	}
	if checkErr != nil {
		return Result{}, checkErr
	}
	state := UpToDate
	if len(conflicts) > 0 {
		state = Conflict
	} else if changed {
		state = Merged
	}
	plannedFiles := []FileChange{}
	for _, p := range plans {
		plannedFiles = append(plannedFiles, p.Files...)
	}
	if spec.DryRun {
		return Result{State: state, Files: plannedFiles, Conflicts: conflicts, Repositories: results}, nil
	}

	branch := branchPrefix + spec.Key
	for _, i := range newRepos {
		r := repos[i].Repo
		target := filepath.Join(bundleRoot, r.Name)
		if _, _, err := ensureRepoWorktree(ctx, r.Top, target, branch, spec.Key, "", r.Dir,
			fmt.Sprintf("shepherd worktree start point for %s", spec.Key)); err != nil {
			return Result{}, fmt.Errorf("repository %s: %w", r.Name, err)
		}
	}

	appliedPlan := make([]bool, len(repos))
	if len(plans) > 0 {
		if _, err := applyBundlePlans(ctx, spec.Key, plans, results, false); err != nil {
			return Result{State: state, Files: plannedFiles, Conflicts: conflicts, Repositories: results}, err
		}
		for _, p := range plans {
			appliedPlan[p.ResultIdx] = true
		}
	}
	for i, r := range repos {
		if r.New {
			continue
		}
		if err := setBaseline(ctx, r.Repo.Top, spec.Key, baselineTargets[i]); err != nil {
			return Result{State: state, Files: plannedFiles, Conflicts: conflicts, Repositories: results},
				fmt.Errorf("repository %s: %w", r.Repo.Name, err)
		}
		if appliedPlan[i] {
			continue
		}
		post, err := checkpoint.TakeLockedWithOptions(ctx, r.WorkDir, checkpoint.TakeOptions{
			Message:  "shepherd worktree sync markers post",
			Excludes: bundleRepoExcludes(ctx, r.Repo, r.WorkDir),
		})
		if err != nil {
			return Result{State: state, Files: plannedFiles, Conflicts: conflicts, Repositories: results},
				fmt.Errorf("repository %s: %w", r.Repo.Name, err)
		}
		results[i].Post = post.Commit
	}
	if conflicts == nil {
		conflicts = []string{}
	}
	return Result{
		State:        state,
		Files:        plannedFiles,
		Conflicts:    conflicts,
		Repositories: results,
	}, nil
}
