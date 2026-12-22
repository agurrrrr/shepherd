package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/names"
)

// LegacySession is the provider session a sheep held before sessions moved
// from sheep to threads, with the project it belongs to. ProjectID 0 is the
// shepherd's (목자) command session.
type LegacySession struct {
	ProjectID int
	SessionID string
	Provider  string
	Dir       string // the directory the session ran in
}

// CaptureLegacySessions reads the removed sheep.session_id before
// ent.Schema.Create runs, whose table rebuild can drop the column. A session
// goes to a project when its sheep ran that project's most recent task and
// that task is also the sheep's own most recent one: a sheep whose last task
// was in another project holds that project's conversation, not this one's.
// A database without the column (fresh or already migrated) has none.
func CaptureLegacySessions(ctx context.Context, sqlDB *sql.DB) ([]LegacySession, error) {
	if sqlDB == nil {
		return nil, nil
	}
	hasColumn, err := columnExists(ctx, sqlDB, "sheep", "session_id")
	if err != nil {
		return nil, err
	}
	if !hasColumn {
		return nil, nil
	}

	rows, err := sqlDB.QueryContext(ctx, `
		SELECT p.id, s.session_id, s.provider, p.path
		  FROM projects p
		  JOIN sheep s ON s.id = (
		       SELECT t.sheep_tasks FROM tasks t
		        WHERE t.project_tasks = p.id AND t.sheep_tasks IS NOT NULL AND t.started_at IS NOT NULL
		        ORDER BY t.started_at DESC, t.id DESC LIMIT 1)
		 WHERE s.session_id IS NOT NULL AND s.session_id != ''
		   AND p.id = (
		       SELECT t.project_tasks FROM tasks t
		        WHERE t.sheep_tasks = s.id AND t.started_at IS NOT NULL
		        ORDER BY t.started_at DESC, t.id DESC LIMIT 1)`)
	if err != nil {
		return nil, fmt.Errorf("thread migration: read sheep sessions: %w", err)
	}
	defer rows.Close()

	var sessions []LegacySession
	for rows.Next() {
		var ls LegacySession
		if err := rows.Scan(&ls.ProjectID, &ls.SessionID, &ls.Provider, &ls.Dir); err != nil {
			return nil, fmt.Errorf("thread migration: scan sheep session: %w", err)
		}
		sessions = append(sessions, ls)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("thread migration: read sheep sessions rows: %w", err)
	}

	shepherd, err := legacyShepherdSession(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	if shepherd != nil {
		sessions = append(sessions, *shepherd)
	}
	return sessions, nil
}

// legacyShepherdSession reads the manager sheep's session when its latest
// task was shepherd work (no project): that is the conversation the
// shepherd's commands resumed, run in workspace_path.
func legacyShepherdSession(ctx context.Context, sqlDB *sql.DB) (*LegacySession, error) {
	workspace, err := config.ValidateWorkspacePath(config.GetString("workspace_path"))
	if err != nil || workspace == "" {
		return nil, nil
	}
	ls := LegacySession{Dir: workspace}
	err = sqlDB.QueryRowContext(ctx, `
		SELECT s.session_id, s.provider
		  FROM sheep s
		 WHERE s.name = ? AND s.session_id IS NOT NULL AND s.session_id != ''
		   AND (SELECT t.project_tasks IS NULL FROM tasks t
		         WHERE t.sheep_tasks = s.id AND t.started_at IS NOT NULL
		         ORDER BY t.started_at DESC, t.id DESC LIMIT 1)`,
		names.ManagerName).Scan(&ls.SessionID, &ls.Provider)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("thread migration: read shepherd session: %w", err)
	}
	return &ls, nil
}

// ThreadMigration counts what MigrateThreads changed.
type ThreadMigration struct {
	IssueThreads   int // issue threads created
	DefaultThreads int // default threads created
	Inherited      int // default or shepherd threads that took over a sheep's session
	LinkedTasks    int // tasks attached to a thread
}

// MigrateThreads gives existing installs their threads (#15), in one
// transaction:
//   - every issue that has tasks without a thread gets its thread (titled
//     after the issue), and those tasks join it; a done issue's thread is
//     created closed (#45);
//   - every project gets its default thread; a project in sessions hands the
//     sheep's session to it, so the first task after the upgrade continues
//     the conversation;
//   - every other project task joins its project's default thread;
//   - the manager sheep's session, when it was the shepherd's, moves to the
//     shepherd thread;
//   - the sessions left in the removed sheep.session_id column are emptied.
//
// Tasks without a project (shepherd work) stay without a thread. The work is
// a few set-based statements, so a large task history does not stall startup,
// and running it again changes nothing: it only fills what is missing.
func MigrateThreads(ctx context.Context, sqlDB *sql.DB, sessions []LegacySession) (ThreadMigration, error) {
	var m ThreadMigration
	if sqlDB == nil {
		return m, nil
	}
	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return m, fmt.Errorf("thread migration: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now()

	exec := func(what, query string, args ...any) (int, error) {
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return 0, fmt.Errorf("thread migration: %s: %w", what, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("thread migration: %s: %w", what, err)
		}
		return int(n), nil
	}

	// A done issue's thread starts closed (#45): finished work must not pile
	// up as open tabs. Open issues keep their thread open.
	if m.IssueThreads, err = exec("create issue threads", `
		INSERT INTO threads (title, kind, status, closed_at, merge_state, created_at, updated_at, project_threads, issue_thread)
		SELECT i.title, 'issue',
		       CASE WHEN i.status = 'done' THEN 'closed' ELSE 'open' END,
		       CASE WHEN i.status = 'done' THEN ? END,
		       'none', ?, ?, i.project_issues, i.id
		  FROM issues i
		 WHERE EXISTS (SELECT 1 FROM tasks t WHERE t.issue_tasks = i.id AND t.thread_tasks IS NULL)
		   AND NOT EXISTS (SELECT 1 FROM threads th WHERE th.issue_thread = i.id)`,
		now, now, now); err != nil {
		return m, err
	}
	issueLinked, err := exec("link issue tasks", `
		UPDATE tasks
		   SET thread_tasks = (SELECT th.id FROM threads th WHERE th.issue_thread = tasks.issue_tasks)
		 WHERE thread_tasks IS NULL AND issue_tasks IS NOT NULL`)
	if err != nil {
		return m, err
	}

	missing, err := projectsWithoutDefaultThread(ctx, tx)
	if err != nil {
		return m, err
	}
	bySession := make(map[int]LegacySession, len(sessions))
	for _, ls := range sessions {
		bySession[ls.ProjectID] = ls
	}
	for _, projectID := range missing {
		var sid, provider, dir sql.NullString
		if ls, ok := bySession[projectID]; ok {
			sid = sql.NullString{String: ls.SessionID, Valid: true}
			provider = sql.NullString{String: ls.Provider, Valid: true}
			dir = sql.NullString{String: ls.Dir, Valid: true}
			m.Inherited++
		}
		if _, err := exec("create default thread", `
			INSERT INTO threads (title, kind, status, merge_state, created_at, updated_at, project_threads,
			                     session_id, session_provider, session_dir)
			VALUES ('', 'default', 'open', 'none', ?, ?, ?, ?, ?, ?)`,
			now, now, projectID, sid, provider, dir); err != nil {
			return m, err
		}
		m.DefaultThreads++
	}
	defaultLinked, err := exec("link project tasks", `
		UPDATE tasks
		   SET thread_tasks = (SELECT th.id FROM threads th WHERE th.project_threads = tasks.project_tasks AND th.kind = 'default')
		 WHERE thread_tasks IS NULL AND project_tasks IS NOT NULL`)
	if err != nil {
		return m, err
	}
	m.LinkedTasks = issueLinked + defaultLinked

	if ls, ok := bySession[0]; ok {
		n, err := exec("create shepherd thread", `
			INSERT INTO threads (title, kind, status, merge_state, created_at, updated_at,
			                     session_id, session_provider, session_dir)
			SELECT '', 'shepherd', 'open', 'none', ?, ?, ?, ?, ?
			 WHERE NOT EXISTS (SELECT 1 FROM threads WHERE kind = 'shepherd')`,
			now, now, ls.SessionID, ls.Provider, ls.Dir)
		if err != nil {
			return m, err
		}
		m.Inherited += n
	}

	// The schema migration keeps the removed column. Empty it, so a later
	// startup cannot hand an old session to a project whose default thread
	// does not exist yet.
	hasColumn, err := columnExists(ctx, tx, "sheep", "session_id")
	if err != nil {
		return m, err
	}
	if hasColumn {
		if _, err := exec("clear sheep sessions", `UPDATE sheep SET session_id = NULL WHERE session_id IS NOT NULL`); err != nil {
			return m, err
		}
	}

	if err := tx.Commit(); err != nil {
		return m, fmt.Errorf("thread migration: commit: %w", err)
	}
	return m, nil
}

func projectsWithoutDefaultThread(ctx context.Context, tx *sql.Tx) ([]int, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT p.id FROM projects p
		 WHERE NOT EXISTS (SELECT 1 FROM threads th WHERE th.project_threads = p.id AND th.kind = 'default')
		 ORDER BY p.id`)
	if err != nil {
		return nil, fmt.Errorf("thread migration: read projects: %w", err)
	}
	defer rows.Close()
	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("thread migration: scan project: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("thread migration: read projects rows: %w", err)
	}
	return ids, nil
}
