package sdk

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hyperion"
	"hyperion/model"
)

type stubModeModel struct{}

func (stubModeModel) Provider() string { return "openai" }
func (stubModeModel) Stream(_ context.Context, _ model.Request, _ func(model.StreamEvent)) (model.Response, error) {
	return model.Response{
		Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "ok"}}},
		StopReason: "end_turn",
	}, nil
}

type stubModeSandbox struct {
	spec hyperion.SandboxSpec
}

func (s *stubModeSandbox) Spec() hyperion.SandboxSpec { return s.spec }
func (s *stubModeSandbox) Exec(_ context.Context, _ hyperion.ExecRequest, _ func(hyperion.StreamChunk)) (hyperion.ExecResult, error) {
	return hyperion.ExecResult{Stdout: "ok\n", ExitCode: 0}, nil
}
func (s *stubModeSandbox) Close(context.Context) error { return nil }

func TestSDKDefaultAutoModeSettingsLayeringAndSessionMemory(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	traceRoot := t.TempDir()

	// 1. Default without settings is safety_mode=auto, sandbox_runtime=bun.
	res, err := CreateSession(context.Background(),
		WithHomeDir(homeDir),
		WithWorkDir(workDir),
		WithTraceDir(traceRoot),
		WithModelClient(stubModeModel{}),
		WithModel("gpt-test"),
		WithSandbox(&stubModeSandbox{spec: hyperion.SandboxSpec{Name: "local-bun", Language: "typescript", Network: "full", Filesystem: hyperion.FilesystemWorkspaceRW}}),
		WithDisableMCP(true),
	)
	if err != nil {
		t.Fatalf("CreateSession default: %v", err)
	}
	st := res.Session.State()
	if st.SafetyMode != hyperion.SafetyModeAuto || st.SandboxRuntime != hyperion.SandboxRuntimeBun {
		t.Fatalf("default state = (mode=%q, rt=%q), want (auto, bun)", st.SafetyMode, st.SandboxRuntime)
	}

	// Trigger a turn so trace flushes, then switch session mode to turbo and close.
	if _, err := res.Session.Prompt(context.Background(), "hello", nil); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if err := res.Session.SetSafetyMode(context.Background(), hyperion.SafetyModeTurbo); err != nil {
		t.Fatalf("SetSafetyMode(turbo): %v", err)
	}
	if got := res.Session.State().SafetyMode; got != hyperion.SafetyModeTurbo {
		t.Fatalf("after SetSafetyMode(turbo): got %q", got)
	}
	sessionID := res.Session.State().SessionID
	if err := res.Session.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 2. Write global settings with safety_mode=request and os_sandbox override.
	globalSettingsDir := filepath.Join(homeDir, ".hyperion")
	if err := os.MkdirAll(globalSettingsDir, 0o755); err != nil {
		t.Fatalf("mkdir global settings: %v", err)
	}
	globalJSON := `{
  "safety_mode": "request",
  "sandbox_runtime": "bun",
  "os_sandbox": {
    "network_access": "bridge-only",
    "extra_writable_dirs": ["/tmp/custom-cache"],
    "deny_read_dirs": ["~/.ssh"]
  }
}`
	if err := os.WriteFile(filepath.Join(globalSettingsDir, "settings.json"), []byte(globalJSON), 0o600); err != nil {
		t.Fatalf("write global settings: %v", err)
	}

	// Resuming the saved session MUST remember its own mode (turbo), NOT overwrite with settings default (request)!
	resumed, err := CreateSession(context.Background(),
		WithHomeDir(homeDir),
		WithWorkDir(workDir),
		WithTraceDir(traceRoot),
		WithResume(sessionID, false),
		WithModelClient(stubModeModel{}),
		WithModel("gpt-test"),
		WithSandbox(&stubModeSandbox{spec: hyperion.SandboxSpec{Name: "local-bun", Language: "typescript", Network: "full", Filesystem: hyperion.FilesystemWorkspaceRW}}),
		WithDisableMCP(true),
	)
	if err != nil {
		t.Fatalf("CreateSession resume: %v", err)
	}
	if got := resumed.Session.State().SafetyMode; got != hyperion.SafetyModeTurbo {
		t.Fatalf("resumed session SafetyMode = %q, want remembered %q", got, hyperion.SafetyModeTurbo)
	}
	_ = resumed.Session.Close(context.Background())

	// A brand new session picks up safety_mode=request & os_sandbox from settings.json.
	fresh, err := CreateSession(context.Background(),
		WithHomeDir(homeDir),
		WithWorkDir(workDir),
		WithInMemory(),
		WithModelClient(stubModeModel{}),
		WithModel("gpt-test"),
		WithSandbox(&stubModeSandbox{spec: hyperion.SandboxSpec{Name: "local-bun", Language: "typescript", Network: "full", Filesystem: hyperion.FilesystemWorkspaceRW}}),
		WithDisableMCP(true),
	)
	if err != nil {
		t.Fatalf("CreateSession fresh with settings: %v", err)
	}
	defer func() { _ = fresh.Session.Close(context.Background()) }()
	if got := fresh.Session.State().SafetyMode; got != hyperion.SafetyModeRequest {
		t.Fatalf("fresh session SafetyMode = %q, want settings %q", got, hyperion.SafetyModeRequest)
	}
	if fresh.Services.Settings.OSSandbox == nil || fresh.Services.Settings.OSSandbox.NetworkAccess != hyperion.NetworkAccessBridgeOnly {
		t.Fatalf("unexpected loaded OSSandbox settings: %+v", fresh.Services.Settings.OSSandbox)
	}
}

func TestSDKSafetyModeApprovalMatrixAcrossTransitions(t *testing.T) {
	workDir := t.TempDir()
	var asked []string
	approver := func(_ context.Context, req hyperion.ApprovalRequest) (bool, string) {
		asked = append(asked, req.Capability)
		return false, "user prompt denied"
	}

	mutatingCap := hyperion.Capability{
		Namespace: "mcp.jira",
		Name:      "comment",
		Risk:      hyperion.RiskMutating,
		Invoke:    func(context.Context, json.RawMessage) (any, error) { return map[string]any{"ok": true}, nil },
	}
	readCap := hyperion.Capability{
		Namespace: "mcp.db",
		Name:      "query",
		Risk:      hyperion.RiskReadOnly,
		Invoke:    func(context.Context, json.RawMessage) (any, error) { return map[string]any{"ok": true}, nil },
	}

	res, err := CreateSession(context.Background(),
		WithHomeDir(t.TempDir()),
		WithWorkDir(workDir),
		WithInMemory(),
		WithModelClient(stubModeModel{}),
		WithModel("gpt-test"),
		WithSafetyMode(hyperion.SafetyModeAuto),
		WithCapabilities(readCap, mutatingCap),
		WithApprover(approver),
		WithSandboxFactory(func(readOnly bool) (hyperion.Sandbox, error) {
			fs := hyperion.FilesystemWorkspaceRW
			if readOnly {
				fs = hyperion.FilesystemWorkspaceRO
			}
			return &stubModeSandbox{spec: hyperion.SandboxSpec{Name: "local-bun", Language: "typescript", Network: "full", Filesystem: fs}}, nil
		}),
		WithDisableMCP(true),
	)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	defer func() { _ = res.Session.Close(context.Background()) }()

	// In auto mode: workspace.edit_file auto-approves, while mutating MCP asks approver.
	if _, err := res.Session.bridge.Bridge.RunAuthorizedTool(context.Background(), 1, 1, "workspace.edit_file", hyperion.RiskMutating, json.RawMessage(`{}`), func(context.Context) (any, error) {
		return "edited", nil
	}); err != nil {
		t.Fatalf("expected auto mode to auto-approve workspace.edit_file, got: %v", err)
	}
	if len(asked) != 0 {
		t.Fatalf("expected auto mode not to prompt for workspace.edit_file, asked=%v", asked)
	}

	tok, revoke := res.Session.bridge.Bridge.IssueStepToken(1, 2)
	defer revoke()
	if _, err := res.Session.bridge.Bridge.InvokeDirect(context.Background(), tok, "mcp.jira.comment", json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), "user prompt denied") {
		t.Fatalf("expected auto mode to prompt approver for mutating MCP, got: %v", err)
	}
	if len(asked) != 1 || asked[0] != "mcp.jira.comment" {
		t.Fatalf("expected approver asked for mcp.jira.comment, got: %v", asked)
	}

	// Switch to request mode: workspace.edit_file now asks approver!
	if err := res.Session.SetSafetyMode(context.Background(), hyperion.SafetyModeRequest); err != nil {
		t.Fatalf("SetSafetyMode(request): %v", err)
	}
	if _, err := res.Session.bridge.Bridge.RunAuthorizedTool(context.Background(), 1, 3, "workspace.edit_file", hyperion.RiskMutating, json.RawMessage(`{}`), func(context.Context) (any, error) {
		return "edited", nil
	}); err == nil || !strings.Contains(err.Error(), "user prompt denied") {
		t.Fatalf("expected request mode to prompt approver for workspace.edit_file, got: %v", err)
	}

	// Switch to turbo mode: mutating MCP auto-approves without prompting!
	askedBefore := len(asked)
	if err := res.Session.SetSafetyMode(context.Background(), hyperion.SafetyModeTurbo); err != nil {
		t.Fatalf("SetSafetyMode(turbo): %v", err)
	}
	if _, err := res.Session.bridge.Bridge.InvokeDirect(context.Background(), tok, "mcp.jira.comment", json.RawMessage(`{}`)); err != nil {
		t.Fatalf("expected turbo mode to auto-approve mutating MCP, got: %v", err)
	}
	if len(asked) != askedBefore {
		t.Fatalf("turbo mode should not invoke approver, asked=%v", asked)
	}

	// Switch to readonly mode: mutating MCP is removed from HostBridge, read-only remains!
	if err := res.Session.SetSafetyMode(context.Background(), hyperion.SafetyModeReadOnly); err != nil {
		t.Fatalf("SetSafetyMode(readonly): %v", err)
	}
	if !res.Session.State().ReadOnly {
		t.Fatal("expected ReadOnly=true after switching to readonly")
	}
	if _, err := res.Session.bridge.Bridge.InvokeDirect(context.Background(), tok, "mcp.jira.comment", json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), "unknown capability") {
		t.Fatalf("expected mutating cap removed in readonly, got: %v", err)
	}
	if _, err := res.Session.bridge.Bridge.InvokeDirect(context.Background(), tok, "mcp.db.query", json.RawMessage(`{}`)); err != nil {
		t.Fatalf("expected read-only cap preserved in readonly, got: %v", err)
	}
}
