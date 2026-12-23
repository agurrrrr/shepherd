package queue

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agurrrrr/shepherd/ent"
	"github.com/agurrrrr/shepherd/ent/sheep"
	enttask "github.com/agurrrrr/shepherd/ent/task"
	entThread "github.com/agurrrrr/shepherd/ent/thread"
	"github.com/agurrrrr/shepherd/internal/checkpoint"
	"github.com/agurrrrr/shepherd/internal/worktree"
)

// conflictFixture creates a git project with one thread whose worktree and
// project folder edit the same line differently, in conflict state.
func conflictFixture(t *testing.T, client *ent.Client, name string) (*ent.Project, *ent.Thread) {
	t.Helper()
	ctx := context.Background()
	proj := newGitProject(t, client, name, 2)
	th := newThread(t, client, proj, "conflicted thread")
	mgr := newProjectWorktreeManager(proj.Path)
	snap, err := checkpoint.Take(ctx, proj.Path, "", "conflict fixture start")
	if err != nil {
		t.Fatal(err)
	}
	wt, err := mgr.Ensure(ctx, worktree.Spec{
		Project:    proj.Name,
		ProjectDir: proj.Path,
		Key:        threadWorktreeKey(th.ID),
		StartPoint: snap.Commit,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.WorkDir, "base.txt"), []byte("thread change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj.Path, "base.txt"), []byte("project change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	setThreadConflict(th.ID, []string{"base.txt"})
	return proj, th
}

func readText(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Resolve puts conflict markers into the thread worktree, queues a
// high-priority task in that worktree, and after the task resolves them the
// normal merge path lands the result and returns the thread to merged.
func TestResolveThreadConflictMergesResolvedWorktree(t *testing.T) {
	client := assignTestEnv(t)
	fake := installWorktreeExecutors(t, false)
	ctx := context.Background()
	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	proj, th := conflictFixture(t, client, "resolve")
	wt, err := projectWorktreeManager(proj.Path).Find(ctx, proj.Path, threadWorktreeKey(th.ID))
	if err != nil {
		t.Fatalf("find worktree: %v", err)
	}
	// The finished task that created the conflict left its change in the same
	// worktree; the resolution merges it too.
	earlier := client.Task.Create().SetPrompt("conflicting work").
		SetStatus(enttask.StatusCompleted).SetProject(proj).SetThread(th).
		SetCheckpointDir(wt.WorkDir).SaveX(ctx)

	task, err := ResolveThreadConflict(ctx, th.ID)
	if err != nil {
		t.Fatalf("ResolveThreadConflict: %v", err)
	}
	if thEdge, err := task.QueryThread().Only(ctx); err != nil || thEdge.ID != th.ID {
		t.Errorf("resolution task thread = %v (err %v), want %d", thEdge, err, th.ID)
	}
	for _, want := range []string{"base.txt", "build", "tests"} {
		if !strings.Contains(task.Prompt, want) {
			t.Errorf("prompt missing %q:\n%s", want, task.Prompt)
		}
	}
	th = client.Thread.GetX(ctx, th.ID)
	if th.MergeState != entThread.MergeStatePending || th.MergeDetail != "" {
		t.Errorf("thread state = %s detail %q, want pending with cleared detail", th.MergeState, th.MergeDetail)
	}
	projBefore := readText(t, filepath.Join(proj.Path, "base.txt"))
	if projBefore != "project change\n" {
		t.Errorf("project folder changed before resolution: %q", projBefore)
	}

	fake.acts[task.ID] = func(runDir string) {
		b, err := os.ReadFile(filepath.Join(runDir, "base.txt"))
		if err != nil {
			t.Errorf("read base.txt in resolution run: %v", err)
			return
		}
		for _, want := range []string{"<<<<<<<", "thread change", "project change", ">>>>>>>"} {
			if !strings.Contains(string(b), want) {
				t.Errorf("resolution run did not see %q in conflict markers:\n%s", want, b)
			}
		}
		if runDir == proj.Path {
			t.Errorf("resolution task ran in the project folder, want its worktree")
		}
		if err := os.WriteFile(filepath.Join(runDir, "base.txt"), []byte("both changes\n"), 0o644); err != nil {
			t.Errorf("write resolved file: %v", err)
		}
	}

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	row := waitTaskSettled(t, client, assignedSheep(t, client, task.ID), task.ID)
	if row.Status != enttask.StatusCompleted {
		t.Fatalf("resolution task status = %s (err %q), want completed", row.Status, row.Error)
	}
	if got := readText(t, filepath.Join(proj.Path, "base.txt")); got != "both changes\n" {
		t.Errorf("project folder = %q, want the resolved content", got)
	}
	original := client.Task.GetX(ctx, earlier.ID)
	if original.MergedAt.IsZero() || original.MergePre == "" || original.MergePost == "" {
		t.Errorf("conflicting task merge record = merged_at:%v pre:%q post:%q, want all set",
			original.MergedAt, original.MergePre, original.MergePost)
	}
	th = client.Thread.GetX(ctx, th.ID)
	if th.MergeState != entThread.MergeStateMerged {
		t.Errorf("thread merge_state = %q, want merged", th.MergeState)
	}
}

// A conflict resolution does not auto-requeue itself: when another merge makes
// the resolved worktree conflict again, the thread returns to conflict and no
// second resolution task appears.
func TestResolveThreadConflictReconflictsWithoutAutoRetry(t *testing.T) {
	client := assignTestEnv(t)
	fake := installWorktreeExecutors(t, true)
	ctx := context.Background()
	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	proj, th := conflictFixture(t, client, "again")

	task, err := ResolveThreadConflict(ctx, th.ID)
	if err != nil {
		t.Fatal(err)
	}
	wt, err := projectWorktreeManager(proj.Path).Find(ctx, proj.Path, threadWorktreeKey(th.ID))
	if err != nil {
		t.Fatal(err)
	}
	fake.acts[task.ID] = func(runDir string) {
		if err := os.WriteFile(filepath.Join(runDir, "base.txt"), []byte("resolved\n"), 0o644); err != nil {
			t.Errorf("write resolved file: %v", err)
		}
	}

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	fake.waitRuns(t, 1)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if readText(t, filepath.Join(wt.WorkDir, "base.txt")) == "resolved\n" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Another change lands in the project folder while the resolution runs,
	// touching the same line again.
	if err := os.WriteFile(filepath.Join(proj.Path, "base.txt"), []byte("project moved\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fake.release()
	waitTaskSettled(t, client, assignedSheep(t, client, task.ID), task.ID)

	th = client.Thread.GetX(ctx, th.ID)
	if th.MergeState != entThread.MergeStateConflict {
		t.Fatalf("thread merge_state = %q, want conflict again", th.MergeState)
	}
	if !strings.Contains(th.MergeDetail, "base.txt") {
		t.Errorf("merge_detail = %q, want base.txt", th.MergeDetail)
	}
	tasks, err := client.Task.Query().Where(enttask.HasThreadWith(entThread.ID(th.ID))).All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 {
		t.Errorf("tasks of the thread = %d, want only the original resolution task (no auto retry)", len(tasks))
	}
	if got := readText(t, filepath.Join(proj.Path, "base.txt")); got != "project moved\n" {
		t.Errorf("project folder = %q, want unchanged on re-conflict", got)
	}
}

// MergeThreadWorktree retries the merge after the user edits the project
// folder. A still-conflicting retry leaves the thread and timestamp alone;
// after the fix the merge lands the worktree change.
func TestMergeThreadWorktreeAfterManualProjectFix(t *testing.T) {
	client := assignTestEnv(t)
	ctx := context.Background()
	proj, th := conflictFixture(t, client, "manual")

	before := client.Thread.GetX(ctx, th.ID)
	if err := MergeThreadWorktree(ctx, th.ID); err != nil {
		t.Fatalf("MergeThreadWorktree still conflicting: %v", err)
	}
	still := client.Thread.GetX(ctx, th.ID)
	if still.MergeState != entThread.MergeStateConflict {
		t.Fatalf("state = %s, want conflict while unresolved", still.MergeState)
	}
	if !still.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("updated_at changed on a repeated same conflict: %v -> %v", before.UpdatedAt, still.UpdatedAt)
	}
	if got := readText(t, filepath.Join(proj.Path, "base.txt")); got != "project change\n" {
		t.Errorf("project folder changed on failed merge: %q", got)
	}
	if ProjectMergeInProgress(proj.Path) {
		t.Error("project merge lock left held after failed merge")
	}

	// The user puts the project line back to the common base; the worktree
	// change now applies cleanly.
	if err := os.WriteFile(filepath.Join(proj.Path, "base.txt"), []byte("line one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := MergeThreadWorktree(ctx, th.ID); err != nil {
		t.Fatalf("MergeThreadWorktree after manual fix: %v", err)
	}
	th = client.Thread.GetX(ctx, th.ID)
	if th.MergeState != entThread.MergeStateMerged {
		t.Errorf("state = %s, want merged", th.MergeState)
	}
	if got := readText(t, filepath.Join(proj.Path, "base.txt")); got != "thread change\n" {
		t.Errorf("project folder = %q, want the merged worktree change", got)
	}
	if ProjectMergeInProgress(proj.Path) {
		t.Error("project merge lock left held after successful merge")
	}
}

// A manual merge records merged_at and the merge snapshots on every finished
// task of that conversation whose changes lived in the worktree, and leaves
// tasks that checkpointed in the project folder alone.
func TestMergeThreadWorktreeRecordsAllWorktreeTasks(t *testing.T) {
	client := assignTestEnv(t)
	ctx := context.Background()
	proj, th := conflictFixture(t, client, "manual-record")
	wt, err := projectWorktreeManager(proj.Path).Find(ctx, proj.Path, threadWorktreeKey(th.ID))
	if err != nil {
		t.Fatalf("find worktree: %v", err)
	}
	completed := client.Task.Create().SetPrompt("earlier merged work").
		SetStatus(enttask.StatusCompleted).SetProject(proj).SetThread(th).
		SetCheckpointDir(wt.WorkDir).SaveX(ctx)
	failed := client.Task.Create().SetPrompt("earlier failed work").
		SetStatus(enttask.StatusFailed).SetProject(proj).SetThread(th).
		SetCheckpointDir(wt.WorkDir).SaveX(ctx)
	projectRan := client.Task.Create().SetPrompt("ran in project folder").
		SetStatus(enttask.StatusCompleted).SetProject(proj).SetThread(th).
		SetCheckpointDir(proj.Path).SaveX(ctx)

	if err := os.WriteFile(filepath.Join(proj.Path, "base.txt"), []byte("line one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := MergeThreadWorktree(ctx, th.ID); err != nil {
		t.Fatalf("MergeThreadWorktree: %v", err)
	}
	for _, id := range []int{completed.ID, failed.ID} {
		row := client.Task.GetX(ctx, id)
		if row.MergedAt.IsZero() || row.MergePre == "" || row.MergePost == "" {
			t.Errorf("task #%d merge record = merged_at:%v pre:%q post:%q, want all set",
				id, row.MergedAt, row.MergePre, row.MergePost)
		}
		if _, ok := checkpoint.ResolveRef(ctx, proj.Path, checkpoint.TaskRef(id, "merge-pre")); !ok {
			t.Errorf("task #%d missing merge-pre ref", id)
		}
		if _, ok := checkpoint.ResolveRef(ctx, proj.Path, checkpoint.TaskRef(id, "merge-post")); !ok {
			t.Errorf("task #%d missing merge-post ref", id)
		}
	}
	if got := client.Task.GetX(ctx, projectRan.ID); !got.MergedAt.IsZero() {
		t.Errorf("project-folder task merged_at = %v, want unset", got.MergedAt)
	}
}

// Discard removes the conflicted worktree and branch without touching the
// project folder or cancelling pending tasks; the next task starts from a
// fresh worktree.
func TestDiscardThreadConflictRemovesWorktreeAndKeepsPending(t *testing.T) {
	client := assignTestEnv(t)
	fake := installWorktreeExecutors(t, false)
	ctx := context.Background()
	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	proj, th := conflictFixture(t, client, "discard")
	queued := newPendingInThread(t, client, "later work", proj, th)

	if err := DiscardThreadConflict(ctx, th.ID); err != nil {
		t.Fatalf("DiscardThreadConflict: %v", err)
	}
	th = client.Thread.GetX(ctx, th.ID)
	if th.MergeState != entThread.MergeStateNone || th.MergeDetail != "" {
		t.Errorf("thread state = %s detail %q, want none", th.MergeState, th.MergeDetail)
	}
	if got := readText(t, filepath.Join(proj.Path, "base.txt")); got != "project change\n" {
		t.Errorf("project folder = %q, want unchanged by discard", got)
	}
	if got := client.Task.GetX(ctx, queued.ID).Status; got != enttask.StatusPending {
		t.Errorf("queued task status = %s, want pending (not canceled)", got)
	}
	if _, err := projectWorktreeManager(proj.Path).Find(ctx, proj.Path, threadWorktreeKey(th.ID)); !errors.Is(err, worktree.ErrWorktreeNotFound) {
		t.Errorf("worktree still found after discard: %v", err)
	}
	cmd := exec.Command("git", "-C", proj.Path, "rev-parse", "--verify", "--quiet", "refs/heads/shepherd/"+threadWorktreeKey(th.ID))
	if err := cmd.Run(); err == nil {
		t.Error("thread branch still exists after discard")
	}

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	row := waitTaskSettled(t, client, assignedSheep(t, client, queued.ID), queued.ID)
	if row.Status != enttask.StatusCompleted {
		t.Fatalf("queued task status = %s (err %q), want completed in a fresh worktree", row.Status, row.Error)
	}
	runs := fake.seen()
	if len(runs) != 1 || runs[0].Path == proj.Path {
		t.Errorf("runs = %+v, want one run in a fresh worktree", runs)
	}
	if _, err := projectWorktreeManager(proj.Path).Find(ctx, proj.Path, threadWorktreeKey(th.ID)); err != nil {
		t.Errorf("fresh worktree missing after next task ran: %v", err)
	}
}

// All three conflict actions refuse while the thread has a running task.
func TestThreadConflictActionsRefuseRunningTask(t *testing.T) {
	client := assignTestEnv(t)
	ctx := context.Background()
	proj, th := conflictFixture(t, client, "busy")
	client.Task.Create().SetPrompt("running").SetStatus(enttask.StatusRunning).
		SetProject(proj).SetThread(th).SaveX(ctx)

	if _, err := ResolveThreadConflict(ctx, th.ID); !errors.Is(err, ErrThreadRunning) {
		t.Errorf("resolve error = %v, want ErrThreadRunning", err)
	}
	if err := MergeThreadWorktree(ctx, th.ID); !errors.Is(err, ErrThreadRunning) {
		t.Errorf("merge error = %v, want ErrThreadRunning", err)
	}
	if err := DiscardThreadConflict(ctx, th.ID); !errors.Is(err, ErrThreadRunning) {
		t.Errorf("discard error = %v, want ErrThreadRunning", err)
	}
}

// Entering conflict calls the notification hook once; staying in the same
// conflict does not call it again, and a later conflict does.
func TestMergeConflictHookOncePerConflict(t *testing.T) {
	client := assignTestEnv(t)
	proj := newGitProject(t, client, "hook", 2)
	th := newThread(t, client, proj, "notify me")

	var mu sync.Mutex
	var seen []int
	SetMergeConflictHook(func(id int) {
		mu.Lock()
		seen = append(seen, id)
		mu.Unlock()
	})
	t.Cleanup(func() { SetMergeConflictHook(nil) })

	setThreadConflict(th.ID, []string{"a.txt"})
	setThreadConflict(th.ID, []string{"a.txt"})
	setThreadMergeState(th.ID, entThread.MergeStateMerged, "")
	setThreadConflict(th.ID, []string{"a.txt"})

	mu.Lock()
	got := append([]int(nil), seen...)
	mu.Unlock()
	if len(got) != 2 || got[0] != th.ID || got[1] != th.ID {
		t.Fatalf("hook calls = %v, want two calls for thread #%d (one per conflict)", got, th.ID)
	}
}
