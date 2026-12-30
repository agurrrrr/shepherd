package worktree

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"testing"
	"time"
)

// writeNulFile makes a real file called nul with the given age.
func writeNulFile(t *testing.T, dir, name string, age time.Duration) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		full = verbatimPath(full)
	}
	if err := os.WriteFile(full, []byte("export const labels = {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-age)
	if err := os.Chtimes(full, at, at); err != nil {
		t.Fatal(err)
	}
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestRemoveNulFiles(t *testing.T) {
	since := time.Now().Add(-time.Minute)
	const old = time.Hour

	t.Run("repository", func(t *testing.T) {
		repo := newRepo(t)
		writeFile(t, repo, "f.txt", "x\n")
		commitAll(t, repo, "init")
		writeNulFile(t, repo, "nul", 0)
		writeNulFile(t, repo, "nul.js", 0)
		writeNulFile(t, repo, "web/src/NUL", 0)
		writeNulFile(t, repo, "web/src/NUL.log", 0)
		writeNulFile(t, repo, "docs/nul", old)
		writeFile(t, repo, "api/.gitignore", "nul\nnul.txt\n")
		writeNulFile(t, repo, "api/nul", 0)
		writeNulFile(t, repo, "api/nul.txt", 0)
		writeFile(t, repo, "web/null", "x\n")
		writeFile(t, repo, "web/null.js", "x\n")
		writeFile(t, repo, "web/nul2.js", "x\n")

		got, err := RemoveNulFiles(context.Background(), repo, since)
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"nul", "nul.js", "web/src/NUL", "web/src/NUL.log", "api/nul", "api/nul.txt"}; !reflect.DeepEqual(got, want) {
			t.Errorf("removed %q, want %q", got, want)
		}
		if got := dirNames(t, filepath.Join(repo, "web", "src")); len(got) != 0 {
			t.Errorf("web/src holds %q after the cleanup", got)
		}
		if got := dirNames(t, filepath.Join(repo, "docs")); !reflect.DeepEqual(got, []string{"nul"}) {
			t.Errorf("docs holds %q, want the file from before the run", got)
		}
		if got := dirNames(t, filepath.Join(repo, "web")); !reflect.DeepEqual(got, []string{"nul2.js", "null", "null.js", "src"}) {
			t.Errorf("web holds %q, want null names kept", got)
		}
	})

	t.Run("bundle", func(t *testing.T) {
		project := t.TempDir()
		newChildRepo(t, project, "api", true)
		newChildRepo(t, project, "web", true)
		writeNulFile(t, project, "nul", 0)
		writeNulFile(t, project, "nul.log", 0)
		writeNulFile(t, project, "api/nul", 0)
		writeNulFile(t, project, "api/nul.json", 0)
		writeNulFile(t, project, "web/src/nul", 0)

		got, err := RemoveNulFiles(context.Background(), project, since)
		if err != nil {
			t.Fatal(err)
		}
		sort.Strings(got)
		if want := []string{"api/nul", "api/nul.json", "nul", "nul.log", "web/src/nul"}; !reflect.DeepEqual(got, want) {
			t.Errorf("removed %q, want %q", got, want)
		}
		if got := dirNames(t, project); !reflect.DeepEqual(got, []string{"api", "web"}) {
			t.Errorf("project folder holds %q, want only the repositories", got)
		}
	})

	t.Run("plain folder", func(t *testing.T) {
		dir := t.TempDir()
		writeNulFile(t, dir, "nul", 0)
		writeNulFile(t, dir, "keep.txt", 0)
		got, err := RemoveNulFiles(context.Background(), dir, since)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, []string{"nul"}) || !reflect.DeepEqual(dirNames(t, dir), []string{"keep.txt"}) {
			t.Errorf("removed %q, folder holds %q", got, dirNames(t, dir))
		}
	})
}

// On Windows, untracked files named nul or nul.* are left out of snapshots.
// Dirty checks must agree, or a thread with only such a file looks unmerged,
// cannot be removed without Force, and orphan cleanup keeps it forever.
func TestDirtyIgnoresNulFilesOnWindows(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	writeFile(t, repo, "f.txt", "one\n")
	commitAll(t, repo, "init")

	orig := hostIsWindows
	hostIsWindows = true
	t.Cleanup(func() { hostIsWindows = orig })

	writeNulFile(t, repo, "nul", 0)
	writeNulFile(t, repo, "nul.js", 0)
	writeNulFile(t, repo, "web/nul.log", 0)
	if dirty, err := worktreeDirty(ctx, repo, nil); err != nil || dirty {
		t.Errorf("worktreeDirty with only nul files = %v, %v; want false, nil", dirty, err)
	}
	writeFile(t, repo, "other.txt", "x\n")
	if dirty, err := worktreeDirty(ctx, repo, nil); err != nil || !dirty {
		t.Errorf("worktreeDirty with another file = %v, %v; want true, nil", dirty, err)
	}
}

func TestVerbatimPath(t *testing.T) {
	for in, want := range map[string]string{
		`C:\work\nul`:          `\\?\C:\work\nul`,
		`\\server\share\p\nul`: `\\?\UNC\server\share\p\nul`,
		`\\?\C:\work\proj\nul`: `\\?\C:\work\proj\nul`,
	} {
		if got := verbatimPath(in); got != want {
			t.Errorf("verbatimPath(%q) = %q, want %q", in, got, want)
		}
	}
}

// A file called nul in one repository of a bundle used to fail every merge and
// sync of the conversation on Windows, and the worktree could not be removed.
func TestBundleWithNulFileMergesSyncsAndIsRemoved(t *testing.T) {
	ctx := context.Background()
	project := t.TempDir()
	for _, name := range []string{"api", "web"} {
		dir := newChildRepo(t, project, name, false)
		writeFile(t, dir, "f.txt", "one\n")
		commitAll(t, dir, "init")
	}
	m := Manager{Root: filepath.Join(t.TempDir(), "worktrees")}
	spec := Spec{Project: "p", ProjectDir: project, Key: "thread-1"}

	writeNulFile(t, project, "web/nul", 0)
	wt, err := m.Ensure(ctx, spec)
	if err != nil {
		t.Fatalf("Ensure with nul in the project folder: %v", err)
	}
	writeFile(t, wt.WorkDir, "api/new.txt", "from the conversation\n")
	writeNulFile(t, wt.WorkDir, "api/nul", 0)
	res, err := m.Merge(ctx, MergeSpec{ProjectDir: project, Key: spec.Key})
	if err != nil || res.State != Merged {
		t.Fatalf("Merge = %v, %v; want merged", res.State, err)
	}
	if got := readFile(t, project, "api/new.txt"); got != "from the conversation\n" {
		t.Errorf("api/new.txt = %q", got)
	}

	writeFile(t, project, "web/f.txt", "two\n")
	if res, err := m.Sync(ctx, SyncSpec{ProjectDir: project, Key: spec.Key}); err != nil || res.State != Merged {
		t.Fatalf("Sync = %v, %v; want merged", res.State, err)
	}
	if got := readFile(t, wt.WorkDir, "web/f.txt"); got != "two\n" {
		t.Errorf("web/f.txt = %q after sync", got)
	}

	if err := m.Remove(ctx, project, spec.Key, RemoveOptions{Force: true, DeleteBranch: true}); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if pathIsDir(wt.Root) {
		t.Errorf("worktree folder %s is still there", wt.Root)
	}
	if _, err := m.Ensure(ctx, spec); err != nil {
		t.Errorf("Ensure after Remove: %v", err)
	}
}
