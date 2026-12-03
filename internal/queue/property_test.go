package queue

import (
	"context"
	"errors"
	"testing"

	"github.com/agurrrrr/shepherd/ent/task"
)

// Exhaustive over every 3-step history: a task that has ended never runs
// again, and an ended task always has an end time.
func TestModelEndedTaskNeverRunsAgain(t *testing.T) {
	client := withTestDB(t)
	ctx := context.Background()
	sh := client.Sheep.Create().SetName("m").SaveX(ctx)
	ops := []struct {
		name string
		run  func(id int)
	}{
		{"start", func(id int) { _ = StartTask(id) }},
		{"complete", func(id int) { _ = CompleteTask(id, "s", nil) }},
		{"fail", func(id int) { _ = FailTask(id, "e") }},
		{"stop", func(id int) { _ = StopTaskWithOutput(id, "cancelled by user", nil) }},
		{"cancelPending", func(id int) { _ = CancelPendingTask(id) }},
		{"cancelRunning", func(int) { _, _ = CancelRunningTasks() }},
	}
	ended := func(s task.Status) bool {
		return s == task.StatusCompleted || s == task.StatusFailed || s == task.StatusStopped
	}
	const steps = 3
	total := len(ops) * len(ops) * len(ops)
	for n := 0; n < total; n++ {
		tk := client.Task.Create().SetPrompt("p").SetSheep(sh).SaveX(ctx)
		prev, trace := tk.Status, ""
		for j, k := 0, n; j < steps; j, k = j+1, k/len(ops) {
			op := ops[k%len(ops)]
			op.run(tk.ID)
			trace += " " + op.name
			cur := client.Task.GetX(ctx, tk.ID)
			if ended(prev) && !ended(cur.Status) {
				t.Fatalf("%s -> %s after%s", prev, cur.Status, trace)
			}
			if ended(cur.Status) == cur.CompletedAt.IsZero() {
				t.Fatalf("status %s with completed_at %v after%s", cur.Status, cur.CompletedAt, trace)
			}
			prev = cur.Status
		}
		client.Task.DeleteOneID(tk.ID).ExecX(ctx)
	}
}

func TestStartTaskKeepsCancelledTask(t *testing.T) {
	client := withTestDB(t)
	ctx := context.Background()
	tk := client.Task.Create().SetPrompt("p").SaveX(ctx)
	if err := CancelPendingTask(tk.ID); err != nil {
		t.Fatal(err)
	}
	if err := StartTask(tk.ID); !errors.Is(err, ErrTaskNotPending) {
		t.Fatalf("StartTask = %v, want ErrTaskNotPending", err)
	}
	if got := client.Task.GetX(ctx, tk.ID); got.Status != task.StatusStopped || got.Error != "cancelled by user" {
		t.Fatalf("status=%s error=%q", got.Status, got.Error)
	}
}

func TestPropertyRateLimitAndBackoff(t *testing.T) {
	for msg, want := range map[string]bool{
		"HTTP 429": true, "status=429,": true, "429 Too Many Requests": true, "Error 429: slow down": true,
		"task #4290 not found": false, "task #429 failed": false, "open 1429.txt": false, "id 42900": false,
	} {
		if IsRateLimitError(msg) != want {
			t.Errorf("IsRateLimitError(%q) = %v", msg, !want)
		}
	}
	for i, prev := 1, calculateBackoff(0); i < 200; i++ {
		d := calculateBackoff(i)
		if d < prev || d <= 0 || d > MaxRetryDelay {
			t.Fatalf("backoff(%d) = %v after %v", i, d, prev)
		}
		prev = d
	}
}
