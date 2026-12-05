package termui

import (
	"bytes"
	"fmt"
	"io"
	"strings"
)

const (
	seqSyncBegin  = "\x1b[?2026h"
	seqSyncEnd    = "\x1b[?2026l"
	seqCursorHide = "\x1b[?25l"
	seqCursorShow = "\x1b[?25h"
	seqClearAll   = "\x1b[2J\x1b[H\x1b[3J"
	seqEraseLine  = "\r\x1b[2K"
)

// CursorPos specifies the hardware cursor position within the rendered frame.
// Positioning the hardware cursor on every frame ensures macOS CJK IME candidate
// windows track the active editor cursor accurately.
type CursorPos struct {
	Row     int // 0-indexed row within rendered frame lines
	Col     int // 0-indexed display column (0..cols-1)
	Visible bool
}

// MainScreenRenderer performs Pi-style inline main-screen differential rendering
// wrapped in Synchronized Output (?2026h/?2026l).
type MainScreenRenderer struct {
	out              io.Writer
	prevLines        []string
	prevWidth        int
	prevCursor       CursorPos
	cursorRow        int
	maxLinesRendered int
	hasRendered      bool
	forceFull        bool
}

// NewMainScreenRenderer constructs a differential renderer writing to out.
func NewMainScreenRenderer(out io.Writer) *MainScreenRenderer {
	return &MainScreenRenderer{out: out}
}

// ForceFullRedraw forces the next Render call to clear and repaint the full frame.
func (r *MainScreenRenderer) ForceFullRedraw() {
	r.forceFull = true
}

// ClearAndReset clears the terminal screen and scrollback and resets diff state.
func (r *MainScreenRenderer) ClearAndReset() error {
	_, err := io.WriteString(r.out, seqSyncBegin+seqClearAll+ansiReset+seqCursorShow+seqSyncEnd)
	r.prevLines = nil
	r.prevWidth = 0
	r.prevCursor = CursorPos{}
	r.cursorRow = 0
	r.maxLinesRendered = 0
	r.hasRendered = false
	r.forceFull = false
	return err
}

// Finish moves the hardware cursor cleanly below the last rendered line, emits a
// newline, and restores cursor visibility & attributes on exit.
func (r *MainScreenRenderer) Finish() error {
	var buf bytes.Buffer
	if r.hasRendered && len(r.prevLines) > 0 {
		lastLine := len(r.prevLines) - 1
		writeVerticalMove(&buf, r.cursorRow, lastLine)
		buf.WriteString("\r\n")
	}
	buf.WriteString(seqCursorShow)
	buf.WriteString(ansiReset)

	r.prevLines = nil
	r.prevWidth = 0
	r.prevCursor = CursorPos{}
	r.cursorRow = 0
	r.maxLinesRendered = 0
	r.hasRendered = false
	r.forceFull = false

	_, err := r.out.Write(buf.Bytes())
	return err
}

// Render updates the terminal screen to display lines clamped to width columns,
// and positions the hardware cursor at cursor.
func (r *MainScreenRenderer) Render(lines []string, width, height int, cursor CursorPos) error {
	if width <= 0 {
		width = defaultCols
	}
	if height <= 0 {
		height = defaultRows
	}

	newLines := make([]string, len(lines))
	for i, line := range lines {
		newLines[i] = sanitizeFrameLine(line, width)
	}

	target := clampCursor(cursor, len(newLines), width)

	if !r.hasRendered {
		return r.renderInitial(newLines, width, height, target)
	}
	if r.forceFull || width != r.prevWidth {
		return r.renderFull(newLines, width, height, target)
	}

	firstChanged, lastChanged := diffLines(r.prevLines, newLines)
	if firstChanged == -1 {
		if target == r.prevCursor {
			return nil
		}
		return r.renderCursorOnly(target, height)
	}

	viewportTop := max(0, r.maxLinesRendered-height)
	if firstChanged < viewportTop || target.Row < viewportTop {
		return r.renderFull(newLines, width, height, target)
	}

	return r.renderDiff(newLines, width, height, target, firstChanged, lastChanged)
}

func (r *MainScreenRenderer) renderInitial(newLines []string, width, height int, target CursorPos) error {
	var buf bytes.Buffer
	buf.WriteString(seqSyncBegin)
	buf.WriteString(seqCursorHide)

	for i, line := range newLines {
		if i > 0 {
			buf.WriteByte('\n')
		}
		buf.WriteString(seqEraseLine)
		buf.WriteString(line)
	}

	curRow := max(0, len(newLines)-1)
	writeCursorPosition(&buf, curRow, target)
	buf.WriteString(seqSyncEnd)

	if _, err := r.out.Write(buf.Bytes()); err != nil {
		r.forceFull = true
		return err
	}

	r.prevLines = newLines
	r.prevWidth = width
	r.prevCursor = target
	r.maxLinesRendered = len(newLines)
	r.cursorRow = max(target.Row, max(0, r.maxLinesRendered-height))
	r.hasRendered = true
	r.forceFull = false
	return nil
}

func (r *MainScreenRenderer) renderFull(newLines []string, width, height int, target CursorPos) error {
	var buf bytes.Buffer
	buf.WriteString(seqSyncBegin)
	buf.WriteString(seqCursorHide)
	buf.WriteString(seqClearAll)

	for i, line := range newLines {
		if i > 0 {
			buf.WriteByte('\n')
		}
		buf.WriteString(line)
	}

	curRow := max(0, len(newLines)-1)
	writeCursorPosition(&buf, curRow, target)
	buf.WriteString(seqSyncEnd)

	if _, err := r.out.Write(buf.Bytes()); err != nil {
		r.forceFull = true
		return err
	}

	r.prevLines = newLines
	r.prevWidth = width
	r.prevCursor = target
	r.maxLinesRendered = len(newLines)
	r.cursorRow = max(target.Row, max(0, r.maxLinesRendered-height))
	r.hasRendered = true
	r.forceFull = false
	return nil
}

func (r *MainScreenRenderer) renderCursorOnly(target CursorPos, height int) error {
	var buf bytes.Buffer
	buf.WriteString(seqSyncBegin)
	writeCursorPosition(&buf, r.cursorRow, target)
	buf.WriteString(seqSyncEnd)

	if _, err := r.out.Write(buf.Bytes()); err != nil {
		r.forceFull = true
		return err
	}
	r.prevCursor = target
	r.cursorRow = max(target.Row, max(0, r.maxLinesRendered-height))
	return nil
}

func (r *MainScreenRenderer) renderDiff(newLines []string, width, height int, target CursorPos, firstChanged, lastChanged int) error {
	var buf bytes.Buffer
	buf.WriteString(seqSyncBegin)
	buf.WriteString(seqCursorHide)

	// When appending strictly past the previous frame's end, step to the last
	// existing line first and use '\n' so the terminal allocates/scrolls new rows.
	if firstChanged == len(r.prevLines) && firstChanged > 0 {
		writeVerticalMove(&buf, r.cursorRow, firstChanged-1)
		buf.WriteByte('\n')
	} else {
		writeVerticalMove(&buf, r.cursorRow, firstChanged)
	}

	for i := firstChanged; i <= lastChanged; i++ {
		if i > firstChanged {
			buf.WriteByte('\n')
		}
		buf.WriteString(seqEraseLine)
		if i < len(newLines) {
			buf.WriteString(newLines[i])
		}
	}

	writeCursorPosition(&buf, lastChanged, target)
	buf.WriteString(seqSyncEnd)

	if _, err := r.out.Write(buf.Bytes()); err != nil {
		r.forceFull = true
		return err
	}

	r.prevLines = newLines
	r.prevWidth = width
	r.prevCursor = target
	if len(newLines) > r.maxLinesRendered {
		r.maxLinesRendered = len(newLines)
	}
	r.cursorRow = max(target.Row, max(0, r.maxLinesRendered-height))
	r.forceFull = false
	return nil
}

func sanitizeFrameLine(line string, width int) string {
	if strings.ContainsAny(line, "\r\n") {
		line = strings.NewReplacer("\r\n", " ", "\r", "", "\n", " ").Replace(line)
	}
	line = TruncateToWidth(line, width, "")
	if !strings.HasSuffix(line, ansiReset) {
		line += ansiReset
	}
	return line
}

func clampCursor(c CursorPos, lineCount, width int) CursorPos {
	if lineCount <= 0 {
		c.Row = 0
	} else if c.Row < 0 {
		c.Row = 0
	} else if c.Row >= lineCount {
		c.Row = lineCount - 1
	}

	if c.Col < 0 {
		c.Col = 0
	} else if width > 0 && c.Col >= width {
		c.Col = width - 1
	}
	return c
}

func diffLines(prev, next []string) (firstChanged, lastChanged int) {
	maxLen := max(len(prev), len(next))
	firstChanged = -1
	lastChanged = -1
	for i := 0; i < maxLen; i++ {
		same := i < len(prev) && i < len(next) && prev[i] == next[i]
		if !same {
			if firstChanged == -1 {
				firstChanged = i
			}
			lastChanged = i
		}
	}
	return firstChanged, lastChanged
}

func writeVerticalMove(buf *bytes.Buffer, fromRow, toRow int) {
	delta := toRow - fromRow
	if delta > 0 {
		fmt.Fprintf(buf, "\x1b[%dB", delta)
	} else if delta < 0 {
		fmt.Fprintf(buf, "\x1b[%dA", -delta)
	}
}

func writeCursorPosition(buf *bytes.Buffer, currentRow int, target CursorPos) {
	writeVerticalMove(buf, currentRow, target.Row)
	fmt.Fprintf(buf, "\x1b[%dG", target.Col+1)
	if target.Visible {
		buf.WriteString(seqCursorShow)
	} else {
		buf.WriteString(seqCursorHide)
	}
}
