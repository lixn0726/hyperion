package hyperion

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"hyperion/model"
)

// DecayTier selects which resolution of an immutable Compartment renders into m[0].
type DecayTier uint8

const (
	TierP1 DecayTier = 1 // Full structured summary (~250-400 tokens)
	TierP2 DecayTier = 2 // Concise key decisions & touched files (~80-120 tokens)
	TierP3 DecayTier = 3 // Single-sentence summary (~25-40 tokens)
	TierP4 DecayTier = 4 // Topic + file/symbol anchor line (~10-20 tokens)
	TierP5 DecayTier = 5 // Archived out of m[0]; collapsed into single footer/header notice
)

const (
	decayHalfLifeAt50            = 24.0
	decayDoublingPoints          = 25.0
	decayPressureFloor           = 0.1
	decayBoundaryZ1              = 0.201
	decayBoundaryZ2              = 0.729
	decayBoundaryZ3              = 1.322
	decayBoundaryZ4              = 2.587
	defaultCompartmentImportance = 50
	legacyCompartmentImportance  = 80
	maxBudgetSolverPressure      = 1_048_576.0
	budgetSolverIterations       = 32
	solverStackLayoutCap         = 128
	compartmentHeaderFixedBytes  = len("### [C") + len(" · seq ") + len("..") + len(" · P1]\n")
	archiveNoticeFixedBytes      = len("[") + len(" older history segment(s) archived (") + len(") — call search_history to recall full details]")
)

const (
	// Search-history tool results are re-derivable (the same query/ref can be
	// re-run), unlike run_code step outputs pinned to disk. Large ones therefore
	// decay much faster than step outputs: once a result is at least this many
	// bytes and at least searchHistoryDecayKeepRecentSteps tool steps old, it
	// folds to a short stub (see freezeStaleToolOutputs in context_wire.go).
	// The most recent searchHistoryDecayKeepRecentSteps results stay verbatim.
	searchHistoryDecayMinBytes        = 1024
	searchHistoryDecayKeepRecentSteps = 2
)

// searchHistoryResultStub renders the decayed form of an old search_history
// result: byte count plus its first (ref-bearing) line so the model can
// re-run the lookup instead of carrying the full payload in context.
func searchHistoryResultStub(text string) string {
	firstLine := text
	if idx := strings.IndexByte(text, '\n'); idx >= 0 {
		firstLine = text[:idx]
	}
	firstLine = strings.TrimSpace(firstLine)
	if len(firstLine) > 160 {
		firstLine, _ = truncateUTF8(firstLine, 160)
	}
	return fmt.Sprintf("[search_history result decayed (%d bytes): %s — re-run search_history with this ref/query to recall full text]", len(text), firstLine)
}

// Compartment captures an immutable multi-resolution summary of a contiguous raw
// conversation slice [StartSeq, EndSeq]. Once created, its text tiers and
// importance never mutate; only its rendered DecayTier shifts deterministically.
type Compartment struct {
	ID              int          `json:"id"`
	Turn            int          `json:"turn,omitempty"`
	StartSeq        int          `json:"start_seq"`
	EndSeq          int          `json:"end_seq"`
	Importance      int          `json:"importance"`
	P1              string       `json:"p1"`
	P2              string       `json:"p2"`
	P3              string       `json:"p3"`
	P4              string       `json:"p4"`
	Usage           *model.Usage `json:"usage,omitempty"`
	DurationMS      int64        `json:"duration_ms,omitempty"`
	Model           string       `json:"model,omitempty"`
	ReasoningEffort string       `json:"reasoning_effort,omitempty"`
}

type compartmentByteLayout struct {
	id         int
	importance int
	tierBytes  [4]int
}

// SelectCompartmentTier maps segment age, importance, and budget pressure to a rendering tier.
func SelectCompartmentTier(ageFromNewest int, importance int, budgetPressure float64) DecayTier {
	age := max(ageFromNewest, 0)
	if age == 0 {
		return TierP1
	}
	clampedImp := min(100, max(1, importance))
	pressure := decayPressureFloor
	if budgetPressure > decayPressureFloor {
		pressure = budgetPressure
	}
	halfLife := (decayHalfLifeAt50 * math.Pow(2.0, float64(clampedImp-50)/decayDoublingPoints)) / pressure
	z := float64(age) / halfLife
	switch {
	case z < decayBoundaryZ1:
		return TierP1
	case z < decayBoundaryZ2:
		return TierP2
	case z < decayBoundaryZ3:
		return TierP3
	case z < decayBoundaryZ4:
		return TierP4
	default:
		return TierP5
	}
}

// TextForTier formats a compartment at the requested DecayTier.
func (c Compartment) TextForTier(tier DecayTier) string {
	if tier >= TierP5 {
		return ""
	}
	if c.ID == 0 {
		return strings.TrimSpace(c.P1)
	}
	resolvedTier := max(tier, TierP1)
	body := strings.TrimSpace([4]string{c.P1, c.P2, c.P3, c.P4}[resolvedTier-1])
	return fmt.Sprintf("### [C%d · seq %d..%d · P%d]\n%s", c.ID, c.StartSeq, c.EndSeq, resolvedTier, body)
}

// LegacyCompartmentFromSummary wraps a pre-compartment compaction summary for byte-identical replay.
func LegacyCompartmentFromSummary(summary string, endSeq int) Compartment {
	trimmed := strings.TrimSpace(summary)
	return Compartment{
		ID: 0, StartSeq: 1, EndSeq: max(0, endSeq), Importance: legacyCompartmentImportance,
		P1: trimmed, P2: trimmed, P3: trimmed, P4: trimmed,
	}
}

// SolveBudgetPressure solves the minimum pressure >= 1.0 fitting historyBudgetTokens (or hitting the P5 floor).
func SolveBudgetPressure(compartments []Compartment, historyBudgetTokens int64) float64 {
	return SolveBudgetPressureWithEstimator(compartments, historyBudgetTokens, nil)
}

// SolveBudgetPressureWithEstimator solves budget pressure using zero string allocations when estimator is nil,
// or evaluates candidate pressures via the custom estimator when non-nil.
func SolveBudgetPressureWithEstimator(compartments []Compartment, historyBudgetTokens int64, estimator func(string) int64) float64 {
	if len(compartments) <= 1 || historyBudgetTokens <= 0 {
		return 1.0
	}
	var stackLayouts [solverStackLayoutCap]compartmentByteLayout
	var layouts []compartmentByteLayout
	if estimator == nil {
		layouts = stackLayouts[:min(len(compartments), len(stackLayouts))]
		if len(compartments) > len(stackLayouts) {
			layouts = make([]compartmentByteLayout, len(compartments))
		}
		for idx, comp := range compartments {
			layouts[idx] = buildCompartmentByteLayout(comp)
		}
	}

	if tokensAtOne, _ := evaluateBaselineAtPressure(compartments, layouts, 1.0, estimator); tokensAtOne <= historyBudgetTokens {
		return 1.0
	}

	olderCount := len(compartments) - 1
	upper := 2.0
	upperTokens, upperArchived := evaluateBaselineAtPressure(compartments, layouts, upper, estimator)
	for upper < maxBudgetSolverPressure && upperTokens > historyBudgetTokens && upperArchived < olderCount {
		upper = min(upper*2.0, maxBudgetSolverPressure)
		upperTokens, upperArchived = evaluateBaselineAtPressure(compartments, layouts, upper, estimator)
	}

	low, high := 1.0, upper
	for range budgetSolverIterations {
		mid := low + (high-low)/2.0
		midTokens, midArchived := evaluateBaselineAtPressure(compartments, layouts, mid, estimator)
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

// ComputeCompartmentTiers solves global budget pressure and maps each compartment ID to its DecayTier.
func ComputeCompartmentTiers(compartments []Compartment, historyBudgetTokens int64) (tiers map[int]DecayTier, pressure float64) {
	return ComputeCompartmentTiersWithEstimator(compartments, historyBudgetTokens, nil)
}

// ComputeCompartmentTiersWithEstimator solves budget pressure with an optional custom token estimator.
func ComputeCompartmentTiersWithEstimator(compartments []Compartment, historyBudgetTokens int64, estimator func(string) int64) (tiers map[int]DecayTier, pressure float64) {
	pressure = SolveBudgetPressureWithEstimator(compartments, historyBudgetTokens, estimator)
	tiers = make(map[int]DecayTier, len(compartments))
	newestIdx := len(compartments) - 1
	for idx, comp := range compartments {
		tiers[comp.ID] = SelectCompartmentTier(newestIdx-idx, comp.Importance, pressure)
	}
	return tiers, pressure
}

// RenderDecayedBaseline renders all compartments under historyBudgetTokens with a collapsed archive header.
func RenderDecayedBaseline(compartments []Compartment, historyBudgetTokens int64) (renderedBody string, archivedCount int, pressure float64) {
	return RenderDecayedBaselineWithEstimator(compartments, historyBudgetTokens, nil)
}

// RenderDecayedBaselineWithEstimator solves pressure once and renders the decayed baseline string once.
func RenderDecayedBaselineWithEstimator(compartments []Compartment, historyBudgetTokens int64, estimator func(string) int64) (renderedBody string, archivedCount int, pressure float64) {
	if len(compartments) == 0 {
		return "", 0, 1.0
	}
	pressure = SolveBudgetPressureWithEstimator(compartments, historyBudgetTokens, estimator)
	renderedBody, archivedCount = renderBaselineAtPressure(compartments, pressure)
	return renderedBody, archivedCount, pressure
}

// RenderDeltaCompartments renders newly compacted compartments at full TierP1 fidelity.
func RenderDeltaCompartments(compartments []Compartment) string {
	sections := make([]string, 0, len(compartments))
	for _, comp := range compartments {
		if rendered := comp.TextForTier(TierP1); rendered != "" {
			sections = append(sections, rendered)
		}
	}
	return strings.Join(sections, "\n\n---\n\n")
}

// ParseCompartmentModelOutput decodes and strictly validates a model-produced JSON compartment summary.
func ParseCompartmentModelOutput(raw string, id, turn, startSeq, endSeq int, usage model.Usage) (Compartment, error) {
	jsonSlice, err := extractJSONObjectSlice(raw)
	if err != nil {
		return Compartment{}, err
	}
	var payload struct {
		Importance *int   `json:"importance"`
		P1         string `json:"p1"`
		P2         string `json:"p2"`
		P3         string `json:"p3"`
		P4         string `json:"p4"`
	}
	if err := json.Unmarshal([]byte(jsonSlice), &payload); err != nil {
		return Compartment{}, fmt.Errorf("parse compartment JSON: %w", err)
	}

	p1, p2 := strings.TrimSpace(payload.P1), strings.TrimSpace(payload.P2)
	p3, p4 := strings.TrimSpace(payload.P3), strings.TrimSpace(payload.P4)
	if p1 == "" || p2 == "" || p3 == "" || p4 == "" {
		return Compartment{}, errors.New("compartment output requires non-empty p1, p2, p3, and p4 text")
	}

	importance := defaultCompartmentImportance
	if payload.Importance != nil {
		importance = min(100, max(1, *payload.Importance))
	}
	var recordedUsage *model.Usage
	if usage != (model.Usage{}) {
		usageCopy := usage
		recordedUsage = &usageCopy
	}
	return Compartment{
		ID: id, Turn: turn, StartSeq: startSeq, EndSeq: endSeq,
		Importance: importance, P1: p1, P2: p2, P3: p3, P4: p4, Usage: recordedUsage,
	}, nil
}

func estimateBaselineTokens(renderedText string) int64 { return defaultTokenEstimate(renderedText) }

func buildCompartmentByteLayout(comp Compartment) compartmentByteLayout {
	if comp.ID == 0 {
		trimmedLen := len(strings.TrimSpace(comp.P1))
		return compartmentByteLayout{id: 0, importance: comp.Importance, tierBytes: [4]int{trimmedLen, trimmedLen, trimmedLen, trimmedLen}}
	}
	headerBytes := compartmentHeaderFixedBytes + decimalByteLen(comp.ID) + decimalByteLen(comp.StartSeq) + decimalByteLen(comp.EndSeq)
	return compartmentByteLayout{
		id:         comp.ID,
		importance: comp.Importance,
		tierBytes: [4]int{
			headerBytes + len(strings.TrimSpace(comp.P1)),
			headerBytes + len(strings.TrimSpace(comp.P2)),
			headerBytes + len(strings.TrimSpace(comp.P3)),
			headerBytes + len(strings.TrimSpace(comp.P4)),
		},
	}
}

func evaluateBaselineAtPressure(compartments []Compartment, layouts []compartmentByteLayout, pressure float64, estimator func(string) int64) (int64, int) {
	if estimator == nil {
		totalBytes, archivedCount := measureBaselineBytesAtPressure(layouts, pressure)
		return int64((totalBytes + 3) / 4), archivedCount
	}
	renderedBody, archivedCount := renderBaselineAtPressure(compartments, pressure)
	return estimateTokensWith(renderedBody, estimator), archivedCount
}

func measureBaselineBytesAtPressure(layouts []compartmentByteLayout, pressure float64) (int, int) {
	newestIdx := len(layouts) - 1
	sectionBytes, sectionCount := 0, 0
	archivedCount, archivedRunsBytes := 0, 0
	runStart, runEnd := 0, 0
	for idx, layout := range layouts {
		tier := SelectCompartmentTier(newestIdx-idx, layout.importance, pressure)
		if tier >= TierP5 {
			archivedCount, archivedRunsBytes, runStart, runEnd = extendArchivedRunBytes(
				archivedCount, archivedRunsBytes, runStart, runEnd, layout.id,
			)
			continue
		}
		if bodyBytes := layout.tierBytes[max(tier, TierP1)-1]; bodyBytes > 0 {
			if sectionCount > 0 {
				sectionBytes += 2
			}
			sectionBytes += bodyBytes
			sectionCount++
		}
	}
	if archivedCount == 0 {
		return sectionBytes, 0
	}
	archivedRunsBytes += archivedRunSpanBytes(runStart, runEnd)
	noticeBytes := archiveNoticeFixedBytes + decimalByteLen(archivedCount) + archivedRunsBytes
	if sectionCount == 0 {
		return noticeBytes, archivedCount
	}
	return noticeBytes + 2 + sectionBytes, archivedCount
}

func extendArchivedRunBytes(archivedCount, archivedRunsBytes, runStart, runEnd, nextID int) (int, int, int, int) {
	if archivedCount == 0 {
		return 1, 0, nextID, nextID
	}
	if nextID == runEnd+1 {
		return archivedCount + 1, archivedRunsBytes, runStart, nextID
	}
	archivedRunsBytes += archivedRunSpanBytes(runStart, runEnd) + 2
	return archivedCount + 1, archivedRunsBytes, nextID, nextID
}

func archivedRunSpanBytes(startID, endID int) int {
	if startID == endID {
		return 1 + decimalByteLen(startID)
	}
	return 1 + decimalByteLen(startID) + 3 + decimalByteLen(endID)
}

func decimalByteLen(val int) int {
	if val == 0 {
		return 1
	}
	digits := 0
	if val < 0 {
		digits = 1
		for val != 0 {
			digits++
			val /= 10
		}
		return digits
	}
	for val > 0 {
		digits++
		val /= 10
	}
	return digits
}

func renderBaselineAtPressure(compartments []Compartment, pressure float64) (string, int) {
	newestIdx := len(compartments) - 1
	var archivedIDs []int
	sections := make([]string, 0, len(compartments))
	for idx, comp := range compartments {
		tier := SelectCompartmentTier(newestIdx-idx, comp.Importance, pressure)
		if tier >= TierP5 {
			archivedIDs = append(archivedIDs, comp.ID)
			continue
		}
		if rendered := comp.TextForTier(tier); rendered != "" {
			sections = append(sections, rendered)
		}
	}

	entries := make([]string, 0, len(sections)+1)
	if len(archivedIDs) > 0 {
		notice := fmt.Sprintf("[%d older history segment(s) archived (%s) — call search_history to recall full details]",
			len(archivedIDs), formatArchivedIDSummary(archivedIDs))
		entries = append(entries, notice)
	}
	entries = append(entries, sections...)
	return strings.Join(entries, "\n\n"), len(archivedIDs)
}

func formatArchivedIDSummary(archivedIDs []int) string {
	if len(archivedIDs) == 0 {
		return ""
	}
	var runs []string
	appendRun := func(startID, endID int) {
		if startID == endID {
			runs = append(runs, fmt.Sprintf("C%d", startID))
			return
		}
		runs = append(runs, fmt.Sprintf("C%d..C%d", startID, endID))
	}
	runStart, runEnd := archivedIDs[0], archivedIDs[0]
	for _, id := range archivedIDs[1:] {
		if id == runEnd+1 {
			runEnd = id
			continue
		}
		appendRun(runStart, runEnd)
		runStart, runEnd = id, id
	}
	appendRun(runStart, runEnd)
	return strings.Join(runs, ", ")
}

func extractJSONObjectSlice(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("compartment model output is empty")
	}
	if !strings.HasPrefix(trimmed, "{") {
		trimmed = stripOuterCodeFence(trimmed)
	}
	firstBrace := strings.IndexByte(trimmed, '{')
	lastBrace := strings.LastIndexByte(trimmed, '}')
	if firstBrace < 0 || lastBrace < firstBrace {
		return "", errors.New("compartment model output does not contain a JSON object")
	}
	return trimmed[firstBrace : lastBrace+1], nil
}

func stripOuterCodeFence(text string) string {
	openIdx := strings.Index(text, "```")
	if openIdx < 0 {
		return text
	}
	afterOpen := text[openIdx+3:]
	closeIdx := strings.LastIndex(afterOpen, "```")
	if closeIdx < 0 {
		return text
	}
	fencedBody := afterOpen[:closeIdx]
	if nl := strings.IndexByte(fencedBody, '\n'); nl >= 0 && !strings.Contains(fencedBody[:nl], "{") {
		fencedBody = fencedBody[nl+1:]
	}
	return strings.TrimSpace(fencedBody)
}

func resolveCompactionEndSeq(compaction *CompactionRecord) int {
	if compaction == nil {
		return 0
	}
	endSeq := compaction.Seq
	if compaction.FirstKeptSeq > 0 && (compaction.Seq <= 0 || compaction.FirstKeptSeq < compaction.Seq) {
		endSeq = compaction.FirstKeptSeq - 1
	}
	return endSeq
}

func hasCompartmentThrough(compartments []Compartment, endSeq int) bool {
	return slices.ContainsFunc(compartments, func(seg Compartment) bool { return seg.EndSeq <= endSeq })
}

func dedupSupersededCompartments(compartments []Compartment) []Compartment {
	if len(compartments) <= 1 {
		return compartments
	}
	kept := make([]Compartment, 0, len(compartments))
	for i, seg := range compartments {
		superseded := slices.ContainsFunc(compartments[i+1:], func(later Compartment) bool {
			return later.ID == seg.ID || (seg.StartSeq > 0 && later.StartSeq <= seg.StartSeq && later.EndSeq >= seg.EndSeq)
		})
		if !superseded {
			kept = append(kept, seg)
		}
	}
	return kept
}

func cloneCompartment(seg Compartment) Compartment {
	if seg.Usage != nil {
		usageCopy := *seg.Usage
		seg.Usage = &usageCopy
	}
	return seg
}

func cloneCompartmentSlice(src []Compartment) []Compartment {
	if len(src) == 0 {
		return nil
	}
	cloned := make([]Compartment, len(src))
	for i, seg := range src {
		cloned[i] = cloneCompartment(seg)
	}
	return cloned
}

func formatPriorSegmentsRef(m0, m1 []Compartment) string {
	combined := append(slices.Clone(m0), m1...)
	if len(combined) > maxPriorSegmentsRef {
		combined = combined[len(combined)-maxPriorSegmentsRef:]
	}
	sections := make([]string, 0, len(combined))
	for _, seg := range combined {
		body := cmp.Or(strings.TrimSpace(seg.P2), strings.TrimSpace(seg.P1))
		if body == "" {
			continue
		}
		if seg.ID == 0 {
			truncated, _ := truncateUTF8(body, maxLegacyRefBytes)
			sections = append(sections, fmt.Sprintf("[checkpoint seq 1..%d]\n%s", seg.EndSeq, strings.TrimSpace(truncated)))
			continue
		}
		sections = append(sections, fmt.Sprintf("[C%d seq %d..%d]\n%s", seg.ID, seg.StartSeq, seg.EndSeq, body))
	}
	return strings.Join(sections, "\n\n")
}
