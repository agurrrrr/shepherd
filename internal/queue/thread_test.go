package queue

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agurrrrr/shepherd/ent"
	entIssue "github.com/agurrrrr/shepherd/ent/issue"
	"github.com/agurrrrr/shepherd/ent/schedule"
	"github.com/agurrrrr/shepherd/ent/sheep"
	"github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/ent/thread"
)

func threadOf(t *testing.T, client *ent.Client, taskID int) *ent.Thread {
	t.Helper()
	th, err := client.Task.Query().Where(task.ID(taskID)).QueryThread().Only(context.Background())
	if err != nil {
		t.Fatalf("thread of task #%d: %v", taskID, err)
	}
	return th
}

func finish(t *testing.T, client *ent.Client, taskID int, status task.Status) {
	t.Helper()
	client.Task.UpdateOneID(taskID).SetStatus(status).ExecX(context.Background())
}

// Every way of creating a project task decides its thread by the same rules:
// an explicit thread, the issue's, the schedule's, else the project default.
// Retries and handoff follow-ups stay in the original task's thread.
func TestNewTaskThreadRules(t *testing.T) {
	client := withTestDB(t)
	ctx := context.Background()
	alpha := client.Project.Create().SetName("alpha").SetPath("/ws/alpha").SaveX(ctx)
	beta := client.Project.Create().SetName("beta").SetPath("/ws/beta").SaveX(ctx)

	t.Run("default thread", func(t *testing.T) {
		first, err := CreateTask("one", 0, alpha.ID, ThreadSel{})
		if err != nil {
			t.Fatal(err)
		}
		second, err := CreateTask("two", 0, alpha.ID, ThreadSel{})
		if err != nil {
			t.Fatal(err)
		}
		th := threadOf(t, client, first.ID)
		if th.Kind != thread.KindDefault {
			t.Errorf("kind = %s, want default", th.Kind)
		}
		if got := threadOf(t, client, second.ID).ID; got != th.ID {
			t.Errorf("second task thread = %d, want the default thread %d", got, th.ID)
		}
		other, err := CreateTask("elsewhere", 0, beta.ID, ThreadSel{})
		if err != nil {
			t.Fatal(err)
		}
		if got := threadOf(t, client, other.ID).ID; got == th.ID {
			t.Error("another project shares alpha's default thread")
		}
	})

	t.Run("issue thread across retries and rounds", func(t *testing.T) {
		iss := client.Issue.Create().SetTitle("Fix login").SetProject(alpha).SaveX(ctx)
		first, err := CreateTaskForIssue("round 1", 0, alpha.ID, iss.ID)
		if err != nil {
			t.Fatal(err)
		}
		th := threadOf(t, client, first.ID)
		if th.Kind != thread.KindIssue || th.Title != "Fix login" {
			t.Errorf("issue thread = %+v, want kind issue titled after the issue", th)
		}
		finish(t, client, first.ID, task.StatusFailed)

		orig, err := GetTask(first.ID)
		if err != nil {
			t.Fatal(err)
		}
		retry, err := CreateRetryTask(orig)
		if err != nil {
			t.Fatal(err)
		}
		if got := threadOf(t, client, retry.ID).ID; got != th.ID {
			t.Errorf("retry thread = %d, want issue thread %d", got, th.ID)
		}
		finish(t, client, retry.ID, task.StatusCompleted)

		round2, err := CreateTaskForIssue("round 2", 0, alpha.ID, iss.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got := threadOf(t, client, round2.ID).ID; got != th.ID {
			t.Errorf("second round thread = %d, want issue thread %d", got, th.ID)
		}
	})

	t.Run("schedule thread", func(t *testing.T) {
		sch := client.Schedule.Create().SetName("nightly").SetPrompt("p").
			SetScheduleType(schedule.ScheduleTypeInterval).SetIntervalSeconds(60).
			SetProject(alpha).SaveX(ctx)
		first, err := CreateTask("run 1", 0, alpha.ID, ThreadSel{ScheduleID: sch.ID})
		if err != nil {
			t.Fatal(err)
		}
		th := threadOf(t, client, first.ID)
		if th.Kind != thread.KindSchedule || th.Title != "nightly" {
			t.Errorf("schedule thread = %+v, want kind schedule titled after the schedule", th)
		}
		finish(t, client, first.ID, task.StatusCompleted)
		if err := CloseThread(ctx, client, th); err != nil {
			t.Fatal(err)
		}

		second, err := CreateTask("run 2", 0, alpha.ID, ThreadSel{ScheduleID: sch.ID})
		if err != nil {
			t.Fatal(err)
		}
		got := threadOf(t, client, second.ID)
		if got.ID != th.ID || got.Status != thread.StatusOpen {
			t.Errorf("next run thread = %+v, want the schedule's thread reopened", got)
		}
	})

	t.Run("explicit thread", func(t *testing.T) {
		chat, err := CreateChatThread(ctx, client, alpha.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		created, err := CreateTask("in chat", 0, alpha.ID, ThreadSel{ThreadID: chat.ID})
		if err != nil {
			t.Fatal(err)
		}
		if got := threadOf(t, client, created.ID).ID; got != chat.ID {
			t.Errorf("thread = %d, want the named thread %d", got, chat.ID)
		}

		followUp, err := CreateFollowUpTask(created.ID, "continue", "", "")
		if err != nil {
			t.Fatal(err)
		}
		if got := threadOf(t, client, followUp.ID).ID; got != chat.ID {
			t.Errorf("follow-up thread = %d, want the parent's thread %d", got, chat.ID)
		}

		if _, err := CreateTask("wrong project", 0, beta.ID, ThreadSel{ThreadID: chat.ID}); !errors.Is(err, ErrInvalidThread) {
			t.Errorf("thread of another project: err = %v, want ErrInvalidThread", err)
		}
		if _, err := CreateTask("missing", 0, alpha.ID, ThreadSel{ThreadID: 99999}); !errors.Is(err, ErrInvalidThread) {
			t.Errorf("missing thread: err = %v, want ErrInvalidThread", err)
		}

		finish(t, client, created.ID, task.StatusFailed)
		finish(t, client, followUp.ID, task.StatusCompleted)
		if err := CloseThread(ctx, client, chat); err != nil {
			t.Fatal(err)
		}
		if _, err := CreateTask("closed", 0, alpha.ID, ThreadSel{ThreadID: chat.ID}); !errors.Is(err, ErrInvalidThread) {
			t.Errorf("closed thread: err = %v, want ErrInvalidThread", err)
		}
		orig, err := GetTask(created.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := CreateRetryTask(orig); !errors.Is(err, ErrInvalidThread) {
			t.Errorf("retry into a closed thread: err = %v, want ErrInvalidThread", err)
		}
	})

	t.Run("shepherd task has no thread", func(t *testing.T) {
		mgr := client.Sheep.Create().SetName("shepherd").SaveX(ctx)
		created, err := CreateManagerTaskWithKind("look around", mgr.ID, 0, "patrol")
		if err != nil {
			t.Fatal(err)
		}
		if client.Task.Query().Where(task.ID(created.ID), task.HasThread()).ExistX(ctx) {
			t.Error("shepherd task got a thread")
		}
	})
}

// Default, shepherd, and busy threads stay open. An idle issue thread closes
// by hand and reopens for its issue's next task (#45), a done issue's thread
// closes on its own (#45), and a thread whose issue was deleted can be closed
// and deleted like a chat thread (#37).
func TestCloseThreadRules(t *testing.T) {
	client := withTestDB(t)
	ctx := context.Background()
	proj := client.Project.Create().SetName("alpha").SetPath("/ws/alpha").SaveX(ctx)
	iss := client.Issue.Create().SetTitle("bug").SetProject(proj).SaveX(ctx)

	plain, _ := CreateTask("plain", 0, proj.ID, ThreadSel{})
	finish(t, client, plain.ID, task.StatusCompleted)
	if err := CloseThread(ctx, client, threadOf(t, client, plain.ID)); !errors.Is(err, ErrThreadNotClosable) {
		t.Errorf("closing the default thread: err = %v, want ErrThreadNotClosable", err)
	}

	issueTask, _ := CreateTaskForIssue("issue", 0, proj.ID, iss.ID)
	th := threadOf(t, client, issueTask.ID)
	finish(t, client, issueTask.ID, task.StatusCompleted)
	if err := CloseThread(ctx, client, th); err != nil {
		t.Fatalf("closing an idle issue thread: %v", err)
	}
	if got := client.Thread.GetX(ctx, th.ID); got.Status != thread.StatusClosed || got.ClosedAt == nil {
		t.Errorf("closed issue thread = %+v, want status closed with closed_at", got)
	}

	// A new task of the issue reopens the same thread, no second one (#45).
	round2, err := CreateTaskForIssue("again", 0, proj.ID, iss.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := threadOf(t, client, round2.ID)
	if got.ID != th.ID || got.Status != thread.StatusOpen || got.ClosedAt != nil {
		t.Errorf("thread after reopen = %+v, want the issue's thread %d open again", got, th.ID)
	}
	if n := client.Thread.Query().Where(thread.HasIssueWith(entIssue.ID(iss.ID))).CountX(ctx); n != 1 {
		t.Errorf("issue threads = %d, want 1", n)
	}
	finish(t, client, round2.ID, task.StatusCompleted)

	// A done issue's thread closes (#45).
	client.Issue.UpdateOneID(iss.ID).SetStatus(entIssue.StatusDone).ExecX(ctx)
	if err := CloseIssueThread(ctx, client, iss.ID); err != nil {
		t.Fatalf("closing a done issue thread: %v", err)
	}
	if got := client.Thread.GetX(ctx, th.ID); got.Status != thread.StatusClosed || got.ClosedAt == nil {
		t.Errorf("closed done issue thread = %+v, want status closed with closed_at", got)
	}

	// Deleting the issue leaves its thread closable and deletable (#37).
	orphanTask, _ := CreateTaskForIssue("gone", 0, proj.ID, iss.ID)
	orphanTh := threadOf(t, client, orphanTask.ID)
	finish(t, client, orphanTask.ID, task.StatusCompleted)
	client.Issue.DeleteOneID(iss.ID).ExecX(ctx)
	if err := CloseThread(ctx, client, client.Thread.GetX(ctx, orphanTh.ID)); err != nil {
		t.Fatalf("closing a deleted issue's thread: %v", err)
	}
	if err := DeleteThread(ctx, client, orphanTh.ID, false); err != nil {
		t.Fatalf("deleting a deleted issue's thread: %v", err)
	}

	// An issue thread with a pending or running task stays open.
	iss2 := client.Issue.Create().SetTitle("bug 2").SetProject(proj).SaveX(ctx)
	live, _ := CreateTaskForIssue("live", 0, proj.ID, iss2.ID)
	liveTh := threadOf(t, client, live.ID)
	for _, status := range []task.Status{task.StatusPending, task.StatusRunning} {
		finish(t, client, live.ID, status)
		if err := CloseThread(ctx, client, liveTh); !errors.Is(err, ErrThreadNotClosable) {
			t.Errorf("closing an issue thread with a %s task: err = %v, want ErrThreadNotClosable", status, err)
		}
	}
	finish(t, client, live.ID, task.StatusCompleted)

	// The shepherd thread stays open too.
	shepherdTh, err := client.Thread.Query().Where(thread.KindEQ(thread.KindShepherd)).Only(ctx)
	if err != nil {
		id, err := shepherdThread(ctx, client)
		if err != nil {
			t.Fatal(err)
		}
		shepherdTh = client.Thread.GetX(ctx, id)
	}
	if err := CloseThread(ctx, client, shepherdTh); !errors.Is(err, ErrThreadNotClosable) {
		t.Errorf("closing the shepherd thread: err = %v, want ErrThreadNotClosable", err)
	}

	chat, _ := CreateChatThread(ctx, client, proj.ID, "chat")
	live2, _ := CreateTask("live", 0, proj.ID, ThreadSel{ThreadID: chat.ID})
	for _, status := range []task.Status{task.StatusPending, task.StatusRunning} {
		finish(t, client, live2.ID, status)
		if err := CloseThread(ctx, client, chat); !errors.Is(err, ErrThreadNotClosable) {
			t.Errorf("closing a thread with a %s task: err = %v, want ErrThreadNotClosable", status, err)
		}
	}
	finish(t, client, live2.ID, task.StatusCompleted)
	if err := CloseThread(ctx, client, chat); err != nil {
		t.Fatalf("closing an idle chat thread: %v", err)
	}
	if got := client.Thread.GetX(ctx, chat.ID); got.Status != thread.StatusClosed || got.ClosedAt == nil {
		t.Errorf("closed thread = %+v, want status closed with closed_at", got)
	}
}

// A retry of a task on a user-closed issue thread reopens that thread instead
// of failing the closed-thread check (#45).
func TestRetryReopensClosedIssueThread(t *testing.T) {
	client := withTestDB(t)
	ctx := context.Background()
	proj := client.Project.Create().SetName("alpha").SetPath("/ws/alpha").SaveX(ctx)
	iss := client.Issue.Create().SetTitle("bug").SetProject(proj).SaveX(ctx)

	first, err := CreateTaskForIssue("round 1", 0, proj.ID, iss.ID)
	if err != nil {
		t.Fatal(err)
	}
	th := threadOf(t, client, first.ID)
	finish(t, client, first.ID, task.StatusFailed)
	client.Issue.UpdateOneID(iss.ID).SetStatus(entIssue.StatusDone).ExecX(ctx)
	if err := CloseIssueThread(ctx, client, iss.ID); err != nil {
		t.Fatal(err)
	}

	orig, err := GetTask(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := CreateRetryTask(orig)
	if err != nil {
		t.Fatalf("retry on a closed issue thread: %v", err)
	}
	got := threadOf(t, client, retry.ID)
	if got.ID != th.ID || got.Status != thread.StatusOpen {
		t.Errorf("retry thread = %+v, want the issue's thread %d reopened", got, th.ID)
	}
}

// A handoff follow-up names its own provider, so its retry keeps that provider
// and the model that goes with it. A model alone is not copied (shepherd #79).
func TestRetryKeepsModelOnlyWithTheTaskProvider(t *testing.T) {
	client := withTestDB(t)
	ctx := context.Background()
	proj := client.Project.Create().SetName("alpha").SetPath("/ws/alpha").SaveX(ctx)

	cases := []struct {
		name         string
		provider     string
		model        string
		wantProvider string
		wantModel    string
	}{
		{"provider and model", "embedded", "ep-1", "embedded", "ep-1"},
		{"provider alone", "embedded", "", "embedded", ""},
		{"model alone", "", "ep-1", "", ""},
	}
	for _, tc := range cases {
		created, err := CreateTask(tc.name, 0, proj.ID, ThreadSel{})
		if err != nil {
			t.Fatal(err)
		}
		upd := client.Task.UpdateOneID(created.ID).SetStatus(task.StatusFailed)
		if tc.provider != "" {
			upd = upd.SetProviderOverride(tc.provider)
		}
		if tc.model != "" {
			upd = upd.SetModel(tc.model)
		}
		upd.ExecX(ctx)

		orig, err := GetTask(created.ID)
		if err != nil {
			t.Fatal(err)
		}
		retry, err := CreateRetryTask(orig)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if retry.ProviderOverride != tc.wantProvider || retry.Model != tc.wantModel {
			t.Errorf("%s: retry = %q/%q, want %q/%q", tc.name, retry.ProviderOverride, retry.Model, tc.wantProvider, tc.wantModel)
		}
		finish(t, client, retry.ID, task.StatusCompleted)
	}
}

// A task waits while its thread runs another task, even when nothing else
// holds its project back.
func TestDispatchThreadGate(t *testing.T) {
	inThread := &ent.Task{Edges: ent.TaskEdges{
		Project: &ent.Project{ID: 1},
		Thread:  &ent.Thread{ID: 7},
	}}
	load := runningLoad{projectCount: map[int]int{}, parallelism: map[int]int{1: 1}, threads: map[int]bool{7: true}}
	if w, ok := load.blocked(inThread); !ok || w.Reason != WaitThreadBusy {
		t.Errorf("task of a busy thread: blocked = %+v, %v, want %s", w, ok, WaitThreadBusy)
	}
	load.threads[7] = false
	if w, ok := load.blocked(inThread); ok {
		t.Errorf("task of an idle thread in an idle project is held back: %+v", w)
	}
	load.occupy(inThread)
	if !load.threads[7] || load.projectCount[1] != 1 {
		t.Errorf("occupy did not mark project and thread busy: %+v", load)
	}
}

// Two pending tasks of one thread run one after the other, on whichever sheep
// is idle, and the second prefers the sheep that ran the first.
func TestDispatchRunsOneTaskPerThread(t *testing.T) {
	client := assignTestEnv(t)
	fake := installFakeExecutors(t, true)
	ctx := context.Background()

	proj := newProject(t, client, "solo", "")
	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	newSheep(t, client, "양돌이", sheep.ProviderEmbedded, "")
	chat, err := CreateChatThread(ctx, client, proj.ID, "chat")
	if err != nil {
		t.Fatal(err)
	}
	first, _ := CreateTask("one", 0, proj.ID, ThreadSel{ThreadID: chat.ID})
	second, _ := CreateTask("two", 0, proj.ID, ThreadSel{ThreadID: chat.ID})

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	fake.waitRuns(t, 1)
	p.checkAndExecutePendingTasks()
	if got := client.Task.GetX(ctx, second.ID).Status; got != task.StatusPending {
		t.Fatalf("second task status = %s, want pending while its thread runs a task", got)
	}

	fake.release()
	firstSheep := assignedSheep(t, client, first.ID)
	waitTaskSettled(t, client, firstSheep, first.ID)
	p.checkAndExecutePendingTasks()
	secondSheep := assignedSheep(t, client, second.ID)
	if secondSheep != firstSheep {
		t.Errorf("second task sheep = %q, want %q that ran the thread's previous task", secondSheep, firstSheep)
	}
	waitTaskSettled(t, client, secondSheep, second.ID)
}

// The list shows each thread's running task with its sheep, the pending
// count, and the newest task's time as the last activity.
func TestListThreads(t *testing.T) {
	client := withTestDB(t)
	ctx := context.Background()
	proj := client.Project.Create().SetName("alpha").SetPath("/ws/alpha").SaveX(ctx)
	other := client.Project.Create().SetName("beta").SetPath("/ws/beta").SaveX(ctx)
	sh := client.Sheep.Create().SetName("양순이").SaveX(ctx)

	running, _ := CreateTask("running", 0, proj.ID, ThreadSel{})
	queued, _ := CreateTask("queued", 0, proj.ID, ThreadSel{})
	done := time.Now().Add(time.Hour).Truncate(time.Second)
	client.Task.UpdateOneID(running.ID).SetStatus(task.StatusRunning).SetSheep(sh).ExecX(ctx)
	client.Task.UpdateOneID(queued.ID).SetCompletedAt(done).ExecX(ctx)
	chat, _ := CreateChatThread(ctx, client, proj.ID, "idea")
	if _, err := CreateTask("elsewhere", 0, other.ID, ThreadSel{}); err != nil {
		t.Fatal(err)
	}

	list, err := ListThreads(ctx, client, proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("threads = %d, want default + chat", len(list))
	}
	def := list[0]
	if def.Thread.Kind != thread.KindDefault || def.RunningTaskID != running.ID ||
		def.RunningSheep != "양순이" || def.PendingCount != 1 {
		t.Errorf("default thread row = %+v, want running #%d on 양순이 and 1 pending", def, running.ID)
	}
	if !def.LastActivity.Equal(done) {
		t.Errorf("last activity = %v, want the newest task's completion %v", def.LastActivity, done)
	}
	idle := list[1]
	if idle.Thread.ID != chat.ID || idle.RunningTaskID != 0 || idle.PendingCount != 0 ||
		!idle.LastActivity.Equal(chat.CreatedAt) {
		t.Errorf("chat thread row = %+v, want idle with its creation as last activity", idle)
	}
}

// A run resumes its task's thread. Shepherd commands share the one shepherd
// thread; review and patrol runs have no thread and always start fresh.
func TestSessionThread(t *testing.T) {
	client := withTestDB(t)
	ctx := context.Background()
	proj := client.Project.Create().SetName("alpha").SetPath("/ws/alpha").SaveX(ctx)
	mgr := client.Sheep.Create().SetName("shepherd").SaveX(ctx)

	plain, _ := CreateTask("plain", 0, proj.ID, ThreadSel{})
	if got, err := sessionThread(ctx, client, plain.ID, ""); err != nil || got != threadOf(t, client, plain.ID).ID {
		t.Errorf("project task session thread = %d (%v), want its own thread", got, err)
	}

	first, _ := CreateManagerTaskWithKind("do this", mgr.ID, 1, "command")
	second, _ := CreateManagerTaskWithKind("and that", mgr.ID, 1, "command")
	a, err := sessionThread(ctx, client, first.ID, "command")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := sessionThread(ctx, client, second.ID, "command")
	if a == 0 || a != b || client.Thread.GetX(ctx, a).Kind != thread.KindShepherd {
		t.Errorf("command session threads = %d, %d, want the same shepherd thread", a, b)
	}

	review, _ := CreateManagerTaskWithKind("review", mgr.ID, 0, "review")
	if got, err := sessionThread(ctx, client, review.ID, "review"); err != nil || got != 0 {
		t.Errorf("review session thread = %d (%v), want none", got, err)
	}
	if err := CloseThread(ctx, client, client.Thread.GetX(ctx, a)); !errors.Is(err, ErrThreadNotClosable) {
		t.Errorf("closing the shepherd thread: err = %v, want ErrThreadNotClosable", err)
	}
}
