package worktree

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agurrrrr/shepherd/internal/checkpoint"
	"github.com/agurrrrr/shepherd/internal/embedded"
	"github.com/agurrrrr/shepherd/internal/envutil"
)

// SetupKind is the kind of one worktree preparation step (#23).
type SetupKind string

const (
	// SetupCopy copies a file or folder from the project folder to the same
	// relative path in the worktree.
	SetupCopy SetupKind = "copy"
	// SetupLink creates a symbolic link in the worktree pointing at the
	// project folder's path.
	SetupLink SetupKind = "link"
	// SetupRun runs a shell command in the worktree's execution folder.
	SetupRun SetupKind = "run"
)

// MaxSetupSteps caps the number of preparation steps per project so a bad
// configuration cannot make every worktree creation run forever.
const MaxSetupSteps = 20

// DefaultSetupTimeout is the limit for one run step when TimeoutSeconds is 0.
// Five minutes covers a typical npm ci/build on a small project while still
// ending a hung command before the task queue stalls.
const DefaultSetupTimeout = 5 * time.Minute

// MaxSetupTimeoutSeconds is the largest allowed per-step timeout.
const MaxSetupTimeoutSeconds = 3600

// SetupStep is one preparation step stored on the project (worktree_setup).
type SetupStep struct {
	Kind           SetupKind `json:"kind"`
	Path           string    `json:"path,omitempty"`
	Command        string    `json:"command,omitempty"`
	TimeoutSeconds int       `json:"timeout_seconds,omitempty"`
}

// ErrSetupStopped reports that the task was stopped while a run step was
// executing.
var ErrSetupStopped = errors.New("worktree setup stopped")

// SetupOptions describes one preparation run.
type SetupOptions struct {
	ProjectDir string
	WorkDir    string
	Steps      []SetupStep
	TaskID     int
	// Slot and ThreadID identify the run for the run steps' environment
	// (#25): SHEPHERD_SLOT and SHEPHERD_THREAD_ID. Zero when unknown (a manual
	// rerun has no task or slot).
	Slot     int
	ThreadID int
	Emit     func(string)
	Stop     <-chan struct{}
	// Force reruns the steps even when the worktree already recorded a
	// completed run for the same step list.
	Force bool
}

// ValidateSetupSteps checks the step list shape and, when projectDir is
// non-empty, that copy/link source paths stay inside the project folder
// (including through existing symbolic links).
func ValidateSetupSteps(steps []SetupStep, projectDir string) error {
	if len(steps) > MaxSetupSteps {
		return fmt.Errorf("worktree_setup has %d steps (limit %d)", len(steps), MaxSetupSteps)
	}
	for i, step := range steps {
		prefix := fmt.Sprintf("worktree_setup[%d]", i)
		switch step.Kind {
		case SetupCopy, SetupLink:
			if step.Path == "" {
				return fmt.Errorf("%s: path is required for %s", prefix, step.Kind)
			}
			clean, err := validateSetupPath(step.Path)
			if err != nil {
				return fmt.Errorf("%s: %w", prefix, err)
			}
			if step.Command != "" {
				return fmt.Errorf("%s: command is not allowed for %s", prefix, step.Kind)
			}
			if step.TimeoutSeconds != 0 {
				return fmt.Errorf("%s: timeout_seconds is only allowed for run", prefix)
			}
			if projectDir != "" {
				if err := checkSetupSourceInside(projectDir, clean); err != nil {
					return fmt.Errorf("%s: %w", prefix, err)
				}
			}
		case SetupRun:
			if strings.TrimSpace(step.Command) == "" {
				return fmt.Errorf("%s: command is required for run", prefix)
			}
			if strings.ContainsRune(step.Command, 0) {
				return fmt.Errorf("%s: command contains a NUL byte", prefix)
			}
			if step.Path != "" {
				return fmt.Errorf("%s: path is not allowed for run", prefix)
			}
			if step.TimeoutSeconds < 0 || step.TimeoutSeconds > MaxSetupTimeoutSeconds {
				return fmt.Errorf("%s: timeout_seconds must be between 0 and %d", prefix, MaxSetupTimeoutSeconds)
			}
		default:
			return fmt.Errorf("%s: unknown kind %q (want copy, link or run)", prefix, step.Kind)
		}
	}
	return nil
}

func validateSetupPath(raw string) (string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", errors.New("path contains a NUL byte")
	}
	if strings.Contains(raw, `\`) {
		return "", fmt.Errorf("path %q must use forward slashes", raw)
	}
	if strings.HasPrefix(raw, "/") || filepath.IsAbs(raw) || hasWindowsDrive(raw) {
		return "", fmt.Errorf("path %q must be relative to the project folder", raw)
	}
	for _, part := range strings.Split(raw, "/") {
		if part == ".." {
			return "", fmt.Errorf("path %q must not contain ..", raw)
		}
	}
	clean := path.Clean(raw)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("path %q must name a path inside the project folder", raw)
	}
	for _, part := range strings.Split(clean, "/") {
		if strings.EqualFold(part, ".git") {
			return "", fmt.Errorf("path %q must not touch .git", raw)
		}
	}
	return clean, nil
}

func hasWindowsDrive(p string) bool {
	return len(p) >= 2 && p[1] == ':' &&
		((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z'))
}

func checkSetupSourceInside(projectDir, rel string) error {
	rootReal, err := filepath.EvalSymlinks(projectDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("resolve project folder: %w", err)
	}
	cur := rootReal
	for _, part := range strings.Split(rel, "/") {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("check path %q: %w", rel, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			resolved, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return fmt.Errorf("resolve symlink %q: %w", rel, err)
			}
			if !pathInside(rootReal, resolved) {
				return fmt.Errorf("path %q escapes the project folder through a symbolic link", rel)
			}
			cur = resolved
		}
	}
	return nil
}

func pathInside(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

type setupState struct {
	Done   bool                 `json:"done"`
	Hash   string               `json:"hash,omitempty"`
	Paths  []string             `json:"paths,omitempty"`
	Bundle *setupBundleManifest `json:"bundle,omitempty"`
}

func setupStatePath(ctx context.Context, workDir string) (string, error) {
	out, err := checkpoint.GitOutput(ctx, workDir, nil, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", fmt.Errorf("resolve worktree git dir: %w", err)
	}
	dir := strings.TrimSpace(string(out))
	if dir == "" {
		return "", errors.New("resolve worktree git dir: empty path")
	}
	return filepath.Join(dir, "shepherd-setup.json"), nil
}

func loadSetupState(ctx context.Context, workDir string) (setupState, error) {
	file, err := setupStatePath(ctx, workDir)
	if err != nil {
		return setupState{}, err
	}
	return loadSetupStateFile(file)
}

func loadSetupStateFile(file string) (setupState, error) {
	b, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return setupState{}, nil
	}
	if err != nil {
		return setupState{}, fmt.Errorf("read worktree setup state: %w", err)
	}
	var st setupState
	if err := json.Unmarshal(b, &st); err != nil {
		return setupState{}, fmt.Errorf("decode worktree setup state: %w", err)
	}
	return st, nil
}

func saveSetupState(ctx context.Context, workDir string, st setupState) error {
	file, err := setupStatePath(ctx, workDir)
	if err != nil {
		return err
	}
	return writeSetupStateFile(file, st)
}

func writeSetupStateFile(file string, st setupState) error {
	st.Paths = normalizePathList(st.Paths)
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("encode worktree setup state: %w", err)
	}
	if err := os.WriteFile(file, append(b, '\n'), 0o644); err != nil {
		return fmt.Errorf("write worktree setup state: %w", err)
	}
	return nil
}

func setupExcludes(ctx context.Context, workDir string) []string {
	st, err := loadSetupState(ctx, workDir)
	if err != nil {
		return nil
	}
	return filterSetupExcludes(ctx, workDir, st.Paths)
}

func filterSetupExcludes(ctx context.Context, workDir string, paths []string) []string {
	paths = normalizePathList(paths)
	if len(paths) == 0 {
		return nil
	}
	tracked, err := trackedSetupFiles(ctx, workDir)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if setupPathConflictsWithTracked(p, tracked) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// trackedSetupFiles lists the paths in the worktree baseline tree, relative to
// workDir. A path in this set is a baseline file: setup outputs must never hide
// it from snapshots, dirty checks or merges.
func trackedSetupFiles(ctx context.Context, workDir string) (map[string]bool, error) {
	treeish := "HEAD"
	if out, err := checkpoint.GitOutput(ctx, workDir, nil, nil, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
		branch := strings.TrimSpace(string(out))
		if strings.HasPrefix(branch, branchPrefix) {
			ref := baselineRef(strings.TrimPrefix(branch, branchPrefix))
			if _, ok := checkpoint.ResolveRef(ctx, workDir, ref); ok {
				treeish = ref
			}
		}
	}
	out, err := checkpoint.GitOutput(ctx, workDir, nil, nil, "ls-tree", "-r", "--name-only", "-z", treeish, "--", ".")
	if err != nil {
		return nil, fmt.Errorf("list tracked files in worktree baseline: %w", err)
	}
	tracked := make(map[string]bool)
	for _, p := range strings.Split(string(out), "\x00") {
		if p == "" {
			continue
		}
		tracked[p] = true
	}
	return tracked, nil
}

// setupPathConflictsWithTracked reports whether rel is a tracked baseline path
// or a folder that contains one.
func setupPathConflictsWithTracked(rel string, tracked map[string]bool) bool {
	if tracked[rel] {
		return true
	}
	prefix := rel + "/"
	for p := range tracked {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

func normalizePathList(paths []string) []string {
	seen := make(map[string]bool, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		p = path.Clean(strings.TrimSpace(strings.ReplaceAll(p, `\`, "/")))
		if p == "" || p == "." || p == ".." || strings.HasPrefix(p, "../") || strings.HasPrefix(p, "/") {
			continue
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func setupStepsHash(steps []SetupStep) string {
	if steps == nil {
		steps = []SetupStep{}
	}
	b, _ := json.Marshal(steps)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func emitSetupLine(emit func(string), format string, args ...interface{}) {
	if emit != nil {
		emit(fmt.Sprintf(format, args...) + "\n")
	}
}

// RunSetup runs the project's preparation steps in the worktree. It skips the
// steps when the worktree already recorded a completed run for the same step
// list unless Force is set. A failed run leaves Done false so the next task
// reruns every step from the beginning. Only paths outside the worktree
// baseline tree are recorded in the worktree's git admin directory and excluded
// from worktree snapshots and merges. A copy/link target already in the
// baseline tree is skipped with a log line and left out of the excludes, so it
// keeps merging like any other baseline file; a run change that touches a
// baseline path fails the setup with that path in the reason.
//
// For a repository bundle WorkDir is the bundle folder: copy and link paths are
// relative to ProjectDir and land at the same relative path in the bundle
// (inside a repository worktree or outside every repository), and run steps
// execute in the bundle folder. The state file lives in the bundle's
// .shepherd-setup folder and is removed with the bundle; each repository
// worktree also keeps its own completion record in its git admin directory so
// a recreated or newly added repository reruns the steps. Paths inside a
// repository are excluded from that repository's snapshots and merges.
func RunSetup(ctx context.Context, opts SetupOptions) (bool, error) {
	if opts.WorkDir == "" {
		return false, errors.New("worktree setup: work directory is required")
	}
	if opts.ProjectDir == "" {
		return false, errors.New("worktree setup: project directory is required")
	}
	if err := ValidateSetupSteps(opts.Steps, opts.ProjectDir); err != nil {
		return false, err
	}
	if layout, err := Classify(ctx, opts.ProjectDir); err == nil && layout.Kind == ProjectRepositoryBundle {
		return runBundleSetup(ctx, opts, layout)
	}
	st, err := loadSetupState(ctx, opts.WorkDir)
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
			return false, nil
		}
		st.Done, st.Hash = true, hash
		if err := saveSetupState(ctx, opts.WorkDir, st); err != nil {
			return false, err
		}
		return false, nil
	}
	if !opts.Force && st.Done && st.Hash == hash {
		return false, nil
	}
	tracked, err := trackedSetupFiles(ctx, opts.WorkDir)
	if err != nil {
		return false, err
	}

	known := make(map[string]bool, len(st.Paths))
	for _, p := range normalizePathList(st.Paths) {
		if setupPathConflictsWithTracked(p, tracked) {
			continue
		}
		known[p] = true
	}
	for _, step := range steps {
		if step.Kind == SetupCopy || step.Kind == SetupLink {
			clean, err := validateSetupPath(step.Path)
			if err != nil {
				return false, err
			}
			if setupPathConflictsWithTracked(clean, tracked) {
				continue
			}
			known[clean] = true
		}
	}
	knownList := sortedKeys(known)

	hasRun := false
	for _, step := range steps {
		if step.Kind == SetupRun {
			hasRun = true
			break
		}
	}

	var preCommit string
	if hasRun {
		pre, err := checkpoint.TakeWithOptions(ctx, opts.WorkDir, checkpoint.TakeOptions{
			Message:  "shepherd worktree setup pre",
			Excludes: knownList,
		})
		if err != nil {
			return false, fmt.Errorf("snapshot worktree before setup: %w", err)
		}
		preCommit = pre.Commit
	}

	var stepErr error
	for i, step := range steps {
		n := len(steps)
		prefix := fmt.Sprintf("🧰 worktree setup: [%d/%d] %s", i+1, n, step.Kind)
		switch step.Kind {
		case SetupCopy:
			clean, _ := validateSetupPath(step.Path)
			exists, err := setupSourceExists(opts.ProjectDir, clean)
			if err != nil {
				stepErr = err
			} else if !exists {
				emitSetupLine(opts.Emit, "🧰 worktree setup: [%d/%d] copy %s skipped (source not found)", i+1, n, clean)
				continue
			} else if setupPathConflictsWithTracked(clean, tracked) {
				emitSetupLine(opts.Emit, "🧰 worktree setup: [%d/%d] copy %s skipped (already in the worktree from the project folder snapshot)", i+1, n, clean)
				continue
			} else {
				emitSetupLine(opts.Emit, "%s %s", prefix, clean)
				stepErr = copySetupPath(opts.ProjectDir, opts.WorkDir, clean)
			}
		case SetupLink:
			clean, _ := validateSetupPath(step.Path)
			exists, err := setupSourceExists(opts.ProjectDir, clean)
			if err != nil {
				stepErr = err
			} else if !exists {
				emitSetupLine(opts.Emit, "🧰 worktree setup: [%d/%d] link %s skipped (source not found)", i+1, n, clean)
				continue
			} else if setupPathConflictsWithTracked(clean, tracked) {
				emitSetupLine(opts.Emit, "🧰 worktree setup: [%d/%d] link %s skipped (already in the worktree from the project folder snapshot)", i+1, n, clean)
				continue
			} else {
				emitSetupLine(opts.Emit, "%s %s", prefix, clean)
				stepErr = linkSetupPath(opts.ProjectDir, opts.WorkDir, clean)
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

	if preCommit != "" {
		post, err := checkpoint.TakeWithOptions(ctx, opts.WorkDir, checkpoint.TakeOptions{
			Message:  "shepherd worktree setup post",
			Excludes: sortedKeys(known),
		})
		if err != nil {
			if stepErr == nil {
				stepErr = fmt.Errorf("snapshot worktree after setup: %w", err)
			}
		} else {
			_, relPrefix, probeErr := checkpoint.Probe(ctx, opts.WorkDir)
			var changes []checkpoint.FileChange
			if probeErr != nil {
				err = probeErr
			} else {
				changes, err = checkpoint.Changes(ctx, opts.WorkDir, preCommit, post.Commit)
			}
			if err != nil {
				if stepErr == nil {
					stepErr = fmt.Errorf("list worktree setup outputs: %w", err)
				}
			} else {
				trackedChanged := make(map[string]bool)
				for _, ch := range changes {
					for _, raw := range []string{ch.OldPath, ch.Path} {
						p := changePathRelative(raw, relPrefix)
						if p == "" {
							continue
						}
						if tracked[p] {
							trackedChanged[p] = true
						} else {
							known[p] = true
						}
					}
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
		}
	}

	st.Paths = sortedKeys(known)
	st.Hash = hash
	st.Done = stepErr == nil
	if err := saveSetupState(ctx, opts.WorkDir, st); err != nil {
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

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// changePathRelative turns a repository-relative diff path from WorkDir into a
// path relative to WorkDir, matching the setup state's path space.
func changePathRelative(raw, prefix string) string {
	if raw == "" {
		return ""
	}
	p := path.Clean(strings.ReplaceAll(raw, `\`, "/"))
	if p == "." || p == ".." || strings.HasPrefix(p, "../") || strings.HasPrefix(p, "/") {
		return ""
	}
	if prefix == "" {
		return p
	}
	prefix = strings.TrimSuffix(prefix, "/") + "/"
	if !strings.HasPrefix(p, prefix) {
		return ""
	}
	return strings.TrimPrefix(p, prefix)
}

func setupSourceExists(projectDir, rel string) (bool, error) {
	src := filepath.Join(projectDir, filepath.FromSlash(rel))
	if _, err := os.Stat(src); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("check setup source %s: %w", rel, err)
	}
	return true, nil
}

func resolvedSetupSource(projectDir, rel string) (string, error) {
	rootReal, err := filepath.EvalSymlinks(projectDir)
	if err != nil {
		return "", fmt.Errorf("resolve project folder: %w", err)
	}
	src := filepath.Join(projectDir, filepath.FromSlash(rel))
	realSrc, err := filepath.EvalSymlinks(src)
	if err != nil {
		return "", fmt.Errorf("resolve setup source %s: %w", rel, err)
	}
	if !pathInside(rootReal, realSrc) {
		return "", fmt.Errorf("setup source %s escapes the project folder", rel)
	}
	return realSrc, nil
}

func secureSetupDest(workDir, rel string) (string, error) {
	rootAbs, err := filepath.Abs(workDir)
	if err != nil {
		return "", fmt.Errorf("resolve worktree folder: %w", err)
	}
	rootReal, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		return "", fmt.Errorf("resolve worktree folder: %w", err)
	}
	parts := strings.Split(rel, "/")
	cur := rootReal
	for i, part := range parts {
		next := filepath.Join(cur, part)
		if i == len(parts)-1 {
			return next, nil
		}
		info, err := os.Lstat(next)
		if errors.Is(err, os.ErrNotExist) {
			if err := os.Mkdir(next, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
				return "", fmt.Errorf("create setup folder %s: %w", rel, err)
			}
			cur = next
			continue
		}
		if err != nil {
			return "", fmt.Errorf("check setup destination %s: %w", rel, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			resolved, err := filepath.EvalSymlinks(next)
			if err != nil {
				return "", fmt.Errorf("resolve setup destination %s: %w", rel, err)
			}
			if !pathInside(rootReal, resolved) {
				return "", fmt.Errorf("setup destination %s escapes the worktree through a symbolic link", rel)
			}
			cur = resolved
			continue
		}
		if !info.IsDir() {
			return "", fmt.Errorf("setup destination parent %s is not a folder", rel)
		}
		cur = next
	}
	return filepath.Join(rootReal, filepath.FromSlash(rel)), nil
}

func copySetupPath(projectDir, workDir, rel string) error {
	_, err := copySetupPathReporting(projectDir, workDir, rel)
	return err
}

func copySetupPathReporting(projectDir, workDir, rel string) ([]string, error) {
	realSrc, err := resolvedSetupSource(projectDir, rel)
	if err != nil {
		return nil, err
	}
	rootReal, err := filepath.EvalSymlinks(projectDir)
	if err != nil {
		return nil, fmt.Errorf("resolve project folder: %w", err)
	}
	dest, err := secureSetupDest(workDir, rel)
	if err != nil {
		return nil, err
	}
	workReal, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		return nil, fmt.Errorf("resolve worktree folder: %w", err)
	}
	var written []string
	err = copySetupEntry(realSrc, dest, rootReal, 0, func(dst string) {
		if r, relErr := filepath.Rel(workReal, dst); relErr == nil {
			written = append(written, filepath.ToSlash(r))
		}
	})
	sort.Strings(written)
	return written, err
}

func copySetupEntry(src, dst, projectRoot string, depth int, record func(string)) error {
	if depth > 32 {
		return errors.New("copy setup source is nested too deeply (symbolic link loop?)")
	}
	info, err := os.Lstat(src)
	if err != nil {
		return fmt.Errorf("read setup source: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		resolved, err := filepath.EvalSymlinks(src)
		if err != nil {
			return fmt.Errorf("resolve setup source symlink: %w", err)
		}
		if !pathInside(projectRoot, resolved) {
			return fmt.Errorf("setup source symlink escapes the project folder")
		}
		return copySetupEntry(resolved, dst, projectRoot, depth+1, record)
	}
	if info.IsDir() {
		if dstInfo, err := os.Lstat(dst); err == nil {
			if dstInfo.Mode()&os.ModeSymlink != 0 || !dstInfo.IsDir() {
				if err := os.Remove(dst); err != nil {
					return fmt.Errorf("replace setup destination: %w", err)
				}
				if err := os.Mkdir(dst, info.Mode().Perm()); err != nil {
					return fmt.Errorf("create setup destination folder: %w", err)
				}
			}
		} else if errors.Is(err, os.ErrNotExist) {
			if err := os.Mkdir(dst, info.Mode().Perm()); err != nil {
				return fmt.Errorf("create setup destination folder: %w", err)
			}
		} else {
			return fmt.Errorf("check setup destination: %w", err)
		}
		entries, err := os.ReadDir(src)
		if err != nil {
			return fmt.Errorf("list setup source folder: %w", err)
		}
		for _, entry := range entries {
			if err := copySetupEntry(filepath.Join(src, entry.Name()), filepath.Join(dst, entry.Name()), projectRoot, depth+1, record); err != nil {
				return err
			}
		}
		return nil
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("setup source %s is not a regular file or folder", src)
	}
	if dstInfo, err := os.Lstat(dst); err == nil {
		if dstInfo.IsDir() {
			return fmt.Errorf("setup destination %s is a folder, cannot copy a file over it", dst)
		}
		if dstInfo.Mode()&os.ModeSymlink != 0 {
			if err := os.Remove(dst); err != nil {
				return fmt.Errorf("replace setup destination link: %w", err)
			}
		}
	}
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open setup source: %w", err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return fmt.Errorf("create setup destination file: %w", err)
	}
	if record != nil {
		record(dst)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return fmt.Errorf("copy setup file: %w", err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("close setup destination file: %w", err)
	}
	return nil
}

func linkSetupPath(projectDir, workDir, rel string) error {
	realSrc, err := resolvedSetupSource(projectDir, rel)
	if err != nil {
		return err
	}
	dest, err := secureSetupDest(workDir, rel)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(dest); err == nil {
		if err := os.RemoveAll(dest); err != nil {
			return fmt.Errorf("replace setup link destination %s: %w", rel, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("check setup link destination %s: %w", rel, err)
	}
	if err := os.Symlink(realSrc, dest); err != nil {
		if runtime.GOOS == "windows" {
			return fmt.Errorf("create symbolic link %s (on Windows, symbolic links require Developer Mode or administrator privileges): %w", rel, err)
		}
		return fmt.Errorf("create symbolic link %s: %w", rel, err)
	}
	return nil
}

// setupEmitWriter serializes stdout and stderr of one run step into emit. The
// same pointer is used for both streams so concurrent pipe readers cannot
// interleave or race inside the caller's output collector.
type setupEmitWriter struct {
	mu   sync.Mutex
	emit func(string)
}

func (w *setupEmitWriter) Write(p []byte) (int, error) {
	if w.emit != nil && len(p) > 0 {
		w.mu.Lock()
		w.emit(string(p))
		w.mu.Unlock()
	}
	return len(p), nil
}

func runSetupCommand(ctx context.Context, opts SetupOptions, command string, timeout time.Duration) error {
	stepCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd, cleanup, err := embedded.NewShellCommand(stepCtx, command, opts.WorkDir)
	if err != nil {
		return err
	}
	defer cleanup()
	envutil.SetCleanEnv(cmd)
	// The run steps see the same identity variables as the agent's own shell
	// (#25): the setup belongs to the task's slot and thread, and runs in the
	// worktree.
	for _, pair := range envutil.ShepherdTaskEnv(opts.TaskID, opts.Slot, opts.ThreadID, opts.ProjectDir, opts.WorkDir) {
		cmd.Env = append(cmd.Env, pair[0]+"="+pair[1])
	}
	if opts.Emit != nil {
		w := &setupEmitWriter{emit: opts.Emit}
		cmd.Stdout = w
		cmd.Stderr = w
	} else {
		cmd.Stdout = io.Discard
		cmd.Stderr = io.Discard
	}

	var stopped atomic.Bool
	done := make(chan struct{})
	if opts.Stop != nil {
		go func() {
			select {
			case <-opts.Stop:
				stopped.Store(true)
				cancel()
			case <-stepCtx.Done():
			case <-done:
			}
		}()
	}
	runErr := cmd.Run()
	close(done)
	if stopped.Load() || channelClosed(opts.Stop) {
		return ErrSetupStopped
	}
	if runErr == nil {
		return nil
	}
	if errors.Is(stepCtx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("timed out after %s", timeout)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return runErr
}

func channelClosed(ch <-chan struct{}) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}
