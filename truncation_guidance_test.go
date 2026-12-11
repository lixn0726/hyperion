package hyperion

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// formatStepOutputFile puts 4 metadata lines, a blank line and "--- stdout ---" before stdout,
// so stdout line N is step-file line N+truncStepHeaderLines.
const truncStepHeaderLines = 6

var (
	truncHintCoordsRe = regexp.MustCompile(`search_history\(ref="([^"]+)", start_line=(\d+), end_line=(\d+)\)`)
	truncRefSpanRe    = regexp.MustCompile(`:L(\d+)-L(\d+)$`)
)

// truncNumberedStdout returns lines like "ROW-00042 xxxxxxxxxxxxxxxxxxxx" (31 bytes each),
// so a row's position can be recovered from its content.
func truncNumberedStdout(lines int) string {
	var b strings.Builder
	for i := 1; i <= lines; i++ {
		fmt.Fprintf(&b, "ROW-%05d %s\n", i, strings.Repeat("x", 20))
	}
	return b.String()
}

func truncLineAt(s string, offset int) int { return strings.Count(s[:offset], "\n") + 1 }

// truncOmittedLines returns the 1-based stdout line range containing the bytes that
// truncateToolStream drops (the first and last of these lines are only partly dropped).
func truncOmittedLines(stdout string) (first, last int) {
	headEnd := trimUTF8End(stdout, headToolStreamBytes)
	tailStart := trimUTF8Start(stdout, len(stdout)-tailToolStreamBytes)
	return truncLineAt(stdout, headEnd), truncLineAt(stdout, tailStart)
}

func truncWriteStepFixture(t *testing.T, stdout string) (traceDir, rel, outPath string) {
	t.Helper()
	traceDir = t.TempDir()
	rel = "steps/001_probe.out.txt"
	outPath = filepath.Join(traceDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		t.Fatalf("mkdir steps: %v", err)
	}
	if err := os.WriteFile(outPath, []byte(formatStepOutputFile(ExecResult{}, stdout, "")), 0o600); err != nil {
		t.Fatalf("write step output: %v", err)
	}
	return traceDir, rel, outPath
}

func truncHintLine(preview string) string {
	for _, line := range strings.Split(preview, "\n") {
		if strings.Contains(line, "truncated at 32 KiB") {
			return line
		}
	}
	return "(no truncation notice)"
}

func truncReadRef(t *testing.T, traceDir, rel string, start, end int) (snippet string, gotEnd int) {
	t.Helper()
	hits, err := SearchSessionHistory(HistorySearchInput{Ref: rel, StartLine: start, EndLine: end, TraceDir: traceDir})
	if err != nil {
		t.Fatalf("read %s L%d-L%d: %v", rel, start, end, err)
	}
	if len(hits) != 1 {
		t.Fatalf("read %s L%d-L%d: got %d hits, want 1", rel, start, end, len(hits))
	}
	m := truncRefSpanRe.FindStringSubmatch(hits[0].Ref)
	if m == nil {
		t.Fatalf("hit ref %q has no :Lstart-Lend suffix", hits[0].Ref)
	}
	gotEnd, _ = strconv.Atoi(m[2])
	return hits[0].Snippet, gotEnd
}

func truncPageThrough(t *testing.T, traceDir, rel string, start, end int) (pages int, text string) {
	t.Helper()
	var b strings.Builder
	for next := start; next <= end; pages++ {
		if pages >= 200 {
			t.Fatalf("paging did not converge (next=%d end=%d)", next, end)
		}
		snippet, gotEnd := truncReadRef(t, traceDir, rel, next, end)
		if gotEnd < next {
			t.Fatalf("paging made no progress at line %d", next)
		}
		b.WriteString(snippet + "\n")
		next = gotEnd + 1
	}
	return pages, b.String()
}

// Baseline (H1): today the hint carries placeholders and ref line numbers are file-based.
// Retires itself (skips) once the hint carries concrete coordinates.
func TestTruncationBaselineHintPlaceholderAndHeaderOffset(t *testing.T) {
	stdout := truncNumberedStdout(2000)
	traceDir, rel, outPath := truncWriteStepFixture(t, stdout)
	preview := FormatToolResult(ExecResult{Stdout: stdout}, outPath)
	if !strings.Contains(preview, "start_line=..., end_line=...") {
		t.Skip("hint already carries concrete coordinates; baseline no longer applies")
	}
	snippet, _ := truncReadRef(t, traceDir, rel, truncStepHeaderLines, truncStepHeaderLines+1)
	if !strings.Contains(snippet, "L6: --- stdout ---") || !strings.Contains(snippet, "L7: ROW-00001 ") {
		t.Fatalf("expected stdout line 1 at file line 7, got:\n%s", snippet)
	}
}

// Baseline (H2): reading the omitted middle through ref works, paging at the
// 8 KiB / 256-line page budget (was 4 KiB / 200 lines, i.e. >= 4 pages).
func TestTruncationBaselineOmittedRangeNeedsManyPages(t *testing.T) {
	stdout := truncNumberedStdout(2000)
	traceDir, rel, _ := truncWriteStepFixture(t, stdout)
	first, last := truncOmittedLines(stdout)
	pages, text := truncPageThrough(t, traceDir, rel, first+truncStepHeaderLines, last+truncStepHeaderLines)
	for row := first; row <= last; row++ {
		if !strings.Contains(text, fmt.Sprintf("ROW-%05d ", row)) {
			t.Fatalf("paging through L%d-L%d lost row %d", first+truncStepHeaderLines, last+truncStepHeaderLines, row)
		}
	}
	t.Logf("omitted stdout lines %d-%d (%d rows) took %d ref pages (maxRefInspectBytes=%d)", first, last, last-first+1, pages, maxRefInspectBytes)
	if pages < 3 || pages > 5 {
		t.Fatalf("expected 3-5 pages for ~29 KB omitted at the 8 KiB page budget, got %d", pages)
	}
}

// Design A: the hint must name the exact file-line range of the omitted stdout lines.
// Fails until trace_format.go emits concrete coordinates instead of placeholders.
func TestTruncationHintCarriesConcreteFileCoordinates(t *testing.T) {
	stdout := truncNumberedStdout(2000)
	traceDir, rel, outPath := truncWriteStepFixture(t, stdout)
	preview := FormatToolResult(ExecResult{Stdout: stdout}, outPath)
	m := truncHintCoordsRe.FindStringSubmatch(preview)
	if m == nil {
		t.Fatalf("hint has no concrete start_line/end_line (design A not implemented yet): %s", truncHintLine(preview))
	}
	start, _ := strconv.Atoi(m[2])
	end, _ := strconv.Atoi(m[3])
	first, last := truncOmittedLines(stdout)
	if m[1] != rel || start != first+truncStepHeaderLines || end != last+truncStepHeaderLines {
		t.Fatalf("hint coordinates ref=%s L%d-L%d, want ref=%s L%d-L%d", m[1], start, end, rel, first+truncStepHeaderLines, last+truncStepHeaderLines)
	}
	snippet, _ := truncReadRef(t, traceDir, rel, start, end)
	want := fmt.Sprintf("L%d: ROW-%05d ", start, first)
	if !strings.Contains(snippet, want) {
		t.Fatalf("first page from hint coordinates should start at %q, got:\n%s", want, snippet)
	}
}
