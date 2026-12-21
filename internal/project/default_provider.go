package project

import (
	"context"

	entProject "github.com/agurrrrr/shepherd/ent/project"
	"github.com/agurrrrr/shepherd/internal/db"
)

// BackfillDefaultProviders copies the provider of the sheep attached to a
// project into the project's default_provider when that field is still empty.
// Projects registered before default_provider existed got their provider only
// from their 1:1 sheep; this keeps their new tasks on the same provider once
// sheep become a shared pool. Projects that already have a value are left
// alone, so running it on every daemon startup is safe.
func BackfillDefaultProviders() (int, error) {
	ctx := context.Background()
	client := db.Client()

	projects, err := client.Project.Query().
		Where(
			entProject.Or(
				entProject.DefaultProviderEQ(""),
				entProject.DefaultProviderIsNil(),
			),
			entProject.HasSheep(),
		).
		WithSheep().
		All(ctx)
	if err != nil {
		return 0, err
	}

	updated := 0
	for _, p := range projects {
		if _, err := client.Project.UpdateOneID(p.ID).
			SetDefaultProvider(string(p.Edges.Sheep.Provider)).
			Save(ctx); err != nil {
			return updated, err
		}
		updated++
	}
	return updated, nil
}
