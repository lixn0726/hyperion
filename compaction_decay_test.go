package hyperion

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"hyperion/model"
)

func buildSyntheticCompartment(id, startSeq, endSeq, importance int, tag string) Compartment {
	p1 := strings.Join([]string{
		fmt.Sprintf("## Goals (%s)", tag),
		fmt.Sprintf("- Implement deterministic multi-resolution decay for segment %s covering seq %d..%d.", tag, startSeq, endSeq),
		"## Key Decisions",
		fmt.Sprintf("- Retain immutable P1..P4 tiers in %s and project m[0] within HistoryBudgetTokens.", tag),
		"## Files Modified",
		fmt.Sprintf("- compaction.go, decay.go, context_projection.go (marker=%s_P1_BODY)", tag),
		"## Verification Status",
		fmt.Sprintf("- go test -race passed for %s with exit_code=0 (steps/%03d_verify.out.txt).", tag, id),
		"## Open Next Steps",
		fmt.Sprintf("- Audit downstream search_history recall for %s.", tag),
	}, "\n")
	p2 := strings.Join([]string{
		fmt.Sprintf("- %s_P2_BODY: preserved immutable tiers in compaction.go and decay.go (seq %d..%d).", tag, startSeq, endSeq),
		fmt.Sprintf("- Verified race-clean projection for %s (steps/%03d_verify.out.txt).", tag, id),
	}, "\n")
	p3 := fmt.Sprintf("%s_P3_BODY: finalized multi-resolution projection for seq %d..%d in decay.go.", tag, startSeq, endSeq)
	p4 := fmt.Sprintf("%s_P4_BODY: decay.go seq %d..%d", tag, startSeq, endSeq)
	return Compartment{
		ID:         id,
		Turn:       id,
		StartSeq:   startSeq,
		EndSeq:     endSeq,
		Importance: importance,
		P1:         p1,
		P2:         p2,
		P3:         p3,
		P4:         p4,
	}
}

func extractCheckpointInnerBody(t *testing.T, m0WireText string) string {
	t.Helper()
	const openTag = "<context_checkpoint>\n"
	const closeTag = "\n</context_checkpoint>"
	openIdx := strings.Index(m0WireText, openTag)
	closeIdx := strings.LastIndex(m0WireText, closeTag)
	if openIdx < 0 || closeIdx <= openIdx {
		t.Fatalf("missing <context_checkpoint> wrapper in m[0]:\n%s", m0WireText)
	}
	return m0WireText[openIdx+len(openTag) : closeIdx]
}

// Boundary Invariant 1 — 30-Compartment Bounded Budget Cap (HistoryBudgetTokens = 600).
func TestDecayThirtyCompartmentBoundedBudgetCap(t *testing.T) {
	ctx := context.Background()
	const (
		totalSegments = 30
		budgetTokens  = int64(600)
	)

	segments := make([]Compartment, 0, totalSegments)
	for id := 1; id <= totalSegments; id++ {
		startSeq := (id-1)*2 + 1
		endSeq := startSeq + 1
		segments = append(segments, buildSyntheticCompartment(id, startSeq, endSeq, 50, fmt.Sprintf("SEG_%02d", id)))
	}

	// Verify age==0 P1 guard holds even under +Inf pressure and minimum importance.
	if got := SelectCompartmentTier(0, 1, math.Inf(1)); got != TierP1 {
		t.Fatalf("SelectCompartmentTier(age=0, imp=1, +Inf) = %v, want TierP1", got)
	}

	tiers, pressure := ComputeCompartmentTiers(segments, budgetTokens)
	if pressure <= 1.0 {
		t.Fatalf("expected budget solver pressure > 1.0 for 30 compartments under 600-token cap, got %v", pressure)
	}
	if tiers[totalSegments] != TierP1 {
		t.Fatalf("newest compartment C%d tier = %v, want TierP1", totalSegments, tiers[totalSegments])
	}

	var sawP2, sawP3, sawP4 bool
	archivedPrefixCount := 0
	for id := totalSegments - 1; id >= 1; id-- {
		currTier := tiers[id]
		youngerTier := tiers[id+1]
		if currTier < youngerTier {
			t.Fatalf("non-monotonic tier progression for uniform importance: C%d=%v < C%d=%v", id, currTier, id+1, youngerTier)
		}
		switch currTier {
		case TierP2:
			sawP2 = true
		case TierP3:
			sawP3 = true
		case TierP4:
			sawP4 = true
		case TierP5:
			archivedPrefixCount++
		}
	}
	if !sawP2 || !sawP3 || !sawP4 {
		t.Fatalf("expected intermediate compartments to step through P2, P3, and P4; sawP2=%v sawP3=%v sawP4=%v tiers=%v", sawP2, sawP3, sawP4, tiers)
	}
	if archivedPrefixCount < 5 {
		t.Fatalf("expected oldest compartments to archive at TierP5, got archivedPrefixCount=%d", archivedPrefixCount)
	}

	// Verify end-to-end projection through ContextManager.HydrateFromTrace + BeforeModelCall.
	cm := NewContextManager(
		ContextPolicy{
			DisableAutoCompact:  true,
			ContextWindowTokens: 20_000,
			HistoryBudgetTokens: budgetTokens,
		},
		nil,
		nil,
		nil,
	)
	latestCompaction := &CompactionRecord{
		Seq:                   totalSegments*2 + 1,
		Turn:                  totalSegments,
		Summary:               "placeholder",
		FirstKeptSeq:          totalSegments*2 + 2,
		BaselineCompartmentID: totalSegments,
	}
	cm.HydrateFromTrace("<session_env>\nworkdir: /workspace\n</session_env>", latestCompaction, segments, nil)

	outbound := &OutboundCall{
		Turn:   totalSegments + 1,
		Model:  "claude-sonnet-4-6",
		System: "system",
		Messages: []SequencedMessage{
			{
				Seq: totalSegments*2 + 2,
				Msg: model.Message{
					Role:   model.RoleUser,
					Blocks: []model.Block{{Kind: model.BlockText, Text: "continue after 30 compactions"}},
				},
			},
		},
	}
	if err := cm.BeforeModelCall(ctx, outbound); err != nil {
		t.Fatalf("BeforeModelCall: %v", err)
	}
	if len(outbound.Messages) != 2 {
		t.Fatalf("expected [m0, live_user] in projected messages, got %d", len(outbound.Messages))
	}

	if len(outbound.Messages[0].Msg.Blocks) != 2 || !outbound.Messages[0].Msg.Blocks[0].CacheBreakpoint || !outbound.Messages[0].Msg.Blocks[1].CacheBreakpoint {
		t.Fatalf("expected 2 CacheBreakpoint blocks in m[0], got %+v", outbound.Messages[0].Msg.Blocks)
	}
	if outbound.Messages[0].Msg.Blocks[0].Text != "<session_env>\nworkdir: /workspace\n</session_env>" {
		t.Fatalf("unexpected m[0].Blocks[0]: %q", outbound.Messages[0].Msg.Blocks[0].Text)
	}
	checkpointBody := extractCheckpointInnerBody(t, outbound.Messages[0].Msg.Blocks[1].Text)
	estimatedTokens := estimateBaselineTokens(checkpointBody)
	if estimatedTokens > budgetTokens {
		t.Fatalf("rendered <context_checkpoint> body exceeded HistoryBudgetTokens: got %d > %d\nbody:\n%s", estimatedTokens, budgetTokens, checkpointBody)
	}

	wantArchiveHeader := fmt.Sprintf("[%d older history segment(s) archived (C1..C%d) — call search_history to recall full details]", archivedPrefixCount, archivedPrefixCount)
	if !strings.HasPrefix(checkpointBody, wantArchiveHeader+"\n\n") {
		t.Fatalf("expected collapsed archive header %q at top of checkpoint, got:\n%s", wantArchiveHeader, checkpointBody)
	}
	if strings.Count(checkpointBody, "older history segment(s) archived") != 1 {
		t.Fatalf("expected exactly one collapsed archive notice line, got:\n%s", checkpointBody)
	}
	for id := 1; id <= archivedPrefixCount; id++ {
		if strings.Contains(checkpointBody, fmt.Sprintf("### [C%d ·", id)) {
			t.Fatalf("archived compartment C%d leaked individual section into m[0]:\n%s", id, checkpointBody)
		}
	}
	if !strings.Contains(checkpointBody, fmt.Sprintf("### [C%d · seq %d..%d · P1]", totalSegments, (totalSegments-1)*2+1, totalSegments*2)) ||
		!strings.Contains(checkpointBody, "SEG_30_P1_BODY") {
		t.Fatalf("newest compartment C30 missing full P1 fidelity in m[0]:\n%s", checkpointBody)
	}
}

// Boundary Invariant 2 — Importance Half-Life Inversion (older importance=95 outlives younger importance=15).
func TestDecayImportanceHalfLifeInversion(t *testing.T) {
	ctx := context.Background()
	const (
		totalSegments = 15
		budgetTokens  = int64(540)
	)

	segments := make([]Compartment, 0, totalSegments)
	for id := 1; id <= totalSegments; id++ {
		importance := 50
		tag := fmt.Sprintf("MID_%02d", id)
		switch id {
		case 2:
			importance = 95
			tag = "CORE_INVARIANT_C2"
		case 10:
			importance = 15
			tag = "ROUTINE_STATUS_C10"
		}
		startSeq := (id-1)*2 + 1
		segments = append(segments, buildSyntheticCompartment(id, startSeq, startSeq+1, importance, tag))
	}

	tiers, pressure := ComputeCompartmentTiers(segments, budgetTokens)
	if tiers[2] != TierP2 && tiers[2] != TierP3 {
		t.Fatalf("expected older C2 (importance=95) to remain at TierP2 or TierP3 under pressure=%.3f, got tier=%v", pressure, tiers[2])
	}
	if tiers[10] != TierP5 {
		t.Fatalf("expected much younger C10 (importance=15) to decay to TierP5 (archived) under pressure=%.3f, got tier=%v", pressure, tiers[10])
	}

	cm := NewContextManager(
		ContextPolicy{
			DisableAutoCompact:  true,
			ContextWindowTokens: 20_000,
			HistoryBudgetTokens: budgetTokens,
		},
		nil,
		nil,
		nil,
	)
	cm.HydrateFromTrace("", &CompactionRecord{
		Seq:                   31,
		Turn:                  15,
		Summary:               "placeholder",
		FirstKeptSeq:          32,
		BaselineCompartmentID: totalSegments,
	}, segments, nil)

	outbound := &OutboundCall{
		Turn:   16,
		Model:  "claude-sonnet-4-6",
		System: "system",
		Messages: []SequencedMessage{
			{
				Seq: 32,
				Msg: model.Message{
					Role:   model.RoleUser,
					Blocks: []model.Block{{Kind: model.BlockText, Text: "inspect architectural invariant"}},
				},
			},
		},
	}
	if err := cm.BeforeModelCall(ctx, outbound); err != nil {
		t.Fatalf("BeforeModelCall: %v", err)
	}

	if len(outbound.Messages[0].Msg.Blocks) != 1 || !outbound.Messages[0].Msg.Blocks[0].CacheBreakpoint {
		t.Fatalf("expected 1 CacheBreakpoint block in env-less m[0], got %+v", outbound.Messages[0].Msg.Blocks)
	}
	checkpointBody := extractCheckpointInnerBody(t, outbound.Messages[0].Msg.Blocks[0].Text)
	if estimateBaselineTokens(checkpointBody) > budgetTokens {
		t.Fatalf("rendered checkpoint exceeded budget %d: got %d", budgetTokens, estimateBaselineTokens(checkpointBody))
	}
	wantC2Header := fmt.Sprintf("### [C2 · seq 3..4 · P%d]", tiers[2])
	if !strings.Contains(checkpointBody, wantC2Header) || !strings.Contains(checkpointBody, "CORE_INVARIANT_C2") {
		t.Fatalf("expected older high-importance C2 (%s) to stay visible in m[0], got:\n%s", wantC2Header, checkpointBody)
	}
	if strings.Contains(checkpointBody, "### [C10 ·") || strings.Contains(checkpointBody, "ROUTINE_STATUS_C10") {
		t.Fatalf("expected younger low-importance C10 to be archived out of m[0], got:\n%s", checkpointBody)
	}
	firstLine, _, _ := strings.Cut(checkpointBody, "\n")
	if !strings.Contains(firstLine, "C10") || !strings.Contains(firstLine, "older history segment(s) archived") {
		t.Fatalf("expected archived header to list C10, got %q", firstLine)
	}
}

// Boundary Invariant 3 — Prior Reference Score-Anchoring Guard across 5 sequential compactions (C1..C5).
func TestCompartmentPriorReferenceScoreAnchoringGuard(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()

	// Distinct importance values chosen outside seq range (1..25) and compartment IDs (1..5)
	// so substring/token checks catch any accidental score leakage unambiguously.
	importances := []int{91, 82, 73, 64, 47}
	summaryResponders := make([]compactionResponder, 0, len(importances))
	mainResponders := make([]compactionResponder, 0, len(importances)*2)

	for idx, imp := range importances {
		compNum := idx + 1
		summaryResponders = append(summaryResponders, testCompartmentResponse(
			imp,
			fmt.Sprintf("## Goals\n- P1_ONLY_MARKER_C%d detailed goal", compNum),
			fmt.Sprintf("- P2_REF_MARKER_C%d concise bullet summary", compNum),
			fmt.Sprintf("P3_ONLY_MARKER_C%d single sentence.", compNum),
			fmt.Sprintf("P4_ONLY_MARKER_C%d anchor", compNum),
			model.Usage{InputTokens: 40, OutputTokens: 20},
		))
		mainResponders = append(mainResponders,
			testTextResponse(padCompactionTokens(fmt.Sprintf("assistant-reply-batch-%d-a", compNum), 180), model.Usage{}),
			testTextResponse(padCompactionTokens(fmt.Sprintf("assistant-reply-batch-%d-b", compNum), 180), model.Usage{}),
		)
	}

	client := &compactionModelClient{
		provider:         "anthropic",
		mainResponses:    mainResponders,
		summaryResponses: summaryResponders,
	}

	sess, err := NewSession(client, &fakeSandbox{spec: testTraceSandboxSpec()}, Config{
		Model:   "claude-sonnet-4-6",
		WorkDir: workDir,
		Context: ContextPolicy{
			DisableAutoCompact:  true,
			ContextWindowTokens: 50_000,
			ProtectedTailTokens: 40,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	for round := 1; round <= len(importances); round++ {
		if _, err := sess.RunTurn(ctx, padCompactionTokens(fmt.Sprintf("user-batch-%d-a", round), 160), nil); err != nil {
			t.Fatalf("RunTurn %d-a: %v", round, err)
		}
		if _, err := sess.RunTurn(ctx, padCompactionTokens(fmt.Sprintf("user-batch-%d-b", round), 160), nil); err != nil {
			t.Fatalf("RunTurn %d-b: %v", round, err)
		}
		compRes, err := sess.Compact(ctx)
		if err != nil || !compRes.Performed || compRes.CompartmentID != round {
			t.Fatalf("Compact %d: res=%+v err=%v", round, compRes, err)
		}
	}

	summaryReqs := client.snapshotSummaryRequests()
	if len(summaryReqs) != 5 {
		t.Fatalf("expected 5 summarizer requests, got %d", len(summaryReqs))
	}

	if strings.Contains(extractText(summaryReqs[0].Messages[0]), "<prior_segments_readonly_reference>") {
		t.Fatalf("first compaction C1 must not contain <prior_segments_readonly_reference>:\n%s", extractText(summaryReqs[0].Messages[0]))
	}

	headerPattern := regexp.MustCompile(`\[C(\d+) seq \d+\.\.\d+\]`)
	for reqIdx := 1; reqIdx < len(summaryReqs); reqIdx++ {
		prompt := extractText(summaryReqs[reqIdx].Messages[0])
		openIdx := strings.Index(prompt, "<prior_segments_readonly_reference>\n")
		closeIdx := strings.Index(prompt, "\n</prior_segments_readonly_reference>")
		if openIdx < 0 || closeIdx <= openIdx {
			t.Fatalf("summarizer request %d missing <prior_segments_readonly_reference>:\n%s", reqIdx, prompt)
		}
		refSection := prompt[openIdx+len("<prior_segments_readonly_reference>\n") : closeIdx]

		matches := headerPattern.FindAllStringSubmatch(refSection, -1)
		wantStartID := max(1, reqIdx-maxPriorSegmentsRef+1)
		wantCount := reqIdx - wantStartID + 1
		if len(matches) != wantCount || len(matches) > 3 {
			t.Fatalf("summarizer request %d prior ref count = %d, want %d (<=3):\n%s", reqIdx, len(matches), wantCount, refSection)
		}

		for priorID := 1; priorID <= reqIdx; priorID++ {
			p2Marker := fmt.Sprintf("P2_REF_MARKER_C%d", priorID)
			inWindow := priorID >= wantStartID
			if strings.Contains(refSection, p2Marker) != inWindow {
				t.Fatalf("summarizer request %d priorID=%d inWindow=%v mismatch for %s:\n%s", reqIdx, priorID, inWindow, p2Marker, refSection)
			}
			for _, forbiddenTierMarker := range []string{
				fmt.Sprintf("P1_ONLY_MARKER_C%d", priorID),
				fmt.Sprintf("P3_ONLY_MARKER_C%d", priorID),
				fmt.Sprintf("P4_ONLY_MARKER_C%d", priorID),
			} {
				if strings.Contains(refSection, forbiddenTierMarker) {
					t.Fatalf("summarizer request %d leaked non-P2 tier %s into prior ref:\n%s", reqIdx, forbiddenTierMarker, refSection)
				}
			}
		}

		lowerRef := strings.ToLower(refSection)
		if strings.Contains(lowerRef, "importance") {
			t.Fatalf("summarizer request %d leaked word 'importance' in prior ref:\n%s", reqIdx, refSection)
		}
		for _, score := range importances {
			scoreToken := fmt.Sprintf("%d", score)
			if strings.Contains(refSection, scoreToken) {
				t.Fatalf("summarizer request %d leaked importance score %s in prior ref:\n%s", reqIdx, scoreToken, refSection)
			}
		}
	}
}

// Boundary Invariant 4 — Fenced JSON + Clamping vs Malformed JSON & Strict Persistence Rollback.
func TestCompartmentParsingClampingFailOpenAndStrictPersistenceRollback(t *testing.T) {
	t.Run("fenced JSON unwraps prose braces and clamps out-of-range importance to 1..100", func(t *testing.T) {
		fencedHigh := "Model note: schema {importance, p1..p4} below:\n```json\n{\n  \"importance\": 999,\n  \"p1\": \"## Goals\\n- High clamped\",\n  \"p2\": \"- High clamped P2\",\n  \"p3\": \"High clamped P3.\",\n  \"p4\": \"high clamped\"\n}\n```"
		segHigh, err := ParseCompartmentModelOutput(fencedHigh, 1, 2, 1, 4, model.Usage{InputTokens: 25, OutputTokens: 12})
		if err != nil {
			t.Fatalf("ParseCompartmentModelOutput(fencedHigh): %v", err)
		}
		if segHigh.Importance != 100 {
			t.Fatalf("expected importance=999 to clamp to 100, got %d", segHigh.Importance)
		}

		fencedLow := "```json\n{\"importance\": -5, \"p1\": \"## Goals\\n- Low clamped\", \"p2\": \"- Low clamped P2\", \"p3\": \"Low clamped P3.\", \"p4\": \"low clamped\"}\n```"
		segLow, err := ParseCompartmentModelOutput(fencedLow, 2, 3, 5, 8, model.Usage{})
		if err != nil {
			t.Fatalf("ParseCompartmentModelOutput(fencedLow): %v", err)
		}
		if segLow.Importance != 1 {
			t.Fatalf("expected importance=-5 to clamp to 1, got %d", segLow.Importance)
		}

		// End-to-end verification through Session.Compact.
		ctx := context.Background()
		workDir := t.TempDir()
		client := &compactionModelClient{
			provider: "anthropic",
			mainResponses: []compactionResponder{
				testTextResponse(padCompactionTokens("turn-1-reply", 220), model.Usage{}),
				testTextResponse(padCompactionTokens("turn-2-reply", 220), model.Usage{}),
			},
			summaryResponses: []compactionResponder{
				testTextResponse(fencedHigh, model.Usage{InputTokens: 30, OutputTokens: 15}),
				testTextResponse(fencedLow, model.Usage{InputTokens: 30, OutputTokens: 15}),
			},
		}
		sess, err := NewSession(client, &fakeSandbox{spec: testTraceSandboxSpec()}, Config{
			Model:   "claude-sonnet-4-6",
			WorkDir: workDir,
			Context: ContextPolicy{
				DisableAutoCompact:  true,
				ContextWindowTokens: 50_000,
				ProtectedTailTokens: 20,
			},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer func() { _ = sess.Close(ctx) }()

		if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-1-prompt", 200), nil); err != nil {
			t.Fatalf("RunTurn 1: %v", err)
		}
		if _, err := sess.Compact(ctx); err != nil {
			t.Fatalf("Compact 1 (fenced 999): %v", err)
		}
		if len(sess.contextMgr.m0Compartments) != 1 || sess.contextMgr.m0Compartments[0].Importance != 100 {
			t.Fatalf("expected m0Compartments[0].Importance == 100, got %+v", sess.contextMgr.m0Compartments)
		}

		if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-2-prompt", 200), nil); err != nil {
			t.Fatalf("RunTurn 2: %v", err)
		}
		if _, err := sess.Compact(ctx); err != nil {
			t.Fatalf("Compact 2 (fenced -5): %v", err)
		}
		if len(sess.contextMgr.m0Compartments) != 2 || sess.contextMgr.m0Compartments[1].Importance != 1 {
			t.Fatalf("expected m0Compartments[1].Importance == 1, got %+v", sess.contextMgr.m0Compartments)
		}
	})

	t.Run("truncated JSON and empty p3 fail open on RunTurn without mutating compartments and error on Compact", func(t *testing.T) {
		malformedPayloads := []struct {
			label string
			raw   string
		}{
			{
				label: "truncated JSON",
				raw:   `{"importance": 70, "p1": "## Goals\n- Incomplete", "p2": "- Incomplete P2"`,
			},
			{
				label: "empty p3",
				raw:   `{"importance": 70, "p1": "## Goals\n- Valid P1", "p2": "- Valid P2", "p3": "   ", "p4": "valid anchor"}`,
			},
		}

		for _, tc := range malformedPayloads {
			t.Run(tc.label, func(t *testing.T) {
				ctx := context.Background()
				workDir := t.TempDir()

				client := &compactionModelClient{
					provider: "anthropic",
					mainResponses: []compactionResponder{
						testTextResponse(padCompactionTokens("turn-1-reply", 950), model.Usage{}),
						testTextResponse(padCompactionTokens("turn-2-reply-after-hardfold-failopen", 200), model.Usage{}),
						testTextResponse(padCompactionTokens("turn-3-reply-after-valid-seed", 500), model.Usage{}),
						testTextResponse("turn-4-reply-after-softdelta-failopen", model.Usage{}),
					},
					summaryResponses: []compactionResponder{
						// 1. Fails open during automatic PassHardFold on Turn 2.
						testTextResponse(tc.raw, model.Usage{InputTokens: 20, OutputTokens: 5}),
						// 2. Fails explicitly during manual sess.Compact(ctx).
						testTextResponse(tc.raw, model.Usage{InputTokens: 20, OutputTokens: 5}),
						// 3. Valid compartment on manual sess.Compact(ctx) to seed C1 in m0Compartments.
						testCompartmentResponse(80, "## Goals\n- Seeded C1 baseline", "- Seeded C1 P2", "Seeded C1.", "seeded c1", model.Usage{}),
						// 4. Fails open during automatic PassSoftDelta on Turn 4 without mutating m0 or m1.
						testTextResponse(tc.raw, model.Usage{InputTokens: 20, OutputTokens: 5}),
					},
				}

				sess, err := NewSession(client, &fakeSandbox{spec: testTraceSandboxSpec()}, Config{
					Model:   "claude-sonnet-4-6",
					WorkDir: workDir,
					Context: ContextPolicy{
						ContextWindowTokens: 5113, // +1113 for tool-schema tokens now counted in estimates; ratios below preserve original absolute soft/force thresholds +1113
						SoftThresholdRatio:  0.8044,
						ForceThresholdRatio: 0.8827,
						ProtectedTailTokens: 250,
					},
				})
				if err != nil {
					t.Fatalf("NewSession: %v", err)
				}
				defer func() { _ = sess.Close(ctx) }()

				sysTokens := estimateCallTokens(sess.SystemPrompt(), nil)
				envTokens := int64((len(BuildSessionEnvBlock(workDir, testTraceSandboxSpec())) + 3) / 4)
				turn1Tokens := 2800 - sysTokens - envTokens - 950

				if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-1-prompt", turn1Tokens), nil); err != nil {
					t.Fatalf("RunTurn 1: %v", err)
				}

				// Automatic PassHardFold fails open on malformed summarizer output.
				turn2Res, err := sess.RunTurn(ctx, padCompactionTokens("turn-2-cross-watermark", 420), nil)
				if err != nil {
					t.Fatalf("expected automatic RunTurn compaction to fail open on %s, got: %v", tc.label, err)
				}
				if !strings.HasPrefix(turn2Res.Reply, "turn-2-reply-after-hardfold-failopen") {
					t.Fatalf("unexpected Turn 2 reply: %q", turn2Res.Reply)
				}
				if sess.contextMgr.HasBaseline() || len(sess.contextMgr.m0Compartments) != 0 || len(sess.contextMgr.m1Compartments) != 0 || sess.contextMgr.nextCompartmentID != 1 {
					t.Fatalf("malformed auto PassHardFold mutated ContextManager: m0=%+v m1=%+v nextID=%d",
						sess.contextMgr.m0Compartments, sess.contextMgr.m1Compartments, sess.contextMgr.nextCompartmentID)
				}

				// Explicit Session.Compact returns an error without mutating sess.messages.
				snapshotMsgs := CloneSequencedMessages(sess.messages)
				compRes, compErr := sess.Compact(ctx)
				if compErr == nil || compRes.Performed {
					t.Fatalf("expected explicit Session.Compact error on %s, got res=%+v err=%v", tc.label, compRes, compErr)
				}
				if !reflect.DeepEqual(sess.messages, snapshotMsgs) {
					t.Fatalf("failed Session.Compact mutated sess.messages")
				}
				if sess.contextMgr.HasBaseline() || sess.contextMgr.nextCompartmentID != 1 {
					t.Fatalf("failed Session.Compact mutated ContextManager state")
				}

				// Seed a valid C1 baseline via manual Compact, then trigger automatic PassSoftDelta with malformed output.
				if seedRes, err := sess.Compact(ctx); err != nil || !seedRes.Performed {
					t.Fatalf("seed Compact: res=%+v err=%v", seedRes, err)
				}
				m0Snapshot := slices.Clone(sess.contextMgr.m0Compartments)
				coveredSnapshot := sess.contextMgr.coveredThroughSeq

				if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-3-grow-tail", 700), nil); err != nil {
					t.Fatalf("RunTurn 3: %v", err)
				}
				turn3Wire := client.snapshotMainRequests()[2]
				var projectedTurn3 []SequencedMessage
				for idx, msg := range turn3Wire.Messages {
					projectedTurn3 = append(projectedTurn3, SequencedMessage{Seq: idx + 1, Msg: msg})
				}
				turn4Tokens := 3200 - (estimateCallTokens(sess.SystemPrompt(), projectedTurn3) + 500 + 20)
				turn4Res, err := sess.RunTurn(ctx, padCompactionTokens("turn-4-trigger-soft-delta", turn4Tokens), nil)
				if err != nil {
					t.Fatalf("expected automatic PassSoftDelta to fail open on %s, got: %v", tc.label, err)
				}
				if turn4Res.Reply != "turn-4-reply-after-softdelta-failopen" {
					t.Fatalf("unexpected Turn 4 reply: %q", turn4Res.Reply)
				}
				if len(client.snapshotSummaryRequests()) != 4 {
					t.Fatalf("expected 4 total summarizer attempts (hardfold failopen + manual error + seed + softdelta failopen), got %d", len(client.snapshotSummaryRequests()))
				}
				if !reflect.DeepEqual(sess.contextMgr.m0Compartments, m0Snapshot) || len(sess.contextMgr.m1Compartments) != 0 ||
					sess.contextMgr.coveredThroughSeq != coveredSnapshot || sess.contextMgr.nextCompartmentID != 2 {
					t.Fatalf("malformed auto PassSoftDelta mutated ContextManager: m0=%+v m1=%+v covered=%d nextID=%d",
						sess.contextMgr.m0Compartments, sess.contextMgr.m1Compartments, sess.contextMgr.coveredThroughSeq, sess.contextMgr.nextCompartmentID)
				}
			})
		}
	})

	t.Run("Persist-Before-Mutate keeps ContextManager 100 percent unmutated when recordCompartment or recordCompaction fails", func(t *testing.T) {
		ctx := context.Background()
		compartmentDiskErr := errors.New("disk full writing compartment record")
		compactionDiskErr := errors.New("disk full writing compaction record")

		messages := []SequencedMessage{
			{Seq: 1, Msg: model.Message{Role: model.RoleUser, Blocks: []model.Block{{Kind: model.BlockText, Text: padCompactionTokens("msg-1", 220)}}}},
			{Seq: 2, Msg: model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: padCompactionTokens("msg-2", 220)}}}},
			{Seq: 3, Msg: model.Message{Role: model.RoleUser, Blocks: []model.Block{{Kind: model.BlockText, Text: "recent-tail"}}}},
		}

		// Subcase A: empty ContextManager + failing recordCompartment aborts before recordCompaction and mutates nothing.
		compactionCalled := false
		clientA := &compactionModelClient{
			summaryResponses: []compactionResponder{
				testCompartmentResponse(85, "## Goals\n- Candidate C1", "- Candidate C1 P2", "Candidate C1.", "candidate c1", model.Usage{InputTokens: 30, OutputTokens: 10}),
			},
		}
		cmA := NewContextManager(
			ContextPolicy{ContextWindowTokens: 10_000, ProtectedTailTokens: 40},
			func() (model.Client, string, string) { return clientA, "claude-sonnet-4-6", "" },
			func(CompactionRecord) error {
				compactionCalled = true
				return nil
			},
			nil,
		)
		cmA.SetRecordCompartment(func(Compartment) error {
			return compartmentDiskErr
		})

		resA, errA := cmA.CompactNow(ctx, 1, messages)
		if !errors.Is(errA, compartmentDiskErr) || resA.Performed {
			t.Fatalf("expected CompactNow to return compartmentDiskErr, got res=%+v err=%v", resA, errA)
		}
		if compactionCalled {
			t.Fatalf("expected recordCompaction not to run after recordCompartment failed")
		}
		if cmA.HasBaseline() || cmA.BaselineCoveredSeq() != 0 || cmA.coveredThroughSeq != 0 ||
			len(cmA.m0Compartments) != 0 || len(cmA.m1Compartments) != 0 || cmA.nextCompartmentID != 1 {
			t.Fatalf("ContextManager mutated after recordCompartment error: hasBaseline=%v baselineSeq=%d covered=%d m0=%+v m1=%+v nextID=%d",
				cmA.HasBaseline(), cmA.BaselineCoveredSeq(), cmA.coveredThroughSeq, cmA.m0Compartments, cmA.m1Compartments, cmA.nextCompartmentID)
		}

		// Subcase B: empty ContextManager + failing recordCompaction mutates nothing.
		clientB := &compactionModelClient{
			summaryResponses: []compactionResponder{
				testCompartmentResponse(85, "## Goals\n- Candidate C1", "- Candidate C1 P2", "Candidate C1.", "candidate c1", model.Usage{InputTokens: 30, OutputTokens: 10}),
			},
		}
		cmB := NewContextManager(
			ContextPolicy{ContextWindowTokens: 10_000, ProtectedTailTokens: 40},
			func() (model.Client, string, string) { return clientB, "claude-sonnet-4-6", "" },
			func(CompactionRecord) error {
				return compactionDiskErr
			},
			nil,
		)

		resB, errB := cmB.CompactNow(ctx, 1, messages)
		if !errors.Is(errB, compactionDiskErr) || resB.Performed {
			t.Fatalf("expected CompactNow to return compactionDiskErr, got res=%+v err=%v", resB, errB)
		}
		if cmB.HasBaseline() || cmB.BaselineCoveredSeq() != 0 || cmB.coveredThroughSeq != 0 ||
			len(cmB.m0Compartments) != 0 || len(cmB.m1Compartments) != 0 || cmB.nextCompartmentID != 1 {
			t.Fatalf("ContextManager mutated after recordCompaction error: hasBaseline=%v baselineSeq=%d covered=%d m0=%+v m1=%+v nextID=%d",
				cmB.HasBaseline(), cmB.BaselineCoveredSeq(), cmB.coveredThroughSeq, cmB.m0Compartments, cmB.m1Compartments, cmB.nextCompartmentID)
		}

		// Subcase C: populated ContextManager (C1 in m0 + C2 in m1) rolls back cleanly on recordCompaction error.
		seedC1 := buildSyntheticCompartment(1, 1, 2, 80, "SEED_C1")
		seedC2 := buildSyntheticCompartment(2, 3, 4, 70, "SEED_C2")
		clientC := &compactionModelClient{
			summaryResponses: []compactionResponder{
				testCompartmentResponse(75, "## Goals\n- Candidate C3", "- Candidate C3 P2", "Candidate C3.", "candidate c3", model.Usage{}),
			},
		}
		cmC := NewContextManager(
			ContextPolicy{ContextWindowTokens: 10_000, ProtectedTailTokens: 40},
			func() (model.Client, string, string) { return clientC, "claude-sonnet-4-6", "" },
			func(CompactionRecord) error {
				return compactionDiskErr
			},
			nil,
		)
		cmC.HydrateFromTrace("", &CompactionRecord{
			Seq:                   5,
			Turn:                  1,
			Summary:               seedC1.TextForTier(TierP1),
			FirstKeptSeq:          3,
			BaselineCompartmentID: 1,
		}, []Compartment{seedC1, seedC2}, nil)
		if cmC.BaselineCoveredSeq() != 2 {
			t.Fatalf("precondition BaselineCoveredSeq() = %d, want 2", cmC.BaselineCoveredSeq())
		}

		furtherMsgs := []SequencedMessage{
			{Seq: 5, Msg: model.Message{Role: model.RoleUser, Blocks: []model.Block{{Kind: model.BlockText, Text: padCompactionTokens("msg-5", 220)}}}},
			{Seq: 6, Msg: model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: padCompactionTokens("msg-6", 220)}}}},
			{Seq: 7, Msg: model.Message{Role: model.RoleUser, Blocks: []model.Block{{Kind: model.BlockText, Text: "tail-7"}}}},
		}
		resC, errC := cmC.CompactNow(ctx, 3, furtherMsgs)
		if !errors.Is(errC, compactionDiskErr) || resC.Performed {
			t.Fatalf("expected populated CompactNow to return compactionDiskErr, got res=%+v err=%v", resC, errC)
		}
		if !cmC.HasBaseline() || cmC.BaselineCoveredSeq() != 2 || cmC.coveredThroughSeq != 4 || cmC.nextCompartmentID != 3 ||
			len(cmC.m0Compartments) != 1 || cmC.m0Compartments[0].ID != 1 ||
			len(cmC.m1Compartments) != 1 || cmC.m1Compartments[0].ID != 2 {
			t.Fatalf("populated ContextManager mutated on failed persist: baselineSeq=%d covered=%d nextID=%d m0=%+v m1=%+v",
				cmC.BaselineCoveredSeq(), cmC.coveredThroughSeq, cmC.nextCompartmentID, cmC.m0Compartments, cmC.m1Compartments)
		}
	})
}

// Boundary Invariant 5 & 6 — Legacy CompactionRecord Verbatim Replay + Post-Checkpoint PassSoftDelta Resume Fidelity.
func TestCompartmentLegacyAndSoftDeltaResumeFidelity(t *testing.T) {
	t.Run("legacy CompactionRecord without compartment events replays verbatim in m0 without C0 header", func(t *testing.T) {
		ctx := context.Background()
		workDir := t.TempDir()
		traceRoot := t.TempDir()
		sessionID := "sess-legacy-compaction-only"
		legacySummary := "## Legacy Summary\n- Preserved verbatim"

		spec := testTraceSandboxSpec()
		envBlock := BuildSessionEnvBlock(workDir, spec)

		tw, err := NewTraceWriter(traceRoot, sessionID, SessionMeta{
			SessionID: sessionID,
			Provider:  "anthropic",
			Model:     "claude-sonnet-4-6",
			WorkDir:   workDir,
			Sandbox:   spec,
		})
		if err != nil {
			t.Fatalf("NewTraceWriter: %v", err)
		}
		// seq=1 (user turn 1), seq=2 (assistant turn 1), seq=3 (kept user turn 2), seq=4 (kept assistant turn 2),
		// seq=5 (legacy compaction with FirstKeptSeq=3 covering seq 1..2).
		if err := tw.RecordUserMessage(1, "evicted legacy prompt", envBlock+"\n\nevicted legacy prompt"); err != nil {
			t.Fatalf("RecordUserMessage 1: %v", err)
		}
		if err := tw.RecordAssistantMessage(1, model.Message{
			Role:   model.RoleAssistant,
			Blocks: []model.Block{{Kind: model.BlockText, Text: "evicted legacy assistant reply"}},
		}); err != nil {
			t.Fatalf("RecordAssistantMessage 1: %v", err)
		}
		if err := tw.RecordTurnSummary(1, 0, model.Usage{InputTokens: 40, OutputTokens: 15}, "end_turn", "completed", ""); err != nil {
			t.Fatalf("RecordTurnSummary 1: %v", err)
		}
		if err := tw.RecordUserMessage(2, "kept post-checkpoint prompt", ""); err != nil {
			t.Fatalf("RecordUserMessage 2: %v", err)
		}
		if err := tw.RecordAssistantMessage(2, model.Message{
			Role:   model.RoleAssistant,
			Blocks: []model.Block{{Kind: model.BlockText, Text: "kept post-checkpoint reply"}},
		}); err != nil {
			t.Fatalf("RecordAssistantMessage 2: %v", err)
		}
		if err := tw.RecordTurnSummary(2, 0, model.Usage{InputTokens: 30, OutputTokens: 10}, "end_turn", "completed", ""); err != nil {
			t.Fatalf("RecordTurnSummary 2: %v", err)
		}
		if err := tw.RecordCompaction(CompactionRecord{
			Turn:         1,
			Summary:      legacySummary,
			FirstKeptSeq: 3,
		}); err != nil {
			t.Fatalf("RecordCompaction: %v", err)
		}
		traceFile := tw.FilePath()
		if err := tw.Close(); err != nil {
			t.Fatalf("Close TraceWriter: %v", err)
		}

		for _, rec := range readRawTraceRecords(t, traceFile) {
			if rec.Type == "compartment" {
				t.Fatalf("expected zero compartment events in legacy trace")
			}
		}

		resumedClient := &compactionModelClient{
			provider: "anthropic",
			mainResponses: []compactionResponder{
				testTextResponse("post-legacy-resume-reply", model.Usage{InputTokens: 55, OutputTokens: 12}),
			},
		}
		resumedSess, err := ResumeSession(resumedClient, &fakeSandbox{spec: spec}, Config{
			WorkDir:  workDir,
			TraceDir: traceRoot,
			Context: ContextPolicy{
				ContextWindowTokens: 50_000,
				ProtectedTailTokens: 200,
			},
		}, sessionID)
		if err != nil {
			t.Fatalf("ResumeSession: %v", err)
		}
		defer func() { _ = resumedSess.Close(ctx) }()

		if _, err := resumedSess.RunTurn(ctx, "new turn on legacy resumed session", nil); err != nil {
			t.Fatalf("resumed RunTurn: %v", err)
		}

		mainReqs := resumedClient.snapshotMainRequests()
		if len(mainReqs) != 1 || len(resumedClient.snapshotSummaryRequests()) != 0 {
			t.Fatalf("expected 1 main call and 0 summary calls on legacy resume, got main=%d summary=%d",
				len(mainReqs), len(resumedClient.snapshotSummaryRequests()))
		}

		m0Blocks := mainReqs[0].Messages[0].Blocks
		if len(m0Blocks) != 2 {
			t.Fatalf("expected 2 blocks in legacy resumed m[0], got %+v", m0Blocks)
		}
		if !reflect.DeepEqual(m0Blocks[0], model.Block{Kind: model.BlockText, Text: envBlock, CacheBreakpoint: true}) {
			t.Fatalf("legacy m[0].Blocks[0] mismatch:\ngot:  %+v\nwant: %q", m0Blocks[0], envBlock)
		}
		wantCheckpoint := FormatCompactionCheckpoint(legacySummary)
		if !reflect.DeepEqual(m0Blocks[1], model.Block{Kind: model.BlockText, Text: wantCheckpoint, CacheBreakpoint: true}) {
			t.Fatalf("legacy m[0].Blocks[1] replay mismatch:\ngot:\n%s\nwant:\n%s", m0Blocks[1].Text, wantCheckpoint)
		}
		if strings.Contains(m0Blocks[1].Text, "### [C0") || strings.Contains(m0Blocks[1].Text, "[C0") {
			t.Fatalf("legacy m[0] unexpectedly rendered a C0 header:\n%s", m0Blocks[1].Text)
		}
		if messagesContainText(mainReqs[0].Messages, "evicted legacy prompt") || messagesContainText(mainReqs[0].Messages, "evicted legacy assistant reply") {
			t.Fatalf("legacy covered messages leaked into resumed wire request: %+v", mainReqs[0].Messages)
		}
		if !messagesContainText(mainReqs[0].Messages[1:], "kept post-checkpoint prompt") ||
			!messagesContainText(mainReqs[0].Messages[1:], "new turn on legacy resumed session") {
			t.Fatalf("expected kept tail and new prompt in resumed wire request: %+v", mainReqs[0].Messages)
		}
	})

	t.Run("v2 PassHardFold C1 followed by PassSoftDelta C2 resumes into m0 and m1 without resending or resummarizing", func(t *testing.T) {
		ctx := context.Background()
		workDir := t.TempDir()
		traceRoot := t.TempDir()
		sessionID := "sess-v2-hard-plus-soft-resume"
		clock := &compactionClock{}

		initialClient := &compactionModelClient{
			provider: "anthropic",
			mainResponses: []compactionResponder{
				testTextResponse(padCompactionTokens("turn-1-evict-in-c2-assistant", 950), model.Usage{InputTokens: 120, OutputTokens: 30}),
				testTextResponse("turn-2-after-c1-hardfold", model.Usage{InputTokens: 110, OutputTokens: 20}),
				testTextResponse("turn-3-after-c2-softdelta", model.Usage{InputTokens: 100, OutputTokens: 20}),
			},
			summaryResponses: []compactionResponder{
				testCompartmentResponse(85, "## Goals\n- Baseline C1 in m0", "- Baseline C1 P2", "Baseline C1.", "baseline c1", model.Usage{InputTokens: 60, OutputTokens: 20}),
				testCompartmentResponse(70, "## Key Decisions\n- Delta C2 in m1", "- Delta C2 P2", "Delta C2.", "delta c2", model.Usage{InputTokens: 55, OutputTokens: 18}),
			},
		}

		policy := ContextPolicy{
			ContextWindowTokens: 5113, // +1113 for tool-schema tokens now counted in estimates; ratios below preserve original absolute soft/force thresholds +1113
			SoftThresholdRatio:  0.8044,
			ForceThresholdRatio: 0.8827,
			ProtectedTailTokens: 400,
			CacheTTL:            5 * time.Minute,
			Clock:               clock.Now,
		}
		sess, err := NewSession(initialClient, &fakeSandbox{spec: testTraceSandboxSpec()}, Config{
			Model:     "claude-sonnet-4-6",
			WorkDir:   workDir,
			TraceDir:  traceRoot,
			SessionID: sessionID,
			Context:   policy,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}

		sysTokens := estimateCallTokens(sess.SystemPrompt(), nil)
		envTokens := int64((len(BuildSessionEnvBlock(workDir, testTraceSandboxSpec())) + 3) / 4)
		turn1Tokens := 2800 - sysTokens - envTokens - 950

		if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-1-evict-in-c1-user", turn1Tokens), nil); err != nil {
			t.Fatalf("RunTurn 1: %v", err)
		}
		clock.Advance(10 * time.Second)
		if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-2-evict-in-c2-user", 380), nil); err != nil {
			t.Fatalf("RunTurn 2 (PassHardFold C1): %v", err)
		}

		turn2Wire := initialClient.snapshotMainRequests()[1]
		var projectedAfterTurn2 []SequencedMessage
		for idx, msg := range turn2Wire.Messages {
			projectedAfterTurn2 = append(projectedAfterTurn2, SequencedMessage{Seq: idx + 1, Msg: msg})
		}
		turn3Tokens := 3180 - (estimateCallTokens(sess.SystemPrompt(), projectedAfterTurn2) + 20)

		clock.Advance(10 * time.Second)
		if _, err := sess.RunTurn(ctx, padCompactionTokens("turn-3-kept-tail-user", turn3Tokens), nil); err != nil {
			t.Fatalf("RunTurn 3 (PassSoftDelta C2): %v", err)
		}
		if len(initialClient.snapshotSummaryRequests()) != 2 {
			t.Fatalf("expected C1 PassHardFold + C2 PassSoftDelta (2 summary calls), got %d", len(initialClient.snapshotSummaryRequests()))
		}

		traceFile := sess.TraceFile()
		// Close immediately WITHOUT a second PassHardFold!
		if err := sess.Close(ctx); err != nil {
			t.Fatalf("Close initial session: %v", err)
		}

		var compactionCount, compartmentCount int
		for _, rec := range readRawTraceRecords(t, traceFile) {
			switch rec.Type {
			case "compaction":
				compactionCount++
			case "compartment":
				compartmentCount++
			}
		}
		if compactionCount != 1 || compartmentCount != 2 {
			t.Fatalf("expected 1 compaction and 2 compartment events before resume, got compaction=%d compartment=%d", compactionCount, compartmentCount)
		}

		clock.Advance(15 * time.Second)
		resumedClient := &compactionModelClient{
			provider: "anthropic",
			mainResponses: []compactionResponder{
				testTextResponse("turn-4-steady-after-resume", model.Usage{InputTokens: 130, OutputTokens: 20}),
			},
		}
		resumedPolicy := policy
		resumedPolicy.ContextWindowTokens = 8000
		resumedSess, err := ResumeSession(resumedClient, &fakeSandbox{spec: testTraceSandboxSpec()}, Config{
			WorkDir:  workDir,
			TraceDir: traceRoot,
			Context:  resumedPolicy,
		}, sessionID)
		if err != nil {
			t.Fatalf("ResumeSession: %v", err)
		}
		defer func() { _ = resumedSess.Close(ctx) }()

		if len(resumedSess.contextMgr.m0Compartments) != 1 || resumedSess.contextMgr.m0Compartments[0].ID != 1 {
			t.Fatalf("expected C1 hydrated into m0Compartments, got %+v", resumedSess.contextMgr.m0Compartments)
		}
		if len(resumedSess.contextMgr.m1Compartments) != 1 || resumedSess.contextMgr.m1Compartments[0].ID != 2 {
			t.Fatalf("expected C2 hydrated into m1Compartments, got %+v", resumedSess.contextMgr.m1Compartments)
		}

		if _, err := resumedSess.RunTurn(ctx, "turn-4-verify-hydrated-slots", nil); err != nil {
			t.Fatalf("resumed RunTurn 4: %v", err)
		}
		if len(resumedClient.snapshotSummaryRequests()) != 0 {
			t.Fatalf("expected zero summarizer calls on resumed PassSteadyHit turn, got %d", len(resumedClient.snapshotSummaryRequests()))
		}

		resumedMain := resumedClient.snapshotMainRequests()
		if len(resumedMain) != 1 || len(resumedMain[0].Messages) < 3 {
			t.Fatalf("expected [m0, m1, tail...] on resumed request, got %+v", resumedMain)
		}
		if len(resumedMain[0].Messages[0].Blocks) != 2 {
			t.Fatalf("expected 2 blocks in resumed m[0], got %+v", resumedMain[0].Messages[0].Blocks)
		}
		m0Wire := resumedMain[0].Messages[0].Blocks[1].Text
		m1Wire := resumedMain[0].Messages[1].Blocks[0].Text

		if !strings.Contains(m0Wire, "<context_checkpoint>") || !strings.Contains(m0Wire, "### [C1 ·") ||
			!strings.Contains(m0Wire, "Baseline C1 in m0") || strings.Contains(m0Wire, "Delta C2 in m1") {
			t.Fatalf("expected C1 only in m[0] <context_checkpoint>, got:\n%s", m0Wire)
		}
		if !strings.HasPrefix(m1Wire, "<context_delta>\n") || !strings.HasSuffix(m1Wire, "\n</context_delta>") ||
			!strings.Contains(m1Wire, "### [C2 ·") || !strings.Contains(m1Wire, "Delta C2 in m1") {
			t.Fatalf("expected C2 in m[1] <context_delta>, got:\n%s", m1Wire)
		}

		// Neither C1-covered nor C2-covered raw messages may be re-sent in the tail!
		for _, coveredSnippet := range []string{
			"turn-1-evict-in-c1-user",
			"turn-1-evict-in-c2-assistant",
			"turn-2-evict-in-c2-user",
			"turn-2-after-c1-hardfold",
		} {
			if messagesContainText(resumedMain[0].Messages, coveredSnippet) {
				t.Fatalf("covered message %q was re-sent after ResumeSession:\n%+v", coveredSnippet, resumedMain[0].Messages)
			}
		}
		if !messagesContainText(resumedMain[0].Messages[2:], "turn-3-kept-tail-user") ||
			!messagesContainText(resumedMain[0].Messages[2:], "turn-4-verify-hydrated-slots") {
			t.Fatalf("expected kept Turn 3 tail and new Turn 4 prompt in resumed wire tail:\n%+v", resumedMain[0].Messages[2:])
		}
	})
}
