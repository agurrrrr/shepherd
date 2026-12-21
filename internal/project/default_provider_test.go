package project

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	entsql "entgo.io/ent/dialect/sql"
	_ "modernc.org/sqlite"

	"github.com/agurrrrr/shepherd/ent"
	"github.com/agurrrrr/shepherd/ent/sheep"
	"github.com/agurrrrr/shepherd/internal/db"
)

// legacyDB builds a temp SQLite database with the current schema, then adds
// the removed sheep.project_sheep column so the legacy migration can be
// exercised at bootstrap.
func legacyDB(t *testing.T) (*ent.Client, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "shepherd.db")
	sqlDB, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if _, err := sqlDB.Exec(`PRAGMA foreign_keys = ON`); err != nil {
		t.Fatal(err)
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB("sqlite3", sqlDB)))
	if err := client.Schema.Create(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := sqlDB.Exec(`ALTER TABLE sheep ADD COLUMN project_sheep INTEGER`); err != nil {
		t.Fatalf("add legacy column: %v", err)
	}
	return client, sqlDB
}

func TestMigrateLegacySheepLinks(t *testing.T) {
	ctx := context.Background()

	t.Run("legacy column", func(t *testing.T) {
		client, sqlDB := legacyDB(t)

		claudeSheep := client.Sheep.Create().
			SetName("양순이").
			SetProvider(sheep.ProviderClaude).
			SetModel("sonnet").
			SetSessionID("sess-1").
			SetStatus(sheep.StatusError).
			SetConsecutiveFailures(3).
			SaveX(ctx)
		codexSheep := client.Sheep.Create().
			SetName("양동이").
			SetProvider(sheep.ProviderCodex).
			SaveX(ctx)

		alpha := client.Project.Create().SetName("alpha").SetPath("/tmp/alpha").SaveX(ctx)
		beta := client.Project.Create().SetName("beta").SetPath("/tmp/beta").
			SetDefaultProvider("grok").SaveX(ctx)
		gamma := client.Project.Create().SetName("gamma").SetPath("/tmp/gamma").SaveX(ctx)

		if _, err := sqlDB.Exec(`UPDATE sheep SET project_sheep = ? WHERE id = ?`, alpha.ID, claudeSheep.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := sqlDB.Exec(`UPDATE sheep SET project_sheep = ? WHERE id = ?`, beta.ID, codexSheep.ID); err != nil {
			t.Fatal(err)
		}

		copied, cleared, err := db.MigrateLegacySheepLinks(ctx, sqlDB)
		if err != nil {
			t.Fatalf("first run: %v", err)
		}
		if copied != 1 || cleared != 2 {
			t.Fatalf("first run copied=%d cleared=%d, want 1/2", copied, cleared)
		}

		// alpha inherited its sheep's provider; beta kept its preset value.
		if p := client.Project.GetX(ctx, alpha.ID); p.DefaultProvider != "claude" {
			t.Errorf("alpha default_provider = %q, want claude", p.DefaultProvider)
		}
		if p := client.Project.GetX(ctx, beta.ID); p.DefaultProvider != "grok" {
			t.Errorf("beta default_provider = %q, want preset grok", p.DefaultProvider)
		}
		if p := client.Project.GetX(ctx, gamma.ID); p.DefaultProvider != "" {
			t.Errorf("gamma default_provider = %q, want empty", p.DefaultProvider)
		}

		// Sheep rows keep name, provider, model, status, session and failures.
		got, err := client.Sheep.Get(ctx, claudeSheep.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Name != "양순이" || got.Provider != sheep.ProviderClaude || got.Model != "sonnet" ||
			got.Status != sheep.StatusError || got.SessionID != "sess-1" || got.ConsecutiveFailures != 3 {
			t.Errorf("legacy migration altered sheep row: %+v", got)
		}

		var linked int
		if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM sheep WHERE project_sheep IS NOT NULL`).Scan(&linked); err != nil {
			t.Fatal(err)
		}
		if linked != 0 {
			t.Errorf("legacy links remaining = %d, want 0", linked)
		}

		// Second run is a no-op: same result, nothing overwritten.
		copied, cleared, err = db.MigrateLegacySheepLinks(ctx, sqlDB)
		if err != nil {
			t.Fatalf("second run: %v", err)
		}
		if copied != 0 || cleared != 0 {
			t.Fatalf("second run copied=%d cleared=%d, want 0/0", copied, cleared)
		}
	})

	t.Run("new database without legacy column", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "new.db")
		sqlDB, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		client := ent.NewClient(ent.Driver(entsql.OpenDB("sqlite3", sqlDB)))
		defer client.Close()
		if err := client.Schema.Create(ctx); err != nil {
			t.Fatal(err)
		}
		copied, cleared, err := db.MigrateLegacySheepLinks(ctx, sqlDB)
		if err != nil {
			t.Fatalf("new DB migration: %v", err)
		}
		if copied != 0 || cleared != 0 {
			t.Fatalf("new DB copied=%d cleared=%d, want 0/0", copied, cleared)
		}
	})
}
