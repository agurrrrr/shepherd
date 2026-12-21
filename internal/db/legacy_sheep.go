package db

import (
	"context"
	"database/sql"
	"fmt"
)

// LegacySheepLink is one row of the removed sheep.project_sheep link read
// before the ent schema migration rebuilds the table without that column.
type LegacySheepLink struct {
	ProjectID int
	Provider  string
}

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func columnExists(ctx context.Context, q queryer, table, column string) (bool, error) {
	rows, err := q.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return false, fmt.Errorf("legacy sheep migration: table_info %s: %w", table, err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			cid        int
			name       string
			colType    string
			notNull    int
			defaultVal sql.NullString
			primaryKey int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &defaultVal, &primaryKey); err != nil {
			return false, fmt.Errorf("legacy sheep migration: scan table_info %s: %w", table, err)
		}
		if name == column {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("legacy sheep migration: table_info %s rows: %w", table, err)
	}
	return false, nil
}

// CaptureLegacySheepLinks reads the removed project↔sheep links before
// ent.Schema.Create runs: its table rebuild can drop sheep.project_sheep. On a
// fresh database (no sheep table/column) it returns no links and no error.
func CaptureLegacySheepLinks(ctx context.Context, sqlDB *sql.DB) ([]LegacySheepLink, error) {
	if sqlDB == nil {
		return nil, nil
	}
	hasColumn, err := columnExists(ctx, sqlDB, "sheep", "project_sheep")
	if err != nil {
		return nil, err
	}
	if !hasColumn {
		return nil, nil
	}

	rows, err := sqlDB.QueryContext(ctx, `SELECT project_sheep, provider FROM sheep WHERE project_sheep IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("legacy sheep migration: read links: %w", err)
	}
	defer rows.Close()

	var links []LegacySheepLink
	for rows.Next() {
		var link LegacySheepLink
		if err := rows.Scan(&link.ProjectID, &link.Provider); err != nil {
			return nil, fmt.Errorf("legacy sheep migration: scan link: %w", err)
		}
		links = append(links, link)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("legacy sheep migration: read links rows: %w", err)
	}
	return links, nil
}

// ApplyLegacySheepLinks copies each captured legacy sheep's provider onto its
// project's default_provider when that field is still empty, then clears any
// remaining sheep.project_sheep values (the column may already have been
// dropped by the schema migration). Sheep rows, names, providers, memories,
// browser profiles and task links are untouched. Running it again is a no-op.
func ApplyLegacySheepLinks(ctx context.Context, sqlDB *sql.DB, links []LegacySheepLink) (copied, cleared int, err error) {
	if sqlDB == nil {
		return 0, 0, nil
	}
	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("legacy sheep migration: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, link := range links {
		if link.ProjectID <= 0 || link.Provider == "" {
			continue
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE projects
			   SET default_provider = ?
			 WHERE id = ?
			   AND (default_provider IS NULL OR default_provider = '')`,
			link.Provider, link.ProjectID)
		if err != nil {
			return 0, 0, fmt.Errorf("legacy sheep migration: copy provider for project %d: %w", link.ProjectID, err)
		}
		if n, err := res.RowsAffected(); err == nil {
			copied += int(n)
		}
	}

	hasColumn, err := columnExists(ctx, tx, "sheep", "project_sheep")
	if err != nil {
		return 0, 0, err
	}
	if hasColumn {
		res, err := tx.ExecContext(ctx, `UPDATE sheep SET project_sheep = NULL WHERE project_sheep IS NOT NULL`)
		if err != nil {
			return 0, 0, fmt.Errorf("legacy sheep migration: clear links: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil {
			cleared = int(n)
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("legacy sheep migration: commit: %w", err)
	}
	return copied, cleared, nil
}

// MigrateLegacySheepLinks is the capture+apply pair for callers/tests that run
// against a database whose sheep table still has the legacy column.
func MigrateLegacySheepLinks(ctx context.Context, sqlDB *sql.DB) (copied, cleared int, err error) {
	links, err := CaptureLegacySheepLinks(ctx, sqlDB)
	if err != nil {
		return 0, 0, err
	}
	return ApplyLegacySheepLinks(ctx, sqlDB, links)
}
