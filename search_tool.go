// search_tool.go implements the built-in search_history retrieval tool:
//   - Visibility filter strictly excludes TierP1 compartments and active Live Tail messages (seq > CoveredThroughSeq).
//   - BM25 + phrase ranker, O(L) sliding-window snippet extractor, and concurrency-safe incremental trace index cache.
package hydrion

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"hydrion/internal/scrub"
	"hydrion/model"
)

const (
	searchHistoryToolName    = "search_history"
	defaultHistoryHitLimit   = 5
	maxHistoryHitLimit       = 20
	maxHistorySnippetBytes   = 800
	maxStepOutputSearchBytes = 256 * 1024
	snippetContextLines      = 2
	bm25K1                   = 1.2
	bm25B                    = 0.75
	phraseSubstringBonus     = 3.0
	hiddenTierP5Boost        = 0.5
	traceTailAnchorBytes     = 64
)

// SearchHistoryToolDef returns the static schema definition for the session history search tool.
func SearchHistoryToolDef() model.ToolDef {
	return model.ToolDef{
		Name:        searchHistoryToolName,
		Description: "Search compacted session history segments, archived earlier messages, and saved step outputs (steps/*.out.txt) from this session. Automatically excludes messages already visible in the active conversation tail.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "Keywords, symbol name, or phrase to locate in compacted session history."},
				"limit": map[string]any{"type": "integer", "description": "Maximum number of ranked matches to return (1-20; default 5).", "minimum": 1, "maximum": maxHistoryHitLimit, "default": defaultHistoryHitLimit},
			},
			"required":             []string{"query"},
			"additionalProperties": false,
		},
	}
}

type searchHistoryArgs struct {
	Query string `json:"query"`
	Limit int    `json:"limit,omitempty"`
}

// HistorySearchSourceKind classifies where a retrieved session history hit originated.
type HistorySearchSourceKind string

const (
	SearchSourceCompartment     HistorySearchSourceKind = "compartment"
	SearchSourceArchivedMessage HistorySearchSourceKind = "archived_message"
	SearchSourceStepOutput      HistorySearchSourceKind = "step_output"
)

// HistorySearchHit represents one ranked, scrubbed snippet retrieved from non-visible session history.
type HistorySearchHit struct {
	Source  HistorySearchSourceKind `json:"source"`
	Ref     string                  `json:"ref"`
	Score   float64                 `json:"score"`
	Snippet string                  `json:"snippet"`
}

// HistorySearchInput supplies query parameters, visibility cutoffs, and session storage locations.
type HistorySearchInput struct {
	Query             string
	Limit             int
	Compartments      []Compartment
	ActiveM0Tiers     map[int]DecayTier  // Compartment.ID -> rendered DecayTier in m[0]; m[1] segments are TierP1
	CoveredThroughSeq int                // Highest sequence ID folded into m[0]/m[1]
	ArchivedMessages  []SequencedMessage // Used when TraceFile == "" (in-memory sessions)
	TraceFile         string             // Path to session trace.jsonl
	TraceDir          string             // Session trace dir containing steps/*.out.txt
	HiddenStepFiles   map[string]bool    // Relative step output paths that are compacted, frozen, or truncated
	TraceCache        *TraceSearchCache  // Optional concurrency-safe cached trace.jsonl archive index
}

type searchCandidate struct {
	source, ref, stepRelOut, body string
	scoreBoost                    float64
	termFreq                      map[string]int
	docLen                        int
}

type indexedTraceCandidate struct {
	seq       int
	candidate searchCandidate
}

// TraceSearchCache caches tokenized trace.jsonl archive messages keyed by (traceFile, fileSize, fileModTimeNano).
type TraceSearchCache struct {
	mu                  sync.Mutex
	tracePath           string
	fileSize, modTimeNs int64
	cleanEOF            bool
	tailAnchor          []byte
	state               traceArchiveScanner
	hits, scans         int64
}

// NewTraceSearchCache constructs an empty concurrency-safe TraceSearchCache.
func NewTraceSearchCache() *TraceSearchCache { return &TraceSearchCache{} }

// Reset clears all cached trace entries while preserving cumulative hit/scan counters.
func (c *TraceSearchCache) Reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.clearLocked()
	c.mu.Unlock()
}

func (c *TraceSearchCache) clearLocked() {
	c.tracePath, c.fileSize, c.modTimeNs, c.cleanEOF, c.tailAnchor = "", 0, 0, false, nil
	c.state = newTraceArchiveScanner()
}

// Stats returns cumulative cache hits and underlying trace scan operations.
func (c *TraceSearchCache) Stats() (hits, scans int64) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.scans
}

// SearchSessionHistory searches non-visible compartments, archived messages, and hidden step outputs.
func SearchSessionHistory(input HistorySearchInput) ([]HistorySearchHit, error) {
	trimmedQuery := strings.TrimSpace(input.Query)
	if trimmedQuery == "" {
		return nil, errors.New("query must not be empty")
	}
	limit := defaultHistoryHitLimit
	if input.Limit > 0 {
		limit = min(input.Limit, maxHistoryHitLimit)
	}
	queryTerms := tokenizeSearchText(trimmedQuery)
	slices.Sort(queryTerms)
	if queryTerms = slices.Compact(queryTerms); len(queryTerms) == 0 {
		return nil, nil
	}
	candidates, err := collectSearchCandidates(input)
	if err != nil || len(candidates) == 0 {
		return nil, err
	}
	return rankSearchCandidates(candidates, queryTerms, strings.ToLower(trimmedQuery), limit), nil
}

// FormatHistorySearchResults renders ranked history hits into a deterministic plain-text tool response.
func FormatHistorySearchResults(query string, hits []HistorySearchHit) string {
	if len(hits) == 0 {
		return fmt.Sprintf("No archived history matches found for %q.", scrub.ScrubText(query))
	}
	var out strings.Builder
	for idx, hit := range hits {
		if idx > 0 {
			out.WriteString("\n\n")
		}
		fmt.Fprintf(&out, "[%d] [%s] %s (score: %.2f)\n%s", idx+1, hit.Source, scrub.ScrubText(hit.Ref), hit.Score, strings.TrimRight(scrub.ScrubText(hit.Snippet), "\n"))
	}
	return out.String()
}

func collectSearchCandidates(input HistorySearchInput) ([]searchCandidate, error) {
	var candidates []searchCandidate
	for _, comp := range input.Compartments {
		tier := input.ActiveM0Tiers[comp.ID]
		if comp.ID < 1 || tier <= TierP1 {
			continue
		}
		boost := 0.0
		if tier >= TierP5 {
			boost = hiddenTierP5Boost
		}
		ref := fmt.Sprintf("C%d (seq %d..%d, tier P%d)", comp.ID, comp.StartSeq, comp.EndSeq, tier)
		candidates = appendCandidate(candidates, SearchSourceCompartment, ref, "", scrub.ScrubText(strings.TrimSpace(comp.P1+"\n"+comp.P4)), boost)
	}
	if input.CoveredThroughSeq > 0 && strings.TrimSpace(input.TraceFile) != "" {
		cache := input.TraceCache
		if cache == nil {
			cache = &TraceSearchCache{}
		}
		var err error
		if candidates, err = cache.appendArchivedCandidates(candidates, input.TraceFile, input.CoveredThroughSeq); err != nil {
			return nil, err
		}
	} else if input.CoveredThroughSeq > 0 {
		turn := 0
		for _, entry := range input.ArchivedMessages {
			if entry.Seq > 0 && entry.Msg.Role == model.RoleUser && !hasToolResultBlock(entry.Msg) {
				turn++
			}
			if cand, ok := buildArchivedMessageCandidate(entry.Seq, turn, entry.Msg); ok && entry.Seq <= input.CoveredThroughSeq {
				candidates = append(candidates, cand)
			}
		}
	}
	return appendHiddenStepCandidates(candidates, input.TraceDir, input.HiddenStepFiles), nil
}

func (c *TraceSearchCache) appendArchivedCandidates(dst []searchCandidate, traceFile string, coveredThroughSeq int) ([]searchCandidate, error) {
	cleanPath := filepath.Clean(traceFile)
	c.mu.Lock()
	defer c.mu.Unlock()

	fileStat, err := os.Stat(cleanPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if c.tracePath == cleanPath {
				c.clearLocked()
			}
			return dst, nil
		}
		return nil, fmt.Errorf("open trace file: %w", err)
	}
	if c.tracePath == cleanPath && c.fileSize == fileStat.Size() && c.modTimeNs == fileStat.ModTime().UnixNano() {
		c.hits++
		return appendCommittedTraceEntries(dst, c.state, coveredThroughSeq), nil
	}

	file, err := os.Open(cleanPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return dst, nil
		}
		return nil, fmt.Errorf("open trace file: %w", err)
	}
	defer file.Close()

	openStat, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat trace file: %w", err)
	}
	openSize := openStat.Size()
	nextState, hadPendingErr, scanErr := c.scanUpdatedFileLocked(file, cleanPath, openSize)
	if scanErr != nil {
		c.clearLocked()
		return nil, scanErr
	}
	anchor, endsWithNewline := readTraceTailAnchor(file, openSize)
	c.tracePath, c.fileSize, c.modTimeNs = cleanPath, openSize, openStat.ModTime().UnixNano()
	c.cleanEOF = !hadPendingErr && (openSize == 0 || endsWithNewline)
	c.tailAnchor, c.state = anchor, nextState
	c.scans++
	return appendCommittedTraceEntries(dst, c.state, coveredThroughSeq), nil
}

func (c *TraceSearchCache) scanUpdatedFileLocked(file *os.File, cleanPath string, openSize int64) (traceArchiveScanner, bool, error) {
	if c.tracePath == cleanPath && c.cleanEOF && c.fileSize > 0 && openSize > c.fileSize && matchesTraceTailAnchor(file, c.fileSize, c.tailAnchor) {
		if _, seekErr := file.Seek(c.fileSize, io.SeekStart); seekErr == nil {
			resumed := c.state
			resumed.entries = slices.Clone(c.state.entries)
			if hadPending, err := resumed.scanReader(io.LimitReader(file, openSize-c.fileSize)); err == nil {
				return resumed, hadPending, nil
			}
		}
	}
	if _, seekErr := file.Seek(0, io.SeekStart); seekErr != nil {
		return traceArchiveScanner{}, false, fmt.Errorf("seek trace file: %w", seekErr)
	}
	fresh := newTraceArchiveScanner()
	hadPending, err := fresh.scanReader(io.LimitReader(file, max(0, openSize)))
	return fresh, hadPending, err
}

func readTraceTailAnchor(file *os.File, fileSize int64) ([]byte, bool) {
	if fileSize <= 0 {
		return nil, true
	}
	buf := make([]byte, min(int64(traceTailAnchorBytes), fileSize))
	n, err := file.ReadAt(buf, fileSize-int64(len(buf)))
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false
	}
	return buf[:n], n > 0 && buf[n-1] == '\n'
}

func matchesTraceTailAnchor(file *os.File, offset int64, expected []byte) bool {
	if len(expected) == 0 || offset < int64(len(expected)) {
		return false
	}
	actual := make([]byte, len(expected))
	n, err := file.ReadAt(actual, offset-int64(len(expected)))
	return (err == nil || errors.Is(err, io.EOF)) && bytes.Equal(actual[:n], expected)
}

func appendHiddenStepCandidates(dst []searchCandidate, traceDir string, hiddenFiles map[string]bool) []searchCandidate {
	traceRoot, err := resolveWorkRoot(traceDir)
	if err != nil || len(hiddenFiles) == 0 {
		return dst
	}
	relPaths := make([]string, 0, len(hiddenFiles))
	for relPath, isHidden := range hiddenFiles {
		if isHidden && strings.TrimSpace(relPath) != "" {
			relPaths = append(relPaths, relPath)
		}
	}
	slices.Sort(relPaths)
	for _, relOut := range relPaths {
		slashed := filepath.ToSlash(strings.TrimSpace(relOut))
		if strings.HasPrefix(slashed, "/") || filepath.IsAbs(relOut) || slices.Contains(strings.Split(slashed, "/"), "..") {
			continue
		}
		cleanRel := filepath.ToSlash(filepath.Clean(filepath.FromSlash(slashed)))
		resolved, _, resolveErr := resolveReadTarget(traceRoot, filepath.FromSlash(cleanRel))
		if resolveErr != nil {
			continue
		}
		if content, _, ok := readBoundedRegularFile(resolved, maxStepOutputSearchBytes); ok {
			dst = appendCandidate(dst, SearchSourceStepOutput, "", cleanRel, scrub.ScrubText(strings.TrimRight(content, "\r\n")), 0)
		}
	}
	return dst
}

func appendCandidate(dst []searchCandidate, source HistorySearchSourceKind, ref, stepRelOut, body string, boost float64) []searchCandidate {
	freqs, docLen := countTermFreqs(body)
	if docLen == 0 {
		return dst
	}
	return append(dst, searchCandidate{source: string(source), ref: ref, stepRelOut: stepRelOut, body: body, scoreBoost: boost, termFreq: freqs, docLen: docLen})
}

func rankSearchCandidates(candidates []searchCandidate, queryTerms []string, lowerQuery string, limit int) []HistorySearchHit {
	docFreq := make(map[string]int, len(queryTerms))
	totalTokens := 0
	for _, cand := range candidates {
		totalTokens += cand.docLen
		for _, term := range queryTerms {
			if cand.termFreq[term] > 0 {
				docFreq[term]++
			}
		}
	}
	avgDocLen := max(1.0, float64(totalTokens)/float64(len(candidates)))
	idfByTerm := make(map[string]float64, len(queryTerms))
	for _, term := range queryTerms {
		df := float64(docFreq[term])
		idfByTerm[term] = math.Log(1.0 + (float64(len(candidates))-df+0.5)/(df+0.5))
	}

	var hits []HistorySearchHit
	for _, cand := range candidates {
		matched, score := 0, 0.0
		lenNorm := bm25K1 * (1.0 - bm25B + bm25B*(float64(cand.docLen)/avgDocLen))
		for _, term := range queryTerms {
			if tf := float64(cand.termFreq[term]); tf > 0 {
				matched++
				score += idfByTerm[term] * (tf * (bm25K1 + 1.0)) / (tf + lenNorm)
			}
		}
		if matched == 0 {
			continue
		}
		if lowerQuery != "" && strings.Contains(strings.ToLower(cand.body), lowerQuery) {
			score += phraseSubstringBonus
		}
		totalScore := score + cand.scoreBoost
		if math.IsNaN(totalScore) || math.IsInf(totalScore, 0) || totalScore < 0 {
			totalScore = 0
		}
		snippet, startLine, endLine := extractBestWindowSnippet(cand.body, queryTerms, idfByTerm, lowerQuery, maxHistorySnippetBytes)
		ref := cand.ref
		if HistorySearchSourceKind(cand.source) == SearchSourceStepOutput {
			ref = fmt.Sprintf("%s:L%d-L%d", cand.stepRelOut, startLine, endLine)
		}
		scrubbedSnippet, _ := truncateUTF8(scrub.ScrubText(snippet), maxHistorySnippetBytes)
		hits = append(hits, HistorySearchHit{Source: HistorySearchSourceKind(cand.source), Ref: scrub.ScrubText(ref), Score: totalScore, Snippet: scrubbedSnippet})
	}
	slices.SortFunc(hits, func(left, right HistorySearchHit) int {
		return cmp.Or(cmp.Compare(right.Score, left.Score), cmp.Compare(left.Source, right.Source), cmp.Compare(left.Ref, right.Ref))
	})
	return hits[:min(len(hits), limit)]
}

func extractBestWindowSnippet(body string, queryTerms []string, idfByTerm map[string]float64, lowerQuery string, maxBytes int) (string, int, int) {
	maxBytes = max(1, maxBytes)
	if !utf8.ValidString(body) {
		body = strings.ToValidUTF8(body, "")
	}
	lines := strings.Split(strings.TrimSuffix(body, "\n"), "\n")
	lineScores := scoreSnippetLines(lines, queryTerms, idfByTerm, lowerQuery)
	coreStart, coreEnd := findBestCoreLineSpan(lines, lineScores, maxBytes)
	if coreStart == coreEnd && len(lines[coreStart]) > maxBytes {
		return clipLongLineUTF8(lines[coreStart], queryTerms, lowerQuery, maxBytes), coreStart + 1, coreEnd + 1
	}

	curBytes := coreEnd - coreStart
	for idx := coreStart; idx <= coreEnd; idx++ {
		curBytes += len(lines[idx])
	}
	winStart, winEnd := coreStart, coreEnd
	for range snippetContextLines {
		if winStart > 0 && curBytes+1+len(lines[winStart-1]) <= maxBytes {
			winStart--
			curBytes += 1 + len(lines[winStart])
		}
		if winEnd+1 < len(lines) && curBytes+1+len(lines[winEnd+1]) <= maxBytes {
			winEnd++
			curBytes += 1 + len(lines[winEnd])
		}
	}
	capped, _ := truncateUTF8(strings.Join(lines[winStart:winEnd+1], "\n"), maxBytes)
	return capped, winStart + 1, winEnd + 1
}

func scoreSnippetLines(lines []string, queryTerms []string, idfByTerm map[string]float64, lowerQuery string) []float64 {
	probes := make([]string, len(queryTerms))
	for idx, term := range queryTerms {
		probes[idx] = term
		if slashIdx := strings.IndexByte(term, '/'); slashIdx > 0 {
			probes[idx] = term[:slashIdx]
		}
	}
	scores := make([]float64, len(lines))
	for idx, rawLine := range lines {
		line := strings.TrimSuffix(rawLine, "\r")
		lines[idx] = line
		if line == "" {
			continue
		}
		lowerLine := strings.ToLower(line)
		hasPhrase := lowerQuery != "" && strings.Contains(lowerLine, lowerQuery)
		if !hasPhrase && !containsAnyProbe(lowerLine, probes) {
			continue
		}
		freqs, docLen := countTermFreqs(line)
		var lineScore float64
		for _, term := range queryTerms {
			if docLen > 0 && freqs[term] > 0 {
				lineScore += idfByTerm[term] + 0.05*float64(freqs[term])
			}
		}
		if hasPhrase {
			lineScore += phraseSubstringBonus
		}
		if lineScore > 0 && !math.IsNaN(lineScore) && !math.IsInf(lineScore, 0) {
			scores[idx] = lineScore
		}
	}
	return scores
}

func containsAnyProbe(lowerLine string, probes []string) bool {
	for _, probe := range probes {
		if probe != "" && strings.Contains(lowerLine, probe) {
			return true
		}
	}
	return false
}

// findBestCoreLineSpan locates the highest-scoring contiguous line span fitting maxBytes in O(L) time,
// breaking ties by shorter line count (end-start) and then earlier start index.
func findBestCoreLineSpan(lines []string, lineScores []float64, maxBytes int) (int, int) {
	if len(lines) == 0 {
		return 0, 0
	}
	coreStart, coreEnd, bestScore := 0, 0, -1.0
	prefixScore := make([]float64, len(lines)+1)
	for idx, rawScore := range lineScores {
		score := max(0.0, rawScore)
		if math.IsNaN(score) || math.IsInf(score, 0) {
			score = 0
		}
		prefixScore[idx+1] = prefixScore[idx] + score
		if score > bestScore+1e-9 {
			bestScore, coreStart, coreEnd = score, idx, idx
		}
	}

	left, winBytes := 0, 0
	for right, line := range lines {
		if len(line) > maxBytes {
			left, winBytes = right+1, 0
			continue
		}
		if right > left {
			winBytes += 1 + len(line)
		} else {
			winBytes = len(line)
		}
		for left < right && (winBytes > maxBytes || lineScores[left] <= 0) {
			winBytes -= len(lines[left]) + 1
			left++
		}
		if right == left || lineScores[right] <= 0 {
			continue
		}
		spanScore := prefixScore[right+1] - prefixScore[left]
		if spanScore > bestScore+1e-9 || (math.Abs(spanScore-bestScore) <= 1e-9 && right-left < coreEnd-coreStart) {
			bestScore, coreStart, coreEnd = spanScore, left, right
		}
	}
	return coreStart, coreEnd
}

func clipLongLineUTF8(line string, queryTerms []string, lowerQuery string, maxBytes int) string {
	if !utf8.ValidString(line) {
		line = strings.ToValidUTF8(line, "")
	}
	if len(line) <= maxBytes {
		return line
	}
	lowerLine := strings.ToLower(line)
	anchor := -1
	if lowerQuery != "" {
		anchor = strings.Index(lowerLine, lowerQuery)
	}
	for _, term := range queryTerms {
		if idx := strings.Index(lowerLine, term); anchor < 0 && term != "" && idx >= 0 {
			anchor = idx
		}
	}
	start := max(0, min(max(0, anchor), len(line)-1)-maxBytes/3)
	for start < len(line) && !utf8.RuneStart(line[start]) {
		start++
	}
	if maxBytes < 6 {
		chunk, _ := truncateUTF8(line[start:], maxBytes)
		return chunk
	}
	prefix := ""
	if start > 0 {
		prefix = "..."
	}
	if budget := maxBytes - len(prefix); len(line[start:]) <= budget {
		return prefix + line[start:]
	}
	chunk, _ := truncateUTF8(line[start:], max(0, maxBytes-len(prefix)-3))
	return prefix + chunk + "..."
}
