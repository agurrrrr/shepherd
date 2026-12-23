package worktree

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agurrrrr/shepherd/internal/checkpoint"
)

func newChildRepo(t *testing.T, projectDir, name string, commit bool) string {
	t.Helper()
	requireGit(t)
	dir := filepath.Join(projectDir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "init", "-q", "-b", "main")
	gitRun(t, dir, "config", "user.name", "test")
	gitRun(t, dir, "config", "user.email", "test@example.com")
	gitRun(t, dir, "config", "core.autocrlf", "false")
	if commit {
		writeFile(t, dir, "README.md", name+"\n")
		commitAll(t, dir, "init")
	}
	return dir
}

func newChildGitFileRepo(t *testing.T, projectDir, name string) string {
	t.Helper()
	requireGit(t)
	dir := filepath.Join(projectDir, name)
	gitDir := filepath.Join(t.TempDir(), "separate.git")
	cmd := exec.Command("git", "init", "-q", "-b", "main", "--separate-git-dir="+gitDir, dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init --separate-git-dir: %v\n%s", err, out)
	}
	info, err := os.Lstat(filepath.Join(dir, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf(".git mode = %v; want a regular file", info.Mode())
	}
	gitRun(t, dir, "config", "user.name", "test")
	gitRun(t, dir, "config", "user.email", "test@example.com")
	gitRun(t, dir, "config", "core.autocrlf", "false")
	writeFile(t, dir, "README.md", name+"\n")
	commitAll(t, dir, "init")
	return dir
}

func TestClassifyProject(t *testing.T) {
	ctx := context.Background()

	repo := newRepo(t)
	writeFile(t, repo, "f.txt", "x\n")
	commitAll(t, repo, "init")
	layout, err := Classify(ctx, repo)
	if err != nil || layout.Kind != ProjectSingleRepository {
		t.Fatalf("Classify(single repo) = %+v, %v; want single, nil", layout, err)
	}

	plain := t.TempDir()
	layout, err = Classify(ctx, plain)
	if layout.Kind != ProjectNotRepository || err == nil {
		t.Fatalf("Classify(plain) = %+v, %v; want not repository with error", layout, err)
	}
	if !errors.Is(err, checkpoint.ErrNotGitRepo) || layout.Reason != "the project folder is not a git repository" {
		t.Fatalf("Classify(plain) err = %v, reason = %q", err, layout.Reason)
	}

	bundle := t.TempDir()
	newChildRepo(t, bundle, "web", true)
	newChildRepo(t, bundle, "api", true)
	newChildRepo(t, bundle, "docs", true)
	newChildRepo(t, bundle, ".hidden", true)
	newChildGitFileRepo(t, bundle, "gitfile")
	if err := os.WriteFile(filepath.Join(bundle, "README.txt"), []byte("outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(bundle, "api"), filepath.Join(bundle, "linked")); err != nil {
		t.Logf("symlink not created, skipping symlink case: %v", err)
	}
	layout, err = Classify(ctx, bundle)
	if err != nil {
		t.Fatalf("Classify(bundle) err = %v", err)
	}
	wantRepos := []string{"api", "docs", "gitfile", "web"}
	if layout.Kind != ProjectRepositoryBundle || strings.Join(layout.Repositories, ",") != strings.Join(wantRepos, ",") {
		t.Fatalf("Classify(bundle) = %+v; want repos %v", layout, wantRepos)
	}
	if ok, reason := Supported(ctx, bundle); !ok || reason != "" {
		t.Fatalf("Supported(bundle) = %v, %q; want true with an empty reason", ok, reason)
	}

	korean := t.TempDir()
	newChildRepo(t, korean, "웹 앱", true)
	newChildRepo(t, korean, "api 서버", true)
	layout, err = Classify(ctx, korean)
	if err != nil || layout.Kind != ProjectRepositoryBundle ||
		strings.Join(layout.Repositories, ",") != "api 서버,웹 앱" {
		t.Fatalf("Classify(korean/space) = %+v, %v; want bundle [api 서버, 웹 앱]", layout, err)
	}

	bad := t.TempDir()
	newChildRepo(t, bad, "bad:name", true)
	layout, err = Classify(ctx, bad)
	if layout.Kind != ProjectNotRepository || err == nil || !strings.Contains(err.Error(), "bad:name") {
		t.Fatalf("Classify(bad name) = %+v, %v; want not repository naming bad:name", layout, err)
	}
	if !strings.Contains(layout.Reason, "bad:name") {
		t.Fatalf("Classify(bad name) reason = %q; want folder name", layout.Reason)
	}

	layout, err = Classify(ctx, "")
	if layout.Kind != ProjectNotRepository || err == nil || layout.Reason == "" {
		t.Fatalf("Classify(empty) = %+v, %v; want not repository with reason", layout, err)
	}
}

func TestBundleRejectsTwinWorktreesOfOneRepository(t *testing.T) {
	ctx := context.Background()
	project := t.TempDir()
	app := newChildRepo(t, project, "app", true)
	newChildRepo(t, project, "lib", true)
	gitRun(t, app, "worktree", "add", "-b", "hotfix", filepath.Join(project, "app-hotfix"))

	layout, err := Classify(ctx, project)
	if err != nil || layout.Kind != ProjectRepositoryBundle {
		t.Fatalf("Classify(twins) = %+v, %v; want bundle", layout, err)
	}
	if got := strings.Join(layout.Repositories, ","); got != "app,app-hotfix,lib" {
		t.Fatalf("repositories = %q; want app,app-hotfix,lib", got)
	}
	ok, reason := Supported(ctx, project)
	if ok {
		t.Fatal("Supported(twins) = true; want false")
	}
	want := "repositories app and app-hotfix are working trees of the same repository"
	if reason != want {
		t.Fatalf("Supported(twins) reason = %q; want %q", reason, want)
	}
}

func TestBundleEnsureReuseRelativeReferenceAndNewRepo(t *testing.T) {
	ctx := context.Background()
	project := t.TempDir()
	api := newChildRepo(t, project, "api", true)
	web := newChildRepo(t, project, "web", true)
	docs := newChildRepo(t, project, "docs", true)
	repos := map[string]string{"api": api, "web": web, "docs": docs}

	writeFile(t, api, "schema.json", "{\"v\":1}\n")
	commitAll(t, api, "add schema")
	writeFile(t, api, "schema.json", "{\"v\":2}\n")
	writeFile(t, api, "wip.txt", "uncommitted\n")
	writeFile(t, web, "build.sh", "cat ../api/schema.json\n")
	commitAll(t, web, "add build")

	type state struct{ head, status, index, staged string }
	before := make(map[string]state)
	for name, dir := range repos {
		before[name] = state{
			head:   gitRun(t, dir, "rev-parse", "HEAD"),
			status: gitRun(t, dir, "status", "--porcelain=v1", "--untracked-files=all"),
			index:  gitRun(t, dir, "ls-files", "-s"),
			staged: gitRun(t, dir, "diff", "--cached", "--name-status"),
		}
	}

	root := filepath.Join(t.TempDir(), "worktrees")
	m := Manager{Root: root}
	wt, err := m.Ensure(ctx, Spec{Project: "bundleproj", ProjectDir: project, Key: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	if !wt.Created {
		t.Fatal("first bundle Ensure Created = false; want true")
	}
	bundleRoot := filepath.Join(root, "bundleproj", "k1")
	assertPath(t, wt.Root, bundleRoot)
	assertPath(t, wt.WorkDir, bundleRoot)
	if wt.Branch != "shepherd/k1" {
		t.Fatalf("Bundle Branch = %q; want shepherd/k1", wt.Branch)
	}

	for _, name := range []string{"api", "web", "docs"} {
		dir := filepath.Join(wt.Root, name)
		if !pathIsDir(dir) {
			t.Fatalf("bundle worktree %s missing", name)
		}
		if status := gitRun(t, dir, "status", "--porcelain"); status != "" {
			t.Fatalf("bundle %s status = %q; want clean snapshot worktree", name, status)
		}
		if !branchExists(t, repos[name], "shepherd/k1") {
			t.Fatalf("repo %s lacks shepherd/k1", name)
		}
	}
	if got := readFile(t, filepath.Join(wt.Root, "api"), "schema.json"); got != "{\"v\":2}\n" {
		t.Fatalf("bundle api schema = %q; want uncommitted v2", got)
	}
	if got := readFile(t, filepath.Join(wt.Root, "api"), "wip.txt"); got != "uncommitted\n" {
		t.Fatalf("bundle api wip.txt = %q; want uncommitted file", got)
	}
	relPath := filepath.Join(wt.WorkDir, "web", "..", "api", "schema.json")
	if b, err := os.ReadFile(relPath); err != nil || string(b) != "{\"v\":2}\n" {
		t.Fatalf("read web/../api/schema.json = %q, %v; want bundle api schema", b, err)
	}
	writeFile(t, filepath.Join(wt.Root, "api"), "schema.json", "{\"v\":3}\n")
	if got := readFile(t, api, "schema.json"); got != "{\"v\":2}\n" {
		t.Fatalf("project api schema = %q after bundle edit; want unchanged v2", got)
	}
	if b, err := os.ReadFile(relPath); err != nil || string(b) != "{\"v\":3}\n" {
		t.Fatalf("read web/../api/schema.json after bundle edit = %q, %v; want v3", b, err)
	}

	for name, dir := range repos {
		want := before[name]
		got := state{
			head:   gitRun(t, dir, "rev-parse", "HEAD"),
			status: gitRun(t, dir, "status", "--porcelain=v1", "--untracked-files=all"),
			index:  gitRun(t, dir, "ls-files", "-s"),
			staged: gitRun(t, dir, "diff", "--cached", "--name-status"),
		}
		if got != want {
			t.Fatalf("project repo %s changed by bundle Ensure: before=%+v after=%+v", name, want, got)
		}
	}

	writeFile(t, filepath.Join(wt.Root, "web"), "local.txt", "keep\n")
	apiHead := gitRun(t, filepath.Join(wt.Root, "api"), "rev-parse", "HEAD")
	again, err := m.Ensure(ctx, Spec{Project: "bundleproj", ProjectDir: project, Key: "k1", StartPoint: "ignored"})
	if err != nil {
		t.Fatal(err)
	}
	if again.Created {
		t.Fatal("second bundle Ensure Created = true; want false")
	}
	assertPath(t, again.Root, bundleRoot)
	if got := readFile(t, filepath.Join(bundleRoot, "api"), "schema.json"); got != "{\"v\":3}\n" {
		t.Fatalf("reused api schema = %q; want local bundle edit preserved", got)
	}
	if got := readFile(t, filepath.Join(bundleRoot, "web"), "local.txt"); got != "keep\n" {
		t.Fatalf("reused web local.txt = %q; want keep", got)
	}
	if got := gitRun(t, filepath.Join(bundleRoot, "api"), "rev-parse", "HEAD"); got != apiHead {
		t.Fatalf("reused api HEAD = %q; want %q", got, apiHead)
	}

	mobile := newChildRepo(t, project, "mobile", true)
	writeFile(t, mobile, "new.txt", "from new repo\n")
	added, err := m.Ensure(ctx, Spec{Project: "bundleproj", ProjectDir: project, Key: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	if !added.Created {
		t.Fatal("Ensure after adding mobile Created = false; want true")
	}
	if got := readFile(t, filepath.Join(bundleRoot, "mobile"), "new.txt"); got != "from new repo\n" {
		t.Fatalf("mobile new.txt = %q; want snapshot content", got)
	}
	if got := readFile(t, filepath.Join(bundleRoot, "api"), "schema.json"); got != "{\"v\":3}\n" {
		t.Fatalf("api schema after adding mobile = %q; want local edit preserved", got)
	}
}

func TestBundleRecoversPartialAndRepoErrors(t *testing.T) {
	ctx := context.Background()
	project := t.TempDir()
	newChildRepo(t, project, "api", true)
	newChildRepo(t, project, "docs", true)
	web := newChildRepo(t, project, "web", true)

	userWt := filepath.Join(t.TempDir(), "user-wt")
	gitRun(t, web, "worktree", "add", "-q", "-b", "shepherd/part", userWt, "HEAD")

	root := filepath.Join(t.TempDir(), "worktrees")
	m := Manager{Root: root}
	_, err := m.Ensure(ctx, Spec{Project: "bundleproj", ProjectDir: project, Key: "part"})
	if !errors.Is(err, ErrBranchInUse) || !strings.Contains(err.Error(), "web") {
		t.Fatalf("partial Ensure error = %v; want ErrBranchInUse naming web", err)
	}
	bundleRoot := filepath.Join(root, "bundleproj", "part")
	if !pathIsDir(filepath.Join(bundleRoot, "api")) || !pathIsDir(filepath.Join(bundleRoot, "docs")) {
		t.Fatal("partial Ensure did not create api and docs")
	}
	if _, err := os.Stat(filepath.Join(bundleRoot, "web")); !os.IsNotExist(err) {
		t.Fatalf("web worktree exists after failure (err=%v); want absent", err)
	}
	if _, err := m.Find(ctx, project, "part"); !errors.Is(err, ErrWorktreeNotFound) {
		t.Fatalf("Find(partial) error = %v; want ErrWorktreeNotFound", err)
	}

	writeFile(t, filepath.Join(bundleRoot, "api"), "local.txt", "keep\n")
	gitRun(t, web, "worktree", "remove", userWt)
	completed, err := m.Ensure(ctx, Spec{Project: "bundleproj", ProjectDir: project, Key: "part"})
	if err != nil {
		t.Fatal(err)
	}
	if !completed.Created {
		t.Fatal("recovering Ensure Created = false; want true for the missing web worktree")
	}
	if !pathIsDir(filepath.Join(bundleRoot, "web")) {
		t.Fatal("recovering Ensure did not create web")
	}
	if got := readFile(t, filepath.Join(bundleRoot, "api"), "local.txt"); got != "keep\n" {
		t.Fatalf("api local.txt after recovery = %q; want keep", got)
	}
	if found, err := m.Find(ctx, project, "part"); err != nil || !samePath(found.Root, bundleRoot) {
		t.Fatalf("Find(complete) = %+v, %v; want bundle root", found, err)
	}
	if list, err := m.List(ctx, project); err != nil || len(list) != 1 {
		t.Fatalf("List(one bundle) = %+v, %v; want one item", list, err)
	}

	// An occupied path is reported with the repository name.
	occupied := filepath.Join(root, "bundleproj", "occ", "api")
	if err := os.MkdirAll(occupied, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = m.Ensure(ctx, Spec{Project: "bundleproj", ProjectDir: project, Key: "occ"})
	if !errors.Is(err, ErrPathOccupied) || !strings.Contains(err.Error(), "api") {
		t.Fatalf("occupied Ensure error = %v; want ErrPathOccupied naming api", err)
	}
	if err := os.RemoveAll(occupied); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Ensure(ctx, Spec{Project: "bundleproj", ProjectDir: project, Key: "occ"}); err != nil {
		t.Fatalf("Ensure after clearing occupied path err = %v", err)
	}
}

func TestBundleNoCommitGitFileAndKoreanNames(t *testing.T) {
	ctx := context.Background()
	project := t.TempDir()
	newChildRepo(t, project, "api", true)
	empty := newChildRepo(t, project, "empty", false)
	writeFile(t, empty, "hello.txt", "hello\n")
	newChildGitFileRepo(t, project, "gitfile")
	newChildRepo(t, project, "웹 앱", true)
	newChildRepo(t, project, ".hidden", true)

	root := filepath.Join(t.TempDir(), "worktrees")
	m := Manager{Root: root}
	wt, err := m.Ensure(ctx, Spec{Project: "bundleproj", ProjectDir: project, Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(wt.Root, "empty"), "hello.txt"); got != "hello\n" {
		t.Fatalf("empty repo hello.txt = %q; want hello", got)
	}
	if got := readFile(t, filepath.Join(wt.Root, "gitfile"), "README.md"); got != "gitfile\n" {
		t.Fatalf("gitfile README.md = %q; want gitfile", got)
	}
	if got := readFile(t, filepath.Join(wt.Root, "웹 앱"), "README.md"); got != "웹 앱\n" {
		t.Fatalf("korean repo README.md = %q; want 웹 앱", got)
	}
	if _, err := os.Stat(filepath.Join(wt.Root, ".hidden")); !os.IsNotExist(err) {
		t.Fatalf(".hidden bundle worktree exists (err=%v); want skipped", err)
	}
	list, err := m.List(ctx, project)
	if err != nil || len(list) != 1 {
		t.Fatalf("List = %+v, %v; want one bundle item", list, err)
	}
	dirty, err := m.Dirty(ctx, project, "k")
	if err != nil || dirty {
		t.Fatalf("Dirty = %v, %v; want false", dirty, err)
	}
	writeFile(t, filepath.Join(wt.Root, "웹 앱"), "untracked.txt", "u\n")
	dirty, err = m.Dirty(ctx, project, "k")
	if err != nil || !dirty {
		t.Fatalf("Dirty after korean repo untracked = %v, %v; want true", dirty, err)
	}
}

func TestBundleRemovedRepositoryAndLeftovers(t *testing.T) {
	ctx := context.Background()
	project := t.TempDir()
	newChildRepo(t, project, "api", true)
	docs := newChildRepo(t, project, "docs", true)
	newChildRepo(t, project, "web", true)

	root := filepath.Join(t.TempDir(), "worktrees")
	m := Manager{Root: root}
	wt, err := m.Ensure(ctx, Spec{Project: "bundleproj", ProjectDir: project, Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt.Root, "docs"), "README.md", "changed in bundle\n")

	if err := os.RemoveAll(docs); err != nil {
		t.Fatal(err)
	}
	layout, err := Classify(ctx, project)
	if err != nil || strings.Join(layout.Repositories, ",") != "api,web" {
		t.Fatalf("Classify after removing docs = %+v, %v; want api,web", layout, err)
	}
	again, err := m.Ensure(ctx, Spec{Project: "bundleproj", ProjectDir: project, Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	if again.Created {
		t.Fatal("Ensure after repository removal Created = true; want false")
	}
	if got := readFile(t, filepath.Join(wt.Root, "docs"), "README.md"); got != "changed in bundle\n" {
		t.Fatalf("bundle docs leftover = %q; want untouched", got)
	}
	writeFile(t, wt.Root, "shared.env", "KEY=1\n")
	list, err := m.List(ctx, project)
	if err != nil || len(list) != 1 {
		t.Fatalf("List after repo removal = %+v, %v; want one bundle", list, err)
	}

	if err := m.Remove(ctx, project, "k", RemoveOptions{DeleteBranch: true}); !errors.Is(err, ErrDirtyWorktree) {
		t.Fatalf("Remove with removed-repo leftover error = %v; want ErrDirtyWorktree", err)
	}
	for _, name := range []string{"api", "web", "docs"} {
		if !pathIsDir(filepath.Join(wt.Root, name)) {
			t.Fatalf("bundle %s removed without Force", name)
		}
	}
	if !branchExists(t, filepath.Join(project, "api"), "shepherd/k") ||
		!branchExists(t, filepath.Join(project, "web"), "shepherd/k") {
		t.Fatal("branch removed after refused Remove")
	}
	if _, err := os.Stat(wt.Root); err != nil {
		t.Fatalf("bundle folder removed after refused Remove: %v", err)
	}

	if err := m.Remove(ctx, project, "k", RemoveOptions{DeleteBranch: true, Force: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt.Root); !os.IsNotExist(err) {
		t.Fatalf("bundle folder exists after Force Remove (err=%v)", err)
	}
	for _, name := range []string{"api", "web"} {
		repo := filepath.Join(project, name)
		assertNoBundleTraces(t, repo, "k", wt.Root)
	}
}

func TestBundleListDirtyRemoveAndCleanup(t *testing.T) {
	ctx := context.Background()
	project := t.TempDir()
	api := newChildRepo(t, project, "api", true)
	web := newChildRepo(t, project, "web", true)
	docs := newChildRepo(t, project, "docs", true)
	repos := map[string]string{"api": api, "web": web, "docs": docs}

	root := filepath.Join(t.TempDir(), "worktrees")
	m := Manager{Root: root}
	wt1, err := m.Ensure(ctx, Spec{Project: "bundleproj", ProjectDir: project, Key: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	wt2, err := m.Ensure(ctx, Spec{Project: "bundleproj", ProjectDir: project, Key: "k2"})
	if err != nil {
		t.Fatal(err)
	}

	userWt := filepath.Join(t.TempDir(), "user-wt")
	gitRun(t, api, "worktree", "add", "-q", "-b", "user-branch", userWt, "HEAD")
	gitRun(t, api, "branch", "user-only", "HEAD")

	list, err := m.List(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("List = %+v; want two bundle items (one per key)", list)
	}
	for i, want := range []string{filepath.Join(root, "bundleproj", "k1"), filepath.Join(root, "bundleproj", "k2")} {
		assertPath(t, list[i].Root, want)
		assertPath(t, list[i].WorkDir, want)
		if list[i].Branch != "shepherd/"+filepath.Base(want) {
			t.Fatalf("List[%d].Branch = %q", i, list[i].Branch)
		}
	}
	projectRoot, err := m.ProjectRoot("bundleproj")
	if err != nil {
		t.Fatal(err)
	}
	assertPath(t, projectRoot, filepath.Join(root, "bundleproj"))
	branches, err := m.Branches(ctx, project)
	if err != nil || strings.Join(branches, ",") != "k1,k2" {
		t.Fatalf("Branches = %v, %v; want k1,k2", branches, err)
	}

	if dirty, err := m.Dirty(ctx, project, "k1"); err != nil || dirty {
		t.Fatalf("Dirty(k1) = %v, %v; want false", dirty, err)
	}
	writeFile(t, filepath.Join(wt1.Root, "web"), "README.md", "dirty\n")
	if dirty, err := m.Dirty(ctx, project, "k1"); err != nil || !dirty {
		t.Fatalf("Dirty(k1) after edit = %v, %v; want true", dirty, err)
	}
	if dirty, err := m.Dirty(ctx, project, "k2"); err != nil || dirty {
		t.Fatalf("Dirty(k2) = %v, %v; want false", dirty, err)
	}

	if err := m.Remove(ctx, project, "k1", RemoveOptions{DeleteBranch: true}); !errors.Is(err, ErrDirtyWorktree) {
		t.Fatalf("Remove(dirty bundle) error = %v; want ErrDirtyWorktree", err)
	}
	for _, name := range []string{"api", "web", "docs"} {
		if !pathIsDir(filepath.Join(wt1.Root, name)) {
			t.Fatalf("bundle k1 %s worktree removed without Force", name)
		}
		if !branchExists(t, repos[name], "shepherd/k1") {
			t.Fatalf("repo %s branch shepherd/k1 removed after refused Remove", name)
		}
		if !baselineExists(t, repos[name], "k1") {
			t.Fatalf("repo %s baseline k1 removed after refused Remove", name)
		}
	}

	// Force without DeleteBranch removes the worktrees and bundle folder but
	// keeps branches and baseline refs.
	if err := m.Remove(ctx, project, "k1", RemoveOptions{Force: true, DeleteBranch: false}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt1.Root); !os.IsNotExist(err) {
		t.Fatalf("bundle k1 folder exists after Force Remove (err=%v)", err)
	}
	for _, name := range []string{"api", "web", "docs"} {
		if !branchExists(t, repos[name], "shepherd/k1") || !baselineExists(t, repos[name], "k1") {
			t.Fatalf("repo %s branch or baseline removed when DeleteBranch=false", name)
		}
		if worktreePathPresent(t, repos[name], wt1.Root) {
			t.Fatalf("repo %s still lists removed k1 worktree", name)
		}
	}

	// ResetBranchToBaseline applies in every repository.
	apiWt := filepath.Join(wt2.Root, "api")
	writeFile(t, apiWt, "README.md", "committed in branch\n")
	gitRun(t, apiWt, "add", "README.md")
	gitRun(t, apiWt, "commit", "-q", "-m", "worktree commit")
	baselineSHAs := make(map[string]string)
	for name, repo := range repos {
		baselineSHAs[name] = gitRun(t, repo, "rev-parse", "refs/shepherd/worktrees/k2/base")
	}
	if gitRun(t, api, "rev-parse", "refs/heads/shepherd/k2") == baselineSHAs["api"] {
		t.Fatal("branch head equals baseline before ResetBranchToBaseline test")
	}
	if err := m.Remove(ctx, project, "k2", RemoveOptions{ResetBranchToBaseline: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt2.Root); !os.IsNotExist(err) {
		t.Fatalf("bundle k2 folder exists after Remove (err=%v)", err)
	}
	for name, repo := range repos {
		if !branchExists(t, repo, "shepherd/k2") {
			t.Fatalf("repo %s branch shepherd/k2 removed with ResetBranchToBaseline", name)
		}
		if got := gitRun(t, repo, "rev-parse", "refs/heads/shepherd/k2"); got != baselineSHAs[name] {
			t.Fatalf("repo %s branch head %q; want baseline %q", name, got, baselineSHAs[name])
		}
		if !baselineExists(t, repo, "k2") {
			t.Fatalf("repo %s baseline k2 removed with DeleteBranch=false", name)
		}
	}
	if _, err := m.Find(ctx, project, "k2"); !errors.Is(err, ErrWorktreeNotFound) {
		t.Fatalf("Find(k2) after Remove error = %v; want ErrWorktreeNotFound", err)
	}

	for _, key := range []string{"k1", "k2"} {
		if err := m.Remove(ctx, project, key, RemoveOptions{DeleteBranch: true, Force: true}); err != nil {
			t.Fatalf("Remove %s clean traces: %v", key, err)
		}
	}
	for name, repo := range repos {
		if out := gitRun(t, repo, "for-each-ref", "refs/shepherd"); out != "" {
			t.Fatalf("repo %s refs/shepherd after Remove = %q; want empty", name, out)
		}
		if out := gitRun(t, repo, "branch", "--list", "shepherd/*"); out != "" {
			t.Fatalf("repo %s shepherd branches after Remove = %q; want empty", name, out)
		}
		if name == "api" && gitRun(t, repo, "branch", "--list", "user-*") == "" {
			t.Fatalf("repo %s user branch missing after bundle removals", name)
		}
		for _, wt := range []string{filepath.Join(root, "bundleproj", "k1"), filepath.Join(root, "bundleproj", "k2")} {
			if worktreePathPresent(t, repo, wt) {
				t.Fatalf("repo %s still lists worktree %s after cleanup", name, wt)
			}
		}
	}
	if err := m.Remove(ctx, project, "missing", RemoveOptions{DeleteBranch: true}); err != nil {
		t.Fatalf("Remove(missing bundle) = %v; want nil", err)
	}
}

func baselineExists(t *testing.T, repo, key string) bool {
	t.Helper()
	return gitRun(t, repo, "for-each-ref", "refs/shepherd/worktrees/"+key+"/base") != ""
}

func worktreePathPresent(t *testing.T, repo, want string) bool {
	t.Helper()
	paths := worktreePathsFromPorcelain(gitRun(t, repo, "worktree", "list", "--porcelain"))
	for _, p := range paths {
		if samePath(p, want) || strings.HasPrefix(evalWithMissing(p), evalWithMissing(want)+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func assertNoBundleTraces(t *testing.T, repo, key, bundleRoot string) {
	t.Helper()
	if branchExists(t, repo, "shepherd/"+key) {
		t.Fatalf("repo %s branch shepherd/%s still exists", repo, key)
	}
	if baselineExists(t, repo, key) {
		t.Fatalf("repo %s baseline %s still exists", repo, key)
	}
	if worktreePathPresent(t, repo, bundleRoot) {
		t.Fatalf("repo %s still lists worktree under %s", repo, bundleRoot)
	}
	if out := gitRun(t, repo, "for-each-ref", "refs/shepherd"); out != "" {
		t.Fatalf("repo %s refs/shepherd = %q; want empty", repo, out)
	}
}

func TestScanRepositoriesSkipRules(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	newChildRepo(t, dir, "api", true)
	// Decoys that are repositories themselves: the scan must skip them by
	// name, so removing the skip rule from scanChildRepositories fails here.
	newChildRepo(t, dir, "node_modules", true)
	newChildRepo(t, dir, "proj.worktrees", true)
	newChildRepo(t, dir, ".hidden", true)
	if err := os.Mkdir(filepath.Join(dir, "plain"), 0o755); err != nil {
		t.Fatal(err)
	}

	if got := ScanRepositories(dir); strings.Join(got, ",") != "api" {
		t.Fatalf("ScanRepositories = %v; want [api]", got)
	}
	layout, err := Classify(ctx, dir)
	if err != nil || layout.Kind != ProjectRepositoryBundle || strings.Join(layout.Repositories, ",") != "api" {
		t.Fatalf("Classify = %+v, %v; want bundle [api]", layout, err)
	}
}

func TestScanRepositoriesWithUnsafeName(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	newChildRepo(t, dir, "api", true)
	newChildRepo(t, dir, "my~repo", true)

	// Classify rejects the whole folder because of the unsafe name, but the
	// git tab still lists the repositories that remain (shepherd#57).
	if got := ScanRepositories(dir); strings.Join(got, ",") != "api" {
		t.Fatalf("ScanRepositories = %v; want [api]", got)
	}
	layout, err := Classify(ctx, dir)
	if layout.Kind != ProjectNotRepository || err == nil || !strings.Contains(err.Error(), "my~repo") {
		t.Fatalf("Classify = %+v, %v; want not repository naming my~repo", layout, err)
	}
}
