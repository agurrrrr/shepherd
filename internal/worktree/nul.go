package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/agurrrrr/shepherd/internal/checkpoint"
)

// RemoveNulFiles deletes the files called nul that were written in runDir at
// or after since, and returns their paths relative to runDir. Git Bash on
// Windows makes such a file for `cmd 2>nul` (see checkpoint.NulFiles). Older
// files stay, because the run that ends now did not make them.
//
// It looks at the untracked files of runDir's repository, or of every
// repository of a bundle, except inside folders that are ignored as a whole.
// Outside a repository it looks at runDir itself, the folder commands start
// in, and not at its subfolders.
func RemoveNulFiles(ctx context.Context, runDir string, since time.Time) ([]string, error) {
	root, err := filepath.Abs(runDir)
	if err != nil {
		return nil, fmt.Errorf("resolve run folder: %w", err)
	}

	var found []string
	var errs []error
	layout, _ := Classify(ctx, root)
	repos := layout.Repositories
	if layout.Kind == ProjectSingleRepository {
		repos = []string{"."}
	} else {
		entries, err := os.ReadDir(root)
		if err != nil {
			errs = append(errs, err)
		}
		for _, e := range entries {
			if checkpoint.IsNulName(e.Name()) {
				found = append(found, e.Name())
			}
		}
	}
	for _, repo := range repos {
		for _, ignored := range []bool{false, true} {
			files, err := checkpoint.NulFiles(ctx, filepath.Join(root, repo), ignored)
			if err != nil {
				errs = append(errs, err)
			}
			for _, f := range files {
				found = append(found, path.Join(repo, f))
			}
		}
	}

	var removed []string
	for _, rel := range found {
		file := filepath.Join(root, filepath.FromSlash(rel))
		if runtime.GOOS == "windows" {
			file = verbatimPath(file)
		}
		info, err := os.Lstat(file)
		if err != nil || !info.Mode().IsRegular() || info.ModTime().Before(since) {
			continue
		}
		if err := os.Remove(file); err != nil {
			errs = append(errs, err)
			continue
		}
		removed = append(removed, rel)
	}
	return removed, errors.Join(errs...)
}

// verbatimPath returns the absolute Windows path p with the \\?\ prefix. Only
// with it does Windows read a file name like nul as a name and not as a device.
func verbatimPath(p string) string {
	switch {
	case strings.HasPrefix(p, `\\?\`):
		return p
	case strings.HasPrefix(p, `\\`):
		return `\\?\UNC` + p[1:]
	default:
		return `\\?\` + p
	}
}
