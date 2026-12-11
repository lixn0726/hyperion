// edit_tool.go implements the built-in atomic multi-hunk edit_file tool:
//   - Pass 1 exact unique substring matching; Pass 2 CRLF and trailing-whitespace normalized line matching.
//   - Rejects missing, ambiguous, overlapping, or escaping hunks in memory before permission-preserving atomic rename.
package hyperion

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"hyperion/model"
)

const editFileToolName = "edit_file"

// EditFileToolDef returns the static schema definition for the built-in atomic file editor tool.
func EditFileToolDef() model.ToolDef {
	return model.ToolDef{
		Name:        editFileToolName,
		Description: "Atomically apply one or more exact text replacements to an existing UTF-8 file inside the workspace and return a unified diff. Also creates a new file when `path` does not exist and `edits` is exactly one entry with an empty `old_text` and the full content in `new_text`.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "Workspace-relative path to a UTF-8 file. The file is created (with missing parent directories) when it does not exist."},
				"edits": map[string]any{
					"type":        "array",
					"description": "Non-overlapping exact text replacements applied atomically. To create a new file, pass exactly one edit with an empty old_text and the complete file content in new_text.",
					"minItems":    1,
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"old_text": map[string]any{"type": "string", "description": "Exact existing text to locate uniquely in the file. Use \"\" only when creating a new file."},
							"new_text": map[string]any{"type": "string", "description": "Replacement text for old_text, or the full file content when creating."},
						},
						"required":             []string{"old_text", "new_text"},
						"additionalProperties": false,
					},
				},
			},
			"required":             []string{"path", "edits"},
			"additionalProperties": false,
		},
	}
}

// FileTextEdit specifies one unique text replacement inside a target file.
type FileTextEdit struct {
	OldText string `json:"old_text"`
	NewText string `json:"new_text"`
}

type editFileArgs struct {
	Path  string         `json:"path"`
	Edits []FileTextEdit `json:"edits"`
}

// AppliedFileEdit summarizes the committed result of an atomic multi-hunk file edit.
type AppliedFileEdit struct {
	RelPath      string `json:"path"`
	Diff         string `json:"diff"`
	EditsApplied int    `json:"edits_applied"`
	BytesWritten int    `json:"bytes_written"`
	// Created reports that the target did not exist and was written from scratch.
	Created bool `json:"created,omitempty"`
	// CreatedParentDir is the workspace-relative slash directory that had to be
	// created for a new file. It is empty when the parent directory already existed
	// (or when an existing file was edited).
	CreatedParentDir string `json:"created_parent_dir,omitempty"`
}

// newFilePerm is the permission of a file created by edit_file. Existing files
// keep their own mode; only new ones fall back to this.
const newFilePerm os.FileMode = 0o644

// ApplyAtomicFileEdits validates workspace confinement, resolves all edits in memory,
// and replaces the target file atomically while preserving existing file permissions.
//
// When the target does not exist the call creates it (including missing parent
// directories) from a single edit whose old_text is empty. Before this, creating a
// file was only reachable through run_code, which made run_code the natural place
// to keep editing afterwards.
func ApplyAtomicFileEdits(workDir, targetPath string, edits []FileTextEdit) (AppliedFileEdit, error) {
	if strings.TrimSpace(targetPath) == "" {
		return AppliedFileEdit{}, errors.New("path is required")
	}
	workRoot, err := resolveWorkRoot(workDir)
	if err != nil {
		return AppliedFileEdit{}, err
	}

	writeTarget, relPath, err := resolveWriteTarget(workRoot, targetPath)
	if err != nil {
		return AppliedFileEdit{}, err
	}
	slashRelPath := filepath.ToSlash(relPath)

	fileStat, statErr := os.Stat(writeTarget)
	switch {
	case statErr == nil:
		if !fileStat.Mode().IsRegular() {
			return AppliedFileEdit{}, errors.New("path is not a regular file")
		}
	case errors.Is(statErr, os.ErrNotExist):
		// Creation path: no file to read, no permissions to preserve.
		if !filepath.IsAbs(targetPath) {
			if err := rejectRepeatedWorkDirSuffix(workRoot, writeTarget, slashRelPath); err != nil {
				return AppliedFileEdit{}, err
			}
		}
		createdParentDir := missingRelativeParentDir(workRoot, writeTarget)
		content, unifiedDiff, err := computeFileCreateResult(slashRelPath, edits)
		if err != nil {
			return AppliedFileEdit{}, err
		}
		if err := os.MkdirAll(filepath.Dir(writeTarget), 0o755); err != nil {
			return AppliedFileEdit{}, err
		}
		if err := writeAtomicallyWithPerm(writeTarget, []byte(content), newFilePerm); err != nil {
			return AppliedFileEdit{}, err
		}
		return AppliedFileEdit{
			RelPath:          slashRelPath,
			Diff:             unifiedDiff,
			EditsApplied:     1,
			BytesWritten:     len(content),
			Created:          true,
			CreatedParentDir: createdParentDir,
		}, nil
	default:
		return AppliedFileEdit{}, statErr
	}

	// Existing file: re-resolve the read path so a symlink swapped in between the
	// write-target and read-target resolutions cannot redirect the edit.
	readTarget, readRelPath, err := resolveReadTarget(workRoot, targetPath)
	if err != nil {
		return AppliedFileEdit{}, err
	}
	if readTarget != writeTarget || filepath.ToSlash(readRelPath) != slashRelPath {
		return AppliedFileEdit{}, errors.New("target path changed concurrently")
	}

	rawBytes, err := os.ReadFile(readTarget)
	if err != nil {
		return AppliedFileEdit{}, err
	}
	if !utf8.Valid(rawBytes) {
		return AppliedFileEdit{}, errors.New("file is not valid UTF-8")
	}

	updatedContent, unifiedDiff, err := computeAtomicEditResult(slashRelPath, string(rawBytes), edits)
	if err != nil {
		return AppliedFileEdit{}, err
	}

	if err := writeAtomicallyWithPerm(writeTarget, []byte(updatedContent), fileStat.Mode().Perm()); err != nil {
		return AppliedFileEdit{}, err
	}

	return AppliedFileEdit{
		RelPath:      slashRelPath,
		Diff:         unifiedDiff,
		EditsApplied: len(edits),
		BytesWritten: len(updatedContent),
	}, nil
}

// rejectRepeatedWorkDirSuffix catches the failure mode where the model pastes a
// trailing chunk of the workspace's absolute path into a relative path, so a new
// file would land inside a freshly created tree that duplicates the workspace
// layout (workRoot=/x/Desktop/everything/piego + "Desktop/everything/piego/ring.go").
//
// It only fires on the creation path, only for relative requests, and only while
// the replicated directories do not exist yet, so legitimately creating a new
// package directory that happens to be named after the workspace keeps working.
func rejectRepeatedWorkDirSuffix(workRoot, writeTarget, slashRelPath string) error {
	if info, err := os.Stat(filepath.Dir(writeTarget)); err == nil && info.IsDir() {
		return nil
	}
	relParts := splitSlashPath(slashRelPath)
	if len(relParts) < 2 {
		return nil
	}
	if info, err := os.Stat(filepath.Join(workRoot, filepath.FromSlash(relParts[0]))); err == nil && info.IsDir() {
		// The first segment already exists as a real directory, so this is a normal
		// nested path, not a duplicated workspace suffix.
		return nil
	}

	rootParts := splitSlashPath(filepath.ToSlash(workRoot))
	for k := min(len(rootParts), len(relParts)-1); k >= 2; k-- {
		if !slices.Equal(rootParts[len(rootParts)-k:], relParts[:k]) {
			continue
		}
		return repeatedSuffixError(slashRelPath, strings.Join(relParts[:k], "/"), strings.Join(relParts[k:], "/"))
	}

	if relParts[0] != filepath.Base(workRoot) {
		return nil
	}
	stripped := strings.Join(relParts[1:], "/")
	if _, err := os.Stat(filepath.Join(workRoot, filepath.FromSlash(stripped))); err != nil {
		// Nothing at the stripped location: creating "piego/foo.go" may be a genuine
		// new subdirectory named after the workspace, so allow it.
		return nil
	}
	return repeatedSuffixError(slashRelPath, relParts[0], stripped)
}

func repeatedSuffixError(slashRelPath, prefix, stripped string) error {
	return fmt.Errorf("refusing to create %s: relative path repeats workspace directory suffix %q (did you mean %q?)", slashRelPath, prefix, stripped)
}

func splitSlashPath(path string) []string {
	parts := strings.Split(path, "/")
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		if part != "" {
			kept = append(kept, part)
		}
	}
	return kept
}

// missingRelativeParentDir reports the workspace-relative directory that a new
// file needed and that did not exist before creation, so the tool result can tell
// the model a whole directory tree appeared on disk.
func missingRelativeParentDir(workRoot, writeTarget string) string {
	parentDir := filepath.Dir(writeTarget)
	if info, err := os.Stat(parentDir); err == nil && info.IsDir() {
		return ""
	}
	parentRel, err := filepath.Rel(workRoot, parentDir)
	if err != nil || parentRel == "." || parentRel == ".." || strings.HasPrefix(parentRel, ".."+string(filepath.Separator)) {
		return ""
	}
	return filepath.ToSlash(parentRel)
}

// computeFileCreateResult turns a single empty-old_text edit into new file content.
// Requiring exactly one edit keeps creation unambiguous: a model that sent several
// hunks against a missing file most likely misread the call, and silently writing
// only some of them would hide that.
func computeFileCreateResult(relPath string, edits []FileTextEdit) (string, string, error) {
	if len(edits) != 1 {
		return "", "", fmt.Errorf("cannot create %s: file does not exist; send exactly one edit with old_text \"\" and the full file content in new_text", relPath)
	}
	edit := edits[0]
	if edit.OldText != "" {
		return "", "", fmt.Errorf("cannot create %s: file does not exist; set old_text to \"\" and put the full file content in new_text", relPath)
	}
	if edit.NewText == "" {
		return "", "", fmt.Errorf("cannot create %s: new_text is empty", relPath)
	}
	if !utf8.ValidString(edit.NewText) {
		return "", "", fmt.Errorf("cannot create %s: new_text is not valid UTF-8", relPath)
	}
	return edit.NewText, buildUnifiedDiff(relPath, "", edit.NewText, defaultDiffContextLines), nil
}

func writeAtomicallyWithPerm(target string, content []byte, perm os.FileMode) error {
	stagedFile, err := os.CreateTemp(filepath.Dir(target), ".hyperion-edit-*")
	if err != nil {
		return err
	}
	stagedPath := stagedFile.Name()
	removeStaged := true
	defer func() {
		if removeStaged {
			_ = os.Remove(stagedPath)
		}
	}()

	if _, err := stagedFile.Write(content); err != nil {
		_ = stagedFile.Close()
		return err
	}
	// Apply original permissions before rename so private files never briefly widen on disk.
	if err := stagedFile.Chmod(perm); err != nil {
		_ = stagedFile.Close()
		return err
	}
	if err := stagedFile.Close(); err != nil {
		return err
	}
	if err := os.Rename(stagedPath, target); err != nil {
		return err
	}
	removeStaged = false
	return nil
}

type resolvedSpan struct {
	editNum     int
	startByte   int
	endByte     int
	replacement string
}

type indexedLine struct {
	startByte      int
	contentEndByte int
	lineEndByte    int
	trimmed        string
	hasNewline     bool
}

func computeAtomicEditResult(relPath, original string, edits []FileTextEdit) (string, string, error) {
	if len(edits) == 0 {
		return "", "", errors.New("edits must contain at least one replacement")
	}

	preferCRLF := hasPredominantCRLF(original)
	var origLines []indexedLine
	origLinesIndexed := false

	spans := make([]resolvedSpan, 0, len(edits))
	for editIdx, edit := range edits {
		span, err := resolveSingleEditSpan(relPath, original, edit, editIdx+1, preferCRLF, &origLines, &origLinesIndexed)
		if err != nil {
			return "", "", err
		}
		spans = append(spans, span)
	}

	slices.SortFunc(spans, func(left, right resolvedSpan) int {
		if byStart := cmp.Compare(left.startByte, right.startByte); byStart != 0 {
			return byStart
		}
		if byEnd := cmp.Compare(left.endByte, right.endByte); byEnd != 0 {
			return byEnd
		}
		return cmp.Compare(left.editNum, right.editNum)
	})

	if firstNum, secondNum, overlaps := hasOverlappingSpans(spans); overlaps {
		return "", "", fmt.Errorf("edits #%d and #%d overlap in %s", firstNum, secondNum, relPath)
	}

	updatedContent := applyResolvedSpans(original, spans)
	if updatedContent == original {
		return "", "", fmt.Errorf("edits produced no changes in %s", relPath)
	}

	unifiedDiff := buildUnifiedDiff(relPath, original, updatedContent, defaultDiffContextLines)
	return updatedContent, unifiedDiff, nil
}

// editMaxReportedMatchLines caps how many ambiguous match locations are quoted
// back to the model; beyond a handful the line list stops being useful.
const editMaxReportedMatchLines = 5

func resolveSingleEditSpan(relPath, original string, edit FileTextEdit, editNum int, preferCRLF bool, origLines *[]indexedLine, origLinesIndexed *bool) (resolvedSpan, error) {
	if edit.OldText == "" {
		return resolvedSpan{}, fmt.Errorf("edit #%d: old_text must not be empty", editNum)
	}
	if edit.OldText == edit.NewText {
		return resolvedSpan{}, fmt.Errorf("edit #%d: old_text and new_text are identical", editNum)
	}

	replacement := adaptReplacementLineEndings(edit, preferCRLF)
	exactOffsets, exactCount := findExactMatches(original, edit.OldText)
	if exactCount > 1 {
		return resolvedSpan{}, fmt.Errorf("edit #%d: old_text matched %d times in %s; include more surrounding context%s",
			editNum, exactCount, relPath, matchLineSuffix(lineNumbersForOffsets(original, exactOffsets), exactCount))
	}
	if exactCount == 1 {
		return resolvedSpan{
			editNum:     editNum,
			startByte:   exactOffsets[0],
			endByte:     exactOffsets[0] + len(edit.OldText),
			replacement: replacement,
		}, nil
	}

	if !*origLinesIndexed {
		*origLines = indexTextLines(original)
		*origLinesIndexed = true
	}
	return resolveNormalizedLineSpan(relPath, *origLines, edit, editNum, replacement)
}

func findExactMatches(text, target string) ([]int, int) {
	firstIdx := strings.Index(text, target)
	if firstIdx < 0 {
		return nil, 0
	}
	offsets := []int{firstIdx}
	// Slide by 1 byte rather than len(target) so overlapping duplicates like "foo\nfoo" inside "foo\nfoo\nfoo\n" are caught.
	count := 1
	for searchFrom := firstIdx + 1; searchFrom <= len(text)-len(target); {
		relIdx := strings.Index(text[searchFrom:], target)
		if relIdx < 0 {
			break
		}
		count++
		matchIdx := searchFrom + relIdx
		if len(offsets) < editMaxReportedMatchLines {
			offsets = append(offsets, matchIdx)
		}
		searchFrom = matchIdx + 1
	}
	return offsets, count
}

// lineNumbersForOffsets converts ascending byte offsets into 1-based line numbers
// in one pass over the source text.
func lineNumbersForOffsets(text string, offsets []int) []int {
	nums := make([]int, 0, len(offsets))
	line := 1
	cursor := 0
	for _, off := range offsets {
		if off < cursor || off > len(text) {
			continue
		}
		line += strings.Count(text[cursor:off], "\n")
		cursor = off
		nums = append(nums, line)
	}
	return nums
}

// matchLineSuffix renders " (lines 4, 6)" for an ambiguity error so the model can
// pick a disambiguating hunk without another read_file round trip.
func matchLineSuffix(lineNums []int, totalMatches int) string {
	if len(lineNums) == 0 {
		return ""
	}
	nums := make([]string, 0, len(lineNums)+1)
	for _, n := range lineNums {
		nums = append(nums, strconv.Itoa(n))
	}
	if totalMatches > len(lineNums) {
		nums = append(nums, "...")
	}
	return " (lines " + strings.Join(nums, ", ") + ")"
}

func resolveNormalizedLineSpan(relPath string, origLines []indexedLine, edit FileTextEdit, editNum int, replacement string) (resolvedSpan, error) {
	oldLines := indexTextLines(edit.OldText)
	notFound := func() error {
		return fmt.Errorf("edit #%d: old_text not found in %s%s", editNum, relPath, closestMatchHint(relPath, origLines, oldLines))
	}
	if len(oldLines) == 0 || len(origLines) < len(oldLines) {
		return resolvedSpan{}, notFound()
	}
	oldEndsWithNewline := strings.HasSuffix(edit.OldText, "\n")

	matchCount := 0
	var matchedStart, matchedEnd int
	matchedLineNums := make([]int, 0, editMaxReportedMatchLines)
	// Advance one line per step so overlapping normalized windows are detected as ambiguous.
	for lineIdx := 0; lineIdx <= len(origLines)-len(oldLines); lineIdx++ {
		endByte, matched := matchNormalizedWindow(origLines, lineIdx, oldLines, oldEndsWithNewline)
		if !matched {
			continue
		}
		matchCount++
		if len(matchedLineNums) < editMaxReportedMatchLines {
			matchedLineNums = append(matchedLineNums, lineIdx+1)
		}
		matchedStart = origLines[lineIdx].startByte
		matchedEnd = endByte
	}

	if matchCount == 0 {
		return resolvedSpan{}, notFound()
	}
	if matchCount > 1 {
		return resolvedSpan{}, fmt.Errorf("edit #%d: old_text matched %d times (whitespace-normalized) in %s; include more surrounding context%s",
			editNum, matchCount, relPath, matchLineSuffix(matchedLineNums, matchCount))
	}
	return resolvedSpan{editNum: editNum, startByte: matchedStart, endByte: matchedEnd, replacement: replacement}, nil
}

func matchNormalizedWindow(origLines []indexedLine, startIdx int, oldLines []indexedLine, oldEndsWithNewline bool) (int, bool) {
	// Refuse to strip horizontal whitespace on an unterminated blank final line, which would collapse "alpha\n    " into "alpha\n".
	if !oldEndsWithNewline && len(oldLines) > 0 && oldLines[len(oldLines)-1].trimmed == "" {
		return 0, false
	}
	for offset, oldLine := range oldLines {
		if origLines[startIdx+offset].trimmed != oldLine.trimmed {
			return 0, false
		}
	}
	lastOrig := origLines[startIdx+len(oldLines)-1]
	if oldEndsWithNewline {
		if !lastOrig.hasNewline {
			return 0, false
		}
		return lastOrig.lineEndByte, true
	}
	if lastOrig.contentEndByte <= origLines[startIdx].startByte {
		return 0, false
	}
	return lastOrig.contentEndByte, true
}

// Closest-match hint tuning: enough context to be actionable, small enough that a
// failed edit never floods the transcript.
const (
	closestMatchAnchorCount  = 3
	closestMatchMaxShown     = 10
	closestMatchMaxBytes     = 1200
	closestMatchMaxLineBytes = 200
	closestMatchMinScore     = 0.6
)

// closestMatchHint points an old_text miss at the region of the file that most
// resembles it, using 1-based line numbers so the model can retry in one turn.
//
// Scoring is O(N) in file size: one pass builds the trimmed-line index, then only
// windows anchored at the rarest old_text lines are compared, so multi-megabyte
// files stay cheap. When nothing resembles old_text it degrades to the file length
// rather than dumping an arbitrary region.
func closestMatchHint(relPath string, origLines, oldLines []indexedLine) string {
	total := len(origLines)
	fallback := fmt.Sprintf(" (file has %d lines)", total)
	oldLen := len(oldLines)
	if oldLen == 0 || total == 0 {
		return fallback
	}

	oldTokens := make([]string, oldLen)
	comparable := 0
	for i, line := range oldLines {
		oldTokens[i] = strings.TrimSpace(line.trimmed)
		if oldTokens[i] != "" {
			comparable++
		}
	}
	if comparable == 0 {
		return fallback
	}

	// One pass over the file: only the handful of old_text lines matter, so the
	// index stays O(len(oldLines)) instead of one map entry per file line.
	type tokenStat struct {
		first int
		count int
	}
	stats := make(map[string]*tokenStat, oldLen)
	for _, token := range oldTokens {
		if token == "" {
			continue
		}
		if _, seen := stats[token]; !seen {
			stats[token] = &tokenStat{first: -1}
		}
	}
	for i := range origLines {
		stat, ok := stats[strings.TrimSpace(origLines[i].trimmed)]
		if !ok {
			continue
		}
		if stat.first < 0 {
			stat.first = i
		}
		stat.count++
	}

	type anchor struct {
		tokenIdx int
		rarity   int
		first    int
	}
	anchors := make([]anchor, 0, closestMatchAnchorCount)
	for idx, token := range oldTokens {
		if token == "" {
			continue
		}
		if stat, ok := stats[token]; ok && stat.count > 0 {
			anchors = append(anchors, anchor{tokenIdx: idx, rarity: stat.count, first: stat.first})
		}
	}
	if len(anchors) == 0 {
		return fallback
	}
	slices.SortFunc(anchors, func(left, right anchor) int {
		if byRarity := cmp.Compare(left.rarity, right.rarity); byRarity != 0 {
			return byRarity
		}
		return cmp.Compare(left.tokenIdx, right.tokenIdx)
	})
	anchors = anchors[:min(len(anchors), closestMatchAnchorCount)]

	maxStart := max(total-oldLen, 0)
	bestStart, bestScore, bestMatched, bestCompared := -1, 0.0, 0, 0
	triedStart := make(map[int]bool, len(anchors))
	for _, anchor := range anchors {
		start := min(max(anchor.first-anchor.tokenIdx, 0), maxStart)
		if triedStart[start] {
			continue
		}
		triedStart[start] = true
		matched, compared := 0, 0
		for offset := 0; offset < oldLen; offset++ {
			if oldTokens[offset] == "" {
				continue
			}
			compared++
			if strings.TrimSpace(origLines[start+offset].trimmed) == oldTokens[offset] {
				matched++
			}
		}
		if matched == 0 || compared == 0 {
			continue
		}
		score := float64(matched) / float64(compared)
		if score > bestScore || (score == bestScore && bestStart >= 0 && start < bestStart) {
			bestStart, bestScore, bestMatched, bestCompared = start, score, matched, compared
		}
	}
	if bestStart < 0 {
		return fallback
	}
	// A single-line old_text is meaningful at a perfect hit; longer hunks need
	// clear majority agreement so unrelated text does not produce a fake pointer.
	if bestScore < closestMatchMinScore && !(bestCompared == 1 && bestMatched == 1) {
		return fallback
	}

	showStart := bestStart
	showEnd := min(bestStart+oldLen-1, total-1)
	if showStart > 0 {
		showStart--
	}
	if showEnd < total-1 {
		showEnd++
	}
	showEnd = min(showEnd, showStart+closestMatchMaxShown-1)

	header := fmt.Sprintf("\nClosest match in %s (lines %d-%d of %d):", relPath, showStart+1, showEnd+1, total)
	var builder strings.Builder
	builder.WriteString(header)
	usedBytes := len(header)
	for lineIdx := showStart; lineIdx <= showEnd; lineIdx++ {
		entry := fmt.Sprintf("\n  %d: %s", lineIdx+1, truncateHintLine(origLines[lineIdx].trimmed))
		if usedBytes+len(entry) > closestMatchMaxBytes {
			break
		}
		usedBytes += len(entry)
		builder.WriteString(entry)
	}
	return builder.String()
}

func truncateHintLine(line string) string {
	if len(line) <= closestMatchMaxLineBytes {
		return line
	}
	cut := closestMatchMaxLineBytes
	for cut > 0 && !utf8.RuneStart(line[cut]) {
		cut--
	}
	return line[:cut] + "..."
}

func indexTextLines(text string) []indexedLine {
	if len(text) == 0 {
		return nil
	}
	var lines []indexedLine
	for cursor := 0; cursor < len(text); {
		nlRel := strings.IndexByte(text[cursor:], '\n')
		if nlRel < 0 {
			content := strings.TrimSuffix(text[cursor:], "\r")
			lines = append(lines, indexedLine{
				startByte:      cursor,
				contentEndByte: cursor + len(content),
				lineEndByte:    len(text),
				trimmed:        strings.TrimRight(content, " \t"),
				hasNewline:     false,
			})
			break
		}
		nlPos := cursor + nlRel
		contentEnd := nlPos
		if contentEnd > cursor && text[contentEnd-1] == '\r' {
			contentEnd--
		}
		lines = append(lines, indexedLine{
			startByte:      cursor,
			contentEndByte: contentEnd,
			lineEndByte:    nlPos + 1,
			trimmed:        strings.TrimRight(text[cursor:contentEnd], " \t"),
			hasNewline:     true,
		})
		cursor = nlPos + 1
	}
	return lines
}

func hasPredominantCRLF(content string) bool {
	crlfCount := strings.Count(content, "\r\n")
	if crlfCount == 0 {
		return false
	}
	return crlfCount >= strings.Count(content, "\n")-crlfCount
}

func adaptReplacementLineEndings(edit FileTextEdit, preferCRLF bool) string {
	// Preserve CRLF only when neither side explicitly authored CRLF sequences.
	if !preferCRLF || strings.Contains(edit.OldText, "\r\n") || strings.Contains(edit.NewText, "\r\n") {
		return edit.NewText
	}
	return strings.ReplaceAll(edit.NewText, "\n", "\r\n")
}

func hasOverlappingSpans(sorted []resolvedSpan) (int, int, bool) {
	for i := 1; i < len(sorted); i++ {
		if sorted[i-1].endByte > sorted[i].startByte {
			return min(sorted[i-1].editNum, sorted[i].editNum), max(sorted[i-1].editNum, sorted[i].editNum), true
		}
	}
	return 0, 0, false
}

func applyResolvedSpans(original string, sorted []resolvedSpan) string {
	var builder strings.Builder
	cursor := 0
	for _, span := range sorted {
		builder.WriteString(original[cursor:span.startByte])
		builder.WriteString(span.replacement)
		cursor = span.endByte
	}
	builder.WriteString(original[cursor:])
	return builder.String()
}
