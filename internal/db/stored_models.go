package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// storedModelsVersion is PRAGMA user_version once RepairStoredModels has run.
const storedModelsVersion = 1

// StoredModelRepair is what RepairStoredModels changed.
type StoredModelRepair struct {
	Cleared []ClearedModel // models that named an embedded endpoint under another provider
	Pinned  int            // models without a provider that got the one they were following
}

// ClearedModel names a model RepairStoredModels removed, so a choice it should
// have kept can be made again.
type ClearedModel struct {
	Kind     string // "project" | "issue" | "sheep"
	Name     string // project or sheep name, "#<id> <title>" for an issue
	Provider string // the provider the row runs on
	Model    string
}

// RepairStoredModels brings the models stored before provider and model were
// kept together (assign.Pref.Apply) into that shape. Until then a project, an
// issue or a sheep kept its model when its provider changed, and a model could
// be stored with no provider at all:
//
//   - a model that is the ID of an embedded endpoint, on a row that runs on
//     another provider, is what such a change left behind. It is cleared, so
//     the row runs on its provider's default model;
//   - a project or issue that still has a model but no provider gets the
//     provider it follows now (the project default, then defaultProvider), so
//     the model no longer moves to whatever that becomes later.
//
// Nothing in a row says whether it was written before or after the change, and
// an endpoint ID may also be a real model name of another provider, so this
// runs once per database: PRAGMA user_version records it.
func RepairStoredModels(ctx context.Context, sqlDB *sql.DB, defaultProvider string, embeddedEndpointIDs []string) (StoredModelRepair, error) {
	var r StoredModelRepair
	if sqlDB == nil {
		return r, nil
	}
	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return r, fmt.Errorf("stored model repair: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var version int
	if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return r, fmt.Errorf("stored model repair: read user_version: %w", err)
	}
	if version >= storedModelsVersion {
		return r, nil
	}

	const (
		projectProvider = `COALESCE(NULLIF(default_provider, ''), ?)`
		issueProvider   = `COALESCE(NULLIF(provider, ''),
			(SELECT NULLIF(p.default_provider, '') FROM projects p WHERE p.id = issues.project_issues), ?)`
	)

	if len(embeddedEndpointIDs) > 0 {
		endpoints := make([]any, len(embeddedEndpointIDs))
		for i, id := range embeddedEndpointIDs {
			endpoints[i] = id
		}
		isEndpoint := ` IN (?` + strings.Repeat(`, ?`, len(endpoints)-1) + `)`

		// find selects id, name, provider and model of the rows to clear.
		clearModels := func(kind, find string, args []any, clearByID string) error {
			rows, err := tx.QueryContext(ctx, find, args...)
			if err != nil {
				return fmt.Errorf("stored model repair: find %s models: %w", kind, err)
			}
			defer rows.Close()
			var ids []int
			for rows.Next() {
				var id int
				found := ClearedModel{Kind: kind}
				if err := rows.Scan(&id, &found.Name, &found.Provider, &found.Model); err != nil {
					return fmt.Errorf("stored model repair: find %s models: %w", kind, err)
				}
				ids = append(ids, id)
				r.Cleared = append(r.Cleared, found)
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("stored model repair: find %s models: %w", kind, err)
			}
			rows.Close()
			for _, id := range ids {
				if _, err := tx.ExecContext(ctx, clearByID, id); err != nil {
					return fmt.Errorf("stored model repair: clear %s model: %w", kind, err)
				}
			}
			return nil
		}

		if err := clearModels("sheep",
			`SELECT id, name, provider, model FROM sheep WHERE provider <> 'embedded' AND model`+isEndpoint,
			endpoints,
			`UPDATE sheep SET model = NULL WHERE id = ?`); err != nil {
			return r, err
		}
		if err := clearModels("project",
			`SELECT id, name, `+projectProvider+`, default_model FROM projects
			  WHERE `+projectProvider+` <> 'embedded' AND default_model`+isEndpoint,
			append([]any{defaultProvider, defaultProvider}, endpoints...),
			`UPDATE projects SET default_model = NULL WHERE id = ?`); err != nil {
			return r, err
		}
		if err := clearModels("issue",
			`SELECT id, '#' || id || ' ' || title, `+issueProvider+`, model FROM issues
			  WHERE `+issueProvider+` <> 'embedded' AND model`+isEndpoint,
			append([]any{defaultProvider, defaultProvider}, endpoints...),
			`UPDATE issues SET model = NULL WHERE id = ?`); err != nil {
			return r, err
		}
	}

	pin := func(what, query string) error {
		res, err := tx.ExecContext(ctx, query, defaultProvider)
		if err != nil {
			return fmt.Errorf("stored model repair: pin %s providers: %w", what, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("stored model repair: pin %s providers: %w", what, err)
		}
		r.Pinned += int(n)
		return nil
	}
	if err := pin("project",
		`UPDATE projects SET default_provider = ?
		  WHERE default_model <> '' AND (default_provider IS NULL OR default_provider = '')`); err != nil {
		return r, err
	}
	if err := pin("issue",
		`UPDATE issues SET provider = `+issueProvider+`
		  WHERE model <> '' AND (provider IS NULL OR provider = '')`); err != nil {
		return r, err
	}

	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, storedModelsVersion)); err != nil {
		return r, fmt.Errorf("stored model repair: write user_version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return r, fmt.Errorf("stored model repair: commit: %w", err)
	}
	return r, nil
}
