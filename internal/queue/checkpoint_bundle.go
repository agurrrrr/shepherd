package queue

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/agurrrrr/shepherd/ent"
	"github.com/agurrrrr/shepherd/internal/checkpoint"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/worktree"
)

func lockBundleRepositories(ctx context.Context, dir string, names []string) (func(), error) {
	var unlockers []func()
	seen := make(map[string]bool)
	unlock := func() {
		for i := len(unlockers) - 1; i >= 0; i-- {
			unlockers[i]()
		}
	}
	for _, name := range names {
		common, err := checkpoint.CommonGitDir(ctx, filepath.Join(dir, name))
		if err != nil {
			unlock()
			return nil, fmt.Errorf("repository %s: %w", name, err)
		}
		if seen[common] {
			continue
		}
		seen[common] = true
		unlockers = append(unlockers, checkpoint.LockRepo(common))
	}
	return unlock, nil
}

func repositoryCheckpointReason(ctx context.Context, name string, err error) string {
	return fmt.Sprintf("repository %s: %s", name, checkpointErrorReason(ctx, err))
}

func cleanupRefs(ctx context.Context, dir string, names []string, ref string) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, name := range names {
		if err := checkpoint.DeleteRefs(cleanupCtx, filepath.Join(dir, name), ref); err != nil {
			log.Printf("[processor] task checkpoint: delete %s in repository %s: %v", ref, name, err)
		}
	}
}

func beginBundleCheckpoint(ctx context.Context, taskID int, dir string, layout worktree.ProjectLayout, emit func(string)) (bool, error) {
	entries := make([]checkpoint.RepositorySnapshot, len(layout.Repositories))
	for i, name := range layout.Repositories {
		entries[i].Name = name
	}

	if reason, err := worktree.SharedRepositoryReason(ctx, dir, layout.Repositories); err != nil || reason != "" {
		if err != nil {
			reason = err.Error()
		}
		emitCheckpointLine(emit, "📸 checkpoint skipped: "+reason)
		return false, SetTaskBundleCheckpointStart(taskID, dir, entries, reason)
	}

	unlock, err := lockBundleRepositories(ctx, dir, layout.Repositories)
	if err != nil {
		reason := err.Error()
		emitCheckpointLine(emit, "📸 checkpoint skipped: "+reason)
		return false, SetTaskBundleCheckpointStart(taskID, dir, entries, reason)
	}
	defer unlock()

	for _, name := range layout.Repositories {
		if err := checkpoint.DeleteTaskRefs(ctx, filepath.Join(dir, name), taskID); err != nil {
			log.Printf("[processor] task #%d checkpoint: delete stale refs in repository %s: %v", taskID, name, err)
		}
	}

	ref := checkpoint.TaskRef(taskID, "start")
	failure := ""
	for i, name := range layout.Repositories {
		snap, err := checkpoint.TakeLockedWithOptions(ctx, filepath.Join(dir, name), checkpoint.TakeOptions{
			Ref:     ref,
			Message: fmt.Sprintf("shepherd checkpoint task #%d start", taskID),
		})
		if err != nil {
			failure = repositoryCheckpointReason(ctx, name, err)
			break
		}
		entries[i].Start = snap.Commit
		entries[i].StartTree = snap.Tree
		entries[i].StartHead = snap.Head
	}
	if failure != "" {
		cleanupRefs(ctx, dir, layout.Repositories, ref)
		for i := range entries {
			entries[i].Start = ""
			entries[i].StartTree = ""
			entries[i].StartHead = ""
		}
		emitCheckpointLine(emit, "📸 checkpoint skipped: "+failure)
		return false, SetTaskBundleCheckpointStart(taskID, dir, entries, failure)
	}

	if err := SetTaskBundleCheckpointStart(taskID, dir, entries, ""); err != nil {
		return false, err
	}
	parts := make([]string, 0, len(entries))
	for _, entry := range entries {
		parts = append(parts, entry.Name+"="+shortSHA(entry.Start))
	}
	emitCheckpointLine(emit, "📸 checkpoint start "+strings.Join(parts, " "))
	return true, nil
}

func finishBundleCheckpoint(ctx context.Context, taskID int, dir string, snaps []checkpoint.RepositorySnapshot, emit func(string)) error {
	entries := append([]checkpoint.RepositorySnapshot(nil), snaps...)
	names := make([]string, len(entries))
	for i, entry := range entries {
		names[i] = entry.Name
	}

	if reason, err := worktree.SharedRepositoryReason(ctx, dir, names); err != nil || reason != "" {
		if err != nil {
			reason = err.Error()
		}
		emitCheckpointLine(emit, "📸 checkpoint skipped: "+reason)
		return SetTaskBundleCheckpointEnd(taskID, entries, reason)
	}

	unlock, err := lockBundleRepositories(ctx, dir, names)
	if err != nil {
		reason := err.Error()
		emitCheckpointLine(emit, "📸 checkpoint skipped: "+reason)
		return SetTaskBundleCheckpointEnd(taskID, entries, reason)
	}
	defer unlock()

	ref := checkpoint.TaskRef(taskID, "end")
	failure := ""
	for i := range entries {
		snap, err := checkpoint.TakeLockedWithOptions(ctx, filepath.Join(dir, entries[i].Name), checkpoint.TakeOptions{
			Ref:     ref,
			Message: fmt.Sprintf("shepherd checkpoint task #%d end", taskID),
		})
		if err != nil {
			failure = repositoryCheckpointReason(ctx, entries[i].Name, err)
			break
		}
		entries[i].End = snap.Commit
		entries[i].EndTree = snap.Tree
		entries[i].EndHead = snap.Head
	}
	if failure != "" {
		cleanupRefs(ctx, dir, names, ref)
		for i := range entries {
			entries[i].End = ""
			entries[i].EndTree = ""
			entries[i].EndHead = ""
		}
		emitCheckpointLine(emit, "📸 checkpoint skipped: "+failure)
		return SetTaskBundleCheckpointEnd(taskID, entries, failure)
	}

	if err := SetTaskBundleCheckpointEnd(taskID, entries, ""); err != nil {
		return err
	}
	parts := make([]string, 0, len(entries))
	for _, entry := range entries {
		parts = append(parts, entry.Name+"="+shortSHA(entry.End))
	}
	emitCheckpointLine(emit, "📸 checkpoint end "+strings.Join(parts, " "))
	return nil
}

func taskRefDirs(ctx context.Context, t *ent.Task) []string {
	if len(t.RepositorySnapshots) > 0 {
		var dirs []string
		seen := make(map[string]bool)
		add := func(dir string) {
			usable := usableGitDir(ctx, dir)
			if usable == "" {
				return
			}
			key := usable
			if common, err := checkpoint.CommonGitDir(ctx, usable); err == nil {
				key = common
			}
			if seen[key] {
				return
			}
			seen[key] = true
			dirs = append(dirs, usable)
		}
		for _, snap := range t.RepositorySnapshots {
			if t.CheckpointDir != "" {
				add(filepath.Join(t.CheckpointDir, snap.Name))
			}
			if t.Edges.Project != nil && t.Edges.Project.Path != "" {
				add(filepath.Join(t.Edges.Project.Path, snap.Name))
			}
		}
		if len(dirs) > 0 {
			return dirs
		}
	}
	dirs := []string{}
	if dir := taskRefDir(ctx, t); dir != "" {
		dirs = append(dirs, dir)
	}
	return dirs
}

func incompleteBundleCheckpoint(snaps []checkpoint.RepositorySnapshot) bool {
	if len(snaps) == 0 {
		return false
	}
	started := false
	missingEnd := false
	for _, snap := range snaps {
		if snap.Start != "" {
			started = true
		}
		if snap.End == "" {
			missingEnd = true
		}
	}
	return started && missingEnd
}

func findSnapshotIndex(snaps []checkpoint.RepositorySnapshot, name string) int {
	for i := range snaps {
		if snaps[i].Name == name {
			return i
		}
	}
	return -1
}

func recordTaskMergeBundle(ctx context.Context, projectDir string, taskID int, repos []worktree.RepositoryResult, mergedAt time.Time) {
	snaps := []checkpoint.RepositorySnapshot{}
	update := db.Client().Task.UpdateOneID(taskID).SetMergedAt(mergedAt)
	t, err := db.Client().Task.Get(ctx, taskID)
	if err == nil {
		snaps = append(snaps, t.RepositorySnapshots...)
	} else if !ent.IsNotFound(err) {
		log.Printf("[queue] task #%d load repository snapshots: %v", taskID, err)
		return
	}
	for _, repo := range repos {
		if repo.Name == "" {
			continue
		}
		idx := findSnapshotIndex(snaps, repo.Name)
		if idx < 0 {
			snaps = append(snaps, checkpoint.RepositorySnapshot{Name: repo.Name})
			idx = len(snaps) - 1
		}
		dir := filepath.Join(projectDir, repo.Name)
		if repo.Pre != "" {
			snaps[idx].MergePre = repo.Pre
			if err := checkpoint.RecordTaskRef(ctx, dir, taskID, "merge-pre", repo.Pre); err != nil {
				log.Printf("[queue] task #%d record merge-pre ref in repository %s: %v", taskID, repo.Name, err)
			}
		}
		if repo.Post != "" {
			snaps[idx].MergePost = repo.Post
			if err := checkpoint.RecordTaskRef(ctx, dir, taskID, "merge-post", repo.Post); err != nil {
				log.Printf("[queue] task #%d record merge-post ref in repository %s: %v", taskID, repo.Name, err)
			}
		}
	}
	sort.Slice(snaps, func(i, j int) bool { return snaps[i].Name < snaps[j].Name })
	update = update.SetRepositorySnapshots(snaps)
	if _, err := update.Save(ctx); err != nil {
		log.Printf("[queue] task #%d save merge record: %v", taskID, err)
	}
}
