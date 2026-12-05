package termui

import (
	"bytes"
	"strconv"
	"strings"
	"testing"
)

// virtualTerminal simulates a minimal main-screen ANSI terminal with scrollback
// to verify MainScreenRenderer differential updates, scrolling, and hardware cursor tracking.
type virtualTerminal struct {
	cols, rows    int
	scrollback    []string
	screen        []string
	curRow        int // 0..rows-1 inside screen
	curCol        int // 0..cols-1 inside screen
	cursorVisible bool
}

func newVirtualTerminal(cols, rows int) *virtualTerminal {
	return &virtualTerminal{
		cols:          cols,
		rows:          rows,
		screen:        make([]string, rows),
		cursorVisible: true,
	}
}

func (vt *virtualTerminal) feed(data string) {
	for i := 0; i < len(data); {
		if data[i] == '\x1b' {
			seqLen := ansiSeqLen(data, i)
			seq := data[i : i+seqLen]
			vt.handleEsc(seq)
			i += seqLen
			continue
		}
		switch data[i] {
		case '\r':
			vt.curCol = 0
			i++
		case '\n':
			vt.curCol = 0
			if vt.curRow < vt.rows-1 {
				vt.curRow++
			} else {
				vt.scrollback = append(vt.scrollback, vt.screen[0])
				copy(vt.screen, vt.screen[1:])
				vt.screen[vt.rows-1] = ""
			}
			i++
		default:
			// Consume printable text chunk up to next control/ESC.
			j := i
			for j < len(data) && data[j] != '\x1b' && data[j] != '\r' && data[j] != '\n' {
				j++
			}
			text := data[i:j]
			if vt.curCol == 0 {
				vt.screen[vt.curRow] = text
			} else {
				vt.screen[vt.curRow] += text
			}
			vt.curCol += VisibleWidth(text)
			i = j
		}
	}
}

func (vt *virtualTerminal) handleEsc(seq string) {
	if len(seq) < 3 || seq[1] != '[' {
		return
	}
	final := seq[len(seq)-1]
	params := seq[2 : len(seq)-1]
	switch final {
	case 'A':
		n := parsePositiveOrOne(params)
		vt.curRow = max(0, vt.curRow-n)
	case 'B':
		n := parsePositiveOrOne(params)
		vt.curRow = min(vt.rows-1, vt.curRow+n)
	case 'G':
		col := parsePositiveOrOne(params) - 1
		vt.curCol = min(vt.cols-1, max(0, col))
	case 'H':
		vt.curRow = 0
		vt.curCol = 0
	case 'K':
		if params == "2" {
			vt.screen[vt.curRow] = ""
		}
	case 'J':
		switch params {
		case "2":
			for i := range vt.screen {
				vt.screen[i] = ""
			}
		case "3":
			vt.scrollback = nil
		}
	case 'h':
		if params == "?25" {
			vt.cursorVisible = true
		}
	case 'l':
		if params == "?25" {
			vt.cursorVisible = false
		}
	}
}

func parsePositiveOrOne(s string) int {
	if s == "" {
		return 1
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return 1
	}
	return n
}

func (vt *virtualTerminal) allLines() []string {
	all := make([]string, 0, len(vt.scrollback)+len(vt.screen))
	all = append(all, vt.scrollback...)
	all = append(all, vt.screen...)
	return all
}

func (vt *virtualTerminal) virtualCursorRow() int {
	return len(vt.scrollback) + vt.curRow
}

func TestMainScreenRendererDiffAndCursor(t *testing.T) {
	var out bytes.Buffer
	r := NewMainScreenRenderer(&out)
	vt := newVirtualTerminal(20, 6)

	assertFrame := func(label string, wantLines []string, wantCur CursorPos) {
		t.Helper()
		vt.feed(out.String())
		out.Reset()

		all := vt.allLines()
		for i, want := range wantLines {
			if i >= len(all) {
				t.Fatalf("%s: missing line %d (all=%#v)", label, i, all)
			}
			if all[i] != want {
				t.Fatalf("%s: line[%d] = %q, want %q (all=%#v)", label, i, all[i], want, all)
			}
		}
		for i := len(wantLines); i < len(all); i++ {
			if all[i] != "" {
				t.Fatalf("%s: stale trailing line[%d] = %q", label, i, all[i])
			}
		}
		if vt.virtualCursorRow() != wantCur.Row || vt.curCol != wantCur.Col || vt.cursorVisible != wantCur.Visible {
			t.Fatalf("%s: cursor=(row:%d col:%d vis:%v), want=(row:%d col:%d vis:%v)",
				label, vt.virtualCursorRow(), vt.curCol, vt.cursorVisible,
				wantCur.Row, wantCur.Col, wantCur.Visible)
		}
	}

	// 1. Initial render with oversized CJK line clamped strictly to 20 cols.
	if err := r.Render([]string{"header", "你好世界一二三四五六七八九十", "editor: hi", "footer"}, 20, 6, CursorPos{Row: 2, Col: 10, Visible: true}); err != nil {
		t.Fatal(err)
	}
	raw1 := out.String()
	if !strings.HasPrefix(raw1, seqSyncBegin) || !strings.HasSuffix(raw1, seqSyncEnd) {
		t.Fatalf("missing sync output wrapper")
	}
	assertFrame("initial", []string{"header", "你好世界一二三四五六", "editor: hi", "footer"}, CursorPos{Row: 2, Col: 10, Visible: true})

	// 2. Identical frame + cursor emits 0 bytes.
	if err := r.Render([]string{"header", "你好世界一二三四五六七八九十", "editor: hi", "footer"}, 20, 6, CursorPos{Row: 2, Col: 10, Visible: true}); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("identical render should write 0 bytes, wrote %d", out.Len())
	}

	// 3. In-place diff edit of a single line does NOT clear screen.
	if err := r.Render([]string{"header", "你好世界一二三四五六七八九十", "editor: 中文", "footer"}, 20, 6, CursorPos{Row: 2, Col: 12, Visible: true}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), seqClearAll) {
		t.Fatalf("in-place diff should not full-clear screen")
	}
	assertFrame("diff_edit", []string{"header", "你好世界一二三四五六", "editor: 中文", "footer"}, CursorPos{Row: 2, Col: 12, Visible: true})

	// 4. Append lines past terminal height (6 rows -> 8 rows, scrolling rows 0..1 into scrollback).
	frame4 := []string{"header", "你好世界一二三四五六七八九十", "msg1", "msg2", "msg3", "msg4", "editor: ok", "footer"}
	if err := r.Render(frame4, 20, 6, CursorPos{Row: 6, Col: 8, Visible: true}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), seqClearAll) {
		t.Fatalf("append below viewportTop should not full-clear screen")
	}
	assertFrame("scroll_append", []string{"header", "你好世界一二三四五六", "msg1", "msg2", "msg3", "msg4", "editor: ok", "footer"}, CursorPos{Row: 6, Col: 8, Visible: true})

	// 5. Pure append at the very bottom (only new rows 8..9 added).
	frame5 := append(append([]string(nil), frame4...), "extra1", "extra2")
	if err := r.Render(frame5, 20, 6, CursorPos{Row: 8, Col: 4, Visible: false}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), seqClearAll) {
		t.Fatalf("pure append should not full-clear screen")
	}
	assertFrame("pure_append", []string{"header", "你好世界一二三四五六", "msg1", "msg2", "msg3", "msg4", "editor: ok", "footer", "extra1", "extra2"}, CursorPos{Row: 8, Col: 4, Visible: false})

	// 6. Shrink inside visible viewport clears trailing lines without full clear.
	frame6 := frame5[:8]
	if err := r.Render(frame6, 20, 6, CursorPos{Row: 6, Col: 3, Visible: true}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), seqClearAll) {
		t.Fatalf("shrink inside viewport should not full-clear screen")
	}
	assertFrame("shrink_visible", []string{"header", "你好世界一二三四五六", "msg1", "msg2", "msg3", "msg4", "editor: ok", "footer"}, CursorPos{Row: 6, Col: 3, Visible: true})

	// 7. Edit above viewportTop (row 0 changed when maxLinesRendered=10, height=6 -> viewportTop=4) triggers full redraw.
	frame7 := append([]string{"NEW HEADER"}, frame6[1:]...)
	if err := r.Render(frame7, 20, 6, CursorPos{Row: 6, Col: 2, Visible: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), seqClearAll) {
		t.Fatalf("edit above viewportTop MUST trigger full clear+redraw")
	}
	assertFrame("above_viewport_full_redraw", []string{"NEW HEADER", "你好世界一二三四五六", "msg1", "msg2", "msg3", "msg4", "editor: ok", "footer"}, CursorPos{Row: 6, Col: 2, Visible: true})

	// 8. Width change triggers full redraw.
	vt.cols = 15
	if err := r.Render([]string{"short", "editor"}, 15, 6, CursorPos{Row: 1, Col: 6, Visible: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), seqClearAll) {
		t.Fatalf("width change MUST trigger full clear+redraw")
	}
	assertFrame("resize_width", []string{"short", "editor"}, CursorPos{Row: 1, Col: 6, Visible: true})

	// 9. ForceFullRedraw and Finish.
	r.ForceFullRedraw()
	if err := r.Render([]string{"line0", "line1", "line2"}, 15, 6, CursorPos{Row: 1, Col: 2, Visible: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), seqClearAll) {
		t.Fatalf("ForceFullRedraw MUST trigger full clear+redraw")
	}
	assertFrame("force_full", []string{"line0", "line1", "line2"}, CursorPos{Row: 1, Col: 2, Visible: true})

	if err := r.Finish(); err != nil {
		t.Fatal(err)
	}
	vt.feed(out.String())
	out.Reset()
	// Finish moves from row 1 down to row 2 (last line), then emits \r\n -> row 3, col 0.
	if vt.virtualCursorRow() != 3 || vt.curCol != 0 || !vt.cursorVisible {
		t.Fatalf("after Finish: cursor=(row:%d col:%d vis:%v), want=(3, 0, true)",
			vt.virtualCursorRow(), vt.curCol, vt.cursorVisible)
	}

	// ClearAndReset resets cleanly.
	if err := r.ClearAndReset(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), seqClearAll) {
		t.Fatalf("ClearAndReset missing clear sequence")
	}
}
