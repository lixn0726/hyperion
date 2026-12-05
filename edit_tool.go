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
	"strings"
	"unicode/utf8"

	"hyperion/model"
)

const editFileToolName = "edit_file"

// EditFileToolDef returns the static schema definition for the built-in atomic file editor tool.
func EditFileToolDef() model.ToolDef {
	return model.ToolDef{
		Name:        editFileToolName,
		Description: "Atomically apply one or more exact text replacements to an existing UTF-8 file inside the workspace and return a unified diff.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "Workspace-relative path to an existing UTF-8 file."},
				"edits": map[string]any{
					"type":        "array",
					"description": "Non-overlapping exact text replacements applied atomically.",
					"minItems":    1,
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"old_text": map[string]any{"type": "string", "description": "Exact existing text to locate uniquely in the file."},
							"new_text": map[string]any{"type": "string", "description": "Replacement text for old_text."},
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
}

// ApplyAtomicFileEdits validates workspace confinement, resolves all edits in memory,
// and replaces the target file atomically while preserving existing file permissions.
func ApplyAtomicFileEdits(workDir, targetPath string, edits []FileTextEdit) (AppliedFileEdit, error) {
	if strings.TrimSpace(targetPath) == "" {
		return AppliedFileEdit{}, errors.New("path is required")
	}
	workRoot, err := resolveWorkRoot(workDir)
	if err != nil {
		return AppliedFileEdit{}, err
	}

	writeTarget, _, err := resolveWriteTarget(workRoot, targetPath)
	if err != nil {
		return AppliedFileEdit{}, err
	}
	readTarget, relPath, err := resolveReadTarget(workRoot, targetPath)
	if err != nil {
		return AppliedFileEdit{}, err
	}
	if readTarget != writeTarget {
		return AppliedFileEdit{}, errors.New("target path changed concurrently")
	}

	fileStat, err := os.Stat(readTarget)
	if err != nil {
		return AppliedFileEdit{}, err
	}
	if !fileStat.Mode().IsRegular() {
		return AppliedFileEdit{}, errors.New("path is not a regular file")
	}

	rawBytes, err := os.ReadFile(readTarget)
	if err != nil {
		return AppliedFileEdit{}, err
	}
	if !utf8.Valid(rawBytes) {
		return AppliedFileEdit{}, errors.New("file is not valid UTF-8")
	}

	slashRelPath := filepath.ToSlash(relPath)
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

func resolveSingleEditSpan(relPath, original string, edit FileTextEdit, editNum int, preferCRLF bool, origLines *[]indexedLine, origLinesIndexed *bool) (resolvedSpan, error) {
	if edit.OldText == "" {
		return resolvedSpan{}, fmt.Errorf("edit #%d: old_text must not be empty", editNum)
	}
	if edit.OldText == edit.NewText {
		return resolvedSpan{}, fmt.Errorf("edit #%d: old_text and new_text are identical", editNum)
	}

	replacement := adaptReplacementLineEndings(edit, preferCRLF)
	firstByte, exactCount := findExactMatches(original, edit.OldText)
	if exactCount > 1 {
		return resolvedSpan{}, fmt.Errorf("edit #%d: old_text matched %d times in %s; include more surrounding context", editNum, exactCount, relPath)
	}
	if exactCount == 1 {
		return resolvedSpan{
			editNum:     editNum,
			startByte:   firstByte,
			endByte:     firstByte + len(edit.OldText),
			replacement: replacement,
		}, nil
	}

	if !*origLinesIndexed {
		*origLines = indexTextLines(original)
		*origLinesIndexed = true
	}
	return resolveNormalizedLineSpan(relPath, *origLines, edit, editNum, replacement)
}

func findExactMatches(text, target string) (int, int) {
	firstIdx := strings.Index(text, target)
	if firstIdx < 0 {
		return -1, 0
	}
	// Slide by 1 byte rather than len(target) so overlapping duplicates like "foo\nfoo" inside "foo\nfoo\nfoo\n" are caught.
	count := 1
	for searchFrom := firstIdx + 1; searchFrom <= len(text)-len(target); {
		relIdx := strings.Index(text[searchFrom:], target)
		if relIdx < 0 {
			break
		}
		count++
		searchFrom += relIdx + 1
	}
	return firstIdx, count
}

func resolveNormalizedLineSpan(relPath string, origLines []indexedLine, edit FileTextEdit, editNum int, replacement string) (resolvedSpan, error) {
	oldLines := indexTextLines(edit.OldText)
	if len(oldLines) == 0 || len(origLines) < len(oldLines) {
		return resolvedSpan{}, fmt.Errorf("edit #%d: old_text not found in %s", editNum, relPath)
	}
	oldEndsWithNewline := strings.HasSuffix(edit.OldText, "\n")

	matchCount := 0
	var matchedStart, matchedEnd int
	// Advance one line per step so overlapping normalized windows are detected as ambiguous.
	for lineIdx := 0; lineIdx <= len(origLines)-len(oldLines); lineIdx++ {
		endByte, matched := matchNormalizedWindow(origLines, lineIdx, oldLines, oldEndsWithNewline)
		if !matched {
			continue
		}
		matchCount++
		matchedStart = origLines[lineIdx].startByte
		matchedEnd = endByte
	}

	if matchCount == 0 {
		return resolvedSpan{}, fmt.Errorf("edit #%d: old_text not found in %s", editNum, relPath)
	}
	if matchCount > 1 {
		return resolvedSpan{}, fmt.Errorf("edit #%d: old_text matched %d times (whitespace-normalized) in %s; include more surrounding context", editNum, matchCount, relPath)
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
