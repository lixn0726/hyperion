package hyperion

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"hyperion/model"
)

func testTraceSandboxSpec() SandboxSpec {
	return SandboxSpec{
		Name:        "fake-bun",
		Language:    "typescript",
		RuntimeInfo: "Bun fake",
		Network:     "none",
		Filesystem:  "workspace-rw",
	}
}

func testTextResponse(reply string, usage model.Usage) func(model.Request) (model.Response, []model.StreamEvent, error) {
	return func(model.Request) (model.Response, []model.StreamEvent, error) {
		return model.Response{
			Message: model.Message{
				Role:   model.RoleAssistant,
				Blocks: []model.Block{{Kind: model.BlockText, Text: reply}},
			},
			StopReason: "end_turn",
			Usage:      usage,
		}, []model.StreamEvent{{Kind: model.StreamTextDelta, Text: reply}}, nil
	}
}

func testToolCallResponse(id, intent, code string, usage model.Usage) func(model.Request) (model.Response, []model.StreamEvent, error) {
	return func(model.Request) (model.Response, []model.StreamEvent, error) {
		args, _ := json.Marshal(runCodeArgs{Intent: intent, Code: code})
		return model.Response{
			Message: model.Message{
				Role: model.RoleAssistant,
				Blocks: []model.Block{{
					Kind:  model.BlockToolCall,
					ID:    id,
					Name:  runCodeToolName,
					Input: args,
				}},
			},
			StopReason: "tool_use",
			Usage:      usage,
		}, nil, nil
	}
}

type rawTraceRecord struct {
	Type            string `json:"type"`
	Seq             int    `json:"seq"`
	CallSeq         int    `json:"call_seq"`
	Turn            int    `json:"turn"`
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoning_effort"`
	RequestFile     string `json:"request_file"`
	Error           string `json:"error"`
	Version         int    `json:"version"`
}

func readRawTraceRecords(t *testing.T, traceFile string) []rawTraceRecord {
	t.Helper()
	raw, err := os.ReadFile(traceFile)
	if err != nil {
		t.Fatalf("read trace file %s: %v", traceFile, err)
	}
	var records []rawTraceRecord
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec rawTraceRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal trace line %q: %v", line, err)
		}
		records = append(records, rec)
	}
	return records
}

func sequencedMessagesContainText(msgs []SequencedMessage, substr string) bool {
	for _, e := range msgs {
		for _, blk := range e.Msg.Blocks {
			if strings.Contains(blk.Text, substr) {
				return true
			}
		}
	}
	return false
}

func messagesContainText(msgs []model.Message, substr string) bool {
	for _, msg := range msgs {
		for _, blk := range msg.Blocks {
			if strings.Contains(blk.Text, substr) {
				return true
			}
		}
	}
	return false
}

func TestLLMCallNoWriteAmplificationByDefault(t *testing.T) {
	ctx := context.Background()
	spec := testTraceSandboxSpec()

	t.Run("default omits llm_calls files, reconstructs requests, continues call_seq, and rolls back failed prompt", func(t *testing.T) {
		traceRoot := t.TempDir()
		workDir := t.TempDir()
		sessionID := "sess-no-dump"

		sb1 := &fakeSandbox{
			spec: spec,
			results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
				func(ExecRequest) (ExecResult, []StreamChunk, error) {
					return ExecResult{Stdout: "step-output\n", ExitCode: 0}, nil, nil
				},
			},
		}
		cm1 := &fakeModel{
			provider: "anthropic",
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				testToolCallResponse("tc-1", "Run check", `console.log("step-output");`, model.Usage{InputTokens: 10, OutputTokens: 5}),
				testTextResponse("Turn 1 complete.", model.Usage{InputTokens: 20, OutputTokens: 6}),
				testTextResponse("Turn 2 complete.", model.Usage{InputTokens: 25, OutputTokens: 7}),
			},
		}

		sess1, err := NewSession(cm1, sb1, Config{
			Model:           "claude-test",
			ReasoningEffort: "low",
			WorkDir:         workDir,
			TraceDir:        traceRoot,
			SessionID:       sessionID,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		wantSystem := sess1.SystemPrompt()
		wantToolsJSON, err := json.Marshal(sess1.activeTools())
		if err != nil {
			t.Fatalf("marshal wantTools: %v", err)
		}

		if res, err := sess1.RunTurn(ctx, "First prompt", nil); err != nil || res.Steps != 1 {
			t.Fatalf("RunTurn 1: res=%+v err=%v", res, err)
		}
		if res, err := sess1.RunTurn(ctx, "Follow-up prompt", nil); err != nil || res.Reply != "Turn 2 complete." {
			t.Fatalf("RunTurn 2: res=%+v err=%v", res, err)
		}
		traceDir := sess1.TraceDir()
		traceFile := sess1.TraceFile()
		if err := sess1.Close(ctx); err != nil {
			t.Fatalf("sess1.Close: %v", err)
		}

		if _, err := os.Stat(filepath.Join(traceDir, llmCallsDirName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected no llm_calls dir when DumpLLMRequests=false, stat err=%v", err)
		}

		records := readRawTraceRecords(t, traceFile)
		var callSeqs []int
		for _, rec := range records {
			if rec.Type != "llm_call" {
				continue
			}
			callSeqs = append(callSeqs, rec.CallSeq)
			if rec.RequestFile != "" {
				t.Fatalf("expected empty request_file when DumpLLMRequests=false, got %q", rec.RequestFile)
			}
		}
		if !reflect.DeepEqual(callSeqs, []int{1, 2, 3}) {
			t.Fatalf("expected call_seq [1 2 3], got %v", callSeqs)
		}

		insp1, err := InspectTrace(traceRoot, sessionID)
		if err != nil {
			t.Fatalf("InspectTrace 1: %v", err)
		}
		if len(insp1.LLMCalls) != 3 {
			t.Fatalf("expected 3 inspected LLM calls, got %d", len(insp1.LLMCalls))
		}
		wantMsgCounts := []int{1, 3, 5}
		for i, call := range insp1.LLMCalls {
			if call.CallSeq != i+1 {
				t.Fatalf("call[%d].CallSeq = %d, want %d", i, call.CallSeq, i+1)
			}
			if call.Request.System != wantSystem {
				t.Fatalf("call[%d].Request.System mismatch", i)
			}
			gotToolsJSON, err := json.Marshal(call.Request.Tools)
			if err != nil {
				t.Fatalf("marshal call[%d].Request.Tools: %v", i, err)
			}
			if string(gotToolsJSON) != string(wantToolsJSON) {
				t.Fatalf("call[%d].Request.Tools = %s, want %s", i, gotToolsJSON, wantToolsJSON)
			}
			if len(call.Request.Messages) != wantMsgCounts[i] {
				t.Fatalf("call[%d] len(Request.Messages) = %d, want %d", i, len(call.Request.Messages), wantMsgCounts[i])
			}
			if !reflect.DeepEqual(call.Request.Messages, cm1.requests[i].Messages) {
				t.Fatalf("call[%d].Request.Messages mismatch:\ngot:  %+v\nwant: %+v", i, call.Request.Messages, cm1.requests[i].Messages)
			}
		}

		streamErr := errors.New("upstream 503")
		cm2 := &fakeModel{
			provider: "anthropic",
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				testTextResponse("Turn 3 resumed.", model.Usage{InputTokens: 30, OutputTokens: 8}),
				func(model.Request) (model.Response, []model.StreamEvent, error) {
					return model.Response{}, nil, streamErr
				},
				func(req model.Request) (model.Response, []model.StreamEvent, error) {
					if messagesContainText(req.Messages, "Doomed prompt") {
						t.Fatalf("live request after error included rolled-back failed prompt: %+v", req.Messages)
					}
					return model.Response{
						Message: model.Message{
							Role:   model.RoleAssistant,
							Blocks: []model.Block{{Kind: model.BlockText, Text: "Recovered turn."}},
						},
						StopReason: "end_turn",
						Usage:      model.Usage{InputTokens: 35, OutputTokens: 9},
					}, nil, nil
				},
			},
		}

		resumed, err := ResumeSession(cm2, &fakeSandbox{spec: spec}, Config{TraceDir: traceRoot}, sessionID)
		if err != nil {
			t.Fatalf("ResumeSession: %v", err)
		}
		if _, err := resumed.RunTurn(ctx, "Third prompt", nil); err != nil {
			t.Fatalf("RunTurn 3: %v", err)
		}
		if _, err := resumed.RunTurn(ctx, "Doomed prompt", nil); !errors.Is(err, streamErr) {
			t.Fatalf("RunTurn 4 expected %v, got %v", streamErr, err)
		}
		if _, err := resumed.RunTurn(ctx, "Recovery prompt", nil); err != nil {
			t.Fatalf("RunTurn 5: %v", err)
		}
		if err := resumed.Close(ctx); err != nil {
			t.Fatalf("resumed.Close: %v", err)
		}

		insp2, err := InspectTrace(traceRoot, sessionID)
		if err != nil {
			t.Fatalf("InspectTrace 2: %v", err)
		}
		if len(insp2.LLMCalls) != 6 {
			t.Fatalf("expected 6 inspected LLM calls after resume, got %d", len(insp2.LLMCalls))
		}
		for i, call := range insp2.LLMCalls {
			if call.CallSeq != i+1 {
				t.Fatalf("insp2.LLMCalls[%d].CallSeq = %d, want %d", i, call.CallSeq, i+1)
			}
		}

		failedCall := insp2.LLMCalls[4] // call_seq 5
		if !strings.Contains(failedCall.Error, "upstream 503") {
			t.Fatalf("expected failed call error to contain upstream 503, got %q", failedCall.Error)
		}
		if len(failedCall.Request.Messages) == 0 || !strings.Contains(extractText(failedCall.Request.Messages[len(failedCall.Request.Messages)-1]), "Doomed prompt") {
			t.Fatalf("expected failed call reconstructed messages to end with Doomed prompt, got %+v", failedCall.Request.Messages)
		}

		recoveredCall := insp2.LLMCalls[5] // call_seq 6
		if recoveredCall.Error != "" {
			t.Fatalf("expected recovered call error empty, got %q", recoveredCall.Error)
		}
		if messagesContainText(recoveredCall.Request.Messages, "Doomed prompt") {
			t.Fatalf("expected subsequent call to exclude rolled-back prompt, got %+v", recoveredCall.Request.Messages)
		}
		if !messagesContainText(recoveredCall.Request.Messages, "Recovery prompt") {
			t.Fatalf("expected subsequent call to include Recovery prompt, got %+v", recoveredCall.Request.Messages)
		}
	})

	t.Run("DumpLLMRequests true writes and loads llm_calls/call_001.json", func(t *testing.T) {
		traceRoot := t.TempDir()
		sessionID := "sess-with-dump"
		cm := &fakeModel{
			provider: "anthropic",
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				testTextResponse("Dumped ok.", model.Usage{InputTokens: 12, OutputTokens: 4}),
			},
		}
		sess, err := NewSession(cm, &fakeSandbox{spec: spec}, Config{
			Model:           "claude-dump",
			WorkDir:         t.TempDir(),
			TraceDir:        traceRoot,
			SessionID:       sessionID,
			DumpLLMRequests: true,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		if _, err := sess.RunTurn(ctx, "Dump prompt", nil); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		traceDir := sess.TraceDir()
		if err := sess.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}

		callFile := filepath.Join(traceDir, llmCallsDirName, "call_001.json")
		if _, err := os.Stat(callFile); err != nil {
			t.Fatalf("expected %s to exist: %v", callFile, err)
		}

		insp, err := InspectTrace(traceRoot, sessionID)
		if err != nil {
			t.Fatalf("InspectTrace: %v", err)
		}
		if len(insp.LLMCalls) != 1 {
			t.Fatalf("expected 1 LLMCall, got %d", len(insp.LLMCalls))
		}
		if insp.LLMCalls[0].RequestFile != "llm_calls/call_001.json" {
			t.Fatalf("RequestFile = %q, want %q", insp.LLMCalls[0].RequestFile, "llm_calls/call_001.json")
		}
		if !messagesContainText(insp.LLMCalls[0].Request.Messages, "Dump prompt") {
			t.Fatalf("expected loaded Request.Messages to contain Dump prompt, got %+v", insp.LLMCalls[0].Request.Messages)
		}
	})
}

func TestSummarySidecarFastPathAndInvalidation(t *testing.T) {
	ctx := context.Background()
	spec := testTraceSandboxSpec()
	traceRoot := t.TempDir()

	unused, err := NewSession(&fakeModel{provider: "anthropic"}, &fakeSandbox{spec: spec}, Config{
		Model:     "claude-test",
		WorkDir:   t.TempDir(),
		TraceDir:  traceRoot,
		SessionID: "sess-unused-sidecar",
	})
	if err != nil {
		t.Fatalf("NewSession unused: %v", err)
	}
	unusedDir := unused.TraceDir()
	unusedTrace := unused.TraceFile()
	if err := unused.Close(ctx); err != nil {
		t.Fatalf("unused.Close: %v", err)
	}
	if _, err := os.Stat(unusedTrace); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no trace.jsonl for unused session, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(unusedDir, summaryFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no summary.json for unused session, stat err=%v", err)
	}

	sessionID := "sess-sidecar"
	cm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			testTextResponse("Hello!", model.Usage{InputTokens: 40, OutputTokens: 10}),
		},
	}
	sess, err := NewSession(cm, &fakeSandbox{spec: spec}, Config{
		Model:     "claude-test",
		WorkDir:   t.TempDir(),
		TraceDir:  traceRoot,
		SessionID: sessionID,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if _, err := sess.RunTurn(ctx, "Original first prompt", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	traceDir := sess.TraceDir()
	traceFile := sess.TraceFile()
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("sess.Close: %v", err)
	}

	traceStat, err := os.Stat(traceFile)
	if err != nil {
		t.Fatalf("stat trace.jsonl: %v", err)
	}
	summaryPath := filepath.Join(traceDir, summaryFileName)
	rawSummary, err := os.ReadFile(summaryPath)
	if err != nil {
		t.Fatalf("read summary.json: %v", err)
	}
	var sidecar persistedSessionSummary
	if err := json.Unmarshal(rawSummary, &sidecar); err != nil {
		t.Fatalf("unmarshal summary.json: %v", err)
	}
	if sidecar.TraceSize != traceStat.Size() {
		t.Fatalf("sidecar trace_size = %d, want %d", sidecar.TraceSize, traceStat.Size())
	}

	// Prove ListTraces uses the summary.json fast path when trace_size matches trace.jsonl.
	sidecar.FirstPrompt = "Modified via summary sidecar"
	modifiedRaw, err := json.MarshalIndent(sidecar, "", "  ")
	if err != nil {
		t.Fatalf("marshal modified summary: %v", err)
	}
	if err := os.WriteFile(summaryPath, append(modifiedRaw, '\n'), 0o600); err != nil {
		t.Fatalf("write modified summary.json: %v", err)
	}

	fastSummaries, err := ListTraces(traceRoot)
	if err != nil {
		t.Fatalf("ListTraces fast path: %v", err)
	}
	if len(fastSummaries) != 1 || fastSummaries[0].FirstPrompt != "Modified via summary sidecar" {
		t.Fatalf("expected ListTraces to return sidecar fast-path data, got %+v", fastSummaries)
	}

	// Append a new valid turn_summary event (plus a partial crash tail) so trace.jsonl size changes.
	extraLine, err := json.Marshal(turnSummaryEvent{
		Type:       "turn_summary",
		TS:         time.Now().UTC().Format(time.RFC3339Nano),
		Turn:       2,
		Steps:      3,
		Usage:      model.Usage{InputTokens: 5, OutputTokens: 2},
		StopReason: "end_turn",
	})
	if err != nil {
		t.Fatalf("marshal extra event: %v", err)
	}
	f, err := os.OpenFile(traceFile, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open traceFile for append: %v", err)
	}
	if _, err := f.Write(append(extraLine, []byte("\n{\"type\":\"partial_crash")...)); err != nil {
		_ = f.Close()
		t.Fatalf("append to trace.jsonl: %v", err)
	}
	_ = f.Close()

	fallbackSummaries, err := ListTraces(traceRoot)
	if err != nil {
		t.Fatalf("ListTraces fallback: %v", err)
	}
	if len(fallbackSummaries) != 1 {
		t.Fatalf("expected 1 summary after fallback, got %d", len(fallbackSummaries))
	}
	got := fallbackSummaries[0]
	if got.FirstPrompt != "Original first prompt" {
		t.Fatalf("expected fallback FirstPrompt %q, got %q", "Original first prompt", got.FirstPrompt)
	}
	if got.Turns != 2 || got.TotalUsage.InputTokens != 45 || got.TotalUsage.OutputTokens != 12 {
		t.Fatalf("expected fallback summary from trace.jsonl, got %+v", got)
	}
}

func TestWorkspaceBucketsAndLegacyDiscovery(t *testing.T) {
	ctx := context.Background()
	spec := testTraceSandboxSpec()
	tmp := t.TempDir()

	dirA := filepath.Join(tmp, "project-a")
	dirB := filepath.Join(tmp, "project-b")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatalf("mkdir dirA: %v", err)
	}
	if err := os.MkdirAll(dirB, 0o755); err != nil {
		t.Fatalf("mkdir dirB: %v", err)
	}
	linkA := filepath.Join(tmp, "project-a-symlink")
	if err := os.Symlink(dirA, linkA); err != nil {
		t.Fatalf("symlink dirA: %v", err)
	}

	if CanonicalWorkDir("") != "" {
		t.Fatalf("expected CanonicalWorkDir(\"\") to be empty")
	}
	if !SameWorkDir(dirA, linkA) {
		t.Fatalf("expected SameWorkDir(%q, %q) == true", dirA, linkA)
	}
	if SameWorkDir(dirA, dirB) {
		t.Fatalf("expected SameWorkDir(%q, %q) == false", dirA, dirB)
	}
	bucketA := EncodeWorkDirBucket(dirA)
	bucketLinkA := EncodeWorkDirBucket(linkA)
	if bucketA == "" || bucketA != bucketLinkA {
		t.Fatalf("expected identical non-empty bucket for real/symlink dir, got %q vs %q", bucketA, bucketLinkA)
	}

	baseRoot := filepath.Join(tmp, "traces")
	if got, want := WorkspaceTraceDir(baseRoot, dirA), filepath.Join(baseRoot, bucketA); got != want {
		t.Fatalf("WorkspaceTraceDir = %q, want %q", got, want)
	}

	createSession := func(traceDir, workDir, sessionID, prompt string) {
		cm := &fakeModel{
			provider: "anthropic",
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				testTextResponse("ok", model.Usage{InputTokens: 5, OutputTokens: 2}),
			},
		}
		sess, err := NewSession(cm, &fakeSandbox{spec: spec}, Config{
			Model:     "claude-test",
			WorkDir:   workDir,
			TraceDir:  traceDir,
			SessionID: sessionID,
		})
		if err != nil {
			t.Fatalf("NewSession(%s): %v", sessionID, err)
		}
		if _, err := sess.RunTurn(ctx, prompt, nil); err != nil {
			t.Fatalf("RunTurn(%s): %v", sessionID, err)
		}
		if err := sess.Close(ctx); err != nil {
			t.Fatalf("Close(%s): %v", sessionID, err)
		}
	}

	// Create in deterministic timestamp order: legacyA (oldest) -> projB -> projA (newest).
	createSession(baseRoot, dirA, "sess-legacy-a", "Legacy A prompt")
	time.Sleep(5 * time.Millisecond)
	createSession(WorkspaceTraceDir(baseRoot, dirB), dirB, "sess-proj-b-1", "Project B prompt")
	time.Sleep(5 * time.Millisecond)
	createSession(WorkspaceTraceDir(baseRoot, dirA), dirA, "sess-proj-a-1", "Project A prompt")

	filtered, err := DiscoverTraces(baseRoot, linkA, false)
	if err != nil {
		t.Fatalf("DiscoverTraces(dirA, false): %v", err)
	}
	if len(filtered) != 2 {
		t.Fatalf("expected 2 dirA sessions (bucket + legacy), got %d: %+v", len(filtered), filtered)
	}
	if filtered[0].SessionID != "sess-proj-a-1" || filtered[1].SessionID != "sess-legacy-a" {
		t.Fatalf("unexpected filtered discovery order/items: %+v", filtered)
	}

	allLocs, err := DiscoverTraces(baseRoot, dirA, true)
	if err != nil {
		t.Fatalf("DiscoverTraces(dirA, true): %v", err)
	}
	if len(allLocs) != 3 {
		t.Fatalf("expected 3 total sessions, got %d", len(allLocs))
	}
	wantOrder := []string{"sess-proj-a-1", "sess-proj-b-1", "sess-legacy-a"}
	for i, wantID := range wantOrder {
		if allLocs[i].SessionID != wantID {
			t.Fatalf("allLocs[%d].SessionID = %q, want %q", i, allLocs[i].SessionID, wantID)
		}
	}

	latest, err := FindTraceLocation(baseRoot, dirA, "latest")
	if err != nil {
		t.Fatalf("FindTraceLocation(latest): %v", err)
	}
	if latest.SessionID != "sess-proj-a-1" {
		t.Fatalf("latest.SessionID = %q, want sess-proj-a-1", latest.SessionID)
	}

	crossBucket, err := FindTraceLocation(baseRoot, dirA, "sess-proj-b")
	if err != nil {
		t.Fatalf("FindTraceLocation(sess-proj-b): %v", err)
	}
	if crossBucket.SessionID != "sess-proj-b-1" {
		t.Fatalf("crossBucket.SessionID = %q, want sess-proj-b-1", crossBucket.SessionID)
	}

	if _, err := FindTraceLocation(baseRoot, dirA, "sess-"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguous prefix error, got %v", err)
	}
}

func TestTraceSeqAndCompactionReplay(t *testing.T) {
	ctx := context.Background()
	spec := testTraceSandboxSpec()

	t.Run("seq persistence, partial compaction preserving tool pairing, and retain-none compaction", func(t *testing.T) {
		traceRoot := t.TempDir()
		workDir := t.TempDir()
		sessionID := "sess-compaction"

		// Turn 1: user(1), assistant(2)
		cm1 := &fakeModel{
			provider: "anthropic",
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				testTextResponse("Turn 1 reply", model.Usage{InputTokens: 10, OutputTokens: 5}),
			},
		}
		sess1, err := NewSession(cm1, &fakeSandbox{spec: spec}, Config{
			Model:     "claude-test",
			WorkDir:   workDir,
			TraceDir:  traceRoot,
			SessionID: sessionID,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		if _, err := sess1.RunTurn(ctx, "Turn 1 prompt", nil); err != nil {
			t.Fatalf("RunTurn 1: %v", err)
		}
		traceFile := sess1.TraceFile()
		if err := sess1.Close(ctx); err != nil {
			t.Fatalf("sess1.Close: %v", err)
		}

		// Turn 2 via ResumeSession: user(3), assistant tool_call(4), tool_results(5), assistant reply(6)
		sb2 := &fakeSandbox{
			spec: spec,
			results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
				func(ExecRequest) (ExecResult, []StreamChunk, error) {
					return ExecResult{Stdout: "tool-ok\n", ExitCode: 0}, nil, nil
				},
			},
		}
		cm2 := &fakeModel{
			provider: "anthropic",
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				testToolCallResponse("tc-keep", "Run kept tool", `console.log("tool-ok");`, model.Usage{InputTokens: 20, OutputTokens: 6}),
				testTextResponse("Turn 2 reply", model.Usage{InputTokens: 30, OutputTokens: 7}),
			},
		}
		sess2, err := ResumeSession(cm2, sb2, Config{TraceDir: traceRoot}, sessionID)
		if err != nil {
			t.Fatalf("ResumeSession 1: %v", err)
		}
		if _, err := sess2.RunTurn(ctx, "Turn 2 prompt", nil); err != nil {
			t.Fatalf("RunTurn 2: %v", err)
		}
		if err := sess2.Close(ctx); err != nil {
			t.Fatalf("sess2.Close: %v", err)
		}

		records := readRawTraceRecords(t, traceFile)
		if len(records) == 0 || records[0].Type != "session_start" || records[0].Version != TraceFormatVersion {
			t.Fatalf("expected session_start with version %d, got %+v", TraceFormatVersion, records)
		}
		var seqPairs []struct {
			typ string
			seq int
		}
		for _, r := range records {
			if r.Type == "user_message" || r.Type == "assistant_message" || r.Type == "tool_results" {
				seqPairs = append(seqPairs, struct {
					typ string
					seq int
				}{r.Type, r.Seq})
			}
		}
		wantTypes := []string{"user_message", "assistant_message", "user_message", "assistant_message", "tool_results", "assistant_message"}
		if len(seqPairs) != len(wantTypes) {
			t.Fatalf("unexpected sequenced event count: got %+v", seqPairs)
		}
		for i, wantType := range wantTypes {
			if seqPairs[i].typ != wantType || seqPairs[i].seq != i+1 {
				t.Fatalf("seqPairs[%d] = %+v, want {%s %d}", i, seqPairs[i], wantType, i+1)
			}
		}

		// Record partial compaction keeping Turn 2 (FirstKeptSeq: 3) plus compaction usage.
		tw, err := OpenTraceWriter(traceRoot, sessionID)
		if err != nil {
			t.Fatalf("OpenTraceWriter: %v", err)
		}
		compUsage1 := model.Usage{InputTokens: 100, OutputTokens: 25}
		if err := tw.RecordCompaction(CompactionRecord{
			Turn:         2,
			Summary:      "Summary of Turn 1",
			FirstKeptSeq: 3,
			TokensBefore: 500,
			Usage:        &compUsage1,
		}); err != nil {
			t.Fatalf("RecordCompaction 1: %v", err)
		}
		if err := tw.Close(); err != nil {
			t.Fatalf("tw.Close: %v", err)
		}

		loaded1, err := LoadTrace(traceRoot, sessionID)
		if err != nil {
			t.Fatalf("LoadTrace after partial compaction: %v", err)
		}
		if loaded1.Version != TraceFormatVersion || loaded1.Compactions != 1 || loaded1.LastSeq != 7 {
			t.Fatalf("unexpected loaded1 metadata: version=%d compactions=%d lastSeq=%d", loaded1.Version, loaded1.Compactions, loaded1.LastSeq)
		}
		wantTotal1 := model.Usage{InputTokens: 160, OutputTokens: 43}
		if loaded1.TotalUsage != wantTotal1 {
			t.Fatalf("loaded1.TotalUsage = %+v, want %+v", loaded1.TotalUsage, wantTotal1)
		}
		// Expected Messages: checkpoint(user), Turn2 user(3), Turn2 assistant tool_call(4), Turn2 tool_results(5), Turn2 assistant reply(6).
		if len(loaded1.Messages) != 5 {
			t.Fatalf("expected 5 compacted messages, got %d: %+v", len(loaded1.Messages), loaded1.Messages)
		}
		if got := extractText(loaded1.Messages[0]); got != FormatCompactionCheckpoint("Summary of Turn 1") {
			t.Fatalf("Messages[0] = %q, want checkpoint", got)
		}
		if got := extractText(loaded1.Messages[1]); !strings.Contains(got, "Turn 2 prompt") {
			t.Fatalf("Messages[1] = %q, want Turn 2 prompt", got)
		}
		if len(loaded1.Messages[2].Blocks) == 0 || loaded1.Messages[2].Blocks[0].Kind != model.BlockToolCall || loaded1.Messages[2].Blocks[0].ID != "tc-keep" {
			t.Fatalf("Messages[2] expected tool_call tc-keep, got %+v", loaded1.Messages[2])
		}
		if len(loaded1.Messages[3].Blocks) == 0 || loaded1.Messages[3].Blocks[0].Kind != model.BlockToolResult || loaded1.Messages[3].Blocks[0].ToolUseID != "tc-keep" {
			t.Fatalf("Messages[3] expected paired tool_result tc-keep, got %+v", loaded1.Messages[3])
		}
		if got := extractText(loaded1.Messages[4]); got != "Turn 2 reply" {
			t.Fatalf("Messages[4] = %q, want Turn 2 reply", got)
		}

		// Record retain-none compaction (FirstKeptSeq: 0), then resume and run Turn 3.
		tw2, err := OpenTraceWriter(traceRoot, sessionID)
		if err != nil {
			t.Fatalf("OpenTraceWriter 2: %v", err)
		}
		compUsage2 := model.Usage{InputTokens: 50, OutputTokens: 15}
		if err := tw2.RecordCompaction(CompactionRecord{
			Turn:         2,
			Summary:      "Full compaction summary",
			FirstKeptSeq: 0,
			Usage:        &compUsage2,
		}); err != nil {
			t.Fatalf("RecordCompaction 2: %v", err)
		}
		if err := tw2.Close(); err != nil {
			t.Fatalf("tw2.Close: %v", err)
		}

		cm3 := &fakeModel{
			provider: "anthropic",
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				func(req model.Request) (model.Response, []model.StreamEvent, error) {
					if len(req.Messages) != 2 {
						t.Fatalf("expected 2 messages [checkpoint, Turn 3 prompt] after retain-none compaction, got %d: %+v", len(req.Messages), req.Messages)
					}
					return model.Response{
						Message: model.Message{
							Role:   model.RoleAssistant,
							Blocks: []model.Block{{Kind: model.BlockText, Text: "Turn 3 reply"}},
						},
						StopReason: "end_turn",
						Usage:      model.Usage{InputTokens: 15, OutputTokens: 4},
					}, nil, nil
				},
			},
		}
		sess3, err := ResumeSession(cm3, &fakeSandbox{spec: spec}, Config{TraceDir: traceRoot}, sessionID)
		if err != nil {
			t.Fatalf("ResumeSession 2: %v", err)
		}
		if _, err := sess3.RunTurn(ctx, "Turn 3 prompt", nil); err != nil {
			t.Fatalf("RunTurn 3: %v", err)
		}
		if err := sess3.Close(ctx); err != nil {
			t.Fatalf("sess3.Close: %v", err)
		}

		loaded2, err := LoadTrace(traceRoot, sessionID)
		if err != nil {
			t.Fatalf("LoadTrace after retain-none + Turn 3: %v", err)
		}
		if loaded2.Compactions != 2 || loaded2.LastSeq != 10 {
			t.Fatalf("expected Compactions=2 LastSeq=10, got %d / %d", loaded2.Compactions, loaded2.LastSeq)
		}
		if len(loaded2.Messages) != 3 {
			t.Fatalf("expected 3 messages [checkpoint, user3, assistant3], got %d", len(loaded2.Messages))
		}

		insp, err := InspectTrace(traceRoot, sessionID)
		if err != nil {
			t.Fatalf("InspectTrace: %v", err)
		}
		var sawTurn1User, sawTurn2ToolResults, sawCompaction bool
		for _, ev := range insp.Events {
			if ev.Type == "user_message" && ev.Text == "Turn 1 prompt" {
				sawTurn1User = true
			}
			if ev.Type == "tool_results" && len(ev.Blocks) == 1 && ev.Blocks[0].ToolUseID == "tc-keep" {
				sawTurn2ToolResults = true
			}
			if ev.Type == "compaction" && ev.Compaction != nil && ev.Compaction.Summary == "Full compaction summary" {
				sawCompaction = true
			}
		}
		if !sawTurn1User || !sawTurn2ToolResults || !sawCompaction {
			t.Fatalf("InspectTrace lost pre-compaction history: turn1=%v toolResults=%v compaction=%v", sawTurn1User, sawTurn2ToolResults, sawCompaction)
		}

		// Last LLMCall corresponds to Turn 3 and must reflect compacted projection [checkpoint, Turn 3 prompt].
		lastCall := insp.LLMCalls[len(insp.LLMCalls)-1]
		if lastCall.Turn != 3 || len(lastCall.Request.Messages) != 2 {
			t.Fatalf("expected Turn 3 LLMCall to have 2 compacted messages, got turn=%d msgs=%+v", lastCall.Turn, lastCall.Request.Messages)
		}
		if extractText(lastCall.Request.Messages[0]) != FormatCompactionCheckpoint("Full compaction summary") {
			t.Fatalf("unexpected Turn 3 reconstructed checkpoint: %+v", lastCall.Request.Messages[0])
		}
		if extractText(lastCall.Request.Messages[1]) != "Turn 3 prompt" {
			t.Fatalf("unexpected Turn 3 reconstructed prompt: %+v", lastCall.Request.Messages[1])
		}
	})

	t.Run("FirstKeptSeq >= compaction.Seq acts as retain-none", func(t *testing.T) {
		traceRoot := t.TempDir()
		sessionID := "sess-retain-none-ge"
		tw, err := NewTraceWriter(traceRoot, sessionID, SessionMeta{
			SessionID: sessionID,
			Provider:  "anthropic",
			Model:     "claude-test",
			WorkDir:   t.TempDir(),
			Sandbox:   spec,
		})
		if err != nil {
			t.Fatalf("NewTraceWriter: %v", err)
		}
		_ = tw.RecordUserMessage(1, "Old prompt", "Old prompt")
		_ = tw.RecordAssistantMessage(1, model.Message{
			Role:   model.RoleAssistant,
			Blocks: []model.Block{{Kind: model.BlockText, Text: "Old reply"}},
		})
		// Next seq is 3; passing FirstKeptSeq: 3 equals compaction.Seq.
		if err := tw.RecordCompaction(CompactionRecord{
			Turn:         1,
			Summary:      "Drop all prior",
			FirstKeptSeq: 3,
		}); err != nil {
			t.Fatalf("RecordCompaction: %v", err)
		}
		if err := tw.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		loaded, err := LoadTrace(traceRoot, sessionID)
		if err != nil {
			t.Fatalf("LoadTrace: %v", err)
		}
		if len(loaded.Messages) != 1 || extractText(loaded.Messages[0]) != FormatCompactionCheckpoint("Drop all prior") {
			t.Fatalf("expected only checkpoint message, got %+v", loaded.Messages)
		}
	})
}

func TestModelChangeTracking(t *testing.T) {
	ctx := context.Background()
	spec := testTraceSandboxSpec()
	traceRoot := t.TempDir()
	workDir := t.TempDir()
	sessionID := "sess-model-change"

	cm1 := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				if req.Model != "model-a" || req.ReasoningEffort != "low" {
					t.Fatalf("turn 1 request got model=%q effort=%q", req.Model, req.ReasoningEffort)
				}
				return model.Response{
					Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "Reply A"}}},
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 10, OutputTokens: 3},
				}, nil, nil
			},
		},
	}
	cm2 := &fakeModel{
		provider: "openai",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				if req.Model != "model-b" || req.ReasoningEffort != "high" {
					t.Fatalf("turn 2 request got model=%q effort=%q", req.Model, req.ReasoningEffort)
				}
				return model.Response{
					Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "Reply B"}}},
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 15, OutputTokens: 4},
				}, nil, nil
			},
		},
	}

	sess, err := NewSession(cm1, &fakeSandbox{spec: spec}, Config{
		Model:           "model-a",
		ReasoningEffort: "low",
		WorkDir:         workDir,
		TraceDir:        traceRoot,
		SessionID:       sessionID,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if _, err := sess.RunTurn(ctx, "Prompt 1", nil); err != nil {
		t.Fatalf("RunTurn 1: %v", err)
	}
	if err := sess.SetModel(cm2, "model-b", "high"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if _, err := sess.RunTurn(ctx, "Prompt 2", nil); err != nil {
		t.Fatalf("RunTurn 2: %v", err)
	}
	traceFile := sess.TraceFile()
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("sess.Close: %v", err)
	}

	cm3 := &fakeModel{
		provider: "openai-responses",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				if req.Model != "model-c" || req.ReasoningEffort != "medium" {
					t.Fatalf("turn 3 request got model=%q effort=%q", req.Model, req.ReasoningEffort)
				}
				return model.Response{
					Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "Reply C"}}},
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 20, OutputTokens: 5},
				}, nil, nil
			},
		},
	}
	resumed, err := ResumeSession(cm3, &fakeSandbox{spec: spec}, Config{
		Model:           "model-c",
		ReasoningEffort: "medium",
		TraceDir:        traceRoot,
	}, sessionID)
	if err != nil {
		t.Fatalf("ResumeSession: %v", err)
	}
	if _, err := resumed.RunTurn(ctx, "Prompt 3", nil); err != nil {
		t.Fatalf("RunTurn 3: %v", err)
	}
	if err := resumed.Close(ctx); err != nil {
		t.Fatalf("resumed.Close: %v", err)
	}

	records := readRawTraceRecords(t, traceFile)
	var modelChanges []rawTraceRecord
	var llmCalls []rawTraceRecord
	var assistantMsgs []rawTraceRecord
	for _, r := range records {
		switch r.Type {
		case "model_change":
			modelChanges = append(modelChanges, r)
		case "llm_call":
			llmCalls = append(llmCalls, r)
		case "assistant_message":
			assistantMsgs = append(assistantMsgs, r)
		}
	}
	if len(modelChanges) != 2 {
		t.Fatalf("expected 2 model_change events, got %+v", modelChanges)
	}
	if modelChanges[0].Model != "model-b" || modelChanges[0].ReasoningEffort != "high" {
		t.Fatalf("unexpected modelChanges[0]: %+v", modelChanges[0])
	}
	if modelChanges[1].Model != "model-c" || modelChanges[1].ReasoningEffort != "medium" {
		t.Fatalf("unexpected modelChanges[1]: %+v", modelChanges[1])
	}

	wantActive := []struct {
		model  string
		effort string
	}{
		{"model-a", "low"},
		{"model-b", "high"},
		{"model-c", "medium"},
	}
	if len(llmCalls) != 3 || len(assistantMsgs) != 3 {
		t.Fatalf("expected 3 llm_call and 3 assistant_message events, got %d / %d", len(llmCalls), len(assistantMsgs))
	}
	for i, want := range wantActive {
		if llmCalls[i].Model != want.model || llmCalls[i].ReasoningEffort != want.effort {
			t.Fatalf("llmCalls[%d] got model=%q effort=%q, want %+v", i, llmCalls[i].Model, llmCalls[i].ReasoningEffort, want)
		}
		if assistantMsgs[i].Model != want.model || assistantMsgs[i].ReasoningEffort != want.effort {
			t.Fatalf("assistantMsgs[%d] got model=%q effort=%q, want %+v", i, assistantMsgs[i].Model, assistantMsgs[i].ReasoningEffort, want)
		}
	}

	loaded, err := LoadTrace(traceRoot, sessionID)
	if err != nil {
		t.Fatalf("LoadTrace: %v", err)
	}
	if loaded.Meta.Model != "model-c" || loaded.Meta.ReasoningEffort != "medium" {
		t.Fatalf("LoadTrace Meta got model=%q effort=%q, want model-c/medium", loaded.Meta.Model, loaded.Meta.ReasoningEffort)
	}

	summaries, err := ListTraces(traceRoot)
	if err != nil {
		t.Fatalf("ListTraces: %v", err)
	}
	if len(summaries) != 1 || summaries[0].Model != "model-c" {
		t.Fatalf("ListTraces got %+v, want Model=model-c", summaries)
	}
}

func TestStepOutputStorageThresholdAndLazyStepsDirectory(t *testing.T) {
	root := t.TempDir()
	sessionID := "sess-step-storage"
	tw, err := NewTraceWriter(root, sessionID, SessionMeta{SessionID: sessionID})
	if err != nil {
		t.Fatalf("NewTraceWriter: %v", err)
	}
	traceDir := filepath.Join(root, sessionID)
	if _, err := os.Stat(traceDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("new writer created trace directory, stat err=%v", err)
	}

	smallPath := plannedStepOutputPath(traceDir, 1, "small result")
	if err := tw.RecordCallStepResult("call-small", 1, 1, "small result", "", smallPath, ExecResult{Stdout: "ok\n"}); err != nil {
		t.Fatalf("RecordCallStepResult small: %v", err)
	}
	if _, err := os.Stat(smallPath); err != nil {
		t.Fatalf("explicit small output sidecar missing: %v", err)
	}

	largePath := plannedStepOutputPath(traceDir, 2, "large result")
	if err := tw.RecordCallStepResult("call-large", 1, 2, "large result", "", largePath, ExecResult{Stdout: strings.Repeat("x", defaultStepOutputFileThresholdBytes+1)}); err != nil {
		t.Fatalf("RecordCallStepResult large: %v", err)
	}
	if _, err := os.Stat(largePath); err != nil {
		t.Fatalf("large output sidecar missing: %v", err)
	}

	truncatedPath := plannedStepOutputPath(traceDir, 3, "truncated result")
	if err := tw.RecordCallStepResult("call-truncated", 1, 3, "truncated result", "", truncatedPath, ExecResult{Stdout: "ok\n", Truncated: true}); err != nil {
		t.Fatalf("RecordCallStepResult truncated: %v", err)
	}
	if _, err := os.Stat(truncatedPath); err != nil {
		t.Fatalf("truncated output sidecar missing: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestPlannedStepOutputPath(t *testing.T) {
	if got := plannedStepOutputPath("", 1, "ignored"); got != "" {
		t.Fatalf("plannedStepOutputPath empty trace dir = %q, want empty", got)
	}
	got := plannedStepOutputPath("/tmp/trace", 7, "Check workspace /tmp")
	want := filepath.Join("/tmp/trace", "steps", "007_check-workspace-tmp.out.txt")
	if got != want {
		t.Fatalf("plannedStepOutputPath = %q, want %q", got, want)
	}
}
