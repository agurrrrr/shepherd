package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/spf13/viper"

	"github.com/agurrrrr/shepherd/ent"
	entSheep "github.com/agurrrrr/shepherd/ent/sheep"
	entTask "github.com/agurrrrr/shepherd/ent/task"
	entThread "github.com/agurrrrr/shepherd/ent/thread"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/queue"
	"github.com/agurrrrr/shepherd/internal/worker"
)

// SSE payloads carry the task and thread identity (#17): every event of a run
// names its task and thread, and thread creation and changes reach SSE
// subscribers.

// sseEnv is one subscribed daemon: hub, processor wired to it, and the
// in-memory database.
type sseEnv struct {
	client *ent.Client
	hub    *SSEHub
	proc   *queue.Processor
	ch     chan SSEEvent
}

func newSSEEnv(t *testing.T) *sseEnv {
	t.Helper()
	withServerTestDB(t)
	client := db.Client()
	viper.Set("default_provider", "embedded")
	viper.Set("max_concurrent_tasks", 0)
	viper.Set("concurrency_limits", map[string]int{})
	viper.Set("provider_enabled_embedded", true)
	t.Cleanup(func() {
		viper.Set("default_provider", nil)
		viper.Set("max_concurrent_tasks", 0)
		viper.Set("concurrency_limits", map[string]int{})
	})

	hub := NewSSEHub()
	s := &Server{hub: hub, processor: queue.NewProcessor(time.Second)}
	s.WireProcessorCallbacks()
	env := &sseEnv{client: client, hub: hub, proc: s.processor, ch: hub.Subscribe("test")}
	t.Cleanup(func() { hub.Unsubscribe("test") })
	return env
}

// installFakeRun swaps the embedded executor for an in-process fake. When
// panicPrompt is non-empty, a run of that prompt panics: executeTask must
// recover it and still emit its failure and stack through the callbacks.
func installFakeRun(t *testing.T, panicPrompt string) {
	t.Helper()
	worker.SetEmbeddedExecutor(func(ctx context.Context, sheepName, projectPath, prompt string, opts worker.InteractiveOptions, _ context.CancelFunc, _ <-chan string) (*worker.ExecuteResult, error) {
		if prompt == panicPrompt {
			panic("boom")
		}
		if opts.OnOutput != nil {
			opts.OnOutput("streamed line\n")
		}
		return &worker.ExecuteResult{Result: "done"}, nil
	})
	t.Cleanup(func() { worker.SetEmbeddedExecutor(nil) })
}

// taskFixture is one project with its own idle sheep, chat thread and pending
// task. The sheep belongs to the fixture: a real run leaves the sheep idle
// only through ExecuteInteractive, which the fake bypasses, so each task gets
// its own sheep and both dispatch in one tick.
type taskFixture struct {
	Sheep string
	Th    *ent.Thread
	Task  *ent.Task
}

func newTaskFixture(t *testing.T, env *sseEnv, sheepName, projectName, prompt string) taskFixture {
	t.Helper()
	ctx := context.Background()
	client := env.client
	client.Sheep.Create().SetName(sheepName).SetStatus(entSheep.StatusIdle).
		SetProvider(entSheep.ProviderEmbedded).SaveX(ctx)
	proj := client.Project.Create().SetName(projectName).SetPath(t.TempDir()).SaveX(ctx)
	th := client.Thread.Create().SetKind(entThread.KindChat).SetTitle(projectName + " thread").
		SetProjectID(proj.ID).SaveX(ctx)
	task := client.Task.Create().SetPrompt(prompt).SetStatus(entTask.StatusPending).
		SetProject(proj).SetThread(th).SaveX(ctx)
	return taskFixture{Sheep: sheepName, Th: th, Task: task}
}

// settleNotifyGoroutines waits for the completion-notification goroutines the
// wired callbacks spawn (manager.AnnounceTaskComplete) to finish their database
// reads, so they cannot run after the test's DB client is torn down.
func settleNotifyGoroutines() {
	time.Sleep(500 * time.Millisecond)
}

// collectEvents reads events until done() is true, failing after 10s.
func (e *sseEnv) collectEvents(t *testing.T, done func([]SSEEvent) bool) []SSEEvent {
	t.Helper()
	var events []SSEEvent
	deadline := time.After(10 * time.Second)
	for !done(events) {
		select {
		case ev := <-e.ch:
			events = append(events, ev)
		case <-deadline:
			t.Fatalf("wanted events within 10s, saw:\n%s", eventSummary(events))
		}
	}
	return events
}

func eventSummary(events []SSEEvent) string {
	var b strings.Builder
	for _, ev := range events {
		m, _ := ev.Data.(map[string]interface{})
		b.WriteString(ev.Type)
		if id, ok := m["task_id"].(int); ok {
			b.WriteString(" task=#" + strconv.Itoa(id))
		}
		if text, ok := m["text"].(string); ok && len(text) > 40 {
			text = text[:40] + "…"
		}
		if text, ok := m["text"].(string); ok {
			b.WriteString(" text=" + strconv.Quote(text))
		}
		b.WriteString("\n")
	}
	return b.String()
}

func hasEvent(events []SSEEvent, typ string, taskID int) bool {
	for _, ev := range events {
		if ev.Type == typ && eventInt(ev.Data, "task_id") == taskID {
			return true
		}
	}
	return false
}

func eventInt(data interface{}, key string) int {
	m, _ := data.(map[string]interface{})
	if i, ok := m[key].(int); ok {
		return i
	}
	return 0
}

// Every event of a run carries the task's task_id and thread_id, the legacy
// fields keep their names and values, and two tasks stay separable.
func TestTaskEventsCarryTaskAndThreadIDs(t *testing.T) {
	installFakeRun(t, "")
	env := newSSEEnv(t)
	f1 := newTaskFixture(t, env, "양돌이", "proj1", "first")
	f2 := newTaskFixture(t, env, "양순이", "proj2", "second")
	if f1.Task.ID == f2.Task.ID || f1.Th.ID == f2.Th.ID {
		t.Fatal("test setup: the two tasks must have different ids")
	}

	env.proc.ProcessPendingNow()
	events := env.collectEvents(t, func(events []SSEEvent) bool {
		return hasEvent(events, "task_complete", f1.Task.ID) && hasEvent(events, "task_complete", f2.Task.ID)
	})
	settleNotifyGoroutines()

	fixtures := []taskFixture{f1, f2}
	for _, ev := range events {
		id := eventInt(ev.Data, "task_id")
		var match *taskFixture
		for i := range fixtures {
			if fixtures[i].Task.ID == id {
				match = &fixtures[i]
				break
			}
		}
		if match == nil {
			t.Fatalf("%s event carries unknown task_id %d:\n%s", ev.Type, id, eventSummary(events))
		}
		if got := eventInt(ev.Data, "thread_id"); got != match.Th.ID {
			t.Errorf("%s event for task #%d: thread_id = %d, want %d", ev.Type, id, got, match.Th.ID)
		}
		m, _ := ev.Data.(map[string]interface{})
		if m["sheep_name"] != match.Sheep {
			t.Errorf("%s event for task #%d: sheep_name = %v, want %s", ev.Type, id, m["sheep_name"], match.Sheep)
		}
		if name, _ := m["project_name"].(string); name == "" {
			t.Errorf("%s event for task #%d: project_name is empty", ev.Type, id)
		}
	}

	for _, f := range fixtures {
		for _, typ := range []string{"task_start", "task_complete", "output"} {
			if !hasEvent(events, typ, f.Task.ID) {
				t.Errorf("task #%d has no %s event:\n%s", f.Task.ID, typ, eventSummary(events))
			}
		}
		working, idle := false, false
		for _, ev := range events {
			if ev.Type != "status_change" || eventInt(ev.Data, "task_id") != f.Task.ID {
				continue
			}
			m, _ := ev.Data.(map[string]interface{})
			switch m["status"] {
			case "working":
				working = true
			case "idle":
				idle = true
			}
		}
		if !working || !idle {
			t.Errorf("task #%d status_change missing working or idle:\n%s", f.Task.ID, eventSummary(events))
		}
	}
}

// A recovered panic still reports through the callbacks: task_fail and the
// stack output carry the task's identity.
func TestPanicRecoveryEventsCarryTaskIdentity(t *testing.T) {
	installFakeRun(t, "boom")
	env := newSSEEnv(t)
	f := newTaskFixture(t, env, "양던지", "panicproj", "boom")

	env.proc.ProcessPendingNow()
	// The panic defer emits task_fail first and the stack output after it, so
	// wait for the stack output and check the failure came with it.
	events := env.collectEvents(t, func(events []SSEEvent) bool {
		for _, ev := range events {
			if ev.Type != "output" || eventInt(ev.Data, "task_id") != f.Task.ID {
				continue
			}
			m, _ := ev.Data.(map[string]interface{})
			if text, _ := m["text"].(string); strings.Contains(text, "task panic") {
				return true
			}
		}
		return false
	})

	if !hasEvent(events, "task_fail", f.Task.ID) {
		t.Errorf("no task_fail for task #%d:\n%s", f.Task.ID, eventSummary(events))
	}
	for _, ev := range events {
		if eventInt(ev.Data, "task_id") != f.Task.ID {
			continue
		}
		if got := eventInt(ev.Data, "thread_id"); got != f.Th.ID {
			t.Errorf("%s event for task #%d: thread_id = %d, want %d", ev.Type, f.Task.ID, got, f.Th.ID)
		}
	}
}

// Thread API changes reach subscribers: thread_created on creation,
// thread_updated on title and open/closed changes.
func TestThreadEventsBroadcast(t *testing.T) {
	withServerTestDB(t)
	client := db.Client()
	ctx := context.Background()
	proj := client.Project.Create().SetName("threadproj").SetPath(t.TempDir()).SaveX(ctx)

	hub := NewSSEHub()
	s := &Server{hub: hub}
	s.WireThreadEventCallbacks()
	t.Cleanup(func() { queue.SetThreadEventHooks(nil, nil) })
	ch := hub.Subscribe("test")
	defer hub.Unsubscribe("test")

	app := fiber.New()
	app.Post("/api/projects/:name/threads", s.handleCreateThread)
	app.Patch("/api/threads/:id", s.handleUpdateThread)

	do := func(method, url string, body map[string]any) int {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(method, url, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test %s %s: %v", method, url, err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	if code := do(http.MethodPost, "/api/projects/threadproj/threads", map[string]any{"title": "new chat"}); code != 200 {
		t.Fatalf("create thread: status %d", code)
	}
	ev := readEvent(t, ch, "thread_created")
	m, _ := ev.Data.(map[string]interface{})
	if m["project_name"] != "threadproj" || m["title"] != "new chat" || m["kind"] != "chat" || m["status"] != "open" {
		t.Errorf("thread_created payload = %v", m)
	}
	threadID := eventInt(ev.Data, "thread_id")
	if threadID == 0 {
		t.Fatal("thread_created carries no thread_id")
	}

	if code := do(http.MethodPatch, "/api/threads/"+strconv.Itoa(threadID), map[string]any{"title": "renamed"}); code != 200 {
		t.Fatalf("rename thread: status %d", code)
	}
	ev = readEvent(t, ch, "thread_updated")
	m, _ = ev.Data.(map[string]interface{})
	if eventInt(ev.Data, "thread_id") != threadID || m["title"] != "renamed" || m["status"] != "open" {
		t.Errorf("thread_updated (title) payload = %v", m)
	}

	if code := do(http.MethodPatch, "/api/threads/"+strconv.Itoa(threadID), map[string]any{"status": "closed"}); code != 200 {
		t.Fatalf("close thread: status %d", code)
	}
	ev = readEvent(t, ch, "thread_updated")
	m, _ = ev.Data.(map[string]interface{})
	if eventInt(ev.Data, "thread_id") != threadID || m["status"] != "closed" {
		t.Errorf("thread_updated (close) payload = %v", m)
	}

	// The project's default thread, created on first use, announces too.
	if _, err := queue.DefaultThread(ctx, client, proj.ID); err != nil {
		t.Fatalf("DefaultThread: %v", err)
	}
	ev = readEvent(t, ch, "thread_created")
	m, _ = ev.Data.(map[string]interface{})
	if eventInt(ev.Data, "thread_id") == 0 || m["kind"] != "default" || m["project_name"] != "threadproj" {
		t.Errorf("thread_created (default) payload = %v", m)
	}
}

// task_update carries the task's thread when it has one.
func TestTaskUpdateCarriesThreadID(t *testing.T) {
	withServerTestDB(t)
	client := db.Client()
	ctx := context.Background()
	proj := client.Project.Create().SetName("updproj").SetPath(t.TempDir()).SaveX(ctx)
	th := client.Thread.Create().SetKind(entThread.KindChat).SetTitle("t").SetProjectID(proj.ID).SaveX(ctx)
	task := client.Task.Create().SetPrompt("x").SetStatus(entTask.StatusCompleted).
		SetProject(proj).SetThread(th).SaveX(ctx)

	hub := NewSSEHub()
	s := &Server{hub: hub}
	ch := hub.Subscribe("test")
	defer hub.Unsubscribe("test")

	loaded, err := queue.GetTask(task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	s.broadcastTaskUpdate(loaded, time.Time{})

	ev := readEvent(t, ch, "task_update")
	if got := eventInt(ev.Data, "thread_id"); got != th.ID {
		t.Errorf("task_update thread_id = %d, want %d", got, th.ID)
	}
	if got := eventInt(ev.Data, "task_id"); got != task.ID {
		t.Errorf("task_update task_id = %d, want %d", got, task.ID)
	}
}

func readEvent(t *testing.T, ch chan SSEEvent, typ string) SSEEvent {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ev.Type == typ {
				return ev
			}
		case <-deadline:
			t.Fatalf("no %s event within 5s", typ)
		}
	}
}