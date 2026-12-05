package hyperion

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"hyperion/model"
)

type readOnlyProbeExtension struct{}

func (readOnlyProbeExtension) Name() string { return "readonly-probe-ext" }

func (readOnlyProbeExtension) Tools() []model.ToolDef {
	return []model.ToolDef{{
		Name:        "inspect_metric",
		Description: "Read-only diagnostic extension tool.",
		Parameters:  map[string]any{"type": "object"},
	}}
}

func (readOnlyProbeExtension) BeforeModelCall(context.Context, *OutboundCall) error { return nil }

func (readOnlyProbeExtension) AfterModelCall(context.Context, model.Response, time.Time) error {
	return nil
}

func (readOnlyProbeExtension) Close(context.Context) error { return nil }

func (readOnlyProbeExtension) ExecuteTool(_ context.Context, call model.Block) (model.Block, error) {
	return model.Block{
		Kind:      model.BlockToolResult,
		ToolUseID: call.ID,
		Text:      "metric=ok",
	}, nil
}

func TestLocalBunSandboxReadOnlySeatbeltEnforcement(t *testing.T) {
	rwSandbox, err := NewLocalBunSandbox("")
	if err != nil {
		t.Skipf("bun unavailable: %v", err)
	}
	defer func() { _ = rwSandbox.Close(context.Background()) }()
	if rwSandbox.Spec().Filesystem != FilesystemWorkspaceRW {
		t.Fatalf("expected default LocalBunSandbox filesystem %q, got %q", FilesystemWorkspaceRW, rwSandbox.Spec().Filesystem)
	}

	roSandbox, err := NewLocalBunSandboxWithOptions(LocalBunOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("NewLocalBunSandboxWithOptions(ReadOnly) failed: %v", err)
	}
	defer func() { _ = roSandbox.Close(context.Background()) }()
	if roSandbox.Spec().Filesystem != FilesystemWorkspaceRO {
		t.Fatalf("expected read-only LocalBunSandbox filesystem %q, got %q", FilesystemWorkspaceRO, roSandbox.Spec().Filesystem)
	}

	if runtime.GOOS != "darwin" || !hasDarwinSeatbelt() {
		t.Skip("macOS sandbox-exec not available on this host")
	}

	t.Run("denies direct and child-spawned workspace writes including symlinked workdir", func(t *testing.T) {
		backingDir := filepath.Join(t.TempDir(), `real "workspace" dir`)
		if err := os.MkdirAll(backingDir, 0o755); err != nil {
			t.Fatalf("mkdir backingDir: %v", err)
		}
		targetFile := filepath.Join(backingDir, "protected.txt")
		if err := os.WriteFile(targetFile, []byte("immutable-baseline\n"), 0o644); err != nil {
			t.Fatalf("seed protected.txt: %v", err)
		}

		symlinkWorkDir := filepath.Join(t.TempDir(), "linked-workspace")
		if err := os.Symlink(backingDir, symlinkWorkDir); err != nil {
			t.Fatalf("symlink workspace: %v", err)
		}

		prelude := BuildRuntimePrelude(roSandbox.Spec(), nil, "")
		if strings.Contains(prelude.HelperDecls, "editFile") || strings.Contains(prelude.Code, "globalThis.editFile") {
			t.Fatalf("expected read-only prelude to omit editFile, got decls=%q", prelude.HelperDecls)
		}

		script := `
import fs from "node:fs/promises";
import os from "node:os";
import path from "node:path";

const span = await readSpan("protected.txt", 1, 5);
console.log("SPAN_OK=" + span.includes("immutable-baseline"));
console.log("EDIT_HELPER_TYPE=" + typeof (globalThis as any).editFile);

let directWriteBlocked = false;
try {
  await fs.writeFile("protected.txt", "mutated");
} catch {
  directWriteBlocked = true;
}

let createBlocked = false;
try {
  await Bun.write("created.txt", "nope");
} catch {
  createBlocked = true;
}

const child = Bun.spawnSync(["/bin/sh", "-c", "echo pwn > child_created.txt"]);
const outsideScratch = path.join(os.tmpdir(), "hyperion-ro-outside-" + process.pid + ".txt");
await fs.writeFile(outsideScratch, "scratch-ok");
await fs.unlink(outsideScratch);

console.log(JSON.stringify({
  directWriteBlocked,
  createBlocked,
  childExitNonZero: child.exitCode !== 0,
}));
`
		res, err := roSandbox.Exec(context.Background(), ExecRequest{
			StepID:      "001",
			Intent:      "Verify OS-level read-only enforcement inside workspace",
			Code:        script,
			WorkDir:     symlinkWorkDir,
			PreludeCode: prelude.Code,
		}, nil)
		if err != nil {
			t.Fatalf("roSandbox.Exec error: %v", err)
		}
		if res.ExitCode != 0 {
			t.Fatalf("expected probe script exit 0, got exit=%d stderr=%q stdout=%q", res.ExitCode, res.Stderr, res.Stdout)
		}
		for _, want := range []string{
			"SPAN_OK=true",
			"EDIT_HELPER_TYPE=undefined",
			`"directWriteBlocked":true`,
			`"createBlocked":true`,
			`"childExitNonZero":true`,
		} {
			if !strings.Contains(res.Stdout, want) {
				t.Fatalf("missing %q in stdout:\n%s", want, res.Stdout)
			}
		}

		afterBytes, err := os.ReadFile(targetFile)
		if err != nil {
			t.Fatalf("read protected.txt after exec: %v", err)
		}
		if string(afterBytes) != "immutable-baseline\n" {
			t.Fatalf("protected.txt was modified: %q", string(afterBytes))
		}
		for _, forbidden := range []string{"created.txt", "child_created.txt"} {
			if _, statErr := os.Stat(filepath.Join(backingDir, forbidden)); !os.IsNotExist(statErr) {
				t.Fatalf("expected %s not to exist, statErr=%v", forbidden, statErr)
			}
		}
	})

	t.Run("trace directory nested inside workspace still runs while protecting workspace files", func(t *testing.T) {
		workDir := t.TempDir()
		guardedPath := filepath.Join(workDir, "service.go")
		if err := os.WriteFile(guardedPath, []byte("package service\n"), 0o644); err != nil {
			t.Fatalf("write service.go: %v", err)
		}
		inWorkspaceTraceRoot := filepath.Join(workDir, ".hyperion-traces")

		sb, err := NewLocalBunSandboxWithOptions(LocalBunOptions{ReadOnly: true})
		if err != nil {
			t.Fatalf("NewLocalBunSandboxWithOptions: %v", err)
		}
		cm := &fakeModel{
			provider: "openai",
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				func(req model.Request) (model.Response, []model.StreamEvent, error) {
					rawArgs, _ := json.Marshal(runCodeArgs{
						Intent: "Read service.go and verify write denial when trace-dir is inside workDir",
						Code: `
import fs from "node:fs/promises";
const body = await fs.readFile("service.go", "utf8");
let blocked = false;
try {
  await fs.writeFile("service.go", "package hacked\n");
} catch {
  blocked = true;
}
console.log("BODY=" + body.trim() + " BLOCKED=" + blocked);
`,
					})
					return model.Response{
						Message: model.Message{
							Role: model.RoleAssistant,
							Blocks: []model.Block{{
								Kind:  model.BlockToolCall,
								ID:    "call_ro_1",
								Name:  runCodeToolName,
								Input: rawArgs,
							}},
						},
						StopReason: "tool_use",
					}, nil, nil
				},
				func(req model.Request) (model.Response, []model.StreamEvent, error) {
					toolRes := lastToolResult(t, req.Messages, "call_ro_1")
					if toolRes.IsError || !strings.Contains(toolRes.Text, "BODY=package service BLOCKED=true") {
						t.Fatalf("unexpected step result: isErr=%v text=%q", toolRes.IsError, toolRes.Text)
					}
					return model.Response{
						Message: model.Message{
							Role:   model.RoleAssistant,
							Blocks: []model.Block{{Kind: model.BlockText, Text: "Verified read-only."}},
						},
						StopReason: "end_turn",
					}, nil, nil
				},
			},
		}

		sess, err := NewSession(cm, sb, Config{
			Model:    "gpt-ro-test",
			WorkDir:  workDir,
			TraceDir: inWorkspaceTraceRoot,
			ReadOnly: true,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer func() { _ = sess.Close(context.Background()) }()

		res, err := sess.RunTurn(context.Background(), "Audit service.go without changes", nil)
		if err != nil {
			t.Fatalf("RunTurn failed: %v", err)
		}
		if res.Reply != "Verified read-only." {
			t.Fatalf("unexpected reply %q", res.Reply)
		}
		afterBytes, err := os.ReadFile(guardedPath)
		if err != nil || string(afterBytes) != "package service\n" {
			t.Fatalf("service.go mutated or unreadable: %q err=%v", string(afterBytes), err)
		}
	})
}

func TestSessionReadOnlyModeOmitsAndRejectsEditFile(t *testing.T) {
	for _, tc := range []struct {
		name          string
		cfgReadOnly   bool
		sandboxFSMode string
	}{
		{
			name:          "Config.ReadOnly forces workspace-ro on rw mock sandbox",
			cfgReadOnly:   true,
			sandboxFSMode: FilesystemWorkspaceRW,
		},
		{
			name:          "sandbox Spec workspace-ro activates session read-only mode",
			cfgReadOnly:   false,
			sandboxFSMode: FilesystemWorkspaceRO,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir := t.TempDir()
			targetPath := filepath.Join(workDir, "main.go")
			if err := os.WriteFile(targetPath, []byte("package main\n"), 0o644); err != nil {
				t.Fatalf("write main.go: %v", err)
			}

			sb := &fakeSandbox{
				spec: SandboxSpec{
					Name:        "mock-bun",
					Language:    "typescript",
					RuntimeInfo: "Bun mock",
					Network:     "full",
					Filesystem:  tc.sandboxFSMode,
				},
			}
			cm := &fakeModel{
				provider: "anthropic",
				responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
					func(req model.Request) (model.Response, []model.StreamEvent, error) {
						for _, td := range req.Tools {
							if td.Name == editFileToolName {
								t.Fatalf("expected edit_file to be omitted from request tools, got %+v", req.Tools)
							}
						}
						names := availableToolNames(req.Tools)
						wantNames := []string{runCodeToolName, searchHistoryToolName, "inspect_metric"}
						if strings.Join(names, ",") != strings.Join(wantNames, ",") {
							t.Fatalf("unexpected active tools %v, want %v", names, wantNames)
						}
						firstMsg := extractText(req.Messages[0])
						if !strings.Contains(firstMsg, "sandbox_filesystem: workspace-ro") {
							t.Fatalf("expected workspace-ro in <session_env>, got:\n%s", firstMsg)
						}

						editPayload, _ := json.Marshal(editFileArgs{
							Path:  "main.go",
							Edits: []FileTextEdit{{OldText: "package main", NewText: "package mutated"}},
						})
						return model.Response{
							Message: model.Message{
								Role: model.RoleAssistant,
								Blocks: []model.Block{{
									Kind:  model.BlockToolCall,
									ID:    "call_illegal_edit",
									Name:  editFileToolName,
									Input: editPayload,
								}},
							},
							StopReason: "tool_use",
						}, nil, nil
					},
					func(req model.Request) (model.Response, []model.StreamEvent, error) {
						toolRes := lastToolResult(t, req.Messages, "call_illegal_edit")
						if !toolRes.IsError || toolRes.Text != "edit_file is disabled in read-only session mode" {
							t.Fatalf("expected read-only rejection, got isErr=%v text=%q", toolRes.IsError, toolRes.Text)
						}
						return model.Response{
							Message: model.Message{
								Role:   model.RoleAssistant,
								Blocks: []model.Block{{Kind: model.BlockText, Text: "Acknowledged read-only restriction."}},
							},
							StopReason: "end_turn",
						}, nil, nil
					},
				},
			}

			sess, err := NewSession(cm, sb, Config{
				Model:      "claude-ro",
				WorkDir:    workDir,
				TraceDir:   t.TempDir(),
				ReadOnly:   tc.cfgReadOnly,
				Extensions: []Extension{readOnlyProbeExtension{}},
			})
			if err != nil {
				t.Fatalf("NewSession failed: %v", err)
			}
			defer func() { _ = sess.Close(context.Background()) }()

			if sess.effectiveSpec().Filesystem != FilesystemWorkspaceRO {
				t.Fatalf("effectiveSpec().Filesystem = %q, want %q", sess.effectiveSpec().Filesystem, FilesystemWorkspaceRO)
			}
			snap := sess.PromptSnapshot()
			if snap.Sandbox.Filesystem != FilesystemWorkspaceRO {
				t.Fatalf("PromptSnapshot().Sandbox.Filesystem = %q, want %q", snap.Sandbox.Filesystem, FilesystemWorkspaceRO)
			}
			if !strings.Contains(snap.RuntimeDecls, "readSpan") || strings.Contains(snap.RuntimeDecls, "editFile") {
				t.Fatalf("expected RuntimeDecls to include readSpan and omit editFile, got:\n%s", snap.RuntimeDecls)
			}
			if !strings.Contains(sess.SystemPrompt(), "filesystem=workspace-ro") || strings.Contains(sess.SystemPrompt(), "declare function editFile") {
				t.Fatalf("unexpected SystemPrompt in read-only mode:\n%s", sess.SystemPrompt())
			}

			if _, err := sess.RunTurn(context.Background(), "Try editing main.go", nil); err != nil {
				t.Fatalf("RunTurn failed: %v", err)
			}
			if sess.StepCount() != 0 {
				t.Fatalf("expected rejected edit_file not to increment executed steps, got %d", sess.StepCount())
			}
			afterBytes, err := os.ReadFile(targetPath)
			if err != nil || string(afterBytes) != "package main\n" {
				t.Fatalf("main.go was modified despite read-only mode: %q err=%v", string(afterBytes), err)
			}
		})
	}
}
