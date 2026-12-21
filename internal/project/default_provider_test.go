package project

import (
	"context"
	"testing"

	"github.com/agurrrrr/shepherd/ent/sheep"
)

func TestBackfillDefaultProviders(t *testing.T) {
	client := withProjectTestEnv(t)
	ctx := context.Background()

	addPair := func(name string, provider sheep.Provider) int {
		t.Helper()
		s, err := client.Sheep.Create().SetName(name + "-sheep").SetProvider(provider).Save(ctx)
		if err != nil {
			t.Fatalf("create sheep %s: %v", name, err)
		}
		p, err := client.Project.Create().SetName(name).SetPath("/tmp/" + name).SetSheep(s).Save(ctx)
		if err != nil {
			t.Fatalf("create project %s: %v", name, err)
		}
		return p.ID
	}

	claudeID := addPair("alpha", sheep.ProviderClaude)
	codexID := addPair("beta", sheep.ProviderCodex)
	presetID := addPair("gamma", sheep.ProviderClaude)
	if _, err := client.Project.UpdateOneID(presetID).SetDefaultProvider("grok").Save(ctx); err != nil {
		t.Fatalf("preset default_provider: %v", err)
	}
	lone, err := client.Project.Create().SetName("delta").SetPath("/tmp/delta").Save(ctx)
	if err != nil {
		t.Fatalf("create project without sheep: %v", err)
	}

	want := map[int]string{
		claudeID: "claude",
		codexID:  "codex",
		presetID: "grok",
		lone.ID:  "",
	}
	for run, wantUpdated := range []int{2, 0} {
		n, err := BackfillDefaultProviders()
		if err != nil {
			t.Fatalf("run %d: %v", run+1, err)
		}
		if n != wantUpdated {
			t.Errorf("run %d: updated %d projects, want %d", run+1, n, wantUpdated)
		}
		for id, provider := range want {
			p, err := client.Project.Get(ctx, id)
			if err != nil {
				t.Fatalf("run %d: get project %d: %v", run+1, id, err)
			}
			if p.DefaultProvider != provider {
				t.Errorf("run %d: project %s default_provider = %q, want %q", run+1, p.Name, p.DefaultProvider, provider)
			}
		}
	}
}
