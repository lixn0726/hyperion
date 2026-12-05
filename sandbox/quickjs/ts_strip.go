package quickjs

import "strings"

// stripBasicTypeScript removes common lightweight TypeScript annotations
// (interface/type declarations, variable/parameter/return type annotations,
// and `as Type` assertions) while preserving strings, template literals,
// comments, line numbers, and valid JavaScript syntax.
func stripBasicTypeScript(src string) string {
	if !mightContainTypeScript(src) {
		return src
	}
	s := &tsStripper{src: src}
	s.run()
	return s.out.String()
}

func mightContainTypeScript(src string) bool {
	return strings.ContainsAny(src, ":<") ||
		strings.Contains(src, "interface ") ||
		strings.Contains(src, "type ") ||
		strings.Contains(src, " as ")
}

type tsStripper struct {
	src           string
	pos           int
	out           strings.Builder
	atStmtStart   bool
	lastSignificant byte
	lastWord      string
}

func (s *tsStripper) run() {
	s.out.Grow(len(s.src))
	s.atStmtStart = true

	for s.pos < len(s.src) {
		ch := s.src[s.pos]

		// Preserve single-line and multi-line comments verbatim.
		if ch == '/' && s.pos+1 < len(s.src) {
			next := s.src[s.pos+1]
			if next == '/' {
				s.copyLineComment()
				continue
			}
			if next == '*' {
				s.copyBlockComment()
				continue
			}
		}

		// Preserve string literals and template literals verbatim.
		if ch == '\'' || ch == '"' {
			s.copyQuotedString(ch)
			s.atStmtStart = false
			s.lastSignificant = ch
			s.lastWord = ""
			continue
		}
		if ch == '`' {
			s.copyTemplateLiteral()
			s.atStmtStart = false
			s.lastSignificant = '`'
			s.lastWord = ""
			continue
		}

		// Whitespace updates statement-start tracking on newlines.
		if isSpace(ch) {
			s.out.WriteByte(ch)
			if ch == '\n' {
				s.atStmtStart = true
			}
			s.pos++
			continue
		}

		// Identifiers and keywords.
		if isIdentStart(ch) {
			wordStart := s.pos
			word := s.scanIdent()

			if s.atStmtStart && word == "interface" && s.trySkipInterfaceDecl(wordStart) {
				s.atStmtStart = true
				s.lastWord = ""
				continue
			}
			if s.atStmtStart && word == "type" && s.trySkipTypeAlias(wordStart) {
				s.atStmtStart = true
				s.lastWord = ""
				continue
			}
			if word == "as" && isExprValueEnd(s.lastSignificant) && s.lastWord != "import" && s.lastWord != "export" && s.trySkipAsAssertion() {
				continue
			}

			s.out.WriteString(word)
			s.lastWord = word
			s.lastSignificant = word[len(word)-1]

			switch word {
			case "const", "let", "var":
				s.atStmtStart = false
				s.copyVarDeclWithStrippedType()
			case "function":
				s.atStmtStart = false
				s.copyFunctionSignature()
			case "export":
				// Keep statement start true so `export interface` / `export type` still strip cleanly.
				s.atStmtStart = true
			default:
				s.atStmtStart = false
			}
			continue
		}

		// Arrow function parameter lists: `(a: number, b?: string): boolean =>`
		if ch == '(' && s.tryCopyTypedArrowParams() {
			s.atStmtStart = false
			continue
		}

		s.out.WriteByte(ch)
		s.pos++
		s.lastSignificant = ch
		s.lastWord = ""
		s.atStmtStart = ch == ';' || ch == '{' || ch == '}'
	}
}

func (s *tsStripper) copyLineComment() {
	start := s.pos
	for s.pos < len(s.src) && s.src[s.pos] != '\n' {
		s.pos++
	}
	s.out.WriteString(s.src[start:s.pos])
}

func (s *tsStripper) copyBlockComment() {
	start := s.pos
	s.pos += 2
	for s.pos+1 < len(s.src) {
		if s.src[s.pos] == '*' && s.src[s.pos+1] == '/' {
			s.pos += 2
			break
		}
		s.pos++
	}
	s.out.WriteString(s.src[start:s.pos])
}

func (s *tsStripper) copyQuotedString(quote byte) {
	start := s.pos
	s.pos++
	for s.pos < len(s.src) {
		c := s.src[s.pos]
		if c == '\\' {
			s.pos += 2
			continue
		}
		s.pos++
		if c == quote {
			break
		}
	}
	if s.pos > len(s.src) {
		s.pos = len(s.src)
	}
	s.out.WriteString(s.src[start:s.pos])
}

func (s *tsStripper) copyTemplateLiteral() {
	start := s.pos
	s.pos++
	for s.pos < len(s.src) {
		c := s.src[s.pos]
		if c == '\\' {
			s.pos += 2
			continue
		}
		if c == '`' {
			s.pos++
			break
		}
		if c == '$' && s.pos+1 < len(s.src) && s.src[s.pos+1] == '{' {
			s.pos += 2
			depth := 1
			for s.pos < len(s.src) && depth > 0 {
				ic := s.src[s.pos]
				switch ic {
				case '\'', '"':
					s.pos = skipStringEnd(s.src, s.pos, ic)
				case '`':
					s.pos = skipTemplateEnd(s.src, s.pos)
				case '{':
					depth++
					s.pos++
				case '}':
					depth--
					s.pos++
				default:
					s.pos++
				}
			}
			continue
		}
		s.pos++
	}
	if s.pos > len(s.src) {
		s.pos = len(s.src)
	}
	s.out.WriteString(s.src[start:s.pos])
}

func (s *tsStripper) scanIdent() string {
	start := s.pos
	for s.pos < len(s.src) && isIdentPart(s.src[s.pos]) {
		s.pos++
	}
	return s.src[start:s.pos]
}

func (s *tsStripper) emitPreservedNewlines(start, end int) {
	for i := start; i < end; i++ {
		if s.src[i] == '\n' {
			s.out.WriteByte('\n')
		}
	}
}

func (s *tsStripper) trySkipInterfaceDecl(wordStart int) bool {
	p := skipHorizontalSpace(s.src, s.pos)
	if p >= len(s.src) || !isIdentStart(s.src[p]) {
		return false
	}
	for p < len(s.src) && isIdentPart(s.src[p]) {
		p++
	}
	p = skipWhitespaceAndComments(s.src, p)
	if p < len(s.src) && s.src[p] == '<' {
		p = skipBalanced(s.src, p, '<', '>')
		p = skipWhitespaceAndComments(s.src, p)
	}
	if hasWordAt(s.src, p, "extends") {
		p += len("extends")
		for p < len(s.src) && s.src[p] != '{' {
			if s.src[p] == '<' {
				p = skipBalanced(s.src, p, '<', '>')
				continue
			}
			p++
		}
	}
	if p >= len(s.src) || s.src[p] != '{' {
		return false
	}
	end := skipBalanced(s.src, p, '{', '}')
	s.emitPreservedNewlines(wordStart, end)
	s.pos = end
	return true
}

func (s *tsStripper) trySkipTypeAlias(wordStart int) bool {
	p := skipHorizontalSpace(s.src, s.pos)
	if p >= len(s.src) || !isIdentStart(s.src[p]) {
		return false
	}
	for p < len(s.src) && isIdentPart(s.src[p]) {
		p++
	}
	p = skipWhitespaceAndComments(s.src, p)
	if p < len(s.src) && s.src[p] == '<' {
		p = skipBalanced(s.src, p, '<', '>')
		p = skipWhitespaceAndComments(s.src, p)
	}
	if p >= len(s.src) || s.src[p] != '=' || (p+1 < len(s.src) && s.src[p+1] == '=') {
		return false
	}
	p++ // consume '='
	end := scanTypeExprEnd(s.src, p, typeStopStatement)
	if end < len(s.src) && s.src[end] == ';' {
		end++
	}
	s.emitPreservedNewlines(wordStart, end)
	s.pos = end
	return true
}

func (s *tsStripper) trySkipAsAssertion() bool {
	p := skipHorizontalSpace(s.src, s.pos)
	if p >= len(s.src) {
		return false
	}
	ch := s.src[p]
	if !isIdentStart(ch) && ch != '{' && ch != '(' && ch != '[' {
		return false
	}
	end := scanTypeExprEnd(s.src, p, typeStopAssertion)
	if end <= p {
		return false
	}
	s.emitPreservedNewlines(s.pos, end)
	s.pos = end
	return true
}

func (s *tsStripper) copyVarDeclWithStrippedType() {
	p := skipWhitespaceAndComments(s.src, s.pos)
	if p >= len(s.src) {
		return
	}
	// Copy whitespace between `const`/`let`/`var` and binding target.
	s.out.WriteString(s.src[s.pos:p])
	s.pos = p

	switch {
	case isIdentStart(s.src[s.pos]):
		ident := s.scanIdent()
		s.out.WriteString(ident)
	case s.src[s.pos] == '{':
		end := skipBalanced(s.src, s.pos, '{', '}')
		s.out.WriteString(s.src[s.pos:end])
		s.pos = end
	case s.src[s.pos] == '[':
		end := skipBalanced(s.src, s.pos, '[', ']')
		s.out.WriteString(s.src[s.pos:end])
		s.pos = end
	default:
		return
	}

	p = skipHorizontalSpace(s.src, s.pos)
	if p < len(s.src) && s.src[p] == '!' && p+1 < len(s.src) && s.src[p+1] == ':' {
		p++ // skip definite assignment `!`
	}
	if p >= len(s.src) || s.src[p] != ':' {
		return
	}
	end := scanTypeExprEnd(s.src, p+1, typeStopVarDecl)
	s.emitPreservedNewlines(s.pos, end)
	s.pos = end
}

func (s *tsStripper) copyFunctionSignature() {
	p := skipWhitespaceAndComments(s.src, s.pos)
	// Optional `*` for generator functions.
	if p < len(s.src) && s.src[p] == '*' {
		p++
		p = skipWhitespaceAndComments(s.src, p)
	}
	// Optional function name.
	if p < len(s.src) && isIdentStart(s.src[p]) {
		for p < len(s.src) && isIdentPart(s.src[p]) {
			p++
		}
	}
	s.out.WriteString(s.src[s.pos:p])
	s.pos = p

	// Optional generic type parameters `<T, U>`.
	p = skipWhitespaceAndComments(s.src, s.pos)
	if p < len(s.src) && s.src[p] == '<' {
		end := skipBalanced(s.src, p, '<', '>')
		s.emitPreservedNewlines(s.pos, end)
		s.pos = end
		p = skipWhitespaceAndComments(s.src, s.pos)
	}
	if p >= len(s.src) || s.src[p] != '(' {
		return
	}
	s.out.WriteString(s.src[s.pos:p])
	s.pos = p

	closeParen := skipBalanced(s.src, s.pos, '(', ')')
	s.out.WriteString(stripParamListTypes(s.src[s.pos:closeParen]))
	s.pos = closeParen

	// Optional return type annotation `: ReturnType` before `{`.
	p = skipWhitespaceAndComments(s.src, s.pos)
	if p < len(s.src) && s.src[p] == ':' {
		end := scanTypeExprEnd(s.src, p+1, typeStopFunctionReturn)
		s.emitPreservedNewlines(s.pos, end)
		s.pos = end
	}
}

func (s *tsStripper) tryCopyTypedArrowParams() bool {
	closeParen := skipBalanced(s.src, s.pos, '(', ')')
	if closeParen <= s.pos || closeParen > len(s.src) || s.src[closeParen-1] != ')' {
		return false
	}

	after := skipWhitespaceAndComments(s.src, closeParen)
	returnTypeEnd := closeParen
	hasReturnType := false
	if after < len(s.src) && s.src[after] == ':' {
		end := scanTypeExprEnd(s.src, after+1, typeStopArrowReturn)
		afterType := skipWhitespaceAndComments(s.src, end)
		if afterType+1 < len(s.src) && s.src[afterType] == '=' && s.src[afterType+1] == '>' {
			hasReturnType = true
			returnTypeEnd = end
			after = afterType
		} else {
			return false
		}
	}

	if !(after+1 < len(s.src) && s.src[after] == '=' && s.src[after+1] == '>') {
		return false
	}

	rawParams := s.src[s.pos:closeParen]
	strippedParams := stripParamListTypes(rawParams)
	if !hasReturnType && strippedParams == rawParams {
		return false
	}

	s.out.WriteString(strippedParams)
	if hasReturnType {
		s.emitPreservedNewlines(closeParen, returnTypeEnd)
		s.pos = returnTypeEnd
	} else {
		s.pos = closeParen
	}
	s.lastSignificant = ')'
	s.lastWord = ""
	return true
}

// stripParamListTypes strips `: Type` and optional `?` markers from a `(a: T, b?: U = 1)` list.
func stripParamListTypes(raw string) string {
	if len(raw) < 2 || raw[0] != '(' || raw[len(raw)-1] != ')' {
		return raw
	}
	inner := raw[1 : len(raw)-1]
	if !strings.ContainsAny(inner, ":?") {
		return raw
	}

	var out strings.Builder
	out.Grow(len(raw))
	out.WriteByte('(')

	i := 0
	for i < len(inner) {
		// Copy leading spaces, comments, `...`, or binding pattern.
		for i < len(inner) && isSpace(inner[i]) {
			out.WriteByte(inner[i])
			i++
		}
		if i >= len(inner) {
			break
		}
		if strings.HasPrefix(inner[i:], "...") {
			out.WriteString("...")
			i += 3
			for i < len(inner) && isSpace(inner[i]) {
				out.WriteByte(inner[i])
				i++
			}
		}

		// Copy parameter name or destructuring target.
		switch {
		case i < len(inner) && isIdentStart(inner[i]):
			start := i
			for i < len(inner) && isIdentPart(inner[i]) {
				i++
			}
			out.WriteString(inner[start:i])
		case i < len(inner) && (inner[i] == '{' || inner[i] == '['):
			openCh := inner[i]
			closeCh := byte('}')
			if openCh == '[' {
				closeCh = ']'
			}
			end := skipBalanced(inner, i, openCh, closeCh)
			out.WriteString(inner[i:end])
			i = end
		default:
			// Unrecognized token: bail out cleanly and return raw unchanged.
			return raw
		}

		// Skip optional `?` marker.
		p := skipHorizontalSpace(inner, i)
		if p < len(inner) && inner[p] == '?' {
			i = p + 1
			p = skipHorizontalSpace(inner, i)
		}

		// Strip `: Type` annotation up to `,` or `=`.
		if p < len(inner) && inner[p] == ':' {
			end := scanTypeExprEnd(inner, p+1, typeStopParam)
			for k := i; k < end; k++ {
				if inner[k] == '\n' {
					out.WriteByte('\n')
				}
			}
			i = end
		}

		// Copy optional default initializer `= expr` up to the next top-level `,`.
		p = skipWhitespaceAndComments(inner, i)
		if p < len(inner) && inner[p] == '=' {
			out.WriteString(inner[i:p])
			i = p
			depth := 0
			for i < len(inner) {
				c := inner[i]
				if c == '\'' || c == '"' {
					end := skipStringEnd(inner, i, c)
					out.WriteString(inner[i:end])
					i = end
					continue
				}
				if c == '`' {
					end := skipTemplateEnd(inner, i)
					out.WriteString(inner[i:end])
					i = end
					continue
				}
				if c == '(' || c == '[' || c == '{' {
					depth++
				} else if c == ')' || c == ']' || c == '}' {
					depth--
				} else if c == ',' && depth == 0 {
					break
				}
				out.WriteByte(c)
				i++
			}
		}

		// Copy comma separator if present.
		for i < len(inner) && isSpace(inner[i]) {
			out.WriteByte(inner[i])
			i++
		}
		if i < len(inner) && inner[i] == ',' {
			out.WriteByte(',')
			i++
		}
	}

	out.WriteByte(')')
	return out.String()
}

type typeStopMode int

const (
	typeStopStatement typeStopMode = iota
	typeStopVarDecl
	typeStopParam
	typeStopFunctionReturn
	typeStopArrowReturn
	typeStopAssertion
)

func scanTypeExprEnd(src string, start int, mode typeStopMode) int {
	p := start
	paren, brace, bracket, angle := 0, 0, 0, 0

	for p < len(src) {
		ch := src[p]
		if ch == '\'' || ch == '"' {
			p = skipStringEnd(src, p, ch)
			continue
		}
		if ch == '`' {
			p = skipTemplateEnd(src, p)
			continue
		}
		if ch == '/' && p+1 < len(src) {
			if src[p+1] == '/' {
				for p < len(src) && src[p] != '\n' {
					p++
				}
				continue
			}
			if src[p+1] == '*' {
				p += 2
				for p+1 < len(src) && !(src[p] == '*' && src[p+1] == '/') {
					p++
				}
				if p+1 < len(src) {
					p += 2
				}
				continue
			}
		}

		// Handle `=>` inside function types (e.g. `(x: string) => void`) vs arrow body.
		if ch == '=' && p+1 < len(src) && src[p+1] == '>' {
			if mode == typeStopArrowReturn && paren == 0 && brace == 0 && bracket == 0 && angle == 0 {
				return p
			}
			p += 2
			continue
		}

		atTop := paren == 0 && brace == 0 && bracket == 0 && angle == 0
		if atTop {
			switch mode {
			case typeStopStatement:
				if ch == ';' {
					return p
				}
				if ch == '\n' {
					next := skipWhitespaceAndComments(src, p+1)
					if next >= len(src) || (src[next] != '|' && src[next] != '&') {
						return p
					}
				}
			case typeStopVarDecl:
				if ch == '=' || ch == ';' || ch == '\n' {
					return p
				}
				if (hasWordAt(src, p, "in") || hasWordAt(src, p, "of")) && p > start && isSpace(src[p-1]) {
					return p
				}
			case typeStopParam:
				if ch == ',' || ch == '=' || ch == ')' {
					return p
				}
			case typeStopFunctionReturn:
				if ch == '{' || ch == ';' {
					return p
				}
			case typeStopArrowReturn:
				if ch == '{' || ch == ';' {
					return p
				}
			case typeStopAssertion:
				if ch == ';' || ch == ',' || ch == ')' || ch == ']' || ch == '}' || ch == '\n' ||
					ch == '?' || ch == ':' || ch == '+' || ch == '-' || ch == '*' || ch == '/' || ch == '=' ||
					(ch == '&' && p+1 < len(src) && src[p+1] == '&') ||
					(ch == '|' && p+1 < len(src) && src[p+1] == '|') {
					return p
				}
			}
		}

		switch ch {
		case '(':
			paren++
		case ')':
			if paren == 0 {
				return p
			}
			paren--
		case '{':
			brace++
		case '}':
			if brace == 0 {
				return p
			}
			brace--
		case '[':
			bracket++
		case ']':
			if bracket == 0 {
				return p
			}
			bracket--
		case '<':
			angle++
		case '>':
			if angle > 0 {
				angle--
			} else if mode == typeStopAssertion {
				return p
			}
		}
		p++
	}
	return p
}

func skipBalanced(src string, start int, openCh, closeCh byte) int {
	if start >= len(src) || src[start] != openCh {
		return start
	}
	depth := 0
	p := start
	for p < len(src) {
		c := src[p]
		if c == '\'' || c == '"' {
			p = skipStringEnd(src, p, c)
			continue
		}
		if c == '`' {
			p = skipTemplateEnd(src, p)
			continue
		}
		if c == '/' && p+1 < len(src) && src[p+1] == '/' {
			for p < len(src) && src[p] != '\n' {
				p++
			}
			continue
		}
		if c == '/' && p+1 < len(src) && src[p+1] == '*' {
			p += 2
			for p+1 < len(src) && !(src[p] == '*' && src[p+1] == '/') {
				p++
			}
			if p+1 < len(src) {
				p += 2
			}
			continue
		}
		// Skip `=>` when balancing `<...>` so `Foo<() => void>` doesn't close `>` prematurely.
		if openCh == '<' && c == '=' && p+1 < len(src) && src[p+1] == '>' {
			p += 2
			continue
		}
		if c == openCh {
			depth++
		} else if c == closeCh {
			depth--
			if depth == 0 {
				return p + 1
			}
		}
		p++
	}
	return p
}

func skipStringEnd(src string, start int, quote byte) int {
	p := start + 1
	for p < len(src) {
		if src[p] == '\\' {
			p += 2
			continue
		}
		if src[p] == quote {
			return p + 1
		}
		p++
	}
	return len(src)
}

func skipTemplateEnd(src string, start int) int {
	p := start + 1
	for p < len(src) {
		if src[p] == '\\' {
			p += 2
			continue
		}
		if src[p] == '`' {
			return p + 1
		}
		if src[p] == '$' && p+1 < len(src) && src[p+1] == '{' {
			p = skipBalanced(src, p+1, '{', '}')
			continue
		}
		p++
	}
	return len(src)
}

func skipHorizontalSpace(src string, p int) int {
	for p < len(src) && (src[p] == ' ' || src[p] == '\t' || src[p] == '\r') {
		p++
	}
	return p
}

func skipWhitespaceAndComments(src string, p int) int {
	for p < len(src) {
		if isSpace(src[p]) {
			p++
			continue
		}
		if src[p] == '/' && p+1 < len(src) && src[p+1] == '/' {
			for p < len(src) && src[p] != '\n' {
				p++
			}
			continue
		}
		if src[p] == '/' && p+1 < len(src) && src[p+1] == '*' {
			p += 2
			for p+1 < len(src) && !(src[p] == '*' && src[p+1] == '/') {
				p++
			}
			if p+1 < len(src) {
				p += 2
			}
			continue
		}
		break
	}
	return p
}

func hasWordAt(src string, pos int, word string) bool {
	if !strings.HasPrefix(src[pos:], word) {
		return false
	}
	end := pos + len(word)
	return end >= len(src) || !isIdentPart(src[end])
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == '$'
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}

func isExprValueEnd(c byte) bool {
	return isIdentPart(c) || c == ')' || c == ']' || c == '}' || c == '\'' || c == '"' || c == '`'
}
