package hyperion

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Edge cases for design A. Expected positions are located in the on-disk step file itself,
// not derived from the implementation's line-count arithmetic.

func truncRows(prefix string, n int, noTrailingNL bool) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "%s-%05d %s\n", prefix, i, strings.Repeat("x", 20))
	}
	if noTrailingNL {
		return strings.TrimSuffix(b.String(), "\n")
	}
	return b.String()
}

func truncEdgeFixture(t *testing.T, stdout, stderr string) (preview, onDisk, traceDir string) {
	t.Helper()
	traceDir = t.TempDir()
	outPath := filepath.Join(traceDir, "steps", "001_probe.out.txt")
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		t.Fatalf("mkdir steps: %v", err)
	}
	onDisk = formatStepOutputFile(ExecResult{}, stdout, stderr)
	if err := os.WriteFile(outPath, []byte(onDisk), 0o600); err != nil {
		t.Fatalf("write step output: %v", err)
	}
	return FormatToolResult(ExecResult{Stdout: stdout, Stderr: stderr}, outPath), onDisk, traceDir
}

func truncNoticeCoords(preview, stream string) (rel string, start, end int, ok bool) {
	for _, line := range strings.Split(preview, "\n") {
		if !strings.Contains(line, "... ["+stream+" truncated at 12 KiB") {
			continue
		}
		m := truncHintCoordsRe.FindStringSubmatch(line)
		if m == nil {
			return "", 0, 0, false
		}
		start, _ = strconv.Atoi(m[2])
		end, _ = strconv.Atoi(m[3])
		return m[1], start, end, true
	}
	return "", 0, 0, false
}

func truncCheckStream(t *testing.T, preview, onDisk, traceDir, stream, prefix string, rows int) {
	t.Helper()
	rel, start, end, ok := truncNoticeCoords(preview, stream)
	if !ok {
		t.Fatalf("%s notice has no concrete coordinates: %s", stream, truncHintLine(preview))
	}
	fileLines := strings.Split(onDisk, "\n")
	lineOf := func(row int) int {
		marker := fmt.Sprintf("%s-%05d ", prefix, row)
		for i, l := range fileLines {
			if strings.HasPrefix(l, marker) {
				return i + 1
			}
		}
		t.Fatalf("row %q not found in step file", marker)
		return 0
	}
	first, last := 0, 0
	for row := 1; row <= rows; row++ {
		if strings.Contains(preview, fmt.Sprintf("%s-%05d ", prefix, row)) {
			continue
		}
		if first == 0 {
			first = row
		}
		last = row
	}
	if first == 0 {
		t.Fatalf("%s: nothing omitted from preview; fixture too small", stream)
	}
	// The rows at both cuts may be only partly dropped: allow one line of slack outward, none inward.
	if lo := lineOf(first); start > lo || start < lo-1 {
		t.Fatalf("%s start_line=%d, first omitted row %d is on file line %d", stream, start, first, lo)
	}
	if hi := lineOf(last); end < hi || end > hi+1 {
		t.Fatalf("%s end_line=%d, last omitted row %d is on file line %d", stream, end, last, hi)
	}
	_, text := truncPageThrough(t, traceDir, rel, start, end)
	for row := first; row <= last; row++ {
		if marker := fmt.Sprintf("%s-%05d ", prefix, row); !strings.Contains(text, marker) {
			t.Fatalf("%s: paging L%d-L%d lost %q", stream, start, end, marker)
		}
	}
}

func TestTruncationHintCoordinatesEdgeCases(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		stdoutRows, stderrRows int
		stdoutNoTrailingNL     bool
	}{
		{"stderr_truncated_short_stdout", 5, 1000, false},
		{"both_streams_truncated", 1000, 1000, false},
		{"stdout_without_trailing_newline", 1000, 1000, true},
		{"empty_stdout_stderr_truncated", 0, 1000, false},
		{"stdout_truncated_short_stderr", 1000, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout := truncRows("OUT", tc.stdoutRows, tc.stdoutNoTrailingNL)
			stderr := truncRows("ERR", tc.stderrRows, false)
			preview, onDisk, traceDir := truncEdgeFixture(t, stdout, stderr)
			for _, s := range []struct {
				stream, prefix string
				rows, bytes    int
			}{{"stdout", "OUT", tc.stdoutRows, len(stdout)}, {"stderr", "ERR", tc.stderrRows, len(stderr)}} {
				if s.bytes > maxToolStreamBytes {
					truncCheckStream(t, preview, onDisk, traceDir, s.stream, s.prefix, s.rows)
				} else if _, _, _, ok := truncNoticeCoords(preview, s.stream); ok {
					t.Fatalf("%s is under 12 KiB but has a truncation notice", s.stream)
				}
			}
		})
	}
}
