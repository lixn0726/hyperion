package tui

import (
	"fmt"
	"strings"
	"time"

	"hyperion/tui/internal/termui"
)

const (
	toolCollapsedLines  = 8
	stepTailLines       = 5
	compactArgsMaxWidth = 100
)

type entryKind int

const (
	entryUser entryKind = iota
	entryAssistant
	entryTool
	entryStep
	entryCompaction
	entryNotice
)

type hostCallSummary struct {
	Capability string
	Risk       string
}

type transcriptEntry struct {
	Kind entryKind

	// User / Notice
	Text  string
	Level string // "info"|"warning"|"error"

	// Assistant
	TurnID   string
	Thinking string
	Aborted  bool
	Error    string

	// Tool
	ToolCallID string
	ToolName   string
	ToolIntent string
	ToolInput  string
	ToolOutput string
	ToolError  string
	DurationMS int64
	Pending    bool
	Failed     bool

	// Sandbox step
	StepNumber int
	StepIntent string
	StepCode   string
	StepOutput string
	StepExit   int
	HostCalls  []hostCallSummary

	// Compaction
	CompactedTokens int64
	CompactionNote  string
}

// Transcript stores conversation items and renders them with Pi's visual grammar.
type Transcript struct {
	entries       []*transcriptEntry
	currentTurnID string
}

// NewTranscript creates an empty Transcript.
func NewTranscript() *Transcript {
	return &Transcript{}
}

// Clear removes all transcript entries.
func (t *Transcript) Clear() {
	t.entries = nil
	t.currentTurnID = ""
}

// Hydrate replaces the transcript with items loaded from Backend.History().
func (t *Transcript) Hydrate(items []HistoryItem) {
	t.Clear()
	for _, item := range items {
		switch strings.ToLower(strings.TrimSpace(item.Role)) {
		case "user":
			if strings.TrimSpace(item.Text) != "" {
				t.AppendUser(item.Text)
			}
		case "assistant":
			if item.Text != "" || item.Thinking != "" {
				t.entries = append(t.entries, &transcriptEntry{
					Kind:     entryAssistant,
					Thinking: item.Thinking,
					Text:     item.Text,
				})
			}
		case "tool":
			t.entries = append(t.entries, &transcriptEntry{
				Kind:       entryTool,
				ToolName:   item.ToolName,
				ToolIntent: item.ToolIntent,
				ToolInput:  item.ToolInput,
				ToolOutput: item.ToolOutput,
				ToolError:  item.ToolError,
				Pending:    false,
				Failed:     item.ToolError != "",
			})
		case "compaction":
			t.entries = append(t.entries, &transcriptEntry{
				Kind:           entryCompaction,
				CompactionNote: item.Text,
			})
		case "notice":
			if strings.TrimSpace(item.Text) != "" {
				t.AppendNotice("info", item.Text)
			}
		default:
			if strings.TrimSpace(item.Text) != "" {
				t.AppendNotice("info", item.Text)
			}
		}
	}
}

// AppendUser adds a user prompt block to the transcript.
func (t *Transcript) AppendUser(text string) {
	t.entries = append(t.entries, &transcriptEntry{
		Kind: entryUser,
		Text: text,
	})
}

// AppendNotice adds a system notice entry ("info", "warning", or "error").
func (t *Transcript) AppendNotice(level, text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	if level == "" {
		level = "info"
	}
	t.entries = append(t.entries, &transcriptEntry{
		Kind:  entryNotice,
		Level: level,
		Text:  text,
	})
}

// ApplyEvent updates the transcript in response to a Backend streaming event.
func (t *Transcript) ApplyEvent(ev Event) {
	switch ev.Kind {
	case EventTurnStart:
		t.currentTurnID = ev.TurnID

	case EventThinkingDelta:
		if ev.Text == "" {
			return
		}
		a := t.ensureActiveAssistant(ev.TurnID)
		a.Thinking += ev.Text

	case EventTextDelta:
		if ev.Text == "" {
			return
		}
		a := t.ensureActiveAssistant(ev.TurnID)
		a.Text += ev.Text

	case EventToolStart:
		if existing := t.findPendingTool(ev.ToolCallID, ""); existing != nil {
			existing.ToolName = ev.ToolName
			if ev.ToolIntent != "" {
				existing.ToolIntent = ev.ToolIntent
			}
			existing.ToolInput = ev.ToolInput
			return
		}
		t.entries = append(t.entries, &transcriptEntry{
			Kind:       entryTool,
			TurnID:     ev.TurnID,
			ToolCallID: ev.ToolCallID,
			ToolName:   ev.ToolName,
			ToolIntent: ev.ToolIntent,
			ToolInput:  ev.ToolInput,
			Pending:    true,
		})

	case EventToolEnd:
		entry := t.findPendingTool(ev.ToolCallID, ev.ToolName)
		if entry == nil {
			entry = &transcriptEntry{
				Kind:       entryTool,
				TurnID:     ev.TurnID,
				ToolCallID: ev.ToolCallID,
				ToolName:   ev.ToolName,
				ToolIntent: ev.ToolIntent,
				ToolInput:  ev.ToolInput,
			}
			t.entries = append(t.entries, entry)
		}
		if ev.ToolName != "" {
			entry.ToolName = ev.ToolName
		}
		if ev.ToolIntent != "" {
			entry.ToolIntent = ev.ToolIntent
		}
		if ev.ToolInput != "" && entry.ToolInput == "" {
			entry.ToolInput = ev.ToolInput
		}
		entry.ToolOutput = ev.ToolOutput
		entry.ToolError = ev.ToolError
		entry.DurationMS = ev.DurationMS
		entry.Pending = false
		entry.Failed = ev.ToolError != "" || ev.Error != ""
		if entry.ToolError == "" && ev.Error != "" {
			entry.ToolError = ev.Error
		}

	case EventStepStart:
		t.entries = append(t.entries, &transcriptEntry{
			Kind:       entryStep,
			TurnID:     ev.TurnID,
			StepNumber: ev.StepNumber,
			StepIntent: ev.StepIntent,
			StepCode:   ev.StepCode,
			Pending:    true,
		})

	case EventStepChunk:
		if ev.Text == "" {
			return
		}
		step := t.findPendingStep(ev.StepNumber)
		if step == nil {
			step = &transcriptEntry{
				Kind:       entryStep,
				TurnID:     ev.TurnID,
				StepNumber: ev.StepNumber,
				StepIntent: ev.StepIntent,
				Pending:    true,
			}
			t.entries = append(t.entries, step)
		}
		step.StepOutput += ev.Text

	case EventHostCall:
		if ev.HostCapability == "" {
			return
		}
		step := t.findPendingStep(ev.StepNumber)
		if step != nil {
			step.HostCalls = append(step.HostCalls, hostCallSummary{
				Capability: ev.HostCapability,
				Risk:       ev.HostRisk,
			})
			return
		}
		// Fallback when host call fires outside an active step.
		msg := "host call: " + ev.HostCapability
		if ev.HostRisk != "" {
			msg += " (" + ev.HostRisk + ")"
		}
		t.AppendNotice("info", msg)

	case EventStepEnd:
		step := t.findPendingStep(ev.StepNumber)
		if step == nil {
			step = &transcriptEntry{
				Kind:       entryStep,
				TurnID:     ev.TurnID,
				StepNumber: ev.StepNumber,
				StepIntent: ev.StepIntent,
			}
			t.entries = append(t.entries, step)
		}
		if ev.StepIntent != "" && step.StepIntent == "" {
			step.StepIntent = ev.StepIntent
		}
		if ev.StepCode != "" && step.StepCode == "" {
			step.StepCode = ev.StepCode
		}
		step.StepExit = ev.StepExitCode
		step.Failed = ev.StepFailed || ev.StepExitCode != 0
		step.DurationMS = ev.DurationMS
		step.Pending = false

	case EventSteering, EventFollowUp:
		if strings.TrimSpace(ev.Text) != "" {
			t.AppendUser(ev.Text)
		}

	case EventCompaction:
		note := ev.CompactionNote
		if note == "" {
			note = ev.Text
		}
		t.entries = append(t.entries, &transcriptEntry{
			Kind:            entryCompaction,
			CompactedTokens: ev.CompactedTokens,
			CompactionNote:  note,
		})

	case EventNotice:
		if ev.Error != "" {
			t.AppendNotice("error", ev.Error)
		} else if ev.Text != "" {
			t.AppendNotice("info", ev.Text)
		}

	case EventTurnEnd:
		t.finalizeTurn(ev)
	}
}

func (t *Transcript) ensureActiveAssistant(turnID string) *transcriptEntry {
	if turnID == "" {
		turnID = t.currentTurnID
	}
	if len(t.entries) > 0 {
		last := t.entries[len(t.entries)-1]
		if last.Kind == entryAssistant && (turnID == "" || last.TurnID == "" || last.TurnID == turnID) {
			if last.TurnID == "" {
				last.TurnID = turnID
			}
			return last
		}
	}
	a := &transcriptEntry{
		Kind:   entryAssistant,
		TurnID: turnID,
	}
	t.entries = append(t.entries, a)
	return a
}

func (t *Transcript) findPendingTool(callID, toolName string) *transcriptEntry {
	if callID != "" {
		for i := len(t.entries) - 1; i >= 0; i-- {
			e := t.entries[i]
			if e.Kind == entryTool && e.ToolCallID == callID {
				return e
			}
		}
	}
	if toolName != "" {
		for i := len(t.entries) - 1; i >= 0; i-- {
			e := t.entries[i]
			if e.Kind == entryTool && e.Pending && e.ToolName == toolName {
				return e
			}
		}
	}
	return nil
}

func (t *Transcript) findPendingStep(stepNum int) *transcriptEntry {
	if stepNum > 0 {
		for i := len(t.entries) - 1; i >= 0; i-- {
			e := t.entries[i]
			if e.Kind == entryStep && e.StepNumber == stepNum {
				return e
			}
		}
	}
	for i := len(t.entries) - 1; i >= 0; i-- {
		e := t.entries[i]
		if e.Kind == entryStep && e.Pending {
			return e
		}
	}
	return nil
}

func (t *Transcript) finalizeTurn(ev Event) {
	failedOrCanceled := ev.Outcome == "canceled" || ev.Outcome == "failed" || ev.Error != ""
	for _, e := range t.entries {
		if (e.Kind == entryTool || e.Kind == entryStep) && e.Pending {
			e.Pending = false
			if failedOrCanceled {
				e.Failed = true
			}
		}
	}
	if ev.Meter != nil {
		// A per-turn meter line, so the model's own cost and context footprint stay
		// visible without opening trace.jsonl.
		t.AppendNotice("info", formatTurnMeter(ev.Meter))
	}
	switch {
	case ev.Outcome == "canceled":
		if a := t.lastTurnAssistant(ev.TurnID); a != nil {
			a.Aborted = true
		} else {
			t.AppendNotice("warning", "Operation aborted")
		}
	case ev.Outcome == "failed" || ev.Error != "":
		errText := ev.Error
		if errText == "" {
			errText = "turn failed"
		}
		if a := t.lastTurnAssistant(ev.TurnID); a != nil {
			a.Error = errText
		} else {
			t.AppendNotice("error", "Error: "+errText)
		}
	}
	t.currentTurnID = ""
}

// formatTurnMeter renders the one-line per-turn dashboard shown at turn end.
func formatTurnMeter(m *TurnMeter) string {
	if m == nil {
		return ""
	}
	elapsed := time.Duration(m.ElapsedMS) * time.Millisecond
	return fmt.Sprintf("meter  steps=%d llm_calls=%d ctx=%s elapsed=%s cache_hit=%.1f%%",
		m.Steps, m.LLMCalls, formatTokenCount(m.ContextTokens), elapsed.Round(time.Millisecond), m.CacheHitRatio*100)
}

func (t *Transcript) lastTurnAssistant(turnID string) *transcriptEntry {
	if len(t.entries) == 0 {
		return nil
	}
	last := t.entries[len(t.entries)-1]
	if last.Kind != entryAssistant {
		return nil
	}
	if turnID != "" && last.TurnID != "" && last.TurnID != turnID {
		return nil
	}
	return last
}

// Render renders all transcript entries into display-width-bounded ANSI lines.
func (t *Transcript) Render(width int, showThinking, expandTools bool, theme termui.Theme) []string {
	if width <= 0 || len(t.entries) == 0 {
		return nil
	}
	var out []string
	for _, e := range t.entries {
		block := renderEntry(e, width, showThinking, expandTools, theme)
		if len(block) == 0 {
			continue
		}
		if len(out) > 0 {
			out = append(out, "")
		}
		out = append(out, block...)
	}
	return out
}

func renderEntry(e *transcriptEntry, width int, showThinking, expandTools bool, theme termui.Theme) []string {
	switch e.Kind {
	case entryUser:
		return renderUserEntry(e, width, theme)
	case entryAssistant:
		return renderAssistantEntry(e, width, showThinking, theme)
	case entryTool:
		return renderToolEntry(e, width, expandTools, theme)
	case entryStep:
		return renderStepEntry(e, width, expandTools, theme)
	case entryCompaction:
		return renderCompactionEntry(e, width, expandTools, theme)
	case entryNotice:
		return renderNoticeEntry(e, width, theme)
	default:
		return nil
	}
}

func renderUserEntry(e *transcriptEntry, width int, theme termui.Theme) []string {
	innerW := max(1, width-2)
	wrapped := wrapPreservingBlankLines(e.Text, innerW)
	return theme.PaintBlock(wrapped, width, theme.UserBg, 1, 1)
}

func renderAssistantEntry(e *transcriptEntry, width int, showThinking bool, theme termui.Theme) []string {
	innerW := max(1, width-2)
	var lines []string

	if strings.TrimSpace(e.Thinking) != "" {
		if showThinking {
			thinkingLines := wrapPreservingBlankLines(strings.TrimRight(e.Thinking, "\n"), innerW)
			for _, tl := range thinkingLines {
				line := "  " + theme.Muted + theme.Italic + tl + theme.Reset
				lines = append(lines, termui.TruncateToWidth(line, width, ""))
			}
		} else {
			line := "  " + theme.Muted + theme.Italic + "Thinking... (ctrl+t to show)" + theme.Reset
			lines = append(lines, termui.TruncateToWidth(line, width, "…"))
		}
		if strings.TrimSpace(e.Text) != "" {
			lines = append(lines, "")
		}
	}

	if e.Text != "" {
		mdLines := termui.RenderMarkdown(sanitizePlainText(e.Text), innerW, theme)
		for _, ml := range mdLines {
			lines = append(lines, termui.TruncateToWidth("  "+ml, width, ""))
		}
	}

	if e.Aborted {
		lines = append(lines, termui.TruncateToWidth("  "+theme.Error+"Operation aborted"+theme.Reset, width, "…"))
	}
	if e.Error != "" {
		errLines := wrapPreservingBlankLines("Error: "+e.Error, innerW)
		for _, el := range errLines {
			lines = append(lines, termui.TruncateToWidth("  "+theme.Error+el+theme.Reset, width, ""))
		}
	}
	return lines
}

func renderToolEntry(e *transcriptEntry, width int, expandTools bool, theme termui.Theme) []string {
	innerW := max(1, width-2)
	bg := theme.ToolSuccessBg
	if e.Pending {
		bg = theme.ToolPendingBg
	} else if e.Failed || e.ToolError != "" {
		bg = theme.ToolErrorBg
	}

	var body []string
	// Header: <tool>: <intent> when available, otherwise compact args.
	name := e.ToolName
	if name == "" {
		name = "tool"
	}
	header := theme.Bold + name + theme.Reset
	if intent := singleLineSummary(e.ToolIntent); intent != "" {
		maxIntentW := max(8, innerW-termui.VisibleWidth(name)-2)
		header += ": " + theme.Dim + termui.TruncateToWidth(intent, maxIntentW, "…") + theme.Reset
	} else if compactArgs := singleLineSummary(e.ToolInput); compactArgs != "" {
		maxArgW := min(compactArgsMaxWidth, max(8, innerW-termui.VisibleWidth(name)-1))
		header += " " + theme.Dim + termui.TruncateToWidth(compactArgs, maxArgW, "…") + theme.Reset
	}
	body = append(body, restoreBg(header, bg, theme.Reset))

	// When expanded and input is long/multi-line, show full input.
	if expandTools && e.ToolInput != "" && (strings.Contains(e.ToolInput, "\n") || termui.VisibleWidth(e.ToolInput) > compactArgsMaxWidth) {
		for _, inLine := range wrapPreservingBlankLines(strings.TrimRight(e.ToolInput, "\n"), innerW) {
			body = append(body, restoreBg(theme.Dim+inLine+theme.Reset, bg, theme.Reset))
		}
	}

	// Output / error preview.
	if e.ToolError != "" {
		errWrapped := wrapPreservingBlankLines(strings.TrimRight(e.ToolError, "\n"), innerW)
		body = appendToolPreview(body, errWrapped, expandTools, theme.Error, bg, theme)
	}
	if e.ToolOutput != "" {
		hideCollapsed := !expandTools && isReadTool(name) && !e.Failed && e.ToolError == ""
		if !hideCollapsed {
			outWrapped := wrapPreservingBlankLines(strings.TrimRight(e.ToolOutput, "\n"), innerW)
			body = appendToolPreview(body, outWrapped, expandTools, "", bg, theme)
		}
	}

	// Status / duration line.
	if e.Pending {
		body = append(body, restoreBg(theme.Dim+"Running..."+theme.Reset, bg, theme.Reset))
	} else if e.DurationMS > 0 {
		body = append(body, restoreBg(theme.Dim+"Took "+formatDurationMS(e.DurationMS)+theme.Reset, bg, theme.Reset))
	}

	return theme.PaintBlock(body, width, bg, 1, 1)
}

func appendToolPreview(body []string, wrapped []string, expand bool, style, bg string, theme termui.Theme) []string {
	if len(wrapped) == 0 {
		return body
	}
	limit := len(wrapped)
	hidden := 0
	if !expand && len(wrapped) > toolCollapsedLines {
		limit = toolCollapsedLines
		hidden = len(wrapped) - limit
	}
	for i := 0; i < limit; i++ {
		line := wrapped[i]
		if style != "" {
			line = style + line + theme.Reset
		}
		body = append(body, restoreBg(line, bg, theme.Reset))
	}
	if hidden > 0 {
		more := fmt.Sprintf("... (%d more lines, ctrl+o to expand)", hidden)
		body = append(body, restoreBg(theme.Dim+more+theme.Reset, bg, theme.Reset))
	}
	return body
}

func renderStepEntry(e *transcriptEntry, width int, expandTools bool, theme termui.Theme) []string {
	innerW := max(1, width-2)
	bg := theme.ToolSuccessBg
	if e.Pending {
		bg = theme.ToolPendingBg
	} else if e.Failed || e.StepExit != 0 {
		bg = theme.ToolErrorBg
	}

	var body []string
	// Header: step #N: <intent>
	label := fmt.Sprintf("step #%d", e.StepNumber)
	if e.StepNumber <= 0 {
		label = "step"
	}
	header := theme.Bold + label + theme.Reset
	if intent := singleLineSummary(e.StepIntent); intent != "" {
		maxIntentW := max(8, innerW-termui.VisibleWidth(label)-2)
		header += ": " + theme.Dim + termui.TruncateToWidth(intent, maxIntentW, "…") + theme.Reset
	}
	body = append(body, restoreBg(header, bg, theme.Reset))

	// Show step code when expanded.
	if expandTools && strings.TrimSpace(e.StepCode) != "" {
		body = append(body, restoreBg(theme.Dim+"code:"+theme.Reset, bg, theme.Reset))
		for _, cl := range wrapPreservingBlankLines(strings.TrimRight(e.StepCode, "\n"), max(1, innerW-2)) {
			body = append(body, restoreBg("  "+theme.CodeBlockFg+cl+theme.Reset, bg, theme.Reset))
		}
	}

	// Step stdout/stderr output: tail 5 lines when collapsed, full output when expanded.
	if trimmedOut := strings.TrimRight(e.StepOutput, "\n"); trimmedOut != "" {
		wrapped := wrapPreservingBlankLines(trimmedOut, innerW)
		if !expandTools && len(wrapped) > stepTailLines {
			earlier := len(wrapped) - stepTailLines
			hint := fmt.Sprintf("... (%d earlier lines, ctrl+o to expand)", earlier)
			body = append(body, restoreBg(theme.Dim+hint+theme.Reset, bg, theme.Reset))
			wrapped = wrapped[earlier:]
		}
		for _, ol := range wrapped {
			body = append(body, restoreBg(ol, bg, theme.Reset))
		}
	}

	// Nested host.mcp.* call summary.
	if len(e.HostCalls) > 0 {
		if expandTools {
			for _, hc := range e.HostCalls {
				line := "  • " + hc.Capability
				if hc.Risk != "" {
					line += " [" + hc.Risk + "]"
				}
				body = append(body, restoreBg(theme.Dim+termui.TruncateToWidth(line, innerW, "…")+theme.Reset, bg, theme.Reset))
			}
		} else {
			caps := make([]string, 0, min(3, len(e.HostCalls)))
			for i := 0; i < len(e.HostCalls) && i < 3; i++ {
				caps = append(caps, e.HostCalls[i].Capability)
			}
			summary := fmt.Sprintf("host calls (%d): %s", len(e.HostCalls), strings.Join(caps, ", "))
			if len(e.HostCalls) > 3 {
				summary += fmt.Sprintf(" +%d", len(e.HostCalls)-3)
			}
			body = append(body, restoreBg(theme.Dim+termui.TruncateToWidth(summary, innerW, "…")+theme.Reset, bg, theme.Reset))
		}
	}

	// Footer status/duration line.
	if e.Pending {
		body = append(body, restoreBg(theme.Dim+"Running step..."+theme.Reset, bg, theme.Reset))
	} else {
		var statusParts []string
		if e.DurationMS > 0 {
			statusParts = append(statusParts, "Took "+formatDurationMS(e.DurationMS))
		}
		if e.StepExit != 0 {
			statusParts = append(statusParts, fmt.Sprintf("exit %d", e.StepExit))
		} else if e.Failed {
			statusParts = append(statusParts, "failed")
		}
		if len(statusParts) > 0 {
			style := theme.Dim
			if e.Failed || e.StepExit != 0 {
				style = theme.Error
			}
			body = append(body, restoreBg(style+strings.Join(statusParts, " · ")+theme.Reset, bg, theme.Reset))
		}
	}

	return theme.PaintBlock(body, width, bg, 1, 1)
}

func renderCompactionEntry(e *transcriptEntry, width int, expandTools bool, theme termui.Theme) []string {
	innerW := max(1, width-2)
	var header string
	if e.CompactedTokens > 0 {
		header = fmt.Sprintf("[compaction] Compacted from %s tokens", formatTokenCount(e.CompactedTokens))
	} else {
		header = "[compaction] Conversation compacted"
	}
	if !expandTools && strings.TrimSpace(e.CompactionNote) != "" {
		header += " (ctrl+o to expand)"
	}
	lines := []string{
		termui.TruncateToWidth("  "+theme.Dim+header+theme.Reset, width, "…"),
	}
	if expandTools && strings.TrimSpace(e.CompactionNote) != "" {
		for _, nl := range wrapPreservingBlankLines(strings.TrimSpace(e.CompactionNote), max(1, innerW-2)) {
			lines = append(lines, termui.TruncateToWidth("    "+theme.Muted+nl+theme.Reset, width, ""))
		}
	}
	return lines
}

func renderNoticeEntry(e *transcriptEntry, width int, theme termui.Theme) []string {
	innerW := max(1, width-2)
	style := theme.Dim
	switch strings.ToLower(e.Level) {
	case "warning":
		style = theme.Warning
	case "error":
		style = theme.Error
	}
	wrapped := wrapPreservingBlankLines(strings.TrimRight(e.Text, "\n"), innerW)
	out := make([]string, 0, len(wrapped))
	for _, wl := range wrapped {
		out = append(out, termui.TruncateToWidth("  "+style+wl+theme.Reset, width, ""))
	}
	return out
}

func wrapPreservingBlankLines(text string, width int) []string {
	if width < 1 {
		width = 1
	}
	text = sanitizePlainText(text)
	rawLines := strings.Split(text, "\n")
	out := make([]string, 0, len(rawLines))
	for _, rl := range rawLines {
		if rl == "" {
			out = append(out, "")
			continue
		}
		wrapped := termui.WrapPlainText(rl, width)
		if len(wrapped) == 0 {
			out = append(out, "")
			continue
		}
		out = append(out, wrapped...)
	}
	return out
}

// sanitizePlainText strips ANSI escape sequences and stray control characters
// from untrusted tool/step/model text while preserving newlines and tabs.
func sanitizePlainText(text string) string {
	text = normalizeNewlines(termui.StripANSI(text))
	if !strings.ContainsFunc(text, isUnsafeControl) {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range text {
		if isUnsafeControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isUnsafeControl(r rune) bool {
	if r == '\n' || r == '\t' {
		return false
	}
	return r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f)
}

func isReadTool(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return lower == "read" || lower == "read_file" || strings.HasSuffix(lower, ".read")
}

// restoreBg re-applies bg after any ANSI reset so tinted blocks keep continuous background fill.
func restoreBg(line, bg, reset string) string {
	if bg == "" || reset == "" {
		return line
	}
	return strings.ReplaceAll(line, reset, reset+bg)
}
