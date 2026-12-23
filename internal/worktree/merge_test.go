package worktree

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/agurrrrr/shepherd/internal/checkpoint"
)

func newManager(t *testing.T) Manager {
	t.Helper()
	return Manager{Root: filepath.Join(t.TempDir(), "worktrees")}
}

func ensureThread(t *testing.T, m Manager, projectDir, project, key, start string) Worktree {
	t.Helper()
	wt, err := m.Ensure(context.Background(), Spec{
		Project:    project,
		ProjectDir: projectDir,
		Key:        key,
		StartPoint: start,
	})
	if err != nil {
		t.Fatalf("Ensure(%s) error = %v", key, err)
	}
	return wt
}

func mergeThread(t *testing.T, m Manager, projectDir, key string) Result {
	t.Helper()
	res, err := m.Merge(context.Background(), MergeSpec{ProjectDir: projectDir, Key: key})
	if err != nil {
		t.Fatalf("Merge(%s) error = %v", key, err)
	}
	return res
}

func syncThread(t *testing.T, m Manager, projectDir, key string) Result {
	t.Helper()
	res, err := m.Sync(context.Background(), SyncSpec{ProjectDir: projectDir, Key: key})
	if err != nil {
		t.Fatalf("Sync(%s) error = %v", key, err)
	}
	return res
}

func dirContents(t *testing.T, root string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == ".git" {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = string(b)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return out
}

func refsOf(t *testing.T, repo string) map[string]string {
	t.Helper()
	raw := gitRun(t, repo, "for-each-ref", "--format=%(refname) %(objectname)")
	refs := make(map[string]string)
	for _, line := range strings.Split(raw, "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, " ", 2)
		if len(parts) == 2 {
			refs[parts[0]] = parts[1]
		}
	}
	return refs
}

func statusOf(t *testing.T, dir string) string {
	t.Helper()
	return gitRun(t, dir, "status", "--porcelain=v1")
}

func assertRefsOnlyShepherdChanged(t *testing.T, before, after map[string]string) {
	t.Helper()
	for ref, sha := range after {
		if old, ok := before[ref]; ok && old == sha {
			continue
		}
		if strings.HasPrefix(ref, "refs/heads/shepherd/") || strings.HasPrefix(ref, "refs/shepherd/") {
			continue
		}
		t.Fatalf("unexpected changed ref %s = %s", ref, sha)
	}
	for ref := range before {
		if _, ok := after[ref]; ok {
			continue
		}
		if strings.HasPrefix(ref, "refs/heads/shepherd/") || strings.HasPrefix(ref, "refs/shepherd/") {
			continue
		}
		t.Fatalf("unexpected deleted ref %s", ref)
	}
}

func filePaths(changes []FileChange) []string {
	paths := make([]string, 0, len(changes))
	for _, c := range changes {
		paths = append(paths, c.Path)
	}
	sort.Strings(paths)
	return paths
}

func assertFiles(t *testing.T, got []FileChange, want ...string) {
	t.Helper()
	sort.Strings(want)
	if paths := filePaths(got); !reflect.DeepEqual(paths, want) {
		t.Fatalf("Files paths = %v; want %v (%+v)", paths, want, got)
	}
}

func TestMergeDifferentFilesSequentialAndRepeat(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "a.txt", "a0\n")
	writeFile(t, repo, "b.txt", "b0\n")
	head := commitAll(t, repo, "init")
	start := takeSnapshot(t, repo)

	m := newManager(t)
	wt1 := ensureThread(t, m, repo, "p", "thread-1", start)
	wt2 := ensureThread(t, m, repo, "p", "thread-2", start)
	baseBefore := gitRun(t, repo, "rev-parse", "refs/shepherd/worktrees/thread-1/base")

	writeFile(t, wt1.WorkDir, "a.txt", "a-agent\n")
	writeFile(t, wt2.WorkDir, "b.txt", "b-agent\n")

	res1 := mergeThread(t, m, repo, "thread-1")
	if res1.State != Merged {
		t.Fatalf("first Merge State = %q; want %q", res1.State, Merged)
	}
	assertFiles(t, res1.Files, "a.txt")
	if res1.Pre == "" || res1.Post == "" || res1.Pre == res1.Post {
		t.Fatalf("first Merge snapshots Pre=%q Post=%q; want distinct non-empty", res1.Pre, res1.Post)
	}
	if got := readFile(t, repo, "a.txt"); got != "a-agent\n" {
		t.Fatalf("project a.txt = %q; want agent content", got)
	}
	if got := readFile(t, repo, "b.txt"); got != "b0\n" {
		t.Fatalf("project b.txt = %q; want unchanged", got)
	}
	if got := gitRun(t, repo, "rev-parse", "HEAD"); got != head {
		t.Fatalf("project HEAD = %q; want %q", got, head)
	}
	if cached := gitRun(t, repo, "diff", "--cached"); cached != "" {
		t.Fatalf("project cached diff = %q; want empty", cached)
	}
	baseAfter := gitRun(t, repo, "rev-parse", "refs/shepherd/worktrees/thread-1/base")
	if baseAfter == baseBefore {
		t.Fatal("baseline ref did not move after Merge")
	}

	// The second thread started from the same old snapshot but its own change
	// must still apply after the first merge.
	res2 := mergeThread(t, m, repo, "thread-2")
	if res2.State != Merged {
		t.Fatalf("second Merge State = %q; want %q", res2.State, Merged)
	}
	assertFiles(t, res2.Files, "b.txt")
	if got := readFile(t, repo, "a.txt"); got != "a-agent\n" {
		t.Fatalf("project a.txt after second Merge = %q; want first thread change", got)
	}
	if got := readFile(t, repo, "b.txt"); got != "b-agent\n" {
		t.Fatalf("project b.txt after second Merge = %q; want second thread change", got)
	}

	// Merging the same worktree again must be UpToDate and not change files.
	projectBefore := dirContents(t, repo)
	again := mergeThread(t, m, repo, "thread-1")
	if again.State != UpToDate {
		t.Fatalf("repeat Merge State = %q; want %q", again.State, UpToDate)
	}
	if len(again.Files) != 0 || again.Post != "" {
		t.Fatalf("repeat Merge = %+v; want no Files and empty Post", again)
	}
	if !reflect.DeepEqual(dirContents(t, repo), projectBefore) {
		t.Fatal("repeat Merge changed project folder")
	}
}

func TestRecreatedWorktreeAfterFolderDeleteKeepsMergedChange(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "a.txt", "a0\n")
	writeFile(t, repo, "f.txt", "f0\n")
	commitAll(t, repo, "init")
	start := takeSnapshot(t, repo)

	m := newManager(t)
	wt := ensureThread(t, m, repo, "p", "thread", start)
	writeFile(t, wt.WorkDir, "a.txt", "a1\n")
	if res := mergeThread(t, m, repo, "thread"); res.State != Merged {
		t.Fatalf("first Merge State = %q; want %q", res.State, Merged)
	}
	if got := readFile(t, repo, "a.txt"); got != "a1\n" {
		t.Fatalf("project a.txt after first Merge = %q; want a1", got)
	}

	if err := os.RemoveAll(wt.Root); err != nil {
		t.Fatal(err)
	}
	recreated := ensureThread(t, m, repo, "p", "thread", start)
	if !recreated.Recreated {
		t.Fatal("recreated.Recreated = false; want true")
	}
	if got := readFile(t, recreated.Root, "a.txt"); got != "a1\n" {
		t.Fatalf("recreated a.txt = %q; want last merged content a1", got)
	}
	writeFile(t, recreated.WorkDir, "f.txt", "f1\n")
	res := mergeThread(t, m, repo, "thread")
	if res.State != Merged {
		t.Fatalf("second Merge State = %q; want %q", res.State, Merged)
	}
	assertFiles(t, res.Files, "f.txt")
	if got := readFile(t, repo, "a.txt"); got != "a1\n" {
		t.Fatalf("project a.txt after second Merge = %q; want first merge kept", got)
	}
	if got := readFile(t, repo, "f.txt"); got != "f1\n" {
		t.Fatalf("project f.txt after second Merge = %q; want f1", got)
	}
}

func TestMergeSameFileDifferentLinesAndUserEdit(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "f.txt", "l1\nl2\nl3\nl4\nl5\nl6\nl7\nl8\nl9\n")
	head := commitAll(t, repo, "init")
	start := takeSnapshot(t, repo)

	m := newManager(t)
	wt := ensureThread(t, m, repo, "p", "thread", start)
	writeFile(t, wt.WorkDir, "f.txt", "l1\nl2-agent\nl3\nl4\nl5\nl6\nl7\nl8\nl9\n")
	writeFile(t, repo, "f.txt", "l1\nl2\nl3\nl4\nl5\nl6\nl7\nl8\nl9-user\n")

	res := mergeThread(t, m, repo, "thread")
	if res.State != Merged {
		t.Fatalf("Merge State = %q; want %q", res.State, Merged)
	}
	want := "l1\nl2-agent\nl3\nl4\nl5\nl6\nl7\nl8\nl9-user\n"
	if got := readFile(t, repo, "f.txt"); got != want {
		t.Fatalf("project f.txt = %q; want both edits %q", got, want)
	}
	if got := gitRun(t, repo, "rev-parse", "HEAD"); got != head {
		t.Fatalf("project HEAD = %q; want %q", got, head)
	}
	if cached := gitRun(t, repo, "diff", "--cached"); cached != "" {
		t.Fatalf("project cached diff = %q; want empty", cached)
	}
}

func TestMergePreservesProjectDirtyAndStagedState(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "a.txt", "a0\n")
	writeFile(t, repo, "b.txt", "b0\n")
	writeFile(t, repo, "c.txt", "c0\n")
	commitAll(t, repo, "init")
	start := takeSnapshot(t, repo)

	m := newManager(t)
	wt := ensureThread(t, m, repo, "p", "thread", start)
	writeFile(t, wt.WorkDir, "a.txt", "a-agent\n")

	writeFile(t, repo, "b.txt", "b-dirty\n")
	writeFile(t, repo, "c.txt", "c-staged\n")
	gitRun(t, repo, "add", "c.txt")
	writeFile(t, repo, "untracked-user.txt", "keep\n")
	stagedBefore := gitRun(t, repo, "diff", "--cached", "--binary")
	worktreeUser := gitRun(t, repo, "diff", "--", "b.txt")

	res := mergeThread(t, m, repo, "thread")
	if res.State != Merged {
		t.Fatalf("Merge State = %q; want %q", res.State, Merged)
	}
	if got := readFile(t, repo, "a.txt"); got != "a-agent\n" {
		t.Fatalf("a.txt = %q; want agent content", got)
	}
	if got := readFile(t, repo, "b.txt"); got != "b-dirty\n" {
		t.Fatalf("b.txt = %q; want user dirty edit preserved", got)
	}
	if got := readFile(t, repo, "c.txt"); got != "c-staged\n" {
		t.Fatalf("c.txt = %q; want staged content preserved", got)
	}
	if got := readFile(t, repo, "untracked-user.txt"); got != "keep\n" {
		t.Fatalf("untracked file = %q; want preserved", got)
	}
	if cached := gitRun(t, repo, "diff", "--cached", "--binary"); cached != stagedBefore {
		t.Fatalf("cached diff changed:\nbefore=%q\nafter=%q", stagedBefore, cached)
	}
	if diff := gitRun(t, repo, "diff", "--", "b.txt"); diff != worktreeUser {
		t.Fatalf("b.txt diff changed:\nbefore=%q\nafter=%q", worktreeUser, diff)
	}
	status := statusOf(t, repo)
	for _, line := range []string{" M b.txt", "M  c.txt", "?? untracked-user.txt"} {
		if !strings.Contains(status, line) {
			t.Fatalf("status = %q; want line %q preserved", status, line)
		}
	}
}

func TestMergeConflictLeavesBothFoldersAlone(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "f.txt", "l1\nl2\nl3\n")
	commitAll(t, repo, "init")
	start := takeSnapshot(t, repo)

	m := newManager(t)
	wt := ensureThread(t, m, repo, "p", "thread", start)
	writeFile(t, wt.WorkDir, "f.txt", "l1\nl2-agent\nl3\n")
	writeFile(t, repo, "f.txt", "l1\nl2-user\nl3\n")

	projectBefore := dirContents(t, repo)
	worktreeBefore := dirContents(t, wt.Root)
	projectStatus := statusOf(t, repo)
	worktreeStatus := statusOf(t, wt.Root)
	refsBefore := refsOf(t, repo)

	res := mergeThread(t, m, repo, "thread")
	if res.State != Conflict {
		t.Fatalf("Merge State = %q; want %q", res.State, Conflict)
	}
	if !reflect.DeepEqual(res.Conflicts, []string{"f.txt"}) {
		t.Fatalf("Conflicts = %v; want [f.txt]", res.Conflicts)
	}
	if res.Pre == "" || res.Post != "" || len(res.Files) != 0 {
		t.Fatalf("Conflict result = %+v; want Pre set, Post empty, no Files", res)
	}
	if !reflect.DeepEqual(dirContents(t, repo), projectBefore) {
		t.Fatal("conflict changed project folder")
	}
	if !reflect.DeepEqual(dirContents(t, wt.Root), worktreeBefore) {
		t.Fatal("conflict changed worktree folder")
	}
	if got := statusOf(t, repo); got != projectStatus {
		t.Fatalf("project status = %q; want %q", got, projectStatus)
	}
	if got := statusOf(t, wt.Root); got != worktreeStatus {
		t.Fatalf("worktree status = %q; want %q", got, worktreeStatus)
	}
	if !reflect.DeepEqual(refsOf(t, repo), refsBefore) {
		t.Fatal("conflict changed refs")
	}
}

func TestMergeConflictAgainstCommittedProjectEdit(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "f.txt", "l1\nl2\nl3\n")
	commitAll(t, repo, "init")
	start := takeSnapshot(t, repo)

	m := newManager(t)
	wt := ensureThread(t, m, repo, "p", "thread", start)
	writeFile(t, wt.WorkDir, "f.txt", "l1\nl2-agent\nl3\n")
	writeFile(t, repo, "f.txt", "l1\nl2-user\nl3\n")
	committed := commitAll(t, repo, "user commit")
	projectBefore := dirContents(t, repo)
	worktreeBefore := dirContents(t, wt.Root)

	res := mergeThread(t, m, repo, "thread")
	if res.State != Conflict || !reflect.DeepEqual(res.Conflicts, []string{"f.txt"}) {
		t.Fatalf("Merge = %+v; want Conflict [f.txt]", res)
	}
	if got := gitRun(t, repo, "rev-parse", "HEAD"); got != committed {
		t.Fatalf("project HEAD = %q; want %q", got, committed)
	}
	if !reflect.DeepEqual(dirContents(t, repo), projectBefore) {
		t.Fatal("conflict changed committed project folder")
	}
	if !reflect.DeepEqual(dirContents(t, wt.Root), worktreeBefore) {
		t.Fatal("conflict changed worktree folder")
	}
}

func TestMergeNewFileDeleteRename(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "keep.txt", "keep\n")
	writeFile(t, repo, "del.txt", "gone\n")
	writeFile(t, repo, "old.txt", "rename me\n")
	head := commitAll(t, repo, "init")
	start := takeSnapshot(t, repo)

	m := newManager(t)
	wt := ensureThread(t, m, repo, "p", "thread", start)
	writeFile(t, wt.WorkDir, "new.txt", "new\n")
	if err := os.Remove(filepath.Join(wt.WorkDir, "del.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(wt.WorkDir, "old.txt"), filepath.Join(wt.WorkDir, "renamed.txt")); err != nil {
		t.Fatal(err)
	}

	res := mergeThread(t, m, repo, "thread")
	if res.State != Merged {
		t.Fatalf("Merge State = %q; want %q", res.State, Merged)
	}
	if got := readFile(t, repo, "new.txt"); got != "new\n" {
		t.Fatalf("new.txt = %q; want new", got)
	}
	if got := readFile(t, repo, "renamed.txt"); got != "rename me\n" {
		t.Fatalf("renamed.txt = %q; want renamed content", got)
	}
	for _, gone := range []string{"del.txt", "old.txt"} {
		if _, err := os.Stat(filepath.Join(repo, gone)); !os.IsNotExist(err) {
			t.Fatalf("%s stat err = %v; want removed", gone, err)
		}
	}
	if got := readFile(t, repo, "keep.txt"); got != "keep\n" {
		t.Fatalf("keep.txt = %q; want unchanged", got)
	}
	if got := gitRun(t, repo, "rev-parse", "HEAD"); got != head {
		t.Fatalf("project HEAD = %q; want %q", got, head)
	}
	assertFiles(t, res.Files, "del.txt", "new.txt", "renamed.txt")
	renamed := false
	for _, c := range res.Files {
		if c.Path == "renamed.txt" && c.OldPath == "old.txt" && c.Status == "renamed" {
			renamed = true
		}
	}
	if !renamed {
		t.Fatalf("Files = %+v; want rename old.txt -> renamed.txt", res.Files)
	}
}

func TestMergeSubdirectoryProjectAndSync(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "sub/f.txt", "f0\n")
	writeFile(t, repo, "other/g.txt", "g0\n")
	commitAll(t, repo, "init")
	sub := filepath.Join(repo, "sub")
	start := takeSnapshot(t, sub)

	m := newManager(t)
	wt := ensureThread(t, m, sub, "p", "thread", start)
	assertPath(t, wt.WorkDir, filepath.Join(wt.Root, "sub"))
	writeFile(t, wt.WorkDir, "f.txt", "f-agent\n")

	res := mergeThread(t, m, sub, "thread")
	if res.State != Merged {
		t.Fatalf("Merge State = %q; want %q", res.State, Merged)
	}
	if got := readFile(t, repo, "sub/f.txt"); got != "f-agent\n" {
		t.Fatalf("sub/f.txt = %q; want agent content", got)
	}
	if got := readFile(t, repo, "other/g.txt"); got != "g0\n" {
		t.Fatalf("other/g.txt = %q; want unchanged", got)
	}

	// A later project change in the subfolder syncs into the worktree.
	writeFile(t, repo, "sub/p.txt", "project-new\n")
	sres := syncThread(t, m, sub, "thread")
	if sres.State != Merged {
		t.Fatalf("Sync State = %q; want %q", sres.State, Merged)
	}
	if got := readFile(t, wt.WorkDir, "p.txt"); got != "project-new\n" {
		t.Fatalf("worktree sub/p.txt = %q; want synced content", got)
	}
	if got := readFile(t, wt.WorkDir, "f.txt"); got != "f-agent\n" {
		t.Fatalf("worktree sub/f.txt = %q; want preserved", got)
	}
	if got := readFile(t, wt.Root, "other/g.txt"); got != "g0\n" {
		t.Fatalf("worktree other/g.txt = %q; want unchanged", got)
	}
}

func TestMergeAgentCommitsAreFlattened(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "a.txt", "a0\n")
	head := commitAll(t, repo, "init")
	start := takeSnapshot(t, repo)

	m := newManager(t)
	wt := ensureThread(t, m, repo, "p", "thread", start)
	writeFile(t, wt.WorkDir, "a.txt", "a-committed\n")
	commitAll(t, wt.WorkDir, "agent commit")
	agentHead := gitRun(t, wt.WorkDir, "rev-parse", "HEAD")
	writeFile(t, wt.WorkDir, "c.txt", "c-uncommitted\n")

	res := mergeThread(t, m, repo, "thread")
	if res.State != Merged {
		t.Fatalf("Merge State = %q; want %q", res.State, Merged)
	}
	if got := readFile(t, repo, "a.txt"); got != "a-committed\n" {
		t.Fatalf("project a.txt = %q; want committed agent content", got)
	}
	if got := readFile(t, repo, "c.txt"); got != "c-uncommitted\n" {
		t.Fatalf("project c.txt = %q; want uncommitted agent content", got)
	}
	if got := gitRun(t, repo, "rev-parse", "HEAD"); got != head {
		t.Fatalf("project HEAD = %q; want %q (agent commits must not enter project history)", got, head)
	}
	if got := gitRun(t, repo, "rev-list", "--count", "HEAD"); got != "1" {
		t.Fatalf("project commit count = %q; want 1", got)
	}
	if got := gitRun(t, wt.WorkDir, "rev-parse", "HEAD"); got != agentHead {
		t.Fatalf("worktree HEAD = %q; want %q", got, agentHead)
	}
	assertFiles(t, res.Files, "a.txt", "c.txt")
}

func TestMergeBaselineMovesSoRepeatIsUpToDate(t *testing.T) {
	m := newManager(t)
	repo := newRepo(t)
	writeFile(t, repo, "a.txt", "a0\n")
	commitAll(t, repo, "init")
	start := takeSnapshot(t, repo)
	wt := ensureThread(t, m, repo, "p", "thread", start)
	writeFile(t, wt.WorkDir, "a.txt", "a-agent\n")

	if res := mergeThread(t, m, repo, "thread"); res.State != Merged {
		t.Fatalf("first Merge State = %q; want %q", res.State, Merged)
	}
	baseline, ok := checkpoint.ResolveRef(context.Background(), repo, "refs/shepherd/worktrees/thread/base")
	if !ok {
		t.Fatal("baseline ref missing after Merge")
	}

	// Later user edit must not conflict with the already merged worktree
	// change: the thread's new changes relative to the moved baseline are empty.
	writeFile(t, repo, "a.txt", "a-user-later\n")
	res := mergeThread(t, m, repo, "thread")
	if res.State != UpToDate {
		t.Fatalf("Merge after user edit State = %q; want %q", res.State, UpToDate)
	}
	if got := readFile(t, repo, "a.txt"); got != "a-user-later\n" {
		t.Fatalf("project a.txt = %q; want user edit preserved", got)
	}
	if moved, ok := checkpoint.ResolveRef(context.Background(), repo, "refs/shepherd/worktrees/thread/base"); !ok || moved != baseline {
		t.Fatalf("baseline after UpToDate = %q (ok=%v); want %q", moved, ok, baseline)
	}
}

func TestSyncBringsProjectChangesThenMerge(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "a.txt", "a0\n")
	writeFile(t, repo, "b.txt", "b0\n")
	head := commitAll(t, repo, "init")
	start := takeSnapshot(t, repo)

	m := newManager(t)
	wt1 := ensureThread(t, m, repo, "p", "thread-1", start)
	wt2 := ensureThread(t, m, repo, "p", "thread-2", start)

	writeFile(t, wt2.WorkDir, "b.txt", "b-thread2\n")
	if res := mergeThread(t, m, repo, "thread-2"); res.State != Merged {
		t.Fatalf("thread-2 Merge State = %q; want %q", res.State, Merged)
	}
	projectBeforeSync := dirContents(t, repo)

	writeFile(t, wt1.WorkDir, "a.txt", "a-thread1\n")
	res := syncThread(t, m, repo, "thread-1")
	if res.State != Merged {
		t.Fatalf("Sync State = %q; want %q", res.State, Merged)
	}
	if res.Pre == "" || res.Post == "" || res.Pre == res.Post {
		t.Fatalf("Sync snapshots Pre=%q Post=%q; want distinct non-empty", res.Pre, res.Post)
	}
	assertFiles(t, res.Files, "b.txt")
	if got := readFile(t, wt1.WorkDir, "b.txt"); got != "b-thread2\n" {
		t.Fatalf("worktree b.txt after Sync = %q; want project change", got)
	}
	if got := readFile(t, wt1.WorkDir, "a.txt"); got != "a-thread1\n" {
		t.Fatalf("worktree a.txt after Sync = %q; want own change preserved", got)
	}
	if !reflect.DeepEqual(dirContents(t, repo), projectBeforeSync) {
		t.Fatal("Sync changed project folder")
	}

	mres := mergeThread(t, m, repo, "thread-1")
	if mres.State != Merged {
		t.Fatalf("Merge after Sync State = %q; want %q", mres.State, Merged)
	}
	assertFiles(t, mres.Files, "a.txt")
	if got := readFile(t, repo, "a.txt"); got != "a-thread1\n" {
		t.Fatalf("project a.txt = %q; want thread-1 change", got)
	}
	if got := readFile(t, repo, "b.txt"); got != "b-thread2\n" {
		t.Fatalf("project b.txt = %q; want thread-2 change preserved", got)
	}
	if got := gitRun(t, repo, "rev-parse", "HEAD"); got != head {
		t.Fatalf("project HEAD = %q; want %q", got, head)
	}

	// Sync again with no project changes is UpToDate.
	worktreeBefore := dirContents(t, wt1.Root)
	if again := syncThread(t, m, repo, "thread-1"); again.State != UpToDate {
		t.Fatalf("repeat Sync State = %q; want %q", again.State, UpToDate)
	}
	if !reflect.DeepEqual(dirContents(t, wt1.Root), worktreeBefore) {
		t.Fatal("repeat Sync changed worktree")
	}
}

func TestSyncConflictLeavesWorktreeAlone(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "f.txt", "l1\nl2\nl3\n")
	commitAll(t, repo, "init")
	start := takeSnapshot(t, repo)

	m := newManager(t)
	wt1 := ensureThread(t, m, repo, "p", "thread-1", start)
	wt2 := ensureThread(t, m, repo, "p", "thread-2", start)

	writeFile(t, wt1.WorkDir, "f.txt", "l1\nl2-thread1\nl3\n")
	if res := mergeThread(t, m, repo, "thread-1"); res.State != Merged {
		t.Fatalf("thread-1 Merge State = %q; want %q", res.State, Merged)
	}
	writeFile(t, wt2.WorkDir, "f.txt", "l1\nl2-thread2\nl3\n")

	projectBefore := dirContents(t, repo)
	worktreeBefore := dirContents(t, wt2.Root)
	projectStatus := statusOf(t, repo)
	worktreeStatus := statusOf(t, wt2.Root)
	refsBefore := refsOf(t, repo)

	res := syncThread(t, m, repo, "thread-2")
	if res.State != Conflict {
		t.Fatalf("Sync State = %q; want %q", res.State, Conflict)
	}
	if !reflect.DeepEqual(res.Conflicts, []string{"f.txt"}) {
		t.Fatalf("Conflicts = %v; want [f.txt]", res.Conflicts)
	}
	if res.Pre == "" || res.Post != "" || len(res.Files) != 0 {
		t.Fatalf("Conflict result = %+v; want Pre set, Post empty, no Files", res)
	}
	if !reflect.DeepEqual(dirContents(t, repo), projectBefore) {
		t.Fatal("Sync conflict changed project folder")
	}
	if !reflect.DeepEqual(dirContents(t, wt2.Root), worktreeBefore) {
		t.Fatal("Sync conflict changed worktree folder")
	}
	if got := statusOf(t, repo); got != projectStatus {
		t.Fatalf("project status = %q; want %q", got, projectStatus)
	}
	if got := statusOf(t, wt2.Root); got != worktreeStatus {
		t.Fatalf("worktree status = %q; want %q", got, worktreeStatus)
	}
	if !reflect.DeepEqual(refsOf(t, repo), refsBefore) {
		t.Fatal("Sync conflict changed refs")
	}
}

func TestDryRunMergeAndSyncChangeNothing(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	writeFile(t, repo, "a.txt", "a0\n")
	writeFile(t, repo, "b.txt", "b0\n")
	commitAll(t, repo, "init")
	start := takeSnapshot(t, repo)

	m := newManager(t)
	wt1 := ensureThread(t, m, repo, "p", "thread-1", start)
	wt2 := ensureThread(t, m, repo, "p", "thread-2", start)

	writeFile(t, wt1.WorkDir, "a.txt", "a-thread1\n")
	writeFile(t, wt2.WorkDir, "b.txt", "b-thread2\n")

	// DryRun Merge reports Merged but leaves everything byte-for-byte alone.
	projectBefore := dirContents(t, repo)
	worktreeBefore := dirContents(t, wt1.Root)
	projectStatus := statusOf(t, repo)
	worktreeStatus := statusOf(t, wt1.Root)
	refsBefore := refsOf(t, repo)
	mres, err := m.Merge(ctx, MergeSpec{ProjectDir: repo, Key: "thread-1", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if mres.State != Merged {
		t.Fatalf("DryRun Merge State = %q; want %q", mres.State, Merged)
	}
	assertFiles(t, mres.Files, "a.txt")
	if mres.Pre == "" || mres.Post != "" {
		t.Fatalf("DryRun Merge result = %+v; want Pre set, Post empty", mres)
	}
	if !reflect.DeepEqual(dirContents(t, repo), projectBefore) ||
		!reflect.DeepEqual(dirContents(t, wt1.Root), worktreeBefore) {
		t.Fatal("DryRun Merge changed a folder")
	}
	if statusOf(t, repo) != projectStatus || statusOf(t, wt1.Root) != worktreeStatus {
		t.Fatal("DryRun Merge changed git status")
	}
	if !reflect.DeepEqual(refsOf(t, repo), refsBefore) {
		t.Fatal("DryRun Merge changed refs")
	}

	// Real merge for thread-1, then DryRun Sync for thread-2.
	if res := mergeThread(t, m, repo, "thread-1"); res.State != Merged {
		t.Fatalf("thread-1 Merge State = %q; want %q", res.State, Merged)
	}
	projectBefore = dirContents(t, repo)
	worktreeBefore = dirContents(t, wt2.Root)
	projectStatus = statusOf(t, repo)
	worktreeStatus = statusOf(t, wt2.Root)
	refsBefore = refsOf(t, repo)
	sres, err := m.Sync(ctx, SyncSpec{ProjectDir: repo, Key: "thread-2", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if sres.State != Merged {
		t.Fatalf("DryRun Sync State = %q; want %q", sres.State, Merged)
	}
	assertFiles(t, sres.Files, "a.txt")
	if sres.Pre == "" || sres.Post != "" {
		t.Fatalf("DryRun Sync result = %+v; want Pre set, Post empty", sres)
	}
	if !reflect.DeepEqual(dirContents(t, repo), projectBefore) ||
		!reflect.DeepEqual(dirContents(t, wt2.Root), worktreeBefore) {
		t.Fatal("DryRun Sync changed a folder")
	}
	if statusOf(t, repo) != projectStatus || statusOf(t, wt2.Root) != worktreeStatus {
		t.Fatal("DryRun Sync changed git status")
	}
	if !reflect.DeepEqual(refsOf(t, repo), refsBefore) {
		t.Fatal("DryRun Sync changed refs")
	}
}

func TestRefsAndBranchesStayUnderShepherd(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "a.txt", "a0\n")
	writeFile(t, repo, "b.txt", "b0\n")
	commitAll(t, repo, "init")
	start := takeSnapshot(t, repo)
	refsBefore := refsOf(t, repo)

	m := newManager(t)
	wt1 := ensureThread(t, m, repo, "p", "thread-1", start)
	wt2 := ensureThread(t, m, repo, "p", "thread-2", start)
	assertRefsOnlyShepherdChanged(t, refsBefore, refsOf(t, repo))
	if !strings.HasPrefix(gitRun(t, repo, "rev-parse", "--abbrev-ref", "HEAD"), "main") {
		t.Fatal("current branch changed")
	}

	writeFile(t, wt1.WorkDir, "a.txt", "a-thread1\n")
	if res := mergeThread(t, m, repo, "thread-1"); res.State != Merged {
		t.Fatalf("Merge State = %q; want %q", res.State, Merged)
	}
	writeFile(t, wt2.WorkDir, "b.txt", "b-thread2\n")
	if res := syncThread(t, m, repo, "thread-2"); res.State != Merged {
		t.Fatalf("Sync State = %q; want %q", res.State, Merged)
	}
	assertRefsOnlyShepherdChanged(t, refsBefore, refsOf(t, repo))

	if err := m.Remove(context.Background(), repo, "thread-1", RemoveOptions{Force: true, DeleteBranch: true}); err != nil {
		t.Fatal(err)
	}
	refsAfter := refsOf(t, repo)
	assertRefsOnlyShepherdChanged(t, refsBefore, refsAfter)
	for ref := range refsAfter {
		if strings.Contains(ref, "thread-1") {
			t.Fatalf("ref %s left after Remove DeleteBranch", ref)
		}
	}
}

func TestMergeAndSyncMissingWorktree(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "a.txt", "a0\n")
	commitAll(t, repo, "init")
	m := newManager(t)
	if _, err := m.Merge(context.Background(), MergeSpec{ProjectDir: repo, Key: "missing"}); !errors.Is(err, ErrWorktreeNotFound) {
		t.Fatalf("Merge missing error = %v; want ErrWorktreeNotFound", err)
	}
	if _, err := m.Sync(context.Background(), SyncSpec{ProjectDir: repo, Key: "missing"}); !errors.Is(err, ErrWorktreeNotFound) {
		t.Fatalf("Sync missing error = %v; want ErrWorktreeNotFound", err)
	}
}
