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

	"github.com/spf13/viper"

	"github.com/agurrrrr/shepherd/ent"
	"github.com/agurrrrr/shepherd/ent/sheep"
	enttask "github.com/agurrrrr/shepherd/ent/task"
	entThread "github.com/agurrrrr/shepherd/ent/thread"
	"github.com/agurrrrr/shepherd/internal/checkpoint"
	"github.com/agurrrrr/shepherd/internal/worker"
	"github.com/agurrrrr/shepherd/internal/worktree"
)

// errFake fails a run in the fake executors.
var errFake = errors.New("fake failure")

// Per-project parallelism (#18): the dispatcher runs several threads of one
// project at once in their git worktrees and merges successful runs back into
// the project folder. The embedded executor is replaced by an in-process fake
// that records the run folder and can edit files in it.

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=tester", "GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=tester", "GIT_COMMITTER_EMAIL=tester@example.com")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// newGitProject registers a project whose folder is a git repository with one
// commit holding base.txt ("line one").
func newGitProject(t *testing.T, client *ent.Client, name string, parallelism int) *ent.Project {
	t.Helper()
	dir := t.TempDir()
	gitRun(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("line one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", "base.txt")
	gitRun(t, dir, "commit", "-m", "initial")
	c := client.Project.Create().SetName(name).SetPath(dir)
	if parallelism != 0 {
		c = c.SetParallelism(parallelism)
	}
	return c.SaveX(context.Background())
}

func newThread(t *testing.T, client *ent.Client, proj *ent.Project, title string) *ent.Thread {
	t.Helper()
	return client.Thread.Create().
		SetKind(entThread.KindChat).
		SetTitle(title).
		SetProject(proj).
		SaveX(context.Background())
}

func newPendingInThread(t *testing.T, client *ent.Client, prompt string, proj *ent.Project, th *ent.Thread) *ent.Task {
	t.Helper()
	return client.Task.Create().
		SetPrompt(prompt).
		SetStatus(enttask.StatusPending).
		SetProject(proj).
		SetThread(th).
		SaveX(context.Background())
}

// worktreeFake records every run with its task and folder. While hold is set,
// runs block until release, so a test keeps tasks running across ticks. act,
// keyed by task ID, edits the run folder before the run waits on the gate.
type worktreeFake struct {
	mu    sync.Mutex
	runs  []fakeRun
	acts  map[int]func(runDir string)
	fails map[int]error
	gate  chan struct{}
}

type fakeTaskRun struct {
	TaskID int
	Sheep  string
	Path   string
}

func installWorktreeExecutors(t *testing.T, hold bool) *worktreeFake {
	t.Helper()
	f := &worktreeFake{acts: map[int]func(string){}, fails: map[int]error{}}
	if hold {
		f.gate = make(chan struct{})
	}
	run := func(ctx context.Context, provider, sheepName, projectPath string, opts worker.InteractiveOptions) (*worker.ExecuteResult, error) {
		f.mu.Lock()
		f.runs = append(f.runs, fakeRun{Provider: provider, Sheep: sheepName, Path: projectPath, Model: opts.Model, Slot: opts.Slot, Worktree: opts.Worktree})
		act := f.acts[opts.TaskID]
		fail := f.fails[opts.TaskID]
		f.mu.Unlock()
		if act != nil {
			act(projectPath)
		}
		if f.gate != nil {
			select {
			case <-f.gate:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if fail != nil {
			return nil, fail
		}
		return &worker.ExecuteResult{Result: "done"}, nil
	}
	worker.SetEmbeddedExecutor(func(ctx context.Context, sheepName, projectPath, _ string, opts worker.InteractiveOptions, _ context.CancelFunc, _ <-chan string) (*worker.ExecuteResult, error) {
		return run(ctx, "embedded", sheepName, projectPath, opts)
	})
	worker.SetMagiExecutor(func(ctx context.Context, sheepName, projectPath, _ string, opts worker.InteractiveOptions, _ context.CancelFunc) (*worker.ExecuteResult, error) {
		return run(ctx, "magi", sheepName, projectPath, opts)
	})
	t.Cleanup(func() {
		f.release()
		worker.SetEmbeddedExecutor(nil)
		worker.SetMagiExecutor(nil)
	})
	return f
}

func (f *worktreeFake) release() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.gate != nil {
		close(f.gate)
		f.gate = nil
	}
}

func (f *worktreeFake) seen() []fakeRun {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeRun(nil), f.runs...)
}

func (f *worktreeFake) waitRuns(t *testing.T, n int) []fakeRun {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if runs := f.seen(); len(runs) >= n {
			return runs
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("want %d runs, saw %+v", n, f.seen())
	return nil
}

// Parallelism 2: two threads run at once on different sheep in different
// worktrees; the third thread's task waits; the next tick starts it.
func TestDispatchParallelRunsTwoThreadsAtOnce(t *testing.T) {
	client := assignTestEnv(t)
	fake := installWorktreeExecutors(t, true)
	ctx := context.Background()

	proj := newGitProject(t, client, "para", 2)
	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	newSheep(t, client, "양돌이", sheep.ProviderEmbedded, "")
	th1 := newThread(t, client, proj, "one")
	th2 := newThread(t, client, proj, "two")
	th3 := newThread(t, client, proj, "three")
	t1 := newPendingInThread(t, client, "work one", proj, th1)
	t2 := newPendingInThread(t, client, "work two", proj, th2)
	t3 := newPendingInThread(t, client, "work three", proj, th3)

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	runs := fake.waitRuns(t, 2)

	if runs[0].Sheep == runs[1].Sheep {
		t.Errorf("both runs went to sheep %q, want two different sheep", runs[0].Sheep)
	}
	if runs[0].Path == runs[1].Path {
		t.Errorf("both runs work in %q, want different worktrees", runs[0].Path)
	}
	for _, r := range runs {
		if !strings.Contains(r.Path, ".worktrees") {
			t.Errorf("run folder %q is not a worktree folder", r.Path)
		}
	}
	if got := client.Task.GetX(ctx, t3.ID).Status; got != enttask.StatusPending {
		t.Errorf("third task status = %s, want pending at the parallelism ceiling", got)
	}
	if got := assignedSheep(t, client, t3.ID); got != "" {
		t.Errorf("third task got sheep %q at the parallelism ceiling", got)
	}

	fake.release()
	waitTaskSettled(t, client, runs[0].Sheep, t1.ID)
	waitTaskSettled(t, client, runs[1].Sheep, t2.ID)

	p.checkAndExecutePendingTasks()
	thirdSheep := assignedSheep(t, client, t3.ID)
	if thirdSheep == "" {
		t.Fatal("third task was not dispatched after the first two finished")
	}
	waitTaskSettled(t, client, thirdSheep, t3.ID)
}

// Two tasks of one thread run one after the other and reuse the same
// worktree, whatever the parallelism.
func TestDispatchParallelSameThreadRunsOneAtATime(t *testing.T) {
	client := assignTestEnv(t)
	fake := installWorktreeExecutors(t, true)
	ctx := context.Background()

	proj := newGitProject(t, client, "serial", 2)
	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	newSheep(t, client, "양돌이", sheep.ProviderEmbedded, "")
	th := newThread(t, client, proj, "one")
	t1 := newPendingInThread(t, client, "first", proj, th)
	t2 := newPendingInThread(t, client, "second", proj, th)

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	fake.waitRuns(t, 1)

	if got := client.Task.GetX(ctx, t2.ID).Status; got != enttask.StatusPending {
		t.Fatalf("second task status = %s, want pending while the thread runs a task", got)
	}

	fake.release()
	waitTaskSettled(t, client, assignedSheep(t, client, t1.ID), t1.ID)
	p.checkAndExecutePendingTasks()
	fake.waitRuns(t, 2)
	waitTaskSettled(t, client, assignedSheep(t, client, t2.ID), t2.ID)

	runs := fake.seen()
	if runs[0].Path != runs[1].Path {
		t.Errorf("same thread ran in %q then %q, want the same worktree", runs[0].Path, runs[1].Path)
	}
}

// A successful run merges its worktree changes into the project folder and
// the thread shows merged. The user's uncommitted change is included in the
// worktree start point and stays in the project folder after the merge.
func TestDispatchParallelMergesIntoProjectFolder(t *testing.T) {
	client := assignTestEnv(t)
	fake := installWorktreeExecutors(t, false)
	ctx := context.Background()

	proj := newGitProject(t, client, "merge", 2)
	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	th := newThread(t, client, proj, "one")
	if err := os.WriteFile(filepath.Join(proj.Path, "user.txt"), []byte("user change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	task := newPendingInThread(t, client, "add agent file", proj, th)
	fake.acts[task.ID] = func(runDir string) {
		if _, err := os.Stat(filepath.Join(runDir, "user.txt")); err != nil {
			t.Errorf("worktree missed the user's uncommitted change: %v", err)
		}
		if err := os.WriteFile(filepath.Join(runDir, "agent.txt"), []byte("agent change\n"), 0o644); err != nil {
			t.Errorf("write agent file: %v", err)
		}
	}

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	row := waitTaskSettled(t, client, assignedSheep(t, client, task.ID), task.ID)
	if row.Status != enttask.StatusCompleted {
		t.Fatalf("task status = %s (err %q), want completed", row.Status, row.Error)
	}

	merged, err := os.ReadFile(filepath.Join(proj.Path, "agent.txt"))
	if err != nil || string(merged) != "agent change\n" {
		t.Errorf("project folder agent.txt = %q, err %v; want the merged change", merged, err)
	}
	if _, err := os.Stat(filepath.Join(proj.Path, "user.txt")); err != nil {
		t.Errorf("the user's uncommitted change is gone after the merge: %v", err)
	}
	th = client.Thread.GetX(ctx, th.ID)
	if th.MergeState != entThread.MergeStateMerged {
		t.Errorf("thread merge_state = %q, want merged", th.MergeState)
	}
	if !strings.Contains(strings.Join(row.Output, "\n"), "🔀 merged") {
		t.Errorf("task output lacks the merge line: %+v", row.Output)
	}
	if row.MergedAt.IsZero() || row.MergePre == "" || row.MergePost == "" {
		t.Errorf("merge record = merged_at:%v pre:%q post:%q, want all set",
			row.MergedAt, row.MergePre, row.MergePost)
	}
	refs, err := checkpoint.ListTaskRefs(ctx, proj.Path)
	if err != nil {
		t.Fatalf("ListTaskRefs: %v", err)
	}
	hasRef := map[string]bool{}
	for _, ref := range refs[task.ID] {
		hasRef[ref] = true
	}
	for _, kind := range []string{"merge-pre", "merge-post"} {
		ref := checkpoint.TaskRef(task.ID, kind)
		if !hasRef[ref] {
			t.Errorf("task refs = %v, want %s", refs[task.ID], ref)
		}
		if got, ok := checkpoint.ResolveRef(ctx, proj.Path, ref); !ok || got == "" {
			t.Errorf("%s does not resolve: %q %v", ref, got, ok)
		}
	}
	if got, _ := checkpoint.ResolveRef(ctx, proj.Path, checkpoint.TaskRef(task.ID, "merge-pre")); got != row.MergePre {
		t.Errorf("merge-pre ref = %q, want %q", got, row.MergePre)
	}
	if got, _ := checkpoint.ResolveRef(ctx, proj.Path, checkpoint.TaskRef(task.ID, "merge-post")); got != row.MergePost {
		t.Errorf("merge-post ref = %q, want %q", got, row.MergePost)
	}
}

// Two threads edit the same line. The first merge lands; the second merge
// conflicts: the project folder keeps the first result and the second thread
// shows conflict with the file listed.
func TestDispatchParallelMergeConflict(t *testing.T) {
	client := assignTestEnv(t)
	fake := installWorktreeExecutors(t, true)
	ctx := context.Background()

	proj := newGitProject(t, client, "conflict", 2)
	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	newSheep(t, client, "양돌이", sheep.ProviderEmbedded, "")
	th1 := newThread(t, client, proj, "one")
	th2 := newThread(t, client, proj, "two")
	t1 := newPendingInThread(t, client, "edit line one", proj, th1)
	t2 := newPendingInThread(t, client, "edit line one too", proj, th2)

	fake.acts[t1.ID] = func(runDir string) {
		if err := os.WriteFile(filepath.Join(runDir, "base.txt"), []byte("first change\n"), 0o644); err != nil {
			t.Errorf("write first change: %v", err)
		}
	}
	fake.acts[t2.ID] = func(runDir string) {
		if err := os.WriteFile(filepath.Join(runDir, "base.txt"), []byte("second change\n"), 0o644); err != nil {
			t.Errorf("write second change: %v", err)
		}
		// Wait until the first task is completed: its merge landed before
		// CompleteTaskWithTokens, so the project folder holds the first
		// change when this run's merge starts.
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if client.Task.GetX(ctx, t1.ID).Status == enttask.StatusCompleted {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Error("the first task did not complete in time")
	}

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	fake.waitRuns(t, 2)
	fake.release()

	waitTaskSettled(t, client, assignedSheep(t, client, t1.ID), t1.ID)
	waitTaskSettled(t, client, assignedSheep(t, client, t2.ID), t2.ID)

	content, err := os.ReadFile(filepath.Join(proj.Path, "base.txt"))
	if err != nil || string(content) != "first change\n" {
		t.Errorf("project folder base.txt = %q, err %v; want the first merge's result", content, err)
	}
	th2 = client.Thread.GetX(ctx, th2.ID)
	if th2.MergeState != entThread.MergeStateConflict {
		t.Errorf("second thread merge_state = %q, want conflict", th2.MergeState)
	}
	if !strings.Contains(th2.MergeDetail, "base.txt") {
		t.Errorf("merge_detail = %q, want the conflicting file listed", th2.MergeDetail)
	}
	if th1 := client.Thread.GetX(ctx, th1.ID); th1.MergeState != entThread.MergeStateMerged {
		t.Errorf("first thread merge_state = %q, want merged", th1.MergeState)
	}
}

// A failed run's worktree changes are not merged yet; a later successful task
// of the same conversation merges them together and records merged_at and the
// merge snapshots on both tasks.
func TestDispatchParallelFailedTaskKeepsWorktreePending(t *testing.T) {
	client := assignTestEnv(t)
	fake := installWorktreeExecutors(t, false)
	ctx := context.Background()

	proj := newGitProject(t, client, "failed", 2)
	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	th := newThread(t, client, proj, "one")
	task := newPendingInThread(t, client, "will fail", proj, th)
	fake.fails[task.ID] = errFake

	fake.acts[task.ID] = func(runDir string) {
		if err := os.WriteFile(filepath.Join(runDir, "agent.txt"), []byte("unmerged\n"), 0o644); err != nil {
			t.Errorf("write agent file: %v", err)
		}
	}

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	row := waitTaskSettled(t, client, assignedSheep(t, client, task.ID), task.ID)
	if row.Status != enttask.StatusFailed {
		t.Fatalf("task status = %s, want failed", row.Status)
	}

	if _, err := os.Stat(filepath.Join(proj.Path, "agent.txt")); err == nil {
		t.Error("a failed run's change reached the project folder; want no merge")
	}
	th = client.Thread.GetX(ctx, th.ID)
	if th.MergeState != entThread.MergeStatePending {
		t.Errorf("thread merge_state = %q, want pending", th.MergeState)
	}
}

func TestDispatchParallelFailedTaskMergedWithNextRun(t *testing.T) {
	setCheckpointEnabled(t, true)
	client := assignTestEnv(t)
	fake := installWorktreeExecutors(t, false)
	ctx := context.Background()

	proj := newGitProject(t, client, "failed-then-merged", 2)
	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	th := newThread(t, client, proj, "one")
	first := newPendingInThread(t, client, "will fail", proj, th)
	second := newPendingInThread(t, client, "will merge", proj, th)
	fake.fails[first.ID] = errFake
	fake.acts[first.ID] = func(runDir string) {
		if err := os.WriteFile(filepath.Join(runDir, "first.txt"), []byte("first\n"), 0o644); err != nil {
			t.Errorf("write first file: %v", err)
		}
	}
	fake.acts[second.ID] = func(runDir string) {
		if err := os.WriteFile(filepath.Join(runDir, "second.txt"), []byte("second\n"), 0o644); err != nil {
			t.Errorf("write second file: %v", err)
		}
	}

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	firstRow := waitTaskSettled(t, client, assignedSheep(t, client, first.ID), first.ID)
	if firstRow.Status != enttask.StatusFailed {
		t.Fatalf("first task status = %s, want failed", firstRow.Status)
	}
	if !firstRow.MergedAt.IsZero() {
		t.Fatalf("failed task merged_at = %v before any merge, want unset", firstRow.MergedAt)
	}

	p.checkAndExecutePendingTasks()
	secondRow := waitTaskSettled(t, client, assignedSheep(t, client, second.ID), second.ID)
	if secondRow.Status != enttask.StatusCompleted {
		t.Fatalf("second task status = %s (err %q), want completed", secondRow.Status, secondRow.Error)
	}
	for _, name := range []string{"first.txt", "second.txt"} {
		if _, err := os.Stat(filepath.Join(proj.Path, name)); err != nil {
			t.Errorf("project folder missing %s after merge: %v", name, err)
		}
	}

	firstRow = client.Task.GetX(ctx, first.ID)
	secondRow = client.Task.GetX(ctx, second.ID)
	for _, row := range []*ent.Task{firstRow, secondRow} {
		if row.MergedAt.IsZero() || row.MergePre == "" || row.MergePost == "" {
			t.Errorf("task #%d merge record = merged_at:%v pre:%q post:%q, want all set",
				row.ID, row.MergedAt, row.MergePre, row.MergePost)
		}
		if _, ok := checkpoint.ResolveRef(ctx, proj.Path, checkpoint.TaskRef(row.ID, "merge-pre")); !ok {
			t.Errorf("task #%d missing merge-pre ref", row.ID)
		}
		if _, ok := checkpoint.ResolveRef(ctx, proj.Path, checkpoint.TaskRef(row.ID, "merge-post")); !ok {
			t.Errorf("task #%d missing merge-post ref", row.ID)
		}
	}
}

// Parallelism 1 (the default): the task runs in the project folder and no
// worktree is created.
func TestDispatchParallelOneRunsInProjectFolder(t *testing.T) {
	client := assignTestEnv(t)
	fake := installWorktreeExecutors(t, false)
	ctx := context.Background()

	proj := newGitProject(t, client, "solo", 1)
	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	th := newThread(t, client, proj, "one")
	task := newPendingInThread(t, client, "work", proj, th)

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	waitTaskSettled(t, client, assignedSheep(t, client, task.ID), task.ID)

	runs := fake.seen()
	if len(runs) != 1 || runs[0].Path != proj.Path {
		t.Fatalf("runs = %+v, want one run in the project folder %q", runs, proj.Path)
	}
	list, err := projectWorktreeManager(proj.Path).List(ctx, proj.Path)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Errorf("worktrees = %+v, want none at parallelism 1", list)
	}
}

// A project that is no longer a git repository falls back to the project
// folder with one line in the output: no worktree folder, no merge line.
func TestDispatchParallelNonGitFolderFallsBack(t *testing.T) {
	client := assignTestEnv(t)
	fake := installWorktreeExecutors(t, false)
	ctx := context.Background()

	dir := t.TempDir()
	proj := client.Project.Create().SetName("nogit").SetPath(dir).SetParallelism(2).SaveX(ctx)
	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	th := newThread(t, client, proj, "one")
	task := newPendingInThread(t, client, "work", proj, th)

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	row := waitTaskSettled(t, client, assignedSheep(t, client, task.ID), task.ID)
	if row.Status != enttask.StatusCompleted {
		t.Fatalf("task status = %s (err %q), want completed", row.Status, row.Error)
	}

	runs := fake.seen()
	if len(runs) != 1 || runs[0].Path != proj.Path {
		t.Fatalf("runs = %+v, want one run in the project folder %q", runs, proj.Path)
	}
	out := strings.Join(row.Output, "\n")
	if !strings.Contains(out, "🌳 parallelism is set but the project folder is not a git repository") {
		t.Errorf("task output lacks the fallback line: %+v", row.Output)
	}
	if strings.Contains(out, "🔀") {
		t.Errorf("task output has a merge line, want none in the fallback: %+v", row.Output)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), filepath.Base(dir)+".worktrees")); err == nil {
		t.Error("the .worktrees folder was created next to a non-git project")
	}
	th = client.Thread.GetX(ctx, th.ID)
	if th.MergeState != entThread.MergeStateNone {
		t.Errorf("thread merge_state = %q, want none", th.MergeState)
	}
}

// max_concurrent_tasks and concurrency_limits still cap dispatch below the
// project's parallelism.
func TestDispatchCeilingsBeatParallelism(t *testing.T) {
	cases := []struct {
		name   string
		global int
		groups map[string]int
	}{
		{name: "global ceiling", global: 1},
		{name: "group limit", groups: map[string]int{"embedded": 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := assignTestEnv(t)
			fake := installWorktreeExecutors(t, true)
			ctx := context.Background()
			viper.Set("max_concurrent_tasks", tc.global)
			viper.Set("concurrency_limits", tc.groups)

			proj := newGitProject(t, client, "capped", 2)
			newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
			newSheep(t, client, "양돌이", sheep.ProviderEmbedded, "")
			th1 := newThread(t, client, proj, "one")
			th2 := newThread(t, client, proj, "two")
			t1 := newPendingInThread(t, client, "one", proj, th1)
			t2 := newPendingInThread(t, client, "two", proj, th2)

			p := NewProcessor(time.Second)
			p.checkAndExecutePendingTasks()
			fake.waitRuns(t, 1)

			if got := client.Task.GetX(ctx, t2.ID).Status; got != enttask.StatusPending {
				t.Fatalf("second task status = %s, want pending under the ceiling", got)
			}
			fake.release()
			waitTaskSettled(t, client, assignedSheep(t, client, t1.ID), t1.ID)
		})
	}
}

// A task of a conflicted thread waits until the conflict is resolved
// (stage 3, issue #19): it is not dispatched at all.
func TestDispatchConflictedThreadWaits(t *testing.T) {
	client := assignTestEnv(t)
	fake := installWorktreeExecutors(t, false)
	ctx := context.Background()

	proj := newGitProject(t, client, "blocked", 2)
	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	th := newThread(t, client, proj, "one")
	client.Thread.UpdateOneID(th.ID).SetMergeState(entThread.MergeStateConflict).ExecX(ctx)
	task := newPendingInThread(t, client, "work", proj, th)

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()

	if got := client.Task.GetX(ctx, task.ID).Status; got != enttask.StatusPending {
		t.Errorf("task status = %s, want pending while its thread is conflicted", got)
	}
	if runs := fake.seen(); len(runs) != 0 {
		t.Errorf("runs = %+v, want none for a conflicted thread", runs)
	}
	if got := assignedSheep(t, client, task.ID); got != "" {
		t.Errorf("task got sheep %q while its thread is conflicted", got)
	}
}

// A Sync conflict at the start of a run stops the run before the provider is
// invoked: the thread goes to conflict and the project folder is untouched.
func TestDispatchSyncConflictStopsTheRun(t *testing.T) {
	client := assignTestEnv(t)
	fake := installWorktreeExecutors(t, false)
	ctx := context.Background()

	proj := newGitProject(t, client, "syncconf", 2)
	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	th := newThread(t, client, proj, "one")
	task := newPendingInThread(t, client, "work", proj, th)

	// The thread's worktree exists with an unmerged edit, and the project
	// folder holds a different edit of the same line.
	mgr := newProjectWorktreeManager(proj.Path)
	snap, err := checkpoint.Take(ctx, proj.Path, "", "test start point")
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
	if err := os.WriteFile(filepath.Join(wt.WorkDir, "base.txt"), []byte("worktree change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj.Path, "base.txt"), []byte("project change\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	row := waitTaskSettled(t, client, assignedSheep(t, client, task.ID), task.ID)
	if row.Status != enttask.StatusFailed {
		t.Fatalf("task status = %s, want failed with the sync conflict", row.Status)
	}
	if runs := fake.seen(); len(runs) != 0 {
		t.Errorf("runs = %+v, want the provider never invoked", runs)
	}
	th = client.Thread.GetX(ctx, th.ID)
	if th.MergeState != entThread.MergeStateConflict {
		t.Errorf("thread merge_state = %q, want conflict", th.MergeState)
	}
	if !strings.Contains(th.MergeDetail, "base.txt") {
		t.Errorf("merge_detail = %q, want the conflicting file listed", th.MergeDetail)
	}
	content, err := os.ReadFile(filepath.Join(proj.Path, "base.txt"))
	if err != nil || string(content) != "project change\n" {
		t.Errorf("project folder base.txt = %q, err %v; want it untouched", content, err)
	}
}

// The daemon died mid-run: after recovery the thread whose worktree still
// holds changes shows pending.
func TestRecoverStuckTasksMarksPendingWorktreeThread(t *testing.T) {
	client := assignTestEnv(t)
	ctx := context.Background()

	proj := newGitProject(t, client, "crashed", 2)
	th := newThread(t, client, proj, "one")
	mgr := newProjectWorktreeManager(proj.Path)
	snap, err := checkpoint.Take(ctx, proj.Path, "", "test start point")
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
	if err := os.WriteFile(filepath.Join(wt.WorkDir, "agent.txt"), []byte("left behind\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	client.Task.Create().
		SetPrompt("crashed").
		SetStatus(enttask.StatusRunning).
		SetProject(proj).
		SetThread(th).
		SaveX(ctx)

	if _, err := RecoverStuckTasks(); err != nil {
		t.Fatalf("RecoverStuckTasks: %v", err)
	}
	th = client.Thread.GetX(ctx, th.ID)
	if th.MergeState != entThread.MergeStatePending {
		t.Errorf("thread merge_state = %q, want pending after recovery", th.MergeState)
	}
}

// After a merged task is reverted in the project folder, the next task of its
// conversation starts with Sync and brings the worktree back in line with the
// reverted project folder.
func TestDispatchParallelSyncAlignsWorktreeAfterMergedRevert(t *testing.T) {
	setCheckpointEnabled(t, true)
	client := assignTestEnv(t)
	fake := installWorktreeExecutors(t, false)
	ctx := context.Background()

	proj := newGitProject(t, client, "sync-revert", 2)
	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	th := newThread(t, client, proj, "one")
	task := newPendingInThread(t, client, "add agent file", proj, th)
	fake.acts[task.ID] = func(runDir string) {
		if err := os.WriteFile(filepath.Join(runDir, "agent.txt"), []byte("agent change\n"), 0o644); err != nil {
			t.Errorf("write agent file: %v", err)
		}
	}

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	row := waitTaskSettled(t, client, assignedSheep(t, client, task.ID), task.ID)
	if row.Status != enttask.StatusCompleted {
		t.Fatalf("task status = %s (err %q), want completed", row.Status, row.Error)
	}
	agentPath := filepath.Join(proj.Path, "agent.txt")
	if _, err := os.Stat(agentPath); err != nil {
		t.Fatalf("merged agent.txt missing from project: %v", err)
	}

	// Reverting the merged task in the project folder removes only its change.
	tr, err := checkpoint.Transplant(ctx, proj.Path, row.CheckpointEnd, row.CheckpointStart, "", "", false)
	if err != nil {
		t.Fatalf("revert transplant: %v (start=%q end=%q errText=%q)", err, row.CheckpointStart, row.CheckpointEnd, row.CheckpointError)
	}
	if !tr.Changed {
		t.Fatalf("revert transplant changed=false (start=%q end=%q)", row.CheckpointStart, row.CheckpointEnd)
	}
	if _, err := os.Stat(agentPath); !os.IsNotExist(err) {
		t.Fatalf("project agent.txt still exists after revert: %v", err)
	}

	next := newPendingInThread(t, client, "next task", proj, th)
	sawReverted := false
	fake.acts[next.ID] = func(runDir string) {
		if _, err := os.Stat(filepath.Join(runDir, "agent.txt")); os.IsNotExist(err) {
			sawReverted = true
		} else {
			t.Errorf("worktree still has the reverted agent.txt before the next run: %v", err)
		}
	}
	p.checkAndExecutePendingTasks()
	waitTaskSettled(t, client, assignedSheep(t, client, next.ID), next.ID)
	if !sawReverted {
		t.Error("next run did not observe the synced worktree")
	}
	if got, _ := os.ReadFile(filepath.Join(proj.Path, "base.txt")); string(got) != "line one\n" {
		t.Errorf("project base.txt = %q, want unchanged", got)
	}
}
