package db

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	"github.com/agurrrrr/shepherd/ent"
	"github.com/agurrrrr/shepherd/ent/issue"
	"github.com/agurrrrr/shepherd/ent/project"
	"github.com/agurrrrr/shepherd/ent/sheep"
)

const endpointID = "qwen3.8-flash-next2"

type storedPref struct{ provider, model string }

func seedProject(t *testing.T, client *ent.Client, name string, p storedPref) *ent.Project {
	t.Helper()
	c := client.Project.Create().SetName(name).SetPath("/ws/" + name)
	if p.provider != "" {
		c = c.SetDefaultProvider(p.provider)
	}
	if p.model != "" {
		c = c.SetDefaultModel(p.model)
	}
	return c.SaveX(context.Background())
}

func seedIssue(t *testing.T, client *ent.Client, proj *ent.Project, title string, p storedPref) {
	t.Helper()
	c := client.Issue.Create().SetTitle(title).SetProject(proj).SetProvider(p.provider)
	if p.model != "" {
		c = c.SetModel(p.model)
	}
	c.SaveX(context.Background())
}

func userVersion(t *testing.T, sqlDB *sql.DB) int {
	t.Helper()
	var v int
	if err := sqlDB.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// Rows as the releases before shepherd #79 left them: a project, an issue or a
// sheep moved to another provider and kept its model, or a model was stored
// with no provider next to it.
func TestRepairStoredModels(t *testing.T) {
	ctx := context.Background()
	client, sqlDB := upgradedDB(t)

	projects := []struct {
		name         string
		stored, want storedPref
	}{
		{"moved", storedPref{"claude", endpointID}, storedPref{"claude", ""}},
		{"moved-auto", storedPref{"auto", endpointID}, storedPref{"auto", ""}},
		{"follows-global", storedPref{"", endpointID}, storedPref{"", ""}},
		{"embedded", storedPref{"embedded", endpointID}, storedPref{"embedded", endpointID}},
		{"claude", storedPref{"claude", "opus"}, storedPref{"claude", "opus"}},
		{"opencode", storedPref{"opencode", "local-llm/kimi"}, storedPref{"opencode", "local-llm/kimi"}},
		{"model-only", storedPref{"", "opus"}, storedPref{"claude", "opus"}},
		{"plain", storedPref{}, storedPref{}},
	}
	byName := map[string]*ent.Project{}
	for _, p := range projects {
		byName[p.name] = seedProject(t, client, p.name, p.stored)
	}

	issues := []struct {
		project, title string
		stored, want   storedPref
	}{
		{"moved", "follows a claude project", storedPref{"", endpointID}, storedPref{"", ""}},
		{"moved", "names embedded itself", storedPref{"embedded", endpointID}, storedPref{"embedded", endpointID}},
		{"embedded", "moved to claude", storedPref{"claude", endpointID}, storedPref{"claude", ""}},
		{"embedded", "follows an embedded project", storedPref{"", endpointID}, storedPref{"embedded", endpointID}},
		{"plain", "follows the global provider", storedPref{"", "sonnet"}, storedPref{"claude", "sonnet"}},
		{"plain", "names nothing", storedPref{}, storedPref{}},
	}
	for _, i := range issues {
		seedIssue(t, client, byName[i.project], i.title, i.stored)
	}

	flock := []struct {
		name         string
		stored, want storedPref
	}{
		{"moved", storedPref{"claude", endpointID}, storedPref{"claude", ""}},
		{"moved-auto", storedPref{"auto", endpointID}, storedPref{"auto", ""}},
		{"embedded", storedPref{"embedded", endpointID}, storedPref{"embedded", endpointID}},
		{"claude", storedPref{"claude", "opus"}, storedPref{"claude", "opus"}},
	}
	for _, s := range flock {
		client.Sheep.Create().SetName(s.name).SetProvider(sheep.Provider(s.stored.provider)).SetModel(s.stored.model).SaveX(ctx)
	}

	got, err := RepairStoredModels(ctx, sqlDB, "claude", []string{endpointID, "another-endpoint"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Cleared) != 7 || got.Pinned != 3 {
		t.Errorf("repair = %+v, want 7 cleared and 3 pinned", got)
	}
	for _, want := range []ClearedModel{
		{Kind: "sheep", Name: "moved-auto", Provider: "auto", Model: endpointID},
		{Kind: "project", Name: "follows-global", Provider: "claude", Model: endpointID},
		{Kind: "issue", Name: "#1 follows a claude project", Provider: "claude", Model: endpointID},
	} {
		if !slices.Contains(got.Cleared, want) {
			t.Errorf("cleared = %+v, want it to name %+v", got.Cleared, want)
		}
	}
	for _, p := range projects {
		row := client.Project.Query().Where(project.Name(p.name)).OnlyX(ctx)
		if have := (storedPref{row.DefaultProvider, row.DefaultModel}); have != p.want {
			t.Errorf("project %s = %+v, want %+v", p.name, have, p.want)
		}
	}
	for _, i := range issues {
		row := client.Issue.Query().Where(issue.Title(i.title)).OnlyX(ctx)
		if have := (storedPref{row.Provider, row.Model}); have != i.want {
			t.Errorf("issue %q = %+v, want %+v", i.title, have, i.want)
		}
	}
	for _, s := range flock {
		row := client.Sheep.Query().Where(sheep.Name(s.name)).OnlyX(ctx)
		if have := (storedPref{string(row.Provider), row.Model}); have != s.want {
			t.Errorf("sheep %s = %+v, want %+v", s.name, have, s.want)
		}
	}
	if v := userVersion(t, sqlDB); v != storedModelsVersion {
		t.Errorf("user_version = %d, want %d", v, storedModelsVersion)
	}

	// Once per database: after the repair a claude row holding this name was
	// written through Pref.Apply, so somebody chose it for claude.
	client.Sheep.Update().Where(sheep.Name("claude")).SetModel(endpointID).ExecX(ctx)
	again, err := RepairStoredModels(ctx, sqlDB, "claude", []string{endpointID})
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Cleared) != 0 || again.Pinned != 0 {
		t.Errorf("second repair = %+v, want nothing", again)
	}
	if row := client.Sheep.Query().Where(sheep.Name("claude")).OnlyX(ctx); row.Model != endpointID {
		t.Errorf("second repair cleared a model stored after the first one")
	}
}

// The provider a model-only row is fixed to is the one it follows at the
// repair, and without embedded endpoints there is nothing to recognise.
func TestRepairStoredModelsFollowsGlobalEmbedded(t *testing.T) {
	ctx := context.Background()
	client, sqlDB := upgradedDB(t)
	proj := seedProject(t, client, "model-only", storedPref{"", endpointID})
	seedIssue(t, client, proj, "model-only", storedPref{"", endpointID})
	client.Sheep.Create().SetName("moved").SetProvider(sheep.ProviderClaude).SetModel(endpointID).SaveX(ctx)

	got, err := RepairStoredModels(ctx, sqlDB, "embedded", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Cleared) != 0 || got.Pinned != 2 {
		t.Errorf("repair = %+v, want nothing cleared and 2 pinned", got)
	}
	if row := client.Project.GetX(ctx, proj.ID); row.DefaultProvider != "embedded" || row.DefaultModel != endpointID {
		t.Errorf("project = %s/%s, want embedded/%s", row.DefaultProvider, row.DefaultModel, endpointID)
	}
	if row := client.Issue.Query().OnlyX(ctx); row.Provider != "embedded" || row.Model != endpointID {
		t.Errorf("issue = %s/%s, want embedded/%s", row.Provider, row.Model, endpointID)
	}
	if row := client.Sheep.Query().OnlyX(ctx); row.Model != endpointID {
		t.Errorf("sheep model = %q, want it left alone without endpoint IDs", row.Model)
	}
	if v := userVersion(t, sqlDB); v != storedModelsVersion {
		t.Errorf("user_version = %d, want %d", v, storedModelsVersion)
	}
}
