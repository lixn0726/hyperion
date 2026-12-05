package hyperion

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"hyperion/model"
)

type scriptedThinkingTurn struct {
	deltas []model.StreamEvent
	resp   model.Response
	delay  time.Duration
}

type scriptedThinkingClient struct {
	mu       sync.Mutex
	provider string
	turns    []scriptedThinkingTurn
	reqs     []model.Request
	idx      int
}

func (c *scriptedThinkingClient) Provider() string {
	if c.provider != "" {
		return c.provider
	}
	return "anthropic"
}

func (c *scriptedThinkingClient) Stream(ctx context.Context, req model.Request, onEvent func(model.StreamEvent)) (model.Response, error) {
	c.mu.Lock()
	clonedReq := req
	clonedReq.Messages = cloneModelMessages(req.Messages)
	c.reqs = append(c.reqs, clonedReq)
	var step scriptedThinkingTurn
	if c.idx < len(c.turns) {
		step = c.turns[c.idx]
		c.idx++
	}
	c.mu.Unlock()

	if step.delay > 0 {
		select {
		case <-time.After(step.delay):
		case <-ctx.Done():
			return model.Response{}, ctx.Err()
		}
	}
	for _, ev := range step.deltas {
		if onEvent != nil {
			onEvent(ev)
		}
	}
	return step.resp, nil
}

func (c *scriptedThinkingClient) requests() []model.Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]model.Request, len(c.reqs))
	copy(out, c.reqs)
	return out
}

type noopExecSandbox struct{}

func (noopExecSandbox) Spec() SandboxSpec {
	return SandboxSpec{Name: "stub", Language: "typescript", Filesystem: FilesystemWorkspaceRW}
}

func (noopExecSandbox) Exec(_ context.Context, _ ExecRequest, _ func(StreamChunk)) (ExecResult, error) {
	return ExecResult{Stdout: "sandbox-ok\n", ExitCode: 0, Duration: 2 * time.Millisecond}, nil
}

func (noopExecSandbox) Close(context.Context) error { return nil }

func TestBlockThinkingPreservedAcrossToolTurnsAndResumeWithoutLeakage(t *testing.T) {
	workDir := t.TempDir()
	traceDir := t.TempDir()

	plainThinkingWithSecret := "inspecting auth token sk-ant-secret1234567890abcdef before tool call"
	redactedOpaquePayload := "opaque sk-ant-never-mutate-ciphertext=="
	step2Thinking := "synthesizing final result privately"

	client := &scriptedThinkingClient{
		provider: "anthropic",
		turns: []scriptedThinkingTurn{
			{
				deltas: []model.StreamEvent{
					{Kind: model.StreamThinkingDelta, Text: "inspecting auth token "},
					{Kind: model.StreamThinkingDelta, Text: "before tool call"},
				},
				resp: model.Response{
					StopReason: "tool_use",
					Usage:      model.Usage{InputTokens: 100, OutputTokens: 40},
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{Kind: model.BlockThinking, Text: plainThinkingWithSecret, Signature: "sig-step-1"},
							{Kind: model.BlockThinking, Text: redactedOpaquePayload, Redacted: true},
							{Kind: model.BlockToolCall, ID: "call_1", Name: "run_code", Input: json.RawMessage(`{"intent":"check workspace","code":"console.log(1)"}`)},
						},
					},
				},
			},
			{
				deltas: []model.StreamEvent{
					{Kind: model.StreamThinkingDelta, Text: step2Thinking},
					{Kind: model.StreamTextDelta, Text: "Final visible "},
					{Kind: model.StreamTextDelta, Text: "answer."},
				},
				resp: model.Response{
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 160, OutputTokens: 35},
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{Kind: model.BlockThinking, Text: step2Thinking, Signature: "sig-step-2"},
							{Kind: model.BlockText, Text: "Final visible answer."},
						},
					},
				},
			},
		},
	}

	sess, err := NewSession(client, noopExecSandbox{}, Config{
		Model:    "claude-sonnet-4-5",
		WorkDir:  workDir,
		TraceDir: traceDir,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	var textDeltas, thinkingDeltas strings.Builder
	res, err := sess.RunTurn(context.Background(), "check status", func(ev Event) {
		switch ev.Kind {
		case EventTextDelta:
			textDeltas.WriteString(ev.Text)
		case EventThinkingDelta:
			thinkingDeltas.WriteString(ev.Text)
		}
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	if res.Reply != "Final visible answer." {
		t.Fatalf("TurnResult.Reply = %q, want pure text without thinking", res.Reply)
	}
	if textDeltas.String() != "Final visible answer." {
		t.Fatalf("EventTextDelta stream = %q, want pure text without thinking", textDeltas.String())
	}
	if !strings.Contains(thinkingDeltas.String(), step2Thinking) {
		t.Fatalf("expected EventThinkingDelta to carry streamed thinking, got %q", thinkingDeltas.String())
	}

	// Verify active-session outbound request #2 preserves step 1's BlockThinking byte-identically.
	reqs := client.requests()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 LLM requests, got %d", len(reqs))
	}
	assistantStep1 := reqs[1].Messages[1]
	if assistantStep1.Role != model.RoleAssistant || len(assistantStep1.Blocks) != 3 {
		t.Fatalf("unexpected outbound assistant step 1 message: %+v", assistantStep1)
	}
	if assistantStep1.Blocks[0].Kind != model.BlockThinking ||
		assistantStep1.Blocks[0].Text != plainThinkingWithSecret ||
		assistantStep1.Blocks[0].Signature != "sig-step-1" ||
		assistantStep1.Blocks[0].Redacted {
		t.Fatalf("step 1 plain thinking mutated in active session: %+v", assistantStep1.Blocks[0])
	}
	if assistantStep1.Blocks[1].Kind != model.BlockThinking ||
		assistantStep1.Blocks[1].Text != redactedOpaquePayload ||
		!assistantStep1.Blocks[1].Redacted {
		t.Fatalf("step 1 redacted thinking mutated in active session: %+v", assistantStep1.Blocks[1])
	}

	sessionID := sess.SessionID()
	traceFile := sess.TraceFile()
	if err := sess.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Verify trace.jsonl scrubbed !Redacted thinking text while leaving Redacted payload & Signature intact.
	rawTrace, err := os.ReadFile(traceFile)
	if err != nil {
		t.Fatalf("read trace.jsonl: %v", err)
	}
	traceText := string(rawTrace)
	if strings.Contains(traceText, "sk-ant-secret1234567890abcdef") {
		t.Fatalf("plain thinking secret leaked into trace.jsonl")
	}
	if !strings.Contains(traceText, redactedOpaquePayload) {
		t.Fatalf("redacted thinking opaque payload was altered in trace.jsonl")
	}
	if !strings.Contains(traceText, `"signature":"sig-step-1"`) || !strings.Contains(traceText, `"redacted":true`) {
		t.Fatalf("trace.jsonl missing signature/redacted fields: %s", traceText)
	}

	// Verify LoadTrace restores BlockThinking, Signature, and Redacted losslessly.
	loaded, err := LoadTrace(traceDir, sessionID)
	if err != nil {
		t.Fatalf("LoadTrace: %v", err)
	}
	if len(loaded.Messages) != 4 {
		t.Fatalf("loaded.Messages len = %d, want 4", len(loaded.Messages))
	}
	reloadedStep1 := loaded.Messages[1]
	if reloadedStep1.Blocks[0].Kind != model.BlockThinking ||
		reloadedStep1.Blocks[0].Signature != "sig-step-1" ||
		reloadedStep1.Blocks[0].Redacted ||
		strings.Contains(reloadedStep1.Blocks[0].Text, "sk-ant-secret1234567890abcdef") {
		t.Fatalf("reloaded plain thinking mismatch: %+v", reloadedStep1.Blocks[0])
	}
	if reloadedStep1.Blocks[1].Kind != model.BlockThinking ||
		reloadedStep1.Blocks[1].Text != redactedOpaquePayload ||
		!reloadedStep1.Blocks[1].Redacted {
		t.Fatalf("reloaded redacted thinking mismatch: %+v", reloadedStep1.Blocks[1])
	}
	reloadedStep2 := loaded.Messages[3]
	if reloadedStep2.Blocks[0].Kind != model.BlockThinking ||
		reloadedStep2.Blocks[0].Text != step2Thinking ||
		reloadedStep2.Blocks[0].Signature != "sig-step-2" {
		t.Fatalf("reloaded step 2 thinking mismatch: %+v", reloadedStep2.Blocks[0])
	}

	// Verify ResumeSession forwards restored BlockThinking verbatim to the next turn.
	resumeClient := &scriptedThinkingClient{
		provider: "anthropic",
		turns: []scriptedThinkingTurn{
			{
				resp: model.Response{
					StopReason: "end_turn",
					Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "resumed ok"}}},
				},
			},
		},
	}
	resumed, err := ResumeSession(resumeClient, noopExecSandbox{}, Config{
		WorkDir:  workDir,
		TraceDir: traceDir,
	}, sessionID)
	if err != nil {
		t.Fatalf("ResumeSession: %v", err)
	}
	defer func() { _ = resumed.Close(context.Background()) }()

	if _, err := resumed.RunTurn(context.Background(), "follow up", nil); err != nil {
		t.Fatalf("resumed RunTurn: %v", err)
	}
	resumedReqs := resumeClient.requests()
	if len(resumedReqs) != 1 || len(resumedReqs[0].Messages) != 5 {
		t.Fatalf("unexpected resumed outbound request count/messages: %+v", resumedReqs)
	}
	sentStep1 := resumedReqs[0].Messages[1]
	if sentStep1.Blocks[0].Signature != "sig-step-1" || !sentStep1.Blocks[1].Redacted || sentStep1.Blocks[1].Text != redactedOpaquePayload {
		t.Fatalf("resumed outbound request lost thinking fields: %+v", sentStep1.Blocks)
	}
}

func TestBlockThinkingTokenAccountingCompactionTranscriptAndSearch(t *testing.T) {
	// 1. Token accounting reflects both plain and redacted thinking blocks.
	baseMsg := model.Message{
		Role:   model.RoleAssistant,
		Blocks: []model.Block{{Kind: model.BlockText, Text: "done"}},
	}
	plainThinkingMsg := model.Message{
		Role: model.RoleAssistant,
		Blocks: []model.Block{
			{Kind: model.BlockThinking, Text: strings.Repeat("reasoning ", 80), Signature: "sig"},
			{Kind: model.BlockText, Text: "done"},
		},
	}
	redactedThinkingMsg := model.Message{
		Role: model.RoleAssistant,
		Blocks: []model.Block{
			{Kind: model.BlockThinking, Text: strings.Repeat("A", 800), Redacted: true},
			{Kind: model.BlockText, Text: "done"},
		},
	}

	baseTokens := estimateMessageTokens(baseMsg, nil)
	plainTokens := estimateMessageTokens(plainThinkingMsg, nil)
	redactedTokens := estimateMessageTokens(redactedThinkingMsg, nil)
	if plainTokens <= baseTokens+100 {
		t.Fatalf("plain thinking tokens = %d, expected significantly above base %d", plainTokens, baseTokens)
	}
	if redactedTokens <= baseTokens+100 {
		t.Fatalf("redacted thinking tokens = %d, expected significantly above base %d", redactedTokens, baseTokens)
	}

	var estimatorInputs []string
	customEst := func(text string) int64 {
		estimatorInputs = append(estimatorInputs, text)
		return int64(len(text))
	}
	customPlain := estimateMessageTokensWith(plainThinkingMsg, nil, customEst)
	if customPlain <= int64(len(strings.Repeat("reasoning ", 80))) {
		t.Fatalf("custom estimator did not count plain thinking text: %d", customPlain)
	}
	estimatorInputs = nil
	customRedacted := estimateMessageTokensWith(redactedThinkingMsg, nil, customEst)
	if customRedacted <= int64(len("done"))+16 {
		t.Fatalf("redacted thinking was not counted under custom estimator: %d", customRedacted)
	}
	for _, seen := range estimatorInputs {
		if strings.Contains(seen, "AAAAAAAA") {
			t.Fatalf("opaque redacted ciphertext should not be passed to custom text estimator")
		}
	}

	// 2. Evicted transcript skips BlockThinking and summarizer ignores thinking deltas/blocks.
	thinkingOnlyMarker := "ZYX_PRIVATE_COT_MARKER_9182"
	redactedMarker := "OPAQUE_REDACTED_MARKER_7361"
	visibleFactMarker := "VISIBLE_ACTION_FACT_4410"

	slice := []SequencedMessage{
		{Seq: 1, Msg: model.Message{Role: model.RoleUser, Blocks: []model.Block{{Kind: model.BlockText, Text: "fix bug"}}}},
		{Seq: 2, Msg: model.Message{Role: model.RoleAssistant, Blocks: []model.Block{
			{Kind: model.BlockThinking, Text: "internal thought " + thinkingOnlyMarker, Signature: "sig-x"},
			{Kind: model.BlockThinking, Text: redactedMarker, Redacted: true},
			{Kind: model.BlockText, Text: "patched " + visibleFactMarker},
		}}},
	}
	transcript := formatSliceTranscript(slice, nil)
	if strings.Contains(transcript, thinkingOnlyMarker) || strings.Contains(transcript, redactedMarker) {
		t.Fatalf("formatSliceTranscript leaked BlockThinking into summarizer prompt:\n%s", transcript)
	}
	if !strings.Contains(transcript, visibleFactMarker) {
		t.Fatalf("formatSliceTranscript omitted visible assistant text:\n%s", transcript)
	}

	// 3. Archived message search skips BlockThinking (no redacted blob pollution, still indexes BlockText).
	searchInput := HistorySearchInput{
		Query:             thinkingOnlyMarker,
		CoveredThroughSeq: 2,
		ArchivedMessages:  slice,
	}
	hits, err := SearchSessionHistory(searchInput)
	if err != nil {
		t.Fatalf("SearchSessionHistory(thinking marker): %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("expected 0 search hits for thinking-only marker, got %+v", hits)
	}
	searchInput.Query = redactedMarker
	hits, err = SearchSessionHistory(searchInput)
	if err != nil {
		t.Fatalf("SearchSessionHistory(redacted marker): %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("expected 0 search hits for redacted thinking marker, got %+v", hits)
	}
	searchInput.Query = visibleFactMarker
	hits, err = SearchSessionHistory(searchInput)
	if err != nil {
		t.Fatalf("SearchSessionHistory(visible marker): %v", err)
	}
	if len(hits) != 1 || !strings.Contains(hits[0].Snippet, visibleFactMarker) {
		t.Fatalf("expected archived message hit for visible text, got %+v", hits)
	}
}

func TestFileEditTraceEventRecordedLoadedObservedAndInspected(t *testing.T) {
	workDir := t.TempDir()
	traceDir := t.TempDir()
	targetPath := filepath.Join(workDir, "pkg", "sample.txt")
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(targetPath, []byte("alpha\nbeta\ngamma\n"), 0o644); err != nil {
		t.Fatalf("write sample.txt: %v", err)
	}

	client := &scriptedThinkingClient{
		turns: []scriptedThinkingTurn{
			{
				resp: model.Response{
					StopReason: "tool_use",
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{
								Kind:  model.BlockToolCall,
								ID:    "edit_ok_1",
								Name:  "edit_file",
								Input: json.RawMessage(`{"intent":"Update sample file","path":"pkg/sample.txt","edits":[{"old_text":"alpha","new_text":"ALPHA"},{"old_text":"gamma","new_text":"GAMMA"}]}`),
							},
							{
								Kind:  model.BlockToolCall,
								ID:    "edit_fail_2",
								Name:  "edit_file",
								Input: json.RawMessage(`{"intent":"Try missing edit","path":"pkg/sample.txt","edits":[{"old_text":"does-not-exist","new_text":"x"}]}`),
							},
						},
					},
				},
			},
			{
				resp: model.Response{
					StopReason: "end_turn",
					Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "edited"}}},
				},
			},
		},
	}

	sess, err := NewSession(client, noopExecSandbox{}, Config{
		Model:    "gpt-5",
		WorkDir:  workDir,
		TraceDir: traceDir,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	var observed []TraceObservation
	if tw, ok := sess.trace.(*TraceWriter); ok {
		unsub := tw.AddObserver(func(obs TraceObservation) {
			if obs.EventType == "file_edit" {
				observed = append(observed, obs)
			}
		})
		defer unsub()
	}

	if _, err := sess.RunTurn(context.Background(), "update sample.txt", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	sessionID := sess.SessionID()
	if err := sess.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Only the successful edit_file call should emit file_edit (failed call must not).
	if len(observed) != 1 {
		t.Fatalf("observed file_edit events = %d, want 1", len(observed))
	}
	if observed[0].Turn != 1 || observed[0].Step != 1 || observed[0].Seq != 0 {
		t.Fatalf("unexpected TraceObservation metadata: %+v", observed[0])
	}

	// Verify LoadTrace advances Steps/Turns/UpdatedAt from file_edit alone (zero code_step events).
	loaded, err := LoadTrace(traceDir, sessionID)
	if err != nil {
		t.Fatalf("LoadTrace: %v", err)
	}
	if loaded.Steps != 1 || loaded.Turns != 1 || loaded.UpdatedAt.IsZero() {
		t.Fatalf("loaded trace counters = (turns=%d, steps=%d, updatedAt=%v), want (1, 1, non-zero)", loaded.Turns, loaded.Steps, loaded.UpdatedAt)
	}

	// Verify InspectTrace decodes InspectedEvent.FileEdit accurately.
	insp, err := InspectTrace(traceDir, sessionID)
	if err != nil {
		t.Fatalf("InspectTrace: %v", err)
	}
	var fileEditEvents []InspectedEvent
	for _, ev := range insp.Events {
		if ev.Type == "file_edit" {
			fileEditEvents = append(fileEditEvents, ev)
		}
	}
	if len(fileEditEvents) != 1 || fileEditEvents[0].FileEdit == nil {
		t.Fatalf("expected 1 inspected file_edit event, got %+v", fileEditEvents)
	}
	fe := fileEditEvents[0].FileEdit
	wantContent := "ALPHA\nbeta\nGAMMA\n"
	if fe.Turn != 1 || fe.Step != 1 || fe.ToolUseID != "edit_ok_1" || fe.Path != "pkg/sample.txt" || fe.EditsApplied != 2 || fe.BytesWritten != len(wantContent) {
		t.Fatalf("inspected FileEdit mismatch: %+v", fe)
	}
}

func TestCompartmentTelemetryRecordedScrubbedAndInspected(t *testing.T) {
	workDir := t.TempDir()
	traceDir := t.TempDir()

	summaryJSON := `{"importance":75,"p1":"## Goals\nCompact test\n## Key Decisions\nUse low effort","p2":"Compacted with low effort.","p3":"Compacted test session.","p4":"test compaction telemetry"}`

	client := &scriptedThinkingClient{
		provider: "openai",
		turns: []scriptedThinkingTurn{
			{
				resp: model.Response{
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 120, OutputTokens: 30},
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{Kind: model.BlockThinking, Text: "private chain of thought NEVER_IN_SUMMARY"},
							{Kind: model.BlockText, Text: "turn 1 completed"},
						},
					},
				},
			},
			{
				delay: 15 * time.Millisecond,
				deltas: []model.StreamEvent{
					{Kind: model.StreamThinkingDelta, Text: "summarizer internal reasoning should be ignored"},
					{Kind: model.StreamTextDelta, Text: summaryJSON},
				},
				resp: model.Response{
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 200, OutputTokens: 60},
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{Kind: model.BlockThinking, Text: "summarizer internal reasoning should be ignored"},
							{Kind: model.BlockText, Text: summaryJSON},
						},
					},
				},
			},
		},
	}

	var observedCompartments []Compartment
	sess, err := NewSession(client, noopExecSandbox{}, Config{
		Model:           "devin/swe-2-1",
		ReasoningEffort: "max",
		WorkDir:         workDir,
		TraceDir:        traceDir,
		Context: ContextPolicy{
			ProtectedTailTokens: 1,
			CompartmentObserver: func(seg Compartment) {
				observedCompartments = append(observedCompartments, seg)
			},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	if _, err := sess.RunTurn(context.Background(), "first turn", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	compRes, err := sess.Compact(context.Background())
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if !compRes.Performed {
		t.Fatalf("expected compaction to perform, got %+v", compRes)
	}

	// Verify summarizer call received capped effort ("low") and transcript omitted BlockThinking.
	reqs := client.requests()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 requests (turn + summary), got %d", len(reqs))
	}
	if reqs[1].ReasoningEffort != "low" {
		t.Fatalf("summary ReasoningEffort = %q, want %q", reqs[1].ReasoningEffort, "low")
	}
	if strings.Contains(extractText(reqs[1].Messages[0]), "NEVER_IN_SUMMARY") {
		t.Fatalf("summarizer prompt leaked assistant BlockThinking")
	}

	if len(observedCompartments) != 1 {
		t.Fatalf("observed compartments = %d, want 1", len(observedCompartments))
	}
	seg := observedCompartments[0]
	if seg.Model != "devin/swe-2-1" || seg.ReasoningEffort != "low" || seg.DurationMS < 10 {
		t.Fatalf("compartment telemetry mismatch: model=%q effort=%q duration_ms=%d", seg.Model, seg.ReasoningEffort, seg.DurationMS)
	}

	sessionID := sess.SessionID()
	traceFile := sess.TraceFile()
	if err := sess.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Verify persisted JSONL, LoadTrace, and InspectTrace all preserve Compartment telemetry.
	rawTrace, err := os.ReadFile(traceFile)
	if err != nil {
		t.Fatalf("read trace.jsonl: %v", err)
	}
	if !strings.Contains(string(rawTrace), `"reasoning_effort":"low"`) || !strings.Contains(string(rawTrace), `"duration_ms":`) {
		t.Fatalf("trace.jsonl missing compartment telemetry fields:\n%s", string(rawTrace))
	}

	loaded, err := LoadTrace(traceDir, sessionID)
	if err != nil {
		t.Fatalf("LoadTrace: %v", err)
	}
	if len(loaded.Compartments) != 1 {
		t.Fatalf("loaded compartments = %d, want 1", len(loaded.Compartments))
	}
	if loaded.Compartments[0].Model != "devin/swe-2-1" || loaded.Compartments[0].ReasoningEffort != "low" || loaded.Compartments[0].DurationMS < 10 {
		t.Fatalf("loaded compartment telemetry mismatch: %+v", loaded.Compartments[0])
	}

	insp, err := InspectTrace(traceDir, sessionID)
	if err != nil {
		t.Fatalf("InspectTrace: %v", err)
	}
	var compEv *InspectedEvent
	for i := range insp.Events {
		if insp.Events[i].Type == "compartment" {
			compEv = &insp.Events[i]
			break
		}
	}
	if compEv == nil || compEv.Compartment == nil {
		t.Fatalf("missing compartment event in InspectTrace")
	}
	if compEv.Model != "devin/swe-2-1" || compEv.ReasoningEffort != "low" || compEv.DurationMS < 10 {
		t.Fatalf("InspectedEvent compartment telemetry mismatch: %+v", compEv)
	}

	// Verify TraceWriter.RecordCompartment scrubs secrets in Model and ReasoningEffort.
	scrubTraceDir := t.TempDir()
	tw, err := NewTraceWriter(scrubTraceDir, "scrub-comp", SessionMeta{SessionID: "scrub-comp", Model: "m", WorkDir: workDir})
	if err != nil {
		t.Fatalf("NewTraceWriter: %v", err)
	}
	if err := tw.RecordCompartment(Compartment{
		ID: 1, Turn: 1, StartSeq: 1, EndSeq: 2, Importance: 50,
		P1: "p1", P2: "p2", P3: "p3", P4: "p4",
		DurationMS:      42,
		Model:           "provider/sk-ant-secret9876543210abcdef",
		ReasoningEffort: "Bearer secret_token_value_12345",
	}); err != nil {
		t.Fatalf("RecordCompartment: %v", err)
	}
	scrubFile := tw.FilePath()
	_ = tw.Close()
	scrubbedRaw, err := os.ReadFile(scrubFile)
	if err != nil {
		t.Fatalf("read scrubbed trace: %v", err)
	}
	if strings.Contains(string(scrubbedRaw), "sk-ant-secret9876543210abcdef") || strings.Contains(string(scrubbedRaw), "secret_token_value_12345") {
		t.Fatalf("RecordCompartment leaked secret in model/reasoning_effort: %s", string(scrubbedRaw))
	}
}

func TestBlockThinkingMaxStepsSynthesisExcludesThinkingFromReply(t *testing.T) {
	client := &scriptedThinkingClient{
		turns: []scriptedThinkingTurn{
			{
				resp: model.Response{
					StopReason: "tool_use",
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{Kind: model.BlockToolCall, ID: "c1", Name: "run_code", Input: json.RawMessage(`{"intent":"step","code":"1"}`)},
						},
					},
				},
			},
			{
				deltas: []model.StreamEvent{
					{Kind: model.StreamThinkingDelta, Text: "private synthesis CoT"},
					{Kind: model.StreamTextDelta, Text: "synthesized reply"},
				},
				resp: model.Response{
					StopReason: "end_turn",
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{Kind: model.BlockThinking, Text: "private synthesis CoT", Signature: "sig-synth"},
							{Kind: model.BlockText, Text: "synthesized reply"},
							{Kind: model.BlockToolCall, ID: "c2", Name: "run_code", Input: json.RawMessage(`{"intent":"ignored","code":"2"}`)},
						},
					},
				},
			},
		},
	}

	sess, err := NewSession(client, noopExecSandbox{}, Config{
		Model:                "claude-sonnet-4-5",
		WorkDir:              t.TempDir(),
		MaxSteps:             1,
		SynthesizeOnMaxSteps: true,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	var textStream strings.Builder
	res, err := sess.RunTurn(context.Background(), "work", func(ev Event) {
		if ev.Kind == EventTextDelta {
			textStream.WriteString(ev.Text)
		}
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.StopReason != maxStepsSynthesisStop {
		t.Fatalf("StopReason = %q, want %q", res.StopReason, maxStepsSynthesisStop)
	}
	if res.Reply != "synthesized reply" || textStream.String() != "synthesized reply" {
		t.Fatalf("synthesis leaked thinking: reply=%q stream=%q", res.Reply, textStream.String())
	}
}
