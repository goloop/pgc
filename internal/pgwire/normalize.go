package pgwire

import (
	"slices"
	"sort"
)

// NFKC first applies full compatibility decomposition, then orders marks
// within each combining sequence and performs canonical recomposition.
// The composition table omits the exclusions defined in Unicode UAX #15.
func nfkc(text string) string {
	expanded := make([]rune, 0, len(text))
	for _, r := range text {
		expanded = decompose(expanded, r)
	}
	for start := 0; start < len(expanded); {
		if combiningClass(expanded[start]) == 0 {
			start++
			continue
		}
		end := start + 1
		for end < len(expanded) && combiningClass(expanded[end]) != 0 {
			end++
		}
		slices.SortStableFunc(expanded[start:end], func(a, b rune) int {
			return int(combiningClass(a)) - int(combiningClass(b))
		})
		start = end
	}

	out := expanded[:0]
	starter, previous := -1, uint8(0)
	for _, r := range expanded {
		class := combiningClass(r)
		// A preceding uncombined mark of equal or higher class blocks
		// composition. Consecutive starters may combine, as in Hangul.
		if starter >= 0 && (previous == 0 || previous < class) {
			if joined := compose(out[starter], r); joined != 0 {
				out[starter] = joined
				continue
			}
		}
		if class == 0 {
			starter = len(out)
		}
		previous = class
		out = append(out, r)
	}
	return string(out)
}

type combiningEntry struct {
	point rune
	class uint8
}

type composition struct {
	first, second, result rune
}

func combiningClass(r rune) uint8 {
	if r < 0x300 {
		return 0
	}
	i := sort.Search(len(combiningClasses), func(i int) bool { return combiningClasses[i].point >= r })
	if i < len(combiningClasses) && combiningClasses[i].point == r {
		return combiningClasses[i].class
	}
	return 0
}

// Modern Hangul syllables are indexed by initial, vowel and optional
// trailing consonant. Index zero in the trailing set means no consonant.
const (
	syllableBase = 0xac00
	initialBase  = 0x1100
	vowelBase    = 0x1161
	trailingBase = 0x11a7
	initials     = 19
	vowels       = 21
	trailings    = 28
	syllables    = initials * vowels * trailings
)

func decompose(out []rune, r rune) []rune {
	if i := r - syllableBase; i >= 0 && i < syllables {
		out = append(out, initialBase+i/(vowels*trailings), vowelBase+i/trailings%vowels)
		if t := i % trailings; t != 0 {
			out = append(out, trailingBase+t)
		}
		return out
	}
	if i, ok := slices.BinarySearch(decompositionKeys[:], r); ok {
		return append(out, decompositionRunes[decompositionOffsets[i]:decompositionOffsets[i+1]]...)
	}
	return append(out, r)
}

func compose(a, b rune) rune {
	if a >= initialBase && a < initialBase+initials && b >= vowelBase && b < vowelBase+vowels {
		return syllableBase + ((a-initialBase)*vowels+b-vowelBase)*trailings
	}
	if a >= syllableBase && a < syllableBase+syllables && (a-syllableBase)%trailings == 0 &&
		b > trailingBase && b < trailingBase+trailings {
		return a + b - trailingBase
	}
	i := sort.Search(len(compositionPairs), func(i int) bool {
		p := compositionPairs[i]
		return p.first > a || p.first == a && p.second >= b
	})
	if i < len(compositionPairs) {
		p := compositionPairs[i]
		if p.first == a && p.second == b {
			return p.result
		}
	}
	return 0
}
