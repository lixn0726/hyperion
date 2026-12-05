package termui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	pasteStartSeq = "\x1b[200~"
	pasteEndSeq   = "\x1b[201~"

	bareEscapeTimeout = 15 * time.Millisecond
	maxCSISeqLen      = 64
	maxOSCSeqLen      = 256
)

// KeyKind identifies the logical type of a parsed terminal input event.
type KeyKind int

const (
	KeyRune KeyKind = iota
	KeyEnter
	KeyBackspace
	KeyDelete
	KeyTab
	KeyEscape
	KeyUp
	KeyDown
	KeyLeft
	KeyRight
	KeyHome
	KeyEnd
	KeyPageUp
	KeyPageDown
	KeyPaste // Text contains pasted multi-line string
)

// Modifiers represents active keyboard modifier keys.
type Modifiers struct {
	Ctrl  bool
	Alt   bool // Option on macOS
	Shift bool
}

// KeyEvent is a decoded terminal keyboard or bracketed-paste event.
type KeyEvent struct {
	Kind KeyKind
	Rune rune
	Mod  Modifiers
	Text string // Populated for KeyPaste
}

// InputParser incrementally decodes raw terminal byte streams into KeyEvents.
// It handles split UTF-8 sequences, CSI, SS3, Kitty CSI-u, xterm modifyOtherKeys,
// bracketed paste, and ignores unsolicited terminal status responses.
type InputParser struct {
	buf      []byte
	inPaste  bool
	pasteBuf []byte
}

// NewInputParser creates a fresh InputParser.
func NewInputParser() *InputParser {
	return &InputParser{}
}

// HasPendingEscape reports whether a lone ESC byte is buffered waiting for a
// possible escape-sequence continuation or bare-ESC timeout.
func (p *InputParser) HasPendingEscape() bool {
	return !p.inPaste && len(p.buf) == 1 && p.buf[0] == 0x1b
}

// FlushEscape emits a pending bare ESC byte as KeyEscape.
func (p *InputParser) FlushEscape() []KeyEvent {
	if !p.HasPendingEscape() {
		return nil
	}
	p.buf = p.buf[:0]
	return []KeyEvent{{Kind: KeyEscape}}
}

// Feed appends chunk into the parser buffer and returns all complete KeyEvents decoded so far.
func (p *InputParser) Feed(chunk []byte) []KeyEvent {
	if len(chunk) > 0 {
		p.buf = append(p.buf, chunk...)
	}
	var events []KeyEvent

	for len(p.buf) > 0 {
		if p.inPaste {
			ev, done := p.consumePaste()
			if done {
				events = append(events, ev)
				continue
			}
			break
		}

		b := p.buf[0]
		if b == 0x1b {
			ev, ok, needMore := p.consumeEscape()
			if needMore {
				break
			}
			if ok {
				events = append(events, ev)
			}
			continue
		}

		if b < 0x20 || b == 0x7f {
			p.buf = p.buf[1:]
			if ev, ok := decodeControlByte(b); ok {
				events = append(events, ev)
			}
			continue
		}

		if !utf8.FullRune(p.buf) {
			break
		}
		r, size := utf8.DecodeRune(p.buf)
		p.buf = p.buf[size:]
		if r == utf8.RuneError && size == 1 {
			continue
		}
		events = append(events, KeyEvent{Kind: KeyRune, Rune: r})
	}

	// Reclaim backing memory once fully drained.
	if len(p.buf) == 0 && cap(p.buf) > 4096 {
		p.buf = nil
	}
	return events
}

func (p *InputParser) consumePaste() (KeyEvent, bool) {
	endMarker := []byte(pasteEndSeq)
	if idx := bytes.Index(p.buf, endMarker); idx >= 0 {
		p.pasteBuf = append(p.pasteBuf, p.buf[:idx]...)
		p.buf = p.buf[idx+len(endMarker):]
		text := normalizePasteText(string(p.pasteBuf))
		p.pasteBuf = p.pasteBuf[:0]
		p.inPaste = false
		return KeyEvent{Kind: KeyPaste, Text: text}, true
	}

	// Retain only a trailing prefix that could be the start of pasteEndSeq.
	keep := longestPrefixMatch(p.buf, endMarker)
	if cut := len(p.buf) - keep; cut > 0 {
		p.pasteBuf = append(p.pasteBuf, p.buf[:cut]...)
		p.buf = p.buf[cut:]
	}
	return KeyEvent{}, false
}

func longestPrefixMatch(buf, marker []byte) int {
	maxCheck := len(marker) - 1
	if len(buf) < maxCheck {
		maxCheck = len(buf)
	}
	for n := maxCheck; n > 0; n-- {
		if bytes.Equal(buf[len(buf)-n:], marker[:n]) {
			return n
		}
	}
	return 0
}

func normalizePasteText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return s
}

func decodeControlByte(b byte) (KeyEvent, bool) {
	switch b {
	case '\r': // 0x0d
		return KeyEvent{Kind: KeyEnter}, true
	case '\n': // 0x0a -> Ctrl+J (always newline in Pi keybindings)
		return KeyEvent{Kind: KeyRune, Rune: 'j', Mod: Modifiers{Ctrl: true}}, true
	case '\t': // 0x09
		return KeyEvent{Kind: KeyTab}, true
	case 0x7f, 0x08: // DEL / BS
		return KeyEvent{Kind: KeyBackspace}, true
	default:
		if b >= 0x01 && b <= 0x1a {
			return KeyEvent{
				Kind: KeyRune,
				Rune: rune('a' + b - 1),
				Mod:  Modifiers{Ctrl: true},
			}, true
		}
		return KeyEvent{}, false
	}
}

// consumeEscape parses an escape sequence starting at p.buf[0] == 0x1b.
// Returns (event, hasEvent, needMoreBytes).
func (p *InputParser) consumeEscape() (KeyEvent, bool, bool) {
	if len(p.buf) < 2 {
		return KeyEvent{}, false, true
	}

	next := p.buf[1]
	switch next {
	case '[':
		return p.consumeCSI(false)
	case 'O':
		return p.consumeSS3()
	case ']':
		return p.consumeOSC()
	case 0x1b:
		// Support iTerm2 Esc+ Option+CSI (e.g. \x1b\x1b[A), otherwise emit first ESC.
		if len(p.buf) >= 3 && p.buf[2] == '[' {
			p.buf = p.buf[1:]
			return p.consumeCSI(true)
		}
		p.buf = p.buf[1:]
		return KeyEvent{Kind: KeyEscape}, true, false
	case '\r':
		p.buf = p.buf[2:]
		return KeyEvent{Kind: KeyEnter, Mod: Modifiers{Alt: true}}, true, false
	case 0x7f, 0x08:
		p.buf = p.buf[2:]
		return KeyEvent{Kind: KeyBackspace, Mod: Modifiers{Alt: true}}, true, false
	case '\t':
		p.buf = p.buf[2:]
		return KeyEvent{Kind: KeyTab, Mod: Modifiers{Alt: true}}, true, false
	case 'b':
		p.buf = p.buf[2:]
		return KeyEvent{Kind: KeyLeft, Mod: Modifiers{Alt: true}}, true, false
	case 'f':
		p.buf = p.buf[2:]
		return KeyEvent{Kind: KeyRight, Mod: Modifiers{Alt: true}}, true, false
	}

	// Alt + Ctrl byte
	if next < 0x20 {
		p.buf = p.buf[2:]
		if ev, ok := decodeControlByte(next); ok {
			ev.Mod.Alt = true
			return ev, true, false
		}
		return KeyEvent{}, false, false
	}

	// Alt + UTF-8 rune
	if !utf8.FullRune(p.buf[1:]) {
		return KeyEvent{}, false, true
	}
	r, size := utf8.DecodeRune(p.buf[1:])
	p.buf = p.buf[1+size:]
	if r == utf8.RuneError && size == 1 {
		return KeyEvent{}, false, false
	}
	return KeyEvent{Kind: KeyRune, Rune: r, Mod: Modifiers{Alt: true}}, true, false
}

func (p *InputParser) consumeSS3() (KeyEvent, bool, bool) {
	if len(p.buf) < 3 {
		return KeyEvent{}, false, true
	}
	code := p.buf[2]
	p.buf = p.buf[3:]
	switch code {
	case 'A':
		return KeyEvent{Kind: KeyUp}, true, false
	case 'B':
		return KeyEvent{Kind: KeyDown}, true, false
	case 'C':
		return KeyEvent{Kind: KeyRight}, true, false
	case 'D':
		return KeyEvent{Kind: KeyLeft}, true, false
	case 'H':
		return KeyEvent{Kind: KeyHome}, true, false
	case 'F':
		return KeyEvent{Kind: KeyEnd}, true, false
	default:
		return KeyEvent{}, false, false
	}
}

func (p *InputParser) consumeOSC() (KeyEvent, bool, bool) {
	for i := 2; i < len(p.buf); i++ {
		if p.buf[i] == '\x07' {
			p.buf = p.buf[i+1:]
			return KeyEvent{}, false, false
		}
		if p.buf[i] == 0x1b && i+1 < len(p.buf) && p.buf[i+1] == '\\' {
			p.buf = p.buf[i+2:]
			return KeyEvent{}, false, false
		}
		if i >= maxOSCSeqLen {
			p.buf = p.buf[i:]
			return KeyEvent{}, false, false
		}
	}
	return KeyEvent{}, false, true
}

func (p *InputParser) consumeCSI(extraAlt bool) (KeyEvent, bool, bool) {
	n := len(p.buf)
	i := 2
	for i < n && p.buf[i] >= 0x30 && p.buf[i] <= 0x3f {
		i++
	}
	paramEnd := i
	for i < n && p.buf[i] >= 0x20 && p.buf[i] <= 0x2f {
		i++
	}
	if i >= n {
		if n > maxCSISeqLen {
			p.buf = p.buf[:0]
			return KeyEvent{}, false, false
		}
		return KeyEvent{}, false, true
	}
	final := p.buf[i]
	if final < 0x40 || final > 0x7e {
		// Malformed CSI: emit ESC and leave subsequent bytes to parse normally.
		p.buf = p.buf[1:]
		return KeyEvent{Kind: KeyEscape}, true, false
	}

	params := string(p.buf[2:paramEnd])
	inter := string(p.buf[paramEnd:i])
	p.buf = p.buf[i+1:]

	// Ignore unsolicited terminal responses (DA1/DA2/DA3, Kitty query, CPR, DSR, DECRPM, Focus).
	if isTerminalResponseCSI(params, inter, final) {
		return KeyEvent{}, false, false
	}

	// Bracketed paste boundaries.
	if final == '~' && params == "200" {
		p.inPaste = true
		p.pasteBuf = p.pasteBuf[:0]
		return KeyEvent{}, false, false
	}
	if final == '~' && params == "201" {
		return KeyEvent{}, false, false
	}

	ev, ok := parseCSIEvent(params, final)
	if !ok {
		return KeyEvent{}, false, false
	}
	if extraAlt {
		ev.Mod.Alt = true
	}
	return ev, true, false
}

func isTerminalResponseCSI(params, inter string, final byte) bool {
	switch final {
	case 'c', 'R', 'n', 'I', 'O':
		return true
	case 'u':
		return strings.HasPrefix(params, "?")
	case 'y':
		return inter == "$"
	}
	return false
}

func parseCSIEvent(params string, final byte) (KeyEvent, bool) {
	switch final {
	case 'Z':
		return KeyEvent{Kind: KeyTab, Mod: Modifiers{Shift: true}}, true
	case 'A', 'B', 'C', 'D', 'H', 'F':
		mod, eventType := parseCSIModifierParam(params, 1)
		if eventType == 3 { // Ignore key release
			return KeyEvent{}, false
		}
		return KeyEvent{Kind: csiFinalToNavKind(final), Mod: mod}, true
	case 'u':
		return parseKittyCSIu(params)
	case '~':
		return parseCSITilde(params)
	default:
		return KeyEvent{}, false
	}
}

func csiFinalToNavKind(final byte) KeyKind {
	switch final {
	case 'A':
		return KeyUp
	case 'B':
		return KeyDown
	case 'C':
		return KeyRight
	case 'D':
		return KeyLeft
	case 'H':
		return KeyHome
	default:
		return KeyEnd
	}
}

func parseCSITilde(params string) (KeyEvent, bool) {
	parts := strings.Split(params, ";")
	if len(parts) == 0 {
		return KeyEvent{}, false
	}
	// Xterm modifyOtherKeys: 27;<modifier>;<codepoint>~
	if parts[0] == "27" && len(parts) >= 3 {
		modVal, err1 := strconv.Atoi(parts[1])
		cpVal, err2 := strconv.Atoi(parts[2])
		if err1 != nil || err2 != nil {
			return KeyEvent{}, false
		}
		mod := decodeModBits(modVal)
		return mapCodepointEvent(rune(cpVal), 0, mod)
	}

	code, err := strconv.Atoi(parts[0])
	if err != nil {
		return KeyEvent{}, false
	}
	mod, eventType := parseCSIModifierParam(params, 1)
	if eventType == 3 {
		return KeyEvent{}, false
	}

	switch code {
	case 1, 7:
		return KeyEvent{Kind: KeyHome, Mod: mod}, true
	case 3:
		return KeyEvent{Kind: KeyDelete, Mod: mod}, true
	case 4, 8:
		return KeyEvent{Kind: KeyEnd, Mod: mod}, true
	case 5:
		return KeyEvent{Kind: KeyPageUp, Mod: mod}, true
	case 6:
		return KeyEvent{Kind: KeyPageDown, Mod: mod}, true
	default:
		return KeyEvent{}, false
	}
}

// parseKittyCSIu decodes Kitty keyboard protocol CSI-u sequences:
//
//	codepoint[:shifted[:base]][;modifier[:eventType]][;text...]u
func parseKittyCSIu(params string) (KeyEvent, bool) {
	if params == "" {
		return KeyEvent{}, false
	}
	parts := strings.Split(params, ";")
	keySub := strings.Split(parts[0], ":")
	cpVal, err := strconv.Atoi(keySub[0])
	if err != nil || cpVal < 0 {
		return KeyEvent{}, false
	}

	var shifted rune
	if len(keySub) >= 2 && keySub[1] != "" {
		if sv, err := strconv.Atoi(keySub[1]); err == nil && sv > 0 {
			shifted = rune(sv)
		}
	}

	mod, eventType := parseCSIModifierParam(params, 1)
	if eventType == 3 { // Key release event
		return KeyEvent{}, false
	}

	return mapCodepointEvent(rune(cpVal), shifted, mod)
}

// parseCSIModifierParam extracts modifier bits and optional Kitty eventType from the
// semicolon-separated CSI parameter at modIndex (1 for most sequences).
func parseCSIModifierParam(params string, modIndex int) (Modifiers, int) {
	if params == "" {
		return Modifiers{}, 1
	}
	parts := strings.Split(params, ";")
	if len(parts) <= modIndex || parts[modIndex] == "" {
		return Modifiers{}, 1
	}
	modSub := strings.Split(parts[modIndex], ":")
	modVal, err := strconv.Atoi(modSub[0])
	if err != nil || modVal < 1 {
		modVal = 1
	}
	eventType := 1
	if len(modSub) >= 2 && modSub[1] != "" {
		if et, err := strconv.Atoi(modSub[1]); err == nil {
			eventType = et
		}
	}
	return decodeModBits(modVal), eventType
}

func decodeModBits(modVal int) Modifiers {
	if modVal <= 1 {
		return Modifiers{}
	}
	bits := modVal - 1
	return Modifiers{
		Shift: bits&1 != 0,
		Alt:   bits&2 != 0,
		Ctrl:  bits&4 != 0,
	}
}

func mapCodepointEvent(cp, shifted rune, mod Modifiers) (KeyEvent, bool) {
	switch cp {
	case 13, 57414: // Enter / Kitty KP_ENTER
		return KeyEvent{Kind: KeyEnter, Mod: mod}, true
	case 9:
		return KeyEvent{Kind: KeyTab, Mod: mod}, true
	case 27:
		return KeyEvent{Kind: KeyEscape, Mod: mod}, true
	case 127, 8:
		return KeyEvent{Kind: KeyBackspace, Mod: mod}, true
	}

	// Ignore Kitty PUA functional/modifier-only keys (CapsLock, Shift, Ctrl, etc.).
	if cp >= 0xE000 && cp <= 0xF8FF {
		return KeyEvent{}, false
	}
	if cp < 0x20 || !utf8.ValidRune(cp) {
		return KeyEvent{}, false
	}

	r := cp
	if mod.Ctrl || mod.Alt {
		// Normalize ASCII letters to lowercase when Ctrl/Alt is held so
		// \x1b[27;6;80~ and \x1b[112;6u both yield Rune:'p', Ctrl:true, Shift:true.
		if r >= 'A' && r <= 'Z' {
			r = r - 'A' + 'a'
		}
	} else if mod.Shift {
		if shifted > 0 && utf8.ValidRune(shifted) {
			r = shifted
		} else if r >= 'a' && r <= 'z' {
			r = r - 'a' + 'A'
		}
	}

	return KeyEvent{Kind: KeyRune, Rune: r, Mod: mod}, true
}

type readChunk struct {
	data []byte
	err  error
}

// StartInputReader reads from r in a background goroutine, decodes terminal sequences
// with a 15ms bare-ESC timeout, and delivers KeyEvents until ctx is canceled or r ends.
func StartInputReader(ctx context.Context, r io.Reader) (<-chan KeyEvent, <-chan error) {
	events := make(chan KeyEvent, 64)
	errCh := make(chan error, 1)
	chunks := make(chan readChunk, 16)

	go func() {
		defer close(chunks)
		var tmp [4096]byte
		for {
			n, err := r.Read(tmp[:])
			if n > 0 {
				cp := make([]byte, n)
				copy(cp, tmp[:n])
				select {
				case chunks <- readChunk{data: cp}:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				select {
				case chunks <- readChunk{err: err}:
				case <-ctx.Done():
				}
				return
			}
		}
	}()

	go func() {
		defer close(events)
		defer close(errCh)

		parser := NewInputParser()
		var escTimer *time.Timer
		var escC <-chan time.Time

		stopEscTimer := func() {
			if escTimer != nil {
				if !escTimer.Stop() {
					select {
					case <-escTimer.C:
					default:
					}
				}
				escTimer = nil
				escC = nil
			}
		}
		defer stopEscTimer()

		sendEvents := func(evs []KeyEvent) bool {
			for _, ev := range evs {
				select {
				case events <- ev:
				case <-ctx.Done():
					return false
				}
			}
			return true
		}

		for {
			select {
			case <-ctx.Done():
				return

			case <-escC:
				escTimer = nil
				escC = nil
				if !sendEvents(parser.FlushEscape()) {
					return
				}

			case ch, ok := <-chunks:
				if !ok {
					_ = sendEvents(parser.FlushEscape())
					return
				}
				if len(ch.data) > 0 {
					stopEscTimer()
					if !sendEvents(parser.Feed(ch.data)) {
						return
					}
					if parser.HasPendingEscape() {
						escTimer = time.NewTimer(bareEscapeTimeout)
						escC = escTimer.C
					}
				}
				if ch.err != nil {
					stopEscTimer()
					if !sendEvents(parser.FlushEscape()) {
						return
					}
					if !errors.Is(ch.err, io.EOF) {
						select {
						case errCh <- ch.err:
						default:
						}
					}
					return
				}
			}
		}
	}()

	return events, errCh
}
