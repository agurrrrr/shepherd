package queue

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/agurrrrr/shepherd/ent"
	enttask "github.com/agurrrrr/shepherd/ent/task"
	entThread "github.com/agurrrrr/shepherd/ent/thread"
	"github.com/agurrrrr/shepherd/internal/checkpoint"
	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/worktree"
)

// Thread merge-state transitions (one table, #18/#19):
//
//	from      event                                   to        merge_detail
//	none      run succeeds, Merge applied changes     merged    —
//	none      run succeeds, nothing to merge          none      —
//	none      Sync or Merge conflicted                conflict  conflicting files
//	merged    run fails or stops, worktree dirty      pending   —
//	none      run fails or stops, worktree dirty      pending   —
//	pending   run succeeds, Merge applied changes     merged    —
//	pending   Sync or Merge conflicted                conflict  conflicting files
//	conflict  resolve: markers merged, task created   pending   —
//	conflict  Merge succeeded                         merged    —
//	conflict  Merge found nothing left to apply       none      —
//	conflict  merge attempt still conflicts           conflict  conflicting files
//	conflict  Merge or Sync conflicted                conflict  conflicting files
//	conflict  discard: worktree and branch removed    none      —
//
// A thread in conflict state is not dispatched: its tasks wait until the
// conflict is resolved. `resolve` creates a priority resolution task and
// moves the thread to pending so that task runs first; a resolution run that
// conflicts again returns to conflict and is not re-queued automatically.

// threadWorktreeKey is the worktree (and branch shepherd/<key>) of a thread.
func threadWorktreeKey(threadID int) string {
	return fmt.Sprintf("thread-%d", threadID)
}

// projectWorktreeManager returns the manager for a project folder's existing
// worktrees. Its root sits beside the project folder when that folder exists
// (<parent>/<project>.worktrees, docs/parallel-worktrees.md); otherwise it is
// the config directory. It never creates the root folder.
func projectWorktreeManager(projectDir string) worktree.Manager {
	return worktree.ManagerForProject(projectDir, filepath.Join(config.GetConfigDir(), "worktrees"))
}

// newProjectWorktreeManager returns the manager to add a missing worktree
// with. Its root sits beside the project folder when that folder exists or
// can be created; otherwise it falls back to the config directory.
func newProjectWorktreeManager(projectDir string) worktree.Manager {
	return worktree.ManagerForNewWorktree(projectDir, filepath.Join(config.GetConfigDir(), "worktrees"))
}

// setThreadMergeState writes a thread's merge state and detail, then
// announces the change so thread views refresh (thread_updated, #17/#18).
// When the state and detail are already what is requested (a repeated merge
// attempt that still conflicts) it leaves the row and its updated_at alone, so
// the merge_conflict attention fingerprint stays stable. Entering conflict from
// another state calls the one-shot conflict notification hook (#19).
func setThreadMergeState(threadID int, state entThread.MergeState, detail string) {
	ctx := context.Background()
	client := db.Client()
	prev, err := client.Thread.Query().
		Where(entThread.ID(threadID)).
		Select(entThread.FieldMergeState, entThread.FieldMergeDetail).
		Only(ctx)
	if err != nil {
		return
	}
	if prev.MergeState == state && (state != entThread.MergeStateConflict || prev.MergeDetail == detail) {
		return
	}
	update := client.Thread.Update().Where(entThread.ID(threadID))
	switch state {
	case entThread.MergeStateConflict:
		_, _ = update.SetMergeState(state).SetMergeDetail(detail).Save(ctx)
	default:
		_, _ = update.SetMergeState(state).ClearMergeDetail().Save(ctx)
	}
	NotifyThreadUpdated(ctx, client, threadID)
	if state == entThread.MergeStateConflict && prev.MergeState != entThread.MergeStateConflict && mergeConflictHook != nil {
		mergeConflictHook(threadID)
	}
}

// setThreadConflict records a Sync or Merge conflict on the thread.
func setThreadConflict(threadID int, conflicts []string) {
	setThreadMergeState(threadID, entThread.MergeStateConflict, strings.Join(conflicts, "\n"))
}

// clearLostWorktreeMergeState moves a pending or conflict thread to none when
// its missing worktree was recreated from the last merged baseline: the
// unmerged changes that state described are gone and nothing is left to merge.
func clearLostWorktreeMergeState(threadID int) {
	ctx := context.Background()
	client := db.Client()
	th, err := client.Thread.Query().
		Where(entThread.ID(threadID)).
		Select(entThread.FieldMergeState).
		Only(ctx)
	if err != nil {
		log.Printf("[queue] thread #%d lost worktree state check: %v", threadID, err)
		return
	}
	if th.MergeState == entThread.MergeStatePending || th.MergeState == entThread.MergeStateConflict {
		setThreadMergeState(threadID, entThread.MergeStateNone, "")
	}
}

// markThreadPendingIfDirty leaves the thread pending when its worktree still
// holds changes a failed or stopped run did not merge.
func markThreadPendingIfDirty(ctx context.Context, projectDir string, threadID int) {
	dirty, err := projectWorktreeManager(projectDir).Dirty(ctx, projectDir, threadWorktreeKey(threadID))
	if err != nil {
		log.Printf("[queue] thread #%d dirty check: %v", threadID, err)
		return
	}
	if dirty {
		setThreadMergeState(threadID, entThread.MergeStatePending, "")
	}
}

// markThreadsPendingForRecoveredWorktrees leaves every recovered task's thread
// pending when its worktree still holds changes (the daemon died before the
// task could merge them). Called after RecoverStuckTasks.
func markThreadsPendingForRecoveredWorktrees(ctx context.Context, taskIDs []int) {
	if len(taskIDs) == 0 {
		return
	}
	tasks, err := db.Client().Task.Query().
		Where(enttask.IDIn(taskIDs...)).
		WithProject().
		WithThread(func(q *ent.ThreadQuery) { q.Select(entThread.FieldID) }).
		All(ctx)
	if err != nil {
		log.Printf("[queue] recovered worktree check: %v", err)
		return
	}
	for _, t := range tasks {
		if t.Edges.Project == nil || t.Edges.Thread == nil {
			continue
		}
		markThreadPendingIfDirty(ctx, t.Edges.Project.Path, t.Edges.Thread.ID)
	}
}

// recordMergeResult writes a Merge outcome to the thread's merge state and,
// on a successful merge, links every task of the thread whose changes came
// from that worktree to the project-folder snapshots and time.
func recordMergeResult(ctx context.Context, projectDir string, threadID, currentTaskID int, res worktree.Result) {
	switch res.State {
	case worktree.Merged:
		recordMergedThreadTasks(ctx, projectDir, threadID, currentTaskID,
			threadWorktreeKey(threadID), res.Pre, res.Post, res.Repositories)
		setThreadMergeState(threadID, entThread.MergeStateMerged, "")
	case worktree.UpToDate:
		setThreadMergeState(threadID, entThread.MergeStateNone, "")
	case worktree.Conflict:
		setThreadConflict(threadID, res.Conflicts)
	}
}

// mergeWorktreeRun merges a finished run's worktree into the project folder
// and records the outcome on the thread (transition table above). The result
// line goes to the task output; the project folder stays unchanged on conflict.
func mergeWorktreeRun(ctx context.Context, project *ent.Project, threadID int, taskID int, emit func(string)) {
	key := threadWorktreeKey(threadID)
	mgr := projectWorktreeManager(project.Path)
	release := beginProjectMerge(project.Path)
	defer release()
	res, err := mgr.Merge(ctx, worktree.MergeSpec{ProjectDir: project.Path, Key: key})
	if err != nil {
		if emit != nil {
			emit(fmt.Sprintf("🔀 merge into the project folder failed: %v\n", err))
		}
		log.Printf("[queue] task #%d merge into %s: %v", taskID, project.Path, err)
		markThreadPendingIfDirty(ctx, project.Path, threadID)
		return
	}
	recordMergeResult(ctx, project.Path, threadID, taskID, res)
	bundle := len(res.Repositories) > 0
	switch res.State {
	case worktree.Merged:
		if emit != nil {
			if bundle {
				repos := mergedRepositoryCount(res.Files)
				word := "repositories"
				if repos == 1 {
					word = "repository"
				}
				emit(fmt.Sprintf("🔀 merged %d file(s) in %d %s into the project folder\n",
					len(res.Files), repos, word))
			} else {
				emit(fmt.Sprintf("🔀 merged %d file(s) into the project folder\n", len(res.Files)))
			}
		}
	case worktree.UpToDate:
		if emit != nil {
			emit("🔀 nothing to merge into the project folder\n")
		}
	case worktree.Conflict:
		if emit != nil {
			emit(fmt.Sprintf("🔀 merge conflict in %d file(s): %s — the project folder is unchanged\n",
				len(res.Conflicts), strings.Join(res.Conflicts, ", ")))
		}
	}
	if bundle && emit != nil {
		report, reportErr := mgr.OutsideChanges(ctx, project.Path, key)
		if reportErr != nil {
			log.Printf("[queue] task #%d list outside-repository changes: %v", taskID, reportErr)
		} else if len(report.Files) > 0 {
			line := fmt.Sprintf("🔀 %d file(s) outside the repositories were not merged: %s\n",
				len(report.Files), strings.Join(report.Files, ", "))
			if report.Truncated {
				line = strings.TrimSuffix(line, "\n") + " (scan truncated)\n"
			}
			emit(line)
		}
	}
}

func mergedRepositoryCount(files []worktree.FileChange) int {
	repos := make(map[string]bool)
	for _, f := range files {
		if i := strings.IndexByte(f.Path, '/'); i > 0 {
			repos[f.Path[:i]] = true
		}
	}
	return len(repos)
}

// recordMergedThreadTasks links a successful worktree merge to every task of
// the thread whose changes were in that worktree and not recorded yet: the
// running task that produced the merge and any earlier finished task left
// unmerged in the same worktree (a failed run or a conflict that a later run
// resolved). The task detail reads merged_at and the merge refs back to decide
// whether a revert changes the project folder or the thread's worktree.
func recordMergedThreadTasks(ctx context.Context, projectDir string, threadID, currentTaskID int, key, pre, post string, repos []worktree.RepositoryResult) {
	workDir := ""
	if wt, err := projectWorktreeManager(projectDir).Find(ctx, projectDir, key); err == nil {
		workDir = wt.WorkDir
	} else {
		log.Printf("[queue] thread #%d merge record: find worktree: %v", threadID, err)
	}
	tasks, err := db.Client().Task.Query().
		Where(
			enttask.HasThreadWith(entThread.ID(threadID)),
			enttask.MergedAtIsNil(),
		).
		All(ctx)
	if err != nil {
		log.Printf("[queue] thread #%d merge record: list tasks: %v", threadID, err)
	}
	now := time.Now()
	record := func(taskID int) {
		if len(repos) > 0 {
			recordTaskMergeBundle(ctx, projectDir, taskID, repos, now)
		} else {
			recordTaskMerge(ctx, projectDir, taskID, pre, post, now)
		}
	}
	recordedCurrent := false
	for _, t := range tasks {
		if t.ID == currentTaskID {
			record(t.ID)
			recordedCurrent = true
			continue
		}
		if workDir == "" || t.CheckpointDir == "" || !sameWorktreeDir(t.CheckpointDir, workDir) {
			continue
		}
		if !isTerminalTaskStatus(t.Status) {
			continue
		}
		record(t.ID)
	}
	if currentTaskID != 0 && !recordedCurrent {
		record(currentTaskID)
	}
}

func isTerminalTaskStatus(status enttask.Status) bool {
	switch status {
	case enttask.StatusCompleted, enttask.StatusFailed, enttask.StatusStopped:
		return true
	}
	return false
}

func sameWorktreeDir(a, b string) bool {
	aa, errA := filepath.Abs(a)
	bb, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return filepath.Clean(aa) == filepath.Clean(bb)
}

// recordTaskMerge links the project-folder snapshots and time of a merge to
// one task.
func recordTaskMerge(ctx context.Context, projectDir string, taskID int, pre, post string, mergedAt time.Time) {
	if pre != "" {
		if err := checkpoint.RecordTaskRef(ctx, projectDir, taskID, "merge-pre", pre); err != nil {
			log.Printf("[queue] task #%d record merge-pre ref: %v", taskID, err)
		}
	}
	if post != "" {
		if err := checkpoint.RecordTaskRef(ctx, projectDir, taskID, "merge-post", post); err != nil {
			log.Printf("[queue] task #%d record merge-post ref: %v", taskID, err)
		}
	}
	update := db.Client().Task.UpdateOneID(taskID).SetMergedAt(mergedAt)
	if pre != "" {
		update = update.SetMergePre(pre)
	}
	if post != "" {
		update = update.SetMergePost(post)
	}
	if _, err := update.Save(ctx); err != nil {
		log.Printf("[queue] task #%d save merge record: %v", taskID, err)
	}
}

var (
	projectMergesMu sync.Mutex
	projectMerges   = make(map[string]int)
)

func projectMergeKey(dir string) string {
	clean := filepath.Clean(dir)
	if abs, err := filepath.Abs(clean); err == nil {
		return abs
	}
	return clean
}

func beginProjectMerge(projectDir string) func() {
	key := projectMergeKey(projectDir)
	projectMergesMu.Lock()
	projectMerges[key]++
	projectMergesMu.Unlock()
	return func() {
		projectMergesMu.Lock()
		if projectMerges[key] <= 1 {
			delete(projectMerges, key)
		} else {
			projectMerges[key]--
		}
		projectMergesMu.Unlock()
	}
}

// ProjectMergeInProgress reports whether a worktree merge is currently being
// applied to projectDir.
func ProjectMergeInProgress(projectDir string) bool {
	key := projectMergeKey(projectDir)
	projectMergesMu.Lock()
	defer projectMergesMu.Unlock()
	return projectMerges[key] > 0
}

// prepareWorktreeRun brings the thread's worktree up to date with the project
// folder and returns the folder the run works in. A missing worktree starts
// from a snapshot of the project folder's current state (including the user's
// uncommitted changes). A Sync conflict does not start the run: the thread
// goes to conflict state and errWorktreeConflict is returned. When withMarkers
// is set (a conflict-resolution task), the project state is merged into the
// worktree with git conflict markers instead of failing on conflicts and the
// baseline advances so the resolution's later merge is clean. When worktrees
// cannot be used for the project folder anymore (worktree.Supported), it
// announces the fallback in the task output and reports fallback=true with the
// project folder; the caller must then run like parallelism 1 with no merge
// and no dirty check.
func prepareWorktreeRun(ctx context.Context, project *ent.Project, threadID int, taskID, slot int, emit func(string), stop <-chan struct{}, withMarkers bool) (string, bool, error) {
	if ok, reason := worktree.Supported(ctx, project.Path); !ok {
		if emit != nil {
			emit(fmt.Sprintf("🌳 parallelism is set but %s; running in the project folder\n", reason))
		}
		return project.Path, true, nil
	}

	key := threadWorktreeKey(threadID)
	mgr := projectWorktreeManager(project.Path)

	wt, err := mgr.Find(ctx, project.Path, key)
	if errors.Is(err, worktree.ErrWorktreeNotFound) {
		layout, classifyErr := worktree.Classify(ctx, project.Path)
		if classifyErr != nil {
			return "", false, fmt.Errorf("classify project folder: %w", classifyErr)
		}
		startPoint := ""
		if layout.Kind != worktree.ProjectRepositoryBundle {
			snap, snapErr := checkpoint.Take(ctx, project.Path, "",
				fmt.Sprintf("shepherd worktree start point for thread #%d", threadID))
			if snapErr != nil {
				return "", false, fmt.Errorf("snapshot project folder for worktree start: %w", snapErr)
			}
			startPoint = snap.Commit
		}
		mgr = newProjectWorktreeManager(project.Path)
		wt, err = mgr.Ensure(ctx, worktree.Spec{
			Project:    project.Name,
			ProjectDir: project.Path,
			Key:        key,
			StartPoint: startPoint,
		})
		if err != nil {
			return "", false, fmt.Errorf("ensure worktree: %w", err)
		}
		if wt.Recreated {
			if emit != nil {
				emit("🌳 worktree folder was missing; recreated from the last merged state\n")
			}
			clearLostWorktreeMergeState(threadID)
		}
		if err := runWorktreeSetup(ctx, project, wt, taskID, slot, threadID, emit, stop); err != nil {
			return "", false, err
		}
		return wt.WorkDir, false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("find worktree: %w", err)
	}

	if withMarkers {
		res, err := mgr.SyncWithMarkers(ctx, worktree.SyncSpec{ProjectDir: project.Path, Key: key})
		if err != nil {
			return "", false, fmt.Errorf("sync worktree with conflict markers: %w", err)
		}
		if emit != nil && res.State == worktree.Conflict {
			emit(fmt.Sprintf("🌳 worktree updated with conflict markers in %d file(s): %s\n",
				len(res.Conflicts), strings.Join(res.Conflicts, ", ")))
		}
		if err := runWorktreeSetup(ctx, project, wt, taskID, slot, threadID, emit, stop); err != nil {
			return "", false, err
		}
		return wt.WorkDir, false, nil
	}

	sync, err := mgr.Sync(ctx, worktree.SyncSpec{ProjectDir: project.Path, Key: key})
	if err != nil {
		return "", false, fmt.Errorf("sync worktree: %w", err)
	}
	if sync.State == worktree.Conflict {
		setThreadConflict(threadID, sync.Conflicts)
		if emit != nil {
			emit(fmt.Sprintf("🌳 worktree sync conflict with the project folder in %d file(s): %s — resolve it before the next run\n",
				len(sync.Conflicts), strings.Join(sync.Conflicts, ", ")))
		}
		return "", false, errWorktreeConflict
	}
	if err := runWorktreeSetup(ctx, project, wt, taskID, slot, threadID, emit, stop); err != nil {
		return "", false, err
	}
	return wt.WorkDir, false, nil
}

// runWorktreeSetup executes the project's worktree_setup steps in wt when the
// worktree has not completed them for the current step list (#23).
func runWorktreeSetup(ctx context.Context, project *ent.Project, wt worktree.Worktree, taskID, slot, threadID int, emit func(string), stop <-chan struct{}) error {
	if len(project.WorktreeSetup) == 0 {
		return nil
	}
	_, err := worktree.RunSetup(ctx, worktree.SetupOptions{
		ProjectDir: project.Path,
		WorkDir:    wt.WorkDir,
		Steps:      project.WorktreeSetup,
		TaskID:     taskID,
		Slot:       slot,
		ThreadID:   threadID,
		Emit:       emit,
		Stop:       stop,
	})
	return err
}

// errWorktreeConflict ends a run whose worktree could not sync with the
// project folder; the thread is in conflict state instead.
var errWorktreeConflict = errors.New("worktree sync conflict with the project folder")

// Errors returned by RerunThreadSetup for request-level refusals.
var (
	ErrThreadHasActiveTask = errors.New("thread has a running or pending task")
	ErrParallelismTooLow   = errors.New("worktree setup is only used when parallelism is 2 or more")
)

// RerunThreadSetup reruns the project's worktree preparation steps in the
// thread's existing worktree (POST /api/threads/:id/setup). It refuses while
// the thread has a running or pending task.
func RerunThreadSetup(ctx context.Context, threadID int) ([]string, error) {
	th, err := db.Client().Thread.Query().
		Where(entThread.ID(threadID), entThread.HasProject()).
		WithProject().
		Only(ctx)
	if err != nil {
		return nil, err
	}
	p := th.Edges.Project
	if p == nil {
		return nil, errors.New("thread has no project")
	}
	if p.Parallelism < 2 {
		return nil, ErrParallelismTooLow
	}
	active, err := db.Client().Task.Query().
		Where(
			enttask.HasThreadWith(entThread.ID(threadID)),
			enttask.StatusIn(enttask.StatusPending, enttask.StatusRunning),
		).
		Exist(ctx)
	if err != nil {
		return nil, fmt.Errorf("check thread tasks: %w", err)
	}
	if active {
		return nil, ErrThreadHasActiveTask
	}
	if ok, reason := worktree.Supported(ctx, p.Path); !ok {
		return nil, fmt.Errorf("worktrees are not available: %s", reason)
	}
	key := threadWorktreeKey(threadID)
	wt, err := projectWorktreeManager(p.Path).Find(ctx, p.Path, key)
	if err != nil {
		return nil, err
	}

	var lines []string
	var pending strings.Builder
	emit := func(text string) {
		pending.WriteString(text)
		for {
			s := pending.String()
			i := strings.IndexByte(s, '\n')
			if i < 0 {
				return
			}
			lines = append(lines, s[:i])
			pending.Reset()
			pending.WriteString(s[i+1:])
		}
	}
	_, err = worktree.RunSetup(ctx, worktree.SetupOptions{
		ProjectDir: p.Path,
		WorkDir:    wt.WorkDir,
		Steps:      p.WorktreeSetup,
		ThreadID:   threadID,
		Emit:       emit,
		Force:      true,
	})
	if pending.Len() > 0 {
		lines = append(lines, pending.String())
	}
	if err != nil {
		return lines, err
	}
	return lines, nil
}

// worktreeRun describes a task run inside its thread's worktree (#18).
type worktreeRun struct {
	Project  *ent.Project
	ThreadID int
	WorkDir  string
}

// beginWorktreeRun prepares the run's worktree. It returns nil when the task
// runs in the project folder like before: no project, parallelism 1, no
// thread, or a folder that is no longer a git repository (with a line in the
// task output). errWorktreeConflict means the thread went to conflict state
// and the run must not start.
func beginWorktreeRun(ctx context.Context, taskID, slot int, emit func(string), stop <-chan struct{}) (*worktreeRun, error) {
	t, err := db.Client().Task.Query().
		Where(enttask.ID(taskID)).
		WithProject().
		WithThread(func(q *ent.ThreadQuery) { q.Select(entThread.FieldID) }).
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("load task for worktree run: %w", err)
	}
	proj := t.Edges.Project
	if proj == nil || proj.Parallelism < 2 || t.Edges.Thread == nil {
		return nil, nil
	}
	dir, fallback, err := prepareWorktreeRun(ctx, proj, t.Edges.Thread.ID, taskID, slot, emit, stop, isMergeResolutionTask(t))
	if err != nil {
		return nil, err
	}
	if fallback {
		return nil, nil
	}
	return &worktreeRun{Project: proj, ThreadID: t.Edges.Thread.ID, WorkDir: dir}, nil
}

// conflictedThreadIDs returns the threads waiting on merge-conflict
// resolution; their tasks stay pending until a resolution action (#19) moves
// the thread out of conflict state.
func conflictedThreadIDs() (map[int]bool, error) {
	ids, err := db.Client().Thread.Query().
		Where(entThread.MergeStateEQ(entThread.MergeStateConflict)).
		IDs(context.Background())
	if err != nil {
		return nil, fmt.Errorf("failed to read conflicted threads: %w", err)
	}
	set := make(map[int]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set, nil
}
