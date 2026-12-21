package queue

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/agurrrrr/shepherd/ent/sheep"
	entTask "github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/internal/worktree"
)

// The slot allocator hands out the smallest free number per project and frees
// it on release, so a finished task's number is reusable (#25).
func TestSlotAllocator(t *testing.T) {
	var a slotAllocator
	if got := a.acquire("p"); got != 0 {
		t.Errorf("first acquire = %d, want 0", got)
	}
	if got := a.acquire("p"); got != 1 {
		t.Errorf("second acquire = %d, want 1", got)
	}
	if got := a.acquire("q"); got != 0 {
		t.Errorf("other project acquire = %d, want 0", got)
	}
	a.release("p", 0)
	if got := a.acquire("p"); got != 0 {
		t.Errorf("acquire after release = %d, want the freed 0", got)
	}
}

// Concurrent tasks of one project hold distinct slot numbers (#25): two tasks
// dispatched in the same tick get 0 and 1, and a finished task's number goes
// back to the pool for the next one.
func TestSlotNumbersDifferAcrossConcurrentTasks(t *testing.T) {
	client := assignTestEnv(t)
	fake := installWorktreeExecutors(t, true)

	proj := newGitProject(t, client, "slots", 2)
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

	slots := []int{runs[0].Slot, runs[1].Slot}
	sort.Ints(slots)
	if slots[0] != 0 || slots[1] != 1 {
		t.Errorf("concurrent slots = %v, want 0 and 1", slots)
	}
	for _, r := range runs {
		if r.Worktree == "" || r.Worktree != r.Path {
			t.Errorf("run %s: worktree = %q, want the worktree folder %q", r.Sheep, r.Worktree, r.Path)
		}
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
	runs = fake.seen()
	if runs[2].Slot != 0 {
		t.Errorf("third task slot = %d, want the freed 0", runs[2].Slot)
	}
}

// A project running one task at a time always uses slot 0 (#25).
func TestSlotZeroForSingleTaskProject(t *testing.T) {
	client := assignTestEnv(t)
	fake := installWorktreeExecutors(t, true)

	proj := newGitProject(t, client, "single", 1)
	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	th := newThread(t, client, proj, "one")
	task := newPendingInThread(t, client, "work", proj, th)

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	runs := fake.waitRuns(t, 1)
	if runs[0].Slot != 0 {
		t.Errorf("slot = %d, want 0 for parallelism 1", runs[0].Slot)
	}
	if runs[0].Worktree != "" {
		t.Errorf("worktree = %q, want empty for parallelism 1", runs[0].Worktree)
	}
	if got := client.Task.GetX(context.Background(), task.ID).Status; got != entTask.StatusRunning {
		t.Fatalf("task status = %s, want running while held", got)
	}
	fake.release()
	waitTaskSettled(t, client, runs[0].Sheep, task.ID)
}

// The worktree setup's run steps see the same identity variables as the agent
// (#25): slot, task id, thread id, project folder and worktree folder.
func TestSetupRunCommandGetsTaskEnv(t *testing.T) {
	client := assignTestEnv(t)
	fake := installWorktreeExecutors(t, false)
	ctx := context.Background()

	proj := newGitProject(t, client, "setupenv", 2)
	newSheep(t, client, "양순이", sheep.ProviderEmbedded, "")
	th := newThread(t, client, proj, "one")
	task := newPendingInThread(t, client, "work", proj, th)
	steps := []worktree.SetupStep{
		{Kind: worktree.SetupRun, Command: `printf '%s' "$SHEPHERD_SLOT|$SHEPHERD_TASK_ID|$SHEPHERD_THREAD_ID|$SHEPHERD_PROJECT_DIR|$SHEPHERD_WORKTREE" > setup-env.txt`},
	}
	client.Project.UpdateOneID(proj.ID).SetWorktreeSetup(steps).ExecX(ctx)

	fake.acts[task.ID] = func(runDir string) {
		b, err := os.ReadFile(filepath.Join(runDir, "setup-env.txt"))
		if err != nil {
			t.Errorf("read setup-env.txt: %v", err)
			return
		}
		want := "0|" + strconv.Itoa(task.ID) + "|" + strconv.Itoa(th.ID) + "|" + proj.Path + "|" + runDir
		if string(b) != want {
			t.Errorf("setup env = %q, want %q", b, want)
		}
	}

	p := NewProcessor(time.Second)
	p.checkAndExecutePendingTasks()
	row := waitTaskSettled(t, client, assignedSheep(t, client, task.ID), task.ID)
	if row.Status != entTask.StatusCompleted {
		t.Fatalf("task status = %s (err %q), want completed", row.Status, row.Error)
	}
}

// The usage the slot enables (#25): two tasks add SHEPHERD_SLOT to a port and
// run servers at the same time without colliding. The slots come from the
// allocator the dispatcher uses.
func TestSlotOffsetPortsDoNotCollide(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skipf("python3 not available: %v", err)
	}

	var a slotAllocator
	slots := []int{a.acquire("demo"), a.acquire("demo")}
	if slots[0] == slots[1] {
		t.Fatalf("slots = %v, want different numbers", slots)
	}

	var cmds []*exec.Cmd
	defer func() {
		for _, c := range cmds {
			if c.Process != nil {
				_ = c.Process.Kill()
			}
		}
	}()
	for _, slot := range slots {
		cmd := exec.Command("bash", "-c",
			fmt.Sprintf(`%s -m http.server $((8000 + SHEPHERD_SLOT))`, python))
		cmd.Env = append(os.Environ(), fmt.Sprintf("SHEPHERD_SLOT=%d", slot))
		cmd.Stdout = io.Discard
		cmd.Stderr = io.Discard
		if err := cmd.Start(); err != nil {
			t.Fatalf("start server for slot %d: %v", slot, err)
		}
		cmds = append(cmds, cmd)
	}

	for _, slot := range slots {
		url := fmt.Sprintf("http://127.0.0.1:%d/", 8000+slot)
		deadline := time.Now().Add(10 * time.Second)
		var answered bool
		for time.Now().Before(deadline) {
			resp, err := http.Get(url)
			if err == nil {
				resp.Body.Close()
				answered = true
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if !answered {
			t.Fatalf("the server on %s never answered", url)
		}
	}
}
