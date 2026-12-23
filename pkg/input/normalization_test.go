package input_test

import (
	"strings"
	"testing"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/STECH-Super-App/go-common/pkg/input"
)

// go-common#154: «й» and «ё» typed or pasted DECOMPOSED (NFD: «и» + U+0306
// COMBINING BREVE, «е» + U+0308 COMBINING DIAERESIS — macOS-origin paste,
// copied file names) were stored as sent, so search stems, equality and
// uniqueness missed the composed spelling of the same word. Line and Body
// return the NFC form.
//
// Every combining mark, invisible character and composed letter whose form
// matters is written as an escape, so an editor cannot normalise a fixture.

const (
	breve     = "\u0306" // COMBINING BREVE: и + breve = й
	diaeresis = "\u0308" // COMBINING DIAERESIS: е + diaeresis = ё
)

func TestText_ReturnsTheComposedForm(t *testing.T) {
	cases := []struct{ name, raw, want string }{
		{"й", "\u0438" + breve, "\u0439"},
		{"Й", "\u0418" + breve, "\u0419"},
		{"ё", "\u0435" + diaeresis, "\u0451"},
		{"Ё", "\u0415" + diaeresis, "\u0401"},
		{"большой (the issue's stem case)", "большо\u0438" + breve, "большо\u0439"},
		{"Алёна", "Ал\u0435" + diaeresis + "на", "Ал\u0451на"},
		{"Latin é", "cafe\u0301", "caf\u00E9"},
		{"combining marks in either order", "a\u0302\u0323", "\u1EAD"},
		{"the other order", "a\u0323\u0302", "\u1EAD"},
		{"singleton: ANGSTROM SIGN", "1 \u212B", "1 \u00C5"},
		{"Hangul jamo", "\u1100\u1161", "\uAC00"},
		{"a combining mark after a trimmed edge", "  \u0438" + breve + "\u200B ", "\u0439"},
		// No precomposed Cyrillic «а» with an acute exists: a stress mark stays a mark.
		{"stress mark kept", "за\u0301мок", "за\u0301мок"},
		{"already composed: unchanged", "\u0401лка, \u0439огурт", "\u0401лка, \u0439огурт"},
		// Canonical (NFC), never compatibility (NFKC), equivalence: what the
		// person typed keeps its look.
		{"no compatibility folding", "м\u00B2 \uFB01 \uFF12 \u2103", "м\u00B2 \uFB01 \uFF12 \u2103"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !norm.NFC.IsNormalString(tc.want) {
				t.Fatalf("fixture: want %+q is not NFC", tc.want)
			}
			assertAccepted(t, "Line", tc.raw, tc.want, false)
			assertAccepted(t, "Body", tc.raw, tc.want, true)
		})
	}
}

func TestBody_ReturnsTheComposedFormOnEveryLine(t *testing.T) {
	assertAccepted(t, "Body",
		"Ал\u0435"+diaeresis+"на\nбольшо\u0438"+breve+"\r\n\t\u0435"+diaeresis,
		"Ал\u0451на\nбольшо\u0439\r\n\t\u0451", true)
}

// The two spellings of one word are one value after validation, so a unique
// index, a WHERE name = $1 and a search stem see one word.
func TestText_BothSpellingsOfAWordAreOneValue(t *testing.T) {
	for _, word := range []string{
		"\u0439", "\u0419ошкар-Ола", "\u0451ж", "Корол\u0451в", "больш\u043E\u0439",
		"Объявление №5: «Синий» погрузчик, ст\u0451ртый ковш",
	} {
		decomposed := norm.NFD.String(word)
		if !norm.NFC.IsNormalString(word) {
			t.Fatalf("fixture %+q is not NFC", word)
		}
		if decomposed == word {
			t.Fatalf("fixture %+q has nothing to decompose", word)
		}
		for name, fn := range map[string]func(string, int, ...input.TextOpt) (string, *input.Failure){
			"Line": input.Line, "Body": input.Body,
		} {
			composed, f1 := fn(word, 100)
			fromNFD, f2 := fn(decomposed, 100)
			if f1 != nil || f2 != nil {
				t.Fatalf("%s(%+q): refused (%v, %v)", name, word, f1, f2)
			}
			if composed != word || fromNFD != word {
				t.Fatalf("%s: %+q and its NFD form gave %+q and %+q", name, word, composed, fromNFD)
			}
		}
	}
}

// The rune cap is measured on the value returned — the NFC form — as it was
// measured on the trimmed value before: the stored value is what the cap
// guards (a varchar(n) column counts the same characters).
func TestText_RuneCapIsMeasuredOnTheComposedForm(t *testing.T) {
	fiveNFD := strings.Repeat("\u0438"+breve, 5) // 10 runes sent, 5 stored
	tibetan := "\u0F40\u0F73"                    // 2 runes sent; U+0F73 is a composition exclusion: 3 runes stored
	stressed := "за\u0301мок"                    // 6 runes sent and stored: nothing composes

	cases := []struct {
		name    string
		raw     string
		max     int
		want    string // "" with tooLong
		tooLong bool
	}{
		{"NFD at the cap is accepted", fiveNFD, 5, strings.Repeat("\u0439", 5), false},
		{"NFD one over the cap", fiveNFD, 4, "", true},
		{"mixed forms at the cap", "\u0439\u0438" + breve + "\u0451\u0435" + diaeresis, 4, "\u0439\u0439\u0451\u0451", false},
		{"a mark that does not compose counts", stressed, 6, stressed, false},
		{"…and is one over a cap of five", stressed, 5, "", true},
		{"NFC that grows: over the cap", tibetan, 2, "", true},
		{"NFC that grows: at the cap", tibetan, 3, "\u0F40\u0F71\u0F72", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for name, fn := range map[string]func(string, int, ...input.TextOpt) (string, *input.Failure){
				"Line": input.Line, "Body": input.Body,
			} {
				got, f := fn(tc.raw, tc.max)
				if tc.tooLong {
					assertReason(t, name, f, input.ReasonTextTooLong)
					if f.Params["max"] != tc.max {
						t.Fatalf("%s: params %v, want max=%d", name, f.Params, tc.max)
					}
					continue
				}
				if f != nil || got != tc.want {
					t.Fatalf("%s(%+q, %d) = (%+q, %v), want (%+q, nil)", name, tc.raw, tc.max, got, f, tc.want)
				}
			}
		})
	}
}

// Normalising changes nothing the character rule decides: invalid UTF-8 is
// still refused before anything else, a control or a bidi control next to a
// decomposed letter is still refused, and a balanced pair still passes Body.
func TestText_TheCharacterRuleStillHoldsAroundDecomposedText(t *testing.T) {
	refused := []struct {
		name       string
		raw        string
		line, body bool
	}{
		{"a truncated breve (invalid UTF-8)", "\u0438\xCC", true, true},
		{"a stray byte after a diaeresis", "\u0435" + diaeresis + "\xFF", true, true},
		{"NUL between letter and mark", "\u0438\x00" + breve, true, true},
		{"RLO after a decomposed letter", "\u0438" + breve + "\u202Eabc", true, true},
		{"RLE before a mark", "\u0438\u202B" + breve + "x", true, true},
		{"LF in a single line", "\u0435" + diaeresis + "\nж", true, false},
		{"LRI between letter and mark (Line)", "\u0438\u2066" + breve + "\u2069x", true, false},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			if tc.line {
				assertReason(t, "Line", lineF(tc.raw), input.ReasonTextInvalidCharacters)
			}
			if tc.body {
				assertReason(t, "Body", bodyF(tc.raw), input.ReasonTextInvalidCharacters)
			}
		})
	}

	// A balanced bidi pair stays allowed in Body, and the letter beside it is
	// composed; a control between a letter and its mark blocks the composition.
	// (The closing control is kept off the edge: the edge trim removes it.)
	assertAccepted(t, "Body", "\u0435"+diaeresis+"\u202Eabc\u202C!", "\u0451\u202Eabc\u202C!", true)
	assertAccepted(t, "Body", "\u0438\u2066"+breve+"\u2069!", "\u0438\u2066"+breve+"\u2069!", true)
}

// A value made only of combining marks keeps today's verdict: a mark is not
// blank, and a blank value stays blank.
func TestText_BlankAndRequiredAreUnchanged(t *testing.T) {
	assertAccepted(t, "Line", breve, breve, false)
	assertReason(t, "Line required", failOf(input.Line(" \u200B ", 10, input.Required())), input.ReasonTextRequired)
	assertReason(t, "Body required", failOf(input.Body("\u115F\u1160", 10, input.Required())), input.ReasonTextRequired)
}

// The returned value is a fixed point for every code point alone and, where a
// mark can interact with it, followed by one: validating it again changes
// nothing, and it is NFC.
// This is what makes "store the cleaned value" safe to repeat — a value read
// back from storage and validated again is the same value — and it holds half
// of what makes the order trim → NFC → rule safe: NFC never moves an
// edge-trimmed rune to an edge (such a value would change when validated
// again). The other half — NFC never turns an accepted rune into a refused one
// or the reverse — is TestCharacterRule_ExhaustiveOverAllCodePoints; this test
// skips refused values and cannot show it. (A guard for the change, not a red
// test: the targeted tests above are the ones the unfixed code fails. A value
// returned as sent was already NFC, since NFC is the last thing done to it.)
func TestText_OutputIsAnNFCFixedPointForEveryCodePoint(t *testing.T) {
	validators := []struct {
		name string
		fn   func(string, int, ...input.TextOpt) (string, *input.Failure)
	}{{"Line", input.Line}, {"Body", input.Body}}
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if r >= 0xD800 && r <= 0xDFFF {
			continue // surrogates are not encodable in UTF-8
		}
		variants := []string{string(r)}
		if !norm.NFC.PropertiesString(string(r)).BoundaryAfter() {
			// Only then can the mark that follows compose with r or be
			// reordered around it; past a boundary the mark stands alone.
			variants = append(variants, "x"+string(r)+diaeresis)
		}
		for _, v := range variants {
			for _, val := range validators {
				out, f := val.fn(v, 16)
				if f != nil || out == v {
					continue // refused, or returned as sent: already NFC and a fixed point
				}
				if !norm.NFC.IsNormalString(out) {
					t.Fatalf("%s(%+q) = %+q, not NFC", val.name, v, out)
				}
				again, f2 := val.fn(out, 16)
				if f2 != nil || again != out {
					t.Fatalf("%s(%+q) = %+q, not a fixed point: (%+q, %v)", val.name, v, out, again, f2)
				}
			}
		}
	}
}

// Go's NFC follows the Unicode Stream-Safe Text Format (x/text
// maxNonStarters = 30): a run of more than 30 combining marks, counted in the
// decomposed form, gets U+034F COMBINING GRAPHEME JOINER before its 31st, 61st…
// mark — a rune the client never sent, counted by the cap and stored.
// PostgreSQL's normalize(…, NFC) and PHP's Normalizer (ICU) insert nothing, so
// for such text the two forms differ. This pins what go-common returns; only
// abuse text («zalgo») has such runs.
func TestText_StreamSafeJoinerAfterThirtyMarks(t *testing.T) {
	const acute, cgj = "\u0301", "\u034F"
	marks := func(n int) string { return strings.Repeat(acute, n) }
	cases := []struct {
		name    string
		raw     string
		max     int
		want    string // "" with tooLong
		tooLong bool
	}{
		{"30 marks: as sent", "x" + marks(30), 31, "x" + marks(30), false},
		{"31 marks: a joiner before the 31st", "x" + marks(31), 33, "x" + marks(30) + cgj + acute, false},
		{"…which the cap counts: 32 runes sent, 33 stored", "x" + marks(31), 32, "", true},
		{"60 marks: one joiner", "x" + marks(60), 62, "x" + marks(30) + cgj + marks(30), false},
		{"61 marks: two joiners", "x" + marks(61), 64, "x" + marks(30) + cgj + marks(30) + cgj + acute, false},
		// The count runs on the decomposed form: «e» takes the first mark, and
		// the joiner still lands after the 30th mark sent.
		{"a letter that composes with the first mark", "e" + marks(31), 32, "\u00E9" + marks(29) + cgj + acute, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for name, fn := range map[string]func(string, int, ...input.TextOpt) (string, *input.Failure){
				"Line": input.Line, "Body": input.Body,
			} {
				got, f := fn(tc.raw, tc.max)
				if tc.tooLong {
					assertReason(t, name, f, input.ReasonTextTooLong)
					continue
				}
				if f != nil || got != tc.want {
					t.Fatalf("%s(%+q, %d) = (%+q, %v), want (%+q, nil)", name, tc.raw, tc.max, got, f, tc.want)
				}
				// The joiner ends the run, so the stored value is a fixed point.
				if again, f2 := fn(got, tc.max); f2 != nil || again != got {
					t.Fatalf("%s: validating %+q again gave (%+q, %v)", name, got, again, f2)
				}
			}
		})
	}

	// KeepForm inserts nothing: the 32 runes sent are the 32 runes returned.
	raw := "x" + marks(31)
	for name, fn := range map[string]func(string, int, ...input.TextOpt) (string, *input.Failure){
		"Line": input.Line, "Body": input.Body,
	} {
		if got, f := fn(raw, 32, input.KeepForm()); f != nil || got != raw {
			t.Fatalf("%s(%+q, 32, KeepForm()) = (%+q, %v), want it as sent", name, raw, got, f)
		}
	}
}

// KeepForm skips the normalisation and nothing else. With it, a value keeps
// the form it was sent in — the bytes an identifier stored before go-common#154
// was written with — and without it the same value composes.
func TestKeepForm_KeepsTheFormSent(t *testing.T) {
	// A media object key {category}/{user}/{file_id}/{file_name} written before
	// the release, its file name decomposed as macOS sends it.
	storedKey := "listing/0b8e3c1a-5f43-4d0e-9a51-2f8e0f6c7d21/7c9e6679-7425-40de-944b-e07fc1f90ae7/новы\u0438" + breve + " трактор.jpg"
	cases := []struct{ name, raw, kept, composed string }{
		{"й", "\u0438" + breve, "\u0438" + breve, "\u0439"},
		{"ё in a file name", "\u0435" + diaeresis + "лка.jpg", "\u0435" + diaeresis + "лка.jpg", "\u0451лка.jpg"},
		{"an object key stored before the release", storedKey, storedKey, norm.NFC.String(storedKey)},
		{"marks in the order sent", "a\u0323\u0302", "a\u0323\u0302", "\u1EAD"},
		{"singleton: ANGSTROM SIGN", "1 \u212B", "1 \u212B", "1 \u00C5"},
		{"Hangul jamo", "\u1100\u1161", "\u1100\u1161", "\uAC00"},
		{"the edges are still trimmed", "  \u0438" + breve + "\u200B ", "\u0438" + breve, "\u0439"},
		{"already composed: unchanged either way", "\u0401лка", "\u0401лка", "\u0401лка"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, multiLine := range []bool{false, true} {
				name, fn := "Line", input.Line
				if multiLine {
					name, fn = "Body", input.Body
				}
				for _, opts := range [][]input.TextOpt{
					{input.KeepForm()},
					{input.KeepForm(), input.Required()},
					{input.Required(), input.KeepForm()},
				} {
					if got, f := fn(tc.raw, 200, opts...); f != nil || got != tc.kept {
						t.Fatalf("%s(%+q, KeepForm) = (%+q, %v), want (%+q, nil)", name, tc.raw, got, f, tc.kept)
					}
				}
				assertAccepted(t, name, tc.raw, tc.composed, multiLine)
			}
		})
	}
}

// Every refusal keeps its Reason with KeepForm, and the cap counts the value
// returned — here the form sent.
func TestKeepForm_EveryRefusalIsUnchanged(t *testing.T) {
	fiveNFD := strings.Repeat("\u0438"+breve, 5) // 10 runes sent and kept
	cases := []struct {
		name       string
		raw        string
		max        int
		opts       []input.TextOpt
		line, body string // the Reason; "" = accepted
	}{
		{"invalid UTF-8", "\u0438\xCC", 100, nil, input.ReasonTextInvalidCharacters, input.ReasonTextInvalidCharacters},
		{"NUL between letter and mark", "\u0438\x00" + breve, 100, nil, input.ReasonTextInvalidCharacters, input.ReasonTextInvalidCharacters},
		{"LF in a single line", "\u0435" + diaeresis + "\nж", 100, nil, input.ReasonTextInvalidCharacters, ""},
		{"an unclosed RLO", "\u0438" + breve + "\u202Eabc", 100, nil, input.ReasonTextInvalidCharacters, input.ReasonTextInvalidCharacters},
		{"a balanced pair: Line refuses, Body takes it", "\u0435" + diaeresis + "\u202Eabc\u202C!", 100, nil, input.ReasonTextInvalidCharacters, ""},
		{"LINE SEPARATOR", "a\u2028b", 100, nil, input.ReasonTextInvalidCharacters, ""},
		{"blank with Required", " \u200B \u2800 ", 100, []input.TextOpt{input.Required()}, input.ReasonTextRequired, input.ReasonTextRequired},
		{"NFD over a cap NFC would meet", fiveNFD, 5, nil, input.ReasonTextTooLong, input.ReasonTextTooLong},
		{"NFD at the cap of the form sent", fiveNFD, 10, nil, "", ""},
		{"U+0F73 at the cap of the form sent", "\u0F40\u0F73", 2, nil, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := append([]input.TextOpt{input.KeepForm()}, tc.opts...)
			for name, check := range map[string]struct {
				fn   func(string, int, ...input.TextOpt) (string, *input.Failure)
				want string
			}{"Line": {input.Line, tc.line}, "Body": {input.Body, tc.body}} {
				got, f := check.fn(tc.raw, tc.max, opts...)
				if check.want == "" {
					if f != nil {
						t.Fatalf("%s(%+q, %d, KeepForm): refused with %s", name, tc.raw, tc.max, f.Reason)
					}
					continue
				}
				assertReason(t, name, f, check.want)
				if got != "" {
					t.Fatalf("%s: refused but returned %+q", name, got)
				}
				if check.want == input.ReasonTextTooLong && f.Params["max"] != tc.max {
					t.Fatalf("%s: params %v, want max=%d", name, f.Params, tc.max)
				}
			}
		})
	}
}

// KeepForm differs from the plain call in the form alone, for every code point
// by itself (at an edge, where the trim decides), inside a text (where the
// character rule decides) and, where a mark can interact with it, followed by
// one: the same verdict with the same Reason, and an accepted value that NFC
// turns into what the plain call returns.
func TestKeepForm_DiffersOnlyInTheFormForEveryCodePoint(t *testing.T) {
	validators := []struct {
		name string
		fn   func(string, int, ...input.TextOpt) (string, *input.Failure)
	}{{"Line", input.Line}, {"Body", input.Body}}
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if r >= 0xD800 && r <= 0xDFFF {
			continue // surrogates are not encodable in UTF-8
		}
		variants := []string{string(r), "a" + string(r) + "b"}
		if !norm.NFC.PropertiesString(string(r)).BoundaryAfter() {
			variants = append(variants, "x"+string(r)+diaeresis)
		}
		for _, v := range variants {
			for _, val := range validators {
				plain, pf := val.fn(v, 16)
				kept, kf := val.fn(v, 16, input.KeepForm())
				if (pf == nil) != (kf == nil) || pf != nil && pf.Reason != kf.Reason {
					t.Fatalf("%s(%+q): plain %v, KeepForm %v", val.name, v, pf, kf)
				}
				if pf == nil && norm.NFC.String(kept) != plain {
					t.Fatalf("%s(%+q): KeepForm %+q, plain %+q", val.name, v, kept, plain)
				}
			}
		}
	}
}
