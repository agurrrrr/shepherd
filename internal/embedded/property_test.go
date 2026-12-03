package embedded

import (
	"math/rand"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

var propAlphabet = []string{"a", "b", " ", "\n", "한", "글", "—", "“", "-", "\"", "\xff", "\x00", "\x1b", "12→", "/", "..", "*", "?", `\`, ".", "…", "🙂", "sk-abcdefghijklmnopqrstuvwxyz"}

func propString(r *rand.Rand, max int) string {
	var b strings.Builder
	for n := r.Intn(max + 1); n > 0; n-- {
		b.WriteString(propAlphabet[r.Intn(len(propAlphabet))])
	}
	return b.String()
}

func TestPropertyTextHelpers(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	tr := &ToolRegistry{projectPath: "/proj/x"}
	for i := 0; i < 30000; i++ {
		s, p := propString(r, 14), propString(r, 3)

		// 116370f: control characters never survive, and cleaning is stable.
		clean := sanitizeToolResult(s)
		if sanitizeToolResult(clean) != clean || strings.ContainsAny(clean, "\x00\x1b") {
			t.Fatalf("sanitize %q -> %q", s, clean)
		}
		if red := redactSecrets(s); redactSecrets(red) != red {
			t.Fatalf("redact %q -> %q", s, red)
		}

		// Offsets must rise and stay inside the original text.
		norm, off := buildOffsetMap(s)
		if len(off) != len(norm)+1 || off[len(norm)] != len(s) {
			t.Fatalf("offset map shape for %q", s)
		}
		for j := 1; j < len(off); j++ {
			if off[j] < off[j-1] || off[j] > len(s) {
				t.Fatalf("offset map of %q: %v", s, off)
			}
		}
		if kind, ms := findNormalizedMatchPositions(s, p); kind == normMatches {
			for _, m := range ms {
				if normalizeConfusables(s[m.originalStart:m.originalStart+m.originalLen]) != normalizeConfusables(p) {
					t.Fatalf("match of %q in %q is not equivalent", p, s)
				}
			}
		}

		// ec7d6ca, 89d274c: a path never leaves the project.
		// safePath returns native separators, which are backslashes on Windows.
		if got, err := tr.safePath(s); err == nil {
			if slash := filepath.ToSlash(got); slash != "/proj/x" && !strings.HasPrefix(slash, "/proj/x/") {
				t.Fatalf("safePath(%q) = %q", s, got)
			}
		}
		if got := stripCopiedLinePrefixes(formatReadFilePage(strings.Split("x"+strings.ReplaceAll(s, "12→", ""), "\n"), 1)); got != "x"+strings.ReplaceAll(s, "12→", "") {
			t.Fatalf("line prefixes do not round-trip: %q", got)
		}
	}
}

// 001dd9c: valid text without NUL is never binary, whatever its length.
func TestPropertyIsBinaryAcceptsUTF8(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	for i := 0; i < 2000; i++ {
		s := strings.Repeat("a", r.Intn(5)) + strings.Repeat("한🙂é", 800+r.Intn(400))
		if !utf8.ValidString(s) || isBinary([]byte(s)) {
			t.Fatalf("text of %d bytes reported as binary", len(s))
		}
	}
}

// 15f38dc: the glob tool and the grep file filter share one pattern language.
func TestPropertyGlobAgreesWithGrepFilter(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	seg := []string{"a", "b", "src", "main.go", "xmain.go", "/"}
	for _, p := range []string{"*.go", "a*b", "**/*.go", "**/main.go", "src/**/main.go", "src/**", "**/?"} {
		re := compileGlobFilter(p)
		for i := 0; i < 5000; i++ {
			var f string
			for n := 1 + r.Intn(5); n > 0; n-- {
				f += seg[r.Intn(len(seg))]
			}
			if matchGlob(f, p) != re.MatchString(f) {
				t.Fatalf("%q vs %q: glob=%v grep=%v", f, p, matchGlob(f, p), re.MatchString(f))
			}
		}
	}
}

// 1964db3: a number parsed from any form is the number that was written.
func TestPropertyArgInt(t *testing.T) {
	get := func(v interface{}) (int, bool) { return argInt(map[string]interface{}{"k": v}, "k") }
	for _, s := range []interface{}{"NaN", "Inf", "-Inf", "1e30", 1e30, ""} {
		if v, ok := get(s); ok {
			t.Errorf("argInt(%v) = %d, want rejected", s, v)
		}
	}
	for n := -70000; n < 70000; n += 37 {
		if v, ok := get(float64(n)); !ok || v != n {
			t.Fatalf("argInt(%d) = %d %v", n, v, ok)
		}
	}
}

// 15964b2: adding text never lowers the estimate.
func TestPropertyTokenEstimateMonotonic(t *testing.T) {
	r := rand.New(rand.NewSource(4))
	for i := 0; i < 20000; i++ {
		a, b := propString(r, 8), propString(r, 8)
		whole := estimateTextTokens(a + b)
		if whole < estimateTextTokens(a) || whole > estimateTextTokens(a)+estimateTextTokens(b)+1 {
			t.Fatalf("estimate of %q + %q", a, b)
		}
	}
}
