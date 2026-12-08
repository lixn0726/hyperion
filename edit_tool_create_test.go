package hyperion

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hyperion/model"
)

func TestApplyAtomicFileEdits_CreatesMissingFileAtNestedPath(t *testing.T) {
	workDir := t.TempDir()
	content := "package demo\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n"

	applied, err := ApplyAtomicFileEdits(workDir, "internal/demo/add.go", []FileTextEdit{
		{OldText: "", NewText: content},
	})
	if err != nil {
		t.Fatalf("create unexpected error: %v", err)
	}
	if !applied.Created {
		t.Fatalf("expected Created=true, got %+v", applied)
	}
	if applied.EditsApplied != 1 {
		t.Fatalf("expected 1 edit applied, got %d", applied.EditsApplied)
	}
	if applied.BytesWritten != len(content) {
		t.Fatalf("expected %d bytes, got %d", len(content), applied.BytesWritten)
	}
	if applied.RelPath != "internal/demo/add.go" {
		t.Fatalf("unexpected rel path %q", applied.RelPath)
	}
	if !strings.Contains(applied.Diff, "+func Add(a, b int) int {") {
		t.Fatalf("expected addition in diff, got:\n%s", applied.Diff)
	}

	fullPath := filepath.Join(workDir, "internal", "demo", "add.go")
	onDisk, err := os.ReadFile(fullPath)
	if err != nil {
		t.Fatalf("read created file: %v", err)
	}
	if string(onDisk) != content {
		t.Fatalf("content mismatch:\nwant %q\ngot  %q", content, string(onDisk))
	}
	info, err := os.Stat(fullPath)
	if err != nil {
		t.Fatalf("stat created file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != newFilePerm {
		t.Fatalf("expected perm %o, got %o", newFilePerm, perm)
	}
}

// The whole point of routing content through edit_file is that no escaping layer
// sits between the model's text and the file, so creation must store it verbatim.
func TestApplyAtomicFileEdits_CreateCarriesTextVerbatim(t *testing.T) {
	workDir := t.TempDir()
	content := "const msg = `raw ${template} $VAR`; // \"quoted\" 'single'\n" +
		"path := \"C:\\\\tmp\\\\x\"\n" +
		"\tindented with tab\n" +
		"email@host: \"no brace expansion here\"\n"

	applied, err := ApplyAtomicFileEdits(workDir, "notes/raw.txt", []FileTextEdit{
		{OldText: "", NewText: content},
	})
	if err != nil {
		t.Fatalf("create unexpected error: %v", err)
	}
	if !applied.Created {
		t.Fatalf("expected Created=true, got %+v", applied)
	}
	onDisk, err := os.ReadFile(filepath.Join(workDir, "notes", "raw.txt"))
	if err != nil {
		t.Fatalf("read created file: %v", err)
	}
	if string(onDisk) != content {
		t.Fatalf("content not stored verbatim:\nwant %q\ngot  %q", content, string(onDisk))
	}
}

func TestApplyAtomicFileEdits_CreateRejectsAmbiguousShapes(t *testing.T) {
	cases := []struct {
		name  string
		edits []FileTextEdit
		want  string
	}{
		{
			name:  "multiple edits",
			edits: []FileTextEdit{{OldText: "", NewText: "a"}, {OldText: "", NewText: "b"}},
			want:  "exactly one edit",
		},
		{
			name:  "non-empty old_text",
			edits: []FileTextEdit{{OldText: "existing", NewText: "b"}},
			want:  "set old_text to \"\"",
		},
		{
			name:  "empty new_text",
			edits: []FileTextEdit{{OldText: "", NewText: ""}},
			want:  "new_text is empty",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			workDir := t.TempDir()
			_, err := ApplyAtomicFileEdits(workDir, "new/file.txt", tc.edits)
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %q", tc.want, err.Error())
			}
			if _, statErr := os.Stat(filepath.Join(workDir, "new", "file.txt")); !os.IsNotExist(statErr) {
				t.Fatalf("rejected create must not leave a file behind")
			}
		})
	}
}

func TestApplyAtomicFileEdits_CreateRejectsInvalidUTF8(t *testing.T) {
	workDir := t.TempDir()
	_, err := ApplyAtomicFileEdits(workDir, "bad.txt", []FileTextEdit{{OldText: "", NewText: "\xff\xfe"}})
	if err == nil {
		t.Fatal("expected invalid UTF-8 error")
	}
	if !strings.Contains(err.Error(), "not valid UTF-8") {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(workDir, "bad.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("rejected create must not leave a file behind")
	}
}

func TestApplyAtomicFileEdits_CreateConfinedToWorkspace(t *testing.T) {
	workDir := t.TempDir()
	outsideDir := t.TempDir()

	cases := []struct {
		name   string
		target string
	}{
		{"relative escape", "../escape.txt"},
		{"absolute escape", filepath.Join(outsideDir, "escape.txt")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ApplyAtomicFileEdits(workDir, tc.target, []FileTextEdit{{OldText: "", NewText: "x"}})
			if err == nil {
				t.Fatalf("expected confinement error for %q", tc.target)
			}
			if !strings.Contains(err.Error(), "escapes workspace") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestApplyAtomicFileEdits_EmptyOldTextDoesNotOverwriteExistingFile(t *testing.T) {
	workDir := t.TempDir()
	fullPath := writeWorkspaceFixture(t, workDir, "keep.txt", "original\n", 0o600)

	_, err := ApplyAtomicFileEdits(workDir, "keep.txt", []FileTextEdit{{OldText: "", NewText: "clobbered"}})
	if err == nil {
		t.Fatal("expected empty old_text on an existing file to be rejected")
	}
	if !strings.Contains(err.Error(), "old_text must not be empty") {
		t.Fatalf("unexpected error: %v", err)
	}
	onDisk, readErr := os.ReadFile(fullPath)
	if readErr != nil {
		t.Fatalf("read existing file: %v", readErr)
	}
	if string(onDisk) != "original\n" {
		t.Fatalf("existing file was modified: %q", string(onDisk))
	}
}

func TestFormatAppliedEditResult_CreatedShowsCreatedFlag(t *testing.T) {
	out := formatAppliedEditResult(AppliedFileEdit{
		RelPath:      "a.go",
		Created:      true,
		BytesWritten: 12,
		Diff:         "--- a/a.go\n+++ b/a.go\n+package a\n",
	})
	if !strings.Contains(out, "created: true") {
		t.Fatalf("expected created flag in output:\n%s", out)
	}
	if strings.Contains(out, "edits_applied") {
		t.Fatalf("created result should not report edits_applied:\n%s", out)
	}
}

func TestToolDescriptionAndPrompt_RouteFileEditsToEditFile(t *testing.T) {
	desc := RunCodeToolDef().Description
	if strings.Contains(desc, "making edits") {
		t.Fatalf("run_code description still invites edits: %q", desc)
	}
	if !strings.Contains(desc, "edit_file") {
		t.Fatalf("run_code description should point content edits at edit_file: %q", desc)
	}

	spec := SandboxSpec{Name: "local-bun", Language: "typescript", Filesystem: FilesystemWorkspaceRW}
	prompt := BuildSystemPromptWithOptions(SystemPromptOptions{
		Sandbox:           spec,
		RuntimeDecls:      DefaultRuntimeHelperDeclsForSpec(spec),
		RuntimeGuidelines: DefaultRuntimeHelperGuidelinesForSpec(spec),
		ActiveTools:       []model.ToolDef{RunCodeToolDef(), EditFileToolDef(), SearchHistoryToolDef()},
	})
	if !strings.Contains(prompt, "Create and edit workspace files with `edit_file`") {
		t.Fatalf("writable prompt should route file edits to edit_file:\n%s", prompt)
	}
	if strings.Contains(prompt, "Act primarily via `run_code`") {
		t.Fatalf("writable prompt should not tell the model to act primarily via run_code:\n%s", prompt)
	}

	// Without the edit_file tool there is no alternative entry point, so the
	// original single-tool rule must survive.
	readOnlyPrompt := BuildSystemPromptWithOptions(SystemPromptOptions{
		Sandbox:           spec,
		RuntimeDecls:      DefaultRuntimeHelperDeclsForSpec(spec),
		RuntimeGuidelines: DefaultRuntimeHelperGuidelinesForSpec(spec),
		ActiveTools:       []model.ToolDef{RunCodeToolDef(), SearchHistoryToolDef()},
	})
	if !strings.Contains(readOnlyPrompt, "Act primarily via `run_code`") {
		t.Fatalf("prompt without edit_file should keep the run_code-first rule:\n%s", readOnlyPrompt)
	}
}
