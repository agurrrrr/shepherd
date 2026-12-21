package project

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/spf13/viper"
	_ "modernc.org/sqlite"

	"github.com/agurrrrr/shepherd/ent"
	"github.com/agurrrrr/shepherd/ent/sheep"
	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/db"
)

// TestMain redirects config writes to a throwaway file so viper resets in these
// tests can never truncate the operator's real ~/.shepherd/config.yaml.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "shepherd-project-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "testmain: mkdir temp config:", err)
		os.Exit(1)
	}
	config.UseTempConfigFile(filepath.Join(dir, "config.yaml"))

	code := m.Run()

	os.RemoveAll(dir)
	os.Exit(code)
}

// withProjectTestEnv isolates the DB, the config dir, and viper. Nothing here
// touches ~/.shepherd.
func withProjectTestEnv(t *testing.T) *ent.Client {
	t.Helper()

	sqlDB, err := sql.Open("sqlite", "file:project_"+t.Name()+"?mode=memory&cache=shared&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB("sqlite3", sqlDB)))
	if err := client.Schema.Create(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { client.Close() })

	prevDB := db.ReplaceClient(client)
	prevCfgDir := config.UseTempConfigDir(t.TempDir())
	viper.Reset()
	t.Cleanup(func() {
		viper.Reset()
		db.ReplaceClient(prevDB)
		config.UseTempConfigDir(prevCfgDir)
	})
	return client
}

// Project creation is independent of the sheep pool: it must never create,
// reuse, rename or assign a sheep, even with the old LLM naming switch on.
func TestAddWithResultDoesNotCreateOrRenameSheep(t *testing.T) {
	client := withProjectTestEnv(t)
	ctx := context.Background()
	viper.Set("sheep_name_llm_enabled", true)

	existing := client.Sheep.Create().
		SetName("메에롱").
		SetProvider(sheep.ProviderGrok).
		SetStatus(sheep.StatusIdle).
		SaveX(ctx)

	res := AddWithResult("tangbisil", "/tmp/tangbisil", "간식 관리")
	if res.Project == nil {
		t.Fatalf("project not created: %v", res.Err)
	}
	res2 := AddWithResult("dotforge", "/tmp/dotforge", "픽셀 아트")
	if res2.Project == nil {
		t.Fatalf("second project not created: %v", res2.Err)
	}

	sheepList, err := client.Sheep.Query().All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(sheepList) != 1 || sheepList[0].ID != existing.ID || sheepList[0].Name != "메에롱" {
		t.Fatalf("sheep pool changed by project creation: %+v", sheepList)
	}
	projects, err := client.Project.Query().All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(projects) != 2 {
		t.Fatalf("projects = %d, want 2", len(projects))
	}
	for _, p := range projects {
		if p.DefaultProvider != "" {
			t.Errorf("project %s default_provider = %q, want empty", p.Name, p.DefaultProvider)
		}
	}
}

func TestAddWithResultDuplicate(t *testing.T) {
	withProjectTestEnv(t)

	first := AddWithResult("demo", "/tmp/demo", "")
	if first.Project == nil {
		t.Fatalf("first add: %v", first.Err)
	}
	second := AddWithResult("demo", "/tmp/demo", "")
	if second.Project != nil {
		t.Fatalf("duplicate project was created")
	}
	if second.Err == nil {
		t.Fatal("duplicate project should return an error")
	}
}

func TestRemoveProjectKeepsSheep(t *testing.T) {
	client := withProjectTestEnv(t)
	ctx := context.Background()

	sh := client.Sheep.Create().SetName("양동이").SaveX(ctx)
	client.Project.Create().SetName("demo").SetPath("/tmp/demo").SaveX(ctx)
	if err := Remove("demo", false); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if n, err := client.Project.Query().Count(ctx); err != nil || n != 0 {
		t.Fatalf("project still exists after remove: count=%d err=%v", n, err)
	}
	if got, err := client.Sheep.Get(ctx, sh.ID); err != nil || got.Name != "양동이" {
		t.Fatalf("sheep removed with project: %v %v", got, err)
	}
}
