// search_filter.go contains the pure search_history argument, turn-range, glob,
// candidate filtering, and queryless ordering helpers.
package hyperion

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"hyperion/internal/scrub"
)

type searchHistoryArgs struct {
	Intent                string `json:"intent,omitempty"`
	Query                 string `json:"query,omitempty"`
	Limit                 int    `json:"limit,omitempty"`
	Ref                   string `json:"ref,omitempty"`
	ContextSeqs           int    `json:"context_seqs,omitempty"`
	StartLine             int    `json:"start_line,omitempty"`
	EndLine               int    `json:"end_line,omitempty"`
	SessionScope          string `json:"session_scope,omitempty"`
	SessionID             string `json:"session_id,omitempty"`
	ListWorkspaceSessions bool   `json:"list_workspace_sessions,omitempty"`
	EventType             string `json:"event_type,omitempty"`
	PathGlob              string `json:"path_glob,omitempty"`
	TurnRange             string `json:"turn_range,omitempty"`
}

// parseSearchHistoryArgs decodes and validates structured search_history arguments.
// Keeping this parser beside the tool schema makes the wire contract identical for
// callers that do not use the JSON schema validator.
func parseSearchHistoryArgs(raw []byte) (searchHistoryArgs, error) {
	var args searchHistoryArgs
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&args); err != nil {
		return searchHistoryArgs{}, fmt.Errorf("invalid %s JSON arguments: %w", searchHistoryToolName, err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return searchHistoryArgs{}, fmt.Errorf("invalid %s JSON arguments: trailing data", searchHistoryToolName)
		}
		return searchHistoryArgs{}, fmt.Errorf("invalid %s JSON arguments: %w", searchHistoryToolName, err)
	}
	args.EventType = strings.TrimSpace(args.EventType)
	args.PathGlob = filepath.ToSlash(strings.TrimSpace(args.PathGlob))
	args.TurnRange = strings.TrimSpace(args.TurnRange)
	args.SessionScope = strings.TrimSpace(args.SessionScope)
	if err := validateSearchHistoryArgs(args); err != nil {
		return searchHistoryArgs{}, err
	}
	return args, nil
}

func validateSearchHistoryArgs(args searchHistoryArgs) error {
	if args.Limit < 0 || args.Limit > maxHistoryHitLimit {
		return fmt.Errorf("invalid limit %d: expected 1-%d", args.Limit, maxHistoryHitLimit)
	}
	if args.ContextSeqs < 0 || args.ContextSeqs > maxContextSeqs {
		return fmt.Errorf("invalid context_seqs %d: expected 0-%d", args.ContextSeqs, maxContextSeqs)
	}
	if args.StartLine < 0 || args.EndLine < 0 || (args.StartLine > 0 && args.EndLine > 0 && args.EndLine < args.StartLine) {
		return errors.New("invalid line range: expected positive start_line <= end_line")
	}
	if err := validateSearchHistoryFilters(args.EventType, args.PathGlob, args.TurnRange); err != nil {
		return err
	}
	if err := validateSessionScope(args.SessionScope); err != nil {
		return err
	}
	if strings.TrimSpace(args.Query) == "" && strings.TrimSpace(args.Ref) == "" && !args.ListWorkspaceSessions && !hasSearchHistoryFilters(args) {
		return errors.New("missing required argument: query or ref")
	}
	return nil
}

func hasSearchHistoryFilters(args searchHistoryArgs) bool {
	return strings.TrimSpace(args.EventType) != "" || strings.TrimSpace(args.PathGlob) != "" || strings.TrimSpace(args.TurnRange) != ""
}

func validateSearchHistoryFilters(eventType, pathGlob, turnRange string) error {
	eventType = strings.TrimSpace(eventType)
	if eventType != "" && !slices.Contains(searchHistoryEventTypes, eventType) {
		return fmt.Errorf("invalid event_type %q: expected one of %s", eventType, strings.Join(searchHistoryEventTypes, ", "))
	}
	if strings.TrimSpace(pathGlob) != "" {
		if err := validateSearchHistoryPathGlob(pathGlob); err != nil {
			return err
		}
	}
	if strings.TrimSpace(turnRange) != "" {
		if _, err := parseSearchHistoryTurnRange(turnRange); err != nil {
			return err
		}
	}
	return nil
}

func validateSearchHistoryPathGlob(pattern string) error {
	pattern = filepath.ToSlash(strings.TrimSpace(pattern))
	if pattern == "" || strings.HasPrefix(pattern, "/") || strings.IndexByte(pattern, 0) >= 0 {
		return fmt.Errorf("invalid path_glob %q", pattern)
	}
	for _, segment := range strings.Split(pattern, "/") {
		if segment == ".." || segment == "." {
			return fmt.Errorf("invalid path_glob %q: path traversal is not allowed", pattern)
		}
		if _, err := filepath.Match(segment, ""); err != nil {
			return fmt.Errorf("invalid path_glob %q: %w", pattern, err)
		}
	}
	return nil
}

type searchHistoryTurnRange struct {
	min, max                   int
	minInclusive, maxInclusive bool
}

func parseSearchHistoryTurnRange(raw string) (searchHistoryTurnRange, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return searchHistoryTurnRange{}, errors.New("turn_range must not be empty")
	}
	parseInt := func(value string) (int, error) {
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("invalid turn_range %q: turns must be positive integers", raw)
		}
		return n, nil
	}
	if strings.HasPrefix(s, ">=") || strings.HasPrefix(s, "<=") || strings.HasPrefix(s, ">") || strings.HasPrefix(s, "<") {
		operator := s[:1]
		if len(s) > 1 && (s[:2] == ">=" || s[:2] == "<=") {
			operator, s = s[:2], s[2:]
		} else {
			s = s[1:]
		}
		n, err := parseInt(s)
		if err != nil {
			return searchHistoryTurnRange{}, err
		}
		r := searchHistoryTurnRange{min: n, max: int(^uint(0) >> 1), minInclusive: operator == ">=", maxInclusive: false}
		if operator[0] == '<' {
			r = searchHistoryTurnRange{min: 0, max: n, minInclusive: true, maxInclusive: operator == "<="}
		}
		return r, nil
	}
	separator := ""
	if strings.Contains(s, "..") {
		separator = ".."
	} else if strings.Contains(s, "-") {
		separator = "-"
	}
	if separator == "" {
		n, err := parseInt(s)
		if err != nil {
			return searchHistoryTurnRange{}, err
		}
		return searchHistoryTurnRange{min: n, max: n, minInclusive: true, maxInclusive: true}, nil
	}
	parts := strings.Split(s, separator)
	if len(parts) != 2 {
		return searchHistoryTurnRange{}, fmt.Errorf("invalid turn_range %q", raw)
	}
	lo, err := parseInt(parts[0])
	if err != nil {
		return searchHistoryTurnRange{}, err
	}
	hi, err := parseInt(parts[1])
	if err != nil {
		return searchHistoryTurnRange{}, err
	}
	if lo > hi {
		return searchHistoryTurnRange{}, fmt.Errorf("invalid turn_range %q: start exceeds end", raw)
	}
	return searchHistoryTurnRange{min: lo, max: hi, minInclusive: true, maxInclusive: true}, nil
}

func (r searchHistoryTurnRange) contains(turn int) bool {
	if turn < r.min || turn > r.max {
		return false
	}
	if turn == r.min && !r.minInclusive || turn == r.max && !r.maxInclusive {
		return false
	}
	return true
}

func hasHistorySearchFilters(input HistorySearchInput) bool {
	return strings.TrimSpace(input.EventType) != "" || strings.TrimSpace(input.PathGlob) != "" || strings.TrimSpace(input.TurnRange) != ""
}

// enumerateSearchCandidates renders a filter-only search in recency order. It
// intentionally does not use the BM25 sorter because a missing query has no
// relevance score to rank against.
func enumerateSearchCandidates(candidates []searchCandidate, limit int, workspaceOrder bool) []HistorySearchHit {
	if limit <= 0 {
		limit = defaultHistoryHitLimit
	}
	ordered := make([]searchCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		ordered = append(ordered, enrichSearchCandidate(candidate))
	}
	slices.SortStableFunc(ordered, func(left, right searchCandidate) int {
		if workspaceOrder && left.sessionOrder != right.sessionOrder {
			if left.sessionOrder < right.sessionOrder {
				return -1
			}
			return 1
		}
		if left.seq != right.seq {
			if left.seq > right.seq {
				return -1
			}
			return 1
		}
		return strings.Compare(left.ref, right.ref)
	})

	budget := snippetByteBudgetForLimit(limit)
	hits := make([]HistorySearchHit, 0, min(limit, len(ordered)))
	seen := make(map[string]struct{}, len(ordered))
	for _, candidate := range ordered {
		snippet, startLine, endLine := extractBestWindowSnippet(candidate.body, nil, nil, "", budget)
		ref := candidate.ref
		if HistorySearchSourceKind(candidate.source) == SearchSourceStepOutput {
			ref = fmt.Sprintf("%s:L%d-L%d", candidate.stepRelOut, startLine, endLine)
		}
		if candidate.sessionID != "" {
			ref = prefixWorkspaceRef(candidate.sessionID, ref)
		}
		scrubbedSnippet, _ := truncateUTF8(scrub.ScrubText(strings.TrimSpace(snippet)), budget)
		fingerprint := normalizeSnippetFingerprint(scrubbedSnippet)
		if fingerprint != "" {
			if _, exists := seen[fingerprint]; exists {
				continue
			}
			seen[fingerprint] = struct{}{}
		}
		hits = append(hits, HistorySearchHit{
			Source: HistorySearchSourceKind(candidate.source), Ref: scrub.ScrubText(ref), Score: 1.0, Snippet: scrubbedSnippet,
		})
		if len(hits) >= limit {
			break
		}
	}
	return applyHistorySearchTotalBudget(hits)
}

func filterSearchCandidates(candidates []searchCandidate, input HistorySearchInput) []searchCandidate {
	var turnRange searchHistoryTurnRange
	if strings.TrimSpace(input.TurnRange) != "" {
		turnRange, _ = parseSearchHistoryTurnRange(input.TurnRange)
	}
	eventType := strings.TrimSpace(input.EventType)
	pathGlob := strings.TrimSpace(input.PathGlob)
	filtered := make([]searchCandidate, 0, len(candidates))
	for _, original := range candidates {
		cand := enrichSearchCandidate(original)
		if cand.filterOnly && eventType == "" {
			continue
		}
		if eventType != "" && cand.eventType != eventType {
			continue
		}
		if pathGlob != "" && !candidateMatchesPathGlob(cand, pathGlob) {
			continue
		}
		if input.TurnRange != "" && (cand.turn <= 0 || !turnRange.contains(cand.turn)) {
			continue
		}
		filtered = append(filtered, cand)
	}
	return filtered
}

func enrichSearchCandidate(cand searchCandidate) searchCandidate {
	if cand.eventType == "" {
		switch HistorySearchSourceKind(cand.source) {
		case SearchSourceStepOutput:
			cand.eventType = "code_step"
		case SearchSourceCompartment:
			cand.eventType = "compaction"
		case SearchSourceArchivedMessage:
			lowerRef := strings.ToLower(cand.ref)
			switch {
			case strings.Contains(lowerRef, "tool_results"):
				cand.eventType = "tool_results"
			case strings.Contains(lowerRef, ", user)"):
				cand.eventType = "user_message"
			default:
				cand.eventType = "assistant_message"
			}
		case SearchSourceTraceEvent:
			lowerRef := strings.ToLower(cand.ref)
			switch {
			case strings.HasPrefix(lowerRef, "step #"):
				cand.eventType = "code_step"
			case strings.HasPrefix(lowerRef, "file_edit "):
				cand.eventType = "file_edit"
			}
		}
	}
	if cand.turn <= 0 {
		cand.turn = parseTurnFromSearchRef(cand.ref)
	}
	if cand.seq <= 0 {
		cand.seq = parseSeqFromSearchRef(cand.ref)
	}
	if len(cand.paths) == 0 {
		cand.paths = candidatePaths(cand)
	}
	return cand
}

func parseSeqFromSearchRef(ref string) int {
	lower := strings.ToLower(ref)
	for _, marker := range []string{"seq #", "seq "} {
		start := strings.Index(lower, marker)
		if start < 0 {
			continue
		}
		start += len(marker)
		end := start
		for end < len(ref) && ref[end] >= '0' && ref[end] <= '9' {
			end++
		}
		if n, err := strconv.Atoi(ref[start:end]); err == nil {
			return n
		}
	}
	return 0
}

func parseTurnFromSearchRef(ref string) int {
	marker := "(turn "
	start := strings.Index(strings.ToLower(ref), marker)
	if start < 0 {
		return 0
	}
	start += len(marker)
	end := start
	for end < len(ref) && ref[end] >= '0' && ref[end] <= '9' {
		end++
	}
	n, _ := strconv.Atoi(ref[start:end])
	return n
}

func candidatePaths(cand searchCandidate) []string {
	paths := make([]string, 0, 4)
	if rel := filepath.ToSlash(strings.TrimSpace(cand.stepRelOut)); rel != "" {
		paths = append(paths, rel)
	}
	for _, line := range strings.Split(cand.body, "\n") {
		line = strings.TrimSpace(line)
		for _, key := range []string{"out_file:", "path:", "changed_files:"} {
			if strings.HasPrefix(line, key) {
				for _, value := range strings.Fields(strings.TrimSpace(strings.TrimPrefix(line, key))) {
					if value != "" {
						paths = append(paths, filepath.ToSlash(strings.TrimSpace(value)))
					}
				}
			}
		}
	}
	if strings.HasPrefix(strings.ToLower(cand.ref), "file_edit ") {
		if end := strings.Index(strings.ToLower(cand.ref), " (turn "); end > len("file_edit ") {
			paths = append(paths, strings.TrimSpace(cand.ref[len("file_edit "):end]))
		}
	}
	return slices.Compact(paths)
}

func candidateMatchesPathGlob(cand searchCandidate, pattern string) bool {
	pattern = strings.TrimSpace(pattern)
	for _, path := range cand.paths {
		if matchSearchHistoryPathGlob(filepath.ToSlash(strings.TrimSpace(pattern)), path) {
			return true
		}
	}
	return false
}

func matchSearchHistoryPathGlob(pattern, path string) bool {
	pattern, path = filepath.ToSlash(pattern), filepath.ToSlash(path)
	var match func(int, int) bool
	memo := make(map[[2]int]bool)
	seen := make(map[[2]int]bool)
	match = func(pi, si int) bool {
		key := [2]int{pi, si}
		if seen[key] {
			return memo[key]
		}
		seen[key] = true
		var ok bool
		switch {
		case pi == len(pattern):
			ok = si == len(path)
		case strings.HasPrefix(pattern[pi:], "**/"):
			ok = match(pi+3, si) || (si < len(path) && match(pi, si+1))
		case pattern[pi] == '*':
			ok = match(pi+1, si) || (si < len(path) && path[si] != '/' && match(pi, si+1))
		case pattern[pi] == '?':
			ok = si < len(path) && path[si] != '/' && match(pi+1, si+1)
		default:
			ok = si < len(path) && pattern[pi] == path[si] && match(pi+1, si+1)
		}
		memo[key] = ok
		return ok
	}
	return match(0, 0)
}
