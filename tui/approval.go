package tui

import (
	"fmt"
	"strings"

	"hyperion/tui/internal/termui"
)

const approvalMaxArgLines = 6

var approvalChoices = []string{
	"Allow once (y)",
	"Allow for session (a)",
	"Deny (n)",
}

// ApprovalPrompt renders an inline confirmation card in the editor slot for a PendingApproval.
type ApprovalPrompt struct {
	pending  PendingApproval
	selected int
	resolved bool
}

// NewApprovalPrompt creates a new interactive approval card.
func NewApprovalPrompt(p PendingApproval) *ApprovalPrompt {
	return &ApprovalPrompt{
		pending:  p,
		selected: 0,
	}
}

// HandleKey processes user input and returns (resolved, decision).
func (a *ApprovalPrompt) HandleKey(ev termui.KeyEvent) bool {
	if a.resolved {
		return true
	}
	switch ev.Kind {
	case termui.KeyEscape:
		a.respond(ApprovalDecision{Allowed: false, Reason: "denied by user"})
		return true

	case termui.KeyUp:
		a.selected = (a.selected - 1 + len(approvalChoices)) % len(approvalChoices)
		return false

	case termui.KeyDown:
		a.selected = (a.selected + 1) % len(approvalChoices)
		return false

	case termui.KeyEnter:
		a.respond(decisionForChoice(a.selected))
		return true

	case termui.KeyRune:
		if ev.Mod.Ctrl {
			if strings.ToLower(string(ev.Rune)) == "c" {
				a.respond(ApprovalDecision{Allowed: false, Reason: "denied by user"})
				return true
			}
			return false
		}
		switch strings.ToLower(string(ev.Rune)) {
		case "k":
			a.selected = (a.selected - 1 + len(approvalChoices)) % len(approvalChoices)
		case "j":
			a.selected = (a.selected + 1) % len(approvalChoices)
		case "y":
			a.respond(ApprovalDecision{Allowed: true, AllowSession: false, Reason: "approved once"})
			return true
		case "a":
			a.respond(ApprovalDecision{Allowed: true, AllowSession: true, Reason: "approved for session"})
			return true
		case "n":
			a.respond(ApprovalDecision{Allowed: false, AllowSession: false, Reason: "denied by user"})
			return true
		}
	}
	return false
}

// Deny resolves the prompt negatively (used during shutdown or Esc abort).
func (a *ApprovalPrompt) Deny(reason string) {
	if reason == "" {
		reason = "canceled"
	}
	a.respond(ApprovalDecision{Allowed: false, Reason: reason})
}

func (a *ApprovalPrompt) respond(d ApprovalDecision) {
	if a.resolved {
		return
	}
	a.resolved = true
	if a.pending.Respond != nil {
		a.pending.Respond(d)
	}
}

func decisionForChoice(idx int) ApprovalDecision {
	switch idx {
	case 0:
		return ApprovalDecision{Allowed: true, AllowSession: false, Reason: "approved once"}
	case 1:
		return ApprovalDecision{Allowed: true, AllowSession: true, Reason: "approved for session"}
	default:
		return ApprovalDecision{Allowed: false, AllowSession: false, Reason: "denied by user"}
	}
}

// Render builds the inline bordered approval card for the active editor slot.
func (a *ApprovalPrompt) Render(width int, theme termui.Theme) []string {
	width = max(1, width)
	req := a.pending.Request

	title := "Approval Required"
	if req.Turn > 0 || req.Step > 0 {
		title = fmt.Sprintf("Approval Required (turn %d · step %d)", req.Turn, req.Step)
	}
	lines := []string{
		renderRule(width, theme.Warning, title, theme.Warning+theme.Bold, theme.Reset),
	}

	riskStyle := theme.Warning
	lowerRisk := strings.ToLower(strings.TrimSpace(req.Risk))
	if lowerRisk == "high" || lowerRisk == "critical" || lowerRisk == "destructive" {
		riskStyle = theme.Error
	} else if lowerRisk == "low" || lowerRisk == "read" {
		riskStyle = theme.Muted
	}

	capName := singleLineSummary(req.Capability)
	riskText := singleLineSummary(req.Risk)
	capLine := "  " + theme.Bold + "Capability: " + theme.Reset + theme.Accent + capName + theme.Reset
	if riskText != "" {
		capLine += "   " + theme.Dim + "Risk: " + theme.Reset + riskStyle + riskText + theme.Reset
	}
	lines = append(lines, termui.TruncateToWidth(capLine, width, "…"))

	if args := strings.TrimSpace(sanitizePlainText(req.ArgsJSON)); args != "" {
		innerW := max(1, width-4)
		wrapped := wrapPreservingBlankLines(args, innerW)
		if len(wrapped) > approvalMaxArgLines {
			hidden := len(wrapped) - approvalMaxArgLines
			wrapped = wrapped[:approvalMaxArgLines]
			wrapped = append(wrapped, fmt.Sprintf("... (%d more lines truncated)", hidden))
		}
		lines = append(lines, termui.TruncateToWidth("  "+theme.Dim+"Args:"+theme.Reset, width, "…"))
		for _, wl := range wrapped {
			lines = append(lines, termui.TruncateToWidth("    "+theme.CodeBlockFg+wl+theme.Reset, width, "…"))
		}
	}

	for i, choice := range approvalChoices {
		var row string
		if i == a.selected {
			row = "  " + theme.Accent + theme.Bold + "→ " + choice + theme.Reset
		} else {
			row = "    " + choice
		}
		lines = append(lines, termui.TruncateToWidth(row, width, "…"))
	}

	hint := "  " + theme.Muted + "↑/↓ navigate · y allow · a allow session · n/esc deny · enter confirm" + theme.Reset
	lines = append(lines, termui.TruncateToWidth(hint, width, "…"))
	lines = append(lines, renderRule(width, theme.Warning, "", "", theme.Reset))
	return lines
}
