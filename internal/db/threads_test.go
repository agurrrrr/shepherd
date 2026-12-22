package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/spf13/viper"

	"github.com/agurrrrr/shepherd/ent"
	"github.com/agurrrrr/shepherd/ent/issue"
	"github.com/agurrrrr/shepherd/ent/project"
	"github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/ent/thread"
)

// upgradedDB is a database as an install from before threads looks right
// after the schema migration: the threads table is there but empty, tasks
// have no thread, and sheep still carry the removed session_id column.
func upgradedDB(t *testing.T) (*ent.Client, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "shepherd.db")
	sqlDB, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	client := ent.NewClient(ent.Driver(entsql.OpenDB("sqlite3", sqlDB)))
	if err := client.Schema.Create(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if _, err := sqlDB.Exec(`ALTER TABLE sheep ADD COLUMN session_id TEXT`); err != nil {
		t.Fatalf("add legacy column: %v", err)
	}
	return client, sqlDB
}

func TestMigrateThreads(t *testing.T) {
	ctx := context.Background()
	client, sqlDB := upgradedDB(t)
	workspace := t.TempDir()
	viper.Set("workspace_path", workspace)
	t.Cleanup(func() { viper.Set("workspace_path", nil) })

	alpha := client.Project.Create().SetName("alpha").SetPath("/ws/alpha").SaveX(ctx)
	beta := client.Project.Create().SetName("beta").SetPath("/ws/beta").SaveX(ctx)
	gamma := client.Project.Create().SetName("gamma").SetPath("/ws/gamma").SaveX(ctx)
	empty := client.Project.Create().SetName("empty").SetPath("/ws/empty").SaveX(ctx)
	ann := client.Sheep.Create().SetName("양순이").SetProvider("claude").SaveX(ctx)
	bob := client.Sheep.Create().SetName("양돌이").SetProvider("codex").SaveX(ctx)
	mgr := client.Sheep.Create().SetName("shepherd").SetProvider("claude").SaveX(ctx)
	for id, sid := range map[int]string{ann.ID: "sess-ann", bob.ID: "sess-bob", mgr.ID: "sess-mgr"} {
		if _, err := sqlDB.Exec(`UPDATE sheep SET session_id = ? WHERE id = ?`, sid, id); err != nil {
			t.Fatal(err)
		}
	}
	iss := client.Issue.Create().SetTitle("Fix login").SetProject(alpha).SaveX(ctx)
	idle := client.Issue.Create().SetTitle("Never run").SetProject(alpha).SaveX(ctx)

	at := func(minutes int) time.Time { return time.Now().Add(time.Duration(minutes) * time.Minute) }
	newTask := func(sh *ent.Sheep, p *ent.Project, started time.Time) *ent.Task {
		c := client.Task.Create().SetPrompt("p").SetStatus(task.StatusCompleted).SetStartedAt(started)
		if sh != nil {
			c = c.SetSheep(sh)
		}
		if p != nil {
			c = c.SetProject(p)
		}
		return c.SaveX(ctx)
	}
	// alpha: ann ran the latest task and nothing after it → alpha inherits
	// sess-ann. The issue task joins the issue's thread.
	issueTask := client.Task.Create().SetPrompt("issue").SetStatus(task.StatusCompleted).
		SetStartedAt(at(1)).SetSheep(bob).SetProject(alpha).SetIssue(iss).SaveX(ctx)
	alphaTask := newTask(ann, alpha, at(2))
	// beta's latest task is bob's, but bob ran gamma after it: his session is
	// gamma's conversation, so beta inherits nothing and gamma inherits it.
	betaTask := newTask(bob, beta, at(3))
	gammaTask := newTask(bob, gamma, at(4))
	// A shepherd task has no project and stays without a thread; the
	// manager's session was the shepherd's and moves to the shepherd thread.
	shepherdTask := newTask(mgr, nil, at(5))

	sessions, err := CaptureLegacySessions(ctx, sqlDB)
	if err != nil {
		t.Fatal(err)
	}
	m, err := MigrateThreads(ctx, sqlDB, sessions)
	if err != nil {
		t.Fatal(err)
	}
	want := ThreadMigration{IssueThreads: 1, DefaultThreads: 4, Inherited: 3, LinkedTasks: 4}
	if m != want {
		t.Errorf("first run = %+v, want %+v", m, want)
	}

	defaultOf := func(p *ent.Project) *ent.Thread {
		return client.Thread.Query().
			Where(thread.KindEQ(thread.KindDefault), thread.HasProjectWith(project.ID(p.ID))).
			OnlyX(ctx)
	}
	if th := defaultOf(alpha); th.SessionID != "sess-ann" || th.SessionProvider != "claude" || th.SessionDir != "/ws/alpha" {
		t.Errorf("alpha default thread = %+v, want ann's claude session in /ws/alpha", th)
	}
	if th := defaultOf(beta); th.SessionID != "" {
		t.Errorf("beta default thread took session %q, want none", th.SessionID)
	}
	if th := defaultOf(gamma); th.SessionID != "sess-bob" || th.SessionProvider != "codex" || th.SessionDir != "/ws/gamma" {
		t.Errorf("gamma default thread = %+v, want bob's codex session in /ws/gamma", th)
	}
	if th := defaultOf(empty); th.SessionID != "" {
		t.Errorf("empty project default thread took session %q", th.SessionID)
	}

	threadOf := func(tk *ent.Task) *ent.Thread {
		th, err := client.Task.Query().Where(task.ID(tk.ID)).QueryThread().Only(ctx)
		if err != nil {
			return nil
		}
		return th
	}
	if th := threadOf(issueTask); th == nil || th.Kind != thread.KindIssue || th.Title != "Fix login" {
		t.Errorf("issue task thread = %+v, want the issue's thread", th)
	}
	if client.Thread.Query().Where(thread.HasIssueWith(issue.ID(idle.ID))).ExistX(ctx) {
		t.Error("an issue without tasks got a thread")
	}
	for _, c := range []struct {
		tk *ent.Task
		p  *ent.Project
	}{{alphaTask, alpha}, {betaTask, beta}, {gammaTask, gamma}} {
		if th := threadOf(c.tk); th == nil || th.ID != defaultOf(c.p).ID {
			t.Errorf("task #%d thread = %+v, want %s's default thread", c.tk.ID, th, c.p.Name)
		}
	}
	if th := threadOf(shepherdTask); th != nil {
		t.Errorf("shepherd task joined thread %+v", th)
	}
	if th := client.Thread.Query().Where(thread.KindEQ(thread.KindShepherd)).OnlyX(ctx); th.SessionID != "sess-mgr" ||
		th.SessionProvider != "claude" || th.SessionDir != workspace {
		t.Errorf("shepherd thread = %+v, want the manager's claude session in the workspace", th)
	}

	var left int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM sheep WHERE session_id IS NOT NULL`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Errorf("sheep sessions left in the removed column = %d, want 0", left)
	}

	// Startup runs it every time: the second run must change nothing.
	sessions, err = CaptureLegacySessions(ctx, sqlDB)
	if err != nil {
		t.Fatal(err)
	}
	m, err = MigrateThreads(ctx, sqlDB, sessions)
	if err != nil {
		t.Fatal(err)
	}
	if m != (ThreadMigration{}) {
		t.Errorf("second run = %+v, want no change", m)
	}
	if n := client.Thread.Query().CountX(ctx); n != 6 {
		t.Errorf("threads after second run = %d, want 6", n)
	}
}

// The 0.5.0 migration creates a done issue's thread closed and an open
// issue's thread open (#45), so finished work does not pile up as tabs.
func TestMigrateThreadsDoneIssueThreadClosed(t *testing.T) {
	ctx := context.Background()
	client, sqlDB := upgradedDB(t)

	proj := client.Project.Create().SetName("alpha").SetPath("/ws/alpha").SaveX(ctx)
	doneIss := client.Issue.Create().SetTitle("Done work").SetProject(proj).
		SetStatus(issue.StatusDone).SaveX(ctx)
	openIss := client.Issue.Create().SetTitle("Open work").SetProject(proj).SaveX(ctx)
	for _, iss := range []*ent.Issue{doneIss, openIss} {
		client.Task.Create().SetPrompt("p").SetStatus(task.StatusCompleted).
			SetProject(proj).SetIssue(iss).SaveX(ctx)
	}

	if _, err := MigrateThreads(ctx, sqlDB, nil); err != nil {
		t.Fatal(err)
	}

	doneTh, err := client.Thread.Query().Where(thread.HasIssueWith(issue.ID(doneIss.ID))).Only(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if doneTh.Status != thread.StatusClosed || doneTh.ClosedAt == nil {
		t.Errorf("done issue thread = %+v, want status closed with closed_at", doneTh)
	}
	openTh, err := client.Thread.Query().Where(thread.HasIssueWith(issue.ID(openIss.ID))).Only(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if openTh.Status != thread.StatusOpen || openTh.ClosedAt != nil {
		t.Errorf("open issue thread = %+v, want status open without closed_at", openTh)
	}
}

// A fresh database has no sheep.session_id column and nothing to migrate.
func TestCaptureLegacySessionsWithoutColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new.db")
	sqlDB, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	client := ent.NewClient(ent.Driver(entsql.OpenDB("sqlite3", sqlDB)))
	if err := client.Schema.Create(context.Background()); err != nil {
		t.Fatal(err)
	}
	sessions, err := CaptureLegacySessions(context.Background(), sqlDB)
	if err != nil || sessions != nil {
		t.Errorf("sessions = %v, err = %v; want none", sessions, err)
	}
}
