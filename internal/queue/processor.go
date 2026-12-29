package queue

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/agurrrrr/shepherd/ent"
	"github.com/agurrrrr/shepherd/ent/sheep"
	enttask "github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/internal/assign"
	"github.com/agurrrrr/shepherd/internal/checkpoint"
	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/names"
	"github.com/agurrrrr/shepherd/internal/wiki"
	"github.com/agurrrrr/shepherd/internal/worker"
	"github.com/agurrrrr/shepherd/internal/worktree"
)

const (
	// Rate limit retry settings
	MaxRateLimitRetries = 3                // Maximum retries on rate limit
	InitialRetryDelay   = 30 * time.Second // Initial backoff delay
	MaxRetryDelay       = 5 * time.Minute  // Maximum backoff delay

	// Circuit breaker settings
	CircuitBreakerThreshold = 5 // Consecutive failures to trip breaker

	// maxOutputLinesBytes is the byte budget for the per-task output lines
	// collected in processor.go for DB storage. When exceeded, the slice is
	// trimmed to head + tail with a truncation marker, preserving both the
	// beginning and the end of the task output.
	maxOutputLinesBytes = 20 * 1024 * 1024 // 20 MB

	// checkpointTimeout bounds a single start/end snapshot so a huge or wedged
	// repository cannot stall the queue.
	checkpointTimeout = 60 * time.Second
)

// outputTruncationMarker separates the preserved head from the tail in
// capOutputLinesHeadTail output. Its presence at the front of the slice marks
// a slice that has already been trimmed once.
const outputTruncationMarker = "...[output truncated — head + tail preserved]..."

// capOutputLinesHeadTail trims an output lines slice to fit within
// maxOutputLinesBytes, keeping the first ~20% (head) and the last ~80%
// (tail) with a truncation marker inserted between them. Returns the
// trimmed slice and its total byte size.
//
// The head/tail split ratio favors the tail because the end of the output
// typically contains the task result and summary, which are more valuable
// for debugging than the beginning.
//
// The first trim caps the tail at the full tail budget. Later trims keep the
// already-decided head (+ marker) untouched and shrink only the tail to 80%
// of its budget, so trimming runs at multi-MB intervals instead of every few
// lines once the slice sits right at the limit.
func capOutputLinesHeadTail(lines []string) ([]string, int) {
	// Calculate total bytes.
	totalBytes := 0
	for _, l := range lines {
		totalBytes += len(l)
	}

	if totalBytes <= maxOutputLinesBytes {
		return lines, totalBytes
	}

	headBudget := maxOutputLinesBytes / 5          // 4 MB
	tailBudget := maxOutputLinesBytes - headBudget // 16 MB

	// If the slice was trimmed before, the head is already fixed as
	// lines[:markerIdx]. Keep it verbatim and only re-trim the tail,
	// leaving 20% headroom so the next trim is not triggered immediately.
	markerIdx := -1
	for i, l := range lines {
		if l == outputTruncationMarker {
			markerIdx = i
			break
		}
	}
	if markerIdx >= 0 {
		// Head is lines[:markerIdx]; the old marker is replaced by exactly
		// one new marker so duplicate markers never accumulate.
		headBytes := 0
		for _, l := range lines[:markerIdx] {
			headBytes += len(l)
		}
		tail, tailBytes := keepTail(lines, markerIdx+1, tailBudget*4/5)
		result := make([]string, 0, markerIdx+len(tail)+1)
		result = append(result, lines[:markerIdx]...)
		result = append(result, outputTruncationMarker)
		result = append(result, tail...)
		return result, headBytes + len(outputTruncationMarker) + tailBytes
	}

	// First trim: collect head lines (from the start) and tail lines
	// (from the end) within their budgets, ensuring no overlap.
	headEnd := 0
	headBytes := 0
	for i, l := range lines {
		if headBytes+len(l) > headBudget {
			break
		}
		headBytes += len(l)
		headEnd = i + 1
	}

	// Reserve room for the marker so the first trim stays within the budget.
	tail, tailBytes := keepTail(lines, headEnd, tailBudget-len(outputTruncationMarker))

	result := make([]string, 0, headEnd+len(tail)+1)
	result = append(result, lines[:headEnd]...)
	result = append(result, outputTruncationMarker)
	result = append(result, tail...)
	return result, headBytes + len(outputTruncationMarker) + tailBytes
}

// keepTail returns lines[from:] trimmed from the front so the kept bytes stay
// within budget. from is the index just after the head region (or after the
// previous marker). When even one tail line exceeds the budget, the newest
// (last) line is still kept.
func keepTail(lines []string, from, budget int) ([]string, int) {
	tailStart := len(lines)
	tailBytes := 0
	for i := len(lines) - 1; i >= from; i-- {
		if tailBytes > 0 && tailBytes+len(lines[i]) > budget {
			break
		}
		tailBytes += len(lines[i])
		tailStart = i
	}
	return lines[tailStart:], tailBytes
}

// Processor handles automatic execution of pending tasks.
type Processor struct {
	interval time.Duration
	stopCh   chan struct{}
	running  bool
	mu       sync.Mutex // guards running flag / Start / Stop
	// dispatchMu serializes checkAndExecutePendingTasks so concurrent
	// ProcessPendingNow + ticker cannot double-dispatch the same sheep.
	dispatchMu sync.Mutex

	// shepherdWorkspaceWarned records the last workspace-validation failure
	// logged for a project-less manager task, so a misconfigured workspace logs
	// once on the transition instead of every tick. Guarded by dispatchMu.
	shepherdWorkspaceWarned string

	// slots hands out per-project slot numbers (#25) to running tasks. It is
	// memory-only on purpose: a daemon restart runs RecoverStuckTasks, so no
	// task outlives the map, and a fresh map matches the empty running set.
	slots slotAllocator

	// Callbacks: each event carries the task's identity. ThreadID is 0 when
	// the task has no thread (shepherd review and patrol tasks).
	OnTaskStart    func(TaskStartEvent)
	OnTaskComplete func(TaskCompleteEvent)
	OnTaskFail     func(TaskFailEvent)
	OnTaskStop     func(TaskStopEvent)

	// Callback: output streaming (ProjectName is the project of the task)
	OnOutput func(OutputEvent)
	// Callback: status change (working, idle, error). TaskID and ThreadID
	// are 0 on changes no task caused, e.g. the error→idle auto-heal.
	OnStatusChange func(StatusEvent)
}

// EventIdentity is the identity shared by every processor event: the task the
// event belongs to, that task's thread (0 when the task has no thread), and
// the sheep and project the event names.
type EventIdentity struct {
	TaskID      int
	ThreadID    int
	SheepName   string
	ProjectName string
}

type TaskStartEvent struct {
	EventIdentity
	Prompt string
}

type TaskCompleteEvent struct {
	EventIdentity
	Summary string
}

type TaskFailEvent struct {
	EventIdentity
	ErrMsg string
}

type TaskStopEvent struct {
	EventIdentity
	Reason string
}

type OutputEvent struct {
	EventIdentity
	Text string
}

type StatusEvent struct {
	EventIdentity
	Status string
}

// taskThreadID is the thread a task belongs to, or 0 when it has none
// (shepherd review and patrol tasks).
func taskThreadID(t *ent.Task) int {
	if t.Edges.Thread != nil {
		return t.Edges.Thread.ID
	}
	return 0
}

// shouldAutoHealError is true when a sheep stuck in StatusError has no live
// in-memory task and can safely be returned to idle before dispatch.
// Circuit breaker (consecutive_failures) remains the durable pause gate.
func shouldAutoHealError(status sheep.Status, taskRunning bool) bool {
	return status == sheep.StatusError && !taskRunning
}

// NewProcessor creates a new task queue processor.
func NewProcessor(interval time.Duration) *Processor {
	return &Processor{
		interval: interval,
		stopCh:   make(chan struct{}),
	}
}

// Start begins the background processing loop.
func (p *Processor) Start() {
	p.mu.Lock()
	if p.running {
		p.mu.Unlock()
		return
	}
	p.running = true
	p.stopCh = make(chan struct{})
	p.mu.Unlock()

	go p.processLoop()
}

// Stop halts the background processing loop.
func (p *Processor) Stop() {
	p.mu.Lock()
	defer p.mu.Unlock()

	if !p.running {
		return
	}
	p.running = false
	close(p.stopCh)
}

// processLoop runs the main processing loop.
func (p *Processor) processLoop() {
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			p.stopTasksStoppedElsewhere()
			p.checkAndExecutePendingTasks()
		case <-p.stopCh:
			return
		}
	}
}

// stopTasksStoppedElsewhere kills the local runs whose task row another process
// marked stopped. The stop request can come from a process that does not hold
// the provider process: a CLI or MCP process, or a second daemon on the same
// DB. That process can only change the row, so this daemon must end the run.
// Only "stopped" counts: MCP task_complete and task_error mark the row
// completed or failed while the provider process still ends normally.
func (p *Processor) stopTasksStoppedElsewhere() {
	ids := worker.WatchedTaskIDs()
	if len(ids) == 0 {
		return
	}
	stopped, err := db.Client().Task.Query().
		Where(enttask.IDIn(ids...), enttask.StatusEQ(enttask.StatusStopped)).
		IDs(context.Background())
	if err != nil {
		return
	}
	for _, id := range stopped {
		if worker.StopLocalTask(id) {
			log.Printf("[processor] task #%d was stopped from another process; ended its run here", id)
		}
	}
}

// groupKey returns the canonical concurrency-group key for a task, computed
// from its provider and its effective model. The effective model is the task's
// own per-task override when set (so several local OpenCode systems each get
// their own group), otherwise the global per-provider config default. The
// runtime "auto" provider currently routes to Claude, so it folds into Claude's
// group. An empty effective model yields a provider-only key (e.g. "opencode").
func groupKey(provider, model string) string {
	p := assign.Canonical(provider)
	model = strings.TrimSpace(model)
	if model == "" {
		switch p {
		case "claude":
			model = strings.TrimSpace(config.GetString("model_claude"))
		case "opencode":
			model = strings.TrimSpace(config.GetString("model_opencode"))
		case "pi":
			model = strings.TrimSpace(config.GetString("model_pi"))
		case "grok":
			model = strings.TrimSpace(config.GetString("model_grok"))
		case "codex", "antigravity":
			model = strings.TrimSpace(config.GetString("model_" + p))
		}
	}
	// embedded: model field holds the endpoint ID (see server.go initEmbeddedExecutor).
	// Each endpoint gets its own concurrency group for per-endpoint concurrency control.
	// Note: this groupKey operates at the queue dispatcher level only.
	// In-task goroutines (MAGI, spawn_subagents) bypass this limit and are
	// controlled by LLM call-level gating (step-03).
	if p == "embedded" {
		if model != "" {
			return "embedded/" + model
		}
		return "embedded"
	}
	if model == "" {
		return p
	}
	return p + "/" + model
}

// groupConcurrencyLimit resolves the configured concurrency limit for a group.
// It prefers an exact provider/model key, then falls back to the provider-only
// key (which is what the settings UI configures today). 0 means no group limit.
func groupConcurrencyLimit(limits map[string]int, groupKey, provider string) int {
	if len(limits) == 0 {
		return 0
	}
	if v, ok := limits[groupKey]; ok {
		return v
	}
	if v, ok := limits[assign.Canonical(provider)]; ok {
		return v
	}
	return 0
}

// checkAndExecutePendingTasks starts pending tasks on idle sheep. It walks
// the pending tasks in dispatch order and, for each one, picks an idle sheep
// that fits the provider and model the task resolves to (internal/assign).
//
// A task starts only when all of these hold:
//   - Project gate     — its project runs fewer tasks than its parallelism
//     (default 1) allows, counting tasks claimed in this or an earlier tick
//     that have not started yet. A manager task without a project skips it.
//   - Thread gate      — likewise its thread has no running task: a thread
//     runs one task at a time, and the next one resumes its session. A thread
//     in merge-conflict state is not dispatched: its task waits until the
//     conflict is resolved (stage 3, issue #19).
//   - Provider enabled — otherwise the task fails with the reason.
//   - A fitting sheep  — when no sheep of the provider exists at all, the task
//     fails with a reason that names the provider to create a sheep for. When
//     such sheep exist but are busy (or the pinned sheep is busy) it waits.
//     Manager tasks are pinned to the manager sheep, which is never a
//     candidate for unpinned tasks.
//   - Work directory   — the project path when the task has a project;
//     otherwise the validated workspace_path for a manager task, and the task
//     waits (with a transition-only warning) until that workspace is usable.
//   - Global ceiling   — max_concurrent_tasks across all running tasks.
//   - Per-group limit  — concurrency_limits[<provider+model group>], so e.g.
//     local opencode can run sequentially (GPU protection) while cloud claude
//     stays unlimited, without one starving the other.
//
// Each thread's first waiting task in dispatch order has its reason recorded
// (wait.go), so the thread list can show why a conversation waits (#51).
//
// Concurrent ProcessPendingNow + ticker calls are serialized via dispatchMu so
// two loops cannot both read the same sheep as idle before either claims it.
func (p *Processor) checkAndExecutePendingTasks() {
	// Serialize dispatch loops. ProcessPendingNow runs this in a goroutine and
	// the ticker also calls it — without a lock both can pass the idle check
	// for one sheep and start two tasks ~ms apart.
	p.dispatchMu.Lock()
	defer p.dispatchMu.Unlock()

	maxConcurrent := config.GetInt("max_concurrent_tasks")
	groupLimits := config.GetConcurrencyLimits()

	// One query per tick feeds the project gate and both concurrency gates.
	running, err := loadRunning()
	if err != nil {
		return
	}
	conflicted, err := conflictedThreadIDs()
	if err != nil {
		return
	}

	totalRunning := 0
	for _, n := range running.byGroup {
		totalRunning += n
	}

	sheepList, err := worker.List()
	if err != nil {
		return
	}
	pool := p.buildSheepPool(sheepList)

	pending, err := ListPendingTasks()
	if err != nil {
		return
	}
	// A task claimed in an earlier tick stays pending until its goroutine
	// calls StartTask. Its project and thread are busy already.
	starting := make(map[int]bool)
	for _, t := range pending {
		if s := t.Edges.Sheep; s != nil {
			if id, _, ok := worker.GetRunningTaskID(s.Name); ok && id == t.ID {
				running.occupy(t)
				starting[t.ID] = true
			}
		}
	}

	waits := make(map[int]Wait)
	defer publishThreadWaits(waits)
	dispatched := 0
	dispatchedByGroup := make(map[string]int)
	lastSheep := make(map[int]string)
	for _, t := range pending {
		if starting[t.ID] {
			continue
		}
		if w, ok := running.blocked(t); ok {
			recordWait(waits, t, w)
			continue
		}
		proj, th := t.Edges.Project, t.Edges.Thread
		if th != nil && conflicted[th.ID] {
			recordWait(waits, t, Wait{Reason: WaitMergeConflict})
			continue
		}
		if maxConcurrent > 0 && totalRunning+dispatched >= maxConcurrent {
			recordWait(waits, t, Wait{Reason: WaitGlobalLimit, Limit: maxConcurrent})
			continue
		}

		req := taskRequirement(t)
		if !config.IsProviderEnabled(req.Provider) {
			p.failUndispatchable(t, fmt.Sprintf("provider '%s' is disabled in settings", req.Provider))
			continue
		}

		var choice assign.Choice
		if pinned := t.Edges.Sheep; pinned != nil {
			// A pinned sheep runs its task on req even when req names another
			// provider: v0.4.5 rate-limit handoff follow-ups (#675) are pinned
			// to the original sheep with the target provider in
			// provider_override. Pick only waits for that sheep to be idle.
			own := assign.Requirement{Provider: assign.Canonical(string(pinned.Provider))}
			idle, all := pool.pinnedCandidates(pinned.Name)
			choice = assign.Pick(own, idle, all, assign.Hint{Pinned: pinned.Name})
			choice.Provider, choice.Model = req.Provider, req.Model
		} else {
			var last string
			if th != nil {
				var ok bool
				if last, ok = lastSheep[th.ID]; !ok {
					last = LastThreadSheep(context.Background(), db.Client(), th.ID)
					lastSheep[th.ID] = last
				}
			}
			choice = assign.Pick(req, pool.idle, pool.all, assign.Hint{Last: last})
		}
		switch choice.Reason {
		case "":
		case assign.NoSheepForProvider:
			p.failUndispatchable(t, noSheepReason(req))
			continue
		case assign.AllBusy:
			recordWait(waits, t, Wait{Reason: WaitSheepBusy, Detail: req.Provider})
			continue
		default: // PinnedBusy, PinnedMissing: wait for the pinned sheep.
			recordWait(waits, t, Wait{Reason: WaitPinnedSheepBusy, Detail: t.Edges.Sheep.Name})
			continue
		}

		workDir := ""
		projectName := ""
		if proj != nil {
			workDir = proj.Path
			projectName = proj.Name
		} else {
			workspace, reason := p.shepherdWorkspace()
			if reason != "" {
				continue
			}
			workDir = workspace
		}

		// Per-group limit, keyed by the provider and model this task runs on.
		// Saturating one group only skips that group; tasks of other groups
		// may still dispatch this tick.
		gKey := groupKey(choice.Provider, choice.Model)
		if limit := groupConcurrencyLimit(groupLimits, gKey, choice.Provider); limit > 0 {
			if running.byGroup[gKey]+dispatchedByGroup[gKey] >= limit {
				recordWait(waits, t, Wait{Reason: WaitGroupLimit, Limit: limit, Detail: gKey})
				continue
			}
		}

		// Claim in-memory + DB before launching the goroutine so a concurrent
		// dispatch loop cannot also select this sheep.
		if !worker.ClaimDispatch(choice.Sheep, t.ID) {
			continue
		}
		if err := worker.UpdateStatus(choice.Sheep, sheep.StatusWorking); err != nil {
			worker.ReleaseDispatch(choice.Sheep, t.ID)
			log.Printf("[processor] failed to claim sheep %s: %v", choice.Sheep, err)
			continue
		}
		model := ""
		if choice.Model != t.Model {
			model = choice.Model
		}
		if ok, err := AssignTask(t.ID, pool.ids[choice.Sheep], model); !ok {
			if err != nil {
				log.Printf("[processor] %v", err)
			}
			worker.ReleaseDispatch(choice.Sheep, t.ID)
			_ = worker.UpdateStatus(choice.Sheep, sheep.StatusIdle)
			continue
		}
		pool.take(choice.Sheep)
		running.occupy(t)

		go p.executeTask(choice.Sheep, projectName, workDir, t.ID, t.Prompt, taskThreadID(t))
		dispatched++
		dispatchedByGroup[gKey]++
	}
}

// sheepPool is the dispatcher's view of the sheep for one tick. The manager
// sheep is kept apart so it can run tasks pinned to it without becoming a
// candidate for unpinned tasks.
type sheepPool struct {
	all         []assign.Sheep
	idle        []assign.Sheep
	managerAll  []assign.Sheep
	managerIdle []assign.Sheep
	ids         map[string]int
}

// pinnedCandidates returns the idle and all lists for a pinned sheep's Pick.
func (sp *sheepPool) pinnedCandidates(name string) (idle, all []assign.Sheep) {
	if names.IsManager(name) {
		return sp.managerIdle, sp.managerAll
	}
	return sp.idle, sp.all
}

// take removes a sheep that was just claimed from the idle list.
func (sp *sheepPool) take(name string) {
	if names.IsManager(name) {
		sp.managerIdle = removeSheep(sp.managerIdle, name)
		return
	}
	sp.idle = removeSheep(sp.idle, name)
}

func removeSheep(list []assign.Sheep, name string) []assign.Sheep {
	for i, s := range list {
		if s.Name == name {
			return append(list[:i], list[i+1:]...)
		}
	}
	return list
}

// buildSheepPool builds the candidate lists for assign.Pick. A sheep is idle when
// its status is idle, this process holds no live task for it, and its circuit
// breaker has not tripped. A sheep stuck in error with no live task is first
// returned to idle so pending work can resume: legacy non-interactive Execute
// used to leave StatusError forever and starve the queue (#7630 / #7633). The
// circuit breaker (consecutive_failures) remains the only durable pause gate.
func (p *Processor) buildSheepPool(list []*ent.Sheep) sheepPool {
	pool := sheepPool{ids: make(map[string]int, len(list)+1)}
	for _, s := range list {
		candidate, idle := p.sheepCandidate(s)
		pool.all = append(pool.all, candidate)
		pool.ids[s.Name] = s.ID
		if idle {
			pool.idle = append(pool.idle, candidate)
		}
	}

	// worker.List() excludes the manager, so fetch it separately: manager
	// tasks are pinned to it, but it must never be an unpinned candidate.
	if mgr, err := worker.Get(names.ManagerName); err == nil {
		candidate, idle := p.sheepCandidate(mgr)
		pool.managerAll = append(pool.managerAll, candidate)
		pool.ids[mgr.Name] = mgr.ID
		if idle {
			pool.managerIdle = append(pool.managerIdle, candidate)
		}
	}
	return pool
}

func (p *Processor) sheepCandidate(s *ent.Sheep) (assign.Sheep, bool) {
	if shouldAutoHealError(s.Status, worker.IsTaskRunning(s.Name)) {
		if err := worker.UpdateStatus(s.Name, sheep.StatusIdle); err == nil {
			s.Status = sheep.StatusIdle
			if p.OnStatusChange != nil {
				p.OnStatusChange(StatusEvent{EventIdentity: EventIdentity{SheepName: s.Name}, Status: "idle"})
			}
			log.Printf("[processor] auto-healed sheep %s from error → idle", s.Name)
		} else {
			log.Printf("[processor] auto-heal sheep %s failed: %v", s.Name, err)
		}
	}

	candidate := assign.Sheep{
		Name:      s.Name,
		Provider:  assign.Canonical(string(s.Provider)),
		Model:     s.Model,
		IdleSince: s.UpdatedAt,
	}

	// Defence against double-dispatch: even if the DB shows this sheep
	// idle (e.g. an external process reset its status), skip it when we
	// already hold a live in-memory task for it. Without this, a second
	// process would spawn on the same sheep, clobbering the first's
	// process handle and mixing output streams.
	idle := s.Status == sheep.StatusIdle &&
		!worker.IsTaskRunning(s.Name) &&
		s.ConsecutiveFailures < CircuitBreakerThreshold
	return candidate, idle
}

// failUndispatchable fails a pending task that no sheep can run, so it shows
// up with the reason instead of sitting pending forever.
func (p *Processor) failUndispatchable(t *ent.Task, reason string) {
	_ = FailTask(t.ID, reason)
	if p.OnTaskFail != nil {
		sheepName := ""
		if t.Edges.Sheep != nil {
			sheepName = t.Edges.Sheep.Name
		}
		projectName := ""
		if t.Edges.Project != nil {
			projectName = t.Edges.Project.Name
		}
		p.OnTaskFail(TaskFailEvent{
			EventIdentity: EventIdentity{TaskID: t.ID, ThreadID: taskThreadID(t), SheepName: sheepName, ProjectName: projectName},
			ErrMsg:        reason,
		})
	}
}

// taskRequirement resolves the provider and model a pending task runs on. A
// task pinned to a sheep runs on that sheep's provider and model unless the
// task row sets its own; issue and project preferences only steer the choice
// among unpinned sheep. Order otherwise: task, issue, project, then the global
// default_provider.
func taskRequirement(t *ent.Task) assign.Requirement {
	src := assign.Sources{Task: assign.Pref{Provider: t.ProviderOverride, Model: t.Model}}
	if s := t.Edges.Sheep; s != nil {
		src.Global = assign.Pref{Provider: string(s.Provider), Model: s.Model}
	} else {
		src.Global = assign.Pref{Provider: config.GetString("default_provider")}
		if i := t.Edges.Issue; i != nil {
			src.Issue = assign.Pref{Provider: i.Provider, Model: i.Model}
		}
		if pr := t.Edges.Project; pr != nil {
			src.Project = assign.Pref{Provider: pr.DefaultProvider, Model: pr.DefaultModel}
		}
	}
	req := assign.Resolve(src)
	req.Provider = assign.Canonical(req.Provider)
	return req
}

// noSheepReason is the failure reason when no sheep can run req.
func noSheepReason(req assign.Requirement) string {
	if req.Model != "" {
		return fmt.Sprintf("no sheep for provider '%s' and model '%s': create a sheep with provider '%s' and model '%s' (or no model)", req.Provider, req.Model, req.Provider, req.Model)
	}
	return fmt.Sprintf("no sheep for provider '%s': create a sheep with provider '%s'", req.Provider, req.Provider)
}

// shepherdWorkspace returns the validated workspace_path for shepherd tasks.
// The second return is a non-empty reason string when unusable. The warning
// log fires only when the unusable reason changes (or becomes usable again),
// not on every tick.
func (p *Processor) shepherdWorkspace() (string, string) {
	normalized, err := config.ValidateWorkspacePath(config.GetString("workspace_path"))
	if err == nil && normalized != "" {
		p.shepherdWorkspaceWarned = ""
		return normalized, ""
	}

	reason := "workspace_path is not set"
	if err != nil {
		reason = err.Error()
	}
	if p.shepherdWorkspaceWarned != reason {
		log.Printf("[processor] shepherd task deferred: %s (task stays pending until the workspace is configured)", reason)
		p.shepherdWorkspaceWarned = reason
	}
	return "", reason
}

// slotAllocator hands out per-project slot numbers (#25): the smallest number
// no running task of that project holds. A slot is held from acquire until
// release, so two tasks dispatched in the same tick get different numbers and
// a finished task's number is reusable. Keyed by project name, which is
// unique; tasks without a project never allocate and keep slot 0.
type slotAllocator struct {
	mu   sync.Mutex
	used map[string]map[int]bool
}

func (a *slotAllocator) acquire(project string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.used == nil {
		a.used = map[string]map[int]bool{}
	}
	held := a.used[project]
	if held == nil {
		held = map[int]bool{}
		a.used[project] = held
	}
	for i := 0; ; i++ {
		if !held[i] {
			held[i] = true
			return i
		}
	}
}

func (a *slotAllocator) release(project string, slot int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if held := a.used[project]; held != nil {
		delete(held, slot)
	}
}

// executeTask executes a single task with rate limit retry and circuit breaker.
// projectName is the project name stored in the Task (value specified by MCP).
// threadID is the task's thread (0 when it has none). Caller must
// ClaimDispatch(sheepName, taskID) and set sheep working before go.
//
// A panic inside a task goroutine must never take down the whole daemon
// (tasks #7812/#7845/#7854: unrecovered panics kill every sheep). Recover,
// mark the task failed, restore the sheep to idle, and keep the process alive.
func (p *Processor) executeTask(sheepName, projectName, projectPath string, taskID int, prompt string, threadID int) {
	id := EventIdentity{TaskID: taskID, ThreadID: threadID, SheepName: sheepName, ProjectName: projectName}
	// Drop ClaimDispatch placeholder if execute exits without registerRunningTask
	// (early StartTask failure, or ExecuteInteractive error before process start).
	// No-op once a real RunningTask (with Cancel/Cmd) replaced the placeholder
	// and was unregistered normally.
	defer worker.ReleaseDispatch(sheepName, taskID)

	// stopReq closes when the user stops this task while no provider process
	// is registered (checkpoint snapshot, rate-limit backoff). Without it such
	// a stop found nothing to cancel and the run started again (#12455).
	stopReq := worker.WatchStop(taskID)
	defer worker.UnwatchStop(taskID)
	runStart := time.Now()

	// Per-project slot (#25): the smallest number no other running task of
	// this project holds; tasks without a project keep 0. Held until the run
	// ends so concurrent runs of one project never share a number.
	slot := 0
	if projectName != "" {
		slot = p.slots.acquire(projectName)
		defer p.slots.release(projectName, slot)
	}

	// finishCheckpoint is installed after the start snapshot succeeds. The panic
	// recovery defer invokes it too, so a panicking task still records its end
	// snapshot before the task row is marked failed.
	var finishCheckpointOnce sync.Once
	finishCheckpointFn := func() {}

	// wtRun is the run's worktree (#18), set once the run prepares it below.
	// markWorktreePending keeps a failed or stopped run's worktree changes for
	// a later merge: the thread shows pending until it merges or is resolved.
	// Callers must run it before the task row takes its terminal status, so an
	// observer that sees failed/stopped also sees the thread's pending state.
	var wtRun *worktreeRun
	markWorktreePending := func() {
		if wtRun != nil {
			markThreadPendingIfDirty(context.Background(), wtRun.Project.Path, wtRun.ThreadID)
		}
	}

	// Isolate task panics from the daemon process. Go kills the entire process
	// on an unrecovered panic in any goroutine; without this, a nil-pointer or
	// tool-path bug during one LLM task stops every other sheep.
	defer func() {
		if r := recover(); r != nil {
			stack := string(debug.Stack())
			errMsg := fmt.Sprintf("task panic (recovered, daemon kept alive): %v", r)
			log.Printf("[processor] %s sheep=%s task=#%d\n%s", errMsg, sheepName, taskID, stack)

			finishCheckpointFn()
			_ = worker.UpdateStatus(sheepName, sheep.StatusIdle)
			if p.OnStatusChange != nil {
				p.OnStatusChange(StatusEvent{EventIdentity: id, Status: "idle"})
			}
			if p.OnTaskFail != nil {
				p.OnTaskFail(TaskFailEvent{EventIdentity: id, ErrMsg: errMsg})
			}
			// Best-effort: FailTask if still running; ignore if already terminal.
			markWorktreePending()
			_ = FailTask(taskID, errMsg)
			// Surface a short stack in the live log so WebUI shows the failure.
			if p.OnOutput != nil {
				// Cap stack noise in the UI.
				if len(stack) > 2000 {
					stack = stack[:2000] + "\n…(truncated)"
				}
				p.OnOutput(OutputEvent{EventIdentity: id, Text: "⚠️ " + errMsg + "\n" + stack + "\n"})
			}
		}
	}()

	// Change status: working (DB already claimed by dispatcher; notify SSE)
	if p.OnStatusChange != nil {
		p.OnStatusChange(StatusEvent{EventIdentity: id, Status: "working"})
	}

	// Invoke callback
	if p.OnTaskStart != nil {
		p.OnTaskStart(TaskStartEvent{EventIdentity: id, Prompt: prompt})
	}

	// Start task
	if err := StartTask(taskID); err != nil {
		_ = worker.UpdateStatus(sheepName, sheep.StatusIdle)
		if p.OnStatusChange != nil {
			p.OnStatusChange(StatusEvent{EventIdentity: id, Status: "idle"})
		}
		// Cancelled between dispatch and start: keep the recorded outcome.
		if errors.Is(err, ErrTaskNotPending) {
			if p.OnTaskStop != nil {
				p.OnTaskStop(TaskStopEvent{EventIdentity: id, Reason: err.Error()})
			}
			return
		}
		if p.OnTaskFail != nil {
			p.OnTaskFail(TaskFailEvent{EventIdentity: id, ErrMsg: err.Error()})
		}
		_ = FailTask(taskID, err.Error())
		return
	}

	// TaskID already set by ClaimDispatch; keep SetRunningTaskID for paths that
	// register after ClaimDispatch without a prior TaskID.
	worker.SetRunningTaskID(sheepName, taskID)

	// Output collection — capped at maxOutputLinesBytes to prevent unbounded
	// memory growth. We keep head + tail: the first ~20% (head) and the last
	// ~80% (tail), with a truncation marker in between. This preserves both
	// the beginning of the task (useful for context) and the end (where the
	// result/summary lives) while staying within a bounded memory footprint.
	var outputLines []string
	var outputLinesBytes int

	// Set output callback.
	//
	// Line coalescing (task #7209): raw streaming chunks (especially from
	// Grok per-token deltas and MAGI proposer tokens) may not end with '\n'.
	// Previously, each chunk became its own array element, causing:
	//   - BPE fragment lines ("screens" + "hots" on separate lines)
	//   - MAGI slot cross-contamination when the frontend tried to merge
	//     open lines from different slots
	//
	// The LineCoalescer buffers incomplete chunks and emits only complete
	// lines (ending with '\n'). This makes the line array identical whether
	// viewed live (SSE) or after reload (DB), and prevents MAGI prefix
	// collision. The frontend appendLiveOutput is now a thin wrapper that
	// simply pushes lines.
	coalescer := worker.NewLineCoalescer(func(line string) {
		outputLines = append(outputLines, line)
		outputLinesBytes += len(line)

		// Enforce byte budget with head+tail preservation.
		if outputLinesBytes > maxOutputLinesBytes {
			outputLines, outputLinesBytes = capOutputLinesHeadTail(outputLines)
		}

		// Also save output to RunningTask (used on interruption)
		worker.AppendOutput(sheepName, line)
		if p.OnOutput != nil {
			p.OnOutput(OutputEvent{EventIdentity: id, Text: line})
		}
	})

	// Shepherd (목자) task handling (#594, extended by #629). shepherd_kind is
	// non-empty only on manager tasks created by manager.EnqueueShepherdTask.
	// A manager task WITHOUT a kind but WITH a project link (issue_execute,
	// POST /api/tasks, retry copies) is a normal coding job for the manager
	// sheep: it checkpoints and reports like an ordinary task, but still needs
	// opts.WorkDir because the manager sheep itself has no project edge —
	// selectWorkDir would otherwise fail with "no project assigned".
	shepherdKind := GetTaskShepherdKind(taskID)
	isShepherdTask := shepherdKind != ""
	isManagerProjectTask := !isShepherdTask && names.IsManager(sheepName)

	// Worktree run (#18): a task of a project whose parallelism is 2 or more
	// runs in its thread's worktree and merges back into the project folder
	// when it succeeds. The worktree starts from a snapshot of the project
	// folder's current state, so uncommitted user changes are included.
	if !isShepherdTask {
		var err error
		wtRun, err = beginWorktreeRun(context.Background(), taskID, slot, coalescer.Append, stopReq)
		if err != nil {
			_ = worker.UpdateStatus(sheepName, sheep.StatusIdle)
			if p.OnStatusChange != nil {
				p.OnStatusChange(StatusEvent{EventIdentity: id, Status: "idle"})
			}
			if errors.Is(err, worktree.ErrSetupStopped) || worker.IsStopRequested(taskID) {
				if p.OnTaskStop != nil {
					p.OnTaskStop(TaskStopEvent{EventIdentity: id, Reason: err.Error()})
				}
				_ = StopTaskWithOutput(taskID, err.Error(), outputLines)
				return
			}
			if p.OnTaskFail != nil {
				p.OnTaskFail(TaskFailEvent{EventIdentity: id, ErrMsg: err.Error()})
			}
			_ = FailTaskWithOutput(taskID, err.Error(), outputLines)
			return
		}
	}
	runDir := projectPath
	if wtRun != nil {
		runDir = wtRun.WorkDir
	}

	// Start checkpoint: snapshot the working tree before the agent runs. The
	// snapshot is best effort — a failure is recorded on the task but never
	// blocks execution. A worktree run checkpoints in the worktree (#18).
	//
	// Shepherd tasks skip the checkpoint entirely (#594): the shepherd never
	// edits code, and when the workspace is a git repository the snapshot
	// would capture every project under it.
	var checkpointStarted bool
	var checkpointErr error
	if isShepherdTask {
		emitCheckpointLine(coalescer.Append, "📸 checkpoint skipped: shepherd task")
	} else {
		checkpointStarted, checkpointErr = beginCheckpoint(context.Background(), taskID, runDir, coalescer.Append)
	}
	if checkpointErr != nil {
		log.Printf("[processor] task #%d checkpoint start: %v", taskID, checkpointErr)
	}
	finishCheckpointFn = func() {
		finishCheckpointOnce.Do(func() {
			if !isShepherdTask {
				removeRunNulFiles(context.Background(), taskID, runDir, runStart, coalescer.Append)
			}
			if err := finishCheckpoint(context.Background(), taskID, runDir, checkpointStarted, coalescer.Append); err != nil {
				log.Printf("[processor] task #%d checkpoint end: %v", taskID, err)
			}
		})
	}
	defer finishCheckpointFn()

	opts := worker.DefaultInteractiveOptions(
		func(text string) {
			coalescer.Append(text)
		},
		nil, // Input handler (not used in queue processing)
	)
	// Carry the task ID into the run so the embedded handoff path can resolve
	// this task's handoff_depth (registry TaskID isn't set yet at this point).
	opts.TaskID = taskID
	// Per-project slot and worktree folder (#25): exposed to the run as
	// SHEPHERD_SLOT and SHEPHERD_WORKTREE.
	opts.Slot = slot
	// Per-task reasoning toggle (OpenCode only). Resolved here so explicit
	// per-request overrides win over the global default.
	opts.Thinking = GetTaskThinking(taskID)
	defer ClearTaskThinking(taskID)
	// Per-task model override. Persisted on the task row, so it survives
	// restarts and feeds per-group concurrency accounting. OpenCode/pi/grok:
	// model id. Embedded: endpoint ID (or unique label/model). Handoff
	// follow-ups inherit this so they do not fall back to the provider default.
	opts.Model = GetTaskModel(taskID)
	// Per-task provider override (#675). Set when a rate-limit handoff created
	// this follow-up: ExecuteInteractive then runs the target provider instead
	// of the sheep's own. Persisted on the task row, so it survives restarts
	// and never mutates the sheep (concurrent tasks keep their own provider).
	taskProviderOverride := GetTaskProvider(taskID)
	opts.Provider = taskProviderOverride

	if isShepherdTask || isManagerProjectTask {
		// The dispatcher passes the resolved working directory as projectPath;
		// the manager sheep has no project edge of its own, so
		// ExecuteInteractive takes the directory from opts.WorkDir instead.
		// For kind-marked shepherd tasks that is the validated workspace_path;
		// for project-linked manager tasks (#629) it is the task's project path.
		opts.WorkDir = projectPath
	}
	if wtRun != nil {
		// A worktree run works in the worktree, whichever sheep runs it (#18).
		opts.WorkDir = runDir
		opts.Worktree = runDir
	}
	if isShepherdTask {
		// review/patrol prompts already carry every context they need, so they
		// always start a fresh session — resuming would grow the context with
		// every review round. command follows the global session_reuse config.
		opts.FreshSession = shepherdKind != "command"
	}
	threadSessionID, err := sessionThread(context.Background(), db.Client(), taskID, shepherdKind)
	if err != nil {
		log.Printf("[processor] task #%d: no thread session (%v); the run starts a fresh session", taskID, err)
	}
	opts.ThreadID = threadSessionID

	// Execute with rate limit retry
	var result *worker.ExecuteResult
	var execErr error
	retryCount := 0

	for {
		if worker.IsStopRequested(taskID) {
			execErr = errTaskCancelled
			break
		}
		result, execErr = worker.ExecuteInteractive(sheepName, prompt, opts)

		if execErr == nil {
			break // Success
		}

		// Question or cancel: don't retry
		if worker.IsQuestionError(execErr) || worker.IsCancelledError(execErr) {
			break
		}

		// Rate limit: hand off to the configured provider, or retry with
		// exponential backoff (#675). The handoff attempt runs before the
		// backoff branch: when limit_handoff_provider is set to a provider
		// other than the one that just failed, and this task is not itself a
		// handoff continuation, we create a priority-1 follow-up on the target
		// provider immediately (no sleep) and finish this task as completed —
		// never as an error, so the circuit breaker stays untouched. When any
		// condition fails (feature off, same provider, already a continuation,
		// or follow-up creation itself fails), the existing backoff retry path
		// below runs unchanged.
		if IsRateLimitError(execErr.Error()) {
			if p.tryRateLimitHandoff(sheepName, taskID, prompt, outputLines, coalescer, taskProviderOverride, id) {
				return
			}

			if retryCount < MaxRateLimitRetries {
				retryCount++
				delay := calculateBackoff(retryCount)

				// Notify user of retry. Flush first so the retry notice starts
				// on its own line instead of merging with a partial line left by
				// the failed attempt, then route it through the coalescer so byte
				// accounting, AppendOutput, and OnOutput all see it (otherwise the
				// notice vanishes from MergeRunningOutput after a live refresh).
				retryMsg := fmt.Sprintf("⏳ Rate limit hit, retrying in %v (attempt %d/%d)\n", delay, retryCount, MaxRateLimitRetries)
				coalescer.Flush()
				coalescer.Append(retryMsg)

				log.Printf("[processor] %s: rate limit, retry %d/%d after %v", sheepName, retryCount, MaxRateLimitRetries, delay)

				// Wait before retry
				select {
				case <-time.After(delay):
					continue // Retry
				case <-stopReq:
					execErr = errTaskCancelled
				case <-p.stopCh:
					execErr = fmt.Errorf("task cancelled during rate limit wait")
				}
			}
		}

		break // Non-retryable error
	}

	// Flush any remaining buffered content from the line coalescer so the
	// final partial line is not lost (task #7209).
	coalescer.Flush()

	// Finish the checkpoint before the completion/failure/stop branches so
	// every terminal path has an end snapshot. Completion callbacks can then
	// query the diff immediately.
	finishCheckpointFn()

	// Handle error
	if execErr != nil {
		// Question or cancel error: task stops, sheep goes idle (not error)
		if worker.IsQuestionError(execErr) || worker.IsCancelledError(execErr) {
			if p.OnStatusChange != nil {
				p.OnStatusChange(StatusEvent{EventIdentity: id, Status: "idle"})
			}
			if p.OnTaskStop != nil {
				p.OnTaskStop(TaskStopEvent{EventIdentity: id, Reason: execErr.Error()})
			}
			markWorktreePending()
			_ = StopTaskWithOutput(taskID, execErr.Error(), outputLines)
			return
		}

		// Track consecutive failures for circuit breaker
		incrementConsecutiveFailures(sheepName)

		// ExecuteInteractive already restores the sheep to idle in the DB.
		// Broadcast idle (not error) so SSE/UI match DB and the queue can
		// pick up the next pending task. Pause is via consecutive_failures
		// only (#7633 — remove sticky StatusError gate).
		if p.OnStatusChange != nil {
			p.OnStatusChange(StatusEvent{EventIdentity: id, Status: "idle"})
		}

		errMsg := execErr.Error()
		if retryCount > 0 {
			errMsg = fmt.Sprintf("%s (after %d retries)", errMsg, retryCount)
		}

		// Check circuit breaker and notify
		failures := getConsecutiveFailures(sheepName)
		if failures >= CircuitBreakerThreshold {
			circuitMsg := fmt.Sprintf("🔴 Circuit breaker tripped: %s has %d consecutive failures, pausing task execution", sheepName, failures)
			if p.OnOutput != nil {
				p.OnOutput(OutputEvent{EventIdentity: id, Text: circuitMsg + "\n"})
			}
			log.Printf("[processor] %s", circuitMsg)
		}

		if p.OnTaskFail != nil {
			p.OnTaskFail(TaskFailEvent{EventIdentity: id, ErrMsg: errMsg})
		}
		// Save output even on failure
		markWorktreePending()
		_ = FailTaskWithOutput(taskID, errMsg, outputLines)
		return
	}

	// Success: reset consecutive failures
	resetConsecutiveFailures(sheepName)

	// Change status: idle
	if p.OnStatusChange != nil {
		p.OnStatusChange(StatusEvent{EventIdentity: id, Status: "idle"})
	}

	// Complete task with cost and tokens. Guard nil result: a provider that
	// returns (nil, nil) must not panic the goroutine (and used to kill the
	// daemon when panic recovery was missing).
	if result == nil {
		errMsg := "provider returned nil result without error"
		if p.OnTaskFail != nil {
			p.OnTaskFail(TaskFailEvent{EventIdentity: id, ErrMsg: errMsg})
		}
		markWorktreePending()
		_ = FailTaskWithOutput(taskID, errMsg, outputLines)
		return
	}

	costUSD := result.CostUSD
	promptTokens := result.PromptTokens
	completionTokens := result.CompletionTokens

	// Merge the worktree run into the project folder before the task is marked
	// complete, so the merge line lands in the task output (#18).
	if wtRun != nil {
		mergeWorktreeRun(context.Background(), wtRun.Project, wtRun.ThreadID, taskID, coalescer.Append)
	}

	if err := CompleteTaskWithTokens(taskID, result.Result, result.FilesModified, outputLines, costUSD, promptTokens, completionTokens); err != nil {
		if p.OnTaskFail != nil {
			p.OnTaskFail(TaskFailEvent{EventIdentity: id, ErrMsg: err.Error()})
		}
		return
	}

	// Auto-ingest: trigger wiki update after successful task completion.
	// Shepherd tasks skip it (#594): the shepherd changes no code, so there is
	// nothing to document, and the ingest callback runs on the manager sheep
	// itself (it would nest a manager run inside a manager run). Project-linked
	// manager tasks (#629) DO change code, but the same nesting hazard applies
	// while the manager run is still live — skip them too.
	if config.GetBool("wiki_auto_ingest") && !isShepherdTask && !isManagerProjectTask {
		wiki.TriggerIngest(taskID, projectName, prompt, result.Result, result.FilesModified)
	}

	// Log cost if tracked
	if costUSD > 0 {
		log.Printf("[processor] task #%d cost: $%.4f", taskID, costUSD)
	}

	// Complete callback (with provider emoji)
	if p.OnTaskComplete != nil {
		provider, _ := worker.GetProvider(sheepName)
		emoji := worker.ProviderEmoji(provider)
		p.OnTaskComplete(TaskCompleteEvent{EventIdentity: id, Summary: result.Result + " " + emoji})
	}
}

// beginCheckpoint deletes any stale refs for a reused task ID, takes the start
// snapshot, and records it on the task row. It returns whether a start snapshot
// exists so finishCheckpoint knows whether to take an end snapshot.
func beginCheckpoint(ctx context.Context, taskID int, dir string, emit func(string)) (bool, error) {
	if !config.GetBool("task_checkpoint_enabled") || dir == "" {
		return false, nil
	}

	cpCtx, cancel := context.WithTimeout(ctx, checkpointTimeout)
	defer cancel()

	layout, _ := worktree.Classify(cpCtx, dir)
	if layout.Kind == worktree.ProjectRepositoryBundle {
		return beginBundleCheckpoint(cpCtx, taskID, dir, layout, emit)
	}

	// Fresh databases can reuse task IDs, so remove old start/end refs before
	// creating new ones. Skip the cleanup when dir is not a repository; Take
	// below reports that case as a normal skip.
	if _, _, probeErr := checkpoint.Probe(cpCtx, dir); probeErr == nil {
		if err := checkpoint.DeleteTaskRefs(cpCtx, dir, taskID); err != nil {
			log.Printf("[processor] task #%d checkpoint: delete stale refs: %v", taskID, err)
		}
	}

	snap, err := checkpoint.Take(cpCtx, dir,
		checkpoint.TaskRef(taskID, "start"),
		fmt.Sprintf("shepherd checkpoint task #%d start", taskID))
	if err != nil {
		reason := checkpointErrorReason(cpCtx, err)
		emitCheckpointLine(emit, "📸 checkpoint skipped: "+reason)
		return false, SetTaskCheckpointStart(taskID, dir, "", reason)
	}

	if err := SetTaskCheckpointStart(taskID, dir, snap.Commit, ""); err != nil {
		return false, err
	}
	emitCheckpointLine(emit, "📸 checkpoint start "+shortSHA(snap.Commit))
	return true, nil
}

// finishCheckpoint takes the end snapshot and saves it. It is skipped when the
// feature is disabled, no project path is known, or the start snapshot was not
// taken.
func finishCheckpoint(ctx context.Context, taskID int, dir string, started bool, emit func(string)) error {
	if !config.GetBool("task_checkpoint_enabled") || !started || dir == "" {
		return nil
	}

	cpCtx, cancel := context.WithTimeout(ctx, checkpointTimeout)
	defer cancel()

	if t, err := db.Client().Task.Get(ctx, taskID); err == nil && len(t.RepositorySnapshots) > 0 {
		return finishBundleCheckpoint(cpCtx, taskID, dir, t.RepositorySnapshots, emit)
	}

	snap, err := checkpoint.Take(cpCtx, dir,
		checkpoint.TaskRef(taskID, "end"),
		fmt.Sprintf("shepherd checkpoint task #%d end", taskID))
	if err != nil {
		reason := checkpointErrorReason(cpCtx, err)
		emitCheckpointLine(emit, "📸 checkpoint skipped: "+reason)
		return SetTaskCheckpointEnd(taskID, "", reason)
	}

	if err := SetTaskCheckpointEnd(taskID, snap.Commit, ""); err != nil {
		return err
	}
	emitCheckpointLine(emit, "📸 checkpoint end "+shortSHA(snap.Commit))
	return nil
}

// hostIsWindows is a variable so tests can run the cleanup on any host.
var hostIsWindows = runtime.GOOS == "windows"

// removeRunNulFiles deletes the files called nul that a run left in its folder
// on Windows. The embedded shell and the prompt keep most of them from being
// made, but a provider CLI runs its own shell. Git cannot add such a file or
// remove a worktree that holds one.
func removeRunNulFiles(ctx context.Context, taskID int, dir string, since time.Time, emit func(string)) {
	if !hostIsWindows || dir == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, checkpointTimeout)
	defer cancel()

	removed, err := worktree.RemoveNulFiles(ctx, dir, since)
	if err != nil {
		log.Printf("[processor] task #%d remove files called nul: %v", taskID, err)
	}
	if len(removed) > 0 {
		emitCheckpointLine(emit, fmt.Sprintf("🧹 removed %d file(s) called nul (Git Bash makes them for 2>nul): %s",
			len(removed), strings.Join(removed, ", ")))
	}
}

// checkpointErrorReason maps checkpoint failures to the short reason stored in
// checkpoint_error and shown in the task log.
func checkpointErrorReason(ctx context.Context, err error) string {
	switch {
	case errors.Is(err, checkpoint.ErrNotGitRepo):
		return "not a git repository"
	case errors.Is(err, checkpoint.ErrTooLarge):
		return err.Error()
	case ctx.Err() == context.DeadlineExceeded, errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		return err.Error()
	}
}

func emitCheckpointLine(emit func(string), line string) {
	if emit != nil {
		emit(line + "\n")
	}
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// errTaskCancelled ends a task that was stopped between provider runs. The
// text matches what a cancelled provider run returns, so worker.IsCancelledError
// sends it down the same "stopped" branch.
var errTaskCancelled = errors.New("task was cancelled")

// calculateBackoff returns the delay for exponential backoff.
func calculateBackoff(attempt int) time.Duration {
	delay := InitialRetryDelay
	for i := 1; i < attempt && delay < MaxRetryDelay; i++ {
		delay *= 2
	}
	if delay > MaxRetryDelay {
		delay = MaxRetryDelay
	}
	return delay
}

// incrementConsecutiveFailures increments the consecutive failure count for a sheep.
func incrementConsecutiveFailures(sheepName string) {
	ctx := context.Background()
	client := db.Client()
	_, _ = client.Sheep.Update().
		Where(sheep.Name(sheepName)).
		AddConsecutiveFailures(1).
		Save(ctx)
}

// resetConsecutiveFailures resets the consecutive failure count for a sheep.
func resetConsecutiveFailures(sheepName string) {
	ctx := context.Background()
	client := db.Client()
	_, _ = client.Sheep.Update().
		Where(sheep.Name(sheepName)).
		SetConsecutiveFailures(0).
		Save(ctx)
}

// getConsecutiveFailures returns the current consecutive failure count for a sheep.
func getConsecutiveFailures(sheepName string) int {
	ctx := context.Background()
	client := db.Client()
	s, err := client.Sheep.Query().
		Where(sheep.Name(sheepName)).
		Only(ctx)
	if err != nil {
		return 0
	}
	return s.ConsecutiveFailures
}

// ResetCircuitBreaker resets the circuit breaker for a sheep (called on manual retry).
func ResetCircuitBreaker(sheepName string) {
	resetConsecutiveFailures(sheepName)
}

// ProcessPendingNow immediately processes pending tasks without waiting for the next tick.
func (p *Processor) ProcessPendingNow() {
	go p.checkAndExecutePendingTasks()
}
