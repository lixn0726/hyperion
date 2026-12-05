package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"hyperion/tui/internal/termui"
)

const ruleChar = "─"

// renderRule builds a full-width horizontal rule with an optional embedded label.
// The label is placed near the left edge ("── label ────...") to match Pi's editor rules.
func renderRule(width int, color string, label string, labelStyle string, reset string) string {
	if width <= 0 {
		return ""
	}
	if label == "" {
		return color + strings.Repeat(ruleChar, width) + reset
	}
	// Reserve 2 leading dashes + space + label + space when width permits.
	trimmedLabel := termui.TruncateToWidth(label, max(1, width-4), "…")
	labelWidth := termui.VisibleWidth(trimmedLabel)
	if width <= labelWidth+2 {
		return labelStyle + termui.TruncateToWidth(trimmedLabel, width, "…") + reset
	}
	leftDashes := 2
	if width < leftDashes+labelWidth+2 {
		leftDashes = 1
	}
	rightDashes := width - leftDashes - 1 - labelWidth - 1
	if rightDashes < 0 {
		rightDashes = 0
	}
	var b strings.Builder
	b.WriteString(color)
	b.WriteString(strings.Repeat(ruleChar, leftDashes))
	b.WriteString(reset)
	b.WriteByte(' ')
	if labelStyle != "" {
		b.WriteString(labelStyle)
		b.WriteString(trimmedLabel)
		b.WriteString(reset)
	} else {
		b.WriteString(trimmedLabel)
	}
	if rightDashes > 0 {
		b.WriteByte(' ')
		b.WriteString(color)
		b.WriteString(strings.Repeat(ruleChar, rightDashes))
		b.WriteString(reset)
	}
	return termui.TruncateToWidth(b.String(), width, "")
}

// renderHeader builds the compact top banner and any concise startup warning/error diagnostics.
func renderHeader(version string, diags []Diagnostic, width int, theme termui.Theme) []string {
	if width <= 0 {
		return nil
	}
	if version == "" {
		version = "0.1"
	}
	title := theme.Bold + theme.Accent + "hyperion " + version + theme.Reset
	hints := theme.Dim + "  esc interrupt · ctrl+c/ctrl+d clear/exit · / commands · ctrl+o expand" + theme.Reset
	line := " " + title + hints
	lines := []string{termui.TruncateToWidth(line, width, "…")}

	for _, d := range diags {
		lvl := strings.ToLower(strings.TrimSpace(d.Level))
		if lvl != "warning" && lvl != "error" {
			continue
		}
		prefixStyle := theme.Warning
		tag := "warn"
		if lvl == "error" {
			prefixStyle = theme.Error
			tag = "err"
		}
		src := strings.TrimSpace(d.Source)
		msg := singleLineSummary(d.Message)
		var text string
		if src != "" {
			text = fmt.Sprintf("  %s[%s]%s %s%s: %s%s", prefixStyle, tag, theme.Reset, theme.Dim, src, msg, theme.Reset)
		} else {
			text = fmt.Sprintf("  %s[%s]%s %s%s%s", prefixStyle, tag, theme.Reset, theme.Dim, msg, theme.Reset)
		}
		lines = append(lines, termui.TruncateToWidth(text, width, "…"))
	}
	return lines
}

// renderPendingQueue renders queued steering and follow-up messages above the editor.
func renderPendingQueue(steering, followUp []string, width int, theme termui.Theme) []string {
	if width <= 0 || (len(steering) == 0 && len(followUp) == 0) {
		return nil
	}
	lines := make([]string, 0, len(steering)+len(followUp)+1)
	for _, msg := range steering {
		text := "  " + theme.Dim + "Steering: " + singleLineSummary(msg) + theme.Reset
		lines = append(lines, termui.TruncateToWidth(text, width, "…"))
	}
	for _, msg := range followUp {
		text := "  " + theme.Dim + "Follow-up: " + singleLineSummary(msg) + theme.Reset
		lines = append(lines, termui.TruncateToWidth(text, width, "…"))
	}
	hint := "  " + theme.Muted + "↳ option+up to edit queued messages" + theme.Reset
	lines = append(lines, termui.TruncateToWidth(hint, width, "…"))
	return lines
}

// renderFooter renders Pi's 2-line dim footer:
// Line 1: shortened cwd + (gitBranch) + short session id + safety/sandbox badge
// Line 2: left token/context metrics | right-aligned (provider) model • effort
func renderFooter(state SessionState, width int, theme termui.Theme) []string {
	if width <= 0 {
		return nil
	}
	line1 := formatFooterLine1(state, width, theme)
	line2 := formatFooterLine2(state, width, theme)
	return []string{line1, line2}
}

func formatFooterLine1(state SessionState, width int, theme termui.Theme) string {
	var parts []string
	cwd := shortenHomePath(state.WorkDir)
	if cwd == "" {
		cwd = "."
	}
	parts = append(parts, cwd)
	if state.GitBranch != "" {
		parts = append(parts, "("+state.GitBranch+")")
	}
	if shortID := shortSessionID(state.SessionID); shortID != "" {
		parts = append(parts, "#"+shortID)
	}
	raw := strings.Join(parts, " ")
	styled := theme.Dim + raw + theme.Reset
	if badge := formatFooterModeBadge(state, theme); badge != "" {
		styled += " " + badge
	}
	return termui.TruncateToWidth(styled, width, "…")
}

func formatFooterModeBadge(state SessionState, theme termui.Theme) string {
	mode := strings.ToLower(strings.TrimSpace(state.SafetyMode))
	rt := strings.ToLower(strings.TrimSpace(state.SandboxRuntime))

	if mode == "" && rt == "" {
		if state.ReadOnly {
			return theme.Warning + "[RO]" + theme.Reset
		}
		return ""
	}
	if mode == "" && state.ReadOnly {
		mode = "readonly"
	}

	label := mode
	style := theme.Dim
	switch mode {
	case "readonly":
		label = "RO"
		style = theme.Warning
	case "turbo":
		label = "turbo"
		style = theme.Error
	case "request":
		label = "request"
		style = theme.Accent
	case "auto":
		label = "auto"
		style = theme.Dim
	}

	var badgeText string
	switch {
	case label != "" && rt != "":
		badgeText = "[" + label + " · " + rt + "]"
	case label != "":
		badgeText = "[" + label + "]"
	default:
		badgeText = "[" + rt + "]"
	}
	return style + badgeText + theme.Reset
}

func formatFooterLine2(state SessionState, width int, theme termui.Theme) string {
	left := formatUsageMetrics(state.TotalUsage, state.ContextWindow, theme)
	right := formatModelSummary(state, theme)

	leftW := termui.VisibleWidth(left)
	rightW := termui.VisibleWidth(right)

	if right == "" {
		return termui.TruncateToWidth(left, width, "…")
	}
	if left == "" {
		if rightW >= width {
			return termui.TruncateToWidth(right, width, "…")
		}
		return strings.Repeat(" ", width-rightW) + right
	}

	const minGap = 2
	if leftW+minGap+rightW <= width {
		gap := width - leftW - rightW
		return left + strings.Repeat(" ", gap) + right
	}

	// Narrow terminal: prioritize keeping right model indicator readable while truncating left,
	// or truncate both proportionally if even right exceeds width.
	if rightW+minGap+10 <= width {
		availLeft := width - rightW - minGap
		truncLeft := termui.TruncateToWidth(left, availLeft, "…")
		gap := width - termui.VisibleWidth(truncLeft) - rightW
		if gap < 1 {
			gap = 1
		}
		return truncLeft + strings.Repeat(" ", gap) + right
	}
	return termui.TruncateToWidth(left+"  "+right, width, "…")
}

func formatUsageMetrics(usage Usage, contextWindow int64, theme termui.Theme) string {
	var b strings.Builder
	b.WriteString(theme.Dim)
	b.WriteString("↑")
	b.WriteString(formatTokenCount(usage.InputTokens))
	b.WriteString(" ↓")
	b.WriteString(formatTokenCount(usage.OutputTokens))
	if usage.CacheReadTokens > 0 {
		b.WriteString(" R")
		b.WriteString(formatTokenCount(usage.CacheReadTokens))
	}
	b.WriteString(theme.Reset)

	if contextWindow > 0 {
		pct := float64(usage.PromptTokens) * 100.0 / float64(contextWindow)
		if pct < 0 {
			pct = 0
		}
		ctxStyle := theme.Dim
		switch {
		case pct > 90:
			ctxStyle = theme.Error
		case pct > 70:
			ctxStyle = theme.Warning
		}
		b.WriteString("  ")
		b.WriteString(ctxStyle)
		b.WriteString(fmt.Sprintf("%.1f%%/%s", pct, formatTokenCount(contextWindow)))
		b.WriteString(theme.Reset)
	}
	return b.String()
}

func formatModelSummary(state SessionState, theme termui.Theme) string {
	modelName := strings.TrimSpace(state.DisplayModel)
	if modelName == "" {
		modelName = strings.TrimSpace(state.Model)
	}
	if modelName == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString(theme.Dim)
	if state.Provider != "" {
		b.WriteByte('(')
		b.WriteString(state.Provider)
		b.WriteString(") ")
	}
	b.WriteString(modelName)
	if effort := strings.TrimSpace(state.ReasoningEffort); effort != "" {
		b.WriteString(" • ")
		b.WriteString(effort)
	}
	b.WriteString(theme.Reset)
	return b.String()
}

// formatTokenCount formats token counts compactly (e.g. 420, 3.4k, 12k, 200k, 1.2M).
func formatTokenCount(n int64) string {
	if n < 0 {
		n = 0
	}
	switch {
	case n < 1_000:
		return fmt.Sprintf("%d", n)
	case n < 10_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000.0)
	case n < 1_000_000:
		return fmt.Sprintf("%dk", n/1_000)
	default:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000.0)
	}
}

func shortenHomePath(p string) string {
	if p == "" {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	cleanHome := filepath.Clean(home)
	cleanPath := filepath.Clean(p)
	if cleanPath == cleanHome {
		return "~"
	}
	if strings.HasPrefix(cleanPath, cleanHome+string(os.PathSeparator)) {
		return "~" + cleanPath[len(cleanHome):]
	}
	return p
}

func shortSessionID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) <= 8 {
		return id
	}
	return id[:8]
}

func singleLineSummary(s string) string {
	s = sanitizePlainText(s)
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\t", " ")
	return strings.TrimSpace(s)
}

func formatDurationMS(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	if ms < 100 {
		return fmt.Sprintf("%dms", ms)
	}
	if ms < 60_000 {
		return fmt.Sprintf("%.1fs", float64(ms)/1000.0)
	}
	mins := ms / 60_000
	secs := float64(ms%60_000) / 1000.0
	return fmt.Sprintf("%dm%.1fs", mins, secs)
}
