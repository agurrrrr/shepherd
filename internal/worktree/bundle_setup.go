package worktree

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/agurrrrr/shepherd/internal/checkpoint"
)

const (
	bundleSetupDirName = ".shepherd-setup"
	bundleSetupState   = "state.json"
	// maxBundleOutsideScanEntries bounds the outside-repository scan so a huge
	// folder cannot slow down OutsideChanges or Remove (#60).
	maxBundleOutsideScanEntries = 1000
)

type setupBundleManifest struct {
	CopyDigests  map[string]string `json:"copy_digests,omitempty"`
	CappedCopies []string          `json:"capped_copies,omitempty"`
	Links        []string          `json:"links,omitempty"`
	Run          []string          `json:"run,omitempty"`
	Truncated    bool              `json:"truncated,omitempty"`
}

// OutsideReport lists files outside a repository bundle's repositories that a
// conversation changed and that a merge will not apply (#60). Paths are
// relative to the project folder, sorted, and contain new files plus copied
// files whose content changed after setup. Unchanged copies, link targets and
// run-step outputs are left out. Truncated is true when the current scan or a
// setup scan or record hit its entry limit or could not read a folder or file
// because of permissions, so Files may be incomplete.
type OutsideReport struct {
	Files     []string
	Truncated bool
}

type bundleStepResolution struct {
	clean    string
	conflict bool
}

type outsideEntry struct {
	isDir  bool
	digest string
}

// outsideBefore is an outside entry as a setup run found it. The map of these
// loses every path a copy or link step replaces, so what a later run step
// makes of such a path is not compared with the entry it replaced (#60).
type outsideBefore struct {
	outsideEntry
	byConversation bool
}

type bundleOutsideState struct {
	copyDigests  map[string]string
	cappedCopies map[string]bool
	links        map[string]bool
	run          map[string]bool
	truncated    bool
}

func bundleSetupStatePath(workDir string) string {
	return filepath.Join(workDir, bundleSetupDirName, bundleSetupState)
}

func loadBundleSetupState(workDir string) (setupState, error) {
	return loadSetupStateFile(bundleSetupStatePath(workDir))
}

func saveBundleSetupState(workDir string, st setupState) error {
	dir := filepath.Join(workDir, bundleSetupDirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create bundle setup state folder: %w", err)
	}
	return writeSetupStateFile(bundleSetupStatePath(workDir), st)
}

func isBundleSetupInternalPath(rel string) bool {
	return rel == bundleSetupDirName || strings.HasPrefix(rel, bundleSetupDirName+"/")
}

func cleanBundlePath(raw string) (string, bool) {
	p := path.Clean(strings.TrimSpace(strings.ReplaceAll(raw, `\`, "/")))
	if p == "" || p == "." || p == ".." || strings.HasPrefix(p, "../") || strings.HasPrefix(p, "/") {
		return "", false
	}
	return p, true
}

func splitBundleRepoPath(rel string, repos []string) (repoName, repoRel string, inside, root bool) {
	for _, repo := range repos {
		if rel == repo {
			return repo, "", true, true
		}
		if strings.HasPrefix(rel, repo+"/") {
			return repo, strings.TrimPrefix(rel, repo+"/"), true, false
		}
	}
	return "", rel, false, false
}

func outsideBundleRepos(rel string, repos []string) bool {
	_, _, inside, _ := splitBundleRepoPath(rel, repos)
	return !inside
}

func bundleRepoExcludesFromKnown(known map[string]bool, tracked map[string]map[string]bool, repoName string) []string {
	prefix := repoName + "/"
	out := make([]string, 0)
	for p := range known {
		if !strings.HasPrefix(p, prefix) {
			continue
		}
		rel := strings.TrimPrefix(p, prefix)
		if rel == "" || setupPathConflictsWithTracked(rel, tracked[repoName]) {
			continue
		}
		out = append(out, rel)
	}
	sort.Strings(out)
	return out
}

func bundleRepoExcludesFromPaths(ctx context.Context, repoName, workDir string, paths []string) []string {
	prefix := repoName + "/"
	rels := make([]string, 0)
	for _, p := range normalizePathList(paths) {
		if strings.HasPrefix(p, prefix) {
			rel := strings.TrimPrefix(p, prefix)
			if rel != "" {
				rels = append(rels, rel)
			}
		}
	}
	return filterSetupExcludes(ctx, workDir, rels)
}

func bundleExcludesForRepo(ctx context.Context, repoName, workDir string) []string {
	bundleRoot := filepath.Dir(workDir)
	st, err := loadBundleSetupState(bundleRoot)
	if err != nil {
		return nil
	}
	return bundleRepoExcludesFromPaths(ctx, repoName, workDir, st.Paths)
}

func newBundleOutsideState(prev *setupBundleManifest, repos []string) *bundleOutsideState {
	s := &bundleOutsideState{
		copyDigests:  make(map[string]string),
		cappedCopies: make(map[string]bool),
		links:        make(map[string]bool),
		run:          make(map[string]bool),
	}
	if prev == nil {
		return s
	}
	s.truncated = prev.Truncated
	outside := func(raw string) (string, bool) {
		p, ok := cleanBundlePath(raw)
		return p, ok && !isBundleSetupInternalPath(p) && outsideBundleRepos(p, repos)
	}
	for raw, digest := range prev.CopyDigests {
		if p, ok := outside(raw); ok {
			s.copyDigests[p] = digest
		}
	}
	for _, raw := range prev.CappedCopies {
		if p, ok := outside(raw); ok {
			s.cappedCopies[p] = true
		}
	}
	for _, raw := range prev.Links {
		if p, ok := outside(raw); ok {
			s.links[p] = true
		}
	}
	for _, raw := range prev.Run {
		if p, ok := outside(raw); ok {
			s.run[p] = true
		}
	}
	return s
}

func isSymlinkEntry(ent outsideEntry) bool {
	return strings.HasPrefix(ent.digest, "symlink:")
}

func underBundlePath(p, root string) bool {
	return p == root || strings.HasPrefix(p, root+"/")
}

func dropUnderBundlePath[V any](m map[string]V, root string) {
	for p := range m {
		if underBundlePath(p, root) {
			delete(m, p)
		}
	}
}

func (s *bundleOutsideState) setupOwns(p string, ent outsideEntry) bool {
	if s.run[p] || s.links[p] && isSymlinkEntry(ent) {
		return true
	}
	if digest, copied := s.copyDigests[p]; copied {
		return digest == ent.digest
	}
	for root := range s.cappedCopies {
		if underBundlePath(p, root) {
			return true
		}
	}
	return false
}

func (s *bundleOutsideState) report(entries map[string]outsideEntry, scanTruncated bool) OutsideReport {
	report := OutsideReport{Files: []string{}, Truncated: scanTruncated || s.truncated}
	for p, ent := range entries {
		if !ent.isDir && !s.setupOwns(p, ent) {
			report.Files = append(report.Files, p)
		}
	}
	sort.Strings(report.Files)
	return report
}

func (s *bundleOutsideState) manifest(workDir string) *setupBundleManifest {
	for p := range s.links {
		info, err := os.Lstat(filepath.Join(workDir, filepath.FromSlash(p)))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				delete(s.links, p)
			}
			continue
		}
		if info.Mode()&os.ModeSymlink == 0 {
			delete(s.links, p)
		}
	}
	for p := range s.run {
		info, err := os.Lstat(filepath.Join(workDir, filepath.FromSlash(p)))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				delete(s.run, p)
			}
			continue
		}
		if info.IsDir() {
			delete(s.run, p)
		}
	}
	return &setupBundleManifest{
		CopyDigests:  s.copyDigests,
		CappedCopies: sortedKeys(s.cappedCopies),
		Links:        sortedKeys(s.links),
		Run:          sortedKeys(s.run),
		Truncated:    s.truncated,
	}
}

func runBundleSetup(ctx context.Context, opts SetupOptions, layout ProjectLayout) (bool, error) {
	st, err := loadBundleSetupState(opts.WorkDir)
	if err != nil {
		return false, err
	}
	steps := opts.Steps
	if steps == nil {
		steps = []SetupStep{}
	}
	hash := setupStepsHash(steps)
	if len(steps) == 0 {
		if st.Done && st.Hash == hash {
			ready, err := bundleReposPrepared(ctx, opts.WorkDir, layout.Repositories, hash)
			if err != nil {
				return false, err
			}
			if ready {
				return false, nil
			}
		}
		st.Done, st.Hash = true, hash
		if err := saveBundleSetupState(opts.WorkDir, st); err != nil {
			return false, err
		}
		if err := saveBundleRepoStates(ctx, opts.WorkDir, layout.Repositories, true, hash); err != nil {
			return false, err
		}
		return false, nil
	}
	if !opts.Force && st.Done && st.Hash == hash {
		ready, err := bundleReposPrepared(ctx, opts.WorkDir, layout.Repositories, hash)
		if err != nil {
			return false, err
		}
		if ready {
			return false, nil
		}
	}

	repos := layout.Repositories
	tracked := make(map[string]map[string]bool, len(repos))
	for _, name := range repos {
		repoDir := filepath.Join(opts.WorkDir, name)
		tr, err := trackedSetupFiles(ctx, repoDir)
		if err != nil {
			return false, fmt.Errorf("repository %s: %w", name, err)
		}
		tracked[name] = tr
	}

	known := make(map[string]bool)
	for _, p := range normalizePathList(st.Paths) {
		if isBundleSetupInternalPath(p) {
			continue
		}
		if repo, rel, inside, root := splitBundleRepoPath(p, repos); inside {
			if root || setupPathConflictsWithTracked(rel, tracked[repo]) {
				continue
			}
		}
		known[p] = true
	}

	resolved := make([]bundleStepResolution, len(steps))
	for i, step := range steps {
		if step.Kind != SetupCopy && step.Kind != SetupLink {
			continue
		}
		clean, err := validateSetupPath(step.Path)
		if err != nil {
			return false, err
		}
		if isBundleSetupInternalPath(clean) {
			return false, fmt.Errorf("worktree_setup[%d]: path %q is reserved for bundle setup state", i, step.Path)
		}
		r := bundleStepResolution{clean: clean}
		if repo, rel, inside, root := splitBundleRepoPath(clean, repos); inside {
			if root || setupPathConflictsWithTracked(rel, tracked[repo]) {
				r.conflict = true
			}
		}
		resolved[i] = r
		if !r.conflict {
			known[clean] = true
		}
	}

	state := newBundleOutsideState(st.Bundle, repos)

	hasRun := false
	for _, step := range steps {
		if step.Kind == SetupRun {
			hasRun = true
			break
		}
	}

	preCommits := make(map[string]string, len(repos))
	var before map[string]outsideBefore
	if hasRun {
		repoExcludes := make(map[string][]string, len(repos))
		for _, name := range repos {
			repoExcludes[name] = bundleRepoExcludesFromKnown(known, tracked, name)
		}
		for _, name := range repos {
			repoDir := filepath.Join(opts.WorkDir, name)
			pre, err := checkpoint.TakeWithOptions(ctx, repoDir, checkpoint.TakeOptions{
				Message:  "shepherd worktree setup pre",
				Excludes: repoExcludes[name],
			})
			if err != nil {
				return false, fmt.Errorf("repository %s: snapshot worktree before setup: %w", name, err)
			}
			preCommits[name] = pre.Commit
		}
		preOutside, preTruncated, err := scanOutsideTree(layout, opts.WorkDir, maxBundleOutsideScanEntries)
		if err != nil {
			return false, fmt.Errorf("scan bundle outside folders before setup: %w", err)
		}
		if preTruncated {
			state.truncated = true
		}
		before = make(map[string]outsideBefore, len(preOutside))
		for p, ent := range preOutside {
			before[p] = outsideBefore{ent, !ent.isDir && !state.setupOwns(p, ent)}
		}
	}

	var stepErr error
	for i, step := range steps {
		n := len(steps)
		prefix := fmt.Sprintf("🧰 worktree setup: [%d/%d] %s", i+1, n, step.Kind)
		switch step.Kind {
		case SetupCopy, SetupLink:
			r := resolved[i]
			exists, err := setupSourceExists(opts.ProjectDir, r.clean)
			if err != nil {
				stepErr = err
			} else if !exists {
				emitSetupLine(opts.Emit, "🧰 worktree setup: [%d/%d] %s %s skipped (source not found)", i+1, n, step.Kind, r.clean)
				continue
			} else if r.conflict {
				emitSetupLine(opts.Emit, "🧰 worktree setup: [%d/%d] %s %s skipped (already in the worktree from the project folder snapshot)", i+1, n, step.Kind, r.clean)
				continue
			} else {
				emitSetupLine(opts.Emit, "%s %s", prefix, r.clean)
				if step.Kind == SetupCopy {
					written, copyErr := copySetupPathReporting(opts.ProjectDir, opts.WorkDir, r.clean)
					stepErr = copyErr
					if recErr := recordBundleCopy(state, before, opts.WorkDir, r.clean, written, repos); recErr != nil {
						if stepErr == nil {
							stepErr = recErr
						} else {
							stepErr = fmt.Errorf("%w; %v", stepErr, recErr)
						}
					}
				} else {
					stepErr = linkSetupPath(opts.ProjectDir, opts.WorkDir, r.clean)
					if stepErr == nil {
						recordBundleLink(state, before, r.clean, repos)
					}
				}
			}
		case SetupRun:
			emitSetupLine(opts.Emit, "%s %s", prefix, step.Command)
			timeout := DefaultSetupTimeout
			if step.TimeoutSeconds > 0 {
				timeout = time.Duration(step.TimeoutSeconds) * time.Second
			}
			stepErr = runSetupCommand(ctx, opts, step.Command, timeout)
		}
		if stepErr != nil {
			if !errors.Is(stepErr, ErrSetupStopped) {
				emitSetupLine(opts.Emit, "🧰 worktree setup failed at step %d/%d (%s): %v", i+1, n, step.Kind, stepErr)
				stepErr = fmt.Errorf("worktree setup failed at step %d/%d (%s): %w", i+1, n, step.Kind, stepErr)
			}
			break
		}
	}

	if hasRun {
		repoExcludes := make(map[string][]string, len(repos))
		for _, name := range repos {
			repoExcludes[name] = bundleRepoExcludesFromKnown(known, tracked, name)
		}
		var trackedChanged map[string]bool
		for _, name := range repos {
			repoDir := filepath.Join(opts.WorkDir, name)
			post, err := checkpoint.TakeWithOptions(ctx, repoDir, checkpoint.TakeOptions{
				Message:  "shepherd worktree setup post",
				Excludes: repoExcludes[name],
			})
			if err != nil {
				if stepErr == nil {
					stepErr = fmt.Errorf("repository %s: snapshot worktree after setup: %w", name, err)
				}
				continue
			}
			_, relPrefix, probeErr := checkpoint.Probe(ctx, repoDir)
			if probeErr != nil {
				if stepErr == nil {
					stepErr = fmt.Errorf("repository %s: %w", name, probeErr)
				}
				continue
			}
			changes, err := checkpoint.Changes(ctx, repoDir, preCommits[name], post.Commit)
			if err != nil {
				if stepErr == nil {
					stepErr = fmt.Errorf("repository %s: list worktree setup outputs: %w", name, err)
				}
				continue
			}
			for _, ch := range changes {
				for _, raw := range []string{ch.OldPath, ch.Path} {
					p := changePathRelative(raw, relPrefix)
					if p == "" {
						continue
					}
					if tracked[name][p] {
						if trackedChanged == nil {
							trackedChanged = make(map[string]bool)
						}
						trackedChanged[name+"/"+p] = true
					} else {
						known[name+"/"+p] = true
					}
				}
			}
		}

		postOutside, postTruncated, err := scanOutsideTree(layout, opts.WorkDir, maxBundleOutsideScanEntries)
		if err != nil {
			if stepErr == nil {
				stepErr = fmt.Errorf("scan bundle outside folders after setup: %w", err)
			}
		} else {
			if postTruncated {
				state.truncated = true
			}
			classifyRunOutsideChanges(state, before, postOutside, known)
		}
		if len(trackedChanged) > 0 {
			trackedErr := fmt.Errorf("setup changed tracked file(s) in the worktree baseline tree: %s", strings.Join(sortedKeys(trackedChanged), ", "))
			emitSetupLine(opts.Emit, "🧰 worktree setup: %v", trackedErr)
			if stepErr == nil {
				stepErr = trackedErr
			} else {
				stepErr = fmt.Errorf("%w; %v", stepErr, trackedErr)
			}
		}
	}

	st.Paths = sortedKeys(known)
	st.Bundle = state.manifest(opts.WorkDir)
	st.Hash = hash
	st.Done = stepErr == nil
	if err := saveBundleSetupState(opts.WorkDir, st); err != nil {
		if stepErr == nil {
			return true, err
		}
	}
	if err := saveBundleRepoStates(ctx, opts.WorkDir, repos, st.Done, hash); err != nil {
		if stepErr == nil {
			return true, err
		}
	}
	if stepErr != nil {
		return true, stepErr
	}
	emitSetupLine(opts.Emit, "🧰 worktree setup complete (%d steps)", len(steps))
	return true, nil
}

func recordBundleCopy(state *bundleOutsideState, before map[string]outsideBefore, workDir, root string, written, repos []string) error {
	if len(written) == 0 {
		return nil
	}
	for _, p := range written {
		delete(before, p)
		delete(state.run, p)
		delete(state.links, p)
	}
	delete(state.links, root)
	if !outsideBundleRepos(root, repos) {
		return nil
	}
	for _, p := range written {
		if _, recorded := state.copyDigests[p]; !recorded && len(state.copyDigests) >= maxBundleOutsideScanEntries {
			state.cappedCopies[root] = true
			state.truncated = true
			continue
		}
		digest, ok, err := bundleFileDigest(workDir, p)
		if err != nil {
			return err
		}
		if ok {
			state.copyDigests[p] = digest
		}
	}
	return nil
}

func recordBundleLink(state *bundleOutsideState, before map[string]outsideBefore, rel string, repos []string) {
	dropUnderBundlePath(before, rel)
	dropUnderBundlePath(state.copyDigests, rel)
	dropUnderBundlePath(state.cappedCopies, rel)
	dropUnderBundlePath(state.run, rel)
	dropUnderBundlePath(state.links, rel)
	if outsideBundleRepos(rel, repos) {
		state.links[rel] = true
	}
}

func classifyRunOutsideChanges(state *bundleOutsideState, before map[string]outsideBefore, after map[string]outsideEntry, known map[string]bool) {
	for p, ent := range after {
		was, existed := before[p]
		switch {
		case ent.isDir:
			if !was.isDir {
				known[p] = true
			}
		case was.byConversation, existed && was.outsideEntry == ent, state.links[p] && isSymlinkEntry(ent):
		default:
			known[p] = true
			if _, copied := state.copyDigests[p]; copied {
				state.copyDigests[p] = ent.digest
			} else {
				state.run[p] = true
			}
		}
	}
}

func bundleReposPrepared(ctx context.Context, workDir string, repos []string, hash string) (bool, error) {
	for _, name := range repos {
		st, err := loadSetupState(ctx, filepath.Join(workDir, name))
		if err != nil {
			return false, fmt.Errorf("repository %s: %w", name, err)
		}
		if !st.Done || st.Hash != hash {
			return false, nil
		}
	}
	return true, nil
}

func saveBundleRepoStates(ctx context.Context, workDir string, repos []string, done bool, hash string) error {
	for _, name := range repos {
		st := setupState{Done: done, Hash: hash}
		if err := saveSetupState(ctx, filepath.Join(workDir, name), st); err != nil {
			return fmt.Errorf("repository %s: %w", name, err)
		}
	}
	return nil
}

func bundleFileDigest(workDir, rel string) (string, bool, error) {
	full := filepath.Join(workDir, filepath.FromSlash(rel))
	info, err := os.Lstat(full)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if info.IsDir() {
		return "", false, nil
	}
	digest, err := outsideEntryDigest(full, info)
	if err != nil {
		return "", false, err
	}
	return digest, true, nil
}

func outsideEntryDigest(full string, info os.FileInfo) (string, error) {
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(full)
		if err != nil {
			return "", fmt.Errorf("read symbolic link %s: %w", full, err)
		}
		return "symlink:" + target, nil
	}
	if !info.Mode().IsRegular() {
		return fmt.Sprintf("mode:%v", info.Mode().Type()), nil
	}
	f, err := os.Open(full)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", full, err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("hash %s: %w", full, err)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

func scanOutsideTree(layout ProjectLayout, bundleRoot string, limit int) (map[string]outsideEntry, bool, error) {
	repos := make(map[string]bool, len(layout.Repositories))
	for _, name := range layout.Repositories {
		repos[name] = true
	}
	entries := make(map[string]outsideEntry)
	truncated := false
	capped := false
	remaining := limit
	var walk func(rel string) error
	walk = func(rel string) error {
		if capped {
			return nil
		}
		dir := bundleRoot
		if rel != "" {
			dir = filepath.Join(bundleRoot, filepath.FromSlash(rel))
		}
		dirEntries, err := os.ReadDir(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if errors.Is(err, os.ErrPermission) {
				truncated = true
				return nil
			}
			return fmt.Errorf("read folder %s: %w", dir, err)
		}
		for _, de := range dirEntries {
			name := de.Name()
			if rel == "" && (repos[name] || name == bundleSetupDirName) {
				continue
			}
			if remaining <= 0 {
				truncated = true
				capped = true
				return nil
			}
			remaining--
			childRel := name
			if rel != "" {
				childRel = rel + "/" + name
			}
			full := filepath.Join(bundleRoot, filepath.FromSlash(childRel))
			info, err := os.Lstat(full)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if errors.Is(err, os.ErrPermission) {
					truncated = true
					continue
				}
				return fmt.Errorf("inspect %s: %w", full, err)
			}
			ent := outsideEntry{isDir: info.IsDir()}
			if !ent.isDir {
				digest, err := outsideEntryDigest(full, info)
				if err != nil {
					if errors.Is(err, os.ErrPermission) {
						truncated = true
						continue
					}
					return err
				}
				ent.digest = digest
			}
			entries[childRel] = ent
			if ent.isDir {
				if err := walk(childRel); err != nil {
					return err
				}
				if capped {
					return nil
				}
			}
		}
		return nil
	}
	if err := walk(""); err != nil {
		return nil, false, err
	}
	return entries, truncated, nil
}

func bundleOutsideReportWithState(layout ProjectLayout, bundleRoot string, st setupState) (OutsideReport, error) {
	entries, truncated, err := scanOutsideTree(layout, bundleRoot, maxBundleOutsideScanEntries)
	if err != nil {
		return OutsideReport{}, err
	}
	state := newBundleOutsideState(st.Bundle, layout.Repositories)
	return state.report(entries, truncated), nil
}

func bundleOutsideReport(layout ProjectLayout, bundleRoot string) (OutsideReport, error) {
	st, err := loadBundleSetupState(bundleRoot)
	if err != nil {
		return OutsideReport{}, err
	}
	return bundleOutsideReportWithState(layout, bundleRoot, st)
}

func checkBundleLeftovers(layout ProjectLayout, bundleRoot string, managedPaths map[string]bool) error {
	st, err := loadBundleSetupState(bundleRoot)
	if err != nil {
		return err
	}
	report, err := bundleOutsideReportWithState(layout, bundleRoot, st)
	if err != nil {
		return fmt.Errorf("scan bundle outside files: %w", err)
	}
	if report.Truncated {
		return fmt.Errorf("%w: %s (outside file scan truncated at %d entries or by an unreadable path)", ErrDirtyWorktree, bundleRoot, maxBundleOutsideScanEntries)
	}
	if len(report.Files) > 0 {
		return fmt.Errorf("%w: %s", ErrDirtyWorktree, filepath.Join(bundleRoot, filepath.FromSlash(report.Files[0])))
	}
	outsideSetup := make([]string, 0)
	for _, p := range normalizePathList(st.Paths) {
		if isBundleSetupInternalPath(p) {
			continue
		}
		if _, _, inside, _ := splitBundleRepoPath(p, layout.Repositories); inside {
			continue
		}
		outsideSetup = append(outsideSetup, p)
	}
	entries, err := os.ReadDir(bundleRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read bundle folder %s: %w", bundleRoot, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == bundleSetupDirName {
			continue
		}
		child := filepath.Join(bundleRoot, name)
		if managedPaths[evalWithMissing(child)] {
			continue
		}
		covered := false
		for _, p := range outsideSetup {
			if p == name || strings.HasPrefix(p, name+"/") {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		if pathHasContent(child) {
			return fmt.Errorf("%w: %s", ErrDirtyWorktree, child)
		}
	}
	return nil
}

// OutsideChanges reports files outside a repository bundle's repositories that
// a conversation created or changed after a copy step, with project-folder
// paths (#60). The result leaves out unchanged copies, link paths (while they
// are still symbolic links) and run-step outputs, and sets Truncated when the
// current bounded scan or any setup scan or record hit its entry limit or
// could not read a folder or file because of permissions. A single-repository
// project (or a folder that is not a bundle) returns an empty report. The
// caller warns before closing or merging because these files are never merged.
//
// Example:
//
//	report, err := m.OutsideChanges(ctx, projectDir, "thread-12")
//	// report.Files: ["docker-compose.yml", "notes/new.txt"]
//	// report.Truncated: true when the scan stopped at its entry limit
func (m Manager) OutsideChanges(ctx context.Context, projectDir, key string) (OutsideReport, error) {
	if projectDir == "" {
		return OutsideReport{}, errors.New("worktree: project directory is required")
	}
	layout, err := Classify(ctx, projectDir)
	if err != nil {
		return OutsideReport{}, err
	}
	if layout.Kind != ProjectRepositoryBundle {
		return OutsideReport{Files: []string{}}, nil
	}
	root, err := m.root()
	if err != nil {
		return OutsideReport{}, err
	}
	if err := validateKey(key); err != nil {
		return OutsideReport{}, err
	}
	wt, err := m.findBundle(ctx, root, projectDir, layout, key)
	if err != nil {
		return OutsideReport{}, err
	}
	return bundleOutsideReport(layout, wt.Root)
}
