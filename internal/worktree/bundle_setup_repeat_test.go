package worktree

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestBundleRepeatedSetupLeavesNothing(t *testing.T) {
	run := func(command string) SetupStep { return SetupStep{Kind: SetupRun, Command: command} }
	copyEnv := SetupStep{Kind: SetupCopy, Path: ".env"}
	linkEnv := SetupStep{Kind: SetupLink, Path: ".env"}
	copyTools := SetupStep{Kind: SetupCopy, Path: "tools"}
	setPort := run("rm .env && echo PORT=3002 > .env")
	ready := run(`test -f "$SHEPHERD_PROJECT_DIR/ready"`)
	cases := []struct {
		name          string
		first, second []SetupStep
		force         bool
	}{
		{"retry after a later step failed", []SetupStep{copyEnv, setPort, ready}, []SetupStep{copyEnv, setPort, ready}, false},
		{"force", []SetupStep{copyEnv, setPort}, []SetupStep{copyEnv, setPort}, true},
		{"step added", []SetupStep{copyEnv, setPort}, []SetupStep{copyEnv, setPort, run("true")}, false},
		{"file in a copied folder", []SetupStep{copyTools, run("echo 1 > tools/lock")}, []SetupStep{copyTools, run("echo 1 > tools/lock")}, true},
		{"run replaces a link", []SetupStep{linkEnv, setPort}, []SetupStep{linkEnv, setPort}, true},
		{"copy widened after the source changed", []SetupStep{{Kind: SetupCopy, Path: "tools/app.ini"}}, []SetupStep{copyTools}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newBundleRerun(t)
			writeFile(t, b.project, ".env", "PORT=3000\n")
			writeFile(t, b.project, "tools/app.ini", "v=1\n")
			writeFile(t, b.project, "tools/lock", "0\n")
			_ = b.setup(false, tc.first...)
			b.wantOutside()
			writeFile(t, b.project, "ready", "")
			writeFile(t, b.project, "tools/app.ini", "v=2\n")
			if err := b.setup(tc.force, tc.second...); err != nil {
				t.Fatal(err)
			}
			b.wantNothingLeftByConversation()
		})
	}
}

func TestBundleRunFoldersDoNotBlockRemove(t *testing.T) {
	b := newBundleRerun(t)
	if err := b.setup(false, SetupStep{Kind: SetupRun, Command: "mkdir -p data/postgres"}); err != nil {
		t.Fatal(err)
	}
	b.wantNothingLeftByConversation()
}

func TestBundleOverlappingCopyPathsKeepOneRecordPerFile(t *testing.T) {
	b := newBundleRerun(t)
	writeFile(t, b.project, "cfg/sub/old.ini", "v=1\n")
	if err := b.setup(false, SetupStep{Kind: SetupCopy, Path: "cfg/sub"}); err != nil {
		t.Fatal(err)
	}
	b.wantOutside()
	writeFile(t, b.project, "cfg/sub/new.ini", "v=1\n")
	if err := b.setup(false, SetupStep{Kind: SetupCopy, Path: "cfg"}); err != nil {
		t.Fatal(err)
	}
	b.wantNothingLeftByConversation()
}

func TestBundleLinkForgetsTheFolderItReplaced(t *testing.T) {
	b := newBundleRerun(t)
	writeFile(t, b.project, "cfg/app.ini", "v=1\n")
	if err := b.setup(false, SetupStep{Kind: SetupRun, Command: "mkdir cfg && echo generated > cfg/app.ini"}); err != nil {
		t.Fatal(err)
	}
	if err := b.setup(false, SetupStep{Kind: SetupLink, Path: "cfg"}); err != nil {
		t.Fatal(err)
	}
	b.wantOutside()
	if err := os.Remove(filepath.Join(b.wt.Root, "cfg")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, b.wt.Root, "cfg/app.ini", "by the conversation\n")
	b.wantOutside("cfg/app.ini")
}

func TestBundleSetupKeepsRecordsWhenACopyParentBecomesAFile(t *testing.T) {
	b := newBundleRerun(t)
	writeFile(t, b.project, "tools/app.ini", "v=1\n")
	writeFile(t, b.project, ".env", "PORT=3000\n")
	env := SetupStep{Kind: SetupCopy, Path: ".env"}
	if err := b.setup(false, SetupStep{Kind: SetupCopy, Path: "tools/app.ini"}, env); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(b.wt.Root, "tools")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, b.wt.Root, "tools", "by the conversation\n")
	if err := b.setup(false, env, SetupStep{Kind: SetupRun, Command: "true"}); err != nil {
		t.Fatal(err)
	}
	b.wantOutside("tools")
}

func TestBundleRunOutputReplacedByAFolderIsForgotten(t *testing.T) {
	b := newBundleRerun(t)
	if err := b.setup(false, SetupStep{Kind: SetupRun, Command: "echo generated > data"}); err != nil {
		t.Fatal(err)
	}
	if err := b.setup(false, SetupStep{Kind: SetupRun, Command: "rm -f data && mkdir -p data/postgres"}); err != nil {
		t.Fatal(err)
	}
	b.wantOutside()
	if err := os.RemoveAll(filepath.Join(b.wt.Root, "data")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, b.wt.Root, "data", "by the conversation\n")
	b.wantOutside("data")
}

func TestBundleRunOutputUnderAFolderReplacedByAFileIsForgotten(t *testing.T) {
	b := newBundleRerun(t)
	if err := b.setup(false, SetupStep{Kind: SetupRun, Command: "mkdir -p out && echo generated > out/report.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := b.setup(false, SetupStep{Kind: SetupRun, Command: "rm -rf out && echo generated > out"}); err != nil {
		t.Fatal(err)
	}
	b.wantOutside()
	if err := os.Remove(filepath.Join(b.wt.Root, "out")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, b.wt.Root, "out/report.txt", "by the conversation\n")
	b.wantOutside("out/report.txt")
	if err := b.removeWithoutForce(); !errors.Is(err, ErrDirtyWorktree) {
		t.Errorf("Remove without Force = %v; want ErrDirtyWorktree", err)
	}
}
