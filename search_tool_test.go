package hyperion

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"hyperion/model"
)

func TestSearchTokenizerAndPhraseRanking(t *testing.T) {
	// 1. Direct tokenizer checks across camelCase, snake_case, slash paths, and CJK bigrams.
	camelTokens := tokenizeSearchText("ComputeCompartmentTiers")
	for _, want := range []string{"computecompartmenttiers", "compute", "compartment", "tiers", "computecompartment", "compartmenttiers"} {
		if !slices.Contains(camelTokens, want) {
			t.Fatalf("camelCase tokens %v missing %q", camelTokens, want)
		}
	}

	snakeTokens := tokenizeSearchText("first_kept_seq")
	for _, want := range []string{"first_kept_seq", "first", "kept", "seq"} {
		if !slices.Contains(snakeTokens, want) {
			t.Fatalf("snake_case tokens %v missing %q", snakeTokens, want)
		}
	}

	slashTokens := tokenizeSearchText("steps/004_probe.out.txt")
	for _, want := range []string{"steps/004_probe.out.txt", "steps/004", "steps", "004", "probe", "out", "txt"} {
		if !slices.Contains(slashTokens, want) {
			t.Fatalf("slash path tokens %v missing %q", slashTokens, want)
		}
	}

	cjkDecayTokens := tokenizeSearchText("预算衰减曲线")
	for _, want := range []string{"预算", "衰减", "曲线", "预", "衰", "线"} {
		if !slices.Contains(cjkDecayTokens, want) {
			t.Fatalf("CJK decay tokens %v missing %q", cjkDecayTokens, want)
		}
	}
	cjkArchiveTokens := tokenizeSearchText("历史归档检索")
	for _, want := range []string{"历史", "归档", "检索", "历", "档", "索"} {
		if !slices.Contains(cjkArchiveTokens, want) {
			t.Fatalf("CJK archive tokens %v missing %q", cjkArchiveTokens, want)
		}
	}

	// 2. End-to-end SearchSessionHistory identifier & CJK bigram recall.
	archived := []SequencedMessage{
		{Seq: 1, Msg: textMessage(model.RoleAssistant, "Invoked ComputeCompartmentTiers to solve compartment decay pressure.")},
		{Seq: 2, Msg: textMessage(model.RoleAssistant, "Recorded compaction checkpoint with first_kept_seq boundary.")},
		{Seq: 3, Msg: textMessage(model.RoleAssistant, "Saved diagnostic artifact to steps/004_probe.out.txt for audit.")},
		{Seq: 4, Msg: textMessage(model.RoleUser, "请解释预算衰减曲线如何控制上下文窗口。")},
		{Seq: 5, Msg: textMessage(model.RoleAssistant, "历史归档检索支持按需召回早期决策细节。")},
	}
	queryExpectations := []struct {
		query       string
		wantRefSub  string
		wantSnippet string
	}{
		{query: "compartment tiers", wantRefSub: "seq #1", wantSnippet: "ComputeCompartmentTiers"},
		{query: "kept seq", wantRefSub: "seq #2", wantSnippet: "first_kept_seq"},
		{query: "steps/004 probe", wantRefSub: "seq #3", wantSnippet: "steps/004_probe.out.txt"},
		{query: "衰减曲线", wantRefSub: "seq #4", wantSnippet: "预算衰减曲线"},
		{query: "归档检索", wantRefSub: "seq #5", wantSnippet: "历史归档检索"},
	}
	for _, tc := range queryExpectations {
		hits, err := SearchSessionHistory(HistorySearchInput{
			Query:             tc.query,
			Limit:             5,
			CoveredThroughSeq: 5,
			ArchivedMessages:  archived,
		})
		if err != nil {
			t.Fatalf("SearchSessionHistory(%q) unexpected error: %v", tc.query, err)
		}
		if len(hits) == 0 {
			t.Fatalf("SearchSessionHistory(%q) returned 0 hits", tc.query)
		}
		if !strings.Contains(hits[0].Ref, tc.wantRefSub) || !strings.Contains(hits[0].Snippet, tc.wantSnippet) {
			t.Fatalf("SearchSessionHistory(%q) top hit = %+v, want ref %q and snippet %q", tc.query, hits[0], tc.wantRefSub, tc.wantSnippet)
		}
	}

	// 3. Exact phrase bonus ranks exact phrase match strictly above scattered single-term matches.
	phraseCandidates := []SequencedMessage{
		{
			Seq: 1,
			Msg: textMessage(model.RoleAssistant, "root metrics show cause analysis after deadlock check"),
		},
		{
			Seq: 2,
			Msg: textMessage(model.RoleAssistant, "confirmed deadlock root cause inside scheduler mutex"),
		},
	}
	phraseHits, err := SearchSessionHistory(HistorySearchInput{
		Query:             "deadlock root cause",
		Limit:             5,
		CoveredThroughSeq: 2,
		ArchivedMessages:  phraseCandidates,
	})
	if err != nil {
		t.Fatalf("phrase SearchSessionHistory error: %v", err)
	}
	if len(phraseHits) != 2 {
		t.Fatalf("expected 2 phrase hits, got %d: %+v", len(phraseHits), phraseHits)
	}
	if !strings.Contains(phraseHits[0].Ref, "seq #2") {
		t.Fatalf("expected exact phrase candidate seq #2 first, got %+v", phraseHits)
	}
	if phraseHits[0].Score-phraseHits[1].Score < phraseSubstringBonus-0.25 {
		t.Fatalf("expected phrase bonus advantage (~%.1f), got %.3f vs %.3f", phraseSubstringBonus, phraseHits[0].Score, phraseHits[1].Score)
	}

	// 4. Empty query/ref validation and separator-only query handling.
	if _, emptyErr := SearchSessionHistory(HistorySearchInput{Query: "   "}); emptyErr == nil || !strings.Contains(emptyErr.Error(), "query or ref must not be empty") {
		t.Fatalf("expected 'query or ref must not be empty' error on blank input, got %v", emptyErr)
	}
	punctHits, punctErr := SearchSessionHistory(HistorySearchInput{
		Query:             "___ ... /// ---",
		CoveredThroughSeq: 2,
		ArchivedMessages:  phraseCandidates,
	})
	if punctErr != nil || len(punctHits) != 0 {
		t.Fatalf("expected nil hits and nil error for separator-only query, got hits=%v err=%v", punctHits, punctErr)
	}
}

func TestSearchHistoryStructuredFiltersAndArgumentValidation(t *testing.T) {
	for _, tc := range []struct {
		raw   string
		valid bool
	}{
		{`{"intent":"find","event_type":"user_message","turn_range":"10-20"}`, true},
		{`{"path_glob":"**/src/*.go","turn_range":">=10"}`, true},
		{`{"query":"needle","turn_range":"12"}`, true},
		{`{"event_type":"unknown"}`, false},
		{`{"path_glob":"../secret"}`, false},
		{`{"path_glob":"[bad"}`, false},
		{`{"turn_range":"20-10"}`, false},
		{`{"intent":"missing everything"}`, false},
		{`{"query":"x","unexpected":true}`, false},
	} {
		if _, err := parseSearchHistoryArgs([]byte(tc.raw)); (err == nil) != tc.valid {
			t.Fatalf("parseSearchHistoryArgs(%s) err=%v, valid=%t", tc.raw, err, tc.valid)
		}
	}

	archived := []SequencedMessage{
		{Seq: 1, Msg: textMessage(model.RoleUser, "first user marker")},
		{Seq: 2, Msg: textMessage(model.RoleAssistant, "second assistant marker")},
		{Seq: 3, Msg: textMessage(model.RoleUser, "third user marker")},
	}
	hits, err := SearchSessionHistory(HistorySearchInput{
		EventType:         "user_message",
		TurnRange:         ">=2",
		CoveredThroughSeq: 3,
		ArchivedMessages:  archived,
	})
	if err != nil || len(hits) != 1 || !strings.Contains(hits[0].Ref, "seq #3") {
		t.Fatalf("queryless structured filter got hits=%+v err=%v", hits, err)
	}
	if _, err := SearchSessionHistory(HistorySearchInput{}); err == nil {
		t.Fatal("expected queryless search without filters to fail")
	}
}

func TestSearchHistoryPathGlobFilters(t *testing.T) {
	traceDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(traceDir, "steps", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	rel := "steps/nested/build.out.txt"
	if err := os.WriteFile(filepath.Join(traceDir, filepath.FromSlash(rel)), []byte("path filter marker\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hits, err := SearchSessionHistory(HistorySearchInput{
		PathGlob:        "**/build.*.txt",
		TraceDir:        traceDir,
		HiddenStepFiles: map[string]bool{rel: true},
	})
	if err != nil || len(hits) != 1 || !strings.HasPrefix(hits[0].Ref, rel+":L") {
		t.Fatalf("path glob filter got hits=%+v err=%v", hits, err)
	}
	misses, err := SearchSessionHistory(HistorySearchInput{
		PathGlob:        "steps/*.go",
		TraceDir:        traceDir,
		HiddenStepFiles: map[string]bool{rel: true},
	})
	if err != nil || len(misses) != 0 {
		t.Fatalf("path glob mismatch got hits=%+v err=%v", misses, err)
	}
}

func TestSearchHistoryEventTypeFiltersCoverTraceEvents(t *testing.T) {
	traceDir := t.TempDir()
	traceFile := filepath.Join(traceDir, "trace.jsonl")
	lines := []string{
		`{"type":"user_message","seq":1,"turn":1,"text":"user marker"}`,
		`{"type":"assistant_message","seq":2,"turn":1,"message":{"role":"assistant","blocks":[{"kind":"text","text":"assistant marker"}]}}`,
		`{"type":"tool_results","seq":3,"turn":1,"blocks":[{"kind":"tool_result","text":"tool marker"}]}`,
		`{"type":"code_step","turn":1,"step":1,"intent":"code marker","script":"go test","out_file":"steps/001.out.txt","exit_code":0,"changed_files":["pkg/main.go"]}`,
		`{"type":"file_edit","turn":1,"step":1,"path":"pkg/edit.go","edits_applied":1,"bytes_written":12}`,
		`{"type":"turn_summary","turn":1,"steps":1,"outcome":"ok"}`,
		`{"type":"compaction","seq":7,"turn":1,"summary":"compaction marker","first_kept_seq":1}`,
	}
	if err := os.WriteFile(traceFile, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, eventType := range []string{"user_message", "assistant_message", "tool_results", "code_step", "file_edit", "turn_summary", "compaction"} {
		hits, err := SearchSessionHistory(HistorySearchInput{
			EventType:         eventType,
			TraceFile:         traceFile,
			CoveredThroughSeq: 7,
		})
		if err != nil || len(hits) == 0 {
			t.Fatalf("event_type=%s hits=%+v err=%v", eventType, hits, err)
		}
	}
	hits, err := SearchSessionHistory(HistorySearchInput{
		EventType:         "code_step",
		PathGlob:          "pkg/*.go",
		TurnRange:         "1",
		TraceFile:         traceFile,
		CoveredThroughSeq: 7,
	})
	if err != nil || len(hits) != 1 || hits[0].Source != SearchSourceTraceEvent {
		t.Fatalf("combined trace filters hits=%+v err=%v", hits, err)
	}
	if _, err := SearchSessionHistory(HistorySearchInput{EventType: "bad", TraceFile: traceFile, CoveredThroughSeq: 7}); err == nil {
		t.Fatal("invalid event_type should fail validation")
	}
}

func TestSearchHistoryStructuredFiltersThroughSessionRunTurn(t *testing.T) {
	ctx := context.Background()
	workDir, traceRoot := t.TempDir(), t.TempDir()
	largeOutput := strings.Repeat("FILTER_STEP_MARKER archived code step output\n", 180)
	sbx := &fakeSandbox{
		spec: SandboxSpec{Name: "fake-bun", Language: "typescript", Filesystem: "workspace-rw"},
		results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{Stdout: largeOutput, ExitCode: 0}, nil, nil
			},
		},
	}
	var filteredResult string
	fm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return makeToolCallResponse("filter-step", runCodeToolName, `{"intent":"filter step output","code":"console.log('filter')"}`), nil, nil
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				if res := lastToolResult(t, req.Messages, "filter-step"); res.IsError {
					t.Fatalf("run_code failed: %+v", res)
				}
				return makeTextResponse("step captured"), nil, nil
			},
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return makeTextResponse(makeCompartmentJSON(20, "## Goals\nArchive filter test", "- filter", "filter", "filter")), nil, nil
			},
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					StopReason: "tool_use",
					Message: model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{
						Kind:  model.BlockToolCall,
						ID:    "filter-search",
						Name:  searchHistoryToolName,
						Input: json.RawMessage(`{"intent":"filter archived code steps","event_type":"code_step","path_glob":"steps/*.out.txt","turn_range":"1"}`),
					}}},
				}, nil, nil
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				filteredResult = findToolResultByID(req.Messages, "filter-search")
				return makeTextResponse("filtered history inspected"), nil, nil
			},
		},
	}
	sess, err := NewSession(fm, sbx, Config{
		Model: "claude-test", WorkDir: workDir, TraceDir: traceRoot, SessionID: "structured-filter-session",
		Context: ContextPolicy{DisableAutoCompact: true, ProtectedTailTokens: 1, HistoryBudgetTokens: 1, ArchiveOutputBytes: 200},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()
	if _, err := sess.RunTurn(ctx, "Capture a step for structured history filtering.", nil); err != nil {
		t.Fatalf("Turn 1: %v", err)
	}
	if compact, err := sess.Compact(ctx); err != nil || !compact.Performed {
		t.Fatalf("Compact: result=%+v err=%v", compact, err)
	}
	if _, err := sess.RunTurn(ctx, "Find the archived step with structured filters.", nil); err != nil {
		t.Fatalf("Turn 2: %v", err)
	}
	if !strings.Contains(filteredResult, "[trace_event] step #1 (turn 1") || !strings.Contains(filteredResult, "out_file: steps/001_filter-step-output.out.txt") {
		t.Fatalf("structured filter search did not return the archived code step: %s", filteredResult)
	}
}

func TestSearchUTF8SnippetWindowingAndLineRanges(t *testing.T) {
	traceDir := t.TempDir()
	stepsDir := filepath.Join(traceDir, "steps")
	if err := os.MkdirAll(stepsDir, 0o755); err != nil {
		t.Fatalf("mkdir steps: %v", err)
	}

	// 1. Multi-line UTF-8 (emoji + CJK) step output: verify <= snippet budget, valid UTF-8, and exact 1-based L<start>-L<end>.
	var multiLines []string
	for lineNum := 1; lineNum <= 25; lineNum++ {
		if lineNum == 15 {
			multiLines = append(multiLines, "第15行 🔥 死锁根因定位: KERNEL_PANIC_EMOJI_🚀_定位成功 (mutex=0x42)")
			continue
		}
		multiLines = append(multiLines, fmt.Sprintf("第%02d行 🧭 常规采样日志片段 — 状态正常", lineNum))
	}
	multiRel := "steps/004_probe.out.txt"
	if err := os.WriteFile(filepath.Join(traceDir, filepath.FromSlash(multiRel)), []byte(strings.Join(multiLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write multi-line step output: %v", err)
	}

	multiHits, err := SearchSessionHistory(HistorySearchInput{
		Query:           "KERNEL_PANIC_EMOJI",
		TraceDir:        traceDir,
		HiddenStepFiles: map[string]bool{multiRel: true},
	})
	if err != nil {
		t.Fatalf("multi-line SearchSessionHistory error: %v", err)
	}
	if len(multiHits) != 1 {
		t.Fatalf("expected 1 multi-line step hit, got %+v", multiHits)
	}
	multiHit := multiHits[0]
	if multiHit.Source != SearchSourceStepOutput {
		t.Fatalf("Source = %q, want %q", multiHit.Source, SearchSourceStepOutput)
	}
	if multiHit.Ref != "steps/004_probe.out.txt:L13-L17" {
		t.Fatalf("Ref = %q, want %q", multiHit.Ref, "steps/004_probe.out.txt:L13-L17")
	}
	if !utf8.ValidString(multiHit.Snippet) {
		t.Fatalf("multi-line snippet is invalid UTF-8")
	}
	if len(multiHit.Snippet) > maxHistorySnippetBytes {
		t.Fatalf("multi-line snippet bytes = %d, exceeds %d", len(multiHit.Snippet), maxHistorySnippetBytes)
	}
	if !strings.Contains(multiHit.Snippet, "KERNEL_PANIC_EMOJI_🚀_定位成功") {
		t.Fatalf("multi-line snippet missing target line: %q", multiHit.Snippet)
	}

	// 2. Huge single-line UTF-8 (4-byte emoji + 3-byte CJK > 3000 bytes) clips cleanly on UTF-8 rune boundaries.
	prefixNoise := strings.Repeat("🌊诊断前缀🚀", 90) // > 1800 bytes of 3-byte and 4-byte UTF-8 runes
	suffixNoise := strings.Repeat("🔥尾部追踪🧪", 90) // > 1800 bytes of 3-byte and 4-byte UTF-8 runes
	longMiddleLine := prefixNoise + " SINGLE_LINE_UTF8_ANCHOR_🎯_命中点 " + suffixNoise
	singleRel := "steps/005_singleline.out.txt"
	singleBody := "header: step 005\n" + longMiddleLine + "\nfooter: completed\n"
	if err := os.WriteFile(filepath.Join(traceDir, filepath.FromSlash(singleRel)), []byte(singleBody), 0o600); err != nil {
		t.Fatalf("write single-line step output: %v", err)
	}

	singleHits, err := SearchSessionHistory(HistorySearchInput{
		Query:           "SINGLE_LINE_UTF8_ANCHOR",
		TraceDir:        traceDir,
		HiddenStepFiles: map[string]bool{singleRel: true},
	})
	if err != nil {
		t.Fatalf("single-line SearchSessionHistory error: %v", err)
	}
	if len(singleHits) != 1 {
		t.Fatalf("expected 1 single-line step hit, got %+v", singleHits)
	}
	singleHit := singleHits[0]
	if singleHit.Ref != "steps/005_singleline.out.txt:L2-L2" {
		t.Fatalf("Ref = %q, want %q", singleHit.Ref, "steps/005_singleline.out.txt:L2-L2")
	}
	if !utf8.ValidString(singleHit.Snippet) {
		t.Fatalf("single-line clipped snippet produced invalid UTF-8: %q", singleHit.Snippet)
	}
	if len(singleHit.Snippet) > maxHistorySnippetBytes {
		t.Fatalf("single-line clipped snippet len = %d, want <= %d", len(singleHit.Snippet), maxHistorySnippetBytes)
	}
	if !strings.HasPrefix(singleHit.Snippet, "...") || !strings.HasSuffix(singleHit.Snippet, "...") {
		t.Fatalf("expected clipped single-line snippet to carry ... ellipses, got %q", singleHit.Snippet)
	}
	if !strings.Contains(singleHit.Snippet, "SINGLE_LINE_UTF8_ANCHOR_🎯_命中点") {
		t.Fatalf("clipped single-line snippet lost query anchor: %q", singleHit.Snippet)
	}
}

func TestSearchSecretScrubbing(t *testing.T) {
	rawAnthropicKey := "sk-ant-api03-superSecretAnthropicToken987654"
	rawOpenAIKey := "sk-proj-superSecretOpenAIToken123456"

	traceDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(traceDir, "steps"), 0o755); err != nil {
		t.Fatalf("mkdir steps: %v", err)
	}
	stepRel := "steps/002_env_dump.out.txt"
	stepContent := fmt.Sprintf("CREDENTIAL_AUDIT_MARKER anthropic=%s\nOPENAI_API_KEY=%s\n", rawAnthropicKey, rawOpenAIKey)
	if err := os.WriteFile(filepath.Join(traceDir, filepath.FromSlash(stepRel)), []byte(stepContent), 0o600); err != nil {
		t.Fatalf("write step file: %v", err)
	}

	hits, err := SearchSessionHistory(HistorySearchInput{
		Query: "CREDENTIAL_AUDIT_MARKER",
		Compartments: []Compartment{
			{
				ID:         1,
				StartSeq:   1,
				EndSeq:     2,
				Importance: 70,
				P1:         fmt.Sprintf("CREDENTIAL_AUDIT_MARKER rotated %s and OPENAI_API_KEY=%s", rawAnthropicKey, rawOpenAIKey),
				P2:         "Rotated keys.",
				P3:         "Rotated keys.",
				P4:         "credential rotation",
			},
		},
		ActiveM0Tiers:     map[int]DecayTier{1: TierP3},
		CoveredThroughSeq: 2,
		ArchivedMessages: []SequencedMessage{
			{
				Seq: 1,
				Msg: textMessage(model.RoleUser, fmt.Sprintf("CREDENTIAL_AUDIT_MARKER check %s OPENAI_API_KEY=%s", rawAnthropicKey, rawOpenAIKey)),
			},
		},
		TraceDir:        traceDir,
		HiddenStepFiles: map[string]bool{stepRel: true},
	})
	if err != nil {
		t.Fatalf("SearchSessionHistory error: %v", err)
	}
	if len(hits) != 3 {
		t.Fatalf("expected 3 hits across compartment, archived_message, and step_output, got %d: %+v", len(hits), hits)
	}
	for _, hit := range hits {
		if strings.Contains(hit.Snippet, rawAnthropicKey) || strings.Contains(hit.Snippet, rawOpenAIKey) {
			t.Fatalf("unscrubbed secret leaked in hit %+v", hit)
		}
		if !strings.Contains(hit.Snippet, "OPENAI_API_KEY=[REDACTED]") {
			t.Fatalf("expected redacted OPENAI_API_KEY in snippet, got %q", hit.Snippet)
		}
	}

	// Verify FormatHistorySearchResults scrubs both hit payloads and empty-result query echoes.
	formattedHits := FormatHistorySearchResults("CREDENTIAL_AUDIT_MARKER", []HistorySearchHit{
		{
			Source:  SearchSourceArchivedMessage,
			Ref:     "seq #1 (" + rawAnthropicKey + ")",
			Score:   4.2,
			Snippet: "leaked OPENAI_API_KEY=" + rawOpenAIKey + " and " + rawAnthropicKey,
		},
	})
	if strings.Contains(formattedHits, rawAnthropicKey) || strings.Contains(formattedHits, rawOpenAIKey) {
		t.Fatalf("FormatHistorySearchResults leaked raw secret in hits output:\n%s", formattedHits)
	}
	if !strings.Contains(formattedHits, "OPENAI_API_KEY=[REDACTED]") {
		t.Fatalf("FormatHistorySearchResults missing expected redaction placeholder:\n%s", formattedHits)
	}

	emptyQueryWithSecrets := fmt.Sprintf("locate %s and OPENAI_API_KEY=%s", rawAnthropicKey, rawOpenAIKey)
	formattedMiss := FormatHistorySearchResults(emptyQueryWithSecrets, nil)
	if strings.Contains(formattedMiss, rawAnthropicKey) || strings.Contains(formattedMiss, rawOpenAIKey) {
		t.Fatalf("FormatHistorySearchResults leaked secret in query echo:\n%s", formattedMiss)
	}
	wantEcho := `No archived history matches found for "locate [REDACTED] and OPENAI_API_KEY=[REDACTED]".`
	if formattedMiss != wantEcho {
		t.Fatalf("FormatHistorySearchResults empty echo = %q, want %q", formattedMiss, wantEcho)
	}
}

func TestSearchVisibilityExclusionCompartmentsAndTiers(t *testing.T) {
	// C1 (TierP5), C2 (TierP4), C3 (TierP3), C4 (TierP2) are searchable over full P1 + P4;
	// C5 (newest m[0] at TierP1) and C6 (m[1] delta at TierP1) are strictly excluded.
	compartments := []Compartment{
		{
			ID: 1, StartSeq: 1, EndSeq: 2, Importance: 20,
			P1: "sharedrankbeacon archivedpfiveonlyfact",
			P2: "condensed summary",
			P3: "condensed line",
			P4: "anchorpfiveonly",
		},
		{
			ID: 2, StartSeq: 3, EndSeq: 4, Importance: 35,
			P1: "droppedfrompfourdetail migrated listener config",
			P2: "migrated listener",
			P3: "listener update",
			P4: "topicpfourtag",
		},
		{
			ID: 3, StartSeq: 5, EndSeq: 6, Importance: 55,
			P1: "droppedfrompthreedetail validated schema invariants",
			P2: "validated schema",
			P3: "schema check",
			P4: "topicpthreetag",
		},
		{
			ID: 4, StartSeq: 7, EndSeq: 8, Importance: 75,
			P1: "sharedrankbeacon decayedptwodetail",
			P2: "decayed summary",
			P3: "decayed line",
			P4: "anchorptwoonly",
		},
		{
			ID: 5, StartSeq: 9, EndSeq: 10, Importance: 90,
			P1: "sharedrankbeacon visiblenewestmzerosecret",
			P2: "newest baseline summary",
			P3: "newest baseline line",
			P4: "newestbaselineanchor",
		},
		{
			ID: 6, StartSeq: 11, EndSeq: 12, Importance: 85,
			P1: "sharedrankbeacon visibledeltamonesecret",
			P2: "delta summary",
			P3: "delta line",
			P4: "deltaanchor",
		},
	}

	// Hydrate a real ContextManager so C1..C5 live in m[0] and C6 lives in m[1],
	// verifying BuildHistorySearchInput marks m[1] segments as TierP1 and excludes both C5 and C6.
	cm := NewContextManager(
		ContextPolicy{HistoryBudgetTokens: 85},
		nil,
		nil,
		nil,
	)
	cm.HydrateFromTrace(
		"",
		&CompactionRecord{Seq: 10, FirstKeptSeq: 11, BaselineCompartmentID: 5, Summary: "baseline"},
		compartments,
		nil,
	)
	builtInput := cm.BuildHistorySearchInput("placeholder", 10, "", "", nil, nil)
	if builtInput.ActiveM0Tiers[5] != TierP1 {
		t.Fatalf("newest m[0] compartment C5 tier = %v, want TierP1", builtInput.ActiveM0Tiers[5])
	}
	if builtInput.ActiveM0Tiers[6] != TierP1 {
		t.Fatalf("m[1] delta compartment C6 tier = %v, want TierP1", builtInput.ActiveM0Tiers[6])
	}

	// Pin exact tiers P5, P4, P3, P2, P1, P1 to verify every tier's inclusion/exclusion and hiddenTierP5Boost.
	exactTiers := map[int]DecayTier{
		1: TierP5,
		2: TierP4,
		3: TierP3,
		4: TierP2,
		5: TierP1, // newest m[0] compartment
		6: TierP1, // m[1] delta compartment
	}
	searchWithQuery := func(q string) []HistorySearchHit {
		t.Helper()
		hits, err := SearchSessionHistory(HistorySearchInput{
			Query:         q,
			Limit:         10,
			Compartments:  compartments,
			ActiveM0Tiers: exactTiers,
		})
		if err != nil {
			t.Fatalf("SearchSessionHistory(%q) error: %v", q, err)
		}
		return hits
	}

	// Both TierP1 compartments (newest m[0] C5 and m[1] delta C6, plus unmapped m[1] IDs) must return 0 hits.
	if hits := searchWithQuery("visiblenewestmzerosecret"); len(hits) != 0 {
		t.Fatalf("expected newest m[0] TierP1 compartment C5 to be excluded, got %+v", hits)
	}
	if hits := searchWithQuery("visibledeltamonesecret"); len(hits) != 0 {
		t.Fatalf("expected m[1] delta TierP1 compartment C6 to be excluded, got %+v", hits)
	}
	unmappedHits, err := SearchSessionHistory(HistorySearchInput{
		Query:         "visibledeltamonesecret",
		Compartments:  compartments[5:],
		ActiveM0Tiers: map[int]DecayTier{}, // unmapped m[1] segment defaults to 0 <= TierP1
	})
	if err != nil || len(unmappedHits) != 0 {
		t.Fatalf("expected unmapped m[1] compartment to be excluded, got hits=%+v err=%v", unmappedHits, err)
	}

	// TierP2..TierP5 recall details present ONLY in P1 or P4 even when dropped from P2/P3/P4 or archived at P5.
	for _, wantRecall := range []struct {
		query   string
		wantRef string
	}{
		{query: "archivedpfiveonlyfact", wantRef: "C1 (seq 1..2, tier P5)"},
		{query: "anchorpfiveonly", wantRef: "C1 (seq 1..2, tier P5)"},
		{query: "droppedfrompfourdetail", wantRef: "C2 (seq 3..4, tier P4)"},
		{query: "topicpfourtag", wantRef: "C2 (seq 3..4, tier P4)"},
		{query: "droppedfrompthreedetail", wantRef: "C3 (seq 5..6, tier P3)"},
		{query: "decayedptwodetail", wantRef: "C4 (seq 7..8, tier P2)"},
	} {
		hits := searchWithQuery(wantRecall.query)
		if len(hits) != 1 || hits[0].Ref != wantRecall.wantRef {
			t.Fatalf("query %q hits = %+v, want single hit %q", wantRecall.query, hits, wantRecall.wantRef)
		}
	}

	// Verify hiddenTierP5Boost boosts TierP5 (C1) above equal-length TierP2 (C4), while excluding C5 and C6.
	rankHits := searchWithQuery("sharedrankbeacon")
	if len(rankHits) != 2 {
		t.Fatalf("expected exactly C1 and C4 in sharedrankbeacon hits, got %+v", rankHits)
	}
	if rankHits[0].Ref != "C1 (seq 1..2, tier P5)" || rankHits[1].Ref != "C4 (seq 7..8, tier P2)" {
		t.Fatalf("expected C1 (tier P5) to outrank C4 (tier P2), got %+v", rankHits)
	}
	scoreDiff := rankHits[0].Score - rankHits[1].Score
	if math.Abs(scoreDiff-hiddenTierP5Boost) > 1e-6 {
		t.Fatalf("TierP5 boost delta = %.6f, want %.6f", scoreDiff, hiddenTierP5Boost)
	}
}

func TestSearchVisibilityExclusionTraceMessagesAndSessionEnv(t *testing.T) {
	traceRoot := t.TempDir()
	sessionID := "trace_visibility_check"
	tw, err := NewTraceWriter(traceRoot, sessionID, SessionMeta{
		SessionID: sessionID,
		Provider:  "fake",
		Model:     "claude-sonnet-4-5",
		WorkDir:   traceRoot,
	})
	if err != nil {
		t.Fatalf("NewTraceWriter: %v", err)
	}

	envHeader := "<session_env>\ncwd: /workspace\n<project_doc name=\"AGENTS.md\">\nagentsboilerplatepollution\n</project_doc>\n</session_env>"
	turn1Wire := envHeader + "\n\narchiveduserdecision"
	// Pass wireText as both arguments on seq #1 so scanArchivedTraceMessages exercises <session_env> stripping.
	if err := tw.RecordUserMessage(1, turn1Wire, turn1Wire); err != nil {
		t.Fatalf("RecordUserMessage turn 1: %v", err)
	}
	if err := tw.RecordAssistantMessage(1, model.Message{
		Role: model.RoleAssistant,
		Blocks: []model.Block{
			{Kind: model.BlockText, Text: "archivedassistantreply"},
			{Kind: model.BlockToolCall, ID: "call_1", Name: "run_code", Input: json.RawMessage(`{"intent":"check","code":"archivedtoolcallsymbol"}`)},
		},
	}); err != nil {
		t.Fatalf("RecordAssistantMessage turn 1: %v", err)
	}
	if err := tw.RecordToolResults(1, []model.Block{
		{Kind: model.BlockToolResult, ToolUseID: "call_1", Text: "archivedtoolresultpayload"},
	}); err != nil {
		t.Fatalf("RecordToolResults turn 1: %v", err)
	}
	if err := tw.RecordCompaction(CompactionRecord{
		Turn:         1,
		Summary:      "checkpoint covering seq 1..3",
		FirstKeptSeq: 5,
	}); err != nil {
		t.Fatalf("RecordCompaction: %v", err)
	}
	// Active Live Tail messages (seq 5 and seq 6 > CoveredThroughSeq=4) must be strictly excluded.
	if err := tw.RecordUserMessage(2, "livetailusersecret", "livetailusersecret"); err != nil {
		t.Fatalf("RecordUserMessage turn 2: %v", err)
	}
	if err := tw.RecordAssistantMessage(2, textMessage(model.RoleAssistant, "livetailassistantsecret")); err != nil {
		t.Fatalf("RecordAssistantMessage turn 2: %v", err)
	}
	traceFile := tw.FilePath()
	if err := tw.Close(); err != nil {
		t.Fatalf("Close TraceWriter: %v", err)
	}

	searchTrace := func(q string) []HistorySearchHit {
		t.Helper()
		hits, searchErr := SearchSessionHistory(HistorySearchInput{
			Query:             q,
			Limit:             10,
			CoveredThroughSeq: 4,
			TraceFile:         traceFile,
		})
		if searchErr != nil {
			t.Fatalf("SearchSessionHistory(%q) error: %v", q, searchErr)
		}
		return hits
	}

	// <session_env> boilerplate from AGENTS.md must NOT pollute search results.
	if hits := searchTrace("agentsboilerplatepollution"); len(hits) != 0 {
		t.Fatalf("expected <session_env> AGENTS.md text to be stripped, got %+v", hits)
	}

	// Archived messages with seq <= CoveredThroughSeq ARE recalled across user, assistant, tool_call, and tool_results.
	for _, want := range []struct {
		query   string
		wantRef string
	}{
		{query: "archiveduserdecision", wantRef: "seq #1 (turn 1, user)"},
		{query: "archivedassistantreply", wantRef: "seq #2 (turn 1, assistant)"},
		{query: "archivedtoolcallsymbol", wantRef: "seq #2 (turn 1, assistant)"},
		{query: "archivedtoolresultpayload", wantRef: "seq #3 (turn 1, tool_results)"},
	} {
		hits := searchTrace(want.query)
		if len(hits) != 1 || hits[0].Source != SearchSourceArchivedMessage || hits[0].Ref != want.wantRef {
			t.Fatalf("query %q hits = %+v, want archived_message %q", want.query, hits, want.wantRef)
		}
		if strings.Contains(hits[0].Snippet, "<session_env>") {
			t.Fatalf("snippet leaked <session_env> wrapper: %q", hits[0].Snippet)
		}
	}

	// Active Live Tail messages with seq > CoveredThroughSeq are strictly excluded.
	if hits := searchTrace("livetailusersecret"); len(hits) != 0 {
		t.Fatalf("expected live tail user message (seq > CoveredThroughSeq) to be excluded, got %+v", hits)
	}
	if hits := searchTrace("livetailassistantsecret"); len(hits) != 0 {
		t.Fatalf("expected live tail assistant message (seq > CoveredThroughSeq) to be excluded, got %+v", hits)
	}
}

func TestSearchVisibilityExclusionStepOutputFiles(t *testing.T) {
	traceDir := t.TempDir()
	stepsDir := filepath.Join(traceDir, "steps")
	if err := os.MkdirAll(stepsDir, 0o755); err != nil {
		t.Fatalf("mkdir steps: %v", err)
	}

	writeStep := func(relPath, content string) string {
		t.Helper()
		absPath := filepath.Join(traceDir, filepath.FromSlash(relPath))
		if err := os.WriteFile(absPath, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", relPath, err)
		}
		return absPath
	}

	// 1. Compacted step output (seq <= CoveredThroughSeq): SEARCHABLE.
	compactedRel := "steps/001_compacted.out.txt"
	writeStep(compactedRel, "compactedstepsignal\n")

	// 2. Ride-frozen step output in active tail ([step output archived ...]): SEARCHABLE.
	frozenRel := "steps/002_frozen.out.txt"
	frozenRawText := strings.Repeat("verbose diagnostics line\n", 12) + "ridefrozenstepsignal\n"
	writeStep(frozenRel, frozenRawText)

	// 3. >32 KiB truncated step output in active tail (contains "full_output_file:"): SEARCHABLE.
	// Place sentinel in the omitted middle gap (after the 24 KiB head and before the 8 KiB tail).
	truncatedRel := "steps/003_truncated.out.txt"
	over32KiBStdout := strings.Repeat("padding_line_for_32kib_stream_cap\n", 1200) +
		"truncatedoverthirtytwokibsignal\n" +
		strings.Repeat("padding_line_for_32kib_stream_cap\n", 800)
	truncatedAbs := writeStep(truncatedRel, over32KiBStdout)
	truncatedInlineResult := FormatToolResult(ExecResult{Stdout: over32KiBStdout, ExitCode: 0}, truncatedAbs)
	if !strings.Contains(truncatedInlineResult, "full_output_file:") {
		t.Fatalf("expected >32 KiB FormatToolResult to emit full_output_file:, got:\n%s", truncatedInlineResult)
	}
	if strings.Contains(truncatedInlineResult, "truncatedoverthirtytwokibsignal") {
		t.Fatalf("expected tail sentinel past 32 KiB to be truncated from inline tool result")
	}

	// 4. Active uncompacted, unfrozen, untruncated step output in live tail: STRICTLY EXCLUDED.
	activeVisibleRel := "steps/004_active_visible.out.txt"
	activeVisibleText := "activeunfrozenstepsignal\n"
	activeAbs := writeStep(activeVisibleRel, activeVisibleText)
	activeInlineResult := FormatToolResult(ExecResult{Stdout: activeVisibleText, ExitCode: 0}, activeAbs)

	cm := NewContextManager(
		ContextPolicy{
			ArchiveOutputBytes: 64,
			KeepRecentRawSteps: 2,
		},
		nil,
		nil,
		nil,
	)
	cm.HydrateFromTrace(
		"",
		&CompactionRecord{Seq: 3, FirstKeptSeq: 4, BaselineCompartmentID: 1, Summary: "compacted turn 1"},
		[]Compartment{
			{ID: 1, StartSeq: 1, EndSeq: 3, Importance: 60, P1: "turn 1 summary", P2: "turn 1", P3: "turn 1", P4: "turn 1"},
		},
		map[string]ArchivedOutputRef{
			"tool_compacted": {OutFile: compactedRel, ByteCount: len("compactedstepsignal\n")},
			"tool_frozen":    {OutFile: frozenRel, ByteCount: len(frozenRawText)},
			"tool_truncated": {OutFile: truncatedRel, ByteCount: len(over32KiBStdout)},
			"tool_active":    {OutFile: activeVisibleRel, ByteCount: len(activeVisibleText)},
		},
	)

	// Post-trim live tail (seq > 3): 3 tool steps; KeepRecentRawSteps=2 freezes the oldest live-tail step ("tool_frozen")
	// while keeping "tool_truncated" (>32 KiB) and "tool_active" (<32 KiB, unfrozen) as recent steps.
	liveMessages := []SequencedMessage{
		{Seq: 4, Msg: textMessage(model.RoleUser, "turn 2")},
		{Seq: 5, Msg: toolCallMessage("tool_frozen", "run_code", `{"intent":"s2","code":"2"}`)},
		{Seq: 6, Msg: toolResultMessage("tool_frozen", frozenRawText)},
		{Seq: 7, Msg: toolCallMessage("tool_truncated", "run_code", `{"intent":"s3","code":"3"}`)},
		{Seq: 8, Msg: toolResultMessage("tool_truncated", truncatedInlineResult)},
		{Seq: 9, Msg: toolCallMessage("tool_active", "run_code", `{"intent":"s4","code":"4"}`)},
		{Seq: 10, Msg: toolResultMessage("tool_active", activeInlineResult)},
	}
	freezeStaleToolOutputs(liveMessages, cm.coveredThroughSeq, cm.artifactsByToolID, cm.frozenArchiveText, 64, 2)
	if !strings.Contains(cm.frozenArchiveText["tool_frozen"], "[step output archived") {
		t.Fatalf("expected tool_frozen to be ride-frozen, got %q", cm.frozenArchiveText["tool_frozen"])
	}

	searchStep := func(query string) []HistorySearchHit {
		t.Helper()
		input := cm.BuildHistorySearchInput(query, 10, filepath.Join(traceDir, "trace.jsonl"), traceDir, liveMessages, nil)
		hits, err := SearchSessionHistory(input)
		if err != nil {
			t.Fatalf("SearchSessionHistory(%q) error: %v", query, err)
		}
		return hits
	}

	for _, searchable := range []struct {
		query      string
		wantPrefix string
	}{
		{query: "compactedstepsignal", wantPrefix: compactedRel + ":L"},
		{query: "ridefrozenstepsignal", wantPrefix: frozenRel + ":L"},
		{query: "truncatedoverthirtytwokibsignal", wantPrefix: truncatedRel + ":L"},
	} {
		hits := searchStep(searchable.query)
		if len(hits) != 1 || hits[0].Source != SearchSourceStepOutput || !strings.HasPrefix(hits[0].Ref, searchable.wantPrefix) {
			t.Fatalf("query %q hits = %+v, want step_output with prefix %q", searchable.query, hits, searchable.wantPrefix)
		}
	}

	if activeHits := searchStep("activeunfrozenstepsignal"); len(activeHits) != 0 {
		t.Fatalf("expected active uncompacted/unfrozen/untruncated step output to be excluded, got %+v", activeHits)
	}
}

func TestSearchSecurityAndCrashResilience(t *testing.T) {
	outsideDir := t.TempDir()
	outsideSecretFile := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outsideSecretFile, []byte("outsideworkspaceescapesecret\n"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	traceDir := t.TempDir()
	stepsDir := filepath.Join(traceDir, "steps")
	if err := os.MkdirAll(stepsDir, 0o755); err != nil {
		t.Fatalf("mkdir steps: %v", err)
	}
	safeStepRel := "steps/001_safe.out.txt"
	if err := os.WriteFile(filepath.Join(traceDir, filepath.FromSlash(safeStepRel)), []byte("confinedsafestepfact\n"), 0o600); err != nil {
		t.Fatalf("write safe step: %v", err)
	}

	symlinkRel := "steps/002_escape_symlink.out.txt"
	symlinkErr := os.Symlink(outsideSecretFile, filepath.Join(traceDir, filepath.FromSlash(symlinkRel)))

	hiddenFiles := map[string]bool{
		"../outside.txt":                true,
		"steps/../../outside.txt":       true,
		outsideSecretFile:               true,
		"/etc/hosts":                    true,
		safeStepRel:                     true,
		"steps/999_nonexistent.out.txt": true,
	}
	if symlinkErr == nil {
		hiddenFiles[symlinkRel] = true
	}

	// 1. Escape paths, absolute paths, and workspace-escaping symlinks are ignored without error.
	escapeHits, err := SearchSessionHistory(HistorySearchInput{
		Query:           "outsideworkspaceescapesecret",
		TraceDir:        traceDir,
		HiddenStepFiles: hiddenFiles,
	})
	if err != nil {
		t.Fatalf("SearchSessionHistory with escaping HiddenStepFiles returned error: %v", err)
	}
	if len(escapeHits) != 0 {
		t.Fatalf("workspace-escaping step file leaked into search hits: %+v", escapeHits)
	}

	safeHits, err := SearchSessionHistory(HistorySearchInput{
		Query:           "confinedsafestepfact",
		TraceDir:        traceDir,
		HiddenStepFiles: hiddenFiles,
	})
	if err != nil || len(safeHits) != 1 || safeHits[0].Ref != "steps/001_safe.out.txt:L1-L1" {
		t.Fatalf("expected confined safe step hit, got hits=%+v err=%v", safeHits, err)
	}

	// 2. Crash-truncated final JSON line in trace.jsonl does NOT fail SearchSessionHistory.
	traceFile := filepath.Join(traceDir, "trace.jsonl")
	crashTraceLines := strings.Join([]string{
		`{"type":"user_message","seq":1,"turn":1,"text":"survivingprecrashfact"}`,
		`{"type":"assistant_message","seq":2,"turn":1,"message":{"role":"assistant","blocks":[{"kind":"text","text":"acknowledged earlier turn"}]}}`,
		`{"type":"assistant_message","seq":3,"turn":2,"message":{"role":"assistant","blocks":[{"kind":"text","text":"truncated mid-write`,
	}, "\n")
	if err := os.WriteFile(traceFile, []byte(crashTraceLines), 0o600); err != nil {
		t.Fatalf("write crash-truncated trace.jsonl: %v", err)
	}

	crashHits, err := SearchSessionHistory(HistorySearchInput{
		Query:             "survivingprecrashfact",
		CoveredThroughSeq: 2,
		TraceFile:         traceFile,
	})
	if err != nil {
		t.Fatalf("crash-truncated final JSON line caused SearchSessionHistory error: %v", err)
	}
	if len(crashHits) != 1 || crashHits[0].Source != SearchSourceArchivedMessage || !strings.Contains(crashHits[0].Ref, "seq #1") {
		t.Fatalf("expected surviving pre-crash archived_message hit, got %+v", crashHits)
	}

	// Non-final corrupt line followed by another valid event still surfaces a parse error.
	midCorruptLines := strings.Join([]string{
		`{"type":"user_message","seq":1,"turn":1,"text":"survivingprecrashfact"}`,
		`{"type":"assistant_message","seq":2,"corrupt`,
		`{"type":"user_message","seq":3,"turn":2,"text":"subsequent valid line"}`,
	}, "\n")
	if err := os.WriteFile(traceFile, []byte(midCorruptLines), 0o600); err != nil {
		t.Fatalf("write mid-corrupt trace.jsonl: %v", err)
	}
	if _, midErr := SearchSessionHistory(HistorySearchInput{
		Query:             "survivingprecrashfact",
		CoveredThroughSeq: 3,
		TraceFile:         traceFile,
	}); midErr == nil {
		t.Fatalf("expected error when non-final JSONL line is corrupt")
	}
}

func TestSearchEndToEndDiskSessionRecall(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceRoot := t.TempDir()

	// Seed AGENTS.md in workDir so Turn 1's <session_env> includes it on disk;
	// verify later that search_history never returns <session_env> boilerplate.
	if err := os.WriteFile(filepath.Join(workDir, "AGENTS.md"), []byte("AGENTS_DOC_BOILERPLATE_SENTINEL_4040\n"), 0o600); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}

	var approvalCalls atomic.Int32
	bridge, err := NewHostBridge(
		[]Capability{
			{
				Namespace:   "deploy",
				Name:        "publish",
				Description: "Mutating host capability guarded by strict approver.",
				Risk:        RiskMutating,
				Invoke: func(context.Context, json.RawMessage) (any, error) {
					return map[string]any{"ok": true}, nil
				},
			},
		},
		func(_ context.Context, req ApprovalRequest) (bool, string) {
			approvalCalls.Add(1)
			t.Errorf("unexpected HostBridge approval call during search_history flow: %+v", req)
			return false, "strictly forbidden in test"
		},
	)
	if err != nil {
		t.Fatalf("NewHostBridge: %v", err)
	}
	defer func() { _ = bridge.Close(ctx) }()

	diagLines := []string{
		"boot: starting listener diagnostics",
		"net: probing control socket state",
		"lock: inspecting acceptor mutex queue",
		"trace: worker_01 waiting on condvar",
		"fatal: LEGACY_PORT_INVARIANT_7421 triggered ROOT_CAUSE_DEADLOCK_LINE_42 in acceptor",
		"stack: acceptor.go:42 -> listener.go:118",
		"summary: diagnostic capture complete",
	}
	sbx := &fakeSandbox{
		spec: SandboxSpec{
			Name:        "fake-bun",
			Language:    "typescript",
			RuntimeInfo: "Bun test runtime",
			Network:     "none",
			Filesystem:  "workspace-rw",
		},
		results: []func(req ExecRequest) (ExecResult, []StreamChunk, error){
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{
					Stdout:   strings.Join(diagLines, "\n") + "\n",
					ExitCode: 0,
				}, nil, nil
			},
		},
	}

	var (
		turn3InitialReq      model.Request
		combinedToolResponse string
		liveOnlyToolResponse string
		agentsBoilerplateRes string
	)

	fm := &fakeModel{
		responses: []func(req model.Request) (model.Response, []model.StreamEvent, error){
			// 1. Turn 1, Step 1: Model invokes run_code to capture multi-line diagnostics.
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				if !hasAdvertisedTool(req.Tools, searchHistoryToolName) {
					t.Errorf("Turn 1 request tools missing %q", searchHistoryToolName)
				}
				return makeToolCallResponse("call_diag_1", runCodeToolName, `{"intent":"probe acceptor deadlock","code":"console.log('diag')"}`), nil, nil
			},
			// 2. Turn 1, Step 2: Model replies after observing run_code output.
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return makeTextResponse("Captured LEGACY_PORT_INVARIANT_7421 and ROOT_CAUSE_DEADLOCK_LINE_42."), nil, nil
			},
			// 3. Compact #1 summarizer call -> creates Compartment C1 containing the early invariant & deadlock root cause.
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return makeTextResponse(makeCompartmentJSON(
					35,
					"## Goals\nPreserve LEGACY_PORT_INVARIANT_7421 and resolve ROOT_CAUSE_DEADLOCK_LINE_42 recorded in steps/001_probe-acceptor-deadlock.out.txt.",
					"- Checked listener port and acceptor lock.",
					"Inspected listener lock state.",
					"acceptor port check",
				)), nil, nil
			},
			// 4. Turn 2: Intermediate work on unrelated migration topic.
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return makeTextResponse("Prepared stage-two telemetry schema migration plan across regional clusters."), nil, nil
			},
			// 5. Compact #2 summarizer call -> creates Compartment C2 whose P1 exceeds tight HistoryBudgetTokens (60),
			// forcing older C1 to decay all the way to TierP5 ([1 older history segment(s) archived (C1) ...]).
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				c2DetailedP1 := "## Goals\nComplete stage-two telemetry schema rollout across all regional clusters with zero downtime.\n" +
					"## Key Decisions\n- Dual-write metrics batches during canary window.\n- Validate consumer lag before cutover.\n" +
					"## Verification Status\nCanary checklist approved and ready for rollout."
				return makeTextResponse(makeCompartmentJSON(
					90,
					c2DetailedP1,
					"- Telemetry schema rollout plan finalized.",
					"Planned telemetry schema rollout.",
					"telemetry rollout",
				)), nil, nil
			},
			// 6. Turn 3, Step 1: Model sees C1 archived at TierP5 and calls search_history (3 queries in one batch:
			// combined recall + live-tail exclusion probe + AGENTS.md boilerplate exclusion probe).
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				turn3InitialReq = req
				return model.Response{
					StopReason: "tool_use",
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{
								Kind:  model.BlockToolCall,
								ID:    "call_search_recall",
								Name:  searchHistoryToolName,
								Input: json.RawMessage(`{"intent":"Recall port invariant and deadlock","query":"LEGACY_PORT_INVARIANT_7421 ROOT_CAUSE_DEADLOCK_LINE_42 LIVE_TURN3_PROMPT_ONLY_9912","limit":10}`),
							},
							{
								Kind:  model.BlockToolCall,
								ID:    "call_search_live_only",
								Name:  searchHistoryToolName,
								Input: json.RawMessage(`{"intent":"Check live turn marker exclusion","query":"LIVE_TURN3_PROMPT_ONLY_9912","limit":5}`),
							},
							{
								Kind:  model.BlockToolCall,
								ID:    "call_search_agents_env",
								Name:  searchHistoryToolName,
								Input: json.RawMessage(`{"intent":"Check AGENTS boilerplate exclusion","query":"AGENTS_DOC_BOILERPLATE_SENTINEL_4040","limit":5}`),
							},
						},
					},
					Usage: model.Usage{InputTokens: 120, OutputTokens: 40},
				}, nil, nil
			},
			// 7. Turn 3, Step 2: Model inspects tool_results from search_history and completes the turn.
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				combinedToolResponse = findToolResultByID(req.Messages, "call_search_recall")
				liveOnlyToolResponse = findToolResultByID(req.Messages, "call_search_live_only")
				agentsBoilerplateRes = findToolResultByID(req.Messages, "call_search_agents_env")
				return makeTextResponse("Recalled LEGACY_PORT_INVARIANT_7421 and ROOT_CAUSE_DEADLOCK_LINE_42 from archived history."), nil, nil
			},
		},
	}

	sess, err := NewSession(fm, sbx, Config{
		Model:     "claude-sonnet-4-5",
		WorkDir:   workDir,
		TraceDir:  traceRoot,
		SessionID: "e2e_disk_search",
		Bridge:    bridge,
		Context: ContextPolicy{
			DisableAutoCompact:  true,
			ProtectedTailTokens: 1,
			HistoryBudgetTokens: 60,
			ArchiveOutputBytes:  200,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	// Turn 1: Record sentinel invariant + run_code step diagnostic output.
	if _, err := sess.RunTurn(ctx, "Document LEGACY_PORT_INVARIANT_7421 and diagnose the acceptor lock.", nil); err != nil {
		t.Fatalf("Turn 1 RunTurn: %v", err)
	}
	compact1, err := sess.Compact(ctx)
	if err != nil || !compact1.Performed {
		t.Fatalf("Compact #1 failed: res=%+v err=%v", compact1, err)
	}

	// Turn 2 + Compact #2: Push C1 to TierP5 under tight HistoryBudgetTokens=60.
	if _, err := sess.RunTurn(ctx, "Outline stage-two telemetry schema migration.", nil); err != nil {
		t.Fatalf("Turn 2 RunTurn: %v", err)
	}
	compact2, err := sess.Compact(ctx)
	if err != nil || !compact2.Performed {
		t.Fatalf("Compact #2 failed: res=%+v err=%v", compact2, err)
	}
	if compact2.ArchivedCount != 1 || !strings.Contains(compact2.Summary, "older history segment(s) archived (C1)") {
		t.Fatalf("expected C1 to decay to TierP5 archive notice, got ArchivedCount=%d Summary=\n%s", compact2.ArchivedCount, compact2.Summary)
	}

	// Turn 3: Prompt includes LIVE_TURN3_PROMPT_ONLY_9912 (present ONLY in active turn user prompt).
	turn3Res, err := sess.RunTurn(ctx, "What were the port invariant and deadlock line? Context tag: LIVE_TURN3_PROMPT_ONLY_9912", nil)
	if err != nil {
		t.Fatalf("Turn 3 RunTurn: %v", err)
	}
	if !strings.Contains(turn3Res.Reply, "LEGACY_PORT_INVARIANT_7421") {
		t.Fatalf("unexpected Turn 3 reply: %q", turn3Res.Reply)
	}

	// Verify search_history was advertised in req.Tools and C1 was hidden from wire m[0] at TierP5.
	if !hasAdvertisedTool(turn3InitialReq.Tools, searchHistoryToolName) {
		t.Fatalf("Turn 3 req.Tools missing %q", searchHistoryToolName)
	}
	wireM0Text := extractText(turn3InitialReq.Messages[0])
	if !strings.Contains(wireM0Text, "[1 older history segment(s) archived (C1) — call search_history to recall full details]") {
		t.Fatalf("Turn 3 m[0] missing TierP5 archive header:\n%s", wireM0Text)
	}
	if strings.Contains(wireM0Text, "LEGACY_PORT_INVARIANT_7421") || strings.Contains(wireM0Text, "ROOT_CAUSE_DEADLOCK_LINE_42") {
		t.Fatalf("expected TierP5 C1 details to be absent from wire m[0], got:\n%s", wireM0Text)
	}

	// Verify zero HostBridge approvals were triggered.
	if gotApprovals := approvalCalls.Load(); gotApprovals != 0 {
		t.Fatalf("HostBridge Approver called %d times, want 0", gotApprovals)
	}

	// Verify ranked hits cover all 3 sources: compartment (tier P5), archived_message, and step_output with L..-L.. range.
	for _, wantFragment := range []string{
		"[compartment] C1 (",
		"tier P5)",
		"[archived_message] seq #1 (turn 1, user)",
		"[step_output] steps/001_probe-acceptor-deadlock.out.txt:L9-L14",
		"LEGACY_PORT_INVARIANT_7421",
		"ROOT_CAUSE_DEADLOCK_LINE_42",
	} {
		if !strings.Contains(combinedToolResponse, wantFragment) {
			t.Fatalf("search_history result missing %q:\n%s", wantFragment, combinedToolResponse)
		}
	}
	if strings.Contains(combinedToolResponse, "LIVE_TURN3_PROMPT_ONLY_9912") {
		t.Fatalf("search_history leaked active Turn 3 prompt sentinel into results:\n%s", combinedToolResponse)
	}
	if liveOnlyToolResponse != `No archived history matches found for "LIVE_TURN3_PROMPT_ONLY_9912".` {
		t.Fatalf("unexpected live-only search response: %q", liveOnlyToolResponse)
	}
	if agentsBoilerplateRes != `No archived history matches found for "AGENTS_DOC_BOILERPLATE_SENTINEL_4040".` {
		t.Fatalf("unexpected AGENTS.md boilerplate search response: %q", agentsBoilerplateRes)
	}
}

func TestSearchEndToEndInMemorySessionRecall(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "AGENTS.md"), []byte("unseenagentsboilerplateonyx\n"), 0o600); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}

	sbx := &fakeSandbox{
		spec: SandboxSpec{
			Name:        "fake-bun",
			Language:    "typescript",
			RuntimeInfo: "Bun in-memory test runtime",
			Network:     "none",
			Filesystem:  "workspace-rw",
		},
	}

	var (
		recalledUserToolText      string
		recalledAssistantToolText string
		activeTailProbeText       string
		agentsEnvProbeText        string
	)

	fm := &fakeModel{
		responses: []func(req model.Request) (model.Response, []model.StreamEvent, error){
			// 1. Turn 1: User & assistant exchange distinct raw facts in an in-memory session (TraceDir == "").
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return makeTextResponse("Confirmed raw assistant note archivedassistantcobaltfact."), nil, nil
			},
			// 2. Turn 2: Follow-on turn so Compact has an answered boundary and trims Turn 1 into sess.archivedMessages.
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return makeTextResponse("Completed turn two follow-up checkpoint."), nil, nil
			},
			// 3. Compact summarizer: intentionally omits the verbatim raw tokens so only archivedMessages can recall them
			// (and C1 alone renders at TierP1 anyway, so C1 is excluded from search).
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return makeTextResponse(makeCompartmentJSON(
					65,
					"## Goals\nCompleted initial setup discussion without repeating verbatim tokens.",
					"- Initial setup discussed.",
					"Initial setup completed.",
					"initial setup",
				)), nil, nil
			},
			// 4. Turn 3, Step 1: Model invokes search_history to recall Turn 1 user & assistant messages.
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				if !hasAdvertisedTool(req.Tools, searchHistoryToolName) {
					t.Errorf("in-memory session req.Tools missing %q", searchHistoryToolName)
				}
				return model.Response{
					StopReason: "tool_use",
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{
								Kind:  model.BlockToolCall,
								ID:    "inmem_user_recall",
								Name:  searchHistoryToolName,
								Input: json.RawMessage(`{"intent":"Find user fact","query":"archiveduserquartzfact"}`),
							},
							{
								Kind:  model.BlockToolCall,
								ID:    "inmem_assistant_recall",
								Name:  searchHistoryToolName,
								Input: json.RawMessage(`{"intent":"Find assistant fact","query":"archivedassistantcobaltfact"}`),
							},
							{
								Kind:  model.BlockToolCall,
								ID:    "inmem_active_tail_probe",
								Name:  searchHistoryToolName,
								Input: json.RawMessage(`{"intent":"Check live tail","query":"unseenlivetailzephyrmarker"}`),
							},
							{
								Kind:  model.BlockToolCall,
								ID:    "inmem_agents_env_probe",
								Name:  searchHistoryToolName,
								Input: json.RawMessage(`{"intent":"Check agent context","query":"unseenagentsboilerplateonyx"}`),
							},
						},
					},
					Usage: model.Usage{InputTokens: 80, OutputTokens: 30},
				}, nil, nil
			},
			// 5. Turn 3, Step 2: Model observes tool results and replies.
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				recalledUserToolText = findToolResultByID(req.Messages, "inmem_user_recall")
				recalledAssistantToolText = findToolResultByID(req.Messages, "inmem_assistant_recall")
				activeTailProbeText = findToolResultByID(req.Messages, "inmem_active_tail_probe")
				agentsEnvProbeText = findToolResultByID(req.Messages, "inmem_agents_env_probe")
				return makeTextResponse("Recalled both in-memory archived messages."), nil, nil
			},
		},
	}

	sess, err := NewSession(fm, sbx, Config{
		Model:    "claude-sonnet-4-5",
		WorkDir:  workDir,
		TraceDir: "", // Explicitly in-memory only
		Context: ContextPolicy{
			DisableAutoCompact:  true,
			ProtectedTailTokens: 1,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	if sess.TraceDir() != "" || sess.TraceFile() != "" {
		t.Fatalf("expected empty TraceDir/TraceFile for in-memory session, got %q / %q", sess.TraceDir(), sess.TraceFile())
	}

	if _, err := sess.RunTurn(ctx, "Store raw user note archiveduserquartzfact.", nil); err != nil {
		t.Fatalf("Turn 1 RunTurn: %v", err)
	}
	if _, err := sess.RunTurn(ctx, "Proceed with second turn.", nil); err != nil {
		t.Fatalf("Turn 2 RunTurn: %v", err)
	}

	compactRes, err := sess.Compact(ctx)
	if err != nil || !compactRes.Performed {
		t.Fatalf("in-memory Compact failed: res=%+v err=%v", compactRes, err)
	}
	// Append-only transcript retains folded Turn 1; search derives covered history from it.
	if len(sess.Messages()) == 0 || len(sess.snapshotArchivedMessages()) == 0 {
		t.Fatalf("expected transcript to retain folded history after Compact: messages=%d archived=%d", len(sess.Messages()), len(sess.snapshotArchivedMessages()))
	}
	if len(sess.ProjectedMessages()) >= len(sess.Messages()) {
		t.Fatalf("expected ProjectedMessages to be shorter than transcript after Compact: projected=%d transcript=%d", len(sess.ProjectedMessages()), len(sess.Messages()))
	}

	if _, err := sess.RunTurn(ctx, "Recall early notes; live prompt marker unseenlivetailzephyrmarker.", nil); err != nil {
		t.Fatalf("Turn 3 RunTurn: %v", err)
	}

	if !strings.Contains(recalledUserToolText, "[archived_message] seq #1 (turn 1, user)") ||
		!strings.Contains(recalledUserToolText, "archiveduserquartzfact") ||
		strings.Contains(recalledUserToolText, "<session_env>") {
		t.Fatalf("unexpected in-memory user message recall:\n%s", recalledUserToolText)
	}
	if !strings.Contains(recalledAssistantToolText, "[archived_message] seq #2 (turn 1, assistant)") ||
		!strings.Contains(recalledAssistantToolText, "archivedassistantcobaltfact") {
		t.Fatalf("unexpected in-memory assistant message recall:\n%s", recalledAssistantToolText)
	}
	if activeTailProbeText != `No archived history matches found for "unseenlivetailzephyrmarker".` {
		t.Fatalf("in-memory active tail message leaked into search:\n%s", activeTailProbeText)
	}
	if agentsEnvProbeText != `No archived history matches found for "unseenagentsboilerplateonyx".` {
		t.Fatalf("in-memory <session_env> boilerplate leaked into search:\n%s", agentsEnvProbeText)
	}
}

func TestSearchToolCallValidationErrors(t *testing.T) {
	ctx := context.Background()
	sbx := &fakeSandbox{spec: SandboxSpec{Name: "fake-bun", Language: "typescript"}}

	var (
		malformedResult model.Block
		blankResult     model.Block
	)
	fm := &fakeModel{
		responses: []func(req model.Request) (model.Response, []model.StreamEvent, error){
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					StopReason: "tool_use",
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{Kind: model.BlockToolCall, ID: "bad_json", Name: searchHistoryToolName, Input: json.RawMessage(`{"query":`)},
							{Kind: model.BlockToolCall, ID: "empty_q", Name: searchHistoryToolName, Input: json.RawMessage(`{"intent":"Test blank query","query":"   "}`)},
						},
					},
				}, nil, nil
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				lastMsg := req.Messages[len(req.Messages)-1]
				for _, blk := range lastMsg.Blocks {
					switch blk.ToolUseID {
					case "bad_json":
						malformedResult = blk
					case "empty_q":
						blankResult = blk
					}
				}
				return makeTextResponse("Recovered from invalid search_history tool arguments."), nil, nil
			},
		},
	}

	sess, err := NewSession(fm, sbx, Config{Model: "claude-sonnet-4-5", WorkDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	if _, err := sess.RunTurn(ctx, "Test invalid search_history calls.", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if !malformedResult.IsError || !strings.Contains(malformedResult.Text, "invalid search_history JSON arguments") {
		t.Fatalf("unexpected malformed JSON tool result: %+v", malformedResult)
	}
	if !blankResult.IsError || !strings.Contains(blankResult.Text, "missing required argument: query") {
		t.Fatalf("unexpected blank query tool result: %+v", blankResult)
	}
}

func TestSearchCrossSourceSnippetDeduplicationAndPriority(t *testing.T) {
	traceDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(traceDir, "steps"), 0o755); err != nil {
		t.Fatalf("mkdir steps: %v", err)
	}

	sharedCodeBlock := strings.Join([]string{
		"func reconcileDispatchQuota(projectID int64, retryCnt int) bool {",
		"    if retryCnt <= 3 && projectID > 0 {",
		"        return DEDUP_SHARED_QUOTA_BEACON_8821(projectID)",
		"    }",
		"    return false",
		"}",
	}, "\n")

	// 1. Step output wraps sharedCodeBlock in formatStepOutputFile ("--- stdout ---" / "--- stderr ---").
	stepRel := "steps/018_quota_grep.out.txt"
	stepFileContent := formatStepOutputFile(ExecResult{ExitCode: 0}, sharedCodeBlock+"\n", "")
	stepAbs := filepath.Join(traceDir, filepath.FromSlash(stepRel))
	if err := os.WriteFile(stepAbs, []byte(stepFileContent), 0o600); err != nil {
		t.Fatalf("write step output: %v", err)
	}

	// 2. Archived tool_results message wraps identical stdout in FormatToolResult ("[stdout]") with extra whitespace.
	whitespaceVariant := strings.ReplaceAll(sharedCodeBlock, "    ", "  ")
	archivedToolText := FormatToolResult(ExecResult{Stdout: whitespaceVariant + "\n", ExitCode: 0}, "")

	// 3. Distinct secondary match (longer body so its BM25 score ranks below both copies of sharedCodeBlock,
	// proving Limit=2 would drop seq #2 without deduplication).
	distinctFollowUp := "Verified DEDUP_SHARED_QUOTA_BEACON_8821 caller in GeoTaskRunner during multi-stage rollout audit " +
		strings.Repeat("across regional scheduler worker pools and telemetry checkpoints ", 8)

	hits, err := SearchSessionHistory(HistorySearchInput{
		Query:             "DEDUP_SHARED_QUOTA_BEACON_8821",
		Limit:             2,
		CoveredThroughSeq: 3,
		ArchivedMessages: []SequencedMessage{
			{Seq: 1, Msg: toolResultMessage("call_18", archivedToolText)},
			{Seq: 2, Msg: textMessage(model.RoleAssistant, distinctFollowUp)},
		},
		TraceDir:        traceDir,
		HiddenStepFiles: map[string]bool{stepRel: true},
	})
	if err != nil {
		t.Fatalf("SearchSessionHistory dedup error: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("expected 2 deduplicated hits (step_output + distinct assistant note), got %d: %+v", len(hits), hits)
	}
	if hits[0].Source != SearchSourceStepOutput || !strings.HasPrefix(hits[0].Ref, stepRel+":L") {
		t.Fatalf("expected step_output with :Lstart-Lend coordinates to win over duplicate archived_message, got %+v", hits[0])
	}
	if hits[1].Source != SearchSourceArchivedMessage || !strings.Contains(hits[1].Ref, "seq #2") {
		t.Fatalf("expected second Top-K slot to hold distinct seq #2 match rather than duplicate code block, got %+v", hits[1])
	}

	// 4. Equal-score tie-breaker on distinct snippets prefers step_output over archived_message.
	tieRel := "steps/019_tie.out.txt"
	if err := os.WriteFile(filepath.Join(traceDir, filepath.FromSlash(tieRel)), []byte("EQUALSCORE_TIE_TOKEN alphabranch\n"), 0o600); err != nil {
		t.Fatalf("write tie step: %v", err)
	}
	tieHits, err := SearchSessionHistory(HistorySearchInput{
		Query:             "EQUALSCORE_TIE_TOKEN",
		Limit:             5,
		CoveredThroughSeq: 1,
		ArchivedMessages: []SequencedMessage{
			{Seq: 1, Msg: textMessage(model.RoleAssistant, "EQUALSCORE_TIE_TOKEN betabranch")},
		},
		TraceDir:        traceDir,
		HiddenStepFiles: map[string]bool{tieRel: true},
	})
	if err != nil || len(tieHits) != 2 {
		t.Fatalf("tie SearchSessionHistory hits=%+v err=%v", tieHits, err)
	}
	if tieHits[0].Source != SearchSourceStepOutput || tieHits[1].Source != SearchSourceArchivedMessage {
		t.Fatalf("expected step_output to win equal-score tie over archived_message, got %+v", tieHits)
	}
}

func TestSearchAdaptiveSnippetByteBudget(t *testing.T) {
	traceDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(traceDir, "steps"), 0o755); err != nil {
		t.Fatalf("mkdir steps: %v", err)
	}

	// Construct a ~1,300-byte contiguous matching block (> 800 B standard cap, <= 1,600 B compact cap).
	var blockLines []string
	blockLines = append(blockLines, "ADAPTIVE_BUDGET_START_ANCHOR_901 begin block")
	for idx := 1; idx <= 16; idx++ {
		blockLines = append(blockLines, fmt.Sprintf("  field_%02d: adaptive_window_payload_segment_value_%02d_padding_for_byte_budget_check", idx, idx))
	}
	blockLines = append(blockLines, "ADAPTIVE_BUDGET_END_ANCHOR_902 end block")
	stepRel := "steps/007_adaptive.out.txt"
	fullText := strings.Join(blockLines, "\n") + "\n"
	if len(fullText) <= maxHistorySnippetBytes || len(fullText) > maxHistorySnippetBytesCompact {
		t.Fatalf("test fixture size = %d bytes, want in (%d, %d]", len(fullText), maxHistorySnippetBytes, maxHistorySnippetBytesCompact)
	}
	if err := os.WriteFile(filepath.Join(traceDir, filepath.FromSlash(stepRel)), []byte(fullText), 0o600); err != nil {
		t.Fatalf("write adaptive step file: %v", err)
	}

	query := "ADAPTIVE_BUDGET_START_ANCHOR_901 ADAPTIVE_BUDGET_END_ANCHOR_902"

	// Default limit (5 > 3) and explicit limit=4 cap snippets at 800 bytes.
	for _, wideLimit := range []int{0, 4, 10} {
		hits, err := SearchSessionHistory(HistorySearchInput{
			Query:           query,
			Limit:           wideLimit,
			TraceDir:        traceDir,
			HiddenStepFiles: map[string]bool{stepRel: true},
		})
		if err != nil || len(hits) != 1 {
			t.Fatalf("wide limit=%d hits=%+v err=%v", wideLimit, hits, err)
		}
		if len(hits[0].Snippet) > maxHistorySnippetBytes {
			t.Fatalf("wide limit=%d snippet len=%d exceeded %d", wideLimit, len(hits[0].Snippet), maxHistorySnippetBytes)
		}
	}

	// Compact limits (1, 2, 3) expand per-hit snippet cap to 1,600 bytes, capturing both start and end anchors!
	for _, compactLimit := range []int{1, 2, 3} {
		hits, err := SearchSessionHistory(HistorySearchInput{
			Query:           query,
			Limit:           compactLimit,
			TraceDir:        traceDir,
			HiddenStepFiles: map[string]bool{stepRel: true},
		})
		if err != nil || len(hits) != 1 {
			t.Fatalf("compact limit=%d hits=%+v err=%v", compactLimit, hits, err)
		}
		gotLen := len(hits[0].Snippet)
		if gotLen <= maxHistorySnippetBytes || gotLen > maxHistorySnippetBytesCompact {
			t.Fatalf("compact limit=%d snippet len=%d, want in (%d, %d]", compactLimit, gotLen, maxHistorySnippetBytes, maxHistorySnippetBytesCompact)
		}
		if !strings.Contains(hits[0].Snippet, "ADAPTIVE_BUDGET_START_ANCHOR_901") || !strings.Contains(hits[0].Snippet, "ADAPTIVE_BUDGET_END_ANCHOR_902") {
			t.Fatalf("compact limit=%d failed to capture full 1.3KB span:\n%s", compactLimit, hits[0].Snippet)
		}
	}
}

func TestSearchRefReadThroughAndSecurityConfinement(t *testing.T) {
	// 1. Verify SearchHistoryToolDef schema exposes ref, start_line, end_line and makes query optional.
	def := SearchHistoryToolDef()
	props, _ := def.Parameters["properties"].(map[string]any)
	for _, wantProp := range []string{"query", "limit", "ref", "start_line", "end_line"} {
		if _, ok := props[wantProp]; !ok {
			t.Fatalf("SearchHistoryToolDef missing property %q: %+v", wantProp, props)
		}
	}
	if reqSlice, hasReq := def.Parameters["required"].([]string); hasReq && len(reqSlice) > 0 {
		t.Fatalf("SearchHistoryToolDef should not force required query when ref is supported, got %v", reqSlice)
	}

	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside_secret.txt")
	if err := os.WriteFile(outsideFile, []byte("OUTSIDE_ESCAPE_SECRET\n"), 0o600); err != nil {
		t.Fatalf("write outside secret: %v", err)
	}

	traceDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(traceDir, "steps"), 0o755); err != nil {
		t.Fatalf("mkdir steps: %v", err)
	}
	if err := os.WriteFile(filepath.Join(traceDir, "trace.jsonl"), []byte(`{"type":"user_message","seq":1,"turn":1,"text":"raw trace"}`+"\n"), 0o600); err != nil {
		t.Fatalf("write trace.jsonl: %v", err)
	}

	// Build a 260-line hidden step output file + a visible active step file + a secret-heavy large step file.
	hiddenRel := "steps/018_dispatch_rules.out.txt"
	var stepLines []string
	for idx := 1; idx <= 260; idx++ {
		stepLines = append(stepLines, fmt.Sprintf("dispatch rule line %03d: trigger_mode=CRON", idx))
	}
	if err := os.WriteFile(filepath.Join(traceDir, filepath.FromSlash(hiddenRel)), []byte(strings.Join(stepLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write hidden step: %v", err)
	}

	activeRel := "steps/019_active_visible.out.txt"
	if err := os.WriteFile(filepath.Join(traceDir, filepath.FromSlash(activeRel)), []byte("active tail line\n"), 0o600); err != nil {
		t.Fatalf("write active step: %v", err)
	}

	largeSecretRel := "steps/020_large_scrub.out.txt"
	rawSecret := "sk-proj-superSecretRefReadThroughToken998877"
	var heavyLines []string
	for idx := 1; idx <= 90; idx++ {
		heavyLines = append(heavyLines, fmt.Sprintf("row %02d OPENAI_API_KEY=%s payload=%s", idx, rawSecret, strings.Repeat("🚀中文", 16)))
	}
	if err := os.WriteFile(filepath.Join(traceDir, filepath.FromSlash(largeSecretRel)), []byte(strings.Join(heavyLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write large secret step: %v", err)
	}

	escapeSymlinkRel := "steps/021_escape_link.out.txt"
	symlinkErr := os.Symlink(outsideFile, filepath.Join(traceDir, filepath.FromSlash(escapeSymlinkRel)))

	hiddenMap := map[string]bool{
		hiddenRel:      true,
		largeSecretRel: true,
	}
	if symlinkErr == nil {
		hiddenMap[escapeSymlinkRel] = true
	}

	compartments := []Compartment{
		{
			ID: 1, StartSeq: 1, EndSeq: 4, Importance: 40,
			P1: "## Goals\n- Preserve dispatch rule precedence\n## Key Decisions\n- Keep retryCnt <= 3\n- OPENAI_API_KEY=" + rawSecret,
			P2: "Dispatch precedence", P3: "Dispatch", P4: "dispatch retryCnt",
		},
		{
			ID: 2, StartSeq: 5, EndSeq: 8, Importance: 85,
			P1: "Visible TierP1 compartment body", P2: "Visible", P3: "Visible", P4: "visible",
		},
	}
	tiers := map[int]DecayTier{1: TierP5, 2: TierP1}

	// 2. Default ref read-through: one page now carries up to 200 lines / 8 KiB
	// (was 80 lines / 4 KiB); this fixture's ~47-byte lines stop at the byte cap (L171).
	defaultHits, err := SearchSessionHistory(HistorySearchInput{
		Ref:             hiddenRel,
		TraceDir:        traceDir,
		HiddenStepFiles: hiddenMap,
	})
	if err != nil || len(defaultHits) != 1 {
		t.Fatalf("default ref inspect hits=%+v err=%v", defaultHits, err)
	}
	if defaultHits[0].Source != SearchSourceStepOutput || defaultHits[0].Score != 1.0 || defaultHits[0].Ref != hiddenRel+":L1-L171" {
		t.Fatalf("unexpected default ref hit metadata: %+v", defaultHits[0])
	}
	if !strings.HasPrefix(defaultHits[0].Snippet, "// steps/018_dispatch_rules.out.txt (lines 1-171 of 260)\nL1: dispatch rule line 001") ||
		!strings.Contains(defaultHits[0].Snippet, "\nL171: dispatch rule line 171") ||
		strings.Contains(defaultHits[0].Snippet, "\nL172:") {
		t.Fatalf("unexpected default ref snippet (want one >80-line page within %d bytes):\n%s", maxRefInspectBytes, defaultHits[0].Snippet)
	}

	// 3. Parsing ":L199-L220" suffix when StartLine == 0, and overriding when StartLine > 0.
	suffixHits, err := SearchSessionHistory(HistorySearchInput{
		Ref:             hiddenRel + ":L199-L220",
		TraceDir:        traceDir,
		HiddenStepFiles: hiddenMap,
	})
	if err != nil || len(suffixHits) != 1 {
		t.Fatalf("suffix ref inspect hits=%+v err=%v", suffixHits, err)
	}
	if !strings.HasPrefix(suffixHits[0].Snippet, "// steps/018_dispatch_rules.out.txt (lines 199-220 of 260)\nL199: dispatch rule line 199") ||
		!strings.Contains(suffixHits[0].Snippet, "\nL220: dispatch rule line 220") ||
		strings.Contains(suffixHits[0].Snippet, "L221:") {
		t.Fatalf("unexpected :L199-L220 ref snippet:\n%s", suffixHits[0].Snippet)
	}

	overrideHits, err := SearchSessionHistory(HistorySearchInput{
		Ref:             hiddenRel + ":L199-L220",
		StartLine:       221,
		EndLine:         230,
		TraceDir:        traceDir,
		HiddenStepFiles: hiddenMap,
	})
	if err != nil || len(overrideHits) != 1 || overrideHits[0].Ref != hiddenRel+":L221-L230" {
		t.Fatalf("explicit StartLine override failed: hits=%+v err=%v", overrideHits, err)
	}

	// 4. Line cap (256) and 8,192-byte scrubbed UTF-8 cap.
	maxLineHits, err := SearchSessionHistory(HistorySearchInput{
		Ref:             largeSecretRel,
		StartLine:       1,
		EndLine:         500,
		TraceDir:        traceDir,
		HiddenStepFiles: hiddenMap,
	})
	if err != nil || len(maxLineHits) != 1 {
		t.Fatalf("8KiB cap ref inspect hits=%+v err=%v", maxLineHits, err)
	}
	if len(maxLineHits[0].Snippet) > maxRefInspectBytes || !utf8.ValidString(maxLineHits[0].Snippet) {
		t.Fatalf("ref snippet len=%d validUTF8=%v, want <= %d valid UTF-8", len(maxLineHits[0].Snippet), utf8.ValidString(maxLineHits[0].Snippet), maxRefInspectBytes)
	}
	if strings.Contains(maxLineHits[0].Snippet, rawSecret) || !strings.Contains(maxLineHits[0].Snippet, "OPENAI_API_KEY=[REDACTED]") {
		t.Fatalf("ref snippet failed secret scrubbing:\n%s", maxLineHits[0].Snippet)
	}

	// Also verify the 256-line cap on short lines that stay under the byte cap:
	short250Rel := "steps/022_short_lines.out.txt"
	shortLines := make([]string, 250)
	for i := range shortLines {
		shortLines[i] = fmt.Sprintf("v%d", i+1)
	}
	if err := os.WriteFile(filepath.Join(traceDir, filepath.FromSlash(short250Rel)), []byte(strings.Join(shortLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write short250: %v", err)
	}
	hiddenMap[short250Rel] = true
	capped200Hits, err := SearchSessionHistory(HistorySearchInput{
		Ref:             short250Rel,
		StartLine:       1,
		EndLine:         250,
		TraceDir:        traceDir,
		HiddenStepFiles: hiddenMap,
	})
	if err != nil || len(capped200Hits) != 1 || capped200Hits[0].Ref != short250Rel+":L1-L250" {
		t.Fatalf("expected explicit 250-line short-line page within the 256-line cap, got hits=%+v err=%v", capped200Hits, err)
	}

	// 5. Compartment ref inspection ("C1" and full ref string) + TierP1 active compartment rejection.
	for _, compRef := range []string{"C1", "C1 (seq 1..4, tier P5)"} {
		compHits, compErr := SearchSessionHistory(HistorySearchInput{
			Ref:           compRef,
			StartLine:     1,
			EndLine:       10,
			Compartments:  compartments,
			ActiveM0Tiers: tiers,
		})
		if compErr != nil || len(compHits) != 1 || compHits[0].Source != SearchSourceCompartment {
			t.Fatalf("compartment ref %q failed: hits=%+v err=%v", compRef, compHits, compErr)
		}
		if !strings.HasPrefix(compHits[0].Snippet, "// C1 (lines 1-") || strings.Contains(compHits[0].Snippet, rawSecret) {
			t.Fatalf("unexpected compartment ref snippet:\n%s", compHits[0].Snippet)
		}
	}
	if _, visibleCompErr := SearchSessionHistory(HistorySearchInput{
		Ref:           "C2",
		Compartments:  compartments,
		ActiveM0Tiers: tiers,
	}); visibleCompErr == nil {
		t.Fatalf("expected active TierP1 compartment C2 ref inspection to be rejected")
	}

	// 6. Security & visibility rejections: active step file, trace.jsonl, traversal, absolute path, symlink escape, invalid line bounds.
	rejectedInputs := []HistorySearchInput{
		{Ref: activeRel, TraceDir: traceDir, HiddenStepFiles: hiddenMap},
		{Ref: "trace.jsonl", TraceDir: traceDir, HiddenStepFiles: hiddenMap},
		{Ref: "../outside_secret.txt", TraceDir: traceDir, HiddenStepFiles: map[string]bool{"../outside_secret.txt": true}},
		{Ref: "steps/../../outside_secret.txt", TraceDir: traceDir, HiddenStepFiles: hiddenMap},
		{Ref: `..\outside_secret.txt`, TraceDir: traceDir, HiddenStepFiles: hiddenMap},
		{Ref: outsideFile, TraceDir: traceDir, HiddenStepFiles: map[string]bool{outsideFile: true}},
		{Ref: hiddenRel, StartLine: -1, TraceDir: traceDir, HiddenStepFiles: hiddenMap},
		{Ref: hiddenRel, StartLine: 20, EndLine: 10, TraceDir: traceDir, HiddenStepFiles: hiddenMap},
		{Ref: hiddenRel, StartLine: 999, TraceDir: traceDir, HiddenStepFiles: hiddenMap},
		{Ref: "C99", Compartments: compartments, ActiveM0Tiers: tiers},
	}
	if symlinkErr == nil {
		rejectedInputs = append(rejectedInputs, HistorySearchInput{
			Ref:             escapeSymlinkRel,
			TraceDir:        traceDir,
			HiddenStepFiles: hiddenMap,
		})
	}
	for idx, badInput := range rejectedInputs {
		if gotHits, badErr := SearchSessionHistory(badInput); badErr == nil {
			t.Fatalf("case #%d (%+v): expected error, got hits=%+v", idx, badInput, gotHits)
		}
	}

	// 7. Concurrent -race stress mixing query searches and confined ref read-throughs.
	var wg sync.WaitGroup
	for worker := range 12 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := range 10 {
				if (id+iter)%2 == 0 {
					start := 1 + ((id*7 + iter*13) % 180)
					hits, callErr := SearchSessionHistory(HistorySearchInput{
						Ref:             hiddenRel,
						StartLine:       start,
						EndLine:         start + 15,
						TraceDir:        traceDir,
						HiddenStepFiles: hiddenMap,
					})
					if callErr != nil || len(hits) != 1 {
						t.Errorf("concurrent ref read failed: hits=%+v err=%v", hits, callErr)
						return
					}
					continue
				}
				hits, callErr := SearchSessionHistory(HistorySearchInput{
					Query:           "trigger_mode",
					Limit:           3,
					Compartments:    compartments,
					ActiveM0Tiers:   tiers,
					TraceDir:        traceDir,
					HiddenStepFiles: hiddenMap,
				})
				if callErr != nil || len(hits) == 0 {
					t.Errorf("concurrent query search failed: hits=%+v err=%v", hits, callErr)
					return
				}
			}
		}(worker)
	}
	wg.Wait()
}

func TestSearchEndToEndSessionRefReadThrough(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceRoot := t.TempDir()

	stepLines := make([]string, 30)
	for idx := range stepLines {
		stepLines[idx] = fmt.Sprintf("diag-line-%02d: DISPATCH_RULE_MATRIX_ROW_%02d", idx+1, idx+1)
	}
	sbx := &fakeSandbox{
		spec: SandboxSpec{Name: "fake-bun", Language: "typescript", Filesystem: "workspace-rw"},
		results: []func(req ExecRequest) (ExecResult, []StreamChunk, error){
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{Stdout: strings.Join(stepLines, "\n") + "\n", ExitCode: 0}, nil, nil
			},
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{Stdout: "active-live-step-output\n", ExitCode: 0}, nil, nil
			},
		},
	}

	var (
		stepRefResultText string
		compRefResultText string
		activeRefErrBlock model.Block
	)

	fm := &fakeModel{
		responses: []func(req model.Request) (model.Response, []model.StreamEvent, error){
			// Turn 1: Run step 1 (30 lines) and complete turn so Compact #1 archives step 1.
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return makeToolCallResponse("call_step_1", runCodeToolName, `{"intent":"dump matrix","code":"console.log('matrix')"}`), nil, nil
			},
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return makeTextResponse("Matrix captured."), nil, nil
			},
			// Compact #1 summarizer -> C1.
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return makeTextResponse(makeCompartmentJSON(35, "## Goals\nMatrix captured in steps/001_dump-matrix.out.txt\n## Key Decisions\nKeep rule priority", "- Matrix", "Matrix.", "matrix")), nil, nil
			},
			// Turn 2 + Compact #2 -> pushes C1 into decayed tier so C1 is inspectable via ref.
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return makeTextResponse("Turn 2 completed."), nil, nil
			},
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return makeTextResponse(makeCompartmentJSON(90, "## Goals\nFollow-up stage rollout across clusters with detailed canary verification steps and lag gates.", "- Rollout", "Rollout.", "rollout")), nil, nil
			},
			// Turn 3: Run active step 2 (visible in live tail), then invoke search_history with ref-only calls!
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return makeToolCallResponse("call_step_2", runCodeToolName, `{"intent":"live check","code":"console.log('live')"}`), nil, nil
			},
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					StopReason: "tool_use",
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{
								Kind:  model.BlockToolCall,
								ID:    "ref_step_read",
								Name:  searchHistoryToolName,
								Input: json.RawMessage(`{"intent":"Inspect step 1 output lines","ref":"steps/001_dump-matrix.out.txt:L1-L5","start_line":10,"end_line":14}`),
							},
							{
								Kind:  model.BlockToolCall,
								ID:    "ref_comp_read",
								Name:  searchHistoryToolName,
								Input: json.RawMessage(`{"intent":"Inspect compartment C1","ref":"C1","start_line":1,"end_line":5}`),
							},
							{
								Kind:  model.BlockToolCall,
								ID:    "ref_active_blocked",
								Name:  searchHistoryToolName,
								Input: json.RawMessage(`{"intent":"Verify active step ref is blocked","ref":"steps/002_live-check.out.txt"}`),
							},
						},
					},
				}, nil, nil
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				stepRefResultText = findToolResultByID(req.Messages, "ref_step_read")
				compRefResultText = findToolResultByID(req.Messages, "ref_comp_read")
				lastMsg := req.Messages[len(req.Messages)-1]
				for _, blk := range lastMsg.Blocks {
					if blk.ToolUseID == "ref_active_blocked" {
						activeRefErrBlock = blk
					}
				}
				return makeTextResponse("Inspected archived refs."), nil, nil
			},
		},
	}

	sess, err := NewSession(fm, sbx, Config{
		Model:     "claude-sonnet-4-5",
		WorkDir:   workDir,
		TraceDir:  traceRoot,
		SessionID: "e2e_ref_readthrough",
		Context: ContextPolicy{
			DisableAutoCompact:  true,
			ProtectedTailTokens: 1,
			HistoryBudgetTokens: 55,
			ArchiveOutputBytes:  200,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	if _, err := sess.RunTurn(ctx, "Capture dispatch matrix.", nil); err != nil {
		t.Fatalf("Turn 1: %v", err)
	}
	if _, err := sess.Compact(ctx); err != nil {
		t.Fatalf("Compact 1: %v", err)
	}
	if _, err := sess.RunTurn(ctx, "Prepare rollout.", nil); err != nil {
		t.Fatalf("Turn 2: %v", err)
	}
	if _, err := sess.Compact(ctx); err != nil {
		t.Fatalf("Compact 2: %v", err)
	}
	if _, err := sess.RunTurn(ctx, "Inspect archived step lines and C1 without query.", nil); err != nil {
		t.Fatalf("Turn 3: %v", err)
	}

	if !strings.Contains(stepRefResultText, "// steps/001_dump-matrix.out.txt (lines 10-14 of ") ||
		!strings.Contains(stepRefResultText, "L10: ") ||
		!strings.Contains(stepRefResultText, "L14: ") {
		t.Fatalf("unexpected step ref read-through output:\n%s", stepRefResultText)
	}
	if !strings.Contains(compRefResultText, "// C1 (lines 1-") || !strings.Contains(compRefResultText, "Keep rule priority") {
		t.Fatalf("unexpected compartment ref read-through output:\n%s", compRefResultText)
	}
	if !activeRefErrBlock.IsError {
		t.Fatalf("expected active step ref read-through to return IsError=true, got %+v", activeRefErrBlock)
	}
}

func TestSearchActiveTurnTruncatedRefReadThroughAndAbsNormalization(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceRoot := t.TempDir()
	sessionID := "active_turn_truncated_ref"
	sessTraceDir := filepath.Join(traceRoot, sessionID)

	// Build a ~47 KiB stdout where HAIER_CUSTOMER_ID = 12503 sits in the omitted middle gap (after the 24 KiB head, before the 8 KiB tail).
	var stepOutLines []string
	for idx := 1; idx <= 500; idx++ {
		stepOutLines = append(stepOutLines, fmt.Sprintf("head-pad-%03d: tenant_audit_record_padding_for_32kib_head_window", idx))
	}
	omittedTargetLineIdx := len(stepOutLines) + 1
	stepOutLines = append(stepOutLines, "MIDDLE_GAP_SENTINEL: HAIER_CUSTOMER_ID = 12503 (verified campaign isolation)")
	for idx := 1; idx <= 200; idx++ {
		stepOutLines = append(stepOutLines, fmt.Sprintf("tail-pad-%03d: tenant_audit_record_padding_for_8kib_tail_window", idx))
	}
	largeStdout := strings.Join(stepOutLines, "\n") + "\n"

	sbx := &fakeSandbox{
		spec: SandboxSpec{Name: "fake-bun", Language: "typescript", Filesystem: "workspace-rw"},
		results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{Stdout: largeStdout, ExitCode: 0}, nil, nil
			},
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{Stdout: "small-active-step-output\n", ExitCode: 0}, nil, nil
			},
		},
	}

	var (
		inlineStep1Result string
		relRefToolText    string
		absRefToolText    string
		smallAbsRefErrBlk model.Block
	)

	// In .out.txt, formatStepOutputFile prepends 6 header lines before stdout line 1.
	targetOutLine := omittedTargetLineIdx + 6
	relStep1Out := "steps/001_dump-tenants.out.txt"
	absStep1Out := filepath.Join(sessTraceDir, "steps", "001_dump-tenants.out.txt")
	absStep2SmallOut := filepath.Join(sessTraceDir, "steps", "002_small-probe.out.txt")

	fm := &fakeModel{
		responses: []func(req model.Request) (model.Response, []model.StreamEvent, error){
			// 1. Same active Turn 1, Step 1: run >32 KiB step + small step.
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					StopReason: "tool_use",
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{
								Kind:  model.BlockToolCall,
								ID:    "call_big_1",
								Name:  runCodeToolName,
								Input: json.RawMessage(`{"intent":"dump tenants","code":"console.log('big')"}`),
							},
							{
								Kind:  model.BlockToolCall,
								ID:    "call_small_2",
								Name:  runCodeToolName,
								Input: json.RawMessage(`{"intent":"small probe","code":"console.log('small')"}`),
							},
						},
					},
				}, nil, nil
			},
			// 2. Same active Turn 1 (zero compactions!), Step 2: paginate omitted middle lines via both relative and in-trace absolute ref!
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				inlineStep1Result = findToolResultByID(req.Messages, "call_big_1")
				relArgs, _ := json.Marshal(searchHistoryArgs{
					Intent:    "Read relative output",
					Ref:       relStep1Out,
					StartLine: targetOutLine - 2,
					EndLine:   targetOutLine + 2,
				})
				absArgs, _ := json.Marshal(searchHistoryArgs{
					Intent: "Read absolute output",
					Ref:    fmt.Sprintf("%s:L%d-L%d", absStep1Out, targetOutLine-1, targetOutLine+1),
				})
				smallAbsArgs, _ := json.Marshal(searchHistoryArgs{
					Intent: "Read small output",
					Ref:    absStep2SmallOut,
				})
				return model.Response{
					StopReason: "tool_use",
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{Kind: model.BlockToolCall, ID: "ref_rel_active", Name: searchHistoryToolName, Input: relArgs},
							{Kind: model.BlockToolCall, ID: "ref_abs_active", Name: searchHistoryToolName, Input: absArgs},
							{Kind: model.BlockToolCall, ID: "ref_abs_small", Name: searchHistoryToolName, Input: smallAbsArgs},
						},
					},
				}, nil, nil
			},
			// 3. Observe paginated omitted lines and conclude Turn 1.
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				relRefToolText = findToolResultByID(req.Messages, "ref_rel_active")
				absRefToolText = findToolResultByID(req.Messages, "ref_abs_active")
				lastMsg := req.Messages[len(req.Messages)-1]
				for _, blk := range lastMsg.Blocks {
					if blk.ToolUseID == "ref_abs_small" {
						smallAbsRefErrBlk = blk
					}
				}
				return makeTextResponse("Confirmed HAIER_CUSTOMER_ID = 12503 from omitted lines."), nil, nil
			},
		},
	}

	sess, err := NewSession(fm, sbx, Config{
		Model:     "claude-sonnet-4-5",
		WorkDir:   workDir,
		TraceDir:  traceRoot,
		SessionID: sessionID,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	res, err := sess.RunTurn(ctx, "Find Haier customer ID.", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if !strings.Contains(res.Reply, "12503") {
		t.Fatalf("unexpected reply: %q", res.Reply)
	}
	if strings.Contains(inlineStep1Result, "HAIER_CUSTOMER_ID = 12503") {
		t.Fatalf("expected HAIER_CUSTOMER_ID = 12503 to be omitted from 12 KiB inline result")
	}
	for label, got := range map[string]string{"relative": relRefToolText, "in-trace-abs": absRefToolText} {
		if !strings.Contains(got, "HAIER_CUSTOMER_ID = 12503") || !strings.Contains(got, "[step_output] "+relStep1Out+":L") {
			t.Fatalf("%s active-turn ref read-through failed to recover omitted line or normalize ref:\n%s", label, got)
		}
	}
	if !smallAbsRefErrBlk.IsError {
		t.Fatalf("expected small un-truncated active step abs ref to be rejected, got %+v", smallAbsRefErrBlk)
	}

	// Direct SearchSessionHistory with HiddenStepFiles==nil also allows >32 KiB confined step ref while rejecting external symlinks.
	directHits, err := SearchSessionHistory(HistorySearchInput{
		Ref:       absStep1Out,
		StartLine: targetOutLine - 1,
		EndLine:   targetOutLine + 1,
		TraceDir:  sessTraceDir,
	})
	if err != nil || len(directHits) != 1 || !strings.Contains(directHits[0].Snippet, "HAIER_CUSTOMER_ID = 12503") {
		t.Fatalf("direct SearchSessionHistory on >32KiB step without HiddenStepFiles failed: hits=%+v err=%v", directHits, err)
	}
	extDir := t.TempDir()
	extLink := filepath.Join(extDir, "sneaky.out.txt")
	if os.Symlink(absStep1Out, extLink) == nil {
		if _, symErr := SearchSessionHistory(HistorySearchInput{Ref: extLink, TraceDir: sessTraceDir}); symErr == nil {
			t.Fatalf("expected external symlink pointing into traceDir to be rejected")
		}
	}
}

func TestExactSeqRefReturnsOnlyThatSeqByDefault(t *testing.T) {
	var archived []SequencedMessage
	for seq := 1; seq <= 9; seq++ {
		role := model.RoleAssistant
		if seq%2 == 1 {
			role = model.RoleUser
		}
		archived = append(archived, SequencedMessage{Seq: seq, Msg: textMessage(role, fmt.Sprintf("SEQTOK_%02d unique body for seq %d", seq, seq))})
	}
	searchSeq := func(input HistorySearchInput) string {
		t.Helper()
		input.CoveredThroughSeq = 9
		input.ArchivedMessages = archived
		hits, err := SearchSessionHistory(input)
		if err != nil || len(hits) != 1 {
			t.Fatalf("seq search %+v hits=%+v err=%v", input, hits, err)
		}
		return hits[0].Snippet
	}

	// Exact seq:N returns only seq N — no neighbouring tool_call JSON dumps.
	exact := searchSeq(HistorySearchInput{Ref: "seq:5"})
	if !strings.Contains(exact, "SEQTOK_05") || strings.Contains(exact, "SEQTOK_03") || strings.Contains(exact, "SEQTOK_04") || strings.Contains(exact, "SEQTOK_06") || strings.Contains(exact, "SEQTOK_07") {
		t.Fatalf("exact seq:5 leaked neighbours:\n%s", exact)
	}
	if !strings.HasPrefix(exact, "// seq 5..5 ") {
		t.Fatalf("exact seq:5 header = %q, want seq 5..5", exact)
	}

	// context_seqs opts into neighbours explicitly (old +/-2 behaviour on demand).
	withContext := searchSeq(HistorySearchInput{Ref: "seq:5", ContextSeqs: 2})
	for _, want := range []string{"SEQTOK_03", "SEQTOK_04", "SEQTOK_05", "SEQTOK_06", "SEQTOK_07"} {
		if !strings.Contains(withContext, want) {
			t.Fatalf("seq:5 context_seqs=2 missing %q:\n%s", want, withContext)
		}
	}
	if strings.Contains(withContext, "SEQTOK_02") || strings.Contains(withContext, "SEQTOK_08") {
		t.Fatalf("seq:5 context_seqs=2 over-expanded:\n%s", withContext)
	}

	// Explicit ranges keep their exact semantics and ignore context_seqs.
	ranged := searchSeq(HistorySearchInput{Ref: "seq:4-6", ContextSeqs: 2})
	for _, want := range []string{"SEQTOK_04", "SEQTOK_05", "SEQTOK_06"} {
		if !strings.Contains(ranged, want) {
			t.Fatalf("seq:4-6 missing %q:\n%s", want, ranged)
		}
	}
	if strings.Contains(ranged, "SEQTOK_03") || strings.Contains(ranged, "SEQTOK_07") {
		t.Fatalf("seq:4-6 range expanded by context_seqs:\n%s", ranged)
	}

	// Tool schema + JSON args surface the opt-in and validate its bound.
	props, _ := SearchHistoryToolDef().Parameters["properties"].(map[string]any)
	if _, ok := props["context_seqs"]; !ok {
		t.Fatalf("SearchHistoryToolDef missing context_seqs property: %+v", props)
	}
	args, err := parseSearchHistoryArgs([]byte(`{"intent":"read seq","ref":"seq:5","context_seqs":2}`))
	if err != nil || args.ContextSeqs != 2 {
		t.Fatalf("parse context_seqs args=%+v err=%v", args, err)
	}
	if _, err := parseSearchHistoryArgs([]byte(`{"intent":"read seq","ref":"seq:5","context_seqs":99}`)); err == nil {
		t.Fatalf("context_seqs=99 unexpectedly accepted")
	}
}

func TestExactSeqRefReads200LineMessageInOnePage(t *testing.T) {
	var bodyLines []string
	for i := 1; i <= 200; i++ {
		bodyLines = append(bodyLines, fmt.Sprintf("plan %03d xxxxxxxxxx", i))
	}
	input := HistorySearchInput{
		Ref: "seq:10", CoveredThroughSeq: 10,
		ArchivedMessages: []SequencedMessage{{Seq: 10, Msg: textMessage(model.RoleAssistant, strings.Join(bodyLines, "\n"))}},
	}
	hits, err := SearchSessionHistory(input)
	if err != nil || len(hits) != 1 {
		t.Fatalf("200-line seq read hits=%+v err=%v", hits, err)
	}
	// Transcript adds one [seq=...] header line, so 201 numbered lines total.
	if !strings.Contains(hits[0].Snippet, "(lines 1-201 of 201)") || !strings.Contains(hits[0].Snippet, "plan 200 xxxxxxxxxx") {
		t.Fatalf("200-line message was paged/truncated in one default read:\n%.200s...", hits[0].Snippet)
	}
	if len(hits[0].Snippet) > maxRefInspectBytes || !utf8.ValidString(hits[0].Snippet) {
		t.Fatalf("ref page len=%d validUTF8=%v, want <= %d valid UTF-8", len(hits[0].Snippet), utf8.ValidString(hits[0].Snippet), maxRefInspectBytes)
	}
	if maxRefInspectBytes < 6000 || maxRefInspectBytes > 9000 || maxRefInspectLines < 200 {
		t.Fatalf("ref page budget = %d bytes/%d lines, want ~6-8KiB/~200 lines", maxRefInspectBytes, maxRefInspectLines)
	}
}

func TestKeywordSearchSnippetAndTotalBudgetTightened(t *testing.T) {
	var archived []SequencedMessage
	for seq := 1; seq <= 12; seq++ {
		lines := []string{fmt.Sprintf("BUDGETTOKEN seqmarker%02d", seq)}
		for k := 1; k <= 20; k++ {
			lines = append(lines, fmt.Sprintf("filler_%02d_%02d_%s", seq, k, strings.Repeat("y", 48)))
		}
		archived = append(archived, SequencedMessage{Seq: seq, Msg: textMessage(model.RoleAssistant, strings.Join(lines, "\n"))})
	}
	hits, err := SearchSessionHistory(HistorySearchInput{
		Query: "BUDGETTOKEN seqmarker", Limit: 10, CoveredThroughSeq: 12, ArchivedMessages: archived,
	})
	if err != nil || len(hits) == 0 {
		t.Fatalf("keyword budget search hits=%+v err=%v", hits, err)
	}
	total := 0
	for _, hit := range hits {
		if len(hit.Snippet) > maxHistorySnippetBytes {
			t.Fatalf("per-hit snippet len=%d exceeds tightened default %d: %q", len(hit.Snippet), maxHistorySnippetBytes, hit.Snippet)
		}
		if strings.Contains(hit.Snippet, "filler_") && strings.Contains(hit.Snippet, "_20_") {
			t.Fatalf("snippet dumped whole message instead of core window: %q", hit.Snippet)
		}
		total += len(hit.Ref) + len(hit.Snippet) + historyHitFormatOverheadBytes
	}
	if total > maxHistorySearchTotalBytes {
		t.Fatalf("total search payload=%d bytes exceeds budget %d (hits=%d)", total, maxHistorySearchTotalBytes, len(hits))
	}
	if maxHistorySearchTotalBytes < 3000 || maxHistorySearchTotalBytes > 5000 {
		t.Fatalf("total budget=%d, want ~3-4KiB", maxHistorySearchTotalBytes)
	}
	formatted := FormatHistorySearchResults("BUDGETTOKEN", hits)
	if len(formatted) > maxHistorySearchTotalBytes+len(hits)*16 {
		t.Fatalf("formatted result len=%d too large for %d hits", len(formatted), len(hits))
	}
}

func textMessage(role model.Role, text string) model.Message {
	return model.Message{
		Role:   role,
		Blocks: []model.Block{{Kind: model.BlockText, Text: text}},
	}
}

func toolCallMessage(callID, toolName, rawJSON string) model.Message {
	return model.Message{
		Role: model.RoleAssistant,
		Blocks: []model.Block{
			{Kind: model.BlockToolCall, ID: callID, Name: toolName, Input: json.RawMessage(rawJSON)},
		},
	}
}

func toolResultMessage(callID, text string) model.Message {
	return model.Message{
		Role: model.RoleUser,
		Blocks: []model.Block{
			{Kind: model.BlockToolResult, ToolUseID: callID, Text: text},
		},
	}
}

func makeTextResponse(text string) model.Response {
	return model.Response{
		StopReason: "end_turn",
		Message:    textMessage(model.RoleAssistant, text),
		Usage:      model.Usage{InputTokens: 50, OutputTokens: 20},
	}
}

func makeToolCallResponse(callID, toolName, rawJSON string) model.Response {
	return model.Response{
		StopReason: "tool_use",
		Message:    toolCallMessage(callID, toolName, rawJSON),
		Usage:      model.Usage{InputTokens: 50, OutputTokens: 20},
	}
}

func makeCompartmentJSON(importance int, p1, p2, p3, p4 string) string {
	payload := map[string]any{
		"importance": importance,
		"p1":         p1,
		"p2":         p2,
		"p3":         p3,
		"p4":         p4,
	}
	encoded, _ := json.Marshal(payload)
	return string(encoded)
}

func hasAdvertisedTool(defs []model.ToolDef, wantName string) bool {
	return slices.ContainsFunc(defs, func(def model.ToolDef) bool {
		return def.Name == wantName
	})
}

func findToolResultByID(messages []model.Message, toolUseID string) string {
	for _, msg := range messages {
		for _, blk := range msg.Blocks {
			if blk.Kind == model.BlockToolResult && blk.ToolUseID == toolUseID {
				return blk.Text
			}
		}
	}
	return ""
}
