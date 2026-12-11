// search_snippet.go implements adaptive snippet budgeting, cross-source snippet deduplication,
// confined ref + start_line/end_line inspection, and O(L) sliding-window snippet extraction.
package hyperion

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"hyperion/internal/scrub"
)

const (
	// Ref inspection pages: a single page can now carry a ~200-line message
	// in one read (was 80 lines / 4 KiB, forcing multi-turn paging). The
	// default page tries up to the line cap; the byte cap binds first for
	// typical line lengths. Header reports the actual span returned.
	defaultRefInspectLines = 256
	maxRefInspectLines     = 256
	maxRefInspectBytes     = 8192
	maxRefSourceBytes      = 2 * 1024 * 1024 // >= 2x 512 KiB sandbox stream retention cap plus .out.txt envelope
)

func snippetByteBudgetForLimit(limit int) int {
	if limit > 0 && limit <= 3 {
		return maxHistorySnippetBytesCompact
	}
	return maxHistorySnippetBytes
}

func deduplicateAndSortHits(rawHits []HistorySearchHit, limit int) []HistorySearchHit {
	uniqueHits := make([]HistorySearchHit, 0, len(rawHits))
	indexByFingerprint := make(map[string]int, len(rawHits))
	for _, hit := range rawHits {
		fingerprint := normalizeSnippetFingerprint(hit.Snippet)
		if fingerprint == "" {
			uniqueHits = append(uniqueHits, hit)
			continue
		}
		if existingIdx, seen := indexByFingerprint[fingerprint]; seen {
			uniqueHits[existingIdx] = mergeDuplicateHits(uniqueHits[existingIdx], hit)
			continue
		}
		indexByFingerprint[fingerprint] = len(uniqueHits)
		uniqueHits = append(uniqueHits, hit)
	}
	slices.SortFunc(uniqueHits, compareSearchHits)
	return applyHistorySearchTotalBudget(uniqueHits[:min(len(uniqueHits), limit)])
}

// applyHistorySearchTotalBudget caps aggregate ref+snippet bytes of one
// keyword/filter search at maxHistorySearchTotalBytes. Hits keep rank order:
// a hit that straddles the budget is truncated (UTF-8 safe) to the remaining
// bytes, and lower-ranked hits beyond the budget are dropped. Ref reads
// (formatNumberedRefSpan) bypass this helper and use the larger per-page cap.
func applyHistorySearchTotalBudget(hits []HistorySearchHit) []HistorySearchHit {
	total := 0
	out := make([]HistorySearchHit, 0, len(hits))
	for _, hit := range hits {
		cost := len(hit.Ref) + len(hit.Snippet) + historyHitFormatOverheadBytes
		if total+cost <= maxHistorySearchTotalBytes {
			out = append(out, hit)
			total += cost
			continue
		}
		remaining := maxHistorySearchTotalBytes - total - len(hit.Ref) - historyHitFormatOverheadBytes
		if remaining < 128 {
			break
		}
		hit.Snippet, _ = truncateUTF8(hit.Snippet, remaining)
		out = append(out, hit)
		break
	}
	return out
}

func mergeDuplicateHits(existing, candidate HistorySearchHit) HistorySearchHit {
	mergedScore := max(existing.Score, candidate.Score)
	if preferDuplicateHit(candidate, existing) {
		candidate.Score = mergedScore
		return candidate
	}
	existing.Score = mergedScore
	return existing
}

func hitSourcePriority(source HistorySearchSourceKind) int {
	switch source {
	case SearchSourceStepOutput:
		return 0
	case SearchSourceCompartment:
		return 1
	case SearchSourceArchivedMessage:
		return 2
	}
	return 3
}

func preferDuplicateHit(candidate, existing HistorySearchHit) bool {
	if prioCmp := cmp.Compare(hitSourcePriority(candidate.Source), hitSourcePriority(existing.Source)); prioCmp != 0 {
		return prioCmp < 0
	}
	if scoreCmp := cmp.Compare(candidate.Score, existing.Score); scoreCmp != 0 {
		return scoreCmp > 0
	}
	return candidate.Ref < existing.Ref
}

func compareSearchHits(left, right HistorySearchHit) int {
	return cmp.Or(cmp.Compare(right.Score, left.Score), cmp.Compare(hitSourcePriority(left.Source), hitSourcePriority(right.Source)), cmp.Compare(left.Ref, right.Ref))
}

func normalizeSnippetFingerprint(snippet string) string {
	lines := strings.Split(snippet, "\n")
	hasStreamMarker := slices.ContainsFunc(lines, func(line string) bool { return isStreamDelimiterLine(strings.TrimSpace(line)) })
	kept := make([]string, 0, len(lines))
	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" || isStreamDelimiterLine(trimmed) || (hasStreamMarker && isToolEnvelopeHeaderLine(trimmed)) {
			continue
		}
		cleaned := strings.NewReplacer("--- stdout ---", " ", "--- stderr ---", " ").Replace(trimmed)
		if collapsed := strings.Join(strings.Fields(cleaned), " "); collapsed != "" {
			kept = append(kept, collapsed)
		}
	}
	if len(kept) > 0 {
		return strings.Join(kept, " ")
	}
	return strings.Join(strings.Fields(snippet), " ")
}

func isStreamDelimiterLine(trimmed string) bool {
	return trimmed == "--- stdout ---" || trimmed == "--- stderr ---" || trimmed == "[stdout]" || trimmed == "[stderr]"
}

func isToolEnvelopeHeaderLine(trimmed string) bool {
	return slices.ContainsFunc([]string{"exit_code: ", "duration_ms: ", "timed_out: ", "truncated: ", "script: ", "full_output_file: "}, func(prefix string) bool {
		return strings.HasPrefix(trimmed, prefix)
	})
}

func inspectArchivedRef(input HistorySearchInput) ([]HistorySearchHit, error) {
	targetRef, refStart, refEnd := splitRefLineSuffix(input.Ref)
	if targetRef == "" {
		return nil, errors.New("query or ref must not be empty")
	}
	startLine, endLine, err := resolveRefLineWindow(input.StartLine, input.EndLine, refStart, refEnd)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(targetRef, "index") {
		return inspectCompartmentIndex(input, startLine, endLine)
	}
	if startSeq, endSeq, around, ok := parseSeqRef(targetRef); ok {
		return inspectSeqRange(input, startSeq, endSeq, around, startLine, endLine)
	}
	if compID, ok := parseRawCompartmentRef(targetRef); ok {
		for _, comp := range input.Compartments {
			if comp.ID == compID {
				return inspectSeqRange(input, comp.StartSeq, comp.EndSeq, false, startLine, endLine)
			}
		}
		return nil, fmt.Errorf("compartment C%d not found in archived history", compID)
	}
	if compID, ok := parseCompartmentRefID(targetRef); ok {
		return inspectCompartmentRef(input, compID, startLine, endLine)
	}
	return inspectHiddenStepRef(input, targetRef, startLine, endLine)
}

func parseRawCompartmentRef(ref string) (int, bool) {
	name, suffix, found := strings.Cut(strings.TrimSpace(ref), ":")
	if !found || !strings.EqualFold(strings.TrimSpace(suffix), "raw") {
		return 0, false
	}
	return parseCompartmentRefID(name)
}

func inspectCompartmentIndex(input HistorySearchInput, startLine, endLine int) ([]HistorySearchHit, error) {
	var lines []string
	for _, comp := range input.Compartments {
		if comp.ID < 1 {
			continue
		}
		tier := input.ActiveM0Tiers[comp.ID]
		if tier == 0 {
			tier = TierP1
		}
		lines = append(lines, fmt.Sprintf("C%d · seq %d..%d · tier P%d · %s", comp.ID, comp.StartSeq, comp.EndSeq, tier, scrub.ScrubText(singleLine(comp.P4))))
	}
	return formatNumberedRefSpan("index", "index", SearchSourceCompartment, strings.Join(lines, "\n"), startLine, endLine)
}

func splitRefLineSuffix(rawRef string) (string, int, int) {
	trimmed := strings.TrimSpace(rawRef)
	colonIdx := strings.LastIndexByte(trimmed, ':')
	if colonIdx <= 0 || colonIdx+2 > len(trimmed) {
		return trimmed, 0, 0
	}
	suffix := trimmed[colonIdx+1:]
	if suffix[0] != 'L' && suffix[0] != 'l' {
		return trimmed, 0, 0
	}
	startPart, endPart, hasDash := strings.Cut(suffix[1:], "-")
	refStart, startErr := strconv.Atoi(startPart)
	if startErr != nil || refStart < 1 {
		return trimmed, 0, 0
	}
	if !hasDash {
		return strings.TrimSpace(trimmed[:colonIdx]), refStart, 0
	}
	endPart = strings.TrimPrefix(strings.TrimPrefix(endPart, "L"), "l")
	refEnd, endErr := strconv.Atoi(endPart)
	if endErr != nil || refEnd < refStart {
		return trimmed, 0, 0
	}
	return strings.TrimSpace(trimmed[:colonIdx]), refStart, refEnd
}

func resolveRefLineWindow(inputStart, inputEnd, refStart, refEnd int) (int, int, error) {
	if inputStart < 0 || inputEnd < 0 {
		return 0, 0, errors.New("start_line and end_line must be >= 1")
	}
	if inputStart > 0 && inputEnd > 0 && inputEnd < inputStart {
		return 0, 0, errors.New("end_line must be >= start_line")
	}
	startLine, endLine := inputStart, inputEnd
	if startLine == 0 {
		startLine = max(1, refStart)
		if endLine == 0 && refStart > 0 && refEnd >= refStart {
			endLine = refEnd
		}
	}
	if endLine == 0 {
		endLine = startLine + defaultRefInspectLines - 1
	}
	if endLine < startLine {
		return 0, 0, errors.New("end_line must be >= start_line")
	}
	return startLine, min(endLine, startLine+maxRefInspectLines-1), nil
}

func parseCompartmentRefID(targetRef string) (int, bool) {
	if len(targetRef) < 2 || (targetRef[0] != 'C' && targetRef[0] != 'c') {
		return 0, false
	}
	digitEnd := 1
	for digitEnd < len(targetRef) && targetRef[digitEnd] >= '0' && targetRef[digitEnd] <= '9' {
		digitEnd++
	}
	rest := strings.TrimSpace(targetRef[digitEnd:])
	if digitEnd == 1 || (rest != "" && !strings.HasPrefix(rest, "(")) {
		return 0, false
	}
	compID, err := strconv.Atoi(targetRef[1:digitEnd])
	return compID, err == nil && compID >= 1
}

func inspectCompartmentRef(input HistorySearchInput, compID, startLine, endLine int) ([]HistorySearchHit, error) {
	for _, comp := range input.Compartments {
		if comp.ID != compID {
			continue
		}
		tier := input.ActiveM0Tiers[comp.ID]
		if tier <= TierP1 {
			return nil, fmt.Errorf("compartment C%d is already visible in active context", compID)
		}
		body := scrub.ScrubText(strings.TrimSpace(comp.P1 + "\n" + comp.P4))
		refBase := fmt.Sprintf("C%d (seq %d..%d, tier P%d)", comp.ID, comp.StartSeq, comp.EndSeq, tier)
		return formatNumberedRefSpan(fmt.Sprintf("C%d", comp.ID), refBase, SearchSourceCompartment, body, startLine, endLine)
	}
	return nil, fmt.Errorf("compartment C%d not found in archived history", compID)
}

func inspectHiddenStepRef(input HistorySearchInput, targetRef string, startLine, endLine int) ([]HistorySearchHit, error) {
	traceRoot, cleanRel, err := normalizeStepRefPath(input.TraceDir, targetRef)
	if err != nil {
		return nil, err
	}
	isHidden := input.HiddenStepFiles[cleanRel]
	if !isHidden && !isConfinedStepOutRel(cleanRel) {
		return nil, fmt.Errorf("ref %q is not an archived or truncated step output", cleanRel)
	}
	resolved, resolvedRel, err := resolveReadTarget(traceRoot, filepath.FromSlash(cleanRel))
	if err != nil || filepath.ToSlash(resolvedRel) != cleanRel {
		return nil, fmt.Errorf("ref %q escapes session trace directory", cleanRel)
	}
	content, _, ok := readBoundedRegularFile(resolved, maxRefSourceBytes)
	if !ok {
		return nil, fmt.Errorf("archived step output %q could not be read", cleanRel)
	}
	if !isHidden && !isTruncatedStepOutputContent(content) {
		return nil, fmt.Errorf("ref %q is not an archived or truncated step output", cleanRel)
	}
	return formatNumberedRefSpan(cleanRel, cleanRel, SearchSourceStepOutput, scrub.ScrubText(strings.TrimRight(content, "\r\n")), startLine, endLine)
}

func normalizeStepRefPath(traceDir, targetRef string) (string, string, error) {
	trimmed := strings.TrimSpace(targetRef)
	slashed := filepath.ToSlash(strings.ReplaceAll(trimmed, "\\", "/"))
	if slashed == "" || slices.Contains(strings.Split(slashed, "/"), "..") {
		return "", "", fmt.Errorf("invalid archived ref %q: path must be a confined session artifact", targetRef)
	}
	traceRoot, err := resolveWorkRoot(traceDir)
	if err != nil {
		return "", "", fmt.Errorf("resolve session trace directory: %w", err)
	}
	if strings.HasPrefix(slashed, "/") || filepath.IsAbs(trimmed) {
		relFromAbs, ok := resolveAbsRefWithinRoot(traceRoot, filepath.Clean(filepath.FromSlash(slashed)))
		if !ok {
			return "", "", fmt.Errorf("invalid archived ref %q: path escapes session trace directory", targetRef)
		}
		slashed = relFromAbs
	}
	cleanRel := filepath.ToSlash(filepath.Clean(filepath.FromSlash(slashed)))
	if cleanRel == "." || cleanRel == "" || strings.HasPrefix(cleanRel, "../") {
		return "", "", fmt.Errorf("invalid archived ref %q: path must be a confined session artifact", targetRef)
	}
	return traceRoot, cleanRel, nil
}

func resolveAbsRefWithinRoot(traceRoot, absPath string) (string, bool) {
	parentReal, err := filepath.EvalSymlinks(filepath.Dir(absPath))
	if err != nil {
		return "", false
	}
	rel, ok := relWithinRoot(traceRoot, filepath.Join(parentReal, filepath.Base(absPath)))
	if !ok || rel == "." {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func isConfinedStepOutRel(cleanRel string) bool {
	return filepath.ToSlash(filepath.Dir(cleanRel)) == "steps" &&
		strings.HasSuffix(cleanRel, ".out.txt") &&
		!strings.HasPrefix(filepath.Base(cleanRel), "_")
}

func isTruncatedStepOutputContent(content string) bool {
	header, rest, hasStdout := strings.Cut(content, "\n--- stdout ---\n")
	if !hasStdout {
		return len(content) > maxToolStreamBytes
	}
	if strings.Contains(header+"\n", "\ntruncated: true\n") {
		return true
	}
	stdoutPart, stderrPart, hasStderr := strings.Cut(rest, "\n--- stderr ---\n")
	if !hasStderr {
		return len(rest) > maxToolStreamBytes
	}
	return len(stdoutPart) > maxToolStreamBytes || len(stderrPart) > maxToolStreamBytes
}

func formatNumberedRefSpan(headerLabel, refBase string, source HistorySearchSourceKind, scrubbedBody string, startLine, endLine int) ([]HistorySearchHit, error) {
	if !utf8.ValidString(scrubbedBody) {
		scrubbedBody = strings.ToValidUTF8(scrubbedBody, "")
	}
	normalized := strings.ReplaceAll(strings.ReplaceAll(scrubbedBody, "\r\n", "\n"), "\r", "\n")
	if normalized == "" {
		header := fmt.Sprintf("// %s (lines 0-0 of 0)", scrub.ScrubText(headerLabel))
		return []HistorySearchHit{{Source: source, Ref: scrub.ScrubText(refBase), Score: 1.0, Snippet: header}}, nil
	}
	lines := strings.Split(strings.TrimSuffix(normalized, "\n"), "\n")
	totalLines := len(lines)
	if startLine > totalLines {
		return nil, fmt.Errorf("start_line %d exceeds total lines (%d) in %s", startLine, totalLines, headerLabel)
	}
	clampedEnd := min(endLine, totalLines)
	worstHeader := fmt.Sprintf("// %s (lines %d-%d of %d)\n", scrub.ScrubText(headerLabel), startLine, clampedEnd, totalLines)
	selected, actualEnd := selectBoundedRefLines(lines, startLine, clampedEnd, maxRefInspectBytes-len(worstHeader))
	header := fmt.Sprintf("// %s (lines %d-%d of %d)", scrub.ScrubText(headerLabel), startLine, actualEnd, totalLines)
	snippet, _ := truncateUTF8(scrub.ScrubText(header+"\n"+strings.Join(selected, "\n")), maxRefInspectBytes)
	return []HistorySearchHit{{Source: source, Ref: scrub.ScrubText(fmt.Sprintf("%s:L%d-L%d", refBase, startLine, actualEnd)), Score: 1.0, Snippet: snippet}}, nil
}

func selectBoundedRefLines(lines []string, startLine, clampedEnd, byteBudget int) ([]string, int) {
	remaining, actualEnd := max(1, byteBudget), startLine
	var selected []string
	for lineNo := startLine; lineNo <= clampedEnd; lineNo++ {
		numbered := fmt.Sprintf("L%d: %s", lineNo, lines[lineNo-1])
		cost := len(numbered)
		if len(selected) > 0 {
			cost++
		}
		if cost <= remaining {
			selected, remaining, actualEnd = append(selected, numbered), remaining-cost, lineNo
			continue
		}
		if len(selected) == 0 {
			clipped, _ := truncateUTF8(numbered, max(1, remaining-3))
			selected = append(selected, clipped+"...")
		}
		break
	}
	return selected, actualEnd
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
		lines[idx] = strings.TrimSuffix(rawLine, "\r")
		scores[idx] = scoreSingleSnippetLine(lines[idx], lowerQuery, probes, queryTerms, idfByTerm)
	}
	return scores
}

func scoreSingleSnippetLine(line, lowerQuery string, probes, queryTerms []string, idfByTerm map[string]float64) float64 {
	if line == "" {
		return 0
	}
	lowerLine := strings.ToLower(line)
	hasPhrase := lowerQuery != "" && strings.Contains(lowerLine, lowerQuery)
	if !hasPhrase && !containsAnyProbe(lowerLine, probes) {
		return 0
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
	if lineScore <= 0 || math.IsNaN(lineScore) || math.IsInf(lineScore, 0) {
		return 0
	}
	return lineScore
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
