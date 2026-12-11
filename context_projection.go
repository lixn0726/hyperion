// context_projection.go contains pure context policy normalization, watermark classification,
// token estimation, search tokenization, and trace archive event projection.
package hyperion

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"
	"unicode"

	"hyperion/internal/scrub"
	"hyperion/model"
)

const (
	maxSafeTokenEstimate    int64 = math.MaxInt64 / 4
	imageBlockTokenEstimate int64 = 1600
	imageBlockByteEstimate  int   = int(imageBlockTokenEstimate) * 4
)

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

// maxFirstSoftHardFoldTokens caps the estimated prompt size for which the
// very first compaction (no m[0] baseline yet) may still HardFold directly.
// Establishing m[0] in one fold preserves the stable cache-breakpoint prefix
// that PassSoftDelta relies on, but only while the single summarizer call over
// the evicted slice stays modest. Above this budget the first soft touch
// routes to PassSoftDelta instead, minting m[1] compartments incrementally
// (and summarizeCompartment additionally shards oversized slices), so a
// 100K+ token evicted slice never becomes one giant summarizer request.
const maxFirstSoftHardFoldTokens int64 = 32_768

func classifyPass(policy resolvedContextPolicy, estimatedTotal int64, hasM0 bool, m1Body string, expired, modelSwitched bool) PassKind {
	if policy.DisableAutoCompact {
		return PassSteadyHit
	}
	m1Tokens := estimateTokensWith(m1Body, policy.TokenEstimator)
	if (m1Body != "" && (expired || modelSwitched || m1Tokens > policy.ContextWindowTokens/20)) ||
		estimatedTotal >= policy.forceTokens {
		return PassHardFold
	}
	if estimatedTotal >= policy.softTokens {
		if !hasM0 && estimatedTotal <= maxFirstSoftHardFoldTokens {
			return PassHardFold
		}
		return PassSoftDelta
	}
	return PassSteadyHit
}

func isCacheExpired(now, lastResponseAt time.Time, cacheTTL time.Duration) bool {
	return !lastResponseAt.IsZero() && now.Sub(lastResponseAt) > cacheTTL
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
	return estimateCallTokensWithTools(system, messages, nil, estimator)
}

// estimateCallTokensWithTools is estimateCallTokensWith plus the serialized
// tool schemas, counted at (bytes+3)/4 so a large tools[] payload cannot
// hide from compaction watermarks.
func estimateCallTokensWithTools(system string, messages []SequencedMessage, tools []model.ToolDef, estimator func(string) int64) int64 {
	total := estimateTokensWith(system, estimator)
	for _, entry := range messages {
		total = saturatingAddTokens(total, estimateMessageTokensWith(entry.Msg, nil, estimator))
	}
	for _, td := range tools {
		if encoded, err := json.Marshal(td); err == nil && len(encoded) > 0 {
			total = saturatingAddTokens(total, int64((len(encoded)+3)/4))
		}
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
			totalBytes += estimateBlockBytes(blk, frozen)
		}
		return int64((totalBytes+3)/4) + 16
	}
	var totalTokens int64 = 16
	for _, blk := range msg.Blocks {
		totalTokens = saturatingAddTokens(totalTokens, estimateBlockTokens(blk, frozen, estimator))
	}
	return totalTokens
}

func estimateBlockBytes(blk model.Block, frozen map[string]string) int {
	switch blk.Kind {
	case model.BlockThinking:
		return len(blk.Text)
	case model.BlockToolResult:
		return len(projectedBlockText(blk, frozen))
	case model.BlockImage:
		return imageBlockByteEstimate
	default:
		return len(blk.Text) + len(blk.Input)
	}
}

func estimateBlockTokens(blk model.Block, frozen map[string]string, estimator func(string) int64) int64 {
	switch blk.Kind {
	case model.BlockThinking:
		if blk.Redacted {
			return defaultTokenEstimate(blk.Text)
		}
		return estimateTokensWith(blk.Text, estimator)
	case model.BlockToolResult:
		return estimateTokensWith(projectedBlockText(blk, frozen), estimator)
	case model.BlockImage:
		return imageBlockTokenEstimate
	default:
		tokens := estimateTokensWith(blk.Text, estimator)
		if len(blk.Input) > 0 {
			tokens = saturatingAddTokens(tokens, estimateTokensWith(string(blk.Input), estimator))
		}
		return tokens
	}
}

func projectedBlockText(blk model.Block, frozen map[string]string) string {
	if blk.Kind == model.BlockToolResult && blk.ToolUseID != "" && frozen != nil {
		return cmp.Or(frozen[blk.ToolUseID], blk.Text)
	}
	return blk.Text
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
		switch blk.Kind {
		case model.BlockThinking:
			continue
		case model.BlockText:
			text := blk.Text
			if msg.Role == model.RoleUser && !isToolResult {
				_, text = extractSessionEnvHeader(text)
			}
			if trimmed := strings.TrimSpace(text); trimmed != "" {
				parts = append(parts, trimmed)
			}
		case model.BlockToolCall:
			parts = append(parts, fmt.Sprintf("tool_call(%s): %s", blk.Name, string(blk.Input)))
		case model.BlockImage:
			parts = append(parts, fmt.Sprintf("[image: %s]", cmp.Or(blk.MediaType, "image")))
		default:
			if trimmed := strings.TrimSpace(blk.Text); trimmed != "" {
				parts = append(parts, trimmed)
			}
		}
	}
	body := scrub.ScrubText(strings.Join(parts, "\n"))
	freqs, docLen := countTermFreqs(body)
	if docLen == 0 {
		return searchCandidate{}, false
	}
	ref := fmt.Sprintf("seq #%d (turn %d, %s)", seq, max(1, turn), roleLabel)
	eventType := "assistant_message"
	if isToolResult {
		eventType = "tool_results"
	} else if msg.Role == model.RoleUser {
		eventType = "user_message"
	}
	return searchCandidate{
		source: string(SearchSourceArchivedMessage), ref: ref, body: body,
		eventType: eventType, turn: max(1, turn), seq: seq,
		termFreq: freqs, docLen: docLen,
	}, true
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
	lastSeq         int
	unansweredCut   int
	unansweredSeq   int
	lastToolCallCut int
	lineCount       int
	metaWorkDir     string
	compartments    []Compartment
	collectEntries  bool
}

func newTraceArchiveScanner() traceArchiveScanner {
	return traceArchiveScanner{unansweredCut: -1, lastToolCallCut: -1, collectEntries: true}
}

type persistedSessionTraceScan struct {
	metaWorkDir  string
	compartments []Compartment
	lastSeq      int
	candidates   []searchCandidate
}

func scanPersistedSessionTrace(traceFile string, collectCandidates bool) (persistedSessionTraceScan, error) {
	file, err := os.Open(traceFile)
	if err != nil {
		return persistedSessionTraceScan{}, fmt.Errorf("open persisted trace: %w", err)
	}
	defer file.Close()

	scanner := newTraceArchiveScanner()
	scanner.collectEntries = collectCandidates
	if _, err := scanner.scanReader(file); err != nil {
		return persistedSessionTraceScan{}, err
	}
	return persistedSessionTraceScan{
		metaWorkDir:  scanner.metaWorkDir,
		compartments: scanner.compartments,
		lastSeq:      scanner.lastSeq,
		candidates:   appendAllCommittedTraceEntries(nil, scanner),
	}, nil
}

func readPersistedSessionWorkDir(traceFile string) (string, error) {
	file, err := os.Open(traceFile)
	if err != nil {
		return "", fmt.Errorf("open persisted trace: %w", err)
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, traceScanInitBytes), traceScanMaxBytes)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return "", fmt.Errorf("read persisted trace header: %w", err)
		}
		return "", nil
	}
	var header struct {
		Type    string `json:"type"`
		WorkDir string `json:"work_dir"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(scanner.Bytes()), &header); err != nil {
		return "", fmt.Errorf("parse persisted trace header: %w", err)
	}
	if header.Type != "session_start" {
		return "", nil
	}
	return header.WorkDir, nil
}

func (s *traceArchiveScanner) resolveSeq(seq int) int {
	if seq <= 0 {
		seq = s.autoSeq + 1
	}
	s.autoSeq = max(s.autoSeq, seq)
	s.lastSeq = max(s.lastSeq, seq)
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
		s.lastSeq = max(s.lastSeq, header.Seq)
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
	case "session_start":
		ev, err := decodeTraceEvent[sessionStartEvent](rawLine, lineNum)
		if err != nil {
			return err
		}
		s.metaWorkDir = ev.WorkDir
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
		blocks := make([]model.Block, 0, 1+len(ev.Attachments))
		if text := cmp.Or(ev.Text, ev.WireText); text != "" || len(ev.Attachments) == 0 {
			blocks = append(blocks, model.Block{Kind: model.BlockText, Text: text})
		}
		for _, att := range ev.Attachments {
			blocks = append(blocks, model.Block{Kind: model.BlockImage, MediaType: att.MediaType})
		}
		s.appendIndexedMessage(seq, ev.Turn, model.Message{Role: model.RoleUser, Blocks: blocks})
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
	case "compartment":
		ev, err := decodeTraceEvent[compartmentEvent](rawLine, lineNum)
		if err != nil {
			return err
		}
		s.compartments = append(s.compartments, ev.Compartment)
	case "turn_summary":
		ev, err := decodeTraceEvent[turnSummaryEvent](rawLine, lineNum)
		if err != nil {
			return err
		}
		seq := max(1, s.autoSeq)
		body := fmt.Sprintf(
			"turn: %d\nsteps: %d\nstop_reason: %s\noutcome: %s\nerror: %s",
			ev.Turn, ev.Steps, ev.StopReason, ev.Outcome, ev.Error,
		)
		ref := fmt.Sprintf("turn_summary (turn %d, seq #%d)", ev.Turn, seq)
		if ev.Error != "" && s.unansweredCut >= 0 && s.unansweredCut <= len(s.entries) {
			s.entries = s.entries[:s.unansweredCut]
			s.unansweredCut = -1
		}
		s.appendIndexedEvent(seq, cmp.Or(ev.Type, "turn_summary"), ev.Turn, nil, ref, scrub.ScrubText(body), true)
		s.lastToolCallCut = -1
	case "compaction":
		ev, err := decodeTraceEvent[compactionEvent](rawLine, lineNum)
		if err != nil {
			return err
		}
		seq := s.resolveSeq(cmp.Or(ev.Seq, rawSeq))
		body := fmt.Sprintf(
			"summary: %s\nfirst_kept_seq: %d\nbaseline_compartment_id: %d\ntokens_before: %d",
			ev.Summary, ev.FirstKeptSeq, ev.BaselineCompartmentID, ev.TokensBefore,
		)
		ref := fmt.Sprintf("compaction (turn %d, seq #%d)", ev.Turn, seq)
		s.appendIndexedEvent(seq, cmp.Or(ev.Type, "compaction"), ev.Turn, nil, ref, scrub.ScrubText(body), true)
		if s.unansweredCut >= 0 && (ev.FirstKeptSeq <= 0 || ev.FirstKeptSeq >= seq || s.unansweredSeq < ev.FirstKeptSeq) {
			s.unansweredCut = -1
		}
		s.lastToolCallCut = -1
	case "code_step":
		ev, err := decodeTraceEvent[codeStepEvent](rawLine, lineNum)
		if err != nil {
			return err
		}
		seq := max(1, s.autoSeq)
		body := fmt.Sprintf(
			"intent: %s\nscript: %s\nout_file: %s\nexit_code: %d\ntimed_out: %t\nchanged_files: %s",
			ev.Intent,
			ev.Script,
			ev.OutFile,
			ev.ExitCode,
			ev.TimedOut,
			strings.Join(ev.ChangedFiles, "\n"),
		)
		ref := fmt.Sprintf("step #%d (turn %d, seq #%d, exit=%d)", ev.Step, ev.Turn, seq, ev.ExitCode)
		paths := append([]string(nil), ev.ChangedFiles...)
		paths = append(paths, ev.OutFile)
		s.appendIndexedEvent(seq, cmp.Or(ev.Type, "code_step"), ev.Turn, paths, ref, scrub.ScrubText(body), false)
	case "file_edit":
		ev, err := decodeTraceEvent[fileEditEvent](rawLine, lineNum)
		if err != nil {
			return err
		}
		seq := max(1, s.autoSeq)
		path := scrub.ScrubText(ev.Path)
		body := fmt.Sprintf("path: %s\nedits_applied: %d\nbytes_written: %d", path, ev.EditsApplied, ev.BytesWritten)
		ref := fmt.Sprintf("file_edit %s (turn %d, step %d, seq #%d)", path, ev.Turn, ev.Step, seq)
		s.appendIndexedEvent(seq, cmp.Or(ev.Type, "file_edit"), ev.Turn, []string{path}, ref, scrub.ScrubText(body), false)
	}
	return nil
}

func (s *traceArchiveScanner) appendIndexedMessage(seq, turn int, msg model.Message) {
	if !s.collectEntries {
		return
	}
	if cand, ok := buildArchivedMessageCandidate(seq, turn, msg); ok {
		s.entries = append(s.entries, indexedTraceCandidate{seq: seq, candidate: cand})
	}
}

func (s *traceArchiveScanner) appendIndexedEvent(seq int, eventType string, turn int, paths []string, ref, body string, filterOnly bool) {
	if !s.collectEntries {
		return
	}
	freqs, docLen := countTermFreqs(body)
	if docLen == 0 {
		return
	}
	candidate := searchCandidate{
		source:     string(SearchSourceTraceEvent),
		ref:        scrub.ScrubText(ref),
		body:       body,
		eventType:  eventType,
		turn:       turn,
		seq:        seq,
		paths:      append([]string(nil), paths...),
		filterOnly: filterOnly,
		termFreq:   freqs,
		docLen:     docLen,
	}
	s.entries = append(s.entries, indexedTraceCandidate{seq: seq, candidate: candidate})
}

func appendCommittedTraceEntries(dst []searchCandidate, state traceArchiveScanner, coveredThroughSeq int) []searchCandidate {
	if coveredThroughSeq < 0 {
		return appendAllCommittedTraceEntries(dst, state)
	}
	committed := state.entries
	if state.lastToolCallCut >= 0 && state.lastToolCallCut <= len(committed) {
		committed = committed[:state.lastToolCallCut]
	}
	for _, item := range committed {
		if coveredThroughSeq > 0 && item.seq > 0 && item.seq <= coveredThroughSeq {
			dst = append(dst, item.candidate)
		}
	}
	return dst
}

// appendAllCommittedTraceEntries returns every committed trace candidate. It is
// used for persisted past sessions, whose entire trace is historical.
func appendAllCommittedTraceEntries(dst []searchCandidate, state traceArchiveScanner) []searchCandidate {
	committed := state.entries
	if state.lastToolCallCut >= 0 && state.lastToolCallCut <= len(committed) {
		committed = committed[:state.lastToolCallCut]
	}
	for _, item := range committed {
		if item.seq > 0 {
			dst = append(dst, item.candidate)
		}
	}
	return dst
}
