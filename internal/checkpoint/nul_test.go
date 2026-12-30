package checkpoint

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// writeNulFile makes a real file, also when its name is nul: Windows needs the
// \\?\ prefix for that, which Git Bash and Node add on their own.
func writeNulFile(t *testing.T, dir, name, content string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		full = `\\?\` + full
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestNulFiles(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "f.txt", "one\n")
	commitAll(t, repo, "init")
	writeNulFile(t, repo, "nul", "")
	writeNulFile(t, repo, "nul.js", "export const labels = {}\n")
	writeNulFile(t, repo, "web/src/NUL", "export const labels = {}\n")
	writeNulFile(t, repo, "web/src/nul.log", "")
	writeFile(t, repo, "null", "x\n")
	writeFile(t, repo, "null.js", "x\n")
	writeFile(t, repo, "annul", "x\n")
	writeFile(t, repo, "nul2.js", "x\n")
	writeFile(t, repo, "docs/.gitignore", "nul\nnul.txt\n")
	writeNulFile(t, repo, "docs/nul", "")
	writeNulFile(t, repo, "docs/nul.txt", "")

	for _, c := range []struct {
		dir     string
		ignored bool
		want    []string
	}{
		{repo, false, []string{"nul", "nul.js", "web/src/NUL", "web/src/nul.log"}},
		{repo, true, []string{"docs/nul", "docs/nul.txt"}},
		{filepath.Join(repo, "web"), false, []string{"src/NUL", "src/nul.log"}},
	} {
		got, err := NulFiles(context.Background(), c.dir, c.ignored)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("NulFiles(%s, %v) = %q, want %q", c.dir, c.ignored, got, c.want)
		}
	}
}

// Git for Windows cannot add a file called nul. The snapshot must hold every
// other change; elsewhere nul is an ordinary file and stays in the snapshot.
func TestTakeWithNulFiles(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "f.txt", "one\n")
	commitAll(t, repo, "init")
	writeFile(t, repo, "f.txt", "two\n")
	writeFile(t, repo, "api/new.txt", "new\n")
	writeNulFile(t, repo, "nul", "")
	writeNulFile(t, repo, "nul.js", "export const labels = {}\n")
	writeNulFile(t, repo, "api/nul", "ls: cannot access 'missing'\n")
	writeNulFile(t, repo, "web/nul.log", "")
	writeFile(t, repo, "docs/.gitignore", "nul\nnul.txt\n")
	writeNulFile(t, repo, "docs/nul", "")
	writeNulFile(t, repo, "docs/nul.txt", "")

	snap, err := Take(context.Background(), repo, "", "with nul")
	if err != nil {
		t.Fatalf("Take: %v", err)
	}
	got := strings.Fields(gitRun(t, repo, "ls-tree", "-r", "--name-only", snap.Commit))
	want := []string{"api/new.txt", "api/nul", "docs/.gitignore", "f.txt", "nul", "nul.js", "web/nul.log"}
	if runtime.GOOS == "windows" {
		want = []string{"api/new.txt", "docs/.gitignore", "f.txt"}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("snapshot holds %q, want %q", got, want)
	}
	if body := gitRun(t, repo, "show", snap.Commit+":f.txt"); body != "two" {
		t.Errorf("snapshot f.txt = %q, want the changed content", body)
	}
}
