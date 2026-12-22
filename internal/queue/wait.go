package queue

import (
	"context"
	"sync"

	"github.com/agurrrrr/shepherd/ent"
	"github.com/agurrrrr/shepherd/internal/db"
)

// WaitReason says why the dispatcher left a pending task waiting (#51).
type WaitReason string

const (
	// WaitProjectParallelism: the project already runs as many tasks as its
	// parallelism allows (Wait.Limit).
	WaitProjectParallelism WaitReason = "project_parallelism"
	// WaitThreadBusy: an earlier task of the same thread is running.
	WaitThreadBusy WaitReason = "thread_busy"
	// WaitMergeConflict: the thread is in merge-conflict state.
	WaitMergeConflict WaitReason = "merge_conflict"
	// WaitSheepBusy: every sheep of the provider (Wait.Detail) is busy.
	WaitSheepBusy WaitReason = "sheep_busy"
	// WaitPinnedSheepBusy: the sheep the task is pinned to (Wait.Detail) is
	// busy or unavailable.
	WaitPinnedSheepBusy WaitReason = "pinned_sheep_busy"
	// WaitGlobalLimit: max_concurrent_tasks (Wait.Limit) is reached.
	WaitGlobalLimit WaitReason = "global_limit"
	// WaitGroupLimit: the concurrency limit (Wait.Limit) of the provider/model
	// group (Wait.Detail) is reached.
	WaitGroupLimit WaitReason = "group_limit"
)

// Wait is why a thread's next pending task did not start in the latest
// dispatch tick.
type Wait struct {
	TaskID int
	Reason WaitReason
	Limit  int    // the limit that is reached, when the reason has one
	Detail string // provider, sheep or group the reason names
}

// threadWaits holds the latest dispatch tick's Wait per thread. Only the
// daemon's dispatcher writes it, so other processes see no waits.
var threadWaits = struct {
	sync.Mutex
	byThread map[int]Wait
}{byThread: map[int]Wait{}}

// publishThreadWaits replaces the recorded waits with next and announces every
// thread whose wait changed, so open thread views refetch the reason.
func publishThreadWaits(next map[int]Wait) {
	threadWaits.Lock()
	prev := threadWaits.byThread
	threadWaits.byThread = next
	threadWaits.Unlock()

	var changed []int
	for id, w := range next {
		if prev[id] != w {
			changed = append(changed, id)
		}
	}
	for id := range prev {
		if _, ok := next[id]; !ok {
			changed = append(changed, id)
		}
	}
	for _, id := range changed {
		NotifyThreadUpdated(context.Background(), db.Client(), id)
	}
}

// threadWait returns the recorded wait of a thread.
func threadWait(threadID int) (Wait, bool) {
	threadWaits.Lock()
	defer threadWaits.Unlock()
	w, ok := threadWaits.byThread[threadID]
	return w, ok
}

// recordWait keeps the first wait of each thread in a tick: the dispatcher
// walks pending tasks in dispatch order, so that is the thread's next task.
func recordWait(waits map[int]Wait, t *ent.Task, w Wait) {
	th := t.Edges.Thread
	if th == nil {
		return
	}
	if _, ok := waits[th.ID]; ok {
		return
	}
	w.TaskID = t.ID
	waits[th.ID] = w
}
