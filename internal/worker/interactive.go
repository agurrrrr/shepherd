package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/agurrrrr/shepherd/ent"
	entProject "github.com/agurrrrr/shepherd/ent/project"
	"github.com/agurrrrr/shepherd/ent/sheep"
	"github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/ent/thread"
	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/envutil"
	"github.com/agurrrrr/shepherd/internal/i18n"
	"github.com/agurrrrr/shepherd/internal/names"
	"github.com/agurrrrr/shepherd/internal/skill"
	"github.com/agurrrrr/shepherd/internal/wiki"
)

// claude TUI uses CSI cursor-forward (`\x1b[NC`) to gap words in its output.
// We must replace those with literal spaces *before* stripping other escapes,
// otherwise word boundaries collapse (e.g. "Bypass Permissions" → "BypassPermissions")
// and downstream string-matching (menu auto-accept, prompt detection) fails.
var (
	cursorForwardRe = regexp.MustCompile(`\x1b\[(\d*)C`)
	csiAnsiRe       = regexp.MustCompile(`\x1b\[[\d;?]*[A-Za-z]`)
	oscAnsiRe       = regexp.MustCompile(`\x1b\][^\x07]*\x07`)
	simpleEscRe     = regexp.MustCompile(`\x1b[=>]`)
)

// InputHandler is a function that gets user input when Claude asks a question.
type InputHandler func(prompt string) (string, error)

// OutputHandler is a function that displays Claude's output to the user.
type OutputHandler func(output string)

// InteractiveOptions contains options for interactive execution.
type InteractiveOptions struct {
	// Timeout caps a single CLI invocation. Zero or negative means no deadline
	// (the run is still cancellable via StopTask).
	Timeout       time.Duration
	OnOutput      OutputHandler
	OnInput       InputHandler
	ShowRawOutput bool // Show raw output (for debugging)
	// Thinking enables provider-side reasoning. Currently only honored by
	// the OpenCode path, which appends `--thinking` to the CLI invocation.
	Thinking bool
	// Model is an explicit per-task model override. When non-empty, it takes
	// precedence over the provider default. OpenCode/pi/grok/codex/antigravity: model id.
	// Embedded: endpoint ID (or unique label/model resolved by
	// config.ResolveEmbeddedEndpoint). Context-handoff follow-ups inherit this
	// so they keep running on the same endpoint instead of the global default.
	Model string
	// TaskID is the queue task this run belongs to. The embedded loop uses it to
	// resolve the current handoff_depth when deciding/queuing a context-overflow
	// follow-up. Threaded through opts (not the running-task registry) because the
	// registry entry is created later, inside the execute* call, and would still
	// read 0 here. Zero means "unknown / not a queued task".
	TaskID int
	// RegistryName overrides the key used for the running-task registry while
	// keeping SheepName for context (project skills, memory, browser isolation).
	// The daemon's direct embedded endpoint uses a unique per-request value so a
	// cwd run cannot clobber a queued task's registry entry (StopTask target).
	RegistryName string
	// WorkDir is the working directory of a run that departs from the plain
	// project path. The manager (목자) queue path sets it: shepherd tasks run
	// in the configured workspace_path because the manager has no project row
	// by design (#594). A parallel project's queue run sets it to the thread's
	// worktree (#18); it wins over the project path. Runs that never set it
	// keep running in their project path.
	WorkDir string
	// ThreadID is the thread whose provider session this run resumes and
	// records (see sessionToResume). Zero: a fresh session nobody resumes.
	ThreadID int
	// FreshSession forces a new provider session even when session_reuse is
	// enabled (#594). Shepherd review/patrol tasks set it: their prompts carry
	// all needed context, and resuming would grow the context with every
	// review round.
	FreshSession bool
	// Slot is this task's per-project slot number (#25): the smallest number
	// no other running task of the same project holds. Single-task projects
	// always get 0. Runs outside the queue keep 0.
	Slot int
	// ProjectDir is the original project folder of the run. ExecuteInteractive
	// fills it from the task's project before dispatching to a provider, so
	// provider children and tools can tell the worktree from the project.
	ProjectDir string
	// Worktree is the folder of the run's worktree (#18) when the run works in
	// one; empty otherwise. The queue processor sets it for parallel runs.
	Worktree string
	// Provider is an explicit per-task provider override (#675). When
	// non-empty, ExecuteInteractive dispatches on this value instead of the
	// sheep's own s.Provider. Rate-limit handoff follow-ups set it so the
	// continuation runs on the configured handoff provider without mutating
	// the sheep row (concurrent tasks on the same sheep keep their own
	// provider). The session is always fresh across a provider switch —
	// a provider cannot resume another provider's session.
	Provider string
}

// RunningTask contains information about a running task
type RunningTask struct {
	SheepName   string
	Cancel      context.CancelFunc
	Cmd         *exec.Cmd
	Helper      *exec.Cmd // Second process of the run, killed with Cmd (opencode: the server that takes injected prompts)
	TaskID      int
	OutputLines []string
	outputBytes int // bytes held in OutputLines; guarded by outputMu
	outputMu    sync.Mutex
	InjectCh    chan string // Prompt injection channel (nil while the run takes no injection)
}

// Running task management
var (
	runningTasks   = make(map[string]*RunningTask)
	runningTasksMu sync.RWMutex
)

// StopTaskResult contains the result of stopping a task
type StopTaskResult struct {
	TaskID      int
	OutputLines []string
}

// ErrNoLiveTask is returned by StopTaskForID when this process has no live
// execution for the requested task. The registry is in-memory, so this is the
// normal answer for a task row whose run is gone (daemon restart, crash, a CLI
// process asking) or whose sheep now runs a different task. Callers must then
// decide from the DB row alone; there is no process to kill here.
var ErrNoLiveTask = errors.New("no live execution for task in this process")

// StopTask stops whatever task runs for the specified sheep. Prefer
// StopTaskForID: it refuses to kill a different task on the same sheep.
func StopTask(sheepName string) (*StopTaskResult, error) {
	return StopTaskForID(sheepName, 0)
}

// StopTaskForID stops the running task for the specified sheep and returns the
// collected output. taskID > 0 restricts the stop to that task: when the sheep
// runs a different task, that task is left alone and ErrNoLiveTask is returned.
// A stop is also recorded with RequestStop, so a run that is between processes
// (checkpoint, rate-limit backoff) ends instead of starting again.
func StopTaskForID(sheepName string, taskID int) (*StopTaskResult, error) {
	if taskID > 0 {
		RequestStop(taskID)
	}

	runningTasksMu.Lock()
	task, ok := runningTasks[sheepName]
	if ok && taskID > 0 && task.TaskID != 0 && task.TaskID != taskID {
		ok = false
	}
	if ok {
		delete(runningTasks, sheepName)
	}
	runningTasksMu.Unlock()

	if !ok {
		return nil, fmt.Errorf("'%s': %w", sheepName, ErrNoLiveTask)
	}

	// Collect output (before process termination)
	task.outputMu.Lock()
	output := make([]string, len(task.OutputLines))
	copy(output, task.OutputLines)
	stoppedID := task.TaskID
	task.outputMu.Unlock()

	// Cancel context
	if task.Cancel != nil {
		task.Cancel()
	}

	// Force kill process
	// Kill entire process group (parent + children)
	killProcessGroup(task.Cmd)
	killProcessGroup(task.Helper)

	// Restore status
	ctx := context.Background()
	client := db.Client()
	_, _ = client.Sheep.Update().
		Where(sheep.Name(sheepName)).
		SetStatus(sheep.StatusIdle).
		Save(ctx)

	return &StopTaskResult{
		TaskID:      stoppedID,
		OutputLines: output,
	}, nil
}

// Stop requests for tasks whose executeTask goroutine lives in this process.
// The registry above only holds a task while a provider process runs. Between
// runs (checkpoint snapshot, rate-limit backoff) a stop has nothing to cancel,
// so the queue processor watches this channel instead.
var (
	stopRequests   = make(map[int]*stopRequest)
	stopRequestsMu sync.Mutex
)

type stopRequest struct {
	ch     chan struct{}
	closed bool
}

// WatchStop starts tracking stop requests for taskID and returns a channel
// that closes when RequestStop(taskID) is called. Call UnwatchStop when the
// task ends.
func WatchStop(taskID int) <-chan struct{} {
	stopRequestsMu.Lock()
	defer stopRequestsMu.Unlock()
	if r, ok := stopRequests[taskID]; ok {
		return r.ch
	}
	r := &stopRequest{ch: make(chan struct{})}
	stopRequests[taskID] = r
	return r.ch
}

// UnwatchStop removes the stop tracking for taskID.
func UnwatchStop(taskID int) {
	stopRequestsMu.Lock()
	defer stopRequestsMu.Unlock()
	delete(stopRequests, taskID)
}

// RequestStop signals the watcher of taskID. It returns true when a goroutine
// in this process watches the task (its execution is still alive here).
func RequestStop(taskID int) bool {
	stopRequestsMu.Lock()
	defer stopRequestsMu.Unlock()
	r, ok := stopRequests[taskID]
	if !ok {
		return false
	}
	if !r.closed {
		close(r.ch)
		r.closed = true
	}
	return true
}

// WatchedTaskIDs returns the IDs of the tasks whose executeTask goroutine runs
// in this process and has no stop request yet.
func WatchedTaskIDs() []int {
	stopRequestsMu.Lock()
	defer stopRequestsMu.Unlock()
	ids := make([]int, 0, len(stopRequests))
	for id, r := range stopRequests {
		if !r.closed {
			ids = append(ids, id)
		}
	}
	return ids
}

// StopLocalTask stops taskID when its execution lives in this process. It
// kills the provider process when one runs, and signals the executeTask
// goroutine in all cases. It returns false when this process does not run
// the task.
func StopLocalTask(taskID int) bool {
	runningTasksMu.RLock()
	sheepName := ""
	for name, t := range runningTasks {
		if t.TaskID == taskID {
			sheepName = name
			break
		}
	}
	runningTasksMu.RUnlock()

	if sheepName != "" {
		if _, err := StopTaskForID(sheepName, taskID); err == nil {
			return true
		}
	}
	return RequestStop(taskID)
}

// IsStopRequested reports whether RequestStop was called for a watched task.
func IsStopRequested(taskID int) bool {
	stopRequestsMu.Lock()
	defer stopRequestsMu.Unlock()
	r, ok := stopRequests[taskID]
	return ok && r.closed
}

// CancelAllRunningTasks cancels and force-kills the process group of every
// running task, then clears the registry. Used during graceful shutdown so
// child processes — notably long-lived OpenCode runs that survive their
// parent — don't keep running as orphans against the repo. Returns the count
// of tasks that were killed.
func CancelAllRunningTasks() int {
	runningTasksMu.Lock()
	tasks := make([]*RunningTask, 0, len(runningTasks))
	for name, t := range runningTasks {
		tasks = append(tasks, t)
		delete(runningTasks, name)
	}
	runningTasksMu.Unlock()

	for _, t := range tasks {
		if t.Cancel != nil {
			t.Cancel()
		}
		killProcessGroup(t.Cmd)
		killProcessGroup(t.Helper)
	}
	return len(tasks)
}

// IsTaskRunning checks if a task is running for the specified sheep.
func IsTaskRunning(sheepName string) bool {
	runningTasksMu.RLock()
	defer runningTasksMu.RUnlock()
	_, ok := runningTasks[sheepName]
	return ok
}

// ClaimDispatch reserves a sheep for an upcoming task before the execute
// goroutine starts. Concurrent processor ticks / ProcessPendingNow calls can
// otherwise both see the sheep idle and double-dispatch (observed: cascade
// issue execute starting two children ~500ms apart on one sheep).
// Returns false if the sheep is already claimed.
func ClaimDispatch(sheepName string, taskID int) bool {
	runningTasksMu.Lock()
	defer runningTasksMu.Unlock()
	if _, ok := runningTasks[sheepName]; ok {
		return false
	}
	runningTasks[sheepName] = &RunningTask{
		SheepName: sheepName,
		TaskID:    taskID,
	}
	return true
}

// ReleaseDispatch clears a ClaimDispatch reservation when execute fails before
// registerRunningTask replaces the placeholder (or when claim must be rolled back).
// Only removes the entry when it still has the same taskID and no process yet.
func ReleaseDispatch(sheepName string, taskID int) {
	runningTasksMu.Lock()
	defer runningTasksMu.Unlock()
	t, ok := runningTasks[sheepName]
	if !ok {
		return
	}
	if t.TaskID == taskID && t.Cmd == nil && t.Cancel == nil {
		delete(runningTasks, sheepName)
	}
}

// registerRunningTask registers a running task and returns the registered
// entry as an identity token. Pass that token to unregisterRunningTask so a
// late-finishing task can only ever remove its OWN entry — never one that a
// newer task (e.g. after a stop+restart) has since placed under the same name.
func registerRunningTask(sheepName string, cancel context.CancelFunc, cmd *exec.Cmd) *RunningTask {
	runningTasksMu.Lock()
	defer runningTasksMu.Unlock()
	// Preserve TaskID from ClaimDispatch when the processor reserved the sheep
	// before the process handle existed.
	prevID := 0
	if prev, ok := runningTasks[sheepName]; ok {
		prevID = prev.TaskID
	}
	rt := &RunningTask{
		SheepName: sheepName,
		Cancel:    cancel,
		Cmd:       cmd,
		TaskID:    prevID,
	}
	runningTasks[sheepName] = rt
	return rt
}

// SetRunningTaskID sets the task ID for the running task.
func SetRunningTaskID(sheepName string, taskID int) {
	runningTasksMu.RLock()
	task, ok := runningTasks[sheepName]
	runningTasksMu.RUnlock()
	if ok {
		task.TaskID = taskID
	}
}

// maxOutputBuilderBytes is the byte budget for the per-execution output
// builder used in execute* functions. 10 MB is enough to hold the result
// event (always at the tail of stream-json/opencode output) while preventing
// unbounded memory growth from large tool outputs during long-running tasks.
const maxOutputBuilderBytes = 10 * 1024 * 1024 // 10 MB

// maxRunningTaskOutputBytes is the byte budget for the RunningTask output
// buffer (crash-recovery copy). The last ~5 MB of output is more than enough
// to reconstruct what happened before a crash or manual stop.
const maxRunningTaskOutputBytes = 5 * 1024 * 1024 // 5 MB

// LineCoalescer buffers raw streaming chunks and emits complete lines only.
//
// The line contract (task #7209):
//   - A "complete line" ends with '\n'. It is emitted as-is (including the
//     trailing '\n') and becomes one element in the output lines array.
//   - A chunk without a trailing '\n' leaves the line "open": subsequent
//     chunks are appended to the same buffer until a '\n' arrives.
//   - Flush() emits any remaining buffered content as a final (open) line
//     without a trailing '\n'. Callers that receive an open line know the
//     next chunk continues it.
//
// This coalescer is the single source of truth for line boundaries across
// live SSE, persistent DB storage, and MAGI multi-slot streaming. Both
// processor.go (DB + SSE) and server.go (MAGI proposer tokens) use it so
// that "the same raw event sequence produces the same line array" whether
// viewed live or after reload.
type LineCoalescer struct {
	buf strings.Builder
	out func(string) // receives complete lines (with '\n') and flushed open lines
}

// NewLineCoalescer creates a coalescer that calls out for each complete line.
func NewLineCoalescer(out func(string)) *LineCoalescer {
	return &LineCoalescer{out: out}
}

// Append feeds a raw chunk through the coalescer. Complete lines (those
// ending with '\n') are emitted immediately via the out callback. Any
// remaining text after the last '\n' stays buffered for the next call.
func (c *LineCoalescer) Append(text string) {
	if text == "" || c.out == nil {
		return
	}
	for {
		nlIdx := strings.IndexByte(text, '\n')
		if nlIdx < 0 {
			break
		}
		line := text[:nlIdx+1]
		if c.buf.Len() > 0 {
			c.buf.WriteString(line)
			line = c.buf.String()
			c.buf.Reset()
		}
		c.out(line)
		text = text[nlIdx+1:]
	}
	c.buf.WriteString(text)
}

// Flush emits any remaining buffered content as a final open line (without
// a trailing '\n'). After Flush, the coalescer is empty.
func (c *LineCoalescer) Flush() {
	if c.out == nil || c.buf.Len() == 0 {
		return
	}
	c.out(c.buf.String())
	c.buf.Reset()
}

const runningOutputTruncationMarker = "...[output truncated — showing tail only]..."

// runningOutputTrimCount counts how many times AppendOutput trimmed its
// buffer. It exists so tests can assert that trimming happens at intervals,
// not on every appended line.
var runningOutputTrimCount atomic.Int64

// AppendOutput appends output text to the running task's output buffer.
// The buffer is capped at maxRunningTaskOutputBytes: when the limit is
// exceeded, the oldest entries are dropped and a truncation marker is
// inserted once. This prevents unbounded memory growth during long-running
// tasks with large outputs (e.g. ADB logcat, base64 screenshots).
//
// Byte accounting is kept incrementally in RunningTask.outputBytes so each
// append is O(1) instead of a full scan. Trimming targets 80% of the budget
// (with an early keep-window bound to the marker), so the next trim only runs
// after several hundred KB more output instead of on the very next line.
func AppendOutput(sheepName string, text string) {
	runningTasksMu.RLock()
	task, ok := runningTasks[sheepName]
	runningTasksMu.RUnlock()
	if !ok {
		return
	}

	task.outputMu.Lock()
	task.OutputLines = append(task.OutputLines, text)
	task.outputBytes += len(text)

	if task.outputBytes > maxRunningTaskOutputBytes {
		trimRunningOutputLocked(task)
	}
	task.outputMu.Unlock()
}

// trimRunningOutputLocked keeps the newest lines that fit in 80% of the byte
// budget, prefixed by exactly one truncation marker. The ring is walked only
// when trimming, and task.outputBytes is recomputed from that walk.
func trimRunningOutputLocked(task *RunningTask) {
	if len(task.OutputLines) == 0 {
		task.outputBytes = 0
		return
	}

	target := maxRunningTaskOutputBytes * 4 / 5
	lines := task.OutputLines
	hasMarker := lines[0] == runningOutputTruncationMarker

	// Never keep a previous marker inside the tail; it is re-added at the
	// front. Skipping it also means the marker bytes are not double counted.
	limit := 0
	if hasMarker {
		limit = 1
	}

	startIdx := len(lines)
	keptBytes := 0
	for i := len(lines) - 1; i >= limit; i-- {
		// Always keep at least one (possibly oversized) line so the newest
		// output is never dropped entirely.
		if keptBytes > 0 && keptBytes+len(lines[i]) > target {
			break
		}
		keptBytes += len(lines[i])
		startIdx = i
	}

	kept := make([]string, 0, len(lines)-startIdx+1)
	kept = append(kept, runningOutputTruncationMarker)
	kept = append(kept, lines[startIdx:]...)
	task.OutputLines = kept
	task.outputBytes = keptBytes + len(runningOutputTruncationMarker)
	runningOutputTrimCount.Add(1)
}

// GetRunningTaskID returns the task ID of sheepName's running (or claimed)
// task, and whether injection is available for it (InjectCh set). The shepherd
// console (#598) uses it to show Stop/Inject buttons against the right task.
func GetRunningTaskID(sheepName string) (taskID int, injectable bool, ok bool) {
	runningTasksMu.RLock()
	defer runningTasksMu.RUnlock()
	t, ok := runningTasks[sheepName]
	if !ok {
		return 0, false, false
	}
	return t.TaskID, t.InjectCh != nil, true
}

// GetRunningTaskOutput returns the collected output for a running task.
func GetRunningTaskOutput(sheepName string) (int, []string) {
	runningTasksMu.RLock()
	task, ok := runningTasks[sheepName]
	runningTasksMu.RUnlock()
	if !ok {
		return 0, nil
	}
	task.outputMu.Lock()
	defer task.outputMu.Unlock()
	output := make([]string, len(task.OutputLines))
	copy(output, task.OutputLines)
	return task.TaskID, output
}

// MergeRunningOutput returns the in-memory live lines when sheepName is
// running taskID (or TaskID is unset). Otherwise dbOutput is returned
// unchanged. GET /api/tasks/:id used to serve only the DB column, which
// stays empty until CompleteTask (#8165).
func MergeRunningOutput(sheepName string, taskID int, dbOutput []string) []string {
	if sheepName == "" {
		return dbOutput
	}
	id, lines := GetRunningTaskOutput(sheepName)
	if len(lines) == 0 {
		return dbOutput
	}
	if id != 0 && id != taskID {
		return dbOutput
	}
	return lines
}

// InjectPrompt sends a user prompt to a running task. The run appends it as a
// {role: user} message at its next safe point: embedded at the next iteration
// of the agent loop, claude as a further stream-json turn, opencode at the next
// step of the session (opencodeRun.execute). Returns an error if the sheep has
// no running task or the run takes no injection (the other providers, and
// claude without auto_approve).
func InjectPrompt(sheepName string, prompt string) error {
	// Held across the send: closeInjection relies on it.
	runningTasksMu.RLock()
	defer runningTasksMu.RUnlock()
	task, ok := runningTasks[sheepName]

	if !ok {
		return fmt.Errorf("no running task for sheep %s", sheepName)
	}
	if task.InjectCh == nil {
		return fmt.Errorf("prompt injection not supported for this provider")
	}

	select {
	case task.InjectCh <- prompt:
		return nil
	default:
		return fmt.Errorf("inject buffer full, try again later")
	}
}

// openInjection makes the run behind token take injected prompts on ch.
func openInjection(token *RunningTask, ch chan string) {
	runningTasksMu.Lock()
	defer runningTasksMu.Unlock()
	token.InjectCh = ch
}

// closeInjection ends injection into the run behind token, unless a prompt is
// waiting in its channel. InjectPrompt sends under the same lock, so a prompt
// is either read by the run or refused to its sender, never left behind.
func closeInjection(token *RunningTask) bool {
	runningTasksMu.Lock()
	defer runningTasksMu.Unlock()
	if len(token.InjectCh) > 0 {
		return false
	}
	token.InjectCh = nil
	return true
}

// setRunningTaskCmd names the process a stop of token's task kills. An entry
// that a stop already took out of the registry is left alone: the stop reads
// it without the lock.
func setRunningTaskCmd(sheepName string, token *RunningTask, cmd *exec.Cmd) {
	runningTasksMu.Lock()
	defer runningTasksMu.Unlock()
	if runningTasks[sheepName] == token {
		token.Cmd = cmd
	}
}

// setRunningTaskHelper is setRunningTaskCmd for the task's helper process.
func setRunningTaskHelper(sheepName string, token *RunningTask, cmd *exec.Cmd) {
	runningTasksMu.Lock()
	defer runningTasksMu.Unlock()
	if runningTasks[sheepName] == token {
		token.Helper = cmd
	}
}

// unregisterRunningTask removes the running-task entry for sheepName, but only
// if it is still the exact entry identified by token (the value returned from
// registerRunningTask). Returns true when it removed its own entry, false when
// another task had already replaced it — the stop+restart race where Task A
// finishes after Task B has registered. In that case the caller MUST NOT touch
// shared sheep state (status/session), because that state now belongs to Task B.
func unregisterRunningTask(sheepName string, token *RunningTask) bool {
	runningTasksMu.Lock()
	defer runningTasksMu.Unlock()
	if t, ok := runningTasks[sheepName]; ok && t == token {
		delete(runningTasks, sheepName)
		return true
	}
	return false
}

// DefaultInteractiveOptions returns default interactive options. The timeout is
// pulled from config (key: task_timeout) so user-configured limits — including
// "unlimited" — flow through every caller without per-call wiring.
func DefaultInteractiveOptions(onOutput OutputHandler, onInput InputHandler) InteractiveOptions {
	return InteractiveOptions{
		Timeout:       config.GetTaskTimeout(),
		OnOutput:      onOutput,
		OnInput:       onInput,
		ShowRawOutput: false,
	}
}

// selectWorkDir decides which directory ExecuteInteractive runs in (#594).
//
//   - Runs with a project (the queue task's project, or the sheep's own for
//     runs outside the queue; see runProject): the project path, unless
//     opts.WorkDir names another folder — a parallel project's queue run
//     works in the thread's worktree (#18), which the dispatcher passes
//     through opts.WorkDir.
//   - Manager sheep (목자) without a project and with opts.WorkDir set: the
//     working directory the queue dispatcher passed. Shepherd tasks have no
//     project row by design (see the #592 design note: no fake project), so
//     WorkDir carries workspace_path.
//   - Everything else (including the wiki auto-ingest callback in
//     cmd/shepherd/main.go and the YouTrack import, which call
//     ExecuteInteractive(names.ManagerName, ...) WITHOUT opts.WorkDir): keep
//     failing with "no project assigned". That state is pinned by tests. Those
//     two paths have been broken since ~2026-08 (the manager has no project),
//     and fixing them later must NOT route them through WorkDir blindly: a
//     direct manager run would then register itself in the running-task
//     registry under "shepherd" and clobber the live shepherd queue task's
//     entry (StopTask target, double-dispatch defence). When that fix lands,
//     separate the registry key via opts.RegistryName first.
func selectWorkDir(sheepName string, hasProject bool, projectPath string, opts InteractiveOptions) (string, error) {
	if hasProject && opts.WorkDir != "" {
		return opts.WorkDir, nil
	}
	if hasProject {
		return projectPath, nil
	}
	if names.IsManager(sheepName) && opts.WorkDir != "" {
		return opts.WorkDir, nil
	}
	return "", fmt.Errorf("no project assigned to '%s'", sheepName)
}

// runProject returns the project a run works in: the queue task's project
// when the run belongs to a task that has one, otherwise the project of the
// task the sheep is running right now (prompt previews). Nil when there is
// neither, as for shepherd (목자) tasks.
func runProject(sheepName string, taskID int) *ent.Project {
	ctx := context.Background()
	client := db.Client()
	if taskID > 0 {
		if p, err := client.Task.Query().Where(task.ID(taskID)).QueryProject().Only(ctx); err == nil {
			return p
		}
	}
	t, err := client.Task.Query().
		Where(
			task.HasSheepWith(sheep.Name(sheepName)),
			task.StatusEQ(task.StatusRunning),
		).
		WithProject().
		First(ctx)
	if err != nil || t.Edges.Project == nil {
		return nil
	}
	return t.Edges.Project
}

// runThread loads the thread of opts.ThreadID, or nil for runs without one.
func runThread(threadID int) *ent.Thread {
	if threadID <= 0 {
		return nil
	}
	th, err := db.Client().Thread.Get(context.Background(), threadID)
	if err != nil {
		log.Printf("[worker] thread #%d: %v; the run starts a fresh session", threadID, err)
		return nil
	}
	return th
}

// sessionToResume returns the thread's stored provider session when this run
// may resume it, or "" for a fresh session. A run without a thread starts
// fresh, and so does every run when session_reuse is off. FreshSession (#594)
// forces a new session for shepherd review/patrol tasks. The stored session
// must come from the provider this run uses — no provider can resume another
// provider's session — and from the same working directory
// (docs/parallel-worktrees.md A: a thread whose directory changed starts a
// new session).
func sessionToResume(th *ent.Thread, provider sheep.Provider, workDir string, opts InteractiveOptions) string {
	if th == nil || !config.GetBool("session_reuse") || opts.FreshSession {
		return ""
	}
	if th.SessionProvider != string(provider) || th.SessionDir != workDir {
		return ""
	}
	return th.SessionID
}

// saveThreadSession records the session a run ended with on its thread, so
// the thread's next task resumes it, whichever sheep runs it. A session that
// the provider no longer knows is cleared instead, so the next task does not
// retry the same invalid --resume. Nothing is written while another task of
// the thread is running: after a stop+restart that task owns the thread's
// session.
func saveThreadSession(th *ent.Thread, taskID int, provider sheep.Provider, workDir, resumed string, result *ExecuteResult, execErr error) {
	if th == nil {
		return
	}
	ctx := context.Background()
	update := db.Client().Thread.Update().
		Where(
			thread.ID(th.ID),
			thread.Not(thread.HasTasksWith(task.StatusEQ(task.StatusRunning), task.IDNEQ(taskID))),
		)
	switch {
	case execErr != nil && resumed != "" && isStaleSessionError(execErr.Error()):
		// Use Clear (NULL) not Set("") — empty string and NULL diverge for
		// WHERE session_id IS NULL queries (#7646 review).
		update = update.Where(thread.SessionID(resumed)).
			ClearSessionID().
			ClearSessionProvider().
			ClearSessionDir()
	case result != nil && result.SessionID != "":
		update = update.
			SetSessionID(result.SessionID).
			SetSessionProvider(string(provider)).
			SetSessionDir(workDir)
	default:
		return
	}
	if _, err := update.Save(ctx); err != nil {
		log.Printf("[worker] failed to save session of thread #%d: %v", th.ID, err)
	}
}

// ExecuteInteractive runs AI agent (Claude Code or Local LLM) in interactive mode.
// It streams output to the user and handles input when Claude asks questions.
func ExecuteInteractive(sheepName, prompt string, opts InteractiveOptions) (*ExecuteResult, error) {
	bgCtx := context.Background()
	client := db.Client()

	// Look up the sheep
	s, err := client.Sheep.Query().
		Where(sheep.Name(sheepName)).
		Only(bgCtx)
	if err != nil {
		return nil, fmt.Errorf("failed to query sheep: %w", err)
	}

	// Work directory. Queue tasks run in their task's project path. The
	// manager (목자) has no project row by design, so shepherd queue tasks
	// pass the configured workspace_path through opts.WorkDir (#594).
	proj := runProject(sheepName, opts.TaskID)
	projectPath := ""
	if proj != nil {
		projectPath = proj.Path
	}
	workDir, err := selectWorkDir(sheepName, proj != nil, projectPath, opts)
	if err != nil {
		return nil, err
	}
	// Providers and their tools read the run's identity from the environment
	// (#25): the project folder is the original one even when workDir is a
	// worktree.
	opts.ProjectDir = projectPath

	// Change status to working
	_, err = client.Sheep.Update().
		Where(sheep.Name(sheepName)).
		SetStatus(sheep.StatusWorking).
		Save(bgCtx)
	if err != nil {
		return nil, fmt.Errorf("failed to change status: %w", err)
	}

	// Create cancellable context. Unlimited (Timeout <= 0) gets a plain cancel
	// context so StopTask still works, just without a deadline.
	var (
		ctx    context.Context
		cancel context.CancelFunc
	)
	if opts.Timeout > 0 {
		ctx, cancel = context.WithTimeout(bgCtx, opts.Timeout)
	} else {
		ctx, cancel = context.WithCancel(bgCtx)
	}
	defer cancel()
	// NOTE: the running-task entry is registered and unregistered INSIDE each
	// execute* function (it owns the *exec.Cmd), using a self-guarded
	// unregisterRunningTask. We intentionally do NOT unregister here: a blind
	// defer would wipe out a newer task's entry in the stop+restart race.

	var result *ExecuteResult
	var execErr error

	// Effective provider: the sheep's own column unless the task carries an
	// explicit override (#675). Rate-limit handoff follow-ups run on the
	// configured handoff provider while keeping everything else (project,
	// memory, registry key) tied to the same sheep.
	effectiveProvider := s.Provider
	if opts.Provider != "" {
		effectiveProvider = sheep.Provider(opts.Provider)
	}

	// Use different AI based on provider
	if opts.OnOutput != nil {
		emoji := ProviderEmoji(effectiveProvider)
		opts.OnOutput(fmt.Sprintf("%s %s\n", emoji, s.Name))
	}

	th := runThread(opts.ThreadID)
	sessionID := sessionToResume(th, effectiveProvider, workDir, opts)

	switch effectiveProvider {
	case sheep.ProviderOpencode:
		// OpenCode: always start fresh session (local LLMs have small context windows,
		// reusing sessions causes token count to grow unboundedly)
		result, execErr = executeWithOpenCode(ctx, sheepName, workDir, "", prompt, opts, cancel)
	case sheep.ProviderPi:
		// Pi is a Claude-class harness with a large context, so honor session reuse
		// like Claude (subject to the session_reuse config above).
		result, execErr = executeWithPi(ctx, sheepName, workDir, sessionID, prompt, opts, cancel)
	case sheep.ProviderGrok:
		// Grok (grok-4.5) is a Claude-class agent with a large context, so honor
		// session reuse like Claude/Pi (subject to the session_reuse config above).
		result, execErr = executeWithGrok(ctx, sheepName, workDir, sessionID, prompt, opts, cancel)
	case sheep.ProviderCodex:
		result, execErr = executeWithCodex(ctx, sheepName, workDir, sessionID, prompt, opts, cancel)
	case sheep.ProviderAntigravity:
		result, execErr = executeWithAntigravity(ctx, sheepName, workDir, sessionID, prompt, opts, cancel)
	case sheep.ProviderEmbedded:
		// Embedded: in-process agent loop, no subprocess
		result, execErr = executeWithEmbedded(ctx, sheepName, workDir, prompt, opts, cancel)
		// The embedded loop reports API errors / stalls via result.Incomplete with
		// err==nil. Without this, an aborted run (e.g. the model endpoint returns a
		// 400) is silently recorded as a completed task with an empty result. Surface
		// it as a failure so the reason is preserved, mirroring opencode/pi. See #5468.
		if execErr == nil && result != nil && result.Incomplete {
			execErr = fmt.Errorf("incomplete: %s", result.IncompleteReason)
		}
	case sheep.ProviderMagi:
		// Magi: multi-model consensus deliberation, no subprocess
		result, execErr = executeWithMagi(ctx, sheepName, workDir, prompt, opts, cancel)
		// Same incomplete-surfacing rule as embedded (see #5468 note above).
		if execErr == nil && result != nil && result.Incomplete {
			execErr = fmt.Errorf("incomplete: %s", result.IncompleteReason)
		}
	case sheep.ProviderAuto:
		// auto mode: use Claude by default
		result, execErr = executeWithClaude(ctx, sheepName, workDir, sessionID, prompt, opts, cancel)
	default: // claude
		result, execErr = executeWithClaude(ctx, sheepName, workDir, sessionID, prompt, opts, cancel)
	}

	// Restore status — use ID, since the sheep may have been renamed during execution.
	// Skip this when another task is already running for this sheep: that means our
	// run was stopped and a new task took over (stop+restart race). Flipping the
	// sheep back to idle would clobber the live task.
	if !IsTaskRunning(sheepName) {
		if _, err := client.Sheep.UpdateOneID(s.ID).SetStatus(sheep.StatusIdle).Save(bgCtx); err != nil {
			log.Printf("[worker] failed to restore sheep %s status after execute: %v", sheepName, err)
		}
	}
	saveThreadSession(th, opts.TaskID, effectiveProvider, workDir, sessionID, result, execErr)

	// User cancelled
	if ctx.Err() == context.Canceled {
		return nil, fmt.Errorf("task was cancelled")
	}

	if execErr != nil {
		return nil, execErr
	}

	return result, nil
}

// executeWithClaude runs Claude Code.
func executeWithClaude(ctx context.Context, sheepName, projectPath, sessionID, prompt string, opts InteractiveOptions, cancel context.CancelFunc) (*ExecuteResult, error) {
	if config.GetBool("auto_approve") {
		return executeWithStreaming(ctx, sheepName, projectPath, sessionID, prompt, opts, cancel)
	}
	return executeInteractiveWithPty(ctx, sheepName, projectPath, sessionID, prompt, opts, cancel)
}

// executeWithOpenCode runs tasks via OpenCode CLI.
func executeWithOpenCode(ctx context.Context, sheepName, projectPath, sessionID, prompt string, opts InteractiveOptions, cancel context.CancelFunc) (*ExecuteResult, error) {
	// Two-part contract for reasoning:
	//   - server activation → shepherd proxy injects chat_template_kwargs
	//     (model alias selected here routes through it)
	//   - display in stream → opencode `--thinking` flag, which surfaces
	//     reasoning_content blocks in the JSON event stream
	// The flag alone does NOT activate reasoning (verified on opencode 1.3.17)
	// — both pieces are required for the user to see traces.
	run := &opencodeRun{
		ctx:         ctx,
		projectPath: projectPath,
		opts:        opts,
		modelArgs:   opencodeModelArgs(opts.Thinking, opts.Model),
		effortArgs:  opencodeEffortArgs(opts),
		out:         newOpenCodeOutput(opts.OnOutput),
	}

	// Build prompt. Compact (default) targets local LLMs with limited context;
	// when the user disables compaction, mirror Claude's full system prompt so
	// OpenCode gets the same MCP guide, task history, and skill summaries.
	var fullPrompt string
	if config.GetBool("opencode_compact_prompt") {
		fullPrompt = buildPromptCompact(sheepName, prompt, opts.TaskID)
	} else {
		fullPrompt = buildPromptWithContextUsing(sheepName, prompt, "custom_prompt_opencode", opts.TaskID)
	}

	// Register running task. unregister with the returned token so a late finish
	// can only remove our own entry, never a newer task's (stop+restart race).
	rt := registerRunningTask(sheepName, cancel, nil)
	defer unregisterRunningTask(sheepName, rt)

	return run.execute(sheepName, rt, sessionID, fullPrompt)
}

// opencodeRun is what the `opencode run` processes of one task share.
type opencodeRun struct {
	ctx         context.Context
	projectPath string
	opts        InteractiveOptions
	modelArgs   []string
	effortArgs  []string
	out         *opencodeOutput
}

func (r *opencodeRun) command(sessionID, prompt string) *exec.Cmd {
	// Use OpenCode run command — let opencode use its own config for model selection
	args := []string{
		"run",
		"--format", "json",
	}
	args = append(args, r.modelArgs...)
	args = append(args, r.effortArgs...)
	if r.opts.Thinking {
		args = append(args, "--thinking")
	}

	// Resume session
	if sessionID != "" {
		args = append(args, "-s", sessionID)
	}

	// Pass prompt via stdin instead of command-line argument.
	// On Windows, opencode is often a .cmd shim (npm install) — passing long
	// prompts as args causes cmd.exe escaping issues and length limits.
	cmd := exec.CommandContext(r.ctx, config.GetOpenCodeBinary(), args...)
	cmd.Dir = r.projectPath
	cmd.Stdin = strings.NewReader(prompt)
	envutil.SetCleanEnv(cmd)
	// Auto-approve all permissions to prevent interactive prompts that block stdin
	cmd.Env = append(cmd.Env, `OPENCODE_PERMISSION={"*":"allow"}`)
	applyTaskEnv(cmd, r.opts)
	return cmd
}

// result turns how the task's last `opencode run` ended, and what its runs
// printed, into the task's result.
func (r *opencodeRun) result(err error) (*ExecuteResult, error) {
	fullOutput := r.out.raw.String()
	sid := r.out.session()

	if err != nil {
		if r.ctx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("OpenCode execution timeout (%v)", r.opts.Timeout)
		}
		// Check for rate limit
		errStr := strings.ToLower(fullOutput + " " + err.Error())
		if strings.Contains(errStr, "rate limit") ||
			strings.Contains(errStr, "session limit") ||
			strings.Contains(errStr, "429") ||
			strings.Contains(errStr, "too many requests") ||
			strings.Contains(errStr, "limit exceeded") {
			return nil, fmt.Errorf("rate limit: %w", err)
		}
		// Try to parse output even on error
		result := parseOpenCodeOutput(fullOutput)
		if result != nil && result.Result != "" && !result.Incomplete {
			result.SessionID = sid
			return result, nil
		}
		return nil, fmt.Errorf("OpenCode execution failed: %w%s\noutput: %s", err, opencodeModelHint(r.ctx, r.projectPath, r.modelArgs), truncateStr(fullOutput, 500))
	}

	result := parseOpenCodeOutput(fullOutput)
	result.SessionID = sid

	// Local reasoning models sometimes emit the next tool call as plain text in
	// the reasoning/answer channel instead of a structured tool_use, then exit 0.
	// OpenCode reports success, but the agent actually stalled mid-task. Fail the
	// task so it is not silently recorded as completed. See #5468.
	if result.Incomplete {
		return nil, fmt.Errorf("incomplete: %s", result.IncompleteReason)
	}

	// Check for OpenCode error events in output (exit code 0 but error JSON)
	if result.Result == "" {
		if errMsg := extractOpenCodeError(fullOutput); errMsg != "" {
			return nil, fmt.Errorf("OpenCode error: %s%s", errMsg, opencodeModelHint(r.ctx, r.projectPath, r.modelArgs))
		}
		// Model completed with only tool calls and no text response.
		// Treat as success rather than failing the task.
		result.Result = i18n.T().Worker.NoTextResponse
	}

	return result, nil
}

// opencodeOutput collects the JSON events of a task's `opencode run` processes
// and relays their readable form to the task output. It is safe for concurrent
// use: stdout, stderr and the echo of injected prompts come from different
// goroutines.
type opencodeOutput struct {
	// CappedBuffer prevents unbounded memory growth during long-running tasks.
	raw *CappedBuffer

	mu        sync.Mutex
	onOutput  OutputHandler
	sessionID string
	// working is closed at the first event of the run started last, which is
	// when the prompt of that run is in the session.
	working chan struct{}
}

func newOpenCodeOutput(onOutput OutputHandler) *opencodeOutput {
	return &opencodeOutput{
		raw:      NewCappedBuffer(maxOutputBuilderBytes),
		onOutput: onOutput,
	}
}

// start launches one `opencode run` and relays what it prints. The returned
// wait reports how the process ended, once all of its output is relayed.
func (o *opencodeOutput) start(ctx context.Context, cmd *exec.Cmd) (wait func() error, err error) {
	o.mu.Lock()
	o.working = make(chan struct{})
	o.mu.Unlock()

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create stdout pipe: %w", err)
	}

	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create stderr pipe: %w", err)
	}

	setProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("failed to start OpenCode: %w", err)
	}

	var streams sync.WaitGroup
	streams.Add(2)
	go func() {
		defer streams.Done()
		forEachStreamLine(ctx, stdout, o.event)
	}()
	go func() {
		defer streams.Done()
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			if ctx.Err() != nil {
				return
			}
			o.warn(scanner.Text())
		}
	}()

	return func() error {
		streams.Wait()
		return cmd.Wait()
	}, nil
}

func (o *opencodeOutput) event(line string) {
	o.raw.WriteString(line + "\n")
	parsed, sid := parseOpenCodeLine(line)

	o.mu.Lock()
	defer o.mu.Unlock()
	if sid != "" {
		o.sessionID = sid
		select {
		case <-o.working:
		default:
			close(o.working)
		}
	}
	if o.onOutput != nil && parsed != "" {
		o.onOutput(parsed + "\n")
	}
}

func (o *opencodeOutput) warn(line string) {
	if strings.TrimSpace(line) != "" {
		o.emit("⚠️ " + line + "\n")
	}
}

func (o *opencodeOutput) emit(text string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.onOutput != nil {
		o.onOutput(text)
	}
}

func (o *opencodeOutput) session() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.sessionID
}

func (o *opencodeOutput) runWorking() <-chan struct{} {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.working
}

// opencodeModelHint returns " — <hint>" when the model a failed OpenCode run
// used is unknown to OpenCode, else "". modelArgs is the -m pair passed to
// opencode; when it is empty OpenCode fell back to the "model" in its own
// config.json. An unknown model surfaces only as "Unexpected server error",
// so without this hint the real cause is invisible in the task error.
func opencodeModelHint(ctx context.Context, projectPath string, modelArgs []string) string {
	var model string
	if len(modelArgs) == 2 {
		model = modelArgs[1]
	} else {
		model = config.ReadOpenCodeNativeModel()
	}
	if hint := config.DiagnoseOpenCodeModel(ctx, projectPath, model); hint != "" {
		return " — " + hint
	}
	return ""
}

// extractOpenCodeError checks if the output contains an OpenCode error event.
// OpenCode may exit with code 0 even on errors (e.g., connection failures).
func extractOpenCodeError(output string) string {
	for _, line := range strings.Split(output, "\n") {
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var event struct {
			Type  string `json:"type"`
			Error struct {
				Name string `json:"name"`
				Data struct {
					Message string `json:"message"`
				} `json:"data"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			continue
		}
		if event.Type == "error" {
			msg := event.Error.Data.Message
			if msg == "" {
				msg = event.Error.Name
			}
			return msg
		}
	}
	return ""
}

// parseOpenCodeLine parses a single OpenCode JSON output line.
// OpenCode event types: step_start, tool_use, text, reasoning, step_finish, error
func parseOpenCodeLine(line string) (text string, sessionID string) {
	if !strings.HasPrefix(line, "{") {
		return line, ""
	}

	var event struct {
		Type      string `json:"type"`
		SessionID string `json:"sessionID"`
		Part      struct {
			Type  string `json:"type"`
			Text  string `json:"text"`
			Tool  string `json:"tool"`
			State struct {
				Status string `json:"status"`
				Input  struct {
					Command     string `json:"command"`
					Description string `json:"description"`
					FilePath    string `json:"file_path"`
					Pattern     string `json:"pattern"`
				} `json:"input"`
				Output string `json:"output"`
				Title  string `json:"title"`
			} `json:"state"`
		} `json:"part"`
		Error struct {
			Name string `json:"name"`
			Data struct {
				Message string `json:"message"`
			} `json:"data"`
		} `json:"error"`
	}

	if err := json.Unmarshal([]byte(line), &event); err != nil {
		return "", ""
	}

	// Extract session ID
	if event.SessionID != "" {
		sessionID = event.SessionID
	}

	switch event.Type {
	case "text":
		// The model may leak a structured tool call as raw XML/text into the
		// text channel (e.g. Claude-style <tool_calls><invoke>...). Show only
		// clean prose; hide leaked tool-call markup so it never renders
		// verbatim in the SSE stream. It is still tracked for incomplete-run
		// detection by parseOpenCodeOutput.
		if event.Part.Text != "" && !looksLikeLeakedToolCall(event.Part.Text) {
			text = event.Part.Text
		}
	case "reasoning":
		// Surface model reasoning trace prefixed with 💭 so it visually
		// separates from the final answer in the live output stream.
		// Skip reasoning that is itself a leaked tool-call markup — the model
		// "thinks" in XML tool-call syntax; showing it verbatim would render
		// broken tags in the SSE stream.
		if event.Part.Text != "" && !looksLikeLeakedToolCall(event.Part.Text) {
			text = "💭 " + strings.ReplaceAll(strings.TrimSpace(event.Part.Text), "\n", "\n   ")
		}
	case "tool_use":
		toolName := event.Part.Tool
		if toolName != "" {
			toolInfo := fmt.Sprintf("🔧 %s", toolName)
			input := event.Part.State.Input
			if input.Description != "" {
				toolInfo += fmt.Sprintf(" → %s", input.Description)
			} else if input.Command != "" {
				cmd := input.Command
				if len(cmd) > 80 {
					cmd = cmd[:80] + "..."
				}
				toolInfo += fmt.Sprintf(" → %s", cmd)
			} else if input.FilePath != "" {
				toolInfo += fmt.Sprintf(" → %s", input.FilePath)
			} else if input.Pattern != "" {
				toolInfo += fmt.Sprintf(" → %s", input.Pattern)
			} else if event.Part.State.Title != "" {
				toolInfo += fmt.Sprintf(" → %s", event.Part.State.Title)
			}
			// Show truncated output for completed tools
			if event.Part.State.Status == "completed" && event.Part.State.Output != "" {
				output := event.Part.State.Output
				lines := strings.Split(output, "\n")
				if len(lines) > 5 {
					output = strings.Join(lines[:5], "\n") + fmt.Sprintf("\n... (%d more lines)", len(lines)-5)
				} else if len(output) > 500 {
					output = output[:500] + "..."
				}
				toolInfo += "\n   " + strings.ReplaceAll(output, "\n", "\n   ")
			}
			text = toolInfo
		}
	case "error":
		errMsg := event.Error.Data.Message
		if errMsg == "" {
			errMsg = event.Error.Name
		}
		if errMsg != "" {
			text = "❌ " + errMsg
		}
	}

	return text, sessionID
}

// looksLikeLeakedToolCall reports whether s contains tool-call markup that a
// local reasoning model emitted as plain text (in the reasoning or answer
// channel) instead of a structured tool_use. When this is the trailing content
// of a turn with no real tool_use after it, the agent stalled mid-task even
// though OpenCode exited 0. Covers the common open-model tool-call dialects.
func looksLikeLeakedToolCall(s string) bool {
	s = strings.ToLower(s)
	markers := []string{
		"<tool_call>", "</tool_call>",
		"<tools_call>",
		"<function=", "<function_call>",
		"<|tool_call|>", "<|tool▁calls▁begin|>",
		"[tool_call",
		// Claude-style XML tool-call markup that some local models leak into the
		// text channel as a raw string instead of emitting a structured tool_use.
		// See the SSE-render bug where <tool_calls>/<invoke> showed verbatim.
		"<tool_calls>", "</tool_calls>",
		"<invoke", "</invoke>",
		"<parameter", "</parameter>",
		"<invoke name=",
	}
	for _, m := range markers {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// parseOpenCodeOutput parses the complete OpenCode JSON output.
// Prioritizes "text" type events for the final result. Falls back to other
// assistant message types if no text events are found (e.g. tool-call-only sessions).
func parseOpenCodeOutput(output string) *ExecuteResult {
	result := &ExecuteResult{}
	var lastText string
	var lastFallbackText string
	// Incomplete-run detection (see #5468):
	//   pendingLeak  — trailing reasoning/answer text that looks like an
	//                  unexecuted tool call; cleared by a real tool_use or a
	//                  clean text answer that follows it.
	//   lastFinish   — finish reason of the last step_finish event; "length"/
	//                  "max_tokens" means the turn was truncated mid-generation.
	var pendingLeak string
	var lastFinish string

	for _, line := range strings.Split(output, "\n") {
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var msg struct {
			Type      string `json:"type"`
			SessionID string `json:"sessionID"`
			Part      struct {
				Type    string `json:"type"`
				Text    string `json:"text"`
				Content string `json:"content"`
				Reason  string `json:"reason"`
				Tokens  struct {
					Total     int64 `json:"total"`
					Input     int64 `json:"input"`
					Output    int64 `json:"output"`
					Reasoning int64 `json:"reasoning"`
					Cache     struct {
						Write int64 `json:"write"`
						Read  int64 `json:"read"`
					} `json:"cache"`
				} `json:"tokens"`
				Cost float64 `json:"cost"`
			} `json:"part"`
			// Some OpenCode versions use top-level content field
			Content string `json:"content"`
			// Token/cost metadata (step_finish, usage events)
			Usage struct {
				InputTokens      int64 `json:"input_tokens"`
				OutputTokens     int64 `json:"output_tokens"`
				CacheReadTokens  int64 `json:"cache_read_input_tokens"`
				CacheWriteTokens int64 `json:"cache_creation_input_tokens"`
			} `json:"usage"`
			Meta struct {
				InputTokens  int64   `json:"input_tokens"`
				OutputTokens int64   `json:"output_tokens"`
				CacheRead    int64   `json:"cache_read_input_tokens"`
				CacheWrite   int64   `json:"cache_creation_input_tokens"`
				Cost         float64 `json:"cost"`
				CostUSD      float64 `json:"cost_usd"`
				TotalCost    float64 `json:"total_cost"`
			} `json:"meta"`
			CostUSD float64 `json:"cost_usd"`
			// Finish/stop reason of a step (step_finish events). OpenCode/model
			// versions disagree on the exact key, so probe the common spellings.
			FinishReason  string `json:"finishReason"`
			FinishReason2 string `json:"finish_reason"`
			// Raw JSON for fallback parsing
			Raw json.RawMessage
		}
		if json.Unmarshal([]byte(line), &msg) != nil {
			continue
		}
		if msg.SessionID != "" {
			result.SessionID = msg.SessionID
		}
		// Track incomplete-run signals in event order.
		switch msg.Type {
		case "text":
			if msg.Part.Text != "" {
				if looksLikeLeakedToolCall(msg.Part.Text) {
					pendingLeak = msg.Part.Text
				} else {
					// A clean final answer means the model recovered/finished.
					pendingLeak = ""
				}
			}
		case "reasoning":
			if msg.Part.Text != "" && looksLikeLeakedToolCall(msg.Part.Text) {
				pendingLeak = msg.Part.Text
			}
		case "tool_use":
			// A real structured tool call followed — the turn did not stall.
			pendingLeak = ""
		case "step_finish":
			if msg.FinishReason != "" {
				lastFinish = msg.FinishReason
			} else if msg.FinishReason2 != "" {
				lastFinish = msg.FinishReason2
			} else if msg.Part.Reason != "" {
				lastFinish = msg.Part.Reason
			}
		}
		// Primary: text type events are the canonical final result
		if msg.Type == "text" && msg.Part.Text != "" {
			lastText = msg.Part.Text
		}
		// Fallback: capture assistant message content from other event types
		if lastText == "" {
			if msg.Part.Text != "" {
				lastFallbackText = msg.Part.Text
			} else if msg.Part.Content != "" {
				lastFallbackText = msg.Part.Content
			} else if msg.Content != "" && msg.Type != "tool-result" && msg.Type != "tool_result" {
				lastFallbackText = msg.Content
			}
		}
		// Extract token data from usage/meta
		usageTokens := msg.Usage.InputTokens + msg.Usage.CacheReadTokens + msg.Usage.CacheWriteTokens
		if usageTokens > 0 || msg.Usage.OutputTokens > 0 {
			result.PromptTokens = usageTokens
			result.CompletionTokens = msg.Usage.OutputTokens
		}
		metaTokens := msg.Meta.InputTokens + msg.Meta.CacheRead + msg.Meta.CacheWrite
		if metaTokens > 0 || msg.Meta.OutputTokens > 0 {
			result.PromptTokens = metaTokens
			result.CompletionTokens = msg.Meta.OutputTokens
		}
		if msg.Meta.Cost > 0 {
			result.CostUSD = msg.Meta.Cost
		} else if msg.Meta.CostUSD > 0 {
			result.CostUSD = msg.Meta.CostUSD
		} else if msg.Meta.TotalCost > 0 {
			result.CostUSD = msg.Meta.TotalCost
		} else if msg.CostUSD > 0 {
			result.CostUSD = msg.CostUSD
		}
		// Extract token/cost from part.tokens (step_finish events, current opencode format)
		if msg.Part.Tokens.Input > 0 || msg.Part.Tokens.Output > 0 {
			result.PromptTokens = msg.Part.Tokens.Input
			result.CompletionTokens = msg.Part.Tokens.Output
		}
		if msg.Part.Tokens.Cache.Read > 0 {
			result.PromptTokens += msg.Part.Tokens.Cache.Read
		}
		if msg.Part.Tokens.Cache.Write > 0 {
			result.PromptTokens += msg.Part.Tokens.Cache.Write
		}
		if msg.Part.Cost > 0 {
			result.CostUSD = msg.Part.Cost
		}
	}

	if lastText != "" {
		result.Result = lastText
	} else if lastFallbackText != "" {
		result.Result = lastFallbackText
	}

	// Decide whether the run actually completed. A leaked tool call is the
	// strongest signal (the agent meant to keep working). A length-truncated
	// turn with no final answer is the secondary one.
	if pendingLeak != "" {
		result.Incomplete = true
		result.IncompleteReason = "tool call leaked into the reasoning/answer channel without execution (model misformatted its tool call): " +
			truncateStr(strings.TrimSpace(pendingLeak), 200)
	} else if (lastFinish == "length" || lastFinish == "max_tokens") && lastText == "" {
		// Truncated mid-generation and never produced an answer in the canonical
		// text channel (reasoning-only output does not count as a final response).
		result.Incomplete = true
		result.IncompleteReason = "model output was truncated (finish reason: " + lastFinish + ") with no final response"
	}

	return result
}

// IsQuestionError checks if the error is a question stop error
// (Claude used AskUserQuestion and the task was stopped).
func IsQuestionError(err error) bool {
	if err == nil {
		return false
	}
	return strings.HasPrefix(err.Error(), "question: ")
}

// IsCancelledError checks if the error is a user-initiated cancellation.
func IsCancelledError(err error) bool {
	if err == nil {
		return false
	}
	return err.Error() == "task was cancelled"
}

// claudeModelArgs returns ["--model", "<name>"] for the Claude invocation. An
// explicit per-task override (#594, opts.Model — e.g. the shepherd_model set on
// a shepherd task) takes highest priority; otherwise the global model_claude
// config applies; when neither is set, returns nil so the Claude CLI picks its
// own default. Before #594 this ignored per-task models entirely, so shepherd
// tasks could not pin a claude model.
func claudeModelArgs(override string) []string {
	return cliModelArgs("--model", override, "model_claude")
}

// claudeEffortArgs returns ["--effort", "<level>"] for the Claude invocation, or
// nil when this run gets no effort.
func claudeEffortArgs(opts InteractiveOptions) []string {
	model := runModel(opts.Model, "model_claude")
	levels := config.CLIModelEffortLevels("claude", model)
	if effort := effortForRun("claude", model, levels, opts.OnOutput); effort != "" {
		return []string{"--effort", effort}
	}
	return nil
}

// opencodeModelArgs returns ["-m", "<name>"] for the OpenCode invocation.
// An explicit model override takes highest priority. When thinking is requested
// and a thinking-routed model is configured, that wins; otherwise the global
// override (model_opencode) is used. Returns nil when neither is set so
// opencode falls back to its own config default.
func opencodeModelArgs(thinking bool, modelOverride string) []string {
	if m := opencodeRunModel(thinking, modelOverride); m != "" {
		return []string{"-m", m}
	}
	return nil
}

// opencodeRunModel is the model a run passes with -m, or "" when it uses
// OpenCode's own config default. The effort decision needs the same model.
func opencodeRunModel(thinking bool, modelOverride string) string {
	if modelOverride != "" {
		return modelOverride
	}
	if thinking {
		if m := strings.TrimSpace(config.GetString("opencode_thinking_model")); m != "" {
			return m
		}
	}
	return strings.TrimSpace(config.GetString("model_opencode"))
}

// opencodeEffortArgs returns ["--variant", "<name>"] for the OpenCode
// invocation, or nil when this run gets no variant.
func opencodeEffortArgs(opts InteractiveOptions) []string {
	model := opencodeRunModel(opts.Thinking, opts.Model)
	levels := config.OpenCodeEffortLevels(model)
	if effort := effortForRun("opencode", model, levels, opts.OnOutput); effort != "" {
		return []string{"--variant", effort}
	}
	return nil
}

// PreviewSystemPrompt returns the system prompt injection that would be sent
// alongside a task's user prompt for the given sheep. Used by the settings UI
// to let users inspect what's actually being prepended/appended.
// If sheepName is empty, per-sheep context (task history, project skills) is omitted.
//
// Passing the manager name ("shepherd") renders the 목자 prompts: every builder
// inserts the orchestrator block for the manager (#595), so the preview matches
// what a queued shepherd task actually receives — provided the daemon has
// registered the context provider (worker.SetShepherdContextProvider).
func PreviewSystemPrompt(sheepName string) map[string]string {
	var opencode string
	if config.GetBool("opencode_compact_prompt") {
		opencode = buildPromptCompact(sheepName, "<USER_PROMPT>", 0)
	} else {
		opencode = buildPromptWithContextUsing(sheepName, "<USER_PROMPT>", "custom_prompt_opencode", 0)
	}

	// Embedded/MAGI previews use the workspace as the working directory for the
	// manager (what the queue dispatcher passes) and the project path otherwise.
	workdir := ""
	if names.IsManager(sheepName) {
		workdir = strings.TrimSpace(config.GetString("workspace_path"))
	}

	return map[string]string{
		"streaming":   buildSystemContext(sheepName, "", 0),
		"compact":     buildPromptCompact(sheepName, "<USER_PROMPT>", 0),
		"withGuide":   buildPromptWithContext(sheepName, "<USER_PROMPT>", 0),
		"opencode":    opencode,
		"pi":          buildPromptWithContextUsing(sheepName, "<USER_PROMPT>", "custom_prompt_pi", 0),
		"grok":        buildPromptWithContextUsing(sheepName, "<USER_PROMPT>", "custom_prompt_grok", 0),
		"codex":       buildPromptWithContextUsing(sheepName, "<USER_PROMPT>", "custom_prompt_codex", 0),
		"antigravity": buildPromptWithContextUsing(sheepName, "<USER_PROMPT>", "custom_prompt_antigravity", 0),
		"embedded":    BuildSystemPromptForEmbedded(sheepName, workdir, "", 0),
		"magi":        BuildSystemPromptForMagi(sheepName, workdir, "", 0),
	}
}

// buildPromptCompact builds a prompt for OpenCode (local LLMs).
// User prompt comes FIRST to ensure the model focuses on the actual request,
// with MCP tool guide, task history, and project skills appended as context.
// Compact version: shorter MCP guide, same task history depth, skills included.
func buildPromptCompact(sheepName, prompt string, taskID int) string {
	var sb strings.Builder

	// User request first — prevents system instructions from overwhelming the actual request
	sb.WriteString(prompt)

	sb.WriteString("\n\n---\n")

	// Manager (목자) tasks get the orchestrator context block (#595) right
	// after the separator, before the tool guide. Ordinary sheep get "".
	if mgrCtx := shepherdContextFor(sheepName); mgrCtx != "" {
		sb.WriteString(mgrCtx)
		sb.WriteString("\n\n")
	}

	if config.GetBool("include_mcp_guide") {
		sb.WriteString(`[Available Shepherd MCP Tools]
Task management: task_complete (task_id, summary), task_error (task_id, error), get_history (project_name, limit), get_task_detail (task_id), get_status
Skills: skill_load (skill_name) - load full skill content when needed
Wiki: wiki_read_page, wiki_list_pages, wiki_search, wiki_create, wiki_edit (one mode per call: append|section|line|find_replace)
Issues: issue_list, issue_get, issue_upsert, issue_execute (enqueue only; sets status in_progress)
issue_list without project_name lists issues across all projects ([project] prefix per row); issue_get/issue_upsert/issue_execute still require project_name.
Browser automation: browser_session_start (sheep_name), browser_open, browser_click, browser_type, browser_get_text, browser_get_html, browser_screenshot, browser_session_stop
For web tasks, use browser tools instead of WebFetch.

`)
	}

	// Own task id (#722) — task_complete/task_error refuse any other id.
	if sec := currentTaskSection(taskID); sec != "" {
		sb.WriteString(sec)
		sb.WriteString("\n\n")
	}
	if sec := parallelRunSection(taskID); sec != "" {
		sb.WriteString(sec)
		sb.WriteString("\n\n")
	}
	if sec := windowsShellSection(); sec != "" {
		sb.WriteString(sec)
		sb.WriteString("\n\n")
	}

	if config.GetBool("include_task_history") {
		if sheepName != "" {
			if ctx := getRecentTaskContext(sheepName, taskID); ctx != "" {
				sb.WriteString(ctx)
				sb.WriteString("\n")
			}
		}
	}

	if sheepName != "" {
		if skillsText := skillsSummaryFor(sheepName, taskID); skillsText != "" {
			sb.WriteString(skillsText)
			sb.WriteString("\n")
		}
	}

	if sheepName != "" {
		if wikiText := getProjectWikiContext(sheepName, prompt, taskID); wikiText != "" {
			sb.WriteString(wikiText)
			sb.WriteString("\n")
		}
	}

	if memText := buildSheepMemorySection(sheepName); memText != "" {
		sb.WriteString(memText)
		sb.WriteString("\n")
	}

	if config.GetBool("include_mcp_guide") {
		sb.WriteString("If you need details of previous tasks, use get_history then get_task_detail(task_id). task_id may be a number or numeric string; id is also accepted.\nFor full skill content, use skill_load MCP tool.\n")
	}

	if cp := strings.TrimSpace(config.GetString("custom_prompt_opencode")); cp != "" {
		sb.WriteString("\n[User Custom Instructions]\n")
		sb.WriteString(cp)
		sb.WriteString("\n")
	}

	return sb.String()
}

// mcpGuideText is a concise behavioral note for shepherd's MCP tools. The full
// tool list and parameter schemas are already exposed to the agent through MCP
// registration, so re-enumerating every tool (and its parameters) in the system
// prompt is redundant. We keep only the non-obvious usage guidance here.
const mcpGuideText = `[Shepherd MCP — usage notes]
These tools are already registered via MCP; the full list and parameters live in the tool definitions. Only the non-obvious guidance is noted here:
- For web/browser tasks, prefer the browser_* tools over WebFetch. Every browser_* tool requires the sheep_name parameter.
- Typical browser flow: browser_session_start -> browser_open -> browser_get_text / browser_click / browser_type -> browser_session_stop.
- Use get_history (project_name) for a recent-task list, then get_task_detail (task_id) for one task's full prompt/output. task_id is a number or numeric string (e.g. 8201 or "8201"); the id key is also accepted.
- Use skill_load to load a skill's full content when its summary isn't enough.
- Use wiki_read_page / wiki_search / wiki_list_pages to read project wiki knowledge.
- To CREATE/UPDATE wiki pages: wiki_create / wiki_edit (no CLI needed). One mode per wiki_edit call; prefer append.
- Issue management: issue_list / issue_get / issue_upsert / issue_execute. issue_execute enqueues a task and sets status to in_progress.
- issue_list without project_name lists issues across all projects ([project] prefix per row). issue_get / issue_upsert / issue_execute still require project_name, so another project's issues cannot be edited by accident.

`

// buildSystemContext returns the system-level context (orchestrator block,
// MCP guide, task history, skills) separated from the user prompt. Used by
// streaming mode to pass via --append-system-prompt.
func buildSystemContext(sheepName, prompt string, taskID int) string {
	var sb strings.Builder

	// The manager's orchestrator block goes FIRST — it defines the role before
	// any tool guidance (#595). Empty string for ordinary sheep.
	if mgrCtx := shepherdContextFor(sheepName); mgrCtx != "" {
		sb.WriteString(mgrCtx)
		sb.WriteString("\n\n")
	}

	if config.GetBool("include_mcp_guide") {
		sb.WriteString(mcpGuideText)
	}

	// Own task id (#722) — task_complete/task_error refuse any other id.
	if sec := currentTaskSection(taskID); sec != "" {
		sb.WriteString(sec)
		sb.WriteString("\n\n")
	}
	if sec := parallelRunSection(taskID); sec != "" {
		sb.WriteString(sec)
		sb.WriteString("\n\n")
	}
	if sec := windowsShellSection(); sec != "" {
		sb.WriteString(sec)
		sb.WriteString("\n\n")
	}

	if config.GetBool("include_task_history") {
		if sheepName != "" {
			if ctx := getRecentTaskContext(sheepName, taskID); ctx != "" {
				sb.WriteString(ctx)
				sb.WriteString("\n")
			}
		}
	}

	// Inject project skills (summary only - use skill_load MCP tool for full content)
	if sheepName != "" {
		if skillsText := skillsSummaryFor(sheepName, taskID); skillsText != "" {
			sb.WriteString(skillsText)
			sb.WriteString("\n")
		}
	}

	if sheepName != "" {
		if wikiText := getProjectWikiContext(sheepName, prompt, taskID); wikiText != "" {
			sb.WriteString(wikiText)
			sb.WriteString("\n")
		}
	}

	if memText := buildSheepMemorySection(sheepName); memText != "" {
		sb.WriteString(memText)
		sb.WriteString("\n")
	}

	if cp := strings.TrimSpace(config.GetString("custom_prompt_claude")); cp != "" {
		sb.WriteString("\n[User Custom Instructions]\n")
		sb.WriteString(cp)
		sb.WriteString("\n")
	}

	return sb.String()
}

// buildPromptWithContext adds MCP guide and recent task context for a specific sheep.
// Uses the Claude custom-prompt key by default; providers that share this full
// prompt but need their own custom instructions should call
// buildPromptWithContextUsing directly.
func buildPromptWithContext(sheepName, prompt string, taskID int) string {
	return buildPromptWithContextUsing(sheepName, prompt, "custom_prompt_claude", taskID)
}

// buildPromptWithContextUsing is the generalized form that lets the caller pick
// which config key holds the user's [User Custom Instructions] block.
func buildPromptWithContextUsing(sheepName, prompt, customPromptKey string, taskID int) string {
	var sb strings.Builder

	// Manager (목자) orchestrator block first (#595). Empty for ordinary sheep.
	if mgrCtx := shepherdContextFor(sheepName); mgrCtx != "" {
		sb.WriteString(mgrCtx)
		sb.WriteString("\n\n")
	}

	if config.GetBool("include_mcp_guide") {
		sb.WriteString(mcpGuideText)
	}

	// Own task id (#722) — task_complete/task_error refuse any other id.
	if sec := currentTaskSection(taskID); sec != "" {
		sb.WriteString(sec)
		sb.WriteString("\n\n")
	}
	if sec := parallelRunSection(taskID); sec != "" {
		sb.WriteString(sec)
		sb.WriteString("\n\n")
	}
	if sec := windowsShellSection(); sec != "" {
		sb.WriteString(sec)
		sb.WriteString("\n\n")
	}

	// Add recent task context
	if config.GetBool("include_task_history") {
		if sheepName != "" {
			if ctx := getRecentTaskContext(sheepName, taskID); ctx != "" {
				sb.WriteString(ctx)
				sb.WriteString("\n")
			}
		}
	}

	// Inject project skills (summary only - use skill_load MCP tool for full content)
	if sheepName != "" {
		if skillsText := skillsSummaryFor(sheepName, taskID); skillsText != "" {
			sb.WriteString(skillsText)
			sb.WriteString("\n")
		}
	}

	if sheepName != "" {
		if wikiText := getProjectWikiContext(sheepName, prompt, taskID); wikiText != "" {
			sb.WriteString(wikiText)
			sb.WriteString("\n")
		}
	}

	if memText := buildSheepMemorySection(sheepName); memText != "" {
		sb.WriteString(memText)
		sb.WriteString("\n")
	}

	if config.GetBool("include_mcp_guide") {
		sb.WriteString(`[Task Detail Lookup]
If you need details of previous tasks, use shepherd MCP tools:
- get_history: Query project task history (project_name required, limit optional)
- get_task_detail: Full detail for one task (task_id required — number or numeric string such as 8201 / "8201" / "#8201"; id is also accepted)
Only query when needed. If the summary above is sufficient, start working immediately.

`)
	}

	if cp := strings.TrimSpace(config.GetString(customPromptKey)); cp != "" {
		sb.WriteString("[User Custom Instructions]\n")
		sb.WriteString(cp)
		sb.WriteString("\n\n")
	}

	sb.WriteString("[User Request]\n")
	sb.WriteString(prompt)
	return sb.String()
}

// getRecentTaskContext returns the recent task history of the run's project
// as context string.
func getRecentTaskContext(sheepName string, taskID int) string {
	ctx := context.Background()
	client := db.Client()

	// Query last 3 completed/failed tasks for the project
	var tasks []*ent.Task
	if proj := runProject(sheepName, taskID); proj != nil {
		tasks, _ = client.Task.Query().
			Where(
				task.HasProjectWith(entProject.ID(proj.ID)),
				task.StatusIn(task.StatusCompleted, task.StatusFailed),
			).
			Order(ent.Desc(task.FieldCompletedAt)).
			Limit(3).
			All(ctx)
	}

	if len(tasks) == 0 {
		return ""
	}

	var sb strings.Builder
	sb.WriteString("[Recent Task History - For previous context reference]\n")
	for i := len(tasks) - 1; i >= 0; i-- {
		t := tasks[i]
		status := "completed"
		if t.Status == task.StatusFailed {
			status = "failed"
		}
		sb.WriteString(fmt.Sprintf("- #%d [%s] %s\n", t.ID, status, truncateStr(t.Prompt, 80)))
		if t.Summary != "" {
			sb.WriteString(fmt.Sprintf("  Result: %s\n", truncateStr(t.Summary, 200)))
		}
		if t.Error != "" {
			sb.WriteString(fmt.Sprintf("  Error: %s\n", truncateStr(t.Error, 200)))
		}
	}
	return sb.String()
}

// buildSheepMemorySection returns the per-sheep personal memory block:
// rendered guidance prompt (sheep_memory_prompt with {{.MemoryDir}} substituted)
// followed by the current MEMORY.md index, if any.
//
// When sheepName is empty (PreviewSystemPrompt with no sheep selected), a
// <SHEEP_MEMORY_DIR> placeholder is shown so users can still preview how the
// section will appear. Returns "" when the feature is disabled.
func buildSheepMemorySection(sheepName string) string {
	if !config.GetBool("include_sheep_memory") {
		return ""
	}

	tmpl := strings.TrimSpace(config.GetString("sheep_memory_prompt"))
	if tmpl == "" {
		return ""
	}

	var memoryDir, indexContent string
	if sheepName == "" {
		memoryDir = "<SHEEP_MEMORY_DIR>"
		indexContent = "_(양 미지정 — 미리보기에서는 인덱스가 표시되지 않습니다)_"
	} else {
		dir, err := config.EnsureSheepMemoryDir(sheepName)
		if err != nil {
			return ""
		}
		memoryDir = dir
		if b, err := os.ReadFile(filepath.Join(dir, "MEMORY.md")); err == nil {
			indexContent = strings.TrimSpace(string(b))
		}
		if indexContent == "" {
			indexContent = "_(빈 인덱스 — 아직 기록된 기억이 없습니다.)_"
		}
	}

	rendered := strings.ReplaceAll(tmpl, "{{.MemoryDir}}", memoryDir)

	var sb strings.Builder
	sb.WriteString(rendered)
	if !strings.HasSuffix(rendered, "\n") {
		sb.WriteString("\n")
	}
	sb.WriteString("\n## 현재 MEMORY.md\n")
	sb.WriteString(indexContent)
	sb.WriteString("\n")
	return sb.String()
}

// getProjectSkillsSummary returns a compact skill list (name + description
// only) of the run's project. Full content can be retrieved via MCP skill_load
// tool if needed.
func getProjectSkillsSummary(sheepName string, taskID int) string {
	proj := runProject(sheepName, taskID)
	if proj == nil {
		return ""
	}
	skills, err := skill.GetEnabledSkillsForProject(proj.Name)
	if err != nil || len(skills) == 0 {
		return ""
	}

	var sb strings.Builder
	sb.WriteString("[Project Skills - use skill_load MCP tool for full content]\n")
	for _, sk := range skills {
		desc := sk.Description
		if desc == "" {
			desc = truncateStr(sk.Content, 60)
		}
		sb.WriteString(fmt.Sprintf("- %s: %s\n", sk.Name, desc))
	}
	return sb.String()
}

// truncateStr truncates a string to maxLen runes.
func truncateStr(s string, maxLen int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if utf8.RuneCountInString(s) <= maxLen {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxLen]) + "..."
}

// commonStopwords is a small set of English stop words to filter out during
// keyword extraction for wiki page relevance matching.
var commonStopwords = map[string]struct{}{
	"a": {}, "an": {}, "the": {}, "and": {}, "or": {}, "but": {}, "in": {},
	"on": {}, "at": {}, "to": {}, "for": {}, "of": {}, "with": {}, "by": {},
	"is": {}, "are": {}, "was": {}, "be": {}, "it": {}, "its": {}, "this": {},
	"that": {}, "these": {}, "those": {}, "not": {}, "no": {}, "do": {},
	"does": {}, "did": {}, "have": {}, "has": {}, "had": {}, "will": {},
	"would": {}, "could": {}, "should": {}, "may": {}, "might": {}, "shall": {},
	"can": {}, "from": {}, "as": {}, "into": {}, "how": {}, "what": {},
	"when": {}, "where": {}, "which": {}, "who": {}, "why": {}, "all": {},
	"each": {}, "every": {}, "both": {}, "few": {}, "more": {}, "most": {},
	"other": {}, "some": {}, "such": {}, "than": {}, "too": {}, "very": {},
	"just": {}, "about": {}, "also": {}, "been": {}, "being": {}, "get": {},
	"make": {}, "like": {}, "see": {}, "use": {}, "used": {}, "using": {},
}

// extractKeywords extracts significant keywords from a prompt string.
// Words are split by whitespace/punctuation, lowercased, stop-words removed,
// and only words of length >= 2 are kept.
func extractKeywords(prompt string) []string {
	lower := strings.ToLower(prompt)
	re := regexp.MustCompile(`[a-zㄱ-ㅎ가-힣]+`)
	words := re.FindAllString(lower, -1)

	var keywords []string
	seen := make(map[string]struct{})
	for _, w := range words {
		if len(w) < 2 {
			continue
		}
		if _, stop := commonStopwords[w]; stop {
			continue
		}
		if _, dup := seen[w]; dup {
			continue
		}
		seen[w] = struct{}{}
		keywords = append(keywords, w)
	}
	return keywords
}

// wikiPageScore scores a wiki page against a set of keywords.
// Matching checks slug, title, tags, and content fields.
func wikiPageScore(page *ent.WikiPage, keywords []string) int {
	score := 0
	search := strings.ToLower(page.Content)

	for _, kw := range keywords {
		if strings.Contains(strings.ToLower(page.Slug), kw) {
			score += 5
		}
		if strings.Contains(strings.ToLower(page.Title), kw) {
			score += 4
		}
		for _, tag := range page.Tags {
			if strings.Contains(strings.ToLower(tag), kw) {
				score += 3
			}
		}
		if strings.Contains(search, kw) {
			score += 1
		}
	}
	return score
}

// getProjectWikiContext returns a formatted wiki context block for the run's
// project. It always includes the page index and a read+write guide (both via
// MCP: wiki_read_page / wiki_create / wiki_edit), and inlines up to N relevant
// pages selected by keyword matching against the prompt.
func getProjectWikiContext(sheepName, prompt string, taskID int) string {
	if sheepName == "" {
		return ""
	}
	if !config.GetBool("wiki_enabled") {
		return ""
	}

	proj := runProject(sheepName, taskID)
	if proj == nil {
		return ""
	}

	projectName := proj.Name
	pages, err := wiki.ListPages(projectName)
	if err != nil || len(pages) == 0 {
		return ""
	}

	// Score pages against the prompt to surface the most relevant ones inline.
	// Even when nothing matches (empty keywords / no hits) we still emit the page
	// index and the read+write guide below, so the agent always knows the wiki
	// exists and how to record knowledge to it.
	keywords := extractKeywords(prompt)

	type scoredPage struct {
		page  *ent.WikiPage
		score int
	}

	var scored []scoredPage
	for _, p := range pages {
		sc := wikiPageScore(p, keywords)
		if sc > 0 {
			scored = append(scored, scoredPage{page: p, score: sc})
		}
	}

	sort.Slice(scored, func(i, j int) bool {
		return scored[i].score > scored[j].score
	})

	limit := config.GetInt("wiki_max_context_pages")
	if limit <= 0 {
		limit = 2
	}
	if len(scored) < limit {
		limit = len(scored)
	}

	maxChars := config.GetInt("wiki_max_page_content_chars")
	if maxChars <= 0 {
		maxChars = 2000
	}

	var sb strings.Builder
	sb.WriteString("[Project Wiki - Reference knowledge for this project]\n")

	allSlugs := make([]string, len(pages))
	for i, p := range pages {
		allSlugs[i] = p.Slug
	}
	sb.WriteString(fmt.Sprintf(" Pages: %s\n\n", strings.Join(allSlugs, ", ")))

	for i := 0; i < limit; i++ {
		p := scored[i].page
		sb.WriteString(fmt.Sprintf("## %s\n", p.Slug))
		content := strings.ReplaceAll(p.Content, "\r\n", "\n")
		runeCount := utf8.RuneCountInString(content)
		if runeCount > maxChars {
			runes := []rune(content)
			content = string(runes[:maxChars]) + "..."
		}
		sb.WriteString(content)
		sb.WriteString("\n\n")
	}

	// Read and write are both via MCP (wiki_create / wiki_edit); no CLI needed.
	sb.WriteString("To READ wiki pages: MCP tools wiki_read_page (project_name, slug), wiki_search (project_name, query), wiki_list_pages (project_name).\n")
	sb.WriteString("To CREATE/UPDATE wiki pages: use the MCP tools (no need for the shepherd CLI):\n")
	sb.WriteString(fmt.Sprintf("- Create a page:      wiki_create (project_name=%q, slug, title, content, [category], [tags])\n", projectName))
	sb.WriteString(fmt.Sprintf("- Append to a page:   wiki_edit (project_name=%q, slug, mode=\"append\", text)\n", projectName))
	sb.WriteString(fmt.Sprintf("- Replace a section:  wiki_edit (project_name=%q, slug, mode=\"section\", section=\"<heading text>\", line_text) — replaces the section body in place; empty line_text clears it\n", projectName))
	sb.WriteString(fmt.Sprintf("- Find & replace:     wiki_edit (project_name=%q, slug, mode=\"find_replace\", find, replace) — find is a whole-page regex (multiline OK); empty replace deletes the match\n", projectName))
	sb.WriteString("Use one edit mode per wiki_edit call. Prefer append over bulk overwrite.\n")
	sb.WriteString("When you learn something durable about this project (architecture decisions, gotchas, fixes, setup steps), record it in the wiki with these tools so future tasks benefit.\n")
	sb.WriteString("Issue management: issue_list / issue_get / issue_upsert / issue_execute MCP tools. issue_execute enqueues a task (not immediate) and sets issue status to in_progress.\n")
	return sb.String()
}

// currentTaskSection states the run's own queue task id (#722). task_complete
// and task_error refuse any other id, so the sheep must not guess it from
// get_status or get_history: a guessed id once overwrote another project's
// finished task. taskID <= 0 (previews, runs outside the queue) returns "".
func currentTaskSection(taskID int) string {
	if taskID <= 0 {
		return ""
	}
	return fmt.Sprintf("[Current Task]\nCurrent task id: #%d. task_complete/task_error의 task_id에는 이 값만 쓰십시오. "+
		"get_status나 get_history로 작업 ID를 찾지 마십시오. 다른 작업의 ID는 거부됩니다.", taskID)
}

// parallelRunSection tells agents of a parallel project (#25) that other tasks
// may run in the same project at the same time, that ports and database names
// must avoid collisions via SHEPHERD_SLOT, and that the run folder is a
// worktree copy of the project. Projects running one task at a time get "" —
// their prompt stays as it was. taskID <= 0 (previews) returns "".
func parallelRunSection(taskID int) string {
	if taskID <= 0 {
		return ""
	}
	p, err := db.Client().Task.Query().
		Where(task.ID(taskID)).
		QueryProject().
		Only(context.Background())
	if err != nil || p.Parallelism < 2 {
		return ""
	}
	return "[Parallel Work Notice]\n" +
		"같은 프로젝트에서 다른 작업이 동시에 실행 중일 수 있습니다. 포트나 시험용 DB 이름, 임시 파일 경로를 정할 때 " +
		"환경 변수 SHEPHERD_SLOT을 더해 사용하십시오 (예: PORT=$((3000 + SHEPHERD_SLOT))). " +
		"지금 작업 폴더는 프로젝트 폴더의 worktree 복사본입니다. 저장소 묶음 프로젝트에서는 저장소마다의 worktree가 " +
		"프로젝트 폴더와 같은 상대 배치로 들어 있고, 저장소 밖 파일은 준비 단계로 넣지 않으면 없습니다."
}

// hostIsWindows is a variable so tests can render the Windows prompt.
var hostIsWindows = runtime.GOOS == "windows"

// windowsShellSection tells agents on Windows how to discard output. Most agent
// CLIs run Git Bash there. It has no nul device, so `2>nul` makes a file called
// nul that git cannot add. It also turns a /dev/null argument into nul, and a
// Node program then writes that file. Other hosts get "".
func windowsShellSection() string {
	if !hostIsWindows {
		return ""
	}
	return "[Windows Shell Notice]\n" +
		"Git Bash에서 출력을 버릴 때는 `/dev/null`을 사용하십시오 (예: `명령 2>/dev/null`). " +
		"cmd 문법인 `>nul`이나 `2>nul`은 사용하지 마십시오. " +
		"Git Bash는 `nul`이라는 실제 파일을 만들고, git은 그 파일을 추가하지 못합니다. " +
		"Node 도구의 출력 파일로 `/dev/null`을 지정해도 같은 파일이 생깁니다 (예: `terser -o /dev/null`). " +
		"PowerShell에서는 `$null`을 사용하십시오."
}

// applyTaskEnv appends the SHEPHERD_* identity variables (#597, #25) to a
// provider child's environment. The `shepherd mcp` stdio child inherits them
// and tags daemon-proxied tool calls with caller_task_id, which lets the
// daemon recognize calls made from a shepherd (목자) task and auto-mark issues
// as watched. The slot lets concurrent tasks of one project pick distinct
// ports and database names. Call after envutil.SetCleanEnv so the values
// survive the env reset.
func applyTaskEnv(cmd *exec.Cmd, opts InteractiveOptions) {
	if cmd == nil {
		return
	}
	for _, pair := range TaskEnvPairs(opts) {
		cmd.Env = append(cmd.Env, pair[0]+"="+pair[1])
	}
}

// TaskEnvPairs is the single source of the SHEPHERD_* identity variables a run
// exposes (#25). applyTaskEnv appends them to child environments; the embedded
// executor copies them into ExecuteOptions.TaskEnv for the shell tool.
func TaskEnvPairs(opts InteractiveOptions) [][2]string {
	return envutil.ShepherdTaskEnv(opts.TaskID, opts.Slot, opts.ThreadID, opts.ProjectDir, opts.Worktree)
}

// TaskEnvMap is TaskEnvPairs as a map, for callers that carry the variables
// in a map (embedded ExecuteOptions.TaskEnv, MCP config env blocks).
func TaskEnvMap(opts InteractiveOptions) map[string]string {
	m := map[string]string{}
	for _, pair := range TaskEnvPairs(opts) {
		m[pair[0]] = pair[1]
	}
	return m
}

// GetMCPConfigJSON returns the MCP config JSON merging user's settings with
// shepherd. The run's identity (#597, #25) is placed into the shepherd server
// entry's "env" so the `shepherd mcp` stdio child receives the SHEPHERD_*
// variables: SHEPHERD_TASK_ID tags daemon-proxied tool calls with
// caller_task_id (manager-call identification for auto-watch), and the rest
// identify the run to whatever the MCP tools spawn. Runs outside the queue
// (taskID 0) get no env block.
func GetMCPConfigJSON(opts InteractiveOptions) string {
	shepherdEntry := map[string]interface{}{
		"command": "shepherd",
		"args":    []string{"mcp"},
	}
	if opts.TaskID > 0 {
		shepherdEntry["env"] = TaskEnvMap(opts)
	}

	fallback := func() string {
		b, err := json.Marshal(map[string]interface{}{
			"mcpServers": map[string]interface{}{"shepherd": shepherdEntry},
		})
		if err != nil {
			return `{"mcpServers":{"shepherd":{"command":"shepherd","args":["mcp"]}}}`
		}
		return string(b)
	}

	// Read user's ~/.claude/settings.json
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return fallback()
	}

	settingsPath := homeDir + "/.claude/settings.json"
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		return fallback()
	}

	// Parse existing settings
	var settings map[string]interface{}
	if err := json.Unmarshal(data, &settings); err != nil {
		return fallback()
	}

	// Create mcpServers if not present
	mcpServers, ok := settings["mcpServers"].(map[string]interface{})
	if !ok {
		mcpServers = make(map[string]interface{})
	}

	// Add shepherd MCP (with the caller task env when known)
	mcpServers["shepherd"] = shepherdEntry

	// Generate result
	result := map[string]interface{}{
		"mcpServers": mcpServers,
	}

	jsonBytes, err := json.Marshal(result)
	if err != nil {
		return fallback()
	}

	return string(jsonBytes)
}

// executeWithStreaming runs Claude Code with streaming output (no PTY).
// This is used when auto_approve is enabled - no interactive prompts.
//
// stream-json input mode: claude is launched with --input-format stream-json so
// stdin stays open and additional user messages can be injected mid-run via
// RunningTask.InjectCh (same pattern as the embedded provider). The first user
// message is written right after Start; subsequent ones arrive from injectCh.
// Because claude keeps reading stdin after emitting its first "result" event,
// we close stdin on that event so the process exits cleanly instead of idling
// forever waiting for the next message.
func executeWithStreaming(ctx context.Context, sheepName, projectPath, sessionID, prompt string, opts InteractiveOptions, cancel context.CancelFunc) (*ExecuteResult, error) {
	args := []string{
		"--print",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--dangerously-skip-permissions",
		"--mcp-config", GetMCPConfigJSON(opts),
	}
	args = append(args, claudeModelArgs(opts.Model)...)
	args = append(args, claudeEffortArgs(opts)...)

	// Separate system context from user prompt to prevent
	// system instructions from overwhelming the user's actual request.
	if sysCtx := buildSystemContext(sheepName, prompt, opts.TaskID); sysCtx != "" {
		args = append(args, "--append-system-prompt", sysCtx)
	}

	// Resume session (with specific session ID)
	if sessionID != "" {
		args = append(args, "--resume", sessionID)
	}

	cmd := exec.CommandContext(ctx, config.GetClaudeBinary(), args...)
	cmd.Dir = projectPath
	envutil.SetCleanEnv(cmd)
	applyTaskEnv(cmd, opts)

	// stdin pipe — stream-json input keeps stdin open so inject messages can
	// be appended as additional user turns while the run is in progress.
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create stdin pipe: %w", err)
	}

	// Register running task. unregister with the returned token so a late finish
	// can only remove our own entry, never a newer task's (stop+restart race).
	rt := registerRunningTask(sheepName, cancel, cmd)
	// InjectCh enables mid-run prompt injection (InjectPrompt). Same buffer
	// size as the embedded provider. The dispatch goroutine below drains it.
	injectCh := make(chan string, 16)
	rt.InjectCh = injectCh
	defer func() {
		close(injectCh)
		_ = stdinPipe.Close()
		unregisterRunningTask(sheepName, rt)
	}()

	// stdout pipe
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create stdout pipe: %w", err)
	}

	// stderr pipe
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create stderr pipe: %w", err)
	}

	setProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("failed to start Claude Code: %w", err)
	}

	// Send the initial user prompt as a stream-json line. With --input-format
	// stream-json the prompt is NOT passed via stdin as plain text — it must be
	// a JSON envelope: {"type":"user","message":{"role":"user","content":"..."}}.
	// A CLI that exits before reading it closes the pipe and the write fails;
	// the stdout reader and exit status still hold the verdict, so don't drop
	// the output over it.
	_, _ = stdinPipe.Write([]byte(streamJSONUserMessage(prompt)))

	// Dispatch injected prompts to claude's stdin. Each injection becomes a new
	// user turn in the same session. The goroutine exits when injectCh is
	// closed (defer above) or ctx is cancelled; a failed write means stdin was
	// already closed (claude finished), so we just stop.
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case inj, ok := <-injectCh:
				if !ok {
					return
				}
				if _, err := stdinPipe.Write([]byte(streamJSONUserMessage(inj))); err != nil {
					return
				}
			}
		}
	}()

	// Stream output — use CappedBuffer to prevent unbounded memory growth
	// during long-running tasks with large outputs (e.g. ADB logcat, base64
	// screenshots). The result event is always at the tail of stream-json
	// output, so retaining the tail is safe for result parsing.
	outputBuilder := NewCappedBuffer(maxOutputBuilderBytes)
	var mu sync.Mutex

	// Channel to detect AskUserQuestion (stop task when Claude asks a question)
	questionCh := make(chan string, 1)
	// resultReceived signals the first "result" event — the terminal event of
	// the current turn. Closing stdin at that point makes claude exit cleanly.
	// Injections sent before this point are honored as additional turns; ones
	// arriving after the result are dropped (same semantics as the embedded
	// provider, which stops polling InjectCh once the run completes).
	resultReceived := make(chan struct{}, 1)

	// Read stdout. forEachStreamLine survives 1MB+ image tool results that
	// used to stop a bufio.Scanner before the result event arrived.
	stdoutDone := make(chan struct{})
	go func() {
		defer close(stdoutDone)
		forEachStreamLine(ctx, stdout, func(line string) {
			mu.Lock()
			outputBuilder.WriteString(line + "\n")
			mu.Unlock()

			// Detect the result event for the current turn so the main loop
			// can close stdin and let claude exit.
			if isStreamResultEvent(line) {
				select {
				case resultReceived <- struct{}{}:
				default:
				}
			}

			// Detect AskUserQuestion — signal to stop the task
			if q := extractAskUserQuestion(line); q != "" {
				select {
				case questionCh <- q:
				default:
				}
			}

			// Try to parse stream-json
			parsed := parseStreamLine(line)
			if opts.OnOutput != nil {
				if parsed != "" {
					opts.OnOutput(parsed)
				} else if opts.ShowRawOutput && strings.TrimSpace(line) != "" {
					// Raw output on parse failure (for debugging)
					opts.OnOutput("[raw] " + line)
				}
			}
		})
	}()

	// Read stderr (error messages)
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			if ctx.Err() != nil {
				return
			}
			line := scanner.Text()
			if opts.OnOutput != nil && strings.TrimSpace(line) != "" {
				opts.OnOutput("⚠️ " + line + "\n")
			}
		}
	}()

	// Wait for both pipes to reach EOF before cmd.Wait. Wait closes the
	// StdoutPipe read end as soon as the process exits, so calling it while the
	// stdout reader is still draining discards buffered stream-json lines — a
	// CLI that prints its result and exits immediately failed intermittently
	// with "Claude Code returned empty output".
	readersDone := make(chan struct{})
	go func() {
		<-stdoutDone
		<-stderrDone
		close(readersDone)
	}()

	// Wait for completion or AskUserQuestion
	select {
	case <-readersDone:
		// Normal completion — continue with existing error handling below
	case q := <-questionCh:
		// Claude asked a question — stop the task
		if opts.OnOutput != nil {
			opts.OnOutput("⏸ Task stopped — question detected\n")
		}
		cancel()
		killProcessGroup(cmd)
		<-readersDone // Drain both pipes before Wait
		_ = cmd.Wait()
		return nil, fmt.Errorf("question: %s", q)
	case <-resultReceived:
		// The current turn produced its final "result" event. Close stdin so
		// claude sees EOF and exits instead of idling for the next message.
		// Injections queued during the run have already been dispatched; ones
		// still pending are treated as no-ops (the run is effectively done).
		_ = stdinPipe.Close()
		<-readersDone
	}
	err = cmd.Wait()

	mu.Lock()
	fullOutput := outputBuilder.String()
	mu.Unlock()

	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("execution timeout (%v)", opts.Timeout)
		}
		// The result event carries claude's own verdict. A rejected --model id
		// exits 1 and puts the CLI's error sentence in "result", so a non-empty
		// Result must not be treated as a usable answer. Prefer the structured
		// classification (api_error_status) over grepping output text.
		result := parseStreamOutput(fullOutput)
		if result != nil && result.Incomplete {
			return nil, fmt.Errorf("%s", classifyClaudeFailure(result, fullOutput+" "+err.Error()))
		}
		// No structured verdict: fall back to scanning the raw text.
		if claudeSuggestsRateLimit(fullOutput + " " + err.Error()) {
			return nil, fmt.Errorf("rate limit: %w", err)
		}
		if result != nil && result.Result != "" {
			// Got valid result despite exit code, return it
			return result, nil
		}
		return nil, fmt.Errorf("Claude Code execution failed: %w\noutput: %s", err, truncateStr(fullOutput, 500))
	}

	// Parse result
	result := parseStreamOutput(fullOutput)

	// Claude exits 0 even when the turn itself was an API error (a rejected
	// model id, a quota stop). Surface that as a failure so the task is recorded
	// as failed instead of completed with the CLI's error sentence as its
	// summary.
	if result != nil && result.Incomplete {
		return nil, fmt.Errorf("%s", classifyClaudeFailure(result, fullOutput))
	}

	// Validate result is not empty
	if result == nil || result.Result == "" {
		// Check if output contains rate limit indicators
		if claudeSuggestsRateLimit(fullOutput) {
			return nil, fmt.Errorf("rate limit: claude CLI hit rate limit")
		}
		if strings.TrimSpace(fullOutput) == "" {
			return nil, fmt.Errorf("Claude Code returned empty output")
		}
	}

	return result, nil
}

// classifyClaudeFailure builds the error a Claude run returns when its terminal
// result event reported a failed turn. The wording matters: the queue matches on
// "rate limit" to trigger provider handoff (#675), so a 429 must keep that
// prefix, while every other API error (a rejected model id is the common one)
// must say what actually went wrong.
//
// The structured status decides whenever the CLI reported one. Raw output is only
// scanned when it did not, because a stream-json dump can contain "429" anywhere
// (a session id, a token count) and a model-id mistake must not be mistaken for
// a quota stop and retried or handed off.
func classifyClaudeFailure(result *ExecuteResult, rawOutput string) string {
	if result.APIErrorStatus != 0 {
		if result.APIErrorStatus == 429 {
			return "rate limit: " + result.IncompleteReason
		}
		return "claude reported an error: " + result.IncompleteReason
	}
	if claudeSuggestsRateLimit(rawOutput) || strings.Contains(strings.ToLower(result.IncompleteReason), "rate limit") {
		return "rate limit: " + result.IncompleteReason
	}
	return "claude reported an error: " + result.IncompleteReason
}

// parseStreamLine parses a single line of stream-json output for real-time display.
//
// Discrete events (assistant text/tool_use, tool results, result, system init)
// must return text terminated with '\n'. The processor's LineCoalescer treats a
// chunk without a trailing newline as an "open" line and concatenates the next
// chunk onto it. Without the terminator, each event glued onto the previous one
// ("🚀 Claude session starting...🔧 Bash", "🔧 Bash → ls   out.txt"), so the
// interim narration between tool calls vanished from Live Output (task #11771).
//
// Token deltas (content_block_delta) are deliberately returned without a
// newline: they are fragments of one line and must keep accumulating.
func parseStreamLine(line string) string {
	if !strings.HasPrefix(line, "{") {
		return line + "\n"
	}

	var msg struct {
		Type    string `json:"type"`
		Subtype string `json:"subtype"`
		Message struct {
			Content []struct {
				Type    string `json:"type"`
				Text    string `json:"text"`
				Name    string `json:"name"`    // tool name
				Input   any    `json:"input"`   // tool input
				Content string `json:"content"` // tool_result content (string)
				ToolID  string `json:"tool_use_id"`
			} `json:"content"`
		} `json:"message"`
		Result    string `json:"result"`
		SessionID string `json:"session_id"`
	}

	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		return ""
	}

	switch msg.Type {
	case "assistant":
		var outputs []string
		for _, content := range msg.Message.Content {
			switch content.Type {
			case "text":
				if content.Text != "" {
					outputs = append(outputs, content.Text)
				}
			case "tool_use":
				if content.Name != "" {
					toolInfo := fmt.Sprintf("🔧 %s", content.Name)
					if content.Input != nil {
						if inputMap, ok := content.Input.(map[string]any); ok {
							if content.Name == "AskUserQuestion" {
								if questions, ok := inputMap["questions"].([]any); ok {
									var qLines []string
									for _, q := range questions {
										qMap, ok := q.(map[string]any)
										if !ok {
											continue
										}
										qText, _ := qMap["question"].(string)
										if qText == "" {
											continue
										}
										header, _ := qMap["header"].(string)
										if header != "" {
											qLines = append(qLines, fmt.Sprintf("❓ [%s] %s", header, qText))
										} else {
											qLines = append(qLines, fmt.Sprintf("❓ %s", qText))
										}
										if options, ok := qMap["options"].([]any); ok {
											for _, opt := range options {
												if optMap, ok := opt.(map[string]any); ok {
													label, _ := optMap["label"].(string)
													desc, _ := optMap["description"].(string)
													if label != "" && desc != "" {
														qLines = append(qLines, fmt.Sprintf("  ▸ %s — %s", label, desc))
													} else if label != "" {
														qLines = append(qLines, fmt.Sprintf("  ▸ %s", label))
													}
												}
											}
										}
									}
									if len(qLines) > 0 {
										outputs = append(outputs, strings.Join(qLines, "\n"))
										continue
									}
								}
							} else if cmd, ok := inputMap["command"].(string); ok {
								if len(cmd) > 80 {
									cmd = cmd[:80] + "..."
								}
								toolInfo += fmt.Sprintf(" → %s", cmd)
							} else if pattern, ok := inputMap["pattern"].(string); ok {
								toolInfo += fmt.Sprintf(" → %s", pattern)
							} else if filePath, ok := inputMap["file_path"].(string); ok {
								toolInfo += fmt.Sprintf(" → %s", filePath)
							}
						}
					}
					outputs = append(outputs, toolInfo)
				}
			}
		}
		if len(outputs) > 0 {
			return strings.Join(outputs, "\n") + "\n"
		}
	case "user":
		// Tool execution result
		var outputs []string
		for _, content := range msg.Message.Content {
			if content.Type == "tool_result" {
				if content.Content != "" {
					// Truncate if result is too long
					result := content.Content
					lines := strings.Split(result, "\n")
					if len(lines) > 5 {
						// Show only first 5 lines
						result = strings.Join(lines[:5], "\n") + fmt.Sprintf("\n... (%d more lines)", len(lines)-5)
					} else if len(result) > 500 {
						result = result[:500] + "..."
					}
					outputs = append(outputs, "   "+strings.ReplaceAll(result, "\n", "\n   "))
				}
			}
		}
		if len(outputs) > 0 {
			return strings.Join(outputs, "\n") + "\n"
		}
	case "content_block_delta":
		// Streaming text delta
		var delta struct {
			Delta struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(line), &delta); err == nil {
			if delta.Delta.Text != "" {
				return delta.Delta.Text
			}
		}
	case "result":
		// Final result text was already output in assistant message
		// Only show completion indicator
		return "✅ Task complete\n"
	case "system":
		// System messages (init, etc.)
		if msg.Subtype == "init" {
			return "🚀 Claude session starting...\n"
		}
	}

	return ""
}

// extractAskUserQuestion checks if a stream-json line contains an AskUserQuestion tool use
// and returns the question text. Returns empty string if not.
func extractAskUserQuestion(line string) string {
	if !strings.HasPrefix(line, "{") {
		return ""
	}

	var msg struct {
		Type    string `json:"type"`
		Message struct {
			Content []struct {
				Type  string `json:"type"`
				Name  string `json:"name"`
				Input any    `json:"input"`
			} `json:"content"`
		} `json:"message"`
	}

	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		return ""
	}

	if msg.Type != "assistant" {
		return ""
	}

	for _, content := range msg.Message.Content {
		if content.Type == "tool_use" && content.Name == "AskUserQuestion" {
			inputMap, ok := content.Input.(map[string]any)
			if !ok {
				return "AskUserQuestion"
			}
			questions, ok := inputMap["questions"].([]any)
			if !ok {
				return "AskUserQuestion"
			}
			var qTexts []string
			for _, q := range questions {
				if qMap, ok := q.(map[string]any); ok {
					if qText, ok := qMap["question"].(string); ok {
						qTexts = append(qTexts, qText)
					}
				}
			}
			if len(qTexts) > 0 {
				return strings.Join(qTexts, " / ")
			}
			return "AskUserQuestion"
		}
	}

	return ""
}

// parseStreamOutput parses the complete stream-json output.
func parseStreamOutput(output string) *ExecuteResult {
	result := &ExecuteResult{}

	lines := strings.Split(output, "\n")

	for _, line := range lines {
		if !strings.HasPrefix(line, "{") {
			continue
		}

		var msg struct {
			Type             string  `json:"type"`
			Subtype          string  `json:"subtype"`
			SessionID        string  `json:"session_id"`
			Result           string  `json:"result"`
			TotalCostUSD     float64 `json:"total_cost_usd"`
			InputTokens      int64   `json:"input_tokens"`
			OutputTokens     int64   `json:"output_tokens"`
			CacheReadTokens  int64   `json:"cache_read_input_tokens"`
			CacheWriteTokens int64   `json:"cache_creation_input_tokens"`
			// The terminal "result" event's own failure classification. Claude
			// exits 0 for a normal turn but the turn itself can still be an API
			// error: is_error:true + terminal_reason:"api_error" +
			// api_error_status/api_error_type. A rejected --model value reports
			// 404/not_found_error here, and a quota stop reports 429. Without
			// these fields shepherd read the error text as a normal answer and
			// recorded the task as completed.
			IsError        bool   `json:"is_error"`
			TerminalReason string `json:"terminal_reason"`
			APIErrorStatus int    `json:"api_error_status"`
			APIErrorType   string `json:"api_error_type"`
			// The final "result" event carries token totals in a TOP-LEVEL
			// "usage" object (sibling of total_cost_usd), NOT under "message".
			// Without this field the result event's tokens were never read and
			// prompt/completion_tokens stayed 0 even though cost was captured.
			Usage struct {
				InputTokens      int64 `json:"input_tokens"`
				OutputTokens     int64 `json:"output_tokens"`
				CacheReadTokens  int64 `json:"cache_read_input_tokens"`
				CacheWriteTokens int64 `json:"cache_creation_input_tokens"`
			} `json:"usage"`
			Message struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
				Usage struct {
					InputTokens      int64 `json:"input_tokens"`
					CacheReadTokens  int64 `json:"cache_read_input_tokens"`
					CacheWriteTokens int64 `json:"cache_creation_input_tokens"`
					OutputTokens     int64 `json:"output_tokens"`
				} `json:"usage"`
			} `json:"message"`
		}

		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}

		switch msg.Type {
		case "result":
			if msg.Result != "" {
				result.Result = msg.Result
			}
			if msg.SessionID != "" {
				result.SessionID = msg.SessionID
			}
			if msg.TotalCostUSD > 0 {
				result.CostUSD = msg.TotalCostUSD
			}
			// The turn itself failed even though claude may have exited 0. Carry
			// the classification into Incomplete so callers fail the task instead
			// of treating the CLI's error sentence as the assistant's answer.
			// Only is_error / api_error_status are used for the verdict: a normal
			// turn also carries a non-empty terminal_reason ("completed"), so
			// judging on that field alone would fail every successful run.
			result.TerminalReason = msg.TerminalReason
			result.APIErrorStatus = msg.APIErrorStatus
			result.APIErrorType = msg.APIErrorType
			if msg.IsError || msg.APIErrorStatus != 0 {
				result.Incomplete = true
				result.IncompleteReason = describeResultEventFailure(
					msg.Result, msg.TerminalReason, msg.APIErrorType, msg.APIErrorStatus)
			}
			// Top-level "usage" object on the result event (the canonical
			// place Claude Code reports cumulative session token totals).
			resultUsage := msg.Usage.InputTokens + msg.Usage.CacheReadTokens + msg.Usage.CacheWriteTokens
			if resultUsage > 0 || msg.Usage.OutputTokens > 0 {
				result.PromptTokens = resultUsage
				result.CompletionTokens = msg.Usage.OutputTokens
			}
			// Top-level token fields (older/alternate shape, fields at root)
			topLevelTokens := msg.InputTokens + msg.CacheReadTokens + msg.CacheWriteTokens
			if topLevelTokens > 0 || msg.OutputTokens > 0 {
				result.PromptTokens = topLevelTokens
				result.CompletionTokens = msg.OutputTokens
			}
			// Token fields inside message.usage
			usageTokens := msg.Message.Usage.InputTokens + msg.Message.Usage.CacheReadTokens + msg.Message.Usage.CacheWriteTokens
			if usageTokens > 0 || msg.Message.Usage.OutputTokens > 0 {
				result.PromptTokens = usageTokens
				result.CompletionTokens = msg.Message.Usage.OutputTokens
			}
		case "message_start":
			// Extract input tokens from message.usage
			if msg.Message.Usage.InputTokens > 0 || msg.Message.Usage.CacheReadTokens > 0 || msg.Message.Usage.CacheWriteTokens > 0 {
				result.PromptTokens = msg.Message.Usage.InputTokens + msg.Message.Usage.CacheReadTokens + msg.Message.Usage.CacheWriteTokens
			}
		case "message_delta":
			// Extract output tokens from message.usage
			if msg.Message.Usage.OutputTokens > 0 {
				result.CompletionTokens = msg.Message.Usage.OutputTokens
			}
		case "assistant":
			for _, content := range msg.Message.Content {
				if content.Type == "text" && content.Text != "" {
					if result.Result == "" {
						result.Result = content.Text
					}
				}
			}
		}
	}

	return result
}

// claudeSuggestsRateLimit reports whether raw CLI output carries a quota/limit
// stop. It exists so the structured path (result event's api_error_status==429)
// and the old text-scanning path agree, and so a limit stop keeps the wording
// queue.IsRateLimitError routes on for provider handoff (#675).
func claudeSuggestsRateLimit(output string) bool {
	lower := strings.ToLower(output)
	for _, s := range []string{
		"rate limit", "you've hit your limit", "hit your limit",
		"hit your session limit", "session limit", "429",
		"too many requests", "limit exceeded",
	} {
		if strings.Contains(lower, s) {
			return true
		}
	}
	return false
}

// claudeSuggestsQuotaStop is the narrow form for PTY (TUI) output. A TUI dump
// shows token counts and cost, so a bare "429" can appear in a number that has
// nothing to do with a quota. Only the phrases the CLI prints for a limit stop
// count here.
func claudeSuggestsQuotaStop(output string) bool {
	lower := strings.ToLower(output)
	for _, s := range []string{
		"rate limit", "you've hit your limit", "hit your limit",
		"hit your session limit", "session limit",
		"too many requests", "limit exceeded",
	} {
		if strings.Contains(lower, s) {
			return true
		}
	}
	return false
}

// describeResultEventFailure turns the result event's error fields into a
// reason string for ExecuteResult.IncompleteReason. It names the status, the
// type, and the CLI's own sentence. Routing decisions (rate limit vs. other)
// belong to classifyClaudeFailure, which prefixes the reason, so this function
// must not add "rate limit" wording itself or the prefix would double up.
func describeResultEventFailure(resultText, terminalReason, apiErrorType string, apiErrorStatus int) string {
	var parts []string
	if apiErrorStatus != 0 {
		parts = append(parts, fmt.Sprintf("api error %d", apiErrorStatus))
	}
	if apiErrorType != "" {
		parts = append(parts, apiErrorType)
	}
	if terminalReason != "" && terminalReason != "completed" {
		parts = append(parts, "terminal_reason="+terminalReason)
	}
	if resultText != "" {
		parts = append(parts, truncateStr(strings.TrimSpace(resultText), 300))
	}
	reason := strings.Join(parts, ": ")

	if reason == "" {
		reason = "claude reported an error result"
	}
	// A rejected --model id is a configuration mistake, not a runtime fault. Name
	// the setting to fix so the task error is actionable on its own.
	if strings.Contains(strings.ToLower(resultText), "selected model") {
		reason += " — the provider model setting (model_claude / shepherd_model) holds an id this Claude CLI does not accept; pick one from the settings list"
	}
	return reason
}

// streamJSONUserMessage encodes a user prompt as a stream-json input line for
// claude's --input-format stream-json mode. Each line must be a complete JSON
// object terminated by a newline:
//
//	{"type":"user","message":{"role":"user","content":"<prompt>"}}\n
//
// claude reads these from stdin one at a time, treating each as a new user
// turn in the same session.
func streamJSONUserMessage(prompt string) string {
	b, _ := json.Marshal(struct {
		Type    string `json:"type"`
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
	}{
		Type: "user",
		Message: struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		}{Role: "user", Content: prompt},
	})
	return string(b) + "\n"
}

// isStreamResultEvent reports whether a stream-json line is a terminal "result"
// event — the one claude emits when the current turn is complete. Used to know
// when to close stdin so claude exits instead of waiting for another message.
func isStreamResultEvent(line string) bool {
	if !strings.HasPrefix(line, "{") {
		return false
	}
	var msg struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		return false
	}
	return msg.Type == "result"
}

// executeInteractiveWithPty is defined in pty_unix.go / pty_windows.go

// isInputPrompt checks if the current line looks like an input prompt.
func isInputPrompt(line string) bool {
	trimmed := strings.TrimSpace(stripAnsi(line))

	// Ignore empty or too short lines
	if len(trimmed) < 2 {
		return false
	}

	// Claude Code's actual input prompt patterns (exact matching)
	exactPrompts := []string{
		"❯",                // Menu selection cursor
		"> ",               // Default input prompt (trailing space)
		"? ",               // Question prompt
		"Enter to confirm", // Confirmation prompt
		"Esc to cancel",    // Cancel prompt
		"to confirm · Esc", // Confirm/cancel prompt
	}

	for _, pattern := range exactPrompts {
		if strings.Contains(trimmed, pattern) {
			return true
		}
	}

	// y/n confirmation prompts (must be at end of line)
	ynPatterns := []string{
		"(y/n)",
		"(Y/n)",
		"[Y/n]",
		"[y/N]",
		"(yes/no)",
	}

	for _, pattern := range ynPatterns {
		if strings.HasSuffix(trimmed, pattern) {
			return true
		}
	}

	// Numeric selection menu (lines starting with 1. 2. 3. format where current line awaits selection)
	// Short lines starting with "1. " or "2. " are menu items
	if len(trimmed) > 2 && trimmed[0] >= '1' && trimmed[0] <= '9' && trimmed[1] == '.' {
		return false // Menu items themselves are not prompts
	}

	return false
}

// stripAnsi removes ANSI escape codes from a string while keeping word
// boundaries intact. CSI cursor-forward sequences (`\x1b[NC`) are converted
// to N literal spaces because claude's TUI uses them in place of inter-word
// whitespace; without this conversion, downstream string matches against
// rendered text would silently fail.
func stripAnsi(s string) string {
	s = cursorForwardRe.ReplaceAllStringFunc(s, func(match string) string {
		sub := cursorForwardRe.FindStringSubmatch(match)
		n := 1
		if len(sub) >= 2 && sub[1] != "" {
			if v, err := strconv.Atoi(sub[1]); err == nil && v > 0 && v <= 200 {
				n = v
			}
		}
		return strings.Repeat(" ", n)
	})
	s = csiAnsiRe.ReplaceAllString(s, "")
	s = oscAnsiRe.ReplaceAllString(s, "")
	s = simpleEscRe.ReplaceAllString(s, "")
	return s
}

// extractResultFromOutput extracts the main result from Claude's output.
func extractResultFromOutput(output string) string {
	// Extract main result from output (simple version)
	lines := strings.Split(output, "\n")
	var resultLines []string

	for _, line := range lines {
		clean := strings.TrimSpace(stripAnsi(line))
		if clean != "" && !strings.HasPrefix(clean, ">") && !strings.HasPrefix(clean, "?") {
			resultLines = append(resultLines, clean)
		}
	}

	if len(resultLines) > 10 {
		resultLines = resultLines[len(resultLines)-10:]
	}

	return strings.Join(resultLines, "\n")
}

// extractFilesFromOutput extracts modified file names from Claude's output.
func extractFilesFromOutput(output string) []string {
	var files []string
	lines := strings.Split(output, "\n")

	for _, line := range lines {
		clean := stripAnsi(line)
		// Detect file modification patterns
		if strings.Contains(clean, "Modified") || strings.Contains(clean, "Created") {
			// Try to extract file names
			parts := strings.Fields(clean)
			for _, part := range parts {
				if strings.Contains(part, ".") && !strings.HasPrefix(part, ".") {
					// Add anything that looks like a file name
					files = append(files, part)
				}
			}
		}
	}

	return files
}

var (
	tokensPattern = regexp.MustCompile(`(\d[\d,]*)\s*input.*?(\d[\d,]*)\s*output`)
	costPattern   = regexp.MustCompile(`\$(\d+\.?\d*)`)
)

// extractTokensFromOutput extracts token counts and cost from Claude TUI summary lines.
// Parses lines like "Tokens: 14,000 input + 1,234 output" and "Cost: $0.0012"
func extractTokensFromOutput(output string) (promptTokens, completionTokens int64, costUSD float64) {
	lines := strings.Split(output, "\n")
	for _, line := range lines {
		clean := strings.TrimSpace(stripAnsi(line))

		// Match "X input + Y output" pattern
		if matches := tokensPattern.FindStringSubmatch(clean); len(matches) == 3 {
			if n, err := strconv.ParseInt(strings.ReplaceAll(matches[1], ",", ""), 10, 64); err == nil {
				promptTokens = n
			}
			if n, err := strconv.ParseInt(strings.ReplaceAll(matches[2], ",", ""), 10, 64); err == nil {
				completionTokens = n
			}
		}

		// Match "Cost: $X.XX" pattern
		if strings.Contains(clean, "Cost") {
			if matches := costPattern.FindStringSubmatch(clean); len(matches) == 2 {
				if n, err := strconv.ParseFloat(matches[1], 64); err == nil {
					costUSD = n
				}
			}
		}
	}
	return
}

var reAgyStaleConversation = regexp.MustCompile(`conversation "[^"]*" not found`)

// isStaleSessionError returns true if the error indicates that the session ID
// Claude Code is trying to resume is no longer valid (expired, deleted, or
// never existed). When this happens, the sheep's session ID should be cleared
// so the next task starts a fresh session.
//
// Known real-world messages (see #7626 / #7630):
//   - "No conversation found with session ID: <uuid>"
//   - "--resume requires a valid session id"
//   - "... does not match any session ..."
//   - codex: "no rollout found for thread id <uuid>"
//   - agy: `conversation "<uuid>" not found`
func isStaleSessionError(errMsg string) bool {
	lower := strings.ToLower(errMsg)
	return strings.Contains(lower, "--resume requires a valid session id") ||
		strings.Contains(lower, "does not match any session") ||
		strings.Contains(lower, "no conversation found with session id") ||
		strings.Contains(lower, "no conversation found") ||
		strings.Contains(lower, "no rollout found for thread id") ||
		reAgyStaleConversation.MatchString(lower)
}
