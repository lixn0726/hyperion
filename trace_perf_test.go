package hyperion

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hyperion/model"
)

func TestTraceObserver_LiveFanOutReentrancyAndUnsubscribe(t *testing.T) {
	// Nil safety guards.
	var nilWriter *TraceWriter
	nilUnsub := nilWriter.AddObserver(func(TraceObservation) {})
	nilUnsub()

	traceRoot := t.TempDir()
	sessionID := "sess-observer-fanout"
	tw, err := NewTraceWriter(traceRoot, sessionID, SessionMeta{
		SessionID: sessionID,
		Provider:  "anthropic",
		Model:     "claude-sonnet-4-6",
		WorkDir:   t.TempDir(),
		Sandbox:   testTraceSandboxSpec(),
	})
	if err != nil {
		t.Fatalf("NewTraceWriter: %v", err)
	}
	defer func() { _ = tw.Close() }()

	noopUnsub := tw.AddObserver(nil)
	noopUnsub()

	if err := tw.SavePromptSnapshot(PromptSnapshot{
		SessionID:    sessionID,
		SystemPrompt: "static prompt",
	}); err != nil {
		t.Fatalf("SavePromptSnapshot: %v", err)
	}

	var mu sync.Mutex
	var primaryEvents []TraceObservation
	var secondaryEvents []TraceObservation
	var lateEvents []TraceObservation
	var onceEvents []TraceObservation

	// Observer 1 mutates its RawJSON buffer and invokes re-entrant TraceWriter methods to prove
	// callbacks execute outside internal locks with defensive byte cloning.
	unsubPrimary := tw.AddObserver(func(obs TraceObservation) {
		_ = tw.LastSeq()
		_ = tw.Dir()
		_ = tw.FilePath()
		if snap, snapErr := tw.LoadPromptSnapshot(); snapErr != nil || snap == nil {
			t.Errorf("re-entrant LoadPromptSnapshot failed: snap=%v err=%v", snap, snapErr)
		}
		clonedCopy := append([]byte(nil), obs.RawJSON...)
		if len(obs.RawJSON) > 0 {
			obs.RawJSON[0] = '!'
		}
		obs.RawJSON = clonedCopy
		mu.Lock()
		primaryEvents = append(primaryEvents, obs)
		mu.Unlock()
	})
	defer unsubPrimary()

	// Observer 2 verifies Observer 1's in-place mutation did not corrupt its RawJSON,
	// and registers a nested observer on the first event.
	registeredNested := false
	var unsubLate func()
	unsubSecondary := tw.AddObserver(func(obs TraceObservation) {
		if !json.Valid(obs.RawJSON) {
			t.Errorf("secondary observer received invalid JSON: %q", string(obs.RawJSON))
		}
		if !registeredNested {
			registeredNested = true
			unsubLate = tw.AddObserver(func(nested TraceObservation) {
				mu.Lock()
				lateEvents = append(lateEvents, nested)
				mu.Unlock()
			})
		}
		mu.Lock()
		secondaryEvents = append(secondaryEvents, obs)
		mu.Unlock()
	})
	defer func() {
		unsubSecondary()
		if unsubLate != nil {
			unsubLate()
		}
	}()

	// Self-unsubscribing observer removes itself inside its first callback.
	var unsubOnce func()
	unsubOnce = tw.AddObserver(func(obs TraceObservation) {
		mu.Lock()
		onceEvents = append(onceEvents, obs)
		mu.Unlock()
		unsubOnce()
		unsubOnce() // Idempotent second call.
	})

	if err := tw.RecordUserMessage(1, "hello observer", "hello observer"); err != nil {
		t.Fatalf("RecordUserMessage: %v", err)
	}
	if err := tw.RecordLLMCall(LLMCallSnapshot{
		CallSeq: 1,
		Turn:    1,
		Step:    1,
		Usage:   model.Usage{InputTokens: 12, OutputTokens: 6},
	}); err != nil {
		t.Fatalf("RecordLLMCall: %v", err)
	}
	if err := tw.RecordAssistantMessage(1, model.Message{
		Role:   model.RoleAssistant,
		Blocks: []model.Block{{Kind: model.BlockText, Text: "assistant reply"}},
	}); err != nil {
		t.Fatalf("RecordAssistantMessage: %v", err)
	}
	_, outPath, relScript, err := tw.PrepareStepScript(1, 2, "observer step", `console.log("ok")`)
	if err != nil {
		t.Fatalf("PrepareStepScript: %v", err)
	}
	if err := tw.RecordCallStepResult("tc-obs-1", 1, 2, "observer step", relScript, outPath, ExecResult{
		Stdout:   "ok\n",
		ExitCode: 0,
		Duration: 5 * time.Millisecond,
	}); err != nil {
		t.Fatalf("RecordCallStepResult: %v", err)
	}
	if err := tw.RecordHostCall(HostCallRecord{
		Turn:       1,
		Step:       2,
		Seq:        3,
		Capability: "fs.read",
		Risk:       RiskReadOnly,
		Approval:   "auto",
		OK:         true,
	}); err != nil {
		t.Fatalf("RecordHostCall: %v", err)
	}
	if err := tw.RecordToolResults(1, []model.Block{{
		Kind:      model.BlockToolResult,
		ToolUseID: "tc-obs-1",
		Text:      "ok",
	}}); err != nil {
		t.Fatalf("RecordToolResults: %v", err)
	}
	if err := tw.RecordCompartment(Compartment{
		ID:         1,
		Turn:       1,
		StartSeq:   1,
		EndSeq:     2,
		Importance: 60,
		P1:         "summary p1",
	}); err != nil {
		t.Fatalf("RecordCompartment: %v", err)
	}
	if err := tw.RecordCompaction(CompactionRecord{
		Turn:         1,
		Summary:      "checkpoint",
		FirstKeptSeq: 1,
	}); err != nil {
		t.Fatalf("RecordCompaction: %v", err)
	}
	if err := tw.RecordModelChange(ModelChangeRecord{
		Turn:            1,
		Provider:        "openai",
		Model:           "gpt-5.4",
		ReasoningEffort: "high",
	}); err != nil {
		t.Fatalf("RecordModelChange: %v", err)
	}
	if err := tw.RecordTurnSummary(1, 2, model.Usage{InputTokens: 20, OutputTokens: 8}, "end_turn", "completed", ""); err != nil {
		t.Fatalf("RecordTurnSummary: %v", err)
	}

	mu.Lock()
	gotPrimary := append([]TraceObservation(nil), primaryEvents...)
	gotSecondary := append([]TraceObservation(nil), secondaryEvents...)
	gotOnce := append([]TraceObservation(nil), onceEvents...)
	gotLate := append([]TraceObservation(nil), lateEvents...)
	mu.Unlock()

	wantTypes := []string{
		"user_message",
		"llm_call",
		"assistant_message",
		"code_step",
		"host_call",
		"tool_results",
		"compartment",
		"compaction",
		"model_change",
		"turn_summary",
	}
	if len(gotPrimary) != len(wantTypes) || len(gotSecondary) != len(wantTypes) {
		t.Fatalf("unexpected observer counts: primary=%d secondary=%d want=%d", len(gotPrimary), len(gotSecondary), len(wantTypes))
	}
	if len(gotOnce) != 1 || gotOnce[0].EventType != "user_message" {
		t.Fatalf("expected self-unsubscribing observer to fire once on user_message, got %+v", gotOnce)
	}
	if len(gotLate) != len(wantTypes)-1 {
		t.Fatalf("expected nested observer registered during event 1 to receive %d subsequent events, got %d", len(wantTypes)-1, len(gotLate))
	}

	for i, wantType := range wantTypes {
		obs := gotPrimary[i]
		if obs.SessionID != sessionID || obs.EventType != wantType || !json.Valid(obs.RawJSON) {
			t.Fatalf("primary[%d] = %+v (raw=%q), want session=%q type=%q", i, obs, string(obs.RawJSON), sessionID, wantType)
		}
	}
	if gotPrimary[0].Seq != 1 || gotPrimary[0].Turn != 1 {
		t.Fatalf("unexpected user_message metadata: %+v", gotPrimary[0])
	}
	if gotPrimary[3].Step != 2 || gotPrimary[3].Turn != 1 {
		t.Fatalf("unexpected code_step metadata: %+v", gotPrimary[3])
	}
	if gotPrimary[4].Step != 2 || gotPrimary[4].Seq != 3 {
		t.Fatalf("unexpected host_call metadata: %+v", gotPrimary[4])
	}

	// Concurrent subscribe/unsubscribe churn while appending under -race.
	var observedCount atomic.Int64
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for iter := range 25 {
				unsub := tw.AddObserver(func(obs TraceObservation) {
					if len(obs.RawJSON) > 0 {
						observedCount.Add(1)
					}
				})
				_ = tw.RecordUserMessage(2+worker, fmt.Sprintf("msg-%d-%d", worker, iter), "")
				unsub()
			}
		}(g)
	}
	wg.Wait()
	if observedCount.Load() == 0 {
		t.Fatal("expected concurrent observers to observe events")
	}
}

func TestTraceSummary_AtomicWritesUnderConcurrentListTracesAndFindLocation(t *testing.T) {
	baseRoot := t.TempDir()
	workDir := t.TempDir()
	bucketRoot := WorkspaceTraceDir(baseRoot, workDir)
	spec := testTraceSandboxSpec()

	const numWriters = 3
	const turnsPerWriter = 30

	writers := make([]*TraceWriter, numWriters)
	for i := range numWriters {
		sid := fmt.Sprintf("sess-concurrent-%d", i)
		root := bucketRoot
		if i == 0 {
			root = baseRoot // Exercise both flat legacy root and workspace bucket root concurrently.
		}
		tw, err := NewTraceWriter(root, sid, SessionMeta{
			SessionID: sid,
			Provider:  "anthropic",
			Model:     "claude-sonnet-4-6",
			WorkDir:   workDir,
			Sandbox:   spec,
		})
		if err != nil {
			t.Fatalf("NewTraceWriter(%s): %v", sid, err)
		}
		writers[i] = tw
	}

	stopReaders := make(chan struct{})
	var readerErr atomic.Value
	recordReaderErr := func(err error) {
		if err != nil {
			readerErr.CompareAndSwap(nil, err)
		}
	}

	var readersWG sync.WaitGroup
	for r := range 4 {
		readersWG.Add(1)
		go func(readerID int) {
			defer readersWG.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
				}
				if _, err := ListTraces(bucketRoot); err != nil {
					recordReaderErr(fmt.Errorf("reader %d ListTraces: %w", readerID, err))
					return
				}
				if _, err := DiscoverTraces(baseRoot, workDir, false); err != nil {
					recordReaderErr(fmt.Errorf("reader %d DiscoverTraces: %w", readerID, err))
					return
				}
				if loc, err := FindTraceLocation(baseRoot, workDir, "latest"); err == nil && loc.SessionID == "" {
					recordReaderErr(fmt.Errorf("reader %d FindTraceLocation returned empty session id", readerID))
					return
				}
				for _, tw := range writers {
					summaryPath := filepath.Join(tw.Dir(), summaryFileName)
					raw, err := os.ReadFile(summaryPath)
					if err != nil {
						continue
					}
					var parsed persistedSessionSummary
					if unmarshalErr := json.Unmarshal(raw, &parsed); unmarshalErr != nil {
						recordReaderErr(fmt.Errorf("observed half-written/corrupt summary.json (%d bytes): %w", len(raw), unmarshalErr))
						return
					}
				}
			}
		}(r)
	}

	var writersWG sync.WaitGroup
	for i, tw := range writers {
		writersWG.Add(1)
		go func(idx int, writer *TraceWriter) {
			defer writersWG.Done()
			for turn := 1; turn <= turnsPerWriter; turn++ {
				prompt := fmt.Sprintf("writer %d turn %d prompt", idx, turn)
				if err := writer.RecordUserMessage(turn, prompt, prompt); err != nil {
					recordReaderErr(err)
					return
				}
				if err := writer.RecordAssistantMessage(turn, model.Message{
					Role:   model.RoleAssistant,
					Blocks: []model.Block{{Kind: model.BlockText, Text: "ok"}},
				}); err != nil {
					recordReaderErr(err)
					return
				}
				if err := writer.RecordTurnSummary(turn, 1, model.Usage{InputTokens: 10, OutputTokens: 4}, "end_turn", "completed", ""); err != nil {
					recordReaderErr(err)
					return
				}
			}
		}(i, tw)
	}

	writersWG.Wait()
	for _, tw := range writers {
		if err := tw.Close(); err != nil {
			t.Fatalf("Close writer: %v", err)
		}
	}
	close(stopReaders)
	readersWG.Wait()

	if gotErr := readerErr.Load(); gotErr != nil {
		t.Fatalf("concurrent reader/writer failure: %v", gotErr)
	}

	locs, err := DiscoverTraces(baseRoot, workDir, false)
	if err != nil {
		t.Fatalf("final DiscoverTraces: %v", err)
	}
	if len(locs) != numWriters {
		t.Fatalf("expected %d discovered sessions, got %d: %+v", numWriters, len(locs), locs)
	}
	for _, loc := range locs {
		if loc.Turns != turnsPerWriter || loc.TotalUsage.InputTokens != int64(turnsPerWriter*10) {
			t.Fatalf("unexpected final summary for %s: %+v", loc.SessionID, loc)
		}
	}

	for _, tw := range writers {
		entries, err := os.ReadDir(tw.Dir())
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", tw.Dir(), err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".") && strings.HasSuffix(entry.Name(), ".tmp") {
				t.Fatalf("leftover staging file %q in %s", entry.Name(), tw.Dir())
			}
		}
	}
}

func TestInspectTrace_ResolveTraceArtifactStrictConfinement(t *testing.T) {
	outer := t.TempDir()
	traceRoot := filepath.Join(outer, "traces")
	sessionID := "sess-confinement"
	traceDir := filepath.Join(traceRoot, sessionID)
	stepsDir := filepath.Join(traceDir, "steps")
	callsDir := filepath.Join(traceDir, llmCallsDirName)
	if err := os.MkdirAll(stepsDir, 0o700); err != nil {
		t.Fatalf("mkdir stepsDir: %v", err)
	}
	if err := os.MkdirAll(callsDir, 0o700); err != nil {
		t.Fatalf("mkdir callsDir: %v", err)
	}

	// Host secret files outside traceDir (including a sibling directory with a matching prefix!).
	outsideSecretPath := filepath.Join(outer, "host_secret.txt")
	const hostSecretMarker = "SENSITIVE_HOST_FILE_DO_NOT_READ"
	if err := os.WriteFile(outsideSecretPath, []byte(hostSecretMarker), 0o600); err != nil {
		t.Fatalf("write outsideSecretPath: %v", err)
	}
	outsideCallJSONPath := filepath.Join(outer, "forged_call.json")
	forgedSnap, _ := json.Marshal(LLMCallSnapshot{
		CallSeq: 99,
		Request: model.Request{System: hostSecretMarker},
	})
	if err := os.WriteFile(outsideCallJSONPath, forgedSnap, 0o600); err != nil {
		t.Fatalf("write outsideCallJSONPath: %v", err)
	}

	siblingPrefixDir := traceDir + "-evil"
	if err := os.MkdirAll(siblingPrefixDir, 0o700); err != nil {
		t.Fatalf("mkdir siblingPrefixDir: %v", err)
	}
	siblingSecretPath := filepath.Join(siblingPrefixDir, "leak.txt")
	if err := os.WriteFile(siblingSecretPath, []byte(hostSecretMarker), 0o600); err != nil {
		t.Fatalf("write siblingSecretPath: %v", err)
	}

	// Legitimate in-dir artifacts + legitimate intra-dir symlink.
	validScript := filepath.Join(stepsDir, "001_legit.ts")
	validOut := filepath.Join(stepsDir, "001_legit.out.txt")
	if err := os.WriteFile(validScript, []byte("console.log('safe-script');\n"), 0o600); err != nil {
		t.Fatalf("write validScript: %v", err)
	}
	if err := os.WriteFile(validOut, []byte("safe-output\n"), 0o600); err != nil {
		t.Fatalf("write validOut: %v", err)
	}
	inDirSymlink := filepath.Join(stepsDir, "001_alias.out.txt")
	if err := os.Symlink(validOut, inDirSymlink); err != nil {
		t.Fatalf("create intra-dir symlink: %v", err)
	}

	// Escaping symlinks and dangling symlink inside traceDir.
	escapingFileSymlink := filepath.Join(stepsDir, "escape_file.out.txt")
	if err := os.Symlink(outsideSecretPath, escapingFileSymlink); err != nil {
		t.Fatalf("create escaping file symlink: %v", err)
	}
	escapingCallSymlink := filepath.Join(callsDir, "escape_call.json")
	if err := os.Symlink(outsideCallJSONPath, escapingCallSymlink); err != nil {
		t.Fatalf("create escaping call symlink: %v", err)
	}
	escapingDirSymlink := filepath.Join(traceDir, "linked_outer")
	if err := os.Symlink(outer, escapingDirSymlink); err != nil {
		t.Fatalf("create escaping dir symlink: %v", err)
	}
	danglingSymlink := filepath.Join(stepsDir, "dangling.out.txt")
	if err := os.Symlink(filepath.Join(stepsDir, "does_not_exist.txt"), danglingSymlink); err != nil {
		t.Fatalf("create dangling symlink: %v", err)
	}

	// Direct unit assertions on resolveTraceArtifact.
	allowedCases := []string{
		"steps/001_legit.ts",
		"steps/001_legit.out.txt",
		"steps/001_alias.out.txt",
		validOut, // Absolute path whose real path lies strictly inside EvalSymlinks(traceDir).
	}
	for _, allowed := range allowedCases {
		if resolved, ok := resolveTraceArtifact(traceDir, allowed); !ok || resolved == "" {
			t.Fatalf("expected resolveTraceArtifact(%q) to succeed, got (%q, %v)", allowed, resolved, ok)
		}
	}

	blockedCases := []string{
		"",
		".",
		"..",
		traceDir,
		"steps",
		"../../host_secret.txt",
		"steps/../../../host_secret.txt",
		outsideSecretPath,
		outsideCallJSONPath,
		siblingSecretPath,
		"steps/escape_file.out.txt",
		escapingFileSymlink,
		"llm_calls/escape_call.json",
		"linked_outer/host_secret.txt",
		"steps/dangling.out.txt",
	}
	for _, blocked := range blockedCases {
		if resolved, ok := resolveTraceArtifact(traceDir, blocked); ok {
			t.Fatalf("SECURITY: resolveTraceArtifact(%q) unexpectedly succeeded with %q", blocked, resolved)
		}
	}

	// End-to-end InspectTrace with crafted trace.jsonl referencing escaping paths & symlinks.
	events := []any{
		sessionStartEvent{
			Type:        "session_start",
			TS:          nowUTC(),
			Version:     TraceFormatVersion,
			SessionMeta: SessionMeta{SessionID: sessionID, Provider: "anthropic", Model: "claude-test"},
		},
		codeStepEvent{
			Type:    "code_step",
			TS:      nowUTC(),
			Turn:    1,
			Step:    1,
			Intent:  "valid in-dir absolute & symlink",
			Script:  validScript,
			OutFile: "steps/001_alias.out.txt",
		},
		codeStepEvent{
			Type:    "code_step",
			TS:      nowUTC(),
			Turn:    1,
			Step:    2,
			Intent:  "crafted absolute host read",
			Script:  outsideSecretPath,
			OutFile: siblingSecretPath,
		},
		codeStepEvent{
			Type:    "code_step",
			TS:      nowUTC(),
			Turn:    1,
			Step:    3,
			Intent:  "crafted symlink escape",
			Script:  "linked_outer/host_secret.txt",
			OutFile: "steps/escape_file.out.txt",
		},
		llmCallEvent{
			Type:        "llm_call",
			TS:          nowUTC(),
			CallSeq:     1,
			Turn:        1,
			Step:        2,
			Model:       "claude-test",
			RequestFile: outsideCallJSONPath,
		},
		llmCallEvent{
			Type:        "llm_call",
			TS:          nowUTC(),
			CallSeq:     2,
			Turn:        1,
			Step:        3,
			Model:       "claude-test",
			RequestFile: "llm_calls/escape_call.json",
		},
	}

	var buf bytes.Buffer
	for _, ev := range events {
		line, marshalErr := json.Marshal(ev)
		if marshalErr != nil {
			t.Fatalf("marshal crafted event: %v", marshalErr)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(traceDir, "trace.jsonl"), buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write crafted trace.jsonl: %v", err)
	}

	insp, err := InspectTrace(traceRoot, sessionID)
	if err != nil {
		t.Fatalf("InspectTrace on crafted trace: %v", err)
	}
	rawInspected, err := json.Marshal(insp)
	if err != nil {
		t.Fatalf("marshal SessionInspection: %v", err)
	}
	if strings.Contains(string(rawInspected), hostSecretMarker) {
		t.Fatalf("SECURITY: host file secret leaked into SessionInspection: %s", string(rawInspected))
	}
	if !strings.Contains(insp.Events[1].ScriptContent, "safe-script") || !strings.Contains(insp.Events[1].OutputContent, "safe-output") {
		t.Fatalf("expected valid in-dir artifacts on step 1, got script=%q out=%q", insp.Events[1].ScriptContent, insp.Events[1].OutputContent)
	}
	if insp.Events[2].ScriptContent != "" || insp.Events[2].OutputContent != "" {
		t.Fatalf("expected outside-dir absolute paths to yield empty content, got %+v", insp.Events[2])
	}
	if insp.Events[3].ScriptContent != "" || insp.Events[3].OutputContent != "" {
		t.Fatalf("expected escaping symlinks to yield empty content, got %+v", insp.Events[3])
	}
}

func TestTraceTailSanitize_FastPathLargeFileCrashRecoveryAndSeedCache(t *testing.T) {
	spec := testTraceSandboxSpec()

	buildLargeSession := func(t *testing.T) (string, string, string) {
		t.Helper()
		traceRoot := t.TempDir()
		sessionID := "sess-large-tail"
		tw, err := NewTraceWriter(traceRoot, sessionID, SessionMeta{
			SessionID: sessionID,
			Provider:  "anthropic",
			Model:     "claude-sonnet-4-6",
			WorkDir:   t.TempDir(),
			Sandbox:   spec,
		})
		if err != nil {
			t.Fatalf("NewTraceWriter: %v", err)
		}
		padding := strings.Repeat("payload-segment-", 80) // ~1.28 KiB per message
		for turn := 1; turn <= 80; turn++ {
			if err := tw.RecordUserMessage(turn, fmt.Sprintf("turn-%d %s", turn, padding), ""); err != nil {
				t.Fatalf("RecordUserMessage(%d): %v", turn, err)
			}
			if err := tw.RecordAssistantMessage(turn, model.Message{
				Role:   model.RoleAssistant,
				Blocks: []model.Block{{Kind: model.BlockText, Text: fmt.Sprintf("reply-%d %s", turn, padding)}},
			}); err != nil {
				t.Fatalf("RecordAssistantMessage(%d): %v", turn, err)
			}
			if err := tw.RecordTurnSummary(turn, 0, model.Usage{InputTokens: 10, OutputTokens: 5}, "end_turn", "completed", ""); err != nil {
				t.Fatalf("RecordTurnSummary(%d): %v", turn, err)
			}
		}
		traceFile := tw.FilePath()
		if err := tw.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		fileStat, err := os.Stat(traceFile)
		if err != nil || fileStat.Size() <= 2*traceTailWindowBytes {
			t.Fatalf("expected trace.jsonl > %d bytes to exercise 64KiB tail fast path, got size=%d err=%v", 2*traceTailWindowBytes, fileStat.Size(), err)
		}
		return traceRoot, sessionID, traceFile
	}

	t.Run("healthy >128KiB trace uses tail fast-path and LoadTrace+OpenTraceWriter seed cache", func(t *testing.T) {
		traceRoot, sessionID, traceFile := buildLargeSession(t)
		beforeBytes, err := os.ReadFile(traceFile)
		if err != nil {
			t.Fatalf("ReadFile before: %v", err)
		}

		loaded, err := LoadTrace(traceRoot, sessionID)
		if err != nil {
			t.Fatalf("LoadTrace: %v", err)
		}
		if _, cached := lookupTraceWriterSeed(traceFile); !cached {
			t.Fatal("expected clean LoadTrace to populate traceWriterSeed cache")
		}

		reopened, err := OpenTraceWriter(traceRoot, sessionID)
		if err != nil {
			t.Fatalf("OpenTraceWriter: %v", err)
		}
		if reopened.LastSeq() != loaded.LastSeq {
			t.Fatalf("reopened LastSeq = %d, want %d", reopened.LastSeq(), loaded.LastSeq)
		}
		if err := reopened.RecordUserMessage(81, "post-reopen prompt", ""); err != nil {
			t.Fatalf("RecordUserMessage(81): %v", err)
		}
		if err := reopened.RecordAssistantMessage(81, model.Message{
			Role:   model.RoleAssistant,
			Blocks: []model.Block{{Kind: model.BlockText, Text: "post-reopen reply"}},
		}); err != nil {
			t.Fatalf("RecordAssistantMessage(81): %v", err)
		}
		if err := reopened.Close(); err != nil {
			t.Fatalf("reopened.Close: %v", err)
		}

		afterBytes, err := os.ReadFile(traceFile)
		if err != nil {
			t.Fatalf("ReadFile after: %v", err)
		}
		if !bytes.HasPrefix(afterBytes, beforeBytes) {
			t.Fatal("expected healthy prefix to remain byte-identical after fast-path reopen and append")
		}
		reloaded, err := LoadTrace(traceRoot, sessionID)
		if err != nil || reloaded.Turns != 81 || reloaded.LastSeq != loaded.LastSeq+2 {
			t.Fatalf("unexpected reloaded state: turns=%d lastSeq=%d err=%v", reloaded.Turns, reloaded.LastSeq, err)
		}
	})

	t.Run("large >128KiB trace recovers from truncated crash tail and missing final newline", func(t *testing.T) {
		traceRoot, sessionID, traceFile := buildLargeSession(t)
		cleanBytes, err := os.ReadFile(traceFile)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}

		// 1. Append a truncated partial JSON crash line without newline.
		corruptTail := append(append([]byte(nil), cleanBytes...), []byte(`{"type":"user_message","turn":81,"text":"crashed`)...)
		if err := os.WriteFile(traceFile, corruptTail, 0o600); err != nil {
			t.Fatalf("WriteFile corruptTail: %v", err)
		}
		tw, err := OpenTraceWriter(traceRoot, sessionID)
		if err != nil {
			t.Fatalf("OpenTraceWriter after crash tail: %v", err)
		}
		if err := tw.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		repairedBytes, err := os.ReadFile(traceFile)
		if err != nil {
			t.Fatalf("ReadFile repaired: %v", err)
		}
		if !bytes.Equal(repairedBytes, cleanBytes) {
			t.Fatalf("expected truncated crash tail to be cleanly stripped back to %d bytes, got %d bytes", len(cleanBytes), len(repairedBytes))
		}

		// 2. Strip trailing newline from valid final JSON line and verify newline restoration before append.
		withoutFinalNL := bytes.TrimSuffix(cleanBytes, []byte{'\n'})
		if err := os.WriteFile(traceFile, withoutFinalNL, 0o600); err != nil {
			t.Fatalf("WriteFile withoutFinalNL: %v", err)
		}
		tw2, err := OpenTraceWriter(traceRoot, sessionID)
		if err != nil {
			t.Fatalf("OpenTraceWriter missing newline: %v", err)
		}
		if err := tw2.RecordUserMessage(81, "after newline repair", ""); err != nil {
			t.Fatalf("RecordUserMessage: %v", err)
		}
		if err := tw2.RecordAssistantMessage(81, model.Message{
			Role:   model.RoleAssistant,
			Blocks: []model.Block{{Kind: model.BlockText, Text: "ok"}},
		}); err != nil {
			t.Fatalf("RecordAssistantMessage: %v", err)
		}
		if err := tw2.Close(); err != nil {
			t.Fatalf("tw2.Close: %v", err)
		}
		loaded, err := LoadTrace(traceRoot, sessionID)
		if err != nil || loaded.Turns != 81 {
			t.Fatalf("LoadTrace after missing-newline repair failed: turns=%d err=%v", loaded.Turns, err)
		}
	})

	t.Run("mid-file corruption in >128KiB trace is still caught by LoadTrace and OpenTraceWriter", func(t *testing.T) {
		traceRoot, sessionID, traceFile := buildLargeSession(t)
		cleanBytes, err := os.ReadFile(traceFile)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}

		// Corrupt a JSON line near the middle (~70 KiB in, well before the last 64 KiB window).
		midIdx := bytes.IndexByte(cleanBytes[70*1024:], '\n') + 70*1024 + 1
		corrupted := append([]byte(nil), cleanBytes...)
		copy(corrupted[midIdx:midIdx+8], []byte("{{BAD_JS"))
		if err := os.WriteFile(traceFile, corrupted, 0o600); err != nil {
			t.Fatalf("WriteFile mid-corrupt: %v", err)
		}

		if _, err := LoadTrace(traceRoot, sessionID); err == nil {
			t.Fatal("expected LoadTrace to fail on mid-file corruption in >128KiB trace")
		}
		if _, err := OpenTraceWriter(traceRoot, sessionID); err == nil {
			t.Fatal("expected OpenTraceWriter to fail on mid-file corruption in >128KiB trace")
		}
	})
}
