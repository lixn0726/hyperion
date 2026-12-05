package tui

import (
	"context"
	"strings"
	"testing"
	"time"
)

func startTestTUI(t *testing.T, b *mockBackend, mt *mockTerminal) (done <-chan error, cancel context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(ctx, b, Options{
			Terminal: mt,
			Version:  "0.1-test",
		})
	}()
	mt.WaitForOutput(t, "hyperion 0.1-test", 2*time.Second)
	return errCh, cancel
}

func waitForSubmits(t *testing.T, b *mockBackend, want int, timeout time.Duration) []submittedCall {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		subs := b.Submits()
		if len(subs) >= want {
			return subs
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d submits; got %d: %+v", want, len(subs), subs)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitDone(t *testing.T, done <-chan error, timeout time.Duration) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for Run to exit")
		return nil
	}
}

func TestAppStreamingSubmitTogglesAndQuit(t *testing.T) {
	b := newMockBackend()
	b.diagnostics = []Diagnostic{
		{Level: "warning", Source: "mcp", Message: "github server slow"},
	}
	mt := newMockTerminal(90, 28)
	done, cancel := startTestTUI(t, b, mt)
	defer cancel()

	// Startup warning diagnostic rendered in header.
	mt.WaitForOutput(t, "[warn] mcp: github server slow", time.Second)

	// Type Chinese prompt and press Enter.
	mt.SendInput("你好 Hyperion\r")
	submits := waitForSubmits(t, b, 1, 2*time.Second)
	mt.WaitForOutput(t, "你好 Hyperion", 2*time.Second)
	if submits[0].Text != "你好 Hyperion" || submits[0].Mode != SubmitSteer {
		t.Fatalf("unexpected submits: %+v", submits)
	}

	// Stream thinking, text, tool, step, usage, turn end.
	b.Emit(Event{Kind: EventTurnStart, TurnID: "t1"})
	b.Emit(Event{Kind: EventThinkingDelta, TurnID: "t1", Text: "Analyzing prompt carefully"})
	b.Emit(Event{Kind: EventTextDelta, TurnID: "t1", Text: "Hello from Hyperion!"})
	b.Emit(Event{Kind: EventToolStart, TurnID: "t1", ToolCallID: "tc1", ToolName: "read", ToolInput: "main.go"})
	b.Emit(Event{Kind: EventToolEnd, TurnID: "t1", ToolCallID: "tc1", ToolName: "read", ToolOutput: "SECRET_READ_BODY", DurationMS: 200})
	b.Emit(Event{Kind: EventUsage, TotalUsage: &Usage{InputTokens: 1500, OutputTokens: 300, PromptTokens: 10000}})
	b.Emit(Event{Kind: EventTurnEnd, TurnID: "t1", Outcome: "completed"})

	mt.WaitForOutput(t, "Hello from Hyperion!", 2*time.Second)
	mt.WaitForOutput(t, "1.5k", 2*time.Second)

	// Ctrl+O expands read tool body.
	mt.SendInput("\x0f")
	mt.WaitForOutput(t, "SECRET_READ_BODY", 2*time.Second)

	// Ctrl+T hides thinking block.
	mt.SendInput("\x14")
	mt.WaitForOutput(t, "Thinking... (ctrl+t to show)", 2*time.Second)

	// /quit exits cleanly and restores terminal.
	mt.SendInput("/quit\r")
	if err := waitDone(t, done, 2*time.Second); err != nil {
		t.Fatalf("expected clean exit, got error: %v", err)
	}
	if mt.RestoreCount() == 0 {
		t.Errorf("expected terminal Restore() to be called on exit")
	}
}

func TestAppSteerFollowUpDequeueAndEscAbort(t *testing.T) {
	b := newMockBackend()
	mt := newMockTerminal(90, 28)
	done, cancel := startTestTUI(t, b, mt)
	defer cancel()

	// Start turn -> backend marks Busy=true.
	mt.SendInput("first task\r")
	mt.WaitForOutput(t, "first task", 2*time.Second)
	b.Emit(Event{Kind: EventTurnStart, TurnID: "t1"})

	// While busy: Enter queues Steering.
	mt.SendInput("steer msg\r")
	mt.WaitForOutput(t, "Steering: steer msg", 2*time.Second)

	// While busy: Option+Enter (\x1b\r) queues Follow-up.
	mt.SendInput("followup msg\x1b\r")
	mt.WaitForOutput(t, "Follow-up: followup msg", 2*time.Second)
	mt.WaitForOutput(t, "option+up to edit queued messages", 2*time.Second)

	submits := b.Submits()
	if len(submits) != 3 {
		t.Fatalf("expected 3 submits, got %d: %+v", len(submits), submits)
	}
	if submits[1].Mode != SubmitSteer || submits[2].Mode != SubmitFollowUp {
		t.Fatalf("unexpected submit modes: %+v", submits)
	}

	// Option+Up (\x1b[1;3A) dequeues steering + follow-up back into editor.
	mt.SendInput("\x1b[1;3A")
	deadlineDeq := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadlineDeq) {
		st := b.State()
		if len(st.PendingSteering) == 0 && len(st.PendingFollowUp) == 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if st := b.State(); len(st.PendingSteering) != 0 || len(st.PendingFollowUp) != 0 {
		t.Fatalf("expected Option+Up to clear queued steering/follow-up, got %+v / %+v", st.PendingSteering, st.PendingFollowUp)
	}

	// Clear restored editor, queue another steer, then press bare Esc to abort & restore queued msg.
	mt.SendInput("\x03") // Ctrl+C clear non-empty editor
	mt.SendInput("queued before abort\r")
	mt.WaitForOutput(t, "Steering: queued before abort", 2*time.Second)

	// Bare ESC (wait >15ms for input parser bare-ESC flush).
	mt.SendInput("\x1b")
	deadline := time.Now().Add(2 * time.Second)
	for b.AbortCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if b.AbortCount() == 0 {
		t.Fatalf("expected Esc while busy to call backend.Abort()")
	}
	b.Emit(Event{Kind: EventTurnEnd, TurnID: "t1", Outcome: "canceled"})
	mt.WaitForOutput(t, "Operation aborted", 2*time.Second)

	// Clean exit via Ctrl+D after clearing editor.
	mt.SendInput("\x03") // clears restored editor text
	mt.SendInput("\x04") // Ctrl+D exits when empty
	if err := waitDone(t, done, 2*time.Second); err != nil {
		t.Fatalf("expected nil exit error, got %v", err)
	}
}

func TestAppSelectorsModelResumeSkillsMCPAndShortcuts(t *testing.T) {
	b := newMockBackend()
	mt := newMockTerminal(100, 28)
	done, cancel := startTestTUI(t, b, mt)
	defer cancel()

	// Ctrl+L opens /model selector -> filter "claude" -> Enter selects claude-4.5.
	mt.SendInput("\x0c")
	mt.WaitForOutput(t, "Select Model", 2*time.Second)
	mt.SendInput("claude\r")
	mt.WaitForOutput(t, "Switched model to Claude 4.5", 2*time.Second)

	// Ctrl+P cycles to next model (gemini-3), Shift+Ctrl+P (\x1b[112;6u) cycles back to claude-4.5.
	mt.SendInput("\x10")
	mt.WaitForOutput(t, "Switched model to Gemini 3", 2*time.Second)
	mt.SendInput("\x1b[112;6u")
	mt.WaitForOutput(t, "Switched model to Claude 4.5", 2*time.Second)

	// Shift+Tab (\x1b[Z) cycles thinking level.
	mt.SendInput("\x1b[Z")
	mt.WaitForOutput(t, "Reasoning effort set to", 2*time.Second)

	// /resume opens session selector -> Down to second session -> Enter switches and hydrates history.
	mt.SendInput("/resume\r")
	mt.WaitForOutput(t, "Resume Session", 2*time.Second)
	mt.SendInput("\x1b[B\r")
	mt.WaitForOutput(t, "Old question", 2*time.Second)
	mt.WaitForOutput(t, "Old answer", 2*time.Second)

	// /skills opens selector -> Enter inserts "/skill code-review " -> add prompt and submit.
	mt.SendInput("/skills\r")
	mt.WaitForOutput(t, "Skills (select to insert /skill)", 2*time.Second)
	mt.SendInput("\r")
	mt.WaitForOutput(t, "/skill code-review ", 2*time.Second)
	mt.SendInput("check diff\r")
	mt.WaitForOutput(t, "/skill code-review check diff", 2*time.Second)

	// End turn so we can test /mcp and /quit.
	b.Emit(Event{Kind: EventTurnEnd, TurnID: "t1", Outcome: "completed"})
	submits := b.Submits()
	if len(submits) == 0 || submits[len(submits)-1].Text != "[skill:code-review] check diff" {
		t.Fatalf("expected built skill prompt submitted, got %+v", submits)
	}

	// /mcp opens server selector -> Enter shows tools notice.
	mt.SendInput("/mcp\r")
	mt.WaitForOutput(t, "MCP Servers", 2*time.Second)
	mt.SendInput("\r")
	mt.WaitForOutput(t, "list_prs, get_issue", 2*time.Second)

	mt.SendInput("/exit\r")
	if err := waitDone(t, done, 2*time.Second); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestAppApprovalPromptFlows(t *testing.T) {
	b := newMockBackend()
	mt := newMockTerminal(90, 28)
	done, cancel := startTestTUI(t, b, mt)
	defer cancel()

	// Send two approvals back-to-back to verify queueing and responses.
	resp1 := make(chan ApprovalDecision, 1)
	resp2 := make(chan ApprovalDecision, 1)
	b.approvalCh <- PendingApproval{
		Request: ApprovalRequest{
			Turn:       1,
			Step:       2,
			Capability: "host.mcp.github.create_issue",
			Risk:       "high",
			ArgsJSON:   `{"title":"Bug fix"}`,
		},
		Respond: func(d ApprovalDecision) { resp1 <- d },
	}
	b.approvalCh <- PendingApproval{
		Request: ApprovalRequest{
			Turn:       1,
			Step:       3,
			Capability: "host.mcp.github.merge_pr",
			Risk:       "high",
			ArgsJSON:   `{"pr":42}`,
		},
		Respond: func(d ApprovalDecision) { resp2 <- d },
	}

	mt.WaitForOutput(t, "Approval Required (turn 1 · step 2)", 2*time.Second)
	mt.WaitForOutput(t, "host.mcp.github.create_issue", 2*time.Second)

	// Press 'a' -> Allow for session on first request.
	mt.SendInput("a")
	select {
	case d := <-resp1:
		if !d.Allowed || !d.AllowSession {
			t.Fatalf("expected Allowed+AllowSession, got %+v", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for approval 1 response")
	}

	// Second queued approval should appear immediately; press 'n' to deny.
	mt.WaitForOutput(t, "host.mcp.github.merge_pr", 2*time.Second)
	mt.SendInput("n")
	select {
	case d := <-resp2:
		if d.Allowed {
			t.Fatalf("expected Allowed=false on 'n', got %+v", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for approval 2 response")
	}

	// Third approval pending when user exits via context cancel should auto-deny (no deadlock!).
	resp3 := make(chan ApprovalDecision, 1)
	b.approvalCh <- PendingApproval{
		Request: ApprovalRequest{Capability: "host.mcp.db.drop", Risk: "high"},
		Respond: func(d ApprovalDecision) { resp3 <- d },
	}
	mt.WaitForOutput(t, "host.mcp.db.drop", 2*time.Second)
	cancel()
	_ = waitDone(t, done, 2*time.Second)
	select {
	case d := <-resp3:
		if d.Allowed {
			t.Fatalf("expected auto-deny on exit, got %+v", d)
		}
	case <-time.After(time.Second):
		t.Fatalf("expected pending approval to be auto-denied on exit")
	}
}

func TestAppDoubleCtrlCAndCtrlD(t *testing.T) {
	b := newMockBackend()
	mt := newMockTerminal(80, 24)
	done, cancel := startTestTUI(t, b, mt)
	defer cancel()

	// Type text, press Ctrl+C once -> clears editor and shows dim hint, does NOT exit.
	mt.SendInput("some draft")
	mt.WaitForOutput(t, "some draft", time.Second)
	mt.SendInput("\x03")
	mt.WaitForOutput(t, "Press Ctrl+C again to exit", time.Second)

	// Press Ctrl+C a second time within 500ms -> exits cleanly.
	mt.SendInput("\x03")
	if err := waitDone(t, done, 2*time.Second); err != nil {
		t.Fatalf("expected clean exit on double Ctrl+C, got %v", err)
	}

	// Second session: Ctrl+D on non-empty deletes forward; on empty exits.
	b2 := newMockBackend()
	mt2 := newMockTerminal(80, 24)
	done2, cancel2 := startTestTUI(t, b2, mt2)
	defer cancel2()

	mt2.SendInput("XYZQ\x1b[D\x04") // "XYZQ", Left, Ctrl+D -> deletes 'Q', leaves "XYZ"
	mt2.SendInput("\r")
	subs := waitForSubmits(t, b2, 1, 2*time.Second)
	if subs[0].Text != "XYZ" {
		t.Fatalf("expected Ctrl+D on non-empty buffer to forward-delete 'Q', got submits %+v", subs)
	}
	// Now editor is empty -> Ctrl+D exits cleanly.
	mt2.SendInput("\x04")
	if err := waitDone(t, done2, 2*time.Second); err != nil {
		t.Fatalf("expected clean exit on Ctrl+D when empty, got %v", err)
	}
}

func TestAppCompactAndResize(t *testing.T) {
	b := newMockBackend()
	started := make(chan struct{})
	release := make(chan struct{})
	b.compactFn = func(ctx context.Context, instructions string) error {
		close(started)
		select {
		case <-release:
			b.Emit(Event{Kind: EventCompaction, CompactedTokens: 9000, CompactionNote: "Trimmed " + instructions})
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	mt := newMockTerminal(80, 24)
	done, cancel := startTestTUI(t, b, mt)
	defer cancel()

	mt.SendInput("/compact keep errors\r")
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for Compact to start")
	}
	mt.WaitForOutput(t, "Compacting... (esc to cancel)", 2*time.Second)

	// Trigger terminal resize while compacting.
	mt.SetSize(100, 30)
	close(release)
	mt.WaitForOutput(t, "[compaction] Compacted from 9.0k tokens", 2*time.Second)

	// Bracketed paste into editor + Ctrl+J newline + /clear + /quit.
	mt.SendInput("\x1b[200~hello\r\npasted\x1b[201~")
	mt.WaitForOutput(t, "pasted", 2*time.Second)
	mt.SendInput("\x03") // clear editor
	mt.SendInput("/clear\r")
	mt.SendInput("/quit\r")
	if err := waitDone(t, done, 2*time.Second); err != nil {
		t.Fatalf("expected clean exit, got %v", err)
	}
	if !strings.Contains(mt.StrippedOutput(), "hyperion 0.1-test") {
		t.Errorf("expected header in output")
	}
}

func TestAppStepEventsSessionChangeAndSlashCommands(t *testing.T) {
	b := newMockBackend()
	mt := newMockTerminal(90, 28)
	done, cancel := startTestTUI(t, b, mt)
	defer cancel()

	// /help prints commands and shortcuts.
	mt.SendInput("/help\r")
	mt.WaitForOutput(t, "Shift+Enter / Ctrl+J", 2*time.Second)

	// /model <query> direct switch on unique match.
	mt.SendInput("/model gemini\r")
	mt.WaitForOutput(t, "Switched model to Gemini 3", 2*time.Second)

	// /thinking <level> direct set, then /thinking selector + Enter.
	mt.SendInput("/thinking low\r")
	mt.WaitForOutput(t, "Reasoning effort set to low", 2*time.Second)
	mt.SendInput("/thinking\r")
	mt.WaitForOutput(t, "Reasoning Effort", 2*time.Second)
	mt.SendInput("j\r") // non-filterable selector supports j/k -> moves to "high"
	mt.WaitForOutput(t, "Reasoning effort set to high", 2*time.Second)

	// Stream sandbox step + host call + steering/follow-up dequeue into transcript.
	b.Emit(Event{Kind: EventTurnStart, TurnID: "t2"})
	b.Emit(Event{Kind: EventStepStart, TurnID: "t2", StepNumber: 1, StepIntent: "Check repo", StepCode: "await sh('git status')"})
	b.Emit(Event{Kind: EventStepChunk, TurnID: "t2", StepNumber: 1, Stream: "stdout", Text: "clean tree\n"})
	b.Emit(Event{Kind: EventHostCall, TurnID: "t2", StepNumber: 1, HostCapability: "host.mcp.github.list_prs", HostRisk: "read"})
	b.Emit(Event{Kind: EventStepEnd, TurnID: "t2", StepNumber: 1, StepExitCode: 0, DurationMS: 450})
	b.Emit(Event{Kind: EventSteering, Text: "Injected steer prompt"})
	b.Emit(Event{Kind: EventTurnEnd, TurnID: "t2", Outcome: "completed"})

	mt.WaitForOutput(t, "step #1: Check repo", 2*time.Second)
	mt.WaitForOutput(t, "host.mcp.github.list_prs", 2*time.Second)
	mt.WaitForOutput(t, "Injected steer prompt", 2*time.Second)

	// /new starts a fresh session cleanly.
	mt.SendInput("/new\r")
	mt.WaitForOutput(t, "Started new session.", 2*time.Second)

	// Backend-initiated EventSessionChange rehydrates transcript.
	b.mu.Lock()
	b.state.SessionID = "sess-ext99999"
	b.history = []HistoryItem{{Role: "user", Text: "Hydrated after EventSessionChange"}}
	b.mu.Unlock()
	b.Emit(Event{Kind: EventSessionChange})
	mt.WaitForOutput(t, "Hydrated after EventSessionChange", 2*time.Second)

	// Approval prompt via 'y' and narrow terminal resize check.
	respY := make(chan ApprovalDecision, 1)
	b.approvalCh <- PendingApproval{
		Request: ApprovalRequest{Capability: "edit_file", Risk: "medium", ArgsJSON: `{"path":"a.go"}`},
		Respond: func(d ApprovalDecision) { respY <- d },
	}
	mt.WaitForOutput(t, "edit_file", 2*time.Second)
	mt.SetSize(24, 12) // narrow terminal should not panic
	mt.SendInput("y")
	select {
	case d := <-respY:
		if !d.Allowed || d.AllowSession {
			t.Fatalf("expected Allow once on 'y', got %+v", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for 'y' approval")
	}

	mt.SendInput("/quit\r")
	if err := waitDone(t, done, 2*time.Second); err != nil {
		t.Fatalf("expected clean exit, got %v", err)
	}
}

func TestAppNewAndResumeAvoidDoubleClearAndPreserveNotice(t *testing.T) {
	b := newMockBackend()
	b.emitSessionChange = true
	mt := newMockTerminal(90, 28)
	done, cancel := startTestTUI(t, b, mt)
	defer cancel()

	const clearSeq = "\x1b[2J\x1b[H\x1b[3J"
	beforeNewClears := strings.Count(mt.Output(), clearSeq)

	// /new triggers synchronous EventSessionChange from backend; notice must survive and clear must run once.
	mt.SendInput("/new\r")
	mt.WaitForOutput(t, "Started new session.", 2*time.Second)

	// Send a follow-up UI event (/help) to ensure queued EventSessionChange has already been drained and rendered.
	mt.SendInput("/help\r")
	mt.WaitForOutput(t, "Shortcuts:", 2*time.Second)

	afterNewClears := strings.Count(mt.Output(), clearSeq)
	if diff := afterNewClears - beforeNewClears; diff != 1 {
		t.Errorf("expected exactly 1 clear on /new (no double clear from EventSessionChange), got %d", diff)
	}
	// Verify "Started new session." was NOT wiped before /help rendered.
	out := mt.Output()
	lastClear := strings.LastIndex(out, clearSeq)
	if lastClear < 0 || !strings.Contains(out[lastClear:], "Started new session.") {
		t.Errorf("expected 'Started new session.' to survive EventSessionChange after clear")
	}

	// /resume also triggers synchronous EventSessionChange and should clear only once.
	beforeResumeClears := strings.Count(mt.Output(), clearSeq)
	mt.SendInput("/resume\r")
	mt.WaitForOutput(t, "Resume Session", 2*time.Second)
	mt.SendInput("\x1b[B\r")
	mt.WaitForOutput(t, "Old answer", 2*time.Second)

	// Flush event loop with a benign Ctrl+T toggle to make sure any queued EventSessionChange was drained.
	mt.SendInput("\x14")
	mt.WaitForOutput(t, "Thinking... (ctrl+t to show)", 2*time.Second)

	afterResumeClears := strings.Count(mt.Output(), clearSeq)
	if diff := afterResumeClears - beforeResumeClears; diff != 1 {
		t.Errorf("expected exactly 1 clear on /resume (no double clear from EventSessionChange), got %d", diff)
	}

	mt.SendInput("/quit\r")
	if err := waitDone(t, done, 2*time.Second); err != nil {
		t.Fatalf("expected clean exit, got %v", err)
	}
}

func TestAppModeAndSandboxCommands(t *testing.T) {
	t.Run("supported backend switches mode and sandbox via selector and direct args", func(t *testing.T) {
		b := newModeSwitchMockBackend()
		mt := newMockTerminal(100, 28)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := make(chan error, 1)
		go func() {
			done <- Run(ctx, b, Options{Terminal: mt, Version: "0.1-test"})
		}()
		mt.WaitForOutput(t, "[auto · bun]", 2*time.Second)

		// /mode opens 4-tier selector popup; current is Auto (index 2), j moves to Turbo (index 3).
		mt.SendInput("/mode\r")
		mt.WaitForOutput(t, "Safety Mode", 2*time.Second)
		mt.WaitForOutput(t, "Read-Only", 2*time.Second)
		mt.WaitForOutput(t, "Unrestricted local execution", 2*time.Second)
		mt.SendInput("j\r")
		mt.WaitForOutput(t, "Safety mode set to turbo", 2*time.Second)
		mt.WaitForOutput(t, "[turbo · bun]", 2*time.Second)

		// /mode readonly switches directly and shows [RO · bun] in footer.
		mt.SendInput("/mode readonly\r")
		mt.WaitForOutput(t, "Safety mode set to readonly", 2*time.Second)
		mt.WaitForOutput(t, "[RO · bun]", 2*time.Second)

		// /mode invalid surfaces an error notice.
		mt.SendInput("/mode bogus\r")
		mt.WaitForOutput(t, "Failed to set safety mode", 2*time.Second)

		// /sandbox opens selector popup; current is Bun (index 0), j selects QuickJS.
		mt.SendInput("/sandbox\r")
		mt.WaitForOutput(t, "Sandbox Runtime", 2*time.Second)
		mt.WaitForOutput(t, "QuickJS", 2*time.Second)
		mt.SendInput("j\r")
		mt.WaitForOutput(t, "Sandbox runtime set to quickjs", 2*time.Second)
		mt.WaitForOutput(t, "[RO · quickjs]", 2*time.Second)

		// /sandbox bun switches directly back.
		mt.SendInput("/sandbox bun\r")
		mt.WaitForOutput(t, "Sandbox runtime set to bun", 2*time.Second)

		mt.SendInput("/quit\r")
		if err := waitDone(t, done, 2*time.Second); err != nil {
			t.Fatalf("expected clean exit, got %v", err)
		}
	})

	t.Run("backend without ModeSwitchBackend shows warning notice", func(t *testing.T) {
		b := newMockBackend()
		mt := newMockTerminal(90, 28)
		done, cancel := startTestTUI(t, b, mt)
		defer cancel()

		mt.SendInput("/mode\r")
		mt.WaitForOutput(t, "Safety mode switching is not supported", 2*time.Second)

		mt.SendInput("/sandbox\r")
		mt.WaitForOutput(t, "Sandbox runtime switching is not supported", 2*time.Second)

		mt.SendInput("/quit\r")
		if err := waitDone(t, done, 2*time.Second); err != nil {
			t.Fatalf("expected clean exit, got %v", err)
		}
	})
}
