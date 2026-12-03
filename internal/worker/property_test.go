package worker

import (
	"math/rand"
	"strings"
	"testing"
	"unicode/utf8"
)

func randomPieces(r *rand.Rand, alphabet []string, max int) string {
	var b strings.Builder
	for n := r.Intn(max + 1); n > 0; n-- {
		b.WriteString(alphabet[r.Intn(len(alphabet))])
	}
	return b.String()
}

// The same bytes must give the same lines however they are chunked (#7209).
func TestPropertyLineCoalescerChunkingIndependent(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for i := 0; i < 20000; i++ {
		in := randomPieces(r, []string{"a", "한", "\n", "\n\n", "💭 ", "\r\n", " "}, 20)
		var got []string
		c := NewLineCoalescer(func(s string) { got = append(got, s) })
		for rest := in; rest != ""; {
			n := 1 + r.Intn(len(rest))
			c.Append(rest[:n])
			rest = rest[n:]
		}
		c.Flush()
		var want []string
		for _, l := range strings.SplitAfter(in, "\n") {
			if l != "" {
				want = append(want, l)
			}
		}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("in=%q got=%q want=%q", in, got, want)
		}
	}
}

// Size cap, marker and tail must hold after any sequence of writes (#6914).
func TestPropertyCappedBuffer(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	for i := 0; i < 5000; i++ {
		max := 60 + r.Intn(200)
		b := NewCappedBuffer(max)
		var all strings.Builder
		for n := r.Intn(30); n > 0; n-- {
			s := randomPieces(r, []string{"a", "한글", "🙂", "\n"}, 12)
			all.WriteString(s)
			b.WriteString(s)
		}
		got := b.String()
		if len(got) > max || b.Len() > max || !utf8.ValidString(got) {
			t.Fatalf("max=%d len=%d valid=%v", max, len(got), utf8.ValidString(got))
		}
		if all.Len() <= max {
			if got != all.String() {
				t.Fatalf("changed output below the cap: %q", got)
			}
			continue
		}
		tail, ok := strings.CutPrefix(got, string(truncationMarker))
		if !ok || !strings.HasSuffix(all.String(), tail) {
			t.Fatalf("max=%d got=%q is not marker+tail", max, got)
		}
	}
}

func BenchmarkLineCoalescerBigChunk(b *testing.B) {
	in := strings.Repeat("some output line here\n", 10000)
	for i := 0; i < b.N; i++ {
		NewLineCoalescer(func(string) {}).Append(in)
	}
}
