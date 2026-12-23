package taskchanges

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/agurrrrr/shepherd/ent"
	enttask "github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/internal/checkpoint"
	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/i18n"
)

func buildBundle(ctx context.Context, t *ent.Task, live bool, cs *ChangeSet) *ChangeSet {
	cs.bundle = true
	dir := checkpointDir(ctx, t)
	cs.Dir = dir
	cs.CheckpointError = t.CheckpointError
	enabled := config.GetBool("task_checkpoint_enabled")
	snaps := make([]checkpoint.RepositorySnapshot, 0, len(t.RepositorySnapshots))
	for _, snap := range t.RepositorySnapshots {
		if snap.Start == "" && snap.End == "" {
			continue
		}
		snaps = append(snaps, snap)
	}

	if dir == "" {
		if enabled {
			cs.Reason = reasonFromText(t.CheckpointError, t.Status)
		} else {
			cs.Reason = ReasonDisabled
		}
		return cs
	}

	if len(snaps) == 0 {
		if !enabled {
			cs.Reason = ReasonDisabled
		} else {
			cs.Reason = ReasonPruned
			if r := reasonFromErrorText(t.CheckpointError); r != "" {
				cs.Reason = r
			}
		}
		return cs
	}

	for _, snap := range snaps {
		if snap.Start == "" {
			if !enabled {
				cs.Reason = ReasonDisabled
			} else {
				cs.Reason = ReasonPruned
				if r := reasonFromErrorText(t.CheckpointError); r != "" {
					cs.Reason = r
				}
			}
			return cs
		}
	}

	type presentRepo struct {
		snap checkpoint.RepositorySnapshot
		dir  string
	}
	present := make([]presentRepo, 0, len(snaps))
	missing := []string{}
	for _, snap := range snaps {
		repoDir, err := resolveBundleRepoDir(ctx, t, snap.Name)
		if err != nil {
			if errors.Is(err, errRepoDirectoryNotFound) {
				if unchanged, ok := snap.StartEndUnchanged(); ok && unchanged {
					continue
				}
				missing = append(missing, snap.Name)
				continue
			}
			cs.Reason = reasonFromError(err)
			cs.CheckpointError = appendError(cs.CheckpointError, err.Error())
			return cs
		}
		if !checkpoint.CommitExists(ctx, repoDir, snap.Start) {
			cs.Reason = ReasonPruned
			return cs
		}
		present = append(present, presentRepo{snap: snap, dir: repoDir})
	}
	if len(missing) > 0 {
		cs.RepositoriesMissing = missing
	}

	endMissing := false
	for _, p := range present {
		if p.snap.End == "" {
			endMissing = true
			break
		}
	}
	if endMissing {
		if !live {
			if t.Status == enttask.StatusRunning {
				cs.Reason = ReasonRunning
			} else {
				cs.Reason = ReasonNoEnd
			}
			return cs
		}
		for i := range present {
			if present[i].snap.End != "" {
				continue
			}
			snap, err := checkpoint.Take(ctx, present[i].dir, "",
				fmt.Sprintf("shepherd checkpoint task #%d live", t.ID))
			if err != nil {
				cs.Reason = reasonFromError(err)
				cs.CheckpointError = appendError(cs.CheckpointError,
					fmt.Sprintf("repository %s: %s", present[i].snap.Name, err.Error()))
				return cs
			}
			present[i].snap.End = snap.Commit
		}
		cs.Live = true
		if t.Status != enttask.StatusRunning {
			cs.Warning = i18n.T().Changes.LiveWarning
		}
	} else {
		for _, p := range present {
			if !checkpoint.CommitExists(ctx, p.dir, p.snap.End) {
				cs.Reason = ReasonPruned
				return cs
			}
		}
	}

	repoDirs := make(map[string]string, len(present))
	for _, p := range present {
		repoDirs[p.snap.Name] = p.dir
	}
	cs.repoDirs = repoDirs
	for _, p := range present {
		snap, repoDir := p.snap, p.dir
		changes, err := checkpoint.Changes(ctx, repoDir, snap.Start, snap.End)
		if err != nil {
			cs.Reason = reasonFromError(err)
			cs.CheckpointError = appendError(cs.CheckpointError,
				fmt.Sprintf("repository %s: %s", snap.Name, err.Error()))
			return cs
		}
		rc := RepositoryChanges{
			Name:    snap.Name,
			Start:   snap.Start,
			End:     snap.End,
			Commits: []Commit{},
		}
		for _, change := range changes {
			f := File{
				Path:      snap.Name + "/" + change.Path,
				Status:    change.Status,
				Additions: change.Additions,
				Deletions: change.Deletions,
				Binary:    change.Binary,
			}
			if change.OldPath != "" {
				f.OldPath = snap.Name + "/" + change.OldPath
			}
			cs.Files = append(cs.Files, f)
			cs.Additions += change.Additions
			cs.Deletions += change.Deletions
		}
		rc.HeadStart = checkpoint.Parent(ctx, repoDir, snap.Start)
		rc.HeadEnd = checkpoint.Parent(ctx, repoDir, snap.End)
		if rc.HeadStart != "" && rc.HeadEnd != "" && rc.HeadStart != rc.HeadEnd {
			commits, commitErr := checkpoint.CommitsBetween(ctx, repoDir, rc.HeadStart, rc.HeadEnd, 50)
			if commitErr == nil {
				for _, commit := range commits {
					c := Commit{Hash: commit.Hash, Subject: commit.Subject}
					rc.Commits = append(rc.Commits, c)
					cs.Commits = append(cs.Commits, c)
				}
			}
		}
		cs.Repositories = append(cs.Repositories, rc)
	}

	cs.FilesModifiedMismatch = mismatchedFilesBundle(ctx, t, cs.Files, cs.RepositoriesMissing)
	cs.Available = true
	cs.Reason = ""
	return cs
}

var errRepoDirectoryNotFound = errors.New("repository directory not found")

func resolveBundleRepoDir(ctx context.Context, t *ent.Task, name string) (string, error) {
	var bases []string
	if t.CheckpointDir != "" {
		bases = append(bases, t.CheckpointDir)
	}
	proj := t.Edges.Project
	if proj == nil {
		proj, _ = t.QueryProject().Only(ctx)
	}
	if proj != nil && proj.Path != "" {
		bases = append(bases, proj.Path)
	}
	var lastErr error
	sawPresent := false
	for _, base := range bases {
		dir := filepath.Join(base, name)
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			lastErr = fmt.Errorf("directory not found")
			continue
		}
		if _, _, err := checkpoint.Probe(ctx, dir); err != nil {
			lastErr = err
			if !checkpoint.RepositoryFolderGone(dir) {
				sawPresent = true
			}
			continue
		}
		return dir, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("directory not found")
	}
	err := fmt.Errorf("repository %s: %w", name, lastErr)
	if !sawPresent {
		return "", fmt.Errorf("%w: %w", errRepoDirectoryNotFound, err)
	}
	return "", err
}

func mismatchedFilesBundle(ctx context.Context, t *ent.Task, files []File, missing []string) []string {
	reported := t.FilesModified
	if len(reported) == 0 {
		return []string{}
	}
	actual := make(map[string]bool, len(files)*2)
	for _, f := range files {
		if f.Path != "" {
			actual[f.Path] = true
		}
		if f.OldPath != "" {
			actual[f.OldPath] = true
		}
	}
	names := make([]string, len(t.RepositorySnapshots))
	for i, snap := range t.RepositorySnapshots {
		names[i] = snap.Name
	}
	var roots []string
	if t.CheckpointDir != "" {
		roots = append(roots, t.CheckpointDir)
	}
	proj := t.Edges.Project
	if proj == nil {
		proj, _ = t.QueryProject().Only(ctx)
	}
	if proj != nil && proj.Path != "" {
		roots = append(roots, proj.Path)
	}

	matchesActual := func(p string) bool {
		if actual[p] {
			return true
		}
		for _, name := range names {
			if actual[name+"/"+p] {
				return true
			}
		}
		return false
	}
	normalize := func(raw string) string {
		p := strings.TrimSpace(raw)
		if p == "" {
			return ""
		}
		p = strings.ReplaceAll(p, "\\", "/")
		if filepath.IsAbs(p) {
			first := ""
			for _, root := range roots {
				rel, err := filepath.Rel(root, filepath.Clean(p))
				if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					continue
				}
				candidate := filepath.ToSlash(rel)
				if first == "" {
					first = candidate
				}
				if actual[candidate] {
					return candidate
				}
			}
			return first
		}
		p = filepath.ToSlash(filepath.Clean(p))
		if p == "." || strings.HasPrefix(p, "../") {
			return ""
		}
		return p
	}

	mismatch := []string{}
	seen := map[string]bool{}
	for _, raw := range reported {
		normalized := normalize(raw)
		if normalized == "" || matchesActual(normalized) || seen[normalized] ||
			pathInMissingRepository(normalized, missing) {
			continue
		}
		seen[normalized] = true
		mismatch = append(mismatch, normalized)
	}
	return mismatch
}

func pathInMissingRepository(path string, missing []string) bool {
	for _, name := range missing {
		if path == name || strings.HasPrefix(path, name+"/") {
			return true
		}
	}
	return false
}

func (cs *ChangeSet) repository(name string) *RepositoryChanges {
	for i := range cs.Repositories {
		if cs.Repositories[i].Name == name {
			return &cs.Repositories[i]
		}
	}
	return nil
}

// FileDiff returns the unified diff of one prefixed path in the change set.
func (cs *ChangeSet) FileDiff(ctx context.Context, filePath string) (string, error) {
	if !cs.bundle {
		return checkpoint.FileDiff(ctx, cs.Dir, cs.Start, cs.End, filePath)
	}
	name, rest, ok := strings.Cut(filepath.ToSlash(filePath), "/")
	if !ok || rest == "" {
		return "", fmt.Errorf("file %s is not in a repository", filePath)
	}
	repo := cs.repository(name)
	if repo == nil {
		return "", fmt.Errorf("repository %s not found", name)
	}
	dir := ""
	if cs.repoDirs != nil {
		dir = cs.repoDirs[name]
	}
	if dir == "" {
		dir = filepath.Join(cs.Dir, name)
	}
	return checkpoint.FileDiffPrefixed(ctx, dir, repo.Start, repo.End, rest, name)
}

// Patch returns the combined patch of the change set. For a repository bundle
// the paths are prefixed with the repository folder so the patch applies at
// the project folder.
func (cs *ChangeSet) Patch(ctx context.Context, maxBytes int) (string, bool, error) {
	if !cs.bundle {
		return checkpoint.Patch(ctx, cs.Dir, cs.Start, cs.End, maxBytes)
	}
	var b strings.Builder
	truncated := false
	for _, repo := range cs.Repositories {
		if repo.Start == "" || repo.End == "" || repo.Start == repo.End {
			continue
		}
		dir := ""
		if cs.repoDirs != nil {
			dir = cs.repoDirs[repo.Name]
		}
		if dir == "" {
			dir = filepath.Join(cs.Dir, repo.Name)
		}
		piece, _, err := checkpoint.PatchPrefixed(ctx, dir, repo.Start, repo.End, repo.Name, 0)
		if err != nil {
			return "", false, fmt.Errorf("repository %s: %w", repo.Name, err)
		}
		if maxBytes > 0 && b.Len()+len(piece) > maxBytes {
			remain := maxBytes - b.Len()
			if remain > 0 {
				b.WriteString(piece[:remain])
			}
			truncated = true
			break
		}
		b.WriteString(piece)
	}
	return b.String(), truncated, nil
}
