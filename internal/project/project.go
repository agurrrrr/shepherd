package project

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"

	"github.com/agurrrrr/shepherd/ent"
	entProject "github.com/agurrrrr/shepherd/ent/project"
	entTask "github.com/agurrrrr/shepherd/ent/task"
	entThread "github.com/agurrrrr/shepherd/ent/thread"
	"github.com/agurrrrr/shepherd/internal/assign"
	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/wiki"
	"github.com/agurrrrr/shepherd/internal/worktree"
)

// ErrUnmergedChanges means a project still has threads whose changes are not
// merged into the project folder; Remove needs force.
var ErrUnmergedChanges = errors.New("project has threads with unmerged changes")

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

// Remove deletes a project by name, along with its thread worktrees and
// shepherd/ branches. Sheep live in a shared pool and are not deleted with a
// project. When force is false and a thread still has unmerged changes
// (merge_state pending or conflict), nothing is deleted and ErrUnmergedChanges
// is returned.
func Remove(name string, force bool) error {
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

	threads, err := client.Thread.Query().
		Where(entThread.HasProjectWith(entProject.ID(p.ID))).
		Order(ent.Asc(entThread.FieldID)).
		All(ctx)
	if err != nil {
		return fmt.Errorf("failed to load project threads: %w", err)
	}
	if !force {
		var unmerged []string
		gitOK := false
		var mgr worktree.Manager
		if ok, _ := worktree.Supported(ctx, p.Path); ok {
			gitOK = true
			mgr = worktree.ManagerForProject(p.Path, filepath.Join(config.GetConfigDir(), "worktrees"))
		}
		for _, th := range threads {
			pending := th.MergeState == entThread.MergeStatePending || th.MergeState == entThread.MergeStateConflict
			if !pending && th.MergeState == entThread.MergeStateNone && gitOK {
				u, err := mgr.HasUnmergedChanges(ctx, p.Path, fmt.Sprintf("thread-%d", th.ID))
				if err != nil {
					return fmt.Errorf("check thread #%d worktree: %w", th.ID, err)
				}
				pending = u
			}
			if pending {
				title := th.Title
				if title == "" {
					title = string(th.Kind)
				}
				unmerged = append(unmerged, fmt.Sprintf("#%d %q (%s)", th.ID, title, th.MergeState))
			}
		}
		if len(unmerged) > 0 {
			return fmt.Errorf("%w: %s; pass force=true (--force) to delete the project anyway",
				ErrUnmergedChanges, strings.Join(unmerged, ", "))
		}
	}

	projectKeys := make(map[string]bool, len(threads))
	for _, th := range threads {
		projectKeys[fmt.Sprintf("thread-%d", th.ID)] = true
	}
	allThreadIDs, err := client.Thread.Query().IDs(ctx)
	if err != nil {
		return fmt.Errorf("failed to load threads: %w", err)
	}
	otherKeys := map[string]bool{}
	for _, id := range allThreadIDs {
		key := fmt.Sprintf("thread-%d", id)
		if !projectKeys[key] {
			otherKeys[key] = true
		}
	}

	if ok, _ := worktree.Supported(ctx, p.Path); ok {
		mgr := worktree.ManagerForProject(p.Path, filepath.Join(config.GetConfigDir(), "worktrees"))
		managed, err := mgr.List(ctx, p.Path)
		if err != nil {
			return fmt.Errorf("failed to list project worktrees: %w", err)
		}
		for _, wt := range managed {
			key := strings.TrimPrefix(wt.Branch, "shepherd/")
			if otherKeys[key] {
				continue
			}
			if err := mgr.Remove(ctx, p.Path, key, worktree.RemoveOptions{
				DeleteBranch: true,
				Force:        true,
			}); err != nil {
				if errors.Is(err, worktree.ErrBranchInUse) {
					log.Printf("[worktree] project %s: branch shepherd/%s is checked out in a user worktree; keeping the branch", name, key)
					continue
				}
				return fmt.Errorf("remove project worktree %s: %w", key, err)
			}
		}
		branches, err := mgr.Branches(ctx, p.Path)
		if err != nil {
			return fmt.Errorf("failed to list project branches: %w", err)
		}
		for _, key := range branches {
			if otherKeys[key] {
				continue
			}
			if err := mgr.Remove(ctx, p.Path, key, worktree.RemoveOptions{
				DeleteBranch: true,
				Force:        true,
			}); err != nil {
				if errors.Is(err, worktree.ErrBranchInUse) {
					log.Printf("[worktree] project %s: branch shepherd/%s is checked out in a user worktree; keeping the branch", name, key)
					continue
				}
				return fmt.Errorf("remove project branch shepherd/%s: %w", key, err)
			}
		}
		mgr.PruneEmptyRoot(p.Name)
	}

	// The project's threads go with it; their tasks keep their history
	// without a thread. One transaction, so a project the database refuses to
	// delete keeps its threads.
	tx, err := client.Tx(ctx)
	if err != nil {
		return fmt.Errorf("failed to start transaction: %w", err)
	}
	if _, err := tx.Task.Update().
		Where(entTask.HasThreadWith(entThread.HasProjectWith(entProject.ID(p.ID)))).
		ClearThread().
		Save(ctx); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("failed to detach project thread tasks: %w", err)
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
// it so the field falls back to the global setting. The model stays next to
// the provider it was chosen for (assign.Pref.Apply): changing the provider
// without naming a model clears the model, and naming a model on a project
// that follows the global provider fixes the project to that provider.
// Provider validation lives in the caller (the REST handler answers 400); this
// only writes the columns.
func UpdateDefaults(name string, provider, model *string) error {
	ctx := context.Background()

	tx, err := db.Client().Tx(ctx)
	if err != nil {
		return fmt.Errorf("failed to start transaction: %w", err)
	}
	p, err := tx.Project.Query().Where(entProject.Name(name)).Only(ctx)
	if err != nil {
		_ = tx.Rollback()
		if ent.IsNotFound(err) {
			return fmt.Errorf("project '%s' not found", name)
		}
		return fmt.Errorf("failed to update project: %w", err)
	}

	next := assign.Pref{Provider: p.DefaultProvider, Model: p.DefaultModel}.Apply(
		assign.Edit{Provider: provider, Model: model},
		config.GetString("default_provider"))

	update := tx.Project.UpdateOneID(p.ID)
	if next.Provider == "" {
		update = update.ClearDefaultProvider()
	} else {
		update = update.SetDefaultProvider(next.Provider)
	}
	if next.Model == "" {
		update = update.ClearDefaultModel()
	} else {
		update = update.SetDefaultModel(next.Model)
	}
	if _, err := update.Save(ctx); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("failed to update project: %w", err)
	}
	return tx.Commit()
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
