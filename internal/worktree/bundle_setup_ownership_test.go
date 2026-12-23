package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func (b *bundleRerun) removeWithoutForce() error {
	return b.m.Remove(context.Background(), b.project, "k1", RemoveOptions{DeleteBranch: true})
}

func (b *bundleRerun) wantNothingLeftByConversation() {
	b.t.Helper()
	b.wantOutside()
	if err := b.removeWithoutForce(); err != nil {
		b.t.Errorf("Remove without Force: %v", err)
	}
}

func TestBundleSetupOutputsStayOut(t *testing.T) {
	tools := SetupStep{Kind: SetupCopy, Path: "tools"}
	env := SetupStep{Kind: SetupCopy, Path: ".env"}
	modules := SetupStep{Kind: SetupLink, Path: "node_modules"}
	run := func(command string) SetupStep { return SetupStep{Kind: SetupRun, Command: command} }
	touch := run("echo '{\"a\":1}' >> tools/package.json")
	cases := []struct {
		name       string
		first      []SetupStep
		dropSource bool
		rerun      []SetupStep
	}{
		{"run writes under a copied folder", []SetupStep{tools, run("mkdir -p tools/node_modules && echo x > tools/node_modules/i.js")}, false, nil},
		{"run creates a copy path without a source", []SetupStep{env, run("[ -f .env ] || echo A=1 > .env")}, false, nil},
		{"run creates a link path without a source", []SetupStep{modules, run("mkdir -p node_modules && echo x > node_modules/i.js")}, false, nil},
		{"run rewrites a copy that left the list", []SetupStep{tools}, false, []SetupStep{touch}},
		{"run rewrites a copy whose source is gone", []SetupStep{tools, touch}, true, []SetupStep{tools, touch}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newBundleRerun(t)
			writeFile(t, b.project, "tools/package.json", "{}\n")
			if err := b.setup(false, tc.first...); err != nil {
				t.Fatal(err)
			}
			if tc.dropSource {
				os.RemoveAll(filepath.Join(b.project, "tools"))
			}
			if tc.rerun != nil {
				if err := b.setup(true, tc.rerun...); err != nil {
					t.Fatal(err)
				}
			}
			b.wantNothingLeftByConversation()
		})
	}
	t.Run("copy stops half way", func(t *testing.T) {
		b := newBundleRerun(t)
		writeFile(t, b.project, "tools/a.txt", "a\n")
		writeFile(t, b.project, ".env", "A=1\n")
		if err := os.Symlink(t.TempDir(), filepath.Join(b.project, "tools", "z")); err != nil {
			t.Fatal(err)
		}
		if b.setup(false, tools) == nil {
			t.Fatal("copy must fail on a link that leaves the project folder")
		}
		if err := b.setup(false, env); err != nil {
			t.Fatal(err)
		}
		b.wantNothingLeftByConversation()
	})
}

func TestBundleRerunKeepsConversationFileTouchedByRun(t *testing.T) {
	b := newBundleRerun(t)
	format := SetupStep{Kind: SetupRun, Command: "touch plan.md && sed -i 's/ *$//' plan.md"}
	writeFile(t, b.wt.Root, "plan.md", "by the conversation  \n")
	if err := b.setup(false, format); err != nil {
		t.Fatal(err)
	}
	b.wantOutside("plan.md")
	if err := b.removeWithoutForce(); !errors.Is(err, ErrDirtyWorktree) {
		t.Errorf("Remove without Force = %v, want ErrDirtyWorktree", err)
	}
}

func TestBundleSetupScanLimitIsVisible(t *testing.T) {
	fill := SetupStep{Kind: SetupRun, Command: `rm -rf out && mkdir out && cd out && for i in $(seq 1 "$(cat "$SHEPHERD_PROJECT_DIR/n")"); do echo x > "f$i.txt"; done`}
	over := fmt.Sprint(maxBundleOutsideScanEntries + 100)
	t.Run("run outputs over the limit", func(t *testing.T) {
		b := newBundleRerun(t)
		writeFile(t, b.project, "n", over)
		if err := b.setup(false, fill); err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 300; i++ {
			os.Remove(filepath.Join(b.wt.Root, "out", fmt.Sprintf("f%d.txt", i)))
		}
		got, err := b.m.OutsideChanges(context.Background(), b.project, "k1")
		if err != nil || !got.Truncated {
			t.Errorf("%d files, truncated=%v, err=%v; want truncated", len(got.Files), got.Truncated, err)
		}
	})
	t.Run("scan before the steps over the limit", func(t *testing.T) {
		b := newBundleRerun(t)
		writeFile(t, b.project, "n", over)
		if err := b.setup(false, fill); err != nil {
			t.Fatal(err)
		}
		writeFile(t, b.wt.Root, "zzz.txt", "by the conversation\n")
		writeFile(t, b.project, "n", "10")
		if err := b.setup(true, fill); err != nil {
			t.Fatal(err)
		}
		if err := b.removeWithoutForce(); !errors.Is(err, ErrDirtyWorktree) {
			t.Errorf("Remove without Force = %v, want ErrDirtyWorktree", err)
		}
	})
}
