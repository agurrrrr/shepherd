package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/spf13/viper"

	"github.com/agurrrrr/shepherd/ent"
	"github.com/agurrrrr/shepherd/ent/sheep"
	"github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/ent/thread"
)

// A queue run works in its task's project. Runs without a task id use the
// project of the task the sheep is running right now (prompt previews).
func TestRunProjectFollowsTheTask(t *testing.T) {
	client := newWorkerTestClient(t)
	ctx := context.Background()

	other := client.Project.Create().SetName("other").SetPath("/ws/other").SaveX(ctx)
	sh := client.Sheep.Create().SetName("양순이").SaveX(ctx)
	tk := client.Task.Create().SetPrompt("x").SetStatus(task.StatusRunning).
		SetSheep(sh).SetProject(other).SaveX(ctx)

	if p := runProject("양순이", tk.ID); p == nil || p.ID != other.ID {
		t.Errorf("queue run project = %+v, want the task's project %q", p, other.Name)
	}
	if p := runProject("양순이", 0); p == nil || p.ID != other.ID {
		t.Errorf("run without task id = %+v, want the running task's project %q", p, other.Name)
	}

	client.Task.UpdateOneID(tk.ID).SetStatus(task.StatusCompleted).ExecX(ctx)
	if p := runProject("양순이", 0); p != nil {
		t.Errorf("idle sheep with no task should have no project, got %q", p.Name)
	}
}

// A run resumes its thread's session only when session_reuse is on, the run
// is not forced fresh, and the session came from the same provider and the
// same working directory. The sheep that runs the task does not matter.
func TestSessionToResumeFromThread(t *testing.T) {
	viper.Set("session_reuse", true)
	t.Cleanup(func() { viper.Set("session_reuse", nil) })

	th := &ent.Thread{SessionID: "sess-alpha", SessionProvider: "claude", SessionDir: "/ws/alpha"}
	if got := sessionToResume(th, sheep.ProviderClaude, "/ws/alpha", InteractiveOptions{}); got != "sess-alpha" {
		t.Errorf("same provider and directory: session = %q, want sess-alpha", got)
	}
	if got := sessionToResume(th, sheep.ProviderCodex, "/ws/alpha", InteractiveOptions{}); got != "" {
		t.Errorf("other provider: session = %q, want fresh", got)
	}
	if got := sessionToResume(th, sheep.ProviderClaude, "/ws/alpha-wt", InteractiveOptions{}); got != "" {
		t.Errorf("other directory: session = %q, want fresh", got)
	}
	if got := sessionToResume(th, sheep.ProviderClaude, "/ws/alpha", InteractiveOptions{FreshSession: true}); got != "" {
		t.Errorf("FreshSession: session = %q, want fresh", got)
	}
	if got := sessionToResume(nil, sheep.ProviderClaude, "/ws/alpha", InteractiveOptions{}); got != "" {
		t.Errorf("no thread: session = %q, want fresh", got)
	}
	viper.Set("session_reuse", false)
	if got := sessionToResume(th, sheep.ProviderClaude, "/ws/alpha", InteractiveOptions{}); got != "" {
		t.Errorf("session_reuse off: session = %q, want fresh", got)
	}
}

// A run records the session it ended with on its thread, with the provider
// and directory it ran in. A session the provider no longer knows is cleared,
// and nothing is written while another task of the thread runs.
func TestSaveThreadSession(t *testing.T) {
	client := newWorkerTestClient(t)
	ctx := context.Background()
	proj := client.Project.Create().SetName("alpha").SetPath("/ws/alpha").SaveX(ctx)
	th := client.Thread.Create().SetKind(thread.KindChat).SetProject(proj).SaveX(ctx)
	mine := client.Task.Create().SetPrompt("mine").SetStatus(task.StatusRunning).
		SetProject(proj).SetThread(th).SaveX(ctx)

	saveThreadSession(th, mine.ID, sheep.ProviderClaude, "/ws/alpha", "", &ExecuteResult{SessionID: "sess-1"}, nil)
	got := client.Thread.GetX(ctx, th.ID)
	if got.SessionID != "sess-1" || got.SessionProvider != "claude" || got.SessionDir != "/ws/alpha" {
		t.Fatalf("saved thread = %+v, want sess-1 from claude in /ws/alpha", got)
	}

	saveThreadSession(th, mine.ID, sheep.ProviderClaude, "/ws/alpha", "sess-old",
		nil, errors.New("No conversation found with session ID: sess-old"))
	if got := client.Thread.GetX(ctx, th.ID); got.SessionID != "sess-1" {
		t.Errorf("stale error for another session cleared %q, want sess-1 kept", got.SessionID)
	}
	saveThreadSession(th, mine.ID, sheep.ProviderClaude, "/ws/alpha", "sess-1",
		nil, errors.New("No conversation found with session ID: sess-1"))
	if got := client.Thread.GetX(ctx, th.ID); got.SessionID != "" || got.SessionProvider != "" {
		t.Errorf("stale session kept: %+v", got)
	}

	client.Task.Create().SetPrompt("newer").SetStatus(task.StatusRunning).
		SetProject(proj).SetThread(th).SaveX(ctx)
	saveThreadSession(th, mine.ID, sheep.ProviderCodex, "/ws/alpha", "", &ExecuteResult{SessionID: "sess-2"}, nil)
	if got := client.Thread.GetX(ctx, th.ID); got.SessionID != "" {
		t.Errorf("stopped run overwrote the session of the thread's running task: %q", got.SessionID)
	}
}
