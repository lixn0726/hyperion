package tui

import (
	"fmt"
	"strings"
	"testing"

	"hyperion/tui/internal/termui"
)

func TestTranscriptStreamingThinkingToolStepAndToggles(t *testing.T) {
	tr := NewTranscript()
	theme := termui.DetectTheme()

	tr.AppendUser("帮我检查一下 sdk/session.go")
	tr.ApplyEvent(Event{Kind: EventTurnStart, TurnID: "t1"})
	tr.ApplyEvent(Event{Kind: EventThinkingDelta, TurnID: "t1", Text: "Inspecting session concurrency semantics..."})
	tr.ApplyEvent(Event{Kind: EventTextDelta, TurnID: "t1", Text: "Here is what I found:\n\n- Uses mutex protection."})

	// Tool: read (output hidden when collapsed & ok)
	tr.ApplyEvent(Event{Kind: EventToolStart, TurnID: "t1", ToolCallID: "c1", ToolName: "read", ToolInput: "sdk/session.go:1-40"})
	tr.ApplyEvent(Event{Kind: EventToolEnd, TurnID: "t1", ToolCallID: "c1", ToolName: "read", ToolOutput: "package sdk\nline2\nline3", DurationMS: 320})

	// Tool: generic with > 8 lines output
	var bigOut strings.Builder
	for i := 1; i <= 12; i++ {
		bigOut.WriteString(fmt.Sprintf("result line %d\n", i))
	}
	tr.ApplyEvent(Event{Kind: EventToolStart, TurnID: "t1", ToolCallID: "c2", ToolName: "search", ToolInput: "query=SubmitPrompt"})
	tr.ApplyEvent(Event{Kind: EventToolEnd, TurnID: "t1", ToolCallID: "c2", ToolName: "search", ToolOutput: bigOut.String(), DurationMS: 1250})

	// Sandbox step with 8 output lines + nested host.mcp.* call
	tr.ApplyEvent(Event{Kind: EventStepStart, TurnID: "t1", StepNumber: 1, StepIntent: "Run go test", StepCode: "await sh('go test')"})
	for i := 1; i <= 8; i++ {
		tr.ApplyEvent(Event{Kind: EventStepChunk, TurnID: "t1", StepNumber: 1, Stream: "stdout", Text: fmt.Sprintf("step out %d\n", i)})
	}
	tr.ApplyEvent(Event{Kind: EventHostCall, TurnID: "t1", StepNumber: 1, HostCapability: "host.mcp.github.list_prs", HostRisk: "read"})
	tr.ApplyEvent(Event{Kind: EventStepEnd, TurnID: "t1", StepNumber: 1, StepExitCode: 0, DurationMS: 1500})

	tr.ApplyEvent(Event{Kind: EventCompaction, CompactedTokens: 25000, CompactionNote: "Detailed compaction summary note"})
	tr.ApplyEvent(Event{Kind: EventTurnEnd, TurnID: "t1", Outcome: "completed"})

	// 1. Collapsed tools + visible thinking (default Pi setting).
	collapsed := tr.Render(80, true, false, theme)
	plain := stripJoin(collapsed)

	assertContains(t, plain, "帮我检查一下 sdk/session.go")
	assertContains(t, plain, "Inspecting session concurrency semantics...")
	assertContains(t, plain, "Here is what I found:")
	// read tool output hidden when collapsed & ok
	assertContains(t, plain, "read sdk/session.go:1-40")
	assertContains(t, plain, "Took 0.3s")
	if strings.Contains(plain, "package sdk") {
		t.Errorf("expected read tool output to be hidden when collapsed")
	}
	// generic tool shows first 8 lines + "... (4 more lines, ctrl+o to expand)"
	assertContains(t, plain, "result line 1")
	assertContains(t, plain, "result line 8")
	assertContains(t, plain, "... (4 more lines, ctrl+o to expand)")
	if strings.Contains(plain, "result line 9") {
		t.Errorf("expected line 9 to be hidden when tool collapsed")
	}
	// sandbox step shows tail 5 lines (4..8) + "... (3 earlier lines, ctrl+o to expand)" + host call summary
	assertContains(t, plain, "step #1: Run go test")
	assertContains(t, plain, "... (3 earlier lines, ctrl+o to expand)")
	assertContains(t, plain, "step out 4")
	assertContains(t, plain, "step out 8")
	if strings.Contains(plain, "step out 1") {
		t.Errorf("expected earlier step lines to be hidden when collapsed")
	}
	assertContains(t, plain, "host calls (1): host.mcp.github.list_prs")
	assertContains(t, plain, "Took 1.5s")
	// compaction collapsed
	assertContains(t, plain, "[compaction] Compacted from 25k tokens (ctrl+o to expand)")
	if strings.Contains(plain, "Detailed compaction summary note") {
		t.Errorf("expected compaction note hidden when collapsed")
	}

	// Verify strict width bound across every line.
	for i, l := range collapsed {
		if w := termui.VisibleWidth(l); w > 80 {
			t.Errorf("collapsed line %d exceeds width 80: got %d (%q)", i, w, termui.StripANSI(l))
		}
	}

	// 2. Toggle Ctrl+T (hide thinking) and Ctrl+O (expand tools/steps/compaction).
	expanded := tr.Render(80, false, true, theme)
	plainExp := stripJoin(expanded)
	assertContains(t, plainExp, "Thinking... (ctrl+t to show)")
	if strings.Contains(plainExp, "Inspecting session concurrency semantics...") {
		t.Errorf("expected thinking body hidden when showThinking=false")
	}
	assertContains(t, plainExp, "package sdk")
	assertContains(t, plainExp, "result line 12")
	assertContains(t, plainExp, "step out 1")
	assertContains(t, plainExp, "await sh('go test')")
	assertContains(t, plainExp, "Detailed compaction summary note")
	for i, l := range expanded {
		if w := termui.VisibleWidth(l); w > 80 {
			t.Errorf("expanded line %d exceeds width 80: got %d (%q)", i, w, termui.StripANSI(l))
		}
	}
}

func TestTranscriptHydrateAndTurnAbort(t *testing.T) {
	tr := NewTranscript()
	tr.Hydrate([]HistoryItem{
		{Role: "user", Text: "Initial question"},
		{Role: "assistant", Thinking: "Deep thought", Text: "Initial answer"},
		{Role: "tool", ToolName: "edit_file", ToolInput: "a.go", ToolError: "permission denied"},
		{Role: "compaction", Text: "Prior turns summarized"},
		{Role: "notice", Text: "Session restored"},
	})
	plain := stripJoin(tr.Render(70, true, false, termui.DetectTheme()))
	assertContains(t, plain, "Initial question")
	assertContains(t, plain, "Deep thought")
	assertContains(t, plain, "Initial answer")
	assertContains(t, plain, "permission denied")
	assertContains(t, plain, "[compaction]")
	assertContains(t, plain, "Session restored")

	// Abort turn while assistant streaming.
	tr.ApplyEvent(Event{Kind: EventTurnStart, TurnID: "t2"})
	tr.ApplyEvent(Event{Kind: EventTextDelta, TurnID: "t2", Text: "Partial response"})
	tr.ApplyEvent(Event{Kind: EventTurnEnd, TurnID: "t2", Outcome: "canceled"})
	plain = stripJoin(tr.Render(70, true, false, termui.DetectTheme()))
	assertContains(t, plain, "Partial response")
	assertContains(t, plain, "Operation aborted")
}

func TestTranscriptToolIntentHeader(t *testing.T) {
	tr := NewTranscript()
	tr.ApplyEvent(Event{Kind: EventToolStart, ToolCallID: "c1", ToolName: "edit_file", ToolIntent: "更新配置文件", ToolInput: `{"intent":"更新配置文件","path":"a.go"}`})
	plain := stripJoin(tr.Render(80, true, false, termui.DetectTheme()))
	assertContains(t, plain, "edit_file: 更新配置文件")
}

func TestFooterRenderingAndThresholds(t *testing.T) {
	theme := termui.DetectTheme()
	state := SessionState{
		SessionID:       "abcdef1234567890",
		WorkDir:         "/tmp/demo",
		GitBranch:       "feat/tui",
		Provider:        "magpie",
		Model:           "gpt-6.1",
		DisplayModel:    "gpt-6.1",
		ReasoningEffort: "high",
		ContextWindow:   100000,
		ReadOnly:        true,
		TotalUsage: Usage{
			InputTokens:     12400,
			OutputTokens:    3400,
			CacheReadTokens: 8100,
			PromptTokens:    92000, // 92% -> error threshold
		},
	}

	lines := renderFooter(state, 80, theme)
	if len(lines) != 2 {
		t.Fatalf("expected 2 footer lines, got %d", len(lines))
	}
	l1 := termui.StripANSI(lines[0])
	l2 := termui.StripANSI(lines[1])
	assertContains(t, l1, "/tmp/demo (feat/tui) #abcdef12 [RO]")
	assertContains(t, l2, "↑12k ↓3.4k R8.1k")
	assertContains(t, l2, "92.0%/100k")
	assertContains(t, l2, "(magpie) gpt-6.1 • high")
	if theme.Error != "" && !strings.Contains(lines[1], theme.Error) {
		t.Errorf("expected >90%% context usage to use Error color")
	}
	for i, l := range lines {
		if w := termui.VisibleWidth(l); w > 80 {
			t.Errorf("footer line %d exceeds width 80: %d", i, w)
		}
	}
}

func TestFooterModeAndSandboxBadges(t *testing.T) {
	theme := termui.Theme{
		Reset:   "<R>",
		Dim:     "<DIM>",
		Accent:  "<ACC>",
		Warning: "<WARN>",
		Error:   "<ERR>",
	}
	cases := []struct {
		name      string
		state     SessionState
		wantText  string
		wantStyle string
		noBadge   bool
	}{
		{
			name:      "legacy readonly without SafetyMode keeps [RO]",
			state:     SessionState{WorkDir: "/tmp/demo", ReadOnly: true},
			wantText:  "[RO]",
			wantStyle: "<WARN>[RO]<R>",
		},
		{
			name:      "readonly with runtime shows [RO · quickjs] in warning style",
			state:     SessionState{WorkDir: "/tmp/demo", ReadOnly: true, SafetyMode: "readonly", SandboxRuntime: "quickjs"},
			wantText:  "[RO · quickjs]",
			wantStyle: "<WARN>[RO · quickjs]<R>",
		},
		{
			name:      "auto with bun shows [auto · bun] in dim style",
			state:     SessionState{WorkDir: "/tmp/demo", SafetyMode: "auto", SandboxRuntime: "bun"},
			wantText:  "[auto · bun]",
			wantStyle: "<DIM>[auto · bun]<R>",
		},
		{
			name:      "request with bun shows [request · bun] in accent style",
			state:     SessionState{WorkDir: "/tmp/demo", SafetyMode: "request", SandboxRuntime: "bun"},
			wantText:  "[request · bun]",
			wantStyle: "<ACC>[request · bun]<R>",
		},
		{
			name:      "turbo with bun shows [turbo · bun] in error style",
			state:     SessionState{WorkDir: "/tmp/demo", SafetyMode: "turbo", SandboxRuntime: "bun"},
			wantText:  "[turbo · bun]",
			wantStyle: "<ERR>[turbo · bun]<R>",
		},
		{
			name:      "runtime only shows [quickjs] in dim style",
			state:     SessionState{WorkDir: "/tmp/demo", SandboxRuntime: "quickjs"},
			wantText:  "[quickjs]",
			wantStyle: "<DIM>[quickjs]<R>",
		},
		{
			name:    "empty mode and runtime without readonly omits badge",
			state:   SessionState{WorkDir: "/tmp/demo"},
			noBadge: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			line := formatFooterLine1(tc.state, 80, theme)
			plain := termui.StripANSI(line)
			if tc.noBadge {
				if strings.Contains(plain, "[") {
					t.Fatalf("expected no badge, got %q", plain)
				}
				return
			}
			if !strings.Contains(plain, tc.wantText) {
				t.Errorf("plain line %q missing badge %q", plain, tc.wantText)
			}
			if !strings.Contains(line, tc.wantStyle) {
				t.Errorf("styled line %q missing styled badge %q", line, tc.wantStyle)
			}
		})
	}
}

func TestTranscriptStripsUntrustedANSIAndControlEscapes(t *testing.T) {
	tr := NewTranscript()
	theme := termui.DetectTheme()

	// Feed untrusted ANSI SGR, cursor-up, screen-clear, OSC title, and BEL control codes.
	tr.ApplyEvent(Event{
		Kind:       EventToolStart,
		ToolCallID: "t-ansi",
		ToolName:   "bash",
		ToolInput:  "\x1b[31mrm\x1b[0m \x1b[2Jtest",
	})
	tr.ApplyEvent(Event{
		Kind:       EventToolEnd,
		ToolCallID: "t-ansi",
		ToolName:   "bash",
		ToolOutput: "\x1b[31mRED_ALERT\x1b[0m \x1b[2J\x1b[5A\x1b]0;hijack\x07safe-tail\x07",
		DurationMS: 120,
	})
	tr.ApplyEvent(Event{
		Kind:       EventStepStart,
		StepNumber: 1,
		StepIntent: "run \x1b[2Jcmd",
	})
	tr.ApplyEvent(Event{
		Kind:       EventStepChunk,
		StepNumber: 1,
		Stream:     "stdout",
		Text:       "\x1b[32mPASS\x1b[0m \x1b[5Astep-output-line-with-long-wrapping-tail",
	})
	tr.ApplyEvent(Event{
		Kind:         EventStepEnd,
		StepNumber:   1,
		StepExitCode: 0,
		DurationMS:   50,
	})
	tr.ApplyEvent(Event{
		Kind:   EventTextDelta,
		TurnID: "t1",
		Text:   "Answer \x1b[2J\x1b[5Aclean",
	})

	// Use narrow width (24) to ensure wrapping never splits an escape sequence.
	lines := tr.Render(24, true, true, theme)
	rawJoined := strings.Join(lines, "\n")
	for _, forbidden := range []string{"\x1b[2J", "\x1b[5A", "\x1b[31m", "\x1b[32m", "\x1b]0;", "\x07"} {
		if strings.Contains(rawJoined, forbidden) {
			t.Errorf("rendered transcript leaked forbidden escape %q in:\n%q", forbidden, rawJoined)
		}
	}
	plain := stripJoin(lines)
	assertContains(t, plain, "RED_ALERT")
	assertContains(t, plain, "safe-tail")
	assertContains(t, plain, "PASS")
	assertContains(t, plain, "Answer clean")
	for i, l := range lines {
		if w := termui.VisibleWidth(l); w > 24 {
			t.Errorf("line %d exceeds width 24: got %d (%q)", i, w, termui.StripANSI(l))
		}
	}

	// ApprovalPrompt also strips untrusted ANSI from capability and args.
	ap := NewApprovalPrompt(PendingApproval{
		Request: ApprovalRequest{
			Capability: "host.mcp.\x1b[2Jevil",
			Risk:       "high",
			ArgsJSON:   `{"msg":"\x1b[5A\x1b[31mboom\x1b[0m"}`,
		},
	})
	apLines := ap.Render(40, theme)
	apRaw := strings.Join(apLines, "\n")
	for _, forbidden := range []string{"\x1b[2J", "\x1b[5A", "\x1b[31m"} {
		if strings.Contains(apRaw, forbidden) {
			t.Errorf("approval card leaked forbidden escape %q", forbidden)
		}
	}
}

func stripJoin(lines []string) string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = termui.StripANSI(l)
	}
	return strings.Join(out, "\n")
}

func assertContains(t *testing.T, haystack, needle string) {
	t.Helper()
	if !strings.Contains(haystack, needle) {
		t.Errorf("expected output to contain %q, got:\n%s", needle, haystack)
	}
}
