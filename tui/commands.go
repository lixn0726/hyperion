package tui

import (
	"context"
	"fmt"
	"strings"
)

var defaultThinkingLevels = []string{"off", "low", "medium", "high"}

// builtinCommands returns the canonical slash command catalog for autocomplete and /help.
func builtinCommands() []CommandSpec {
	return []CommandSpec{
		{Name: "/help", Aliases: []string{"/hotkeys"}, Usage: "/help", Description: "Show commands and keyboard shortcuts"},
		{Name: "/model", Usage: "/model [query]", Description: "Select or switch model"},
		{Name: "/thinking", Usage: "/thinking [level]", Description: "Set reasoning effort level"},
		{Name: "/mode", Usage: "/mode [readonly|request|auto|turbo]", Description: "Select or switch safety mode"},
		{Name: "/sandbox", Usage: "/sandbox [bun|quickjs]", Description: "Select or switch sandbox runtime"},
		{Name: "/new", Usage: "/new", Description: "Start a fresh session"},
		{Name: "/resume", Aliases: []string{"/sessions"}, Usage: "/resume", Description: "Resume another session"},
		{Name: "/compact", Usage: "/compact [instructions]", Description: "Compact conversation context"},
		{Name: "/skills", Usage: "/skills", Description: "Browse available skills"},
		{Name: "/skill", Usage: "/skill <name> [prompt]", Description: "Run a skill with optional prompt", NeedsArg: true},
		{Name: "/mcp", Usage: "/mcp", Description: "Inspect connected MCP servers"},
		{Name: "/clear", Usage: "/clear", Description: "Clear screen transcript view"},
		{Name: "/quit", Aliases: []string{"/exit"}, Usage: "/quit", Description: "Exit hyperion"},
	}
}

// parseSlashCommand detects whether input is a slash command invocation.
// File paths containing additional slashes in the first token (e.g. "/Users/foo") are NOT treated as commands.
func parseSlashCommand(text string) (cmd string, args string, ok bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "/") || strings.Contains(trimmed, "\n") {
		return "", "", false
	}
	first := trimmed
	rest := ""
	if idx := strings.IndexAny(trimmed, " \t"); idx >= 0 {
		first = trimmed[:idx]
		rest = strings.TrimSpace(trimmed[idx+1:])
	}
	if len(first) <= 1 || strings.Contains(first[1:], "/") {
		return "", "", false
	}
	// Support "/skill:<name> [prompt]" convenience syntax.
	if strings.HasPrefix(strings.ToLower(first), "/skill:") {
		skillName := strings.TrimSpace(first[len("/skill:"):])
		combined := skillName
		if rest != "" {
			combined += " " + rest
		}
		return "/skill", combined, true
	}
	return strings.ToLower(first), rest, true
}

func (a *app) executeSlashCommand(cmd, args string) {
	switch cmd {
	case "/help", "/hotkeys":
		a.cmdHelp()
	case "/model":
		a.cmdModel(args)
	case "/thinking":
		a.cmdThinking(args)
	case "/mode":
		a.cmdMode(args)
	case "/sandbox":
		a.cmdSandbox(args)
	case "/new":
		a.cmdNew()
	case "/resume", "/sessions":
		a.cmdResume()
	case "/compact":
		a.cmdCompact(args)
	case "/skills":
		a.cmdSkills()
	case "/skill":
		a.cmdSkill(args)
	case "/mcp":
		a.cmdMCP()
	case "/clear":
		a.cmdClear()
	case "/quit", "/exit":
		a.quitRequested = true
	default:
		a.transcript.AppendNotice("warning", fmt.Sprintf("Unknown command: %s (type /help for available commands)", cmd))
	}
}

func (a *app) cmdHelp() {
	var b strings.Builder
	b.WriteString("Commands:\n")
	for _, c := range a.commands {
		b.WriteString(fmt.Sprintf("  %-24s %s\n", c.Usage, c.Description))
	}
	b.WriteString("\nShortcuts:\n")
	b.WriteString("  Enter / Option+Enter     Submit prompt (while busy: steer / follow-up)\n")
	b.WriteString("  Option+Up                Restore queued messages into editor\n")
	b.WriteString("  Shift+Enter / Ctrl+J     Insert newline\n")
	b.WriteString("  Esc                      Dismiss popup or abort active turn\n")
	b.WriteString("  Ctrl+C (x2) / Ctrl+D     Clear editor / exit gracefully\n")
	b.WriteString("  Ctrl+L / Ctrl+P          Open model picker / cycle model (Shift+Ctrl+P prev)\n")
	b.WriteString("  Shift+Tab                Cycle thinking effort\n")
	b.WriteString("  Ctrl+O / Ctrl+T          Toggle tool output expand / thinking visibility")
	a.transcript.AppendNotice("info", b.String())
}

func (a *app) cmdModel(query string) {
	models := a.backend.ListModels()
	if len(models) == 0 {
		a.transcript.AppendNotice("warning", "No models available.")
		return
	}
	query = strings.TrimSpace(query)
	if query != "" {
		matched := matchModels(models, query)
		if len(matched) == 1 {
			a.switchModel(matched[0].ID)
			return
		}
		if len(matched) == 0 {
			a.transcript.AppendNotice("warning", fmt.Sprintf("No model matching %q.", query))
			return
		}
	}

	items := make([]SelectorItem, 0, len(models))
	for _, m := range models {
		label := m.DisplayName
		if label == "" {
			label = m.ID
		}
		var details []string
		if m.Provider != "" {
			details = append(details, m.Provider)
		}
		if m.ID != "" && m.ID != label {
			details = append(details, m.ID)
		}
		if m.ContextWindow > 0 {
			details = append(details, formatTokenCount(m.ContextWindow)+" ctx")
		}
		items = append(items, SelectorItem{
			ID:         m.ID,
			Label:      label,
			Detail:     strings.Join(details, " · "),
			SearchText: m.Provider + " " + m.ID,
			Current:    m.Current,
		})
	}
	a.selector = NewInlineSelector("Select Model", items, true, query, func(item SelectorItem) {
		a.selector = nil
		a.switchModel(item.ID)
	}, func() {
		a.selector = nil
	})
}

func matchModels(models []ModelOption, query string) []ModelOption {
	lowerQ := strings.ToLower(query)
	// Prefer exact match on ID or provider/ID or DisplayName.
	for _, m := range models {
		if strings.ToLower(m.ID) == lowerQ ||
			strings.ToLower(m.DisplayName) == lowerQ ||
			(m.Provider != "" && strings.ToLower(m.Provider+"/"+m.ID) == lowerQ) {
			return []ModelOption{m}
		}
	}
	var matches []ModelOption
	for _, m := range models {
		hay := strings.ToLower(m.Provider + " " + m.ID + " " + m.DisplayName)
		if strings.Contains(hay, lowerQ) {
			matches = append(matches, m)
		}
	}
	return matches
}

func (a *app) switchModel(modelID string) {
	if a.isBusy() {
		a.transcript.AppendNotice("warning", "Cannot switch model while a turn is running (press Esc to abort first).")
		return
	}
	if err := a.backend.SwitchModel(a.loopCtx, modelID); err != nil {
		a.transcript.AppendNotice("error", fmt.Sprintf("Failed to switch model: %v", err))
		return
	}
	a.refreshState()
	label := a.state.DisplayModel
	if label == "" {
		label = a.state.Model
	}
	if label == "" {
		label = modelID
	}
	a.transcript.AppendNotice("info", "Switched model to "+label)
}

func (a *app) cmdThinking(level string) {
	levels := a.thinkingLevels()
	level = strings.TrimSpace(level)
	if level != "" {
		a.setThinkingLevel(level)
		return
	}
	current := strings.ToLower(strings.TrimSpace(a.state.ReasoningEffort))
	items := make([]SelectorItem, 0, len(levels))
	for _, lv := range levels {
		items = append(items, SelectorItem{
			ID:      lv,
			Label:   lv,
			Current: strings.ToLower(lv) == current,
		})
	}
	a.selector = NewInlineSelector("Reasoning Effort", items, false, "", func(item SelectorItem) {
		a.selector = nil
		a.setThinkingLevel(item.ID)
	}, func() {
		a.selector = nil
	})
}

func (a *app) setThinkingLevel(level string) {
	if a.isBusy() {
		a.transcript.AppendNotice("warning", "Cannot change thinking level while a turn is running.")
		return
	}
	if err := a.backend.SetThinking(a.loopCtx, level); err != nil {
		a.transcript.AppendNotice("error", fmt.Sprintf("Failed to set thinking level: %v", err))
		return
	}
	a.refreshState()
	a.transcript.AppendNotice("info", "Reasoning effort set to "+level)
}

func (a *app) thinkingLevels() []string {
	if len(a.state.ThinkingLevels) > 0 {
		return a.state.ThinkingLevels
	}
	return defaultThinkingLevels
}

func (a *app) cmdMode(args string) {
	switcher, ok := a.backend.(ModeSwitchBackend)
	if !ok {
		a.transcript.AppendNotice("warning", "Safety mode switching is not supported by this backend.")
		return
	}
	mode := strings.TrimSpace(args)
	if mode != "" {
		a.setSafetyMode(switcher, mode)
		return
	}
	options := switcher.ListSafetyModes()
	if len(options) == 0 {
		a.transcript.AppendNotice("warning", "No safety modes available.")
		return
	}
	items := buildModeSelectorItems(options, a.state.SafetyMode)
	a.selector = NewInlineSelector("Safety Mode", items, false, "", func(item SelectorItem) {
		a.selector = nil
		a.setSafetyMode(switcher, item.ID)
	}, func() {
		a.selector = nil
	})
}

func (a *app) setSafetyMode(switcher ModeSwitchBackend, mode string) {
	if a.isBusy() || a.compacting {
		a.transcript.AppendNotice("warning", "Cannot change safety mode while busy (press Esc to abort first).")
		return
	}
	if err := switcher.SetSafetyMode(a.loopCtx, mode); err != nil {
		a.transcript.AppendNotice("error", fmt.Sprintf("Failed to set safety mode: %v", err))
		return
	}
	a.refreshState()
	active := strings.TrimSpace(a.state.SafetyMode)
	if active == "" {
		active = mode
	}
	a.transcript.AppendNotice("info", "Safety mode set to "+active)
}

func (a *app) cmdSandbox(args string) {
	switcher, ok := a.backend.(ModeSwitchBackend)
	if !ok {
		a.transcript.AppendNotice("warning", "Sandbox runtime switching is not supported by this backend.")
		return
	}
	runtime := strings.TrimSpace(args)
	if runtime != "" {
		a.setSandboxRuntime(switcher, runtime)
		return
	}
	options := switcher.ListSandboxRuntimes()
	if len(options) == 0 {
		a.transcript.AppendNotice("warning", "No sandbox runtimes available.")
		return
	}
	items := buildModeSelectorItems(options, a.state.SandboxRuntime)
	a.selector = NewInlineSelector("Sandbox Runtime", items, false, "", func(item SelectorItem) {
		a.selector = nil
		a.setSandboxRuntime(switcher, item.ID)
	}, func() {
		a.selector = nil
	})
}

func (a *app) setSandboxRuntime(switcher ModeSwitchBackend, runtime string) {
	if a.isBusy() || a.compacting {
		a.transcript.AppendNotice("warning", "Cannot change sandbox runtime while busy (press Esc to abort first).")
		return
	}
	if err := switcher.SetSandboxRuntime(a.loopCtx, runtime); err != nil {
		a.transcript.AppendNotice("error", fmt.Sprintf("Failed to set sandbox runtime: %v", err))
		return
	}
	a.refreshState()
	active := strings.TrimSpace(a.state.SandboxRuntime)
	if active == "" {
		active = runtime
	}
	a.transcript.AppendNotice("info", "Sandbox runtime set to "+active)
}

func buildModeSelectorItems(options []ModeOption, fallbackCurrent string) []SelectorItem {
	hasCurrent := false
	for _, opt := range options {
		if opt.Current {
			hasCurrent = true
			break
		}
	}
	fallbackCurrent = strings.TrimSpace(fallbackCurrent)
	items := make([]SelectorItem, 0, len(options))
	for _, opt := range options {
		label := strings.TrimSpace(opt.Title)
		if label == "" {
			label = opt.ID
		}
		isCurrent := opt.Current
		if !hasCurrent && fallbackCurrent != "" && strings.EqualFold(opt.ID, fallbackCurrent) {
			isCurrent = true
		}
		items = append(items, SelectorItem{
			ID:         opt.ID,
			Label:      label,
			Detail:     singleLineSummary(opt.Description),
			SearchText: opt.ID,
			Current:    isCurrent,
		})
	}
	return items
}

func (a *app) cmdNew() {
	if a.isBusy() || a.compacting {
		a.transcript.AppendNotice("warning", "Cannot start a new session while busy (press Esc to abort first).")
		return
	}
	if err := a.backend.NewSession(a.loopCtx); err != nil {
		a.transcript.AppendNotice("error", fmt.Sprintf("Failed to start new session: %v", err))
		return
	}
	a.reloadSessionView()
	a.transcript.AppendNotice("info", "Started new session.")
}

func (a *app) cmdResume() {
	if a.isBusy() || a.compacting {
		a.transcript.AppendNotice("warning", "Cannot switch sessions while busy (press Esc to abort first).")
		return
	}
	sessions, err := a.backend.ListSessions(a.loopCtx)
	if err != nil {
		a.transcript.AppendNotice("error", fmt.Sprintf("Failed to list sessions: %v", err))
		return
	}
	if len(sessions) == 0 {
		a.transcript.AppendNotice("info", "No saved sessions found.")
		return
	}
	items := make([]SelectorItem, 0, len(sessions))
	for _, s := range sessions {
		label := shortSessionID(s.SessionID)
		if preview := singleLineSummary(s.Preview); preview != "" {
			label += " · " + preview
		}
		var details []string
		if s.Turns > 0 {
			details = append(details, fmt.Sprintf("%d turns", s.Turns))
		}
		if s.UpdatedAt != "" {
			details = append(details, s.UpdatedAt)
		}
		items = append(items, SelectorItem{
			ID:         s.SessionID,
			Label:      label,
			Detail:     strings.Join(details, " · "),
			SearchText: s.SessionID + " " + s.Preview,
			Current:    s.Current,
		})
	}
	a.selector = NewInlineSelector("Resume Session", items, true, "", func(item SelectorItem) {
		a.selector = nil
		if err := a.backend.SwitchSession(a.loopCtx, item.ID); err != nil {
			a.transcript.AppendNotice("error", fmt.Sprintf("Failed to switch session: %v", err))
			return
		}
		a.reloadSessionView()
	}, func() {
		a.selector = nil
	})
}

func (a *app) cmdCompact(instructions string) {
	if a.isBusy() || a.compacting {
		a.transcript.AppendNotice("warning", "Cannot compact while another operation is running.")
		return
	}
	a.compacting = true
	compactCtx, cancel := context.WithCancel(a.loopCtx)
	a.compactCancel = cancel
	go func() {
		err := a.backend.Compact(compactCtx, instructions)
		a.postAction(func() {
			cancel()
			a.compacting = false
			a.compactCancel = nil
			if err != nil {
				if compactCtx.Err() != nil {
					a.transcript.AppendNotice("warning", "Compaction canceled.")
				} else {
					a.transcript.AppendNotice("error", fmt.Sprintf("Compaction failed: %v", err))
				}
			} else {
				a.refreshState()
			}
		})
	}()
}

func (a *app) cmdSkills() {
	skills := a.backend.ListSkills()
	if len(skills) == 0 {
		a.transcript.AppendNotice("info", "No skills loaded.")
		return
	}
	items := make([]SelectorItem, 0, len(skills))
	for _, sk := range skills {
		detail := sk.Description
		if sk.Source != "" {
			if detail != "" {
				detail = "[" + sk.Source + "] " + detail
			} else {
				detail = "[" + sk.Source + "]"
			}
		}
		items = append(items, SelectorItem{
			ID:         sk.Name,
			Label:      sk.Name,
			Detail:     singleLineSummary(detail),
			SearchText: sk.Path + " " + sk.Source,
		})
	}
	a.selector = NewInlineSelector("Skills (select to insert /skill)", items, true, "", func(item SelectorItem) {
		a.selector = nil
		a.editor.SetText("/skill " + item.ID + " ")
	}, func() {
		a.selector = nil
	})
}

func (a *app) cmdSkill(args string) {
	args = strings.TrimSpace(args)
	if args == "" {
		a.cmdSkills()
		return
	}
	name := args
	extra := ""
	if idx := strings.IndexAny(args, " \t"); idx >= 0 {
		name = strings.TrimSpace(args[:idx])
		extra = strings.TrimSpace(args[idx+1:])
	}
	prompt, err := a.backend.BuildSkillPrompt(name, extra)
	if err != nil {
		a.transcript.AppendNotice("error", fmt.Sprintf("Skill %q failed: %v", name, err))
		return
	}
	display := "/skill " + name
	if extra != "" {
		display += " " + extra
	}
	a.submitPrompt(prompt, display, SubmitSteer)
}

func (a *app) cmdMCP() {
	servers := a.backend.ListMCPServers()
	if len(servers) == 0 {
		a.transcript.AppendNotice("info", "No MCP servers connected.")
		return
	}
	items := make([]SelectorItem, 0, len(servers))
	serverByName := make(map[string]MCPServerInfo, len(servers))
	for _, srv := range servers {
		serverByName[srv.Name] = srv
		var details []string
		if srv.Transport != "" {
			details = append(details, srv.Transport)
		}
		details = append(details, fmt.Sprintf("%d tools", srv.ToolCount))
		if srv.Endpoint != "" {
			details = append(details, srv.Endpoint)
		}
		items = append(items, SelectorItem{
			ID:         srv.Name,
			Label:      srv.Name,
			Detail:     strings.Join(details, " · "),
			SearchText: strings.Join(srv.Tools, " "),
		})
	}
	a.selector = NewInlineSelector("MCP Servers (enter to inspect tools)", items, true, "", func(item SelectorItem) {
		a.selector = nil
		srv := serverByName[item.ID]
		var b strings.Builder
		b.WriteString(fmt.Sprintf("MCP server %s (%s, %d tools)", srv.Name, srv.Transport, srv.ToolCount))
		if srv.Endpoint != "" {
			b.WriteString("\n  endpoint: " + srv.Endpoint)
		}
		if len(srv.Tools) > 0 {
			b.WriteString("\n  tools: " + strings.Join(srv.Tools, ", "))
		}
		a.transcript.AppendNotice("info", b.String())
	}, func() {
		a.selector = nil
	})
}

func (a *app) cmdClear() {
	a.transcript.Clear()
	_ = a.renderer.ClearAndReset()
}
