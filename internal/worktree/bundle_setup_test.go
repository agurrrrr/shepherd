package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBundleRunSetupCopyLinkRunStateAndRemove(t *testing.T) {
	ctx := context.Background()
	project := t.TempDir()
	api := newChildRepo(t, project, "api", false)
	writeFile(t, api, ".gitignore", ".env\n")
	writeFile(t, api, "base.txt", "base\n")
	commitAll(t, api, "init")
	web := newChildRepo(t, project, "web", false)
	writeFile(t, web, ".gitignore", "node_modules/\n")
	writeFile(t, web, "index.txt", "web\n")
	commitAll(t, web, "init")

	writeFile(t, api, ".env", "API_SECRET=1\n")
	writeFile(t, project, "docker-compose.yml", "services: {}\n")
	writeFile(t, project, "config/nested/app.ini", "mode=1\n")
	writeFile(t, web, "node_modules/pkg/index.js", "module.exports=1\n")

	m := Manager{Root: filepath.Join(t.TempDir(), "worktrees")}
	wt, err := m.Ensure(ctx, Spec{Project: "bundleproj", ProjectDir: project, Key: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	steps := []SetupStep{
		{Kind: SetupCopy, Path: "api/.env"},
		{Kind: SetupCopy, Path: "docker-compose.yml"},
		{Kind: SetupCopy, Path: "config"},
		{Kind: SetupLink, Path: "web/node_modules"},
		{Kind: SetupRun, Command: `echo built > web/dist.txt && echo generated > generated.txt && printf '%s' "$SHEPHERD_TASK_ID" > task-id.txt`},
	}
	var out strings.Builder
	ran, err := RunSetup(ctx, SetupOptions{
		ProjectDir: project,
		WorkDir:    wt.WorkDir,
		Steps:      steps,
		TaskID:     42,
		Emit:       func(s string) { out.WriteString(s) },
	})
	if err != nil {
		t.Fatalf("RunSetup: %v\n%s", err, out.String())
	}
	if !ran {
		t.Fatal("RunSetup ran = false, want true")
	}
	if got := readFile(t, wt.Root, "api/.env"); got != "API_SECRET=1\n" {
		t.Errorf("bundle api/.env = %q", got)
	}
	if got := readFile(t, wt.Root, "docker-compose.yml"); got != "services: {}\n" {
		t.Errorf("bundle docker-compose.yml = %q", got)
	}
	if got := readFile(t, wt.Root, "config/nested/app.ini"); got != "mode=1\n" {
		t.Errorf("bundle config/nested/app.ini = %q", got)
	}
	link, err := os.Readlink(filepath.Join(wt.Root, "web/node_modules"))
	if err != nil {
		t.Fatalf("web/node_modules link: %v", err)
	}
	projectReal, _ := filepath.EvalSymlinks(project)
	if link != filepath.Join(projectReal, "web", "node_modules") {
		t.Errorf("web/node_modules link -> %q, want project node_modules", link)
	}
	if got := readFile(t, wt.Root, "web/dist.txt"); got != "built\n" {
		t.Errorf("bundle web/dist.txt = %q", got)
	}
	if got := readFile(t, wt.Root, "generated.txt"); got != "generated\n" {
		t.Errorf("bundle generated.txt = %q", got)
	}
	if got := readFile(t, wt.Root, "task-id.txt"); got != "42" {
		t.Errorf("bundle task-id.txt = %q, want 42", got)
	}
	text := out.String()
	for _, want := range []string{
		"worktree setup: [1/5] copy api/.env",
		"worktree setup: [2/5] copy docker-compose.yml",
		"worktree setup: [3/5] copy config",
		"worktree setup: [4/5] link web/node_modules",
		"worktree setup: [5/5] run ",
		"worktree setup complete (5 steps)",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("setup output missing %q:\n%s", want, text)
		}
	}
	statePath := bundleSetupStatePath(wt.Root)
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("bundle setup state missing at %s: %v", statePath, err)
	}
	if dirty, err := m.Dirty(ctx, project, "k1"); err != nil || dirty {
		t.Errorf("Dirty after setup = %v, %v; want false", dirty, err)
	}
	if unmerged, err := m.HasUnmergedChanges(ctx, project, "k1"); err != nil || unmerged {
		t.Errorf("HasUnmergedChanges after setup = %v, %v; want false", unmerged, err)
	}
	report, err := m.OutsideChanges(ctx, project, "k1")
	if err != nil || len(report.Files) != 0 || report.Truncated {
		t.Errorf("OutsideChanges after setup = %+v, %v; want empty", report, err)
	}

	out.Reset()
	ran, err = RunSetup(ctx, SetupOptions{
		ProjectDir: project, WorkDir: wt.WorkDir, Steps: steps,
		Emit: func(s string) { out.WriteString(s) },
	})
	if err != nil || ran || out.Len() != 0 {
		t.Fatalf("second RunSetup = ran %v err %v output %q; want skipped", ran, err, out.String())
	}

	changed := append([]SetupStep(nil), steps...)
	changed[len(changed)-1] = SetupStep{Kind: SetupRun, Command: "echo changed > changed.txt"}
	out.Reset()
	ran, err = RunSetup(ctx, SetupOptions{
		ProjectDir: project, WorkDir: wt.WorkDir, Steps: changed,
		Emit: func(s string) { out.WriteString(s) },
	})
	if err != nil || !ran {
		t.Fatalf("changed RunSetup = ran %v err %v\n%s", ran, err, out.String())
	}
	if got := readFile(t, wt.Root, "changed.txt"); got != "changed\n" {
		t.Errorf("changed.txt = %q", got)
	}

	out.Reset()
	ran, err = RunSetup(ctx, SetupOptions{
		ProjectDir: project, WorkDir: wt.WorkDir, Steps: changed, Force: true,
		Emit: func(s string) { out.WriteString(s) },
	})
	if err != nil || !ran {
		t.Fatalf("Force RunSetup = ran %v err %v", ran, err)
	}
	if !strings.Contains(out.String(), "[1/5] copy api/.env") {
		t.Errorf("Force RunSetup did not rerun step 1:\n%s", out.String())
	}

	if err := m.Remove(ctx, project, "k1", RemoveOptions{DeleteBranch: true}); err != nil {
		t.Fatalf("Remove after setup: %v", err)
	}
	if _, err := os.Stat(wt.Root); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("bundle folder exists after Remove (err %v)", err)
	}
	if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("bundle setup state exists after Remove (err %v)", err)
	}
}

func TestBundleRunSetupFailureRetryAndForce(t *testing.T) {
	ctx := context.Background()
	project := t.TempDir()
	newChildRepo(t, project, "api", true)
	writeFile(t, project, "source.txt", "fresh\n")

	m := Manager{Root: filepath.Join(t.TempDir(), "worktrees")}
	wt, err := m.Ensure(ctx, Spec{Project: "bundleproj", ProjectDir: project, Key: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	steps := []SetupStep{
		{Kind: SetupCopy, Path: "source.txt"},
		{Kind: SetupRun, Command: "echo partial > partial.txt; exit 7"},
	}
	var out strings.Builder
	ran, err := RunSetup(ctx, SetupOptions{
		ProjectDir: project, WorkDir: wt.WorkDir, Steps: steps,
		Emit: func(s string) { out.WriteString(s) },
	})
	if err == nil || !strings.Contains(err.Error(), "step 2/2 (run)") || !strings.Contains(err.Error(), "exit status 7") {
		t.Fatalf("RunSetup error = %v, want step 2 exit status 7", err)
	}
	if !ran {
		t.Errorf("RunSetup ran = false, want true")
	}
	if got := readFile(t, wt.WorkDir, "source.txt"); got != "fresh\n" {
		t.Errorf("first step output = %q", got)
	}
	if got := readFile(t, wt.WorkDir, "partial.txt"); got != "partial\n" {
		t.Errorf("partial.txt = %q", got)
	}
	st, err := loadBundleSetupState(wt.WorkDir)
	if err != nil {
		t.Fatalf("load bundle setup state: %v", err)
	}
	if st.Done {
		t.Errorf("bundle setup state Done = true after failure, want false")
	}
	if !containsPath(st.Paths, "source.txt") || !containsPath(st.Paths, "partial.txt") {
		t.Errorf("bundle setup state Paths = %v, want source.txt and partial.txt", st.Paths)
	}

	steps[1] = SetupStep{Kind: SetupRun, Command: "echo fixed > fixed.txt"}
	out.Reset()
	if _, err := RunSetup(ctx, SetupOptions{
		ProjectDir: project, WorkDir: wt.WorkDir, Steps: steps,
		Emit: func(s string) { out.WriteString(s) },
	}); err != nil {
		t.Fatalf("retry RunSetup: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "[1/2] copy source.txt") {
		t.Errorf("retry did not rerun step 1:\n%s", out.String())
	}
	if got := readFile(t, wt.WorkDir, "fixed.txt"); got != "fixed\n" {
		t.Errorf("fixed.txt = %q", got)
	}

	out.Reset()
	ran, err = RunSetup(ctx, SetupOptions{
		ProjectDir: project, WorkDir: wt.WorkDir, Steps: steps, Force: true,
		Emit: func(s string) { out.WriteString(s) },
	})
	if err != nil || !ran {
		t.Fatalf("Force RunSetup = ran %v err %v", ran, err)
	}
	if !strings.Contains(out.String(), "[1/2] copy source.txt") {
		t.Errorf("Force did not rerun step 1:\n%s", out.String())
	}
}

func TestBundleSetupExcludesFromRepoSnapshotsDirtyAndMerge(t *testing.T) {
	ctx := context.Background()
	project := t.TempDir()
	api := newChildRepo(t, project, "api", true)
	web := newChildRepo(t, project, "web", true)

	m := Manager{Root: filepath.Join(t.TempDir(), "worktrees")}
	wt, err := m.Ensure(ctx, Spec{Project: "bundleproj", ProjectDir: project, Key: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, api, ".env", "SECRET=1\n")
	writeFile(t, project, "docker-compose.yml", "services: {}\n")
	steps := []SetupStep{
		{Kind: SetupCopy, Path: "api/.env"},
		{Kind: SetupCopy, Path: "docker-compose.yml"},
		{Kind: SetupRun, Command: "echo built > web/dist.txt"},
	}
	if _, err := RunSetup(ctx, SetupOptions{ProjectDir: project, WorkDir: wt.WorkDir, Steps: steps}); err != nil {
		t.Fatalf("RunSetup: %v", err)
	}
	if got := readFile(t, wt.Root, "api/.env"); got != "SECRET=1\n" {
		t.Errorf("bundle api/.env = %q", got)
	}
	apiExcludes := bundleRepoExcludes(ctx, bundleRepo{Name: "api"}, filepath.Join(wt.Root, "api"))
	if !containsPath(apiExcludes, ".env") {
		t.Errorf("api excludes = %v, want .env", apiExcludes)
	}
	if containsPath(apiExcludes, "README.md") {
		t.Errorf("api excludes = %v, must not exclude baseline README.md", apiExcludes)
	}
	webExcludes := bundleRepoExcludes(ctx, bundleRepo{Name: "web"}, filepath.Join(wt.Root, "web"))
	if !containsPath(webExcludes, "dist.txt") {
		t.Errorf("web excludes = %v, want dist.txt", webExcludes)
	}
	if dirty, err := m.Dirty(ctx, project, "k1"); err != nil || dirty {
		t.Errorf("Dirty after setup = %v, %v; want false", dirty, err)
	}
	if unmerged, err := m.HasUnmergedChanges(ctx, project, "k1"); err != nil || unmerged {
		t.Errorf("HasUnmergedChanges after setup = %v, %v; want false", unmerged, err)
	}

	if err := os.Remove(filepath.Join(api, ".env")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(project, "docker-compose.yml")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt.Root, "api"), "README.md", "agent edit\n")
	res, err := m.Merge(ctx, MergeSpec{ProjectDir: project, Key: "k1"})
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if res.State != Merged {
		t.Fatalf("Merge state = %s, want merged", res.State)
	}
	for _, f := range res.Files {
		if f.Path == "api/.env" || f.Path == "web/dist.txt" || f.Path == "docker-compose.yml" {
			t.Errorf("setup output %q was merged", f.Path)
		}
	}
	if got := readFile(t, api, "README.md"); got != "agent edit\n" {
		t.Errorf("project api/README.md = %q, want merged edit", got)
	}
	if _, err := os.Stat(filepath.Join(api, ".env")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("project api/.env exists after Merge (err %v), want absent", err)
	}
	if _, err := os.Stat(filepath.Join(web, "dist.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("project web/dist.txt exists after Merge (err %v), want absent", err)
	}
	if _, err := os.Stat(filepath.Join(project, "docker-compose.yml")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("project docker-compose.yml exists after Merge (err %v), want absent", err)
	}
}

func TestBundleSetupSkipsBaselineCopyAndLink(t *testing.T) {
	ctx := context.Background()
	project := t.TempDir()
	newChildRepo(t, project, "api", true)
	newChildRepo(t, project, "web", true)
	m := Manager{Root: filepath.Join(t.TempDir(), "worktrees")}
	wt, err := m.Ensure(ctx, Spec{Project: "bundleproj", ProjectDir: project, Key: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if _, err := RunSetup(ctx, SetupOptions{
		ProjectDir: project,
		WorkDir:    wt.WorkDir,
		Steps: []SetupStep{
			{Kind: SetupCopy, Path: "api/README.md"},
			{Kind: SetupLink, Path: "web/README.md"},
		},
		Emit: func(s string) { out.WriteString(s) },
	}); err != nil {
		t.Fatalf("RunSetup: %v\n%s", err, out.String())
	}
	wantSkip := "skipped (already in the worktree from the project folder snapshot)"
	for _, p := range []string{"api/README.md", "web/README.md"} {
		if !strings.Contains(out.String(), p) || !strings.Contains(out.String(), wantSkip) {
			t.Errorf("setup output missing skip for %s:\n%s", p, out.String())
		}
	}
	if paths := bundleRepoExcludes(ctx, bundleRepo{Name: "api"}, filepath.Join(wt.Root, "api")); containsPath(paths, "README.md") {
		t.Errorf("api excludes = %v, must not exclude baseline README.md", paths)
	}
	if paths := bundleRepoExcludes(ctx, bundleRepo{Name: "web"}, filepath.Join(wt.Root, "web")); containsPath(paths, "README.md") {
		t.Errorf("web excludes = %v, must not exclude baseline README.md", paths)
	}
	writeFile(t, filepath.Join(wt.Root, "api"), "README.md", "agent edit\n")
	res, err := m.Merge(ctx, MergeSpec{ProjectDir: project, Key: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	if res.State != Merged {
		t.Fatalf("Merge state = %s, want merged", res.State)
	}
	if got := readFile(t, filepath.Join(project, "api"), "README.md"); got != "agent edit\n" {
		t.Errorf("project api/README.md = %q, want merged edit", got)
	}
}

func TestBundleRunSetupRejectsTrackedFileChange(t *testing.T) {
	ctx := context.Background()
	project := t.TempDir()
	api := newChildRepo(t, project, "api", false)
	writeFile(t, api, "lock.txt", "v1\n")
	writeFile(t, api, "base.txt", "base\n")
	commitAll(t, api, "init")
	m := Manager{Root: filepath.Join(t.TempDir(), "worktrees")}
	wt, err := m.Ensure(ctx, Spec{Project: "bundleproj", ProjectDir: project, Key: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	ran, err := RunSetup(ctx, SetupOptions{
		ProjectDir: project,
		WorkDir:    wt.WorkDir,
		Steps:      []SetupStep{{Kind: SetupRun, Command: "echo v2 > api/lock.txt"}},
		Emit:       func(s string) { out.WriteString(s) },
	})
	if err == nil || !strings.Contains(err.Error(), "tracked") || !strings.Contains(err.Error(), "api/lock.txt") {
		t.Fatalf("RunSetup error = %v (ran=%v), want tracked api/lock.txt rejected\n%s", err, ran, out.String())
	}
	if !ran {
		t.Errorf("RunSetup ran = false, want true")
	}
	st, err := loadBundleSetupState(wt.WorkDir)
	if err != nil {
		t.Fatal(err)
	}
	if st.Done {
		t.Errorf("bundle setup state Done = true after tracked change, want false")
	}
	if paths := bundleRepoExcludes(ctx, bundleRepo{Name: "api"}, filepath.Join(wt.Root, "api")); containsPath(paths, "lock.txt") {
		t.Errorf("api excludes = %v, must not exclude tracked lock.txt", paths)
	}
	if got := readFile(t, filepath.Join(wt.Root, "api"), "lock.txt"); got != "v2\n" {
		t.Errorf("worktree api/lock.txt = %q, want run output v2", got)
	}
	writeFile(t, filepath.Join(wt.Root, "api"), "lock.txt", "agent edit\n")
	res, err := m.Merge(ctx, MergeSpec{ProjectDir: project, Key: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	if res.State != Merged {
		t.Fatalf("Merge state = %s, want merged", res.State)
	}
	if got := readFile(t, api, "lock.txt"); got != "agent edit\n" {
		t.Errorf("project api/lock.txt = %q, want agent edit merged", got)
	}
}

func TestBundleOutsideChangesReport(t *testing.T) {
	ctx := context.Background()
	project := t.TempDir()
	newChildRepo(t, project, "api", true)
	web := newChildRepo(t, project, "web", false)
	writeFile(t, web, ".gitignore", "node_modules/\n")
	writeFile(t, web, "README.md", "web\n")
	commitAll(t, web, "init")
	writeFile(t, project, "vendor/pkg/index.js", "module.exports=1\n")
	writeFile(t, project, "docker-compose.yml", "services: {}\n")
	writeFile(t, project, "config/app.ini", "mode=1\n")
	writeFile(t, project, "config/keep.ini", "keep=1\n")

	m := Manager{Root: filepath.Join(t.TempDir(), "worktrees")}
	wt, err := m.Ensure(ctx, Spec{Project: "bundleproj", ProjectDir: project, Key: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	steps := []SetupStep{
		{Kind: SetupCopy, Path: "docker-compose.yml"},
		{Kind: SetupCopy, Path: "config"},
		{Kind: SetupLink, Path: "vendor"},
		{Kind: SetupRun, Command: "echo gen > generated.txt && echo built > web/dist.txt"},
	}
	if _, err := RunSetup(ctx, SetupOptions{ProjectDir: project, WorkDir: wt.WorkDir, Steps: steps}); err != nil {
		t.Fatalf("RunSetup: %v", err)
	}
	report, err := m.OutsideChanges(ctx, project, "k1")
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Files) != 0 || report.Truncated {
		t.Fatalf("OutsideChanges after setup = %+v, want empty", report)
	}

	writeFile(t, wt.Root, "notes/new.txt", "new\n")
	writeFile(t, wt.Root, "docker-compose.yml", "services:\n  api: {}\n")
	writeFile(t, wt.Root, "config/app.ini", "mode=2\n")
	writeFile(t, wt.Root, "config/added.ini", "added=1\n")
	writeFile(t, wt.Root, "generated.txt", "changed artifact\n")
	writeFile(t, filepath.Join(wt.Root, "vendor"), "through-link.txt", "linked\n")

	report, err = m.OutsideChanges(ctx, project, "k1")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"config/added.ini",
		"config/app.ini",
		"docker-compose.yml",
		"notes/new.txt",
	}
	if strings.Join(report.Files, ",") != strings.Join(want, ",") {
		t.Errorf("OutsideChanges.Files = %v, want %v", report.Files, want)
	}
	if report.Truncated {
		t.Errorf("OutsideChanges.Truncated = true, want false")
	}
	if dirty, err := m.Dirty(ctx, project, "k1"); err != nil || dirty {
		t.Errorf("Dirty with outside changes = %v, %v; want false", dirty, err)
	}
	if unmerged, err := m.HasUnmergedChanges(ctx, project, "k1"); err != nil || unmerged {
		t.Errorf("HasUnmergedChanges with outside changes = %v, %v; want false", unmerged, err)
	}
	writeFile(t, wt.Root, "api/agent.txt", "agent\n")
	report, err = m.OutsideChanges(ctx, project, "k1")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(report.Files, ",") != strings.Join(want, ",") {
		t.Errorf("OutsideChanges.Files with inside-repo change = %v, want %v", report.Files, want)
	}

	if err := m.Remove(ctx, project, "k1", RemoveOptions{DeleteBranch: true}); !errors.Is(err, ErrDirtyWorktree) {
		t.Fatalf("Remove with outside changes error = %v; want ErrDirtyWorktree", err)
	}
	statePath := bundleSetupStatePath(wt.Root)
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("state missing after refused Remove: %v", err)
	}
	if err := m.Remove(ctx, project, "k1", RemoveOptions{DeleteBranch: true, Force: true}); err != nil {
		t.Fatalf("Force Remove: %v", err)
	}
	if _, err := os.Stat(wt.Root); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("bundle folder exists after Force Remove (err %v)", err)
	}
	if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("state exists after Force Remove (err %v)", err)
	}
}

func TestBundleOutsideChangesTruncated(t *testing.T) {
	ctx := context.Background()
	project := t.TempDir()
	newChildRepo(t, project, "api", true)
	m := Manager{Root: filepath.Join(t.TempDir(), "worktrees")}
	wt, err := m.Ensure(ctx, Spec{Project: "bundleproj", ProjectDir: project, Key: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= maxBundleOutsideScanEntries; i++ {
		name := fmt.Sprintf("f-%05d.txt", i)
		if err := os.WriteFile(filepath.Join(wt.Root, name), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	report, err := m.OutsideChanges(ctx, project, "k1")
	if err != nil {
		t.Fatal(err)
	}
	if !report.Truncated {
		t.Fatalf("OutsideChanges.Truncated = false, want true (files %d)", len(report.Files))
	}
	if len(report.Files) > maxBundleOutsideScanEntries {
		t.Errorf("OutsideChanges returned %d files, want at most %d", len(report.Files), maxBundleOutsideScanEntries)
	}
}

func TestValidateSetupStepsBundlePaths(t *testing.T) {
	dir := t.TempDir()
	newChildRepo(t, dir, "api", true)
	newChildRepo(t, dir, "web", true)
	if err := ValidateSetupSteps([]SetupStep{
		{Kind: SetupCopy, Path: "api/.env"},
		{Kind: SetupCopy, Path: "docker-compose.yml"},
		{Kind: SetupCopy, Path: "config/nested"},
		{Kind: SetupLink, Path: "web/node_modules"},
		{Kind: SetupRun, Command: "true", TimeoutSeconds: 10},
	}, dir); err != nil {
		t.Fatalf("valid bundle steps rejected: %v", err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "escape")); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		step SetupStep
		want string
	}{
		{"parent escape", SetupStep{Kind: SetupCopy, Path: "../outside"}, ".."},
		{"symlink escape", SetupStep{Kind: SetupCopy, Path: "escape/secret"}, "escapes the project folder"},
		{"absolute", SetupStep{Kind: SetupLink, Path: "/etc/passwd"}, "relative"},
		{"git path", SetupStep{Kind: SetupCopy, Path: "api/.git/config"}, ".git"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateSetupSteps([]SetupStep{tc.step}, dir)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ValidateSetupSteps = %v, want error containing %q", err, tc.want)
			}
		})
	}
}
