package project

import (
	"context"
	"fmt"

	"github.com/agurrrrr/shepherd/ent"
	entProject "github.com/agurrrrr/shepherd/ent/project"
	entThread "github.com/agurrrrr/shepherd/ent/thread"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/wiki"
	"github.com/agurrrrr/shepherd/internal/worktree"
)

// AddResult holds the result of adding a project.
type AddResult struct {
	Project *ent.Project
	Err     error
}

// AddWithResult creates a new project and returns the created row or the
// error that stopped registration. It never creates or assigns sheep: sheep
// live in a pool and the queue dispatcher picks one per task.
func AddWithResult(name, path, description string) *AddResult {
	ctx := context.Background()
	client := db.Client()
	result := &AddResult{}

	// Check if already exists
	exists, err := client.Project.Query().
		Where(entProject.Name(name)).
		Exist(ctx)
	if err != nil {
		result.Err = fmt.Errorf("failed to query project: %w", err)
		return result
	}
	if exists {
		result.Err = fmt.Errorf("project '%s' already exists", name)
		return result
	}

	// Create project
	builder := client.Project.Create().
		SetName(name).
		SetPath(path)

	if description != "" {
		builder.SetDescription(description)
	}

	if repoURL := GitRepoURL(path); repoURL != "" {
		builder.SetRepoURL(repoURL)
	}

	p, err := builder.Save(ctx)
	if err != nil {
		result.Err = fmt.Errorf("failed to create project: %w", err)
		return result
	}
	result.Project = p

	_ = wiki.InitializeWiki(name)

	return result
}

// Remove deletes a project by name. Sheep live in a shared pool and are not
// deleted with a project.
func Remove(name string) error {
	ctx := context.Background()
	client := db.Client()

	p, err := client.Project.Query().
		Where(entProject.Name(name)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return fmt.Errorf("project '%s' not found", name)
		}
		return fmt.Errorf("failed to query project: %w", err)
	}

	// The project's threads go with it; their tasks keep their history
	// without a thread. One transaction, so a project the database refuses to
	// delete keeps its threads.
	tx, err := client.Tx(ctx)
	if err != nil {
		return fmt.Errorf("failed to start transaction: %w", err)
	}
	if _, err := tx.Thread.Delete().Where(entThread.HasProjectWith(entProject.ID(p.ID))).Exec(ctx); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("failed to delete project threads: %w", err)
	}
	if err := tx.Project.DeleteOne(p).Exec(ctx); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("failed to delete project: %w", err)
	}
	return tx.Commit()
}

// List returns all projects.
func List() ([]*ent.Project, error) {
	ctx := context.Background()
	client := db.ReadClient()

	projects, err := client.Project.Query().
		Order(ent.Asc(entProject.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list projects: %w", err)
	}

	return projects, nil
}

// Get returns a project by name.
func Get(name string) (*ent.Project, error) {
	ctx := context.Background()
	client := db.Client()

	p, err := client.Project.Query().
		Where(entProject.Name(name)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("project '%s' not found", name)
		}
		return nil, fmt.Errorf("failed to query project: %w", err)
	}

	return p, nil
}

// SetHidden marks a project as hidden or visible. Hidden projects stay fully
// functional — they are only left out of the sidebar listing.
func SetHidden(name string, hidden bool) error {
	ctx := context.Background()

	n, err := db.Client().Project.Update().
		Where(entProject.Name(name)).
		SetHidden(hidden).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to update project: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("project '%s' not found", name)
	}

	return nil
}

// UpdateDefaults sets the project's default provider and model for task
// assignment. A nil pointer leaves the field unchanged; an empty string clears
// it so the field falls back to the global setting. Provider validation lives
// in the caller (the REST handler answers 400); this only writes the columns.
func UpdateDefaults(name string, provider, model *string) error {
	ctx := context.Background()

	update := db.Client().Project.Update().Where(entProject.Name(name))
	if provider != nil {
		if *provider == "" {
			update = update.ClearDefaultProvider()
		} else {
			update = update.SetDefaultProvider(*provider)
		}
	}
	if model != nil {
		if *model == "" {
			update = update.ClearDefaultModel()
		} else {
			update = update.SetDefaultModel(*model)
		}
	}

	n, err := update.Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to update project: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("project '%s' not found", name)
	}

	return nil
}

// MaxParallelism is the ceiling of a project's parallelism. Beyond it the
// queue would spread one project over so many sheep and worktrees that the
// merge step and local providers saturate; 8 keeps the worst case bounded
// while leaving headroom for typical multi-sheep setups (#18).
const MaxParallelism = 8

// SetWorktreeSetup writes the project's worktree preparation steps. The
// caller validates the steps (the REST handler answers 400); this only writes
// the column.
func SetWorktreeSetup(name string, steps []worktree.SetupStep) error {
	ctx := context.Background()
	if steps == nil {
		steps = []worktree.SetupStep{}
	}
	n, err := db.Client().Project.Update().
		Where(entProject.Name(name)).
		SetWorktreeSetup(steps).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to update project: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("project '%s' not found", name)
	}
	return nil
}

// SetParallelism writes the project's parallelism. The caller validates the
// range and the git-repository requirement (the REST handler answers 400);
// this only writes the column.
func SetParallelism(name string, parallelism int) error {
	ctx := context.Background()

	n, err := db.Client().Project.Update().
		Where(entProject.Name(name)).
		SetParallelism(parallelism).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to update project: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("project '%s' not found", name)
	}

	return nil
}

// ThreadsAwaitingMerge returns the project's threads whose merge state is
// pending or conflict — conversations with changes not merged into the project
// folder (#18).
func ThreadsAwaitingMerge(name string) ([]*ent.Thread, error) {
	ctx := context.Background()

	p, err := Get(name)
	if err != nil {
		return nil, err
	}
	return db.Client().Thread.Query().
		Where(
			entThread.HasProjectWith(entProject.ID(p.ID)),
			entThread.Or(
				entThread.MergeStateEQ(entThread.MergeStatePending),
				entThread.MergeStateEQ(entThread.MergeStateConflict),
			),
		).
		Order(ent.Asc(entThread.FieldID)).
		All(ctx)
}

// GetByPath returns the project name for the given absolute path.
func GetByPath(absPath string) (string, error) {
	ctx := context.Background()
	client := db.Client()

	p, err := client.Project.Query().
		Where(entProject.Path(absPath)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return "", fmt.Errorf("no project at path %q", absPath)
		}
		return "", fmt.Errorf("failed to query project by path: %w", err)
	}

	return p.Name, nil
}
