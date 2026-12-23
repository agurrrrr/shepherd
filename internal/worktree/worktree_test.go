package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/agurrrrr/shepherd/internal/checkpoint"
)

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
}

func newRepo(t *testing.T) string {
	t.Helper()
	requireGit(t)
	dir := t.TempDir()
	gitRun(t, dir, "init", "-q", "-b", "main")
	gitRun(t, dir, "config", "user.name", "test")
	gitRun(t, dir, "config", "user.email", "test@example.com")
	gitRun(t, dir, "config", "core.autocrlf", "false")
	return dir
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitRaw(dir, nil, args...)
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(out)
}

func gitRaw(dir string, stdin []byte, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "LC_ALL=C",
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func commitAll(t *testing.T, dir, message string) string {
	t.Helper()
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-q", "-m", message)
	return gitRun(t, dir, "rev-parse", "HEAD")
}

func takeSnapshot(t *testing.T, dir string) string {
	t.Helper()
	snap, err := checkpoint.Take(context.Background(), dir, "", "test snapshot")
	if err != nil {
		t.Fatal(err)
	}
	return snap.Commit
}

func worktreePathsFromPorcelain(out string) []string {
	var paths []string
	for _, line := range strings.Split(out, "\n") {
		if p, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), "worktree "); ok {
			paths = append(paths, filepath.FromSlash(p))
		}
	}
	return paths
}

func hasGitWorktreePath(paths []string, want string) bool {
	for _, p := range paths {
		if samePath(p, want) {
			return true
		}
	}
	return false
}

func assertPath(t *testing.T, got, want string) {
	t.Helper()
	g := filepath.Clean(got)
	w := filepath.Clean(want)
	if g == w {
		return
	}
	if resolved, err := filepath.EvalSymlinks(g); err == nil {
		g = filepath.Clean(resolved)
	}
	if resolved, err := filepath.EvalSymlinks(w); err == nil {
		w = filepath.Clean(resolved)
	}
	if g != w {
		t.Fatalf("path = %q; want %q", got, want)
	}
}

func branchExists(t *testing.T, repo, branch string) bool {
	t.Helper()
	_, _, code, err := checkpoint.RunGit(context.Background(), repo, nil, nil,
		"rev-parse", "--verify", "-q", "refs/heads/"+branch+"^{commit}")
	if err != nil {
		t.Fatal(err)
	}
	return code == 0
}

func TestSupportedAndNotGitRepo(t *testing.T) {
	ctx := context.Background()
	nonRepo := t.TempDir()
	ok, reason := Supported(ctx, nonRepo)
	if ok || reason == "" {
		t.Fatalf("Supported(non-repo) = %v, %q; want false with a reason", ok, reason)
	}

	repo := newRepo(t)
	writeFile(t, repo, "sub/f.txt", "x\n")
	commitAll(t, repo, "init")
	if ok, reason := Supported(ctx, repo); !ok || reason != "" {
		t.Fatalf("Supported(repo) = %v, %q; want true, empty", ok, reason)
	}
	if ok, reason := Supported(ctx, filepath.Join(repo, "sub")); !ok || reason != "" {
		t.Fatalf("Supported(sub) = %v, %q; want true, empty", ok, reason)
	}

	m := Manager{Root: filepath.Join(t.TempDir(), "worktrees")}
	if _, err := m.Ensure(ctx, Spec{Project: "p", ProjectDir: nonRepo, Key: "k", StartPoint: "HEAD"}); !errors.Is(err, checkpoint.ErrNotGitRepo) {
		t.Fatalf("Ensure(non-repo) error = %v; want ErrNotGitRepo", err)
	}
	if _, err := m.List(ctx, nonRepo); !errors.Is(err, checkpoint.ErrNotGitRepo) {
		t.Fatalf("List(non-repo) error = %v; want ErrNotGitRepo", err)
	}
	if err := m.Remove(ctx, nonRepo, "k", RemoveOptions{}); !errors.Is(err, checkpoint.ErrNotGitRepo) {
		t.Fatalf("Remove(non-repo) error = %v; want ErrNotGitRepo", err)
	}
}

func TestEnsureCreatesFromSnapshotAndReuses(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	writeFile(t, repo, ".gitignore", ".env\n")
	writeFile(t, repo, "tracked.txt", "v1\n")
	head := commitAll(t, repo, "init")

	writeFile(t, repo, "tracked.txt", "v2\n")
	writeFile(t, repo, "newfile.txt", "new\n")
	writeFile(t, repo, ".env", "SECRET=1\n")
	start := takeSnapshot(t, repo)

	root := filepath.Join(t.TempDir(), "worktrees")
	m := Manager{Root: root}
	wt, err := m.Ensure(ctx, Spec{
		Project:    "myapp",
		ProjectDir: repo,
		Key:        "thread-12",
		StartPoint: start,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !wt.Created {
		t.Fatal("first Ensure Created = false; want true")
	}
	if wt.Branch != "shepherd/thread-12" {
		t.Fatalf("Branch = %q; want shepherd/thread-12", wt.Branch)
	}
	wantRoot := filepath.Join(root, "myapp", "thread-12")
	assertPath(t, wt.Root, wantRoot)
	assertPath(t, wt.WorkDir, wantRoot)
	if got := readFile(t, wt.Root, "tracked.txt"); got != "v2\n" {
		t.Fatalf("tracked.txt = %q; want snapshot content", got)
	}
	if got := readFile(t, wt.Root, "newfile.txt"); got != "new\n" {
		t.Fatalf("newfile.txt = %q; want snapshot content", got)
	}
	if _, err := os.Stat(filepath.Join(wt.Root, ".env")); !os.IsNotExist(err) {
		t.Fatalf(".env in worktree stat err = %v; want absent", err)
	}
	if status := gitRun(t, repo, "status", "--porcelain"); !strings.Contains(status, "tracked.txt") {
		t.Fatalf("project status = %q; want original modification preserved", status)
	}

	// A second Ensure reuses the worktree unchanged and ignores StartPoint.
	writeFile(t, wt.Root, "tracked.txt", "local edit\n")
	writeFile(t, wt.Root, "extra.txt", "keep\n")
	again, err := m.Ensure(ctx, Spec{
		Project:    "myapp",
		ProjectDir: repo,
		Key:        "thread-12",
		StartPoint: head,
	})
	if err != nil {
		t.Fatal(err)
	}
	if again.Created {
		t.Fatal("second Ensure Created = true; want false")
	}
	assertPath(t, again.Root, wantRoot)
	assertPath(t, again.WorkDir, wantRoot)
	if again.Branch != wt.Branch {
		t.Fatalf("second Branch = %q; want %q", again.Branch, wt.Branch)
	}
	if got := readFile(t, again.Root, "tracked.txt"); got != "local edit\n" {
		t.Fatalf("tracked.txt after reuse = %q; want local edit preserved", got)
	}
	if got := readFile(t, again.Root, "extra.txt"); got != "keep\n" {
		t.Fatalf("extra.txt after reuse = %q; want keep", got)
	}
	if got := gitRun(t, again.Root, "rev-parse", "HEAD"); got != start {
		t.Fatalf("worktree HEAD = %q; want start %q", got, start)
	}
}

func TestEnsureSubdirectoryProject(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	writeFile(t, repo, "sub/f.txt", "v1\n")
	writeFile(t, repo, "other/g.txt", "o1\n")
	commitAll(t, repo, "init")

	sub := filepath.Join(repo, "sub")
	writeFile(t, repo, "sub/f.txt", "v2\n")
	writeFile(t, repo, "sub/new.txt", "n\n")
	start := takeSnapshot(t, sub)

	root := filepath.Join(t.TempDir(), "worktrees")
	m := Manager{Root: root}
	wt, err := m.Ensure(ctx, Spec{
		Project:    "myapp",
		ProjectDir: sub,
		Key:        "thread-sub",
		StartPoint: start,
	})
	if err != nil {
		t.Fatal(err)
	}
	wantRoot := filepath.Join(root, "myapp", "thread-sub")
	assertPath(t, wt.Root, wantRoot)
	assertPath(t, wt.WorkDir, filepath.Join(wantRoot, "sub"))
	if got := readFile(t, wt.WorkDir, "f.txt"); got != "v2\n" {
		t.Fatalf("sub/f.txt = %q; want v2", got)
	}
	if got := readFile(t, wt.WorkDir, "new.txt"); got != "n\n" {
		t.Fatalf("sub/new.txt = %q; want n", got)
	}
	if _, err := os.Stat(filepath.Join(wt.Root, "other", "g.txt")); err != nil {
		t.Fatalf("other/g.txt missing in worktree: %v", err)
	}
}

func TestEnsureNoCommitRepo(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	writeFile(t, repo, "a.txt", "hello\n")
	start := takeSnapshot(t, repo)

	m := Manager{Root: filepath.Join(t.TempDir(), "worktrees")}
	wt, err := m.Ensure(ctx, Spec{Project: "p", ProjectDir: repo, Key: "empty", StartPoint: start})
	if err != nil {
		t.Fatal(err)
	}
	if !wt.Created {
		t.Fatal("Created = false; want true")
	}
	if got := readFile(t, wt.Root, "a.txt"); got != "hello\n" {
		t.Fatalf("a.txt = %q; want hello", got)
	}
}

func TestEnsureRecreatesWhenFolderDeleted(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	writeFile(t, repo, "f.txt", "v1\n")
	base := commitAll(t, repo, "init")
	start := takeSnapshot(t, repo)

	root := filepath.Join(t.TempDir(), "worktrees")
	m := Manager{Root: root}
	wt, err := m.Ensure(ctx, Spec{Project: "p", ProjectDir: repo, Key: "recover", StartPoint: start})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, wt.Root, "f.txt", "committed in branch\n")
	gitRun(t, wt.Root, "add", "f.txt")
	gitRun(t, wt.Root, "commit", "-q", "-m", "worktree commit")

	if err := os.RemoveAll(wt.Root); err != nil {
		t.Fatal(err)
	}
	if list, err := m.List(ctx, repo); err != nil {
		t.Fatal(err)
	} else if len(list) != 0 {
		t.Fatalf("List after folder delete = %+v; want empty", list)
	}

	// A different StartPoint must be ignored when the branch still exists. The
	// unmerged branch commit is discarded: recreated from the recorded baseline.
	recreated, err := m.Ensure(ctx, Spec{Project: "p", ProjectDir: repo, Key: "recover", StartPoint: base})
	if err != nil {
		t.Fatal(err)
	}
	if !recreated.Created || !recreated.Recreated {
		t.Fatalf("recreated Created=%v Recreated=%v; want true, true", recreated.Created, recreated.Recreated)
	}
	assertPath(t, recreated.Root, wt.Root)
	if got := readFile(t, recreated.Root, "f.txt"); got != "v1\n" {
		t.Fatalf("f.txt = %q; want last merged baseline content v1", got)
	}
	if got := gitRun(t, recreated.Root, "rev-parse", "HEAD"); got != start {
		t.Fatalf("HEAD = %q; want baseline %q", got, start)
	}
}

func TestEnsureRejectsInvalidKeysAndNames(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	writeFile(t, repo, "f.txt", "v1\n")
	commitAll(t, repo, "init")
	start := takeSnapshot(t, repo)

	root := filepath.Join(t.TempDir(), "worktrees")
	m := Manager{Root: root}
	badKeys := []string{
		"", ".", "..", "../escape", "a/b", `a\b`, "a..b", "thread 1", "thread\t1",
		".hidden", "trail.", "a.lock", "bad~1", "bad^1", "bad:1", "bad?1",
		"bad*1", "bad[1", "bad@{1", "line\nbreak",
	}
	for _, key := range badKeys {
		_, err := m.Ensure(ctx, Spec{Project: "p", ProjectDir: repo, Key: key, StartPoint: start})
		if !errors.Is(err, ErrInvalidKey) {
			t.Errorf("Ensure(key=%q) error = %v; want ErrInvalidKey", key, err)
		}
		if err := m.Remove(ctx, repo, key, RemoveOptions{Force: true, DeleteBranch: true}); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("Remove(key=%q) error = %v; want ErrInvalidKey", key, err)
		}
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("root exists after invalid keys (err=%v); want no worktree created", err)
	}

	for _, project := range []string{"", ".", "..", "a/b", `a\b`, "a..b", "bad:name"} {
		_, err := m.Ensure(ctx, Spec{Project: project, ProjectDir: repo, Key: "ok-key", StartPoint: start})
		if !errors.Is(err, ErrInvalidProject) {
			t.Errorf("Ensure(project=%q) error = %v; want ErrInvalidProject", project, err)
		}
	}

	for _, point := range []string{"", "-destructive", "0000000000000000000000000000000000000000"} {
		_, err := m.Ensure(ctx, Spec{Project: "p", ProjectDir: repo, Key: "ok-key", StartPoint: point})
		if !errors.Is(err, ErrInvalidStartPoint) {
			t.Errorf("Ensure(StartPoint=%q) error = %v; want ErrInvalidStartPoint", point, err)
		}
	}
}

func TestListAndRemoveProtectUserWorktreesAndBranches(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	writeFile(t, repo, "f.txt", "v1\n")
	commitAll(t, repo, "init")
	start := takeSnapshot(t, repo)

	root := filepath.Join(t.TempDir(), "worktrees")
	m := Manager{Root: root}
	managed, err := m.Ensure(ctx, Spec{Project: "p", ProjectDir: repo, Key: "mine", StartPoint: start})
	if err != nil {
		t.Fatal(err)
	}

	userWt := filepath.Join(t.TempDir(), "user-wt")
	gitRun(t, repo, "worktree", "add", "-q", "-b", "user-branch", userWt, "HEAD")
	gitRun(t, repo, "branch", "user-only", "HEAD")
	insideUserWt := filepath.Join(root, "p", "manual-user")
	gitRun(t, repo, "worktree", "add", "-q", "-b", "another-user-branch", insideUserWt, "HEAD")
	outerShepherdWt := filepath.Join(t.TempDir(), "outer-shepherd")
	gitRun(t, repo, "worktree", "add", "-q", "-b", "shepherd/outer", outerShepherdWt, "HEAD")

	list, err := m.List(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("List = %+v; want only the managed worktree", list)
	}
	assertPath(t, list[0].Root, managed.Root)
	if list[0].Branch != "shepherd/mine" {
		t.Fatalf("List branch = %q; want shepherd/mine", list[0].Branch)
	}

	for _, key := range []string{"user-branch", "manual-user", "user-only"} {
		if err := m.Remove(ctx, repo, key, RemoveOptions{Force: true, DeleteBranch: true}); err != nil {
			t.Fatalf("Remove(%q) error = %v; want nil (nothing managed)", key, err)
		}
	}
	if err := m.Remove(ctx, repo, "outer", RemoveOptions{Force: true, DeleteBranch: true}); !errors.Is(err, ErrBranchInUse) {
		t.Fatalf("Remove(outer) error = %v; want ErrBranchInUse", err)
	}
	if _, err := os.Stat(userWt); err != nil {
		t.Fatalf("user worktree removed: %v", err)
	}
	if _, err := os.Stat(insideUserWt); err != nil {
		t.Fatalf("user worktree inside root removed: %v", err)
	}
	if _, err := os.Stat(outerShepherdWt); err != nil {
		t.Fatalf("user worktree on shepherd branch removed: %v", err)
	}
	if !branchExists(t, repo, "user-branch") || !branchExists(t, repo, "user-only") ||
		!branchExists(t, repo, "another-user-branch") || !branchExists(t, repo, "shepherd/outer") {
		t.Fatal("a user branch was deleted")
	}

	if err := m.Remove(ctx, repo, "mine", RemoveOptions{DeleteBranch: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(managed.Root); !os.IsNotExist(err) {
		t.Fatalf("managed worktree still exists after Remove (err=%v)", err)
	}
	if branchExists(t, repo, "shepherd/mine") {
		t.Fatal("managed branch still exists after DeleteBranch")
	}
	list, err = m.List(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Fatalf("List after remove = %+v; want empty", list)
	}
	if err := m.Remove(ctx, repo, "mine", RemoveOptions{DeleteBranch: true}); err != nil {
		t.Fatalf("second Remove err = %v; want nil for missing worktree", err)
	}
}

func TestRemoveDirtyRequiresForce(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	writeFile(t, repo, "f.txt", "v1\n")
	commitAll(t, repo, "init")
	start := takeSnapshot(t, repo)

	root := filepath.Join(t.TempDir(), "worktrees")
	m := Manager{Root: root}
	wt, err := m.Ensure(ctx, Spec{Project: "p", ProjectDir: repo, Key: "dirty", StartPoint: start})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, wt.Root, "f.txt", "changed\n")
	writeFile(t, wt.Root, "untracked.txt", "u\n")

	if err := m.Remove(ctx, repo, "dirty", RemoveOptions{DeleteBranch: true}); !errors.Is(err, ErrDirtyWorktree) {
		t.Fatalf("Remove(dirty) error = %v; want ErrDirtyWorktree", err)
	}
	if _, err := os.Stat(wt.Root); err != nil {
		t.Fatalf("dirty worktree removed without Force: %v", err)
	}
	if !branchExists(t, repo, "shepherd/dirty") {
		t.Fatal("branch removed after refused Remove")
	}

	// Force removes the dirty worktree but keeps the branch when asked.
	if err := m.Remove(ctx, repo, "dirty", RemoveOptions{Force: true, DeleteBranch: false}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt.Root); !os.IsNotExist(err) {
		t.Fatalf("worktree still exists after Force Remove (err=%v)", err)
	}
	if !branchExists(t, repo, "shepherd/dirty") {
		t.Fatal("branch deleted when DeleteBranch=false")
	}

	again, err := m.Ensure(ctx, Spec{Project: "p", ProjectDir: repo, Key: "dirty", StartPoint: start})
	if err != nil {
		t.Fatal(err)
	}
	if !again.Created {
		t.Fatal("Ensure after Force remove Created = false; want true")
	}
	if got := readFile(t, again.Root, "f.txt"); got != "v1\n" {
		t.Fatalf("f.txt = %q; want branch content v1", got)
	}
	if err := m.Remove(ctx, repo, "dirty", RemoveOptions{DeleteBranch: true}); err != nil {
		t.Fatal(err)
	}
	if branchExists(t, repo, "shepherd/dirty") {
		t.Fatal("clean worktree branch not deleted")
	}

	// Removing an already deleted folder succeeds and clears stale metadata.
	wt2, err := m.Ensure(ctx, Spec{Project: "p", ProjectDir: repo, Key: "gone", StartPoint: start})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(wt2.Root); err != nil {
		t.Fatal(err)
	}
	if err := m.Remove(ctx, repo, "gone", RemoveOptions{DeleteBranch: true}); err != nil {
		t.Fatalf("Remove(deleted folder) err = %v; want nil", err)
	}
	if branchExists(t, repo, "shepherd/gone") {
		t.Fatal("branch for deleted folder still exists after DeleteBranch")
	}
}

func TestConcurrentEnsureDifferentKeys(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	writeFile(t, repo, "f.txt", "v1\n")
	commitAll(t, repo, "init")
	start := takeSnapshot(t, repo)

	altWt := filepath.Join(t.TempDir(), "alt-wt")
	gitRun(t, repo, "worktree", "add", "-q", "-b", "alt-head", altWt, "HEAD")

	root := filepath.Join(t.TempDir(), "worktrees")
	m := Manager{Root: root}

	for i := 0; i < 3; i++ {
		keyA := fmt.Sprintf("thread-a-%d", i)
		keyB := fmt.Sprintf("thread-b-%d", i)
		startCh := make(chan struct{})
		type result struct {
			wt  Worktree
			err error
		}
		results := make(chan result, 2)
		go func() {
			<-startCh
			wt, err := m.Ensure(ctx, Spec{Project: "p", ProjectDir: repo, Key: keyA, StartPoint: start})
			results <- result{wt, err}
		}()
		go func() {
			<-startCh
			// The second call resolves the same repository through another worktree.
			wt, err := m.Ensure(ctx, Spec{Project: "p", ProjectDir: altWt, Key: keyB, StartPoint: start})
			results <- result{wt, err}
		}()
		close(startCh)
		r1, r2 := <-results, <-results
		if r1.err != nil || r2.err != nil {
			t.Fatalf("iteration %d: errors = %v, %v; want both nil", i, r1.err, r2.err)
		}
		if !r1.wt.Created || !r2.wt.Created {
			t.Fatalf("iteration %d: Created = %v, %v; want true, true", i, r1.wt.Created, r2.wt.Created)
		}
		if r1.wt.Root == r2.wt.Root {
			t.Fatalf("iteration %d: both got root %q", i, r1.wt.Root)
		}
	}

	list, err := m.List(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 6 {
		t.Fatalf("List has %d entries; want 6", len(list))
	}
}

func TestLifecycleVisibleToGit(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	writeFile(t, repo, "f.txt", "v1\n")
	commitAll(t, repo, "init")
	start := takeSnapshot(t, repo)

	root := filepath.Join(t.TempDir(), "worktrees")
	m := Manager{Root: root}
	wt, err := m.Ensure(ctx, Spec{Project: "p", ProjectDir: repo, Key: "life", StartPoint: start})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, wt.Root, "f.txt", "edited\n")
	list, err := m.List(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("List = %+v; want 1", list)
	}
	worktrees := gitRun(t, repo, "worktree", "list", "--porcelain")
	if !hasGitWorktreePath(worktreePathsFromPorcelain(worktrees), wt.Root) {
		t.Fatalf("git worktree list does not contain %s:\n%s", wt.Root, worktrees)
	}
	branches := gitRun(t, repo, "branch", "--list", "shepherd/*")
	if !strings.Contains(branches, "shepherd/life") {
		t.Fatalf("git branch --list shepherd/* = %q; want shepherd/life", branches)
	}

	if err := m.Remove(ctx, repo, "life", RemoveOptions{Force: true, DeleteBranch: true}); err != nil {
		t.Fatal(err)
	}
	worktrees = gitRun(t, repo, "worktree", "list", "--porcelain")
	if hasGitWorktreePath(worktreePathsFromPorcelain(worktrees), wt.Root) {
		t.Fatalf("git worktree list still contains %s:\n%s", wt.Root, worktrees)
	}
	if branches := gitRun(t, repo, "branch", "--list", "shepherd/*"); branches != "" {
		t.Fatalf("git branch --list shepherd/* = %q; want empty", branches)
	}
}

// Find reports a missing worktree as ErrWorktreeNotFound and the managed
// worktree when it exists; Dirty reports uncommitted changes and treats a
// missing worktree as clean (#18).
func TestFindAndDirty(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "base.txt", "line one\n")
	commitAll(t, repo, "initial")
	m := Manager{Root: filepath.Join(t.TempDir(), "worktrees")}
	ctx := context.Background()

	dirty, err := m.Dirty(ctx, repo, "thread-1")
	if err != nil {
		t.Fatalf("Dirty on a missing worktree: %v", err)
	}
	if dirty {
		t.Error("Dirty = true on a missing worktree, want false")
	}
	if _, err := m.Find(ctx, repo, "thread-1"); !errors.Is(err, ErrWorktreeNotFound) {
		t.Errorf("Find on a missing worktree = %v, want ErrWorktreeNotFound", err)
	}

	snap := takeSnapshot(t, repo)
	wt, err := m.Ensure(ctx, Spec{Project: "repo", ProjectDir: repo, Key: "thread-1", StartPoint: snap})
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	found, err := m.Find(ctx, repo, "thread-1")
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if found.WorkDir != wt.WorkDir || found.Branch != "shepherd/thread-1" {
		t.Errorf("Find = %+v, want the worktree %+v", found, wt)
	}

	dirty, err = m.Dirty(ctx, repo, "thread-1")
	if err != nil {
		t.Fatalf("Dirty: %v", err)
	}
	if dirty {
		t.Error("Dirty = true on a fresh worktree, want false")
	}
	writeFile(t, wt.WorkDir, "agent.txt", "change\n")
	dirty, err = m.Dirty(ctx, repo, "thread-1")
	if err != nil {
		t.Fatalf("Dirty: %v", err)
	}
	if !dirty {
		t.Error("Dirty = false on a worktree with changes, want true")
	}
}

// ManagerForProject only reads an existing root: it falls back while the
// beside-project folder is missing and treats read paths as empty without
// creating the folder. ManagerForNewWorktree picks the root for adding a
// worktree, and Ensure creates the folder.
func TestManagerForProjectRootCreatedOnlyOnEnsure(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	repo := filepath.Join(parent, "sproj")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "init", "-q", "-b", "main")
	gitRun(t, repo, "config", "user.name", "test")
	gitRun(t, repo, "config", "user.email", "test@example.com")
	writeFile(t, repo, "base.txt", "line one\n")
	head := commitAll(t, repo, "initial")

	root := filepath.Join(parent, "sproj.worktrees")
	fallback := filepath.Join(t.TempDir(), "fallback")
	m := ManagerForProject(repo, fallback)
	assertPath(t, m.Root, fallback)

	list, err := m.List(ctx, repo)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 0 {
		t.Errorf("List = %+v, want empty", list)
	}
	if _, err := m.Find(ctx, repo, "thread-1"); !errors.Is(err, ErrWorktreeNotFound) {
		t.Errorf("Find = %v, want ErrWorktreeNotFound", err)
	}
	if err := m.Remove(ctx, repo, "thread-1", RemoveOptions{}); err != nil {
		t.Errorf("Remove: %v", err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("root %s exists after read paths: %v", root, err)
	}

	m = ManagerForNewWorktree(repo, fallback)
	assertPath(t, m.Root, root)
	wt, err := m.Ensure(ctx, Spec{Project: "sproj", ProjectDir: repo, Key: "thread-1", StartPoint: head})
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("root %s missing after Ensure: %v", root, err)
	}
	assertPath(t, ManagerForProject(repo, fallback).Root, root)
	if got, err := m.List(ctx, repo); err != nil || len(got) != 1 || got[0].Root != wt.Root {
		t.Errorf("List after Ensure = %+v (err %v), want [%s]", got, err, wt.Root)
	}
}

func TestManagerForProjectUnwritableParentFallsBack(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a non-root unix user")
	}
	ctx := context.Background()
	parent := t.TempDir()
	repo := filepath.Join(parent, "sproj")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "init", "-q", "-b", "main")
	gitRun(t, repo, "config", "user.name", "test")
	gitRun(t, repo, "config", "user.email", "test@example.com")
	writeFile(t, repo, "base.txt", "line one\n")
	head := commitAll(t, repo, "initial")
	if err := os.Chmod(parent, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
	fallback := filepath.Join(t.TempDir(), "fallback")
	m := ManagerForNewWorktree(repo, fallback)
	assertPath(t, m.Root, fallback)
	if _, err := os.Stat(filepath.Join(parent, "sproj.worktrees")); !os.IsNotExist(err) {
		t.Fatalf("candidate root exists with unwritable parent: %v", err)
	}
	wt, err := m.Ensure(ctx, Spec{Project: "sproj", ProjectDir: repo, Key: "thread-1", StartPoint: head})
	if err != nil {
		t.Fatalf("Ensure with unwritable parent: %v", err)
	}
	assertPath(t, wt.Root, filepath.Join(fallback, "sproj", "thread-1"))
}

func TestManagerForNewWorktreeBrokenRootSymlinkFallsBack(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	repo := filepath.Join(parent, "sproj")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "init", "-q", "-b", "main")
	gitRun(t, repo, "config", "user.name", "test")
	gitRun(t, repo, "config", "user.email", "test@example.com")
	writeFile(t, repo, "base.txt", "line one\n")
	head := commitAll(t, repo, "initial")
	root := filepath.Join(parent, "sproj.worktrees")
	if err := os.Symlink(filepath.Join(parent, "missing-target"), root); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	fallback := filepath.Join(t.TempDir(), "fallback")
	assertPath(t, ManagerForProject(repo, fallback).Root, fallback)
	m := ManagerForNewWorktree(repo, fallback)
	assertPath(t, m.Root, fallback)
	wt, err := m.Ensure(ctx, Spec{Project: "sproj", ProjectDir: repo, Key: "thread-1", StartPoint: head})
	if err != nil {
		t.Fatalf("Ensure with broken root symlink: %v", err)
	}
	assertPath(t, wt.Root, filepath.Join(fallback, "sproj", "thread-1"))
}
