package embedded

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRewriteNulRedirects(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"stderr", `ls missing 2>nul`, `ls missing 2>/dev/null`},
		{"stdout and stderr", `where node >nul 2>&1 && echo ok`, `where node >/dev/null 2>&1 && echo ok`},
		{"both dropped", `npm ci > NUL 2> NUL`, `npm ci > /dev/null 2> /dev/null`},
		{"append, clobber, both streams", `a >>nul; b >|nul; c &>nul; d >&nul`, `a >>/dev/null; b >|/dev/null; c &>/dev/null; d >&/dev/null`},
		{"stdin", `chcp.com 65001 <nul >nul`, `chcp.com 65001 </dev/null >/dev/null`},
		{"quoted target", `a >"nul" 2>'NUL'`, `a >/dev/null 2>/dev/null`},
		{"every command of a chain", `cd api && (npx tsc >nul); git status 2>nul | head`, `cd api && (npx tsc >/dev/null); git status 2>/dev/null | head`},
		{"command substitution", `v=$(git describe 2>nul)`, `v=$(git describe 2>/dev/null)`},
		{"substitution in double quotes", `echo "v: $(git describe 2>nul) >nul"`, `echo "v: $(git describe 2>/dev/null) >nul"`},
		{"quotes nested in a substitution", `echo "$(ls "a b" 2>nul)" >nul`, `echo "$(ls "a b" 2>/dev/null)" >/dev/null`},
		{"backticks", "echo \"`git describe 2>nul`\"", "echo \"`git describe 2>/dev/null`\""},
		{"case pattern", "case $x in a) ls 2>nul;; esac", "case $x in a) ls 2>/dev/null;; esac"},
		{"after an escaped quote", `echo \" 2>nul`, `echo \" 2>/dev/null`},
		{"after an apostrophe in a comment", "# don't stop\nls 2>nul", "# don't stop\nls 2>/dev/null"},
		{"after a string with an escaped quote", `echo $'it\'s' 2>nul`, `echo $'it\'s' 2>/dev/null`},
		{"after an arithmetic shift", "x=$((1 << n))\nls 2>nul", "x=$((1 << n))\nls 2>/dev/null"},
		{"non-ASCII text", `echo "확인" 2>nul`, `echo "확인" 2>/dev/null`},
		{"extension", `a >nul.txt; b >"NUL.log"; c 2>nul.js`, `a >/dev/null; b >/dev/null; c 2>/dev/null`},

		{"command for cmd.exe", `cmd //c "dir >nul"`, `cmd //c "dir >nul"`},
		{"single quotes", `echo 'use >nul'`, `echo 'use >nul'`},
		{"comment", `ls # not >nul`, `ls # not >nul`},
		{"escaped operator", `echo \>nul`, `echo \>nul`},
		{"other file names", `b >nul2; c >null; d >null.js; e >dir/nul`, `b >nul2; c >null; d >null.js; e >dir/nul`},
		{"plain argument", `grep nul file.txt`, `grep nul file.txt`},
		{"here-string", `cat <<<nul`, `cat <<<nul`},
		{"already correct", `ls 2>/dev/null`, `ls 2>/dev/null`},
		{
			"batch file in a here-document",
			"cat > run.bat <<'EOF' 2>nul\n@echo off\nwhere node >nul 2>nul\nEOF\nls 2>nul",
			"cat > run.bat <<'EOF' 2>/dev/null\n@echo off\nwhere node >nul 2>nul\nEOF\nls 2>/dev/null",
		},
		{
			"two here-documents, one with tabs",
			"cat <<-ONE - <<TWO >nul\n\ta >nul\n\tONE\nb >nul\nTWO\nls >nul",
			"cat <<-ONE - <<TWO >/dev/null\n\ta >nul\n\tONE\nb >nul\nTWO\nls >/dev/null",
		},
	}
	for _, c := range cases {
		if got := rewriteNulRedirects(c.in); got != c.want {
			t.Errorf("%s:\n in   %q\n got  %q\n want %q", c.name, c.in, got, c.want)
		}
	}
}

// Broken shell code must come back unchanged in length and not panic; the
// shell reports the syntax error.
func TestRewriteNulRedirectsUnterminated(t *testing.T) {
	for _, in := range []string{
		`echo "nul`, `echo 'nul`, `echo $'nul\`, `echo nul\`, `nul >`, `nul <<`, "cat <<EOF\nnul", `nul $(`, "nul `",
	} {
		if got := rewriteNulRedirects(in); got != in {
			t.Errorf("rewriteNulRedirects(%q) = %q, want it unchanged", in, got)
		}
	}
}

// The shell tool and the worktree setup steps both build their command here.
// On a Windows host the cmd.exe redirection must not leave a file called nul.
func TestShellCommandLeavesNoNulFile(t *testing.T) {
	resetShellCache()
	orig := hostIsWindows
	hostIsWindows = true
	t.Cleanup(func() {
		hostIsWindows = orig
		resetShellCache()
	})

	dir := t.TempDir()
	tr := &ToolRegistry{projectPath: dir}
	out, err := tr.execBash(t.Context(), map[string]interface{}{
		"command": "ls missing 2>nul; echo hidden >nul; printf '@dir >nul' > run.bat; echo done",
	})
	if err != nil {
		t.Fatalf("execBash: %v", err)
	}
	if out != "done\n" {
		t.Errorf("output = %q, want only the visible line", out)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "run.bat" {
		t.Errorf("folder holds %v, want only run.bat", entries)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "run.bat")); string(b) != "@dir >nul" {
		t.Errorf("run.bat = %q, want the cmd.exe name kept", b)
	}
}
