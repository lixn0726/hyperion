// context_projection.go contains pure context policy normalization, watermark classification,
// safe tool-pair split boundary detection, wire projection, search tokenization, and trace event projection.
package hydrion

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"

	"hydrion/internal/scrub"
	"hydrion/model"
)

const maxSafeTokenEstimate int64 = math.MaxInt64 / 4

func normalizeContextPolicy(p ContextPolicy, modelName string) resolvedContextPolicy {
	if p.ContextWindowTokens <= 0 {
		lower := strings.ToLower(modelName)
		p.ContextWindowTokens = 200_000
		if strings.Contains(lower, "1m") {
			p.ContextWindowTokens = 1_000_000
		} else if strings.Contains(lower, "gpt-5") && !strings.Contains(lower, "mini") {
			p.ContextWindowTokens = 400_000
		} else if strings.Contains(lower, "gpt-4o") {
			p.ContextWindowTokens = 128_000
		}
	}
	if p.HistoryBudgetTokens <= 0 {
		p.HistoryBudgetTokens = min(p.ContextWindowTokens/2, max(int64(256), p.ContextWindowTokens*15/100))
	}
	p.SoftThresholdRatio = min(0.95, max(0.10, cmp.Or(max(0.0, p.SoftThresholdRatio), 0.75)))
	p.ForceThresholdRatio = max(p.SoftThresholdRatio, min(1.0, cmp.Or(max(0.0, p.ForceThresholdRatio), 0.85)))
	p.ProtectedTailTokens = cmp.Or(max(int64(0), p.ProtectedTailTokens), max(1, min(int64(32_000), p.ContextWindowTokens/5)))
	p.CacheTTL = cmp.Or(max(time.Duration(0), p.CacheTTL), 5*time.Minute)
	p.ArchiveOutputBytes = cmp.Or(max(0, p.ArchiveOutputBytes), 4096)
	if p.KeepRecentRawSteps == 0 {
		p.KeepRecentRawSteps = 2
	}
	p.KeepRecentRawSteps = max(0, p.KeepRecentRawSteps)
	if p.Clock == nil {
		p.Clock = time.Now
	}
	softTokens := max(1, int64(float64(p.ContextWindowTokens)*p.SoftThresholdRatio))
	forceTokens := max(softTokens, int64(float64(p.ContextWindowTokens)*p.ForceThresholdRatio))
	return resolvedContextPolicy{ContextPolicy: p, softTokens: softTokens, forceTokens: forceTokens}
}

func classifyPass(policy resolvedContextPolicy, estimatedTotal int64, hasM0 bool, m1Body string, expired, modelSwitched bool) PassKind {
	if policy.DisableAutoCompact {
		return PassSteadyHit
	}
	m1Tokens := estimateTokensWith(m1Body, policy.TokenEstimator)
	if (m1Body != "" && (expired || modelSwitched || m1Tokens > policy.ContextWindowTokens/20)) ||
		estimatedTotal >= policy.forceTokens || (estimatedTotal >= policy.softTokens && !hasM0) {
		return PassHardFold
	}
	if estimatedTotal >= policy.softTokens {
		return PassSoftDelta
	}
	return PassSteadyHit
}

func isCacheExpired(now, lastResponseAt time.Time, cacheTTL time.Duration) bool {
	return !lastResponseAt.IsZero() && now.Sub(lastResponseAt) > cacheTTL
}

func freezeStaleToolOutputs(messages []SequencedMessage, coveredThroughSeq int, artifacts map[string]ArchivedOutputRef, frozen map[string]string, archiveOutputBytes, keepRecentRawSteps int) {
	var toolResultIndices []int
	for idx, entry := range messages {
		if len(artifacts) > 0 && entry.Seq > coveredThroughSeq && hasToolResultBlock(entry.Msg) {
			toolResultIndices = append(toolResultIndices, idx)
		}
	}
	var staleBlocks []model.Block
	for i := 0; i < len(toolResultIndices)-keepRecentRawSteps; i++ {
		staleBlocks = append(staleBlocks, messages[toolResultIndices[i]].Msg.Blocks...)
	}
	for _, blk := range staleBlocks {
		ref, registered := artifacts[blk.ToolUseID]
		if _, exists := frozen[blk.ToolUseID]; exists || blk.Kind != model.BlockToolResult || blk.ToolUseID == "" || !registered || ref.OutFile == "" || len(blk.Text) < archiveOutputBytes {
			continue
		}
		frozen[blk.ToolUseID] = fmt.Sprintf("[step output archived (%d bytes) -> %s; inspect via search_history or run_code if needed]", cmp.Or(ref.ByteCount, len(blk.Text)), ref.OutFile)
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
	if m0Body == "" && m1Body == "" {
		return cloned
	}
	var out []SequencedMessage
	if m0Body != "" {
		m0Text := FormatCompactionCheckpoint(m0Body)
		if sessionEnvHeader != "" {
			m0Text = sessionEnvHeader + "\n\n" + m0Text
		}
		out = append(out, SequencedMessage{Seq: 0, Msg: model.Message{Role: model.RoleUser, Blocks: []model.Block{{Kind: model.BlockText, Text: m0Text, CacheBreakpoint: true}}}})
	} else if sessionEnvHeader != "" {
		out = append(out, SequencedMessage{Seq: 0, Msg: model.Message{Role: model.RoleUser, Blocks: []model.Block{{Kind: model.BlockText, Text: sessionEnvHeader, CacheBreakpoint: true}}}})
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
		if msg := messages[idx].Msg; msg.Role == model.RoleUser && !hasToolResultBlock(msg) && strings.TrimSpace(extractText(msg)) != "" {
			return idx
		}
	}
	return -1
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
	case model.BlockText:
		_, rem := extractSessionEnvHeader(blk.Text)
		if strings.TrimSpace(rem) != "" {
			return rem + "\n"
		}
	case model.BlockToolCall:
		return fmt.Sprintf("tool_call(%s id=%s): %s\n", blk.Name, blk.ID, string(blk.Input))
	case model.BlockToolResult:
		return fmt.Sprintf("tool_result(id=%s error=%t): %s\n", blk.ToolUseID, blk.IsError, cmp.Or(frozen[blk.ToolUseID], blk.Text))
	}
	return ""
}

func defaultTokenEstimate(text string) int64 { return int64((len(text) + 3) / 4) }

func estimateTokensWith(text string, estimator func(string) int64) int64 {
	if len(text) == 0 {
		return 0
	}
	if estimator == nil {
		return defaultTokenEstimate(text)
	}
	estimated := estimator(text)
	if estimated <= 0 {
		return defaultTokenEstimate(text)
	}
	return min(estimated, maxSafeTokenEstimate)
}

func saturatingAddTokens(left, right int64) int64 {
	if right <= 0 {
		return left
	}
	if left > math.MaxInt64-right {
		return math.MaxInt64
	}
	return left + right
}

func estimateCallTokens(system string, messages []SequencedMessage) int64 {
	return estimateCallTokensWith(system, messages, nil)
}

func estimateCallTokensWith(system string, messages []SequencedMessage, estimator func(string) int64) int64 {
	total := estimateTokensWith(system, estimator)
	for _, entry := range messages {
		total = saturatingAddTokens(total, estimateMessageTokensWith(entry.Msg, nil, estimator))
	}
	return total
}

func estimateMessageTokens(msg model.Message, frozen map[string]string) int64 {
	return estimateMessageTokensWith(msg, frozen, nil)
}

func estimateMessageTokensWith(msg model.Message, frozen map[string]string, estimator func(string) int64) int64 {
	if estimator == nil {
		var totalBytes int
		for _, blk := range msg.Blocks {
			text := blk.Text
			if blk.Kind == model.BlockToolResult && blk.ToolUseID != "" && frozen != nil {
				text = cmp.Or(frozen[blk.ToolUseID], text)
			}
			totalBytes += len(text) + len(blk.Input)
		}
		return int64((totalBytes+3)/4) + 16
	}
	var totalTokens int64 = 16
	for _, blk := range msg.Blocks {
		text := blk.Text
		if blk.Kind == model.BlockToolResult && blk.ToolUseID != "" && frozen != nil {
			text = cmp.Or(frozen[blk.ToolUseID], text)
		}
		totalTokens = saturatingAddTokens(totalTokens, estimateTokensWith(text, estimator))
		if len(blk.Input) > 0 {
			totalTokens = saturatingAddTokens(totalTokens, estimateTokensWith(string(blk.Input), estimator))
		}
	}
	return totalTokens
}

func buildArchivedMessageCandidate(seq, turn int, msg model.Message) (searchCandidate, bool) {
	if seq <= 0 {
		return searchCandidate{}, false
	}
	isToolResult := hasToolResultBlock(msg)
	roleLabel := string(msg.Role)
	if isToolResult {
		roleLabel = "tool_results"
	}
	var parts []string
	for _, blk := range msg.Blocks {
		text := blk.Text
		if blk.Kind == model.BlockText && msg.Role == model.RoleUser && !isToolResult {
			_, text = extractSessionEnvHeader(text)
		} else if blk.Kind == model.BlockToolCall {
			text = fmt.Sprintf("tool_call(%s): %s", blk.Name, string(blk.Input))
		}
		if trimmed := strings.TrimSpace(text); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	body := scrub.ScrubText(strings.Join(parts, "\n"))
	freqs, docLen := countTermFreqs(body)
	if docLen == 0 {
		return searchCandidate{}, false
	}
	ref := fmt.Sprintf("seq #%d (turn %d, %s)", seq, max(1, turn), roleLabel)
	return searchCandidate{source: string(SearchSourceArchivedMessage), ref: ref, body: body, termFreq: freqs, docLen: docLen}, true
}

func countTermFreqs(text string) (map[string]int, int) {
	tokens := tokenizeSearchText(text)
	if len(tokens) == 0 {
		return nil, 0
	}
	freqs := make(map[string]int, len(tokens)/2+1)
	for _, tok := range tokens {
		freqs[tok]++
	}
	return freqs, len(tokens)
}

func tokenizeSearchText(text string) []string {
	var tokens []string
	var identBuf strings.Builder
	var prevCJK rune
	flushIdent := func() {
		if identBuf.Len() > 0 {
			tokens = emitIdentifierTokens(tokens, identBuf.String())
			identBuf.Reset()
		}
	}
	for _, r := range text {
		if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) {
			flushIdent()
			tokens = append(tokens, string(r))
			if prevCJK != 0 {
				tokens = append(tokens, string([]rune{prevCJK, r}))
			}
			prevCJK = r
		} else if prevCJK = 0; unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '.' || r == '/' || r == '-' {
			identBuf.WriteRune(r)
		} else {
			flushIdent()
		}
	}
	flushIdent()
	return tokens
}

func emitIdentifierTokens(dst []string, rawCompound string) []string {
	trimmed := strings.Trim(rawCompound, "_./-")
	if trimmed == "" {
		return dst
	}
	fullLower := strings.ToLower(trimmed)
	dst = append(dst, fullLower)
	isSep := func(r rune) bool { return r == '_' || r == '.' || r == '/' || r == '-' }
	if slashIdx := strings.IndexByte(fullLower, '/'); slashIdx > 0 {
		if rest := strings.FieldsFunc(fullLower[slashIdx+1:], isSep); len(rest) > 0 && fullLower[:slashIdx]+"/"+rest[0] != fullLower {
			dst = append(dst, fullLower[:slashIdx]+"/"+rest[0])
		}
	}
	for _, seg := range strings.FieldsFunc(trimmed, isSep) {
		if segLower := strings.ToLower(seg); segLower != "" && segLower != fullLower {
			dst = append(dst, segLower)
		}
		runes := []rune(seg)
		var parts []string
		start := 0
		for i := 1; i < len(runes); i++ {
			prev, cur := runes[i-1], runes[i]
			camel := (unicode.IsLower(prev) && unicode.IsUpper(cur)) || (unicode.IsUpper(prev) && unicode.IsUpper(cur) && i+1 < len(runes) && unicode.IsLower(runes[i+1]))
			if camel || unicode.IsDigit(prev) != unicode.IsDigit(cur) {
				parts = append(parts, strings.ToLower(string(runes[start:i])))
				start = i
			}
		}
		if len(parts) > 0 {
			parts = append(parts, strings.ToLower(string(runes[start:])))
			dst = append(dst, parts...)
			for i := 0; len(parts) > 2 && i+1 < len(parts); i++ {
				dst = append(dst, parts[i]+parts[i+1])
			}
		}
	}
	return dst
}

type traceArchiveScanner struct {
	entries         []indexedTraceCandidate
	autoSeq         int
	unansweredCut   int
	unansweredSeq   int
	lastToolCallCut int
	lineCount       int
}

func newTraceArchiveScanner() traceArchiveScanner {
	return traceArchiveScanner{unansweredCut: -1, lastToolCallCut: -1}
}

func (s *traceArchiveScanner) resolveSeq(seq int) int {
	if seq <= 0 {
		seq = s.autoSeq + 1
	}
	s.autoSeq = max(s.autoSeq, seq)
	return seq
}

func (s *traceArchiveScanner) scanReader(reader io.Reader) (bool, error) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, traceScanInitBytes), traceScanMaxBytes)

	var pendingErr error
	for scanner.Scan() {
		s.lineCount++
		rawLine := bytes.TrimSpace(scanner.Bytes())
		if len(rawLine) == 0 {
			continue
		}
		if pendingErr != nil {
			return true, pendingErr
		}
		var header struct {
			Type string `json:"type"`
			Seq  int    `json:"seq"`
		}
		if parseErr := json.Unmarshal(rawLine, &header); parseErr != nil {
			pendingErr = fmt.Errorf("parse trace line %d: %w", s.lineCount, parseErr)
			continue
		}
		pendingErr = s.consumeLine(rawLine, s.lineCount, header.Type, header.Seq)
	}
	if scanErr := scanner.Err(); scanErr != nil {
		return false, fmt.Errorf("scan trace file: %w", scanErr)
	}
	return pendingErr != nil, nil
}

func decodeTraceEvent[T any](rawLine []byte, lineNum int) (T, error) {
	var parsed T
	if err := json.Unmarshal(rawLine, &parsed); err != nil {
		return parsed, fmt.Errorf("parse trace line %d: %w", lineNum, err)
	}
	return parsed, nil
}

func (s *traceArchiveScanner) consumeLine(rawLine []byte, lineNum int, evType string, rawSeq int) error {
	switch evType {
	case "user_message":
		ev, err := decodeTraceEvent[userMessageEvent](rawLine, lineNum)
		if err != nil {
			return err
		}
		seq := s.resolveSeq(ev.Seq)
		if s.unansweredCut < 0 {
			s.unansweredCut, s.unansweredSeq = len(s.entries), seq
		}
		s.lastToolCallCut = -1
		s.appendIndexedMessage(seq, ev.Turn, model.Message{Role: model.RoleUser, Blocks: []model.Block{{Kind: model.BlockText, Text: cmp.Or(ev.Text, ev.WireText)}}})
	case "assistant_message":
		ev, err := decodeTraceEvent[assistantMessageEvent](rawLine, lineNum)
		if err != nil {
			return err
		}
		seq := s.resolveSeq(ev.Seq)
		s.unansweredCut, s.lastToolCallCut = -1, -1
		prevLen := len(s.entries)
		s.appendIndexedMessage(seq, ev.Turn, ev.Message)
		if len(s.entries) > prevLen && hasToolCallBlock(ev.Message) {
			s.lastToolCallCut = prevLen
		}
	case "tool_results":
		ev, err := decodeTraceEvent[toolResultsEvent](rawLine, lineNum)
		if err != nil {
			return err
		}
		seq := s.resolveSeq(ev.Seq)
		s.unansweredCut, s.lastToolCallCut = -1, -1
		s.appendIndexedMessage(seq, ev.Turn, model.Message{Role: model.RoleUser, Blocks: ev.Blocks})
	case "compaction":
		ev, err := decodeTraceEvent[compactionEvent](rawLine, lineNum)
		if err != nil {
			return err
		}
		seq := s.resolveSeq(cmp.Or(ev.Seq, rawSeq))
		if s.unansweredCut >= 0 && (ev.FirstKeptSeq <= 0 || ev.FirstKeptSeq >= seq || s.unansweredSeq < ev.FirstKeptSeq) {
			s.unansweredCut = -1
		}
		s.lastToolCallCut = -1
	case "turn_summary":
		ev, err := decodeTraceEvent[turnSummaryEvent](rawLine, lineNum)
		if err != nil {
			return err
		}
		if ev.Error != "" && s.unansweredCut >= 0 && s.unansweredCut <= len(s.entries) {
			s.entries = s.entries[:s.unansweredCut]
			s.unansweredCut = -1
		}
	}
	return nil
}

func (s *traceArchiveScanner) appendIndexedMessage(seq, turn int, msg model.Message) {
	if cand, ok := buildArchivedMessageCandidate(seq, turn, msg); ok {
		s.entries = append(s.entries, indexedTraceCandidate{seq: seq, candidate: cand})
	}
}

func appendCommittedTraceEntries(dst []searchCandidate, state traceArchiveScanner, coveredThroughSeq int) []searchCandidate {
	committed := state.entries
	if state.lastToolCallCut >= 0 && state.lastToolCallCut <= len(committed) {
		committed = committed[:state.lastToolCallCut]
	}
	for _, item := range committed {
		if item.seq > 0 && item.seq <= coveredThroughSeq {
			dst = append(dst, item.candidate)
		}
	}
	return dst
}
