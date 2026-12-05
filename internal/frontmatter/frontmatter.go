// Package frontmatter parses YAML frontmatter metadata (name, description) and
// body text from markdown skill documents.
package frontmatter

import (
	"strconv"
	"strings"
)

// ParseSkill extracts top-level name and description fields along with the
// remaining markdown body from YAML frontmatter delimited by "---" lines.
// It supports single-line plain scalars, single/double quoted scalars (with
// multi-line continuation), inline comments, and block scalars (>, >-, |, |-, |+).
// When no valid closing frontmatter fence is found, name and description are
// empty and body is the BOM-trimmed input.
func ParseSkill(raw string) (name, description, body string) {
	trimmedRaw := strings.TrimPrefix(raw, "\ufeff")
	normalized := strings.ReplaceAll(trimmedRaw, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	if len(lines) < 3 || strings.TrimSpace(lines[0]) != "---" {
		return "", "", trimmedRaw
	}

	endIdx := -1
	for i := 1; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "---" || trimmed == "..." {
			endIdx = i
			break
		}
	}
	if endIdx < 0 {
		return "", "", trimmedRaw
	}

	fm := lines[1:endIdx]
	for i := 0; i < len(fm); i++ {
		line := fm[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		// Skip nested YAML keys or list items.
		if line[0] == ' ' || line[0] == '\t' {
			continue
		}

		rawKey, rawVal, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(rawKey))
		valStr := strings.TrimSpace(rawVal)

		var parsed string
		if blockStyle, isBlock := parseBlockScalarHeader(valStr); isBlock {
			parsed, i = consumeBlockScalar(fm, i, blockStyle)
		} else if key == "name" || key == "description" {
			parsed, i = consumeScalar(fm, i, valStr)
		}

		switch key {
		case "name":
			name = strings.TrimSpace(parsed)
		case "description":
			description = strings.TrimSpace(parsed)
		}
	}
	body = strings.Join(lines[endIdx+1:], "\n")
	return name, description, body
}

type blockStyle struct {
	folded bool
	chomp  byte // '-', '+', or 0 (clip)
}

func parseBlockScalarHeader(val string) (blockStyle, bool) {
	if val == "" || (val[0] != '>' && val[0] != '|') {
		return blockStyle{}, false
	}
	style := blockStyle{folded: val[0] == '>'}
	rest := val[1:]
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		switch {
		case c == '-' || c == '+':
			style.chomp = c
		case c >= '1' && c <= '9':
			// explicit indentation indicator
		case c == ' ' || c == '\t':
			tail := strings.TrimSpace(rest[i:])
			if tail == "" || strings.HasPrefix(tail, "#") {
				return style, true
			}
			return blockStyle{}, false
		default:
			return blockStyle{}, false
		}
	}
	return style, true
}

func consumeBlockScalar(lines []string, headerIdx int, style blockStyle) (string, int) {
	baseIndent := -1
	var rawBlock []string
	i := headerIdx + 1

	for ; i < len(lines); i++ {
		line := lines[i]
		if strings.TrimSpace(line) == "" {
			rawBlock = append(rawBlock, "")
			continue
		}
		indent := countLeadingSpaces(line)
		if indent == 0 {
			break
		}
		if baseIndent < 0 {
			baseIndent = indent
		}
		if indent < baseIndent {
			break
		}
		rawBlock = append(rawBlock, stripIndent(line, baseIndent))
	}

	if style.chomp != '+' {
		for len(rawBlock) > 0 && rawBlock[len(rawBlock)-1] == "" {
			rawBlock = rawBlock[:len(rawBlock)-1]
		}
	}

	lastConsumed := i - 1
	if len(rawBlock) == 0 {
		return "", lastConsumed
	}
	if !style.folded {
		return strings.Join(rawBlock, "\n"), lastConsumed
	}
	return foldBlockLines(rawBlock), lastConsumed
}

func foldBlockLines(lines []string) string {
	var b strings.Builder
	prevWasBlank := false
	for idx, line := range lines {
		if line == "" {
			if idx > 0 {
				b.WriteByte('\n')
			}
			prevWasBlank = true
			continue
		}
		if idx > 0 && !prevWasBlank {
			b.WriteByte(' ')
		}
		b.WriteString(line)
		prevWasBlank = false
	}
	return b.String()
}

func consumeScalar(lines []string, lineIdx int, val string) (string, int) {
	if val == "" {
		return "", lineIdx
	}

	if strings.HasPrefix(val, `"`) {
		buf := val
		i := lineIdx
		for !isClosedDoubleQuoted(buf) && i+1 < len(lines) {
			i++
			buf += " " + strings.TrimSpace(lines[i])
		}
		return unquoteDouble(buf), i
	}

	if strings.HasPrefix(val, `'`) {
		buf := val
		i := lineIdx
		for !isClosedSingleQuoted(buf) && i+1 < len(lines) {
			i++
			buf += " " + strings.TrimSpace(lines[i])
		}
		return unquoteSingle(buf), i
	}

	parts := []string{stripInlineComment(val)}
	i := lineIdx
	for i+1 < len(lines) {
		next := lines[i+1]
		if strings.TrimSpace(next) == "" {
			break
		}
		if countLeadingSpaces(next) == 0 {
			break
		}
		parts = append(parts, stripInlineComment(strings.TrimSpace(next)))
		i++
	}
	return strings.Join(parts, " "), i
}

func isClosedDoubleQuoted(s string) bool {
	if len(s) < 2 || s[0] != '"' {
		return false
	}
	escaped := false
	for i := 1; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		if s[i] == '\\' {
			escaped = true
			continue
		}
		if s[i] == '"' {
			tail := strings.TrimSpace(s[i+1:])
			return tail == "" || strings.HasPrefix(tail, "#")
		}
	}
	return false
}

func unquoteDouble(s string) string {
	end := -1
	escaped := false
	for i := 1; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		if s[i] == '\\' {
			escaped = true
			continue
		}
		if s[i] == '"' {
			end = i
			break
		}
	}
	if end < 0 {
		return strings.TrimPrefix(s, `"`)
	}
	quoted := s[:end+1]
	if unquoted, err := strconv.Unquote(quoted); err == nil {
		return unquoted
	}
	return quoted[1 : len(quoted)-1]
}

func isClosedSingleQuoted(s string) bool {
	if len(s) < 2 || s[0] != '\'' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] != '\'' {
			continue
		}
		if i+1 < len(s) && s[i+1] == '\'' {
			i++
			continue
		}
		tail := strings.TrimSpace(s[i+1:])
		return tail == "" || strings.HasPrefix(tail, "#")
	}
	return false
}

func unquoteSingle(s string) string {
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		if s[i] == '\'' {
			if i+1 < len(s) && s[i+1] == '\'' {
				b.WriteByte('\'')
				i++
				continue
			}
			return b.String()
		}
		b.WriteByte(s[i])
	}
	return strings.TrimPrefix(s, `'`)
}

func stripInlineComment(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] == '#' && i > 0 && (s[i-1] == ' ' || s[i-1] == '\t') {
			return strings.TrimSpace(s[:i])
		}
	}
	return strings.TrimSpace(s)
}

func countLeadingSpaces(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' {
			n++
		} else if s[i] == '\t' {
			n += 2
		} else {
			break
		}
	}
	return n
}

func stripIndent(s string, cols int) string {
	removed := 0
	idx := 0
	for idx < len(s) && removed < cols {
		if s[idx] == ' ' {
			removed++
			idx++
		} else if s[idx] == '\t' {
			removed += 2
			idx++
		} else {
			break
		}
	}
	return s[idx:]
}
