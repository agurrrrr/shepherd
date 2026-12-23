package queue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/agurrrrr/shepherd/ent"
	entIssue "github.com/agurrrrr/shepherd/ent/issue"
	"github.com/agurrrrr/shepherd/ent/project"
	"github.com/agurrrrr/shepherd/ent/schedule"
	"github.com/agurrrrr/shepherd/ent/sheep"
	"github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/ent/thread"
)

// ErrInvalidThread means a new task names a thread it may not join: the
// thread does not exist, belongs to another project, or is closed. API
// handlers answer it with 400.
var ErrInvalidThread = errors.New("invalid thread")

// ThreadEvent describes a thread that was created or changed. It feeds the
// thread_created and thread_updated SSE events (server.go).
type ThreadEvent struct {
	ThreadID    int
	ProjectName string
	Title       string
	Status      string // open | closed
	Kind        string // set on creation events only
}

// threadEventHooks are installed by the daemon (server) so SSE subscribers
// see thread events. CLI processes and tests leave them nil, so thread
// changes stay silent there.
var (
	threadCreatedHook func(ThreadEvent)
	threadUpdatedHook func(ThreadEvent)
)

// SetThreadEventHooks installs the thread event hooks. Call with nils to
// remove them (tests).
func SetThreadEventHooks(created, updated func(ThreadEvent)) {
	threadCreatedHook = created
	threadUpdatedHook = updated
}

// emitThreadCreated announces a freshly created thread. The project-less
// shepherd thread is internal and never announced.
func emitThreadCreated(client *ent.Client, th *ent.Thread) {
	if threadCreatedHook == nil || th.Kind == thread.KindShepherd {
		return
	}
	projectName := ""
	if p, err := th.QueryProject().Only(context.Background()); err == nil {
		projectName = p.Name
	}
	threadCreatedHook(ThreadEvent{
		ThreadID:    th.ID,
		ProjectName: projectName,
		Title:       th.Title,
		Status:      string(th.Status),
		Kind:        string(th.Kind),
	})
}

// NotifyThreadUpdated announces the current state of a thread after a change
// (title, open/closed). Callers: the thread API handlers and the schedule
// thread reopen. It is a no-op when no hook is installed, the thread is gone,
// or the thread is the project-less shepherd thread.
func NotifyThreadUpdated(ctx context.Context, client *ent.Client, threadID int) {
	if threadUpdatedHook == nil {
		return
	}
	th, err := client.Thread.Query().Where(thread.ID(threadID)).WithProject().Only(ctx)
	if err != nil || th.Kind == thread.KindShepherd {
		return
	}
	projectName := ""
	if th.Edges.Project != nil {
		projectName = th.Edges.Project.Name
	}
	threadUpdatedHook(ThreadEvent{
		ThreadID:    th.ID,
		ProjectName: projectName,
		Title:       th.Title,
		Status:      string(th.Status),
	})
}

// ThreadSel says which thread a new project task joins. The zero value means
// the project's default thread.
type ThreadSel struct {
	ThreadID   int // an explicit thread (thread_id)
	ScheduleID int // the thread of the schedule that created the task
}

// taskThread is everything that decides the thread of a new task.
type taskThread struct {
	ProjectID int
	IssueID   int
	ThreadSel
}

// resolveThread decides the thread a new task joins. Every task-creating
// function goes through it, in this order:
//
//   - an explicit thread (thread_id, or the original task's thread for
//     retries and handoff follow-ups): that thread, refused with
//     ErrInvalidThread when it is closed or in another project;
//   - an issue task: the issue's thread, created on first use and reopened
//     when the user closed it;
//   - a schedule task: the schedule's thread, created on first use and
//     reopened when the user closed it;
//   - any other project task: the project's default thread, created on
//     first use.
//
// A task without a project (shepherd work) has no thread: 0.
func resolveThread(ctx context.Context, client *ent.Client, in taskThread) (int, error) {
	switch {
	case in.ThreadID > 0:
		return checkThread(ctx, client, in.ThreadID, in.ProjectID)
	case in.IssueID > 0:
		return issueThread(ctx, client, in.IssueID)
	case in.ProjectID == 0:
		return 0, nil
	case in.ScheduleID > 0:
		return scheduleThread(ctx, client, in.ScheduleID)
	default:
		return DefaultThread(ctx, client, in.ProjectID)
	}
}

func checkThread(ctx context.Context, client *ent.Client, threadID, projectID int) (int, error) {
	th, err := client.Thread.Query().
		Where(thread.ID(threadID)).
		WithProject(func(q *ent.ProjectQuery) { q.Select(project.FieldID) }).
		Only(ctx)
	if ent.IsNotFound(err) {
		return 0, fmt.Errorf("%w: thread #%d not found", ErrInvalidThread, threadID)
	}
	if err != nil {
		return 0, fmt.Errorf("failed to load thread #%d: %w", threadID, err)
	}
	if th.Edges.Project == nil || th.Edges.Project.ID != projectID {
		return 0, fmt.Errorf("%w: thread #%d belongs to another project", ErrInvalidThread, threadID)
	}
	if th.Status == thread.StatusClosed {
		return 0, fmt.Errorf("%w: thread #%d is closed", ErrInvalidThread, threadID)
	}
	return th.ID, nil
}

func issueThread(ctx context.Context, client *ent.Client, issueID int) (int, error) {
	id, err := getOrCreateThread(ctx, client,
		func() (*ent.Thread, error) {
			return client.Thread.Query().Where(thread.HasIssueWith(entIssue.ID(issueID))).Only(ctx)
		},
		func() (*ent.Thread, error) {
			iss, err := client.Issue.Query().
				Where(entIssue.ID(issueID)).
				WithProject(func(q *ent.ProjectQuery) { q.Select(project.FieldID) }).
				Only(ctx)
			if err != nil {
				return nil, fmt.Errorf("failed to load issue #%d: %w", issueID, err)
			}
			return client.Thread.Create().
				SetKind(thread.KindIssue).
				SetTitle(iss.Title).
				SetProjectID(iss.Edges.Project.ID).
				SetIssueID(iss.ID).
				Save(ctx)
		})
	if err != nil {
		return 0, err
	}
	if err := reopenThread(ctx, client, id); err != nil {
		return 0, err
	}
	NotifyThreadUpdated(ctx, client, id)
	return id, nil
}

func scheduleThread(ctx context.Context, client *ent.Client, scheduleID int) (int, error) {
	id, err := getOrCreateThread(ctx, client,
		func() (*ent.Thread, error) {
			return client.Thread.Query().Where(thread.HasScheduleWith(schedule.ID(scheduleID))).Only(ctx)
		},
		func() (*ent.Thread, error) {
			sch, err := client.Schedule.Query().
				Where(schedule.ID(scheduleID)).
				WithProject(func(q *ent.ProjectQuery) { q.Select(project.FieldID) }).
				Only(ctx)
			if err != nil {
				return nil, fmt.Errorf("failed to load schedule #%d: %w", scheduleID, err)
			}
			return client.Thread.Create().
				SetKind(thread.KindSchedule).
				SetTitle(sch.Name).
				SetProjectID(sch.Edges.Project.ID).
				SetScheduleID(sch.ID).
				Save(ctx)
		})
	if err != nil {
		return 0, err
	}
	if err := reopenThread(ctx, client, id); err != nil {
		return 0, err
	}
	NotifyThreadUpdated(ctx, client, id)
	return id, nil
}

// reopenThread reopens a thread the user closed, so the next task of its
// issue or schedule continues the same conversation. A no-op when the thread
// is already open.
func reopenThread(ctx context.Context, client *ent.Client, id int) error {
	if _, err := client.Thread.Update().
		Where(thread.ID(id), thread.StatusEQ(thread.StatusClosed)).
		SetStatus(thread.StatusOpen).
		ClearClosedAt().
		Save(ctx); err != nil {
		return fmt.Errorf("failed to reopen thread #%d: %w", id, err)
	}
	return nil
}

// DefaultThread returns the project's default thread, creating it on first
// use.
func DefaultThread(ctx context.Context, client *ent.Client, projectID int) (int, error) {
	return getOrCreateThread(ctx, client,
		func() (*ent.Thread, error) {
			return client.Thread.Query().
				Where(thread.KindEQ(thread.KindDefault), thread.HasProjectWith(project.ID(projectID))).
				Only(ctx)
		},
		func() (*ent.Thread, error) {
			return client.Thread.Create().
				SetKind(thread.KindDefault).
				SetProjectID(projectID).
				Save(ctx)
		})
}

// getOrCreateThread returns the thread find locates, creating it when there is
// none. Two concurrent callers may both miss; the unique index on the owner
// (issue, schedule, or the project's default) rejects the second insert, and
// that caller reads the winner's row.
func getOrCreateThread(ctx context.Context, client *ent.Client, find, create func() (*ent.Thread, error)) (int, error) {
	for attempt := 0; ; attempt++ {
		th, err := find()
		if err == nil {
			return th.ID, nil
		}
		if !ent.IsNotFound(err) {
			return 0, fmt.Errorf("failed to find thread: %w", err)
		}
		th, err = create()
		if err == nil {
			emitThreadCreated(client, th)
			return th.ID, nil
		}
		if attempt > 0 || !ent.IsConstraintError(err) {
			return 0, fmt.Errorf("failed to create thread: %w", err)
		}
	}
}

// shepherdThread returns the shepherd's thread, creating it on first use.
func shepherdThread(ctx context.Context, client *ent.Client) (int, error) {
	return getOrCreateThread(ctx, client,
		func() (*ent.Thread, error) {
			return client.Thread.Query().Where(thread.KindEQ(thread.KindShepherd)).Only(ctx)
		},
		func() (*ent.Thread, error) {
			return client.Thread.Create().SetKind(thread.KindShepherd).Save(ctx)
		})
}

// sessionThread returns the thread whose session a run of the task resumes
// and updates: the task's own thread, or the shepherd thread for a shepherd
// command. Other shepherd tasks (review, patrol) have none and always start
// a fresh session.
func sessionThread(ctx context.Context, client *ent.Client, taskID int, shepherdKind string) (int, error) {
	if shepherdKind == "command" {
		return shepherdThread(ctx, client)
	}
	id, err := client.Task.Query().Where(task.ID(taskID)).QueryThread().OnlyID(ctx)
	if ent.IsNotFound(err) {
		return 0, nil
	}
	return id, err
}

// CreateChatThread opens a new conversation in the project.
func CreateChatThread(ctx context.Context, client *ent.Client, projectID int, title string) (*ent.Thread, error) {
	th, err := client.Thread.Create().
		SetKind(thread.KindChat).
		SetTitle(title).
		SetProjectID(projectID).
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create thread: %w", err)
	}
	emitThreadCreated(client, th)
	return th, nil
}

// ErrThreadNotClosable is returned by CloseThread for a default or shepherd
// thread, an issue thread whose issue still exists, or a thread with a
// pending or running task.
var ErrThreadNotClosable = errors.New("thread cannot be closed")

// CloseThread closes a thread. Default and shepherd threads stay open: every
// task without a thread and every shepherd command must have one. An issue
// thread stays open while its issue exists; once the issue is deleted the
// remaining thread can be closed and deleted like a chat thread. A thread
// with a pending or running task stays open too.
func CloseThread(ctx context.Context, client *ent.Client, th *ent.Thread) error {
	return closeThread(ctx, client, th, false)
}

func closeThread(ctx context.Context, client *ent.Client, th *ent.Thread, closingDoneIssue bool) error {
	if th.Kind == thread.KindDefault || th.Kind == thread.KindShepherd {
		return fmt.Errorf("%w: a %s thread stays open", ErrThreadNotClosable, th.Kind)
	}
	if th.Kind == thread.KindIssue && !closingDoneIssue {
		alive, err := client.Thread.Query().
			Where(thread.ID(th.ID), thread.HasIssue()).
			Exist(ctx)
		if err != nil {
			return fmt.Errorf("failed to check the issue of thread #%d: %w", th.ID, err)
		}
		if alive {
			return fmt.Errorf("%w: an issue thread stays open", ErrThreadNotClosable)
		}
	}
	n, err := client.Thread.Update().
		Where(
			thread.ID(th.ID),
			thread.Not(thread.HasTasksWith(task.StatusIn(task.StatusPending, task.StatusRunning))),
		).
		SetStatus(thread.StatusClosed).
		SetClosedAt(time.Now()).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to close thread #%d: %w", th.ID, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: thread #%d has a pending or running task", ErrThreadNotClosable, th.ID)
	}
	return nil
}

// CloseIssueThread closes an issue's thread when the issue reaches done
// (#45), so finished work does not pile up as open tabs. Best effort: an
// issue without a thread has nothing to close, and a thread with a pending
// or running task stays open.
func CloseIssueThread(ctx context.Context, client *ent.Client, issueID int) error {
	th, err := client.Thread.Query().
		Where(thread.HasIssueWith(entIssue.ID(issueID))).
		Only(ctx)
	if ent.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to find the thread of issue #%d: %w", issueID, err)
	}
	return closeThread(ctx, client, th, true)
}

// LastThreadSheep returns the name of the sheep that started the most recent
// task of the thread, or "" when no task of the thread has run yet.
func LastThreadSheep(ctx context.Context, client *ent.Client, threadID int) string {
	t, err := client.Task.Query().
		Where(
			task.HasThreadWith(thread.ID(threadID)),
			task.StartedAtNotNil(),
			task.HasSheep(),
		).
		WithSheep().
		Order(ent.Desc(task.FieldStartedAt), ent.Desc(task.FieldID)).
		First(ctx)
	if err != nil || t.Edges.Sheep == nil {
		return ""
	}
	return t.Edges.Sheep.Name
}

// inheritedThread is the thread input of a task that continues t (retry,
// retry-from, handoff follow-up): t's own thread. A task of an issue whose
// thread is that issue's joins by issue instead, so a thread the user closed
// reopens rather than failing the closed-thread check (#45). A t without one
// (a shepherd task) falls back to the regular rules, which give it no thread.
func inheritedThread(t *ent.Task) taskThread {
	in := taskThread{}
	if t.Edges.Project != nil {
		in.ProjectID = t.Edges.Project.ID
	}
	ownIssueThread := t.Edges.Issue != nil && t.Edges.Thread != nil && t.Edges.Thread.Kind == thread.KindIssue
	if t.Edges.Thread != nil && !ownIssueThread {
		in.ThreadID = t.Edges.Thread.ID
	}
	if t.Edges.Issue != nil {
		in.IssueID = t.Edges.Issue.ID
	}
	return in
}

// ThreadSummary is one row of a project's thread list.
type ThreadSummary struct {
	Thread        *ent.Thread
	IssueID       int // 0 unless the thread is an issue's
	ScheduleID    int // 0 unless the thread is a schedule's
	LastActivity  time.Time
	RunningTaskID int    // 0 when no task of the thread is running
	RunningSheep  string // sheep of the running task
	PendingCount  int
	// Wait is why the thread's next pending task waits, as the latest
	// dispatch tick saw it; nil when the thread has no pending task or the
	// dispatcher has not looked at it yet.
	Wait *Wait
}

// ListThreads returns every thread of the project, oldest first, with what
// each is doing: the running task and its sheep, the pending task count and
// why the next one waits, and the time of the latest activity (the newest
// task's last timestamp, or the thread's creation when it has no task yet).
//
// The three listings answer three callers:
//
//	// Worktree cleanup, the CLI, the Task History filter: everything.
//	all, err := queue.ListThreads(ctx, client, projectID)
//
//	// The tab row the project screen opens with, plus the threads the
//	// user asked for (a ?thread= link, a pick from the conversation list).
//	tabs, err := queue.ListActiveThreads(ctx, client, projectID, []int{57})
//
//	// One page of the conversation list, most recently active first.
//	page, total, err := queue.ListThreadPage(ctx, client, projectID,
//		queue.ThreadPage{Query: "login", Limit: 30})
func ListThreads(ctx context.Context, client *ent.Client, projectID int) ([]ThreadSummary, error) {
	threads, err := withOwners(projectThreads(client, projectID)).Order(ent.Asc(thread.FieldID)).All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list threads: %w", err)
	}
	activity, err := lastActivity(ctx, client, projectThreadIDs, projectID)
	if err != nil {
		return nil, err
	}
	active, err := activeTasks(ctx, client, projectID)
	if err != nil {
		return nil, err
	}
	return summarize(threads, activity, active), nil
}

// ListActiveThreads returns the threads that are tabs without the user asking
// for them, oldest first: the default thread, threads with a running or
// pending task, and threads whose merge waits for the user (merge state
// pending or conflict). Threads named in include join the list whatever their
// state; ids outside the project are ignored.
func ListActiveThreads(ctx context.Context, client *ent.Client, projectID int, include []int) ([]ThreadSummary, error) {
	active, err := activeTasks(ctx, client, projectID)
	if err != nil {
		return nil, err
	}
	ids := append([]int{}, include...)
	for _, t := range active {
		ids = append(ids, t.Edges.Thread.ID)
	}
	threads, err := withOwners(projectThreads(client, projectID)).
		Where(thread.Or(
			thread.KindEQ(thread.KindDefault),
			thread.MergeStateIn(thread.MergeStatePending, thread.MergeStateConflict),
			thread.IDIn(ids...),
		)).
		Order(ent.Asc(thread.FieldID)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list active threads: %w", err)
	}
	activity, err := lastActivityOf(ctx, client, threads)
	if err != nil {
		return nil, err
	}
	return summarize(threads, activity, active), nil
}

// ThreadPage selects one page of a project's conversation list.
type ThreadPage struct {
	Query  string // keeps threads whose title contains it, or whose issue has this number
	Limit  int
	Offset int
}

// ListThreadPage returns one page of the project's threads, most recently
// active first, and the number of threads the query matches.
func ListThreadPage(ctx context.Context, client *ent.Client, projectID int, page ThreadPage) ([]ThreadSummary, int, error) {
	matching := projectThreads(client, projectID)
	if q := strings.TrimSpace(page.Query); q != "" {
		match := thread.TitleContainsFold(q)
		if n, err := strconv.Atoi(strings.TrimPrefix(q, "#")); err == nil {
			match = thread.Or(match, thread.HasIssueWith(entIssue.ID(n)))
		}
		matching = matching.Where(match)
	}
	candidates, err := matching.Select(thread.FieldID, thread.FieldCreatedAt).All(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list threads: %w", err)
	}
	activity, err := lastActivity(ctx, client, projectThreadIDs, projectID)
	if err != nil {
		return nil, 0, err
	}
	lastOf := func(th *ent.Thread) time.Time {
		if last, ok := activity[th.ID]; ok {
			return last
		}
		return th.CreatedAt
	}
	sort.Slice(candidates, func(i, j int) bool {
		a, b := lastOf(candidates[i]), lastOf(candidates[j])
		if !a.Equal(b) {
			return a.After(b)
		}
		return candidates[i].ID > candidates[j].ID
	})
	total := len(candidates)
	candidates = candidates[min(page.Offset, total):min(page.Offset+page.Limit, total)]
	ids := make([]int, len(candidates))
	position := make(map[int]int, len(candidates))
	for i, th := range candidates {
		ids[i] = th.ID
		position[th.ID] = i
	}
	threads, err := withOwners(client.Thread.Query().Where(thread.IDIn(ids...))).All(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list threads: %w", err)
	}
	sort.Slice(threads, func(i, j int) bool { return position[threads[i].ID] < position[threads[j].ID] })
	active, err := activeTasks(ctx, client, projectID)
	if err != nil {
		return nil, 0, err
	}
	return summarize(threads, activity, active), total, nil
}

// GetThreadSummary returns one project thread with what it is doing; its
// project edge is loaded. A missing thread, or one without a project (the
// shepherd's), is an ent.NotFoundError.
func GetThreadSummary(ctx context.Context, client *ent.Client, threadID int) (ThreadSummary, error) {
	th, err := withOwners(client.Thread.Query().Where(thread.ID(threadID), thread.HasProject())).
		WithProject().
		Only(ctx)
	if err != nil {
		return ThreadSummary{}, err
	}
	threads := []*ent.Thread{th}
	activity, err := lastActivityOf(ctx, client, threads)
	if err != nil {
		return ThreadSummary{}, err
	}
	active, err := activeTasks(ctx, client, th.Edges.Project.ID)
	if err != nil {
		return ThreadSummary{}, err
	}
	return summarize(threads, activity, active)[0], nil
}

func projectThreads(client *ent.Client, projectID int) *ent.ThreadQuery {
	return client.Thread.Query().Where(thread.HasProjectWith(project.ID(projectID)))
}

func withOwners(q *ent.ThreadQuery) *ent.ThreadQuery {
	return q.
		WithIssue(func(q *ent.IssueQuery) { q.Select(entIssue.FieldID) }).
		WithSchedule(func(q *ent.ScheduleQuery) { q.Select(schedule.FieldID) })
}

// activeTasks returns the project's pending and running tasks with their
// thread and sheep.
func activeTasks(ctx context.Context, client *ent.Client, projectID int) ([]*ent.Task, error) {
	active, err := client.Task.Query().
		Where(
			task.HasThreadWith(thread.HasProjectWith(project.ID(projectID))),
			task.StatusIn(task.StatusPending, task.StatusRunning),
		).
		Select(task.FieldStatus).
		WithThread(func(q *ent.ThreadQuery) { q.Select(thread.FieldID) }).
		WithSheep(func(q *ent.SheepQuery) { q.Select(sheep.FieldName) }).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to read active thread tasks: %w", err)
	}
	return active, nil
}

// projectThreadIDs is the lastActivity thread set "every thread of project ?".
const projectThreadIDs = "SELECT id FROM threads WHERE project_threads = ?"

// lastActivityOf is lastActivity for exactly the given threads.
func lastActivityOf(ctx context.Context, client *ent.Client, threads []*ent.Thread) (map[int]time.Time, error) {
	if len(threads) == 0 {
		return nil, nil
	}
	ids := make([]any, len(threads))
	for i, th := range threads {
		ids[i] = th.ID
	}
	return lastActivity(ctx, client, strings.Repeat(", ?", len(ids))[2:], ids...)
}

// lastActivity returns, per thread that has tasks, the last timestamp of its
// newest task. threadIDs is the SQL thread set to cover: a placeholder list
// or projectThreadIDs.
//
// The task times are stored after tasks.output, so reading them from the
// table walks the overflow pages of the whole output log. INDEXED BY keeps
// the read inside the covering index task_dashboard (ent/schema/task.go);
// SQLite picks task_by_thread and the table when left to choose. With a
// lone MAX(), SQLite takes the bare columns from the row that holds it.
func lastActivity(ctx context.Context, client *ent.Client, threadIDs string, args ...any) (map[int]time.Time, error) {
	rows, err := client.QueryContext(ctx, `
		SELECT thread_tasks, MAX(id), created_at, started_at, completed_at
		  FROM tasks INDEXED BY task_dashboard
		 WHERE thread_tasks IN (`+threadIDs+`)
		 GROUP BY thread_tasks`, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to read latest thread tasks: %w", err)
	}
	defer rows.Close()
	out := map[int]time.Time{}
	for rows.Next() {
		var threadID, taskID int
		var created time.Time
		var started, completed sql.NullTime
		if err := rows.Scan(&threadID, &taskID, &created, &started, &completed); err != nil {
			return nil, fmt.Errorf("failed to read latest thread tasks: %w", err)
		}
		last := created
		for _, ts := range []sql.NullTime{started, completed} {
			if ts.Valid && ts.Time.After(last) {
				last = ts.Time
			}
		}
		out[threadID] = last
	}
	return out, rows.Err()
}

// summarize joins the threads, in the given order, with their last activity
// and the project's active (pending and running) tasks.
func summarize(threads []*ent.Thread, activity map[int]time.Time, active []*ent.Task) []ThreadSummary {
	out := make([]ThreadSummary, len(threads))
	index := make(map[int]int, len(threads))
	for i, th := range threads {
		index[th.ID] = i
		out[i] = ThreadSummary{Thread: th, LastActivity: th.CreatedAt}
		if th.Edges.Issue != nil {
			out[i].IssueID = th.Edges.Issue.ID
		}
		if th.Edges.Schedule != nil {
			out[i].ScheduleID = th.Edges.Schedule.ID
		}
		if last, ok := activity[th.ID]; ok {
			out[i].LastActivity = last
		}
	}
	for _, t := range active {
		i, listed := index[t.Edges.Thread.ID]
		if !listed {
			continue
		}
		row := &out[i]
		if t.Status == task.StatusPending {
			row.PendingCount++
			if w, ok := threadWait(row.Thread.ID); ok && w.TaskID == t.ID {
				row.Wait = &w
			}
			continue
		}
		row.RunningTaskID = t.ID
		if t.Edges.Sheep != nil {
			row.RunningSheep = t.Edges.Sheep.Name
		}
	}
	return out
}
