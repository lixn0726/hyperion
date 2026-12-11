package hyperion

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"hyperion/model"
)

func createWorkspaceTrace(t *testing.T, root, id, workDir, prompt string) *TraceWriter {
	t.Helper()
	writer, err := NewTraceWriter(root, id, SessionMeta{SessionID: id, Provider: "test", Model: "model-x", WorkDir: workDir, GitHead: "abc123"})
	if err != nil {
		t.Fatalf("NewTraceWriter: %v", err)
	}
	if prompt != "" {
		if err := writer.RecordUserMessage(1, prompt, ""); err != nil {
			t.Fatalf("RecordUserMessage: %v", err)
		}
		if err := writer.RecordAssistantMessage(1, model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "ack"}}}); err != nil {
			t.Fatalf("RecordAssistantMessage: %v", err)
		}
	}
	return writer
}

func TestWorkspaceSummaryMetadataCaps(t *testing.T) {
	root := t.TempDir()
	writer := createWorkspaceTrace(t, root, "capped-session", t.TempDir(), "prompt")
	for index := 0; index < 35; index++ {
		if err := writer.RecordFileEdit(FileEditRecord{Turn: 1, Step: index + 1, Path: filepath.Join("src", fmt.Sprintf("file-%02d.go", index))}); err != nil {
			t.Fatal(err)
		}
	}
	for index := 0; index < 18; index++ {
		if err := writer.RecordStepResult(1, index+40, fmt.Sprintf("intent-%02d", index), "", "", ExecResult{}); err != nil {
			t.Fatal(err)
		}
	}
	closeTrace(t, writer)
	persisted, ok := readSessionSummary(root, "capped-session")
	if !ok || len(persisted.TouchedFiles) != 32 || len(persisted.StepIntents) != 16 {
		t.Fatalf("written summary did not enforce metadata caps: touched=%d intents=%d ok=%t", len(persisted.TouchedFiles), len(persisted.StepIntents), ok)
	}
	if err := os.Remove(filepath.Join(root, "capped-session", summaryFileName)); err != nil {
		t.Fatal(err)
	}
	summary, ok := loadSessionSummary(root, "capped-session")
	if !ok || len(summary.TouchedFiles) != 32 || len(summary.StepIntents) != 16 {
		t.Fatalf("L1 metadata caps not enforced: touched=%d intents=%d ok=%t", len(summary.TouchedFiles), len(summary.StepIntents), ok)
	}
}

func closeTrace(t *testing.T, writer *TraceWriter) {
	t.Helper()
	if err := writer.Close(); err != nil {
		t.Fatalf("TraceWriter.Close: %v", err)
	}
}

func TestWorkspaceSummaryEnrichmentAndResume(t *testing.T) {
	root := t.TempDir()
	work := t.TempDir()
	writer := createWorkspaceTrace(t, root, "meta-session", work, "first secret sk-ant-abcdefghijklmnop")
	if err := writer.RecordFileEdit(FileEditRecord{Turn: 1, Step: 1, Path: "src/a.go", EditsApplied: 1}); err != nil {
		t.Fatal(err)
	}
	if err := writer.RecordCallStepResult("", 1, 2, "  update   parser ", "steps/002.ts", "", ExecResult{ExitCode: 0, ChangedFiles: []string{"src/a.go", "src/b.go", "src/b.go"}}); err != nil {
		t.Fatal(err)
	}
	closeTrace(t, writer)

	read := func() SessionSummary {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, "meta-session", summaryFileName))
		if err != nil {
			t.Fatal(err)
		}
		var summary persistedSessionSummary
		if err := json.Unmarshal(data, &summary); err != nil {
			t.Fatal(err)
		}
		return summary.SessionSummary
	}
	summary := read()
	if summary.GitHead != "abc123" || summary.LastPrompt != "first secret [REDACTED]" {
		t.Fatalf("summary scent not scrubbed/persisted: %+v", summary)
	}
	if strings.Join(summary.TouchedFiles, ",") != "src/a.go,src/b.go" || strings.Join(summary.StepIntents, ",") != "update   parser" {
		t.Fatalf("summary lists not deduplicated: %+v", summary)
	}
	if err := os.Remove(filepath.Join(root, "meta-session", summaryFileName)); err != nil {
		t.Fatal(err)
	}
	fallback, ok := loadSessionSummary(root, "meta-session")
	if !ok || fallback.GitHead != "abc123" || fallback.LastPrompt != summary.LastPrompt || strings.Join(fallback.TouchedFiles, ",") != "src/a.go,src/b.go" {
		t.Fatalf("trace fallback did not reconstruct L1 scent: %+v (ok=%t)", fallback, ok)
	}

	resumed, err := OpenTraceWriter(root, "meta-session")
	if err != nil {
		t.Fatalf("OpenTraceWriter: %v", err)
	}
	if err := resumed.RecordUserMessage(2, "follow-up", ""); err != nil {
		t.Fatal(err)
	}
	if err := resumed.RecordUserMessageWithBlocks(3, "", "", []model.Block{{Kind: model.BlockImage, MediaType: "image/png", Data: "YQ=="}}); err != nil {
		t.Fatal(err)
	}
	closeTrace(t, resumed)
	summary = read()
	if summary.LastPrompt != "follow-up" || len(summary.TouchedFiles) != 2 || len(summary.StepIntents) != 1 {
		t.Fatalf("resume lost prior L1 metadata: %+v", summary)
	}
	loaded, err := LoadTrace(root, "meta-session")
	if err != nil || loaded.LastPrompt != "follow-up" {
		t.Fatalf("image-only follow-up blanked last prompt during reload: last_prompt=%q err=%v", loaded.LastPrompt, err)
	}
}

func TestWorkspaceTraceFallbackScrubsFirstPrompt(t *testing.T) {
	root := t.TempDir()
	workDir := t.TempDir()
	sessionDir := filepath.Join(root, "first-prompt-scrub")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	start, err := json.Marshal(sessionStartEvent{Type: "session_start", Version: TraceFormatVersion, SessionMeta: SessionMeta{
		SessionID: "first-prompt-scrub", Provider: "test", Model: "model-x", WorkDir: workDir,
	}})
	if err != nil {
		t.Fatal(err)
	}
	user, err := json.Marshal(userMessageEvent{Type: "user_message", Seq: 1, Turn: 1, Text: "prefix sk-ant-abcdefghijklmnop suffix"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessionDir, "trace.jsonl"), append(append(start, '\n'), append(user, '\n')...), 0o600); err != nil {
		t.Fatal(err)
	}
	summary, ok := loadSessionSummary(root, "first-prompt-scrub")
	if !ok || strings.Contains(summary.FirstPrompt, "sk-ant-") || !strings.Contains(summary.FirstPrompt, "[REDACTED]") {
		t.Fatalf("trace fallback returned an unscrubbed first prompt: summary=%+v ok=%t", summary, ok)
	}
}

func TestWorkspaceListingAndHistoricalSearchAreConfined(t *testing.T) {
	root := t.TempDir()
	workA, workB := t.TempDir(), t.TempDir()
	old := createWorkspaceTrace(t, root, "past-alpha", workA, "remember cobalt ledger value 7419")
	if err := old.RecordCallStepResult("", 1, 1, "inspect cobalt pipeline", "steps/001.ts", "", ExecResult{ExitCode: 0, ChangedFiles: []string{"src/cobalt.go"}}); err != nil {
		t.Fatal(err)
	}
	if err := old.RecordFileEdit(FileEditRecord{Turn: 1, Step: 2, Path: "src/edited-cobalt.go", EditsApplied: 2, BytesWritten: 48}); err != nil {
		t.Fatal(err)
	}
	closeTrace(t, old)
	other := createWorkspaceTrace(t, root, "other-workspace", workB, "separate workspace secret 9921")
	closeTrace(t, other)
	current := createWorkspaceTrace(t, root, "current-session", workA, "active tail hidden comet 8844")
	defer closeTrace(t, current)

	listing, err := SearchSessionHistory(HistorySearchInput{
		ListWorkspaceSessions: true, WorkspaceTraceRoot: root, WorkspaceDir: workA, CurrentSessionID: "current-session",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(listing) != 2 || !strings.Contains(listing[0].Ref+listing[1].Ref, "(current)") {
		t.Fatalf("workspace list should include same-workspace sessions/current marker: %+v", listing)
	}
	for _, hit := range listing {
		if strings.Contains(hit.Ref, "other-workspace") || strings.Contains(hit.Snippet, "9921") {
			t.Fatalf("cross-workspace session leaked: %+v", hit)
		}
	}

	queryHits, err := SearchSessionHistory(HistorySearchInput{
		Query: "cobalt", SessionScope: "workspace", WorkspaceTraceRoot: root, WorkspaceDir: workA,
		CurrentSessionID: "current-session", TraceFile: current.FilePath(), TraceDir: current.Dir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(queryHits) == 0 || !strings.Contains(queryHits[0].Ref, "session:past-alpha | ") {
		t.Fatalf("expected past workspace match with qualified ref, got %+v", queryHits)
	}
	eventHits, err := SearchSessionHistory(HistorySearchInput{
		Query: "src/cobalt.go", SessionScope: "workspace", WorkspaceTraceRoot: root, WorkspaceDir: workA,
		CurrentSessionID: "current-session", TraceFile: current.FilePath(), TraceDir: current.Dir(),
	})
	if err != nil || len(eventHits) == 0 || eventHits[0].Source != SearchSourceTraceEvent {
		t.Fatalf("expected code_step changed_files trace event hit: hits=%+v err=%v", eventHits, err)
	}
	fileHits, err := SearchSessionHistory(HistorySearchInput{
		Query: "src/edited-cobalt.go", SessionScope: "workspace", WorkspaceTraceRoot: root, WorkspaceDir: workA,
		CurrentSessionID: "current-session", TraceFile: current.FilePath(), TraceDir: current.Dir(),
	})
	if err != nil || len(fileHits) == 0 || fileHits[0].Source != SearchSourceTraceEvent {
		t.Fatalf("expected file_edit path trace event hit: hits=%+v err=%v", fileHits, err)
	}

	activeHits, err := SearchSessionHistory(HistorySearchInput{
		Query: "comet", SessionScope: "workspace", WorkspaceTraceRoot: root, WorkspaceDir: workA,
		CurrentSessionID: "current-session", TraceFile: current.FilePath(), TraceDir: current.Dir(),
		CoveredThroughSeq: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(activeHits) != 0 {
		t.Fatalf("workspace search leaked current active live tail: %+v", activeHits)
	}
}

func TestWorkspaceSelfTargetUsesCurrentSessionAndRejectsActiveTail(t *testing.T) {
	archived := []SequencedMessage{{Seq: 1, Msg: textMessage(model.RoleUser, "archived self history")}}
	base := HistorySearchInput{
		Query: "archived self", SessionScope: "workspace", TargetSessionID: "current-1",
		CurrentSessionID: "current-1", ArchivedMessages: archived, CoveredThroughSeq: 1,
	}
	hits, err := SearchSessionHistory(base)
	if err != nil || len(hits) == 0 {
		t.Fatalf("in-memory self-target should search without a workspace trace root: hits=%v err=%v", hits, err)
	}

	for _, ref := range []string{"seq:1-3", "session:current-1 | seq:1-3"} {
		input := HistorySearchInput{
			Ref: ref, SessionScope: "workspace", TargetSessionID: "current-1", CurrentSessionID: "current-1",
			ArchivedMessages: archived, CoveredThroughSeq: 0,
		}
		if _, err := SearchSessionHistory(input); err == nil || !strings.Contains(err.Error(), "active live tail") {
			t.Fatalf("self-target ref %q must reject the active tail, got err=%v", ref, err)
		}
	}
}

func TestWorkspaceRejectsEscapingTraceAndSummarySymlinks(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	workDir := t.TempDir()
	for _, name := range []string{"trace.jsonl", summaryFileName} {
		t.Run(name, func(t *testing.T) {
			writer := createWorkspaceTrace(t, root, "symlink-session-"+strings.ReplaceAll(name, ".", "-"), workDir, "local trace")
			closeTrace(t, writer)
			sessionID := "symlink-session-" + strings.ReplaceAll(name, ".", "-")
			sessionDir := filepath.Join(root, sessionID)
			outsidePath := filepath.Join(outside, name)
			if err := os.WriteFile(outsidePath, []byte("outside data"), 0o600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(sessionDir, name)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outsidePath, path); err != nil {
				t.Fatal(err)
			}
			if _, ok := readSessionSummary(root, sessionID); ok {
				t.Fatalf("readSessionSummary accepted symlinked %s", name)
			}
			if name == "trace.jsonl" {
				resolvedRoot, err := resolveWorkspaceTraceRoot(root)
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := persistedSessionInput(resolvedRoot, SessionSummary{SessionID: sessionID}, "seq:1", ""); err == nil {
					t.Fatal("persisted session loader accepted symlinked trace.jsonl")
				}
			}
		})
	}
}

func TestWorkspaceRejectsSpoofedSummaryIdentityAndWorkDir(t *testing.T) {
	root := t.TempDir()
	workA, workB := t.TempDir(), t.TempDir()
	writer := createWorkspaceTrace(t, root, "actual-session", workA, "private actual workspace phrase 88021")
	closeTrace(t, writer)
	path := filepath.Join(root, "actual-session", summaryFileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var summary persistedSessionSummary
	if err := json.Unmarshal(raw, &summary); err != nil {
		t.Fatal(err)
	}
	summary.SessionID = "other-session"
	summary.WorkDir = workB
	raw, err = json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := readSessionSummary(root, "actual-session"); ok {
		t.Fatal("readSessionSummary accepted a summary with another session_id")
	}
	if hits, err := SearchSessionHistory(HistorySearchInput{
		Query: "private actual workspace", SessionScope: "workspace", WorkspaceTraceRoot: root,
		WorkspaceDir: workB, CurrentSessionID: "live-session",
	}); err != nil || len(hits) != 0 {
		t.Fatalf("spoofed summary leaked the actual workspace into another workspace: hits=%v err=%v", hits, err)
	}
	summary.SessionID = "actual-session"
	raw, err = json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SearchSessionHistory(HistorySearchInput{
		TargetSessionID: "actual-session", SessionScope: "workspace", WorkspaceTraceRoot: root,
		WorkspaceDir: workB, CurrentSessionID: "live-session", Query: "private actual workspace",
	}); err == nil || !strings.Contains(err.Error(), "work directory") {
		t.Fatalf("targeted session did not re-verify trace session_start WorkDir: err=%v", err)
	}
}

func TestReadAllTraceMessagesRollsBackFailedAttemptBeforeRetry(t *testing.T) {
	traceFile := filepath.Join(t.TempDir(), "trace.jsonl")
	lines := []string{
		`{"type":"user_message","seq":1,"turn":2,"text":"failed attempt marker"}`,
		`{"type":"turn_summary","turn":2,"error":"failed"}`,
		`{"type":"user_message","seq":2,"turn":2,"text":"successful retry marker"}`,
		`{"type":"assistant_message","seq":3,"turn":2,"message":{"role":"assistant","blocks":[{"kind":"text","text":"retry succeeded"}]}}`,
	}
	if err := os.WriteFile(traceFile, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	messages, err := readAllTraceMessages(traceFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 2 || verbatimMessageText(messages[0].msg) != "successful retry marker" || verbatimMessageText(messages[1].msg) != "retry succeeded" {
		t.Fatalf("failed attempt was not rolled back independently of retry: %+v", messages)
	}
}

func TestReadAllTraceMessagesLegacyCompactionAndTrailingToolCall(t *testing.T) {
	traceFile := filepath.Join(t.TempDir(), "trace.jsonl")
	lines := []string{
		`{"type":"user_message","turn":1,"text":"before legacy compaction"}`,
		`{"type":"compaction","first_kept_seq":3,"summary":"legacy"}`,
		`{"type":"user_message","turn":2,"text":"after legacy compaction"}`,
		`{"type":"assistant_message","turn":2,"message":{"role":"assistant","blocks":[{"kind":"text","text":"invoke"},{"kind":"tool_call","name":"run","input":{}}]}}`,
	}
	if err := os.WriteFile(traceFile, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	messages, err := readAllTraceMessages(traceFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 2 || messages[0].seq != 1 || messages[1].seq != 3 {
		t.Fatalf("legacy compaction sequence drift or trailing tool call was retained: %+v", messages)
	}
}

func TestVerbatimSeqInspectionScrubsSessionEnvAndPreservesImages(t *testing.T) {
	input := HistorySearchInput{
		Ref: "seq:1-2", CoveredThroughSeq: 2,
		ArchivedMessages: []SequencedMessage{
			{Seq: 1, Msg: model.Message{Role: model.RoleUser, Blocks: []model.Block{
				{Kind: model.BlockText, Text: "<session_env>secret env data</session_env>visible question"},
				{Kind: model.BlockImage, MediaType: "image/png"},
			}}},
			{Seq: 2, Msg: textMessage(model.RoleAssistant, "answer")},
		},
	}
	hits, err := SearchSessionHistory(input)
	if err != nil || len(hits) != 1 {
		t.Fatalf("inspect in-memory seq: hits=%v err=%v", hits, err)
	}
	if strings.Contains(hits[0].Snippet, "secret env data") || !strings.Contains(hits[0].Snippet, "visible question") || !strings.Contains(hits[0].Snippet, "[image: image/png]") {
		t.Fatalf("verbatim in-memory transcript leaked session env or lost image marker: %q", hits[0].Snippet)
	}
}

func TestWorkspaceSeqRangeExtremesAndMalformedSessionRefs(t *testing.T) {
	maxInt := int(^uint(0) >> 1)
	start, end, around, ok := parseSeqRef(fmt.Sprintf("seq:1-%d", maxInt))
	if !ok || start != 1 || end != maxInt || around {
		t.Fatalf("extreme seq range did not parse safely: %d..%d around=%t ok=%t", start, end, around, ok)
	}
	if _, err := inspectSeqRange(HistorySearchInput{CoveredThroughSeq: maxInt, ArchivedMessages: []SequencedMessage{{Seq: 1, Msg: textMessage(model.RoleUser, "one")}}}, maxInt, maxInt, true, 0, 0); err == nil || strings.Contains(err.Error(), "-") {
		t.Fatalf("extreme around range overflowed: err=%v", err)
	}
	for _, ref := range []string{"session: | seq:1", "session:past-1"} {
		if _, err := SearchSessionHistory(HistorySearchInput{Ref: ref, SessionScope: "workspace"}); err == nil {
			t.Fatalf("malformed workspace ref %q was accepted", ref)
		} else if ref == "session: | seq:1" && !strings.Contains(err.Error(), "missing session ID") {
			t.Fatalf("empty session ID error is unclear: %v", err)
		} else if ref == "session:past-1" && !strings.Contains(err.Error(), "expected 'session:<id> | <inner_ref>'") {
			t.Fatalf("bare session ref error is unclear: %v", err)
		}
	}
	if _, err := SearchSessionHistory(HistorySearchInput{
		Ref: "session:past-1 | seq:1", TargetSessionID: "other-session", SessionScope: "workspace",
	}); err == nil || !strings.Contains(err.Error(), "conflicting session_id") {
		t.Fatalf("disagreeing session_id and ref did not report a conflict: %v", err)
	}
}

func TestWorkspaceSessionHitSnippetsAreBoundedAndUTF8Safe(t *testing.T) {
	snippet := strings.Repeat("界", 2000)
	hits := listWorkspaceSessionHits([]SessionSummary{{SessionID: "large", FirstPrompt: snippet, LastPrompt: snippet}}, HistorySearchInput{})
	if len(hits) != 1 || len(hits[0].Snippet) > maxHistorySnippetBytesCompact || !utf8.ValidString(hits[0].Snippet) {
		t.Fatalf("workspace session hit exceeded compact snippet budget or split UTF-8: len=%d", len(hits[0].Snippet))
	}
}

func TestPersistedWorkspaceScanDoesNotReadAttachments(t *testing.T) {
	root, workDir := t.TempDir(), t.TempDir()
	sessionDir := filepath.Join(root, "no-attachment-io")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	trace := strings.Join([]string{
		fmt.Sprintf(`{"type":"session_start","session_id":"no-attachment-io","work_dir":%q}`, workDir),
		`{"type":"user_message","seq":1,"turn":1,"text":"searchable text","attachments":[{"path":"attachments/missing.png","media_type":"image/png"}]}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(sessionDir, "trace.jsonl"), []byte(trace), 0o600); err != nil {
		t.Fatal(err)
	}
	resolvedRoot, err := resolveWorkspaceTraceRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	input, scan, err := persistedSessionInput(resolvedRoot, SessionSummary{SessionID: "no-attachment-io"}, "", workDir)
	if err != nil {
		t.Fatalf("lightweight trace scan tried to read attachment sidecar: %v", err)
	}
	candidates := collectPersistedSessionCandidates(input, scan)
	if len(candidates) == 0 || !strings.Contains(candidates[0].body, "searchable text") {
		t.Fatalf("single-pass trace scan did not retain archived candidates: %+v", candidates)
	}
}

func TestCompartmentIndexSkipsLegacyZeroAndFlattensP4(t *testing.T) {
	hits, err := SearchSessionHistory(HistorySearchInput{
		Ref: "index", Compartments: []Compartment{
			{ID: 0, P4: "legacy hidden"},
			{ID: 1, P4: "first line\nsecond line"},
		},
	})
	if err != nil || len(hits) != 1 {
		t.Fatalf("inspect index: hits=%v err=%v", hits, err)
	}
	if strings.Contains(hits[0].Snippet, "C0") || strings.Contains(hits[0].Snippet, "legacy hidden") || strings.Contains(hits[0].Snippet, "\nsecond line") || !strings.Contains(hits[0].Snippet, "first line second line") {
		t.Fatalf("compartment index exposed legacy zero or multiline P4: %q", hits[0].Snippet)
	}
}

func TestForkTracePreservesSummaryL1Metadata(t *testing.T) {
	root, workDir := t.TempDir(), t.TempDir()
	writer := createWorkspaceTrace(t, root, "fork-source", workDir, "first prompt")
	if err := writer.RecordUserMessage(2, "last prompt", ""); err != nil {
		t.Fatal(err)
	}
	if err := writer.RecordFileEdit(FileEditRecord{Turn: 2, Step: 1, Path: "src/forked.go"}); err != nil {
		t.Fatal(err)
	}
	if err := writer.RecordCallStepResult("", 2, 1, "update forked module", "steps/001.ts", "", ExecResult{}); err != nil {
		t.Fatal(err)
	}
	closeTrace(t, writer)
	forked, err := ForkTrace(root, "fork-source", ForkTraceOptions{NewSessionID: "fork-copy"})
	if err != nil {
		t.Fatal(err)
	}
	summary, ok := readSessionSummary(root, forked.SessionID)
	if !ok || summary.GitHead != "abc123" || summary.LastPrompt != "last prompt" || len(summary.TouchedFiles) != 1 || summary.TouchedFiles[0] != "src/forked.go" || len(summary.StepIntents) != 1 || summary.StepIntents[0] != "update forked module" {
		t.Fatalf("fork summary did not preserve L1 metadata: summary=%+v ok=%t", summary, ok)
	}
}

func TestWorkspaceStepOutputRefRoundTripsAcrossSessions(t *testing.T) {
	root, work := t.TempDir(), t.TempDir()
	past := createWorkspaceTrace(t, root, "past-step-session", work, "old prompt")
	stepPath := filepath.Join(past.Dir(), "steps", "004_probe.out.txt")
	if err := os.MkdirAll(filepath.Dir(stepPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stepPath, []byte("first ordinary line\nunique cobalt readthrough marker\nlast ordinary line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	closeTrace(t, past)

	searchInput := HistorySearchInput{
		Query: "unique cobalt readthrough marker", SessionScope: "workspace", WorkspaceTraceRoot: root,
		WorkspaceDir: work, CurrentSessionID: "current-session",
	}
	hits, err := SearchSessionHistory(searchInput)
	if err != nil || len(hits) == 0 {
		t.Fatalf("workspace step output search failed: hits=%+v err=%v", hits, err)
	}
	wantPrefix := "session:past-step-session | steps/004_probe.out.txt:L"
	if hits[0].Source != SearchSourceStepOutput || !strings.HasPrefix(hits[0].Ref, wantPrefix) {
		t.Fatalf("step output ref should identify its session and line range, got %+v", hits[0])
	}

	readHits, err := SearchSessionHistory(HistorySearchInput{
		Ref: hits[0].Ref, WorkspaceTraceRoot: root, WorkspaceDir: work, CurrentSessionID: "current-session",
	})
	if err != nil || len(readHits) == 0 || !strings.Contains(readHits[0].Snippet, "unique cobalt readthrough marker") {
		t.Fatalf("returned workspace step ref did not read back its matching line: hits=%+v err=%v", readHits, err)
	}
}

func TestWorkspaceCurrentSessionPrefixKeepsActiveTailHidden(t *testing.T) {
	root, work := t.TempDir(), t.TempDir()
	current := createWorkspaceTrace(t, root, "current-prefix-session", work, "unique active tail comet")
	defer closeTrace(t, current)

	hits, err := SearchSessionHistory(HistorySearchInput{
		Query: "unique active tail comet", TargetSessionID: "current-prefix", WorkspaceTraceRoot: root,
		WorkspaceDir: work, CurrentSessionID: "current-prefix-session",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Fatalf("unique current-session prefix leaked the live tail: %+v", hits)
	}
}

func TestSeqReadthroughToleratesCrashTailAndCleansFailedTurn(t *testing.T) {
	traceFile := filepath.Join(t.TempDir(), "trace.jsonl")
	trace := strings.Join([]string{
		`{"type":"user_message","seq":1,"turn":1,"text":"<session_env>private environment</session_env>\nvisible prompt","attachments":[{"path":"image.png","media_type":"image/png"}]}`,
		`{"type":"assistant_message","seq":2,"turn":1,"message":{"role":"assistant","blocks":[{"kind":"text","text":"visible answer"}]}}`,
		`{"type":"user_message","seq":3,"turn":2,"text":"unanswered failed prompt marker"}`,
		`{"type":"turn_summary","turn":2,"error":"provider stopped"}`,
		"   ",
		`{"type":"user_message","seq":4,"turn":3,"text":"survives truncated tail"}`,
		`{"type":"assistant_message","seq":5,"turn":3,"message":{"role":"assistant","blocks":[{"kind":"text","text":"complete"}]}}`,
		`{"type":"assistant_message","seq":6,"turn":3,"message":`,
		"",
	}, "\n")
	if err := os.WriteFile(traceFile, []byte(trace), 0o600); err != nil {
		t.Fatal(err)
	}
	hits, err := SearchSessionHistory(HistorySearchInput{Ref: "seq:1-5", TraceFile: traceFile, CoveredThroughSeq: 5})
	if err != nil || len(hits) == 0 {
		t.Fatalf("seq readthrough did not tolerate blank line and truncated final event: hits=%+v err=%v", hits, err)
	}
	snippet := hits[0].Snippet
	for _, want := range []string{"visible prompt", "visible answer", "[image: image/png]", "survives truncated tail"} {
		if !strings.Contains(snippet, want) {
			t.Errorf("seq snippet missing %q: %s", want, snippet)
		}
	}
	for _, unwanted := range []string{"private environment", "unanswered failed prompt marker"} {
		if strings.Contains(snippet, unwanted) {
			t.Errorf("seq snippet unexpectedly contains %q: %s", unwanted, snippet)
		}
	}
}

func TestWorkspaceRefRejectsConflictingSessionID(t *testing.T) {
	root, work := t.TempDir(), t.TempDir()
	for _, id := range []string{"past-one", "past-two"} {
		closeTrace(t, createWorkspaceTrace(t, root, id, work, "persisted prompt"))
	}
	_, err := SearchSessionHistory(HistorySearchInput{
		TargetSessionID: "past-one", Ref: "session:past-two | seq:1", WorkspaceTraceRoot: root, WorkspaceDir: work,
	})
	if err == nil || !strings.Contains(err.Error(), "conflicting session_id") {
		t.Fatalf("conflicting session_id and ref should fail explicitly, got %v", err)
	}
}

func TestWorkspaceTargetSeqReadthroughAndStepOutputCoverage(t *testing.T) {
	root := t.TempDir()
	work := t.TempDir()
	writer := createWorkspaceTrace(t, root, "target-session", work, "ancient sequence fact 3157")
	if err := writer.RecordAssistantMessage(1, model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "assistant retained detail"}}}); err != nil {
		t.Fatal(err)
	}
	if err := writer.RecordFileEdit(FileEditRecord{Turn: 1, Step: 2, Path: "src/target.go", EditsApplied: 1}); err != nil {
		t.Fatal(err)
	}
	if err := writer.RecordCompartment(Compartment{ID: 1, Turn: 1, StartSeq: 1, EndSeq: 3, Importance: 50, P1: "summary of target fact", P4: "target fact anchor"}); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(writer.Dir(), "steps", "003_probe.out.txt")
	if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
		t.Fatal(err)
	}
	large := strings.Repeat("padding\n", 40*1024) + "needle_after_300_kib"
	if err := os.WriteFile(outPath, []byte(large), 0o600); err != nil {
		t.Fatal(err)
	}
	closeTrace(t, writer)

	search := func(query, ref string) ([]HistorySearchHit, error) {
		return SearchSessionHistory(HistorySearchInput{
			Query: query, Ref: ref, TargetSessionID: "target-sess", WorkspaceTraceRoot: root,
			WorkspaceDir: work, CurrentSessionID: "new-session",
		})
	}
	seqHits, err := search("", "seq:1-3")
	if err != nil || len(seqHits) == 0 || !strings.Contains(seqHits[0].Snippet, "ancient sequence fact") {
		t.Fatalf("targeted seq read-through failed: hits=%+v err=%v", seqHits, err)
	}
	shorthand, err := SearchSessionHistory(HistorySearchInput{
		Ref: "session:target-session | seq #3", WorkspaceTraceRoot: root, WorkspaceDir: work, CurrentSessionID: "new-session",
	})
	if err != nil || len(shorthand) == 0 || !strings.Contains(shorthand[0].Ref, "session:target-session | ") {
		t.Fatalf("session-qualified ref shorthand failed: hits=%+v err=%v", shorthand, err)
	}
	for _, ref := range []string{"C1:raw", "index"} {
		hits, refErr := search("", ref)
		if refErr != nil || len(hits) == 0 {
			t.Fatalf("targeted compartment ref %q failed: hits=%+v err=%v", ref, hits, refErr)
		}
	}
	stepHits, err := search("needle_after_300_kib", "")
	if err != nil || len(stepHits) == 0 || !strings.Contains(stepHits[0].Snippet, "needle_after_300_kib") {
		t.Fatalf("step output beyond 300 KiB was not searchable: hits=%+v err=%v", stepHits, err)
	}
	stepRef, err := search("", "steps/003_probe.out.txt:L40961-L40961")
	if err != nil || len(stepRef) == 0 || !strings.Contains(stepRef[0].Snippet, "needle_after_300_kib") {
		t.Fatalf("targeted step output ref failed: hits=%+v err=%v", stepRef, err)
	}
	short, err := SearchSessionHistory(HistorySearchInput{Query: "target", SessionScope: "invalid"})
	if err == nil || short != nil {
		t.Fatalf("invalid scope should be rejected, got hits=%v err=%v", short, err)
	}
}

func TestWorkspaceSessionPrefixAmbiguityAndConfinement(t *testing.T) {
	root := t.TempDir()
	work := t.TempDir()
	for _, id := range []string{"ambiguous-one", "ambiguous-two"} {
		writer := createWorkspaceTrace(t, root, id, work, "persisted session")
		closeTrace(t, writer)
	}
	base := HistorySearchInput{Query: "persisted", WorkspaceTraceRoot: root, WorkspaceDir: work}
	base.TargetSessionID = "ambiguous"
	if _, err := SearchSessionHistory(base); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("ambiguous session prefix should be rejected, got %v", err)
	}
	base.TargetSessionID = "../ambiguous-one"
	if _, err := SearchSessionHistory(base); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("path traversal session ID should not resolve, got %v", err)
	}

	outside := filepath.Join(t.TempDir(), "outside.out.txt")
	if err := os.WriteFile(outside, []byte("outside secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	steps := filepath.Join(root, "ambiguous-one", "steps")
	if err := os.MkdirAll(steps, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(steps, "escape.out.txt")); err != nil {
		t.Fatal(err)
	}
	base.TargetSessionID = "ambiguous-one"
	base.Ref = "steps/escape.out.txt"
	base.Query = ""
	if hits, err := SearchSessionHistory(base); err == nil || hits != nil {
		t.Fatalf("symlink step output should be rejected: hits=%+v err=%v", hits, err)
	}
}

func TestCurrentSeqAndCompartmentReadthroughHonorsVisibility(t *testing.T) {
	archived := []SequencedMessage{
		{Seq: 1, Msg: model.Message{Role: model.RoleUser, Blocks: []model.Block{{Kind: model.BlockText, Text: "archived user detail"}}}},
		{Seq: 2, Msg: model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockThinking, Text: "private thought"}, {Kind: model.BlockText, Text: "archived answer"}}}},
	}
	input := HistorySearchInput{
		CoveredThroughSeq: 2,
		ArchivedMessages:  archived,
		Compartments:      []Compartment{{ID: 1, StartSeq: 1, EndSeq: 2, P1: "full summary", P4: "topic anchor"}},
		ActiveM0Tiers:     map[int]DecayTier{1: TierP5},
	}
	seq, err := SearchSessionHistory(HistorySearchInput{Ref: "seq #2 (turn 1, assistant)", CoveredThroughSeq: 2, ArchivedMessages: archived})
	if err != nil || len(seq) == 0 || strings.Contains(seq[0].Snippet, "private thought") {
		t.Fatalf("in-memory seq read-through should skip thinking blocks: hits=%+v err=%v", seq, err)
	}
	if _, err := SearchSessionHistory(HistorySearchInput{Ref: "seq:3", CoveredThroughSeq: 2, ArchivedMessages: archived}); err == nil || !strings.Contains(err.Error(), "active live tail") {
		t.Fatalf("uncompacted seq should be rejected as active tail, got %v", err)
	}
	raw, err := SearchSessionHistory(HistorySearchInput{Ref: "c1:raw", CoveredThroughSeq: 2, ArchivedMessages: archived, Compartments: input.Compartments, ActiveM0Tiers: input.ActiveM0Tiers})
	if err != nil || len(raw) == 0 || !strings.Contains(raw[0].Snippet, "archived answer") {
		t.Fatalf("C1:raw should read verbatim archived messages: hits=%+v err=%v", raw, err)
	}
	catalog, err := SearchSessionHistory(HistorySearchInput{Ref: "index", Compartments: input.Compartments, ActiveM0Tiers: input.ActiveM0Tiers})
	if err != nil || len(catalog) == 0 || !strings.Contains(catalog[0].Snippet, "C1 · seq 1..2 · tier P5 · topic anchor") {
		t.Fatalf("index should expose compartment scent and tier: hits=%+v err=%v", catalog, err)
	}
}

func TestReadOnlyRunTurnRecallsAcrossWorkspaceSessions(t *testing.T) {
	ctx := context.Background()
	root, work := t.TempDir(), t.TempDir()
	past, err := NewTraceWriter(root, "prior-session", SessionMeta{SessionID: "prior-session", Provider: "test", Model: "model-x", WorkDir: work})
	if err != nil {
		t.Fatal(err)
	}
	if err := past.RecordUserMessage(1, "Remember the reliability principle: retry only idempotent writes.", ""); err != nil {
		t.Fatal(err)
	}
	if err := past.RecordAssistantMessage(1, model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "Retries can duplicate non-idempotent writes."}}}); err != nil {
		t.Fatal(err)
	}
	closeTrace(t, past)

	var listResult, searchResult, seqResult string
	client := &fakeModel{responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
		func(req model.Request) (model.Response, []model.StreamEvent, error) {
			if !hasAdvertisedTool(req.Tools, searchHistoryToolName) {
				t.Errorf("read-only session did not advertise search_history")
			}
			return makeToolCallResponse("list_sessions", searchHistoryToolName, `{"intent":"List sessions","list_workspace_sessions":true}`), nil, nil
		},
		func(req model.Request) (model.Response, []model.StreamEvent, error) {
			listResult = findToolResultByID(req.Messages, "list_sessions")
			return makeToolCallResponse("search_prior", searchHistoryToolName, `{"intent":"Search reliability","session_scope":"workspace","query":"reliability principle"}`), nil, nil
		},
		func(req model.Request) (model.Response, []model.StreamEvent, error) {
			searchResult = findToolResultByID(req.Messages, "search_prior")
			return makeToolCallResponse("read_seq", searchHistoryToolName, `{"intent":"Read prior sequence","session_id":"prior-sess","ref":"seq:1-2"}`), nil, nil
		},
		func(req model.Request) (model.Response, []model.StreamEvent, error) {
			seqResult = findToolResultByID(req.Messages, "read_seq")
			return makeTextResponse("The prior session says to retry only idempotent writes."), nil, nil
		},
	}}
	sandbox := &fakeSandbox{spec: SandboxSpec{Name: "test", Language: "typescript", Filesystem: "workspace-ro"}}
	session, err := NewSession(client, sandbox, Config{TraceDir: root, WorkDir: work, SessionID: "fresh-session", Model: "test-model", ReadOnly: true})
	if err != nil {
		t.Fatalf("NewSession(read-only): %v", err)
	}
	defer session.Close(ctx)
	if _, err := session.RunTurn(ctx, "Recall the reliability principle from an earlier session.", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	checks := map[string][2]string{
		"workspace session listing": {listResult, "session:prior-session"},
		"cross-session search":      {searchResult, "retry only idempotent writes"},
		"verbatim seq read":         {seqResult, "Retries can duplicate non-idempotent writes."},
	}
	for label, check := range checks {
		if !strings.Contains(check[0], check[1]) {
			t.Fatalf("%s missing %q: %s", label, check[1], check[0])
		}
	}
}

func TestWorkspaceSummaryTriageRanksMetadataAndBackfillsRecentSessions(t *testing.T) {
	root, work := t.TempDir(), t.TempDir()
	for index := 0; index < maxWorkspaceSearchSessions+4; index++ {
		id := fmt.Sprintf("session-%02d", index)
		writer := createWorkspaceTrace(t, root, id, work, "ordinary prompt")
		if index == maxWorkspaceSearchSessions+3 {
			if err := writer.RecordFileEdit(FileEditRecord{Turn: 1, Step: 1, Path: "src/needle.go"}); err != nil {
				t.Fatal(err)
			}
		}
		closeTrace(t, writer)
	}
	summaries, err := listWorkspaceSummaries(root, work)
	if err != nil {
		t.Fatal(err)
	}
	triaged := triageWorkspaceSummaries(summaries, HistorySearchInput{Query: "needle", WorkspaceDir: work})
	if len(triaged) != maxWorkspaceSearchSessions {
		t.Fatalf("triage returned %d sessions, want %d", len(triaged), maxWorkspaceSearchSessions)
	}
	if triaged[0].summary.SessionID != "session-35" {
		t.Fatalf("metadata match should be scanned first, got %q", triaged[0].summary.SessionID)
	}
	seen := make(map[string]bool, len(triaged))
	for _, candidate := range triaged {
		seen[candidate.summary.SessionID] = true
	}
	if len(seen) != maxWorkspaceSearchSessions {
		t.Fatalf("triage returned duplicate sessions: %+v", triaged)
	}
}

func TestWorkspaceStructuredFiltersPropagateToPersistedSessions(t *testing.T) {
	root, work := t.TempDir(), t.TempDir()
	writer := createWorkspaceTrace(t, root, "filtered-session", work, "unrelated prompt")
	if err := writer.RecordFileEdit(FileEditRecord{Turn: 1, Step: 1, Path: "src/filtered.go", EditsApplied: 1}); err != nil {
		t.Fatal(err)
	}
	closeTrace(t, writer)
	hits, err := SearchSessionHistory(HistorySearchInput{
		SessionScope: "workspace", WorkspaceTraceRoot: root, WorkspaceDir: work,
		CurrentSessionID: "current-session", EventType: "file_edit", PathGlob: "src/*.go", TurnRange: "1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 || hits[0].Source != SearchSourceTraceEvent || !strings.Contains(hits[0].Ref, "filtered-session") {
		t.Fatalf("query-less structured workspace filter did not reach persisted trace candidates: %+v", hits)
	}
}

func TestWorkspaceSummaryTriageRecallsOldSessionForQueryAndPath(t *testing.T) {
	root, work := t.TempDir(), t.TempDir()
	matchingID := "session-03"
	for index := 0; index < maxWorkspaceSearchSessions+12; index++ {
		id := fmt.Sprintf("session-%02d", index)
		prompt := "ordinary workspace prompt"
		if id == matchingID {
			prompt = "deep triage needle"
		}
		writer := createWorkspaceTrace(t, root, id, work, prompt)
		if id == matchingID {
			if err := writer.RecordFileEdit(FileEditRecord{Turn: 1, Step: 1, Path: "src/old-match.go", EditsApplied: 1}); err != nil {
				t.Fatal(err)
			}
		}
		closeTrace(t, writer)
	}

	queryHits, err := SearchSessionHistory(HistorySearchInput{
		Query: "deep triage needle", SessionScope: "workspace", WorkspaceTraceRoot: root, WorkspaceDir: work,
	})
	if err != nil || len(queryHits) == 0 || !strings.Contains(queryHits[0].Ref, matchingID) {
		t.Fatalf("old summary match was not recalled by query triage: hits=%+v err=%v", queryHits, err)
	}
	pathHits, err := SearchSessionHistory(HistorySearchInput{
		SessionScope: "workspace", WorkspaceTraceRoot: root, WorkspaceDir: work, PathGlob: "**/old-match.go",
	})
	if err != nil || len(pathHits) == 0 || !strings.Contains(pathHits[0].Ref, matchingID) {
		t.Fatalf("old summary match was not recalled by path triage: hits=%+v err=%v", pathHits, err)
	}
}
