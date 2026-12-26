package queue

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/viper"

	"github.com/agurrrrr/shepherd/ent"
	"github.com/agurrrrr/shepherd/ent/sheep"
	"github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/internal/worker"
)

// Task-based assignment: the processor walks pending tasks and picks an
// idle sheep for each one. The embedded and magi executors are replaced by
// in-process fakes so runs never start a provider CLI.

// fakeRun is one run seen by the fake executors.
type fakeRun struct {
	Provider string
	Sheep    string
	Path     string
	Model    string
	Slot     int
	Worktree string
}

// fakeExecutors records every run. While hold is set, runs block until
// release is called, so a test can keep a task running across ticks.
type fakeExecutors struct {
	mu   sync.Mutex
	runs []fakeRun
	gate chan struct{}
}

func installFakeExecutors(t *testing.T, hold bool) *fakeExecutors {
	t.Helper()
	f := &fakeExecutors{}
	if hold {
		f.gate = make(chan struct{})
	}
	run := func(ctx context.Context, provider, sheepName, projectPath string, opts worker.InteractiveOptions) (*worker.ExecuteResult, error) {
		f.mu.Lock()
		f.runs = append(f.runs, fakeRun{Provider: provider, Sheep: sheepName, Path: projectPath, Model: opts.Model})
		f.mu.Unlock()
		if f.gate != nil {
			select {
			case <-f.gate:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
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

func (f *fakeExecutors) release() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.gate != nil {
		close(f.gate)
		f.gate = nil
	}
}

func (f *fakeExecutors) seen() []fakeRun {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeRun(nil), f.runs...)
}

// waitRuns waits until n runs have reached the fake executor.
func (f *fakeExecutors) waitRuns(t *testing.T, n int) []fakeRun {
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

func assignTestEnv(t *testing.T) *ent.Client {
	t.Helper()
	client := withTestDB(t)
	viper.Set("max_concurrent_tasks", 0)
	viper.Set("concurrency_limits", map[string]int{})
	viper.Set("default_provider", "embedded")
	for _, p := range []string{"claude", "opencode", "pi", "grok", "embedded", "magi"} {
		viper.Set("provider_enabled_"+p, true)
	}
	t.Cleanup(func() {
		viper.Set("max_concurrent_tasks", 0)
		viper.Set("concurrency_limits", map[string]int{})
		viper.Set("default_provider", nil)
	})
	return client
}

func newSheep(t *testing.T, client *ent.Client, name string, provider sheep.Provider, model string) *ent.Sheep {
	t.Helper()
	c := client.Sheep.Create().SetName(name).SetStatus(sheep.StatusIdle).SetProvider(provider)
	if model != "" {
		c = c.SetModel(model)
	}
	return c.SaveX(context.Background())
}

func newProject(t *testing.T, client *ent.Client, name, defaultProvider string) *ent.Project {
	t.Helper()
	c := client.Project.Create().SetName(name).SetPath(t.TempDir())
	if defaultProvider != "" {
		c = c.SetDefaultProvider(defaultProvider)
	}
	return c.SaveX(context.Background())
}

func newPending(t *testing.T, client *ent.Client, prompt string, proj *ent.Project) *ent.Task {
	t.Helper()
	return client.Task.Create().SetPrompt(prompt).SetStatus(task.StatusPending).
		SetProject(proj).SaveX(context.Background())
}

func assignedSheep(t *testing.T, client *ent.Client, taskID int) string {
	t.Helper()
	s, err := client.Task.Query().Where(task.ID(taskID)).QuerySheep().Only(context.Background())
	if err != nil {
		return ""
	}
	return s.Name
}

// One sheep, two projects: the sheep runs the task of each project in turn,
// and each run works in its own project's directory.
func TestDispatchOneSheepRunsTasksOfTwoProjects(t *testing.T) {
	client := assignTestEnv(t)
	fake := installFakeExecutors(t, false)

	alpha := newProject(t, client, "alpha", "")
	beta := newProject(t, client, "beta", "")
	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	first := newPending(t, client, "alpha work", alpha)
	second := newPending(t, client, "beta work", beta)

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	if got := client.Task.GetX(context.Background(), second.ID).Status; got != task.StatusPending {
		t.Fatalf("second task status = %s, want pending while the only sheep is busy", got)
	}
	waitTaskSettled(t, client, "양순이", first.ID)

	p.checkAndExecutePendingTasks()
	waitTaskSettled(t, client, "양순이", second.ID)

	runs := fake.seen()
	if len(runs) != 2 {
		t.Fatalf("runs = %+v, want 2", runs)
	}
	if runs[0].Sheep != "양순이" || runs[0].Path != alpha.Path {
		t.Errorf("first run = %+v, want 양순이 in %s", runs[0], alpha.Path)
	}
	if runs[1].Sheep != "양순이" || runs[1].Path != beta.Path {
		t.Errorf("second run = %+v, want 양순이 in %s", runs[1], beta.Path)
	}
	for _, id := range []int{first.ID, second.ID} {
		if got := assignedSheep(t, client, id); got != "양순이" {
			t.Errorf("task #%d sheep = %q, want 양순이 recorded on the row", id, got)
		}
	}
}

// One project, two idle sheep, two pending tasks: only one task of the
// project runs at a time.
func TestDispatchRunsOneTaskPerProject(t *testing.T) {
	client := assignTestEnv(t)
	fake := installFakeExecutors(t, true)
	ctx := context.Background()

	proj := newProject(t, client, "solo", "")
	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	newSheep(t, client, "양돌이", sheep.ProviderEmbedded, "")
	first := newPending(t, client, "one", proj)
	second := newPending(t, client, "two", proj)

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	fake.waitRuns(t, 1)
	p.checkAndExecutePendingTasks()

	if got := client.Task.GetX(ctx, second.ID).Status; got != task.StatusPending {
		t.Fatalf("second task status = %s, want pending while the project runs a task", got)
	}
	if got := assignedSheep(t, client, second.ID); got != "" {
		t.Fatalf("second task got sheep %q while the project was busy", got)
	}

	fake.release()
	firstSheep := assignedSheep(t, client, first.ID)
	waitTaskSettled(t, client, firstSheep, first.ID)
	p.checkAndExecutePendingTasks()
	secondSheep := assignedSheep(t, client, second.ID)
	if secondSheep == "" {
		t.Fatal("second task was not dispatched after the first finished")
	}
	waitTaskSettled(t, client, secondSheep, second.ID)
	if runs := fake.seen(); len(runs) != 2 {
		t.Fatalf("runs = %+v, want 2", runs)
	}
}

// A task claimed by a dispatch stays pending until its goroutine calls
// StartTask. A tick in that window must still see its project as busy.
func TestDispatchProjectGateCountsClaimedTask(t *testing.T) {
	client := assignTestEnv(t)
	installFakeExecutors(t, false)
	ctx := context.Background()

	proj := newProject(t, client, "claimed", "")
	claimed := newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	newSheep(t, client, "양돌이", sheep.ProviderEmbedded, "")
	first := client.Task.Create().SetPrompt("claimed").SetStatus(task.StatusPending).
		SetProject(proj).SetSheep(claimed).SaveX(ctx)
	second := newPending(t, client, "next", proj)
	if !worker.ClaimDispatch("양순이", first.ID) {
		t.Fatal("claim failed")
	}
	t.Cleanup(func() { worker.ReleaseDispatch("양순이", first.ID) })

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()

	if got := client.Task.GetX(ctx, second.ID).Status; got != task.StatusPending {
		t.Fatalf("second task status = %s, want pending behind the claimed task", got)
	}
	if worker.IsTaskRunning("양돌이") {
		t.Fatal("the idle sheep took a task of a project whose task is claimed")
	}
}

// The provider comes from the task, then the issue, then the project default,
// then the global default_provider, and a sheep of that provider runs it. A
// model set on the deciding level is recorded on the task row.
func TestDispatchPicksSheepByProviderPriority(t *testing.T) {
	cases := []struct {
		name      string
		global    string
		project   string
		projModel string
		issue     string
		task      string
		wantSheep string
		wantModel string
	}{
		{name: "global", global: "magi", wantSheep: "마기"},
		{name: "project over global", global: "magi", project: "embedded", projModel: "ep-1", wantSheep: "엠베", wantModel: "ep-1"},
		{name: "issue over project", global: "embedded", project: "embedded", projModel: "ep-1", issue: "magi", wantSheep: "마기"},
		{name: "task over issue", global: "magi", project: "magi", issue: "magi", task: "embedded", wantSheep: "엠베"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := assignTestEnv(t)
			installFakeExecutors(t, false)
			ctx := context.Background()
			viper.Set("default_provider", tc.global)

			newSheep(t, client, "엠베", sheep.ProviderEmbedded, "")
			newSheep(t, client, "마기", sheep.ProviderMagi, "")
			pc := client.Project.Create().SetName("prio").SetPath(t.TempDir())
			if tc.project != "" {
				pc = pc.SetDefaultProvider(tc.project).SetDefaultModel(tc.projModel)
			}
			proj := pc.SaveX(ctx)
			tcreate := client.Task.Create().SetPrompt("work").SetStatus(task.StatusPending).SetProject(proj)
			if tc.issue != "" {
				iss := client.Issue.Create().SetTitle("issue").SetProject(proj).SetProvider(tc.issue).SaveX(ctx)
				tcreate = tcreate.SetIssue(iss)
			}
			if tc.task != "" {
				tcreate = tcreate.SetProviderOverride(tc.task)
			}
			created := tcreate.SaveX(ctx)

			p := NewProcessor(time.Second)
			p.checkAndExecutePendingTasks()

			if got := assignedSheep(t, client, created.ID); got != tc.wantSheep {
				t.Fatalf("sheep = %q, want %q", got, tc.wantSheep)
			}
			row := waitTaskSettled(t, client, tc.wantSheep, created.ID)
			if row.Model != tc.wantModel {
				t.Errorf("task model = %q, want %q", row.Model, tc.wantModel)
			}
		})
	}
}

// A retry is assigned from what its project says today (shepherd #79). The
// model on a finished row is the one that run resolved from the project as it
// was then; copied to the retry, it reached the provider the project moved to.
func TestRetryRunsOnTheProviderAndModelOfToday(t *testing.T) {
	client := assignTestEnv(t)
	fake := installFakeExecutors(t, false)
	ctx := context.Background()

	newSheep(t, client, "엠베", sheep.ProviderEmbedded, "")
	newSheep(t, client, "마기", sheep.ProviderMagi, "")
	proj := client.Project.Create().SetName("moved").SetPath(t.TempDir()).
		SetDefaultProvider("embedded").SetDefaultModel("ep-1").SaveX(ctx)
	first := newPending(t, client, "work", proj)

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	if row := waitTaskSettled(t, client, "엠베", first.ID); row.Model != "ep-1" {
		t.Fatalf("first run model = %q, want the project's ep-1", row.Model)
	}
	finish(t, client, first.ID, task.StatusFailed)
	client.Project.UpdateOneID(proj.ID).SetDefaultProvider("magi").ClearDefaultModel().ExecX(ctx)

	orig, err := GetTask(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := CreateRetryTask(orig)
	if err != nil {
		t.Fatal(err)
	}
	p.checkAndExecutePendingTasks()
	waitTaskSettled(t, client, "마기", retry.ID)

	runs := fake.seen()
	if len(runs) != 2 {
		t.Fatalf("runs = %+v, want 2", runs)
	}
	if runs[0].Provider != "embedded" || runs[0].Model != "ep-1" {
		t.Errorf("first run = %+v, want embedded on ep-1", runs[0])
	}
	if runs[1].Provider != "magi" || runs[1].Model != "" {
		t.Errorf("retry = %+v, want magi on its own default model", runs[1])
	}
}

// No sheep of the required provider: the task does not wait forever but fails
// with a reason that names the provider to create a sheep for.
func TestDispatchFailsWhenNoSheepForProvider(t *testing.T) {
	client := assignTestEnv(t)
	installFakeExecutors(t, false)

	newSheep(t, client, "엠베", sheep.ProviderEmbedded, "")
	proj := newProject(t, client, "groky", "grok")
	created := newPending(t, client, "needs grok", proj)

	var failReason string
	p := NewProcessor(time.Second)
	p.OnTaskFail = func(ev TaskFailEvent) { failReason = ev.ErrMsg }
	p.checkAndExecutePendingTasks()

	row := client.Task.GetX(context.Background(), created.ID)
	if row.Status != task.StatusFailed {
		t.Fatalf("status = %s, want failed", row.Status)
	}
	if !strings.Contains(row.Error, "create a sheep with provider 'grok'") {
		t.Errorf("error = %q, want it to name the provider to create a sheep for", row.Error)
	}
	if failReason != row.Error {
		t.Errorf("OnTaskFail reason = %q, want %q", failReason, row.Error)
	}
}

// A task pinned to a sheep waits for that sheep even while another sheep of
// the same provider is idle.
func TestDispatchPinnedTaskWaitsForItsSheep(t *testing.T) {
	client := assignTestEnv(t)
	installFakeExecutors(t, false)
	ctx := context.Background()

	proj := newProject(t, client, "pinned", "")
	busy := newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	newSheep(t, client, "양돌이", sheep.ProviderEmbedded, "")
	client.Sheep.UpdateOneID(busy.ID).SetStatus(sheep.StatusWorking).ExecX(ctx)
	created := client.Task.Create().SetPrompt("only 양순이").SetStatus(task.StatusPending).
		SetProject(proj).SetSheep(busy).SaveX(ctx)

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	if got := client.Task.GetX(ctx, created.ID).Status; got != task.StatusPending {
		t.Fatalf("status = %s, want pending while the pinned sheep is busy", got)
	}
	if worker.IsTaskRunning("양돌이") {
		t.Fatal("another idle sheep took a pinned task")
	}

	client.Sheep.UpdateOneID(busy.ID).SetStatus(sheep.StatusIdle).ExecX(ctx)
	p.checkAndExecutePendingTasks()
	row := waitTaskSettled(t, client, "양순이", created.ID)
	if row.Status != task.StatusCompleted {
		t.Fatalf("status = %s (%q), want completed on the pinned sheep", row.Status, row.Error)
	}
	if got := assignedSheep(t, client, created.ID); got != "양순이" {
		t.Errorf("sheep = %q, want 양순이", got)
	}
}

// A pending task pinned to a sheep whose provider_override names another
// provider runs on that sheep with the override provider. v0.4.5 rate-limit
// handoff follow-ups (#675) are rows of this shape, so they must still run
// after an upgrade.
func TestDispatchPinnedTaskRunsProviderOverrideOnItsSheep(t *testing.T) {
	client := assignTestEnv(t)
	fake := installFakeExecutors(t, false)
	ctx := context.Background()

	proj := newProject(t, client, "handoff", "")
	pinned := newSheep(t, client, "양순이", sheep.ProviderMagi, "")
	newSheep(t, client, "엠베", sheep.ProviderEmbedded, "")
	created := client.Task.Create().SetPrompt("continue on embedded").SetStatus(task.StatusPending).
		SetProject(proj).SetSheep(pinned).SetProviderOverride("embedded").SaveX(ctx)

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	row := waitTaskSettled(t, client, "양순이", created.ID)
	if row.Status != task.StatusCompleted {
		t.Fatalf("status = %s (%q), want completed on the pinned sheep", row.Status, row.Error)
	}
	runs := fake.seen()
	if len(runs) != 1 || runs[0].Sheep != "양순이" || runs[0].Provider != "embedded" || runs[0].Path != proj.Path {
		t.Fatalf("runs = %+v, want one embedded run on 양순이 in %s", runs, proj.Path)
	}
}

// concurrency_limits and max_concurrent_tasks still hold under task-based
// assignment. The running task's group comes from its sheep and model, the
// same group the dispatcher computes for a pending task.
func TestDispatchKeepsConcurrencyLimits(t *testing.T) {
	setup := func(t *testing.T) (*ent.Client, *ent.Task, *ent.Task) {
		client := assignTestEnv(t)
		installFakeExecutors(t, false)
		ctx := context.Background()

		runner := newSheep(t, client, "달리는양", sheep.ProviderEmbedded, "")
		client.Sheep.UpdateOneID(runner.ID).SetStatus(sheep.StatusWorking).ExecX(ctx)
		elsewhere := newProject(t, client, "elsewhere", "")
		client.Task.Create().SetPrompt("already running").SetStatus(task.StatusRunning).
			SetProject(elsewhere).SetSheep(runner).SaveX(ctx)

		newSheep(t, client, "엠베", sheep.ProviderEmbedded, "")
		newSheep(t, client, "마기", sheep.ProviderMagi, "")
		embeddedTask := newPending(t, client, "embedded work", newProject(t, client, "emb", "embedded"))
		magiTask := newPending(t, client, "magi work", newProject(t, client, "mag", "magi"))
		return client, embeddedTask, magiTask
	}

	t.Run("group limit", func(t *testing.T) {
		client, embeddedTask, magiTask := setup(t)
		viper.Set("concurrency_limits", map[string]int{"embedded": 1})

		p := NewProcessor(time.Second)
		p.checkAndExecutePendingTasks()

		if got := client.Task.GetX(context.Background(), embeddedTask.ID).Status; got != task.StatusPending {
			t.Errorf("embedded task status = %s, want pending at the embedded group limit", got)
		}
		if got := assignedSheep(t, client, magiTask.ID); got != "마기" {
			t.Errorf("magi task sheep = %q, want 마기 (other groups keep dispatching)", got)
		}
		waitTaskSettled(t, client, "마기", magiTask.ID)
	})

	t.Run("global ceiling", func(t *testing.T) {
		client, embeddedTask, magiTask := setup(t)
		viper.Set("max_concurrent_tasks", 1)

		p := NewProcessor(time.Second)
		p.checkAndExecutePendingTasks()

		for _, id := range []int{embeddedTask.ID, magiTask.ID} {
			if got := client.Task.GetX(context.Background(), id).Status; got != task.StatusPending {
				t.Errorf("task #%d status = %s, want pending at the global ceiling", id, got)
			}
		}
	})

	t.Run("group key of a running task equals the dispatch group", func(t *testing.T) {
		client := assignTestEnv(t)
		fake := installFakeExecutors(t, true)
		viper.Set("concurrency_limits", map[string]int{"embedded/ep-1": 1})

		newSheep(t, client, "엠베1", sheep.ProviderEmbedded, "ep-1")
		newSheep(t, client, "엠베2", sheep.ProviderEmbedded, "ep-1")
		first := newPending(t, client, "one", newProject(t, client, "p1", "embedded"))
		second := newPending(t, client, "two", newProject(t, client, "p2", "embedded"))

		p := NewProcessor(time.Second)
		p.checkAndExecutePendingTasks()
		fake.waitRuns(t, 1)
		p.checkAndExecutePendingTasks()

		if got := client.Task.GetX(context.Background(), second.ID).Status; got != task.StatusPending {
			t.Fatalf("second task status = %s, want pending: the sheep model ep-1 fills group embedded/ep-1", got)
		}
		if runs := fake.seen(); runs[0].Model != "ep-1" {
			t.Errorf("run model = %q, want the sheep's model ep-1", runs[0].Model)
		}
		fake.release()
		waitTaskSettled(t, client, assignedSheep(t, client, first.ID), first.ID)
	})
}
