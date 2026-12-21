package worker

import (
	"context"
	"testing"
	"time"

	"github.com/spf13/viper"

	"github.com/agurrrrr/shepherd/ent/task"
)

// A queue run works in its task's project, not in the project the sheep is
// attached to. Runs outside the queue keep the sheep's own project.
func TestRunProjectFollowsTheTask(t *testing.T) {
	client := newWorkerTestClient(t)
	ctx := context.Background()

	home := client.Project.Create().SetName("home").SetPath("/ws/home").SaveX(ctx)
	other := client.Project.Create().SetName("other").SetPath("/ws/other").SaveX(ctx)
	client.Sheep.Create().SetName("양순이").SetProject(home).SaveX(ctx)
	tk := client.Task.Create().SetPrompt("x").SetStatus(task.StatusRunning).SetProject(other).SaveX(ctx)

	if p := runProject("양순이", tk.ID); p == nil || p.ID != other.ID {
		t.Errorf("queue run project = %+v, want the task's project %q", p, other.Name)
	}
	if p := runProject("양순이", 0); p == nil || p.ID != home.ID {
		t.Errorf("run outside the queue = %+v, want the sheep's project %q", p, home.Name)
	}
}

// The stored session is resumed only when the sheep's previous task ran in the
// same project and session_reuse is on.
func TestSessionToResumeAcrossProjects(t *testing.T) {
	client := newWorkerTestClient(t)
	ctx := context.Background()
	viper.Set("session_reuse", true)
	t.Cleanup(func() { viper.Set("session_reuse", nil) })

	alpha := client.Project.Create().SetName("alpha").SetPath("/ws/alpha").SaveX(ctx)
	beta := client.Project.Create().SetName("beta").SetPath("/ws/beta").SaveX(ctx)
	s := client.Sheep.Create().SetName("양순이").SetSessionID("sess-alpha").SaveX(ctx)

	start := time.Now().Add(-time.Hour)
	client.Task.Create().SetPrompt("earlier").SetStatus(task.StatusCompleted).
		SetSheep(s).SetProject(alpha).SetStartedAt(start).SaveX(ctx)

	sameProject := client.Task.Create().SetPrompt("again").SetStatus(task.StatusRunning).
		SetSheep(s).SetProject(alpha).SetStartedAt(time.Now()).SaveX(ctx)
	if got := sessionToResume(s, alpha, InteractiveOptions{TaskID: sameProject.ID}); got != "sess-alpha" {
		t.Errorf("same project: session = %q, want sess-alpha", got)
	}

	viper.Set("session_reuse", false)
	if got := sessionToResume(s, alpha, InteractiveOptions{TaskID: sameProject.ID}); got != "" {
		t.Errorf("session_reuse off: session = %q, want fresh", got)
	}
	viper.Set("session_reuse", true)

	client.Task.UpdateOneID(sameProject.ID).SetStatus(task.StatusCompleted).ExecX(ctx)
	otherProject := client.Task.Create().SetPrompt("elsewhere").SetStatus(task.StatusRunning).
		SetSheep(s).SetProject(beta).SetStartedAt(time.Now().Add(time.Minute)).SaveX(ctx)
	if got := sessionToResume(s, beta, InteractiveOptions{TaskID: otherProject.ID}); got != "" {
		t.Errorf("project switch alpha → beta: session = %q, want fresh", got)
	}
}
