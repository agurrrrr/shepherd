package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func writeSparseFile(t *testing.T, dir, name string, size int64) {
	t.Helper()
	f, err := os.Create(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func newBundleProject(t *testing.T, repos ...string) (string, map[string]string) {
	t.Helper()
	project := t.TempDir()
	dirs := make(map[string]string, len(repos))
	for _, name := range repos {
		dir := newChildRepo(t, project, name, false)
		writeFile(t, dir, "f.txt", "l1\nl2\nl3\n")
		writeFile(t, dir, "keep.txt", name+" keep\n")
		commitAll(t, dir, "init")
		dirs[name] = dir
	}
	return project, dirs
}

func bundleState(t *testing.T, project string, repos map[string]string) (map[string]string, map[string]map[string]string) {
	t.Helper()
	refs := make(map[string]map[string]string, len(repos))
	for name, dir := range repos {
		refs[name] = refsOf(t, dir)
	}
	return dirContents(t, project), refs
}

func bundleStatus(t *testing.T, repos map[string]string) map[string]string {
	t.Helper()
	out := make(map[string]string, len(repos))
	for name, dir := range repos {
		out[name] = statusOf(t, dir)
	}
	return out
}

func assertRepoResults(t *testing.T, got []RepositoryResult, names ...string) []RepositoryResult {
	t.Helper()
	sort.Strings(names)
	gotNames := make([]string, len(got))
	for i, r := range got {
		gotNames[i] = r.Name
	}
	if !reflect.DeepEqual(gotNames, names) {
		t.Fatalf("Repositories names = %v; want %v", gotNames, names)
	}
	return got
}

func findRepoResult(t *testing.T, results []RepositoryResult, name string) RepositoryResult {
	t.Helper()
	for _, r := range results {
		if r.Name == name {
			return r
		}
	}
	t.Fatalf("Repositories has no %q: %+v", name, results)
	return RepositoryResult{}
}

func baselineOf(t *testing.T, repo, key string) string {
	t.Helper()
	sha, err := resolveBaseline(context.Background(), repo, key)
	if err != nil {
		t.Fatalf("baseline %s missing in %s: %v", key, repo, err)
	}
	return sha
}

func TestBundleMergeDifferentReposSequentialAndRepeat(t *testing.T) {
	project, repos := newBundleProject(t, "api", "docs", "web")
	heads := map[string]string{}
	for name, dir := range repos {
		heads[name] = gitRun(t, dir, "rev-parse", "HEAD")
	}

	m := newManager(t)
	wt1 := ensureThread(t, m, project, "bundleproj", "thread-1", "")
	wt2 := ensureThread(t, m, project, "bundleproj", "thread-2", "")
	baseBefore := map[string]string{}
	for name, dir := range repos {
		baseBefore[name] = baselineOf(t, dir, "thread-1")
	}

	writeFile(t, filepath.Join(wt1.Root, "api"), "f.txt", "api-agent\n")
	writeFile(t, filepath.Join(wt2.Root, "web"), "f.txt", "web-agent\n")

	res1 := mergeThread(t, m, project, "thread-1")
	if res1.State != Merged {
		t.Fatalf("first Merge State = %q; want %q", res1.State, Merged)
	}
	assertFiles(t, res1.Files, "api/f.txt")
	if res1.Pre != "" || res1.Post != "" {
		t.Fatalf("bundle Merge Pre/Post = %q/%q; want empty top-level snapshots", res1.Pre, res1.Post)
	}
	results := assertRepoResults(t, res1.Repositories, "api", "docs", "web")
	apiRes := findRepoResult(t, results, "api")
	if apiRes.Pre == "" || apiRes.Post == "" || apiRes.Pre == apiRes.Post {
		t.Fatalf("api Pre/Post = %q/%q; want distinct non-empty", apiRes.Pre, apiRes.Post)
	}
	docsRes := findRepoResult(t, results, "docs")
	if docsRes.Pre == "" || docsRes.Post != "" {
		t.Fatalf("docs Pre/Post = %q/%q; want Pre set and Post empty", docsRes.Pre, docsRes.Post)
	}
	if got := readFile(t, filepath.Join(wt1.Root, "api"), "f.txt"); got != "api-agent\n" {
		t.Fatalf("bundle api f.txt = %q; want untouched agent edit", got)
	}
	if got := readFile(t, repos["api"], "f.txt"); got != "api-agent\n" {
		t.Fatalf("project api f.txt = %q; want agent content", got)
	}
	if got := readFile(t, repos["web"], "f.txt"); got != "l1\nl2\nl3\n" {
		t.Fatalf("project web f.txt = %q; want unchanged", got)
	}
	if baselineOf(t, repos["api"], "thread-1") == baseBefore["api"] {
		t.Fatal("api baseline did not move after Merge")
	}
	for _, name := range []string{"docs", "web"} {
		if got := baselineOf(t, repos[name], "thread-1"); got != baseBefore[name] {
			t.Fatalf("%s baseline moved for untouched repository", name)
		}
	}
	for name, dir := range repos {
		if got := gitRun(t, dir, "rev-parse", "HEAD"); got != heads[name] {
			t.Fatalf("%s HEAD = %q; want %q", name, got, heads[name])
		}
	}

	res2 := mergeThread(t, m, project, "thread-2")
	if res2.State != Merged {
		t.Fatalf("second Merge State = %q; want %q", res2.State, Merged)
	}
	assertFiles(t, res2.Files, "web/f.txt")
	if got := readFile(t, repos["api"], "f.txt"); got != "api-agent\n" {
		t.Fatalf("project api f.txt after second Merge = %q; want first change kept", got)
	}
	if got := readFile(t, repos["web"], "f.txt"); got != "web-agent\n" {
		t.Fatalf("project web f.txt after second Merge = %q; want second change", got)
	}
	apiRes2 := findRepoResult(t, res2.Repositories, "api")
	if apiRes2.Pre == "" || apiRes2.Post != "" {
		t.Fatalf("second Merge api Pre/Post = %q/%q; want untouched repo skipped", apiRes2.Pre, apiRes2.Post)
	}

	beforeProject := dirContents(t, project)
	beforeBundles := dirContents(t, wt1.Root)
	again := mergeThread(t, m, project, "thread-1")
	if again.State != UpToDate {
		t.Fatalf("repeat Merge State = %q; want %q", again.State, UpToDate)
	}
	if len(again.Files) != 0 || len(again.Conflicts) != 0 {
		t.Fatalf("repeat Merge Files/Conflicts = %v/%v; want empty", again.Files, again.Conflicts)
	}
	for _, r := range again.Repositories {
		if r.Pre == "" || r.Post != "" {
			t.Fatalf("repeat Merge %s Pre/Post = %q/%q; want Pre set, Post empty", r.Name, r.Pre, r.Post)
		}
	}
	if !reflect.DeepEqual(dirContents(t, project), beforeProject) ||
		!reflect.DeepEqual(dirContents(t, wt1.Root), beforeBundles) {
		t.Fatal("repeat Merge changed a folder")
	}
	for name, dir := range repos {
		if got := gitRun(t, dir, "rev-parse", "HEAD"); got != heads[name] {
			t.Fatalf("%s HEAD after repeat Merge = %q; want %q", name, got, heads[name])
		}
		if branch := gitRun(t, dir, "rev-parse", "--abbrev-ref", "HEAD"); branch != "main" {
			t.Fatalf("%s branch = %q; want main", name, branch)
		}
	}
	if cached := gitRun(t, repos["api"], "diff", "--cached"); cached != "" {
		t.Fatalf("project api cached diff = %q; want empty", cached)
	}
}

func TestBundleMergeSameRepoFilesLinesAndStaleStart(t *testing.T) {
	project, repos := newBundleProject(t, "api", "web")
	m := newManager(t)
	wt1 := ensureThread(t, m, project, "bundleproj", "thread-1", "")
	wt2 := ensureThread(t, m, project, "bundleproj", "thread-2", "")

	writeFile(t, filepath.Join(wt1.Root, "api"), "a.txt", "a-agent\n")
	writeFile(t, filepath.Join(wt2.Root, "api"), "b.txt", "b-agent\n")
	if res := mergeThread(t, m, project, "thread-1"); res.State != Merged {
		t.Fatalf("thread-1 Merge State = %q; want Merged", res.State)
	}
	res2 := mergeThread(t, m, project, "thread-2")
	if res2.State != Merged {
		t.Fatalf("thread-2 Merge State = %q; want Merged", res2.State)
	}
	assertFiles(t, res2.Files, "api/b.txt")
	if got := readFile(t, repos["api"], "a.txt"); got != "a-agent\n" {
		t.Fatalf("project api a.txt = %q; want thread-1 change", got)
	}
	if got := readFile(t, repos["api"], "b.txt"); got != "b-agent\n" {
		t.Fatalf("project api b.txt = %q; want thread-2 change", got)
	}

	// Same file, different lines: both edits merge in a bundle repository.
	writeFile(t, repos["api"], "f.txt", "l1\nl2\nl3\nl4\nl5\nl6\nl7\nl8\nl9\n")
	commitAll(t, repos["api"], "nine lines")
	wt3 := ensureThread(t, m, project, "bundleproj", "thread-3", "")
	wt4 := ensureThread(t, m, project, "bundleproj", "thread-4", "")
	writeFile(t, filepath.Join(wt3.Root, "api"), "f.txt", "l1\nl2-thread3\nl3\nl4\nl5\nl6\nl7\nl8\nl9\n")
	writeFile(t, filepath.Join(wt4.Root, "api"), "f.txt", "l1\nl2\nl3\nl4\nl5\nl6\nl7\nl8\nl9-thread4\n")
	if res := mergeThread(t, m, project, "thread-3"); res.State != Merged {
		t.Fatalf("thread-3 Merge State = %q; want Merged", res.State)
	}
	if res := mergeThread(t, m, project, "thread-4"); res.State != Merged {
		t.Fatalf("thread-4 Merge State = %q; want Merged", res.State)
	}
	if got := readFile(t, repos["api"], "f.txt"); got != "l1\nl2-thread3\nl3\nl4\nl5\nl6\nl7\nl8\nl9-thread4\n" {
		t.Fatalf("project api f.txt = %q; want both line edits", got)
	}
}

func TestBundleMergeConflictLeavesEverythingUntouched(t *testing.T) {
	project, repos := newBundleProject(t, "api", "web", "docs")
	m := newManager(t)
	wt1 := ensureThread(t, m, project, "bundleproj", "thread-1", "")
	wt2 := ensureThread(t, m, project, "bundleproj", "thread-2", "")

	writeFile(t, filepath.Join(wt1.Root, "web"), "f.txt", "l1\nl2-thread1\nl3\n")
	if res := mergeThread(t, m, project, "thread-1"); res.State != Merged {
		t.Fatalf("thread-1 Merge State = %q; want Merged", res.State)
	}
	writeFile(t, filepath.Join(wt2.Root, "web"), "f.txt", "l1\nl2-thread2\nl3\n")
	writeFile(t, filepath.Join(wt2.Root, "api"), "clean.txt", "clean\n")

	projectBefore, projectRefs := bundleState(t, project, repos)
	bundleBefore, bundleRefs := bundleState(t, wt2.Root, map[string]string{
		"api":  filepath.Join(wt2.Root, "api"),
		"web":  filepath.Join(wt2.Root, "web"),
		"docs": filepath.Join(wt2.Root, "docs"),
	})
	projectStatus := bundleStatus(t, repos)
	bundleStatusBefore := bundleStatus(t, map[string]string{
		"api":  filepath.Join(wt2.Root, "api"),
		"web":  filepath.Join(wt2.Root, "web"),
		"docs": filepath.Join(wt2.Root, "docs"),
	})
	projectHeads := map[string]string{}
	projectLogs := map[string]string{}
	for name, dir := range repos {
		projectHeads[name] = gitRun(t, dir, "rev-parse", "HEAD")
		projectLogs[name] = gitRun(t, dir, "log", "--oneline")
	}

	res := mergeThread(t, m, project, "thread-2")
	if res.State != Conflict {
		t.Fatalf("Merge State = %q; want %q", res.State, Conflict)
	}
	if !reflect.DeepEqual(res.Conflicts, []string{"web/f.txt"}) {
		t.Fatalf("Conflicts = %v; want [web/f.txt]", res.Conflicts)
	}
	if len(res.Files) != 0 || res.Pre != "" || res.Post != "" {
		t.Fatalf("Conflict result = %+v; want empty Files and top-level snapshots", res)
	}
	for _, r := range res.Repositories {
		if r.Pre == "" || r.Post != "" {
			t.Fatalf("conflict %s Pre/Post = %q/%q; want Pre set, Post empty", r.Name, r.Pre, r.Post)
		}
	}
	if _, err := os.Stat(filepath.Join(repos["api"], "clean.txt")); !os.IsNotExist(err) {
		t.Fatalf("clean api change was applied on conflict (err=%v)", err)
	}
	projectAfter, projectRefsAfter := bundleState(t, project, repos)
	if !reflect.DeepEqual(projectAfter, projectBefore) {
		t.Fatal("conflict changed project folder bytes")
	}
	if !reflect.DeepEqual(projectRefsAfter, projectRefs) {
		t.Fatal("conflict changed project refs")
	}
	bundleAfter, bundleRefsAfter := bundleState(t, wt2.Root, map[string]string{
		"api":  filepath.Join(wt2.Root, "api"),
		"web":  filepath.Join(wt2.Root, "web"),
		"docs": filepath.Join(wt2.Root, "docs"),
	})
	if !reflect.DeepEqual(bundleAfter, bundleBefore) {
		t.Fatal("conflict changed bundle folder bytes")
	}
	if !reflect.DeepEqual(bundleRefsAfter, bundleRefs) {
		t.Fatal("conflict changed bundle refs")
	}
	if !reflect.DeepEqual(bundleStatus(t, repos), projectStatus) {
		t.Fatal("conflict changed project status")
	}
	if !reflect.DeepEqual(bundleStatus(t, map[string]string{
		"api":  filepath.Join(wt2.Root, "api"),
		"web":  filepath.Join(wt2.Root, "web"),
		"docs": filepath.Join(wt2.Root, "docs"),
	}), bundleStatusBefore) {
		t.Fatal("conflict changed bundle status")
	}
	for name, dir := range repos {
		if got := gitRun(t, dir, "rev-parse", "HEAD"); got != projectHeads[name] {
			t.Fatalf("%s HEAD = %q; want %q", name, got, projectHeads[name])
		}
		if got := gitRun(t, dir, "log", "--oneline"); got != projectLogs[name] {
			t.Fatalf("%s log changed during conflict", name)
		}
		if stash := gitRun(t, dir, "stash", "list"); stash != "" {
			t.Fatalf("%s stash list = %q; want empty", name, stash)
		}
	}
}

func TestBundleMergePreservesProjectDirtyStagedAndCommits(t *testing.T) {
	project, repos := newBundleProject(t, "api", "web")
	m := newManager(t)
	wt := ensureThread(t, m, project, "bundleproj", "thread", "")

	// The conversation commits inside its bundle worktree.
	writeFile(t, filepath.Join(wt.Root, "web"), "committed.txt", "committed\n")
	webWt := filepath.Join(wt.Root, "web")
	gitRun(t, webWt, "add", "committed.txt")
	gitRun(t, webWt, "commit", "-q", "-m", "conversation commit")

	writeFile(t, filepath.Join(wt.Root, "api"), "f.txt", "api-agent\n")

	writeFile(t, repos["api"], "keep.txt", "dirty-user\n")
	writeFile(t, repos["api"], "f.txt", "l1\nl2\nl3\n")
	writeFile(t, repos["api"], "staged.txt", "staged-user\n")
	gitRun(t, repos["api"], "add", "staged.txt")
	writeFile(t, repos["api"], "untracked-user.txt", "keep\n")
	apiHead := gitRun(t, repos["api"], "rev-parse", "HEAD")
	webHead := gitRun(t, repos["web"], "rev-parse", "HEAD")
	apiBranch := gitRun(t, repos["api"], "rev-parse", "--abbrev-ref", "HEAD")
	stagedBefore := gitRun(t, repos["api"], "diff", "--cached", "--binary")
	worktreeUser := gitRun(t, repos["api"], "diff", "--", "keep.txt")

	res := mergeThread(t, m, project, "thread")
	if res.State != Merged {
		t.Fatalf("Merge State = %q; want Merged", res.State)
	}
	assertFiles(t, res.Files, "api/f.txt", "web/committed.txt")
	if got := readFile(t, repos["api"], "f.txt"); got != "api-agent\n" {
		t.Fatalf("project api f.txt = %q; want agent content", got)
	}
	if got := readFile(t, repos["web"], "committed.txt"); got != "committed\n" {
		t.Fatalf("project web committed.txt = %q; want agent commit flattened", got)
	}
	if got := readFile(t, repos["api"], "keep.txt"); got != "dirty-user\n" {
		t.Fatalf("project api keep.txt = %q; want user dirty edit preserved", got)
	}
	if got := readFile(t, repos["api"], "staged.txt"); got != "staged-user\n" {
		t.Fatalf("project api staged.txt = %q; want staged content preserved", got)
	}
	if got := readFile(t, repos["api"], "untracked-user.txt"); got != "keep\n" {
		t.Fatalf("project api untracked = %q; want preserved", got)
	}
	if got := gitRun(t, repos["api"], "diff", "--cached", "--binary"); got != stagedBefore {
		t.Fatalf("staged diff changed:\nbefore=%q\nafter=%q", stagedBefore, got)
	}
	if got := gitRun(t, repos["api"], "diff", "--", "keep.txt"); got != worktreeUser {
		t.Fatalf("dirty diff changed:\nbefore=%q\nafter=%q", worktreeUser, got)
	}
	status := statusOf(t, repos["api"])
	for _, line := range []string{" M keep.txt", "A  staged.txt", "?? untracked-user.txt"} {
		if !strings.Contains(status, line) {
			t.Fatalf("api status = %q; want line %q", status, line)
		}
	}
	if got := gitRun(t, repos["api"], "rev-parse", "HEAD"); got != apiHead {
		t.Fatalf("api HEAD = %q; want %q", got, apiHead)
	}
	if got := gitRun(t, repos["api"], "rev-parse", "--abbrev-ref", "HEAD"); got != apiBranch {
		t.Fatalf("api branch = %q; want %q", got, apiBranch)
	}
	if got := gitRun(t, repos["web"], "rev-parse", "HEAD"); got != webHead {
		t.Fatalf("web HEAD = %q; want %q", got, webHead)
	}
}

func TestBundleMergeNewFileDeleteRename(t *testing.T) {
	project, repos := newBundleProject(t, "api", "web")
	writeFile(t, repos["api"], "old.txt", "rename me\n")
	commitAll(t, repos["api"], "add old")
	m := newManager(t)
	wt := ensureThread(t, m, project, "bundleproj", "thread", "")
	apiWt := filepath.Join(wt.Root, "api")

	writeFile(t, apiWt, "new.txt", "new\n")
	if err := os.Remove(filepath.Join(apiWt, "keep.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(apiWt, "old.txt"), filepath.Join(apiWt, "renamed.txt")); err != nil {
		t.Fatal(err)
	}
	res := mergeThread(t, m, project, "thread")
	if res.State != Merged {
		t.Fatalf("Merge State = %q; want Merged", res.State)
	}
	if got := readFile(t, repos["api"], "new.txt"); got != "new\n" {
		t.Fatalf("project api new.txt = %q; want new", got)
	}
	if got := readFile(t, repos["api"], "renamed.txt"); got != "rename me\n" {
		t.Fatalf("project api renamed.txt = %q; want renamed content", got)
	}
	for _, gone := range []string{"keep.txt", "old.txt"} {
		if _, err := os.Stat(filepath.Join(repos["api"], gone)); !os.IsNotExist(err) {
			t.Fatalf("project api %s stat err = %v; want removed", gone, err)
		}
	}
	paths := filePaths(res.Files)
	for _, want := range []string{"api/new.txt", "api/renamed.txt"} {
		found := false
		for _, p := range paths {
			if p == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("Files paths = %v; want %s", paths, want)
		}
	}
}

func TestBundleSyncBringsProjectChangesThenMerge(t *testing.T) {
	project, repos := newBundleProject(t, "api", "web")
	m := newManager(t)
	wt1 := ensureThread(t, m, project, "bundleproj", "thread-1", "")
	wt2 := ensureThread(t, m, project, "bundleproj", "thread-2", "")

	writeFile(t, filepath.Join(wt2.Root, "web"), "f.txt", "web-thread2\n")
	if res := mergeThread(t, m, project, "thread-2"); res.State != Merged {
		t.Fatalf("thread-2 Merge State = %q; want Merged", res.State)
	}
	projectBefore := dirContents(t, project)
	writeFile(t, filepath.Join(wt1.Root, "api"), "f.txt", "api-thread1\n")
	res := syncThread(t, m, project, "thread-1")
	if res.State != Merged {
		t.Fatalf("Sync State = %q; want Merged", res.State)
	}
	assertFiles(t, res.Files, "web/f.txt")
	if got := readFile(t, filepath.Join(wt1.Root, "web"), "f.txt"); got != "web-thread2\n" {
		t.Fatalf("bundle web f.txt after Sync = %q; want project change", got)
	}
	if got := readFile(t, filepath.Join(wt1.Root, "api"), "f.txt"); got != "api-thread1\n" {
		t.Fatalf("bundle api f.txt after Sync = %q; want own change kept", got)
	}
	if !reflect.DeepEqual(dirContents(t, project), projectBefore) {
		t.Fatal("Sync changed project folder")
	}
	if r := findRepoResult(t, res.Repositories, "web"); r.Post == "" {
		t.Fatalf("Sync web Pre/Post = %q/%q; want Post set", r.Pre, r.Post)
	}
	if r := findRepoResult(t, res.Repositories, "api"); r.Pre == "" || r.Post != "" {
		t.Fatalf("Sync api Pre/Post = %q/%q; want Pre set, Post empty", r.Pre, r.Post)
	}

	mres := mergeThread(t, m, project, "thread-1")
	if mres.State != Merged {
		t.Fatalf("Merge after Sync State = %q; want Merged", mres.State)
	}
	assertFiles(t, mres.Files, "api/f.txt")
	if got := readFile(t, repos["api"], "f.txt"); got != "api-thread1\n" {
		t.Fatalf("project api f.txt = %q; want thread-1 change", got)
	}
	if got := readFile(t, repos["web"], "f.txt"); got != "web-thread2\n" {
		t.Fatalf("project web f.txt = %q; want thread-2 change preserved", got)
	}
	if again := syncThread(t, m, project, "thread-1"); again.State != UpToDate {
		t.Fatalf("repeat Sync State = %q; want UpToDate", again.State)
	}
}

func TestBundleSyncConflictLeavesBundleAlone(t *testing.T) {
	project, _ := newBundleProject(t, "api", "web")
	m := newManager(t)
	wt1 := ensureThread(t, m, project, "bundleproj", "thread-1", "")
	wt2 := ensureThread(t, m, project, "bundleproj", "thread-2", "")

	writeFile(t, filepath.Join(wt1.Root, "api"), "f.txt", "l1\nl2-thread1\nl3\n")
	writeFile(t, filepath.Join(wt1.Root, "web"), "f.txt", "l1\nl2-thread1\nl3\n")
	if res := mergeThread(t, m, project, "thread-1"); res.State != Merged {
		t.Fatalf("thread-1 Merge State = %q; want Merged", res.State)
	}
	writeFile(t, filepath.Join(wt2.Root, "api"), "f.txt", "l1\nl2-thread2\nl3\n")

	projectBefore := dirContents(t, project)
	bundleBefore := dirContents(t, wt2.Root)
	bundleRefs := map[string]map[string]string{
		"api": refsOf(t, filepath.Join(wt2.Root, "api")),
		"web": refsOf(t, filepath.Join(wt2.Root, "web")),
	}
	bundleStatusBefore := bundleStatus(t, map[string]string{
		"api": filepath.Join(wt2.Root, "api"),
		"web": filepath.Join(wt2.Root, "web"),
	})
	res := syncThread(t, m, project, "thread-2")
	if res.State != Conflict {
		t.Fatalf("Sync State = %q; want Conflict", res.State)
	}
	if !reflect.DeepEqual(res.Conflicts, []string{"api/f.txt"}) {
		t.Fatalf("Sync Conflicts = %v; want [api/f.txt]", res.Conflicts)
	}
	if len(res.Files) != 0 {
		t.Fatalf("Sync conflict Files = %v; want empty", res.Files)
	}
	if !reflect.DeepEqual(dirContents(t, project), projectBefore) {
		t.Fatal("conflict Sync changed project folder")
	}
	if !reflect.DeepEqual(dirContents(t, wt2.Root), bundleBefore) {
		t.Fatal("conflict Sync changed bundle folder")
	}
	if !reflect.DeepEqual(map[string]map[string]string{
		"api": refsOf(t, filepath.Join(wt2.Root, "api")),
		"web": refsOf(t, filepath.Join(wt2.Root, "web")),
	}, bundleRefs) {
		t.Fatal("conflict Sync changed bundle refs")
	}
	if !reflect.DeepEqual(bundleStatus(t, map[string]string{
		"api": filepath.Join(wt2.Root, "api"),
		"web": filepath.Join(wt2.Root, "web"),
	}), bundleStatusBefore) {
		t.Fatal("conflict Sync changed bundle status")
	}
	if got := readFile(t, filepath.Join(wt2.Root, "web"), "f.txt"); got != "l1\nl2\nl3\n" {
		t.Fatalf("bundle web f.txt = %q; want clean project change not applied on conflict", got)
	}
	for _, r := range res.Repositories {
		if r.Pre == "" || r.Post != "" {
			t.Fatalf("conflict Sync %s Pre/Post = %q/%q; want Pre set, Post empty", r.Name, r.Pre, r.Post)
		}
	}
}

func TestBundleDryRunChangesNothing(t *testing.T) {
	ctx := context.Background()
	project, repos := newBundleProject(t, "api", "web")
	m := newManager(t)
	wt1 := ensureThread(t, m, project, "bundleproj", "thread-1", "")
	wt2 := ensureThread(t, m, project, "bundleproj", "thread-2", "")

	writeFile(t, filepath.Join(wt1.Root, "api"), "f.txt", "api-agent\n")
	writeFile(t, filepath.Join(wt1.Root, "web"), "f.txt", "web-agent\n")
	projectBefore, projectRefs := bundleState(t, project, repos)
	bundleBefore := dirContents(t, wt1.Root)
	bundleRefs := map[string]map[string]string{
		"api": refsOf(t, filepath.Join(wt1.Root, "api")),
		"web": refsOf(t, filepath.Join(wt1.Root, "web")),
	}
	projectStatus := bundleStatus(t, repos)
	bundleStatusBefore := bundleStatus(t, map[string]string{
		"api": filepath.Join(wt1.Root, "api"),
		"web": filepath.Join(wt1.Root, "web"),
	})

	mres, err := m.Merge(ctx, MergeSpec{ProjectDir: project, Key: "thread-1", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if mres.State != Merged {
		t.Fatalf("DryRun Merge State = %q; want Merged", mres.State)
	}
	assertFiles(t, mres.Files, "api/f.txt", "web/f.txt")
	for _, r := range mres.Repositories {
		if r.Pre == "" || r.Post != "" {
			t.Fatalf("DryRun Merge %s Pre/Post = %q/%q; want Pre set, Post empty", r.Name, r.Pre, r.Post)
		}
	}
	projectAfter, projectRefsAfter := bundleState(t, project, repos)
	if !reflect.DeepEqual(projectAfter, projectBefore) || !reflect.DeepEqual(projectRefsAfter, projectRefs) {
		t.Fatal("DryRun Merge changed project folder or refs")
	}
	if !reflect.DeepEqual(dirContents(t, wt1.Root), bundleBefore) ||
		!reflect.DeepEqual(map[string]map[string]string{
			"api": refsOf(t, filepath.Join(wt1.Root, "api")),
			"web": refsOf(t, filepath.Join(wt1.Root, "web")),
		}, bundleRefs) {
		t.Fatal("DryRun Merge changed bundle folder or refs")
	}
	if !reflect.DeepEqual(bundleStatus(t, repos), projectStatus) ||
		!reflect.DeepEqual(bundleStatus(t, map[string]string{
			"api": filepath.Join(wt1.Root, "api"),
			"web": filepath.Join(wt1.Root, "web"),
		}), bundleStatusBefore) {
		t.Fatal("DryRun Merge changed status")
	}

	if res := mergeThread(t, m, project, "thread-1"); res.State != Merged {
		t.Fatalf("real Merge State = %q; want Merged", res.State)
	}
	writeFile(t, filepath.Join(wt2.Root, "api"), "extra.txt", "thread2 extra\n")
	projectBefore, projectRefs = bundleState(t, project, repos)
	bundleBefore = dirContents(t, wt2.Root)
	bundleRefs = map[string]map[string]string{
		"api": refsOf(t, filepath.Join(wt2.Root, "api")),
		"web": refsOf(t, filepath.Join(wt2.Root, "web")),
	}
	sres, err := m.Sync(ctx, SyncSpec{ProjectDir: project, Key: "thread-2", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if sres.State != Merged {
		t.Fatalf("DryRun Sync State = %q; want Merged", sres.State)
	}
	assertFiles(t, sres.Files, "api/f.txt", "web/f.txt")
	for _, r := range sres.Repositories {
		if r.Pre == "" || r.Post != "" {
			t.Fatalf("DryRun Sync %s Pre/Post = %q/%q; want Pre set, Post empty", r.Name, r.Pre, r.Post)
		}
	}
	projectAfter, projectRefsAfter = bundleState(t, project, repos)
	if !reflect.DeepEqual(projectAfter, projectBefore) || !reflect.DeepEqual(projectRefsAfter, projectRefs) {
		t.Fatal("DryRun Sync changed project folder or refs")
	}
	if !reflect.DeepEqual(dirContents(t, wt2.Root), bundleBefore) ||
		!reflect.DeepEqual(map[string]map[string]string{
			"api": refsOf(t, filepath.Join(wt2.Root, "api")),
			"web": refsOf(t, filepath.Join(wt2.Root, "web")),
		}, bundleRefs) {
		t.Fatal("DryRun Sync changed bundle folder or refs")
	}
}

func TestBundleNewRepositoryAddedBySync(t *testing.T) {
	ctx := context.Background()
	project, repos := newBundleProject(t, "api", "web")
	m := newManager(t)
	wt := ensureThread(t, m, project, "bundleproj", "k", "")
	if _, err := os.Stat(filepath.Join(wt.Root, "docs")); !os.IsNotExist(err) {
		t.Fatalf("docs present before creation (err=%v)", err)
	}

	docs := newChildRepo(t, project, "docs", false)
	writeFile(t, docs, "f.txt", "docs-v1\n")
	commitAll(t, docs, "init")
	repos["docs"] = docs

	bundleBefore := dirContents(t, wt.Root)
	dry, err := m.Sync(ctx, SyncSpec{ProjectDir: project, Key: "k", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if dry.State != UpToDate {
		t.Fatalf("DryRun Sync with new repo State = %q; want UpToDate", dry.State)
	}
	if !reflect.DeepEqual(dirContents(t, wt.Root), bundleBefore) {
		t.Fatal("DryRun Sync created the new repository worktree")
	}

	res := syncThread(t, m, project, "k")
	if res.State != UpToDate {
		t.Fatalf("Sync with new repo State = %q; want UpToDate", res.State)
	}
	docsWt := filepath.Join(wt.Root, "docs")
	if !pathIsDir(docsWt) {
		t.Fatal("Sync did not add the new repository worktree")
	}
	if got := readFile(t, docsWt, "f.txt"); got != "docs-v1\n" {
		t.Fatalf("bundle docs f.txt = %q; want project snapshot", got)
	}
	if !baselineExists(t, docs, "k") {
		t.Fatal("Sync did not record the new repository baseline")
	}
	assertRepoResults(t, res.Repositories, "api", "docs", "web")

	writeFile(t, docsWt, "f.txt", "from bundle\n")
	mres := mergeThread(t, m, project, "k")
	if mres.State != Merged {
		t.Fatalf("Merge after adding repo State = %q; want Merged", mres.State)
	}
	assertFiles(t, mres.Files, "docs/f.txt")
	if got := readFile(t, docs, "f.txt"); got != "from bundle\n" {
		t.Fatalf("project docs f.txt = %q; want bundle change", got)
	}
}

func TestBundleSyncWithMarkersResolveThenMerge(t *testing.T) {
	ctx := context.Background()
	project, repos := newBundleProject(t, "api", "web")
	m := newManager(t)
	wt1 := ensureThread(t, m, project, "bundleproj", "thread-1", "")
	wt2 := ensureThread(t, m, project, "bundleproj", "thread-2", "")

	writeFile(t, filepath.Join(wt1.Root, "api"), "f.txt", "l1\nl2-thread1\nl3\n")
	writeFile(t, filepath.Join(wt1.Root, "web"), "f.txt", "l1\nl2-thread1\nl3\n")
	if res := mergeThread(t, m, project, "thread-1"); res.State != Merged {
		t.Fatalf("thread-1 Merge State = %q; want Merged", res.State)
	}
	writeFile(t, filepath.Join(wt2.Root, "api"), "f.txt", "l1\nl2-thread2\nl3\n")

	projectBefore := dirContents(t, project)
	wt2RefsBefore := map[string]string{
		"api": baselineOf(t, filepath.Join(wt2.Root, "api"), "thread-2"),
		"web": baselineOf(t, filepath.Join(wt2.Root, "web"), "thread-2"),
	}
	dry, err := m.SyncWithMarkers(ctx, SyncSpec{ProjectDir: project, Key: "thread-2", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if dry.State != Conflict {
		t.Fatalf("DryRun SyncWithMarkers State = %q; want Conflict", dry.State)
	}
	if !reflect.DeepEqual(dry.Conflicts, []string{"api/f.txt"}) {
		t.Fatalf("DryRun Conflicts = %v; want [api/f.txt]", dry.Conflicts)
	}
	if got := readFile(t, filepath.Join(wt2.Root, "api"), "f.txt"); got != "l1\nl2-thread2\nl3\n" {
		t.Fatalf("DryRun SyncWithMarkers changed worktree api f.txt to %q", got)
	}
	for name, dir := range map[string]string{
		"api": filepath.Join(wt2.Root, "api"),
		"web": filepath.Join(wt2.Root, "web"),
	} {
		if got := baselineOf(t, dir, "thread-2"); got != wt2RefsBefore[name] {
			t.Fatalf("DryRun SyncWithMarkers moved %s baseline", name)
		}
	}

	res, err := m.SyncWithMarkers(ctx, SyncSpec{ProjectDir: project, Key: "thread-2"})
	if err != nil {
		t.Fatal(err)
	}
	if res.State != Conflict {
		t.Fatalf("SyncWithMarkers State = %q; want Conflict", res.State)
	}
	if !reflect.DeepEqual(res.Conflicts, []string{"api/f.txt"}) {
		t.Fatalf("SyncWithMarkers Conflicts = %v; want [api/f.txt]", res.Conflicts)
	}
	assertFiles(t, res.Files, "api/f.txt", "web/f.txt")
	if !reflect.DeepEqual(dirContents(t, project), projectBefore) {
		t.Fatal("SyncWithMarkers changed project folder")
	}
	apiText := readFile(t, filepath.Join(wt2.Root, "api"), "f.txt")
	for _, want := range []string{"<<<<<<<", "l2-thread2", "=======", "l2-thread1", ">>>>>>>"} {
		if !strings.Contains(apiText, want) {
			t.Fatalf("bundle api f.txt missing %q:\n%s", want, apiText)
		}
	}
	if got := readFile(t, filepath.Join(wt2.Root, "web"), "f.txt"); got != "l1\nl2-thread1\nl3\n" {
		t.Fatalf("bundle web f.txt = %q; want clean project change", got)
	}
	for _, name := range []string{"api", "web"} {
		dir := filepath.Join(wt2.Root, name)
		if baselineOf(t, dir, "thread-2") == wt2RefsBefore[name] {
			t.Fatalf("%s baseline did not move after SyncWithMarkers", name)
		}
		if r := findRepoResult(t, res.Repositories, name); r.Pre == "" || r.Post == "" {
			t.Fatalf("SyncWithMarkers %s Pre/Post = %q/%q; want both set", name, r.Pre, r.Post)
		}
	}

	writeFile(t, filepath.Join(wt2.Root, "api"), "f.txt", "l1\nl2-resolved\nl3\n")
	merged := mergeThread(t, m, project, "thread-2")
	if merged.State != Merged {
		t.Fatalf("Merge after resolution State = %q; want Merged", merged.State)
	}
	assertFiles(t, merged.Files, "api/f.txt")
	if got := readFile(t, repos["api"], "f.txt"); got != "l1\nl2-resolved\nl3\n" {
		t.Fatalf("project api f.txt = %q; want resolved content", got)
	}
	if got := readFile(t, repos["web"], "f.txt"); got != "l1\nl2-thread1\nl3\n" {
		t.Fatalf("project web f.txt = %q; want clean change kept", got)
	}
}

func TestBundleMergeApplyFailureAndRetry(t *testing.T) {
	ctx := context.Background()
	project, repos := newBundleProject(t, "api", "docs", "web")
	m := newManager(t)
	wt := ensureThread(t, m, project, "bundleproj", "thread", "")
	for name := range repos {
		writeFile(t, filepath.Join(wt.Root, name), "f.txt", name+"-agent\n")
	}
	basesBefore := map[string]string{}
	for name, dir := range repos {
		basesBefore[name] = baselineOf(t, dir, "thread")
	}

	// Make the middle repository's working folder read-only so git apply
	// --check passes but the actual apply fails.
	docsDir := repos["docs"]
	if err := os.Chmod(docsDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(docsDir, 0o755) })

	_, err := m.Merge(ctx, MergeSpec{ProjectDir: project, Key: "thread"})
	if err == nil {
		t.Fatal("Merge succeeded; want apply failure in docs")
	}
	for _, want := range []string{"api", "docs", "web", "applied: api", "not applied: docs, web"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("Merge error = %q; want %q", err.Error(), want)
		}
	}
	if got := readFile(t, repos["api"], "f.txt"); got != "api-agent\n" {
		t.Fatalf("project api f.txt = %q; want applied before failure", got)
	}
	if got := readFile(t, docsDir, "f.txt"); got != "l1\nl2\nl3\n" {
		t.Fatalf("project docs f.txt = %q; want unchanged after failed apply", got)
	}
	if got := readFile(t, repos["web"], "f.txt"); got != "l1\nl2\nl3\n" {
		t.Fatalf("project web f.txt = %q; want not applied", got)
	}
	if baselineOf(t, repos["api"], "thread") == basesBefore["api"] {
		t.Fatal("api baseline did not move for the applied repository")
	}
	for _, name := range []string{"docs", "web"} {
		if got := baselineOf(t, repos[name], "thread"); got != basesBefore[name] {
			t.Fatalf("%s baseline moved for an unapplied repository", name)
		}
	}

	if err := os.Chmod(docsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	apiBaseAfterFailure := baselineOf(t, repos["api"], "thread")
	retry, err := m.Merge(ctx, MergeSpec{ProjectDir: project, Key: "thread"})
	if err != nil {
		t.Fatalf("retry Merge error = %v", err)
	}
	if retry.State != Merged {
		t.Fatalf("retry Merge State = %q; want Merged", retry.State)
	}
	assertFiles(t, retry.Files, "docs/f.txt", "web/f.txt")
	if got := readFile(t, repos["api"], "f.txt"); got != "api-agent\n" {
		t.Fatalf("project api f.txt after retry = %q; want applied once", got)
	}
	for _, name := range []string{"docs", "web"} {
		if got := readFile(t, repos[name], "f.txt"); got != name+"-agent\n" {
			t.Fatalf("project %s f.txt = %q; want applied by retry", name, got)
		}
	}
	if got := baselineOf(t, repos["api"], "thread"); got != apiBaseAfterFailure {
		t.Fatal("retry Merge moved the already applied api baseline again")
	}
	if r := findRepoResult(t, retry.Repositories, "api"); r.Pre == "" || r.Post != "" {
		t.Fatalf("retry api Pre/Post = %q/%q; want already applied repo skipped", r.Pre, r.Post)
	}
	for _, name := range []string{"docs", "web"} {
		if r := findRepoResult(t, retry.Repositories, name); r.Pre == "" || r.Post == "" {
			t.Fatalf("retry %s Pre/Post = %q/%q; want Post set", name, r.Pre, r.Post)
		}
	}
}

func TestBundleMergePostSnapshotFailureReportsAppliedAndResult(t *testing.T) {
	ctx := context.Background()
	project, repos := newBundleProject(t, "api", "web")
	m := newManager(t)
	wt := ensureThread(t, m, project, "bundleproj", "thread", "")
	apiBase := baselineOf(t, repos["api"], "thread")
	webBase := baselineOf(t, repos["web"], "thread")

	const size = 40 << 20
	for i := 0; i < 3; i++ {
		writeSparseFile(t, repos["api"], fmt.Sprintf("project-big-%d.bin", i), size)
		writeSparseFile(t, filepath.Join(wt.Root, "api"), fmt.Sprintf("bundle-big-%d.bin", i), size)
	}
	writeFile(t, filepath.Join(wt.Root, "web"), "f.txt", "web-agent\n")

	res, err := m.Merge(ctx, MergeSpec{ProjectDir: project, Key: "thread"})
	if err == nil {
		t.Fatal("Merge succeeded; want post snapshot failure for api")
	}
	var aerr *bundleApplyError
	if !errors.As(err, &aerr) {
		t.Fatalf("Merge error = %T %v; want *bundleApplyError", err, err)
	}
	if !reflect.DeepEqual(aerr.Applied, []string{"api"}) {
		t.Fatalf("Applied = %v; want [api]", aerr.Applied)
	}
	if !reflect.DeepEqual(aerr.NotApplied, []string{"web"}) {
		t.Fatalf("NotApplied = %v; want [web]", aerr.NotApplied)
	}
	for _, want := range []string{"applied: api", "not applied: web"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("Merge error = %q; want %q", err.Error(), want)
		}
	}
	assertRepoResults(t, res.Repositories, "api", "web")
	apiRes := findRepoResult(t, res.Repositories, "api")
	if apiRes.Pre == "" {
		t.Fatal("failed Merge result lost api Pre snapshot")
	}
	if apiRes.Post != "" {
		t.Fatalf("api Post = %q; want empty when the post snapshot failed", apiRes.Post)
	}
	webRes := findRepoResult(t, res.Repositories, "web")
	if webRes.Pre == "" || webRes.Post != "" {
		t.Fatalf("web Pre/Post = %q/%q; want Pre set and Post empty", webRes.Pre, webRes.Post)
	}
	if st, statErr := os.Stat(filepath.Join(repos["api"], "bundle-big-0.bin")); statErr != nil || st.Size() != size {
		t.Fatalf("project api bundle-big-0.bin stat = %v, %v; want applied file", st, statErr)
	}
	if got := readFile(t, repos["web"], "f.txt"); got != "l1\nl2\nl3\n" {
		t.Fatalf("project web f.txt = %q; want not applied", got)
	}
	if baselineOf(t, repos["api"], "thread") == apiBase {
		t.Fatal("api baseline did not move after its patch was applied")
	}
	if got := baselineOf(t, repos["web"], "thread"); got != webBase {
		t.Fatalf("web baseline moved to %q; want %q", got, webBase)
	}
}

func TestBundleSyncMissingWorktreeReturnsNotFound(t *testing.T) {
	ctx := context.Background()
	project, _ := newBundleProject(t, "api", "web")
	m := newManager(t)
	wt1 := ensureThread(t, m, project, "bundleproj", "thread-1", "")
	wt2 := ensureThread(t, m, project, "bundleproj", "thread-2", "")

	writeFile(t, filepath.Join(wt1.Root, "api"), "f.txt", "l1\nl2-thread1\nl3\n")
	if res := mergeThread(t, m, project, "thread-1"); res.State != Merged {
		t.Fatalf("thread-1 Merge State = %q; want Merged", res.State)
	}
	writeFile(t, filepath.Join(wt2.Root, "api"), "f.txt", "l1\nl2-thread2\nl3\n")

	webDir := filepath.Join(wt2.Root, "web")
	if err := os.RemoveAll(webDir); err != nil {
		t.Fatal(err)
	}
	assertMissing := func(label string, err error) {
		t.Helper()
		if !errors.Is(err, ErrWorktreeNotFound) {
			t.Fatalf("%s error = %v; want ErrWorktreeNotFound", label, err)
		}
		if _, statErr := os.Stat(webDir); !os.IsNotExist(statErr) {
			t.Fatalf("%s recreated bundle web folder (stat err=%v)", label, statErr)
		}
	}
	_, err := m.Sync(ctx, SyncSpec{ProjectDir: project, Key: "thread-2", DryRun: true})
	assertMissing("Sync DryRun", err)
	_, err = m.SyncWithMarkers(ctx, SyncSpec{ProjectDir: project, Key: "thread-2", DryRun: true})
	assertMissing("SyncWithMarkers DryRun", err)
	_, err = m.Sync(ctx, SyncSpec{ProjectDir: project, Key: "thread-2"})
	assertMissing("conflicting Sync", err)
	_, err = m.SyncWithMarkers(ctx, SyncSpec{ProjectDir: project, Key: "thread-2"})
	assertMissing("conflicting SyncWithMarkers", err)
}

func TestBundleSyncWithMarkersRetryAfterFailureKeepsConflict(t *testing.T) {
	ctx := context.Background()
	project, _ := newBundleProject(t, "api", "web")
	m := newManager(t)
	wt1 := ensureThread(t, m, project, "bundleproj", "thread-1", "")
	wt2 := ensureThread(t, m, project, "bundleproj", "thread-2", "")

	writeFile(t, filepath.Join(wt1.Root, "api"), "f.txt", "l1\nl2-thread1\nl3\n")
	writeFile(t, filepath.Join(wt1.Root, "web"), "f.txt", "l1\nl2-thread1\nl3\n")
	if res := mergeThread(t, m, project, "thread-1"); res.State != Merged {
		t.Fatalf("thread-1 Merge State = %q; want Merged", res.State)
	}
	writeFile(t, filepath.Join(wt2.Root, "api"), "f.txt", "l1\nl2-thread2\nl3\n")

	apiWT := filepath.Join(wt2.Root, "api")
	webWT := filepath.Join(wt2.Root, "web")
	apiBase := baselineOf(t, apiWT, "thread-2")
	webBase := baselineOf(t, webWT, "thread-2")
	if err := os.Chmod(webWT, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(webWT, 0o755) })

	_, err := m.SyncWithMarkers(ctx, SyncSpec{ProjectDir: project, Key: "thread-2"})
	if err == nil {
		t.Fatal("SyncWithMarkers succeeded; want web apply failure")
	}
	if !strings.Contains(err.Error(), "web") {
		t.Fatalf("SyncWithMarkers error = %q; want it to name web", err.Error())
	}
	if got := baselineOf(t, apiWT, "thread-2"); got != apiBase {
		t.Fatalf("api baseline moved to %q before all repositories were applied", got)
	}
	if got := baselineOf(t, webWT, "thread-2"); got != webBase {
		t.Fatalf("web baseline moved to %q on failed apply", got)
	}

	if err := os.Chmod(webWT, 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := m.SyncWithMarkers(ctx, SyncSpec{ProjectDir: project, Key: "thread-2"})
	if err != nil {
		t.Fatalf("retry SyncWithMarkers error = %v", err)
	}
	if res.State != Conflict {
		t.Fatalf("retry SyncWithMarkers State = %q; want Conflict", res.State)
	}
	if !reflect.DeepEqual(res.Conflicts, []string{"api/f.txt"}) {
		t.Fatalf("retry SyncWithMarkers Conflicts = %v; want [api/f.txt]", res.Conflicts)
	}
}

func TestBundleRecreatedWorktreeAfterFolderDeleteKeepsMergedChange(t *testing.T) {
	project, repos := newBundleProject(t, "api", "docs", "web")
	m := newManager(t)
	wt := ensureThread(t, m, project, "bundleproj", "thread", "")

	writeFile(t, filepath.Join(wt.Root, "api"), "keep.txt", "api-task1\n")
	if res := mergeThread(t, m, project, "thread"); res.State != Merged {
		t.Fatalf("first Merge State = %q; want %q", res.State, Merged)
	}
	if got := readFile(t, repos["api"], "keep.txt"); got != "api-task1\n" {
		t.Fatalf("project api keep.txt after first Merge = %q; want api-task1", got)
	}

	if err := os.RemoveAll(wt.Root); err != nil {
		t.Fatal(err)
	}
	recreated := ensureThread(t, m, project, "bundleproj", "thread", "")
	if !recreated.Recreated {
		t.Fatal("recreated.Recreated = false; want true")
	}
	if got := readFile(t, filepath.Join(recreated.Root, "api"), "keep.txt"); got != "api-task1\n" {
		t.Fatalf("recreated bundle api keep.txt = %q; want last merged content", got)
	}
	writeFile(t, filepath.Join(recreated.Root, "api"), "f.txt", "api-task2\n")
	res := mergeThread(t, m, project, "thread")
	if res.State != Merged {
		t.Fatalf("second Merge State = %q; want %q", res.State, Merged)
	}
	assertFiles(t, res.Files, "api/f.txt")
	if got := readFile(t, repos["api"], "keep.txt"); got != "api-task1\n" {
		t.Fatalf("project api keep.txt after second Merge = %q; want first merge kept", got)
	}
	if got := readFile(t, repos["api"], "f.txt"); got != "api-task2\n" {
		t.Fatalf("project api f.txt after second Merge = %q; want api-task2", got)
	}
}

func TestBundleHasUnmergedAndResetBranch(t *testing.T) {
	ctx := context.Background()
	project, repos := newBundleProject(t, "api", "web")
	m := newManager(t)
	wt := ensureThread(t, m, project, "bundleproj", "k", "")

	unmerged, err := m.HasUnmergedChanges(ctx, project, "k")
	if err != nil || unmerged {
		t.Fatalf("HasUnmergedChanges(clean) = %v, %v; want false", unmerged, err)
	}
	writeFile(t, filepath.Join(wt.Root, "api"), "f.txt", "dirty\n")
	unmerged, err = m.HasUnmergedChanges(ctx, project, "k")
	if err != nil || !unmerged {
		t.Fatalf("HasUnmergedChanges(dirty api) = %v, %v; want true", unmerged, err)
	}
	writeFile(t, filepath.Join(wt.Root, "api"), "f.txt", "l1\nl2\nl3\n")
	unmerged, err = m.HasUnmergedChanges(ctx, project, "k")
	if err != nil || unmerged {
		t.Fatalf("HasUnmergedChanges(reverted) = %v, %v; want false", unmerged, err)
	}

	webWt := filepath.Join(wt.Root, "web")
	writeFile(t, webWt, "f.txt", "web-committed\n")
	gitRun(t, webWt, "add", "f.txt")
	gitRun(t, webWt, "commit", "-q", "-m", "branch change")
	unmerged, err = m.HasUnmergedChanges(ctx, project, "k")
	if err != nil || !unmerged {
		t.Fatalf("HasUnmergedChanges(committed web) = %v, %v; want true", unmerged, err)
	}

	if res := mergeThread(t, m, project, "k"); res.State != Merged {
		t.Fatalf("Merge State = %q; want Merged", res.State)
	}
	unmerged, err = m.HasUnmergedChanges(ctx, project, "k")
	if err != nil || unmerged {
		t.Fatalf("HasUnmergedChanges(after Merge) = %v, %v; want false", unmerged, err)
	}
	baseline := baselineOf(t, repos["web"], "k")

	if err := m.Remove(ctx, project, "k", RemoveOptions{ResetBranchToBaseline: true}); err != nil {
		t.Fatal(err)
	}
	if got := gitRun(t, repos["web"], "rev-parse", "refs/heads/shepherd/k"); got != baseline {
		t.Fatalf("web shepherd/k = %q; want baseline %q", got, baseline)
	}
	recreated := ensureThread(t, m, project, "bundleproj", "k", "")
	if got := readFile(t, filepath.Join(recreated.Root, "web"), "f.txt"); got != "web-committed\n" {
		t.Fatalf("recreated bundle web f.txt = %q; want merged baseline content", got)
	}
}
