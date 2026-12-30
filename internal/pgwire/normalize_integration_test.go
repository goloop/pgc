//go:build integration

package pgwire

import (
	"strings"
	"testing"
)

// Compare every nontrivial decomposition, composition and Hangul syllable
// with the server. A separator prevents neighboring cases from interacting.
func TestIntegrationNormalization(t *testing.T) {
	c, _ := dialIntegration(t)
	var block strings.Builder
	n := 0
	check := func() {
		in := block.String()
		block.Reset()
		st, err := c.Describe("SELECT normalize($1::text, NFKC)")
		if err != nil {
			t.Fatal(err)
		}
		s, err := c.Bind(t.Context(), st, [][]byte{[]byte(in)})
		if err != nil {
			t.Fatal(err)
		}
		fields, err := s.Next()
		if err != nil {
			t.Fatal(err)
		}
		want := string(fields[0])
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if got := nfkc(in); got != want {
			a, b := []rune(got), []rune(want)
			i := 0
			for i < len(a) && i < len(b) && a[i] == b[i] {
				i++
			}
			t.Fatalf("difference in block ending at %d: %q vs %q", n, a[i:min(i+12, len(a))], b[i:min(i+12, len(b))])
		}
	}
	add := func(v string) {
		block.WriteString(v)
		block.WriteRune('|')
		n++
		if n%512 == 0 {
			check()
		}
	}
	for _, r := range decompositionKeys {
		add(string(r))
	}
	for _, p := range compositionPairs {
		add(string([]rune{p.first, p.second}))
	}
	for _, p := range combiningClasses {
		add(string([]rune{'a', 0x315, p.point, 0x300}))
	}
	for r := rune(syllableBase); r < syllableBase+syllables; r++ {
		add(string(r))
		add(string(decompose(nil, r)))
	}
	if block.Len() > 0 {
		check()
	}
	t.Logf("matched %d normalization cases", n)
}
