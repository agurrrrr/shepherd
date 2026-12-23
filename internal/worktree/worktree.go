// Package worktree manages one git worktree per conversation (thread).
//
// It uses git plumbing commands and imports only internal/checkpoint and the
// standard library. A Manager owns a Root directory; worktrees are created at
// <Root>/<Project>/<Key> on branch shepherd/<Key>. Per
// docs/parallel-worktrees.md, callers should put Root beside the project
// folder when that parent is writable (for example
// <parent>/<project>.worktrees) and fall back to a config directory otherwise.
// Root must not be inside the project working tree.
//
// Example:
//
//	m := worktree.Manager{Root: filepath.Join(configDir, "worktrees")}
//
//	ok, reason := worktree.Supported(ctx, projectDir) // false and a reason when worktrees cannot be used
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
// worktrees: projectDir is inside a git working tree and git is new enough to
// merge them back. When they cannot, reason says why on one line.
func Supported(ctx context.Context, projectDir string) (bool, string) {
	if projectDir == "" {
		return false, "project directory is empty"
	}
	_, _, err := checkpoint.Probe(ctx, projectDir)
	if err == nil {
		err = checkpoint.CheckGitVersion(ctx)
	}
	var gitFailed *checkpoint.ProbeError
	switch {
	case err == nil:
		return true, ""
	case errors.Is(err, checkpoint.ErrNotGitRepo) && !errors.As(err, &gitFailed):
		return false, notRepositoryReason(projectDir)
	default:
		return false, err.Error()
	}
}

// maxScannedEntries bounds how many entries of a project folder are inspected
// for repositories, so a huge folder cannot slow the answer down.
const maxScannedEntries = 1000

func notRepositoryReason(projectDir string) string {
	const reason = "the project folder is not a git repository"
	repos := childRepositories(projectDir)
	if len(repos) == 0 {
		return reason
	}
	names := strings.Join(repos[:min(len(repos), 3)], ", ")
	if len(repos) > 3 {
		names += fmt.Sprintf(" and %d more", len(repos)-3)
	}
	return fmt.Sprintf("%s; it contains repositories (%s) that can each be added as their own project to use parallelism", reason, names)
}

func childRepositories(dir string) []string {
	f, err := os.Open(dir)
	if err != nil {
		return nil
	}
	defer f.Close()
	entries, _ := f.ReadDir(maxScannedEntries)
	var repos []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, e.Name(), ".git")); err == nil {
			repos = append(repos, e.Name())
		}
	}
	sort.Strings(repos)
	return repos
}

// Ensure returns the worktree for spec.Key, creating it when missing from
// spec.StartPoint. An existing worktree is reused unchanged and StartPoint is
// ignored. When the branch exists but its folder was removed, stale metadata
// is pruned and the worktree is recreated from the branch.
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

	top, prefix, err := checkpoint.Probe(ctx, spec.ProjectDir)
	if err != nil {
		return Worktree{}, err
	}
	common, err := checkpoint.CommonGitDir(ctx, top)
	if err != nil {
		return Worktree{}, err
	}
	unlock := checkpoint.LockRepo(common)
	defer unlock()

	target := filepath.Join(root, spec.Project, spec.Key)
	branch := branchPrefix + spec.Key

	entries, err := listWorktrees(ctx, top)
	if err != nil {
		return Worktree{}, err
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
			return Worktree{}, fmt.Errorf("%w: %s is not on %s", ErrPathOccupied, target, branch)
		}
		return worktreeResult(target, prefix, branch, false), nil
	}

	// The target entry (if any) is stale: clear its metadata before reusing
	// the branch or creating a new worktree.
	if atTarget != nil {
		if err := pruneWorktrees(ctx, top); err != nil {
			return Worktree{}, err
		}
		entries, err = listWorktrees(ctx, top)
		if err != nil {
			return Worktree{}, err
		}
	}

	for _, e := range entries {
		if e.Branch == branch && !samePath(e.Path, target) {
			return Worktree{}, fmt.Errorf("%w: %s is checked out at %s", ErrBranchInUse, branch, e.Path)
		}
	}

	if _, err := os.Lstat(target); err == nil {
		return Worktree{}, fmt.Errorf("%w: %s", ErrPathOccupied, target)
	} else if !errors.Is(err, os.ErrNotExist) {
		return Worktree{}, fmt.Errorf("check worktree path %s: %w", target, err)
	}

	branchRef := "refs/heads/" + branch
	_, _, code, err := checkpoint.RunGit(ctx, top, nil, nil, "rev-parse", "--verify", "-q", branchRef+"^{commit}")
	if err != nil {
		return Worktree{}, err
	}
	branchExists := code == 0

	if branchExists {
		// Prune once more so a stale entry for another path cannot block the add.
		if err := pruneWorktrees(ctx, top); err != nil {
			return Worktree{}, err
		}
		entries, err = listWorktrees(ctx, top)
		if err != nil {
			return Worktree{}, err
		}
		for _, e := range entries {
			if e.Branch == branch {
				return Worktree{}, fmt.Errorf("%w: %s is checked out at %s", ErrBranchInUse, branch, e.Path)
			}
		}
		if err := runWorktreeAdd(ctx, top, target, branch, ""); err != nil {
			return Worktree{}, err
		}
		if err := ensureBaseline(ctx, top, spec.Key, branch); err != nil {
			return Worktree{}, err
		}
		return worktreeResult(target, prefix, branch, true), nil
	}

	if strings.TrimSpace(spec.StartPoint) == "" || strings.HasPrefix(spec.StartPoint, "-") {
		return Worktree{}, fmt.Errorf("%w: %q", ErrInvalidStartPoint, spec.StartPoint)
	}
	if !checkpoint.CommitExists(ctx, top, spec.StartPoint) {
		return Worktree{}, fmt.Errorf("%w: %q is not a commit", ErrInvalidStartPoint, spec.StartPoint)
	}
	if err := runWorktreeAdd(ctx, top, target, branch, spec.StartPoint); err != nil {
		return Worktree{}, err
	}
	if err := recordBaseline(ctx, top, spec.Key, branch); err != nil {
		return Worktree{}, err
	}
	return worktreeResult(target, prefix, branch, true), nil
}

// Find returns the managed worktree for key without creating it. A missing
// worktree is reported as ErrWorktreeNotFound.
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
	top, prefix, err := checkpoint.Probe(ctx, projectDir)
	if err != nil {
		return Worktree{}, err
	}
	common, err := checkpoint.CommonGitDir(ctx, top)
	if err != nil {
		return Worktree{}, err
	}
	unlock := checkpoint.LockRepo(common)
	defer unlock()

	entries, err := listWorktrees(ctx, top)
	if err != nil {
		return Worktree{}, err
	}
	branch := branchPrefix + key
	for _, e := range entries {
		if e.Branch != branch {
			continue
		}
		if _, entryKey, ok := managedLayout(root, e); !ok || entryKey != key {
			continue
		}
		if e.Prunable || !pathIsDir(e.Path) {
			return Worktree{}, fmt.Errorf("%w: %s", ErrWorktreeNotFound, e.Path)
		}
		return worktreeResult(e.Path, prefix, branch, false), nil
	}
	return Worktree{}, fmt.Errorf("%w: %s", ErrWorktreeNotFound, key)
}

// Dirty reports whether the managed worktree for key holds uncommitted or
// untracked changes in its run folder. A missing worktree is not dirty.
func (m Manager) Dirty(ctx context.Context, projectDir, key string) (bool, error) {
	wt, err := m.Find(ctx, projectDir, key)
	if errors.Is(err, ErrWorktreeNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return worktreeDirty(ctx, wt.WorkDir, setupExcludes(ctx, wt.WorkDir))
}

// List returns the shepherd-managed worktrees of projectDir's repository.
// Worktrees and branches created by users are not included.
func (m Manager) List(ctx context.Context, projectDir string) ([]Worktree, error) {
	root, err := m.root()
	if err != nil {
		return nil, err
	}
	if projectDir == "" {
		return nil, errors.New("worktree: project directory is required")
	}
	top, prefix, err := checkpoint.Probe(ctx, projectDir)
	if err != nil {
		return nil, err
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
		project, key, ok := managedLayout(root, e)
		if !ok {
			continue
		}
		target := filepath.Join(root, project, key)
		result = append(result, worktreeResult(target, prefix, e.Branch, false))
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
	top, _, err := checkpoint.Probe(ctx, projectDir)
	if err != nil {
		return err
	}
	common, err := checkpoint.CommonGitDir(ctx, top)
	if err != nil {
		return err
	}
	unlock := checkpoint.LockRepo(common)
	defer unlock()

	branch := branchPrefix + key
	entries, err := listWorktrees(ctx, top)
	if err != nil {
		return err
	}

	var managed *worktreeEntry
	for i := range entries {
		_, entryKey, ok := managedLayout(root, entries[i])
		if ok && entryKey == key {
			managed = &entries[i]
			break
		}
	}

	if managed != nil {
		if managed.Prunable || !pathIsDir(managed.Path) {
			if err := pruneWorktrees(ctx, top); err != nil {
				return err
			}
		} else {
			if !opts.Force {
				dirty, err := worktreeDirty(ctx, managed.Path, nil)
				if err != nil {
					return err
				}
				if dirty {
					return fmt.Errorf("%w: %s", ErrDirtyWorktree, managed.Path)
				}
			}
			args := []string{"worktree", "remove"}
			if opts.Force {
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
				return fmt.Errorf("remove worktree %s: %s", managed.Path, msg)
			}
		}
	}

	if !opts.DeleteBranch {
		if opts.ResetBranchToBaseline {
			return m.resetBranchToBaseline(ctx, top, root, key)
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

func worktreeResult(root, prefix, branch string, created bool) Worktree {
	workDir := root
	if prefix != "" {
		workDir = filepath.Join(root, filepath.FromSlash(prefix))
	}
	return Worktree{Root: root, WorkDir: workDir, Branch: branch, Created: created}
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
		return true, nil
	}
	for _, token := range strings.Split(string(out), "\x00") {
		if token == "" {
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

func managedLayout(root string, e worktreeEntry) (project, key string, ok bool) {
	if !strings.HasPrefix(e.Branch, branchPrefix) {
		return "", "", false
	}
	key = strings.TrimPrefix(e.Branch, branchPrefix)
	if validateKey(key) != nil {
		return "", "", false
	}
	rel, ok := relativeUnder(root, e.Path)
	if !ok {
		return "", "", false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 2 || parts[1] != key {
		return "", "", false
	}
	project = parts[0]
	if validateProject(project) != nil {
		return "", "", false
	}
	return project, key, true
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
