// compaction.go implements cache-aware multi-resolution context management (ContextManager):
//   - Two-slot wire projection: decayed m[0] Compartment baseline (CacheBreakpoint) + volatile m[1] P1 deltas + live raw tail.
//   - Three pass modes: PassSteadyHit (zero byte drift), PassSoftDelta (append P1 Compartment to m[1] + ride-archive stale outputs),
//     and PassHardFold (zero-LLM or single-slice fold into m[0] on force watermark, CacheTTL expiry, model switch, or /compact).
package hydrion

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"hydrion/model"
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
	estimatedTotal := cm.calibratedTokenEstimate(call, estimateCallTokensWith(call.System, projected, policy.TokenEstimator))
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
	cm.lastProjectedTokens = estimateCallTokensWith(call.System, projected, policy.TokenEstimator)
	cm.hasPriorProjection = true
	return nil
}

func (cm *ContextManager) AfterModelCall(_ context.Context, resp model.Response, observedAt time.Time) error {
	if !observedAt.IsZero() {
		cm.lastObservedAt = observedAt
	}
	if promptTokens := resp.Usage.PromptTokens(); promptTokens > 0 {
		cm.lastObservedPromptTokens = promptTokens
	}
	cm.compactedSinceLastCall = false
	return nil
}

// CompactNow forces an immediate HARD fold into m[0] and persists a CompactionRecord.
func (cm *ContextManager) CompactNow(ctx context.Context, turn int, messages []SequencedMessage) (CompactionResult, error) {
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
	res, err := cm.applyBaselineFold(ctx, turn, policy, messages, evicted, 0, true)
	if err == nil {
		freezeStaleToolOutputs(messages, cm.coveredThroughSeq, cm.artifactsByToolID, cm.frozenArchiveText, policy.ArchiveOutputBytes, policy.KeepRecentRawSteps)
	}
	return res, err
}

// BuildHistorySearchInput constructs visibility-filtered inputs for the search_history tool.
func (cm *ContextManager) BuildHistorySearchInput(
	query string,
	limit int,
	traceFile string,
	traceDir string,
	liveMessages []SequencedMessage,
	archivedMessages []SequencedMessage,
) HistorySearchInput {
	if cm == nil {
		return HistorySearchInput{Query: query, Limit: limit, TraceFile: traceFile, TraceDir: traceDir}
	}
	policy := normalizeContextPolicy(cm.policy, cm.lastRenderedModel)
	activeTiers, _ := ComputeCompartmentTiersWithEstimator(cm.m0Compartments, policy.HistoryBudgetTokens, policy.TokenEstimator)
	for _, seg := range cm.m1Compartments {
		activeTiers[seg.ID] = TierP1
	}
	allCompartments := append(cloneCompartmentSlice(cm.m0Compartments), cloneCompartmentSlice(cm.m1Compartments)...)
	var inMemArchive []SequencedMessage
	if strings.TrimSpace(traceFile) == "" {
		inMemArchive = mergeArchivedMessages(archivedMessages, liveMessages, cm.coveredThroughSeq)
	}
	return HistorySearchInput{
		Query:             query,
		Limit:             limit,
		Compartments:      allCompartments,
		ActiveM0Tiers:     activeTiers,
		CoveredThroughSeq: cm.coveredThroughSeq,
		ArchivedMessages:  inMemArchive,
		TraceFile:         traceFile,
		TraceDir:          traceDir,
		HiddenStepFiles:   cm.collectHiddenStepFiles(liveMessages),
		TraceCache:        &cm.traceCache,
	}
}

func (cm *ContextManager) collectHiddenStepFiles(liveMessages []SequencedMessage) map[string]bool {
	visibleToolIDs := make(map[string]bool)
	keptAnyTail := false
	for _, entry := range liveMessages {
		if entry.Seq <= cm.coveredThroughSeq || (!keptAnyTail && cm.HasBaseline() && hasToolResultBlock(entry.Msg)) {
			continue
		}
		keptAnyTail = true
		for _, blk := range entry.Msg.Blocks {
			if blk.Kind == model.BlockToolResult && blk.ToolUseID != "" && cm.frozenArchiveText[blk.ToolUseID] == "" && !strings.Contains(blk.Text, "full_output_file:") {
				visibleToolIDs[blk.ToolUseID] = true
			}
		}
	}
	hiddenSteps := make(map[string]bool)
	for toolUseID, ref := range cm.artifactsByToolID {
		if ref.OutFile != "" && !visibleToolIDs[toolUseID] {
			hiddenSteps[ref.OutFile] = true
		}
	}
	return hiddenSteps
}

func (cm *ContextManager) runAutoCompaction(ctx context.Context, passKind PassKind, policy resolvedContextPolicy, call *OutboundCall, estimatedTotal int64) (bool, error) {
	if passKind == PassSteadyHit {
		return false, nil
	}
	startIdx, _ := uncoveredSpan(call.Messages, cm.coveredThroughSeq)
	splitIdx := findSafeTailBoundaryWith(call.Messages, policy.ProtectedTailTokens, cm.coveredThroughSeq, cm.frozenArchiveText, policy.TokenEstimator)
	evicted := call.Messages[startIdx:max(startIdx, splitIdx)]
	if passKind == PassSoftDelta {
		if len(evicted) == 0 {
			return false, nil
		}
		seg, usage, err := cm.summarizeCompartment(ctx, max(1, cm.nextCompartmentID), call.Turn, evicted)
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
	foldRes, err := cm.applyBaselineFold(ctx, call.Turn, policy, call.Messages, evicted, estimatedTotal, false)
	if err != nil {
		return false, ctx.Err()
	}
	freezeStaleToolOutputs(call.Messages, cm.coveredThroughSeq, cm.artifactsByToolID, cm.frozenArchiveText, policy.ArchiveOutputBytes, policy.KeepRecentRawSteps)
	cm.notifyCompacted(call, foldRes)
	return true, nil
}

func (cm *ContextManager) applyBaselineFold(ctx context.Context, turn int, policy resolvedContextPolicy, messages, evicted []SequencedMessage, tokensBefore int64, strictRecord bool) (CompactionResult, error) {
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
		newSeg, usage, err = cm.summarizeCompartment(ctx, max(1, cm.nextCompartmentID), turn, evicted)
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
		if err := cm.recordCompartment(newSeg); err != nil {
			if strictRecord {
				return err
			}
		} else {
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
	if cm.policy.CompartmentObserver != nil {
		cm.policy.CompartmentObserver(cloneCompartment(seg))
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

func (cm *ContextManager) preparePass(messages []SequencedMessage, modelName string) resolvedContextPolicy {
	if cm.sessionEnvHeader == "" {
		firstUser := slices.IndexFunc(messages, func(e SequencedMessage) bool { return e.Msg.Role == model.RoleUser })
		if firstUser >= 0 {
			cm.sessionEnvHeader, _ = extractSessionEnvHeader(extractText(messages[firstUser].Msg))
		}
	}
	return normalizeContextPolicy(cm.policy, modelName)
}

func (cm *ContextManager) summarizeCompartment(ctx context.Context, id, turn int, slice []SequencedMessage) (Compartment, model.Usage, error) {
	if len(slice) == 0 {
		return Compartment{}, model.Usage{}, errors.New("hydrion: cannot summarize empty conversation slice")
	}
	prompt := "<evicted_conversation>\n" + formatSliceTranscript(slice, cm.frozenArchiveText) + "\n</evicted_conversation>"
	if ref := formatPriorSegmentsRef(cm.m0Compartments, cm.m1Compartments); ref != "" {
		prompt = "<prior_segments_readonly_reference>\n" + ref + "\n</prior_segments_readonly_reference>\n\n" + prompt
	}
	rawText, usage, err := cm.requestSummary(ctx, compartmentSystemPrompt, prompt)
	if err != nil {
		return Compartment{}, usage, err
	}
	seg, err := ParseCompartmentModelOutput(rawText, id, turn, slice[0].Seq, slice[len(slice)-1].Seq, usage)
	if err != nil {
		return Compartment{}, usage, err
	}
	return seg, usage, nil
}

func (cm *ContextManager) resolveSummaryTarget() (model.Client, string, string, error) {
	if cm.policy.SummaryClient == nil && cm.resolveClient == nil {
		return nil, "", "", errors.New("hydrion: summary client resolver is required")
	}
	var baseClient model.Client
	var baseModel, baseEffort string
	if cm.resolveClient != nil {
		baseClient, baseModel, baseEffort = cm.resolveClient()
	}
	client := cm.policy.SummaryClient
	if client == nil {
		client = baseClient
	}
	if client == nil {
		return nil, "", "", errors.New("hydrion: summary model client is required")
	}
	summaryModel := strings.TrimSpace(cm.policy.SummaryModel)
	resolvedModel := cmp.Or(summaryModel, baseModel)
	resolvedEffort := strings.TrimSpace(cm.policy.SummaryReasoningEffort)
	if resolvedEffort == "" && cm.policy.SummaryClient == nil && summaryModel == "" {
		resolvedEffort = baseEffort
	}
	return client, resolvedModel, resolvedEffort, nil
}

func (cm *ContextManager) requestSummary(ctx context.Context, systemPrompt, userPrompt string) (string, model.Usage, error) {
	client, modelName, reasoningEffort, err := cm.resolveSummaryTarget()
	if err != nil {
		return "", model.Usage{}, err
	}
	var streamed strings.Builder
	req := model.Request{Model: modelName, System: systemPrompt, ReasoningEffort: reasoningEffort, Messages: []model.Message{{Role: model.RoleUser, Blocks: []model.Block{{Kind: model.BlockText, Text: userPrompt}}}}}
	resp, err := client.Stream(ctx, req, func(ev model.StreamEvent) {
		if ev.Kind == model.StreamTextDelta {
			streamed.WriteString(ev.Text)
		}
	})
	if cm.addUsage != nil && (resp.Usage != model.Usage{}) {
		cm.addUsage(resp.Usage)
	}
	if err != nil {
		return "", resp.Usage, err
	}
	if summary := cmp.Or(strings.TrimSpace(extractText(resp.Message)), strings.TrimSpace(streamed.String())); summary != "" {
		return summary, resp.Usage, nil
	}
	return "", resp.Usage, errors.New("hydrion: summarizer returned empty checkpoint")
}
