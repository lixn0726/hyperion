// search_tool.go implements the built-in search_history retrieval tool:
//   - Visibility filter strictly excludes TierP1 compartments and active Live Tail messages (seq > CoveredThroughSeq).
//   - BM25 + phrase ranker, adaptive snippet budget, cross-source deduplication, confined ref read-through, and trace index cache.
package hyperion

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"hyperion/internal/scrub"
	"hyperion/model"
)

const (
	searchHistoryToolName         = "search_history"
	defaultHistoryHitLimit        = 5
	maxHistoryHitLimit            = 20
	maxHistorySnippetBytes        = 512
	maxHistorySnippetBytesCompact = 1600
	// maxHistorySearchTotalBytes caps the aggregate snippet+ref bytes of one
	// keyword-search response (~4 KiB) so a wide limit cannot dump many KiB
	// of hits into context at once; hits are trimmed/dropped in rank order.
	maxHistorySearchTotalBytes    = 4096
	historyHitFormatOverheadBytes = 32
	maxStepOutputSearchBytes      = 1024 * 1024
	snippetContextLines           = 2
	// maxContextSeqs bounds the optional neighbours included around an exact
	// seq:N ref (context_seqs); the default includes none.
	maxContextSeqs       = 10
	bm25K1               = 1.2
	bm25B                = 0.75
	phraseSubstringBonus = 3.0
	hiddenTierP5Boost    = 0.5
	traceTailAnchorBytes = 64
)

var searchHistoryEventTypes = []string{
	"user_message", "assistant_message", "tool_results", "code_step",
	"file_edit", "turn_summary", "compaction",
}

// SearchHistoryToolDef returns the static schema definition for the session history search tool.
func SearchHistoryToolDef() model.ToolDef {
	props := map[string]any{
		"intent":                  map[string]any{"type": "string", "description": "Short reason for this history lookup."},
		"query":                   map[string]any{"type": "string", "description": "Keywords, symbol name, or phrase to locate in compacted session history."},
		"limit":                   map[string]any{"type": "integer", "description": "Maximum ranked matches to return (1-20; default 5). Limits <= 3 raise per-hit snippet budget to 1,600 bytes (512 otherwise); total capped ~4 KiB.", "minimum": 1, "maximum": maxHistoryHitLimit, "default": defaultHistoryHitLimit},
		"ref":                     map[string]any{"type": "string", "description": "Optional archived ref (e.g. 'steps/018_foo.out.txt', 'C1', 'C1:raw', 'index', or 'seq:14') to inspect. Exact 'seq:N' returns only N."},
		"context_seqs":            map[string]any{"type": "integer", "description": "Neighbours each side for exact 'seq:N' (0-10; default 0).", "minimum": 0, "maximum": maxContextSeqs, "default": 0},
		"start_line":              map[string]any{"type": "integer", "description": "Optional 1-based start line when inspecting a specific ref.", "minimum": 1},
		"end_line":                map[string]any{"type": "integer", "description": "Optional 1-based inclusive end line when inspecting a specific ref.", "minimum": 1},
		"session_scope":           map[string]any{"type": "string", "enum": []string{"current", "workspace"}, "default": "current", "description": "Search only this session or all persisted sessions in this workspace."},
		"session_id":              map[string]any{"type": "string", "description": "Exact or unique prefix session ID within this workspace for query or ref inspection."},
		"list_workspace_sessions": map[string]any{"type": "boolean", "description": "List recent persisted sessions in this workspace with summary metadata."},
		"event_type":              map[string]any{"type": "string", "enum": searchHistoryEventTypes, "description": "Restrict results to one trace event type (user_message, assistant_message, tool_results, code_step, file_edit, turn_summary, or compaction)."},
		"path_glob":               map[string]any{"type": "string", "description": "Match edited, changed, or step-output paths with *, ?, and recursive **/ globs such as **/main.go or sdk/*.go."},
		"turn_range":              map[string]any{"type": "string", "description": "Select turns with 10-20, 10..20, >10, >=10, <5, <=5, or exact 12 syntax."},
	}
	return model.ToolDef{
		Name:        searchHistoryToolName,
		Description: "Search compacted session history, archived messages, saved step outputs, or persisted sessions in this workspace. Use query, structured event/path/turn filters (query may be omitted when a filter is present), or ref with optional line bounds. Exact 'seq:N' returns only seq N (see context_seqs). Automatically excludes current-session items already visible in the active conversation tail.",
		Parameters: map[string]any{
			"type":                 "object",
			"properties":           props,
			"additionalProperties": false,
		},
	}
}

// HistorySearchSourceKind classifies where a retrieved session history hit originated.
type HistorySearchSourceKind string

const (
	SearchSourceCompartment      HistorySearchSourceKind = "compartment"
	SearchSourceArchivedMessage  HistorySearchSourceKind = "archived_message"
	SearchSourceStepOutput       HistorySearchSourceKind = "step_output"
	SearchSourceTraceEvent       HistorySearchSourceKind = "trace_event"
	SearchSourceWorkspaceSession HistorySearchSourceKind = "workspace_session"
)

// HistorySearchHit represents one ranked, scrubbed snippet retrieved from non-visible session history.
type HistorySearchHit struct {
	Source  HistorySearchSourceKind `json:"source"`
	Ref     string                  `json:"ref"`
	Score   float64                 `json:"score"`
	Snippet string                  `json:"snippet"`
}

// HistorySearchInput supplies query or ref parameters, visibility cutoffs, and session storage locations.
type HistorySearchInput struct {
	Query string
	Limit int
	Ref   string
	// ContextSeqs expands an exact ref "seq:N" by this many neighbouring
	// seqs on each side. Zero (the default) returns only seq N itself.
	ContextSeqs           int
	StartLine             int
	EndLine               int
	Compartments          []Compartment
	ActiveM0Tiers         map[int]DecayTier  // Compartment.ID -> rendered DecayTier in m[0]; m[1] segments are TierP1
	CoveredThroughSeq     int                // Highest sequence ID folded into m[0]/m[1]
	ArchivedMessages      []SequencedMessage // Used when TraceFile == "" (in-memory sessions)
	TraceFile             string             // Path to session trace.jsonl
	TraceDir              string             // Session trace dir containing steps/*.out.txt
	HiddenStepFiles       map[string]bool    // Relative step output paths that are compacted, frozen, or truncated
	TraceCache            *TraceSearchCache  // Optional concurrency-safe cached trace.jsonl archive index
	SessionScope          string
	TargetSessionID       string
	ListWorkspaceSessions bool
	EventType             string
	PathGlob              string
	TurnRange             string
	WorkspaceTraceRoot    string
	WorkspaceDir          string
	CurrentSessionID      string
}

type searchCandidate struct {
	source, ref, stepRelOut, body string
	sessionID                     string
	eventType                     string
	turn                          int
	seq                           int
	paths                         []string
	filterOnly                    bool
	sessionOrder                  int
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

// SearchSessionHistory searches non-visible compartments, archived messages, and hidden step outputs,
// or reads a confined line span when input.Ref is specified.
func SearchSessionHistory(input HistorySearchInput) ([]HistorySearchHit, error) {
	if err := validateSearchHistoryFilters(input.EventType, input.PathGlob, input.TurnRange); err != nil {
		return nil, err
	}
	workspaceRef := strings.HasPrefix(strings.ToLower(strings.TrimSpace(input.Ref)), "session:")
	if input.ListWorkspaceSessions || strings.TrimSpace(input.TargetSessionID) != "" || strings.EqualFold(strings.TrimSpace(input.SessionScope), "workspace") || workspaceRef || hasWorkspaceSessionRef(input.Ref) {
		return searchWorkspaceHistory(input)
	}
	if err := validateSessionScope(input.SessionScope); err != nil {
		return nil, err
	}
	return searchCurrentSessionHistory(input)
}

func searchCurrentSessionHistory(input HistorySearchInput) ([]HistorySearchHit, error) {
	if strings.TrimSpace(input.Ref) != "" {
		return inspectArchivedRef(input)
	}
	trimmedQuery := strings.TrimSpace(input.Query)
	if trimmedQuery == "" && !hasHistorySearchFilters(input) {
		return nil, errors.New("query or ref must not be empty")
	}
	limit := defaultHistoryHitLimit
	if input.Limit > 0 {
		limit = min(input.Limit, maxHistoryHitLimit)
	}
	queryTerms := tokenizeSearchText(trimmedQuery)
	slices.Sort(queryTerms)
	if queryTerms = slices.Compact(queryTerms); len(queryTerms) == 0 {
		if trimmedQuery == "" {
			queryTerms = nil
		} else {
			return nil, nil
		}
	}
	candidates, err := collectSearchCandidates(input)
	if err != nil || len(candidates) == 0 {
		return nil, err
	}
	candidates = filterSearchCandidates(candidates, input)
	if trimmedQuery == "" {
		return enumerateSearchCandidates(candidates, limit, false), nil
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
		candidates = appendInMemoryArchivedCandidates(candidates, input.ArchivedMessages, input.CoveredThroughSeq)
	}
	return appendHiddenStepCandidates(candidates, input.TraceDir, input.HiddenStepFiles), nil
}

func appendInMemoryArchivedCandidates(dst []searchCandidate, archived []SequencedMessage, coveredThroughSeq int) []searchCandidate {
	turn := 0
	for _, entry := range archived {
		if entry.Seq > 0 && entry.Msg.Role == model.RoleUser && !hasToolResultBlock(entry.Msg) {
			turn++
		}
		if cand, ok := buildArchivedMessageCandidate(entry.Seq, turn, entry.Msg); ok && entry.Seq <= coveredThroughSeq {
			dst = append(dst, cand)
		}
	}
	return dst
}

func (c *TraceSearchCache) appendArchivedCandidates(dst []searchCandidate, traceFile string, coveredThroughSeq int) ([]searchCandidate, error) {
	cleanPath := filepath.Clean(traceFile)
	c.mu.Lock()
	defer c.mu.Unlock()

	fileStat, err := os.Stat(cleanPath)
	if err != nil && errors.Is(err, os.ErrNotExist) {
		if c.tracePath == cleanPath {
			c.clearLocked()
		}
		return dst, nil
	}
	if err != nil {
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
	if resumed, hadPending, ok := c.tryIncrementalScanLocked(file, cleanPath, openSize); ok {
		return resumed, hadPending, nil
	}
	if _, seekErr := file.Seek(0, io.SeekStart); seekErr != nil {
		return traceArchiveScanner{}, false, fmt.Errorf("seek trace file: %w", seekErr)
	}
	fresh := newTraceArchiveScanner()
	hadPending, err := fresh.scanReader(io.LimitReader(file, max(0, openSize)))
	return fresh, hadPending, err
}

func (c *TraceSearchCache) tryIncrementalScanLocked(file *os.File, cleanPath string, openSize int64) (traceArchiveScanner, bool, bool) {
	if c.tracePath != cleanPath || !c.cleanEOF || c.fileSize <= 0 || openSize <= c.fileSize || !matchesTraceTailAnchor(file, c.fileSize, c.tailAnchor) {
		return traceArchiveScanner{}, false, false
	}
	if _, seekErr := file.Seek(c.fileSize, io.SeekStart); seekErr != nil {
		return traceArchiveScanner{}, false, false
	}
	resumed := c.state
	resumed.entries = slices.Clone(c.state.entries)
	hadPending, err := resumed.scanReader(io.LimitReader(file, openSize-c.fileSize))
	return resumed, hadPending, err == nil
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
			before := len(dst)
			dst = appendCandidate(dst, SearchSourceStepOutput, "", cleanRel, scrub.ScrubText(strings.TrimRight(content, "\r\n")), 0)
			if len(dst) > before {
				dst[len(dst)-1].paths = []string{cleanRel}
			}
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
	idfByTerm, avgDocLen := computeQueryCorpusStats(candidates, queryTerms)
	snippetBudget := snippetByteBudgetForLimit(limit)
	rawHits := make([]HistorySearchHit, 0, len(candidates))
	for _, cand := range candidates {
		totalScore, matched := scoreSearchCandidate(cand, queryTerms, idfByTerm, lowerQuery, avgDocLen)
		if !matched {
			continue
		}
		snippet, startLine, endLine := extractBestWindowSnippet(cand.body, queryTerms, idfByTerm, lowerQuery, snippetBudget)
		ref := cand.ref
		if HistorySearchSourceKind(cand.source) == SearchSourceStepOutput {
			ref = fmt.Sprintf("%s:L%d-L%d", cand.stepRelOut, startLine, endLine)
		}
		if cand.sessionID != "" {
			ref = prefixWorkspaceRef(cand.sessionID, ref)
		}
		scrubbedSnippet, _ := truncateUTF8(scrub.ScrubText(snippet), snippetBudget)
		rawHits = append(rawHits, HistorySearchHit{
			Source: HistorySearchSourceKind(cand.source), Ref: scrub.ScrubText(ref), Score: totalScore, Snippet: scrubbedSnippet,
		})
	}
	return deduplicateAndSortHits(rawHits, limit)
}

func computeQueryCorpusStats(candidates []searchCandidate, queryTerms []string) (map[string]float64, float64) {
	docFreq := make(map[string]int, len(queryTerms))
	totalTokens := 0
	for _, cand := range candidates {
		totalTokens += cand.docLen
		countMatchedTerms(docFreq, cand.termFreq, queryTerms)
	}
	avgDocLen := max(1.0, float64(totalTokens)/float64(len(candidates)))
	idfByTerm := make(map[string]float64, len(queryTerms))
	for _, term := range queryTerms {
		df := float64(docFreq[term])
		idfByTerm[term] = math.Log(1.0 + (float64(len(candidates))-df+0.5)/(df+0.5))
	}
	return idfByTerm, avgDocLen
}

func countMatchedTerms(docFreq, termFreq map[string]int, queryTerms []string) {
	for _, term := range queryTerms {
		if termFreq[term] > 0 {
			docFreq[term]++
		}
	}
}

func scoreSearchCandidate(cand searchCandidate, queryTerms []string, idfByTerm map[string]float64, lowerQuery string, avgDocLen float64) (float64, bool) {
	if len(queryTerms) == 0 {
		return max(0, cand.scoreBoost), true
	}
	matched, score := 0, 0.0
	lenNorm := bm25K1 * (1.0 - bm25B + bm25B*(float64(cand.docLen)/avgDocLen))
	for _, term := range queryTerms {
		if tf := float64(cand.termFreq[term]); tf > 0 {
			matched++
			score += idfByTerm[term] * (tf * (bm25K1 + 1.0)) / (tf + lenNorm)
		}
	}
	if matched == 0 {
		return 0, false
	}
	if lowerQuery != "" && strings.Contains(strings.ToLower(cand.body), lowerQuery) {
		score += phraseSubstringBonus
	}
	totalScore := score + cand.scoreBoost
	if math.IsNaN(totalScore) || math.IsInf(totalScore, 0) || totalScore < 0 {
		totalScore = 0
	}
	return totalScore, true
}
