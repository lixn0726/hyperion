package hyperion

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestFormatToolResultUnderAndExact32KiB(t *testing.T) {
	exact32KiB := strings.Repeat("abcdefghijklmno\n", 2048) // 16 * 2048 = 32,768 bytes
	if len(exact32KiB) != maxToolStreamBytes {
		t.Fatalf("setup bug: len(exact32KiB) = %d, want %d", len(exact32KiB), maxToolStreamBytes)
	}

	formatted := FormatToolResult(ExecResult{
		Stdout:   exact32KiB,
		ExitCode: 0,
		Duration: 18 * time.Millisecond,
	}, "/tmp/steps/001_exact.out.txt")

	if strings.Contains(formatted, "truncated at 32 KiB") {
		t.Fatalf("did not expect truncation notice at exact 32 KiB boundary")
	}
	if strings.Contains(formatted, "full_output_file:") {
		t.Fatalf("did not expect full_output_file when output <= 32 KiB and res.Truncated == false")
	}
	if !strings.Contains(formatted, strings.TrimRight(exact32KiB, "\n")) {
		t.Fatalf("expected full 32 KiB payload preserved verbatim")
	}
}

func TestFormatToolResultHeadTailTruncationAndOmittedLineCount(t *testing.T) {
	var stdoutBuilder strings.Builder
	stdoutBuilder.WriteString("HEAD_SENTINEL_START\n")
	for i := 1; i <= 2200; i++ {
		if i == 1100 {
			stdoutBuilder.WriteString("MIDDLE_OMITTED_SENTINEL_1100\n")
		}
		fmt.Fprintf(&stdoutBuilder, "row_%04d: %s\n", i, strings.Repeat("p", 26))
	}
	stdoutBuilder.WriteString("TAIL_SENTINEL_END\n")
	largeStdout := stdoutBuilder.String()

	largeStderr := "STDERR_HEAD_MARKER\n" +
		strings.Repeat("stderr_middle_diagnostic_line\n", 1200) +
		"STDERR_TAIL_MARKER\n"

	outPath := "/tmp/trace/steps/007_probe.out.txt"
	got := FormatToolResult(ExecResult{
		Stdout:     largeStdout,
		Stderr:     largeStderr,
		ExitCode:   1,
		Duration:   42 * time.Millisecond,
		ScriptPath: "steps/007_probe.ts",
	}, outPath)

	for _, want := range []string{
		"exit_code: 1",
		"duration_ms: 42",
		"script: steps/007_probe.ts",
		"full_output_file: steps/007_probe.out.txt",
		"HEAD_SENTINEL_START",
		"TAIL_SENTINEL_END",
		"STDERR_HEAD_MARKER",
		"STDERR_TAIL_MARKER",
		"stdout truncated at 32 KiB of ",
		`showing first 24 KiB and last 8 KiB — call search_history(ref="steps/007_probe.out.txt", start_line=`,
		"stderr truncated at 32 KiB of ",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("FormatToolResult missing %q in:\n%s", want, got)
		}
	}

	if strings.Contains(got, "MIDDLE_OMITTED_SENTINEL_1100") {
		t.Fatalf("expected middle sentinel to be omitted from wire preview")
	}
	if strings.Count(got, "stdout truncated at 32 KiB") != 1 {
		t.Fatalf("expected exactly 1 stdout truncation notice, got %d", strings.Count(got, "stdout truncated at 32 KiB"))
	}

	// Verify exact total byte count and omitted newline count in the inline notice.
	headEnd := trimUTF8End(largeStdout, headToolStreamBytes)
	tailStart := trimUTF8Start(largeStdout, len(largeStdout)-tailToolStreamBytes)
	wantOmittedLines := strings.Count(largeStdout[headEnd:tailStart], "\n")
	wantFrom := truncStepHeaderLines + strings.Count(largeStdout[:headEnd], "\n") + 1
	wantTo := truncStepHeaderLines + strings.Count(largeStdout[:tailStart], "\n") + 1
	wantNotice := fmt.Sprintf(
		`... [stdout truncated at 32 KiB of %d bytes (%d lines omitted); showing first 24 KiB and last 8 KiB — call search_history(ref="steps/007_probe.out.txt", start_line=%d, end_line=%d) to inspect omitted lines (file line numbers)] ...`,
		len(largeStdout),
		wantOmittedLines,
		wantFrom,
		wantTo,
	)
	if !strings.Contains(got, wantNotice) {
		t.Fatalf("expected exact truncation notice %q in:\n%s", wantNotice, got)
	}
}

func TestP0TruncateToolStreamUTF8BoundariesScrubbingAndSingleLine(t *testing.T) {
	t.Run("multibyte_3_and_4_byte_runes_straddling_head_and_tail_cuts", func(t *testing.T) {
		for _, sample := range []string{
			"a" + strings.Repeat("界", 12000) + "z",
			"ab" + strings.Repeat("界", 12000) + "yz",
			"a" + strings.Repeat("🚀", 10000) + "z",
			"abc" + strings.Repeat("🚀", 10000) + "xyz",
		} {
			preview, truncated := truncateToolStream("stdout", sample)
			if !truncated {
				t.Fatalf("expected sample len=%d to truncate", len(sample))
			}
			if !utf8.ValidString(preview) {
				t.Fatalf("truncateToolStream produced invalid UTF-8 for sample len=%d", len(sample))
			}
			if strings.ContainsRune(preview, utf8.RuneError) {
				t.Fatalf("truncateToolStream introduced replacement rune for sample len=%d", len(sample))
			}
			if !strings.Contains(preview, "(0 lines omitted)") {
				t.Fatalf("expected 0 omitted lines for newline-free sample, got:\n%s", preview)
			}
			if strings.Contains(preview, "\n\n... [stdout") {
				t.Fatalf("unexpected blank line before inline truncation notice")
			}
		}
	})

	t.Run("secret_straddling_24kib_cut_is_scrubbed_before_slicing", func(t *testing.T) {
		secret := "sk-ant-api03-supersecretvalue1234567890"
		prefix := strings.Repeat("x", headToolStreamBytes-20) + " key="
		suffix := " " + strings.Repeat("y", 12000)
		// Raw secret spans the 24 KiB head cut (bytes 24557..24596).
		res := FormatToolResult(ExecResult{Stdout: prefix + secret + suffix}, "/tmp/out.txt")
		if strings.Contains(res, "sk-ant") || strings.Contains(res, "supersecretvalue") {
			t.Fatalf("secret fragment leaked across head cut:\n%s", res)
		}
		if !strings.Contains(res, "key=[REDACTED]") {
			t.Fatalf("expected key=[REDACTED] marker in scrubbed head preview:\n%s", res)
		}
	})

	t.Run("invalid_utf8_continuation_flood_keeps_bounded_head_and_tail", func(t *testing.T) {
		binaryFlood := strings.Repeat("\x80", 40000)
		preview, truncated := truncateToolStream("stdout", binaryFlood)
		if !truncated {
			t.Fatal("expected binary flood > 32 KiB to truncate")
		}
		if len(preview) < maxToolStreamBytes-16 {
			t.Fatalf("expected bounded head+tail size even on invalid UTF-8 bytes, got len=%d", len(preview))
		}
	})
}

func TestPromptP0GuidanceAndReadOnlyDeterminism(t *testing.T) {
	rwSpec := SandboxSpec{
		Name:       "local-bun",
		Language:   "typescript",
		Network:    "full",
		Filesystem: "workspace-rw",
	}
	roSpec := SandboxSpec{
		Name:       "local-bun",
		Language:   "typescript",
		Network:    "none",
		Filesystem: "workspace-ro",
	}

	rw1 := BuildSystemPromptWithSections(rwSpec, "", "## Custom\n- Stable.")
	rw2 := BuildSystemPromptWithSections(rwSpec, "", "## Custom\n- Stable.")
	if rw1 != rw2 {
		t.Fatal("BuildSystemPromptWithSections is non-deterministic for workspace-rw")
	}
	if !strings.Contains(rw1, "edit_file") {
		t.Fatalf("expected workspace-rw prompt to include edit_file:\n%s", rw1)
	}
	if strings.Contains(rw1, "declare function editFile") {
		t.Fatalf("workspace-rw prompt must not declare the removed editFile helper:\n%s", rw1)
	}

	ro1 := BuildSystemPromptWithSections(roSpec, "", "## Custom\n- Stable.")
	ro2 := BuildSystemPromptWithSections(roSpec, "", "## Custom\n- Stable.")
	if ro1 != ro2 {
		t.Fatal("BuildSystemPromptWithSections is non-deterministic for workspace-ro")
	}
	if !strings.Contains(ro1, "Workspace is mounted read-only (workspace-ro): do not attempt to modify workspace files.") {
		t.Fatalf("missing read-only boundary rule in:\n%s", ro1)
	}
	if strings.Contains(ro1, "edit_file") || strings.Contains(ro1, "editFile") {
		t.Fatalf("workspace-ro prompt leaked edit_file / editFile:\n%s", ro1)
	}
}
