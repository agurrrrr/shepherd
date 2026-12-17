package queue

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/agurrrrr/shepherd/ent/sheep"
	"github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/worker"
)

// A running row whose run is gone (daemon restart, crash) has no entry in the
// in-memory registry. The stop used to fail with "no running task" and leave
// the row running until a manual DB edit (#12455). It must now end the row.
func TestStopTaskByID_OrphanRowIsStopped(t *testing.T) {
	client := withTestDB(t)
	ctx := context.Background()

	sh := client.Sheep.Create().SetName("stop-orphan").SetStatus(sheep.StatusWorking).SaveX(ctx)
	tk := client.Task.Create().
		SetPrompt("orphan work").
		SetStatus(task.StatusRunning).
		SetSheep(sh).
		SetOwnerPid(0).
		SaveX(ctx)

	if err := StopTaskByID(tk.ID, "stopped by user"); err != nil {
		t.Fatalf("StopTaskByID: %v", err)
	}

	got := client.Task.GetX(ctx, tk.ID)
	if got.Status != task.StatusStopped {
		t.Errorf("status = %s, want stopped", got.Status)
	}
	if got.Error != "stopped by user" {
		t.Errorf("error = %q, want %q", got.Error, "stopped by user")
	}
	if s := client.Sheep.GetX(ctx, sh.ID); s.Status != sheep.StatusIdle {
		t.Errorf("sheep status = %s, want idle", s.Status)
	}
}

// The orphan row's sheep now runs a different task. Stopping the orphan must
// not kill that task nor reset the sheep.
func TestStopTaskByID_OrphanKeepsOtherTaskOnSameSheep(t *testing.T) {
	client := withTestDB(t)
	ctx := context.Background()

	sh := client.Sheep.Create().SetName("stop-shared").SetStatus(sheep.StatusWorking).SaveX(ctx)
	orphan := client.Task.Create().
		SetPrompt("orphan work").
		SetStatus(task.StatusRunning).
		SetSheep(sh).
		SaveX(ctx)
	live := client.Task.Create().
		SetPrompt("live work").
		SetStatus(task.StatusRunning).
		SetSheep(sh).
		SaveX(ctx)

	if !worker.ClaimDispatch(sh.Name, live.ID) {
		t.Fatal("ClaimDispatch failed")
	}
	t.Cleanup(func() { worker.ReleaseDispatch(sh.Name, live.ID) })

	if err := StopTaskByID(orphan.ID, "stopped by user"); err != nil {
		t.Fatalf("StopTaskByID: %v", err)
	}

	if got := client.Task.GetX(ctx, orphan.ID); got.Status != task.StatusStopped {
		t.Errorf("orphan status = %s, want stopped", got.Status)
	}
	if got := client.Task.GetX(ctx, live.ID); got.Status != task.StatusRunning {
		t.Errorf("live status = %s, want running", got.Status)
	}
	if !worker.IsTaskRunning(sh.Name) {
		t.Error("live task registry entry was removed")
	}
	if s := client.Sheep.GetX(ctx, sh.ID); s.Status != sheep.StatusWorking {
		t.Errorf("sheep status = %s, want working", s.Status)
	}
}

// A task between provider runs (checkpoint, rate-limit backoff) has a live
// executeTask goroutine but no registry entry. The stop must signal that
// goroutine and record the stop at once; the goroutine resets the sheep.
func TestStopTaskByID_SignalsTaskBetweenRuns(t *testing.T) {
	client := withTestDB(t)
	ctx := context.Background()

	sh := client.Sheep.Create().SetName("stop-backoff").SetStatus(sheep.StatusWorking).SaveX(ctx)
	tk := client.Task.Create().
		SetPrompt("backoff work").
		SetStatus(task.StatusRunning).
		SetSheep(sh).
		SaveX(ctx)

	stopReq := worker.WatchStop(tk.ID)
	t.Cleanup(func() { worker.UnwatchStop(tk.ID) })

	if err := StopTaskByID(tk.ID, "stopped by user"); err != nil {
		t.Fatalf("StopTaskByID: %v", err)
	}

	select {
	case <-stopReq:
	default:
		t.Fatal("stop request was not signalled")
	}
	if got := client.Task.GetX(ctx, tk.ID); got.Status != task.StatusStopped {
		t.Errorf("status = %s, want stopped", got.Status)
	}
	if s := client.Sheep.GetX(ctx, sh.ID); s.Status != sheep.StatusWorking {
		t.Errorf("sheep status = %s, want working (the task goroutine resets it)", s.Status)
	}
}

// The owner PID is alive but it is not the daemon in the PID file (a reused
// PID, a `shepherd mcp` child, an old daemon that shuts down). The stop used
// to fail with "owned by another shepherd process" and the row stayed running
// even after a restart (#12457). It must now end the row.
func TestStopTaskByID_LiveNonDaemonOwnerIsStopped(t *testing.T) {
	client := withTestDB(t)
	ctx := context.Background()
	prev := config.UseTempConfigDir(t.TempDir())
	t.Cleanup(func() { config.UseTempConfigDir(prev) })

	sh := client.Sheep.Create().SetName("stop-foreign").SetStatus(sheep.StatusWorking).SaveX(ctx)
	tk := client.Task.Create().
		SetPrompt("foreign work").
		SetStatus(task.StatusRunning).
		SetSheep(sh).
		SetOwnerPid(os.Getppid()).
		SaveX(ctx)

	if err := StopTaskByID(tk.ID, "stopped by user"); err != nil {
		t.Fatalf("StopTaskByID: %v", err)
	}
	if got := client.Task.GetX(ctx, tk.ID); got.Status != task.StatusStopped {
		t.Errorf("status = %s, want stopped", got.Status)
	}
	if s := client.Sheep.GetX(ctx, sh.ID); s.Status != sheep.StatusIdle {
		t.Errorf("sheep status = %s, want idle", s.Status)
	}
}

// A stop from another process only changes the row. The daemon that runs the
// task must see the stopped row and end its run. A completed or failed row
// (MCP task_complete / task_error) must not end the run.
func TestStopTasksStoppedElsewhere(t *testing.T) {
	client := withTestDB(t)
	ctx := context.Background()

	stopped := client.Task.Create().SetPrompt("a").SetStatus(task.StatusStopped).SaveX(ctx)
	completed := client.Task.Create().SetPrompt("b").SetStatus(task.StatusCompleted).SaveX(ctx)
	running := client.Task.Create().SetPrompt("c").SetStatus(task.StatusRunning).SaveX(ctx)
	for _, id := range []int{stopped.ID, completed.ID, running.ID} {
		worker.WatchStop(id)
		id := id
		t.Cleanup(func() { worker.UnwatchStop(id) })
	}

	p := NewProcessor(time.Hour)
	p.stopTasksStoppedElsewhere()

	if !worker.IsStopRequested(stopped.ID) {
		t.Error("stopped row: run was not signalled")
	}
	if worker.IsStopRequested(completed.ID) {
		t.Error("completed row: run was signalled")
	}
	if worker.IsStopRequested(running.ID) {
		t.Error("running row: run was signalled")
	}
}
