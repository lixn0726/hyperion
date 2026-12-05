package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hydrion"
	"hydrion/model"
	"hydrion/rpc"
	"hydrion/sdk"
)

func TestModeFlagValidationAndEffectiveMode(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantMode string
		wantErr  bool
	}{
		{name: "auto default without -p selects repl", args: nil, wantMode: modeREPL},
		{name: "auto default with -p selects print", args: []string{"-p", "hello"}, wantMode: modePrint},
		{name: "explicit -mode repl", args: []string{"-mode", "repl"}, wantMode: modeREPL},
		{name: "explicit -mode print", args: []string{"-mode", "print", "-p", "hi"}, wantMode: modePrint},
		{name: "explicit -mode json normalized", args: []string{"-mode", " JSON ", "-p", "hi"}, wantMode: modeJSON},
		{name: "explicit -mode rpc", args: []string{"-mode", "rpc"}, wantMode: modeRPC},
		{name: "unknown -mode rejected", args: []string{"-mode", "websocket"}, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts, err := parseOptions(tc.args)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for args %v, got nil", tc.args)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseOptions(%v) failed: %v", tc.args, err)
			}
			if got := opts.effectiveMode(); got != tc.wantMode {
				t.Fatalf("effectiveMode() = %q, want %q", got, tc.wantMode)
			}
		})
	}
}

func TestResolveSingleShotPrompt(t *testing.T) {
	// Explicit -p wins over stdin.
	p, err := resolveSingleShotPrompt("explicit prompt", nil, modeJSON)
	if err != nil || p != "explicit prompt" {
		t.Fatalf("expected explicit prompt, got %q err=%v", p, err)
	}

	// Non-TTY piped file supplies prompt when -p is omitted.
	inPath := filepath.Join(t.TempDir(), "stdin.txt")
	writeTestFile(t, inPath, "  piped prompt content \n")
	f, err := os.Open(inPath)
	if err != nil {
		t.Fatalf("open stdin file: %v", err)
	}
	defer f.Close()

	p, err = resolveSingleShotPrompt("", f, modeJSON)
	if err != nil || p != "piped prompt content" {
		t.Fatalf("expected piped prompt content, got %q err=%v", p, err)
	}

	// Empty piped stdin fails clearly.
	emptyPath := filepath.Join(t.TempDir(), "empty.txt")
	writeTestFile(t, emptyPath, "   \n")
	ef, err := os.Open(emptyPath)
	if err != nil {
		t.Fatalf("open empty file: %v", err)
	}
	defer ef.Close()

	if _, err := resolveSingleShotPrompt("", ef, modePrint); err == nil || !strings.Contains(err.Error(), "-mode print") {
		t.Fatalf("expected -mode print empty prompt error, got %v", err)
	}
}

func TestBuildSessionHeaderAndWriteJSONModeWiring(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceDir := t.TempDir()
	client := &recordingModelClient{replyText: "json reply ok"}

	opts, err := parseOptions([]string{"-mode", "json", "-p", "hello json", "-cwd", workDir, "-trace-dir", traceDir, "-reasoning-effort", "high"})
	if err != nil {
		t.Fatalf("parseOptions: %v", err)
	}

	rt, err := sdk.NewRuntime(ctx, append(
		opts.sdkOptions(sdk.DenyAll("no mutating"), false),
		sdk.WithModelClient(client),
		sdk.WithModel("gpt-json-test"),
		sdk.WithSandbox(stubSandbox{}),
	)...)
	if err != nil {
		t.Fatalf("sdk.NewRuntime: %v", err)
	}
	defer func() { _ = rt.Close(ctx) }()

	sess := rt.Session()
	header := buildSessionHeader(sess.State())
	if header.Type != rpc.EventTypeSessionHeader ||
		header.ProtocolVersion != rpc.ProtocolVersion ||
		header.TraceVersion != hydrion.TraceFormatVersion ||
		header.Model != "gpt-json-test" ||
		header.ReasoningEffort != "high" {
		t.Fatalf("unexpected SessionHeader: %+v", header)
	}

	var buf bytes.Buffer
	res, err := rpc.WriteJSONMode(ctx, sess.Core(), rpc.JSONModeOptions{
		Out:     &buf,
		Header:  header,
		Prompts: []string{opts.prompt},
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("WriteJSONMode failed: res=%+v err=%v", res, err)
	}

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) < 3 {
		t.Fatalf("expected session_header + turn events, got:\n%s", buf.String())
	}
	var first map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("unmarshal line 1: %v", err)
	}
	if first["type"] != "session_header" || first["model"] != "gpt-json-test" {
		t.Fatalf("unexpected line 1 header: %+v", first)
	}
}

func TestRPCModeServerWiringWithSDKBackend(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceDir := t.TempDir()
	client := &recordingModelClient{replyText: "rpc hello"}

	opts, err := parseOptions([]string{"-mode", "rpc", "-cwd", workDir, "-trace-dir", traceDir, "-auto-approve"})
	if err != nil {
		t.Fatalf("parseOptions -mode rpc: %v", err)
	}

	approvalBridge := rpc.NewApprovalBridge(rpc.ApprovalBridgeOptions{})
	dialogBridge := rpc.NewDialogBridge(0)
	rt, err := sdk.NewRuntime(ctx, append(
		opts.sdkOptions(sdk.ApproveAll(), false),
		sdk.WithModelClient(client),
		sdk.WithModel("gpt-rpc-test"),
		sdk.WithSandbox(stubSandbox{}),
	)...)
	if err != nil {
		t.Fatalf("sdk.NewRuntime: %v", err)
	}

	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()

	srv := rpc.NewServer(rpc.NewSDKBackend(rt), rpc.ServerOptions{
		In:             c2sR,
		Out:            s2cW,
		ApprovalBridge: approvalBridge,
		DialogBridge:   dialogBridge,
	})
	srvErrCh := make(chan error, 1)
	go func() {
		defer s2cW.Close()
		srvErrCh <- srv.Serve(ctx)
	}()

	rpcClient := rpc.NewClient(s2cR, c2sW)
	st, err := rpcClient.GetState(ctx)
	if err != nil {
		t.Fatalf("rpc GetState failed: %v", err)
	}
	if st.Model != "gpt-rpc-test" || !hydrion.SameWorkDir(st.WorkDir, workDir) {
		t.Fatalf("unexpected RPC state: %+v", st)
	}

	endEv, err := rpcClient.PromptAndWait(ctx, "ping", nil)
	if err != nil || endEv.Outcome != "completed" || endEv.Reply != "rpc hello" {
		t.Fatalf("rpc PromptAndWait failed: endEv=%+v err=%v", endEv, err)
	}

	if err := rpcClient.Shutdown(ctx); err != nil {
		t.Fatalf("rpc Shutdown failed: %v", err)
	}
	_ = c2sW.Close()
	if err := <-srvErrCh; err != nil {
		t.Fatalf("rpc Server.Serve returned error: %v", err)
	}
}

func TestRPCModeReadOnlyPreservesApprovalForWritableNewSession(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceDir := t.TempDir()

	opts, err := parseOptions([]string{"-mode", "rpc", "-read-only", "-cwd", workDir, "-trace-dir", traceDir})
	if err != nil {
		t.Fatalf("parseOptions -mode rpc -read-only: %v", err)
	}

	var sawCap string
	approver := func(_ context.Context, req hydrion.ApprovalRequest) (bool, string) {
		sawCap = req.Capability
		return false, "rpc edit approval enforced"
	}

	// Matches runRPCMode: pass requireEditApproval = !opts.autoApprove even when -read-only is set.
	rt, err := sdk.NewRuntime(ctx, append(
		opts.sdkOptions(approver, !opts.autoApprove),
		sdk.WithModelClient(&recordingModelClient{replyText: "ok"}),
		sdk.WithModel("gpt-rpc-ro"),
		sdk.WithSandboxFactory(func(bool) (hydrion.Sandbox, error) { return stubSandbox{}, nil }),
	)...)
	if err != nil {
		t.Fatalf("sdk.NewRuntime: %v", err)
	}
	defer func() { _ = rt.Close(ctx) }()

	if !rt.Session().State().ReadOnly {
		t.Fatal("expected initial RPC session to be read-only")
	}

	// Simulate RPC new_session{read_only: false} via sdk.NewSession(WithReadOnly(false)).
	writable, err := rt.NewSession(ctx, sdk.WithReadOnly(false))
	if err != nil {
		t.Fatalf("NewSession(WithReadOnly(false)): %v", err)
	}
	if writable.State().ReadOnly {
		t.Fatal("expected new session to be writable")
	}

	// Create target file and invoke edit_file via a scripted tool call to prove Approver triggers.
	writeTestFile(t, filepath.Join(workDir, "note.txt"), "before\n")
	editArgs := json.RawMessage(`{"path":"note.txt","edits":[{"old_text":"before","new_text":"after"}]}`)
	if err := writable.SetModelClient(&singleEditCallClient{args: editArgs}, "gpt-rpc-rw", ""); err != nil {
		t.Fatalf("SetModelClient: %v", err)
	}
	if _, err := writable.Prompt(ctx, "edit note.txt", nil); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if sawCap != "workspace.edit_file" {
		t.Fatalf("expected edit_file approval check on new writable RPC session, sawCap=%q", sawCap)
	}
	gotBody, err := os.ReadFile(filepath.Join(workDir, "note.txt"))
	if err != nil || string(gotBody) != "before\n" {
		t.Fatalf("expected denied edit_file to leave file unchanged, got %q err=%v", string(gotBody), err)
	}
}

type singleEditCallClient struct {
	called bool
	args   json.RawMessage
}

func (c *singleEditCallClient) Provider() string { return "openai" }

func (c *singleEditCallClient) Stream(_ context.Context, _ model.Request, _ func(model.StreamEvent)) (model.Response, error) {
	if !c.called {
		c.called = true
		return model.Response{
			Message: model.Message{
				Role: model.RoleAssistant,
				Blocks: []model.Block{{
					Kind:  model.BlockToolCall,
					ID:    "tc-edit",
					Name:  "edit_file",
					Input: c.args,
				}},
			},
			StopReason: "tool_use",
		}, nil
	}
	return model.Response{
		Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "done"}}},
		StopReason: "end_turn",
	}, nil
}

func TestPrintCurrentPromptIncludesExtensionSessionEnvAndDiagnosticsScrub(t *testing.T) {
	sess, err := hydrion.NewSession(stubModelClient{}, stubSandbox{}, hydrion.Config{
		Model:   "gpt-test",
		WorkDir: t.TempDir(),
		Extensions: []hydrion.Extension{
			sdk.NewHooksExtension("env-ext", sdk.Hooks{
				SessionEnvSection: func(string) string { return "EXTENSION_ENV_MARKER=visible" },
			}),
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	var buf bytes.Buffer
	printCurrentPrompt(&buf, sess)
	if !strings.Contains(buf.String(), "EXTENSION_ENV_MARKER=visible") {
		t.Fatalf("printCurrentPrompt did not include extension SessionEnvSection:\n%s", buf.String())
	}

	var diagBuf bytes.Buffer
	printDiagnostics(&diagBuf, []sdk.Diagnostic{
		{Severity: sdk.SeverityWarning, Source: "pi-models", Message: "bad key sk-ant-secret-987654321"},
	})
	if !strings.Contains(diagBuf.String(), "[REDACTED]") || strings.Contains(diagBuf.String(), "sk-ant-secret-987654321") {
		t.Fatalf("printDiagnostics leaked secret: %q", diagBuf.String())
	}
}
