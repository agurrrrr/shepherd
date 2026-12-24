package worktree

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBundleUnreadableOutsideFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod 000 does not block root")
	}
	ctx := context.Background()
	b := newBundleRerun(t)
	writeFile(t, b.project, ".env", "A=1\n")
	steps := []SetupStep{
		{Kind: SetupCopy, Path: ".env"},
		{Kind: SetupRun, Command: "mkdir -p data/pg && echo x > data/pg/PG_VERSION"},
	}
	if err := b.setup(false, steps...); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(b.wt.Root, "data", "pg")
	if err := os.Chmod(blocked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(blocked, 0o755)
		_ = os.Chmod(filepath.Dir(blocked), 0o755)
	})
	writeFile(t, b.wt.Root, "z-notes.txt", "by the conversation\n")

	report, err := b.m.OutsideChanges(ctx, b.project, "k1")
	if err != nil {
		t.Fatalf("OutsideChanges with unreadable folder: %v", err)
	}
	if strings.Join(report.Files, ",") != "z-notes.txt" || !report.Truncated {
		t.Errorf("OutsideChanges = %v (truncated=%v, err=%v); want [z-notes.txt] truncated", report.Files, report.Truncated, err)
	}

	ran, err := RunSetup(ctx, SetupOptions{
		ProjectDir: b.project,
		WorkDir:    b.wt.WorkDir,
		Steps:      []SetupStep{{Kind: SetupCopy, Path: ".env"}},
		Force:      true,
	})
	if err != nil || !ran {
		t.Fatalf("copy-only Force RunSetup = ran %v err %v; want executed", ran, err)
	}

	ran, err = RunSetup(ctx, SetupOptions{
		ProjectDir: b.project,
		WorkDir:    b.wt.WorkDir,
		Steps:      []SetupStep{{Kind: SetupRun, Command: "echo ran > ran.txt"}},
		Force:      true,
	})
	if err != nil || !ran {
		t.Fatalf("run Force RunSetup = ran %v err %v; want executed", ran, err)
	}
	if got := readFile(t, b.wt.Root, "ran.txt"); got != "ran\n" {
		t.Errorf("ran.txt = %q, want ran output", got)
	}
	st, err := loadBundleSetupState(b.wt.Root)
	if err != nil {
		t.Fatal(err)
	}
	if st.Bundle == nil || !st.Bundle.Truncated {
		t.Errorf("bundle setup record Truncated = %v, want true", st.Bundle != nil && st.Bundle.Truncated)
	}

	report, err = b.m.OutsideChanges(ctx, b.project, "k1")
	if err != nil {
		t.Fatalf("OutsideChanges after run setup: %v", err)
	}
	if strings.Join(report.Files, ",") != "z-notes.txt" || !report.Truncated {
		t.Errorf("OutsideChanges after run setup = %v (truncated=%v, err=%v); want [z-notes.txt] truncated", report.Files, report.Truncated, err)
	}
	if dirty, err := b.m.Dirty(ctx, b.project, "k1"); err != nil || dirty {
		t.Errorf("Dirty with unreadable outside folder = %v, %v; want false", dirty, err)
	}
	if res, err := b.m.Merge(ctx, MergeSpec{ProjectDir: b.project, Key: "k1", DryRun: true}); err != nil || res.State != UpToDate {
		t.Errorf("Merge with unreadable outside folder = %v, %v; want up to date", res.State, err)
	}

	if err := b.removeWithoutForce(); !errors.Is(err, ErrDirtyWorktree) {
		t.Errorf("Remove without Force with unreadable outside folder = %v; want ErrDirtyWorktree", err)
	}
	if _, err := os.Stat(b.wt.Root); err != nil {
		t.Fatalf("bundle folder gone after refused Remove: %v", err)
	}

	forceErr := b.m.Remove(ctx, b.project, "k1", RemoveOptions{DeleteBranch: true, Force: true})
	if forceErr == nil {
		t.Fatal("Force Remove with unreadable outside folder = nil; want error naming the remaining path")
	}
	if !strings.Contains(forceErr.Error(), blocked) {
		t.Errorf("Force Remove error = %v; want remaining path %s", forceErr, blocked)
	}
	if _, err := os.Stat(blocked); err != nil {
		t.Errorf("unreadable folder after Force Remove: %v; want it to remain", err)
	}
	if _, err := os.Stat(filepath.Join(b.wt.Root, "data")); err != nil {
		t.Errorf("parent folder after Force Remove: %v; want it to remain", err)
	}
	for _, repo := range []string{"api", "web"} {
		repoDir := filepath.Join(b.project, repo)
		if branchExists(t, repoDir, "shepherd/k1") {
			t.Errorf("%s branch shepherd/k1 remains after Force Remove", repo)
		}
		if baselineExists(t, repoDir, "k1") {
			t.Errorf("%s baseline k1 remains after Force Remove", repo)
		}
		if worktreePathPresent(t, repoDir, b.wt.Root) {
			t.Errorf("%s still lists removed k1 worktree", repo)
		}
	}
}

func TestBundleUnreadableOutsideFolderPermissionsRestored(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod 000 does not block root")
	}
	ctx := context.Background()
	b := newBundleRerun(t)
	if err := b.setup(false, SetupStep{Kind: SetupRun, Command: "mkdir -p data/pg && echo x > data/pg/PG_VERSION"}); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(b.wt.Root, "data", "pg")
	if err := os.Chmod(blocked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(blocked, 0o755)
		_ = os.Chmod(filepath.Dir(blocked), 0o755)
	})
	writeFile(t, b.wt.Root, "z-notes.txt", "by the conversation\n")

	report, err := b.m.OutsideChanges(ctx, b.project, "k1")
	if err != nil || !report.Truncated || strings.Join(report.Files, ",") != "z-notes.txt" {
		t.Fatalf("OutsideChanges while unreadable = %v (truncated=%v, err=%v); want truncated [z-notes.txt]", report.Files, report.Truncated, err)
	}
	if err := os.Chmod(blocked, 0o755); err != nil {
		t.Fatal(err)
	}
	report, err = b.m.OutsideChanges(ctx, b.project, "k1")
	if err != nil || report.Truncated || strings.Join(report.Files, ",") != "z-notes.txt" {
		t.Fatalf("OutsideChanges after restoring permissions = %v (truncated=%v, err=%v); want [z-notes.txt]", report.Files, report.Truncated, err)
	}
	if err := os.Remove(filepath.Join(b.wt.Root, "z-notes.txt")); err != nil {
		t.Fatal(err)
	}
	if err := b.removeWithoutForce(); err != nil {
		t.Fatalf("Remove without Force after restoring permissions: %v", err)
	}
	if _, err := os.Stat(b.wt.Root); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("bundle folder exists after Remove (err=%v)", err)
	}
}

func TestBundleUnreadableOutsideFolderTruncatedStaysAfterRestore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod 000 does not block root")
	}
	ctx := context.Background()
	b := newBundleRerun(t)
	if err := b.setup(false, SetupStep{Kind: SetupRun, Command: "mkdir -p data/pg && echo x > data/pg/PG_VERSION"}); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(b.wt.Root, "data", "pg")
	if err := os.Chmod(blocked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(blocked, 0o755) })
	ran, err := RunSetup(ctx, SetupOptions{
		ProjectDir: b.project,
		WorkDir:    b.wt.WorkDir,
		Steps:      []SetupStep{{Kind: SetupRun, Command: "echo ran > ran.txt"}},
		Force:      true,
	})
	if err != nil || !ran {
		t.Fatalf("RunSetup with unreadable outside folder = ran %v err %v; want executed", ran, err)
	}
	if err := os.Chmod(blocked, 0o755); err != nil {
		t.Fatal(err)
	}

	report, err := b.m.OutsideChanges(ctx, b.project, "k1")
	if err != nil || !report.Truncated || len(report.Files) != 0 {
		t.Errorf("OutsideChanges after restoring permissions = %v (truncated=%v, err=%v); want empty and still truncated from setup record", report.Files, report.Truncated, err)
	}
	if err := b.removeWithoutForce(); !errors.Is(err, ErrDirtyWorktree) {
		t.Errorf("Remove without Force after restoring permissions = %v; want ErrDirtyWorktree", err)
	}
	if err := b.m.Remove(ctx, b.project, "k1", RemoveOptions{DeleteBranch: true, Force: true}); err != nil {
		t.Fatalf("Force Remove after restoring permissions: %v", err)
	}
	if _, err := os.Stat(b.wt.Root); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("bundle folder exists after Force Remove (err=%v)", err)
	}
}

func TestBundleUnreadableOutsideFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod 000 does not block root")
	}
	ctx := context.Background()
	b := newBundleRerun(t)
	secret := filepath.Join(b.wt.Root, "secret.txt")
	writeFile(t, b.wt.Root, "secret.txt", "secret\n")
	if err := os.Chmod(secret, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(secret, 0o644) })
	writeFile(t, b.wt.Root, "z-notes.txt", "by the conversation\n")

	report, err := b.m.OutsideChanges(ctx, b.project, "k1")
	if err != nil {
		t.Fatalf("OutsideChanges with unreadable file: %v", err)
	}
	if strings.Join(report.Files, ",") != "z-notes.txt" || !report.Truncated {
		t.Errorf("OutsideChanges = %v (truncated=%v, err=%v); want [z-notes.txt] truncated", report.Files, report.Truncated, err)
	}
}
