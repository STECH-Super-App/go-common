package input_test

// go-common#170: Body takes a bidi embedding, override or isolate only when it
// is closed within its own paragraph. The Unicode bidi algorithm splits text
// into paragraphs at every paragraph end (UAX #9 rule P1) and resolves each on
// its own, so an RLO opened on one line and «closed» by a PDF on the next still
// reverses the rest of its own line: «Тел. » + RLO + «89001234567» + LF + PDF
// was accepted and showed the number backwards. The refusals sit in
// TestBody_StillRefusesWhatStaysUnbalanced; the oracle in
// TestBody_EdgeTrimKeepsTheShortestBalancedStretch is paragraph-aware.

import (
	"testing"
	"unicode"

	"golang.org/x/text/unicode/bidi"

	"github.com/STECH-Super-App/go-common/pkg/input"
)

// Multi-line text whose pairs each close on their own line is accepted as sent.
func TestBody_AcceptsAPairClosedOnEachLine(t *testing.T) {
	for name, v := range map[string]string{
		"a pair on each line":                 "a" + rlo + "b" + pdf + "\n" + rli + "c" + pdi + "d",
		"lines ended by CR LF":                "a" + rle + "b" + pdf + "\r\n" + lri + "c" + pdi + "d",
		"paragraphs split by U+2029":          "a" + rlo + "b" + pdf + "\u2029" + rlo + "c" + pdf + "d",
		"nested pairs, then a plain line":     "a" + rli + "b" + rle + "c" + pdf + pdi + "\nd",
		"a pair touching the end, last line":  "line one\nё" + rlo + "abc" + pdf,
		"a pair touching the start, 1st line": rli + "abc" + pdi + "ё\nline two",
		// U+2028 LINE SEPARATOR breaks a line, not a paragraph (bidi class
		// WS), so a pair may span it.
		"a pair across a line separator": "a" + rlo + "b\u2028c" + pdf + "d",
	} {
		t.Run(name, func(t *testing.T) {
			assertAccepted(t, "Body", v, v, true)
		})
	}
}

// The pair-keeping trim never takes a partner in from another paragraph: for
// «a» + RLO + «b» + LF + PDF it leaves the RLO unpaired, so Body refuses the
// text, rather than keeping a stretch with a pair across the line break.
func TestBody_EdgeTrimTakesNoPartnerFromAnotherParagraph(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"a" + rlo + "b\n" + pdf, "a" + rlo + "b"},
		{"a" + rli + "b\u2029" + pdi + " ", "a" + rli + "b"},
		{rlo + "\r\n" + "a" + pdf + "b", "a" + pdf + "b"},
		// Within one paragraph the partner is still taken in.
		{"x\ny" + rlo + "b" + pdf + "\n", "x\ny" + rlo + "b" + pdf},
	} {
		if got := input.TrimEdgesKeepingBidiPairs(tc.raw); got != tc.want {
			t.Errorf("trimEdgesKeepingBidiPairs(%+q) = %+q, want %+q", tc.raw, got, tc.want)
		}
	}
}

// The paragraph ends Body knows are exactly the bidi class-B runes it lets
// through: LF, CR and U+2029. The other class-B runes (U+001C–U+001E, U+0085)
// are control characters Body refuses wherever they stand. Checked over every
// code point against x/text's bidi tables: an override closed after the rune
// is refused exactly when the rune is a paragraph end, or is refused on its own.
func TestBody_ParagraphEndsAreTheClassBRunesItTakes(t *testing.T) {
	var taken []rune
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if r >= 0xD800 && r <= 0xDFFF {
			continue // surrogates are not encodable in UTF-8
		}
		p, _ := bidi.LookupRune(r)
		classB := p.Class() == bidi.B
		_, alone := input.Body("a"+string(r)+"b", 10)
		if classB && alone == nil {
			taken = append(taken, r)
		}
		wantRefused := classB || alone != nil || isPairingBidiControl(r)
		v := "a" + rlo + "b" + string(r) + "c" + pdf + "d"
		if _, f := input.Body(v, 20); (f != nil) != wantRefused {
			t.Fatalf("Body(%+q): refused=%v, want %v", v, f != nil, wantRefused)
		}
	}
	if want := []rune{'\n', '\r', 0x2029}; string(taken) != string(want) {
		t.Fatalf("class-B runes Body takes: %U, want %U", taken, want)
	}
}
