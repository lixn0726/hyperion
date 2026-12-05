package hyperion

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"hyperion/model"
)

func TestSafetyModeAndConfigParsing(t *testing.T) {
	modeCases := map[string]SafetyMode{
		"readonly":     SafetyModeReadOnly,
		"read-only":    SafetyModeReadOnly,
		"ro":           SafetyModeReadOnly,
		"request":      SafetyModeRequest,
		"auto":         SafetyModeAuto,
		"turbo":        SafetyModeTurbo,
		"  AUTO  ":     SafetyModeAuto,
	}
	for raw, want := range modeCases {
		got, err := ParseSafetyMode(raw)
		if err != nil || got != want {
			t.Fatalf("ParseSafetyMode(%q) = (%q, %v), want (%q, nil)", raw, got, err, want)
		}
	}
	if _, err := ParseSafetyMode("bogus"); err == nil {
		t.Fatal("expected error for unknown safety mode")
	}

	rtCases := map[string]SandboxRuntime{
		"bun":       SandboxRuntimeBun,
		"local-bun": SandboxRuntimeBun,
		"quickjs":   SandboxRuntimeQuickJS,
		"qjs":       SandboxRuntimeQuickJS,
	}
	for raw, want := range rtCases {
		got, err := ParseSandboxRuntime(raw)
		if err != nil || got != want {
			t.Fatalf("ParseSandboxRuntime(%q) = (%q, %v), want (%q, nil)", raw, got, err, want)
		}
	}
	if _, err := ParseSandboxRuntime("python"); err == nil {
		t.Fatal("expected error for unknown sandbox runtime")
	}

	// Default OS sandbox config populates network=full and sensitive credential deny dirs.
	norm, err := NormalizeOSSandboxConfig(OSSandboxConfig{})
	if err != nil {
		t.Fatalf("NormalizeOSSandboxConfig empty: %v", err)
	}
	if norm.NetworkAccess != NetworkAccessFull {
		t.Fatalf("default NetworkAccess = %q, want %q", norm.NetworkAccess, NetworkAccessFull)
	}
	if len(norm.DenyReadDirs) == 0 {
		t.Fatal("expected default DenyReadDirs to be populated")
	}

	// Explicit empty slice disables default DenyReadDirs.
	noDeny, err := NormalizeOSSandboxConfig(OSSandboxConfig{
		NetworkAccess: NetworkAccessBridgeOnly,
		DenyReadDirs:  []string{},
	})
	if err != nil {
		t.Fatalf("NormalizeOSSandboxConfig explicit empty deny: %v", err)
	}
	if noDeny.NetworkAccess != NetworkAccessBridgeOnly || len(noDeny.DenyReadDirs) != 0 {
		t.Fatalf("unexpected normalized config: %+v", noDeny)
	}
}

func TestOSSandboxAutoModeEnforcement(t *testing.T) {
	if runtime.GOOS != "darwin" || !hasDarwinSeatbelt() {
		t.Skip("macOS sandbox-exec not available on this host")
	}

	root := t.TempDir()
	workDir := filepath.Join(root, "workspace")
	outsideDir := filepath.Join(root, "outside")
	extraDir := filepath.Join(root, "extra-writable")
	secretDir := filepath.Join(root, "fake-ssh")
	for _, dir := range []string{workDir, outsideDir, extraDir, secretDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	secretFile := filepath.Join(secretDir, "id_ed25519")
	if err := os.WriteFile(secretFile, []byte("PRIVATE-KEY-MATERIAL\n"), 0o600); err != nil {
		t.Fatalf("write secret file: %v", err)
	}

	sb, err := NewLocalBunSandboxWithOptions(LocalBunOptions{
		SafetyMode: SafetyModeAuto,
		OSSandbox: OSSandboxConfig{
			NetworkAccess:     NetworkAccessFull,
			ExtraWritableDirs: []string{extraDir},
			DenyReadDirs:      []string{secretDir},
		},
	})
	if err != nil {
		t.Skipf("bun unavailable: %v", err)
	}
	defer func() { _ = sb.Close(context.Background()) }()

	// Seatbelt allows os.TempDir(); place outsideDir under a real non-temp path check or use a sibling outside WorkDir:
	// Note: t.TempDir() is under $TMPDIR, so test outside write against $HOME (guaranteed outside $TMPDIR and WorkDir).
	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	outsidePath := filepath.Join(homeDir, ".hyperion-seatbelt-test-must-fail-"+filepath.Base(root))
	t.Cleanup(func() { _ = os.Remove(outsidePath) })

	script := `
import fs from "node:fs";
import path from "node:path";

fs.writeFileSync("inside.txt", "workspace-ok");
fs.writeFileSync(` + jsonQuote(filepath.Join(extraDir, "extra.txt")) + `, "extra-ok");

let outsideBlocked = false;
try {
  fs.writeFileSync(` + jsonQuote(outsidePath) + `, "should-fail");
} catch {
  outsideBlocked = true;
}

let secretBlocked = false;
try {
  fs.readFileSync(` + jsonQuote(secretFile) + `, "utf8");
} catch {
  secretBlocked = true;
}

console.log(JSON.stringify({
  inside: fs.readFileSync("inside.txt", "utf8"),
  extra: fs.readFileSync(` + jsonQuote(filepath.Join(extraDir, "extra.txt")) + `, "utf8"),
  outsideBlocked,
  secretBlocked,
}));
`
	res, err := sb.Exec(context.Background(), ExecRequest{
		StepID:  "001",
		Intent:  "Verify auto mode OS sandbox boundaries",
		Code:    script,
		WorkDir: workDir,
	}, nil)
	if err != nil {
		t.Fatalf("sb.Exec error: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("exit=%d stderr=%q stdout=%q", res.ExitCode, res.Stderr, res.Stdout)
	}
	for _, want := range []string{`"inside":"workspace-ok"`, `"extra":"extra-ok"`, `"outsideBlocked":true`, `"secretBlocked":true`} {
		if !strings.Contains(res.Stdout, want) {
			t.Fatalf("missing %s in stdout: %s", want, res.Stdout)
		}
	}
	if _, statErr := os.Stat(outsidePath); !os.IsNotExist(statErr) {
		t.Fatalf("outsidePath should not exist: statErr=%v", statErr)
	}
}

func TestOSSandboxBridgeOnlyNetwork(t *testing.T) {
	if runtime.GOOS != "darwin" || !hasDarwinSeatbelt() {
		t.Skip("macOS sandbox-exec not available on this host")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("LOOPBACK_BRIDGE_OK"))
	}))
	defer srv.Close()

	sb, err := NewLocalBunSandboxWithOptions(LocalBunOptions{
		SafetyMode: SafetyModeAuto,
		OSSandbox: OSSandboxConfig{
			NetworkAccess: NetworkAccessBridgeOnly,
			DenyReadDirs:  []string{},
		},
	})
	if err != nil {
		t.Skipf("bun unavailable: %v", err)
	}
	defer func() { _ = sb.Close(context.Background()) }()

	if sb.Spec().Network != string(NetworkAccessBridgeOnly) {
		t.Fatalf("Spec.Network = %q, want %q", sb.Spec().Network, NetworkAccessBridgeOnly)
	}

	script := `
const bridgeText = await (await fetch(` + jsonQuote(srv.URL) + `)).text();
let extBlocked = false;
try {
  await fetch("http://1.1.1.1/", { signal: AbortSignal.timeout(1500) });
} catch {
  extBlocked = true;
}
console.log(JSON.stringify({ bridgeText, extBlocked }));
`
	res, err := sb.Exec(context.Background(), ExecRequest{
		StepID:     "001",
		Intent:     "Verify bridge-only network enforcement",
		Code:       script,
		WorkDir:    t.TempDir(),
		BridgeAddr: srv.URL + "/rpc",
	}, nil)
	if err != nil {
		t.Fatalf("sb.Exec error: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("exit=%d stderr=%q stdout=%q", res.ExitCode, res.Stderr, res.Stdout)
	}
	if !strings.Contains(res.Stdout, `"bridgeText":"LOOPBACK_BRIDGE_OK"`) || !strings.Contains(res.Stdout, `"extBlocked":true`) {
		t.Fatalf("unexpected stdout: %s", res.Stdout)
	}
}

func TestLinuxBwrapArgBuilderAndUnsupportedOSFailClosed(t *testing.T) {
	root := t.TempDir()
	workDir := filepath.Join(root, "work")
	secretDir := filepath.Join(root, "secret")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("mkdir workDir: %v", err)
	}
	if err := os.MkdirAll(secretDir, 0o755); err != nil {
		t.Fatalf("mkdir secretDir: %v", err)
	}

	args, err := buildLinuxBwrapArgs(osSandboxRequest{
		Mode:    SafetyModeAuto,
		WorkDir: workDir,
		Config: OSSandboxConfig{
			NetworkAccess: NetworkAccessFull,
			DenyReadDirs:  []string{secretDir},
		},
	}, "/usr/bin/bun", []string{"run", "step.ts"})
	if err != nil {
		t.Fatalf("buildLinuxBwrapArgs auto: %v", err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{"--ro-bind / /", "--bind ", "--tmpfs /tmp", "--die-with-parent", "-- /usr/bin/bun run step.ts"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("bwrap args missing %q: %s", want, joined)
		}
	}

	// ReadOnly must NOT bind WorkDir writable.
	roArgs, err := buildLinuxBwrapArgs(osSandboxRequest{
		Mode:    SafetyModeReadOnly,
		WorkDir: workDir,
		Config: OSSandboxConfig{
			NetworkAccess: NetworkAccessBridgeOnly,
			DenyReadDirs:  []string{},
		},
	}, "/usr/bin/bun", []string{"run", "step.ts"})
	if err != nil {
		t.Fatalf("buildLinuxBwrapArgs readonly: %v", err)
	}
	roJoined := strings.Join(roArgs, " ")
	if strings.Contains(roJoined, "--bind ") {
		t.Fatalf("readonly bwrap args must not contain --bind: %s", roJoined)
	}
	if !strings.Contains(roJoined, "--unshare-net") {
		t.Fatalf("expected --unshare-net when bridge-only has no bridge addr: %s", roJoined)
	}

	// Unsupported OS must fail closed for auto mode (never silently downgrade).
	if _, err := buildOSSandboxedCommandForOS("windows", osSandboxRequest{
		Mode:    SafetyModeAuto,
		WorkDir: workDir,
	}, "bun", []string{"run", "step.ts"}); err == nil {
		t.Fatal("expected fail-closed error on unsupported OS for auto mode")
	}
}

func TestSessionRequestModeApprovalAndModeTransitionPersistence(t *testing.T) {
	workDir := t.TempDir()
	traceDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "note.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatalf("write note.txt: %v", err)
	}

	var seenCaps []string
	allowRunCode := false
	approver := func(_ context.Context, req ApprovalRequest) (bool, string) {
		seenCaps = append(seenCaps, req.Capability)
		if req.Capability == "sandbox.run_code" && !allowRunCode {
			return false, "user rejected script"
		}
		return true, ""
	}

	sb := &fakeSandbox{
		spec: SandboxSpec{Name: "local-bun", Language: "typescript", Network: "full", Filesystem: FilesystemWorkspaceRW},
		results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
			func(_ ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{Stdout: "RAN_OK\n", ExitCode: 0}, nil, nil
			},
		},
	}

	cm := &fakeModel{
		provider: "openai",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(_ model.Request) (model.Response, []model.StreamEvent, error) {
				raw, _ := json.Marshal(runCodeArgs{Intent: "Try running script", Code: "console.log('hi')"})
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockToolCall, ID: "call_req_1", Name: runCodeToolName, Input: raw}},
					},
					StopReason: "tool_use",
				}, nil, nil
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				res := lastToolResult(t, req.Messages, "call_req_1")
				if !res.IsError || !strings.Contains(res.Text, "user rejected script") {
					t.Fatalf("expected denied run_code error, got isErr=%v text=%q", res.IsError, res.Text)
				}
				return model.Response{
					Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "Understood, denied."}}},
					StopReason: "end_turn",
				}, nil, nil
			},
		},
	}

	sess, err := NewSession(cm, sb, Config{
		Model:          "gpt-test",
		WorkDir:        workDir,
		TraceDir:       traceDir,
		SafetyMode:     SafetyModeRequest,
		SandboxRuntime: SandboxRuntimeBun,
		Approver:       approver,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if _, err := sess.RunTurn(context.Background(), "Run script", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(seenCaps) != 1 || seenCaps[0] != "sandbox.run_code" {
		t.Fatalf("seenCaps = %v, want [sandbox.run_code]", seenCaps)
	}

	// Switching request -> auto -> turbo on same Bun spec preserves SystemPrompt byte-for-byte (KV cache safe).
	promptBefore := sess.SystemPrompt()
	if _, err := sess.ApplySandboxTransition(SafetyModeAuto, SandboxRuntimeBun, nil, nil, ""); err != nil {
		t.Fatalf("ApplySandboxTransition auto: %v", err)
	}
	if sess.SystemPrompt() != promptBefore {
		t.Fatal("expected request -> auto transition on same Bun spec to preserve SystemPrompt bytes")
	}
	if _, err := sess.ApplySandboxTransition(SafetyModeTurbo, SandboxRuntimeBun, nil, nil, ""); err != nil {
		t.Fatalf("ApplySandboxTransition turbo: %v", err)
	}
	if sess.SystemPrompt() != promptBefore {
		t.Fatal("expected auto -> turbo transition on same Bun spec to preserve SystemPrompt bytes")
	}

	// Switching to isolated no-FS/no-shell runtime removes edit_file and local helpers.
	isolatedSB := &fakeSandbox{
		spec: SandboxSpec{
			Name:       "quickjs",
			Language:   "javascript",
			Network:    "bridge-only",
			Filesystem: FilesystemNone,
			NoShell:    true,
		},
	}
	if _, err := sess.ApplySandboxTransition(SafetyModeAuto, SandboxRuntimeQuickJS, isolatedSB, nil, ""); err != nil {
		t.Fatalf("ApplySandboxTransition quickjs: %v", err)
	}
	snap := sess.PromptSnapshot()
	for _, td := range snap.Tools {
		if td.Name == editFileToolName {
			t.Fatal("edit_file must be omitted when sandbox Filesystem == none")
		}
	}
	if strings.Contains(snap.RuntimeDecls, "readSpan") || strings.Contains(snap.RuntimeDecls, "runCmd") || strings.Contains(snap.RuntimeDecls, "editFile") {
		t.Fatalf("expected no local FS/shell runtime decls in isolated sandbox, got: %q", snap.RuntimeDecls)
	}

	sessionID := sess.SessionID()
	if err := sess.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Verify trace remembers the final SafetyMode and SandboxRuntime across LoadTrace & ResumeSession.
	loaded, err := LoadTrace(traceDir, sessionID)
	if err != nil {
		t.Fatalf("LoadTrace: %v", err)
	}
	if loaded.Meta.SafetyMode != SafetyModeAuto || loaded.Meta.SandboxRuntime != SandboxRuntimeQuickJS {
		t.Fatalf("loaded meta = (mode=%q, runtime=%q), want (auto, quickjs)", loaded.Meta.SafetyMode, loaded.Meta.SandboxRuntime)
	}
	resumed, err := ResumeSession(cm, isolatedSB, Config{
		Model:    "gpt-test",
		WorkDir:  workDir,
		TraceDir: traceDir,
	}, sessionID)
	if err != nil {
		t.Fatalf("ResumeSession: %v", err)
	}
	defer func() { _ = resumed.Close(context.Background()) }()
	if resumed.SafetyMode() != SafetyModeAuto || resumed.SandboxRuntime() != SandboxRuntimeQuickJS {
		t.Fatalf("resumed = (mode=%q, runtime=%q), want (auto, quickjs)", resumed.SafetyMode(), resumed.SandboxRuntime())
	}
}

func TestHostBridgeInvokeDirectAndDynamicUpdates(t *testing.T) {
	readCap := Capability{
		Namespace: "mcp.db",
		Name:      "query",
		Risk:      RiskReadOnly,
		Invoke: func(_ context.Context, args json.RawMessage) (any, error) {
			return map[string]any{"rows": 2, "args": string(args)}, nil
		},
	}
	writeCap := Capability{
		Namespace: "mcp.jira",
		Name:      "update",
		Risk:      RiskMutating,
		Invoke: func(_ context.Context, _ json.RawMessage) (any, error) {
			return map[string]any{"updated": true}, nil
		},
	}

	bridge, err := NewHostBridge([]Capability{readCap, writeCap}, func(_ context.Context, _ ApprovalRequest) (bool, string) {
		return false, "blocked initially"
	})
	if err != nil {
		t.Fatalf("NewHostBridge: %v", err)
	}
	defer func() { _ = bridge.Close(context.Background()) }()

	var records []HostCallRecord
	bridge.SetOnCall(func(rec HostCallRecord) { records = append(records, rec) })

	tok, revoke := bridge.IssueStepToken(1, 1)
	defer revoke()

	// Read-only direct call succeeds automatically.
	res, err := bridge.InvokeDirect(context.Background(), tok, "mcp.db.query", json.RawMessage(`{"sql":"SELECT 1"}`))
	if err != nil {
		t.Fatalf("InvokeDirect read-only failed: %v", err)
	}
	if m, ok := res.(map[string]any); !ok || m["rows"] != 2 {
		t.Fatalf("unexpected direct result: %#v", res)
	}

	// Mutating direct call denied under initial approver.
	if _, err := bridge.InvokeDirect(context.Background(), tok, "mcp.jira.update", json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), "blocked initially") {
		t.Fatalf("expected denial, got: %v", err)
	}

	// Swapping approver allows mutating direct call.
	bridge.SetApprover(func(_ context.Context, _ ApprovalRequest) (bool, string) { return true, "" })
	if _, err := bridge.InvokeDirect(context.Background(), tok, "mcp.jira.update", json.RawMessage(`{}`)); err != nil {
		t.Fatalf("expected approved call after SetApprover, got: %v", err)
	}

	// ReplaceCapabilities drops mutating capability (readonly transition).
	if err := bridge.ReplaceCapabilities([]Capability{readCap}); err != nil {
		t.Fatalf("ReplaceCapabilities: %v", err)
	}
	if _, err := bridge.InvokeDirect(context.Background(), tok, "mcp.jira.update", json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), "unknown capability") {
		t.Fatalf("expected unknown capability after ReplaceCapabilities, got: %v", err)
	}
	if len(records) < 3 {
		t.Fatalf("expected audited HostCallRecords, got %d", len(records))
	}
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
