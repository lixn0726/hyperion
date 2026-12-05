package hyperion

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hyperion/model"
)

func TestApplyAtomicFileEdits_MultiHunkDiffLiteralsAndPermissions(t *testing.T) {
	workDir := t.TempDir()
	relTarget := "scripts/deploy.sh"
	fullTarget := writeWorkspaceFixture(t, workDir, relTarget, strings.Join([]string{
		"#!/usr/bin/env bash",
		"set -euo pipefail",
		"APP_ENV=staging",
		"echo \"starting deploy\"",
		" verify_checksum",
		"ARCHIVE_PATTERN=release-v1",
		"echo \"done\"",
		"",
	}, "\n"), 0o755)

	// 1) Single-hunk exact edit preserving literal $1 / $& and 0o755 permissions.
	singleApplied, err := ApplyAtomicFileEdits(workDir, relTarget, []FileTextEdit{
		{
			OldText: `echo "starting deploy"`,
			NewText: `echo "starting deploy ($1 / $&)"`,
		},
	})
	if err != nil {
		t.Fatalf("single-hunk ApplyAtomicFileEdits unexpected error: %v", err)
	}
	if singleApplied.EditsApplied != 1 || !strings.Contains(singleApplied.Diff, `+echo "starting deploy ($1 / $&)"`) {
		t.Fatalf("unexpected single-hunk result: %+v", singleApplied)
	}

	// 2) Three non-overlapping hunks in reverse/unsorted file offset order,
	// including $1 and $& literals that naive regex replacement would corrupt.
	unsortedEdits := []FileTextEdit{
		{
			OldText: "ARCHIVE_PATTERN=release-v1",
			NewText: "ARCHIVE_PATTERN=release-$1-literal-$&",
		},
		{
			OldText: "APP_ENV=staging",
			NewText: "APP_ENV=production\nREGION=us-east-1",
		},
		{
			OldText: " verify_checksum",
			NewText: "verify_signature \"$1\" \"$&\"",
		},
	}

	applied, err := ApplyAtomicFileEdits(workDir, relTarget, unsortedEdits)
	if err != nil {
		t.Fatalf("ApplyAtomicFileEdits unexpected error: %v", err)
	}

	wantContent := strings.Join([]string{
		"#!/usr/bin/env bash",
		"set -euo pipefail",
		"APP_ENV=production",
		"REGION=us-east-1",
		`echo "starting deploy ($1 / $&)"`,
		"verify_signature \"$1\" \"$&\"",
		"ARCHIVE_PATTERN=release-$1-literal-$&",
		"echo \"done\"",
		"",
	}, "\n")

	if applied.RelPath != relTarget {
		t.Fatalf("RelPath = %q, want %q", applied.RelPath, relTarget)
	}
	if applied.EditsApplied != 3 {
		t.Fatalf("EditsApplied = %d, want 3", applied.EditsApplied)
	}
	if applied.BytesWritten != len(wantContent) {
		t.Fatalf("BytesWritten = %d, want %d", applied.BytesWritten, len(wantContent))
	}

	for _, wantFragment := range []string{
		"--- a/scripts/deploy.sh\n+++ b/scripts/deploy.sh\n",
		"@@ -1,7 +1,8 @@",
		"-APP_ENV=staging",
		"+APP_ENV=production",
		"+REGION=us-east-1",
		`- verify_checksum`,
		`+verify_signature "$1" "$&"`,
		"-ARCHIVE_PATTERN=release-v1",
		"+ARCHIVE_PATTERN=release-$1-literal-$&",
	} {
		if !strings.Contains(applied.Diff, wantFragment) {
			t.Fatalf("unified diff missing %q:\n%s", wantFragment, applied.Diff)
		}
	}

	diskBytes, err := os.ReadFile(fullTarget)
	if err != nil {
		t.Fatalf("read updated file: %v", err)
	}
	if string(diskBytes) != wantContent {
		t.Fatalf("disk content mismatch:\ngot:\n%s\nwant:\n%s", string(diskBytes), wantContent)
	}

	fileStat, err := os.Stat(fullTarget)
	if err != nil {
		t.Fatalf("stat updated file: %v", err)
	}
	if gotPerm := fileStat.Mode().Perm(); gotPerm != 0o755 {
		t.Fatalf("file permissions = %#o, want 0o755", gotPerm)
	}
	assertNoLeftoverStagingFiles(t, filepath.Dir(fullTarget))
}

func TestApplyAtomicFileEdits_CRLFAndTrailingWhitespaceFallback(t *testing.T) {
	workDir := t.TempDir()

	// Predominant CRLF file with trailing spaces and tabs on target lines.
	crlfOriginal := "header\r\nfirst = 1   \t\r\nsecond = 2  \r\nfooter\r\n"
	crlfTarget := writeWorkspaceFixture(t, workDir, "config.ini", crlfOriginal, 0o640)

	// OldText uses LF and omits trailing horizontal whitespace so exact match finds 0 occurrences.
	appliedCRLF, err := ApplyAtomicFileEdits(workDir, "config.ini", []FileTextEdit{
		{
			OldText: "first = 1\nsecond = 2",
			NewText: "first = 10\nsecond = 20\nthird = $1",
		},
	})
	if err != nil {
		t.Fatalf("CRLF fallback edit failed: %v", err)
	}

	wantCRLF := "header\r\nfirst = 10\r\nsecond = 20\r\nthird = $1\r\nfooter\r\n"
	gotCRLFBytes, err := os.ReadFile(crlfTarget)
	if err != nil {
		t.Fatalf("read CRLF file: %v", err)
	}
	if string(gotCRLFBytes) != wantCRLF {
		t.Fatalf("CRLF content = %q, want %q", string(gotCRLFBytes), wantCRLF)
	}
	if bareLF := strings.ReplaceAll(string(gotCRLFBytes), "\r\n", ""); strings.Contains(bareLF, "\n") {
		t.Fatalf("expected pure CRLF line endings, found bare LF in %q", string(gotCRLFBytes))
	}
	if !strings.Contains(appliedCRLF.Diff, "--- a/config.ini\n+++ b/config.ini\n") {
		t.Fatalf("unexpected CRLF diff header:\n%s", appliedCRLF.Diff)
	}

	// LF file where OldText ends with '\n' and matches only after stripping trailing spaces/tabs.
	lfOriginal := "alpha   \nbeta\t\t\ngamma\n"
	lfTarget := writeWorkspaceFixture(t, workDir, "notes.txt", lfOriginal, 0o600)

	if _, err := ApplyAtomicFileEdits(workDir, "notes.txt", []FileTextEdit{
		{OldText: "alpha\nbeta\n", NewText: "ALPHA\nBETA\n"},
	}); err != nil {
		t.Fatalf("LF whitespace-normalized edit failed: %v", err)
	}
	gotLFBytes, err := os.ReadFile(lfTarget)
	if err != nil {
		t.Fatalf("read LF file: %v", err)
	}
	if wantLF := "ALPHA\nBETA\ngamma\n"; string(gotLFBytes) != wantLF {
		t.Fatalf("LF content = %q, want %q", string(gotLFBytes), wantLF)
	}
}

func TestApplyAtomicFileEdits_AtomicityAndConfinementErrors(t *testing.T) {
	outerRoot := t.TempDir()
	workDir := filepath.Join(outerRoot, "workspace")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}

	outsidePath := filepath.Join(outerRoot, "outside.txt")
	outsideOriginal := []byte("secret-outside-line\n")
	if err := os.WriteFile(outsidePath, outsideOriginal, 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	symlinkPath := filepath.Join(workDir, "linked_outside.txt")
	if err := os.Symlink(outsidePath, symlinkPath); err != nil {
		t.Fatalf("create escaping symlink: %v", err)
	}

	subDirPath := filepath.Join(workDir, "nested_dir")
	if err := os.MkdirAll(subDirPath, 0o755); err != nil {
		t.Fatalf("mkdir nested_dir: %v", err)
	}

	relTarget := "service.go"
	originalSource := strings.Join([]string{
		"package sample",
		"",
		"const version = \"v1\"",
		"var dup = 1",
		"var middle = 2",
		"var dup = 1",
		"const footer = \"end\"",
		"",
	}, "\n")
	targetFile := writeWorkspaceFixture(t, workDir, relTarget, originalSource, 0o755)

	errorCases := []struct {
		name       string
		targetPath string
		edits      []FileTextEdit
		wantErrSub string
	}{
		{
			name:       "second_hunk_matches_zero_times",
			targetPath: relTarget,
			edits: []FileTextEdit{
				{OldText: `const version = "v1"`, NewText: `const version = "v2"`},
				{OldText: "non_existent_symbol", NewText: "replacement"},
			},
			wantErrSub: "edit #2: old_text not found in service.go",
		},
		{
			name:       "second_hunk_matches_twice_ambiguous",
			targetPath: relTarget,
			edits: []FileTextEdit{
				{OldText: `const version = "v1"`, NewText: `const version = "v2"`},
				{OldText: "var dup = 1", NewText: "var dup = 99"},
			},
			wantErrSub: "edit #2: old_text matched 2 times in service.go",
		},
		{
			name:       "overlapping_hunks",
			targetPath: relTarget,
			edits: []FileTextEdit{
				{OldText: "var middle = 2\nvar dup = 1\nconst footer", NewText: "replaced_block_b"},
				{OldText: "const version = \"v1\"\nvar dup = 1\nvar middle = 2", NewText: "replaced_block_a"},
			},
			wantErrSub: "edits #1 and #2 overlap in service.go",
		},
		{
			name:       "empty_edits_slice",
			targetPath: relTarget,
			edits:      nil,
			wantErrSub: "edits must contain at least one replacement",
		},
		{
			name:       "empty_old_text",
			targetPath: relTarget,
			edits:      []FileTextEdit{{OldText: "", NewText: "inserted"}},
			wantErrSub: "edit #1: old_text must not be empty",
		},
		{
			name:       "identical_old_and_new_text",
			targetPath: relTarget,
			edits:      []FileTextEdit{{OldText: `const version = "v1"`, NewText: `const version = "v1"`}},
			wantErrSub: "edit #1: old_text and new_text are identical",
		},
		{
			name:       "path_escapes_workspace_via_dotdot",
			targetPath: "../outside.txt",
			edits:      []FileTextEdit{{OldText: "secret-outside-line", NewText: "tampered"}},
			wantErrSub: "path escapes workspace",
		},
		{
			name:       "symlink_escapes_workspace",
			targetPath: "linked_outside.txt",
			edits:      []FileTextEdit{{OldText: "secret-outside-line", NewText: "tampered"}},
			wantErrSub: "symlink escapes workspace",
		},
		{
			name:       "target_is_directory",
			targetPath: "nested_dir",
			edits:      []FileTextEdit{{OldText: "a", NewText: "b"}},
			wantErrSub: "cannot overwrite directory",
		},
	}

	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ApplyAtomicFileEdits(workDir, tc.targetPath, tc.edits)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErrSub)
			}
			if !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErrSub)
			}

			assertFileBytesAndPerm(t, targetFile, []byte(originalSource), 0o755)
			assertFileBytesAndPerm(t, outsidePath, outsideOriginal, 0o600)
			assertNoLeftoverStagingFiles(t, workDir)
		})
	}
}

func TestApplyAtomicFileEdits_OverlappingAmbiguityAndTrailingSpaceGuard(t *testing.T) {
	t.Run("overlapping_exact_duplicate_rejected_atomically", func(t *testing.T) {
		workDir := t.TempDir()
		exactOriginal := "foo\nfoo\nfoo\n"
		exactFile := writeWorkspaceFixture(t, workDir, "overlap_exact.txt", exactOriginal, 0o640)

		_, err := ApplyAtomicFileEdits(workDir, "overlap_exact.txt", []FileTextEdit{
			{OldText: "foo\nfoo", NewText: "bar\nbar"},
		})
		if err == nil || !strings.Contains(err.Error(), "edit #1: old_text matched 2 times in overlap_exact.txt; include more surrounding context") {
			t.Fatalf("expected overlapping exact duplicate error, got: %v", err)
		}
		assertFileBytesAndPerm(t, exactFile, []byte(exactOriginal), 0o640)
		assertNoLeftoverStagingFiles(t, workDir)

		batchOriginal := "header\nfoo\nfoo\nfoo\n"
		batchFile := writeWorkspaceFixture(t, workDir, "overlap_exact_batch.txt", batchOriginal, 0o640)
		_, batchErr := ApplyAtomicFileEdits(workDir, "overlap_exact_batch.txt", []FileTextEdit{
			{OldText: "header", NewText: "HEADER"},
			{OldText: "foo\nfoo", NewText: "bar\nbar"},
		})
		if batchErr == nil || !strings.Contains(batchErr.Error(), "edit #2: old_text matched 2 times in overlap_exact_batch.txt") {
			t.Fatalf("expected atomic batch rejection on overlapping exact duplicate, got: %v", batchErr)
		}
		assertFileBytesAndPerm(t, batchFile, []byte(batchOriginal), 0o640)
		assertNoLeftoverStagingFiles(t, workDir)
	})

	t.Run("overlapping_whitespace_normalized_duplicate_rejected_atomically", func(t *testing.T) {
		workDir := t.TempDir()
		normOriginal := "foo\nfoo\nfoo\n"
		normFile := writeWorkspaceFixture(t, workDir, "overlap_norm.txt", normOriginal, 0o640)

		_, err := ApplyAtomicFileEdits(workDir, "overlap_norm.txt", []FileTextEdit{
			{OldText: "foo  \nfoo\t", NewText: "bar\nbar"},
		})
		if err == nil || !strings.Contains(err.Error(), "edit #1: old_text matched 2 times (whitespace-normalized) in overlap_norm.txt; include more surrounding context") {
			t.Fatalf("expected overlapping normalized duplicate error, got: %v", err)
		}
		assertFileBytesAndPerm(t, normFile, []byte(normOriginal), 0o640)
		assertNoLeftoverStagingFiles(t, workDir)

		batchOriginal := "header\nfoo\nfoo\nfoo\n"
		batchFile := writeWorkspaceFixture(t, workDir, "overlap_norm_batch.txt", batchOriginal, 0o640)
		_, batchErr := ApplyAtomicFileEdits(workDir, "overlap_norm_batch.txt", []FileTextEdit{
			{OldText: "header", NewText: "HEADER"},
			{OldText: "foo  \nfoo\t", NewText: "bar\nbar"},
		})
		if batchErr == nil || !strings.Contains(batchErr.Error(), "edit #2: old_text matched 2 times (whitespace-normalized) in overlap_norm_batch.txt") {
			t.Fatalf("expected atomic batch rejection on overlapping normalized duplicate, got: %v", batchErr)
		}
		assertFileBytesAndPerm(t, batchFile, []byte(batchOriginal), 0o640)
		assertNoLeftoverStagingFiles(t, workDir)
	})

	t.Run("unterminated_whitespace_only_final_line_rejected", func(t *testing.T) {
		workDir := t.TempDir()
		blankLineOriginal := "alpha\n\nbeta\n"
		blankLineFile := writeWorkspaceFixture(t, workDir, "unterminated_ws.txt", blankLineOriginal, 0o640)

		_, err := ApplyAtomicFileEdits(workDir, "unterminated_ws.txt", []FileTextEdit{
			{OldText: "alpha\n    ", NewText: "ALPHA"},
		})
		if err == nil || !strings.Contains(err.Error(), "edit #1: old_text not found in unterminated_ws.txt") {
			t.Fatalf("expected not-found error for unterminated whitespace-only trailing line, got: %v", err)
		}
		assertFileBytesAndPerm(t, blankLineFile, []byte(blankLineOriginal), 0o640)
		assertNoLeftoverStagingFiles(t, workDir)
	})
}

func TestApplyAtomicFileEdits_LargeMiddleReplacementBoundedLinearDiff(t *testing.T) {
	workDir := t.TempDir()

	const middleLineCount = 3000
	var headerBuilder, oldMidBuilder, newMidBuilder, footerBuilder strings.Builder
	for i := range 10 {
		fmt.Fprintf(&headerBuilder, "header-line-%02d\n", i)
		fmt.Fprintf(&footerBuilder, "footer-line-%02d\n", i)
	}
	for i := range middleLineCount {
		fmt.Fprintf(&oldMidBuilder, "old-middle-line-%04d\n", i)
		fmt.Fprintf(&newMidBuilder, "new-middle-line-%04d\n", i)
	}

	oldMidText := oldMidBuilder.String()
	newMidText := newMidBuilder.String()
	originalContent := headerBuilder.String() + oldMidText + footerBuilder.String()
	wantContent := headerBuilder.String() + newMidText + footerBuilder.String()

	targetFile := writeWorkspaceFixture(t, workDir, "large.txt", originalContent, 0o644)

	runtime.GC()
	var memBefore, memAfter runtime.MemStats
	runtime.ReadMemStats(&memBefore)
	startedAt := time.Now()
	diffOnly := buildUnifiedDiff("large.txt", originalContent, wantContent, defaultDiffContextLines)
	diffElapsed := time.Since(startedAt)
	runtime.ReadMemStats(&memAfter)

	if diffElapsed >= 100*time.Millisecond {
		t.Fatalf("buildUnifiedDiff took %v for %d-line middle replacement, want < 100ms", diffElapsed, middleLineCount)
	}
	// Unbounded O(D^2) Myers trace at D=6000 would allocate ~288 MiB of frontier slices alone.
	allocBytes := memAfter.TotalAlloc - memBefore.TotalAlloc
	if allocBytes > 32*1024*1024 {
		t.Fatalf("buildUnifiedDiff allocated %d bytes (> 32 MiB), expected O(N) linear fallback", allocBytes)
	}

	applied, err := ApplyAtomicFileEdits(workDir, "large.txt", []FileTextEdit{
		{OldText: oldMidText, NewText: newMidText},
	})
	if err != nil {
		t.Fatalf("ApplyAtomicFileEdits on large file failed: %v", err)
	}
	if applied.Diff != diffOnly {
		t.Fatalf("ApplyAtomicFileEdits diff differed from buildUnifiedDiff")
	}
	for _, wantFragment := range []string{
		"--- a/large.txt\n+++ b/large.txt\n",
		"@@ -9,3004 +9,3004 @@\n",
		" header-line-08\n header-line-09\n",
		"-old-middle-line-0000\n",
		"-old-middle-line-2999\n",
		"+new-middle-line-0000\n",
		"+new-middle-line-2999\n",
		" footer-line-00\n footer-line-01\n",
	} {
		if !strings.Contains(applied.Diff, wantFragment) {
			t.Fatalf("large unified diff missing %q", wantFragment)
		}
	}
	assertFileBytesAndPerm(t, targetFile, []byte(wantContent), 0o644)
	assertNoLeftoverStagingFiles(t, workDir)
}

func TestEditFileTool_RunTurnWithBridgeApprovalAndDenial(t *testing.T) {
	t.Run("approved_updates_file_emits_event_and_records_trace", func(t *testing.T) {
		ctx := context.Background()
		workDir := t.TempDir()
		traceRoot := t.TempDir()
		targetFile := writeWorkspaceFixture(t, workDir, "app.ts", "export const port = 3000;\n", 0o644)

		var seenApproval ApprovalRequest
		bridge, err := NewHostBridge(WorkspaceCapabilities(workDir), func(_ context.Context, req ApprovalRequest) (bool, string) {
			seenApproval = req
			return true, ""
		})
		if err != nil {
			t.Fatalf("NewHostBridge: %v", err)
		}
		defer func() { _ = bridge.Close(ctx) }()

		editCallInput := mustMarshalEditInput(t, "app.ts", []FileTextEdit{
			{OldText: "export const port = 3000;", NewText: "export const port = 8080;"},
		})

		client := &fakeModel{
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				func(req model.Request) (model.Response, []model.StreamEvent, error) {
					if !slices.ContainsFunc(req.Tools, func(td model.ToolDef) bool { return td.Name == "edit_file" }) {
						t.Fatalf("expected edit_file tool definition in outbound request")
					}
					return model.Response{
						StopReason: "tool_use",
						Message: model.Message{
							Role: model.RoleAssistant,
							Blocks: []model.Block{{
								Kind:  model.BlockToolCall,
								ID:    "call_edit_approve",
								Name:  "edit_file",
								Input: editCallInput,
							}},
						},
					}, nil, nil
				},
				func(_ model.Request) (model.Response, []model.StreamEvent, error) {
					return model.Response{
						StopReason: "end_turn",
						Message: model.Message{
							Role:   model.RoleAssistant,
							Blocks: []model.Block{{Kind: model.BlockText, Text: "Updated port to 8080."}},
						},
					}, nil, nil
				},
			},
		}

		sess, err := NewSession(client, &fakeSandbox{spec: SandboxSpec{Name: "fake"}}, Config{
			Model:     "test-model",
			WorkDir:   workDir,
			TraceDir:  traceRoot,
			SessionID: "edit-approved-session",
			Bridge:    bridge,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer func() { _ = sess.Close(ctx) }()

		var hostEvents []HostCallRecord
		turnRes, err := sess.RunTurn(ctx, "Change port to 8080", func(ev Event) {
			if ev.Kind == EventHostCall && ev.HostCall != nil {
				hostEvents = append(hostEvents, *ev.HostCall)
			}
		})
		if err != nil {
			t.Fatalf("RunTurn unexpected error: %v", err)
		}
		if turnRes.Reply != "Updated port to 8080." {
			t.Fatalf("Reply = %q, want %q", turnRes.Reply, "Updated port to 8080.")
		}

		if seenApproval.Capability != "workspace.edit_file" || seenApproval.Risk != RiskMutating {
			t.Fatalf("ApprovalRequest = %+v, want capability=workspace.edit_file risk=mutating", seenApproval)
		}
		assertFileBytesAndPerm(t, targetFile, []byte("export const port = 8080;\n"), 0o644)

		toolRes := findToolResultBlock(t, client.requests[1], "call_edit_approve")
		if toolRes.IsError {
			t.Fatalf("expected non-error tool_result, got error: %s", toolRes.Text)
		}
		for _, wantLine := range []string{
			"path: app.ts",
			"edits_applied: 1",
			"--- a/app.ts\n+++ b/app.ts",
			"-export const port = 3000;",
			"+export const port = 8080;",
		} {
			if !strings.Contains(toolRes.Text, wantLine) {
				t.Fatalf("tool_result missing %q:\n%s", wantLine, toolRes.Text)
			}
		}

		if len(hostEvents) != 1 || hostEvents[0].Capability != "workspace.edit_file" || hostEvents[0].Approval != "approved" || !hostEvents[0].OK {
			t.Fatalf("EventHostCall records = %+v, want 1 approved OK workspace.edit_file record", hostEvents)
		}

		inspected, err := InspectTrace(traceRoot, sess.SessionID())
		if err != nil {
			t.Fatalf("InspectTrace: %v", err)
		}
		if len(inspected.HostCalls) != 1 {
			t.Fatalf("InspectTrace HostCalls len = %d, want 1", len(inspected.HostCalls))
		}
		rec := inspected.HostCalls[0]
		if rec.Capability != "workspace.edit_file" || rec.Risk != RiskMutating || rec.Approval != "approved" || !rec.OK {
			t.Fatalf("persisted HostCallRecord = %+v", rec)
		}
	})

	t.Run("denied_returns_is_error_tool_result_without_aborting_turn", func(t *testing.T) {
		ctx := context.Background()
		workDir := t.TempDir()
		traceRoot := t.TempDir()
		originalBytes := []byte("export const mode = \"safe\";\n")
		targetFile := writeWorkspaceFixture(t, workDir, "mode.ts", string(originalBytes), 0o600)

		bridge, err := NewHostBridge(WorkspaceCapabilities(workDir), func(_ context.Context, req ApprovalRequest) (bool, string) {
			return false, "writes locked by user policy"
		})
		if err != nil {
			t.Fatalf("NewHostBridge: %v", err)
		}
		defer func() { _ = bridge.Close(ctx) }()

		editCallInput := mustMarshalEditInput(t, "mode.ts", []FileTextEdit{
			{OldText: `"safe"`, NewText: `"unsafe"`},
		})

		client := &fakeModel{
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				func(_ model.Request) (model.Response, []model.StreamEvent, error) {
					return model.Response{
						StopReason: "tool_use",
						Message: model.Message{
							Role: model.RoleAssistant,
							Blocks: []model.Block{{
								Kind:  model.BlockToolCall,
								ID:    "call_edit_deny",
								Name:  "edit_file",
								Input: editCallInput,
							}},
						},
					}, nil, nil
				},
				func(_ model.Request) (model.Response, []model.StreamEvent, error) {
					return model.Response{
						StopReason: "end_turn",
						Message: model.Message{
							Role:   model.RoleAssistant,
							Blocks: []model.Block{{Kind: model.BlockText, Text: "Reporting denial without crashing turn."}},
						},
					}, nil, nil
				},
			},
		}

		sess, err := NewSession(client, &fakeSandbox{spec: SandboxSpec{Name: "fake"}}, Config{
			Model:     "test-model",
			WorkDir:   workDir,
			TraceDir:  traceRoot,
			SessionID: "edit-denied-session",
			Bridge:    bridge,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer func() { _ = sess.Close(ctx) }()

		var hostEvents []HostCallRecord
		turnRes, err := sess.RunTurn(ctx, "Switch mode to unsafe", func(ev Event) {
			if ev.Kind == EventHostCall && ev.HostCall != nil {
				hostEvents = append(hostEvents, *ev.HostCall)
			}
		})
		if err != nil {
			t.Fatalf("RunTurn should not abort with Go error on approval denial: %v", err)
		}
		if turnRes.Reply != "Reporting denial without crashing turn." {
			t.Fatalf("Reply = %q", turnRes.Reply)
		}

		assertFileBytesAndPerm(t, targetFile, originalBytes, 0o600)

		toolRes := findToolResultBlock(t, client.requests[1], "call_edit_deny")
		if !toolRes.IsError {
			t.Fatalf("expected IsError=true tool_result on denial, got: %+v", toolRes)
		}
		if !strings.Contains(toolRes.Text, "tool workspace.edit_file denied: writes locked by user policy") {
			t.Fatalf("unexpected denial tool_result text: %q", toolRes.Text)
		}

		if len(hostEvents) != 1 || hostEvents[0].Approval != "denied" || hostEvents[0].OK {
			t.Fatalf("EventHostCall on denial = %+v", hostEvents)
		}

		inspected, err := InspectTrace(traceRoot, sess.SessionID())
		if err != nil {
			t.Fatalf("InspectTrace: %v", err)
		}
		if len(inspected.HostCalls) != 1 {
			t.Fatalf("InspectTrace HostCalls len = %d, want 1", len(inspected.HostCalls))
		}
		rec := inspected.HostCalls[0]
		if rec.Capability != "workspace.edit_file" || rec.Approval != "denied" || rec.OK || rec.Error != "writes locked by user policy" {
			t.Fatalf("persisted denied HostCallRecord = %+v", rec)
		}
	})
}

func TestEditFileTool_RunTurnWithoutBridge(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	targetFile := writeWorkspaceFixture(t, workDir, "pkg/math.go", "package pkg\n\nfunc Add(a, b int) int { return a - b }\n", 0o644)

	editCallInput := mustMarshalEditInput(t, "pkg/math.go", []FileTextEdit{
		{OldText: "return a - b", NewText: "return a + b"},
	})

	client := &fakeModel{
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(_ model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					StopReason: "tool_use",
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{{
							Kind:  model.BlockToolCall,
							ID:    "call_no_bridge",
							Name:  "edit_file",
							Input: editCallInput,
						}},
					},
				}, nil, nil
			},
			func(_ model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					StopReason: "end_turn",
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Fixed Add."}},
					},
				}, nil, nil
			},
		},
	}

	sess, err := NewSession(client, &fakeSandbox{spec: SandboxSpec{Name: "fake"}}, Config{
		Model:   "test-model",
		WorkDir: workDir,
		Bridge:  nil,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	var hostEventCount int
	turnRes, err := sess.RunTurn(ctx, "Fix Add bug", func(ev Event) {
		if ev.Kind == EventHostCall {
			hostEventCount++
		}
	})
	if err != nil {
		t.Fatalf("RunTurn without bridge failed: %v", err)
	}
	if turnRes.Reply != "Fixed Add." {
		t.Fatalf("Reply = %q, want %q", turnRes.Reply, "Fixed Add.")
	}
	if hostEventCount != 0 {
		t.Fatalf("expected 0 EventHostCall when Bridge is nil, got %d", hostEventCount)
	}

	assertFileBytesAndPerm(t, targetFile, []byte("package pkg\n\nfunc Add(a, b int) int { return a + b }\n"), 0o644)
	toolRes := findToolResultBlock(t, client.requests[1], "call_no_bridge")
	if toolRes.IsError || !strings.Contains(toolRes.Text, "--- a/pkg/math.go\n+++ b/pkg/math.go") {
		t.Fatalf("unexpected tool_result without bridge: %+v", toolRes)
	}
}

func TestExtensionRegistry_DeterministicOrderAndChaining(t *testing.T) {
	ctx := context.Background()
	var afterOrder []string
	var afterMu sync.Mutex

	extAlpha := &recordingExtension{
		extName: " alpha ",
		tools: []model.ToolDef{
			{Name: "alpha_one", Parameters: map[string]any{"type": "object"}},
			{Name: "alpha_two", Parameters: map[string]any{"type": "object"}},
		},
		onBefore: func(_ context.Context, call *OutboundCall) error {
			call.System += "|alpha"
			call.Messages = append(call.Messages, SequencedMessage{
				Seq: 10,
				Msg: model.Message{Role: model.RoleUser, Blocks: []model.Block{{Kind: model.BlockText, Text: "from-alpha"}}},
			})
			return nil
		},
		onAfter: func(_ context.Context, resp model.Response, ts time.Time) error {
			afterMu.Lock()
			afterOrder = append(afterOrder, fmt.Sprintf("alpha:%s:%d", resp.StopReason, ts.UnixNano()))
			afterMu.Unlock()
			return nil
		},
	}

	extBeta := &recordingExtension{
		extName: "beta",
		tools:   []model.ToolDef{{Name: "beta_one", Parameters: map[string]any{"type": "object"}}},
		onBefore: func(_ context.Context, call *OutboundCall) error {
			if !strings.HasSuffix(call.System, "|alpha") {
				return fmt.Errorf("beta expected alpha mutation first, got %q", call.System)
			}
			call.System += "->beta"
			call.Messages[0].Msg.Blocks[0].Text += "->beta"
			return nil
		},
		onAfter: func(_ context.Context, resp model.Response, ts time.Time) error {
			afterMu.Lock()
			afterOrder = append(afterOrder, fmt.Sprintf("beta:%s:%d", resp.StopReason, ts.UnixNano()))
			afterMu.Unlock()
			return nil
		},
	}

	extGamma := &recordingExtension{
		extName: "gamma",
		tools:   []model.ToolDef{{Name: "gamma_one", Parameters: map[string]any{"type": "object"}}},
		onBefore: func(_ context.Context, call *OutboundCall) error {
			call.System += "->gamma"
			return nil
		},
		onAfter: func(_ context.Context, resp model.Response, ts time.Time) error {
			afterMu.Lock()
			afterOrder = append(afterOrder, fmt.Sprintf("gamma:%s:%d", resp.StopReason, ts.UnixNano()))
			afterMu.Unlock()
			return nil
		},
	}

	reg, err := NewExtensionRegistry(extAlpha, extBeta, extGamma)
	if err != nil {
		t.Fatalf("NewExtensionRegistry: %v", err)
	}

	if wantNames := []string{"alpha", "beta", "gamma"}; !slices.Equal(reg.Names(), wantNames) {
		t.Fatalf("Names() = %v, want %v", reg.Names(), wantNames)
	}

	tools := reg.Tools()
	gotToolNames := make([]string, len(tools))
	for i, td := range tools {
		gotToolNames[i] = td.Name
	}
	if wantTools := []string{"alpha_one", "alpha_two", "beta_one", "gamma_one"}; !slices.Equal(gotToolNames, wantTools) {
		t.Fatalf("Tools() order = %v, want %v", gotToolNames, wantTools)
	}
	// Mutating returned Parameters map must not leak into subsequent Tools() snapshots.
	tools[0].Parameters["mutated"] = true
	if _, leaked := reg.Tools()[0].Parameters["mutated"]; leaked {
		t.Fatalf("expected defensive clone of ToolDef.Parameters")
	}

	outbound := OutboundCall{System: "base"}
	if err := reg.BeforeModelCall(ctx, &outbound); err != nil {
		t.Fatalf("BeforeModelCall: %v", err)
	}
	if outbound.System != "base|alpha->beta->gamma" {
		t.Fatalf("chained System = %q, want %q", outbound.System, "base|alpha->beta->gamma")
	}
	if len(outbound.Messages) != 1 || outbound.Messages[0].Msg.Blocks[0].Text != "from-alpha->beta" {
		t.Fatalf("chained Messages = %+v", outbound.Messages)
	}

	observedAt := time.Unix(1700000000, 12345).UTC()
	if err := reg.AfterModelCall(ctx, model.Response{StopReason: "end_turn"}, observedAt); err != nil {
		t.Fatalf("AfterModelCall: %v", err)
	}
	wantAfter := []string{
		fmt.Sprintf("alpha:end_turn:%d", observedAt.UnixNano()),
		fmt.Sprintf("beta:end_turn:%d", observedAt.UnixNano()),
		fmt.Sprintf("gamma:end_turn:%d", observedAt.UnixNano()),
	}
	if !slices.Equal(afterOrder, wantAfter) {
		t.Fatalf("AfterModelCall order = %v, want %v", afterOrder, wantAfter)
	}
}

func TestExtensionRegistry_ValidationAndConcurrentLifecycle(t *testing.T) {
	ctx := context.Background()

	var nilReg *ExtensionRegistry
	if err := nilReg.Register(&recordingExtension{extName: "x"}); err == nil || !strings.Contains(err.Error(), "extension registry is nil") {
		t.Fatalf("nil Register error = %v", err)
	}
	if err := nilReg.Unregister(ctx, "x"); err == nil || !strings.Contains(err.Error(), "extension registry is nil") {
		t.Fatalf("nil Unregister error = %v", err)
	}
	if err := nilReg.Close(ctx); err != nil {
		t.Fatalf("nil Close error = %v", err)
	}

	reg, err := NewExtensionRegistry()
	if err != nil {
		t.Fatalf("NewExtensionRegistry: %v", err)
	}
	if err := reg.Register(nil); err == nil || !strings.Contains(err.Error(), "extension must not be nil") {
		t.Fatalf("Register(nil) error = %v", err)
	}
	if err := reg.Register(&recordingExtension{extName: "   \t "}); err == nil || !strings.Contains(err.Error(), "extension name must not be empty") {
		t.Fatalf("Register(empty) error = %v", err)
	}
	if err := reg.Register(&recordingExtension{extName: "dup"}); err != nil {
		t.Fatalf("Register(dup): %v", err)
	}
	if err := reg.Register(&recordingExtension{extName: " dup "}); err == nil || !strings.Contains(err.Error(), `extension "dup" already registered`) {
		t.Fatalf("duplicate Register error = %v", err)
	}
	if err := reg.Unregister(ctx, "missing"); err == nil || !strings.Contains(err.Error(), `extension "missing" is not registered`) {
		t.Fatalf("missing Unregister error = %v", err)
	}

	// Verify Unregister closes ONLY the removed extension OUTSIDE reg.mu while preserving remaining order.
	keepFirst := &recordingExtension{extName: "keep-1"}
	keepSecond := &recordingExtension{extName: "keep-2"}
	keepThird := &recordingExtension{extName: "keep-3"}

	var namesObservedDuringClose []string
	removable := &recordingExtension{extName: "remove-middle"}

	orderedReg, err := NewExtensionRegistry(keepFirst, removable, keepSecond, keepThird)
	if err != nil {
		t.Fatalf("NewExtensionRegistry ordered: %v", err)
	}
	// Re-entering orderedReg.Names() and Register/Unregister inside Close proves
	// Unregister releases reg.mu before closing the detached extension.
	removable.onClose = func(context.Context) error {
		namesObservedDuringClose = orderedReg.Names()
		probe := &recordingExtension{extName: "reentrant-probe"}
		if regErr := orderedReg.Register(probe); regErr != nil {
			return regErr
		}
		return orderedReg.Unregister(ctx, "reentrant-probe")
	}

	if err := orderedReg.Unregister(ctx, "remove-middle"); err != nil {
		t.Fatalf("Unregister(remove-middle): %v", err)
	}
	wantRemaining := []string{"keep-1", "keep-2", "keep-3"}
	if !slices.Equal(namesObservedDuringClose, wantRemaining) {
		t.Fatalf("Names() inside Close = %v, want %v", namesObservedDuringClose, wantRemaining)
	}
	if !slices.Equal(orderedReg.Names(), wantRemaining) {
		t.Fatalf("Names() after Unregister = %v, want %v", orderedReg.Names(), wantRemaining)
	}
	if removable.closeCalls.Load() != 1 {
		t.Fatalf("removable closeCalls = %d, want 1", removable.closeCalls.Load())
	}
	if keepFirst.closeCalls.Load() != 0 || keepSecond.closeCalls.Load() != 0 || keepThird.closeCalls.Load() != 0 {
		t.Fatalf("expected surviving extensions to remain open")
	}

	// Concurrent Register / Unregister / snapshot hook stress test under -race.
	const workerCount = 12
	dynamicExts := make([]*recordingExtension, workerCount)
	var wg sync.WaitGroup
	stopReaders := make(chan struct{})

	for r := range 4 {
		wg.Add(1)
		go func(readerID int) {
			defer wg.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
					_ = orderedReg.Names()
					_ = orderedReg.Tools()
					call := OutboundCall{Turn: readerID, System: "concurrent"}
					_ = orderedReg.BeforeModelCall(ctx, &call)
					_ = orderedReg.AfterModelCall(ctx, model.Response{StopReason: "end_turn"}, time.Now())
				}
			}
		}(r)
	}

	var writerWG sync.WaitGroup
	for w := range workerCount {
		ext := &recordingExtension{
			extName: fmt.Sprintf("dyn-%02d", w),
			tools:   []model.ToolDef{{Name: fmt.Sprintf("tool_%02d", w)}},
			onBefore: func(_ context.Context, call *OutboundCall) error {
				call.System += "."
				return nil
			},
		}
		dynamicExts[w] = ext
		writerWG.Add(1)
		go func(candidate *recordingExtension) {
			defer writerWG.Done()
			if regErr := orderedReg.Register(candidate); regErr != nil {
				t.Errorf("concurrent Register(%s): %v", candidate.extName, regErr)
				return
			}
			if unregErr := orderedReg.Unregister(ctx, candidate.extName); unregErr != nil {
				t.Errorf("concurrent Unregister(%s): %v", candidate.extName, unregErr)
			}
		}(ext)
	}

	writerWG.Wait()
	close(stopReaders)
	wg.Wait()

	if !slices.Equal(orderedReg.Names(), wantRemaining) {
		t.Fatalf("Names() after concurrent churn = %v, want %v", orderedReg.Names(), wantRemaining)
	}
	for i, ext := range dynamicExts {
		if got := ext.closeCalls.Load(); got != 1 {
			t.Fatalf("dynamicExts[%d] closeCalls = %d, want 1", i, got)
		}
	}
	if keepFirst.closeCalls.Load() != 0 || keepSecond.closeCalls.Load() != 0 || keepThird.closeCalls.Load() != 0 {
		t.Fatalf("anchor extensions must not be closed during dynamic churn")
	}
}

func TestExtensionLifecycle_SessionCloseReverseOrderIdempotent(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()

	var lifecycleEvents []string
	var mu sync.Mutex
	recordLifecycle := func(label string) {
		mu.Lock()
		lifecycleEvents = append(lifecycleEvents, label)
		mu.Unlock()
	}

	extFirst := &recordingExtension{
		extName: "ext-first",
		onClose: func(context.Context) error {
			recordLifecycle("close:ext-first")
			return nil
		},
	}
	extSecond := &recordingExtension{
		extName: "ext-second",
		onClose: func(context.Context) error {
			recordLifecycle("close:ext-second")
			return nil
		},
	}
	extThird := &recordingExtension{
		extName: "ext-third",
		onClose: func(context.Context) error {
			recordLifecycle("close:ext-third")
			return errors.New("third cleanup warning")
		},
	}

	sess, err := NewSession(&fakeModel{}, &fakeSandbox{spec: SandboxSpec{Name: "fake"}}, Config{
		Model:      "test-model",
		WorkDir:    workDir,
		Extensions: []Extension{extFirst, extSecond, extThird},
		OnSandboxClose: []SandboxCloseHook{
			func(context.Context, SandboxCloseEvent) error {
				recordLifecycle("close:sandbox")
				return nil
			},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	firstCloseErr := sess.Close(ctx)
	if firstCloseErr == nil || !strings.Contains(firstCloseErr.Error(), "close extension ext-third: third cleanup warning") {
		t.Fatalf("first Session.Close error = %v, want ext-third close error", firstCloseErr)
	}

	wantOrder := []string{
		"close:ext-third",
		"close:ext-second",
		"close:ext-first",
		"close:sandbox",
	}
	if !slices.Equal(lifecycleEvents, wantOrder) {
		t.Fatalf("Session.Close lifecycle order = %v, want LIFO extensions before sandbox %v", lifecycleEvents, wantOrder)
	}

	// Second Session.Close must be idempotent for already-detached extensions.
	if secondCloseErr := sess.Close(ctx); secondCloseErr != nil {
		t.Fatalf("second Session.Close expected nil extension errors, got: %v", secondCloseErr)
	}
	if extFirst.closeCalls.Load() != 1 || extSecond.closeCalls.Load() != 1 || extThird.closeCalls.Load() != 1 {
		t.Fatalf("extension close counts = (%d, %d, %d), want (1, 1, 1)",
			extFirst.closeCalls.Load(), extSecond.closeCalls.Load(), extThird.closeCalls.Load())
	}
	if len(sess.Extensions().Names()) != 0 {
		t.Fatalf("expected empty ExtensionRegistry after Session.Close, got %v", sess.Extensions().Names())
	}
}

type recordingExtension struct {
	extName    string
	tools      []model.ToolDef
	onBefore   func(context.Context, *OutboundCall) error
	onAfter    func(context.Context, model.Response, time.Time) error
	onClose    func(context.Context) error
	closeCalls atomic.Int32
}

func (e *recordingExtension) Name() string { return e.extName }

func (e *recordingExtension) Tools() []model.ToolDef { return e.tools }

func (e *recordingExtension) BeforeModelCall(ctx context.Context, call *OutboundCall) error {
	if e.onBefore != nil {
		return e.onBefore(ctx, call)
	}
	return nil
}

func (e *recordingExtension) AfterModelCall(ctx context.Context, resp model.Response, observedAt time.Time) error {
	if e.onAfter != nil {
		return e.onAfter(ctx, resp, observedAt)
	}
	return nil
}

func (e *recordingExtension) Close(ctx context.Context) error {
	e.closeCalls.Add(1)
	if e.onClose != nil {
		return e.onClose(ctx)
	}
	return nil
}

func writeWorkspaceFixture(t *testing.T, workDir, relPath, content string, perm os.FileMode) string {
	t.Helper()
	fullPath := filepath.Join(workDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatalf("mkdir parent for %s: %v", relPath, err)
	}
	if err := os.WriteFile(fullPath, []byte(content), perm); err != nil {
		t.Fatalf("write fixture %s: %v", relPath, err)
	}
	if err := os.Chmod(fullPath, perm); err != nil {
		t.Fatalf("chmod fixture %s: %v", relPath, err)
	}
	return fullPath
}

func assertFileBytesAndPerm(t *testing.T, targetPath string, wantBytes []byte, wantPerm os.FileMode) {
	t.Helper()
	gotBytes, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatalf("read %s: %v", targetPath, err)
	}
	if !bytes.Equal(gotBytes, wantBytes) {
		t.Fatalf("file %s was modified!\ngot:  %q\nwant: %q", targetPath, string(gotBytes), string(wantBytes))
	}
	fileStat, err := os.Stat(targetPath)
	if err != nil {
		t.Fatalf("stat %s: %v", targetPath, err)
	}
	if gotPerm := fileStat.Mode().Perm(); gotPerm != wantPerm {
		t.Fatalf("file %s perm = %#o, want %#o", targetPath, gotPerm, wantPerm)
	}
}

func assertNoLeftoverStagingFiles(t *testing.T, dirPath string) {
	t.Helper()
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		t.Fatalf("readdir %s: %v", dirPath, err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".hyperion-edit-") {
			t.Fatalf("leftover staging file %q in %s", entry.Name(), dirPath)
		}
	}
}

func mustMarshalEditInput(t *testing.T, relPath string, edits []FileTextEdit) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"intent": "Edit file",
		"path":   relPath,
		"edits":  edits,
	})
	if err != nil {
		t.Fatalf("marshal edit_file input: %v", err)
	}
	return raw
}

func findToolResultBlock(t *testing.T, req model.Request, toolUseID string) model.Block {
	t.Helper()
	for _, msg := range req.Messages {
		for _, blk := range msg.Blocks {
			if blk.Kind == model.BlockToolResult && blk.ToolUseID == toolUseID {
				return blk
			}
		}
	}
	t.Fatalf("missing BlockToolResult for tool_use_id %q in request messages: %+v", toolUseID, req.Messages)
	return model.Block{}
}
