package hyperion

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"hyperion/model"
)

func TestCompactionHistorianRoutingAndCompartmentObserver(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()

	mainClient := &compactionModelClient{
		provider: "openai",
		mainResponses: []compactionResponder{
			testTextResponse(padCompactionTokens("main-turn-1-reply", 320), model.Usage{InputTokens: 100, OutputTokens: 40}),
			testTextResponse(padCompactionTokens("main-turn-2-reply", 320), model.Usage{InputTokens: 120, OutputTokens: 40}),
			testTextResponse("main-turn-3-after-historian", model.Usage{InputTokens: 90, OutputTokens: 20}),
		},
	}
	historianClient := &compactionModelClient{
		provider: "anthropic",
		summaryResponses: []compactionResponder{
			testCompartmentResponse(
				88,
				"## Goals\n- Dedicated historian C1 summary",
				"- Dedicated historian C1 P2",
				"Dedicated historian C1.",
				"historian c1",
				model.Usage{InputTokens: 45, OutputTokens: 18},
			),
		},
	}

	var observedMu sync.Mutex
	var observedMinted []Compartment

	sess, err := NewSession(mainClient, &fakeSandbox{spec: testTraceSandboxSpec()}, Config{
		Model:           "o3-pro",
		ReasoningEffort: "high",
		WorkDir:         workDir,
		Context: ContextPolicy{
			DisableAutoCompact:  true,
			ContextWindowTokens: 50_000,
			ProtectedTailTokens: 60,
			SummaryClient:       historianClient,
			SummaryModel:        "claude-haiku-4-5",
			CompartmentObserver: func(seg Compartment) {
				if seg.Usage != nil {
					seg.Usage.InputTokens = 999_999
				}
				observedMu.Lock()
				observedMinted = append(observedMinted, seg)
				observedMu.Unlock()
			},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-1-goal", 260), nil); err != nil {
		t.Fatalf("RunTurn 1: %v", err)
	}
	if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-2-followup", 260), nil); err != nil {
		t.Fatalf("RunTurn 2: %v", err)
	}

	compRes, err := sess.Compact(ctx)
	if err != nil || !compRes.Performed {
		t.Fatalf("Compact with dedicated historian failed: res=%+v err=%v", compRes, err)
	}

	if gotMainSummaries := len(mainClient.snapshotSummaryRequests()); gotMainSummaries != 0 {
		t.Fatalf("expected 0 summary calls on mainClient, got %d", gotMainSummaries)
	}
	histReqs := historianClient.snapshotSummaryRequests()
	if len(histReqs) != 1 {
		t.Fatalf("expected 1 summary call on historianClient, got %d", len(histReqs))
	}
	if histReqs[0].Model != "claude-haiku-4-5" {
		t.Fatalf("historian request model = %q, want %q", histReqs[0].Model, "claude-haiku-4-5")
	}
	// When SummaryClient or SummaryModel is set and SummaryReasoningEffort is empty, main model's "high" effort must not leak.
	if histReqs[0].ReasoningEffort != "" {
		t.Fatalf("historian request ReasoningEffort = %q, want empty (no leak from main model)", histReqs[0].ReasoningEffort)
	}

	if _, err := sess.RunTurn(ctx, "turn-3-verify-main-model-intact", nil); err != nil {
		t.Fatalf("RunTurn 3: %v", err)
	}
	mainReqs := mainClient.snapshotMainRequests()
	if len(mainReqs) != 3 {
		t.Fatalf("expected 3 main requests, got %d", len(mainReqs))
	}
	if mainReqs[2].Model != "o3-pro" || mainReqs[2].ReasoningEffort != "high" {
		t.Fatalf("main session model/effort corrupted after historian compaction: model=%q effort=%q", mainReqs[2].Model, mainReqs[2].ReasoningEffort)
	}

	observedMu.Lock()
	mintedCount := len(observedMinted)
	observedMu.Unlock()
	if mintedCount != 1 {
		t.Fatalf("CompartmentObserver fired %d times, want 1", mintedCount)
	}
	if sess.contextMgr.m0Compartments[0].Usage == nil || sess.contextMgr.m0Compartments[0].Usage.InputTokens != 45 {
		t.Fatalf("observer mutation leaked into ContextManager compartment Usage: %+v", sess.contextMgr.m0Compartments[0].Usage)
	}

	// Verify SummaryReasoningEffort explicit override + fallback when SummaryClient == nil && SummaryModel == "".
	fallbackClient := &compactionModelClient{
		summaryResponses: []compactionResponder{
			testCompartmentResponse(70, "## Goals\n- Inherit effort", "- Inherit P2", "Inherit P3.", "inherit", model.Usage{}),
			testCompartmentResponse(70, "## Goals\n- Explicit low effort", "- Low P2", "Low P3.", "low", model.Usage{}),
		},
	}
	msgs := []SequencedMessage{
		{Seq: 1, Msg: textMessage(model.RoleUser, padCompactionTokens("u1", 200))},
		{Seq: 2, Msg: textMessage(model.RoleAssistant, padCompactionTokens("a1", 200))},
		{Seq: 3, Msg: textMessage(model.RoleUser, "tail")},
	}
	cmInherit := NewContextManager(
		ContextPolicy{ProtectedTailTokens: 30},
		func() (model.Client, string, string) { return fallbackClient, "gpt-5", "medium" },
		nil,
		nil,
	)
	if _, err := cmInherit.CompactNow(ctx, 1, msgs); err != nil {
		t.Fatalf("cmInherit.CompactNow: %v", err)
	}
	cmExplicitEffort := NewContextManager(
		ContextPolicy{ProtectedTailTokens: 30, SummaryReasoningEffort: "low"},
		func() (model.Client, string, string) { return fallbackClient, "gpt-5", "high" },
		nil,
		nil,
	)
	if _, err := cmExplicitEffort.CompactNow(ctx, 1, msgs); err != nil {
		t.Fatalf("cmExplicitEffort.CompactNow: %v", err)
	}
	fallbackReqs := fallbackClient.snapshotSummaryRequests()
	if len(fallbackReqs) != 2 {
		t.Fatalf("expected 2 fallback summary requests, got %d", len(fallbackReqs))
	}
	if fallbackReqs[0].Model != "gpt-5" || fallbackReqs[0].ReasoningEffort != "medium" {
		t.Fatalf("fallback request[0] = (%q, %q), want (gpt-5, medium)", fallbackReqs[0].Model, fallbackReqs[0].ReasoningEffort)
	}
	if fallbackReqs[1].Model != "gpt-5" || fallbackReqs[1].ReasoningEffort != "low" {
		t.Fatalf("fallback request[1] = (%q, %q), want (gpt-5, low)", fallbackReqs[1].Model, fallbackReqs[1].ReasoningEffort)
	}
}

func TestCompactionCustomTokenEstimatorAndEdgeGuards(t *testing.T) {
	ctx := context.Background()

	// 1. Custom TokenEstimator multiplying token counts triggers auto-compaction earlier than byte heuristic.
	var estimatorCalls int
	inflatedEstimator := func(text string) int64 {
		estimatorCalls++
		return int64(len(text)) * 4 // 16x higher than (len+3)/4
	}
	client := &compactionModelClient{
		summaryResponses: []compactionResponder{
			testCompartmentResponse(80, "## Goals\n- Custom estimator triggered", "- Custom P2", "Custom P3.", "custom", model.Usage{}),
		},
	}
	var observedKinds []PassKind
	cm := NewContextManager(
		ContextPolicy{
			ContextWindowTokens: 1000,
			SoftThresholdRatio:  0.70,
			ForceThresholdRatio: 0.85,
			ProtectedTailTokens: 80,
			TokenEstimator:      inflatedEstimator,
		},
		func() (model.Client, string, string) { return client, "claude-sonnet-4-6", "" },
		nil,
		nil,
	)
	cm.SetOnCompacted(func(res CompactionResult) {
		observedKinds = append(observedKinds, res.Kind)
	})

	// Under default (len+3)/4, 3 messages of 120 bytes = ~112 tokens (well below 700 soft threshold).
	// Under inflatedEstimator (len*4), 3 messages = ~1,040 tokens (>= 850 force threshold -> triggers PassHardFold).
	call := &OutboundCall{
		Turn:   2,
		Model:  "claude-sonnet-4-6",
		System: "sys",
		Messages: []SequencedMessage{
			{Seq: 1, Msg: textMessage(model.RoleUser, strings.Repeat("a", 120))},
			{Seq: 2, Msg: textMessage(model.RoleAssistant, strings.Repeat("b", 120))},
			{Seq: 3, Msg: textMessage(model.RoleUser, "short-tail")},
		},
	}
	if err := cm.BeforeModelCall(ctx, call); err != nil {
		t.Fatalf("BeforeModelCall with custom TokenEstimator: %v", err)
	}
	if estimatorCalls == 0 || len(observedKinds) != 1 || observedKinds[0] != PassHardFold {
		t.Fatalf("expected custom TokenEstimator to trigger PassHardFold; calls=%d kinds=%v", estimatorCalls, observedKinds)
	}

	// 2. Guard against custom TokenEstimator returning <= 0 or MaxInt64 overflow.
	segments := make([]Compartment, 0, 12)
	for id := 1; id <= 12; id++ {
		segments = append(segments, syntheticCompartment(id, 50))
	}
	for _, badReturn := range []int64{0, -1, -999_999, math.MinInt64, math.MaxInt64} {
		badEst := func(string) int64 { return badReturn }
		pressure := SolveBudgetPressureWithEstimator(segments, 450, badEst)
		if math.IsNaN(pressure) || math.IsInf(pressure, 0) || pressure < 1.0 {
			t.Fatalf("bad TokenEstimator(%d) produced invalid pressure=%v", badReturn, pressure)
		}
		estCall := estimateCallTokensWith("system prompt", call.Messages, badEst)
		if estCall <= 0 {
			t.Fatalf("bad TokenEstimator(%d) produced non-positive call tokens=%d", badReturn, estCall)
		}
	}
}

func TestDecaySolverZeroAllocParityOneHundredCompartments(t *testing.T) {
	const count = 100
	compartments := make([]Compartment, 0, count)
	compartments = append(compartments, LegacyCompartmentFromSummary("## Legacy Seed\n- Seeded before C1", 4))
	for id := 1; id < count; id++ {
		imp := 15 + ((id * 37) % 85) // deterministic heterogeneous importance across 15..99
		comp := syntheticCompartment(id, imp)
		comp.StartSeq = id*10 + 1
		comp.EndSeq = id*10 + 8
		compartments = append(compartments, comp)
	}

	// 1. Exact byte-length parity across candidate pressures (including non-contiguous archived runs, NaN, +Inf).
	layouts := make([]compartmentByteLayout, len(compartments))
	for idx, comp := range compartments {
		layouts[idx] = buildCompartmentByteLayout(comp)
	}
	for _, pressure := range []float64{0.0, 0.1, 1.0, 1.75, 3.25, 9.5, 42.0, 500.0, math.Inf(1), math.NaN()} {
		gotBytes, gotArchived := measureBaselineBytesAtPressure(layouts, pressure)
		wantRendered, wantArchived := renderBaselineAtPressure(compartments, pressure)
		if gotBytes != len(wantRendered) || gotArchived != wantArchived {
			t.Fatalf("byte layout mismatch at pressure=%v: got (bytes=%d, archived=%d), want (bytes=%d, archived=%d)",
				pressure, gotBytes, gotArchived, len(wantRendered), wantArchived)
		}
	}

	// 2. Exact solver parity against reference string-rendering solver across diverse budgets.
	for _, budget := range []int64{-10, 0, 50, 400, 900, 1800, 3600, 8000, 200_000} {
		gotPressure := SolveBudgetPressure(compartments, budget)
		wantPressure := referenceStringSolveBudgetPressure(compartments, budget)
		if gotPressure != wantPressure {
			t.Fatalf("SolveBudgetPressure(budget=%d) = %.12f, want exact %.12f", budget, gotPressure, wantPressure)
		}
		rendered, archived, renderPressure := RenderDecayedBaseline(compartments, budget)
		if renderPressure != gotPressure {
			t.Fatalf("RenderDecayedBaseline pressure = %v, want %v", renderPressure, gotPressure)
		}
		if budget >= 900 && estimateBaselineTokens(rendered) > budget {
			t.Fatalf("RenderDecayedBaseline(budget=%d) tokens=%d exceeded budget (archived=%d)", budget, estimateBaselineTokens(rendered), archived)
		}
	}

	// 3. Zero heap allocations across 100 compartments and 32 binary-search steps.
	allocs := testing.AllocsPerRun(50, func() {
		p := SolveBudgetPressure(compartments, 1800)
		if p <= 1.0 {
			t.Fatalf("expected pressure > 1.0, got %v", p)
		}
	})
	if allocs != 0 {
		t.Fatalf("SolveBudgetPressure(100 compartments) allocated %.2f objects/op, want 0", allocs)
	}
}

func referenceStringSolveBudgetPressure(compartments []Compartment, historyBudgetTokens int64) float64 {
	if len(compartments) <= 1 || historyBudgetTokens <= 0 {
		return 1.0
	}
	if bodyAtOne, _ := renderBaselineAtPressure(compartments, 1.0); estimateBaselineTokens(bodyAtOne) <= historyBudgetTokens {
		return 1.0
	}
	olderCount := len(compartments) - 1
	upper := 2.0
	upperBody, upperArchived := renderBaselineAtPressure(compartments, upper)
	upperTokens := estimateBaselineTokens(upperBody)
	for upper < maxBudgetSolverPressure && upperTokens > historyBudgetTokens && upperArchived < olderCount {
		upper = min(upper*2.0, maxBudgetSolverPressure)
		upperBody, upperArchived = renderBaselineAtPressure(compartments, upper)
		upperTokens = estimateBaselineTokens(upperBody)
	}
	low, high := 1.0, upper
	for range budgetSolverIterations {
		mid := low + (high-low)/2.0
		midBody, midArchived := renderBaselineAtPressure(compartments, mid)
		midTokens := estimateBaselineTokens(midBody)
		fits := midTokens <= historyBudgetTokens
		if upperTokens > historyBudgetTokens {
			fits = midArchived == upperArchived && midTokens <= upperTokens
		}
		if fits {
			high = mid
		} else {
			low = mid
		}
	}
	return high
}

func TestSearchLinearSnippetWindowTenThousandLinesAndEdgeCases(t *testing.T) {
	// 1. Differential property test: O(L) findBestCoreLineSpan vs brute-force O(L^2) oracle across 200 random cases.
	rng := rand.New(rand.NewPCG(42, 7))
	for trial := range 200 {
		lineCount := 1 + rng.IntN(45)
		maxBytes := 20 + rng.IntN(160)
		lines := make([]string, lineCount)
		scores := make([]float64, lineCount)
		for idx := range lineCount {
			lineLen := rng.IntN(maxBytes + 40) // includes empty lines (0) and > maxBytes lines
			lines[idx] = strings.Repeat("x", lineLen)
			if rng.IntN(4) == 0 {
				scores[idx] = float64(1+rng.IntN(6)) * 0.5
			}
		}
		gotStart, gotEnd := findBestCoreLineSpan(lines, scores, maxBytes)
		wantStart, wantEnd := bruteForceBestCoreLineSpan(lines, scores, maxBytes)
		if gotStart != wantStart || gotEnd != wantEnd {
			t.Fatalf("trial %d (maxBytes=%d): findBestCoreLineSpan=(%d,%d), bruteForce=(%d,%d)\nscores=%v",
				trial, maxBytes, gotStart, gotEnd, wantStart, wantEnd, scores)
		}
	}

	// 2. 10,000-line step output snippet extraction must finish in < 25ms (even under -race).
	const totalLines = 10_000
	stepLines := make([]string, totalLines)
	for idx := range totalLines {
		stepLines[idx] = fmt.Sprintf("step %05d: routine ok", idx+1)
	}
	stepLines[7499] = "step 07500: FATAL_DEADLOCK_SENTINEL_9981 mutex contention detected"
	stepLines[7500] = "step 07501: FATAL_DEADLOCK_SENTINEL_9981 holder goroutine=412"
	largeBody := strings.Join(stepLines, "\n")

	queryTerms := []string{"fatal_deadlock_sentinel_9981", "fatal", "deadlock", "sentinel", "9981"}
	idf := map[string]float64{
		"fatal_deadlock_sentinel_9981": 4.5,
		"fatal":                        2.1,
		"deadlock":                     2.8,
		"sentinel":                     2.4,
		"9981":                         3.0,
	}

	_, _, _ = extractBestWindowSnippet(largeBody, queryTerms, idf, "fatal_deadlock_sentinel_9981", maxHistorySnippetBytes)
	start := time.Now()
	snippet, startLine, endLine := extractBestWindowSnippet(largeBody, queryTerms, idf, "fatal_deadlock_sentinel_9981", maxHistorySnippetBytes)
	elapsed := time.Since(start)
	if elapsed >= 25*time.Millisecond {
		t.Fatalf("10,000-line extractBestWindowSnippet took %v, want < 25ms", elapsed)
	}
	if startLine != 7498 || endLine != 7503 {
		t.Fatalf("10,000-line snippet line range = L%d-L%d, want L7498-L7503", startLine, endLine)
	}
	if !strings.Contains(snippet, "step 07500: FATAL_DEADLOCK_SENTINEL_9981") || !strings.Contains(snippet, "step 07501: FATAL_DEADLOCK_SENTINEL_9981") {
		t.Fatalf("unexpected 10,000-line snippet:\n%s", snippet)
	}

	// 3. CRLF, empty files, and invalid UTF-8 surrogate sequences (\xed\xa0\x80) sanitize cleanly.
	traceDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(traceDir, "steps"), 0o755); err != nil {
		t.Fatalf("mkdir steps: %v", err)
	}
	emptyRel := "steps/001_empty.out.txt"
	crlfRel := "steps/002_crlf.out.txt"
	if err := os.WriteFile(filepath.Join(traceDir, filepath.FromSlash(emptyRel)), nil, 0o600); err != nil {
		t.Fatalf("write empty step: %v", err)
	}
	crlfContent := "line1 header\r\nline2 CRLF_TARGET_BEACON 中文🚀\r\nline3 footer\r\n"
	if err := os.WriteFile(filepath.Join(traceDir, filepath.FromSlash(crlfRel)), []byte(crlfContent), 0o600); err != nil {
		t.Fatalf("write crlf step: %v", err)
	}

	crlfHits, err := SearchSessionHistory(HistorySearchInput{
		Query:           "CRLF_TARGET_BEACON",
		TraceDir:        traceDir,
		HiddenStepFiles: map[string]bool{emptyRel: true, crlfRel: true},
	})
	if err != nil || len(crlfHits) != 1 {
		t.Fatalf("CRLF/empty step search hits=%+v err=%v, want 1 hit", crlfHits, err)
	}
	if strings.Contains(crlfHits[0].Snippet, "\r") || !utf8.ValidString(crlfHits[0].Snippet) {
		t.Fatalf("CRLF snippet retained \\r or invalid UTF-8: %q", crlfHits[0].Snippet)
	}

	surrogateLine := strings.Repeat("甲乙丙🚀", 120) + "\xed\xa0\x80SURROGATE_SAFE_ANCHOR\xed\xbf\xbf" + strings.Repeat("丁戊己🔥", 120)
	clippedSurrogate := clipLongLineUTF8(surrogateLine, []string{"surrogate_safe_anchor"}, "surrogate_safe_anchor", 120)
	if !utf8.ValidString(clippedSurrogate) || len(clippedSurrogate) > 120 || !strings.Contains(clippedSurrogate, "SURROGATE_SAFE_ANCHOR") {
		t.Fatalf("surrogate clipping failed: valid=%v len=%d snippet=%q", utf8.ValidString(clippedSurrogate), len(clippedSurrogate), clippedSurrogate)
	}
}

func bruteForceBestCoreLineSpan(lines []string, lineScores []float64, maxBytes int) (int, int) {
	bestStart, bestEnd, bestScore := 0, 0, -1.0
	for start := range lines {
		spanBytes, spanScore := 0, 0.0
		for end := start; end < len(lines); end++ {
			if end > start {
				spanBytes += 1 + len(lines[end])
				if len(lines[start]) > maxBytes || spanBytes > maxBytes {
					break
				}
			} else {
				spanBytes = len(lines[end])
			}
			spanScore += max(0.0, lineScores[end])
			if spanScore > bestScore+1e-9 || (math.Abs(spanScore-bestScore) <= 1e-9 && end-start < bestEnd-bestStart) {
				bestScore, bestStart, bestEnd = spanScore, start, end
			}
		}
	}
	return bestStart, bestEnd
}

func TestSearchTraceCacheHitInvalidationAndConcurrentAppend(t *testing.T) {
	traceRoot := t.TempDir()
	sessionOne := "sess-cache-one"
	tw, err := NewTraceWriter(traceRoot, sessionOne, SessionMeta{
		SessionID: sessionOne,
		Provider:  "anthropic",
		Model:     "claude-sonnet-4-6",
		WorkDir:   traceRoot,
	})
	if err != nil {
		t.Fatalf("NewTraceWriter: %v", err)
	}
	wordForTurn := func(turn int) string {
		// Unique pure-lowercase alphabetic token per turn (no camelCase/digit splits) so each query matches 1 message.
		a := rune('a' + (turn / 26))
		b := rune('a' + (turn % 26))
		return fmt.Sprintf("turnkey%c%c", a, b)
	}
	for turn := 1; turn <= 20; turn++ {
		tok := wordForTurn(turn)
		if err := tw.RecordUserMessage(turn, tok+"prompt", ""); err != nil {
			t.Fatalf("RecordUserMessage %d: %v", turn, err)
		}
		if err := tw.RecordAssistantMessage(turn, textMessage(model.RoleAssistant, tok+"reply")); err != nil {
			t.Fatalf("RecordAssistantMessage %d: %v", turn, err)
		}
		if err := tw.RecordTurnSummary(turn, 0, model.Usage{InputTokens: 20, OutputTokens: 10}, "end_turn", "completed", ""); err != nil {
			t.Fatalf("RecordTurnSummary %d: %v", turn, err)
		}
	}
	if err := tw.RecordCompaction(CompactionRecord{Turn: 20, Summary: "folded 1..20", FirstKeptSeq: 100}); err != nil {
		t.Fatalf("RecordCompaction: %v", err)
	}
	traceFileOne := tw.FilePath()

	cm := NewContextManager(ContextPolicy{HistoryBudgetTokens: 600}, nil, nil, nil)
	cm.HydrateFromTrace("", &CompactionRecord{Seq: 61, FirstKeptSeq: 62, Summary: "folded 1..20"}, nil, nil)

	// 1. Cold miss scans trace.jsonl once.
	firstQuery := wordForTurn(5) + "reply"
	firstInput := cm.BuildHistorySearchInput(firstQuery, 5, traceFileOne, filepath.Dir(traceFileOne), nil, nil)
	firstHits, err := SearchSessionHistory(firstInput)
	if err != nil || len(firstHits) != 1 || firstHits[0].Snippet != firstQuery {
		t.Fatalf("initial cached SearchSessionHistory hits=%+v err=%v", firstHits, err)
	}
	hitsCount, scansCount := cm.TraceCache().Stats()
	if hitsCount != 0 || scansCount != 1 {
		t.Fatalf("after cold search: stats=(hits=%d, scans=%d), want (0, 1)", hitsCount, scansCount)
	}

	// 2. Concurrent searches over unchanged trace.jsonl hit cache with zero extra scans.
	var wg sync.WaitGroup
	const workers = 16
	const queriesPerWorker = 8
	for w := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for iter := range queriesPerWorker {
				targetTurn := ((workerID + iter) % 20) + 1
				query := wordForTurn(targetTurn) + "prompt"
				inp := cm.BuildHistorySearchInput(query, 5, traceFileOne, filepath.Dir(traceFileOne), nil, nil)
				hits, searchErr := SearchSessionHistory(inp)
				if searchErr != nil || len(hits) != 1 || hits[0].Snippet != query {
					t.Errorf("concurrent cache hit failed for %q: hits=%+v err=%v", query, hits, searchErr)
					return
				}
			}
		}(w)
	}
	wg.Wait()

	hitsCount, scansCount = cm.TraceCache().Stats()
	if scansCount != 1 || hitsCount != workers*queriesPerWorker {
		t.Fatalf("after unchanged concurrent searches: stats=(hits=%d, scans=%d), want (%d, 1)",
			hitsCount, scansCount, workers*queriesPerWorker)
	}

	// 3. Concurrent appends to trace.jsonl immediately invalidate/refresh cache under -race without errors.
	stopReaders := make(chan struct{})
	var readerWG sync.WaitGroup
	for r := range 10 {
		readerWG.Add(1)
		go func(readerID int) {
			defer readerWG.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
					q := wordForTurn((readerID%20)+1) + "reply"
					_, searchErr := SearchSessionHistory(HistorySearchInput{
						Query:             q,
						Limit:             5,
						CoveredThroughSeq: 500,
						TraceFile:         traceFileOne,
						TraceCache:        cm.TraceCache(),
					})
					if searchErr != nil {
						t.Errorf("concurrent reader during append failed: %v", searchErr)
						return
					}
				}
			}
		}(r)
	}

	for extraTurn := 21; extraTurn <= 30; extraTurn++ {
		tok := wordForTurn(extraTurn)
		if err := tw.RecordUserMessage(extraTurn, tok+"prompt", ""); err != nil {
			t.Fatalf("append RecordUserMessage %d: %v", extraTurn, err)
		}
		if err := tw.RecordAssistantMessage(extraTurn, textMessage(model.RoleAssistant, tok+"reply")); err != nil {
			t.Fatalf("append RecordAssistantMessage %d: %v", extraTurn, err)
		}
	}
	close(stopReaders)
	readerWG.Wait()
	if err := tw.Close(); err != nil {
		t.Fatalf("Close TraceWriter 1: %v", err)
	}

	// Immediately query the last appended turn -> must be recalled on the very first call after growth!
	lastAppendedQuery := wordForTurn(30) + "reply"
	appendedHits, err := SearchSessionHistory(HistorySearchInput{
		Query:             lastAppendedQuery,
		Limit:             5,
		CoveredThroughSeq: 500,
		TraceFile:         traceFileOne,
		TraceCache:        cm.TraceCache(),
	})
	if err != nil || len(appendedHits) != 1 || appendedHits[0].Snippet != lastAppendedQuery {
		t.Fatalf("expected immediate cache invalidation & recall for appended turn 30, got hits=%+v err=%v", appendedHits, err)
	}
	_, scansAfterAppend := cm.TraceCache().Stats()
	if scansAfterAppend < 2 {
		t.Fatalf("expected scans >= 2 after trace.jsonl growth, got %d", scansAfterAppend)
	}

	// 4. Switching TraceFile path invalidates cache cleanly without cross-file bleed.
	sessionTwo := "sess-cache-two"
	tw2, err := NewTraceWriter(traceRoot, sessionTwo, SessionMeta{
		SessionID: sessionTwo,
		Provider:  "anthropic",
		Model:     "claude-sonnet-4-6",
		WorkDir:   traceRoot,
	})
	if err != nil {
		t.Fatalf("NewTraceWriter 2: %v", err)
	}
	_ = tw2.RecordUserMessage(1, "secondsessionexclusivemarker", "")
	_ = tw2.RecordAssistantMessage(1, textMessage(model.RoleAssistant, "secondsessionack"))
	traceFileTwo := tw2.FilePath()
	_ = tw2.Close()

	secondHits, err := SearchSessionHistory(HistorySearchInput{
		Query:             "secondsessionexclusivemarker",
		CoveredThroughSeq: 10,
		TraceFile:         traceFileTwo,
		TraceCache:        cm.TraceCache(),
	})
	if err != nil || len(secondHits) != 1 {
		t.Fatalf("expected path-change cache refresh to recall second session, got hits=%+v err=%v", secondHits, err)
	}
	crossBleedHits, err := SearchSessionHistory(HistorySearchInput{
		Query:             firstQuery,
		CoveredThroughSeq: 10,
		TraceFile:         traceFileTwo,
		TraceCache:        cm.TraceCache(),
	})
	if err != nil || len(crossBleedHits) != 0 {
		t.Fatalf("unexpected stale cross-file bleed on second session: hits=%+v err=%v", crossBleedHits, err)
	}
}

func BenchmarkSolveBudgetPressure100Compartments(b *testing.B) {
	compartments := make([]Compartment, 100)
	for idx := range compartments {
		compartments[idx] = syntheticCompartment(idx+1, 20+(idx*31)%80)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_ = SolveBudgetPressure(compartments, 1800)
	}
}

func BenchmarkExtractBestWindowSnippet10kLines(b *testing.B) {
	lines := make([]string, 10_000)
	for idx := range lines {
		lines[idx] = fmt.Sprintf("step %05d: routine check passed", idx+1)
	}
	lines[6400] = "step 06401: BENCHMARK_TARGET_DEADLOCK_KEY mutex contention"
	body := strings.Join(lines, "\n")
	terms := []string{"benchmark_target_deadlock_key", "benchmark", "target", "deadlock", "key"}
	idf := map[string]float64{"benchmark_target_deadlock_key": 4.0, "benchmark": 2.0, "target": 2.0, "deadlock": 3.0, "key": 1.5}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_, _, _ = extractBestWindowSnippet(body, terms, idf, "benchmark_target_deadlock_key", maxHistorySnippetBytes)
	}
}
