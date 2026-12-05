package termui

import (
	"context"
	"io"
	"reflect"
	"testing"
	"time"
)

func TestInputParserLegacyAndUTF8(t *testing.T) {
	p := NewInputParser()

	// Split 3-byte Chinese rune '中' (e4 b8 ad) and 4-byte emoji '🚀' (f0 9f 9a 80) across chunks.
	utf8Bytes := []byte("中🚀")
	var got []KeyEvent
	for _, b := range utf8Bytes {
		got = append(got, p.Feed([]byte{b})...)
	}
	wantUTF8 := []KeyEvent{
		{Kind: KeyRune, Rune: '中'},
		{Kind: KeyRune, Rune: '🚀'},
	}
	if !reflect.DeepEqual(got, wantUTF8) {
		t.Fatalf("split UTF-8 = %#v, want %#v", got, wantUTF8)
	}

	// Legacy control keys: \r -> KeyEnter, \n -> Ctrl+J, \t -> Tab, 0x7f/0x08 -> Backspace, Ctrl+C/P/O/T.
	seq := []byte{'\r', '\n', '\t', 0x7f, 0x08, 0x03, 0x10, 0x0f, 0x14}
	evs := p.Feed(seq)
	wantLegacy := []KeyEvent{
		{Kind: KeyEnter},
		{Kind: KeyRune, Rune: 'j', Mod: Modifiers{Ctrl: true}},
		{Kind: KeyTab},
		{Kind: KeyBackspace},
		{Kind: KeyBackspace},
		{Kind: KeyRune, Rune: 'c', Mod: Modifiers{Ctrl: true}},
		{Kind: KeyRune, Rune: 'p', Mod: Modifiers{Ctrl: true}},
		{Kind: KeyRune, Rune: 'o', Mod: Modifiers{Ctrl: true}},
		{Kind: KeyRune, Rune: 't', Mod: Modifiers{Ctrl: true}},
	}
	if !reflect.DeepEqual(evs, wantLegacy) {
		t.Fatalf("legacy control keys = %#v, want %#v", evs, wantLegacy)
	}

	// Alt/Option legacy chords and Shift+Tab.
	altSeq := []byte("\x1b\r\x1b\x7f\x1bb\x1bf\x1b[Z")
	evs = p.Feed(altSeq)
	wantAlt := []KeyEvent{
		{Kind: KeyEnter, Mod: Modifiers{Alt: true}},
		{Kind: KeyBackspace, Mod: Modifiers{Alt: true}},
		{Kind: KeyLeft, Mod: Modifiers{Alt: true}},
		{Kind: KeyRight, Mod: Modifiers{Alt: true}},
		{Kind: KeyTab, Mod: Modifiers{Shift: true}},
	}
	if !reflect.DeepEqual(evs, wantAlt) {
		t.Fatalf("alt/shift-tab = %#v, want %#v", evs, wantAlt)
	}
}

func TestInputParserCSI_Kitty_Xterm(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []KeyEvent
	}{
		{"csi_arrows", "\x1b[A\x1b[B\x1b[C\x1b[D", []KeyEvent{
			{Kind: KeyUp}, {Kind: KeyDown}, {Kind: KeyRight}, {Kind: KeyLeft},
		}},
		{"csi_option_arrows", "\x1b[1;3A\x1b[1;3D\x1b[1;3C", []KeyEvent{
			{Kind: KeyUp, Mod: Modifiers{Alt: true}},
			{Kind: KeyLeft, Mod: Modifiers{Alt: true}},
			{Kind: KeyRight, Mod: Modifiers{Alt: true}},
		}},
		{"csi_home_end_del_pg", "\x1b[H\x1b[F\x1bOH\x1bOF\x1b[3~\x1b[5~\x1b[6~", []KeyEvent{
			{Kind: KeyHome}, {Kind: KeyEnd}, {Kind: KeyHome}, {Kind: KeyEnd},
			{Kind: KeyDelete}, {Kind: KeyPageUp}, {Kind: KeyPageDown},
		}},
		{"iterm_esc_plus_arrow", "\x1b\x1b[A", []KeyEvent{
			{Kind: KeyUp, Mod: Modifiers{Alt: true}},
		}},
		{"kitty_enter_variants", "\x1b[13u\x1b[13;2u\x1b[13;3u\x1b[57414u", []KeyEvent{
			{Kind: KeyEnter},
			{Kind: KeyEnter, Mod: Modifiers{Shift: true}},
			{Kind: KeyEnter, Mod: Modifiers{Alt: true}},
			{Kind: KeyEnter},
		}},
		{"kitty_esc_tab_ctrl_p", "\x1b[27u\x1b[9;2u\x1b[112;5u\x1b[112;6u\x1b[80;6u", []KeyEvent{
			{Kind: KeyEscape},
			{Kind: KeyTab, Mod: Modifiers{Shift: true}},
			{Kind: KeyRune, Rune: 'p', Mod: Modifiers{Ctrl: true}},
			{Kind: KeyRune, Rune: 'p', Mod: Modifiers{Ctrl: true, Shift: true}},
			{Kind: KeyRune, Rune: 'p', Mod: Modifiers{Ctrl: true, Shift: true}},
		}},
		{"kitty_shifted_rune", "\x1b[97:65;2u", []KeyEvent{
			{Kind: KeyRune, Rune: 'A', Mod: Modifiers{Shift: true}},
		}},
		{"kitty_release_and_pua_ignored", "\x1b[112;5:3u\x1b[57441u\x1b[1;3:3A", nil},
		{"xterm_modify_other_keys", "\x1b[27;2;13~\x1b[27;3;13~\x1b[27;6;80~\x1b[27;6;112~", []KeyEvent{
			{Kind: KeyEnter, Mod: Modifiers{Shift: true}},
			{Kind: KeyEnter, Mod: Modifiers{Alt: true}},
			{Kind: KeyRune, Rune: 'p', Mod: Modifiers{Ctrl: true, Shift: true}},
			{Kind: KeyRune, Rune: 'p', Mod: Modifiers{Ctrl: true, Shift: true}},
		}},
		{"unsolicited_responses_ignored", "\x1b[?62;22c\x1b[>0;276;0c\x1b[?1u\x1b[24;1R\x1b]11;rgb:1a/1b/26\x1b\\a", []KeyEvent{
			{Kind: KeyRune, Rune: 'a'},
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := NewInputParser()
			got := p.Feed([]byte(tc.in))
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Feed(%q) = %#v, want %#v", tc.in, got, tc.want)
			}
		})
	}
}

func TestInputParserBracketedPasteChunked(t *testing.T) {
	p := NewInputParser()
	raw := []byte("\x1b[200~line1\r\nline2\r中文\x1bXend\x1b[201~!")

	var got []KeyEvent
	for _, b := range raw {
		got = append(got, p.Feed([]byte{b})...)
	}

	want := []KeyEvent{
		{Kind: KeyPaste, Text: "line1\nline2\n中文\x1bXend"},
		{Kind: KeyRune, Rune: '!'},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("chunked bracketed paste = %#v, want %#v", got, want)
	}
}

func TestInputParserBareEscapeFlush(t *testing.T) {
	p := NewInputParser()
	if evs := p.Feed([]byte{0x1b}); len(evs) != 0 {
		t.Fatalf("expected pending ESC, got %#v", evs)
	}
	if !p.HasPendingEscape() {
		t.Fatalf("HasPendingEscape() = false, want true")
	}
	flushed := p.FlushEscape()
	if !reflect.DeepEqual(flushed, []KeyEvent{{Kind: KeyEscape}}) {
		t.Fatalf("FlushEscape() = %#v, want KeyEscape", flushed)
	}
	if p.HasPendingEscape() {
		t.Fatalf("HasPendingEscape() = true after flush")
	}
}

func TestStartInputReaderTimeoutAndSplitCSI(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	events, errCh := StartInputReader(ctx, pr)

	// 1. Bare ESC should emit KeyEscape after ~15ms timeout.
	if _, err := pw.Write([]byte{0x1b}); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-events:
		if ev.Kind != KeyEscape {
			t.Fatalf("got %#v, want KeyEscape", ev)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for bare ESC")
	}

	// 2. Split CSI (\x1b then [A within 2ms) should emit KeyUp, NOT KeyEscape.
	if _, err := pw.Write([]byte{0x1b}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	if _, err := pw.Write([]byte("[A")); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-events:
		if ev.Kind != KeyUp {
			t.Fatalf("got %#v, want KeyUp", ev)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for split KeyUp")
	}

	// 3. Bare ESC immediately before EOF must flush KeyEscape and close cleanly.
	if _, err := pw.Write([]byte{0x1b}); err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()

	select {
	case ev, ok := <-events:
		if !ok || ev.Kind != KeyEscape {
			t.Fatalf("EOF flush got (%#v, %v), want KeyEscape", ev, ok)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for EOF ESC flush")
	}

	select {
	case _, ok := <-events:
		if ok {
			t.Fatal("expected events channel to close after EOF")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for events close")
	}

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("unexpected error on EOF: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for errCh close")
	}
}
