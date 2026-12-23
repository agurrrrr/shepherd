package worktree

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type bundleRerun struct {
	t       *testing.T
	project string
	m       Manager
	wt      Worktree
}

func newBundleRerun(t *testing.T) *bundleRerun {
	b := &bundleRerun{t: t, project: t.TempDir()}
	newChildRepo(t, b.project, "api", true)
	newChildRepo(t, b.project, "web", true)
	b.m = Manager{Root: filepath.Join(t.TempDir(), "worktrees")}
	b.ensure()
	return b
}

func (b *bundleRerun) ensure() {
	b.t.Helper()
	wt, err := b.m.Ensure(context.Background(), Spec{Project: "p", ProjectDir: b.project, Key: "k1"})
	if err != nil {
		b.t.Fatal(err)
	}
	b.wt = wt
}

func (b *bundleRerun) setup(force bool, steps ...SetupStep) error {
	_, err := RunSetup(context.Background(), SetupOptions{ProjectDir: b.project, WorkDir: b.wt.WorkDir, Steps: steps, Force: force})
	return err
}

func (b *bundleRerun) wantOutside(want ...string) {
	b.t.Helper()
	got, err := b.m.OutsideChanges(context.Background(), b.project, "k1")
	if err != nil || strings.Join(got.Files, ",") != strings.Join(want, ",") {
		b.t.Errorf("OutsideChanges = %v (truncated=%v, err=%v), want %v", got.Files, got.Truncated, err, want)
	}
}

func TestBundleRerunRunOutputsStayOut(t *testing.T) {
	t.Run("retry after failure", func(t *testing.T) {
		b := newBundleRerun(t)
		step := SetupStep{Kind: SetupRun, Command: `mkdir -p out && echo a > out/a.txt && test -f "$SHEPHERD_PROJECT_DIR/ready" && echo b > out/b.txt`}
		if b.setup(false, step) == nil {
			t.Fatal("first run must fail")
		}
		writeFile(t, b.project, "ready", "x\n")
		if err := b.setup(false, step); err != nil {
			t.Fatal(err)
		}
		b.wantOutside()
	})
	t.Run("force with a new output name", func(t *testing.T) {
		b := newBundleRerun(t)
		step := SetupStep{Kind: SetupRun, Command: `mkdir -p dist && echo js > "dist/app.$(cat "$SHEPHERD_PROJECT_DIR/ver").js"`}
		for _, ver := range []string{"1", "2"} {
			writeFile(t, b.project, "ver", ver)
			if err := b.setup(true, step); err != nil {
				t.Fatal(err)
			}
		}
		b.wantOutside()
	})
}

func TestBundleRerunKeepsConversationChanges(t *testing.T) {
	compose := SetupStep{Kind: SetupCopy, Path: "docker-compose.yml"}
	config := SetupStep{Kind: SetupCopy, Path: "config"}
	env := SetupStep{Kind: SetupCopy, Path: ".env"}
	cases := []struct {
		name   string
		first  SetupStep
		edit   string
		before func(b *bundleRerun)
		force  bool
		rerun  []SetupStep
	}{
		{"copy step dropped from the list", compose, "docker-compose.yml", nil, false, []SetupStep{env}},
		{"copy source gone", compose, "docker-compose.yml", func(b *bundleRerun) { os.Remove(filepath.Join(b.project, "docker-compose.yml")) }, true, []SetupStep{compose}},
		{"rerun fails before the copy step", compose, "docker-compose.yml", nil, false, []SetupStep{{Kind: SetupRun, Command: "exit 3"}, compose}},
		{"new file in a copied folder, step added", config, "config/new.ini", nil, false, []SetupStep{config, env}},
		{"new file in a copied folder, force", config, "config/new.ini", nil, true, []SetupStep{config}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newBundleRerun(t)
			writeFile(t, b.project, "docker-compose.yml", "services: {}\n")
			writeFile(t, b.project, "config/app.ini", "mode=1\n")
			writeFile(t, b.project, ".env", "A=1\n")
			if err := b.setup(false, tc.first); err != nil {
				t.Fatal(err)
			}
			writeFile(t, b.wt.Root, tc.edit, "by the conversation\n")
			b.wantOutside(tc.edit)
			if tc.before != nil {
				tc.before(b)
			}
			_ = b.setup(tc.force, tc.rerun...)
			if got := readFile(t, b.wt.Root, tc.edit); got != "by the conversation\n" {
				t.Fatalf("%s = %q", tc.edit, got)
			}
			b.wantOutside(tc.edit)
		})
	}
}

func TestBundleRecreatedRepositoryIsPrepared(t *testing.T) {
	b := newBundleRerun(t)
	writeFile(t, b.project, "web/.env", "W=1\n")
	step := SetupStep{Kind: SetupCopy, Path: "web/.env"}
	if err := b.setup(false, step); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(b.wt.Root, "web")); err != nil {
		t.Fatal(err)
	}
	b.ensure()
	if err := b.setup(false, step); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(b.wt.Root, "web", ".env")); err != nil {
		t.Errorf("recreated web is not prepared: %v", err)
	}
}

func TestBundleCopyOverScanLimit(t *testing.T) {
	b := newBundleRerun(t)
	for i := 0; i < maxBundleOutsideScanEntries+100; i++ {
		writeFile(t, b.project, fmt.Sprintf("data/f%04d.txt", i), "x\n")
	}
	if err := b.setup(false, SetupStep{Kind: SetupCopy, Path: "data"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		os.Remove(filepath.Join(b.wt.Root, "data", fmt.Sprintf("f%04d.txt", i)))
	}
	got, err := b.m.OutsideChanges(context.Background(), b.project, "k1")
	if err != nil || len(got.Files) != 0 || !got.Truncated {
		t.Errorf("%d unchanged copies reported (truncated=%v, err=%v)", len(got.Files), got.Truncated, err)
	}
}
