package termui

import (
	"strings"
	"testing"
)

func TestDetectThemeAndBorderColor(t *testing.T) {
	tc := detectThemeFromEnv("ghostty", "truecolor")
	if !tc.TrueColor {
		t.Fatalf("ghostty+truecolor should enable TrueColor")
	}
	if !strings.Contains(tc.UserBg, "48;2;") {
		t.Fatalf("TrueColor UserBg = %q, expected 48;2;", tc.UserBg)
	}

	apple := detectThemeFromEnv("Apple_Terminal", "truecolor")
	if apple.TrueColor {
		t.Fatalf("Apple_Terminal should fall back to ANSI-256")
	}
	if !strings.Contains(apple.UserBg, "48;5;") {
		t.Fatalf("ANSI-256 UserBg = %q, expected 48;5;", apple.UserBg)
	}

	noColorTerm := detectThemeFromEnv("iTerm.app", "")
	if noColorTerm.TrueColor {
		t.Fatalf("missing COLORTERM should fall back to ANSI-256")
	}

	// Distinct thinking border colors across tiers.
	levels := []string{"off", "low", "medium", "high", "xhigh"}
	seen := make(map[string]bool)
	for _, lvl := range levels {
		c := tc.BorderColor(lvl)
		if c == "" {
			t.Fatalf("BorderColor(%q) is empty", lvl)
		}
		if seen[c] {
			t.Fatalf("duplicate BorderColor %q for level %q", c, lvl)
		}
		seen[c] = true
	}
	if tc.BorderColor("") != tc.BorderColor("off") {
		t.Fatalf("empty level should match off border color")
	}
	if tc.BorderColor("max") != tc.BorderColor("xhigh") || tc.BorderColor("ultra") != tc.BorderColor("xhigh") {
		t.Fatalf("xhigh/max/ultra should share coral border color")
	}
}

func TestPaintBlockFullWidthAndBackgroundContinuity(t *testing.T) {
	theme := trueColorTheme()
	inner := theme.Bold + "read" + theme.Reset + " sdk/session.go 中文路径"
	block := theme.PaintBlock([]string{inner}, 24, theme.ToolSuccessBg, 1, 1)

	if len(block) < 3 {
		t.Fatalf("expected at least 3 lines with padY=1, got %d", len(block))
	}
	for i, line := range block {
		if vw := VisibleWidth(line); vw != 24 {
			t.Fatalf("block[%d] VisibleWidth = %d, want 24 (%q)", i, vw, StripANSI(line))
		}
		if !strings.HasPrefix(line, theme.ToolSuccessBg) {
			t.Fatalf("block[%d] missing bg prefix", i)
		}
		if !strings.HasSuffix(line, theme.Reset) {
			t.Fatalf("block[%d] missing reset suffix", i)
		}
	}

	// Inner reset inside content line must re-apply background color.
	if !strings.Contains(block[1], "\x1b[0m"+theme.ToolSuccessBg) {
		t.Fatalf("inner reset did not re-apply background tint: %q", block[1])
	}
}

func TestRenderMarkdown(t *testing.T) {
	theme := trueColorTheme()
	md := strings.Join([]string{
		"# Hyperion 架构说明",
		"",
		"使用 `SubmitPrompt` 提交 **并发任务**，支持 *斜体* 与 2 * 3 和 `snake_case_name`。",
		"",
		"---",
		"",
		"- 第一项：包含非常长的中文内容与 `StreamingSteer` 队列逻辑",
		"- 第二项：简短说明",
		"1. 编号条目一，测试悬挂缩进是否正确对齐",
		"",
		"```go",
		"func Submit(ctx context.Context, msg string) error {",
		"    return nil",
		"}",
		"```",
		"",
		"### 未闭合流式代码块",
		"```bash",
		"echo hello streaming",
	}, "\n")

	for _, width := range []int{20, 32, 60} {
		lines := RenderMarkdown(md, width, theme)
		if len(lines) == 0 {
			t.Fatalf("RenderMarkdown(width=%d) returned empty", width)
		}
		for i, line := range lines {
			if vw := VisibleWidth(line); vw > width {
				t.Fatalf("width=%d line[%d]=%q has VisibleWidth=%d > %d",
					width, i, StripANSI(line), vw, width)
			}
		}
	}

	lines := RenderMarkdown(md, 60, theme)
	joined := StripANSI(strings.Join(lines, "\n"))
	for _, mustContain := range []string{
		"Hyperion 架构说明",
		"SubmitPrompt",
		"并发任务",
		"斜体",
		"2 * 3",
		"snake_case_name",
		"• 第一项",
		"1. 编号条目一",
		"  go",
		"  func Submit(",
		"  bash",
		"  echo hello streaming",
	} {
		if !strings.Contains(joined, mustContain) {
			t.Fatalf("rendered markdown missing %q\nfull output:\n%s", mustContain, joined)
		}
	}

	// Verify hanging indent on wrapped bullet item at narrow width.
	bulletLines := RenderMarkdown("- alpha beta gamma delta", 12, theme)
	if len(bulletLines) < 2 {
		t.Fatalf("expected wrapped bullet lines, got %#v", bulletLines)
	}
	if !strings.HasPrefix(StripANSI(bulletLines[0]), "• ") {
		t.Fatalf("bullet first line = %q", StripANSI(bulletLines[0]))
	}
	if !strings.HasPrefix(StripANSI(bulletLines[1]), "  ") {
		t.Fatalf("bullet continuation missing hanging indent: %q", StripANSI(bulletLines[1]))
	}
}
