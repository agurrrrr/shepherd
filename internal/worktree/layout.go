package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/agurrrrr/shepherd/internal/checkpoint"
)

// ProjectKind is the layout of a project folder.
type ProjectKind int

const (
	// ProjectNotRepository means the folder is neither inside a git working
	// tree nor a repository bundle.
	ProjectNotRepository ProjectKind = iota
	// ProjectSingleRepository means the folder is inside a git working tree.
	ProjectSingleRepository
	// ProjectRepositoryBundle means the folder is a plain folder with one or
	// more git repositories directly inside it.
	ProjectRepositoryBundle
)

// ProjectLayout is the classification of a project folder.
type ProjectLayout struct {
	Kind ProjectKind
	// Repositories lists the child repository folder names in lexical order
	// when Kind is ProjectRepositoryBundle.
	Repositories []string
	// Reason is a one-line explanation when Kind is ProjectNotRepository.
	Reason string
}

// Classify decides whether projectDir is a single git repository, a
// repository bundle, or neither.
//
// A child folder is a bundle repository when it is a direct child of
// projectDir and is the top level of a git working tree (its .git is a folder
// or a regular file). Hidden folders (names starting with "."), symlinks,
// "node_modules", and shepherd worktree roots ("<name>.worktrees") are
// skipped. A repository folder whose name is not safe makes the whole folder
// not a repository; its reason names the folder.
// When the folder is not a repository, the returned error is non-nil and its
// message equals layout.Reason.
//
// Example:
//
//	layout, err := worktree.Classify(ctx, projectDir)
//	switch layout.Kind {
//	case worktree.ProjectSingleRepository:
//		// projectDir is inside one git working tree
//	case worktree.ProjectRepositoryBundle:
//		// layout.Repositories has the child repository names, sorted
//	case worktree.ProjectNotRepository:
//		// err.Error() (and layout.Reason) is a one-line reason
//	}
func Classify(ctx context.Context, projectDir string) (ProjectLayout, error) {
	layout, _, _, err := classify(ctx, projectDir)
	return layout, err
}

func classify(ctx context.Context, projectDir string) (ProjectLayout, string, string, error) {
	if projectDir == "" {
		reason := "project directory is empty"
		return ProjectLayout{Kind: ProjectNotRepository, Reason: reason}, "", "", errors.New(reason)
	}
	top, prefix, err := checkpoint.Probe(ctx, projectDir)
	if err == nil {
		return ProjectLayout{Kind: ProjectSingleRepository}, top, prefix, nil
	}
	var probeErr *checkpoint.ProbeError
	if !errors.Is(err, checkpoint.ErrNotGitRepo) || errors.As(err, &probeErr) {
		return ProjectLayout{Kind: ProjectNotRepository, Reason: err.Error()}, "", "", err
	}
	repos, invalid := scanChildRepositories(projectDir)
	if len(invalid) > 0 {
		reason := fmt.Sprintf("%s; repository folder %q cannot be used as a repository name", notRepositoryBase, invalid[0])
		return ProjectLayout{Kind: ProjectNotRepository, Reason: reason}, "", "", &notRepositoryError{reason: reason}
	}
	if len(repos) == 0 {
		return ProjectLayout{Kind: ProjectNotRepository, Reason: notRepositoryBase}, "", "", &notRepositoryError{reason: notRepositoryBase}
	}
	return ProjectLayout{Kind: ProjectRepositoryBundle, Repositories: repos}, "", "", nil
}

const notRepositoryBase = "the project folder is not a git repository"

type notRepositoryError struct {
	reason string
}

func (e *notRepositoryError) Error() string { return e.reason }

func (e *notRepositoryError) Is(target error) bool { return target == checkpoint.ErrNotGitRepo }

// maxScannedEntries bounds how many entries of a project folder are inspected
// for repositories, so a huge folder cannot slow the answer down.
const maxScannedEntries = 1000

// ScanRepositories lists the git repositories directly inside dir, sorted by
// name: immediate subfolders whose .git is a folder or a regular file. Hidden
// folders, symlinks, "node_modules", shepherd worktree roots ("<name>.worktrees"),
// and folders whose name is not a safe path segment and git ref component are
// skipped. At most maxScannedEntries entries are inspected. Classify treats
// unsafe names more strictly: a single unsafe-named repository folder makes
// the whole project folder not a repository, so the two lists differ there.
func ScanRepositories(dir string) []string {
	repos, _ := scanChildRepositories(dir)
	return repos
}

func scanChildRepositories(dir string) (repos, invalid []string) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, nil
	}
	defer f.Close()
	entries, _ := f.ReadDir(maxScannedEntries)
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || name == "node_modules" ||
			strings.HasSuffix(name, ".worktrees") {
			continue
		}
		if e.Type()&os.ModeSymlink != 0 || !e.IsDir() {
			continue
		}
		dotGit, err := os.Lstat(filepath.Join(dir, name, ".git"))
		if err != nil {
			continue
		}
		if !dotGit.IsDir() && !dotGit.Mode().IsRegular() {
			continue
		}
		if validateRepositoryName(name) != nil {
			invalid = append(invalid, name)
			continue
		}
		repos = append(repos, name)
	}
	sort.Strings(repos)
	sort.Strings(invalid)
	return repos, invalid
}

func validateRepositoryName(name string) error {
	if name == "" || name == "." || name == ".." || name == "@" ||
		strings.HasPrefix(name, "-") ||
		strings.HasPrefix(name, ".") ||
		strings.HasPrefix(name, " ") ||
		strings.HasSuffix(name, " ") ||
		strings.HasSuffix(name, ".") ||
		strings.HasSuffix(name, ".lock") ||
		strings.Contains(name, "..") ||
		strings.Contains(name, "@{") ||
		strings.ContainsAny(name, `/\:*?"<>|~^[`) {
		return fmt.Errorf("invalid repository name: %q", name)
	}
	for _, r := range name {
		if r == 0 || r == 0x7f || unicode.IsControl(r) {
			return fmt.Errorf("invalid repository name: %q", name)
		}
	}
	return nil
}

func notRepositoryReason(repos []string) string {
	if len(repos) == 0 {
		return notRepositoryBase
	}
	names := strings.Join(repos[:min(len(repos), 3)], ", ")
	if len(repos) > 3 {
		names += fmt.Sprintf(" and %d more", len(repos)-3)
	}
	return fmt.Sprintf("%s; it contains repositories (%s) that can each be added as their own project to use parallelism", notRepositoryBase, names)
}

func parseManagedLayout(root string, e worktreeEntry) (project, key, repo string, ok bool) {
	if !strings.HasPrefix(e.Branch, branchPrefix) {
		return "", "", "", false
	}
	key = strings.TrimPrefix(e.Branch, branchPrefix)
	if validateKey(key) != nil {
		return "", "", "", false
	}
	rel, ok := relativeUnder(root, e.Path)
	if !ok {
		return "", "", "", false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 2 && len(parts) != 3 {
		return "", "", "", false
	}
	if parts[1] != key {
		return "", "", "", false
	}
	project = parts[0]
	if validateProject(project) != nil {
		return "", "", "", false
	}
	if len(parts) == 3 {
		repo = parts[2]
		if validateRepositoryName(repo) != nil {
			return "", "", "", false
		}
	}
	return project, key, repo, true
}
