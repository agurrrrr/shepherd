package project

import (
	"context"
	"fmt"

	"github.com/agurrrrr/shepherd/ent"
	"github.com/agurrrrr/shepherd/ent/predicate"
	entProject "github.com/agurrrrr/shepherd/ent/project"
	"github.com/agurrrrr/shepherd/ent/sheep"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/namegen"
	"github.com/agurrrrr/shepherd/internal/names"
	"github.com/agurrrrr/shepherd/internal/wiki"
	"github.com/agurrrrr/shepherd/internal/worker"
)

// Name sources reported on AddResult (#638). Empty means the LLM naming switch
// was off — callers must see the exact pre-#638 behavior in that case.
const (
	NameSourceLLM    = "llm"    // new sheep created with an LLM-chosen name
	NameSourceReused = "reused" // idle sheep reused; renamed to an LLM name when possible
	NameSourcePool   = "pool"   // fell back to the pool after the LLM path failed
)

// suggestNames is the LLM naming seam. A package variable so tests can fake
// candidate names without spawning CLI processes or hitting endpoints (#638 §9).
var suggestNames = namegen.Suggest

// AddResult holds the result of adding a project.
type AddResult struct {
	Project       *ent.Project
	AssignedSheep *ent.Sheep
	SheepCreated  bool
	AssignError   error
	// NameSource is how the assigned sheep got its current name ("" when the
	// LLM naming switch was off, otherwise llm / reused / pool).
	NameSource string
	// NameFallbackReason explains why an LLM name was not used (provider error,
	// all candidates taken, rename refused). Empty when the LLM name won.
	NameFallbackReason string
}

// AddWithResult creates a new project and returns detailed result including sheep assignment info.
func AddWithResult(name, path, description string) *AddResult {
	ctx := context.Background()
	client := db.Client()
	result := &AddResult{}

	// Check if already exists
	exists, err := client.Project.Query().
		Where(entProject.Name(name)).
		Exist(ctx)
	if err != nil {
		result.AssignError = fmt.Errorf("failed to query project: %w", err)
		return result
	}
	if exists {
		result.AssignError = fmt.Errorf("project '%s' already exists", name)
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
		result.AssignError = fmt.Errorf("failed to create project: %w", err)
		return result
	}
	result.Project = p

	// Auto-assign sheep
	assignedSheep, created, nameSource, fallbackReason, err := autoAssignSheep(ctx, client, p)
	if err != nil {
		result.AssignError = err
	} else {
		result.AssignedSheep = assignedSheep
		result.SheepCreated = created
		result.NameSource = nameSource
		result.NameFallbackReason = fallbackReason
	}

	_ = wiki.InitializeWiki(name)

	return result
}

// autoAssignSheep finds an available sheep or creates a new one and assigns it to the project.
// The project's default_provider follows the attached sheep, as in AssignSheep.
// Returns (sheep, created, nameSource, nameFallbackReason, error). nameSource is
// non-empty only when the LLM naming switch (#638) was on; with the switch off
// the flow is byte-for-byte the pre-#638 behavior.
func autoAssignSheep(ctx context.Context, client *ent.Client, p *ent.Project) (*ent.Sheep, bool, string, string, error) {
	// 1. Find unassigned sheep (excluding reserved names like shepherd/목자)
	reservedPredicate := []predicate.Sheep{sheep.Not(sheep.HasProject())}
	for _, reserved := range names.ReservedNames {
		reservedPredicate = append(reservedPredicate, sheep.NameNEQ(reserved))
	}
	idleSheep, err := client.Sheep.Query().
		Where(reservedPredicate...).
		First(ctx)

	if err == nil {
		// Found unassigned sheep - assign it
		_, err = p.Update().SetSheep(idleSheep).SetDefaultProvider(string(idleSheep.Provider)).Save(ctx)
		if err != nil {
			return nil, false, "", "", fmt.Errorf("failed to assign sheep: %w", err)
		}
		if !namegen.Enabled() {
			return idleSheep, false, "", "", nil
		}
		// LLM naming on: give the reused sheep a project-related name. The
		// assignment above already succeeded, so a failed rename only costs
		// the pretty name — never the registration.
		sh, created, source, reason := renameReusedSheep(ctx, client, p, idleSheep)
		return sh, created, source, reason, nil
	}

	// 2. No unassigned sheep available - create new one
	usedNames, err := getUsedSheepNames(ctx, client)
	if err != nil {
		return nil, false, "", "", err
	}

	source := ""
	reason := ""
	newName := ""

	if namegen.Enabled() {
		source = NameSourceLLM
		candidates, serr := suggestNames(ctx, namegen.Request{
			ProjectName: p.Name,
			Description: p.Description,
			UsedNames:   usedNames,
		})
		if serr != nil {
			source = NameSourcePool
			reason = serr.Error()
		} else {
			// First candidate that is still free wins; a taken one (raced with
			// another registration) moves to the next candidate.
			for _, cand := range candidates {
				if containsName(usedNames, cand) {
					reason = fmt.Sprintf("LLM name '%s' is already taken", cand)
					continue
				}
				newName = cand
				break
			}
			if newName == "" {
				source = NameSourcePool
				if reason == "" {
					reason = "no usable LLM candidate names"
				}
			} else {
				// An LLM name won (maybe not the first one) — no fallback.
				reason = ""
			}
		}
	}

	if newName == "" {
		newName = names.GetNext(usedNames)
	}
	if newName == "" {
		return nil, false, "", "", fmt.Errorf("no available sheep names")
	}

	newSheep, err := client.Sheep.Create().
		SetName(newName).
		SetStatus(sheep.StatusIdle).
		Save(ctx)
	if err != nil {
		return nil, false, "", "", fmt.Errorf("failed to create sheep: %w", err)
	}

	// Assign new sheep to project
	_, err = p.Update().SetSheep(newSheep).SetDefaultProvider(string(newSheep.Provider)).Save(ctx)
	if err != nil {
		return nil, false, "", "", fmt.Errorf("failed to assign sheep: %w", err)
	}

	return newSheep, true, source, reason, nil
}

// renameReusedSheep renames an already-assigned idle sheep to the first unused
// LLM candidate via worker.Rename (memory dir and browser profile move with
// it). Any failure keeps the old name; only NameFallbackReason changes.
func renameReusedSheep(ctx context.Context, client *ent.Client, p *ent.Project, s *ent.Sheep) (*ent.Sheep, bool, string, string) {
	usedNames, err := getUsedSheepNames(ctx, client)
	if err != nil {
		return s, false, NameSourceReused, fmt.Sprintf("failed to read used names: %v", err)
	}

	candidates, serr := suggestNames(ctx, namegen.Request{
		ProjectName: p.Name,
		Description: p.Description,
		UsedNames:   usedNames,
	})
	if serr != nil {
		return s, false, NameSourceReused, serr.Error()
	}

	reason := ""
	for _, cand := range candidates {
		if cand == s.Name || containsName(usedNames, cand) {
			continue
		}
		if rerr := worker.Rename(s.Name, cand); rerr != nil {
			reason = rerr.Error()
			continue
		}
		renamed, gerr := client.Sheep.Get(ctx, s.ID)
		if gerr != nil {
			// Rename succeeded in DB; report the new name from the candidate.
			s.Name = cand
		} else {
			s = renamed
		}
		return s, false, NameSourceReused, ""
	}

	if reason == "" {
		reason = "no usable LLM candidate names"
	}
	return s, false, NameSourceReused, reason
}

// containsName reports whether name appears in list.
func containsName(list []string, name string) bool {
	for _, n := range list {
		if n == name {
			return true
		}
	}
	return false
}

// getUsedSheepNames returns all used sheep names.
func getUsedSheepNames(ctx context.Context, client *ent.Client) ([]string, error) {
	sheepList, err := client.Sheep.Query().All(ctx)
	if err != nil {
		return nil, err
	}

	var usedNames []string
	for _, s := range sheepList {
		usedNames = append(usedNames, s.Name)
	}
	return usedNames, nil
}

// Remove deletes a project by name.
// If the project has an assigned sheep, the sheep is also deleted.
func Remove(name string) error {
	ctx := context.Background()
	client := db.Client()

	p, err := client.Project.Query().
		Where(entProject.Name(name)).
		WithSheep().
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return fmt.Errorf("project '%s' not found", name)
		}
		return fmt.Errorf("failed to query project: %w", err)
	}

	// Delete assigned sheep first if exists
	if p.Edges.Sheep != nil {
		if err := client.Sheep.DeleteOne(p.Edges.Sheep).Exec(ctx); err != nil {
			return fmt.Errorf("failed to delete assigned sheep: %w", err)
		}
	}

	if err := client.Project.DeleteOne(p).Exec(ctx); err != nil {
		return fmt.Errorf("failed to delete project: %w", err)
	}

	return nil
}

// List returns all projects.
func List() ([]*ent.Project, error) {
	ctx := context.Background()
	client := db.ReadClient()

	projects, err := client.Project.Query().
		WithSheep().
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
		WithSheep().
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

// AssignSheep assigns a sheep to a project.
// If the sheep is already assigned to another project, returns an error.
// The project's default_provider becomes the sheep's provider: the processor
// assigns project tasks by default_provider, and the project screen
// still shows a project's provider through its attached sheep.
func AssignSheep(projectName, sheepName string) error {
	if names.IsReserved(sheepName) {
		return fmt.Errorf("'%s' is reserved and cannot be assigned to projects", sheepName)
	}

	ctx := context.Background()
	client := db.Client()

	p, err := client.Project.Query().
		Where(entProject.Name(projectName)).
		WithSheep().
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return fmt.Errorf("project '%s' not found", projectName)
		}
		return fmt.Errorf("failed to query project: %w", err)
	}

	// Already assigned with same sheep - success
	if p.Edges.Sheep != nil && p.Edges.Sheep.Name == sheepName {
		return nil
	}

	s, err := client.Sheep.Query().
		Where(sheep.Name(sheepName)).
		WithProject().
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return fmt.Errorf("sheep '%s' not found", sheepName)
		}
		return fmt.Errorf("failed to query sheep: %w", err)
	}

	// Sheep already assigned to another project
	if s.Edges.Project != nil && s.Edges.Project.ID != p.ID {
		return fmt.Errorf("sheep '%s' already assigned to project '%s'", sheepName, s.Edges.Project.Name)
	}

	_, err = p.Update().SetSheep(s).SetDefaultProvider(string(s.Provider)).Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to assign sheep: %w", err)
	}

	return nil
}

// UnassignSheep removes the sheep assignment from a project.
func UnassignSheep(projectName string) error {
	ctx := context.Background()
	client := db.Client()

	p, err := client.Project.Query().
		Where(entProject.Name(projectName)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return fmt.Errorf("project '%s' not found", projectName)
		}
		return fmt.Errorf("failed to query project: %w", err)
	}

	_, err = p.Update().ClearSheep().Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to unassign sheep: %w", err)
	}

	return nil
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
