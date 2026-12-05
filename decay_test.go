package hyperion

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"hyperion/model"
)

func TestSelectCompartmentTierNewestAlwaysP1(t *testing.T) {
	pressures := []float64{0.0, 0.05, 0.1, 1.0, 25.0, 1_048_576.0, math.Inf(1), math.NaN()}
	importances := []int{-20, 0, 1, 50, 100, 200}

	for _, age := range []int{-3, 0} {
		for _, imp := range importances {
			for _, pressure := range pressures {
				got := SelectCompartmentTier(age, imp, pressure)
				if got != TierP1 {
					t.Fatalf("SelectCompartmentTier(age=%d, imp=%d, pressure=%v) = %d, want TierP1", age, imp, pressure, got)
				}
			}
		}
	}
}

func TestSelectCompartmentTierMonotonicityWithAgeAndPressure(t *testing.T) {
	prevTier := TierP1
	seenTiers := make(map[DecayTier]bool)
	for age := 0; age <= 80; age++ {
		tier := SelectCompartmentTier(age, 50, 1.0)
		if tier < prevTier {
			t.Fatalf("tier regressed as age increased at age=%d: got %d < prev %d", age, tier, prevTier)
		}
		seenTiers[tier] = true
		prevTier = tier
	}
	for expected := TierP1; expected <= TierP5; expected++ {
		if !seenTiers[expected] {
			t.Fatalf("expected to observe tier P%d across age 0..80 at imp=50, pressure=1.0", expected)
		}
	}

	prevByPressure := TierP1
	for step := 0; step <= 200; step++ {
		pressure := 0.05 + float64(step)*0.5
		tier := SelectCompartmentTier(6, 50, pressure)
		if tier < prevByPressure {
			t.Fatalf("tier regressed as pressure increased at pressure=%.2f: got %d < prev %d", pressure, tier, prevByPressure)
		}
		prevByPressure = tier
	}

	if gotFloor := SelectCompartmentTier(20, 50, 0.01); gotFloor != SelectCompartmentTier(20, 50, 0.1) {
		t.Fatalf("pressure below 0.1 floor did not clamp identically: got %d vs %d", gotFloor, SelectCompartmentTier(20, 50, 0.1))
	}

	prevByImp := TierP5
	for imp := -10; imp <= 120; imp++ {
		tier := SelectCompartmentTier(18, imp, 1.5)
		if tier > prevByImp {
			t.Fatalf("tier degraded as importance increased at imp=%d: got %d > prev %d", imp, tier, prevByImp)
		}
		prevByImp = tier
	}
}

func TestSelectCompartmentTierHighImportanceSurvivesWhileYoungerLowImportanceArchives(t *testing.T) {
	const sharedPressure = 2.5

	olderCriticalTier := SelectCompartmentTier(20, 95, sharedPressure)
	if olderCriticalTier != TierP2 && olderCriticalTier != TierP3 {
		t.Fatalf("older high-importance (95, age=20) tier = P%d, want P2 or P3", olderCriticalTier)
	}

	youngerRoutineTier := SelectCompartmentTier(11, 15, sharedPressure)
	if youngerRoutineTier != TierP5 {
		t.Fatalf("younger low-importance (15, age=11) tier = P%d, want P5", youngerRoutineTier)
	}

	compartments := make([]Compartment, 0, 16)
	for id := 1; id <= 16; id++ {
		imp := 50
		switch id {
		case 2:
			imp = 95 // Older critical architecture decision (age=14)
		case 5:
			imp = 15 // Younger low-signal exploration noise (age=11)
		}
		compartments = append(compartments, syntheticCompartment(id, imp))
	}

	tiers, _ := ComputeCompartmentTiers(compartments, 900)
	if tiers[2] != TierP2 && tiers[2] != TierP3 {
		t.Fatalf("compartment C2 (importance=95) resolved to P%d, want P2 or P3", tiers[2])
	}
	if tiers[5] != TierP5 {
		t.Fatalf("compartment C5 (importance=15) resolved to P%d, want P5", tiers[5])
	}
}

func TestRenderDecayedBaselineThirtyCompartmentsStayWithinBudget(t *testing.T) {
	const budgetTokens int64 = 600

	compartments := make([]Compartment, 0, 30)
	for id := 1; id <= 30; id++ {
		compartments = append(compartments, syntheticCompartment(id, 50))
	}

	renderedBody, archivedCount, pressure := RenderDecayedBaseline(compartments, budgetTokens)
	gotTokens := int64((len(renderedBody) + 3) / 4)
	if gotTokens > budgetTokens {
		t.Fatalf("rendered baseline tokens = %d (len=%d), want <= %d", gotTokens, len(renderedBody), budgetTokens)
	}
	if pressure <= 1.0 {
		t.Fatalf("expected solved pressure > 1.0 for 30 compartments under 600 tokens, got %v", pressure)
	}
	if archivedCount < 20 {
		t.Fatalf("expected majority of 30 compartments archived under 600 tokens, got archivedCount=%d", archivedCount)
	}

	expectedPrefix := fmt.Sprintf("[%d older history segment(s) archived (C1..C%d) — call search_history to recall full details]", archivedCount, archivedCount)
	if !strings.HasPrefix(renderedBody, expectedPrefix) {
		t.Fatalf("renderedBody missing collapsed archive header:\nwant prefix: %s\ngot:\n%s", expectedPrefix, renderedBody)
	}
	if !strings.Contains(renderedBody, "### [C30 · seq 175..180 · P1]") {
		t.Fatalf("newest compartment C30 was not preserved at TierP1:\n%s", renderedBody)
	}
}

func TestSolveBudgetPressureFloorAndNonContiguousArchiveSummary(t *testing.T) {
	if got := SolveBudgetPressure(nil, 600); got != 1.0 {
		t.Fatalf("empty slice pressure = %v, want 1.0", got)
	}
	single := []Compartment{syntheticCompartment(1, 50)}
	if got := SolveBudgetPressure(single, 10); got != 1.0 {
		t.Fatalf("single compartment pressure = %v, want 1.0", got)
	}

	three := []Compartment{
		syntheticCompartment(1, 50),
		syntheticCompartment(2, 50),
		syntheticCompartment(3, 50),
	}
	if got := SolveBudgetPressure(three, 100_000); got != 1.0 {
		t.Fatalf("generous budget pressure = %v, want 1.0", got)
	}

	// Budget smaller than newest P1 alone: solver must still converge cleanly to the minimum floor
	// that archives all older compartments 0..len-2 without blowing up to maxBudgetSolverPressure.
	floorBody, floorArchived, floorPressure := RenderDecayedBaseline(three, 50)
	if floorArchived != 2 {
		t.Fatalf("floor archivedCount = %d, want 2", floorArchived)
	}
	if floorPressure <= 1.0 || floorPressure >= 1000.0 {
		t.Fatalf("unexpected floor pressure = %v, want finite threshold in (1, 1000)", floorPressure)
	}
	if !strings.HasPrefix(floorBody, "[2 older history segment(s) archived (C1..C2) — call search_history to recall full details]") {
		t.Fatalf("unexpected floor body:\n%s", floorBody)
	}

	nonContiguous := []Compartment{
		syntheticCompartment(1, 15),
		syntheticCompartment(2, 15),
		syntheticCompartment(3, 15),
		syntheticCompartment(4, 95),
		syntheticCompartment(5, 15),
		syntheticCompartment(6, 80),
	}
	mixedBody, mixedArchived, _ := RenderDecayedBaseline(nonContiguous, 305)
	if mixedArchived != 4 {
		t.Fatalf("non-contiguous archivedCount = %d, want 4; body:\n%s", mixedArchived, mixedBody)
	}
	if !strings.HasPrefix(mixedBody, "[4 older history segment(s) archived (C1..C3, C5) — call search_history to recall full details]") {
		t.Fatalf("expected non-contiguous C1..C3, C5 summary, got:\n%s", mixedBody)
	}
}

func TestLegacyCompartmentVerbatimReplayAndDeltaRendering(t *testing.T) {
	rawSummary := "  ## Decisions\n- Preserved legacy checkpoint format verbatim.\n\n"
	legacy := LegacyCompartmentFromSummary(rawSummary, 18)

	if legacy.ID != 0 || legacy.StartSeq != 1 || legacy.EndSeq != 18 || legacy.Importance != 80 {
		t.Fatalf("unexpected legacy metadata: %+v", legacy)
	}

	wantVerbatim := "## Decisions\n- Preserved legacy checkpoint format verbatim."
	for _, tier := range []DecayTier{TierP1, TierP2, TierP3, TierP4} {
		if got := legacy.TextForTier(tier); got != wantVerbatim {
			t.Fatalf("legacy.TextForTier(P%d) = %q, want verbatim %q", tier, got, wantVerbatim)
		}
		if strings.Contains(legacy.TextForTier(tier), "### [C0") {
			t.Fatalf("legacy compartment must not include ### [C0 heading")
		}
	}
	if got := legacy.TextForTier(TierP5); got != "" {
		t.Fatalf("legacy.TextForTier(TierP5) = %q, want empty string", got)
	}

	renderedBody, archivedCount, pressure := RenderDecayedBaseline([]Compartment{legacy}, 600)
	if renderedBody != wantVerbatim || archivedCount != 0 || pressure != 1.0 {
		t.Fatalf("unexpected legacy baseline render: body=%q archived=%d pressure=%v", renderedBody, archivedCount, pressure)
	}

	deltas := RenderDeltaCompartments([]Compartment{
		syntheticCompartment(1, 60),
		syntheticCompartment(2, 70),
	})
	if !strings.Contains(deltas, "### [C1 · seq 1..6 · P1]") || !strings.Contains(deltas, "\n\n---\n\n### [C2 · seq 7..12 · P1]") {
		t.Fatalf("unexpected delta compartment rendering:\n%s", deltas)
	}
}

func TestParseCompartmentModelOutputValidationAndNormalization(t *testing.T) {
	fenced := "Here is the multi-resolution compartment JSON:\n```json\n" +
		"{\n" +
		"  \"importance\": 140,\n" +
		"  \"p1\": \"Implemented SelectCompartmentTier {z-score boundaries} with ```go\\nSelectCompartmentTier()\\n```.\",\n" +
		"  \"p2\": \"Added decay.go tier curve and pressure solver.\",\n" +
		"  \"p3\": \"Built exponential context decay math.\",\n" +
		"  \"p4\": \"decay.go: SelectCompartmentTier, SolveBudgetPressure\"\n" +
		"}\n```\nDone."

	expectedUsage := model.Usage{InputTokens: 420, OutputTokens: 180, CacheReadTokens: 100}
	parsed, err := ParseCompartmentModelOutput(fenced, 3, 9, 13, 20, expectedUsage)
	if err != nil {
		t.Fatalf("ParseCompartmentModelOutput unexpected error: %v", err)
	}
	if parsed.ID != 3 || parsed.Turn != 9 || parsed.StartSeq != 13 || parsed.EndSeq != 20 {
		t.Fatalf("unexpected compartment coordinates: %+v", parsed)
	}
	if parsed.Importance != 100 {
		t.Fatalf("importance = %d, want clamped 100", parsed.Importance)
	}
	if parsed.Usage == nil || *parsed.Usage != expectedUsage {
		t.Fatalf("usage = %+v, want %+v", parsed.Usage, expectedUsage)
	}
	if !strings.Contains(parsed.P1, "```go") {
		t.Fatalf("inner code fence inside P1 should be preserved, got: %q", parsed.P1)
	}

	defaultImpJSON := `{"p1":"Full","p2":"Mid","p3":"Short","p4":"Anchor"}`
	withDefaults, err := ParseCompartmentModelOutput(defaultImpJSON, 1, 2, 1, 4, model.Usage{})
	if err != nil {
		t.Fatalf("unexpected error for omitted importance: %v", err)
	}
	if withDefaults.Importance != 50 {
		t.Fatalf("omitted importance = %d, want default 50", withDefaults.Importance)
	}
	if withDefaults.Usage != nil {
		t.Fatalf("zero usage must remain nil on Compartment, got %+v", withDefaults.Usage)
	}

	lowImpJSON := `{"importance":0,"p1":"Full","p2":"Mid","p3":"Short","p4":"Anchor"}`
	clampedLow, err := ParseCompartmentModelOutput(lowImpJSON, 2, 3, 5, 8, model.Usage{})
	if err != nil {
		t.Fatalf("unexpected error for zero importance: %v", err)
	}
	if clampedLow.Importance != 1 {
		t.Fatalf("zero importance = %d, want clamped 1", clampedLow.Importance)
	}

	invalidPayloads := []struct {
		name string
		raw  string
	}{
		{name: "empty", raw: "   "},
		{name: "no_json_object", raw: "Summary without braces"},
		{name: "malformed_json", raw: `{"importance": 50, "p1": "unterminated`},
		{name: "missing_p2", raw: `{"importance": 60, "p1": "a", "p3": "c", "p4": "d"}`},
		{name: "whitespace_only_p4", raw: `{"importance": 60, "p1": "a", "p2": "b", "p3": "c", "p4": " \n\t "}`},
	}

	for _, tc := range invalidPayloads {
		if got, err := ParseCompartmentModelOutput(tc.raw, 4, 5, 1, 6, model.Usage{}); err == nil {
			t.Fatalf("case %q unexpectedly succeeded with %+v; must reject without fabricating text", tc.name, got)
		}
	}
}

func syntheticCompartment(id int, importance int) Compartment {
	startSeq := (id-1)*6 + 1
	endSeq := id * 6
	return Compartment{
		ID:         id,
		Turn:       id * 2,
		StartSeq:   startSeq,
		EndSeq:     endSeq,
		Importance: importance,
		P1: fmt.Sprintf(
			"Goal: implement multi-resolution context compartment slice %d covering raw sequence %d..%d with immutable tier projections.\n"+
				"Key architectural decisions: decoupled background compartment synthesis from prompt-cache rendering, "+
				"introduced importance-weighted exponential half-life curves, and solved global budget pressure via binary search "+
				"so older low-signal exploration decays smoothly while critical decisions stay visible across long agent runs.\n"+
				"Implementation details: enforced strict JSON parsing on model summaries without silent fallback fabrication, "+
				"preserved verbatim replay for legacy ID=0 checkpoints, and collapsed archived TierP5 segments into a compact header.\n"+
				"Touched files: decay.go (SelectCompartmentTier, SolveBudgetPressure, RenderDecayedBaseline), decay_test.go.\n"+
				"Verification: executed deterministic boundary matrix assertions for slice %d across monotonicity, budget caps, and malformed inputs.",
			id, startSeq, endSeq, id,
		),
		P2: fmt.Sprintf(
			"Implemented compartment slice %d (seq %d..%d) in decay.go and decay_test.go: added importance-weighted exponential decay tiers (P1..P5), "+
				"32-step binary-search budget pressure solver, legacy ID=0 byte-identical replay, and strict JSON output validation.",
			id, startSeq, endSeq,
		),
		P3: fmt.Sprintf(
			"Added multi-resolution decay math, pressure solver, and strict parser for slice %d (seq %d..%d) in decay.go.",
			id, startSeq, endSeq,
		),
		P4: fmt.Sprintf("slice %d · decay.go: SelectCompartmentTier, SolveBudgetPressure", id),
	}
}
