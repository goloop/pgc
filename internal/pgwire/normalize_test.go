package pgwire

import (
	"strings"
	"testing"
)

func TestPasswordNormalization(t *testing.T) {
	for in, want := range map[string]string{
		"ＡＢe\u0301":          "ABé",
		"o\ufb03ce":          "office",
		"ⅠⅨ":                 "IIX",
		"\u212b":             "Å",
		"A\u0315\u0300":      "À\u0315",
		"A\u0305\u0301":      "A\u0305\u0301",
		"\u1100\u1161\u11a8": "각",
		"\uac00\u11a8":       "각",
		"אַ\u00adב":          "אַב",
		"X\u00adא":           "X\u00adא",
		"1\u00adא":           "1\u00adא",
		"ا\u00ad1":           "ا\u00ad1",
		"😀\u00ad":            "😀\u00ad",
	} {
		if got := saslPrep(in); got != want {
			t.Errorf("prepare %q = %q, want %q", in, got, want)
		}
	}
}

func TestNormalizationTables(t *testing.T) {
	if len(decompositionKeys)+1 != len(decompositionOffsets) || int(decompositionOffsets[len(decompositionKeys)]) != len(decompositionRunes) {
		t.Fatal("inconsistent decomposition data")
	}
	for i, r := range decompositionKeys {
		if i > 0 && decompositionKeys[i-1] >= r || decompositionOffsets[i] >= decompositionOffsets[i+1] {
			t.Fatal("invalid decomposition index", i)
		}
	}
	for _, p := range compositionPairs {
		if compose(p.first, p.second) != p.result {
			t.Fatal("invalid composition", p)
		}
	}
	for _, p := range combiningClasses {
		if combiningClass(p.point) != p.class || p.class == 0 {
			t.Fatal("invalid combining class", p)
		}
	}
	for _, table := range [][]runeRange{unassigned[:], leftToRight[:], rightToLeft[:], prohibited, mappedToNothing, nonASCIISpace} {
		for i, r := range table {
			if r.lo > r.hi || (i > 0 && table[i-1].hi >= r.lo) {
				t.Fatal("invalid range", i, r)
			}
		}
	}
	for _, r := range decompositionKeys {
		out := nfkc(string(r))
		if out == "" || strings.ContainsRune(out, 0) || nfkc(out) != out {
			t.Fatalf("not idempotent for U+%04X", r)
		}
	}
}
