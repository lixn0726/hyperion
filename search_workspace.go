package hyperion

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"hyperion/internal/scrub"
)

const (
	maxWorkspaceSearchSessions = 32
	maxWorkspaceStepFiles      = 32
)

func validateSessionScope(scope string) error {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "", "current", "workspace":
		return nil
	default:
		return fmt.Errorf("invalid session_scope %q: expected current or workspace", scope)
	}
}

func searchWorkspaceHistory(input HistorySearchInput) ([]HistorySearchHit, error) {
	if inner, target, ok := splitWorkspaceSessionRef(input.Ref); ok {
		if target == "" {
			return nil, errors.New("invalid workspace session ref: missing session ID")
		}
		requestedSession := strings.TrimSpace(input.TargetSessionID)
		if requestedSession != "" && requestedSession != target {
			return nil, fmt.Errorf("conflicting session_id %q and ref session %q", scrub.ScrubText(requestedSession), scrub.ScrubText(target))
		}
		input.TargetSessionID = target
		input.Ref = inner
	} else if strings.HasPrefix(strings.ToLower(strings.TrimSpace(input.Ref)), "session:") {
		return nil, fmt.Errorf("invalid workspace ref %q: expected 'session:<id> | <inner_ref>' or pass session_id separately", scrub.ScrubText(input.Ref))
	}
	if err := validateSessionScope(input.SessionScope); err != nil {
		return nil, err
	}
	input.TargetSessionID = strings.TrimSpace(input.TargetSessionID)
	if !input.ListWorkspaceSessions && input.TargetSessionID != "" && input.CurrentSessionID != "" && input.TargetSessionID == input.CurrentSessionID {
		input.TargetSessionID = ""
		input.SessionScope = "current"
		return searchCurrentSessionHistory(input)
	}
	root, err := resolveWorkspaceTraceRoot(input.WorkspaceTraceRoot)
	if err != nil {
		return nil, err
	}
	summaries, err := listWorkspaceSummaries(root, input.WorkspaceDir)
	if err != nil {
		return nil, err
	}
	if input.ListWorkspaceSessions {
		return listWorkspaceSessionHits(summaries, input), nil
	}
	if strings.TrimSpace(input.TargetSessionID) != "" {
		summary, err := resolveWorkspaceSession(summaries, input.TargetSessionID)
		if err != nil {
			return nil, err
		}
		if summary.SessionID == input.CurrentSessionID {
			input.TargetSessionID = ""
			input.SessionScope = "current"
			return searchCurrentSessionHistory(input)
		}
		target, scan, err := persistedSessionInput(root, summary, input.Ref, input.WorkspaceDir)
		if err != nil {
			return nil, err
		}
		target.Query, target.Limit = input.Query, input.Limit
		target.Ref, target.ContextSeqs, target.StartLine, target.EndLine = input.Ref, input.ContextSeqs, input.StartLine, input.EndLine
		target.EventType, target.PathGlob, target.TurnRange = input.EventType, input.PathGlob, input.TurnRange
		target.TraceCache = input.TraceCache
		hits, err := searchPersistedSession(target, scan)
		return prefixWorkspaceHitRefs(hits, summary.SessionID), err
	}
	if !strings.EqualFold(strings.TrimSpace(input.SessionScope), "workspace") {
		return searchCurrentSessionHistory(input)
	}
	query := strings.TrimSpace(input.Query)
	if query == "" && !hasHistorySearchFilters(input) {
		return nil, errors.New("query or ref must not be empty")
	}
	limit := normalizeWorkspaceLimit(input.Limit, defaultHistoryHitLimit, maxHistoryHitLimit)
	currentCandidates, err := collectSearchCandidates(input)
	if err != nil {
		return nil, err
	}
	currentCandidates = filterSearchCandidates(currentCandidates, input)
	candidates := currentCandidates
	triaged := triageWorkspaceSummaries(summaries, input)
	for _, candidate := range triaged {
		summary := candidate.summary
		if summary.SessionID == input.CurrentSessionID {
			continue
		}
		target, scan, loadErr := persistedSessionInput(root, summary, "", input.WorkspaceDir)
		if loadErr != nil {
			continue
		}
		target.Query, target.Limit = input.Query, input.Limit
		target.EventType, target.PathGlob, target.TurnRange = input.EventType, input.PathGlob, input.TurnRange
		target.TraceCache = input.TraceCache
		metadata := appendWorkspaceMetadataCandidate(nil, summary, candidate.sessionOrder)
		candidates = append(candidates, filterSearchCandidates(metadata, input)...)
		historical := collectPersistedSessionCandidates(target, scan)
		for i := range historical {
			historical[i].sessionID = summary.SessionID
			historical[i].sessionOrder = candidate.sessionOrder
		}
		candidates = append(candidates, filterSearchCandidates(historical, target)...)
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	terms := compactSearchTerms(query)
	if len(terms) == 0 {
		if !hasHistorySearchFilters(input) {
			return nil, nil
		}
		return enumerateSearchCandidates(candidates, limit, true), nil
	}
	return rankSearchCandidates(candidates, terms, strings.ToLower(query), limit), nil
}

func resolveWorkspaceTraceRoot(root string) (string, error) {
	trimmed := strings.TrimSpace(root)
	if trimmed == "" {
		return "", errors.New("workspace trace root is required")
	}
	clean := filepath.Clean(trimmed)
	abs, err := filepath.Abs(clean)
	if err != nil {
		return "", fmt.Errorf("resolve workspace trace root: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("resolve workspace trace root: %w", err)
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", errors.New("workspace trace root is not a directory")
	}
	return filepath.Clean(resolved), nil
}

func listWorkspaceSummaries(root, workDir string) ([]SessionSummary, error) {
	if root == "" {
		return nil, nil
	}
	summaries, err := ListTraces(root)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(workDir) == "" {
		return summaries, nil
	}
	filtered := summaries[:0]
	for _, summary := range summaries {
		if SameWorkDir(summary.WorkDir, workDir) {
			filtered = append(filtered, summary)
		}
	}
	return filtered, nil
}

func normalizeWorkspaceLimit(value, fallback, maximum int) int {
	if value <= 0 {
		return fallback
	}
	return min(value, maximum)
}

func listWorkspaceSessionHits(summaries []SessionSummary, input HistorySearchInput) []HistorySearchHit {
	limit := normalizeWorkspaceLimit(input.Limit, 10, 20)
	hits := make([]HistorySearchHit, 0, min(limit, len(summaries)))
	for _, summary := range summaries[:min(limit, len(summaries))] {
		var body strings.Builder
		firstPrompt, _ := truncateUTF8(summary.FirstPrompt, 240)
		lastPrompt, _ := truncateUTF8(summary.LastPrompt, 240)
		fmt.Fprintf(&body, "updated_at: %s\nturns: %d\nsteps: %d\nmodel: %s\ngit_head: %s\nfirst_prompt: %s\nlast_prompt: %s\ntouched_files: %s\nstep_intents: %s",
			summary.UpdatedAt.Format("2006-01-02T15:04:05Z07:00"), summary.Turns, summary.Steps,
			summary.Model, summary.GitHead, firstPrompt, lastPrompt,
			strings.Join(summary.TouchedFiles, ", "), strings.Join(summary.StepIntents, "; "))
		marker := ""
		if summary.SessionID == input.CurrentSessionID {
			marker = " (current)"
		}
		ref := scrub.ScrubText("session:" + summary.SessionID + marker)
		snippet, _ := truncateUTF8(scrub.ScrubText(body.String()), maxHistorySnippetBytesCompact)
		hits = append(hits, HistorySearchHit{Source: SearchSourceWorkspaceSession, Ref: ref, Score: 1.0, Snippet: snippet})
	}
	return applyHistorySearchTotalBudget(hits)
}

func resolveWorkspaceSession(summaries []SessionSummary, query string) (SessionSummary, error) {
	q := strings.TrimSpace(query)
	var matches []SessionSummary
	for _, summary := range summaries {
		if summary.SessionID == q {
			return summary, nil
		}
		if strings.HasPrefix(summary.SessionID, q) {
			matches = append(matches, summary)
		}
	}
	if len(matches) == 0 {
		return SessionSummary{}, fmt.Errorf("workspace session %q not found", scrub.ScrubText(q))
	}
	if len(matches) > 1 {
		return SessionSummary{}, fmt.Errorf("workspace session prefix %q is ambiguous", scrub.ScrubText(q))
	}
	return matches[0], nil
}

func persistedSessionInput(root string, summary SessionSummary, ref, workspaceDir string) (HistorySearchInput, persistedSessionTraceScan, error) {
	if summary.SessionID == "" || filepath.Base(summary.SessionID) != summary.SessionID || summary.SessionID == "." || summary.SessionID == ".." {
		return HistorySearchInput{}, persistedSessionTraceScan{}, errors.New("invalid persisted session ID")
	}
	sessionDir := filepath.Join(root, summary.SessionID)
	resolvedDir, err := filepath.EvalSymlinks(sessionDir)
	if err != nil || !isStrictlyWithinDir(root, resolvedDir) {
		return HistorySearchInput{}, persistedSessionTraceScan{}, fmt.Errorf("workspace session %q escapes trace root", scrub.ScrubText(summary.SessionID))
	}
	traceFile, err := resolveConfinedRegularFile(resolvedDir, "trace.jsonl")
	if err != nil {
		return HistorySearchInput{}, persistedSessionTraceScan{}, fmt.Errorf("load workspace session %q: %w", scrub.ScrubText(summary.SessionID), err)
	}
	stepRef := isWorkspaceStepRef(ref)
	scan := persistedSessionTraceScan{}
	if stepRef {
		scan.metaWorkDir, err = readPersistedSessionWorkDir(traceFile)
	} else {
		scan, err = scanPersistedSessionTrace(traceFile, strings.TrimSpace(ref) == "")
	}
	if err != nil {
		return HistorySearchInput{}, persistedSessionTraceScan{}, fmt.Errorf("load workspace session %q: %w", scrub.ScrubText(summary.SessionID), err)
	}
	if strings.TrimSpace(workspaceDir) != "" && !SameWorkDir(scan.metaWorkDir, workspaceDir) {
		return HistorySearchInput{}, persistedSessionTraceScan{}, errors.New("workspace session work directory does not match requested workspace")
	}
	compartments := dedupSupersededCompartments(scan.compartments)
	tiers := make(map[int]DecayTier, len(compartments))
	for _, comp := range compartments {
		if comp.ID < 1 {
			continue
		}
		tiers[comp.ID] = TierP5
	}
	return HistorySearchInput{
		TraceFile: traceFile, TraceDir: resolvedDir, CoveredThroughSeq: scan.lastSeq,
		Compartments: compartments, ActiveM0Tiers: tiers, CurrentSessionID: summary.SessionID,
		HiddenStepFiles: workspaceStepFileMap(resolvedDir), TargetSessionID: summary.SessionID,
	}, scan, nil
}

func isWorkspaceStepRef(ref string) bool {
	target, _, _ := splitRefLineSuffix(ref)
	return isConfinedStepOutRel(filepath.ToSlash(filepath.Clean(filepath.FromSlash(target))))
}

func workspaceStepFileMap(traceDir string) map[string]bool {
	root, err := resolveWorkRoot(traceDir)
	if err != nil {
		return nil
	}
	entries, err := os.ReadDir(filepath.Join(root, "steps"))
	if err != nil {
		return nil
	}
	hidden := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		rel := filepath.ToSlash(filepath.Join("steps", entry.Name()))
		if !isConfinedStepOutRel(rel) {
			continue
		}
		path := filepath.Join(root, filepath.FromSlash(rel))
		info, statErr := os.Lstat(path)
		if statErr == nil && info.Mode().IsRegular() {
			hidden[rel] = true
		}
	}
	return hidden
}

func searchPersistedSession(input HistorySearchInput, scan persistedSessionTraceScan) ([]HistorySearchHit, error) {
	if strings.TrimSpace(input.Ref) != "" {
		return inspectArchivedRef(input)
	}
	candidates := collectPersistedSessionCandidates(input, scan)
	candidates = filterSearchCandidates(candidates, input)
	query := strings.TrimSpace(input.Query)
	if query == "" && !hasHistorySearchFilters(input) {
		return nil, errors.New("query or ref must not be empty")
	}
	terms := compactSearchTerms(query)
	if len(terms) == 0 && !hasHistorySearchFilters(input) {
		return nil, nil
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	limit := normalizeWorkspaceLimit(input.Limit, defaultHistoryHitLimit, maxHistoryHitLimit)
	if len(terms) == 0 {
		return enumerateSearchCandidates(candidates, limit, false), nil
	}
	return rankSearchCandidates(candidates, terms, strings.ToLower(query), limit), nil
}

func collectPersistedSessionCandidates(input HistorySearchInput, scan persistedSessionTraceScan) []searchCandidate {
	candidates := append([]searchCandidate(nil), scan.candidates...)
	for _, comp := range input.Compartments {
		if comp.ID < 1 {
			continue
		}
		ref := fmt.Sprintf("C%d (seq %d..%d, tier P5)", comp.ID, comp.StartSeq, comp.EndSeq)
		candidates = appendCandidate(candidates, SearchSourceCompartment, ref, "", scrub.ScrubText(comp.P1+"\n"+comp.P4), hiddenTierP5Boost)
	}
	return appendAllSessionStepCandidates(candidates, input.TraceDir)
}

func appendAllSessionStepCandidates(dst []searchCandidate, traceDir string) []searchCandidate {
	root, err := resolveWorkRoot(traceDir)
	if err != nil {
		return dst
	}
	stepsDir := filepath.Join(root, "steps")
	entries, err := os.ReadDir(stepsDir)
	if err != nil {
		return dst
	}
	type stepFile struct {
		name string
		mod  int64
	}
	var files []stepFile
	for _, entry := range entries {
		if entry.IsDir() || !isConfinedStepOutRel(filepath.ToSlash(filepath.Join("steps", entry.Name()))) {
			continue
		}
		path := filepath.Join(stepsDir, entry.Name())
		info, statErr := os.Lstat(path)
		if statErr != nil || !info.Mode().IsRegular() {
			continue
		}
		files = append(files, stepFile{name: entry.Name(), mod: info.ModTime().UnixNano()})
	}
	slices.SortFunc(files, func(a, b stepFile) int {
		if a.mod != b.mod {
			if a.mod > b.mod {
				return -1
			}
			return 1
		}
		return strings.Compare(b.name, a.name)
	})
	for _, file := range files[:min(len(files), maxWorkspaceStepFiles)] {
		rel := filepath.ToSlash(filepath.Join("steps", file.name))
		resolved, resolvedRel, resolveErr := resolveReadTarget(root, filepath.FromSlash(rel))
		if resolveErr != nil || filepath.ToSlash(resolvedRel) != rel {
			continue
		}
		if content, _, ok := readBoundedRegularFile(resolved, maxStepOutputSearchBytes); ok {
			before := len(dst)
			dst = appendCandidate(dst, SearchSourceStepOutput, "", rel, scrub.ScrubText(strings.TrimRight(content, "\r\n")), 0)
			if len(dst) > before {
				dst[len(dst)-1].paths = []string{rel}
			}
		}
	}
	return dst
}

type workspaceSummaryTriage struct {
	summary      SessionSummary
	score        float64
	sessionOrder int
}

// triageWorkspaceSummaries keeps the cheap summary.json pass ahead of trace scans.
// Metadata matches are preferred, while recent sessions backfill the bounded scan
// set so a query that only appears in a trace event is still discoverable.
func triageWorkspaceSummaries(summaries []SessionSummary, input HistorySearchInput) []workspaceSummaryTriage {
	query := strings.TrimSpace(input.Query)
	terms := compactSearchTerms(query)
	type scored struct {
		workspaceSummaryTriage
		matched bool
		index   int
	}
	all := make([]scored, 0, len(summaries))
	for index, summary := range summaries {
		if summary.SessionID == input.CurrentSessionID {
			continue
		}
		score, matched := scoreWorkspaceSummary(summary, terms, query, input.PathGlob)
		all = append(all, scored{workspaceSummaryTriage: workspaceSummaryTriage{summary: summary, score: score}, matched: matched, index: index})
	}
	// Keep ListTraces' recency order for ties and for backfill. The metadata score
	// only determines which sessions get the first scan slots.
	slices.SortStableFunc(all, func(left, right scored) int {
		if left.matched != right.matched {
			if left.matched {
				return -1
			}
			return 1
		}
		if left.score != right.score {
			if left.score > right.score {
				return -1
			}
			return 1
		}
		return left.index - right.index
	})
	selected := make([]workspaceSummaryTriage, 0, min(len(all), maxWorkspaceSearchSessions))
	for _, item := range all[:min(len(all), maxWorkspaceSearchSessions)] {
		// ListTraces already sorts by UpdatedAt descending. Preserve that
		// recency rank for query-less result ordering even when an older
		// summary wins stage-one triage by score.
		item.sessionOrder = item.index + 1
		selected = append(selected, item.workspaceSummaryTriage)
	}
	return selected
}

func scoreWorkspaceSummary(summary SessionSummary, terms []string, query, pathGlob string) (float64, bool) {
	metadata := strings.Join([]string{
		summary.SessionID, summary.Model, summary.GitHead, summary.FirstPrompt, summary.LastPrompt,
		strings.Join(summary.TouchedFiles, " "), strings.Join(summary.StepIntents, " "),
	}, " ")
	freqs, docLen := countTermFreqs(metadata)
	score := 0.0
	matched := len(terms) == 0
	for _, term := range terms {
		if freq := freqs[term]; freq > 0 {
			matched = true
			score += float64(freq)
		}
	}
	if strings.TrimSpace(query) != "" && strings.Contains(strings.ToLower(metadata), strings.ToLower(query)) {
		score += phraseSubstringBonus
	}
	if pathGlob != "" {
		pathMatched := false
		for _, path := range summary.TouchedFiles {
			if matchSearchHistoryPathGlob(pathGlob, path) {
				pathMatched = true
				score += phraseSubstringBonus * 2
				break
			}
		}
		matched = matched || pathMatched
	}
	if docLen == 0 && len(terms) > 0 {
		matched = false
	}
	return score, matched
}

func appendWorkspaceMetadataCandidate(dst []searchCandidate, summary SessionSummary, sessionOrder int) []searchCandidate {
	var body strings.Builder
	fmt.Fprintf(&body, "session_id: %s\nupdated_at: %s\nturns: %d\nsteps: %d\nmodel: %s\ngit_head: %s\nfirst_prompt: %s\nlast_prompt: %s\ntouched_files: %s\nstep_intents: %s",
		summary.SessionID, summary.UpdatedAt.Format("2006-01-02T15:04:05Z07:00"), summary.Turns, summary.Steps,
		summary.Model, summary.GitHead, summary.FirstPrompt, summary.LastPrompt,
		strings.Join(summary.TouchedFiles, ", "), strings.Join(summary.StepIntents, "; "))
	before := len(dst)
	dst = appendCandidate(dst, SearchSourceWorkspaceSession, "session:"+summary.SessionID, "", scrub.ScrubText(body.String()), 0)
	if len(dst) > before {
		dst[len(dst)-1].sessionID = summary.SessionID
		dst[len(dst)-1].sessionOrder = sessionOrder
		dst[len(dst)-1].paths = slices.Clone(summary.TouchedFiles)
	}
	return dst
}

func compactSearchTerms(query string) []string {
	terms := tokenizeSearchText(query)
	slices.Sort(terms)
	return slices.Compact(terms)
}
