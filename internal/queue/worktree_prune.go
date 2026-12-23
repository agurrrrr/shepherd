package queue

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/agurrrrr/shepherd/ent"
	entIssue "github.com/agurrrrr/shepherd/ent/issue"
	entProject "github.com/agurrrrr/shepherd/ent/project"
	entThread "github.com/agurrrrr/shepherd/ent/thread"
	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/worktree"
)

// Thread worktree cleanup rules (one table for the pruner, DELETE /api/threads,
// and project removal):
//
//	condition                                                              action
//	running or pending task on the thread                                  keep
//	merge_state pending or conflict                                        keep
//	thread closed, merge_state none or merged                              remove worktree + branch
//	issue thread, issue done, merge_state merged                           remove worktree + branch
//	thread open, merge_state merged, retention elapsed since last activity remove worktree only
//	anything else                                                          keep
//
// Removal is unconditional only for the explicit rules above. Orphan
// worktrees (below Root but with no thread) and orphan shepherd/ branches are
// removed only when they hold no changes relative to their baseline; otherwise
// the path is logged and kept.

type threadWorktreeAction int

const (
	threadKeep threadWorktreeAction = iota
	threadRemoveWorktreeAndBranch
	threadRemoveWorktreeOnly
)

func decideThreadWorktreeAction(s ThreadSummary, issueStatus entIssue.Status, hasIssue bool, lastActivity, now time.Time, retentionDays int) threadWorktreeAction {
	if s.RunningTaskID != 0 || s.PendingCount > 0 {
		return threadKeep
	}
	th := s.Thread
	if th.MergeState == entThread.MergeStatePending || th.MergeState == entThread.MergeStateConflict {
		return threadKeep
	}
	if th.Status == entThread.StatusClosed &&
		(th.MergeState == entThread.MergeStateNone || th.MergeState == entThread.MergeStateMerged) {
		return threadRemoveWorktreeAndBranch
	}
	if th.Kind == entThread.KindIssue && hasIssue && issueStatus == entIssue.StatusDone &&
		th.MergeState == entThread.MergeStateMerged {
		return threadRemoveWorktreeAndBranch
	}
	if th.Status == entThread.StatusOpen && th.MergeState == entThread.MergeStateMerged && retentionDays > 0 {
		cutoff := now.AddDate(0, 0, -retentionDays)
		if !lastActivity.After(cutoff) {
			return threadRemoveWorktreeOnly
		}
	}
	return threadKeep
}

// StartWorktreePruner runs PruneWorktrees once after the same initial delay
// as the checkpoint pruner and then every 24 hours until stop is closed. A
// retention of 0 disables only the idle-thread rule; closed threads and
// orphans are still cleaned up.
func StartWorktreePruner(stop <-chan struct{}) {
	delay := time.NewTimer(checkpointPruneInitialDelay)
	defer delay.Stop()
	select {
	case <-delay.C:
	case <-stop:
		return
	}

	prune := func() {
		days := config.GetWorktreeRetentionDays()
		if _, err := PruneWorktrees(context.Background(), time.Now(), days); err != nil {
			log.Printf("[worktree] prune: %v", err)
		}
	}
	prune()

	ticker := time.NewTicker(checkpointPruneInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			prune()
		case <-stop:
			return
		}
	}
}

// PruneWorktrees applies the cleanup rules to every git project and returns
// the number of worktrees removed. Item failures are logged and returned
// joined; the remaining items and projects are still processed, so a locked
// folder on Windows is retried on the next cycle.
func PruneWorktrees(ctx context.Context, now time.Time, retentionDays int) (int, error) {
	client := db.Client()
	projects, err := client.Project.Query().Order(ent.Asc(entProject.FieldID)).All(ctx)
	if err != nil {
		return 0, err
	}
	globalThreads, err := knownThreadIDs(ctx, client)
	if err != nil {
		return 0, err
	}
	total := 0
	var errs []error
	for _, p := range projects {
		n, err := pruneProject(ctx, client, p, globalThreads, now, retentionDays)
		total += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	return total, errors.Join(errs...)
}

// PruneProjectWorktrees applies the cleanup rules to one project only (the
// "clean now" button in project settings).
func PruneProjectWorktrees(ctx context.Context, p *ent.Project, now time.Time, retentionDays int) (int, error) {
	client := db.Client()
	globalThreads, err := knownThreadIDs(ctx, client)
	if err != nil {
		return 0, err
	}
	return pruneProject(ctx, client, p, globalThreads, now, retentionDays)
}

func knownThreadIDs(ctx context.Context, client *ent.Client) (map[int]bool, error) {
	ids, err := client.Thread.Query().IDs(ctx)
	if err != nil {
		return nil, err
	}
	set := make(map[int]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set, nil
}

func pruneProject(ctx context.Context, client *ent.Client, p *ent.Project, globalThreads map[int]bool, now time.Time, retentionDays int) (int, error) {
	if ok, _ := worktree.Supported(ctx, p.Path); !ok {
		return 0, nil
	}
	mgr := projectWorktreeManager(p.Path)
	summaries, err := ListThreads(ctx, client, p.ID)
	if err != nil {
		return 0, err
	}
	issueStatuses, err := threadIssueStatuses(ctx, client, summaries)
	if err != nil {
		return 0, err
	}
	managed, err := mgr.List(ctx, p.Path)
	if err != nil {
		return 0, err
	}
	managedKeys := make(map[string]bool, len(managed))
	for _, wt := range managed {
		managedKeys[strings.TrimPrefix(wt.Branch, "shepherd/")] = true
	}

	projectKeys := make(map[string]bool, len(summaries))
	removed := 0
	var errs []error
	keptKeys := map[string]bool{}

	for _, s := range summaries {
		th := s.Thread
		key := threadWorktreeKey(th.ID)
		projectKeys[key] = true
		last := threadLastActivity(s)
		issueStatus, hasIssue := issueStatuses[s.IssueID]
		action := decideThreadWorktreeAction(s, issueStatus, hasIssue, last, now, retentionDays)
		if action == threadKeep {
			continue
		}
		opts := worktree.RemoveOptions{Force: true}
		switch action {
		case threadRemoveWorktreeAndBranch:
			opts.DeleteBranch = true
		case threadRemoveWorktreeOnly:
			opts.ResetBranchToBaseline = true
		}
		if err := mgr.Remove(ctx, p.Path, key, opts); err != nil {
			log.Printf("[worktree] remove %s for thread #%d: %v", key, th.ID, err)
			errs = append(errs, err)
			keptKeys[key] = true
			continue
		}
		if managedKeys[key] {
			removed++
		}
	}

	// Orphan worktrees: below the manager root but with no thread in the DB.
	managed, err = mgr.List(ctx, p.Path)
	if err != nil {
		errs = append(errs, err)
	} else {
		for _, wt := range managed {
			key := strings.TrimPrefix(wt.Branch, "shepherd/")
			if projectKeys[key] {
				continue
			}
			if id, ok := threadKeyID(key); ok && globalThreads[id] {
				continue
			}
			unmerged, checkErr := mgr.HasUnmergedChanges(ctx, p.Path, key)
			if checkErr != nil {
				log.Printf("[worktree] check orphan %s: %v", wt.Root, checkErr)
				errs = append(errs, checkErr)
				keptKeys[key] = true
				continue
			}
			if unmerged {
				log.Printf("[worktree] keeping orphan worktree %s: unmerged changes", wt.Root)
				keptKeys[key] = true
				continue
			}
			if err := mgr.Remove(ctx, p.Path, key, worktree.RemoveOptions{DeleteBranch: true}); err != nil {
				if errors.Is(err, worktree.ErrBranchInUse) {
					log.Printf("[worktree] keeping orphan worktree %s: branch is checked out elsewhere", wt.Root)
					keptKeys[key] = true
					continue
				}
				log.Printf("[worktree] remove orphan worktree %s: %v", wt.Root, err)
				errs = append(errs, err)
				keptKeys[key] = true
				continue
			}
			removed++
		}
	}

	// Plain orphan folders left under <Root>/<Project>/thread-<id> without
	// git worktree metadata: remove empty ones, keep and log anything with files.
	if projectRoot, err := mgr.ProjectRoot(p.Name); err == nil {
		if entries, readErr := os.ReadDir(projectRoot); readErr == nil {
			for _, entry := range entries {
				if !entry.IsDir() {
					continue
				}
				key := entry.Name()
				if strings.HasPrefix(key, ".") || managedKeys[key] || keptKeys[key] {
					continue
				}
				if id, ok := threadKeyID(key); ok && globalThreads[id] {
					continue
				}
				dir := filepath.Join(projectRoot, key)
				children, readErr := os.ReadDir(dir)
				if readErr != nil {
					continue
				}
				if len(children) == 0 {
					if err := os.Remove(dir); err != nil {
						log.Printf("[worktree] remove orphan folder %s: %v", dir, err)
						errs = append(errs, err)
						continue
					}
					log.Printf("[worktree] removed orphan folder %s", dir)
					removed++
					continue
				}
				log.Printf("[worktree] keeping orphan folder %s: unmerged changes", dir)
				keptKeys[key] = true
			}
		}
	}

	// Orphan shepherd/ branches: branches with no thread row.
	branches, err := mgr.Branches(ctx, p.Path)
	if err != nil {
		errs = append(errs, err)
	} else {
		for _, key := range branches {
			if projectKeys[key] || keptKeys[key] {
				continue
			}
			if id, ok := threadKeyID(key); ok && globalThreads[id] {
				continue
			}
			unmerged, checkErr := mgr.HasUnmergedChanges(ctx, p.Path, key)
			if checkErr != nil {
				log.Printf("[worktree] check orphan branch shepherd/%s: %v", key, checkErr)
				errs = append(errs, checkErr)
				continue
			}
			if unmerged {
				log.Printf("[worktree] keeping orphan branch shepherd/%s: unmerged changes", key)
				continue
			}
			if err := mgr.Remove(ctx, p.Path, key, worktree.RemoveOptions{DeleteBranch: true}); err != nil {
				if errors.Is(err, worktree.ErrBranchInUse) {
					log.Printf("[worktree] keeping orphan branch shepherd/%s: checked out in a user worktree", key)
					continue
				}
				log.Printf("[worktree] remove orphan branch shepherd/%s: %v", key, err)
				errs = append(errs, err)
			}
		}
	}

	if removed > 0 {
		log.Printf("[worktree] removed %d worktrees in %s", removed, p.Name)
	}
	mgr.PruneEmptyRoot(p.Name)
	return removed, errors.Join(errs...)
}

func threadIssueStatuses(ctx context.Context, client *ent.Client, summaries []ThreadSummary) (map[int]entIssue.Status, error) {
	var ids []int
	for _, s := range summaries {
		if s.IssueID > 0 {
			ids = append(ids, s.IssueID)
		}
	}
	if len(ids) == 0 {
		return map[int]entIssue.Status{}, nil
	}
	issues, err := client.Issue.Query().
		Where(entIssue.IDIn(ids...)).
		Select(entIssue.FieldID, entIssue.FieldStatus).
		All(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[int]entIssue.Status, len(issues))
	for _, iss := range issues {
		out[iss.ID] = iss.Status
	}
	return out, nil
}

func threadLastActivity(s ThreadSummary) time.Time {
	last := s.LastActivity
	if s.Thread.UpdatedAt.After(last) {
		last = s.Thread.UpdatedAt
	}
	if s.Thread.ClosedAt != nil && s.Thread.ClosedAt.After(last) {
		last = *s.Thread.ClosedAt
	}
	return last
}

func threadKeyID(key string) (int, bool) {
	if !strings.HasPrefix(key, "thread-") {
		return 0, false
	}
	raw := strings.TrimPrefix(key, "thread-")
	id, err := strconv.Atoi(raw)
	if err != nil || id <= 0 || strconv.Itoa(id) != raw {
		return 0, false
	}
	return id, true
}

// ProjectWorktree is one thread worktree shown in project settings.
type ProjectWorktree struct {
	ThreadID     int
	Title        string
	Kind         string
	Status       string
	MergeState   string
	Branch       string
	Path         string
	SizeBytes    int64
	LastActivity time.Time
}

// ListProjectWorktrees returns the existing thread worktrees of one project
// with their path, on-disk size, last activity and merge state. Sizes are
// computed per request.
func ListProjectWorktrees(ctx context.Context, client *ent.Client, p *ent.Project) ([]ProjectWorktree, error) {
	if ok, _ := worktree.Supported(ctx, p.Path); !ok {
		return []ProjectWorktree{}, nil
	}
	summaries, err := ListThreads(ctx, client, p.ID)
	if err != nil {
		return nil, err
	}
	mgr := projectWorktreeManager(p.Path)
	managed, err := mgr.List(ctx, p.Path)
	if err != nil {
		return nil, err
	}
	byKey := make(map[string]worktree.Worktree, len(managed))
	for _, wt := range managed {
		byKey[strings.TrimPrefix(wt.Branch, "shepherd/")] = wt
	}
	out := make([]ProjectWorktree, 0, len(managed))
	for _, s := range summaries {
		key := threadWorktreeKey(s.Thread.ID)
		wt, ok := byKey[key]
		if !ok {
			continue
		}
		out = append(out, ProjectWorktree{
			ThreadID:     s.Thread.ID,
			Title:        s.Thread.Title,
			Kind:         string(s.Thread.Kind),
			Status:       string(s.Thread.Status),
			MergeState:   string(s.Thread.MergeState),
			Branch:       wt.Branch,
			Path:         wt.Root,
			SizeBytes:    dirSize(wt.Root),
			LastActivity: threadLastActivity(s),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ThreadID < out[j].ThreadID })
	return out, nil
}

func dirSize(path string) int64 {
	var total int64
	_ = filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total
}
