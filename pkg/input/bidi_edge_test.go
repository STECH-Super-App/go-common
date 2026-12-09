package input_test

// go-common#156: Body's edge trim never cuts a balanced bidi pair in two. It
// used to remove an edge control whose partner was inside the text, and the
// balance check then refused a balanced text: «ё» + RLO + «abc» + PDF was
// refused, while the same text with one more character after the PDF passed.

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/STECH-Super-App/go-common/pkg/input"
)

const (
	lre, rle, pdf, lro, rlo = "\u202A", "\u202B", "\u202C", "\u202D", "\u202E"
	lri, rli, fsi, pdi      = "\u2066", "\u2067", "\u2068", "\u2069"
)

// Every opener kind, with the closer of its family.
var bidiPairKinds = []struct{ name, open, close string }{
	{"LRE", lre, pdf}, {"RLE", rle, pdf}, {"LRO", lro, pdf}, {"RLO", rlo, pdf},
	{"LRI", lri, pdi}, {"RLI", rli, pdi}, {"FSI", fsi, pdi},
}

// isBidiOpener: the bidi controls that open a pair — LRE, RLE, LRO, RLO and
// LRI, RLI, FSI.
func isBidiOpener(r rune) bool {
	return isPairingBidiControl(r) && r != 0x202C && r != 0x2069
}

func TestBody_KeepsABalancedPairThatTouchesAnEdge(t *testing.T) {
	for _, k := range bidiPairKinds {
		for name, v := range map[string]string{
			"the closer ends the text":                 "ё" + k.open + "abc" + k.close,
			"the opener starts the text":               k.open + "abc" + k.close + "ё",
			"a space inside the pair, before its end":  "ё" + k.open + "abc " + k.close,
			"a space inside the pair, after its start": k.open + " abc" + k.close + "ё",
		} {
			t.Run(k.name+"/"+name, func(t *testing.T) {
				assertAccepted(t, "Body", v, v, true)
				// What lies outside the pair is still trimmed: whitespace, a
				// zero-width space, a BOM.
				assertAccepted(t, "Body", " \n\u200B"+v+"\t \uFEFF", v, true)
			})
		}
	}
}

func TestBody_TrimsTheEdgeControlsNoKeptPairNeeds(t *testing.T) {
	cases := []struct{ name, raw, want string }{
		{"a pair around the whole text", rlo + "abc" + pdf, "abc"},
		{"an isolate around the whole text", fsi + "abc" + pdi, "abc"},
		{"a closer with nothing to close, first", pdf + pdi + "abc", "abc"},
		{"an opener with nothing after it, last", "abc" + rlo + rli, "abc"},
		{"a pair wholly in the leading edge, beside one that reaches in",
			rlo + pdf + " ё" + rle + "abc" + pdf, "ё" + rle + "abc" + pdf},
		{"a pair around the whole text, beside one that reaches into an edge",
			rlo + "ё" + rle + "abc" + pdf + pdf, "ё" + rle + "abc" + pdf},
		{"a second closer after the kept one", "a" + rlo + "b" + pdf + pdf, "a" + rlo + "b" + pdf},
		{"a stray isolate closer before the kept opener", pdi + lri + "abc" + pdi + "x", lri + "abc" + pdi + "x"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertAccepted(t, "Body", tc.raw, tc.want, true)
		})
	}
}

// Taking a partner in can take in a control of another pair, whose partner then
// lies in the other edge: here the RLE taken in for the PDF brings the RLI with
// it, and the RLI's PDI at the far end.
func TestBody_KeepsWhatATakenInControlPairsWith(t *testing.T) {
	v := rle + rli + " a" + pdf + "b " + pdi
	assertAccepted(t, "Body", v, v, true)
}

// Body's step 2, stated without the implementation: the plain trim, unless it
// leaves the text unbalanced; then the shortest stretch of the sent text around
// it that is balanced, or a refusal when no stretch is. There is never a tie for
// the shortest: a balanced stretch cuts no pair in two, so every balanced
// stretch holds the shortest one. Balanced is per paragraph (go-common#170): a
// pair never spans a line break, so the pair-keeping trim never takes a partner
// in over one either. Checked for every text of up to 7 runes over a letter, a
// space, a line feed and an opener and closer of each family (960,800 texts).
func TestBody_EdgeTrimKeepsTheShortestBalancedStretch(t *testing.T) {
	alphabet := []rune{'a', ' ', '\n', 0x202B, 0x202C, 0x2067, 0x2069} // RLE, PDF, RLI, PDI
	var walk func(rs []rune)
	walk = func(rs []rune) {
		raw := string(rs)
		// The trim grows the plainly trimmed text only to take partners in,
		// and a partner is in the same paragraph, so what it adds holds no
		// line feed. Checked on the trim itself: Body refuses a stretch with a
		// pair across a paragraph end anyway, so Body alone cannot show it.
		plain := strings.TrimFunc(raw, input.IsEdgeTrimmed)
		if kept := input.TrimEdgesKeepingBidiPairs(raw); strings.Count(kept, "\n") != strings.Count(plain, "\n") {
			t.Fatalf("trimEdgesKeepingBidiPairs(%+q) = %+q: took a partner in over a line feed (plain trim %+q)", raw, kept, plain)
		}
		want, ok, ambiguous := shortestBalancedStretch(rs)
		if ambiguous {
			t.Fatalf("%+q: two shortest balanced stretches", string(rs))
		}
		got, f := input.Body(string(rs), 64)
		switch {
		case ok && (f != nil || got != want):
			t.Fatalf("Body(%+q) = (%+q, %v), want %+q", string(rs), got, f, want)
		case !ok && (f == nil || f.Reason != input.ReasonTextInvalidCharacters):
			t.Fatalf("Body(%+q) = (%+q, %v), want %s", string(rs), got, f, input.ReasonTextInvalidCharacters)
		}
		if len(rs) == 7 {
			return
		}
		for _, r := range alphabet {
			walk(append(rs, r))
		}
	}
	walk(nil)
}

// shortestBalancedStretch is the oracle for the test above, for texts whose only
// letter is 'a'. ok is false when no stretch around the trimmed text is
// balanced.
func shortestBalancedStretch(rs []rune) (want string, ok, ambiguous bool) {
	lo, hi := 0, len(rs)
	for lo < hi && rs[lo] != 'a' {
		lo++
	}
	for hi > lo && rs[hi-1] != 'a' {
		hi--
	}
	if lo == hi {
		return "", true, false
	}
	for width := hi - lo; width <= len(rs); width++ {
		found := -1
		for s := max(0, hi-width); s <= lo && s+width <= len(rs); s++ {
			if bidiBalanced(string(rs[s : s+width])) {
				ambiguous = ambiguous || found >= 0
				found = s
			}
		}
		if found >= 0 {
			return string(rs[found : found+width]), true, ambiguous
		}
	}
	return "", false, false
}

// bidiBalanced is the tests' own statement of the balance rule, for the oracle
// above and the fuzz invariant: per family, every PDF closes an embedding or
// override and every PDI an isolate still open in its paragraph, and nothing is
// open at a paragraph end (LF, CR, U+2029; UAX #9 rule P1) or at the end.
func bidiBalanced(s string) bool {
	var open [2]int // embeddings and overrides; isolates
	for _, r := range s {
		family := 0
		if r >= 0x2066 {
			family = 1
		}
		switch {
		case r == '\n' || r == '\r' || r == 0x2029:
			if open != [2]int{} {
				return false
			}
		case !isPairingBidiControl(r):
		case isBidiOpener(r):
			open[family]++
		case open[family] == 0:
			return false
		default:
			open[family]--
		}
	}
	return open == [2]int{}
}

func TestBody_StillRefusesWhatStaysUnbalanced(t *testing.T) {
	for name, v := range map[string]string{
		"RLO closed by an isolate's PDI at the end": "a" + rlo + "b" + pdi,
		"RLI closed by PDF at the end":              "a" + rli + "b" + pdf,
		"two openers, one closer at the end":        "a" + rlo + "b" + rlo + "c" + pdf,
		"a closer at the start, its opener inside":  pdf + "a" + rlo + "b",
		"a stray closer inside a kept pair":         rli + "a" + pdf + "b" + pdi,
		"an interior opener, no closer anywhere":    " a" + rle + "b ",
		// go-common#170: a pair must close in its own paragraph. A closer on a
		// later line closes nothing, so the opener reverses the rest of its line.
		"RLO closed on the next line":                    "a" + rlo + "b\n" + pdf + "c",
		"RLO closed on the next line, at the end":        "a" + rlo + "b\n" + pdf,
		"RLI closed on the next line":                    "a" + rli + "b\n" + pdi + "c",
		"RLI closed on the next line, at the end":        "a" + rli + "b\n" + pdi,
		"RLO closed after a paragraph separator":         "a" + rlo + "b\u2029" + pdf + "c",
		"RLO closed after a paragraph separator, at end": "a" + rlo + "b\u2029" + pdf,
		"RLI closed after a paragraph separator":         "a" + rli + "b\u2029" + pdi + "c",
		"RLO closed after a CR":                          "a" + rlo + "b\r" + pdf + "c",
		"RLO closed after a CR LF":                       "a" + rlo + "b\r\n" + pdf + "c",
		"a phone number reversed on its line":            "Тел. " + rlo + "89001234567\n" + pdf + ".",
		"the same, the PDF ending the text":              "Тел. " + rlo + "89001234567\n" + pdf,
		"a pair on one line, its opener again unclosed":  "a" + rlo + "b" + pdf + "\n" + rlo + "c\n" + pdf + "d",
	} {
		t.Run(name, func(t *testing.T) {
			assertReason(t, "Body", bodyF(v), input.ReasonTextInvalidCharacters)
		})
	}
}

// Line refuses every bidi control left inside a value, so nothing changes there:
// a pair around the whole text is trimmed, and half a pair inside is refused.
func TestLine_EdgeBidiPairsAreUnchanged(t *testing.T) {
	assertAccepted(t, "Line", rlo+"abc"+pdf, "abc", false)
	assertReason(t, "Line", lineF("ё"+rlo+"abc"+pdf), input.ReasonTextInvalidCharacters)
	assertReason(t, "Line", lineF(rli+"abc"+pdi+"ё"), input.ReasonTextInvalidCharacters)
}

// A kept control is stored, so the cap counts it.
func TestBody_TheCapCountsAKeptEdgeControl(t *testing.T) {
	v := "ё" + rlo + "abc" + pdf // 6 runes
	if got, f := input.Body(v, 6); f != nil || got != v {
		t.Fatalf("Body(%+q, 6) = (%+q, %v), want the value back", v, got, f)
	}
	_, f := input.Body(v, 5)
	assertReason(t, "Body(…, 5)", f, input.ReasonTextTooLong)
}

// Nested pairs whose closers all sit in the trailing edge are kept whole, in
// one pass.
func TestBody_KeepsDeeplyNestedEdgePairs(t *testing.T) {
	const depth = 20_000
	v := "x" + strings.Repeat(rle, depth) + "y" + strings.Repeat(pdf, depth)
	got, f := input.Body(v+"  ", 3*depth)
	if f != nil || got != v {
		t.Fatalf("Body: (%d runes, %v), want the %d-rune value back", utf8.RuneCountInString(got), f, utf8.RuneCountInString(v))
	}
}
