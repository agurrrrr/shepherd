package worker

import (
	"errors"
	"os/exec"
	"testing"
)

func TestClaimDispatch_PreventsDoubleClaim(t *testing.T) {
	const name = "test-sheep-claim-dispatch"
	unregisterRunningTask(name, runningTasks[name])
	ReleaseDispatch(name, 1)

	if !ClaimDispatch(name, 42) {
		t.Fatal("first claim should succeed")
	}
	if !IsTaskRunning(name) {
		t.Fatal("claim should mark task running")
	}
	if ClaimDispatch(name, 43) {
		t.Fatal("second claim on same sheep must fail")
	}
	// Real process registration replaces placeholder and preserves task ID.
	token := registerRunningTask(name, nil, exec.Command("true"))
	if token.TaskID != 42 {
		t.Fatalf("TaskID preserved from claim: got %d want 42", token.TaskID)
	}
	// ReleaseDispatch must not remove a registered process entry.
	ReleaseDispatch(name, 42)
	if !IsTaskRunning(name) {
		t.Fatal("ReleaseDispatch must not clear registered process entry")
	}
	unregisterRunningTask(name, token)
	if IsTaskRunning(name) {
		t.Fatal("expected clean after unregister")
	}

	// Placeholder-only release.
	if !ClaimDispatch(name, 99) {
		t.Fatal("claim after clear should succeed")
	}
	ReleaseDispatch(name, 99)
	if IsTaskRunning(name) {
		t.Fatal("placeholder claim should release")
	}
}

// TestUnregisterRunningTask_SelfGuard verifies the stop+restart race fix:
// a late-finishing task must only ever remove its OWN registry entry, never a
// newer task's that took over the same sheep name after a stop+restart.
func TestUnregisterRunningTask_SelfGuard(t *testing.T) {
	const name = "test-sheep-selfguard"

	// Clean up any leftover state.
	unregisterRunningTask(name, runningTasks[name])

	// Task A registers.
	cmdA := exec.Command("true")
	tokenA := registerRunningTask(name, nil, cmdA)

	// Task A is stopped: StopTask deletes the entry directly (no token).
	unregisterRunningTask(name, tokenA)
	if IsTaskRunning(name) {
		t.Fatal("expected no running task after Task A unregister")
	}

	// Task B (the restart) registers under the same name.
	cmdB := exec.Command("true")
	tokenB := registerRunningTask(name, nil, cmdB)

	// Task A finishes late and runs its deferred unregister with its OWN token.
	// This MUST NOT remove Task B's entry.
	if removed := unregisterRunningTask(name, tokenA); removed {
		t.Fatal("late Task A unregister wrongly removed Task B's entry")
	}
	if !IsTaskRunning(name) {
		t.Fatal("Task B entry was clobbered by late Task A unregister")
	}

	// The surviving entry must be Task B's.
	runningTasksMu.RLock()
	got := runningTasks[name]
	runningTasksMu.RUnlock()
	if got != tokenB {
		t.Fatalf("registry holds wrong entry: got %p, want Task B %p", got, tokenB)
	}

	// Task B finishes normally and removes its own entry.
	if removed := unregisterRunningTask(name, tokenB); !removed {
		t.Fatal("Task B failed to unregister its own entry")
	}
	if IsTaskRunning(name) {
		t.Fatal("expected no running task after Task B unregister")
	}
}

// StopTaskForID must not kill a different task that runs on the same sheep.
func TestStopTaskForID_DifferentTaskIsKept(t *testing.T) {
	const name = "test-sheep-stop-for-id"
	unregisterRunningTask(name, runningTasks[name])

	if !ClaimDispatch(name, 7) {
		t.Fatal("claim should succeed")
	}
	defer ReleaseDispatch(name, 7)

	if _, err := StopTaskForID(name, 8); !errors.Is(err, ErrNoLiveTask) {
		t.Fatalf("err = %v, want ErrNoLiveTask", err)
	}
	if !IsTaskRunning(name) {
		t.Fatal("entry of task 7 must stay registered")
	}
}

func TestStopTaskForID_NoEntry(t *testing.T) {
	const name = "test-sheep-stop-no-entry"
	unregisterRunningTask(name, runningTasks[name])

	if _, err := StopTaskForID(name, 9); !errors.Is(err, ErrNoLiveTask) {
		t.Fatalf("err = %v, want ErrNoLiveTask", err)
	}
}

func TestStopRequest_WatchedAndUnwatched(t *testing.T) {
	if RequestStop(101) {
		t.Fatal("RequestStop on an unwatched task must return false")
	}
	if IsStopRequested(101) {
		t.Fatal("unwatched task must not report a stop")
	}

	ch := WatchStop(101)
	defer UnwatchStop(101)
	if IsStopRequested(101) {
		t.Fatal("fresh watch must not report a stop")
	}
	if !RequestStop(101) {
		t.Fatal("RequestStop on a watched task must return true")
	}
	// A second request must not panic on a closed channel.
	RequestStop(101)
	select {
	case <-ch:
	default:
		t.Fatal("channel must close on RequestStop")
	}
	if !IsStopRequested(101) {
		t.Fatal("IsStopRequested must be true after RequestStop")
	}
}
