package queue

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agurrrrr/shepherd/ent"
	entIssue "github.com/agurrrrr/shepherd/ent/issue"
	entProject "github.com/agurrrrr/shepherd/ent/project"
	entTask "github.com/agurrrrr/shepherd/ent/task"
	entThread "github.com/agurrrrr/shepherd/ent/thread"
	"github.com/agurrrrr/shepherd/internal/checkpoint"
	"github.com/agurrrrr/shepherd/internal/project"
	"github.com/agurrrrr/shepherd/internal/worktree"
)

func ensureThreadWorktree(t *testing.T, proj *ent.Project, th *ent.Thread) worktree.Worktree {
	t.Helper()
	ctx := context.Background()
	snap, err := checkpoint.Take(ctx, proj.Path, "", "prune test start")
	if err != nil {
		t.Fatal(err)
	}
	wt, err := newProjectWorktreeManager(proj.Path).Ensure(ctx, worktree.Spec{
		Project:    proj.Name,
		ProjectDir: proj.Path,
		Key:        threadWorktreeKey(th.ID),
		StartPoint: snap.Commit,
	})
	if err != nil {
		t.Fatal(err)
	}
	return wt
}

func runGitOut(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=tester", "GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=tester", "GIT_COMMITTER_EMAIL=tester@example.com")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func worktreeExists(proj *ent.Project, threadID int) bool {
	_, err := projectWorktreeManager(proj.Path).Find(context.Background(), proj.Path, threadWorktreeKey(threadID))
	return err == nil
}

func branchExists(t *testing.T, proj *ent.Project, key string) bool {
	t.Helper()
	keys, err := projectWorktreeManager(proj.Path).Branches(context.Background(), proj.Path)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if k == key {
			return true
		}
	}
	return false
}

func TestPruneThreadWorktreeRules(t *testing.T) {
	client := assignTestEnv(t)
	ctx := context.Background()
	proj := newGitProject(t, client, "rules", 2)
	now := time.Now().Add(30 * 24 * time.Hour)

	type fixture struct {
		name       string
		thread     *ent.Thread
		wantWT     bool
		wantBranch bool
	}
	mkChat := func(title string, status entThread.Status, merge entThread.MergeState) *ent.Thread {
		return client.Thread.Create().
			SetKind(entThread.KindChat).
			SetTitle(title).
			SetStatus(status).
			SetMergeState(merge).
			SetProject(proj).
			SaveX(ctx)
	}
	mkIssueThread := func(title string, issueStatus entIssue.Status, merge entThread.MergeState) *ent.Thread {
		iss := client.Issue.Create().
			SetTitle(title).
			SetStatus(issueStatus).
			SetProject(proj).
			SaveX(ctx)
		return client.Thread.Create().
			SetKind(entThread.KindIssue).
			SetTitle(title).
			SetMergeState(merge).
			SetProject(proj).
			SetIssue(iss).
			SaveX(ctx)
	}

	closedMerged := mkChat("closed merged", entThread.StatusClosed, entThread.MergeStateMerged)
	closedNone := mkChat("closed none", entThread.StatusClosed, entThread.MergeStateNone)
	openMergedOld := mkChat("open merged old", entThread.StatusOpen, entThread.MergeStateMerged)
	openMergedRecent := mkChat("open merged recent", entThread.StatusOpen, entThread.MergeStateMerged)
	openNone := mkChat("open none", entThread.StatusOpen, entThread.MergeStateNone)
	pendingThread := mkChat("pending", entThread.StatusOpen, entThread.MergeStatePending)
	conflictThread := mkChat("conflict", entThread.StatusOpen, entThread.MergeStateConflict)
	closedPending := mkChat("closed pending", entThread.StatusClosed, entThread.MergeStatePending)
	activeThread := mkChat("active merged old", entThread.StatusOpen, entThread.MergeStateMerged)
	issueDone := mkIssueThread("issue done", entIssue.StatusDone, entThread.MergeStateMerged)
	issueOpen := mkIssueThread("issue todo", entIssue.StatusTodo, entThread.MergeStateMerged)

	all := []*ent.Thread{closedMerged, closedNone, openMergedOld, openMergedRecent, openNone,
		pendingThread, conflictThread, closedPending, activeThread, issueDone, issueOpen}
	for _, th := range all {
		ensureThreadWorktree(t, proj, th)
	}
	// Active thread has a pending task.
	newPendingInThread(t, client, "queued", proj, activeThread)
	// Recent open merged thread's last activity is inside the retention window.
	client.Thread.UpdateOneID(openMergedRecent.ID).SetUpdatedAt(now.Add(-24 * time.Hour)).ExecX(ctx)

	removed, err := PruneWorktrees(ctx, now, 7)
	if err != nil {
		t.Fatalf("PruneWorktrees: %v", err)
	}
	if removed != 5 {
		t.Errorf("removed = %d, want 5 (closed merged, closed none, open merged old, issue done, issue todo retention)", removed)
	}

	cases := []fixture{
		{"closed merged", closedMerged, false, false},
		{"closed none", closedNone, false, false},
		{"open merged old", openMergedOld, false, true},
		{"open merged recent", openMergedRecent, true, true},
		{"open none", openNone, true, true},
		{"pending", pendingThread, true, true},
		{"conflict", conflictThread, true, true},
		{"closed pending", closedPending, true, true},
		{"active", activeThread, true, true},
		{"issue done", issueDone, false, false},
		{"issue todo", issueOpen, false, true},
	}
	for _, tc := range cases {
		if got := worktreeExists(proj, tc.thread.ID); got != tc.wantWT {
			t.Errorf("%s: worktree exists = %v, want %v", tc.name, got, tc.wantWT)
		}
		if got := branchExists(t, proj, threadWorktreeKey(tc.thread.ID)); got != tc.wantBranch {
			t.Errorf("%s: branch exists = %v, want %v", tc.name, got, tc.wantBranch)
		}
	}
	// Retention cleanup keeps the baseline ref for the recreated worktree.
	if _, ok := checkpoint.ResolveRef(ctx, proj.Path, "refs/shepherd/worktrees/"+threadWorktreeKey(openMergedOld.ID)+"/base"); !ok {
		t.Error("baseline ref was removed with the retention-cleaned worktree")
	}

	// Retention 0 turns off only the period rule.
	ensureThreadWorktree(t, proj, openMergedOld)
	if _, err := PruneProjectWorktrees(ctx, proj, now, 0); err != nil {
		t.Fatal(err)
	}
	if !worktreeExists(proj, openMergedOld.ID) {
		t.Error("retention 0 removed an idle open merged worktree")
	}
}

func TestPruneWorktreeOrphans(t *testing.T) {
	client := assignTestEnv(t)
	ctx := context.Background()
	proj := newGitProject(t, client, "orphans", 2)
	mgr := newProjectWorktreeManager(proj.Path)
	snap, err := checkpoint.Take(ctx, proj.Path, "", "orphan start")
	if err != nil {
		t.Fatal(err)
	}
	clean, err := mgr.Ensure(ctx, worktree.Spec{Project: proj.Name, ProjectDir: proj.Path, Key: "thread-9001", StartPoint: snap.Commit})
	if err != nil {
		t.Fatal(err)
	}
	dirty, err := mgr.Ensure(ctx, worktree.Spec{Project: proj.Name, ProjectDir: proj.Path, Key: "thread-9002", StartPoint: snap.Commit})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirty.WorkDir, "left.txt"), []byte("unmerged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runGitOut(proj.Path, "branch", "shepherd/thread-9003"); err != nil {
		t.Fatalf("git branch: %v %s", err, out)
	}
	if out, err := runGitOut(proj.Path, "branch", "user-branch"); err != nil {
		t.Fatalf("git branch: %v %s", err, out)
	}
	projectRoot, err := mgr.ProjectRoot(proj.Name)
	if err != nil {
		t.Fatal(err)
	}
	emptyOrphan := filepath.Join(projectRoot, "thread-9004")
	if err := os.MkdirAll(emptyOrphan, 0o755); err != nil {
		t.Fatal(err)
	}
	filledOrphan := filepath.Join(projectRoot, "thread-9005")
	if err := os.MkdirAll(filledOrphan, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filledOrphan, "x.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	userWT := filepath.Join(t.TempDir(), "user-wt")
	if out, err := runGitOut(proj.Path, "worktree", "add", userWT, "user-branch"); err != nil {
		t.Fatalf("user worktree: %v %s", err, out)
	}

	var logs bytes.Buffer
	prevOut := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prevOut)

	removed, err := PruneProjectWorktrees(ctx, proj, time.Now(), 7)
	if err != nil {
		t.Fatalf("PruneProjectWorktrees: %v", err)
	}
	if removed != 2 {
		t.Errorf("removed = %d, want 2 (clean orphan worktree and empty orphan folder)", removed)
	}
	if _, err := os.Stat(clean.Root); !os.IsNotExist(err) {
		t.Errorf("clean orphan worktree still exists at %s", clean.Root)
	}
	if !worktreeExists(proj, 9002) {
		t.Error("dirty orphan worktree was removed")
	}
	if !branchExists(t, proj, "thread-9002") {
		t.Error("dirty orphan branch was removed")
	}
	if branchExists(t, proj, "thread-9003") {
		t.Error("orphan branch was not removed")
	}
	if out, err := runGitOut(proj.Path, "rev-parse", "--verify", "refs/heads/user-branch"); err != nil {
		t.Errorf("user branch was removed: %v %s", err, out)
	}
	if _, err := os.Stat(emptyOrphan); !os.IsNotExist(err) {
		t.Error("empty orphan folder was not removed")
	}
	if _, err := os.Stat(filledOrphan); err != nil {
		t.Error("filled orphan folder was removed")
	}
	if _, err := os.Stat(userWT); err != nil {
		t.Error("user worktree was removed")
	}
	gotLogs := logs.String()
	if !strings.Contains(gotLogs, dirty.Root) {
		t.Errorf("dirty orphan path missing from logs:\n%s", gotLogs)
	}
	if !strings.Contains(gotLogs, "[worktree] removed 2 worktrees in orphans") {
		t.Errorf("missing removal log line:\n%s", gotLogs)
	}
}

func TestDeleteThreadRules(t *testing.T) {
	client := assignTestEnv(t)
	ctx := context.Background()
	proj := newGitProject(t, client, "delete-thread", 2)

	// Deletable: closed, merged worktree, task history stays without a thread.
	th := client.Thread.Create().SetKind(entThread.KindChat).SetTitle("done").
		SetStatus(entThread.StatusClosed).SetMergeState(entThread.MergeStateMerged).SetProject(proj).SaveX(ctx)
	ensureThreadWorktree(t, proj, th)
	task := client.Task.Create().SetPrompt("history").SetStatus(entTask.StatusCompleted).
		SetProject(proj).SetThread(th).SaveX(ctx)
	if err := DeleteThread(ctx, client, th.ID, false); err != nil {
		t.Fatalf("DeleteThread closed merged: %v", err)
	}
	if _, err := client.Thread.Get(ctx, th.ID); !ent.IsNotFound(err) {
		t.Errorf("thread still exists: %v", err)
	}
	if worktreeExists(proj, th.ID) || branchExists(t, proj, threadWorktreeKey(th.ID)) {
		t.Error("deleted thread's worktree or branch remains")
	}
	if _, err := client.Task.Get(ctx, task.ID); err != nil {
		t.Errorf("task history was deleted: %v", err)
	}
	if linked, err := client.Task.Query().Where(entTask.ID(task.ID), entTask.HasThread()).Exist(ctx); err != nil || linked {
		t.Errorf("task thread link still set (linked=%v, err=%v), want cleared", linked, err)
	}

	// A deleted issue's thread closes and deletes with its worktree and branch
	// like a chat thread (#37).
	iss := client.Issue.Create().SetTitle("deleted issue").SetProject(proj).SaveX(ctx)
	issueTh := client.Thread.Create().SetKind(entThread.KindIssue).SetTitle("deleted issue").
		SetStatus(entThread.StatusOpen).SetMergeState(entThread.MergeStateMerged).
		SetProject(proj).SetIssue(iss).SaveX(ctx)
	ensureThreadWorktree(t, proj, issueTh)
	client.Issue.DeleteOneID(iss.ID).ExecX(ctx)
	if err := CloseThread(ctx, client, client.Thread.GetX(ctx, issueTh.ID)); err != nil {
		t.Fatalf("close deleted issue's thread: %v", err)
	}
	if err := DeleteThread(ctx, client, issueTh.ID, false); err != nil {
		t.Fatalf("delete deleted issue's thread: %v", err)
	}
	if worktreeExists(proj, issueTh.ID) || branchExists(t, proj, threadWorktreeKey(issueTh.ID)) {
		t.Error("deleted issue thread's worktree or branch remains")
	}

	// Open thread and default thread are refused.
	open := client.Thread.Create().SetKind(entThread.KindChat).SetTitle("open").SetProject(proj).SaveX(ctx)
	if err := DeleteThread(ctx, client, open.ID, true); !errors.Is(err, ErrThreadNotDeletable) {
		t.Errorf("open thread delete err = %v, want ErrThreadNotDeletable", err)
	}
	def, err := DefaultThread(ctx, client, proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := DeleteThread(ctx, client, def, true); !errors.Is(err, ErrThreadNotDeletable) {
		t.Errorf("default thread delete err = %v, want ErrThreadNotDeletable", err)
	}

	// Unmerged (conflict) needs force.
	conflict := client.Thread.Create().SetKind(entThread.KindChat).SetTitle("conflict").
		SetStatus(entThread.StatusClosed).SetMergeState(entThread.MergeStateConflict).SetProject(proj).SaveX(ctx)
	ensureThreadWorktree(t, proj, conflict)
	if err := DeleteThread(ctx, client, conflict.ID, false); !errors.Is(err, ErrThreadUnmerged) {
		t.Errorf("unmerged delete without force err = %v, want ErrThreadUnmerged", err)
	}
	if !worktreeExists(proj, conflict.ID) {
		t.Error("worktree removed despite missing force")
	}
	if err := DeleteThread(ctx, client, conflict.ID, true); err != nil {
		t.Fatalf("unmerged delete with force: %v", err)
	}
	if worktreeExists(proj, conflict.ID) || branchExists(t, proj, threadWorktreeKey(conflict.ID)) {
		t.Error("forced delete left worktree or branch")
	}

	// Closed merge_state none with a dirty worktree needs force too.
	none := client.Thread.Create().SetKind(entThread.KindChat).SetTitle("dirty none").
		SetStatus(entThread.StatusClosed).SetMergeState(entThread.MergeStateNone).SetProject(proj).SaveX(ctx)
	wt := ensureThreadWorktree(t, proj, none)
	if err := os.WriteFile(filepath.Join(wt.WorkDir, "wip.txt"), []byte("wip\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := DeleteThread(ctx, client, none.ID, false); !errors.Is(err, ErrThreadUnmerged) {
		t.Errorf("dirty none delete without force err = %v, want ErrThreadUnmerged", err)
	}
	if err := DeleteThread(ctx, client, none.ID, true); err != nil {
		t.Fatalf("dirty none delete with force: %v", err)
	}
}

func TestProjectRemoveWorktreesAndForce(t *testing.T) {
	client := assignTestEnv(t)
	ctx := context.Background()
	proj := newGitProject(t, client, "remove-proj", 2)
	merged := newThread(t, client, proj, "merged")
	client.Thread.UpdateOneID(merged.ID).SetMergeState(entThread.MergeStateMerged).ExecX(ctx)
	ensureThreadWorktree(t, proj, merged)
	conflict := newThread(t, client, proj, "conflict")
	client.Thread.UpdateOneID(conflict.ID).SetMergeState(entThread.MergeStateConflict).ExecX(ctx)
	ensureThreadWorktree(t, proj, conflict)
	task := client.Task.Create().SetPrompt("keep").SetStatus(entTask.StatusCompleted).SetProject(proj).SetThread(merged).SaveX(ctx)

	if err := project.Remove("remove-proj", false); !errors.Is(err, project.ErrUnmergedChanges) {
		t.Errorf("project delete without force err = %v, want ErrUnmergedChanges", err)
	}
	if _, err := client.Project.Query().Where(entProject.Name("remove-proj")).Only(ctx); err != nil {
		t.Errorf("project deleted despite missing force: %v", err)
	}
	if !worktreeExists(proj, merged.ID) || !worktreeExists(proj, conflict.ID) {
		t.Error("worktrees removed despite missing force")
	}

	if err := project.Remove("remove-proj", true); err != nil {
		t.Fatalf("project delete with force: %v", err)
	}
	if _, err := client.Project.Query().Where(entProject.Name("remove-proj")).Only(ctx); !ent.IsNotFound(err) {
		t.Errorf("project still exists: %v", err)
	}
	if worktreeExists(proj, merged.ID) || worktreeExists(proj, conflict.ID) {
		t.Error("project worktrees remain after delete")
	}
	if branchExists(t, proj, threadWorktreeKey(merged.ID)) || branchExists(t, proj, threadWorktreeKey(conflict.ID)) {
		t.Error("project shepherd branches remain after delete")
	}
	if linked, err := client.Task.Query().Where(entTask.ID(task.ID), entTask.HasThread()).Exist(ctx); err != nil || linked {
		t.Errorf("task thread link still set after project delete (linked=%v, err=%v)", linked, err)
	}
}

func TestPruneRetentionRecreatesWorktreeOnNextTask(t *testing.T) {
	client := assignTestEnv(t)
	fake := installWorktreeExecutors(t, false)
	ctx := context.Background()

	proj := newGitProject(t, client, "recreate", 2)
	newSheep(t, client, "양순이", "embedded", "")
	th := newThread(t, client, proj, "one")
	task1 := newPendingInThread(t, client, "first", proj, th)
	fake.acts[task1.ID] = func(runDir string) {
		if err := os.WriteFile(filepath.Join(runDir, "first.txt"), []byte("one\n"), 0o644); err != nil {
			t.Errorf("write first: %v", err)
		}
	}
	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	row := waitTaskSettled(t, client, assignedSheep(t, client, task1.ID), task1.ID)
	if row.Status != entTask.StatusCompleted {
		t.Fatalf("first task status = %s (err %q), want completed", row.Status, row.Error)
	}

	now := time.Now().Add(30 * 24 * time.Hour)
	if _, err := PruneProjectWorktrees(ctx, proj, now, 7); err != nil {
		t.Fatal(err)
	}
	if worktreeExists(proj, th.ID) {
		t.Fatal("merged open thread worktree was not removed after retention")
	}
	if !branchExists(t, proj, threadWorktreeKey(th.ID)) {
		t.Fatal("retention cleanup removed the branch")
	}

	task2 := newPendingInThread(t, client, "second", proj, th)
	fake.acts[task2.ID] = func(runDir string) {
		if got, err := os.ReadFile(filepath.Join(runDir, "first.txt")); err != nil || string(got) != "one\n" {
			t.Errorf("recreated worktree first.txt = %q, err %v; want merged content", got, err)
		}
		if err := os.WriteFile(filepath.Join(runDir, "second.txt"), []byte("two\n"), 0o644); err != nil {
			t.Errorf("write second: %v", err)
		}
	}
	p.checkAndExecutePendingTasks()
	row = waitTaskSettled(t, client, assignedSheep(t, client, task2.ID), task2.ID)
	if row.Status != entTask.StatusCompleted {
		t.Fatalf("second task status = %s (err %q), want completed", row.Status, row.Error)
	}
	if !worktreeExists(proj, th.ID) {
		t.Error("worktree was not recreated for the next task")
	}
	if got, err := os.ReadFile(filepath.Join(proj.Path, "first.txt")); err != nil || string(got) != "one\n" {
		t.Errorf("project first.txt = %q, err %v; want kept", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(proj.Path, "second.txt")); err != nil || string(got) != "two\n" {
		t.Errorf("project second.txt = %q, err %v; want merged", got, err)
	}
}

func TestPruneProjectWorktreesDoesNotCreateRoot(t *testing.T) {
	client := assignTestEnv(t)
	ctx := context.Background()
	proj := newGitProject(t, client, "solo", 1)
	root := filepath.Join(filepath.Dir(proj.Path), filepath.Base(proj.Path)+".worktrees")
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("root exists before prune: %v", err)
	}
	if _, err := PruneProjectWorktrees(ctx, proj, time.Now(), 7); err != nil {
		t.Fatalf("PruneProjectWorktrees: %v", err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Errorf("prune created root %s", root)
	}
}
