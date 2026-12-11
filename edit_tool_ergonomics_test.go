package hyperion

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// guardWorkDir builds a nested workspace whose base name is part of a deep chain,
// reproducing the "model pasted the absolute path" failure.
func guardWorkDir(t *testing.T, segments ...string) string {
	t.Helper()
	workDir := filepath.Join(append([]string{t.TempDir()}, segments...)...)
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	return workDir
}

func TestApplyAtomicFileEdits_RejectsRepeatedWorkDirSuffix(t *testing.T) {
	workDir := guardWorkDir(t, "Desktop", "everything", "piego")
	content := "package piego\n"

	cases := []struct {
		name       string
		target     string
		wantStripp string
		wantDir    string
	}{
		{
			name:       "full_absolute_suffix",
			target:     "Desktop/everything/piego/ring.go.new",
			wantStripp: "ring.go.new",
			wantDir:    "Desktop",
		},
		{
			name:       "partial_absolute_suffix",
			target:     "everything/piego/ring.go.new",
			wantStripp: "ring.go.new",
			wantDir:    "everything",
		},
		{
			name:       "suffix_plus_nested_path",
			target:     "Desktop/everything/piego/internal/ring.go",
			wantStripp: "internal/ring.go",
			wantDir:    "Desktop",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ApplyAtomicFileEdits(workDir, tc.target, []FileTextEdit{{OldText: "", NewText: content}})
			if err == nil {
				t.Fatalf("expected duplicated-suffix refusal for %q", tc.target)
			}
			msg := err.Error()
			if !strings.Contains(msg, "refusing to create "+tc.target) {
				t.Fatalf("error should name the requested path: %q", msg)
			}
			if !strings.Contains(msg, "relative path repeats workspace directory suffix") {
				t.Fatalf("error should explain the duplicate suffix: %q", msg)
			}
			if !strings.Contains(msg, fmt.Sprintf("(did you mean %q?)", tc.wantStripp)) {
				t.Fatalf("error should suggest %q: %q", tc.wantStripp, msg)
			}
			if _, statErr := os.Stat(filepath.Join(workDir, tc.wantDir)); !os.IsNotExist(statErr) {
				t.Fatalf("refused create must not leave %q on disk (stat err=%v)", tc.wantDir, statErr)
			}
			if _, statErr := os.Stat(filepath.Join(workDir, filepath.FromSlash(tc.wantStripp))); !os.IsNotExist(statErr) {
				t.Fatalf("refused create must not write the stripped path either")
			}
		})
	}
}

func TestApplyAtomicFileEdits_RepoNamePrefixOnlyRejectedWhenTargetExists(t *testing.T) {
	workDir := guardWorkDir(t, "piego")
	repoName := filepath.Base(workDir)
	if repoName != "piego" {
		t.Fatalf("unexpected workspace base name %q", repoName)
	}

	t.Run("rejected_when_stripped_file_exists", func(t *testing.T) {
		writeWorkspaceFixture(t, workDir, "config.go", "package piego\n", 0o644)

		_, err := ApplyAtomicFileEdits(workDir, repoName+"/config.go", []FileTextEdit{{OldText: "", NewText: "package piego\n"}})
		if err == nil {
			t.Fatal("expected repo-name prefix refusal when the stripped file already exists")
		}
		msg := err.Error()
		if !strings.Contains(msg, "repeats workspace directory suffix") || !strings.Contains(msg, `(did you mean "config.go"?)`) {
			t.Fatalf("unexpected error: %q", msg)
		}
		if _, statErr := os.Stat(filepath.Join(workDir, repoName)); !os.IsNotExist(statErr) {
			t.Fatalf("refused create must not create the duplicated directory")
		}
	})

	t.Run("allowed_for_genuinely_new_package_subdir", func(t *testing.T) {
		applied, err := ApplyAtomicFileEdits(workDir, repoName+"/sub/added.go", []FileTextEdit{{OldText: "", NewText: "package sub\n"}})
		if err != nil {
			t.Fatalf("creating a new subdirectory named after the workspace should be allowed: %v", err)
		}
		if !applied.Created {
			t.Fatalf("expected Created=true, got %+v", applied)
		}
		if _, statErr := os.Stat(filepath.Join(workDir, repoName, "sub", "added.go")); statErr != nil {
			t.Fatalf("expected file on disk: %v", statErr)
		}
		if applied.CreatedParentDir != repoName+"/sub" {
			t.Fatalf("CreatedParentDir = %q, want %q", applied.CreatedParentDir, repoName+"/sub")
		}
	})
}

func TestApplyAtomicFileEdits_ReportsCreatedParentDir(t *testing.T) {
	workDir := t.TempDir()

	applied, err := ApplyAtomicFileEdits(workDir, "internal/demo/add.go", []FileTextEdit{{OldText: "", NewText: "package demo\n"}})
	if err != nil {
		t.Fatalf("create unexpected error: %v", err)
	}
	if applied.CreatedParentDir != "internal/demo" {
		t.Fatalf("CreatedParentDir = %q, want %q", applied.CreatedParentDir, "internal/demo")
	}
	if result := formatAppliedEditResult(applied); !strings.Contains(result, "(created new directory internal/demo)") {
		t.Fatalf("tool result should announce the new directory:\n%s", result)
	}

	rootApplied, err := ApplyAtomicFileEdits(workDir, "top.go", []FileTextEdit{{OldText: "", NewText: "package top\n"}})
	if err != nil {
		t.Fatalf("root create unexpected error: %v", err)
	}
	if rootApplied.CreatedParentDir != "" {
		t.Fatalf("root create should not report a created parent dir, got %q", rootApplied.CreatedParentDir)
	}
	if result := formatAppliedEditResult(rootApplied); strings.Contains(result, "created new directory") {
		t.Fatalf("root create result should not mention a new directory:\n%s", result)
	}

	edited, err := ApplyAtomicFileEdits(workDir, "internal/demo/add.go", []FileTextEdit{{OldText: "package demo", NewText: "package demo2"}})
	if err != nil {
		t.Fatalf("existing-file edit unexpected error: %v", err)
	}
	if edited.Created || edited.CreatedParentDir != "" {
		t.Fatalf("existing-file edit must not report creation, got %+v", edited)
	}
}

func TestApplyAtomicFileEdits_DuplicateMatchReportsLineNumbers(t *testing.T) {
	workDir := t.TempDir()

	t.Run("exact_duplicate", func(t *testing.T) {
		original := strings.Join([]string{
			"package logic",
			"",
			"func a() {}",
			"var dup = 1",
			"var middle = 2",
			"var dup = 1",
			"",
		}, "\n")
		writeWorkspaceFixture(t, workDir, "logic_test.go", original, 0o644)

		_, err := ApplyAtomicFileEdits(workDir, "logic_test.go", []FileTextEdit{{OldText: "var dup = 1", NewText: "var dup = 99"}})
		if err == nil {
			t.Fatal("expected ambiguous match error")
		}
		msg := err.Error()
		if !strings.Contains(msg, "old_text matched 2 times in logic_test.go") {
			t.Fatalf("ambiguous prefix changed: %q", msg)
		}
		if !strings.Contains(msg, "; include more surrounding context (lines 4, 6)") {
			t.Fatalf("expected 1-based match line numbers: %q", msg)
		}
	})

	t.Run("exact_duplicate_truncated_after_five_lines", func(t *testing.T) {
		original := strings.Repeat("foo\n", 7)
		writeWorkspaceFixture(t, workDir, "many.txt", original, 0o644)

		_, err := ApplyAtomicFileEdits(workDir, "many.txt", []FileTextEdit{{OldText: "foo", NewText: "bar"}})
		if err == nil {
			t.Fatal("expected ambiguous match error")
		}
		if !strings.Contains(err.Error(), "(lines 1, 2, 3, 4, 5, ...)") {
			t.Fatalf("expected capped line list, got: %q", err.Error())
		}
	})

	t.Run("whitespace_normalized_duplicate", func(t *testing.T) {
		original := "package logic\nvar x = 1  \nreturn x\nvar y = 0\nvar x = 1\t\nreturn x\n"
		writeWorkspaceFixture(t, workDir, "norm.go", original, 0o644)

		_, err := ApplyAtomicFileEdits(workDir, "norm.go", []FileTextEdit{{OldText: "var x = 1\nreturn x", NewText: "var x = 2\nreturn x"}})
		if err == nil {
			t.Fatal("expected ambiguous whitespace-normalized match error")
		}
		msg := err.Error()
		if !strings.Contains(msg, "old_text matched 2 times (whitespace-normalized) in norm.go") {
			t.Fatalf("ambiguous normalized prefix changed: %q", msg)
		}
		if !strings.Contains(msg, "; include more surrounding context (lines 2, 5)") {
			t.Fatalf("expected 1-based normalized match line numbers: %q", msg)
		}
	})
}

func TestApplyAtomicFileEdits_NotFoundReportsClosestMatch(t *testing.T) {
	workDir := t.TempDir()
	original := strings.Join([]string{
		"package handler",
		"",
		"func Handle(a, b int) int {",
		"\ttotal := a + b",
		"\treturn total",
		"}",
		"",
		"// end",
		"",
	}, "\n")
	writeWorkspaceFixture(t, workDir, "handler.go", original, 0o644)

	_, err := ApplyAtomicFileEdits(workDir, "handler.go", []FileTextEdit{{
		OldText: "func Handle(a, b int) int {\n\tsum := a + b\n\treturn total\n}",
		NewText: "func Handle(a, b int) int {\n\treturn a + b\n}",
	}})
	if err == nil {
		t.Fatal("expected not-found error")
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "edit #1: old_text not found in handler.go") {
		t.Fatalf("not-found prefix changed: %q", msg)
	}
	if !strings.Contains(msg, "\nClosest match in handler.go (lines 2-7 of 8):") {
		t.Fatalf("expected closest-match header with 1-based lines, got: %q", msg)
	}
	for _, want := range []string{
		"\n  2: ",
		"\n  3: func Handle(a, b int) int {",
		"\n  4: \ttotal := a + b",
		"\n  5: \treturn total",
		"\n  6: }",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("closest-match snippet missing %q:\n%s", want, msg)
		}
	}
	if lines := strings.Count(msg, "\n   "); lines > 10 {
		t.Fatalf("closest-match snippet is too long (%d lines):\n%s", lines, msg)
	}
	if len(msg) > 1200+200 {
		t.Fatalf("closest-match hint exceeded its byte budget (%d bytes)", len(msg))
	}
}

func TestApplyAtomicFileEdits_NotFoundWithoutAnyResemblanceReportsLineCount(t *testing.T) {
	workDir := t.TempDir()
	var builder strings.Builder
	for i := 1; i <= 12; i++ {
		fmt.Fprintf(&builder, "line %02d\n", i)
	}
	writeWorkspaceFixture(t, workDir, "plain.txt", builder.String(), 0o644)

	_, err := ApplyAtomicFileEdits(workDir, "plain.txt", []FileTextEdit{{
		OldText: "type ServerConfig struct {\n\tAddr string\n}",
		NewText: "type ServerConfig struct {\n\tHost string\n}",
	}})
	if err == nil {
		t.Fatal("expected not-found error")
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "edit #1: old_text not found in plain.txt") {
		t.Fatalf("not-found prefix changed: %q", msg)
	}
	if strings.Contains(msg, "Closest match") {
		t.Fatalf("unrelated old_text must not produce a closest-match snippet: %q", msg)
	}
	if !strings.HasSuffix(msg, " (file has 12 lines)") {
		t.Fatalf("expected line-count fallback, got: %q", msg)
	}
}
