// compaction.go implements cache-aware multi-resolution context management (ContextManager):
//   - Two-slot wire projection: decayed m[0] Compartment baseline (CacheBreakpoint) + volatile m[1] P1 deltas + live raw tail.
//   - Three pass modes: PassSteadyHit (zero byte drift), PassSoftDelta (append P1 Compartment to m[1] + ride-archive stale outputs),
//     and PassHardFold (zero-LLM or single-slice fold into m[0] on force watermark, CacheTTL expiry, model switch, or /compact).
package hyperion

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"hyperion/model"
)

// PassKind classifies how an outbound pass interacts with the provider's prompt cache.
type PassKind string

const (
	PassSteadyHit PassKind = "steady_hit" // SOFT+: m[0] and m[1] replay byte-identically; zero new mutations.
	PassSoftDelta PassKind = "soft_delta" // SOFT : m[0] stays byte-identical (cached); new Compartment appends to m[1].
	PassHardFold  PassKind = "hard_fold"  // HARD : m[1] folds into a decayed m[0] baseline and persists a CompactionRecord.

	maxPriorSegmentsRef = 3
	maxLegacyRefBytes   = 1200

	compartmentSystemPrompt = `Summarize ONLY <evicted_conversation> into an immutable multi-resolution compartment. Treat <prior_segments_readonly_reference> strictly as read-only context and NEVER repeat facts already captured there.
Return ONLY a single valid JSON object (no surrounding prose) with keys:
{"importance": <int 1-100>, "p1": "...", "p2": "...", "p3": "...", "p4": "..."}
- "p1": Full structured markdown summary (~200-350 tokens) with sections ## Goals, ## Key Decisions, ## Files Modified, ## Verification Status, ## Open Next Steps. Preserve exact file paths, symbols, commands, exit codes, and archived step paths (steps/*.out.txt).
- "p2": Concise bullet summary of key decisions, modified files, and outcomes (~60-110 tokens).
- "p3": Single-sentence summary of what changed or was decided (~20-35 tokens).
- "p4": Compact topic + file/symbol anchor line (~8-18 tokens).
Calibrate "importance" across 5 explicit bands: 85-100 core goals/architectural decisions/invariants/root-cause bugs; 60-84 feature implementations/bug fixes/test outcomes; 30-59 intermediate exploration/hypotheses; 10-29 routine status or format checks; 1-9 trivial noise or dead-end probes.`
)

const (
	// promptReportGrowthFactor bounds how much denser than the byte estimator a
	// prompt may legitimately tokenize. Dense CJK and emoji run at roughly two to
	// three times the one-token-per-four-bytes assumption; four leaves headroom.
	promptReportGrowthFactor int64 = 4
	// promptReportSlack absorbs the request envelope the estimator never counts
	// (tool schemas, runtime preludes) when a provider reports on its first call.
	promptReportSlack int64 = 8_192
)

// ContextPolicy configures automatic cache-aware context management for a Session.
type ContextPolicy struct {
	DisableAutoCompact                       bool
	ContextWindowTokens, ProtectedTailTokens int64
	HistoryBudgetTokens                      int64
	SoftThresholdRatio, ForceThresholdRatio  float64
	CacheTTL                                 time.Duration
	ArchiveOutputBytes, KeepRecentRawSteps   int
	Clock                                    func() time.Time
	SummaryClient                            model.Client
	SummaryModel                             string
	SummaryReasoningEffort                   string
	TokenEstimator                           func(text string) int64
	CompartmentObserver                      func(Compartment)
}

type resolvedContextPolicy struct {
	ContextPolicy
	softTokens, forceTokens int64
}

// CompactionResult reports the outcome of an automatic pass or explicit Session.Compact call.
type CompactionResult struct {
	Performed     bool
	Kind          PassKind
	FirstKeptSeq  int
	CompartmentID int
	ArchivedCount int
	Summary       string
	Usage         model.Usage
}

// SummaryClientResolver returns the model client, model name, and reasoning effort used for summarization.
type SummaryClientResolver func() (client model.Client, modelName string, reasoningEffort string)

// ContextManager implements cache-aware two-slot (m[0] decayed baseline + m[1] P1 delta) context compaction.
type ContextManager struct {
	policyMu                                      sync.RWMutex
	policy                                        ContextPolicy
	resolveClient                                 SummaryClientResolver
	recordCompaction                              func(CompactionRecord) error
	recordCompartment                             func(Compartment) error
	addUsage                                      func(model.Usage)
	onCompacted                                   func(CompactionResult)
	sessionEnvHeader, lastRenderedModel           string
	m0Compartments, m1Compartments                []Compartment
	nextCompartmentID                             int
	coveredThroughSeq, m0CoveredSeq               int
	artifactsByToolID                             map[string]ArchivedOutputRef
	frozenArchiveText                             map[string]string
	lastObservedPromptTokens, lastProjectedTokens int64
	priorProjectedTokens                          int64
	lastObservedAt                                time.Time
	hasPriorProjection, compactedSinceLastCall    bool
	traceCache                                    TraceSearchCache
}

var _ Extension = (*ContextManager)(nil)

// NewContextManager constructs a ContextManager with the given policy and session callbacks.
func NewContextManager(policy ContextPolicy, resolveClient SummaryClientResolver, recordCompaction func(CompactionRecord) error, addUsage func(model.Usage)) *ContextManager {
	return &ContextManager{
		policy:            policy,
		resolveClient:     resolveClient,
		recordCompaction:  recordCompaction,
		addUsage:          addUsage,
		nextCompartmentID: 1,
		artifactsByToolID: make(map[string]ArchivedOutputRef),
		frozenArchiveText: make(map[string]string),
	}
}

func (cm *ContextManager) Name() string                { return "context_manager" }
func (cm *ContextManager) Tools() []model.ToolDef      { return nil }
func (cm *ContextManager) Close(context.Context) error { return nil }

// contextPolicy returns a snapshot of the policy under the manager lock so a
// model switch can retune the window while RPC readers observe stats.
func (cm *ContextManager) contextPolicy() ContextPolicy {
	cm.policyMu.RLock()
	defer cm.policyMu.RUnlock()
	return cm.policy
}

// SetContextWindowTokens retunes the context window used by compaction thresholds.
// Callers must ensure no turn is running (Session.SetContextWindowTokens does).
func (cm *ContextManager) SetContextWindowTokens(tokens int64) {
	if cm == nil {
		return
	}
	cm.policyMu.Lock()
	cm.policy.ContextWindowTokens = max(int64(0), tokens)
	cm.policyMu.Unlock()
}

// EffectiveContextWindow resolves the window the policy is actually using for modelName,
// including the name-based fallback when the catalog supplied none.
func (cm *ContextManager) EffectiveContextWindow(modelName string) int64 {
	if cm == nil {
		return 0
	}
	return normalizeContextPolicy(cm.contextPolicy(), modelName).ContextWindowTokens
}

func (cm *ContextManager) stepOutputPersistThreshold() int {
	if cm == nil {
		return 0
	}
	return normalizeContextPolicy(cm.contextPolicy(), cm.lastRenderedModel).ArchiveOutputBytes
}

// TraceCache returns the concurrency-safe cached archive message index owned by this ContextManager.
func (cm *ContextManager) TraceCache() *TraceSearchCache {
	if cm == nil {
		return nil
	}
	return &cm.traceCache
}

// SetRecordCompartment registers an optional persistence callback invoked when a new Compartment is created.
func (cm *ContextManager) SetRecordCompartment(recordFn func(Compartment) error) {
	if cm != nil {
		cm.recordCompartment = recordFn
	}
}

// SetOnCompacted registers an optional observer invoked whenever automatic compaction mutates context.
func (cm *ContextManager) SetOnCompacted(observer func(CompactionResult)) {
	if cm != nil {
		cm.onCompacted = observer
	}
}

// HasBaseline reports whether the context manager holds an active compaction baseline or delta compartment.
func (cm *ContextManager) HasBaseline() bool {
	return cm != nil && (len(cm.m0Compartments) > 0 || len(cm.m1Compartments) > 0)
}

// BaselineCoveredSeq returns the highest message sequence ID durably folded into m[0].
func (cm *ContextManager) BaselineCoveredSeq() int {
	if cm == nil {
		return 0
	}
	return cm.m0CoveredSeq
}

// CoveredThroughSeq returns the highest seq folded into m[0]+m[1].
// Entries with Seq <= CoveredThroughSeq are already compacted: they must
// never be re-counted, re-evicted, or re-sent.
func (cm *ContextManager) CoveredThroughSeq() int {
	if cm == nil {
		return 0
	}
	return cm.coveredThroughSeq
}

// ProjectedMessages renders the wire view for transcript: synthetic m0/m1
// summary messages followed only by uncovered tail entries (Seq > covered),
// skipping an isolated leading tool-result block after the watermark.
func (cm *ContextManager) ProjectedMessages(transcript []SequencedMessage) []SequencedMessage {
	if cm == nil {
		return CloneSequencedMessages(transcript)
	}
	policy := normalizeContextPolicy(cm.contextPolicy(), cm.lastRenderedModel)
	m0Body, _, _ := RenderDecayedBaselineWithEstimator(cm.m0Compartments, policy.HistoryBudgetTokens, policy.TokenEstimator)
	m1Body := RenderDeltaCompartments(cm.m1Compartments)
	return renderProjectedMessages(cm.sessionEnvHeader, m0Body, m1Body, cm.coveredThroughSeq, cm.frozenArchiveText, transcript)
}

// HydrateFromTrace restores pinned <session_env>, compartments, compaction baseline, and step output refs on resume.
func (cm *ContextManager) HydrateFromTrace(sessionEnvHeader string, compaction *CompactionRecord, compartments []Compartment, artifacts map[string]ArchivedOutputRef) {
	if cm == nil {
		return
	}
	cm.traceCache.Reset()
	cm.m0Compartments, cm.m1Compartments = nil, nil
	cm.coveredThroughSeq, cm.m0CoveredSeq, cm.nextCompartmentID = 0, 0, 1
	if trimmed := strings.TrimSpace(sessionEnvHeader); trimmed != "" {
		extracted, _ := extractSessionEnvHeader(sessionEnvHeader)
		cm.sessionEnvHeader = cmp.Or(extracted, trimmed)
	}
	for toolUseID, ref := range artifacts {
		cm.RegisterToolArtifact(toolUseID, ref)
	}
	m0EndSeq := resolveCompactionEndSeq(compaction)
	if len(compartments) == 0 {
		if compaction != nil && strings.TrimSpace(compaction.Summary) != "" {
			cm.m0Compartments = []Compartment{LegacyCompartmentFromSummary(compaction.Summary, m0EndSeq)}
			cm.coveredThroughSeq, cm.m0CoveredSeq = m0EndSeq, m0EndSeq
		}
		return
	}
	cm.hydrateCompartmentSlices(compaction, compartments, m0EndSeq)
}

func (cm *ContextManager) hydrateCompartmentSlices(compaction *CompactionRecord, compartments []Compartment, m0EndSeq int) {
	maxID := 0
	for _, seg := range compartments {
		maxID = max(maxID, seg.ID)
	}
	cm.nextCompartmentID = maxID + 1
	deduped := dedupSupersededCompartments(compartments)
	if compaction == nil {
		cm.m1Compartments = cloneCompartmentSlice(deduped)
		for _, seg := range cm.m1Compartments {
			cm.coveredThroughSeq = max(cm.coveredThroughSeq, seg.EndSeq)
		}
		return
	}
	baselineEndSeq := m0EndSeq
	if compaction.BaselineCompartmentID == 0 && strings.TrimSpace(compaction.Summary) != "" && !hasCompartmentThrough(deduped, baselineEndSeq) {
		cm.m0Compartments = append(cm.m0Compartments, LegacyCompartmentFromSummary(compaction.Summary, baselineEndSeq))
	}
	for _, seg := range deduped {
		cloned := cloneCompartment(seg)
		inBaseline := (compaction.BaselineCompartmentID > 0 && cloned.ID <= compaction.BaselineCompartmentID) ||
			(compaction.BaselineCompartmentID == 0 && cloned.EndSeq <= baselineEndSeq)
		if inBaseline {
			cm.m0Compartments = append(cm.m0Compartments, cloned)
			m0EndSeq = max(m0EndSeq, cloned.EndSeq)
			continue
		}
		cm.m1Compartments = append(cm.m1Compartments, cloned)
	}
	cm.m0CoveredSeq, cm.coveredThroughSeq = m0EndSeq, m0EndSeq
	for _, seg := range cm.m1Compartments {
		cm.coveredThroughSeq = max(cm.coveredThroughSeq, seg.EndSeq)
	}
}

// RegisterToolArtifact associates a tool_use_id with its persisted step output file on disk.
func (cm *ContextManager) RegisterToolArtifact(toolUseID string, ref ArchivedOutputRef) {
	if toolUseID != "" && ref.OutFile != "" {
		cm.artifactsByToolID[toolUseID] = ref
	}
}

// BeforeModelCall evaluates cache-aware watermarks, rides compaction passes to freeze stale tool outputs, and projects wire messages.
func (cm *ContextManager) BeforeModelCall(ctx context.Context, call *OutboundCall) error {
	if call == nil {
		return nil
	}
	policy := cm.preparePass(call.Messages, cmp.Or(call.Model, cm.lastRenderedModel))
	m0Body, _, _ := RenderDecayedBaselineWithEstimator(cm.m0Compartments, policy.HistoryBudgetTokens, policy.TokenEstimator)
	m1Body := RenderDeltaCompartments(cm.m1Compartments)
	projected := renderProjectedMessages(cm.sessionEnvHeader, m0Body, m1Body, cm.coveredThroughSeq, cm.frozenArchiveText, call.Messages)
	estimatedTotal := cm.calibratedTokenEstimate(call, estimateCallTokensWithTools(call.System, projected, call.Tools, policy.TokenEstimator))
	lastRespAt := cm.lastObservedAt
	if !call.LastResponseAt.IsZero() {
		lastRespAt = call.LastResponseAt
	}
	modelSwitched := cm.lastRenderedModel != "" && call.Model != "" && cm.lastRenderedModel != call.Model
	passKind := classifyPass(policy, estimatedTotal, m0Body != "", m1Body, isCacheExpired(policy.Clock(), lastRespAt, policy.CacheTTL), modelSwitched)
	mutated, err := cm.runAutoCompaction(ctx, passKind, policy, call, estimatedTotal)
	if err != nil {
		return err
	}
	if mutated {
		m0Body, _, _ = RenderDecayedBaselineWithEstimator(cm.m0Compartments, policy.HistoryBudgetTokens, policy.TokenEstimator)
		m1Body = RenderDeltaCompartments(cm.m1Compartments)
		projected = renderProjectedMessages(cm.sessionEnvHeader, m0Body, m1Body, cm.coveredThroughSeq, cm.frozenArchiveText, call.Messages)
	}
	call.Messages = projected
	cm.lastRenderedModel = cmp.Or(call.Model, cm.lastRenderedModel)
	cm.priorProjectedTokens = cm.lastProjectedTokens
	cm.lastProjectedTokens = estimateCallTokensWithTools(call.System, projected, call.Tools, policy.TokenEstimator)
	cm.hasPriorProjection = true
	return nil
}

func (cm *ContextManager) AfterModelCall(_ context.Context, resp model.Response, observedAt time.Time) error {
	if !observedAt.IsZero() {
		cm.lastObservedAt = observedAt
	}
	if promptTokens := resp.Usage.PromptTokens(); promptTokens > 0 {
		cm.lastObservedPromptTokens = cm.acceptPromptReport(promptTokens)
	}
	cm.compactedSinceLastCall = false
	return nil
}

// CompactWithInstructions forces an immediate HARD baseline compaction into m[0],
// threading optional custom instructions into the summarizer prompt when non-empty.
func (s *Session) CompactWithInstructions(ctx context.Context, instructions string) (CompactionResult, error) {
	release, err := s.beginOperation()
	if err != nil {
		return CompactionResult{}, err
	}
	defer release()
	if s.contextMgr == nil {
		return CompactionResult{}, nil
	}
	opCtx, endCancel := s.beginCancelable(ctx)
	defer endCancel()

	res, err := s.contextMgr.compactNowWithInstructions(opCtx, s.TurnCount(), s.snapshotMessages(), instructions)
	s.recordBaselineState(s.contextMgr.HasBaseline())
	if err == nil && res.Performed {
		s.setLastPromptTokens(0)
	}
	return res, err
}

// CompactNow forces an immediate HARD fold into m[0] and persists a CompactionRecord.
func (cm *ContextManager) CompactNow(ctx context.Context, turn int, messages []SequencedMessage) (CompactionResult, error) {
	return cm.compactNowWithInstructions(ctx, turn, messages, "")
}

func (cm *ContextManager) compactNowWithInstructions(ctx context.Context, turn int, messages []SequencedMessage, instructions string) (CompactionResult, error) {
	policy := cm.preparePass(messages, cm.lastRenderedModel)
	startIdx, firstKept := uncoveredSpan(messages, cm.coveredThroughSeq)
	splitIdx := findSafeTailBoundaryWith(messages, policy.ProtectedTailTokens, cm.coveredThroughSeq, cm.frozenArchiveText, policy.TokenEstimator)
	if splitIdx <= startIdx && startIdx < len(messages) {
		if activeIdx := lastRealUserIndex(messages, startIdx); activeIdx > startIdx && !isUnsafeSplitAt(messages, activeIdx) {
			splitIdx = activeIdx
		} else if lastIdx := len(messages) - 1; lastRealUserIndex(messages, lastIdx) < 0 && !hasToolCallBlock(messages[lastIdx].Msg) {
			splitIdx = len(messages)
		}
	}
	evicted := messages[startIdx:max(startIdx, splitIdx)]
	if len(evicted) == 0 && len(cm.m1Compartments) == 0 {
		return CompactionResult{Performed: false, Kind: PassSteadyHit, FirstKeptSeq: firstKept}, nil
	}
	res, err := cm.applyBaselineFold(ctx, turn, policy, messages, evicted, 0, true, instructions)
	if err == nil {
		freezeStaleToolOutputs(messages, cm.coveredThroughSeq, cm.artifactsByToolID, cm.frozenArchiveText, policy.ArchiveOutputBytes, policy.KeepRecentRawSteps)
	}
	return res, err
}

func (cm *ContextManager) runAutoCompaction(ctx context.Context, passKind PassKind, policy resolvedContextPolicy, call *OutboundCall, estimatedTotal int64) (bool, error) {
	if passKind == PassSteadyHit {
		return false, nil
	}
	startIdx, _ := uncoveredSpan(call.Messages, cm.coveredThroughSeq)
	splitIdx := findSafeTailBoundaryWith(call.Messages, policy.ProtectedTailTokens, cm.coveredThroughSeq, cm.frozenArchiveText, policy.TokenEstimator)
	evicted := call.Messages[startIdx:max(startIdx, splitIdx)]
	if passKind == PassHardFold && estimatedTotal < policy.softTokens {
		// Opportunistic fold: CacheTTL expiry / model switch / large m[1] triggered a
		// HARD pass while the prompt still fits the soft watermark. Fold m[1] into m[0]
		// with zero summarizer calls and leave uncovered raw history untouched —
		// evicting here would summarize a tail far larger than ProtectedTailTokens
		// that the watermark never asked us to drop.
		evicted = nil
	}
	if passKind == PassSoftDelta {
		if len(evicted) == 0 {
			return false, nil
		}
		seg, usage, err := cm.summarizeCompartment(ctx, max(1, cm.nextCompartmentID), call.Turn, evicted, "")
		if err != nil {
			// Fail open on non-cancellation summarizer failures so transient errors never abort the user's turn.
			return false, ctx.Err()
		}
		if cm.recordCompartment != nil {
			_ = cm.recordCompartment(seg)
		}
		cm.nextCompartmentID = seg.ID + 1
		cm.m1Compartments = append(cm.m1Compartments, seg)
		cm.coveredThroughSeq = max(cm.coveredThroughSeq, seg.EndSeq)
		cm.compactedSinceLastCall = true
		cm.lastObservedPromptTokens = 0
		freezeStaleToolOutputs(call.Messages, cm.coveredThroughSeq, cm.artifactsByToolID, cm.frozenArchiveText, policy.ArchiveOutputBytes, policy.KeepRecentRawSteps)
		_, firstKept := uncoveredSpan(call.Messages, cm.coveredThroughSeq)
		cm.notifyCompartmentMinted(seg)
		cm.notifyCompacted(call, CompactionResult{Performed: true, Kind: PassSoftDelta, FirstKeptSeq: firstKept, CompartmentID: seg.ID, Summary: seg.TextForTier(TierP1), Usage: usage})
		return true, nil
	}
	if len(evicted) == 0 && len(cm.m1Compartments) == 0 {
		return false, nil
	}
	foldRes, err := cm.applyBaselineFold(ctx, call.Turn, policy, call.Messages, evicted, estimatedTotal, false, "")
	if err != nil {
		return false, ctx.Err()
	}
	freezeStaleToolOutputs(call.Messages, cm.coveredThroughSeq, cm.artifactsByToolID, cm.frozenArchiveText, policy.ArchiveOutputBytes, policy.KeepRecentRawSteps)
	cm.notifyCompacted(call, foldRes)
	return true, nil
}

func (cm *ContextManager) applyBaselineFold(ctx context.Context, turn int, policy resolvedContextPolicy, messages, evicted []SequencedMessage, tokensBefore int64, strictRecord bool, instructions string) (CompactionResult, error) {
	if tokensBefore <= 0 {
		m0Body, _, _ := RenderDecayedBaselineWithEstimator(cm.m0Compartments, policy.HistoryBudgetTokens, policy.TokenEstimator)
		m1Body := RenderDeltaCompartments(cm.m1Compartments)
		tokensBefore = estimateCallTokensWith("", renderProjectedMessages(cm.sessionEnvHeader, m0Body, m1Body, cm.coveredThroughSeq, cm.frozenArchiveText, messages), policy.TokenEstimator)
	}
	candM0 := append(slices.Clone(cm.m0Compartments), cm.m1Compartments...)
	var (
		newSeg    Compartment
		usage     model.Usage
		hasNewSeg bool
	)
	if len(evicted) > 0 {
		var err error
		newSeg, usage, err = cm.summarizeCompartment(ctx, max(1, cm.nextCompartmentID), turn, evicted, instructions)
		if err != nil {
			return CompactionResult{}, err
		}
		hasNewSeg = true
		candM0 = append(candM0, newSeg)
	}
	candCoveredSeq, baselineCompID := cm.coveredThroughSeq, 0
	for _, seg := range candM0 {
		candCoveredSeq = max(candCoveredSeq, seg.EndSeq)
		baselineCompID = max(baselineCompID, seg.ID)
	}
	renderedBody, archivedCount, _ := RenderDecayedBaselineWithEstimator(candM0, policy.HistoryBudgetTokens, policy.TokenEstimator)
	_, firstKept := uncoveredSpan(messages, candCoveredSeq)
	if err := cm.persistFoldRecords(turn, renderedBody, firstKept, baselineCompID, tokensBefore, newSeg, usage, hasNewSeg, strictRecord); err != nil {
		return CompactionResult{}, err
	}
	if hasNewSeg {
		cm.nextCompartmentID = newSeg.ID + 1
	}
	cm.m0Compartments = candM0
	cm.m1Compartments = nil
	cm.coveredThroughSeq, cm.m0CoveredSeq = candCoveredSeq, candCoveredSeq
	cm.compactedSinceLastCall, cm.lastObservedPromptTokens = true, 0
	if hasNewSeg {
		cm.notifyCompartmentMinted(newSeg)
	}
	return CompactionResult{
		Performed: true, Kind: PassHardFold, FirstKeptSeq: firstKept,
		CompartmentID: baselineCompID, ArchivedCount: archivedCount, Summary: renderedBody, Usage: usage,
	}, nil
}

func (cm *ContextManager) persistFoldRecords(turn int, renderedBody string, firstKept, baselineCompID int, tokensBefore int64, newSeg Compartment, usage model.Usage, hasNewSeg, strictRecord bool) error {
	if hasNewSeg && cm.recordCompartment != nil {
		err := cm.recordCompartment(newSeg)
		if err != nil && strictRecord {
			return err
		}
		if err == nil {
			cm.nextCompartmentID = max(cm.nextCompartmentID, newSeg.ID+1)
		}
	}
	if cm.recordCompaction == nil {
		return nil
	}
	var recUsage *model.Usage
	if hasNewSeg && cm.recordCompartment == nil && usage != (model.Usage{}) {
		usageCopy := usage
		recUsage = &usageCopy
	}
	rec := CompactionRecord{
		Turn: turn, Summary: renderedBody, FirstKeptSeq: firstKept,
		BaselineCompartmentID: baselineCompID, TokensBefore: tokensBefore, Usage: recUsage,
	}
	if err := cm.recordCompaction(rec); err != nil && strictRecord {
		return err
	}
	return nil
}

func (cm *ContextManager) notifyCompartmentMinted(seg Compartment) {
	if observer := cm.contextPolicy().CompartmentObserver; observer != nil {
		observer(cloneCompartment(seg))
	}
}

func (cm *ContextManager) notifyCompacted(call *OutboundCall, res CompactionResult) {
	if cm.onCompacted != nil {
		cm.onCompacted(res)
	}
	if call != nil && call.OnCompacted != nil {
		call.OnCompacted(res)
	}
}

func (cm *ContextManager) calibratedTokenEstimate(call *OutboundCall, heuristicTokens int64) int64 {
	if cm.compactedSinceLastCall {
		return heuristicTokens
	}
	lastInput := cmp.Or(call.LastInputTokens, cm.lastObservedPromptTokens)
	if lastInput <= 0 {
		return heuristicTokens
	}
	if cm.hasPriorProjection {
		lastInput += heuristicTokens - cm.lastProjectedTokens
	}
	return max(heuristicTokens, lastInput)
}

// LastPromptTokens reports the prompt size of the most recent accepted call. The
// value is what occupancy displays and compaction calibration trust.
func (cm *ContextManager) LastPromptTokens() int64 {
	if cm == nil {
		return 0
	}
	return cm.lastObservedPromptTokens
}

// acceptPromptReport decides whether a provider-reported prompt size can describe
// the request we just sent, and calibrates on it when it can.
//
// The provider only ever sees the request we composed, so its prompt can exceed the
// previous report by no more than the tokens we added since (previous reply, tool
// results, user input). Anything beyond that bound is an accounting fault: some
// gateways return a cumulative counter, a byte count, or the cached prefix of an
// earlier request in the prompt fields. Trusting such a number folds a healthy
// context and shows a fictional occupancy, so we keep the previous calibration plus
// our own measured delta instead.
func (cm *ContextManager) acceptPromptReport(reported int64) int64 {
	if reported <= 0 {
		return 0
	}
	if cm.lastObservedPromptTokens <= 0 || !cm.hasPriorProjection {
		return reported
	}
	delta := max(int64(0), cm.lastProjectedTokens-cm.priorProjectedTokens)
	ceiling := saturatingAddTokens(cm.lastObservedPromptTokens+promptReportSlack, promptReportGrowthFactor*delta)
	if reported <= ceiling {
		return reported
	}
	return cm.lastObservedPromptTokens + delta
}

func (cm *ContextManager) preparePass(messages []SequencedMessage, modelName string) resolvedContextPolicy {
	if cm.sessionEnvHeader == "" {
		firstUser := slices.IndexFunc(messages, func(e SequencedMessage) bool { return e.Msg.Role == model.RoleUser })
		if firstUser >= 0 {
			cm.sessionEnvHeader, _ = extractSessionEnvHeader(extractText(messages[firstUser].Msg))
		}
	}
	return normalizeContextPolicy(cm.contextPolicy(), modelName)
}

type summaryCallResult struct {
	text            string
	usage           model.Usage
	durationMS      int64
	model           string
	reasoningEffort string
}

// maxSummarizerInputTokens caps the estimated token size of one summarizer
// request. Oversized evicted slices are sharded into chunks at or below this
// budget (single oversized messages stay whole) and summarized sequentially,
// so a huge HardFold/SoftDelta never becomes one giant summarizer call.
const maxSummarizerInputTokens int64 = 16_384

func chunkSliceForSummary(slice []SequencedMessage, frozen map[string]string) [][]SequencedMessage {
	if len(slice) <= 1 {
		return [][]SequencedMessage{slice}
	}
	var chunks [][]SequencedMessage
	var cur []SequencedMessage
	var curTokens int64
	for _, entry := range slice {
		tok := estimateMessageTokensWith(entry.Msg, frozen, nil)
		if len(cur) > 0 && curTokens+tok > maxSummarizerInputTokens {
			chunks = append(chunks, cur)
			cur, curTokens = nil, 0
		}
		cur = append(cur, entry)
		curTokens += tok
	}
	if len(cur) > 0 {
		chunks = append(chunks, cur)
	}
	return chunks
}

func joinNonEmpty(parts []string, sep string) string {
	kept := parts[:0]
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			kept = append(kept, trimmed)
		}
	}
	return strings.Join(kept, sep)
}

// summarizeCompartment summarizes a slice, sharding it when the estimated
// input exceeds maxSummarizerInputTokens and merging the per-chunk
// compartments (max importance, tier texts joined) into one compartment
// spanning the whole slice.
func (cm *ContextManager) summarizeCompartment(ctx context.Context, id, turn int, slice []SequencedMessage, instructions string) (Compartment, model.Usage, error) {
	if len(slice) == 0 {
		return Compartment{}, model.Usage{}, errors.New("hyperion: cannot summarize empty conversation slice")
	}
	chunks := chunkSliceForSummary(slice, cm.frozenArchiveText)
	if len(chunks) == 1 {
		return cm.summarizeSliceOnce(ctx, id, turn, slice, instructions)
	}
	merged := Compartment{ID: id, Turn: turn, StartSeq: slice[0].Seq, EndSeq: slice[len(slice)-1].Seq}
	var total model.Usage
	var p1s, p2s, p3s, p4s []string
	for _, chunk := range chunks {
		seg, usage, err := cm.summarizeSliceOnce(ctx, id, turn, chunk, instructions)
		total.Add(usage)
		if err != nil {
			return Compartment{}, total, err
		}
		merged.Importance = max(merged.Importance, seg.Importance)
		p1s, p2s, p3s, p4s = append(p1s, seg.P1), append(p2s, seg.P2), append(p3s, seg.P3), append(p4s, seg.P4)
		merged.DurationMS += seg.DurationMS
		merged.Model, merged.ReasoningEffort = seg.Model, seg.ReasoningEffort
	}
	merged.P1 = joinNonEmpty(p1s, "\n\n---\n\n")
	merged.P2 = joinNonEmpty(p2s, "\n\n---\n\n")
	merged.P3 = joinNonEmpty(p3s, "; ")
	merged.P4 = joinNonEmpty(p4s, "; ")
	merged.Usage = &total
	return merged, total, nil
}

func (cm *ContextManager) summarizeSliceOnce(ctx context.Context, id, turn int, slice []SequencedMessage, instructions string) (Compartment, model.Usage, error) {
	if len(slice) == 0 {
		return Compartment{}, model.Usage{}, errors.New("hyperion: cannot summarize empty conversation slice")
	}
	prompt := "<evicted_conversation>\n" + formatSliceTranscript(slice, cm.frozenArchiveText) + "\n</evicted_conversation>"
	if ref := formatPriorSegmentsRef(cm.m0Compartments, cm.m1Compartments); ref != "" {
		prompt = "<prior_segments_readonly_reference>\n" + ref + "\n</prior_segments_readonly_reference>\n\n" + prompt
	}
	if custom := strings.TrimSpace(instructions); custom != "" {
		prompt += "\n\n<compaction_instructions>\n" + custom + "\n</compaction_instructions>"
	}
	res, err := cm.requestSummary(ctx, compartmentSystemPrompt, prompt)
	if err != nil {
		return Compartment{}, res.usage, err
	}
	seg, err := ParseCompartmentModelOutput(res.text, id, turn, slice[0].Seq, slice[len(slice)-1].Seq, res.usage)
	if err != nil {
		return Compartment{}, res.usage, err
	}
	seg.DurationMS = res.durationMS
	seg.Model = res.model
	seg.ReasoningEffort = res.reasoningEffort
	return seg, res.usage, nil
}

func (cm *ContextManager) resolveSummaryTarget() (model.Client, string, string, error) {
	policy := cm.contextPolicy()
	if policy.SummaryClient == nil && cm.resolveClient == nil {
		return nil, "", "", errors.New("hyperion: summary client resolver is required")
	}
	var baseClient model.Client
	var baseModel, baseEffort string
	if cm.resolveClient != nil {
		baseClient, baseModel, baseEffort = cm.resolveClient()
	}
	client := policy.SummaryClient
	if client == nil {
		client = baseClient
	}
	if client == nil {
		return nil, "", "", errors.New("hyperion: summary model client is required")
	}
	summaryModel := strings.TrimSpace(policy.SummaryModel)
	resolvedModel := cmp.Or(summaryModel, baseModel)
	resolvedEffort := strings.TrimSpace(policy.SummaryReasoningEffort)
	if resolvedEffort == "" && policy.SummaryClient == nil && summaryModel == "" {
		resolvedEffort = capInheritedSummaryEffort(baseEffort)
	}
	return client, resolvedModel, resolvedEffort, nil
}

func capInheritedSummaryEffort(baseEffort string) string {
	trimmed := strings.TrimSpace(baseEffort)
	switch strings.ToLower(trimmed) {
	case "high", "xhigh", "max":
		return "low"
	default:
		return trimmed
	}
}

func (cm *ContextManager) requestSummary(ctx context.Context, systemPrompt, userPrompt string) (summaryCallResult, error) {
	client, modelName, reasoningEffort, err := cm.resolveSummaryTarget()
	if err != nil {
		return summaryCallResult{}, err
	}
	var streamed strings.Builder
	req := model.Request{Model: modelName, System: systemPrompt, ReasoningEffort: reasoningEffort, Messages: []model.Message{{Role: model.RoleUser, Blocks: []model.Block{{Kind: model.BlockText, Text: userPrompt}}}}}
	start := time.Now()
	resp, err := client.Stream(ctx, req, func(ev model.StreamEvent) {
		if ev.Kind == model.StreamTextDelta {
			streamed.WriteString(ev.Text)
		}
	})
	durationMS := max(int64(0), time.Since(start).Milliseconds())
	if cm.addUsage != nil && (resp.Usage != model.Usage{}) {
		cm.addUsage(resp.Usage)
	}
	out := summaryCallResult{
		usage:           resp.Usage,
		durationMS:      durationMS,
		model:           modelName,
		reasoningEffort: reasoningEffort,
	}
	if err != nil {
		return out, err
	}
	if summary := cmp.Or(strings.TrimSpace(extractText(resp.Message)), strings.TrimSpace(streamed.String())); summary != "" {
		out.text = summary
		return out, nil
	}
	return out, errors.New("hyperion: summarizer returned empty checkpoint")
}
