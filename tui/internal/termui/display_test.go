package termui

import (
	"strings"
	"testing"
)

func TestRuneWidth(t *testing.T) {
	tests := []struct {
		name string
		r    rune
		want int
	}{
		{"ascii_a", 'a', 1},
		{"ascii_space", ' ', 1},
		{"tab", '\t', 4},
		{"nul", 0x00, 0},
		{"lf", '\n', 0},
		{"cr", '\r', 0},
		{"esc", 0x1b, 0},
		{"del", 0x7f, 0},
		{"combining_acute", '\u0301', 0},
		{"zwj", '\u200d', 0},
		{"variation_selector_16", '\ufe0f', 0},
		{"cjk_han", '中', 2},
		{"cjk_punct", '。', 2},
		{"cjk_fullwidth_bang", '！', 2},
		{"hiragana", 'あ', 2},
		{"katakana", 'ア', 2},
		{"hangul_syllable", '한', 2},
		{"hangul_jungseong_zero", '\u1161', 0},
		{"emoji_rocket", '🚀', 2},
		{"emoji_check", '✅', 2},
		{"box_horizontal", '─', 1},
		{"braille_spinner", '⠋', 1},
		{"arrow_right", '→', 1},
		{"arrow_down_right", '↳', 1},
		{"bullet", '•', 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := RuneWidth(tc.r); got != tc.want {
				t.Fatalf("RuneWidth(%q / U+%04X) = %d, want %d", tc.r, tc.r, got, tc.want)
			}
		})
	}
}

func TestStripANSIAndVisibleWidth(t *testing.T) {
	styled := "\x1b[1;38;2;122;162;247m你好\x1b[0m \x1b]8;;https://example.com\x07world\x1b]8;;\x07\x1b]0;title\x1b\\!"
	if got := StripANSI(styled); got != "你好 world!" {
		t.Fatalf("StripANSI() = %q, want %q", got, "你好 world!")
	}
	// 你(2)+好(2)+' '(1)+world(5)+'!'(1) = 11
	if got := VisibleWidth(styled); got != 11 {
		t.Fatalf("VisibleWidth() = %d, want 11", got)
	}
	if got := VisibleWidth("e\u0301"); got != 1 {
		t.Fatalf("VisibleWidth(combining) = %d, want 1", got)
	}
}

func TestTruncateToWidth(t *testing.T) {
	tests := []struct {
		name     string
		in       string
		maxWidth int
		ellipsis string
		wantVis  string
	}{
		{"fits_exact", "hello", 5, "...", "hello"},
		{"ascii_truncate", "hello world", 8, "...", "hello..."},
		{"cjk_even", "你好世界", 6, "…", "你好…"},
		{"cjk_odd_boundary", "你好世界", 5, "…", "你好…"},
		{"cjk_tight", "你好世界", 2, "…", "…"},
		{"zero_width", "hello", 0, "...", ""},
		{"ellipsis_wider_than_max", "abcdef", 2, "...", ".."},
		{"tabs_expanded", "a\tb", 4, "", "a   "},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := TruncateToWidth(tc.in, tc.maxWidth, tc.ellipsis)
			if VisibleWidth(got) > tc.maxWidth {
				t.Fatalf("VisibleWidth(%q) = %d > maxWidth %d", got, VisibleWidth(got), tc.maxWidth)
			}
			if StripANSI(got) != tc.wantVis {
				t.Fatalf("StripANSI(TruncateToWidth(%q, %d, %q)) = %q, want %q",
					tc.in, tc.maxWidth, tc.ellipsis, StripANSI(got), tc.wantVis)
			}
		})
	}

	// ANSI truncation must append reset.
	ansiIn := "\x1b[38;2;255;0;0m你好世界hello"
	got := TruncateToWidth(ansiIn, 6, "…")
	if !strings.HasSuffix(got, "\x1b[0m") {
		t.Fatalf("truncated ANSI string missing reset suffix: %q", got)
	}
	if VisibleWidth(got) > 6 {
		t.Fatalf("VisibleWidth = %d, want <= 6", VisibleWidth(got))
	}
}

func TestPadRight(t *testing.T) {
	got := PadRight("\x1b[1m中文\x1b[0m", 8)
	if VisibleWidth(got) != 8 {
		t.Fatalf("VisibleWidth = %d, want 8", VisibleWidth(got))
	}
	if !strings.HasSuffix(got, "    ") {
		t.Fatalf("expected 4 trailing spaces, got %q", got)
	}
	if unchanged := PadRight("abcdef", 4); unchanged != "abcdef" {
		t.Fatalf("PadRight should not truncate wider strings, got %q", unchanged)
	}
}

func TestWrapPlainText(t *testing.T) {
	lines := WrapPlainText("你好ab世界\n\nxyz", 4)
	want := []string{"你好", "ab世", "界", "", "xyz"}
	if len(lines) != len(want) {
		t.Fatalf("WrapPlainText len = %d (%q), want %d (%q)", len(lines), lines, len(want), want)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Fatalf("line[%d] = %q, want %q", i, lines[i], want[i])
		}
	}

	// Trailing newline preserves empty final line for editors.
	trailing := WrapPlainText("hi\n", 10)
	if len(trailing) != 2 || trailing[0] != "hi" || trailing[1] != "" {
		t.Fatalf("WrapPlainText trailing newline = %#v", trailing)
	}

	// Width 1 with wide CJK must not infinite loop.
	narrow := WrapPlainText("中文", 1)
	if len(narrow) != 2 || narrow[0] != "中" || narrow[1] != "文" {
		t.Fatalf("WrapPlainText width=1 CJK = %#v", narrow)
	}
}

func TestWrapTextStyledAndCJK(t *testing.T) {
	// Styled Latin text wraps on word boundaries and preserves ANSI across lines.
	in := "\x1b[38;2;122;162;247mhello world again\x1b[0m"
	lines := WrapText(in, 11)
	if len(lines) != 2 {
		t.Fatalf("WrapText() = %#v, want 2 lines", lines)
	}
	if StripANSI(lines[0]) != "hello world" || StripANSI(lines[1]) != "again" {
		t.Fatalf("unexpected wrapped text: %q | %q", StripANSI(lines[0]), StripANSI(lines[1]))
	}
	if !strings.HasSuffix(lines[0], "\x1b[0m") {
		t.Fatalf("first wrapped line should end with ANSI reset: %q", lines[0])
	}
	if !strings.HasPrefix(lines[1], "\x1b[38;2;122;162;247m") {
		t.Fatalf("second wrapped line should re-apply active SGR: %q", lines[1])
	}

	// Mixed Chinese + long English identifier must never exceed width.
	mixed := "帮我看下 SubmitPromptConcurrencyHandler 的实现细节"
	for _, w := range []int{8, 12, 17, 25} {
		got := WrapText(mixed, w)
		for i, l := range got {
			if vw := VisibleWidth(l); vw > w {
				t.Fatalf("width=%d line[%d]=%q has VisibleWidth=%d > %d", w, i, l, vw, w)
			}
		}
	}

	// Trailing space + ANSI reset should not create a phantom blank line.
	phantom := WrapText("\x1b[1mhello \x1b[0m", 5)
	if len(phantom) != 1 || StripANSI(phantom[0]) != "hello" {
		t.Fatalf("phantom blank line test got %#v", phantom)
	}
}
