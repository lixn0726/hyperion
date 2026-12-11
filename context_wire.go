// context_wire.go implements two-slot wire message projection, <session_env> header extraction,
// stale tool-output freezing, protocol-safe split boundary detection, and history-search visibility.
package hyperion

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"hyperion/model"
)

func freezeStaleToolOutputs(messages []SequencedMessage, coveredThroughSeq int, artifacts map[string]ArchivedOutputRef, frozen map[string]string, archiveOutputBytes, keepRecentRawSteps int) {
	toolNameByID := make(map[string]string)
	var toolResultIndices []int
	for idx, entry := range messages {
		for _, blk := range entry.Msg.Blocks {
			if blk.Kind == model.BlockToolCall && blk.ID != "" {
				toolNameByID[blk.ID] = blk.Name
			}
		}
		if entry.Seq > coveredThroughSeq && hasToolResultBlock(entry.Msg) {
			toolResultIndices = append(toolResultIndices, idx)
		}
	}
	for pos, idx := range toolResultIndices {
		stepsSince := len(toolResultIndices) - 1 - pos // 0 = most recent tool step
		for _, blk := range messages[idx].Msg.Blocks {
			if _, exists := frozen[blk.ToolUseID]; exists || blk.Kind != model.BlockToolResult || blk.ToolUseID == "" {
				continue
			}
			if toolNameByID[blk.ToolUseID] == searchHistoryToolName {
				// search_history payloads are re-derivable via query/ref, so
				// decay large ones aggressively (see decay.go) regardless of
				// whether any step-output artifacts are registered.
				if stepsSince >= searchHistoryDecayKeepRecentSteps && len(blk.Text) >= searchHistoryDecayMinBytes {
					frozen[blk.ToolUseID] = searchHistoryResultStub(blk.Text)
				}
				continue
			}
			if pos >= len(toolResultIndices)-keepRecentRawSteps {
				continue
			}
			ref, registered := artifacts[blk.ToolUseID]
			if !registered || ref.OutFile == "" || len(blk.Text) < archiveOutputBytes {
				continue
			}
			frozen[blk.ToolUseID] = fmt.Sprintf("[step output archived (%d bytes) -> %s; inspect via search_history or run_code if needed]", cmp.Or(ref.ByteCount, len(blk.Text)), ref.OutFile)
		}
	}
}

func findSafeTailBoundary(messages []SequencedMessage, protectedTailTokens int64, coveredThroughSeq int, frozen map[string]string) int {
	return findSafeTailBoundaryWith(messages, protectedTailTokens, coveredThroughSeq, frozen, nil)
}

func findSafeTailBoundaryWith(messages []SequencedMessage, protectedTailTokens int64, coveredThroughSeq int, frozen map[string]string, estimator func(string) int64) int {
	startIdx, _ := uncoveredSpan(messages, coveredThroughSeq)
	if startIdx >= len(messages) {
		return len(messages)
	}
	answeredEnd := len(messages)
	for answeredEnd > startIdx && messages[answeredEnd-1].Msg.Role == model.RoleUser && !hasToolResultBlock(messages[answeredEnd-1].Msg) {
		answeredEnd--
	}
	if answeredEnd > startIdx && hasToolCallBlock(messages[answeredEnd-1].Msg) {
		answeredEnd--
	}
	maxSplit := answeredEnd
	activeTurnIdx := lastRealUserIndex(messages, startIdx)
	if activeTurnIdx > startIdx && !hasToolResultBlock(messages[len(messages)-1].Msg) {
		maxSplit = min(activeTurnIdx, answeredEnd)
	}
	var tailTokens int64
	splitIdx := startIdx
	for idx := len(messages) - 1; idx >= startIdx && maxSplit > startIdx; idx-- {
		tailTokens = saturatingAddTokens(tailTokens, estimateMessageTokensWith(messages[idx].Msg, frozen, estimator))
		if tailTokens >= protectedTailTokens {
			splitIdx = min(idx, maxSplit)
			break
		}
	}
	for backIdx := splitIdx; backIdx > startIdx; backIdx-- {
		if !isUnsafeSplitAt(messages, backIdx) {
			return backIdx
		}
	}
	for fwdIdx := splitIdx + 1; splitIdx > startIdx && fwdIdx <= maxSplit && fwdIdx < len(messages); fwdIdx++ {
		if !isUnsafeSplitAt(messages, fwdIdx) {
			return fwdIdx
		}
	}
	return min(startIdx, len(messages))
}

func renderProjectedMessages(sessionEnvHeader, m0Body, m1Body string, coveredThroughSeq int, frozen map[string]string, messages []SequencedMessage) []SequencedMessage {
	cloned := CloneSequencedMessages(messages)
	for i := range cloned {
		applyFrozenBlocks(cloned[i].Msg.Blocks, frozen)
	}
	if m0Body == "" && m1Body == "" && coveredThroughSeq <= 0 {
		return cloned
	}
	var out []SequencedMessage
	if m0Blocks := buildM0Blocks(sessionEnvHeader, m0Body); len(m0Blocks) > 0 {
		out = append(out, SequencedMessage{Seq: 0, Msg: model.Message{Role: model.RoleUser, Blocks: m0Blocks}})
	}
	if m1Body != "" {
		m1Text := "<context_delta>\n" + m1Body + "\n</context_delta>"
		out = append(out, SequencedMessage{Seq: 0, Msg: model.Message{Role: model.RoleUser, Blocks: []model.Block{{Kind: model.BlockText, Text: m1Text}}}})
	}
	keptAnyTail := false
	for _, entry := range cloned {
		if entry.Seq <= coveredThroughSeq || (!keptAnyTail && hasToolResultBlock(entry.Msg)) {
			continue
		}
		keptAnyTail = true
		out = append(out, entry)
	}
	return out
}

func buildM0Blocks(sessionEnvHeader, m0Body string) []model.Block {
	var blocks []model.Block
	if sessionEnvHeader != "" {
		blocks = append(blocks, model.Block{Kind: model.BlockText, Text: sessionEnvHeader, CacheBreakpoint: true})
	}
	if m0Body != "" {
		blocks = append(blocks, model.Block{Kind: model.BlockText, Text: FormatCompactionCheckpoint(m0Body), CacheBreakpoint: true})
	}
	return blocks
}

func applyFrozenBlocks(blocks []model.Block, frozen map[string]string) {
	for i, blk := range blocks {
		if blk.Kind == model.BlockToolResult && blk.ToolUseID != "" {
			blocks[i].Text = cmp.Or(frozen[blk.ToolUseID], blk.Text)
		}
	}
}

func extractSessionEnvHeader(text string) (envHeader, remainder string) {
	trimmed := strings.TrimLeft(text, " \t\r\n")
	if !strings.HasPrefix(trimmed, "<session_env>") {
		return "", text
	}
	firstClose := strings.Index(trimmed, "</session_env>")
	if firstClose < 0 {
		return "", text
	}
	closeIdx := firstClose
	if strings.Contains(trimmed[:firstClose], "<project_doc ") {
		if docClose := strings.Index(trimmed, "</project_doc>\n</session_env>"); docClose >= 0 {
			closeIdx = docClose + len("</project_doc>\n")
		}
	}
	end := closeIdx + len("</session_env>")
	return trimmed[:end], strings.TrimLeft(trimmed[end:], "\r\n")
}

func mergeArchivedMessages(archived, live []SequencedMessage, coveredThroughSeq int) []SequencedMessage {
	if coveredThroughSeq <= 0 {
		return nil
	}
	bySeq := make(map[int]SequencedMessage)
	for _, entry := range archived {
		if entry.Seq > 0 && entry.Seq <= coveredThroughSeq {
			bySeq[entry.Seq] = entry
		}
	}
	for _, entry := range live {
		if _, exists := bySeq[entry.Seq]; !exists && entry.Seq > 0 && entry.Seq <= coveredThroughSeq {
			bySeq[entry.Seq] = entry
		}
	}
	merged := make([]SequencedMessage, 0, len(bySeq))
	for _, entry := range bySeq {
		merged = append(merged, entry)
	}
	slices.SortFunc(merged, func(a, b SequencedMessage) int { return cmp.Compare(a.Seq, b.Seq) })
	return CloneSequencedMessages(merged)
}

func uncoveredSpan(messages []SequencedMessage, coveredThroughSeq int) (int, int) {
	for idx, entry := range messages {
		if entry.Seq > coveredThroughSeq {
			return idx, entry.Seq
		}
	}
	return len(messages), coveredThroughSeq + 1
}

func lastRealUserIndex(messages []SequencedMessage, startIdx int) int {
	for idx := len(messages) - 1; idx >= startIdx; idx-- {
		if msg := messages[idx].Msg; msg.Role == model.RoleUser && !hasToolResultBlock(msg) && (strings.TrimSpace(extractText(msg)) != "" || hasImageBlock(msg)) {
			return idx
		}
	}
	return -1
}

func hasImageBlock(msg model.Message) bool {
	return slices.ContainsFunc(msg.Blocks, func(b model.Block) bool { return b.Kind == model.BlockImage })
}

func isUnsafeSplitAt(msgs []SequencedMessage, idx int) bool {
	return idx <= 0 || idx > len(msgs) || hasToolCallBlock(msgs[idx-1].Msg) || (idx < len(msgs) && hasToolResultBlock(msgs[idx].Msg))
}

func hasToolResultBlock(msg model.Message) bool {
	return slices.ContainsFunc(msg.Blocks, func(b model.Block) bool { return b.Kind == model.BlockToolResult })
}

func hasToolCallBlock(msg model.Message) bool {
	return slices.ContainsFunc(msg.Blocks, func(b model.Block) bool { return b.Kind == model.BlockToolCall })
}

func formatSliceTranscript(slice []SequencedMessage, frozen map[string]string) string {
	var b strings.Builder
	for i, entry := range slice {
		if i > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "[seq=%d role=%s]\n", entry.Seq, entry.Msg.Role)
		for _, blk := range entry.Msg.Blocks {
			b.WriteString(formatTranscriptBlock(blk, frozen))
		}
	}
	return b.String()
}

func formatTranscriptBlock(blk model.Block, frozen map[string]string) string {
	switch blk.Kind {
	case model.BlockThinking:
		// Omit historical reasoning from summarizer transcripts so compartments capture actions, outputs, and decisions.
		return ""
	case model.BlockText:
		_, rem := extractSessionEnvHeader(blk.Text)
		if strings.TrimSpace(rem) != "" {
			return rem + "\n"
		}
	case model.BlockToolCall:
		return fmt.Sprintf("tool_call(%s id=%s): %s\n", blk.Name, blk.ID, string(blk.Input))
	case model.BlockToolResult:
		return fmt.Sprintf("tool_result(id=%s error=%t): %s\n", blk.ToolUseID, blk.IsError, cmp.Or(frozen[blk.ToolUseID], blk.Text))
	case model.BlockImage:
		return fmt.Sprintf("[image attachment (%s)]\n", cmp.Or(blk.MediaType, "image"))
	}
	return ""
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
	policy := normalizeContextPolicy(cm.contextPolicy(), cm.lastRenderedModel)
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
		markVisibleToolResults(visibleToolIDs, entry.Msg.Blocks, cm.frozenArchiveText)
	}
	hiddenSteps := make(map[string]bool)
	for toolUseID, ref := range cm.artifactsByToolID {
		if ref.OutFile != "" && !visibleToolIDs[toolUseID] {
			hiddenSteps[ref.OutFile] = true
		}
	}
	return hiddenSteps
}

func markVisibleToolResults(visible map[string]bool, blocks []model.Block, frozen map[string]string) {
	for _, blk := range blocks {
		if blk.Kind == model.BlockToolResult && blk.ToolUseID != "" && frozen[blk.ToolUseID] == "" && !strings.Contains(blk.Text, "full_output_file:") {
			visible[blk.ToolUseID] = true
		}
	}
}
