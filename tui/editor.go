package tui

import (
	"fmt"
	"strings"
	"unicode"

	"hyperion/tui/internal/termui"
)

const (
	editorMinRows     = 3
	editorPadLeft     = 2
	autocompleteLimit = 5
)

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// CommandSpec describes a slash command for autocomplete and /help.
type CommandSpec struct {
	Name        string   // e.g. "/model"
	Aliases     []string // e.g. []string{"/sessions"}
	Usage       string   // e.g. "/model [query]"
	Description string
	NeedsArg    bool // append trailing space on autocomplete accept
}

// visualLine describes one display-wrapped row of Editor.runes.
type visualLine struct {
	start        int // inclusive rune index in Editor.runes
	end          int // exclusive rune index in Editor.runes (does not include trailing '\n')
	text         string
	width        int
	isLogicalEnd bool // true when end is len(runes) or runes[end] == '\n'
}

// EditorRenderParams supplies dynamic state when rendering the Editor into lines.
type EditorRenderParams struct {
	Width         int
	TermHeight    int
	ThinkingLevel string
	Busy          bool
	StatusText    string // e.g. "Working" or "Compacting... (esc to cancel)"
	SpinnerIdx    int
	Hint          string // optional single dim line below bottom rule (e.g. Ctrl+C exit hint)
	Theme         termui.Theme
}

// EditorRenderResult contains rendered editor lines and cursor coordinates relative to line 0.
type EditorRenderResult struct {
	Lines     []string
	CursorRow int
	CursorCol int
}

// Editor is a multi-line, CJK-aware wrapped text input with prompt history and / autocomplete.
type Editor struct {
	runes       []rune
	cursor      int
	scrollRow   int
	desiredCol  int
	hasDesired  bool
	history     []string
	historyIdx  int // -1 means currently editing draft
	draft       string
	commands    []CommandSpec
	acSelected  int
	acDismissed bool
	acLastText  string
}

// NewEditor creates an empty Editor wired with slash command definitions for autocomplete.
func NewEditor(commands []CommandSpec) *Editor {
	return &Editor{
		historyIdx: -1,
		commands:   commands,
	}
}

// Text returns the current editor buffer content.
func (e *Editor) Text() string {
	return string(e.runes)
}

// Empty reports whether the editor buffer has no characters.
func (e *Editor) Empty() bool {
	return len(e.runes) == 0
}

// SetText replaces the buffer contents and places the cursor at the end.
func (e *Editor) SetText(s string) {
	s = normalizeNewlines(s)
	e.runes = []rune(s)
	e.cursor = len(e.runes)
	e.scrollRow = 0
	e.hasDesired = false
	e.onTextChanged()
}

// Clear empties the editor buffer and resets history browsing state.
func (e *Editor) Clear() {
	e.runes = nil
	e.cursor = 0
	e.scrollRow = 0
	e.hasDesired = false
	e.historyIdx = -1
	e.draft = ""
	e.onTextChanged()
}

// PushHistory records a submitted prompt for Up/Down history navigation.
func (e *Editor) PushHistory(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if len(e.history) > 0 && e.history[len(e.history)-1] == text {
		e.historyIdx = -1
		e.draft = ""
		return
	}
	e.history = append(e.history, text)
	e.historyIdx = -1
	e.draft = ""
}

// RestoreQueued restores dequeued steering/follow-up messages into the editor,
// preserving any text the user already typed.
func (e *Editor) RestoreQueued(steering, followUp []string) bool {
	var parts []string
	for _, s := range steering {
		if t := strings.TrimSpace(s); t != "" {
			parts = append(parts, t)
		}
	}
	for _, s := range followUp {
		if t := strings.TrimSpace(s); t != "" {
			parts = append(parts, t)
		}
	}
	if len(parts) == 0 {
		return false
	}
	existing := strings.TrimSpace(e.Text())
	if existing != "" {
		parts = append(parts, existing)
	}
	e.SetText(strings.Join(parts, "\n"))
	return true
}

// InsertRune inserts a single printable rune at the cursor position.
func (e *Editor) InsertRune(r rune) {
	if r == '\r' {
		r = '\n'
	}
	if r < 0x20 && r != '\n' && r != '\t' {
		return
	}
	if r == '\t' {
		e.InsertText("    ")
		return
	}
	e.runes = append(e.runes, 0)
	copy(e.runes[e.cursor+1:], e.runes[e.cursor:])
	e.runes[e.cursor] = r
	e.cursor++
	e.hasDesired = false
	e.onTextChanged()
}

// InsertText inserts a (potentially multi-line) string at the cursor position.
func (e *Editor) InsertText(s string) {
	s = normalizeNewlines(s)
	s = strings.ReplaceAll(s, "\t", "    ")
	if s == "" {
		return
	}
	ins := make([]rune, 0, len(s))
	for _, r := range s {
		if r < 0x20 && r != '\n' {
			continue
		}
		ins = append(ins, r)
	}
	if len(ins) == 0 {
		return
	}
	next := make([]rune, 0, len(e.runes)+len(ins))
	next = append(next, e.runes[:e.cursor]...)
	next = append(next, ins...)
	next = append(next, e.runes[e.cursor:]...)
	e.runes = next
	e.cursor += len(ins)
	e.hasDesired = false
	e.onTextChanged()
}

// InsertNewline inserts a literal newline at the cursor.
func (e *Editor) InsertNewline() {
	e.InsertRune('\n')
}

// Backspace deletes the rune immediately before the cursor.
func (e *Editor) Backspace() {
	if e.cursor <= 0 {
		return
	}
	copy(e.runes[e.cursor-1:], e.runes[e.cursor:])
	e.runes = e.runes[:len(e.runes)-1]
	e.cursor--
	e.hasDesired = false
	e.onTextChanged()
}

// DeleteForward deletes the rune at the cursor.
func (e *Editor) DeleteForward() {
	if e.cursor >= len(e.runes) {
		return
	}
	copy(e.runes[e.cursor:], e.runes[e.cursor+1:])
	e.runes = e.runes[:len(e.runes)-1]
	e.hasDesired = false
	e.onTextChanged()
}

// MoveLeft moves the cursor one rune to the left.
func (e *Editor) MoveLeft() {
	if e.cursor > 0 {
		e.cursor--
		e.hasDesired = false
	}
}

// MoveRight moves the cursor one rune to the right.
func (e *Editor) MoveRight() {
	if e.cursor < len(e.runes) {
		e.cursor++
		e.hasDesired = false
	}
}

// MoveWordLeft moves the cursor to the start of the previous word.
func (e *Editor) MoveWordLeft() {
	e.cursor = prevWordBoundary(e.runes, e.cursor)
	e.hasDesired = false
}

// MoveWordRight moves the cursor past the next word.
func (e *Editor) MoveWordRight() {
	e.cursor = nextWordBoundary(e.runes, e.cursor)
	e.hasDesired = false
}

// MoveLineStart moves the cursor to the start of the current logical line.
func (e *Editor) MoveLineStart() {
	for e.cursor > 0 && e.runes[e.cursor-1] != '\n' {
		e.cursor--
	}
	e.hasDesired = false
}

// MoveLineEnd moves the cursor to the end of the current logical line.
func (e *Editor) MoveLineEnd() {
	for e.cursor < len(e.runes) && e.runes[e.cursor] != '\n' {
		e.cursor++
	}
	e.hasDesired = false
}

// KillWordBack deletes from the previous word boundary to the cursor (Ctrl+W / Option+Backspace).
func (e *Editor) KillWordBack() {
	if e.cursor <= 0 {
		return
	}
	target := prevWordBoundary(e.runes, e.cursor)
	if target == e.cursor {
		return
	}
	e.runes = append(e.runes[:target], e.runes[e.cursor:]...)
	e.cursor = target
	e.hasDesired = false
	e.onTextChanged()
}

// KillToLineStart deletes from the start of the current logical line to the cursor (Ctrl+U).
func (e *Editor) KillToLineStart() {
	start := e.cursor
	for start > 0 && e.runes[start-1] != '\n' {
		start--
	}
	if start == e.cursor {
		return
	}
	e.runes = append(e.runes[:start], e.runes[e.cursor:]...)
	e.cursor = start
	e.hasDesired = false
	e.onTextChanged()
}

// KillToLineEnd deletes from the cursor to the end of the current logical line (Ctrl+K).
// If the cursor is already at the end of a logical line followed by '\n', joins the next line.
func (e *Editor) KillToLineEnd() {
	if e.cursor >= len(e.runes) {
		return
	}
	end := e.cursor
	if e.runes[end] == '\n' {
		end++
	} else {
		for end < len(e.runes) && e.runes[end] != '\n' {
			end++
		}
	}
	e.runes = append(e.runes[:e.cursor], e.runes[end:]...)
	e.hasDesired = false
	e.onTextChanged()
}

// MoveUp moves up one visual line, or browses older prompt history when on the first visual line.
func (e *Editor) MoveUp(width int) {
	if e.AutocompleteOpen() {
		matches := e.AutocompleteMatches()
		if len(matches) > 0 {
			e.acSelected = (e.acSelected - 1 + len(matches)) % len(matches)
		}
		return
	}
	contentW := e.contentWidth(width)
	vLines := wrapEditorRunes(e.runes, contentW)
	vRow, vCol := locateCursor(e.runes, vLines, e.cursor)
	if vRow > 0 {
		if !e.hasDesired {
			e.desiredCol = vCol
			e.hasDesired = true
		}
		e.cursor = runeIndexAtCol(e.runes, vLines[vRow-1], e.desiredCol)
		return
	}
	// On first visual line: browse older history while preserving draft.
	if len(e.history) == 0 {
		return
	}
	if e.historyIdx == -1 {
		e.draft = e.Text()
		e.historyIdx = len(e.history) - 1
	} else if e.historyIdx > 0 {
		e.historyIdx--
	} else {
		return
	}
	e.loadHistoryEntry(e.history[e.historyIdx])
}

// MoveDown moves down one visual line, or browses newer prompt history / restores draft on the last visual line.
func (e *Editor) MoveDown(width int) {
	if e.AutocompleteOpen() {
		matches := e.AutocompleteMatches()
		if len(matches) > 0 {
			e.acSelected = (e.acSelected + 1) % len(matches)
		}
		return
	}
	contentW := e.contentWidth(width)
	vLines := wrapEditorRunes(e.runes, contentW)
	vRow, vCol := locateCursor(e.runes, vLines, e.cursor)
	if vRow < len(vLines)-1 {
		if !e.hasDesired {
			e.desiredCol = vCol
			e.hasDesired = true
		}
		e.cursor = runeIndexAtCol(e.runes, vLines[vRow+1], e.desiredCol)
		return
	}
	// On last visual line: step forward through history or restore draft.
	if e.historyIdx == -1 {
		return
	}
	if e.historyIdx < len(e.history)-1 {
		e.historyIdx++
		e.loadHistoryEntry(e.history[e.historyIdx])
		return
	}
	e.historyIdx = -1
	e.loadHistoryEntry(e.draft)
}

func (e *Editor) loadHistoryEntry(text string) {
	text = normalizeNewlines(text)
	e.runes = []rune(text)
	e.cursor = len(e.runes)
	e.scrollRow = 0
	e.hasDesired = false
	e.acDismissed = true // avoid popping autocomplete unexpectedly while browsing history
	e.acLastText = text
}

// AutocompleteMatches returns matching slash commands when typing a leading "/..." token.
// Exact command/alias matches are ordered ahead of longer prefix matches so typing a
// complete command that is also a prefix of another (e.g. "/mode" vs "/model") executes
// immediately on Enter instead of completing the longer command.
func (e *Editor) AutocompleteMatches() []CommandSpec {
	if e.acDismissed || len(e.commands) == 0 {
		return nil
	}
	text := string(e.runes)
	if !strings.HasPrefix(text, "/") || strings.ContainsAny(text, " \t\n\r") {
		return nil
	}
	prefix := strings.ToLower(text)
	exact := make([]CommandSpec, 0, 1)
	partial := make([]CommandSpec, 0, len(e.commands))
	for _, cmd := range e.commands {
		lowerName := strings.ToLower(cmd.Name)
		if lowerName == prefix {
			exact = append(exact, cmd)
			continue
		}
		matchedExactAlias := false
		matchedPrefixAlias := false
		for _, alias := range cmd.Aliases {
			lowerAlias := strings.ToLower(alias)
			if lowerAlias == prefix {
				matchedExactAlias = true
				break
			}
			if strings.HasPrefix(lowerAlias, prefix) {
				matchedPrefixAlias = true
			}
		}
		if matchedExactAlias {
			exact = append(exact, cmd)
			continue
		}
		if strings.HasPrefix(lowerName, prefix) || matchedPrefixAlias {
			partial = append(partial, cmd)
		}
	}
	return append(exact, partial...)
}

// AutocompleteOpen reports whether the slash-command dropdown is currently visible.
func (e *Editor) AutocompleteOpen() bool {
	return len(e.AutocompleteMatches()) > 0
}

// DismissAutocomplete closes the autocomplete dropdown until the buffer changes.
func (e *Editor) DismissAutocomplete() bool {
	if !e.AutocompleteOpen() {
		return false
	}
	e.acDismissed = true
	return true
}

// AcceptAutocomplete applies the highlighted command to the editor.
// If onlyPartial is true and the editor text already equals the selected command
// (or one of its aliases), AcceptAutocomplete returns false so Enter can submit immediately.
func (e *Editor) AcceptAutocomplete(onlyPartial bool) bool {
	matches := e.AutocompleteMatches()
	if len(matches) == 0 {
		return false
	}
	idx := e.acSelected
	if idx < 0 || idx >= len(matches) {
		idx = 0
	}
	selected := matches[idx]
	cur := strings.ToLower(strings.TrimSpace(string(e.runes)))
	if onlyPartial {
		if cur == strings.ToLower(selected.Name) {
			e.acDismissed = true
			return false
		}
		for _, alias := range selected.Aliases {
			if cur == strings.ToLower(alias) {
				e.acDismissed = true
				return false
			}
		}
	}
	completed := selected.Name
	if selected.NeedsArg {
		completed += " "
	}
	e.runes = []rune(completed)
	e.cursor = len(e.runes)
	e.scrollRow = 0
	e.hasDesired = false
	e.acDismissed = true
	e.acLastText = completed
	return true
}

func (e *Editor) onTextChanged() {
	text := string(e.runes)
	if text != e.acLastText {
		e.acDismissed = false
		e.acSelected = 0
		e.acLastText = text
	}
}

func (e *Editor) padLeft(width int) int {
	if width <= 4 {
		return 0
	}
	return editorPadLeft
}

func (e *Editor) contentWidth(width int) int {
	pad := e.padLeft(width)
	// Reserve 1 trailing column so the hardware cursor at EOL never overflows width-1.
	cw := width - pad - 1
	if cw < 1 {
		return max(1, width-pad)
	}
	return cw
}

// Render builds the horizontal-rule editor frame, wrapped content rows, optional hint,
// and optional slash-command autocomplete dropdown, returning relative hardware cursor coords.
func (e *Editor) Render(p EditorRenderParams) EditorRenderResult {
	width := max(1, p.Width)
	pad := e.padLeft(width)
	contentW := e.contentWidth(width)

	maxRows := max(editorMinRows, p.TermHeight*3/10)
	vLines := wrapEditorRunes(e.runes, contentW)
	vRow, vCol := locateCursor(e.runes, vLines, e.cursor)

	// Keep cursor row inside visible viewport [scrollRow, scrollRow+visibleRows).
	totalRows := len(vLines)
	visibleRows := min(totalRows, maxRows)
	if visibleRows < 1 {
		visibleRows = 1
	}
	if vRow < e.scrollRow {
		e.scrollRow = vRow
	}
	if vRow >= e.scrollRow+visibleRows {
		e.scrollRow = vRow - visibleRows + 1
	}
	if maxScroll := max(0, totalRows-visibleRows); e.scrollRow > maxScroll {
		e.scrollRow = maxScroll
	}
	if e.scrollRow < 0 {
		e.scrollRow = 0
	}

	borderColor := p.Theme.BorderColor(p.ThinkingLevel)

	// Top horizontal rule (embeds spinner when busy/compacting, else top scroll indicator).
	topLabel := ""
	topLabelStyle := ""
	if p.Busy || p.StatusText != "" {
		frame := spinnerFrames[p.SpinnerIdx%len(spinnerFrames)]
		status := p.StatusText
		if status == "" {
			status = "Working"
		}
		topLabel = frame + " " + status
		topLabelStyle = p.Theme.Accent + p.Theme.Bold
	} else if e.scrollRow > 0 {
		topLabel = fmt.Sprintf("↑ %d more", e.scrollRow)
		topLabelStyle = p.Theme.Dim
	}

	lines := make([]string, 0, visibleRows+2+autocompleteLimit+1)
	lines = append(lines, renderRule(width, borderColor, topLabel, topLabelStyle, p.Theme.Reset))

	prefix := strings.Repeat(" ", pad)
	if len(e.runes) == 0 {
		placeholder := p.Theme.Muted + "Type a message... (Shift+Enter / Ctrl+J newline · / commands)" + p.Theme.Reset
		lines = append(lines, termui.TruncateToWidth(prefix+placeholder, width, "…"))
	} else {
		for i := 0; i < visibleRows; i++ {
			idx := e.scrollRow + i
			lineText := ""
			if idx < len(vLines) {
				lineText = vLines[idx].text
			}
			lines = append(lines, termui.TruncateToWidth(prefix+lineText, width, ""))
		}
	}

	// Bottom horizontal rule (shows remaining lines indicator when scrolled).
	bottomLabel := ""
	bottomLabelStyle := ""
	if hiddenBelow := totalRows - (e.scrollRow + visibleRows); hiddenBelow > 0 {
		bottomLabel = fmt.Sprintf("↓ %d more", hiddenBelow)
		bottomLabelStyle = p.Theme.Dim
	}
	lines = append(lines, renderRule(width, borderColor, bottomLabel, bottomLabelStyle, p.Theme.Reset))

	if p.Hint != "" {
		hintLine := "  " + p.Theme.Dim + p.Hint + p.Theme.Reset
		lines = append(lines, termui.TruncateToWidth(hintLine, width, "…"))
	}

	// Optional slash-command autocomplete dropdown (max 5 rows).
	if matches := e.AutocompleteMatches(); len(matches) > 0 {
		lines = append(lines, e.renderAutocomplete(matches, width, p.Theme)...)
	}

	cursorRow := 1 + (vRow - e.scrollRow)
	cursorCol := pad + vCol
	if cursorCol >= width {
		cursorCol = width - 1
	}
	if cursorCol < 0 {
		cursorCol = 0
	}

	return EditorRenderResult{
		Lines:     lines,
		CursorRow: cursorRow,
		CursorCol: cursorCol,
	}
}

func (e *Editor) renderAutocomplete(matches []CommandSpec, width int, theme termui.Theme) []string {
	if e.acSelected < 0 || e.acSelected >= len(matches) {
		e.acSelected = 0
	}
	limit := min(len(matches), autocompleteLimit)
	start := 0
	if e.acSelected >= limit {
		start = e.acSelected - limit + 1
	}
	if start+limit > len(matches) {
		start = max(0, len(matches)-limit)
	}

	const nameColWidth = 14
	out := make([]string, 0, limit)
	for i := start; i < start+limit; i++ {
		cmd := matches[i]
		namePadded := termui.PadRight(cmd.Name, nameColWidth)
		var line string
		if i == e.acSelected {
			line = "  " + theme.Accent + theme.Bold + "→ " + namePadded + theme.Reset + " " + theme.Dim + cmd.Description + theme.Reset
		} else {
			line = "    " + namePadded + " " + theme.Muted + cmd.Description + theme.Reset
		}
		out = append(out, termui.TruncateToWidth(line, width, "…"))
	}
	return out
}

func wrapEditorRunes(runes []rune, contentW int) []visualLine {
	if contentW < 1 {
		contentW = 1
	}
	if len(runes) == 0 {
		return []visualLine{{start: 0, end: 0, text: "", width: 0, isLogicalEnd: true}}
	}

	var out []visualLine
	lineStart := 0
	for {
		lineEnd := lineStart
		for lineEnd < len(runes) && runes[lineEnd] != '\n' {
			lineEnd++
		}
		if lineStart == lineEnd {
			out = append(out, visualLine{
				start:        lineStart,
				end:          lineEnd,
				text:         "",
				width:        0,
				isLogicalEnd: true,
			})
		} else {
			segStart := lineStart
			segWidth := 0
			var sb strings.Builder
			for i := lineStart; i < lineEnd; i++ {
				r := runes[i]
				rw := editorRuneWidth(r)
				if segWidth > 0 && segWidth+rw > contentW {
					out = append(out, visualLine{
						start:        segStart,
						end:          i,
						text:         sb.String(),
						width:        segWidth,
						isLogicalEnd: false,
					})
					sb.Reset()
					segStart = i
					segWidth = 0
				}
				sb.WriteRune(r)
				segWidth += rw
			}
			out = append(out, visualLine{
				start:        segStart,
				end:          lineEnd,
				text:         sb.String(),
				width:        segWidth,
				isLogicalEnd: true,
			})
		}
		if lineEnd >= len(runes) {
			break
		}
		lineStart = lineEnd + 1
	}
	return out
}

func locateCursor(runes []rune, vLines []visualLine, cursor int) (row, col int) {
	if cursor < 0 {
		cursor = 0
	}
	if cursor > len(runes) {
		cursor = len(runes)
	}
	for rowIdx, vl := range vLines {
		inRange := cursor >= vl.start && (cursor < vl.end || (vl.isLogicalEnd && cursor == vl.end))
		if inRange {
			w := 0
			for i := vl.start; i < cursor; i++ {
				w += editorRuneWidth(runes[i])
			}
			return rowIdx, w
		}
	}
	last := vLines[len(vLines)-1]
	return len(vLines) - 1, last.width
}

func runeIndexAtCol(runes []rune, vl visualLine, targetCol int) int {
	maxIdx := vl.end
	if !vl.isLogicalEnd && vl.end > vl.start {
		// Prevent landing on vl.end which belongs to the start of the next wrapped row.
		maxIdx = vl.end - 1
	}
	w := 0
	for i := vl.start; i < maxIdx; i++ {
		rw := editorRuneWidth(runes[i])
		if w+rw > targetCol {
			return i
		}
		w += rw
	}
	return maxIdx
}

func editorRuneWidth(r rune) int {
	w := termui.RuneWidth(r)
	if w < 0 {
		return 0
	}
	return w
}

func normalizeNewlines(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return s
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

func prevWordBoundary(runes []rune, pos int) int {
	if pos <= 0 {
		return 0
	}
	i := pos
	// Skip spaces and newlines first.
	for i > 0 && unicode.IsSpace(runes[i-1]) {
		i--
	}
	if i == 0 {
		return 0
	}
	if isWordRune(runes[i-1]) {
		for i > 0 && isWordRune(runes[i-1]) {
			i--
		}
	} else {
		for i > 0 && !unicode.IsSpace(runes[i-1]) && !isWordRune(runes[i-1]) {
			i--
		}
	}
	return i
}

func nextWordBoundary(runes []rune, pos int) int {
	n := len(runes)
	if pos >= n {
		return n
	}
	i := pos
	// Skip spaces first.
	for i < n && unicode.IsSpace(runes[i]) {
		i++
	}
	if i >= n {
		return n
	}
	if isWordRune(runes[i]) {
		for i < n && isWordRune(runes[i]) {
			i++
		}
	} else {
		for i < n && !unicode.IsSpace(runes[i]) && !isWordRune(runes[i]) {
			i++
		}
	}
	return i
}
