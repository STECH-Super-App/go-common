package input

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// TextOpt adjusts Line and Body.
type TextOpt func(*textOpts)

type textOpts struct {
	required bool
	keepForm bool
}

// Required makes a blank value (empty after trimming, or made only of
// whitespace, format characters, variation selectors and other
// default-ignorable code points) fail with COMMON_TEXT_REQUIRED. Without it,
// such a value is returned as "".
func Required() TextOpt {
	return func(o *textOpts) { o.required = true }
}

// KeepForm skips step 3 of Line and Body, the NFC normalisation (go-common#154):
// the value keeps the Unicode form it was sent in. Every other step applies
// exactly as without it — edge trim, character rule, bidi balance, blank check
// and rune cap (counted on the trimmed value, not normalised) — so a value
// cleaned with KeepForm is the value Line and Body returned before
// go-common#154.
//
// It is for identifiers compared byte for byte against stored data: object keys
// and the file names inside them, by-name lookups, a name checked against the
// key it was cut from. A value compared byte for byte against data stored
// before this release must pass KeepForm: a key stored decomposed would
// otherwise never match its own request again. Free text that is stored and
// searched — names, titles, descriptions, queries — should not take it: one
// spelling per text is what the normalisation is for.
func KeepForm() TextOpt {
	return func(o *textOpts) { o.keepForm = true }
}

// Line validates a single-line text value of at most maxRunes runes and returns the
// cleaned value. See Body for the processing order; Line additionally refuses
// every control character (TAB, LF and CR included) and the bidi/separator set
// in isSingleLineDenied.
func Line(raw string, maxRunes int, opts ...TextOpt) (string, *Failure) {
	return text(raw, maxRunes, false, opts)
}

// Body validates a multi-line text value of at most maxRunes runes and returns the
// cleaned value. Processing order (identical for Line):
//
//  1. invalid UTF-8 → COMMON_TEXT_INVALID_CHARACTERS;
//  2. trim leading/trailing whitespace (unicode.IsSpace), control characters
//     (Cc) and the invisible format characters named in isInvisibleFormat —
//     not the whole Cf category: an emoji tag ending a flag or an Arabic number
//     sign starting a number stays. Body never cuts a bidi pair in two: an
//     edge control whose partner is inside the text is kept
//     (trimEdgesKeepingBidiPairs, go-common#156);
//  3. normalise to Unicode NFC, unless KeepForm — the trimmed, normalised string
//     is what is checked, measured and returned;
//  4. character rule → COMMON_TEXT_INVALID_CHARACTERS (Body allows TAB, LF, CR,
//     and the bidi embedding/override/isolate controls only in pairs closed
//     within their own paragraph, go-common#170);
//  5. blank → COMMON_TEXT_REQUIRED with Required(), else "";
//  6. rune count > maxRunes → COMMON_TEXT_TOO_LONG, params {max}.
//
// Step 3 (go-common#154) gives a text one spelling however it was typed: «й»
// sent decomposed as «и» + U+0306 COMBINING BREVE, or «ё» as «е» + U+0308, is
// returned as the one composed letter, so equality, a unique index and a
// search stem see the same word either way. It is canonical equivalence (NFC),
// never compatibility folding (NFKC): «м²», «ﬁ» and full-width digits stay as
// typed. The cap counts the runes of the NFC form, which is what is stored:
// usually fewer than were sent, rarely more, for two reasons. A few code
// points, such as U+0F73, are never stored composed. And Go's normaliser
// follows the Unicode Stream-Safe Text Format: in a run of more than 30
// combining marks (non-starters, counted in the decomposed form) it inserts
// U+034F COMBINING GRAPHEME JOINER before the 31st, the 61st and so on (31
// marks in a row come back as 32 runes), a rune the client never sent and not
// a canonical equivalent. Only abuse text («zalgo») has such runs; there
// the value differs from what PostgreSQL's normalize(…, NFC) or PHP's
// Normalizer (ICU) make of the same input, which insert nothing.
// maxRunes <= 0 panics.
func Body(raw string, maxRunes int, opts ...TextOpt) (string, *Failure) {
	return text(raw, maxRunes, true, opts)
}

func text(raw string, maxRunes int, multiLine bool, opts []TextOpt) (string, *Failure) {
	if maxRunes <= 0 {
		panic("input: text maxRunes must be positive")
	}
	var o textOpts
	for _, opt := range opts {
		opt(&o)
	}

	if !utf8.ValidString(raw) {
		return "", fail(ReasonTextInvalidCharacters, nil)
	}

	v := trimEdges(raw)
	if multiLine && hasUnbalancedBidi(v) {
		// The trim may have cut a balanced pair in two (go-common#156). Line
		// refuses every bidi control left inside, so only Body can gain.
		v = trimEdgesKeepingBidiPairs(raw)
	}
	if !o.keepForm {
		// NFC after the trim, as Email does. The order is safe. NFC never moves
		// an edge-trimmed rune to an edge (TestText_OutputIsAnNFCFixedPointForEveryCodePoint:
		// such a value would change when validated again). And it never turns
		// an accepted rune into a refused one or the reverse
		// (TestCharacterRule_ExhaustiveOverAllCodePoints: the verdict on
		// "a"+r+"b", normalised here, matches the rule applied to r alone).
		v = norm.NFC.String(v)
	}

	if hasForbiddenRune(v, multiLine) {
		return "", fail(ReasonTextInvalidCharacters, nil)
	}

	if isBlank(v) {
		if o.required {
			return "", fail(ReasonTextRequired, nil)
		}
		return "", nil
	}

	if utf8.RuneCountInString(v) > maxRunes {
		return "", fail(ReasonTextTooLong, map[string]any{"max": maxRunes})
	}
	return v, nil
}

// trimEdges removes leading and trailing runes that are whitespace
// (unicode.IsSpace), control (Cc) or one of the invisible format characters
// named in isInvisibleFormat — step 2 of Line/Body, shared with Phone and Email.
func trimEdges(s string) string {
	return strings.TrimFunc(s, isEdgeTrimmed)
}

func isEdgeTrimmed(r rune) bool {
	return unicode.IsSpace(r) || unicode.Is(unicode.Cc, r) || isInvisibleFormat(r)
}

// trimEdgesKeepingBidiPairs is step 2 for a Body value whose plain trim left an
// unpaired bidi control (go-common#156). trimEdges removes a pairing control at
// an edge even when its partner is inside the text, so «ё» + RLO + «abc» + PDF,
// a balanced text, lost its PDF and was refused as unbalanced, while the same
// text with one more character after the PDF passed.
//
// It returns the shortest stretch of raw around the plainly trimmed text that
// cuts no pair in two: while a control inside the stretch has its partner in a
// trimmed edge, the stretch grows over that edge to take the partner in. The
// pairs are matched the way hasUnbalancedBidi counts them: per family, a closer
// takes the latest opener of its family still open, and at a paragraph end
// whatever is still open stays unpaired (go-common#170), so no kept pair spans
// a paragraph. Body would refuse a stretch holding such a pair anyway; the two
// functions match the pairs alike so that neither relies on the other. So an
// edge control with no partner is still trimmed, and so is a pair that lies
// wholly in a trimmed edge or wraps the whole text. A control left unpaired
// inside the stretch still makes it unbalanced, and Body refuses it as before.
// When the stretch is balanced it is the shortest balanced stretch around the
// trimmed text, since a balanced stretch never cuts a pair in two
// (TestBody_EdgeTrimKeepsTheShortestBalancedStretch).
//
// Linear in len(raw): one pass matches the pairs, and the stretch looks at each
// control once.
func trimEdgesKeepingBidiPairs(raw string) string {
	lo := len(raw) - len(strings.TrimLeftFunc(raw, isEdgeTrimmed))
	hi := len(strings.TrimRightFunc(raw, isEdgeTrimmed))
	if lo >= hi {
		return ""
	}

	// Every pairing control in raw, in order, with the index of its partner;
	// partner is -1 for a control nothing pairs with.
	type control struct{ at, end, partner int }
	var controls []control
	var open [2][]int // indexes of the openers still open, per family
	for i, r := range raw {
		if isParagraphEnd(r) {
			// What is still open here stays unpaired: a closer in a later
			// paragraph closes nothing in this one (UAX #9 rule P1).
			open[0], open[1] = open[0][:0], open[1][:0]
			continue
		}
		family, opens, ok := bidiPairControl(r)
		if !ok {
			continue
		}
		c := control{at: i, end: i + utf8.RuneLen(r), partner: -1}
		switch n := len(open[family]); {
		case opens:
			open[family] = append(open[family], len(controls))
		case n > 0:
			c.partner = open[family][n-1]
			controls[c.partner].partner = len(controls)
			open[family] = open[family][:n-1]
		}
		controls = append(controls, c)
	}

	// controls[first:next] are the controls inside raw[lo:hi] looked at so far.
	first := 0
	for first < len(controls) && controls[first].at < lo {
		first++
	}
	next := first
	takeIn := func(c control) {
		if c.partner >= 0 {
			lo = min(lo, controls[c.partner].at)
			hi = max(hi, controls[c.partner].end)
		}
	}
	for {
		switch {
		case first > 0 && controls[first-1].at >= lo:
			first--
			takeIn(controls[first])
		case next < len(controls) && controls[next].at < hi:
			takeIn(controls[next])
			next++
		default:
			return raw[lo:hi]
		}
	}
}

// isInvisibleFormat is the named list of format (Cf) runes that draw nothing and
// only ever appear at the edge of a text by accident or to disguise it: BOM,
// the zero-width spaces and joiners, direction marks and the bidi embedding /
// override / isolate controls, word joiner and the invisible operators, soft
// hyphen, Arabic letter mark, Mongolian vowel separator and the deprecated
// format controls.
//
// It is NOT the whole Cf category, which also holds runes that carry meaning at
// an edge: the emoji tag characters U+E0020–U+E007F that END a flag sequence
// (a text ending in the flag of Scotland must keep it) and the Arabic number
// signs U+0600–U+0605 / U+06DD that START a number (SL-17).
func isInvisibleFormat(r rune) bool {
	switch {
	case r == 0x00AD, r == 0x061C, r == 0x180E, r == 0xFEFF:
		return true // soft hyphen, ALM, Mongolian vowel separator, BOM
	case r >= 0x200B && r <= 0x200F: // ZWSP, ZWNJ, ZWJ, LRM, RLM
		return true
	case r >= 0x202A && r <= 0x202E: // LRE, RLE, PDF, LRO, RLO
		return true
	case r >= 0x2060 && r <= 0x206F: // WJ, invisible operators, isolates, deprecated
		return true
	}
	return false
}

// hasForbiddenRune is the character rule. It mirrors sale-service
// app/Support/Validation/ControlCharacters.php (::found) exactly:
//
//   - multi-line: any \p{Cc} except TAB, LF, CR;
//   - single-line: any \p{Cc}, plus SINGLE_LINE_DENIED (ControlCharacters.php:93).
//
// Cf inside the text (ZWJ, U+200B, U+FEFF) is allowed — emoji ZWJ sequences
// need U+200D, which is why the rule never matches the whole Cf category.
func hasForbiddenRune(s string, multiLine bool) bool {
	for _, r := range s {
		if unicode.Is(unicode.Cc, r) {
			if multiLine && (r == '\t' || r == '\n' || r == '\r') {
				continue
			}
			return true
		}
		if !multiLine && isSingleLineDenied(r) {
			return true
		}
	}
	// Body takes bidi controls only in matched pairs, each closed within its own
	// paragraph (SL-19, go-common#170): an unclosed override such as RLO
	// reverses everything after it, which lets a description display a phone
	// number or a link backwards. Line refuses them outright above.
	return multiLine && hasUnbalancedBidi(s)
}

// hasUnbalancedBidi reports a bidi embedding/override (LRE, RLE, LRO, RLO) that
// is never closed by PDF, a PDF with nothing to close, or the same for the
// isolates (LRI, RLI, FSI closed by PDI). The two families are counted apart,
// so an RLO closed by an isolate's PDI is still unbalanced. LRM and RLM are
// marks, not openers, and are always allowed.
//
// A pair must close within its paragraph (go-common#170). The Unicode bidi
// algorithm splits text into paragraphs at every paragraph end (UAX #9 rule
// P1) and resolves each on its own: an override still open there ends there,
// and a PDF on the next line closes nothing. So «Тел. » + RLO + «89001234567»
// + LF + PDF has one RLO and one PDF, yet shows the number reversed on its
// line. A counter that is not zero at a paragraph end is unbalanced. CR LF is
// one break in the bidi algorithm and two here, which gives the same verdict:
// every counter is zero after the CR or the text is already refused.
func hasUnbalancedBidi(s string) bool {
	var open [2]int // per family
	for _, r := range s {
		if isParagraphEnd(r) {
			if open[0] != 0 || open[1] != 0 {
				return true
			}
			continue
		}
		family, opens, ok := bidiPairControl(r)
		switch {
		case !ok:
		case opens:
			open[family]++
		case open[family] == 0:
			return true
		default:
			open[family]--
		}
	}
	return open[0] != 0 || open[1] != 0
}

// isParagraphEnd reports the runes that end a paragraph for the Unicode bidi
// algorithm (bidi class B, UAX #9 rule P1) and that Body lets through: LF, CR
// and U+2029 PARAGRAPH SEPARATOR. The other class-B runes, U+001C–U+001E and
// U+0085 NEXT LINE, are Cc, which the character rule refuses in Body as in
// Line, so a value holding one is refused before its bidi pairs matter
// (TestBody_ParagraphEndsAreTheClassBRunesItTakes pins the set against the
// bidi tables). U+2028 LINE SEPARATOR breaks a line but not a paragraph
// (class WS), so a pair may span it.
func isParagraphEnd(r rune) bool {
	return r == '\n' || r == '\r' || r == 0x2029
}

// bidiPairControl sorts the bidi controls that must be paired into their two
// families: family 0, the embeddings and overrides (LRE, RLE, LRO, RLO) that
// PDF closes, and family 1, the isolates (LRI, RLI, FSI) that PDI closes. ok is
// false for every other rune, LRM and RLM included.
func bidiPairControl(r rune) (family int, opens, ok bool) {
	switch {
	case r >= 0x202A && r <= 0x202B, r == 0x202D, r == 0x202E:
		return 0, true, true
	case r == 0x202C:
		return 0, false, true
	case r >= 0x2066 && r <= 0x2068:
		return 1, true, true
	case r == 0x2069:
		return 1, false, true
	}
	return 0, false, false
}

// isSingleLineDenied is sale-service's SINGLE_LINE_DENIED set
// (app/Support/Validation/ControlCharacters.php:93): LRM/RLM, the bidi
// embedding/override set, the bidi isolate set, and LINE/PARAGRAPH SEPARATOR.
func isSingleLineDenied(r rune) bool {
	switch {
	case r == 0x200E || r == 0x200F: // LRM, RLM
		return true
	case r >= 0x202A && r <= 0x202E: // LRE, RLE, PDF, LRO, RLO
		return true
	case r >= 0x2066 && r <= 0x2069: // LRI, RLI, FSI, PDI
		return true
	case r == 0x2028 || r == 0x2029: // LINE SEPARATOR, PARAGRAPH SEPARATOR
		return true
	}
	return false
}

// isBlank reports whether s holds nothing visible: every rune is whitespace,
// a format character, a variation selector or another default-ignorable code
// point. The empty string is blank.
func isBlank(s string) bool {
	for _, r := range s {
		if !isInvisible(r) {
			return false
		}
	}
	return true
}

func isInvisible(r rune) bool {
	return unicode.IsSpace(r) ||
		unicode.Is(unicode.Cf, r) ||
		unicode.Is(unicode.Variation_Selector, r) ||
		unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) ||
		isBlankLookalike(r)
}

// isBlankLookalike lists runes that are neither space nor default-ignorable but
// draw nothing, so a required field could be "filled" with them (SL-19). U+2800
// BRAILLE PATTERN BLANK is the known one; the Hangul and Khmer fillers are
// default-ignorable already and are listed so the intent survives a Unicode
// table change.
func isBlankLookalike(r rune) bool {
	switch r {
	case 0x2800, // BRAILLE PATTERN BLANK
		0x115F, 0x1160, 0x3164, 0xFFA0, // Hangul fillers
		0x17B4, 0x17B5: // Khmer inherent vowels
		return true
	}
	return false
}
