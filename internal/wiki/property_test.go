package wiki

import (
	"math/rand"
	"regexp"
	"strings"
	"testing"
)

// Replacing a section twice equals replacing it once, and code fences stay
// balanced: a "# comment" inside a fence is not a heading (382fb4e).
func TestPropertyReplaceSection(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	parts := []string{"# A\n", "## B\n", "### C\n", "text\n", "\n", "```sh\n# B\n```\n", "~~~\n## B\n~~~\n"}
	for i := 0; i < 50000; i++ {
		var c string
		for n := r.Intn(10); n > 0; n-- {
			c += parts[r.Intn(len(parts))]
		}
		out, err := replaceSection(c, "B", "new")
		if err != nil {
			continue
		}
		again, err := replaceSection(out, "B", "new")
		if err != nil || again != out {
			t.Fatalf("not idempotent: %q -> %q -> %q (%v)", c, out, again, err)
		}
		if strings.Count(out, "```")%2 != 0 || strings.Count(out, "~~~")%2 != 0 {
			t.Fatalf("broke a code fence: %q -> %q", c, out)
		}
	}
}

// findAndReplace must agree with the standard library on the first match.
func TestPropertyFindAndReplaceFirstMatch(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	pats := []string{`\Bab`, `\bab`, `(a)(b)`, `b$`, `^a`, `a\nb`, `(?m)^b`, `a+`}
	for i := 0; i < 20000; i++ {
		var c string
		for n := r.Intn(8); n > 0; n-- {
			c += []string{"a", "b", " ", "\n"}[r.Intn(4)]
		}
		for _, p := range pats {
			re := regexp.MustCompile(p)
			loc := re.FindStringIndex(c)
			got, err := findAndReplace(c, p, "Z")
			if loc == nil {
				if err == nil {
					t.Fatalf("%q on %q: want an error", p, c)
				}
				continue
			}
			if want := c[:loc[0]] + "Z" + c[loc[1]:]; got != want {
				t.Fatalf("%q on %q: got %q want %q", p, c, got, want)
			}
		}
	}
}
