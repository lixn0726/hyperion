package termui

import (
	"strings"
)

// RenderMarkdown renders lightweight Markdown (headings, fenced code blocks,
// bullet & numbered lists with hanging indent, horizontal rules, blockquotes,
// inline code, bold, italic) wrapped strictly to width display columns.
func RenderMarkdown(src string, width int, theme Theme) []string {
	if src == "" {
		return nil
	}
	if width <= 0 {
		width = defaultCols
	}

	src = strings.ReplaceAll(src, "\r\n", "\n")
	src = expandTabs(src)
	rawLines := strings.Split(src, "\n")

	var out []string
	inCode := false
	fenceChar := byte(0)
	fenceCount := 0
	blankRun := 0

	for _, line := range rawLines {
		trimmed := strings.TrimSpace(line)

		if inCode {
			if isClosingFence(trimmed, fenceChar, fenceCount) {
				inCode = false
				fenceChar = 0
				fenceCount = 0
				continue
			}
			out = append(out, renderCodeLine(line, width, theme)...)
			blankRun = 0
			continue
		}

		if fc, fLen, lang, ok := parseOpeningFence(trimmed); ok {
			inCode = true
			fenceChar = fc
			fenceCount = fLen
			blankRun = 0
			if lang != "" {
				label := theme.Muted + "  " + lang + theme.Reset
				out = append(out, TruncateToWidth(label, width, ""))
			}
			continue
		}

		if trimmed == "" {
			blankRun++
			if blankRun <= 1 && len(out) > 0 {
				out = append(out, "")
			}
			continue
		}
		blankRun = 0

		if isHorizontalRule(trimmed) {
			out = append(out, theme.Muted+strings.Repeat("─", width)+theme.Reset)
			continue
		}

		if level, text, ok := parseHeading(line); ok {
			out = append(out, renderHeading(level, text, width, theme)...)
			continue
		}

		if quote, ok := parseBlockquote(line); ok {
			out = append(out, renderBlockquote(quote, width, theme)...)
			continue
		}

		if indent, body, ok := parseBulletList(line); ok {
			out = append(out, renderListItem(indent, "•", body, width, theme)...)
			continue
		}

		if indent, marker, body, ok := parseNumberedList(line); ok {
			out = append(out, renderListItem(indent, marker, body, width, theme)...)
			continue
		}

		styled := renderInlineMarkdown(line, theme, "")
		out = append(out, WrapText(styled, width)...)
	}

	return out
}

func parseOpeningFence(trimmed string) (char byte, count int, lang string, ok bool) {
	if len(trimmed) < 3 {
		return 0, 0, "", false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, "", false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, "", false
	}
	rest := strings.TrimSpace(trimmed[n:])
	// Backtick info strings cannot contain backticks (CommonMark rule).
	if ch == '`' && strings.ContainsRune(rest, '`') {
		return 0, 0, "", false
	}
	if fields := strings.Fields(rest); len(fields) > 0 {
		lang = fields[0]
	}
	return ch, n, lang, true
}

func isClosingFence(trimmed string, ch byte, minCount int) bool {
	if len(trimmed) < minCount {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != ch {
			return false
		}
	}
	return true
}

func renderCodeLine(line string, width int, theme Theme) []string {
	const indent = "  "
	indentW := len(indent)
	if width <= indentW {
		wrapped := WrapPlainText(line, width)
		for i, w := range wrapped {
			wrapped[i] = theme.CodeBlockFg + w + theme.Reset
		}
		return wrapped
	}

	codeWidth := width - indentW
	wrapped := WrapPlainText(line, codeWidth)
	out := make([]string, len(wrapped))
	for i, seg := range wrapped {
		out[i] = indent + theme.CodeBlockFg + seg + theme.Reset
	}
	return out
}

func isHorizontalRule(trimmed string) bool {
	if len(trimmed) < 3 {
		return false
	}
	var ch rune
	count := 0
	for _, r := range trimmed {
		if r == ' ' {
			continue
		}
		if r != '-' && r != '*' && r != '_' {
			return false
		}
		if ch == 0 {
			ch = r
		} else if r != ch {
			return false
		}
		count++
	}
	return count >= 3
}

func parseHeading(line string) (level int, text string, ok bool) {
	trimmed := strings.TrimLeft(line, " ")
	n := 0
	for n < len(trimmed) && n < 6 && trimmed[n] == '#' {
		n++
	}
	if n == 0 || n >= len(trimmed) || trimmed[n] != ' ' {
		return 0, "", false
	}
	body := strings.TrimSpace(trimmed[n+1:])
	// Strip optional trailing closing #'s.
	body = strings.TrimRight(body, " ")
	if trimmedHash := strings.TrimRight(body, "#"); len(trimmedHash) < len(body) && strings.HasSuffix(trimmedHash, " ") {
		body = strings.TrimRight(trimmedHash, " ")
	}
	return n, body, true
}

func renderHeading(level int, text string, width int, theme Theme) []string {
	baseStyle := theme.Heading
	if level >= 3 {
		baseStyle = theme.Bold + theme.Accent
	}
	styled := baseStyle + renderInlineMarkdown(text, theme, baseStyle) + theme.Reset
	return WrapText(styled, width)
}

func parseBlockquote(line string) (string, bool) {
	trimmed := strings.TrimLeft(line, " ")
	if !strings.HasPrefix(trimmed, ">") {
		return "", false
	}
	rest := trimmed[1:]
	if strings.HasPrefix(rest, " ") {
		rest = rest[1:]
	}
	return rest, true
}

func renderBlockquote(text string, width int, theme Theme) []string {
	const prefixVisWidth = 2
	prefix := theme.Muted + "│ " + theme.Reset
	if width <= prefixVisWidth {
		return WrapText(theme.Muted+text+theme.Reset, width)
	}
	baseStyle := theme.Italic + theme.Muted
	styled := baseStyle + renderInlineMarkdown(text, theme, baseStyle) + theme.Reset
	wrapped := WrapText(styled, width-prefixVisWidth)
	for i, w := range wrapped {
		wrapped[i] = prefix + w
	}
	return wrapped
}

func parseBulletList(line string) (indent string, body string, ok bool) {
	i := 0
	for i < len(line) && line[i] == ' ' {
		i++
	}
	if i+1 >= len(line) {
		return "", "", false
	}
	ch := line[i]
	if (ch == '-' || ch == '*' || ch == '+') && line[i+1] == ' ' {
		return line[:i], line[i+2:], true
	}
	return "", "", false
}

func parseNumberedList(line string) (indent, marker, body string, ok bool) {
	i := 0
	for i < len(line) && line[i] == ' ' {
		i++
	}
	digitStart := i
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	if i == digitStart || i+1 >= len(line) {
		return "", "", "", false
	}
	if (line[i] == '.' || line[i] == ')') && line[i+1] == ' ' {
		return line[:digitStart], line[digitStart : i+1], line[i+2:], true
	}
	return "", "", "", false
}

func renderListItem(indent, marker, body string, width int, theme Theme) []string {
	// Cap deep indentation so body always keeps usable column space.
	maxIndent := max(0, width/2-VisibleWidth(marker)-2)
	if len(indent) > maxIndent {
		indent = indent[:maxIndent]
	}

	firstPrefix := indent + theme.Accent + marker + theme.Reset + " "
	prefixW := VisibleWidth(indent) + VisibleWidth(marker) + 1
	if width <= prefixW {
		styled := renderInlineMarkdown(marker+" "+body, theme, "")
		return WrapText(styled, width)
	}

	hangingIndent := strings.Repeat(" ", prefixW)
	styled := renderInlineMarkdown(body, theme, "")
	wrapped := WrapText(styled, width-prefixW)
	out := make([]string, len(wrapped))
	for i, w := range wrapped {
		if i == 0 {
			out[i] = firstPrefix + w
		} else {
			out[i] = hangingIndent + w
		}
	}
	return out
}

// renderInlineMarkdown converts inline `code`, **bold**, *italic*, and [label](url)
// into ANSI-styled text, reapplying outerStyle after inner resets.
func renderInlineMarkdown(s string, theme Theme, outerStyle string) string {
	var b strings.Builder
	b.Grow(len(s) + 16)
	resetToOuter := theme.Reset + outerStyle

	for i := 0; i < len(s); {
		// Backslash escape for punctuation.
		if s[i] == '\\' && i+1 < len(s) && isEscapableMarkdownChar(s[i+1]) {
			b.WriteByte(s[i+1])
			i += 2
			continue
		}

		// Inline code span (`...` or ``...``).
		if s[i] == '`' {
			ticks := 0
			for i+ticks < len(s) && s[i+ticks] == '`' {
				ticks++
			}
			delim := s[i : i+ticks]
			if end := strings.Index(s[i+ticks:], delim); end > 0 {
				code := s[i+ticks : i+ticks+end]
				if ticks > 1 && len(code) >= 2 && code[0] == ' ' && code[len(code)-1] == ' ' {
					code = code[1 : len(code)-1]
				}
				b.WriteString(theme.CodeInline)
				b.WriteString(code)
				b.WriteString(resetToOuter)
				i = i + ticks + end + ticks
				continue
			}
			b.WriteString(delim)
			i += ticks
			continue
		}

		// Bold (**...**).
		if strings.HasPrefix(s[i:], "**") {
			if end := findClosingBold(s, i+2); end > i+2 {
				inner := renderInlineMarkdown(s[i+2:end], theme, outerStyle+theme.Bold)
				b.WriteString(theme.Bold)
				b.WriteString(inner)
				b.WriteString(resetToOuter)
				i = end + 2
				continue
			}
		}

		// Italic (*...*), requiring non-space inner boundary so "2 * 3" stays literal.
		if s[i] == '*' && (i+1 >= len(s) || s[i+1] != '*') {
			if end := findClosingItalic(s, i+1); end > i+1 {
				inner := renderInlineMarkdown(s[i+1:end], theme, outerStyle+theme.Italic)
				b.WriteString(theme.Italic)
				b.WriteString(inner)
				b.WriteString(resetToOuter)
				i = end + 1
				continue
			}
		}

		// Markdown link: [label](url).
		if s[i] == '[' {
			if label, url, nextIdx, ok := parseInlineLink(s, i); ok {
				b.WriteString(theme.Accent)
				b.WriteString(label)
				b.WriteString(resetToOuter)
				if url != "" && url != label {
					b.WriteString(" ")
					b.WriteString(theme.Muted)
					b.WriteString("(")
					b.WriteString(url)
					b.WriteString(")")
					b.WriteString(resetToOuter)
				}
				i = nextIdx
				continue
			}
		}

		b.WriteByte(s[i])
		i++
	}

	return b.String()
}

func isEscapableMarkdownChar(c byte) bool {
	switch c {
	case '\\', '`', '*', '_', '[', ']', '(', ')', '#', '+', '-', '.', '!':
		return true
	}
	return false
}

func findClosingBold(s string, start int) int {
	if start >= len(s) || s[start] == ' ' {
		return -1
	}
	for j := start; j+1 < len(s); j++ {
		if s[j] == '\\' {
			j++
			continue
		}
		if s[j] == '`' {
			if closeTick := strings.IndexByte(s[j+1:], '`'); closeTick >= 0 {
				j += closeTick + 1
				continue
			}
		}
		if s[j] == '*' && s[j+1] == '*' && j > start && s[j-1] != ' ' {
			return j
		}
	}
	return -1
}

func findClosingItalic(s string, start int) int {
	if start >= len(s) || s[start] == ' ' {
		return -1
	}
	for j := start; j < len(s); j++ {
		if s[j] == '\\' {
			j++
			continue
		}
		if s[j] == '`' {
			if closeTick := strings.IndexByte(s[j+1:], '`'); closeTick >= 0 {
				j += closeTick + 1
				continue
			}
		}
		if s[j] == '*' {
			if j+1 < len(s) && s[j+1] == '*' {
				j++
				continue
			}
			if j > start && s[j-1] != ' ' {
				return j
			}
		}
	}
	return -1
}

func parseInlineLink(s string, start int) (label, url string, nextIdx int, ok bool) {
	closeBracket := strings.IndexByte(s[start+1:], ']')
	if closeBracket <= 0 {
		return "", "", 0, false
	}
	bracketPos := start + 1 + closeBracket
	if bracketPos+1 >= len(s) || s[bracketPos+1] != '(' {
		return "", "", 0, false
	}
	closeParen := strings.IndexByte(s[bracketPos+2:], ')')
	if closeParen < 0 {
		return "", "", 0, false
	}
	parenPos := bracketPos + 2 + closeParen
	return s[start+1 : bracketPos], s[bracketPos+2 : parenPos], parenPos + 1, true
}
