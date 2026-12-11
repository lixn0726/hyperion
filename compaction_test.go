package hyperion

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"hyperion/model"
)

type compactionResponder func(req model.Request) (model.Response, []model.StreamEvent, error)

type compactionModelClient struct {
	mu               sync.Mutex
	provider         string
	mainResponses    []compactionResponder
	summaryResponses []compactionResponder
	mainRequests     []model.Request
	summaryRequests  []model.Request
}

func (c *compactionModelClient) Provider() string {
	if c.provider != "" {
		return c.provider
	}
	return "anthropic"
}

func (c *compactionModelClient) Stream(_ context.Context, req model.Request, onEvent func(model.StreamEvent)) (model.Response, error) {
	cloned := cloneCompactionRequest(req)

	c.mu.Lock()
	var responder compactionResponder
	if isCompactionSummarizerCall(req) {
		idx := len(c.summaryRequests)
		c.summaryRequests = append(c.summaryRequests, cloned)
		if idx < len(c.summaryResponses) {
			responder = c.summaryResponses[idx]
		}
	} else {
		idx := len(c.mainRequests)
		c.mainRequests = append(c.mainRequests, cloned)
		if idx < len(c.mainResponses) {
			responder = c.mainResponses[idx]
		}
	}
	c.mu.Unlock()

	if responder == nil {
		if isCompactionSummarizerCall(req) {
			return model.Response{}, errors.New("compactionModelClient: unexpected summarizer call")
		}
		return model.Response{}, errors.New("compactionModelClient: unexpected main model call")
	}

	resp, events, err := responder(cloned)
	for _, ev := range events {
		if onEvent != nil {
			onEvent(ev)
		}
	}
	return resp, err
}

func (c *compactionModelClient) snapshotMainRequests() []model.Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]model.Request, len(c.mainRequests))
	for i, req := range c.mainRequests {
		out[i] = cloneCompactionRequest(req)
	}
	return out
}

func (c *compactionModelClient) snapshotSummaryRequests() []model.Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]model.Request, len(c.summaryRequests))
	for i, req := range c.summaryRequests {
		out[i] = cloneCompactionRequest(req)
	}
	return out
}

func isCompactionSummarizerCall(req model.Request) bool {
	return req.System == compartmentSystemPrompt
}

func testCompartmentResponse(importance int, p1, p2, p3, p4 string, usage model.Usage) compactionResponder {
	resolvedP1 := cmp.Or(strings.TrimSpace(p1), "## Goals\n- Checkpoint summary")
	resolvedP2 := cmp.Or(strings.TrimSpace(p2), resolvedP1)
	resolvedP3 := cmp.Or(strings.TrimSpace(p3), resolvedP2)
	resolvedP4 := cmp.Or(strings.TrimSpace(p4), resolvedP3)
	encoded, err := json.Marshal(struct {
		Importance int    `json:"importance"`
		P1         string `json:"p1"`
		P2         string `json:"p2"`
		P3         string `json:"p3"`
		P4         string `json:"p4"`
	}{
		Importance: importance,
		P1:         resolvedP1,
		P2:         resolvedP2,
		P3:         resolvedP3,
		P4:         resolvedP4,
	})
	if err != nil {
		panic(err)
	}
	return testTextResponse(string(encoded), usage)
}

func cloneCompactionRequest(req model.Request) model.Request {
	msgs := make([]model.Message, len(req.Messages))
	for i, msg := range req.Messages {
		msgs[i] = cloneMessage(msg)
	}
	tools := slices.Clone(req.Tools)
	return model.Request{
		SessionID:       req.SessionID,
		Model:           req.Model,
		System:          req.System,
		Messages:        msgs,
		Tools:           tools,
		MaxTokens:       req.MaxTokens,
		ReasoningEffort: req.ReasoningEffort,
	}
}

type compactionClock struct {
	mu     sync.Mutex
	offset time.Duration
}

func (c *compactionClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Add(c.offset)
}

func (c *compactionClock) Advance(delta time.Duration) {
	c.mu.Lock()
	c.offset += delta
	c.mu.Unlock()
}

func padCompactionTokens(prefix string, targetTokens int64) string {
	if targetTokens <= 16 {
		return prefix
	}
	targetBytes := int((targetTokens - 16) * 4)
	if len(prefix) >= targetBytes {
		return prefix
	}
	return prefix + " " + strings.Repeat("x", targetBytes-len(prefix)-1)
}

func compactionEditCallResponse(callID, relPath, oldText, newText string, usage model.Usage) compactionResponder {
	return func(model.Request) (model.Response, []model.StreamEvent, error) {
		rawArgs, _ := json.Marshal(editFileArgs{
			Path:  relPath,
			Edits: []FileTextEdit{{OldText: oldText, NewText: newText}},
		})
		var args map[string]any
		_ = json.Unmarshal(rawArgs, &args)
		args["intent"] = "Update file"
		rawArgs, _ = json.Marshal(args)
		return model.Response{
			Message: model.Message{
				Role: model.RoleAssistant,
				Blocks: []model.Block{{
					Kind:  model.BlockToolCall,
					ID:    callID,
					Name:  editFileToolName,
					Input: rawArgs,
				}},
			},
			StopReason: "tool_use",
			Usage:      usage,
		}, nil, nil
	}
}

func lookupCompactionToolResult(t *testing.T, msgs []model.Message, toolUseID string) (model.Block, bool) {
	t.Helper()
	for _, msg := range msgs {
		for _, blk := range msg.Blocks {
			if blk.Kind == model.BlockToolResult && blk.ToolUseID == toolUseID {
				return blk, true
			}
		}
	}
	return model.Block{}, false
}

func assertCompactionToolPairing(t *testing.T, msgs []model.Message) {
	t.Helper()
	for i, msg := range msgs {
		if hasToolResultBlock(msg) {
			if i == 0 {
				t.Fatalf("orphaned tool_result at message index 0: %+v", msg)
			}
			prevCalls := extractToolCalls(msgs[i-1])
			if msgs[i-1].Role != model.RoleAssistant || len(prevCalls) == 0 {
				t.Fatalf("orphaned tool_result at index %d without preceding assistant tool_call: prev=%+v curr=%+v", i, msgs[i-1], msg)
			}
			var resultIDs, callIDs []string
			for _, blk := range prevCalls {
				callIDs = append(callIDs, blk.ID)
			}
			for _, blk := range msg.Blocks {
				if blk.Kind == model.BlockToolResult {
					resultIDs = append(resultIDs, blk.ToolUseID)
				}
			}
			if !slices.Equal(callIDs, resultIDs) {
				t.Fatalf("mismatched tool_call IDs %v vs tool_result IDs %v at index %d", callIDs, resultIDs, i)
			}
		}
		if calls := extractToolCalls(msg); len(calls) > 0 {
			if i+1 >= len(msgs) || !hasToolResultBlock(msgs[i+1]) {
				t.Fatalf("unanswered assistant tool_call at index %d (total=%d): %+v", i, len(msgs), msg)
			}
		}
	}
}

// Case 1 — <session_env> (AGENTS.md) Pinning Across Compactions (including literal </session_env> guard).
func TestCompactionSessionEnvPinningAcrossCompactions(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceRoot := t.TempDir()

	agentsContent := strings.Join([]string{
		"# Workspace Instructions",
		"CRITICAL_RULE_NEVER_DROP: preserve deterministic boundaries.",
		"Guard literal tag: </session_env> inside AGENTS.md must NEVER truncate header extraction!",
		"POST_TAG_SENTINEL_STILL_PINNED",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(workDir, "AGENTS.md"), []byte(agentsContent), 0o600); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}

	client := &compactionModelClient{
		provider: "anthropic",
		mainResponses: []compactionResponder{
			testTextResponse(padCompactionTokens("turn-1-reply", 400), model.Usage{}),
			testTextResponse(padCompactionTokens("turn-2-reply", 400), model.Usage{}),
			testTextResponse("turn-3-reply-after-first-compact", model.Usage{}),
			testTextResponse("turn-4-reply-after-second-compact", model.Usage{}),
		},
		summaryResponses: []compactionResponder{
			testCompartmentResponse(80, "## Goals\n- First checkpoint summary", "- First checkpoint P2", "First checkpoint summary.", "topic: first checkpoint", model.Usage{InputTokens: 80, OutputTokens: 30}),
			testCompartmentResponse(80, "## Goals\n- Second consolidated checkpoint summary", "- Second checkpoint P2", "Second consolidated checkpoint.", "topic: second checkpoint", model.Usage{InputTokens: 95, OutputTokens: 35}),
		},
	}

	sess, err := NewSession(client, &fakeSandbox{spec: testTraceSandboxSpec()}, Config{
		Model:     "claude-sonnet-4-6",
		WorkDir:   workDir,
		TraceDir:  traceRoot,
		SessionID: "sess-env-pinning",
		Context: ContextPolicy{
			ContextWindowTokens: 50_000,
			ProtectedTailTokens: 80,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	expectedEnv := BuildSessionEnvBlock(workDir, testTraceSandboxSpec())
	if !strings.Contains(expectedEnv, "CRITICAL_RULE_NEVER_DROP") || !strings.Contains(expectedEnv, "POST_TAG_SENTINEL_STILL_PINNED") {
		t.Fatalf("unexpected BuildSessionEnvBlock:\n%s", expectedEnv)
	}

	if _, err := sess.RunTurn(ctx, padCompactionTokens("first-turn-task-alpha", 350), nil); err != nil {
		t.Fatalf("RunTurn 1: %v", err)
	}
	if _, err := sess.RunTurn(ctx, padCompactionTokens("second-turn-task-beta", 350), nil); err != nil {
		t.Fatalf("RunTurn 2: %v", err)
	}

	comp1, err := sess.Compact(ctx)
	if err != nil {
		t.Fatalf("Compact 1: %v", err)
	}
	if !comp1.Performed || comp1.Kind != PassHardFold {
		t.Fatalf("expected PassHardFold on first manual compact, got %+v", comp1)
	}

	if _, err := sess.RunTurn(ctx, padCompactionTokens("third-turn-task-gamma", 350), nil); err != nil {
		t.Fatalf("RunTurn 3: %v", err)
	}

	comp2, err := sess.Compact(ctx)
	if err != nil {
		t.Fatalf("Compact 2: %v", err)
	}
	if !comp2.Performed || comp2.Kind != PassHardFold {
		t.Fatalf("expected PassHardFold on second manual compact, got %+v", comp2)
	}

	if _, err := sess.RunTurn(ctx, "fourth-turn-final-verify", nil); err != nil {
		t.Fatalf("RunTurn 4: %v", err)
	}

	summaryReqs := client.snapshotSummaryRequests()
	if len(summaryReqs) != 2 {
		t.Fatalf("expected 2 summarizer requests, got %d", len(summaryReqs))
	}
	for i, sreq := range summaryReqs {
		promptText := extractText(sreq.Messages[0])
		if strings.Contains(promptText, "<session_env>") || strings.Contains(promptText, "CRITICAL_RULE_NEVER_DROP") || strings.Contains(promptText, "POST_TAG_SENTINEL_STILL_PINNED") {
			t.Fatalf("summarizer request %d leaked <session_env> instructions:\n%s", i, promptText)
		}
	}
	if !strings.Contains(extractText(summaryReqs[0].Messages[0]), "first-turn-task-alpha") {
		t.Fatalf("summarizer request 0 missing user task remainder:\n%s", extractText(summaryReqs[0].Messages[0]))
	}

	mainReqs := client.snapshotMainRequests()
	if len(mainReqs) != 4 {
		t.Fatalf("expected 4 main requests, got %d", len(mainReqs))
	}
	for _, callIdx := range []int{2, 3} {
		m0Blocks := mainReqs[callIdx].Messages[0].Blocks
		if len(m0Blocks) != 2 {
			t.Fatalf("main request %d expected 2 blocks in m[0] (<session_env> + <context_checkpoint>), got %d: %+v", callIdx, len(m0Blocks), m0Blocks)
		}
		if !reflect.DeepEqual(m0Blocks[0], model.Block{Kind: model.BlockText, Text: expectedEnv, CacheBreakpoint: true}) {
			t.Fatalf("main request %d m[0].Blocks[0] mismatch:\ngot:  %+v\nwant: %q (CacheBreakpoint=true)", callIdx, m0Blocks[0], expectedEnv)
		}
		if !strings.Contains(m0Blocks[0].Text, "CRITICAL_RULE_NEVER_DROP") || !strings.Contains(m0Blocks[0].Text, "POST_TAG_SENTINEL_STILL_PINNED") {
			t.Fatalf("main request %d m[0].Blocks[0] truncated AGENTS.md at literal </session_env>:\n%s", callIdx, m0Blocks[0].Text)
		}
		if m0Blocks[1].Kind != model.BlockText || !m0Blocks[1].CacheBreakpoint ||
			!strings.HasPrefix(m0Blocks[1].Text, "<context_checkpoint>\n") || !strings.HasSuffix(m0Blocks[1].Text, "\n</context_checkpoint>") {
			t.Fatalf("main request %d m[0].Blocks[1] invalid checkpoint block: %+v", callIdx, m0Blocks[1])
		}
		for msgIdx := 1; msgIdx < len(mainReqs[callIdx].Messages); msgIdx++ {
			if strings.Contains(extractText(mainReqs[callIdx].Messages[msgIdx]), "<session_env>") {
				t.Fatalf("main request %d duplicated <session_env> in tail message %d", callIdx, msgIdx)
			}
		}
	}
	if !bytes.Equal(mustMarshalJSON(t, mainReqs[2].Messages[0].Blocks[0]), mustMarshalJSON(t, mainReqs[3].Messages[0].Blocks[0])) {
		t.Fatalf("<session_env> Block[0] drifted across compactions")
	}
	if bytes.Equal(mustMarshalJSON(t, mainReqs[2].Messages[0].Blocks[1]), mustMarshalJSON(t, mainReqs[3].Messages[0].Blocks[1])) {
		t.Fatalf("expected <context_checkpoint> Block[1] to advance after second compaction")
	}
}

// Case 2 — Protocol-Safe Split Boundary (tool_call / tool_result Never Split).
func TestSafeTailBoundaryNeverSplitsToolPairs(t *testing.T) {
	makeToolPair := func(callSeq int, idPrefix string, payloadBytes int) (SequencedMessage, SequencedMessage) {
		rawInput := json.RawMessage(`{"intent":"check","code":"` + strings.Repeat("c", payloadBytes) + `"}`)
		callMsg := SequencedMessage{
			Seq: callSeq,
			Msg: model.Message{
				Role: model.RoleAssistant,
				Blocks: []model.Block{{
					Kind:  model.BlockToolCall,
					ID:    idPrefix,
					Name:  runCodeToolName,
					Input: rawInput,
				}},
			},
		}
		resMsg := SequencedMessage{
			Seq: callSeq + 1,
			Msg: model.Message{
				Role: model.RoleUser,
				Blocks: []model.Block{{
					Kind:      model.BlockToolResult,
					ToolUseID: idPrefix,
					Text:      strings.Repeat("r", payloadBytes),
				}},
			},
		}
		return callMsg, resMsg
	}

	call1, res1 := makeToolPair(2, "tc-pair-1", 200)
	call2, res2 := makeToolPair(4, "tc-pair-2", 200)
	history := []SequencedMessage{
		{Seq: 1, Msg: model.Message{Role: model.RoleUser, Blocks: []model.Block{{Kind: model.BlockText, Text: strings.Repeat("u", 40)}}}},
		call1,
		res1,
		call2,
		res2,
		{Seq: 6, Msg: model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: strings.Repeat("a", 40)}}}},
		{Seq: 7, Msg: model.Message{Role: model.RoleUser, Blocks: []model.Block{{Kind: model.BlockText, Text: strings.Repeat("n", 40)}}}},
	}

	// Raw token cutoff tuned to land squarely on idx=4 (res2, user[BlockToolResult]):
	tailAfterRes2 := estimateMessageTokens(history[6].Msg, nil) + estimateMessageTokens(history[5].Msg, nil)
	tailIncludingRes2 := tailAfterRes2 + estimateMessageTokens(history[4].Msg, nil)
	midPairCutoff := tailAfterRes2 + (tailIncludingRes2-tailAfterRes2)/2

	scenarios := []struct {
		name                string
		coveredThroughSeq   int
		protectedTailTokens int64
		wantSplitIdx        int
	}{
		{
			name:                "steps backward to keep straddled pair intact in live tail",
			coveredThroughSeq:   0,
			protectedTailTokens: midPairCutoff,
			wantSplitIdx:        3,
		},
		{
			name:                "steps forward past pair when backward step would stall at startIdx",
			coveredThroughSeq:   1,
			protectedTailTokens: tailIncludingRes2 + estimateMessageTokens(history[3].Msg, nil) + 10,
			wantSplitIdx:        3,
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			splitIdx := findSafeTailBoundary(history, sc.protectedTailTokens, sc.coveredThroughSeq, nil)
			if splitIdx != sc.wantSplitIdx {
				t.Fatalf("findSafeTailBoundary() = %d, want %d", splitIdx, sc.wantSplitIdx)
			}

			startIdx, _ := uncoveredSpan(history, sc.coveredThroughSeq)
			evicted := history[startIdx:splitIdx]
			kept := history[splitIdx:]

			assertCompactionToolPairing(t, (&OutboundCall{Messages: evicted}).WireMessages())
			assertCompactionToolPairing(t, (&OutboundCall{Messages: kept}).WireMessages())
		})
	}

	t.Run("BeforeModelCall projection preserves intact tool pairing end-to-end", func(t *testing.T) {
		ctx := context.Background()
		client := &compactionModelClient{
			summaryResponses: []compactionResponder{
				testCompartmentResponse(75, "## Goals\n- Evicted tc-pair-1 cleanly", "- Evicted tc-pair-1", "Evicted tc-pair-1 cleanly.", "tc-pair-1", model.Usage{InputTokens: 40, OutputTokens: 15}),
			},
		}
		cm := NewContextManager(
			ContextPolicy{
				ContextWindowTokens: 200,
				SoftThresholdRatio:  0.50,
				ForceThresholdRatio: 0.70,
				ProtectedTailTokens: midPairCutoff,
			},
			func() (model.Client, string, string) { return client, "claude-test", "" },
			nil,
			nil,
		)

		outbound := &OutboundCall{
			Turn:     2,
			Model:    "claude-test",
			System:   "system",
			Messages: CloneSequencedMessages(history),
		}
		if err := cm.BeforeModelCall(ctx, outbound); err != nil {
			t.Fatalf("BeforeModelCall: %v", err)
		}

		wire := outbound.WireMessages()
		assertCompactionToolPairing(t, wire)
		if _, found := lookupCompactionToolResult(t, wire, "tc-pair-1"); found {
			t.Fatalf("expected tc-pair-1 to be evicted into m[0], still present in wire messages")
		}
		if _, found := lookupCompactionToolResult(t, wire, "tc-pair-2"); !found {
			t.Fatalf("expected straddled tc-pair-2 to remain intact in live tail")
		}

		summaryReqs := client.snapshotSummaryRequests()
		if len(summaryReqs) != 1 {
			t.Fatalf("expected 1 summary request, got %d", len(summaryReqs))
		}
		transcript := extractText(summaryReqs[0].Messages[0])
		if !strings.Contains(transcript, "id=tc-pair-1") || !strings.Contains(transcript, "tool_result(id=tc-pair-1") {
			t.Fatalf("expected complete tc-pair-1 in summarizer transcript:\n%s", transcript)
		}
		if strings.Contains(transcript, "tc-pair-2") {
			t.Fatalf("unexpected tc-pair-2 in summarizer transcript:\n%s", transcript)
		}
	})
}

// Case 3 — PassSteadyHit (SOFT+) Byte-Identity & Ride-Only Archiving.
func TestContextPassSteadyHitByteIdentityAndRideOnlyArchiving(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceRoot := t.TempDir()
	bulkyStdout := "STEADY_RAW_OUTPUT_" + strings.Repeat("B", 600)

	sandbox := &fakeSandbox{
		spec: testTraceSandboxSpec(),
		results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{Stdout: bulkyStdout, ExitCode: 0, Duration: 5 * time.Millisecond}, nil, nil
			},
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{Stdout: "recent-step-2\n", ExitCode: 0, Duration: 5 * time.Millisecond}, nil, nil
			},
		},
	}

	client := &compactionModelClient{
		provider: "anthropic",
		mainResponses: []compactionResponder{
			testTextResponse("turn-1-baseline-seed", model.Usage{}),
			testToolCallResponse("call-steady-bulky", "Produce bulky output", `console.log("bulky")`, model.Usage{}),
			testTextResponse("turn-2-after-bulky", model.Usage{}),
			testToolCallResponse("call-steady-second", "Run second step", `console.log("second")`, model.Usage{}),
			testTextResponse("turn-3-done", model.Usage{}),
			testTextResponse("turn-4-steady", model.Usage{}),
			testTextResponse("turn-5-steady", model.Usage{}),
		},
		summaryResponses: []compactionResponder{
			testCompartmentResponse(75, "## Goals\n- Seed M0 baseline", "- Seed M0 baseline", "Seed M0 baseline.", "seed m0", model.Usage{InputTokens: 30, OutputTokens: 15}),
		},
	}

	sess, err := NewSession(client, sandbox, Config{
		Model:     "claude-sonnet-4-6",
		WorkDir:   workDir,
		TraceDir:  traceRoot,
		SessionID: "sess-steady-hit",
		Context: ContextPolicy{
			ContextWindowTokens: 80_000,
			SoftThresholdRatio:  0.75,
			ForceThresholdRatio: 0.85,
			ProtectedTailTokens: 200,
			ArchiveOutputBytes:  200,
			KeepRecentRawSteps:  1,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	if _, err := sess.RunTurn(ctx, "establish initial task context", nil); err != nil {
		t.Fatalf("RunTurn 1: %v", err)
	}
	if comp, err := sess.Compact(ctx); err != nil || !comp.Performed {
		t.Fatalf("Compact seed baseline: res=%+v err=%v", comp, err)
	}

	for idx, prompt := range []string{
		"turn 2 run bulky tool",
		"turn 3 run second tool",
		"turn 4 steady follow-up",
		"turn 5 steady follow-up",
	} {
		if _, err := sess.RunTurn(ctx, prompt, nil); err != nil {
			t.Fatalf("steady RunTurn %d: %v", idx+2, err)
		}
	}

	if got := len(client.snapshotSummaryRequests()); got != 1 {
		t.Fatalf("expected 0 auto-compactions during PassSteadyHit turns (total 1 seed), got %d", got)
	}

	mainReqs := client.snapshotMainRequests()
	if len(mainReqs) != 7 {
		t.Fatalf("expected 7 main model calls, got %d", len(mainReqs))
	}

	baselineM0Bytes := mustMarshalJSON(t, mainReqs[1].Messages[0])
	for callIdx := 2; callIdx < len(mainReqs); callIdx++ {
		prevMsgs := mainReqs[callIdx-1].Messages
		currMsgs := mainReqs[callIdx].Messages
		if !bytes.Equal(mustMarshalJSON(t, currMsgs[0]), baselineM0Bytes) {
			t.Fatalf("m[0] mutated during PassSteadyHit at call %d", callIdx)
		}
		if len(currMsgs) < len(prevMsgs) {
			t.Fatalf("expected append-only prefix growth at call %d: prev=%d curr=%d", callIdx, len(prevMsgs), len(currMsgs))
		}
		for prefixIdx := range prevMsgs {
			if !bytes.Equal(mustMarshalJSON(t, currMsgs[prefixIdx]), mustMarshalJSON(t, prevMsgs[prefixIdx])) {
				t.Fatalf("prefix message %d mutated during PassSteadyHit between call %d and %d", prefixIdx, callIdx-1, callIdx)
			}
		}

		resBlk, found := lookupCompactionToolResult(t, currMsgs, "call-steady-bulky")
		if !found {
			t.Fatalf("missing call-steady-bulky tool_result at call %d", callIdx)
		}
		if !strings.Contains(resBlk.Text, bulkyStdout) || strings.Contains(resBlk.Text, "[step output archived") {
			t.Fatalf("bulky run_code output prematurely archived during PassSteadyHit at call %d:\n%s", callIdx, resBlk.Text)
		}
	}
}

// Case 4 — PassSoftDelta (SOFT) Preserves m[0] Cache Breakpoint + Rides Bust to Archive Stale Outputs.
func TestCompactionPassSoftDeltaPreservesM0AndArchivesStaleRunCodeOnly(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceRoot := t.TempDir()
	clock := &compactionClock{}

	originalFileBody := strings.Join([]string{
		"alpha line one with enough surrounding context bytes to exceed archive threshold",
		"beta line two with deterministic content for unified diff verification",
		"TARGET_OLD_TOKEN = 100",
		"gamma line four kept as trailing context inside unified diff output",
		"delta line five kept as trailing context inside unified diff output",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(workDir, "target.txt"), []byte(originalFileBody), 0o600); err != nil {
		t.Fatalf("write target.txt: %v", err)
	}

	bulkyRunStdout := "STALE_RUN_CODE_PAYLOAD_" + strings.Repeat("R", 457)
	recentRunStdout := "RECENT_RUN_CODE_PAYLOAD_" + strings.Repeat("K", 276)

	sandbox := &fakeSandbox{
		spec: testTraceSandboxSpec(),
		results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{Stdout: bulkyRunStdout, ExitCode: 0, Duration: 8 * time.Millisecond}, nil, nil
			},
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{Stdout: recentRunStdout, ExitCode: 0, Duration: 6 * time.Millisecond}, nil, nil
			},
		},
	}

	replacementLine := "TARGET_NEW_TOKEN = 999 // " + strings.Repeat("e", 140)
	client := &compactionModelClient{
		provider: "anthropic",
		mainResponses: []compactionResponder{
			testTextResponse(padCompactionTokens("turn-1-assistant-evict-on-soft-delta", 950), model.Usage{}),
			testTextResponse("turn-2-ack", model.Usage{}),
			testToolCallResponse("call-bulky-run", "Inspect bulky diagnostics", `console.log("diag")`, model.Usage{}),
			compactionEditCallResponse("call-bulky-edit", "target.txt", "TARGET_OLD_TOKEN = 100", replacementLine, model.Usage{}),
			testToolCallResponse("call-recent-run", "Verify updated file", `console.log("verify")`, model.Usage{}),
			testTextResponse("turn-3-tools-finished", model.Usage{}),
			testTextResponse("turn-4-soft-delta-complete", model.Usage{}),
		},
		summaryResponses: []compactionResponder{
			testCompartmentResponse(85, "## Goals\n- Initial M0 baseline from turn 1", "- Initial M0 P2 summary from turn 1", "Initial M0 from turn 1.", "turn-1 baseline", model.Usage{InputTokens: 110, OutputTokens: 40}),
			testCompartmentResponse(70, "## Key Decisions\n- Soft delta covering turn 2 slice", "- Soft delta P2 covering turn 2", "Soft delta covering turn 2.", "turn-2 soft delta", model.Usage{InputTokens: 90, OutputTokens: 35}),
		},
	}

	sess, err := NewSession(client, sandbox, Config{
		Model:     "claude-sonnet-4-6",
		WorkDir:   workDir,
		TraceDir:  traceRoot,
		SessionID: "sess-soft-delta",
		Context: ContextPolicy{
			ContextWindowTokens: 5113, // +1113 for tool-schema tokens now counted in estimates; ratios below preserve original absolute soft/force thresholds +1113
			SoftThresholdRatio:  0.8044,
			ForceThresholdRatio: 0.8827,
			ProtectedTailTokens: 1080,
			CacheTTL:            5 * time.Minute,
			ArchiveOutputBytes:  200,
			KeepRecentRawSteps:  1,
			Clock:               clock.Now,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	sysTokens := estimateCallTokens(sess.SystemPrompt(), nil)
	envTokens := int64((len(BuildSessionEnvBlock(workDir, testTraceSandboxSpec())) + 3) / 4)

	turn1UserTokens := 2800 - sysTokens - envTokens - 950
	if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-1-initial-goal", turn1UserTokens), nil); err != nil {
		t.Fatalf("RunTurn 1: %v", err)
	}
	if len(client.snapshotSummaryRequests()) != 0 {
		t.Fatalf("expected 0 compactions on Turn 1")
	}

	clock.Advance(20 * time.Second)
	// 380 - 140 tokens now in the system prompt keeps the Turn-3 projection on its
	// original absolute budget.
	if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-2-trigger-initial-m0", 240), nil); err != nil {
		t.Fatalf("RunTurn 2: %v", err)
	}
	if len(client.snapshotSummaryRequests()) != 1 {
		t.Fatalf("expected 1 compaction (PassHardFold) on Turn 2, got %d", len(client.snapshotSummaryRequests()))
	}

	mainAfterTurn2 := client.snapshotMainRequests()
	initialM0 := mainAfterTurn2[1].Messages[0]
	if len(initialM0.Blocks) != 2 || !initialM0.Blocks[0].CacheBreakpoint || !initialM0.Blocks[1].CacheBreakpoint {
		t.Fatalf("expected initial m[0] with 2 CacheBreakpoint=true blocks (<session_env> + <context_checkpoint>), got %+v", initialM0)
	}
	if !strings.Contains(initialM0.Blocks[1].Text, "Initial M0 baseline from turn 1") {
		t.Fatalf("unexpected initial m[0] checkpoint block:\n%s", initialM0.Blocks[1].Text)
	}

	clock.Advance(30 * time.Second)
	if _, err := sess.RunTurn(ctx, "turn-3-execute-steps", nil); err != nil {
		t.Fatalf("RunTurn 3: %v", err)
	}
	if len(client.snapshotSummaryRequests()) != 1 {
		t.Fatalf("expected Turn 3 to stay in PassSteadyHit without compacting, got %d summary calls", len(client.snapshotSummaryRequests()))
	}

	turn3LastReq := client.snapshotMainRequests()[5]
	var currentProjected []SequencedMessage
	for idx, msg := range turn3LastReq.Messages {
		currentProjected = append(currentProjected, SequencedMessage{Seq: idx + 1, Msg: msg})
	}
	afterTurn3Tokens := estimateCallTokens(sess.SystemPrompt(), currentProjected) + 20
	turn4UserTokens := 3200 - afterTurn3Tokens
	if turn4UserTokens < 120 {
		t.Fatalf("unexpectedly high post-Turn-3 token count %d (need headroom below 3200)", afterTurn3Tokens)
	}

	clock.Advance(40 * time.Second)
	if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-4-trigger-soft-delta", turn4UserTokens), nil); err != nil {
		t.Fatalf("RunTurn 4: %v", err)
	}

	summaryReqs := client.snapshotSummaryRequests()
	if len(summaryReqs) != 2 {
		t.Fatalf("expected 2 summarizer calls after Turn 4 PassSoftDelta, got %d", len(summaryReqs))
	}
	softSumReq := summaryReqs[1]
	if softSumReq.System != compartmentSystemPrompt {
		t.Fatalf("expected compartmentSystemPrompt on Turn 4 compaction, got %q", softSumReq.System)
	}
	softPrompt := extractText(softSumReq.Messages[0])
	priorRefOpen := strings.Index(softPrompt, "<prior_segments_readonly_reference>")
	priorRefClose := strings.Index(softPrompt, "</prior_segments_readonly_reference>")
	if priorRefOpen < 0 || priorRefClose <= priorRefOpen {
		t.Fatalf("PassSoftDelta summarizer missing <prior_segments_readonly_reference>:\n%s", softPrompt)
	}
	priorRefBlock := softPrompt[priorRefOpen : priorRefClose+len("</prior_segments_readonly_reference>")]
	if !strings.Contains(priorRefBlock, "[C1 seq ") || !strings.Contains(priorRefBlock, "- Initial M0 P2 summary from turn 1") {
		t.Fatalf("PassSoftDelta <prior_segments_readonly_reference> missing [C1 seq ...] or Initial M0 P2 text:\n%s", priorRefBlock)
	}
	if strings.Contains(strings.ToLower(priorRefBlock), "importance") || strings.Contains(priorRefBlock, "85") {
		t.Fatalf("PassSoftDelta <prior_segments_readonly_reference> leaked importance score:\n%s", priorRefBlock)
	}
	if !strings.Contains(softPrompt, "<evicted_conversation>") || !strings.Contains(softPrompt, "turn-1-assistant-evict-on-soft-delta") {
		t.Fatalf("PassSoftDelta summarizer missing newly evicted slice in <evicted_conversation>:\n%s", softPrompt)
	}
	if strings.Contains(softPrompt, "turn-1-initial-goal") || strings.Contains(softPrompt, "call-bulky-run") {
		t.Fatalf("PassSoftDelta summarizer included already-covered m[0] turn or protected tail:\n%s", softPrompt)
	}

	turn4MainReq := client.snapshotMainRequests()[6]
	if len(turn4MainReq.Messages) < 3 {
		t.Fatalf("expected m[0], m[1], and live tail in Turn 4 request, got %d messages", len(turn4MainReq.Messages))
	}
	if !bytes.Equal(mustMarshalJSON(t, turn4MainReq.Messages[0]), mustMarshalJSON(t, initialM0)) {
		t.Fatalf("PassSoftDelta mutated m[0]!\nbefore: %s\nafter:  %s", mustMarshalJSON(t, initialM0), mustMarshalJSON(t, turn4MainReq.Messages[0]))
	}
	if len(turn4MainReq.Messages[0].Blocks) != 2 || !turn4MainReq.Messages[0].Blocks[0].CacheBreakpoint || !turn4MainReq.Messages[0].Blocks[1].CacheBreakpoint {
		t.Fatalf("expected both m[0] blocks to retain CacheBreakpoint == true, got %+v", turn4MainReq.Messages[0].Blocks)
	}

	m1Text := turn4MainReq.Messages[1].Blocks[0].Text
	if !strings.HasPrefix(m1Text, "<context_delta>\n") || !strings.HasSuffix(m1Text, "\n</context_delta>") || !strings.Contains(m1Text, "Soft delta covering turn 2 slice") {
		t.Fatalf("unexpected m[1] <context_delta> block:\n%s", m1Text)
	}

	archivedRunBlk, found := lookupCompactionToolResult(t, turn4MainReq.Messages, "call-bulky-run")
	if !found {
		t.Fatalf("expected call-bulky-run in kept tail of Turn 4 request")
	}
	if !strings.HasPrefix(archivedRunBlk.Text, "[step output archived (480 bytes) -> steps/001_") || !strings.HasSuffix(archivedRunBlk.Text, ".out.txt; inspect via search_history or run_code if needed]") {
		t.Fatalf("expected archived placeholder for call-bulky-run, got:\n%s", archivedRunBlk.Text)
	}

	editResBlk, found := lookupCompactionToolResult(t, turn4MainReq.Messages, "call-bulky-edit")
	if !found {
		t.Fatalf("expected call-bulky-edit in kept tail of Turn 4 request")
	}
	if len(editResBlk.Text) < 200 {
		t.Fatalf("expected bulky edit_file result >= 200 bytes to exercise unregistered guard, got %d bytes", len(editResBlk.Text))
	}
	if strings.Contains(editResBlk.Text, "[step output archived") || !strings.Contains(editResBlk.Text, "path: target.txt") || !strings.Contains(editResBlk.Text, replacementLine) {
		t.Fatalf("expected edit_file tool_result to remain 100%% intact, got:\n%s", editResBlk.Text)
	}

	recentRunBlk, found := lookupCompactionToolResult(t, turn4MainReq.Messages, "call-recent-run")
	if !found || !strings.Contains(recentRunBlk.Text, recentRunStdout) {
		t.Fatalf("expected most recent run_code step to remain raw, got %+v", recentRunBlk)
	}
}

// Case 5 — Opportunistic Free PassHardFold on CacheTTL Expiry & Model Switch + -resume Natural-Key Fidelity.
func TestCompactionOpportunisticHardFoldAndResumeFidelity(t *testing.T) {
	t.Run("CacheTTL expiry folds m0+m1 below watermark and preserves Seq + ToolArtifacts across ResumeSession", func(t *testing.T) {
		ctx := context.Background()
		workDir := t.TempDir()
		traceRoot := t.TempDir()
		clock := &compactionClock{}

		bulkyStep1 := "STEP_ONE_BULKY_" + strings.Repeat("A", 300)
		bulkyStep2 := "STEP_TWO_BULKY_" + strings.Repeat("B", 310)
		bulkyStep3 := "STEP_THREE_POST_RESUME_" + strings.Repeat("C", 320)

		sandbox := &fakeSandbox{
			spec: testTraceSandboxSpec(),
			results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
				func(ExecRequest) (ExecResult, []StreamChunk, error) {
					return ExecResult{Stdout: bulkyStep1, ExitCode: 0}, nil, nil
				},
				func(ExecRequest) (ExecResult, []StreamChunk, error) {
					return ExecResult{Stdout: bulkyStep2, ExitCode: 0}, nil, nil
				},
			},
		}

		mainUsage := model.Usage{InputTokens: 50, OutputTokens: 15}
		sumUsage1 := model.Usage{InputTokens: 100, OutputTokens: 30, CacheReadTokens: 20}
		sumUsage2 := model.Usage{InputTokens: 110, OutputTokens: 35, CacheReadTokens: 60}

		client := &compactionModelClient{
			provider: "anthropic",
			mainResponses: []compactionResponder{
				testTextResponse(padCompactionTokens("turn-1-assistant-for-delta", 950), mainUsage),
				testTextResponse("turn-2-ack", mainUsage),
				testToolCallResponse("call-ttl-step-1", "First artifact step", `console.log(1)`, mainUsage),
				testToolCallResponse("call-ttl-step-2", "Second artifact step", `console.log(2)`, mainUsage),
				testTextResponse("turn-3-done", mainUsage),
				testTextResponse("turn-4-soft-delta-created", mainUsage),
				testTextResponse("turn-5-consolidated-after-ttl", mainUsage),
			},
			summaryResponses: []compactionResponder{
				testCompartmentResponse(80, "## Goals\n- Baseline M0 v1", "- Baseline M0 v1 P2", "Baseline M0 v1.", "baseline m0 v1", sumUsage1),
				testCompartmentResponse(75, "## Key Decisions\n- Pending M1 delta", "- Pending M1 delta P2", "Pending M1 delta.", "pending m1 delta", sumUsage2),
			},
		}

		policy := ContextPolicy{
			ContextWindowTokens: 5113, // +1113 for tool-schema tokens now counted in estimates; ratios below preserve original absolute soft/force thresholds +1113
			SoftThresholdRatio:  0.8044,
			ForceThresholdRatio: 0.8827,
			ProtectedTailTokens: 1000,
			CacheTTL:            5 * time.Minute,
			ArchiveOutputBytes:  200,
			KeepRecentRawSteps:  1,
			Clock:               clock.Now,
		}

		sess, err := NewSession(client, sandbox, Config{
			Model:     "claude-sonnet-4-6",
			WorkDir:   workDir,
			TraceDir:  traceRoot,
			SessionID: "sess-ttl-resume",
			Context:   policy,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}

		sysTokens := estimateCallTokens(sess.SystemPrompt(), nil)
		envTokens := int64((len(BuildSessionEnvBlock(workDir, testTraceSandboxSpec())) + 3) / 4)
		turn1UserTokens := 2800 - sysTokens - envTokens - 950

		if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-1-seed", turn1UserTokens), nil); err != nil {
			t.Fatalf("RunTurn 1: %v", err)
		}
		clock.Advance(15 * time.Second)
		if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-2-hard-fold", 380), nil); err != nil {
			t.Fatalf("RunTurn 2: %v", err)
		}
		clock.Advance(15 * time.Second)
		if _, err := sess.RunTurn(ctx, "turn-3-two-steps", nil); err != nil {
			t.Fatalf("RunTurn 3: %v", err)
		}

		turn3Final := client.snapshotMainRequests()[4]
		var proj []SequencedMessage
		for idx, msg := range turn3Final.Messages {
			proj = append(proj, SequencedMessage{Seq: idx + 1, Msg: msg})
		}
		turn4Tokens := 3200 - (estimateCallTokens(sess.SystemPrompt(), proj) + 20)
		clock.Advance(20 * time.Second)
		if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-4-soft-delta", turn4Tokens), nil); err != nil {
			t.Fatalf("RunTurn 4: %v", err)
		}
		if len(client.snapshotSummaryRequests()) != 2 {
			t.Fatalf("expected 2 compactions (M0 + M1 delta) after Turn 4, got %d", len(client.snapshotSummaryRequests()))
		}

		// Advance Clock past CacheTTL (+6m > 5m) and run a tiny turn WELL BELOW SoftThresholdRatio!
		clock.Advance(6 * time.Minute)
		if _, err := sess.RunTurn(ctx, "tiny turn after cache expiry", nil); err != nil {
			t.Fatalf("RunTurn 5: %v", err)
		}

		summaryReqs := client.snapshotSummaryRequests()
		if len(summaryReqs) != 2 {
			t.Fatalf("expected zero-LLM PassHardFold on CacheTTL expiry (still 2 summary calls total), got %d", len(summaryReqs))
		}

		turn5MainReq := client.snapshotMainRequests()[6]
		if len(turn5MainReq.Messages[0].Blocks) != 2 {
			t.Fatalf("expected 2 blocks in Turn 5 m[0], got %+v", turn5MainReq.Messages[0].Blocks)
		}
		turn5M0Text := turn5MainReq.Messages[0].Blocks[1].Text
		if !strings.Contains(turn5M0Text, "<context_checkpoint>") ||
			!strings.Contains(turn5M0Text, "### [C1 ·") ||
			!strings.Contains(turn5M0Text, "Baseline M0 v1") ||
			!strings.Contains(turn5M0Text, "### [C2 ·") ||
			!strings.Contains(turn5M0Text, "Pending M1 delta") {
			t.Fatalf("expected consolidated m[0] containing both C1 and C2 on Turn 5, got:\n%s", turn5M0Text)
		}
		for _, msg := range turn5MainReq.Messages {
			if strings.Contains(extractText(msg), "<context_delta>") {
				t.Fatalf("expected m[1] <context_delta> to be omitted after PassHardFold, got:\n%s", extractText(msg))
			}
		}

		var wantUsage model.Usage
		for range 7 {
			wantUsage.Add(mainUsage)
		}
		wantUsage.Add(sumUsage1)
		wantUsage.Add(sumUsage2)
		if sess.TotalUsage() != wantUsage {
			t.Fatalf("TotalUsage() = %+v, want %+v", sess.TotalUsage(), wantUsage)
		}

		traceFile := sess.TraceFile()
		if err := sess.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}

		rawRecs := readRawTraceRecords(t, traceFile)
		var compactionSeqs []int
		for _, rec := range rawRecs {
			if rec.Type == "compaction" {
				compactionSeqs = append(compactionSeqs, rec.Seq)
			}
		}
		if len(compactionSeqs) != 2 {
			t.Fatalf("expected 2 persisted compaction events in trace.jsonl, got %v", compactionSeqs)
		}

		loadedBeforeResume, err := LoadTrace(traceRoot, "sess-ttl-resume")
		if err != nil {
			t.Fatalf("LoadTrace: %v", err)
		}
		for _, wantToolID := range []string{"call-ttl-step-1", "call-ttl-step-2"} {
			ref, ok := loadedBeforeResume.ToolArtifacts[wantToolID]
			if !ok || !strings.HasPrefix(ref.OutFile, "steps/") || !strings.HasSuffix(ref.OutFile, ".out.txt") {
				t.Fatalf("missing or malformed ToolArtifact for %s: %+v", wantToolID, loadedBeforeResume.ToolArtifacts)
			}
		}
		step2OutFile := loadedBeforeResume.ToolArtifacts["call-ttl-step-2"].OutFile

		clock.Advance(30 * time.Second)
		resumedClient := &compactionModelClient{
			provider: "anthropic",
			mainResponses: []compactionResponder{
				testToolCallResponse("call-ttl-step-3", "Third step after resume", `console.log(3)`, mainUsage),
				testTextResponse("turn-6-resumed-ok", mainUsage),
				testTextResponse("turn-7-verify-hydrated-archive", mainUsage),
			},
			summaryResponses: []compactionResponder{
				testCompartmentResponse(80, "## Goals\n- Post-resume checkpoint v3", "- Post-resume checkpoint P2", "Post-resume checkpoint v3.", "post-resume v3", model.Usage{InputTokens: 60, OutputTokens: 20}),
			},
		}
		resumedSandbox := &fakeSandbox{
			spec: testTraceSandboxSpec(),
			results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
				func(ExecRequest) (ExecResult, []StreamChunk, error) {
					return ExecResult{Stdout: bulkyStep3, ExitCode: 0}, nil, nil
				},
			},
		}

		resumedPolicy := policy
		resumedPolicy.ProtectedTailTokens = turn4Tokens + 400
		resumedSess, err := ResumeSession(resumedClient, resumedSandbox, Config{
			WorkDir:  workDir,
			TraceDir: traceRoot,
			Context:  resumedPolicy,
		}, "sess-ttl-resume")
		if err != nil {
			t.Fatalf("ResumeSession: %v", err)
		}
		defer func() { _ = resumedSess.Close(ctx) }()

		if resumedSess.TotalUsage() != wantUsage {
			t.Fatalf("resumed TotalUsage() = %+v, want %+v", resumedSess.TotalUsage(), wantUsage)
		}

		if _, err := resumedSess.RunTurn(ctx, "run post-resume step", nil); err != nil {
			t.Fatalf("resumed RunTurn 6: %v", err)
		}
		if comp, err := resumedSess.Compact(ctx); err != nil || !comp.Performed {
			t.Fatalf("resumed Compact: res=%+v err=%v", comp, err)
		}
		if _, err := resumedSess.RunTurn(ctx, "verify hydrated artifact archiving", nil); err != nil {
			t.Fatalf("resumed RunTurn 7: %v", err)
		}
		if err := resumedSess.Close(ctx); err != nil {
			t.Fatalf("resumed Close: %v", err)
		}

		allRecs := readRawTraceRecords(t, traceFile)
		prevSeq := 0
		for _, rec := range allRecs {
			if rec.Seq <= 0 {
				continue
			}
			if rec.Seq <= prevSeq {
				t.Fatalf("non-monotonic Seq progression in trace.jsonl: saw %d after %d", rec.Seq, prevSeq)
			}
			prevSeq = rec.Seq
		}
		if prevSeq <= loadedBeforeResume.LastSeq {
			t.Fatalf("expected post-resume Seq (%d) > pre-resume LastSeq (%d)", prevSeq, loadedBeforeResume.LastSeq)
		}

		loadedFinal, err := LoadTrace(traceRoot, "sess-ttl-resume")
		if err != nil {
			t.Fatalf("LoadTrace final: %v", err)
		}
		if loadedFinal.ToolArtifacts["call-ttl-step-2"].OutFile != step2OutFile {
			t.Fatalf("call-ttl-step-2 artifact drifted: got %+v, want %q", loadedFinal.ToolArtifacts["call-ttl-step-2"], step2OutFile)
		}
		step3Ref, ok := loadedFinal.ToolArtifacts["call-ttl-step-3"]
		if !ok || !strings.HasPrefix(step3Ref.OutFile, "steps/003_") {
			t.Fatalf("expected post-resume step 3 artifact at steps/003_*.out.txt, got %+v", loadedFinal.ToolArtifacts)
		}

		resumedMainReqs := resumedClient.snapshotMainRequests()
		hydratedArchivedBlk, found := lookupCompactionToolResult(t, resumedMainReqs[len(resumedMainReqs)-1].Messages, "call-ttl-step-2")
		if !found {
			t.Fatalf("expected pre-resume call-ttl-step-2 to remain in kept tail of Turn 7")
		}
		if !strings.Contains(hydratedArchivedBlk.Text, step2OutFile) || !strings.Contains(hydratedArchivedBlk.Text, "[step output archived") {
			t.Fatalf("expected hydrated pre-resume step 2 to archive to %s, got:\n%s", step2OutFile, hydratedArchivedBlk.Text)
		}
	})

	t.Run("SetModel triggers opportunistic PassHardFold when m1 deltas are pending", func(t *testing.T) {
		ctx := context.Background()
		workDir := t.TempDir()
		traceRoot := t.TempDir()
		clock := &compactionClock{}

		initialClient := &compactionModelClient{
			provider: "anthropic",
			mainResponses: []compactionResponder{
				testTextResponse(padCompactionTokens("turn-1-reply", 950), model.Usage{}),
				testTextResponse("turn-2-m0-created", model.Usage{}),
				testTextResponse("turn-3-m1-created", model.Usage{}),
			},
			summaryResponses: []compactionResponder{
				testCompartmentResponse(80, "## Goals\n- Initial Claude M0", "- Initial Claude M0 P2", "Initial Claude M0.", "claude m0", model.Usage{InputTokens: 50, OutputTokens: 20}),
				testCompartmentResponse(75, "## Key Decisions\n- Pending Claude M1 delta", "- Pending Claude M1 delta P2", "Pending Claude M1 delta.", "claude m1 delta", model.Usage{InputTokens: 60, OutputTokens: 25}),
			},
		}

		switchedClient := &compactionModelClient{
			provider: "openai",
			mainResponses: []compactionResponder{
				testTextResponse("turn-4-on-switched-model", model.Usage{InputTokens: 70, OutputTokens: 20}),
			},
		}

		sess, err := NewSession(initialClient, &fakeSandbox{spec: testTraceSandboxSpec()}, Config{
			Model:     "claude-sonnet-4-6",
			WorkDir:   workDir,
			TraceDir:  traceRoot,
			SessionID: "sess-model-switch-fold",
			Context: ContextPolicy{
				ContextWindowTokens: 4000,
				SoftThresholdRatio:  0.75,
				ForceThresholdRatio: 0.85,
				ProtectedTailTokens: 400,
				CacheTTL:            5 * time.Minute,
				Clock:               clock.Now,
			},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer func() { _ = sess.Close(ctx) }()

		sysTokens := estimateCallTokens(sess.SystemPrompt(), nil)
		envTokens := int64((len(BuildSessionEnvBlock(workDir, testTraceSandboxSpec())) + 3) / 4)
		turn1Tokens := 2800 - sysTokens - envTokens - 950

		if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-1", turn1Tokens), nil); err != nil {
			t.Fatalf("RunTurn 1: %v", err)
		}
		clock.Advance(10 * time.Second)
		if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-2", 380), nil); err != nil {
			t.Fatalf("RunTurn 2: %v", err)
		}

		turn2Req := initialClient.snapshotMainRequests()[1]
		var proj []SequencedMessage
		for idx, msg := range turn2Req.Messages {
			proj = append(proj, SequencedMessage{Seq: idx + 1, Msg: msg})
		}
		turn3Tokens := 3180 - (estimateCallTokens(sess.SystemPrompt(), proj) + 20)
		clock.Advance(10 * time.Second)
		if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-3-soft-delta", turn3Tokens), nil); err != nil {
			t.Fatalf("RunTurn 3: %v", err)
		}
		if len(initialClient.snapshotSummaryRequests()) != 2 {
			t.Fatalf("expected M0 + M1 soft delta before SetModel, got %d", len(initialClient.snapshotSummaryRequests()))
		}

		if err := sess.SetModel(switchedClient, "gpt-5.4", "high"); err != nil {
			t.Fatalf("SetModel: %v", err)
		}
		clock.Advance(10 * time.Second)
		if _, err := sess.RunTurn(ctx, "short prompt after model switch", nil); err != nil {
			t.Fatalf("RunTurn 4 after SetModel: %v", err)
		}

		switchedSumReqs := switchedClient.snapshotSummaryRequests()
		if len(switchedSumReqs) != 0 {
			t.Fatalf("expected zero summarizer calls on switchedClient during zero-LLM PassHardFold, got %d", len(switchedSumReqs))
		}
		switchedMain := switchedClient.snapshotMainRequests()
		if len(switchedMain) != 1 {
			t.Fatalf("expected 1 main request on switchedClient, got %d", len(switchedMain))
		}
		if len(switchedMain[0].Messages[0].Blocks) != 2 {
			t.Fatalf("expected 2 blocks in switched model m[0], got %+v", switchedMain[0].Messages[0].Blocks)
		}
		switchedM0Text := switchedMain[0].Messages[0].Blocks[1].Text
		if !strings.Contains(switchedM0Text, "<context_checkpoint>") ||
			!strings.Contains(switchedM0Text, "### [C1 ·") ||
			!strings.Contains(switchedM0Text, "Initial Claude M0") ||
			!strings.Contains(switchedM0Text, "### [C2 ·") ||
			!strings.Contains(switchedM0Text, "Pending Claude M1 delta") {
			t.Fatalf("expected consolidated m[0] containing both C1 and C2 on switched model request, got:\n%s", switchedM0Text)
		}
		for _, msg := range switchedMain[0].Messages {
			if strings.Contains(extractText(msg), "<context_delta>") {
				t.Fatalf("expected m[1] omitted after SetModel PassHardFold")
			}
		}
	})
}

// Case 6 — Summarizer Failure Fail-Open vs Manual Session.Compact Error Propagation.
func TestCompactionSummarizerFailOpenVsManualCompactError(t *testing.T) {
	badGatewayErr := errors.New("502 bad gateway")

	t.Run("automatic compaction during RunTurn fails open on 502 bad gateway", func(t *testing.T) {
		ctx := context.Background()
		workDir := t.TempDir()

		client := &compactionModelClient{
			provider: "anthropic",
			mainResponses: []compactionResponder{
				testTextResponse(padCompactionTokens("turn-1-preserved-reply", 950), model.Usage{}),
				func(req model.Request) (model.Response, []model.StreamEvent, error) {
					if !messagesContainText(req.Messages, "turn-1-uncompacted-prompt") || !messagesContainText(req.Messages, "turn-1-preserved-reply") {
						t.Fatalf("expected uncompacted history on fail-open fallback, got %+v", req.Messages)
					}
					return model.Response{
						Message: model.Message{
							Role:   model.RoleAssistant,
							Blocks: []model.Block{{Kind: model.BlockText, Text: "turn-2-succeeded-via-fail-open"}},
						},
						StopReason: "end_turn",
					}, nil, nil
				},
			},
			summaryResponses: []compactionResponder{
				func(model.Request) (model.Response, []model.StreamEvent, error) {
					return model.Response{}, nil, badGatewayErr
				},
			},
		}

		sess, err := NewSession(client, &fakeSandbox{spec: testTraceSandboxSpec()}, Config{
			Model:   "claude-sonnet-4-6",
			WorkDir: workDir,
			Context: ContextPolicy{
				ContextWindowTokens: 4000,
				SoftThresholdRatio:  0.75,
				ForceThresholdRatio: 0.85,
				ProtectedTailTokens: 400,
			},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer func() { _ = sess.Close(ctx) }()

		sysTokens := estimateCallTokens(sess.SystemPrompt(), nil)
		envTokens := int64((len(BuildSessionEnvBlock(workDir, testTraceSandboxSpec())) + 3) / 4)
		turn1Tokens := 2800 - sysTokens - envTokens - 950

		if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-1-uncompacted-prompt", turn1Tokens), nil); err != nil {
			t.Fatalf("RunTurn 1: %v", err)
		}

		res, err := sess.RunTurn(ctx, padCompactionTokens("turn-2-crosses-soft-watermark", 450), nil)
		if err != nil {
			t.Fatalf("expected RunTurn 2 to fail open when summarizer returns 502, got error: %v", err)
		}
		if res.Reply != "turn-2-succeeded-via-fail-open" {
			t.Fatalf("unexpected reply: %q", res.Reply)
		}
		if len(client.snapshotSummaryRequests()) != 1 {
			t.Fatalf("expected 1 failed summarizer attempt, got %d", len(client.snapshotSummaryRequests()))
		}
	})

	t.Run("automatic PassSoftDelta also fails open preserving prior-good m0 baseline", func(t *testing.T) {
		ctx := context.Background()
		workDir := t.TempDir()

		client := &compactionModelClient{
			provider: "anthropic",
			mainResponses: []compactionResponder{
				testTextResponse(padCompactionTokens("turn-1-reply", 950), model.Usage{}),
				testTextResponse(padCompactionTokens("turn-2-kept-in-tail", 900), model.Usage{}),
				func(req model.Request) (model.Response, []model.StreamEvent, error) {
					if !strings.Contains(extractText(req.Messages[0]), "Prior good M0 checkpoint") {
						t.Fatalf("expected prior-good m[0] preserved on soft-delta fail-open, got %+v", req.Messages[0])
					}
					if len(req.Messages) > 1 && strings.Contains(extractText(req.Messages[1]), "<context_delta>") {
						t.Fatalf("unexpected partial m[1] after failed soft-delta summarizer")
					}
					return model.Response{
						Message: model.Message{
							Role:   model.RoleAssistant,
							Blocks: []model.Block{{Kind: model.BlockText, Text: "soft-delta-fail-open-ok"}},
						},
						StopReason: "end_turn",
					}, nil, nil
				},
			},
			summaryResponses: []compactionResponder{
				testCompartmentResponse(80, "## Goals\n- Prior good M0 checkpoint", "- Prior good M0 P2", "Prior good M0 checkpoint.", "prior good m0", model.Usage{}),
				func(model.Request) (model.Response, []model.StreamEvent, error) {
					return model.Response{}, nil, badGatewayErr
				},
			},
		}

		sess, err := NewSession(client, &fakeSandbox{spec: testTraceSandboxSpec()}, Config{
			Model:   "claude-sonnet-4-6",
			WorkDir: workDir,
			Context: ContextPolicy{
				ContextWindowTokens: 4000,
				SoftThresholdRatio:  0.75,
				ForceThresholdRatio: 0.85,
				ProtectedTailTokens: 400,
			},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer func() { _ = sess.Close(ctx) }()

		sysTokens := estimateCallTokens(sess.SystemPrompt(), nil)
		envTokens := int64((len(BuildSessionEnvBlock(workDir, testTraceSandboxSpec())) + 3) / 4)
		turn1Tokens := 2800 - sysTokens - envTokens - 950

		if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-1", turn1Tokens), nil); err != nil {
			t.Fatalf("RunTurn 1: %v", err)
		}
		if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-2-creates-m0", 380), nil); err != nil {
			t.Fatalf("RunTurn 2: %v", err)
		}
		res, err := sess.RunTurn(ctx, padCompactionTokens("turn-3-triggers-failing-soft-delta", 400), nil)
		if err != nil {
			t.Fatalf("expected soft-delta fail-open to succeed, got: %v", err)
		}
		if res.Reply != "soft-delta-fail-open-ok" {
			t.Fatalf("unexpected reply: %q", res.Reply)
		}
	})

	t.Run("explicit Session.Compact propagates summarizer error directly without mutating history", func(t *testing.T) {
		ctx := context.Background()
		workDir := t.TempDir()

		client := &compactionModelClient{
			provider: "anthropic",
			mainResponses: []compactionResponder{
				testTextResponse(padCompactionTokens("turn-1-reply", 300), model.Usage{}),
				testTextResponse(padCompactionTokens("turn-2-reply", 300), model.Usage{}),
			},
			summaryResponses: []compactionResponder{
				func(model.Request) (model.Response, []model.StreamEvent, error) {
					return model.Response{}, nil, badGatewayErr
				},
			},
		}

		sess, err := NewSession(client, &fakeSandbox{spec: testTraceSandboxSpec()}, Config{
			Model:   "claude-sonnet-4-6",
			WorkDir: workDir,
			Context: ContextPolicy{
				ContextWindowTokens: 50_000,
				ProtectedTailTokens: 80,
			},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer func() { _ = sess.Close(ctx) }()

		if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-1-prompt", 250), nil); err != nil {
			t.Fatalf("RunTurn 1: %v", err)
		}
		if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-2-prompt", 250), nil); err != nil {
			t.Fatalf("RunTurn 2: %v", err)
		}

		beforeMsgs := CloneSequencedMessages(sess.messages)
		compRes, compErr := sess.Compact(ctx)
		if !errors.Is(compErr, badGatewayErr) {
			t.Fatalf("expected Session.Compact to return %v directly, got res=%+v err=%v", badGatewayErr, compRes, compErr)
		}
		if compRes.Performed {
			t.Fatalf("expected Performed=false on failed Session.Compact, got %+v", compRes)
		}
		if !reflect.DeepEqual(sess.messages, beforeMsgs) {
			t.Fatalf("Session.Compact mutated session messages despite error")
		}
	})
}

// Case 7 — Mid-Turn Multi-Step run_code Loop Crossing SoftThresholdRatio on Turn 1.
func TestCompactionMidTurnMultiStepToolLoop(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceRoot := t.TempDir()

	step1Out := "MID_LOOP_STEP_1_" + strings.Repeat("A", 1400)
	step2Out := "MID_LOOP_STEP_2_" + strings.Repeat("B", 1400)
	step3Out := "MID_LOOP_STEP_3_" + strings.Repeat("C", 1400)
	step4Out := "MID_LOOP_STEP_4_" + strings.Repeat("D", 1400)
	step5Out := "MID_LOOP_STEP_5_" + strings.Repeat("E", 320)

	sandbox := &fakeSandbox{
		spec: testTraceSandboxSpec(),
		results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{Stdout: step1Out, ExitCode: 0, Duration: 4 * time.Millisecond}, nil, nil
			},
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{Stdout: step2Out, ExitCode: 0, Duration: 4 * time.Millisecond}, nil, nil
			},
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{Stdout: step3Out, ExitCode: 0, Duration: 4 * time.Millisecond}, nil, nil
			},
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{Stdout: step4Out, ExitCode: 0, Duration: 4 * time.Millisecond}, nil, nil
			},
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{Stdout: step5Out, ExitCode: 0, Duration: 4 * time.Millisecond}, nil, nil
			},
		},
	}

	client := &compactionModelClient{
		provider: "anthropic",
		mainResponses: []compactionResponder{
			testToolCallResponse("tc-loop-1", "Inspect module one", `console.log(1)`, model.Usage{}),
			testToolCallResponse("tc-loop-2", "Inspect module two", `console.log(2)`, model.Usage{}),
			testToolCallResponse("tc-loop-3", "Inspect module three", `console.log(3)`, model.Usage{}),
			testToolCallResponse("tc-loop-4", "Inspect module four", `console.log(4)`, model.Usage{}),
			testToolCallResponse("tc-loop-5", "Verify compacted loop", `console.log(5)`, model.Usage{}),
			testTextResponse("turn-1-loop-complete", model.Usage{}),
		},
		summaryResponses: []compactionResponder{
			testCompartmentResponse(75, "## Goals\n- Mid-turn loop checkpoint covering early steps", "- Mid-turn loop P2", "Mid-turn loop checkpoint.", "mid-turn loop", model.Usage{InputTokens: 120, OutputTokens: 35}),
		},
	}

	sess, err := NewSession(client, sandbox, Config{
		Model:     "claude-sonnet-4-6",
		WorkDir:   workDir,
		TraceDir:  traceRoot,
		SessionID: "sess-mid-turn-loop",
		Context: ContextPolicy{
			ContextWindowTokens: 5177, // +1113 for tool-schema tokens now counted in estimates; ratios below preserve original absolute soft/force thresholds +1113; +64 more for the search_history context_seqs schema added later
			SoftThresholdRatio:  0.7653,
			ForceThresholdRatio: 0.8827,
			ProtectedTailTokens: 700,
			ArchiveOutputBytes:  200,
			KeepRecentRawSteps:  1,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	var compactionEvents []Event
	// 550 - 140 tokens now consumed by the read-throughput prompt rules (32 KiB wire
	// cap + readSpan/runCmd guidelines), keeping the mid-turn fold boundary unchanged.
	res, err := sess.RunTurn(ctx, padCompactionTokens("turn-1-multi-step-goal", 410), func(ev Event) {
		if ev.Kind == EventCompaction {
			compactionEvents = append(compactionEvents, ev)
		}
	})
	if err != nil {
		t.Fatalf("RunTurn 1: %v", err)
	}
	if res.Reply != "turn-1-loop-complete" || res.Steps != 5 {
		t.Fatalf("unexpected TurnResult: %+v", res)
	}

	if len(compactionEvents) != 1 || compactionEvents[0].Compaction == nil || !compactionEvents[0].Compaction.Performed || compactionEvents[0].Compaction.Kind != PassHardFold {
		t.Fatalf("expected 1 mid-turn EventCompaction (PassHardFold), got %+v", compactionEvents)
	}

	summaryReqs := client.snapshotSummaryRequests()
	if len(summaryReqs) != 1 {
		t.Fatalf("expected 1 mid-turn summarizer call, got %d", len(summaryReqs))
	}
	sumTranscript := extractText(summaryReqs[0].Messages[0])
	if !strings.Contains(sumTranscript, "turn-1-multi-step-goal") || !strings.Contains(sumTranscript, "id=tc-loop-1") || !strings.Contains(sumTranscript, "id=tc-loop-2") {
		t.Fatalf("expected initial prompt and early steps in mid-turn summarizer transcript:\n%s", sumTranscript)
	}

	mainReqs := client.snapshotMainRequests()
	if len(mainReqs) != 6 {
		t.Fatalf("expected 6 main calls in Turn 1, got %d", len(mainReqs))
	}
	for callIdx, req := range mainReqs {
		assertCompactionToolPairing(t, req.Messages)
		if callIdx >= 4 {
			if _, found := lookupCompactionToolResult(t, req.Messages, "tc-loop-1"); found {
				t.Fatalf("expected tc-loop-1 evicted from wire messages at call %d", callIdx)
			}
		}
	}

	postCompactReq := mainReqs[4]
	archivedStep3, found := lookupCompactionToolResult(t, postCompactReq.Messages, "tc-loop-3")
	if !found {
		t.Fatalf("expected tc-loop-3 in kept tail right after mid-turn compaction")
	}
	if !strings.Contains(archivedStep3.Text, "[step output archived") || !strings.Contains(archivedStep3.Text, "steps/003_") {
		t.Fatalf("expected stale kept step tc-loop-3 to be archived mid-turn, got:\n%s", archivedStep3.Text)
	}
	rawStep4, found := lookupCompactionToolResult(t, postCompactReq.Messages, "tc-loop-4")
	if !found || !strings.Contains(rawStep4.Text, step4Out) {
		t.Fatalf("expected most recent step tc-loop-4 to remain raw mid-turn, got %+v", rawStep4)
	}
}

// Case 8 — Auto-PassSoftDelta Followed by Transient Stream Error Does Not Hallucinate Spurious PassHardFold.
func TestCompactionSoftDeltaRetryAfterStreamErrorIgnoresStaleInputTokens(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceRoot := t.TempDir()
	clock := &compactionClock{}
	streamFailure := errors.New("502 transient stream reset")

	client := &compactionModelClient{
		provider: "anthropic",
		mainResponses: []compactionResponder{
			testTextResponse(padCompactionTokens("turn-1-seed-reply", 950), model.Usage{InputTokens: 3813, OutputTokens: 60}), // +1113 tool-schema tokens, mirrors bumped thresholds
			testTextResponse(padCompactionTokens("turn-2-evictable-reply", 900), model.Usage{InputTokens: 3013, OutputTokens: 60}),
			testTextResponse("turn-3-short-ack", model.Usage{InputTokens: 4263, OutputTokens: 20}),
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				if len(req.Messages) < 2 || !strings.Contains(extractText(req.Messages[1]), "<context_delta>") {
					t.Fatalf("expected PassSoftDelta m[1] on first Turn 4 attempt, got %+v", req.Messages)
				}
				return model.Response{}, nil, streamFailure
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				if len(req.Messages) < 2 || !strings.Contains(extractText(req.Messages[1]), "<context_delta>") {
					t.Fatalf("expected retry to stay in PassSteadyHit preserving m[0]+m[1], got %+v", req.Messages)
				}
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "turn-4-retry-succeeded"}},
					},
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 1400, OutputTokens: 30},
				}, nil, nil
			},
		},
		summaryResponses: []compactionResponder{
			testCompartmentResponse(80, "## Goals\n- Baseline M0", "- Baseline M0 P2", "Baseline M0.", "baseline m0", model.Usage{InputTokens: 80, OutputTokens: 20}),
			testCompartmentResponse(70, "## Key Decisions\n- Compact delta M1", "- Compact delta M1 P2", "Compact delta M1.", "delta m1", model.Usage{InputTokens: 90, OutputTokens: 25}),
		},
	}

	sess, err := NewSession(client, &fakeSandbox{spec: testTraceSandboxSpec()}, Config{
		Model:     "claude-sonnet-4-6",
		WorkDir:   workDir,
		TraceDir:  traceRoot,
		SessionID: "sess-soft-delta-retry",
		Context: ContextPolicy{
			ContextWindowTokens: 5113, // +1113 for tool-schema tokens now counted in estimates; ratios below preserve original absolute soft/force thresholds +1113
			SoftThresholdRatio:  0.8044,
			ForceThresholdRatio: 0.8827,
			ProtectedTailTokens: 120,
			CacheTTL:            5 * time.Minute,
			Clock:               clock.Now,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	sysTokens := estimateCallTokens(sess.SystemPrompt(), nil)
	envTokens := int64((len(BuildSessionEnvBlock(workDir, testTraceSandboxSpec())) + 3) / 4)
	turn1Tokens := 2800 - sysTokens - envTokens - 950

	if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-1", turn1Tokens), nil); err != nil {
		t.Fatalf("RunTurn 1: %v", err)
	}
	clock.Advance(10 * time.Second)
	if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-2", 380), nil); err != nil {
		t.Fatalf("RunTurn 2: %v", err)
	}
	clock.Advance(10 * time.Second)
	if _, err := sess.RunTurn(ctx, "turn-3-record-high-input-tokens", nil); err != nil {
		t.Fatalf("RunTurn 3: %v", err)
	}
	if len(client.snapshotSummaryRequests()) != 1 {
		t.Fatalf("expected 1 summary call (M0) before Turn 4, got %d", len(client.snapshotSummaryRequests()))
	}

	clock.Advance(10 * time.Second)
	var firstAttemptCompactions []CompactionResult
	_, err = sess.RunTurn(ctx, padCompactionTokens("turn-4-attempt-1", 160), func(ev Event) {
		if ev.Kind == EventCompaction && ev.Compaction != nil {
			firstAttemptCompactions = append(firstAttemptCompactions, *ev.Compaction)
		}
	})
	if !errors.Is(err, streamFailure) {
		t.Fatalf("expected streamFailure on Turn 4 attempt 1, got %v", err)
	}
	if len(firstAttemptCompactions) != 1 || firstAttemptCompactions[0].Kind != PassSoftDelta {
		t.Fatalf("expected 1 PassSoftDelta event on attempt 1, got %+v", firstAttemptCompactions)
	}
	if sess.lastInputTokens != 0 {
		t.Fatalf("expected s.lastInputTokens reset to 0 after auto-compaction, got %d", sess.lastInputTokens)
	}

	clock.Advance(10 * time.Second)
	var retryCompactions []CompactionResult
	retryRes, err := sess.RunTurn(ctx, padCompactionTokens("turn-4-retry-larger-prompt", 460), func(ev Event) {
		if ev.Kind == EventCompaction && ev.Compaction != nil {
			retryCompactions = append(retryCompactions, *ev.Compaction)
		}
	})
	if err != nil {
		t.Fatalf("RunTurn 4 retry: %v", err)
	}
	if retryRes.Reply != "turn-4-retry-succeeded" {
		t.Fatalf("unexpected retry reply: %q", retryRes.Reply)
	}
	if len(retryCompactions) != 0 {
		t.Fatalf("expected zero compactions on retry (no spurious PassHardFold), got %+v", retryCompactions)
	}
	if len(client.snapshotSummaryRequests()) != 2 {
		t.Fatalf("expected total 2 summary calls (1 M0 + 1 M1), got %d", len(client.snapshotSummaryRequests()))
	}
}

// Case 9 — Auto-PassHardFold Followed by Stream Error Rolls Back Unanswered Prompt in Memory & On Resume.
func TestCompactionHardFoldStreamErrorRollsBackUnansweredPromptAcrossResume(t *testing.T) {
	streamErr := errors.New("502 bad gateway after auto hard fold")
	policy := ContextPolicy{
		ContextWindowTokens: 4000,
		SoftThresholdRatio:  0.75,
		ForceThresholdRatio: 0.85,
		ProtectedTailTokens: 400,
	}

	t.Run("rolls back unanswered prompt on in-memory retry", func(t *testing.T) {
		ctx := context.Background()
		workDir := t.TempDir()
		traceRoot := t.TempDir()

		client := &compactionModelClient{
			provider: "anthropic",
			mainResponses: []compactionResponder{
				testTextResponse(padCompactionTokens("turn-1-committed-reply", 950), model.Usage{InputTokens: 2700, OutputTokens: 50}),
				func(model.Request) (model.Response, []model.StreamEvent, error) {
					return model.Response{}, nil, streamErr
				},
				func(req model.Request) (model.Response, []model.StreamEvent, error) {
					if messagesContainText(req.Messages, "DOOMED_UNANSWERED_PROMPT") {
						t.Fatalf("in-memory retry leaked unanswered failed prompt:\n%+v", req.Messages)
					}
					if len(req.Messages) != 2 || !strings.Contains(extractText(req.Messages[0]), "Folded Turn 1 before failed stream") {
						t.Fatalf("expected [m0, clean_retry_prompt] on in-memory retry, got %+v", req.Messages)
					}
					return model.Response{
						Message: model.Message{
							Role:   model.RoleAssistant,
							Blocks: []model.Block{{Kind: model.BlockText, Text: "in-memory-recovery-ok"}},
						},
						StopReason: "end_turn",
					}, nil, nil
				},
			},
			summaryResponses: []compactionResponder{
				testCompartmentResponse(80, "## Goals\n- Folded Turn 1 before failed stream", "- Folded Turn 1 P2", "Folded Turn 1.", "turn-1 fold", model.Usage{InputTokens: 90, OutputTokens: 25}),
			},
		}

		sess, err := NewSession(client, &fakeSandbox{spec: testTraceSandboxSpec()}, Config{
			Model:     "claude-sonnet-4-6",
			WorkDir:   workDir,
			TraceDir:  traceRoot,
			SessionID: "sess-hardfold-mem-rollback",
			Context:   policy,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer func() { _ = sess.Close(ctx) }()

		sysTokens := estimateCallTokens(sess.SystemPrompt(), nil)
		envTokens := int64((len(BuildSessionEnvBlock(workDir, testTraceSandboxSpec())) + 3) / 4)
		turn1Tokens := 2800 - sysTokens - envTokens - 950

		if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-1-committed-prompt", turn1Tokens), nil); err != nil {
			t.Fatalf("RunTurn 1: %v", err)
		}
		if _, err := sess.RunTurn(ctx, padCompactionTokens("DOOMED_UNANSWERED_PROMPT", 420), nil); !errors.Is(err, streamErr) {
			t.Fatalf("expected streamErr on Turn 2, got %v", err)
		}
		// Append-only: Turn 1 (folded) retained in transcript, doomed Turn 2 rolled back by seq.
		if len(sess.messages) != 2 || sequencedMessagesContainText(sess.messages, "DOOMED_UNANSWERED_PROMPT") {
			t.Fatalf("expected transcript to retain Turn 1 and roll back unanswered prompt, got %+v", sess.messages)
		}
		if msgs := sess.ProjectedMessages(); len(msgs) != 1 {
			t.Fatalf("expected projected view [m0] after rollback, got %+v", msgs)
		}

		retryTurn, err := sess.RunTurn(ctx, "clean-in-memory-retry", nil)
		if err != nil {
			t.Fatalf("in-memory retry RunTurn: %v", err)
		}
		if retryTurn.Reply != "in-memory-recovery-ok" {
			t.Fatalf("unexpected retry reply: %q", retryTurn.Reply)
		}
	})

	t.Run("rolls back unanswered prompt across LoadTrace and ResumeSession", func(t *testing.T) {
		ctx := context.Background()
		workDir := t.TempDir()
		traceRoot := t.TempDir()

		client := &compactionModelClient{
			provider: "anthropic",
			mainResponses: []compactionResponder{
				testTextResponse(padCompactionTokens("turn-1-committed-reply", 950), model.Usage{InputTokens: 2700, OutputTokens: 50}),
				func(model.Request) (model.Response, []model.StreamEvent, error) {
					return model.Response{}, nil, streamErr
				},
			},
			summaryResponses: []compactionResponder{
				testCompartmentResponse(80, "## Goals\n- Folded Turn 1 before failed stream", "- Folded Turn 1 P2", "Folded Turn 1.", "turn-1 fold", model.Usage{InputTokens: 90, OutputTokens: 25}),
			},
		}

		sess, err := NewSession(client, &fakeSandbox{spec: testTraceSandboxSpec()}, Config{
			Model:     "claude-sonnet-4-6",
			WorkDir:   workDir,
			TraceDir:  traceRoot,
			SessionID: "sess-hardfold-resume-rollback",
			Context:   policy,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}

		sysTokens := estimateCallTokens(sess.SystemPrompt(), nil)
		envTokens := int64((len(BuildSessionEnvBlock(workDir, testTraceSandboxSpec())) + 3) / 4)
		turn1Tokens := 2800 - sysTokens - envTokens - 950

		if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-1-committed-prompt", turn1Tokens), nil); err != nil {
			t.Fatalf("RunTurn 1: %v", err)
		}
		if _, err := sess.RunTurn(ctx, padCompactionTokens("DOOMED_UNANSWERED_PROMPT", 420), nil); !errors.Is(err, streamErr) {
			t.Fatalf("expected streamErr on Turn 2, got %v", err)
		}
		if err := sess.Close(ctx); err != nil {
			t.Fatalf("Close initial session: %v", err)
		}

		loadedAfterErr, err := LoadTrace(traceRoot, "sess-hardfold-resume-rollback")
		if err != nil {
			t.Fatalf("LoadTrace after failed turn: %v", err)
		}
		if len(loadedAfterErr.SequencedMessages) != 0 {
			t.Fatalf("expected LoadTrace SequencedMessages to drop unanswered prompt, got %+v", loadedAfterErr.SequencedMessages)
		}
		if messagesContainText(loadedAfterErr.Messages, "DOOMED_UNANSWERED_PROMPT") {
			t.Fatalf("LoadTrace Messages leaked unanswered prompt after auto-compaction error: %+v", loadedAfterErr.Messages)
		}

		resumedClient := &compactionModelClient{
			provider: "anthropic",
			mainResponses: []compactionResponder{
				func(req model.Request) (model.Response, []model.StreamEvent, error) {
					if messagesContainText(req.Messages, "DOOMED_UNANSWERED_PROMPT") {
						t.Fatalf("resumed session leaked unanswered prompt: %+v", req.Messages)
					}
					if len(req.Messages) != 2 || !strings.Contains(extractText(req.Messages[0]), "Folded Turn 1 before failed stream") {
						t.Fatalf("expected [m0, clean_prompt] on resumed session, got %+v", req.Messages)
					}
					return model.Response{
						Message: model.Message{
							Role:   model.RoleAssistant,
							Blocks: []model.Block{{Kind: model.BlockText, Text: "resumed-cleanly-after-rollback"}},
						},
						StopReason: "end_turn",
					}, nil, nil
				},
			},
		}

		resumedSess, err := ResumeSession(resumedClient, &fakeSandbox{spec: testTraceSandboxSpec()}, Config{
			WorkDir:  workDir,
			TraceDir: traceRoot,
			Context:  policy,
		}, "sess-hardfold-resume-rollback")
		if err != nil {
			t.Fatalf("ResumeSession: %v", err)
		}
		defer func() { _ = resumedSess.Close(ctx) }()

		resumedTurn, err := resumedSess.RunTurn(ctx, "clean-prompt-after-resume", nil)
		if err != nil {
			t.Fatalf("resumed RunTurn: %v", err)
		}
		if resumedTurn.Reply != "resumed-cleanly-after-rollback" {
			t.Fatalf("unexpected resumed reply: %q", resumedTurn.Reply)
		}
	})
}

// Case 10 — Workspace Without AGENTS.md Quoting "</project_doc>\n</session_env>" Preserves Full User Prompt.
func TestExtractSessionEnvHeaderWithoutProjectDocPreservesQuotedClosingTags(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceRoot := t.TempDir()

	quotedPrompt := "Explain why quoting </project_doc>\n</session_env> in a doc-less workspace failed: USER_PROMPT_TAIL_SENTINEL"
	expectedEnv := BuildSessionEnvBlock(workDir, testTraceSandboxSpec())
	if strings.Contains(expectedEnv, "<project_doc ") {
		t.Fatalf("expected empty temp workspace to have no <project_doc>, got:\n%s", expectedEnv)
	}

	header, rem := extractSessionEnvHeader(expectedEnv + "\n\n" + quotedPrompt)
	if header != expectedEnv {
		t.Fatalf("extractSessionEnvHeader header = %q, want %q", header, expectedEnv)
	}
	if rem != quotedPrompt {
		t.Fatalf("extractSessionEnvHeader remainder = %q, want %q", rem, quotedPrompt)
	}

	client := &compactionModelClient{
		provider: "anthropic",
		mainResponses: []compactionResponder{
			testTextResponse(padCompactionTokens("turn-1-reply", 300), model.Usage{}),
			testTextResponse(padCompactionTokens("turn-2-reply", 300), model.Usage{}),
			testTextResponse("turn-3-after-compact", model.Usage{}),
		},
		summaryResponses: []compactionResponder{
			testCompartmentResponse(75, "## Goals\n- Preserved quoted closing tags in user prompt", "- Preserved quoted closing tags", "Preserved quoted closing tags.", "quoted tags", model.Usage{InputTokens: 70, OutputTokens: 20}),
		},
	}

	sess, err := NewSession(client, &fakeSandbox{spec: testTraceSandboxSpec()}, Config{
		Model:     "claude-sonnet-4-6",
		WorkDir:   workDir,
		TraceDir:  traceRoot,
		SessionID: "sess-no-agents-quoted-close",
		Context: ContextPolicy{
			ContextWindowTokens: 50_000,
			ProtectedTailTokens: 80,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	if _, err := sess.RunTurn(ctx, quotedPrompt, nil); err != nil {
		t.Fatalf("RunTurn 1: %v", err)
	}
	if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-2-follow-up", 300), nil); err != nil {
		t.Fatalf("RunTurn 2: %v", err)
	}
	if comp, err := sess.Compact(ctx); err != nil || !comp.Performed {
		t.Fatalf("Compact: res=%+v err=%v", comp, err)
	}
	if _, err := sess.RunTurn(ctx, "turn-3-verify-m0", nil); err != nil {
		t.Fatalf("RunTurn 3: %v", err)
	}

	sumReqs := client.snapshotSummaryRequests()
	if len(sumReqs) != 1 {
		t.Fatalf("expected 1 summarizer call, got %d", len(sumReqs))
	}
	sumPrompt := extractText(sumReqs[0].Messages[0])
	if !strings.Contains(sumPrompt, "</project_doc>\n</session_env>") || !strings.Contains(sumPrompt, "USER_PROMPT_TAIL_SENTINEL") {
		t.Fatalf("summarizer transcript lost quoted tags or user prompt tail:\n%s", sumPrompt)
	}

	mainReqs := client.snapshotMainRequests()
	m0Blocks := mainReqs[2].Messages[0].Blocks
	if len(m0Blocks) != 2 || m0Blocks[0].Text != expectedEnv || !m0Blocks[0].CacheBreakpoint {
		t.Fatalf("m[0] corrupted session_env header block:\n%+v", m0Blocks)
	}
	if !strings.HasPrefix(m0Blocks[1].Text, "<context_checkpoint>\n") || !m0Blocks[1].CacheBreakpoint {
		t.Fatalf("m[0] checkpoint block malformed:\n%+v", m0Blocks[1])
	}
	m0Text := extractText(mainReqs[2].Messages[0])
	if strings.Contains(m0Text, "Explain why quoting") || strings.Contains(m0Text, "USER_PROMPT_TAIL_SENTINEL") {
		t.Fatalf("m[0] swallowed user prompt into pinned sessionEnvHeader:\n%s", m0Text)
	}

	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	loaded, err := LoadTrace(traceRoot, "sess-no-agents-quoted-close")
	if err != nil {
		t.Fatalf("LoadTrace: %v", err)
	}
	if loaded.SessionEnvHeader != expectedEnv {
		t.Fatalf("LoadedTrace.SessionEnvHeader = %q, want %q", loaded.SessionEnvHeader, expectedEnv)
	}
}

// Case 11 — P1: Default Inherited SummaryReasoningEffort Caps High-Tier Efforts to "low" While Honoring Explicit Overrides.
func TestCompactionSummaryReasoningEffortCappingAndExplicitOverride(t *testing.T) {
	ctx := context.Background()
	msgs := []SequencedMessage{
		{Seq: 1, Msg: textMessage(model.RoleUser, padCompactionTokens("u1", 200))},
		{Seq: 2, Msg: textMessage(model.RoleAssistant, padCompactionTokens("a1", 200))},
		{Seq: 3, Msg: textMessage(model.RoleUser, "tail")},
	}

	t.Run("default inherited effort caps max/xhigh/high case-insensitively to low and keeps lower tiers intact", func(t *testing.T) {
		cases := []struct {
			baseEffort string
			wantEffort string
		}{
			{baseEffort: "max", wantEffort: "low"},
			{baseEffort: "MAX", wantEffort: "low"},
			{baseEffort: "xhigh", wantEffort: "low"},
			{baseEffort: "XHigh", wantEffort: "low"},
			{baseEffort: "high", wantEffort: "low"},
			{baseEffort: "  HIGH  ", wantEffort: "low"},
			{baseEffort: "medium", wantEffort: "medium"},
			{baseEffort: "low", wantEffort: "low"},
			{baseEffort: "minimal", wantEffort: "minimal"},
			{baseEffort: "off", wantEffort: "off"},
			{baseEffort: "", wantEffort: ""},
		}
		for _, tc := range cases {
			client := &compactionModelClient{
				summaryResponses: []compactionResponder{
					testCompartmentResponse(75, "## Goals\n- Effort check", "- Effort P2", "Effort P3.", "effort", model.Usage{}),
				},
			}
			cm := NewContextManager(
				ContextPolicy{ProtectedTailTokens: 30},
				func() (model.Client, string, string) { return client, "gpt-5.4", tc.baseEffort },
				nil,
				nil,
			)
			if _, err := cm.CompactNow(ctx, 1, msgs); err != nil {
				t.Fatalf("CompactNow(baseEffort=%q): %v", tc.baseEffort, err)
			}
			reqs := client.snapshotSummaryRequests()
			if len(reqs) != 1 || reqs[0].ReasoningEffort != tc.wantEffort {
				t.Fatalf("baseEffort=%q -> summary ReasoningEffort=%q, want %q", tc.baseEffort, reqs[0].ReasoningEffort, tc.wantEffort)
			}
		}

		// End-to-end Session verification: main turns keep "max" while /compact drops to "low".
		sessClient := &compactionModelClient{
			provider: "openai",
			mainResponses: []compactionResponder{
				testTextResponse(padCompactionTokens("turn-1-reply", 220), model.Usage{}),
				testTextResponse("turn-2-reply", model.Usage{}),
			},
			summaryResponses: []compactionResponder{
				testCompartmentResponse(80, "## Goals\n- Session max capped", "- Capped P2", "Capped P3.", "capped", model.Usage{}),
			},
		}
		sess, err := NewSession(sessClient, &fakeSandbox{spec: testTraceSandboxSpec()}, Config{
			Model:           "gpt-5.4",
			ReasoningEffort: "max",
			WorkDir:         t.TempDir(),
			Context:         ContextPolicy{ContextWindowTokens: 50_000, ProtectedTailTokens: 20},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer func() { _ = sess.Close(ctx) }()

		if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-1-prompt", 200), nil); err != nil {
			t.Fatalf("RunTurn 1: %v", err)
		}
		if comp, err := sess.Compact(ctx); err != nil || !comp.Performed {
			t.Fatalf("Compact: res=%+v err=%v", comp, err)
		}
		if _, err := sess.RunTurn(ctx, "turn-2-prompt", nil); err != nil {
			t.Fatalf("RunTurn 2: %v", err)
		}
		for i, mreq := range sessClient.snapshotMainRequests() {
			if mreq.ReasoningEffort != "max" {
				t.Fatalf("main request %d ReasoningEffort = %q, want %q", i, mreq.ReasoningEffort, "max")
			}
		}
		sumReqs := sessClient.snapshotSummaryRequests()
		if len(sumReqs) != 1 || sumReqs[0].ReasoningEffort != "low" {
			t.Fatalf("session summary ReasoningEffort = %q, want %q", sumReqs[0].ReasoningEffort, "low")
		}
	})

	t.Run("explicit ContextPolicy.SummaryReasoningEffort is honored verbatim", func(t *testing.T) {
		for _, explicit := range []string{"high", "max", "off"} {
			client := &compactionModelClient{
				summaryResponses: []compactionResponder{
					testCompartmentResponse(75, "## Goals\n- Explicit override", "- Explicit P2", "Explicit P3.", "explicit", model.Usage{}),
				},
			}
			cm := NewContextManager(
				ContextPolicy{ProtectedTailTokens: 30, SummaryReasoningEffort: "  " + explicit + "  "},
				func() (model.Client, string, string) { return client, "gpt-5.4", "max" },
				nil,
				nil,
			)
			if _, err := cm.CompactNow(ctx, 1, msgs); err != nil {
				t.Fatalf("CompactNow(explicit=%q): %v", explicit, err)
			}
			reqs := client.snapshotSummaryRequests()
			if len(reqs) != 1 || reqs[0].ReasoningEffort != explicit {
				t.Fatalf("explicit=%q -> summary ReasoningEffort=%q, want %q", explicit, reqs[0].ReasoningEffort, explicit)
			}
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

// Case 12 — P3a: Separate <session_env> and <context_checkpoint> Blocks Preserve Provider Prefix Cache Across Compactions.
func TestCompactionM0TwoBlockProviderWireCacheStability(t *testing.T) {
	ctx := context.Background()
	envHeader := "<session_env>\nworkdir: /repo\n</session_env>"

	t.Run("renderProjectedMessages block topology for 1-block and 2-block m0 variants", func(t *testing.T) {
		tail := []SequencedMessage{{Seq: 5, Msg: textMessage(model.RoleUser, "live prompt")}}

		noEnv := renderProjectedMessages("", "### [C1 · seq 1..2 · P1]\nbody", "", 4, nil, tail)
		if len(noEnv[0].Msg.Blocks) != 1 || !noEnv[0].Msg.Blocks[0].CacheBreakpoint || noEnv[0].Msg.Blocks[0].Text != FormatCompactionCheckpoint("### [C1 · seq 1..2 · P1]\nbody") {
			t.Fatalf("unexpected m[0] when sessionEnvHeader is empty: %+v", noEnv[0].Msg.Blocks)
		}

		deltaOnly := renderProjectedMessages(envHeader, "", "### [C1 · seq 1..2 · P1]\ndelta", 4, nil, tail)
		if len(deltaOnly[0].Msg.Blocks) != 1 || !deltaOnly[0].Msg.Blocks[0].CacheBreakpoint || deltaOnly[0].Msg.Blocks[0].Text != envHeader {
			t.Fatalf("unexpected m[0] when m0Body is empty: %+v", deltaOnly[0].Msg.Blocks)
		}
	})

	t.Run("Anthropic caps total cache_control breakpoints at 4 and keeps <session_env> cached across checkpoint rewrites", func(t *testing.T) {
		var payloads []map[string]any
		antClient := &model.AnthropicClient{
			APIKey:  "sk-ant-test",
			BaseURL: "https://anthropic.example",
			HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				raw, _ := io.ReadAll(r.Body)
				var parsed map[string]any
				if err := json.Unmarshal(raw, &parsed); err != nil {
					t.Fatalf("unmarshal anthropic payload: %v", err)
				}
				payloads = append(payloads, parsed)
				sse := "event: message_start\ndata: {\"message\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n" +
					"event: content_block_start\ndata: {\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"ok\"}}\n\n" +
					"event: content_block_stop\ndata: {\"index\":0}\n\n" +
					"event: message_delta\ndata: {\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n"
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(sse))}, nil
			})},
		}

		for _, m0Body := range []string{"checkpoint-v1", "checkpoint-v2"} {
			proj := renderProjectedMessages(envHeader, m0Body, "", 2, nil, []SequencedMessage{
				{Seq: 3, Msg: textMessage(model.RoleAssistant, "ack")},
				{Seq: 4, Msg: textMessage(model.RoleUser, "next")},
			})
			wire := (&OutboundCall{Messages: proj}).WireMessages()
			if _, err := antClient.Stream(ctx, model.Request{
				Model:    "claude-sonnet-4-6",
				System:   "sys",
				Tools:    BuiltInToolDefs(),
				Messages: wire,
			}, nil); err != nil {
				t.Fatalf("AnthropicClient.Stream: %v", err)
			}
		}

		for idx, p := range payloads {
			rawJSON, _ := json.Marshal(p)
			if got := strings.Count(string(rawJSON), `"cache_control"`); got != 4 {
				t.Fatalf("payload %d cache_control count = %d, want 4:\n%s", idx, got, rawJSON)
			}
			msgs := p["messages"].([]any)
			m0Content := msgs[0].(map[string]any)["content"].([]any)
			if len(m0Content) != 2 {
				t.Fatalf("payload %d expected 2 content blocks in messages[0], got %d", idx, len(m0Content))
			}
			blk0, blk1 := m0Content[0].(map[string]any), m0Content[1].(map[string]any)
			// With a system breakpoint covering system+tools, the two explicit m[0]
			// pins (<session_env> and <context_checkpoint>) both fit: system + both
			// m[0] blocks + rolling tail = 4. Pinning <session_env> separately keeps
			// it cached even when the checkpoint text is rewritten.
			if blk0["cache_control"] == nil {
				t.Fatalf("payload %d expected cached <session_env> at content[0], got %+v", idx, blk0)
			}
			if blk1["cache_control"] == nil {
				t.Fatalf("payload %d expected cached <context_checkpoint> at content[1], got %+v", idx, blk1)
			}
		}
	})

	t.Run("OpenAI keeps <session_env> as exact leading user prefix across checkpoint rewrites", func(t *testing.T) {
		var userMsg0 []string
		oaiClient := &model.OpenAIClient{
			APIKey:  "sk-oai-test",
			BaseURL: "https://openai.example/v1",
			HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				raw, _ := io.ReadAll(r.Body)
				var parsed struct {
					Messages []struct {
						Role    string `json:"role"`
						Content string `json:"content"`
					} `json:"messages"`
				}
				if err := json.Unmarshal(raw, &parsed); err != nil {
					t.Fatalf("unmarshal openai payload: %v", err)
				}
				userMsg0 = append(userMsg0, parsed.Messages[1].Content)
				sse := "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(sse))}, nil
			})},
		}

		for _, m0Body := range []string{"checkpoint-v1", "checkpoint-v2"} {
			proj := renderProjectedMessages(envHeader, m0Body, "", 2, nil, []SequencedMessage{
				{Seq: 3, Msg: textMessage(model.RoleUser, "next")},
			})
			if _, err := oaiClient.Stream(ctx, model.Request{
				Model:    "gpt-5.4",
				System:   "sys",
				Messages: (&OutboundCall{Messages: proj}).WireMessages(),
			}, nil); err != nil {
				t.Fatalf("OpenAIClient.Stream: %v", err)
			}
		}
		for idx, content := range userMsg0 {
			if !strings.HasPrefix(content, envHeader+"<context_checkpoint>\n") {
				t.Fatalf("OpenAI request %d lost leading <session_env> prefix:\n%s", idx, content)
			}
		}
	})
}
func TestClassifyPassOneMebibyteWindowDoesNotCompactAt161804(t *testing.T) {
	policy := normalizeContextPolicy(ContextPolicy{ContextWindowTokens: 1_048_576}, "some-1m-model")
	if policy.ContextWindowTokens != 1_048_576 {
		t.Fatalf("window = %d, want 1048576", policy.ContextWindowTokens)
	}
	if got := classifyPass(policy, 161_804, false, "", false, false); got != PassSteadyHit {
		t.Fatalf("161804 tokens on a 1Mi window classified as %s, want steady_hit (no compact)", got)
	}
}

func TestClassifyPass200KWindowCompactsSoftDeltaAt161804(t *testing.T) {
	policy := normalizeContextPolicy(ContextPolicy{ContextWindowTokens: 200_000}, "")
	if policy.softTokens != 150_000 {
		t.Fatalf("softTokens = %d, want 150000 (75%% of 200K)", policy.softTokens)
	}
	// First soft touch (no m[0] yet) must route to PassSoftDelta, not a giant HardFold.
	if got := classifyPass(policy, 161_804, false, "", false, false); got != PassSoftDelta {
		t.Fatalf("161804 tokens on a 200K window classified as %s, want soft_delta", got)
	}
	// At/over the force watermark a HardFold is still correct.
	if got := classifyPass(policy, policy.forceTokens, false, "", false, false); got != PassHardFold {
		t.Fatalf("force watermark classified as %s, want hard_fold", got)
	}
	if got := classifyPass(policy, policy.forceTokens-1, true, "delta", false, false); got != PassSoftDelta {
		t.Fatalf("just below force with m[0] classified as %s, want soft_delta", got)
	}
}

func TestEstimateCallTokensWithToolsCountsSchemaBytes(t *testing.T) {
	tools := []model.ToolDef{
		{Name: "run_code", Description: strings.Repeat("d", 400), Parameters: map[string]any{"type": "object", "properties": map[string]any{"code": map[string]any{"type": "string"}}}},
	}
	msgs := []SequencedMessage{{Seq: 1, Msg: textMessage(model.RoleUser, "hello")}}
	without := estimateCallTokensWith("sys", msgs, nil)
	withTools := estimateCallTokensWithTools("sys", msgs, tools, nil)
	encoded, err := json.Marshal(tools[0])
	if err != nil {
		t.Fatalf("marshal tool: %v", err)
	}
	wantDelta := int64((len(encoded) + 3) / 4)
	if got := withTools - without; got != wantDelta {
		t.Fatalf("tools token delta = %d, want %d ((%d bytes+3)/4)", got, wantDelta, len(encoded))
	}
	if withTools <= without {
		t.Fatalf("tools must increase estimate: without=%d with=%d", without, withTools)
	}
}
func TestChunkSliceForSummaryCapsInputTokens(t *testing.T) {
	var slice []SequencedMessage
	for i := 1; i <= 10; i++ {
		slice = append(slice, SequencedMessage{Seq: i, Msg: textMessage(model.RoleUser, strings.Repeat("a", 20_000))})
	}
	chunks := chunkSliceForSummary(slice, nil)
	if len(chunks) < 2 {
		t.Fatalf("expected sharding into multiple chunks, got %d", len(chunks))
	}
	var total int
	for _, chunk := range chunks {
		var tokens int64
		for _, entry := range chunk {
			tokens += estimateMessageTokensWith(entry.Msg, nil, nil)
			total++
		}
		if tokens > maxSummarizerInputTokens {
			t.Fatalf("chunk tokens = %d, want <= %d", tokens, maxSummarizerInputTokens)
		}
	}
	if total != len(slice) {
		t.Fatalf("chunked messages = %d, want %d (order-preserving partition)", total, len(slice))
	}
	// Small slices stay a single chunk so existing summarizer call counts hold.
	small := []SequencedMessage{{Seq: 1, Msg: textMessage(model.RoleUser, "tiny")}}
	if got := chunkSliceForSummary(small, nil); len(got) != 1 {
		t.Fatalf("small slice chunks = %d, want 1", len(got))
	}
}

// Regression — an opportunistic PassHardFold (CacheTTL expiry, model switch, oversized
// m[1]) must not evict uncovered raw history while the prompt still fits the soft
// watermark. On a large window the raw tail after m[1] can be far larger than
// ProtectedTailTokens; evicting it there burns summarizer calls and summarizes history
// the watermark never asked to drop.
func TestCompactionOpportunisticFoldBelowSoftWatermarkKeepsRawHistory(t *testing.T) {
	ctx := context.Background()
	const (
		windowTokens  = int64(20_000)
		softTokens    = int64(15_000) // 0.75 × window
		forceTokens   = int64(17_000) // 0.85 × window
		protectedTail = int64(1_000)
	)

	type foldFixture struct {
		cm       *ContextManager
		client   *compactionModelClient
		messages []SequencedMessage
		add      func(model.Role, string, int64) SequencedMessage
		run      func(expired bool) *OutboundCall
	}

	setup := func(t *testing.T) *foldFixture {
		t.Helper()
		client := &compactionModelClient{
			provider: "anthropic",
			summaryResponses: []compactionResponder{
				testCompartmentResponse(80, "## Goals\n- C1 baseline", "- C1 P2", "C1.", "c1", model.Usage{InputTokens: 40, OutputTokens: 10}),
				testCompartmentResponse(75, "## Key Decisions\n- C2 pending delta", "- C2 P2", "C2.", "c2", model.Usage{InputTokens: 45, OutputTokens: 12}),
				testCompartmentResponse(70, "## Verification Status\n- C3 evicted tail", "- C3 P2", "C3.", "c3", model.Usage{InputTokens: 50, OutputTokens: 14}),
			},
		}
		cm := NewContextManager(
			ContextPolicy{
				ContextWindowTokens: windowTokens,
				SoftThresholdRatio:  0.75,
				ForceThresholdRatio: 0.85,
				ProtectedTailTokens: protectedTail,
				CacheTTL:            5 * time.Minute,
			},
			func() (model.Client, string, string) { return client, "claude-test", "" },
			nil,
			nil,
		)
		f := &foldFixture{cm: cm, client: client}
		seq := 0
		f.add = func(role model.Role, prefix string, tokens int64) SequencedMessage {
			seq++
			entry := SequencedMessage{Seq: seq, Msg: textMessage(role, padCompactionTokens(prefix, tokens))}
			f.messages = append(f.messages, entry)
			return entry
		}
		f.run = func(expired bool) *OutboundCall {
			t.Helper()
			call := &OutboundCall{
				Turn:           seq,
				Model:          "claude-test",
				System:         "system",
				Messages:       CloneSequencedMessages(f.messages),
				LastResponseAt: time.Now(),
			}
			if expired {
				call.LastResponseAt = time.Now().Add(-10 * time.Minute)
			}
			if err := cm.BeforeModelCall(ctx, call); err != nil {
				t.Fatalf("BeforeModelCall(expired=%v): %v", expired, err)
			}
			return call
		}
		return f
	}

	// projectedTotal is the calibrated-token-estimate input BeforeModelCall classifies:
	// the projection of the current m[0]/m[1] plus the uncovered raw tail.
	projectedTotal := func(f *foldFixture) int64 {
		policy := normalizeContextPolicy(f.cm.contextPolicy(), "claude-test")
		m0Body, _, _ := RenderDecayedBaselineWithEstimator(f.cm.m0Compartments, policy.HistoryBudgetTokens, policy.TokenEstimator)
		m1Body := RenderDeltaCompartments(f.cm.m1Compartments)
		projected := renderProjectedMessages(f.cm.sessionEnvHeader, m0Body, m1Body, f.cm.coveredThroughSeq, f.cm.frozenArchiveText, f.messages)
		return estimateCallTokensWith("system", projected, policy.TokenEstimator)
	}

	// seedM0AndM1 drives the fixture to the regression starting state: m[0] = C1 and a
	// non-empty m[1] = C2, with a protected raw tail already on the wire.
	seedM0AndM1 := func(t *testing.T, f *foldFixture) (m1EndSeq int) {
		t.Helper()
		f.add(model.RoleUser, "turn-1-seed", 8_500)
		f.add(model.RoleAssistant, "turn-1-reply", 7_500)
		f.run(false) // first soft touch with no m[0]: HardFold mints C1
		if got := len(f.client.snapshotSummaryRequests()); got != 1 {
			t.Fatalf("expected 1 summarizer call minting C1, got %d", got)
		}
		if len(f.cm.m0Compartments) != 1 || len(f.cm.m1Compartments) != 0 {
			t.Fatalf("expected m[0]=[C1] and empty m[1], got m0=%+v m1=%+v", f.cm.m0Compartments, f.cm.m1Compartments)
		}

		f.add(model.RoleUser, "turn-2-soft-delta", 8_000)
		f.run(false) // above soft with m[0] present: SoftDelta mints C2 into m[1]
		if got := len(f.client.snapshotSummaryRequests()); got != 2 {
			t.Fatalf("expected 2 summarizer calls after SoftDelta, got %d", got)
		}
		if len(f.cm.m1Compartments) != 1 {
			t.Fatalf("expected 1 pending m[1] compartment, got %+v", f.cm.m1Compartments)
		}
		m1EndSeq = f.cm.m1Compartments[0].EndSeq
		if f.cm.coveredThroughSeq != m1EndSeq {
			t.Fatalf("coveredThroughSeq = %d, want m[1].EndSeq = %d", f.cm.coveredThroughSeq, m1EndSeq)
		}
		return m1EndSeq
	}

	t.Run("CacheTTL expiry below the soft watermark folds m[1] with zero LLM calls and keeps raw history", func(t *testing.T) {
		f := setup(t)
		m1EndSeq := seedM0AndM1(t, f)

		// Raw history after m[1] keeps growing while the prompt stays under the soft watermark.
		f.add(model.RoleAssistant, "turn-2-reply", 1_200)
		f.add(model.RoleUser, "turn-3-raw", 1_200)
		f.run(false)
		f.add(model.RoleAssistant, "turn-3-reply", 1_200)
		f.add(model.RoleUser, "turn-4-live", 40)
		if got := len(f.client.snapshotSummaryRequests()); got != 2 {
			t.Fatalf("expected no compaction while under the soft watermark, got %d summarizer calls", got)
		}

		var uncovered []SequencedMessage
		var uncoveredTokens int64
		for _, entry := range f.messages {
			if entry.Seq > m1EndSeq {
				uncovered = append(uncovered, entry)
				uncoveredTokens += estimateMessageTokens(entry.Msg, nil)
			}
		}
		if uncoveredTokens <= protectedTail {
			t.Fatalf("regression premise: uncovered raw tokens = %d must exceed ProtectedTailTokens = %d", uncoveredTokens, protectedTail)
		}

		if total := projectedTotal(f); total >= softTokens {
			t.Fatalf("regression premise: estimatedTotal = %d must stay below softTokens = %d", total, softTokens)
		}
		outbound := f.run(true) // CacheTTL expired: PassHardFold while estimatedTotal < softTokens
		if got := len(f.client.snapshotSummaryRequests()); got != 2 {
			t.Fatalf("expected ZERO additional summarizer calls on opportunistic fold, got %d total", got)
		}
		if len(f.cm.m1Compartments) != 0 {
			t.Fatalf("expected m[1] folded away, got %+v", f.cm.m1Compartments)
		}
		if len(f.cm.m0Compartments) != 2 {
			t.Fatalf("expected m[0] to hold C1+C2 after the fold, got %+v", f.cm.m0Compartments)
		}
		if f.cm.coveredThroughSeq != m1EndSeq {
			t.Fatalf("coveredThroughSeq = %d, want it pinned at m[1].EndSeq = %d (raw history must stay uncovered)", f.cm.coveredThroughSeq, m1EndSeq)
		}

		if len(outbound.Messages) != 1+len(uncovered) {
			t.Fatalf("expected [m0] + %d raw messages, got %d messages", len(uncovered), len(outbound.Messages))
		}
		var checkpoint string
		for _, blk := range outbound.Messages[0].Msg.Blocks {
			if strings.Contains(blk.Text, "<context_checkpoint>") {
				checkpoint = blk.Text
			}
		}
		if !strings.Contains(checkpoint, "### [C1 ·") || !strings.Contains(checkpoint, "C1 baseline") ||
			!strings.Contains(checkpoint, "### [C2 ·") || !strings.Contains(checkpoint, "C2 pending delta") {
			t.Fatalf("expected consolidated m[0] containing C1 and C2, got:\n%s", checkpoint)
		}
		for _, entry := range outbound.Messages {
			if strings.Contains(extractText(entry.Msg), "<context_delta>") {
				t.Fatalf("expected no <context_delta> after the fold, got:\n%s", extractText(entry.Msg))
			}
		}

		var gotTail, wantTail []string
		for _, entry := range outbound.Messages[1:] {
			gotTail = append(gotTail, extractText(entry.Msg))
		}
		for _, entry := range uncovered {
			wantTail = append(wantTail, extractText(entry.Msg))
		}
		if !slices.Equal(gotTail, wantTail) {
			t.Fatalf("uncovered raw history was not preserved verbatim:\ngot  = %d messages %v\nwant = %d messages %v",
				len(gotTail), truncateCompactionTexts(gotTail), len(wantTail), truncateCompactionTexts(wantTail))
		}
	})

	t.Run("CacheTTL expiry at/above the soft watermark still evicts uncovered raw history", func(t *testing.T) {
		f := setup(t)
		_ = seedM0AndM1(t, f)

		f.add(model.RoleAssistant, "turn-2-reply", 1_200)
		f.add(model.RoleUser, "turn-3-raw", 1_200)
		f.run(false)
		f.add(model.RoleAssistant, "turn-3-reply", 1_200)
		coveredBefore := f.cm.coveredThroughSeq

		f.add(model.RoleAssistant, "turn-4-bulky", 4_400)
		f.add(model.RoleUser, "turn-5-live", 40)
		if total := projectedTotal(f); total < softTokens || total >= forceTokens {
			t.Fatalf("expected estimatedTotal in [softTokens, forceTokens), got %d (soft=%d force=%d)", total, softTokens, forceTokens)
		}
		outbound := f.run(true)
		if got := len(f.client.snapshotSummaryRequests()); got != 3 {
			t.Fatalf("expected 1 new summarizer call when the hard pass runs at/above the soft watermark, got %d total", got)
		}
		if f.cm.coveredThroughSeq <= coveredBefore {
			t.Fatalf("expected coveredThroughSeq to advance past %d on eviction, got %d", coveredBefore, f.cm.coveredThroughSeq)
		}
		if len(f.cm.m1Compartments) != 0 || len(f.cm.m0Compartments) != 3 {
			t.Fatalf("expected m[0]=[C1,C2,C3] and empty m[1], got m0=%+v m1=%+v", f.cm.m0Compartments, f.cm.m1Compartments)
		}

		var tail []string
		for _, entry := range outbound.Messages[1:] {
			tail = append(tail, extractText(entry.Msg))
		}
		if len(tail) != 2 || !strings.HasPrefix(tail[0], "turn-4-bulky") || !strings.HasPrefix(tail[1], "turn-5-live") {
			t.Fatalf("expected only the protected tail [turn-4-bulky, turn-5-live] on the wire, got %v", truncateCompactionTexts(tail))
		}
	})
}

func truncateCompactionTexts(texts []string) []string {
	out := make([]string, len(texts))
	for i, text := range texts {
		if len(text) > 40 {
			text = text[:40] + "…"
		}
		out[i] = text
	}
	return out
}
