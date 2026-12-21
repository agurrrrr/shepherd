package queue

import (
	"context"
	"fmt"

	"github.com/agurrrrr/shepherd/ent"
	entProject "github.com/agurrrrr/shepherd/ent/project"
	"github.com/agurrrrr/shepherd/ent/sheep"
	"github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/internal/db"
)

// ProjectSheepNames maps a project ID to the sheep to show for it: the sheep
// running one of its current tasks if any, otherwise the sheep of its most
// recent task that has one. Projects without a task sheep are absent.
func ProjectSheepNames() (map[int]string, error) {
	ctx := context.Background()
	client := db.ReadClient()

	out := make(map[int]string)

	running, err := client.Task.Query().
		Where(task.StatusEQ(task.StatusRunning), task.HasProject(), task.HasSheep()).
		WithProject(func(q *ent.ProjectQuery) { q.Select(entProject.FieldID) }).
		WithSheep(func(q *ent.SheepQuery) { q.Select(sheep.FieldName) }).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list running task sheep: %w", err)
	}
	for _, t := range running {
		if t.Edges.Project != nil && t.Edges.Sheep != nil {
			out[t.Edges.Project.ID] = t.Edges.Sheep.Name
		}
	}

	var rows []struct {
		ProjectTasks int `json:"project_tasks"`
		MaxID        int `json:"max_id"`
	}
	if err := client.Task.Query().
		Where(task.HasProject(), task.HasSheep()).
		GroupBy("project_tasks").
		Aggregate(ent.As(ent.Max(task.FieldID), "max_id")).
		Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("failed to find latest task per project: %w", err)
	}

	ids := make([]int, 0, len(rows))
	for _, row := range rows {
		if row.ProjectTasks > 0 && row.MaxID > 0 {
			ids = append(ids, row.MaxID)
		}
	}
	if len(ids) > 0 {
		latest, err := client.Task.Query().
			Where(task.IDIn(ids...)).
			WithProject(func(q *ent.ProjectQuery) { q.Select(entProject.FieldID) }).
			WithSheep(func(q *ent.SheepQuery) { q.Select(sheep.FieldName) }).
			All(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to load latest task sheep: %w", err)
		}
		for _, t := range latest {
			if t.Edges.Project == nil || t.Edges.Sheep == nil {
				continue
			}
			if _, ok := out[t.Edges.Project.ID]; !ok {
				out[t.Edges.Project.ID] = t.Edges.Sheep.Name
			}
		}
	}

	return out, nil
}
