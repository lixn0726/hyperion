package tui

import (
	"strings"
	"testing"

	"hyperion/tui/internal/termui"
)

func TestEditorCJKInputWrappingAndCursor(t *testing.T) {
	ed := NewEditor(builtinCommands())
	// Width 13 => padLeft=2, contentWidth=10 (fits 5 CJK chars per visual line).
	for _, r := range "你好世界测试一下" {
		ed.InsertRune(r)
	}
	theme := termui.DetectTheme()
	res := ed.Render(EditorRenderParams{
		Width:         13,
		TermHeight:    24,
		ThinkingLevel: "high",
		Theme:         theme,
	})

	// 8 CJK chars (16 cols) at contentWidth=10 wraps into 2 visual lines:
	// row 0: "你好世界测" (10 cols)
	// row 1: "试一下" (6 cols)
	// Plus top rule (line 0) and bottom rule (line 3) => 4 lines total.
	if len(res.Lines) != 4 {
		t.Fatalf("expected 4 rendered lines (top + 2 content + bottom), got %d:\n%s", len(res.Lines), strings.Join(res.Lines, "\n"))
	}
	if res.CursorRow != 2 {
		t.Errorf("expected cursor at row 2 (second content line), got %d", res.CursorRow)
	}
	// padLeft(2) + 3 CJK chars(6) = col 8
	if res.CursorCol != 8 {
		t.Errorf("expected cursor at display col 8 for CJK IME, got %d", res.CursorCol)
	}

	// Verify no rendered line exceeds terminal width.
	for i, l := range res.Lines {
		if w := termui.VisibleWidth(l); w > 13 {
			t.Errorf("line %d exceeds width 13: got width %d (%q)", i, w, termui.StripANSI(l))
		}
	}

	// MoveUp should move from row 1 col 6 to row 0 col 6 ("你好世" -> rune index 3).
	ed.MoveUp(13)
	res = ed.Render(EditorRenderParams{Width: 13, TermHeight: 24, Theme: theme})
	if res.CursorRow != 1 {
		t.Errorf("after MoveUp expected cursor row 1, got %d", res.CursorRow)
	}
	if res.CursorCol != 8 {
		t.Errorf("after MoveUp expected cursor col 8, got %d", res.CursorCol)
	}

	// Inserting a CJK char mid-word should work accurately.
	ed.InsertRune('中')
	if got := ed.Text(); got != "你好世中界测试一下" {
		t.Errorf("unexpected text after mid-line CJK insert: %q", got)
	}
}

func TestEditorMultiLineHistoryAndKills(t *testing.T) {
	ed := NewEditor(builtinCommands())
	ed.PushHistory("first prompt")
	ed.PushHistory("second prompt")

	ed.SetText("draft line")
	ed.MoveUp(80) // on first line -> recalls "second prompt" and saves draft
	if got := ed.Text(); got != "second prompt" {
		t.Fatalf("expected second prompt, got %q", got)
	}
	ed.MoveUp(80) // recalls "first prompt"
	if got := ed.Text(); got != "first prompt" {
		t.Fatalf("expected first prompt, got %q", got)
	}
	ed.MoveDown(80) // back to "second prompt"
	if got := ed.Text(); got != "second prompt" {
		t.Fatalf("expected second prompt, got %q", got)
	}
	ed.MoveDown(80) // restores draft
	if got := ed.Text(); got != "draft line" {
		t.Fatalf("expected draft restored, got %q", got)
	}

	// Word nav and kills.
	ed.SetText("hello world foo")
	ed.MoveWordLeft()
	ed.KillWordBack() // removes "world "
	if got := ed.Text(); got != "hello foo" {
		t.Errorf("expected 'hello foo' after MoveWordLeft+KillWordBack, got %q", got)
	}
	ed.MoveLineStart()
	ed.MoveWordRight()
	ed.KillToLineEnd()
	if got := ed.Text(); got != "hello" {
		t.Errorf("expected 'hello' after KillToLineEnd, got %q", got)
	}
	ed.InsertText(" world")
	ed.KillToLineStart()
	if got := ed.Text(); got != "" {
		t.Errorf("expected empty after KillToLineStart, got %q", got)
	}

	// Bracketed paste normalizes CRLF and CR.
	ed.InsertText("line1\r\nline2\rline3")
	if got := ed.Text(); got != "line1\nline2\nline3" {
		t.Errorf("expected normalized newlines, got %q", got)
	}
}

func TestEditorScrollIndicatorAndSpinner(t *testing.T) {
	ed := NewEditor(builtinCommands())
	ed.SetText("l1\nl2\nl3\nl4\nl5\nl6")
	theme := termui.DetectTheme()

	// TermHeight=10 => maxRows=max(3, 3)=3. Cursor at l6 => scrolled down 3 lines.
	res := ed.Render(EditorRenderParams{
		Width:      60,
		TermHeight: 10,
		Busy:       false,
		Theme:      theme,
	})
	if len(res.Lines) != 5 { // top rule + 3 visible + bottom rule
		t.Fatalf("expected 5 lines (top + 3 rows + bottom), got %d", len(res.Lines))
	}
	if !strings.Contains(termui.StripANSI(res.Lines[0]), "↑ 3 more") {
		t.Errorf("expected top rule scroll indicator '↑ 3 more', got %q", termui.StripANSI(res.Lines[0]))
	}

	// Move cursor to top line => bottom rule should show "↓ 3 more".
	for i := 0; i < 6; i++ {
		ed.MoveUp(60)
	}
	res = ed.Render(EditorRenderParams{
		Width:      60,
		TermHeight: 10,
		Busy:       true,
		StatusText: "Working",
		SpinnerIdx: 2,
		Theme:      theme,
	})
	topClean := termui.StripANSI(res.Lines[0])
	if !strings.Contains(topClean, spinnerFrames[2]+" Working") {
		t.Errorf("expected embedded spinner in top rule, got %q", topClean)
	}
	botClean := termui.StripANSI(res.Lines[len(res.Lines)-1])
	if !strings.Contains(botClean, "↓ 3 more") {
		t.Errorf("expected bottom rule scroll indicator '↓ 3 more', got %q", botClean)
	}
}

func TestEditorSlashAutocomplete(t *testing.T) {
	ed := NewEditor(builtinCommands())
	ed.SetText("/")

	matches := ed.AutocompleteMatches()
	if len(matches) < 5 {
		t.Fatalf("expected at least 5 slash commands, got %d", len(matches))
	}

	// Dropdown caps visible rows at 5.
	res := ed.Render(EditorRenderParams{Width: 80, TermHeight: 24, Theme: termui.DetectTheme()})
	// top(1) + content(1) + bottom(1) + 5 dropdown rows = 8 lines.
	if len(res.Lines) != 8 {
		t.Fatalf("expected 8 lines with 5-row autocomplete cap, got %d", len(res.Lines))
	}

	// Filter to /m -> matches /model, /mode, and /mcp.
	ed.SetText("/m")
	matches = ed.AutocompleteMatches()
	if len(matches) != 3 {
		t.Fatalf("expected 3 matches for '/m' (/model, /mode, /mcp), got %d: %+v", len(matches), matches)
	}

	// Down selects second match (/mode), Down again selects third match (/mcp), Tab accepts it.
	ed.MoveDown(80)
	ed.MoveDown(80)
	if !ed.AcceptAutocomplete(false) {
		t.Fatalf("expected AcceptAutocomplete to return true")
	}
	if got := ed.Text(); got != "/mcp" {
		t.Errorf("expected '/mcp', got %q", got)
	}
	if ed.AutocompleteOpen() {
		t.Errorf("expected autocomplete closed after accept")
	}

	// Exact command + AcceptAutocomplete(onlyPartial=true) returns false so Enter executes immediately,
	// including when the exact command is a prefix of another command ("/mode" vs "/model").
	ed.SetText("/model")
	if ed.AcceptAutocomplete(true) {
		t.Errorf("expected onlyPartial=true to allow immediate submit for exact command '/model'")
	}
	ed.SetText("/mode")
	matches = ed.AutocompleteMatches()
	if len(matches) < 2 || matches[0].Name != "/mode" {
		t.Fatalf("expected '/mode' ranked first ahead of '/model', got %+v", matches)
	}
	if ed.AcceptAutocomplete(true) {
		t.Errorf("expected onlyPartial=true to allow immediate submit for exact command '/mode'")
	}

	// Partial prefix + AcceptAutocomplete(onlyPartial=true) completes without submitting.
	ed.SetText("/skil")
	if !ed.AcceptAutocomplete(true) {
		t.Errorf("expected partial prefix '/skil' to complete first")
	}
	if got := ed.Text(); got != "/skills" {
		t.Errorf("expected '/skills', got %q", got)
	}

	// DismissAutocomplete hides dropdown until text changes.
	ed.SetText("/mo")
	if !ed.DismissAutocomplete() {
		t.Errorf("expected DismissAutocomplete to return true")
	}
	if ed.AutocompleteOpen() {
		t.Errorf("expected autocomplete dismissed")
	}
	ed.InsertRune('d')
	if !ed.AutocompleteOpen() {
		t.Errorf("expected autocomplete to reopen after buffer change")
	}
}
