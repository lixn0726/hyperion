package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"hyperion"
	"hyperion/magpie"
	"hyperion/model"
	"hyperion/tui"
)

// translateEvent converts a core hyperion.Event into a tui.Event.
// It returns ok == false for unsupported or empty events that should be ignored.
func translateEvent(ev hyperion.Event, latestPromptTokens int64) (tui.Event, bool) {
	switch ev.Kind {
	case hyperion.EventTurnStart:
		return tui.Event{
			Kind:   tui.EventTurnStart,
			TurnID: ev.TurnID,
			Text:   ev.Prompt,
		}, true

	case hyperion.EventTurnEnd:
		turnUsage := toTUIUsage(ev.TurnUsage, latestPromptTokens)
		totalUsage := toTUIUsage(ev.TotalUsage, latestPromptTokens)
		out := tui.Event{
			Kind:       tui.EventTurnEnd,
			TurnID:     ev.TurnID,
			Outcome:    string(ev.Outcome),
			StopReason: ev.StopReason,
			Text:       ev.Reply,
			Error:      ev.Error,
			Usage:      &turnUsage,
			TotalUsage: &totalUsage,
		}
		if m := ev.Meter; m != nil {
			out.Meter = &tui.TurnMeter{
				ContextTokens: m.ContextTokens,
				Steps:         m.Steps,
				LLMCalls:      m.LLMCalls,
				ElapsedMS:     m.ElapsedMS,
				CacheHitRatio: m.CacheHitRatio,
			}
		}
		return out, true

	case hyperion.EventTextDelta:
		return tui.Event{
			Kind:   tui.EventTextDelta,
			TurnID: ev.TurnID,
			Text:   ev.Text,
		}, true

	case hyperion.EventThinkingDelta:
		return tui.Event{
			Kind:   tui.EventThinkingDelta,
			TurnID: ev.TurnID,
			Text:   ev.Text,
		}, true

	case hyperion.EventToolStart:
		return tui.Event{
			Kind:       tui.EventToolStart,
			TurnID:     ev.TurnID,
			ToolCallID: ev.ToolCallID,
			ToolName:   ev.ToolName,
			ToolIntent: ev.Intent,
			ToolInput:  string(ev.ToolInput),
		}, true

	case hyperion.EventToolEnd:
		out := tui.Event{
			Kind:       tui.EventToolEnd,
			TurnID:     ev.TurnID,
			ToolCallID: ev.ToolCallID,
			ToolName:   ev.ToolName,
			ToolOutput: ev.ToolOutput,
			DurationMS: ev.DurationMS,
			Error:      ev.Error,
		}
		if ev.ToolError {
			switch {
			case ev.Error != "":
				out.ToolError = ev.Error
			case ev.ToolOutput != "":
				out.ToolError = ev.ToolOutput
				out.ToolOutput = ""
			default:
				out.ToolError = "tool execution failed"
			}
		}
		return out, true

	case hyperion.EventStepStart:
		return tui.Event{
			Kind:       tui.EventStepStart,
			TurnID:     ev.TurnID,
			ToolCallID: ev.ToolCallID,
			StepNumber: ev.Step,
			StepIntent: ev.Intent,
			StepCode:   ev.Code,
		}, true

	case hyperion.EventStepChunk:
		return tui.Event{
			Kind:       tui.EventStepChunk,
			TurnID:     ev.TurnID,
			ToolCallID: ev.ToolCallID,
			StepNumber: ev.Step,
			Stream:     ev.Stream,
			Text:       ev.Text,
		}, true

	case hyperion.EventStepEnd:
		out := tui.Event{
			Kind:       tui.EventStepEnd,
			TurnID:     ev.TurnID,
			ToolCallID: ev.ToolCallID,
			StepNumber: ev.Step,
			StepIntent: ev.Intent,
			StepCode:   ev.Code,
			DurationMS: ev.DurationMS,
		}
		if ev.Result != nil {
			out.StepExitCode = ev.Result.ExitCode
			out.StepFailed = ev.Result.ExitCode != 0 || ev.Result.TimedOut
			if out.DurationMS == 0 {
				out.DurationMS = ev.Result.Duration.Milliseconds()
			}
		}
		return out, true

	case hyperion.EventHostCall:
		if ev.HostCall == nil {
			return tui.Event{}, false
		}
		return tui.Event{
			Kind:           tui.EventHostCall,
			TurnID:         ev.TurnID,
			ToolCallID:     ev.ToolCallID,
			StepNumber:     ev.Step,
			HostCapability: ev.HostCall.Capability,
			HostRisk:       string(ev.HostCall.Risk),
			DurationMS:     ev.HostCall.DurationMS,
			Error:          ev.HostCall.Error,
		}, true

	case hyperion.EventSteering:
		return tui.Event{
			Kind:   tui.EventSteering,
			TurnID: ev.TurnID,
			Text:   ev.Text,
		}, true

	case hyperion.EventFollowUp:
		return tui.Event{
			Kind:   tui.EventFollowUp,
			TurnID: ev.TurnID,
			Text:   ev.Text,
		}, true

	case hyperion.EventCompaction:
		out := tui.Event{
			Kind:   tui.EventCompaction,
			TurnID: ev.TurnID,
		}
		if ev.Compaction != nil {
			out.CompactedTokens = ev.Compaction.Usage.PromptTokens()
			out.CompactionNote = formatCompactionNote(ev.Compaction)
		}
		return out, true

	case hyperion.EventUsage:
		turnUsage := toTUIUsage(ev.TurnUsage, latestPromptTokens)
		totalUsage := toTUIUsage(ev.TotalUsage, latestPromptTokens)
		return tui.Event{
			Kind:       tui.EventUsage,
			TurnID:     ev.TurnID,
			Usage:      &turnUsage,
			TotalUsage: &totalUsage,
		}, true

	default:
		return tui.Event{}, false
	}
}

func toTUIUsage(u model.Usage, latestPromptTokens int64) tui.Usage {
	return tui.Usage{
		InputTokens:     u.InputTokens,
		OutputTokens:    u.OutputTokens,
		CacheReadTokens: u.CacheReadTokens,
		PromptTokens:    latestPromptTokens,
	}
}

func formatCompactionNote(c *hyperion.CompactionResult) string {
	if c == nil {
		return ""
	}
	if c.ArchivedCount > 0 && c.FirstKeptSeq > 0 {
		return fmt.Sprintf("archived %d messages (kept from #%d)", c.ArchivedCount, c.FirstKeptSeq)
	}
	if c.ArchivedCount > 0 {
		return fmt.Sprintf("archived %d messages", c.ArchivedCount)
	}
	return "context compacted"
}

// hydrateHistory transforms sequenced conversation messages into TUI history items,
// pairing assistant tool calls with their corresponding tool results by ToolUseID.
func hydrateHistory(msgs []hyperion.SequencedMessage) []tui.HistoryItem {
	if len(msgs) == 0 {
		return nil
	}

	toolResults := make(map[string]model.Block)
	knownCalls := make(map[string]bool)
	for _, sm := range msgs {
		for _, blk := range sm.Msg.Blocks {
			switch blk.Kind {
			case model.BlockToolCall:
				if blk.ID != "" {
					knownCalls[blk.ID] = true
				}
			case model.BlockToolResult:
				if blk.ToolUseID != "" {
					toolResults[blk.ToolUseID] = blk
				}
			}
		}
	}

	items := make([]tui.HistoryItem, 0, len(msgs))
	for _, sm := range msgs {
		switch sm.Msg.Role {
		case model.RoleUser:
			var texts []string
			var orphanResults []model.Block
			for _, blk := range sm.Msg.Blocks {
				switch blk.Kind {
				case model.BlockText:
					if strings.TrimSpace(blk.Text) != "" {
						texts = append(texts, blk.Text)
					}
				case model.BlockToolResult:
					if blk.ToolUseID == "" || !knownCalls[blk.ToolUseID] {
						orphanResults = append(orphanResults, blk)
					}
				}
			}
			if len(texts) > 0 {
				items = append(items, tui.HistoryItem{
					Role: "user",
					Text: strings.Join(texts, "\n\n"),
				})
			}
			for _, res := range orphanResults {
				item := tui.HistoryItem{Role: "tool", ToolName: res.Name}
				if res.IsError {
					item.ToolError = nonEmptyOr(res.Text, "tool error")
				} else {
					item.ToolOutput = res.Text
				}
				items = append(items, item)
			}

		case model.RoleAssistant:
			var thinking []string
			var texts []string
			var calls []model.Block
			for _, blk := range sm.Msg.Blocks {
				switch blk.Kind {
				case model.BlockThinking:
					if blk.Text != "" {
						thinking = append(thinking, blk.Text)
					}
				case model.BlockText:
					if blk.Text != "" {
						texts = append(texts, blk.Text)
					}
				case model.BlockToolCall:
					calls = append(calls, blk)
				}
			}
			if len(thinking) > 0 || len(texts) > 0 {
				items = append(items, tui.HistoryItem{
					Role:     "assistant",
					Thinking: strings.Join(thinking, "\n\n"),
					Text:     strings.Join(texts, "\n\n"),
				})
			}
			for _, call := range calls {
				item := tui.HistoryItem{
					Role:       "tool",
					ToolName:   call.Name,
					ToolIntent: extractToolIntent(call.Input),
					ToolInput:  string(call.Input),
				}
				if res, ok := toolResults[call.ID]; ok {
					if res.IsError {
						item.ToolError = nonEmptyOr(res.Text, "tool error")
					} else {
						item.ToolOutput = res.Text
					}
				}
				items = append(items, item)
			}
		}
	}

	return items
}

func extractToolIntent(input []byte) string {
	var object map[string]any
	if err := json.Unmarshal(input, &object); err != nil {
		return ""
	}
	intent, _ := object["intent"].(string)
	return strings.TrimSpace(intent)
}

func nonEmptyOr(s, fallback string) string {
	if strings.TrimSpace(s) != "" {
		return s
	}
	return fallback
}

// detectGitBranch reads .git/HEAD without spawning subprocesses, supporting
// standard repositories, git worktree .git pointer files, and detached HEADs.
func detectGitBranch(workDir string) string {
	dir := strings.TrimSpace(workDir)
	if dir == "" {
		return ""
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}

	gitDir := findGitDir(dir)
	if gitDir == "" {
		return ""
	}

	raw, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return ""
	}
	head := strings.TrimSpace(string(raw))
	if head == "" {
		return ""
	}
	if strings.HasPrefix(head, "ref:") {
		ref := strings.TrimSpace(strings.TrimPrefix(head, "ref:"))
		return strings.TrimPrefix(ref, "refs/heads/")
	}
	if len(head) > 7 {
		return head[:7]
	}
	return head
}

func findGitDir(startDir string) string {
	dir := startDir
	for {
		dotGit := filepath.Join(dir, ".git")
		info, err := os.Stat(dotGit)
		if err == nil {
			if info.IsDir() {
				return dotGit
			}
			if resolved := parseGitDirFile(dir, dotGit); resolved != "" {
				return resolved
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func parseGitDirFile(repoDir, dotGitPath string) string {
	raw, err := os.ReadFile(dotGitPath)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "gitdir:") {
			continue
		}
		target := strings.TrimSpace(strings.TrimPrefix(trimmed, "gitdir:"))
		if target == "" {
			return ""
		}
		if filepath.IsAbs(target) {
			return filepath.Clean(target)
		}
		return filepath.Clean(filepath.Join(repoDir, target))
	}
	return ""
}

// formatSkillPrompt wraps a skill's markdown body and optional user request
// into a structured prompt ready for submission.
func formatSkillPrompt(entry magpie.SkillEntry, body, extraArgs string) string {
	var b strings.Builder
	name := strings.TrimSpace(entry.Name)
	if name == "" {
		name = "skill"
	}
	b.WriteString("Apply the ")
	b.WriteString(name)
	b.WriteString(" skill instructions below")
	if p := strings.TrimSpace(entry.Path); p != "" {
		b.WriteString(" (source: ")
		b.WriteString(p)
		b.WriteString(")")
	}
	b.WriteString(".\n\n<skill name=\"")
	b.WriteString(name)
	b.WriteString("\">\n")
	b.WriteString(strings.TrimSpace(body))
	b.WriteString("\n</skill>")
	if extra := strings.TrimSpace(extraArgs); extra != "" {
		b.WriteString("\n\nUser request:\n")
		b.WriteString(extra)
	}
	return b.String()
}
