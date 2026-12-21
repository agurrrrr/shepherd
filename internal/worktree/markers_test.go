package worktree

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

// SyncWithMarkers brings the project folder's state into the worktree and, on
// conflict, leaves git conflict markers in the worktree without touching the
// project folder. After the markers are resolved, Merge applies the result.
func TestSyncWithMarkersResolvesThroughMerge(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "f.txt", "l1\nl2\nl3\n")
	commitAll(t, repo, "init")
	start := takeSnapshot(t, repo)

	m := newManager(t)
	wt := ensureThread(t, m, repo, "p", "thread", start)
	writeFile(t, wt.WorkDir, "f.txt", "l1\nl2-agent\nl3\n")
	writeFile(t, repo, "f.txt", "l1\nl2-user\nl3\n")
	projectBefore := dirContents(t, repo)

	res, err := m.SyncWithMarkers(context.Background(), SyncSpec{ProjectDir: repo, Key: "thread"})
	if err != nil {
		t.Fatalf("SyncWithMarkers error = %v", err)
	}
	if res.State != Conflict {
		t.Fatalf("State = %q; want %q", res.State, Conflict)
	}
	if !reflect.DeepEqual(res.Conflicts, []string{"f.txt"}) {
		t.Fatalf("Conflicts = %v; want [f.txt]", res.Conflicts)
	}
	if len(res.Files) == 0 {
		t.Fatal("Files is empty; want the merged files")
	}
	if !reflect.DeepEqual(dirContents(t, repo), projectBefore) {
		t.Fatal("SyncWithMarkers changed the project folder")
	}
	got := readFile(t, wt.WorkDir, "f.txt")
	for _, want := range []string{"<<<<<<<", "l2-agent", "=======", "l2-user", ">>>>>>>"} {
		if !strings.Contains(got, want) {
			t.Fatalf("worktree f.txt missing %q:\n%s", want, got)
		}
	}

	// Resolve both intents in place, then the normal Merge lands cleanly.
	writeFile(t, wt.WorkDir, "f.txt", "l1\nl2-agent l2-user\nl3\n")
	merged := mergeThread(t, m, repo, "thread")
	if merged.State != Merged {
		t.Fatalf("Merge after resolution State = %q, want %q", merged.State, Merged)
	}
	if got := readFile(t, repo, "f.txt"); got != "l1\nl2-agent l2-user\nl3\n" {
		t.Fatalf("project f.txt = %q, want the resolved content", got)
	}
}

// Without a conflict SyncWithMarkers applies the project changes to the
// worktree and advances the baseline so Merge does not reapply them.
func TestSyncWithMarkersCleanMerge(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "f.txt", "one\n")
	writeFile(t, repo, "other.txt", "base\n")
	commitAll(t, repo, "init")
	start := takeSnapshot(t, repo)

	m := newManager(t)
	wt := ensureThread(t, m, repo, "p", "thread", start)
	writeFile(t, repo, "other.txt", "project\n")

	res, err := m.SyncWithMarkers(context.Background(), SyncSpec{ProjectDir: repo, Key: "thread"})
	if err != nil {
		t.Fatalf("SyncWithMarkers error = %v", err)
	}
	if res.State != Merged {
		t.Fatalf("State = %q; want %q", res.State, Merged)
	}
	if len(res.Conflicts) != 0 {
		t.Fatalf("Conflicts = %v; want none", res.Conflicts)
	}
	if got := readFile(t, wt.WorkDir, "other.txt"); got != "project\n" {
		t.Fatalf("worktree other.txt = %q, want project change", got)
	}

	writeFile(t, wt.WorkDir, "f.txt", "agent\n")
	merged := mergeThread(t, m, repo, "thread")
	if merged.State != Merged {
		t.Fatalf("Merge State = %q, want %q", merged.State, Merged)
	}
	if got := readFile(t, repo, "other.txt"); got != "project\n" {
		t.Fatalf("project other.txt = %q, want it unchanged", got)
	}
	if got := readFile(t, repo, "f.txt"); got != "agent\n" {
		t.Fatalf("project f.txt = %q, want agent change", got)
	}
}
