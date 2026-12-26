package queue

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/agurrrrr/shepherd/ent"
	entIssue "github.com/agurrrrr/shepherd/ent/issue"
	"github.com/agurrrrr/shepherd/ent/predicate"
	"github.com/agurrrrr/shepherd/ent/project"
	"github.com/agurrrrr/shepherd/ent/sheep"
	"github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/ent/thread"
	"github.com/agurrrrr/shepherd/internal/checkpoint"
	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/daemon"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/names"
	"github.com/agurrrrr/shepherd/internal/worker"
)

// IssueTaskEvent describes one finished task that was linked to an issue
// (#597). The manager package registers a hook (SetTaskFinishedHook) so the
// shepherd (목자) can wake up and review delegated work. queue cannot import
// manager — manager imports queue — so the wiring goes through this callback.
type IssueTaskEvent struct {
	TaskID       int    // finished task
	IssueID      int    // issue the task was linked to
	Project      string // project name of the issue (empty when unresolvable)
	TaskState    string // completed | failed | stopped
	StopReason   string // error/reason column of the task when stopped/failed
	QuestionStop bool   // stopped by AskUserQuestion (the shepherd can answer and re-execute)
	UserStop     bool   // stopped/cancelled by the user from Web or CLI (do not wake)
	SheepName    string // sheep that ran the task
}

// issueTaskFinishedHook is nil until the daemon registers it (manager.RegisterHooks).
// CLI processes never register it, so their bulk-cancel paths stay silent.
var issueTaskFinishedHook func(IssueTaskEvent)

// SetIssueTaskFinishedHook installs the issue-task finished hook. Call with nil to
// remove it (tests). Registration order: the daemon registers before startup
// recovery runs, so recovered tasks also flow through the hook.
func SetIssueTaskFinishedHook(hook func(IssueTaskEvent)) {
	issueTaskFinishedHook = hook
}

// mergeConflictHook is nil until the daemon registers it (manager.RegisterHooks).
// It is called once when a thread enters merge conflict state (#19). That hook
// is the only notification trigger: a conflict that stays in state does not
// call it again.
var mergeConflictHook func(threadID int)

// SetMergeConflictHook installs the one-shot conflict notification hook. Call
// with nil to remove it (tests).
func SetMergeConflictHook(hook func(threadID int)) {
	mergeConflictHook = hook
}

// isUserStopReason reports whether a stopped task's error column marks a
// user-initiated stop/cancel (#597 wake rule 3). These paths never wake the
// shepherd: the user intervened on purpose, and stage #599 surfaces the issue
// in the needs-attention list instead.
//
// Sources of these reasons:
//   - "stopped by user" — POST /api/tasks/:id/stop (Web/CLI)
//   - "cancelled by user" — queue clear (CancelPendingTask(s)/CancelRunningTasks)
//   - "task was cancelled" — worker.StopTask cancel surfaced through the processor
//   - "cancelled: stale task from previous session" — historical startup
//     cleanup from older daemons; kept so old rows classify the same
//
// A question stop ("question: ...") is NOT a user stop: the shepherd may answer
// it and re-execute the issue.
func isUserStopReason(reason string) bool {
	switch reason {
	case "stopped by user", "cancelled by user", "task was cancelled",
		"cancelled: stale task from previous session":
		return true
	}
	return false
}

// notifyTaskFinished loads the task's issue link and project name, then runs
// the registered hook in a goroutine so task-finish handling is never delayed.
// It must be called after the DB status update (and after
// updateIssueStatusOnTaskComplete) on every single-task terminal path;
// syncIssuesFailedForTasks calls it per ID. Non-terminal rows (pending/running)
// are skipped so a delete-before-row-removal can never wake the shepherd.
func notifyTaskFinished(taskID int) {
	if issueTaskFinishedHook == nil {
		return
	}

	ctx := context.Background()
	client := db.Client()

	t, err := client.Task.Query().
		Where(task.ID(taskID)).
		WithIssue().
		WithSheep().
		Only(ctx)
	if err != nil || t.Edges.Issue == nil {
		return
	}
	if t.Status != task.StatusCompleted && t.Status != task.StatusFailed && t.Status != task.StatusStopped {
		return
	}

	projectName := ""
	if iss, qerr := client.Issue.Query().
		Where(entIssue.ID(t.Edges.Issue.ID)).
		WithProject().
		Only(ctx); qerr == nil && iss.Edges.Project != nil {
		projectName = iss.Edges.Project.Name
	}

	ev := IssueTaskEvent{
		TaskID:     taskID,
		IssueID:    t.Edges.Issue.ID,
		Project:    projectName,
		TaskState:  string(t.Status),
		StopReason: t.Error,
	}
	if t.Status == task.StatusStopped {
		ev.QuestionStop = strings.HasPrefix(t.Error, "question: ")
	}
	// The CLI stop path records a failed row with reason "stopped by user", so
	// the user-stop check applies to every terminal state, not just stopped.
	ev.UserStop = isUserStopReason(t.Error)
	if t.Edges.Sheep != nil {
		ev.SheepName = t.Edges.Sheep.Name
	}

	hook := issueTaskFinishedHook
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[queue] task-finished hook panicked for task #%d: %v", taskID, r)
			}
		}()
		hook(ev)
	}()
}

// CreateTask creates a new task with pending status. sheepID 0 leaves the
// task unassigned: the processor picks an idle sheep for it at dispatch.
// A non-zero sheepID pins the task to that sheep, which alone may run it.
// sel picks the thread the task joins (resolveThread); a thread that is
// closed or in another project fails with ErrInvalidThread.
func CreateTask(prompt string, sheepID, projectID int, sel ThreadSel) (*ent.Task, error) {
	ctx := context.Background()
	client := db.Client()

	threadID, err := resolveThread(ctx, client, taskThread{ProjectID: projectID, ThreadSel: sel})
	if err != nil {
		return nil, err
	}
	create := client.Task.Create().
		SetPrompt(prompt).
		SetStatus(task.StatusPending).
		SetProjectID(projectID).
		SetThreadID(threadID)
	if sheepID > 0 {
		create = create.SetSheepID(sheepID)
	}
	t, err := create.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create task: %w", err)
	}

	return t, nil
}

// ErrDuplicateActiveTask means the issue already has a pending/running task,
// so this enqueue was refused (#627). Callers treat it as "skip, already
// queued" rather than a hard failure.
var ErrDuplicateActiveTask = errors.New("issue already has an active (pending/running) task")

// CreateTaskForIssue creates a pending task that is linked to an issue in the
// SAME INSERT. sheepID 0 leaves the task unassigned, as in CreateTask. The partial unique index on tasks.issue_tasks
// (WHERE status IN ('pending','running'), ent schema #627) makes the
// hasActiveTask-check + insert atomic at the DB level: a concurrent enqueue
// for the same issue loses the race and gets ErrDuplicateActiveTask instead of
// a second live row. This is the only safe enqueue path for issue work —
// CreateTask + a later SetIssue update leaves a check-then-insert window.
func CreateTaskForIssue(prompt string, sheepID, projectID, issueID int) (*ent.Task, error) {
	ctx := context.Background()
	client := db.Client()

	threadID, err := resolveThread(ctx, client, taskThread{ProjectID: projectID, IssueID: issueID})
	if err != nil {
		return nil, err
	}
	create := client.Task.Create().
		SetPrompt(prompt).
		SetStatus(task.StatusPending).
		SetIssueID(issueID).
		SetThreadID(threadID)
	if sheepID > 0 {
		create = create.SetSheepID(sheepID)
	}
	if projectID > 0 {
		create = create.SetProjectID(projectID)
	}

	t, err := create.Save(ctx)
	if err != nil {
		if isIssueActiveUniqueViolation(err) {
			return nil, fmt.Errorf("%w: issue #%d", ErrDuplicateActiveTask, issueID)
		}
		return nil, fmt.Errorf("failed to create task: %w", err)
	}

	return t, nil
}

// isIssueActiveUniqueViolation reports whether err is the SQLite UNIQUE hit on
// the partial index task_issue_tasks (issue_tasks column).
func isIssueActiveUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: tasks.issue_tasks")
}

// HasActiveIssueTask reports whether the issue already has a pending or running
// task. Enqueue paths that cannot rely on the DB constraint alone (retry copy
// of an unlinked legacy row) use this for a friendly skip.
func HasActiveIssueTask(issueID int) (bool, error) {
	ctx := context.Background()
	client := db.Client()

	n, err := client.Task.Query().
		Where(
			task.HasIssueWith(entIssue.ID(issueID)),
			task.StatusIn(task.StatusPending, task.StatusRunning),
		).
		Count(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to count active tasks for issue #%d: %w", issueID, err)
	}
	return n > 0, nil
}

// CreateManagerTask creates a task for the manager (shepherd commands).
// Manager tasks don't have a project association.
func CreateManagerTask(prompt string, sheepID int) (*ent.Task, error) {
	return CreateManagerTaskWithKind(prompt, sheepID, 0, "")
}

// CreateManagerTaskWithKind is CreateManagerTask with the two fields shepherd
// (목자) tasks need (#594):
//   - priority: user commands run at priority 1 so a queued command overtakes
//     the automatic review/patrol tasks (priority 0).
//   - kind: marks the task as a shepherd task — "command" (user instruction),
//     "review" (delegated-task review), or "patrol". Empty means a normal
//     manager task without the shepherd semantics.
//
// A shepherd task carries shepherd_model as its per-task model, so the run —
// claude included — picks it up through opts.Model instead of the provider
// default.
func CreateManagerTaskWithKind(prompt string, sheepID, priority int, kind string) (*ent.Task, error) {
	ctx := context.Background()
	client := db.Client()

	create := client.Task.Create().
		SetPrompt(prompt).
		SetStatus(task.StatusPending).
		SetSheepID(sheepID).
		SetPriority(priority)
	if kind != "" {
		create = create.SetShepherdKind(kind)
		if model := shepherdModel(); model != "" {
			create = create.SetModel(model)
		}
	}

	t, err := create.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create task: %w", err)
	}

	return t, nil
}

// CreateFollowUpTask creates the continuation of parentID produced by a
// context-overflow or rate-limit handoff. It runs at priority 1 so the chain
// A→A'→A” stays contiguous instead of going to the back of the FIFO queue,
// inherits the parent's project, and records handoff_depth = parent depth + 1
// for loop detection and alarms.
//
// The follow-up is not pinned to the parent's sheep: the processor assigns an
// idle sheep that fits provider and model. A parent run by the manager
// (목자) keeps the manager pin, because manager tasks have their own dispatch.
//
// model, when non-empty, is persisted as the per-task model override so the
// follow-up runs on the same endpoint/model as the parent instead of falling
// back to the provider default. For embedded this is the endpoint ID (or the
// unique label/model the parent was created with).
//
// provider, when non-empty, is persisted as the per-task provider override
// (#675). Rate-limit handoff follow-ups set it to the configured handoff
// provider so the continuation runs there.
func CreateFollowUpTask(parentID int, prompt, model, provider string) (*ent.Task, error) {
	ctx := context.Background()
	client := db.Client()

	parent, err := client.Task.Query().
		Where(task.ID(parentID)).
		WithSheep().
		WithProject().
		WithIssue().
		WithThread().
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to load parent task #%d: %w", parentID, err)
	}

	threadID, err := resolveThread(ctx, client, inheritedThread(parent))
	if err != nil {
		return nil, err
	}
	create := client.Task.Create().
		SetPrompt(prompt).
		SetStatus(task.StatusPending).
		SetPriority(1).
		SetHandoffDepth(parent.HandoffDepth + 1)
	if parent.Edges.Project != nil {
		create = create.SetProjectID(parent.Edges.Project.ID)
	}
	if threadID > 0 {
		create = create.SetThreadID(threadID)
	}
	if parent.Edges.Sheep != nil && names.IsManager(parent.Edges.Sheep.Name) {
		create = create.SetSheepID(parent.Edges.Sheep.ID)
	}
	if model != "" {
		create = create.SetModel(model)
	}
	if provider != "" {
		create = create.SetProviderOverride(provider)
	}

	t, err := create.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create follow-up task: %w", err)
	}

	return t, nil
}

// shepherdModel is the model shepherd (목자) tasks run on: the shepherd_model
// setting, or "" for the default of the manager's provider.
func shepherdModel() string {
	return strings.TrimSpace(config.GetString("shepherd_model"))
}

// CreateRetryTask enqueues a fresh copy of a failed or stopped task. orig must
// be loaded with its sheep, project, issue and thread edges (GetTask does
// that). The copy keeps the prompt, project, issue link, thread, priority and
// shepherd kind, but not the sheep: the processor assigns an idle sheep again.
// Tasks of the manager (목자) stay pinned to it.
//
// The model on a finished task row is the one that run used. The copy takes it
// over only together with the provider the task itself names (a handoff
// follow-up). Without that provider the model came from the issue, the project
// or the sheep as they were then, and those may name another provider by now,
// so the copy is assigned from what they say today. A shepherd task takes
// shepherd_model again, like a new one.
//
// The issue link is set in the same INSERT, so a copy for an issue that already
// has a pending or running task fails with ErrDuplicateActiveTask (#627).
func CreateRetryTask(orig *ent.Task) (*ent.Task, error) {
	ctx := context.Background()
	client := db.Client()

	threadID, err := resolveThread(ctx, client, inheritedThread(orig))
	if err != nil {
		return nil, err
	}
	create := client.Task.Create().
		SetPrompt(orig.Prompt).
		SetStatus(task.StatusPending).
		SetPriority(orig.Priority)
	if threadID > 0 {
		create = create.SetThreadID(threadID)
	}
	model := ""
	switch {
	case orig.ProviderOverride != "":
		create = create.SetProviderOverride(orig.ProviderOverride)
		model = orig.Model
	case orig.ShepherdKind != "":
		model = shepherdModel()
	}
	if model != "" {
		create = create.SetModel(model)
	}
	if orig.ShepherdKind != "" {
		create = create.SetShepherdKind(orig.ShepherdKind)
	}
	if orig.Edges.Project != nil {
		create = create.SetProjectID(orig.Edges.Project.ID)
	}
	if orig.Edges.Issue != nil {
		create = create.SetIssueID(orig.Edges.Issue.ID)
	}
	if orig.Edges.Sheep != nil && names.IsManager(orig.Edges.Sheep.Name) {
		create = create.SetSheepID(orig.Edges.Sheep.ID)
	}

	t, err := create.Save(ctx)
	if err != nil {
		if isIssueActiveUniqueViolation(err) {
			return nil, fmt.Errorf("%w: issue #%d", ErrDuplicateActiveTask, orig.Edges.Issue.ID)
		}
		return nil, fmt.Errorf("failed to create retry task: %w", err)
	}
	return t, nil
}

// GetTask returns a task by ID.
func GetTask(id int) (*ent.Task, error) {
	ctx := context.Background()
	client := db.Client()

	t, err := client.Task.Query().
		Where(task.ID(id)).
		WithSheep().
		WithProject().
		WithIssue().
		WithThread().
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("task #%d not found", id)
		}
		return nil, fmt.Errorf("failed to query task: %w", err)
	}

	return t, nil
}

// ListTasks returns all tasks ordered by creation time (newest first).
func ListTasks(limit int) ([]*ent.Task, error) {
	ctx := context.Background()
	client := db.Client()

	query := client.Task.Query().
		WithSheep().
		WithProject().
		Order(ent.Desc(task.FieldCreatedAt))

	if limit > 0 {
		query = query.Limit(limit)
	}

	tasks, err := query.All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list tasks: %w", err)
	}

	return tasks, nil
}

// ListTasksByStatus returns tasks with the given status.
func ListTasksByStatus(status task.Status) ([]*ent.Task, error) {
	ctx := context.Background()
	client := db.Client()

	tasks, err := client.Task.Query().
		Where(task.StatusEQ(status)).
		WithSheep().
		WithProject().
		WithThread().
		Order(ent.Asc(task.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list tasks: %w", err)
	}

	return tasks, nil
}

// ListTasksBySheep returns tasks for the given sheep.
func ListTasksBySheep(sheepName string) ([]*ent.Task, error) {
	ctx := context.Background()
	client := db.Client()

	tasks, err := client.Task.Query().
		WithSheep().
		WithProject().
		Where(task.HasSheepWith(sheep.Name(sheepName))).
		Order(ent.Desc(task.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list tasks: %w", err)
	}

	return tasks, nil
}

// ListTasksByProject returns tasks for the given project.
//
// Only the columns history listings render are selected: the task row carries
// the full output log, and loading it for every task made `shepherd history`
// and the get_history tool read hundreds of megabytes.
func ListTasksByProject(projectName string) ([]*ent.Task, error) {
	ctx := context.Background()
	client := db.ReadClient()

	tasks, err := client.Task.Query().
		Select(
			task.FieldID,
			task.FieldStatus,
			task.FieldPrompt,
			task.FieldSummary,
			task.FieldCreatedAt,
		).
		WithSheep(func(q *ent.SheepQuery) { q.Select(sheep.FieldName) }).
		Where(task.HasProjectWith(project.Name(projectName))).
		Order(ent.Desc(task.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list tasks: %w", err)
	}

	return tasks, nil
}

// ShepherdTaskFilter narrows the shepherd (목자) task list (#623). Query is a
// substring matched against prompt OR summary — the same pair of fields and
// the same Or() shape GET /api/tasks uses (handlers_task.go), so search feels
// identical across screens. Limit/Offset drive pagination; zero Limit means
// "no cap" (the wrapper ListShepherdTasks relies on that).
type ShepherdTaskFilter struct {
	Kind   string // "" = every kind
	Status string // "" = every status
	Query  string // "" = no search
	Limit  int
	Offset int
}

// shepherdTaskBase builds the shared filtered query for list + count so the
// two never drift apart (#623: the response carries `total` for the same
// filter). Select/Order/Offset/Limit live in the list path — ent's COUNT
// chokes on a selected-column list, and GET /api/tasks counts before
// selecting too.
func shepherdTaskBase(f ShepherdTaskFilter) *ent.TaskQuery {
	client := db.ReadClient()

	query := client.Task.Query().Where(task.ShepherdKindNEQ(""))

	if f.Kind != "" {
		query = query.Where(task.ShepherdKindEQ(f.Kind))
	}
	if f.Status != "" {
		query = query.Where(task.StatusEQ(task.Status(f.Status)))
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		query = query.Where(
			task.Or(
				task.PromptContains(q),
				task.SummaryContains(q),
			),
		)
	}
	return query
}

// ListShepherdTasksFiltered returns shepherd tasks (#594: shepherd_kind is
// non-empty) newest first, with offset pagination and prompt/summary search
// (#623). Only the columns the shepherd console renders are selected: the
// task row carries the full output log, and loading it for every row made
// list queries read hundreds of megabytes (same reasoning as
// ListTasksByProject).
func ListShepherdTasksFiltered(f ShepherdTaskFilter) ([]*ent.Task, error) {
	ctx := context.Background()

	sel := shepherdTaskBase(f).Select(
		task.FieldID,
		task.FieldStatus,
		task.FieldPrompt,
		task.FieldSummary,
		task.FieldError,
		task.FieldShepherdKind,
		task.FieldModel,
		task.FieldCostUsd,
		task.FieldCreatedAt,
		task.FieldStartedAt,
		task.FieldCompletedAt,
	).Order(ent.Desc(task.FieldCreatedAt))

	if f.Offset > 0 {
		sel = sel.Offset(f.Offset)
	}
	if f.Limit > 0 {
		sel = sel.Limit(f.Limit)
	}

	tasks, err := sel.All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list shepherd tasks: %w", err)
	}

	return tasks, nil
}

// CountShepherdTasks counts the rows ListShepherdTasksFiltered would return
// for the same filter without Limit/Offset (the `total` field of the list
// response, #623).
func CountShepherdTasks(f ShepherdTaskFilter) (int, error) {
	ctx := context.Background()

	total, err := shepherdTaskBase(f).Count(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to count shepherd tasks: %w", err)
	}
	return total, nil
}

// ListShepherdTasks is the thin pre-#623 wrapper (kind/status/limit, no
// offset or search) kept so older callers keep compiling.
func ListShepherdTasks(kind, status string, limit int) ([]*ent.Task, error) {
	return ListShepherdTasksFiltered(ShepherdTaskFilter{Kind: kind, Status: status, Limit: limit})
}

// ShepherdTodayStats counts shepherd (목자) tasks created today and sums their
// cost (#598, the /shepherd status card). "Today" is local midnight in the
// daemon's timezone — the same window the dashboard's Today tile uses.
func ShepherdTodayStats() (int, float64, error) {
	ctx := context.Background()
	client := db.ReadClient()

	now := time.Now()
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())

	var rows []struct {
		Count int     `json:"count"`
		Cost  float64 `json:"cost"`
	}
	if err := client.Task.Query().
		Where(
			task.ShepherdKindNEQ(""),
			task.CreatedAtGTE(todayStart),
		).
		Aggregate(ent.Count(), ent.As(ent.Sum(task.FieldCostUsd), "cost")).
		Scan(ctx, &rows); err != nil {
		return 0, 0, fmt.Errorf("failed to aggregate shepherd tasks: %w", err)
	}
	if len(rows) == 0 {
		return 0, 0, nil
	}
	return rows[0].Count, rows[0].Cost, nil
}

// ListPendingTasks returns the pending tasks the dispatcher handles, in
// dispatch order: higher priority first, then oldest-created (FIFO) within the
// same priority, so a handoff follow-up (priority 1) runs before queued
// ordinary tasks. Manager (목자) work is a task pinned to the manager sheep:
// it is included when it has a shepherd_kind (runs in workspace_path) or a
// project link (runs in the project path). Ordinary tasks need a project, and
// legacy manager tasks with neither kind nor project are left out.
func ListPendingTasks() ([]*ent.Task, error) {
	ctx := context.Background()
	client := db.Client()

	tasks, err := client.Task.Query().
		Where(
			task.StatusEQ(task.StatusPending),
			task.Or(
				task.And(
					task.HasSheepWith(sheep.Name(names.ManagerName)),
					task.Or(task.ShepherdKindNEQ(""), task.HasProject()),
				),
				task.And(
					task.HasProject(),
					task.Not(task.HasSheepWith(sheep.Name(names.ManagerName))),
					task.Or(task.ShepherdKindIsNil(), task.ShepherdKindEQ("")),
				),
			),
		).
		WithSheep().
		WithProject().
		WithIssue().
		WithThread(func(q *ent.ThreadQuery) { q.Select(thread.FieldID) }).
		Order(ent.Desc(task.FieldPriority), ent.Asc(task.FieldCreatedAt), ent.Asc(task.FieldID)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to query pending tasks: %w", err)
	}
	return tasks, nil
}

// AssignTask records the sheep the dispatcher picked for a pending task, and
// the model the run uses when it differs from the task row (it may come from
// the issue, the project, or the sheep). Persisting the model keeps the
// concurrency-group count of the running task equal to the group the
// dispatcher checked. Returns false when the task is no longer pending.
func AssignTask(taskID, sheepID int, model string) (bool, error) {
	ctx := context.Background()
	update := db.Client().Task.Update().
		Where(task.ID(taskID), task.StatusEQ(task.StatusPending)).
		SetSheepID(sheepID)
	if model != "" {
		update = update.SetModel(model)
	}
	n, err := update.Save(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to assign task #%d: %w", taskID, err)
	}
	return n > 0, nil
}

// CountPendingTasksByProject returns the number of pending tasks of a project.
func CountPendingTasksByProject(projectID int) (int, error) {
	ctx := context.Background()
	client := db.Client()

	count, err := client.Task.Query().
		Where(
			task.StatusEQ(task.StatusPending),
			task.HasProjectWith(project.ID(projectID)),
		).
		Count(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to count tasks: %w", err)
	}

	return count, nil
}

// ErrTaskNotPending is returned by StartTask when the task left the queue
// (cancelled, deleted or already started) before it could be claimed.
var ErrTaskNotPending = errors.New("task is not pending")

// StartTask marks a pending task as running. The status predicate makes the
// claim atomic: a cancel that lands first must not be overwritten.
func StartTask(id int) error {
	ctx := context.Background()
	client := db.Client()

	count, err := client.Task.Update().
		Where(task.ID(id), task.StatusEQ(task.StatusPending)).
		SetStatus(task.StatusRunning).
		SetStartedAt(time.Now()).
		SetOwnerPid(os.Getpid()).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to update task status: %w", err)
	}
	if count == 0 {
		return fmt.Errorf("task #%d: %w", id, ErrTaskNotPending)
	}

	return nil
}

// CompleteTask marks a task as completed with summary and modified files.
func CompleteTask(id int, summary string, filesModified []string) error {
	return CompleteTaskWithOutput(id, summary, filesModified, nil)
}

// CompleteTaskWithCost marks a task as completed with summary, modified files, output, and cost.
func CompleteTaskWithCost(id int, summary string, filesModified []string, output []string, costUSD float64) error {
	return CompleteTaskWithTokens(id, summary, filesModified, output, costUSD, 0, 0)
}

// CompleteTaskWithTokens marks a task as completed with full token usage data.
func CompleteTaskWithTokens(id int, summary string, filesModified []string, output []string, costUSD float64, promptTokens, completionTokens int64) error {
	ctx := context.Background()
	client := db.Client()

	updateQuery := client.Task.Update().
		Where(task.ID(id)).
		SetStatus(task.StatusCompleted).
		SetSummary(summary).
		SetFilesModified(filesModified).
		SetCompletedAt(time.Now())

	if len(output) > 0 {
		updateQuery = updateQuery.SetOutput(output)
	}
	if costUSD > 0 {
		updateQuery = updateQuery.SetCostUsd(costUSD)
	}
	if promptTokens > 0 {
		updateQuery = updateQuery.SetPromptTokens(promptTokens)
	}
	if completionTokens > 0 {
		updateQuery = updateQuery.SetCompletionTokens(completionTokens)
	}

	count, err := updateQuery.Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to complete task: %w", err)
	}
	if count == 0 {
		return fmt.Errorf("task #%d not found", id)
	}

	// Auto-update linked issue status to testing
	updateIssueStatusOnTaskComplete(id, entIssue.StatusTesting)

	notifyTaskFinished(id)

	return nil
}

// CompleteTaskWithOutput marks a task as completed with summary, modified files, and output.
func CompleteTaskWithOutput(id int, summary string, filesModified []string, output []string) error {
	return CompleteTaskWithCost(id, summary, filesModified, output, 0)
}

// FailTask marks a task as failed with an error message.
func FailTask(id int, errMsg string) error {
	return FailTaskWithOutput(id, errMsg, nil)
}

// FailTaskWithOutput marks a task as failed with an error message and output.
func FailTaskWithOutput(id int, errMsg string, output []string) error {
	ctx := context.Background()
	client := db.Client()

	updateQuery := client.Task.Update().
		Where(task.ID(id)).
		SetStatus(task.StatusFailed).
		SetError(errMsg).
		SetCompletedAt(time.Now())

	if len(output) > 0 {
		updateQuery = updateQuery.SetOutput(output)
		// Save the last few lines of output as summary (viewable even on interruption)
		summary := buildSummaryFromOutput(output)
		if summary != "" {
			updateQuery = updateQuery.SetSummary(summary)
		}
	}

	count, err := updateQuery.Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to mark task as failed: %w", err)
	}
	if count == 0 {
		return fmt.Errorf("task #%d not found", id)
	}

	// Auto-update linked issue status to failed
	updateIssueStatusOnTaskComplete(id, entIssue.StatusFailed)

	notifyTaskFinished(id)

	return nil
}

// StopTaskWithOutput marks a task as stopped (user cancel or question detected).
func StopTaskWithOutput(id int, reason string, output []string) error {
	ctx := context.Background()
	client := db.Client()

	updateQuery := client.Task.Update().
		Where(task.ID(id)).
		SetStatus(task.StatusStopped).
		SetError(reason).
		SetCompletedAt(time.Now())

	if len(output) > 0 {
		updateQuery = updateQuery.SetOutput(output)
		summary := buildSummaryFromOutput(output)
		if summary != "" {
			updateQuery = updateQuery.SetSummary(summary)
		}
	}

	count, err := updateQuery.Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to mark task as stopped: %w", err)
	}
	if count == 0 {
		return fmt.Errorf("task #%d not found", id)
	}

	// Auto-update linked issue status to failed (stopped tasks also fail the issue)
	updateIssueStatusOnTaskComplete(id, entIssue.StatusFailed)

	notifyTaskFinished(id)

	return nil
}

// StopTaskByID is the common "stop a running task" entry point shared by
// POST /api/tasks/:id/stop (web), `shepherd task stop` (CLI), and the MCP
// task_stop tool (#601). It loads the task, kills the provider process through
// worker.StopTask, then records the stopped row with the captured output —
// exactly what handleStopTask did inline before #601. Callers outside queue
// cannot reach worker.StopTask directly (mcp imports neither queue nor worker;
// manager imports queue), so routing this through queue is the single path.
func StopTaskByID(id int, reason string) error {
	t, err := GetTask(id)
	if err != nil {
		return err // already "task #N not found" shaped
	}
	if t.Status != task.StatusRunning {
		return fmt.Errorf("task #%d is not running (status: %s)", id, t.Status)
	}
	if t.Edges.Sheep == nil {
		return fmt.Errorf("task #%d has no assigned sheep", id)
	}

	sheepName := t.Edges.Sheep.Name
	result, err := worker.StopTaskForID(sheepName, id)
	if err == nil {
		return StopTaskWithOutput(id, reason, result.OutputLines)
	}
	if !errors.Is(err, worker.ErrNoLiveTask) {
		return fmt.Errorf("stop provider process: %w", err)
	}

	// This process has no provider process for the task. Before this fallback
	// the stop failed here and the row stayed "running" forever: the web stop
	// button, a daemon restart (recovery skipped the row) and the CLI all hit
	// the same error, and only a manual DB edit ended the task.
	//
	// A stop never fails because of the owner. The cases:
	//   - The executeTask goroutine is in this process, between provider runs
	//     (checkpoint, rate-limit backoff). StopTaskForID signalled it, and it
	//     ends on its own.
	//   - The running daemon owns the row and this is a different process (a
	//     CLI or MCP process). The daemon processor sees the stopped row on its
	//     next tick and kills its provider process (stopTasksStoppedElsewhere).
	//   - The run is gone and the row is an orphan.
	// Record the stop now in all cases, so the UI and the queue see it at once.
	// An earlier version refused when the owner PID looked like a live shepherd
	// process. That check also matched reused PIDs and old daemons, and the
	// row then stayed "running" forever (#12457).
	foreignOwner := t.OwnerPid != 0 && t.OwnerPid != os.Getpid() && daemon.IsLiveTaskOwner(t.OwnerPid)
	if err := StopTaskWithOutput(id, reason, nil); err != nil {
		return err
	}
	if !foreignOwner && !worker.IsTaskRunning(sheepName) && !worker.IsStopRequested(id) {
		_ = worker.UpdateStatus(sheepName, sheep.StatusIdle)
	}
	return nil
}

// SetTaskCheckpointStart records the start checkpoint of a task. dir is the
// absolute directory the snapshot was taken in, sha is the snapshot commit
// (empty when the snapshot was skipped), and errMsg explains a skip/failure.
func SetTaskCheckpointStart(id int, dir, sha, errMsg string) error {
	ctx := context.Background()
	client := db.Client()

	update := client.Task.Update().
		Where(task.ID(id)).
		SetCheckpointDir(dir).
		SetCheckpointError(errMsg)
	if sha != "" {
		update = update.SetCheckpointStart(sha)
	}

	count, err := update.Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to save task checkpoint start: %w", err)
	}
	if count == 0 {
		return fmt.Errorf("task #%d not found", id)
	}
	return nil
}

// SetTaskCheckpointEnd records the end checkpoint of a task. A non-empty errMsg
// is appended to any existing checkpoint error so start and end failures are
// both preserved.
func SetTaskCheckpointEnd(id int, sha, errMsg string) error {
	ctx := context.Background()
	client := db.Client()

	t, err := client.Task.Get(ctx, id)
	if err != nil {
		return fmt.Errorf("failed to load task for checkpoint end: %w", err)
	}

	update := client.Task.Update().Where(task.ID(id))
	if sha != "" {
		update = update.SetCheckpointEnd(sha)
	}
	if errMsg != "" {
		update = update.SetCheckpointError(appendCheckpointError(t.CheckpointError, errMsg))
	}

	count, err := update.Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to save task checkpoint end: %w", err)
	}
	if count == 0 {
		return fmt.Errorf("task #%d not found", id)
	}
	return nil
}

// SetTaskBundleCheckpointStart records the start snapshots of a repository
// bundle task. dir is the bundle folder the snapshots were taken in, snaps
// keeps one entry per repository with the start commit (empty on skip/failure),
// and errMsg explains a skip/failure.
func SetTaskBundleCheckpointStart(id int, dir string, snaps []checkpoint.RepositorySnapshot, errMsg string) error {
	ctx := context.Background()
	client := db.Client()

	count, err := client.Task.Update().
		Where(task.ID(id)).
		SetCheckpointDir(dir).
		SetCheckpointError(errMsg).
		SetRepositorySnapshots(snaps).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to save task bundle checkpoint start: %w", err)
	}
	if count == 0 {
		return fmt.Errorf("task #%d not found", id)
	}
	return nil
}

// SetTaskBundleCheckpointEnd records the end snapshots of a repository bundle
// task. A non-empty errMsg is appended to any existing checkpoint error.
func SetTaskBundleCheckpointEnd(id int, snaps []checkpoint.RepositorySnapshot, errMsg string) error {
	ctx := context.Background()
	client := db.Client()

	t, err := client.Task.Get(ctx, id)
	if err != nil {
		return fmt.Errorf("failed to load task for bundle checkpoint end: %w", err)
	}
	update := client.Task.Update().Where(task.ID(id)).
		SetRepositorySnapshots(snaps)
	if errMsg != "" {
		update = update.SetCheckpointError(appendCheckpointError(t.CheckpointError, errMsg))
	}
	count, err := update.Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to save task bundle checkpoint end: %w", err)
	}
	if count == 0 {
		return fmt.Errorf("task #%d not found", id)
	}
	return nil
}

// appendCheckpointError joins checkpoint messages without dropping earlier ones.
func appendCheckpointError(existing, message string) string {
	if existing == "" {
		return message
	}
	if message == "" {
		return existing
	}
	return existing + "; " + message
}

func issueHasCompletedAt(i *ent.Issue) bool {
	return i != nil && i.CompletedAt != nil && !i.CompletedAt.IsZero()
}

// hasOtherActiveIssueTask reports whether the issue linked to taskID still has
// a pending or running task besides taskID itself (#626). The predicate mirrors
// internal/issue.hasActiveTask — HasIssueWith(issueID) + StatusIn(pending,
// running) — minus the row being cancelled or deleted. A task with no linked
// issue reports false: there is nothing to protect.
func hasOtherActiveIssueTask(ctx context.Context, client *ent.Client, taskID int) bool {
	tasks, err := client.Task.Query().
		Where(task.ID(taskID), task.HasIssue()).
		WithIssue().
		All(ctx)
	if err != nil || len(tasks) == 0 || tasks[0].Edges.Issue == nil {
		return false
	}

	n, err := client.Task.Query().
		Where(
			task.HasIssueWith(entIssue.ID(tasks[0].Edges.Issue.ID)),
			task.StatusIn(task.StatusPending, task.StatusRunning),
			task.IDNEQ(taskID),
		).
		Count(ctx)
	if err != nil {
		// Fail open: a query error keeps today's unconditional transition.
		return false
	}
	return n > 0
}

// updateIssueStatusUnlessIssueStillActive is the guarded form of
// updateIssueStatusOnTaskComplete used by the cancel/delete paths (#626).
//
// Only the LAST pending/running task of an issue may move that issue to failed.
// Cancelling one duplicate row while a sibling is still queued used to mark the
// issue failed with completed_at set, and the failed+completed_at guard in
// updateIssueStatusOnTaskComplete then blocked the surviving task from moving
// the issue back to testing — the issue stayed stuck at failed forever.
func updateIssueStatusUnlessIssueStillActive(taskID int, newIssueStatus entIssue.Status) {
	ctx := context.Background()
	if hasOtherActiveIssueTask(ctx, db.Client(), taskID) {
		return
	}
	updateIssueStatusOnTaskComplete(taskID, newIssueStatus)
}

// updateIssueStatusOnTaskComplete updates the linked issue status when a task finishes.
// If the task is linked to an issue and the issue is not already done/failed (user-finalized),
// it transitions the issue to the given status.
func updateIssueStatusOnTaskComplete(taskID int, newIssueStatus entIssue.Status) {
	ctx := context.Background()
	client := db.Client()

	tasks, err := client.Task.Query().
		Where(task.ID(taskID), task.HasIssue()).
		WithIssue().
		All(ctx)
	if err != nil || len(tasks) == 0 {
		return
	}

	t := tasks[0]
	if t.Edges.Issue == nil {
		return
	}

	i := t.Edges.Issue
	// Don't override user-finalized issues (done or failed with completed_at set)
	if i.Status == entIssue.StatusDone || (i.Status == entIssue.StatusFailed && issueHasCompletedAt(i)) {
		return
	}

	update := client.Issue.UpdateOne(i).SetStatus(newIssueStatus)
	if newIssueStatus == entIssue.StatusFailed && !issueHasCompletedAt(i) {
		update = update.SetCompletedAt(time.Now())
	}
	if _, err := update.Save(ctx); err != nil {
		fmt.Printf("[queue] failed to update issue #%d status: %v\n", i.ID, err)
	}
}

// buildSummaryFromOutput builds a summary from output lines (last meaningful lines).
func buildSummaryFromOutput(output []string) string {
	// Collect last meaningful lines (excluding empty lines)
	var meaningful []string
	for _, line := range output {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && trimmed != "✅ Task complete" && trimmed != "🔧 Running tool..." && trimmed != "✅ Tool complete" {
			meaningful = append(meaningful, trimmed)
		}
	}
	if len(meaningful) == 0 {
		return ""
	}
	// Last 5 lines only
	start := len(meaningful) - 5
	if start < 0 {
		start = 0
	}
	return strings.Join(meaningful[start:], "\n")
}

// CountByStatus returns task counts by status.
func CountByStatus() (map[task.Status]int, error) {
	ctx := context.Background()
	client := db.ReadClient()

	result := make(map[task.Status]int)

	// One grouped query instead of five COUNT scans: the tasks table carries
	// the full output log, so scanning it repeatedly was the main cost of
	// /api/system/status and /api/dashboard.
	var rows []struct {
		Status task.Status `json:"status"`
		Count  int         `json:"count"`
	}
	if err := client.Task.Query().
		GroupBy(task.FieldStatus).
		Aggregate(ent.Count()).
		Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("failed to count tasks: %w", err)
	}

	for _, status := range []task.Status{
		task.StatusPending,
		task.StatusRunning,
		task.StatusCompleted,
		task.StatusFailed,
		task.StatusStopped,
	} {
		result[status] = 0
	}
	for _, row := range rows {
		result[row.Status] = row.Count
	}

	return result, nil
}

// runningLoad is what the running tasks occupy, read once per dispatch tick.
type runningLoad struct {
	// byGroup counts running tasks per (provider+model) concurrency-group key
	// (see groupKey).
	byGroup map[string]int
	// projectCount counts running tasks per project.
	projectCount map[int]int
	// parallelism holds each project's parallelism, at least 1.
	parallelism map[int]int
	// threads holds the IDs of threads that have a running task.
	threads map[int]bool
}

// blocked reports why t has to wait: its thread already runs a task, or its
// project already runs as many tasks as its parallelism allows. ok is false
// when neither holds t back.
func (l runningLoad) blocked(t *ent.Task) (w Wait, ok bool) {
	if t.Edges.Thread != nil && l.threads[t.Edges.Thread.ID] {
		return Wait{Reason: WaitThreadBusy}, true
	}
	if pr := t.Edges.Project; pr != nil {
		limit := l.parallelism[pr.ID]
		if limit < 1 {
			limit = 1
		}
		if l.projectCount[pr.ID] >= limit {
			return Wait{Reason: WaitProjectParallelism, Limit: limit}, true
		}
	}
	return Wait{}, false
}

// occupy marks a running task of t against its project and thread.
func (l runningLoad) occupy(t *ent.Task) {
	if t.Edges.Project != nil {
		l.projectCount[t.Edges.Project.ID]++
	}
	if t.Edges.Thread != nil {
		l.threads[t.Edges.Thread.ID] = true
	}
}

// loadRunning reads the running tasks for the dispatcher's gates. A task's
// group comes from its provider override or its sheep's provider, and its
// model column, which the dispatcher fills with the model it assigned
// (AssignTask). So a running task counts against the same group the
// dispatcher checked when it started the task. Tasks without a sheep edge are
// not counted in any group. Each project's parallelism is read with them so
// the project gate compares against the configured limit.
func loadRunning() (runningLoad, error) {
	ctx := context.Background()
	client := db.Client()

	tasks, err := client.Task.Query().
		Where(task.StatusEQ(task.StatusRunning)).
		WithSheep().
		WithProject(func(q *ent.ProjectQuery) { q.Select(project.FieldID) }).
		WithThread(func(q *ent.ThreadQuery) { q.Select(thread.FieldID) }).
		All(ctx)
	if err != nil {
		return runningLoad{}, fmt.Errorf("failed to read running tasks: %w", err)
	}

	projects, err := client.Project.Query().All(ctx)
	if err != nil {
		return runningLoad{}, fmt.Errorf("failed to read project parallelism: %w", err)
	}
	parallelism := make(map[int]int, len(projects))
	for _, p := range projects {
		parallelism[p.ID] = p.Parallelism
	}

	load := runningLoad{
		byGroup:      make(map[string]int),
		projectCount: make(map[int]int),
		parallelism:  parallelism,
		threads:      make(map[int]bool),
	}
	for _, t := range tasks {
		load.occupy(t)
		if t.Edges.Sheep == nil {
			continue
		}
		// A rate-limit handoff follow-up (#675) runs on its provider_override,
		// so it occupies that provider's concurrency group, not the sheep's.
		provider := string(t.Edges.Sheep.Provider)
		if t.ProviderOverride != "" {
			provider = t.ProviderOverride
		}
		load.byGroup[groupKey(provider, t.Model)]++
	}
	return load, nil
}

// StatusToKorean converts task status to a display string.
func StatusToKorean(status task.Status) string {
	switch status {
	case task.StatusPending:
		return "pending"
	case task.StatusRunning:
		return "running"
	case task.StatusCompleted:
		return "completed"
	case task.StatusFailed:
		return "failed"
	case task.StatusStopped:
		return "stopped"
	default:
		return string(status)
	}
}

// RecoverStuckTasks marks running tasks as failed after abnormal termination.
// This should be called on startup.
//
// A "running" row is only failed when its owning process is actually gone. The
// owner_pid recorded by StartTask is checked against the live process table:
//   - owner is a *different*, still-alive process (e.g. the daemon, while a
//     separate CLI command runs recovery) → leave it untouched. Failing it here
//     is the false-"interrupted" bug that corrupted the queue.
//   - owner is this same process (graceful shutdown) or a dead/unknown PID →
//     genuinely orphaned, recover it.
//
// Linked issues are moved to failed so they are not left stuck at in_progress
// after a daemon crash (cascade cancel / restart path).
func RecoverStuckTasks() (int, error) {
	ctx := context.Background()
	client := db.Client()
	now := time.Now()
	selfPID := os.Getpid()

	running, err := client.Task.Query().
		Where(task.StatusEQ(task.StatusRunning)).
		All(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to query running tasks: %w", err)
	}

	runningCount := 0
	var recoveredIDs []int
	for _, t := range running {
		// Skip tasks still owned by a live, different process.
		if t.OwnerPid != 0 && t.OwnerPid != selfPID && daemon.IsLiveTaskOwner(t.OwnerPid) {
			continue
		}
		update := client.Task.UpdateOneID(t.ID).
			SetStatus(task.StatusFailed).
			SetError("interrupted due to abnormal termination").
			SetCompletedAt(now)
		// A start snapshot without an end snapshot means the daemon died before
		// finishCheckpoint could run. Record why so the diff UI does not show a
		// silently incomplete checkpoint.
		if (t.CheckpointStart != "" && t.CheckpointEnd == "") || incompleteBundleCheckpoint(t.RepositorySnapshots) {
			update = update.SetCheckpointError(
				appendCheckpointError(t.CheckpointError, "no end snapshot (daemon restarted)"))
		}
		_, err := update.Save(ctx)
		if err != nil {
			return runningCount, fmt.Errorf("failed to recover task #%d: %w", t.ID, err)
		}
		recoveredIDs = append(recoveredIDs, t.ID)
		runningCount++
	}
	syncIssuesFailedForTasks(recoveredIDs)
	// The daemon died before the task could merge its worktree: leave every
	// recovered thread whose worktree still holds changes pending (#18).
	markThreadsPendingForRecoveredWorktrees(ctx, recoveredIDs)

	return runningCount, nil
}

// CancelPendingTask cancels one pending task. The row becomes stopped with
// error "cancelled by user" so it matches queue clear / CancelPendingTasks.
// The update is predicated on status=pending so a concurrent StartTask
// wins and this write does not overwrite a running row.
func CancelPendingTask(id int) error {
	ctx := context.Background()
	client := db.Client()

	count, err := client.Task.Update().
		Where(task.ID(id), task.StatusEQ(task.StatusPending)).
		SetStatus(task.StatusStopped).
		SetError("cancelled by user").
		SetCompletedAt(time.Now()).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to cancel task: %w", err)
	}
	if count == 0 {
		t, getErr := GetTask(id)
		if getErr != nil {
			return getErr
		}
		return fmt.Errorf("task #%d is not pending (status: %s)", id, t.Status)
	}

	updateIssueStatusUnlessIssueStillActive(id, entIssue.StatusFailed)

	notifyTaskFinished(id)
	return nil
}

// taskRefDir returns a readable git folder that owns the task's checkpoint
// refs: its checkpoint folder when it still exists, otherwise its project
// folder (the common git dir holds refs of every worktree).
func taskRefDir(ctx context.Context, t *ent.Task) string {
	if dir := usableGitDir(ctx, t.CheckpointDir); dir != "" {
		return dir
	}
	if t.Edges.Project != nil {
		return usableGitDir(ctx, t.Edges.Project.Path)
	}
	return ""
}

func usableGitDir(ctx context.Context, dir string) string {
	if dir == "" {
		return ""
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return ""
	}
	if _, _, err := checkpoint.Probe(ctx, dir); err != nil {
		return ""
	}
	return dir
}

// DeleteTask removes a task row. The linked issue is synced to failed first —
// updateIssueStatusOnTaskComplete re-queries the task row, so it must run
// before the delete (afterwards the query would match 0 rows). The #626 guard
// applies here too: deleting one queued duplicate must not fail an issue that
// still has a live pending/running sibling.
func DeleteTask(id int) error {
	ctx := context.Background()
	client := db.Client()

	t, err := client.Task.Query().
		Where(task.ID(id)).
		WithIssue().
		WithProject().
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return fmt.Errorf("task #%d not found", id)
		}
		return fmt.Errorf("failed to query task: %w", err)
	}

	if t.Edges.Issue != nil {
		updateIssueStatusUnlessIssueStillActive(id, entIssue.StatusFailed)
		// Hook before the row disappears — notifyTaskFinished re-queries it.
		notifyTaskFinished(id)
	}

	// Remove the task's checkpoint refs before the row disappears. A worktree
	// task's folder may already be gone; the project folder still sees the same
	// refs in the shared git directory. A failure here must not block deletion;
	// the retention pruner will retry later.
	for _, dir := range taskRefDirs(ctx, t) {
		if err := checkpoint.DeleteTaskRefs(ctx, dir, id); err != nil {
			log.Printf("[queue] task #%d delete checkpoint refs in %s: %v", id, dir, err)
		}
	}

	if _, err := client.Task.Delete().
		Where(task.ID(id)).
		Exec(ctx); err != nil {
		return fmt.Errorf("failed to delete task: %w", err)
	}

	return nil
}

// CancelPendingTasks marks all pending tasks as stopped (cancelled).
func CancelPendingTasks() (int, error) {
	ctx := context.Background()
	client := db.Client()

	ids, err := taskIDsWhere(ctx, client, task.StatusEQ(task.StatusPending))
	if err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}

	count, err := client.Task.Update().
		Where(task.IDIn(ids...)).
		SetStatus(task.StatusStopped).
		SetError("cancelled by user").
		SetCompletedAt(time.Now()).
		Save(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to cancel pending tasks: %w", err)
	}
	syncIssuesFailedForTasks(ids)

	return count, nil
}

// CancelRunningTasks marks all running tasks as stopped (cancelled).
func CancelRunningTasks() (int, error) {
	ctx := context.Background()
	client := db.Client()

	ids, err := taskIDsWhere(ctx, client, task.StatusEQ(task.StatusRunning))
	if err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}

	count, err := client.Task.Update().
		Where(task.IDIn(ids...)).
		SetStatus(task.StatusStopped).
		SetError("cancelled by user").
		SetCompletedAt(time.Now()).
		Save(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to cancel running tasks: %w", err)
	}
	syncIssuesFailedForTasks(ids)

	return count, nil
}

// taskIDsWhere returns IDs of tasks matching the given predicates.
func taskIDsWhere(ctx context.Context, client *ent.Client, preds ...predicate.Task) ([]int, error) {
	rows, err := client.Task.Query().Where(preds...).Select(task.FieldID).All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to query task ids: %w", err)
	}
	ids := make([]int, 0, len(rows))
	for _, t := range rows {
		ids = append(ids, t.ID)
	}
	return ids, nil
}

// syncIssuesFailedForTasks moves linked issues to failed after bulk task
// cancel/recover. Bulk task updates skip StopTaskWithOutput/FailTask paths,
// so without this issues stay stuck at in_progress and cannot be re-run cleanly.
// It is also the wake-hook entry for bulk paths (#597): RecoverStuckTasks
// failures wake the shepherd, while user-cancel markers keep it asleep via
// isUserStopReason.
//
// The #626 guard runs per ID: an issue that still has a pending/running task
// (one that this bulk pass did not touch) keeps its status. Only when the last
// live task of the issue was cancelled/recovered does the issue move to failed.
func syncIssuesFailedForTasks(taskIDs []int) {
	for _, id := range taskIDs {
		updateIssueStatusUnlessIssueStillActive(id, entIssue.StatusFailed)
		notifyTaskFinished(id)
	}
}

// reHTTP429 matches 429 as a number of its own. A bare substring also hit task
// ids ("task #4290", "#429") and file names ("1429.txt").
var reHTTP429 = regexp.MustCompile(`(?:^|[^#\w])429\b`)

// IsRateLimitError checks if an error message indicates a rate limit.
func IsRateLimitError(errMsg string) bool {
	lower := strings.ToLower(errMsg)
	return strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "hit your limit") ||
		strings.Contains(lower, "hit your session limit") ||
		strings.Contains(lower, "session limit") ||
		reHTTP429.MatchString(lower) ||
		strings.Contains(lower, "too many requests") ||
		strings.Contains(lower, "limit exceeded")
}
