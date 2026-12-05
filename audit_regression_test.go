package hyperion

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hyperion/model"
)

func TestAuditRegression_SessionCloseGuardAndClosedState(t *testing.T) {
	ctx := context.Background()
	enteredExec := make(chan struct{})
	releaseExec := make(chan struct{})

	gatedSbx := &fakeSandbox{
		spec: SandboxSpec{Name: "fake-bun", Language: "typescript"},
		results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				close(enteredExec)
				<-releaseExec
				return ExecResult{Stdout: "ok\n", ExitCode: 0, Duration: time.Millisecond}, nil, nil
			},
		},
	}
	fm := &fakeModel{
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			testToolCallResponse("call-close-guard", "run gated step", `console.log("ok")`, model.Usage{}),
			testTextResponse("turn finished cleanly", model.Usage{}),
		},
	}

	sess, err := NewSession(fm, gatedSbx, Config{
		Model:   "claude-sonnet-4-6",
		WorkDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	turnDone := make(chan error, 1)
	go func() {
		_, runErr := sess.RunTurn(ctx, "execute gated turn", nil)
		turnDone <- runErr
	}()

	<-enteredExec
	if closeErr := sess.Close(ctx); !errors.Is(closeErr, ErrSessionBusy) {
		t.Fatalf("Close while RunTurn in flight = %v, want ErrSessionBusy", closeErr)
	}

	close(releaseExec)
	if runErr := <-turnDone; runErr != nil {
		t.Fatalf("in-flight RunTurn failed: %v", runErr)
	}

	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Close after RunTurn completion failed: %v", err)
	}
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("idempotent second Close failed: %v", err)
	}

	if _, err := sess.RunTurn(ctx, "after close", nil); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("RunTurn after Close = %v, want ErrSessionClosed", err)
	}
	if _, err := sess.Compact(ctx); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("Compact after Close = %v, want ErrSessionClosed", err)
	}
	if err := sess.SetModel(fm, "other-model", ""); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("SetModel after Close = %v, want ErrSessionClosed", err)
	}
}

func TestAuditRegression_ToolNameCollisionsAndTypedSliceSchemaClone(t *testing.T) {
	sbx := &fakeSandbox{spec: SandboxSpec{Name: "fake-bun", Language: "typescript"}}
	fm := &fakeModel{}

	shadowingExt := &recordingExtension{
		extName: "shadower",
		tools:   []model.ToolDef{{Name: runCodeToolName}},
	}
	if _, err := NewSession(fm, sbx, Config{
		Model:      "claude-sonnet-4-6",
		WorkDir:    t.TempDir(),
		Extensions: []Extension{shadowingExt},
	}); err == nil || !strings.Contains(err.Error(), "collides with built-in tool") {
		t.Fatalf("expected built-in tool collision error from NewSession, got %v", err)
	}

	sess, err := NewSession(fm, sbx, Config{
		Model:   "claude-sonnet-4-6",
		WorkDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	if regErr := sess.Extensions().Register(&recordingExtension{
		extName: "shadow-search",
		tools:   []model.ToolDef{{Name: searchHistoryToolName}},
	}); regErr == nil || !strings.Contains(regErr.Error(), "collides with built-in tool") {
		t.Fatalf("expected built-in tool collision error on Register, got %v", regErr)
	}

	extOne := &recordingExtension{
		extName: "ext-one",
		tools: []model.ToolDef{{
			Name: "custom_lookup",
			Parameters: map[string]any{
				"anyOf": []map[string]any{
					{"type": "string"},
					{"type": "integer"},
				},
				"codes": []int{200, 404},
			},
		}},
	}
	if err := sess.Extensions().Register(extOne); err != nil {
		t.Fatalf("Register extOne: %v", err)
	}
	if dupErr := sess.Extensions().Register(&recordingExtension{
		extName: "ext-two",
		tools:   []model.ToolDef{{Name: "custom_lookup"}},
	}); dupErr == nil || !strings.Contains(dupErr.Error(), `collides with extension "ext-one"`) {
		t.Fatalf("expected extension tool collision error, got %v", dupErr)
	}

	snapOne := sess.Extensions().Tools()
	anyOfSlice := snapOne[0].Parameters["anyOf"].([]map[string]any)
	anyOfSlice[0]["type"] = "MUTATED"
	codesSlice := snapOne[0].Parameters["codes"].([]int)
	codesSlice[0] = 999

	snapTwo := sess.Extensions().Tools()
	if gotType := snapTwo[0].Parameters["anyOf"].([]map[string]any)[0]["type"]; gotType != "string" {
		t.Fatalf("[]map[string]any mutated across Tools() snapshots: got %v", gotType)
	}
	if gotCode := snapTwo[0].Parameters["codes"].([]int)[0]; gotCode != 200 {
		t.Fatalf("[]int mutated across Tools() snapshots: got %d", gotCode)
	}
}

func TestAuditRegression_SearchExcludesRolledBackFailedTurnAndOrphanToolCall(t *testing.T) {
	traceRoot := t.TempDir()
	sessionID := "sess-search-rollback"
	tw, err := NewTraceWriter(traceRoot, sessionID, SessionMeta{
		SessionID: sessionID,
		Provider:  "anthropic",
		Model:     "claude-sonnet-4-6",
		WorkDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewTraceWriter: %v", err)
	}

	// Turn 1 succeeds (seq 1..2).
	_ = tw.RecordUserMessage(1, "committed alpha decision", "committed alpha decision")
	_ = tw.RecordAssistantMessage(1, textMessage(model.RoleAssistant, "alpha acknowledged"))
	_ = tw.RecordTurnSummary(1, 0, model.Usage{}, "end_turn", "completed", "")

	// Turn 2 fails before assistant reply (seq 3 rolled back by turn_summary error).
	_ = tw.RecordUserMessage(2, "abortedphantomprompttoken", "abortedphantomprompttoken")
	_ = tw.RecordTurnSummary(2, 0, model.Usage{}, "", "failed", "502 upstream reset")

	// Turn 3 succeeds (seq 4..5), then crashes mid-turn on an unpaired tool_call at EOF (seq 6).
	_ = tw.RecordUserMessage(3, "committed beta decision", "committed beta decision")
	_ = tw.RecordAssistantMessage(3, textMessage(model.RoleAssistant, "beta acknowledged"))
	_ = tw.RecordAssistantMessage(4, toolCallMessage("orphan_tc", runCodeToolName, `{"intent":"orphan","code":"orphancrashtoken"}`))
	if err := tw.Close(); err != nil {
		t.Fatalf("Close TraceWriter: %v", err)
	}

	tracePath := filepath.Join(traceRoot, sessionID, "trace.jsonl")
	hitsAborted, err := SearchSessionHistory(HistorySearchInput{
		Query:             "abortedphantomprompttoken",
		CoveredThroughSeq: 10,
		TraceFile:         tracePath,
	})
	if err != nil {
		t.Fatalf("SearchSessionHistory aborted prompt: %v", err)
	}
	if len(hitsAborted) != 0 {
		t.Fatalf("expected rolled-back failed-turn prompt to be excluded, got %+v", hitsAborted)
	}

	hitsOrphan, err := SearchSessionHistory(HistorySearchInput{
		Query:             "orphancrashtoken",
		CoveredThroughSeq: 10,
		TraceFile:         tracePath,
	})
	if err != nil {
		t.Fatalf("SearchSessionHistory orphan tool_call: %v", err)
	}
	if len(hitsOrphan) != 0 {
		t.Fatalf("expected trailing unpaired crash tool_call to be excluded, got %+v", hitsOrphan)
	}

	hitsCommitted, err := SearchSessionHistory(HistorySearchInput{
		Query:             "committed beta decision",
		CoveredThroughSeq: 10,
		TraceFile:         tracePath,
	})
	if err != nil || len(hitsCommitted) == 0 {
		t.Fatalf("expected committed turn 3 message to remain searchable, hits=%+v err=%v", hitsCommitted, err)
	}
}

func TestAuditRegression_PartialPersistRetryMonotonicIDAndDedupHydration(t *testing.T) {
	ctx := context.Background()
	compactionFailOnce := true
	var persistedCompartments []Compartment
	var persistedCompactions []CompactionRecord

	client := &compactionModelClient{
		summaryResponses: []compactionResponder{
			testCompartmentResponse(75, "## Goals\n- Attempt 1 summary", "- Attempt 1 P2", "Attempt 1.", "attempt 1", model.Usage{}),
			testCompartmentResponse(80, "## Goals\n- Attempt 2 summary", "- Attempt 2 P2", "Attempt 2.", "attempt 2", model.Usage{}),
		},
	}
	cm := NewContextManager(
		ContextPolicy{ContextWindowTokens: 10_000, ProtectedTailTokens: 40},
		func() (model.Client, string, string) { return client, "claude-sonnet-4-6", "" },
		func(rec CompactionRecord) error {
			if compactionFailOnce {
				compactionFailOnce = false
				return os.ErrPermission
			}
			persistedCompactions = append(persistedCompactions, rec)
			return nil
		},
		nil,
	)
	cm.SetRecordCompartment(func(seg Compartment) error {
		persistedCompartments = append(persistedCompartments, seg)
		return nil
	})

	msgs := []SequencedMessage{
		{Seq: 1, Msg: textMessage(model.RoleUser, padCompactionTokens("turn-1-u", 220))},
		{Seq: 2, Msg: textMessage(model.RoleAssistant, padCompactionTokens("turn-1-a", 220))},
		{Seq: 3, Msg: textMessage(model.RoleUser, "tail")},
	}

	if _, err := cm.CompactNow(ctx, 1, msgs); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("expected first CompactNow to fail on recordCompaction, got %v", err)
	}
	res2, err := cm.CompactNow(ctx, 1, msgs)
	if err != nil || !res2.Performed {
		t.Fatalf("expected retry CompactNow to succeed, got res=%+v err=%v", res2, err)
	}
	if len(persistedCompartments) != 2 || persistedCompartments[0].ID != 1 || persistedCompartments[1].ID != 2 {
		t.Fatalf("expected strictly monotonic compartment IDs [1, 2] across partial-failure retry, got %+v", persistedCompartments)
	}

	rehydrated := NewContextManager(ContextPolicy{ContextWindowTokens: 10_000}, nil, nil, nil)
	rehydrated.HydrateFromTrace("", &persistedCompactions[0], persistedCompartments, nil)
	if len(rehydrated.m0Compartments) != 1 || rehydrated.m0Compartments[0].ID != 2 {
		t.Fatalf("expected superseded orphan C1 to be deduplicated in favor of C2 on hydrate, got %+v", rehydrated.m0Compartments)
	}
}
