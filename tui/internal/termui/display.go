package termui

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	ansiReset   = "\x1b[0m"
	tabSpaces   = "    "
	tabColWidth = 4
)

type runeRange struct {
	lo, hi rune
}

// wideRanges covers East-Asian Wide / Fullwidth runes and standard wide emoji blocks
// matching macOS terminals (Ghostty, iTerm2, WezTerm, Kitty, Terminal.app).
// Kept sorted for binary search.
var wideRanges = []runeRange{
	{0x1100, 0x115F},   // Hangul Jamo init consonants
	{0x231A, 0x231B},   // Watch, Hourglass
	{0x2329, 0x232A},   // Left/Right-pointing Angle Bracket
	{0x23E9, 0x23EC},   // Media playback arrows
	{0x23F0, 0x23F0},   // Alarm clock
	{0x23F3, 0x23F3},   // Hourglass flowing sand
	{0x25FD, 0x25FE},   // Medium small squares
	{0x2614, 0x2615},   // Umbrella, Hot beverage
	{0x2648, 0x2653},   // Zodiac
	{0x267F, 0x267F},   // Wheelchair
	{0x2693, 0x2693},   // Anchor
	{0x26A1, 0x26A1},   // High voltage
	{0x26AA, 0x26AB},   // White/Black circle
	{0x26BD, 0x26BE},   // Soccer, Baseball
	{0x26C4, 0x26C5},   // Snowman, Sun behind cloud
	{0x26CE, 0x26CE},   // Ophiuchus
	{0x26D4, 0x26D4},   // No entry
	{0x26EA, 0x26EA},   // Church
	{0x26F2, 0x26F3},   // Fountain, Golf
	{0x26F5, 0x26F5},   // Sailboat
	{0x26FA, 0x26FA},   // Tent
	{0x26FD, 0x26FD},   // Fuel pump
	{0x2705, 0x2705},   // White heavy check mark
	{0x270A, 0x270B},   // Raised fist/hand
	{0x2728, 0x2728},   // Sparkles
	{0x274C, 0x274C},   // Cross mark
	{0x274E, 0x274E},   // Negative squared cross mark
	{0x2753, 0x2755},   // Question/Exclamation ornaments
	{0x2757, 0x2757},   // Heavy exclamation mark
	{0x2795, 0x2797},   // Heavy plus/minus/division
	{0x27B0, 0x27B0},   // Curly loop
	{0x27BF, 0x27BF},   // Double curly loop
	{0x2B1B, 0x2B1C},   // Black/White large square
	{0x2B50, 0x2B50},   // Star
	{0x2B55, 0x2B55},   // Heavy large circle
	{0x2E80, 0x2EFF},   // CJK Radicals Supplement
	{0x2F00, 0x2FDF},   // Kangxi Radicals
	{0x2FF0, 0x2FFF},   // Ideographic Description Characters
	{0x3000, 0x303E},   // CJK Symbols and Punctuation (excluding U+303F halfwidth fill)
	{0x3040, 0x309F},   // Hiragana
	{0x30A0, 0x30FF},   // Katakana
	{0x3100, 0x312F},   // Bopomofo
	{0x3130, 0x318F},   // Hangul Compatibility Jamo
	{0x3190, 0x31EF},   // Kanbun, Bopomofo Extended, CJK Strokes
	{0x31F0, 0x321E},   // Katakana Phonetic Extensions, Enclosed CJK
	{0x3220, 0x32FF},   // Enclosed CJK Letters and Months
	{0x3300, 0x33FF},   // CJK Compatibility
	{0x3400, 0x4DBF},   // CJK Unified Ideographs Extension A
	{0x4E00, 0x9FFF},   // CJK Unified Ideographs
	{0xA000, 0xA4CF},   // Yi Syllables & Radicals
	{0xA960, 0xA97C},   // Hangul Jamo Extended-A
	{0xAC00, 0xD7A3},   // Hangul Syllables
	{0xF900, 0xFAFF},   // CJK Compatibility Ideographs
	{0xFE10, 0xFE19},   // Vertical Forms
	{0xFE30, 0xFE6B},   // CJK Compatibility Forms & Small Form Variants
	{0xFF01, 0xFF60},   // Fullwidth ASCII variants
	{0xFFE0, 0xFFE6},   // Fullwidth Symbol variants
	{0x16FE0, 0x16FE4}, // Ideographic Symbols and Punctuation
	{0x16FF0, 0x16FF1}, // Vietnamese Alternate Reading Marks
	{0x17000, 0x187F7}, // Tangut
	{0x18800, 0x18CD5}, // Tangut Components & Khitan Small Script
	{0x18D00, 0x18D08}, // Tangut Supplement
	{0x1AFF0, 0x1B2FF}, // Kana Extended / Nushu
	{0x1F004, 0x1F004}, // Mahjong Red Dragon
	{0x1F0CF, 0x1F0CF}, // Playing Card Black Joker
	{0x1F18E, 0x1F18E}, // Negative Squared AB
	{0x1F191, 0x1F19A}, // Squared CL..VS
	{0x1F200, 0x1F2FF}, // Enclosed Ideographic Supplement
	{0x1F300, 0x1F64F}, // Misc Symbols & Pictographs, Emoticons
	{0x1F680, 0x1F6FF}, // Transport & Map Symbols
	{0x1F7E0, 0x1F7EB}, // Colored Geometric Circles & Squares
	{0x1F7F0, 0x1F7F0}, // Heavy Equals Sign
	{0x1F900, 0x1F9FF}, // Supplemental Symbols & Pictographs
	{0x1FA70, 0x1FAFF}, // Symbols & Pictographs Extended-A
	{0x20000, 0x2FFFD}, // CJK Extensions B-F & SIP
	{0x30000, 0x3FFFD}, // CJK Extensions G-I & TIP
}

func inRuneRanges(r rune, ranges []runeRange) bool {
	lo, hi := 0, len(ranges)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if r < ranges[mid].lo {
			hi = mid
		} else if r > ranges[mid].hi {
			lo = mid + 1
		} else {
			return true
		}
	}
	return false
}

// RuneWidth returns the terminal cell width (0, 1, 2, or 4 for '\t') of r.
func RuneWidth(r rune) int {
	if r == '\t' {
		return tabColWidth
	}
	if r >= 0x20 && r < 0x7f {
		return 1
	}
	if r < 0x20 || (r >= 0x7f && r < 0xa0) {
		return 0
	}
	// Hangul Jamo medial vowels and trailing consonants have zero advance width.
	if (r >= 0x1160 && r <= 0x11FF) || (r >= 0xD7B0 && r <= 0xD7FF) {
		return 0
	}
	// Combining marks, enclosing marks, format characters (including ZWJ, ZWNJ,
	// variation selectors U+FE00..U+FE0F and U+E0100..U+E01EF).
	if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
		return 0
	}
	if inRuneRanges(r, wideRanges) {
		return 2
	}
	return 1
}

// ansiSeqLen returns the byte length of an ANSI escape sequence starting at s[i],
// or 0 if s[i] is not ESC (0x1b).
func ansiSeqLen(s string, i int) int {
	if i >= len(s) || s[i] != '\x1b' {
		return 0
	}
	n := len(s)
	if i+1 >= n {
		return 1
	}
	switch s[i+1] {
	case '[': // CSI: ESC [ params intermediates final
		j := i + 2
		for j < n && s[j] >= 0x30 && s[j] <= 0x3f {
			j++
		}
		for j < n && s[j] >= 0x20 && s[j] <= 0x2f {
			j++
		}
		if j < n && s[j] >= 0x40 && s[j] <= 0x7e {
			return j + 1 - i
		}
		return j - i
	case ']': // OSC: ESC ] ... (BEL | ST)
		j := i + 2
		for j < n {
			if s[j] == '\x07' {
				return j + 1 - i
			}
			if s[j] == '\x1b' && j+1 < n && s[j+1] == '\\' {
				return j + 2 - i
			}
			j++
		}
		return n - i
	case 'P', 'X', '^', '_': // DCS, SOS, PM, APC: terminated by ST (ESC \)
		j := i + 2
		for j < n {
			if s[j] == '\x1b' && j+1 < n && s[j+1] == '\\' {
				return j + 2 - i
			}
			j++
		}
		return n - i
	default: // 2-byte ESC sequence or intermediate bytes + final byte
		j := i + 1
		for j < n && s[j] >= 0x20 && s[j] <= 0x2f {
			j++
		}
		if j < n && s[j] >= 0x30 && s[j] <= 0x7e {
			return j + 1 - i
		}
		return 2
	}
}

// StripANSI removes ANSI CSI, OSC, DCS, and ESC control sequences from s.
func StripANSI(s string) string {
	if !strings.ContainsRune(s, '\x1b') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if seqLen := ansiSeqLen(s, i); seqLen > 0 {
			i += seqLen
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

// VisibleWidth returns the display column width of s, ignoring ANSI escape sequences.
func VisibleWidth(s string) int {
	width := 0
	for i := 0; i < len(s); {
		if seqLen := ansiSeqLen(s, i); seqLen > 0 {
			i += seqLen
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		width += RuneWidth(r)
		i += size
	}
	return width
}

func expandTabs(s string) string {
	if !strings.ContainsRune(s, '\t') {
		return s
	}
	return strings.ReplaceAll(s, "\t", tabSpaces)
}

// TruncateToWidth truncates s so its visible display width never exceeds maxWidth,
// appending ellipsis when truncated and resetting ANSI attributes if escape codes were present.
func TruncateToWidth(s string, maxWidth int, ellipsis string) string {
	if maxWidth <= 0 {
		return ""
	}
	s = expandTabs(s)
	if VisibleWidth(s) <= maxWidth {
		return s
	}

	ellipsis = expandTabs(ellipsis)
	ellWidth := VisibleWidth(ellipsis)
	if ellWidth >= maxWidth {
		return TruncateToWidth(ellipsis, maxWidth, "")
	}

	budget := maxWidth - ellWidth
	var b strings.Builder
	b.Grow(len(s))

	used := 0
	hasANSI := false
	for i := 0; i < len(s); {
		if seqLen := ansiSeqLen(s, i); seqLen > 0 {
			b.WriteString(s[i : i+seqLen])
			hasANSI = true
			i += seqLen
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		rw := RuneWidth(r)
		if rw > 0 && used+rw > budget {
			break
		}
		b.WriteString(s[i : i+size])
		used += rw
		i += size
	}

	b.WriteString(ellipsis)
	if hasANSI || strings.ContainsRune(ellipsis, '\x1b') {
		b.WriteString(ansiReset)
	}
	return b.String()
}

// PadRight pads s with trailing spaces until its visible width reaches width.
func PadRight(s string, width int) string {
	vis := VisibleWidth(s)
	if vis >= width {
		return s
	}
	return s + strings.Repeat(" ", width-vis)
}

// WrapPlainText wraps plain editor/input text into visual lines with deterministic
// rune-boundary wrapping. Logical lines are separated by '\n'.
func WrapPlainText(s string, width int) []string {
	if width <= 0 {
		width = 1
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	logical := strings.Split(s, "\n")
	out := make([]string, 0, len(logical))

	for _, line := range logical {
		if line == "" {
			out = append(out, "")
			continue
		}
		var cur strings.Builder
		curWidth := 0
		for _, r := range line {
			rw := RuneWidth(r)
			if curWidth > 0 && curWidth+rw > width {
				out = append(out, cur.String())
				cur.Reset()
				curWidth = 0
			}
			cur.WriteRune(r)
			curWidth += rw
		}
		out = append(out, cur.String())
	}
	return out
}

type styledToken struct {
	text  string // raw text (including inline ANSI escapes)
	width int
	space bool
	wide  bool
}

// WrapText wraps ANSI-styled text to at most width display columns per line,
// preserving active SGR styles across wrapped lines and breaking on word boundaries
// for Latin text and rune boundaries for CJK/wide runes or overlong words.
func WrapText(s string, width int) []string {
	if width <= 0 {
		width = 1
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = expandTabs(s)
	logical := strings.Split(s, "\n")
	out := make([]string, 0, len(logical))

	for _, line := range logical {
		out = append(out, wrapStyledLine(line, width)...)
	}
	return out
}

func isSGRReset(seq string) bool {
	return seq == "\x1b[m" || seq == "\x1b[0m"
}

func isSGRSeq(seq string) bool {
	return len(seq) >= 3 && seq[0] == '\x1b' && seq[1] == '[' && seq[len(seq)-1] == 'm'
}

func updateSGRState(active, seq string) string {
	if !isSGRSeq(seq) {
		return active
	}
	if isSGRReset(seq) {
		return ""
	}
	return active + seq
}

func wrapStyledLine(line string, width int) []string {
	if line == "" {
		return []string{""}
	}
	if VisibleWidth(line) <= width {
		return []string{line}
	}

	tokens := tokenizeStyled(line)
	var out []string
	var cur strings.Builder
	curWidth := 0
	activeSGR := ""
	atLineStart := true

	flushLine := func() {
		if activeSGR != "" {
			cur.WriteString(ansiReset)
		}
		out = append(out, cur.String())
		cur.Reset()
		curWidth = 0
		atLineStart = true
		if activeSGR != "" {
			cur.WriteString(activeSGR)
		}
	}

	appendRawWithSGR := func(raw string) {
		for i := 0; i < len(raw); {
			if seqLen := ansiSeqLen(raw, i); seqLen > 0 {
				seq := raw[i : i+seqLen]
				activeSGR = updateSGRState(activeSGR, seq)
				cur.WriteString(seq)
				i += seqLen
				continue
			}
			r, size := utf8.DecodeRuneInString(raw[i:])
			cur.WriteString(raw[i : i+size])
			curWidth += RuneWidth(r)
			i += size
		}
	}

	for _, tok := range tokens {
		if tok.width == 0 {
			// Pure ANSI escape(s) or zero-width combining marks.
			appendRawWithSGR(tok.text)
			continue
		}

		if tok.space {
			// Preserve leading indentation at start of the logical line, but drop
			// a breaking space that falls at the start of a wrapped continuation line.
			if atLineStart && len(out) > 0 {
				// Still apply any SGR codes carried inside the skipped space token.
				for i := 0; i < len(tok.text); {
					if seqLen := ansiSeqLen(tok.text, i); seqLen > 0 {
						seq := tok.text[i : i+seqLen]
						activeSGR = updateSGRState(activeSGR, seq)
						cur.WriteString(seq)
						i += seqLen
						continue
					}
					_, size := utf8.DecodeRuneInString(tok.text[i:])
					i += size
				}
				continue
			}
			if curWidth+tok.width > width {
				flushLine()
				continue
			}
			appendRawWithSGR(tok.text)
			atLineStart = false
			continue
		}

		// Non-space token (single wide rune or Latin word).
		if curWidth > 0 && curWidth+tok.width > width {
			flushLine()
		}

		// If the single token itself still exceeds width, break it at rune boundaries.
		if tok.width > width {
			for i := 0; i < len(tok.text); {
				if seqLen := ansiSeqLen(tok.text, i); seqLen > 0 {
					seq := tok.text[i : i+seqLen]
					activeSGR = updateSGRState(activeSGR, seq)
					cur.WriteString(seq)
					i += seqLen
					continue
				}
				r, size := utf8.DecodeRuneInString(tok.text[i:])
				rw := RuneWidth(r)
				if curWidth > 0 && curWidth+rw > width {
					flushLine()
				}
				cur.WriteString(tok.text[i : i+size])
				curWidth += rw
				atLineStart = false
				i += size
			}
			continue
		}

		appendRawWithSGR(tok.text)
		atLineStart = false
	}

	if curWidth > 0 || len(out) == 0 {
		if activeSGR != "" {
			cur.WriteString(ansiReset)
		}
		out = append(out, cur.String())
	}
	return out
}

func tokenizeStyled(line string) []styledToken {
	var tokens []styledToken
	var word strings.Builder
	wordWidth := 0

	flushWord := func() {
		if word.Len() > 0 {
			tokens = append(tokens, styledToken{
				text:  word.String(),
				width: wordWidth,
			})
			word.Reset()
			wordWidth = 0
		}
	}

	for i := 0; i < len(line); {
		if seqLen := ansiSeqLen(line, i); seqLen > 0 {
			seq := line[i : i+seqLen]
			if word.Len() > 0 {
				word.WriteString(seq)
			} else {
				tokens = append(tokens, styledToken{text: seq, width: 0})
			}
			i += seqLen
			continue
		}
		r, size := utf8.DecodeRuneInString(line[i:])
		rw := RuneWidth(r)
		switch {
		case r == ' ':
			flushWord()
			tokens = append(tokens, styledToken{
				text:  " ",
				width: 1,
				space: true,
			})
		case rw == 2:
			flushWord()
			// Attach any trailing zero-width combining marks to this wide rune.
			end := i + size
			for end < len(line) {
				if ansiSeqLen(line, end) > 0 {
					break
				}
				nr, ns := utf8.DecodeRuneInString(line[end:])
				if RuneWidth(nr) != 0 {
					break
				}
				end += ns
			}
			tokens = append(tokens, styledToken{
				text:  line[i:end],
				width: 2,
				wide:  true,
			})
			i = end
			continue
		default:
			word.WriteString(line[i : i+size])
			wordWidth += rw
		}
		i += size
	}
	flushWord()
	return tokens
}
