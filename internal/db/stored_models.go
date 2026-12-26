package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// storedModelsVersion is PRAGMA user_version once RepairStoredModels has run.
const storedModelsVersion = 1

// StoredModelRepair counts the rows RepairStoredModels changed.
type StoredModelRepair struct {
	Cleared int // models that named an embedded endpoint under another provider
	Pinned  int // models without a provider that got the one they were following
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

	exec := func(what string, count *int, query string, args ...any) error {
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("stored model repair: %s: %w", what, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("stored model repair: %s: %w", what, err)
		}
		*count += int(n)
		return nil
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

		if err := exec("clear sheep models", &r.Cleared,
			`UPDATE sheep SET model = NULL WHERE provider <> 'embedded' AND model`+isEndpoint,
			endpoints...); err != nil {
			return r, err
		}
		if err := exec("clear project models", &r.Cleared,
			`UPDATE projects SET default_model = NULL WHERE `+projectProvider+` <> 'embedded' AND default_model`+isEndpoint,
			append([]any{defaultProvider}, endpoints...)...); err != nil {
			return r, err
		}
		if err := exec("clear issue models", &r.Cleared,
			`UPDATE issues SET model = NULL WHERE `+issueProvider+` <> 'embedded' AND model`+isEndpoint,
			append([]any{defaultProvider}, endpoints...)...); err != nil {
			return r, err
		}
	}

	if err := exec("pin project providers", &r.Pinned,
		`UPDATE projects SET default_provider = ?
		  WHERE default_model <> '' AND (default_provider IS NULL OR default_provider = '')`,
		defaultProvider); err != nil {
		return r, err
	}
	if err := exec("pin issue providers", &r.Pinned,
		`UPDATE issues SET provider = `+issueProvider+`
		  WHERE model <> '' AND (provider IS NULL OR provider = '')`,
		defaultProvider); err != nil {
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
