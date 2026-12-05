package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"hyperion"
	"hyperion/model"
)

func seedTracedSession(t *testing.T, traceRoot, sessionID, workDir, modelName string, readOnly bool, includeToolPair bool, updatedAt time.Time) {
	t.Helper()
	fsMode := hyperion.FilesystemWorkspaceRW
	if readOnly {
		fsMode = hyperion.FilesystemWorkspaceRO
	}
	spec := hyperion.SandboxSpec{
		Name:        "local-bun",
		Language:    "typescript",
		RuntimeInfo: "bun test",
		Network:     "full",
		Filesystem:  fsMode,
	}
	tw, err := hyperion.NewTraceWriter(traceRoot, sessionID, hyperion.SessionMeta{
		SessionID: sessionID,
		Provider:  APIAnthropic,
		Model:     modelName,
		WorkDir:   workDir,
		Sandbox:   spec,
	})
	if err != nil {
		t.Fatalf("NewTraceWriter(%s): %v", sessionID, err)
	}
	if err := tw.SavePromptSnapshot(hyperion.PromptSnapshot{
		SessionID:    sessionID,
		Provider:     APIAnthropic,
		Model:        modelName,
		WorkDir:      workDir,
		Sandbox:      spec,
		SystemPrompt: "SYSTEM",
	}); err != nil {
		t.Fatalf("SavePromptSnapshot: %v", err)
	}
	if err := tw.RecordUserMessage(1, "turn 1 prompt", "turn 1 prompt"); err != nil {
		t.Fatalf("RecordUserMessage t1: %v", err)
	}
	if includeToolPair {
		if err := tw.RecordAssistantMessage(1, model.Message{
			Role: model.RoleAssistant,
			Blocks: []model.Block{{
				Kind:  model.BlockToolCall,
				ID:    "tc1",
				Name:  "run_code",
				Input: json.RawMessage(`{"intent":"step 1","code":"console.log(1)"}`),
			}},
		}); err != nil {
			t.Fatalf("RecordAssistantMessage tc1: %v", err)
		}
		_, outPath, relScript, err := tw.PrepareStepScript(1, 1, "step 1", "console.log(1)")
		if err != nil {
			t.Fatalf("PrepareStepScript: %v", err)
		}
		if err := tw.RecordStepResult(1, 1, "step 1", relScript, outPath, hyperion.ExecResult{
			Stdout:   "1\n",
			ExitCode: 0,
		}); err != nil {
			t.Fatalf("RecordStepResult: %v", err)
		}
		if err := tw.RecordToolResults(1, []model.Block{{
			Kind:      model.BlockToolResult,
			ToolUseID: "tc1",
			Text:      "1\n",
		}}); err != nil {
			t.Fatalf("RecordToolResults: %v", err)
		}
	}
	if err := tw.RecordAssistantMessage(1, model.Message{
		Role:   model.RoleAssistant,
		Blocks: []model.Block{{Kind: model.BlockText, Text: "turn 1 reply"}},
	}); err != nil {
		t.Fatalf("RecordAssistantMessage t1: %v", err)
	}
	if err := tw.RecordTurnSummary(1, 1, model.Usage{InputTokens: 10, OutputTokens: 5}, "end_turn", "completed", ""); err != nil {
		t.Fatalf("RecordTurnSummary t1: %v", err)
	}

	if err := tw.RecordUserMessage(2, "turn 2 prompt", "turn 2 prompt"); err != nil {
		t.Fatalf("RecordUserMessage t2: %v", err)
	}
	if err := tw.RecordAssistantMessage(2, model.Message{
		Role:   model.RoleAssistant,
		Blocks: []model.Block{{Kind: model.BlockText, Text: "turn 2 reply"}},
	}); err != nil {
		t.Fatalf("RecordAssistantMessage t2: %v", err)
	}
	if err := tw.RecordTurnSummary(2, 0, model.Usage{InputTokens: 12, OutputTokens: 6}, "end_turn", "completed", ""); err != nil {
		t.Fatalf("RecordTurnSummary t2: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("TraceWriter.Close: %v", err)
	}

	if !updatedAt.IsZero() {
		tracePath := filepath.Join(traceRoot, sessionID, "trace.jsonl")
		summaryPath := filepath.Join(traceRoot, sessionID, "summary.json")
		_ = os.Remove(summaryPath)
		if err := os.Chtimes(tracePath, updatedAt, updatedAt); err != nil {
			t.Fatalf("Chtimes: %v", err)
		}
	}
}

type recordingSandbox struct {
	spec      hyperion.SandboxSpec
	lastReq   hyperion.ExecRequest
	execCount int
	closed    bool
	closeFn   func()
}

func (s *recordingSandbox) Spec() hyperion.SandboxSpec {
	if s.spec.Name == "" {
		return hyperion.SandboxSpec{Name: "stub", Language: "typescript", Network: "none", Filesystem: hyperion.FilesystemWorkspaceRW}
	}
	return s.spec
}

func (s *recordingSandbox) Exec(_ context.Context, req hyperion.ExecRequest, _ func(hyperion.StreamChunk)) (hyperion.ExecResult, error) {
	s.lastReq = req
	s.execCount++
	return hyperion.ExecResult{Stdout: "ok\n", ExitCode: 0, ScriptPath: req.ScriptPath}, nil
}

func (s *recordingSandbox) Close(context.Context) error {
	s.closed = true
	if s.closeFn != nil {
		s.closeFn()
	}
	return nil
}

func TestSessionManagerTargetsListFindOpen(t *testing.T) {
	baseTrace := t.TempDir()
	wsA := t.TempDir()
	wsB := t.TempDir()
	sm := NewSessionManager(baseTrace)

	if sm.BaseTraceDir() != baseTrace {
		t.Fatalf("BaseTraceDir = %q, want %q", sm.BaseTraceDir(), baseTrace)
	}
	if got := DefaultTraceDir("/home/u"); got != filepath.Join("/home/u", ".hyperion", "traces") {
		t.Fatalf("DefaultTraceDir = %q", got)
	}
	if DefaultWorkDir() == "" {
		t.Fatal("DefaultWorkDir returned empty string")
	}

	inMem := sm.InMemory(wsA)
	if inMem.Mode != SessionModeInMemory || inMem.TraceRoot != "" {
		t.Fatalf("unexpected InMemory target: %+v", inMem)
	}

	createdBucketed := sm.Create(wsA, "")
	if createdBucketed.Mode != SessionModeCreate || createdBucketed.TraceRoot != hyperion.WorkspaceTraceDir(baseTrace, wsA) {
		t.Fatalf("unexpected bucketed Create target: %+v", createdBucketed)
	}

	explicitDir := t.TempDir()
	createdExplicit := sm.Create(wsA, explicitDir)
	if createdExplicit.TraceRoot != explicitDir {
		t.Fatalf("unexpected explicit Create target: %+v", createdExplicit)
	}

	t1 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	bucketA := hyperion.WorkspaceTraceDir(baseTrace, wsA)
	bucketB := hyperion.WorkspaceTraceDir(baseTrace, wsB)

	seedTracedSession(t, bucketA, "alpha-111", wsA, "claude-sonnet-4-5", false, false, t1)
	seedTracedSession(t, bucketA, "alpha-222", wsA, "claude-sonnet-4-5", false, true, t2)
	seedTracedSession(t, bucketB, "beta-999", wsB, "gpt-6.2-sol", true, false, t3)

	// Workspace-scoped List vs includeAll.
	listA, err := sm.List(wsA, false)
	if err != nil || len(listA) != 2 {
		t.Fatalf("List(wsA) = %d, err=%v", len(listA), err)
	}
	listAll, err := sm.List(wsA, true)
	if err != nil || len(listAll) != 3 {
		t.Fatalf("List(all) = %d, err=%v", len(listAll), err)
	}

	// ContinueRecent scoped to wsA -> alpha-222; allWorkspaces -> beta-999.
	recentA, err := sm.ContinueRecent(wsA, false)
	if err != nil || recentA.SessionID != "alpha-222" || recentA.ResumeMeta == nil {
		t.Fatalf("ContinueRecent(wsA) failed: target=%+v err=%v", recentA, err)
	}
	recentAll, err := sm.ContinueRecent(wsA, true)
	if err != nil || recentAll.SessionID != "beta-999" {
		t.Fatalf("ContinueRecent(all) failed: target=%+v err=%v", recentAll, err)
	}

	// Open unique prefix.
	opened, err := sm.Open(wsA, "alpha-1", false)
	if err != nil || opened.SessionID != "alpha-111" {
		t.Fatalf("Open(alpha-1) failed: target=%+v err=%v", opened, err)
	}

	// Ambiguous prefix -> ErrSessionAmbiguous.
	if _, err := sm.Find(wsA, "alpha-", false); !errors.Is(err, ErrSessionAmbiguous) {
		t.Fatalf("expected ErrSessionAmbiguous, got %v", err)
	}

	// Missing session -> ErrSessionNotFound.
	if _, err := sm.Find(wsA, "does-not-exist", false); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("expected ErrSessionNotFound, got %v", err)
	}

	// ReadHistory and Inspect.
	hist, err := sm.ReadHistory(wsA, "alpha-222", false)
	if err != nil || hist.Turns != 2 {
		t.Fatalf("ReadHistory failed: hist=%+v err=%v", hist, err)
	}
	insp, err := sm.Inspect(wsA, "alpha-222", false)
	if err != nil || insp.Meta.SessionID != "alpha-222" {
		t.Fatalf("Inspect failed: insp=%+v err=%v", insp, err)
	}
}

func TestSessionManagerForkBoundaries(t *testing.T) {
	baseTrace := t.TempDir()
	ws := t.TempDir()
	bucket := hyperion.WorkspaceTraceDir(baseTrace, ws)
	seedTracedSession(t, bucket, "parent-sess", ws, "claude-sonnet-4-5", false, true, time.Now())

	sm := NewSessionManager(baseTrace)

	// 1. BeforeTurn == 1 produces a valid 0-turn fork preserving metadata & parent link.
	zeroFork, err := sm.Fork(ws, "parent-sess", ForkOptions{
		NewSessionID: "fork-zero",
		BeforeTurn:   1,
	})
	if err != nil {
		t.Fatalf("Fork(BeforeTurn=1) failed: %v", err)
	}
	if zeroFork.SessionID != "fork-zero" || zeroFork.ResumeMeta == nil ||
		zeroFork.ResumeMeta.ParentSessionID != "parent-sess" ||
		zeroFork.ResumeMeta.ForkedFromTurn != 0 || zeroFork.ResumeMeta.ForkedFromSeq != 0 {
		t.Fatalf("unexpected zero-turn fork metadata: %+v", zeroFork.ResumeMeta)
	}

	// 2. UpToTurn == 1 keeps only turn 1.
	t1Fork, err := sm.Fork(ws, "parent-sess", ForkOptions{
		NewSessionID: "fork-t1",
		UpToTurn:     1,
	})
	if err != nil {
		t.Fatalf("Fork(UpToTurn=1) failed: %v", err)
	}
	loadedT1, err := hyperion.LoadTrace(t1Fork.TraceRoot, t1Fork.SessionID)
	if err != nil || loadedT1.Turns != 1 || loadedT1.Meta.ParentSessionID != "parent-sess" {
		t.Fatalf("unexpected UpToTurn=1 fork: loaded=%+v err=%v", loadedT1, err)
	}

	// 3. UpToSeq splitting assistant tool_call (seq 2) from tool_result (seq 3) rejects with ErrInvalidForkBoundary.
	if _, err := sm.Fork(ws, "parent-sess", ForkOptions{
		NewSessionID: "fork-split",
		UpToSeq:      2,
	}); !errors.Is(err, hyperion.ErrInvalidForkBoundary) {
		t.Fatalf("expected ErrInvalidForkBoundary for mid-tool-pair cut, got %v", err)
	}

	// 4. Mutually exclusive cuts rejected.
	if _, err := sm.Fork(ws, "parent-sess", ForkOptions{
		BeforeTurn: 2,
		UpToTurn:   1,
	}); err == nil {
		t.Fatal("expected error for mutually exclusive BeforeTurn + UpToTurn")
	}
}

func TestSessionManagerPlanReplayReplayAndParseReplayTarget(t *testing.T) {
	baseTrace := t.TempDir()
	ws := t.TempDir()
	cloneDir := t.TempDir()
	bucket := hyperion.WorkspaceTraceDir(baseTrace, ws)
	seedTracedSession(t, bucket, "sess-ro", ws, "claude-sonnet-4-5", true, true, time.Now())

	sm := NewSessionManager(baseTrace)

	// Workspace-ro auto-inherits ReadOnly when ReadOnlyExplicit is false.
	planInherit, err := sm.PlanReplay(ws, "sess-ro", ReplayPlanOptions{})
	if err != nil || !planInherit.ReadOnly || planInherit.WorkDir != ws {
		t.Fatalf("expected inherited ReadOnly=true, got plan=%+v err=%v", planInherit, err)
	}

	// Explicit ReadOnly=false + WorkDirOverride overrides both. Making the replay sandbox
	// writable also requires the AllowWrites opt-in, since replay write protection is
	// gated on the replay sandbox alone.
	planOverride, err := sm.PlanReplay(ws, "sess-ro", ReplayPlanOptions{
		WorkDirOverride:  cloneDir,
		ReadOnly:         false,
		ReadOnlyExplicit: true,
		AllowWrites:      true,
	})
	if err != nil || planOverride.ReadOnly || planOverride.WorkDir != cloneDir || planOverride.ReplayOpts.WorkDir != cloneDir {
		t.Fatalf("expected overridden ReadOnly=false WorkDir=%q, got plan=%+v err=%v", cloneDir, planOverride, err)
	}

	// Replay executes step 1 in recordingSandbox with WorkDirOverride.
	sb := &recordingSandbox{}
	results, err := sm.Replay(context.Background(), sb, planOverride, 1)
	if err != nil || len(results) != 1 || sb.execCount != 1 || sb.lastReq.WorkDir != cloneDir {
		t.Fatalf("Replay failed: results=%+v execCount=%d workDir=%q err=%v", results, sb.execCount, sb.lastReq.WorkDir, err)
	}

	// ParseReplayTarget matrix.
	q, step, err := ParseReplayTarget("latest", nil)
	if err != nil || q != "latest" || step != 0 {
		t.Fatalf("ParseReplayTarget(latest) = (%q, %d, %v)", q, step, err)
	}
	q, step, err = ParseReplayTarget("sess-123:8", nil)
	if err != nil || q != "sess-123" || step != 8 {
		t.Fatalf("ParseReplayTarget(sess-123:8) = (%q, %d, %v)", q, step, err)
	}
	q, step, err = ParseReplayTarget("sess-123", []string{"4"})
	if err != nil || q != "sess-123" || step != 4 {
		t.Fatalf("ParseReplayTarget(sess-123, [4]) = (%q, %d, %v)", q, step, err)
	}
	for _, tc := range []struct {
		raw   string
		extra []string
	}{
		{"", nil},
		{"sess:0", nil},
		{"sess:abc", nil},
		{"sess:1", []string{"2"}},
		{"sess", []string{"1", "2"}},
		{"sess", []string{"-1"}},
	} {
		if _, _, err := ParseReplayTarget(tc.raw, tc.extra); err == nil {
			t.Fatalf("expected ParseReplayTarget(%q, %v) to fail", tc.raw, tc.extra)
		}
	}
}
