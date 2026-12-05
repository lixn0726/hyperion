package hyperion

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"hyperion/model"
)

func TestHostBridgePermissionsAndTokenLifecycle(t *testing.T) {
	ctx := context.Background()

	var (
		mu       sync.Mutex
		approved []ApprovalRequest
		records  []HostCallRecord
	)

	caps := []Capability{
		{
			Namespace: "demo",
			Name:      "ping",
			Risk:      RiskReadOnly,
			Invoke: func(_ context.Context, raw json.RawMessage) (any, error) {
				return map[string]any{"pong": true, "echo": json.RawMessage(raw)}, nil
			},
		},
		{
			Namespace: "demo",
			Name:      "write",
			Risk:      RiskMutating,
			Invoke: func(_ context.Context, raw json.RawMessage) (any, error) {
				return map[string]any{"written": true, "args": json.RawMessage(raw)}, nil
			},
		},
	}

	approver := func(_ context.Context, req ApprovalRequest) (bool, string) {
		mu.Lock()
		approved = append(approved, req)
		mu.Unlock()

		var body struct {
			Allow bool `json:"allow"`
		}
		_ = json.Unmarshal(req.Args, &body)
		if !body.Allow {
			return false, "blocked"
		}
		return true, ""
	}

	bridge, err := NewHostBridge(caps, approver)
	if err != nil {
		t.Fatalf("NewHostBridge: %v", err)
	}
	defer bridge.Close(ctx)

	bridge.SetOnCall(func(rec HostCallRecord) {
		mu.Lock()
		records = append(records, rec)
		mu.Unlock()
	})

	tok, revoke := bridge.IssueStepToken(1, 2)

	t.Run("read_only_auto_allowed_without_approver", func(t *testing.T) {
		status, body := postBridgeRPC(t, bridge.Addr(), "Bearer "+tok, "demo.ping", map[string]any{"n": 1})
		if status != http.StatusOK {
			t.Fatalf("expected 200, got %d (%v)", status, body)
		}
		if ok, _ := body["ok"].(bool); !ok {
			t.Fatalf("expected ok=true, got %v", body)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(approved) != 0 {
			t.Fatalf("approver should not be called for RiskReadOnly, got %d calls", len(approved))
		}
		last := records[len(records)-1]
		if last.Approval != "auto" || !last.OK || last.Turn != 1 || last.Step != 2 || last.Seq != 1 {
			t.Fatalf("unexpected HostCallRecord for read_only: %+v", last)
		}
	})

	t.Run("mutating_denied_and_approved", func(t *testing.T) {
		status, body := postBridgeRPC(t, bridge.Addr(), "Bearer "+tok, "demo.write", map[string]any{"allow": false})
		if status != http.StatusForbidden {
			t.Fatalf("expected 403, got %d (%v)", status, body)
		}
		if denied, _ := body["denied"].(bool); !denied {
			t.Fatalf("expected denied=true, got %v", body)
		}
		if errMsg, _ := body["error"].(string); errMsg != "blocked" {
			t.Fatalf("expected error=%q, got %q", "blocked", errMsg)
		}

		status, body = postBridgeRPC(t, bridge.Addr(), "Bearer "+tok, "demo.write", map[string]any{"allow": true})
		if status != http.StatusOK {
			t.Fatalf("expected 200, got %d (%v)", status, body)
		}
		if ok, _ := body["ok"].(bool); !ok {
			t.Fatalf("expected ok=true, got %v", body)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(approved) != 2 {
			t.Fatalf("expected 2 approver calls, got %d", len(approved))
		}
		deniedRec := records[len(records)-2]
		if deniedRec.Approval != "denied" || deniedRec.OK || deniedRec.Error != "blocked" {
			t.Fatalf("unexpected denied HostCallRecord: %+v", deniedRec)
		}
		approvedRec := records[len(records)-1]
		if approvedRec.Approval != "approved" || !approvedRec.OK || approvedRec.Capability != "demo.write" {
			t.Fatalf("unexpected approved HostCallRecord: %+v", approvedRec)
		}
	})

	t.Run("revoked_and_invalid_tokens", func(t *testing.T) {
		revoke()
		revoke() // idempotent

		for _, auth := range []string{
			"Bearer " + tok,
			"",
			"Basic abc123",
			"Bearer ",
			"Bearer hbr_invalid_token",
		} {
			status, body := postBridgeRPC(t, bridge.Addr(), auth, "demo.ping", map[string]any{})
			if status != http.StatusUnauthorized {
				t.Fatalf("auth %q: expected 401, got %d (%v)", auth, status, body)
			}
			if errMsg, _ := body["error"].(string); errMsg != "unauthorized" {
				t.Fatalf("auth %q: expected unauthorized error, got %v", auth, body)
			}
		}
	})

	t.Run("mutating_nil_approver_fail_closed", func(t *testing.T) {
		nilBridge, err := NewHostBridge(caps, nil)
		if err != nil {
			t.Fatalf("NewHostBridge(nil): %v", err)
		}
		defer nilBridge.Close(ctx)

		var got []HostCallRecord
		nilBridge.SetOnCall(func(rec HostCallRecord) {
			got = append(got, rec)
		})

		nilTok, nilRevoke := nilBridge.IssueStepToken(2, 1)
		defer nilRevoke()

		status, body := postBridgeRPC(t, nilBridge.Addr(), "Bearer "+nilTok, "demo.write", map[string]any{"x": 1})
		if status != http.StatusForbidden {
			t.Fatalf("expected 403, got %d (%v)", status, body)
		}
		if denied, _ := body["denied"].(bool); !denied {
			t.Fatalf("expected denied=true, got %v", body)
		}
		if len(got) != 1 || got[0].Approval != "denied" || got[0].OK {
			t.Fatalf("expected denied HostCallRecord, got %+v", got)
		}
	})
}

func TestWorkspaceCapabilitiesContainment(t *testing.T) {
	ctx := context.Background()
	parentDir := t.TempDir()
	workDir := filepath.Join(parentDir, "work")
	outsideDir := filepath.Join(parentDir, "outside")

	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("mkdir workDir: %v", err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("mkdir outsideDir: %v", err)
	}

	outsideFile := filepath.Join(parentDir, "escape.txt")
	if err := os.WriteFile(outsideFile, []byte("outside secret"), 0o600); err != nil {
		t.Fatalf("write outsideFile: %v", err)
	}
	insideFile := filepath.Join(workDir, "inside.txt")
	if err := os.WriteFile(insideFile, []byte("inside ok"), 0o600); err != nil {
		t.Fatalf("write insideFile: %v", err)
	}

	if err := os.Symlink(outsideFile, filepath.Join(workDir, "sym_file.txt")); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(workDir, "sym_dir")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}

	caps := WorkspaceCapabilities(workDir)
	readCap := findCapability(t, caps, "workspace.read_file")
	writeCap := findCapability(t, caps, "workspace.write_file")

	t.Run("read_file_containment", func(t *testing.T) {
		res, err := readCap.Invoke(ctx, mustMarshalJSON(t, map[string]any{"path": "inside.txt"}))
		if err != nil {
			t.Fatalf("read inside.txt: %v", err)
		}
		m, ok := res.(map[string]any)
		if !ok || m["content"] != "inside ok" || m["path"] != "inside.txt" {
			t.Fatalf("unexpected read result: %#v", res)
		}

		for _, badPath := range []string{"../escape.txt", "sym_file.txt", "sym_dir/x.txt"} {
			if _, err := readCap.Invoke(ctx, mustMarshalJSON(t, map[string]any{"path": badPath})); err == nil {
				t.Fatalf("expected error reading %q outside workspace", badPath)
			}
		}
	})

	t.Run("write_file_containment", func(t *testing.T) {
		res, err := writeCap.Invoke(ctx, mustMarshalJSON(t, map[string]any{
			"path":    "nested/dir/created.txt",
			"content": "nested hello",
		}))
		if err != nil {
			t.Fatalf("write nested file: %v", err)
		}
		m, ok := res.(map[string]any)
		if !ok || m["path"] != "nested/dir/created.txt" || m["bytes"] != len("nested hello") {
			t.Fatalf("unexpected write result: %#v", res)
		}

		data, err := os.ReadFile(filepath.Join(workDir, "nested", "dir", "created.txt"))
		if err != nil || string(data) != "nested hello" {
			t.Fatalf("unexpected disk content (%v): %q", err, string(data))
		}

		for _, badPath := range []string{"../escape.txt", "sym_file.txt", "sym_dir/pwn.txt"} {
			if _, err := writeCap.Invoke(ctx, mustMarshalJSON(t, map[string]any{
				"path":    badPath,
				"content": "overwrite",
			})); err == nil {
				t.Fatalf("expected error writing %q outside workspace", badPath)
			}
		}

		afterOutside, err := os.ReadFile(outsideFile)
		if err != nil || string(afterOutside) != "outside secret" {
			t.Fatalf("outsideFile was modified (%v): %q", err, string(afterOutside))
		}
	})
}

func TestSDKGenAndRealBunPreloadEndToEnd(t *testing.T) {
	sb, err := NewLocalBunSandbox("")
	if err != nil {
		t.Skipf("bun unavailable: %v", err)
	}

	ctx := context.Background()
	workDir := t.TempDir()
	traceRoot := t.TempDir()
	sessionID := "sess-bridge-bun-e2e"

	bridge, err := NewHostBridge(WorkspaceCapabilities(workDir), func(_ context.Context, req ApprovalRequest) (bool, string) {
		if req.Capability != "workspace.write_file" {
			return false, "unexpected capability"
		}
		var args struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(req.Args, &args); err != nil {
			return false, "invalid args"
		}
		if args.Path == "ok.txt" {
			return true, ""
		}
		return false, "path not allowed"
	})
	if err != nil {
		t.Fatalf("NewHostBridge: %v", err)
	}
	defer bridge.Close(ctx)

	bunScript := `
const written = await host.workspace.write_file({ path: "ok.txt", content: "hello bridge" });
const readRes = await host.workspace.read_file({ path: "ok.txt" });
if (process.env.HYPERION_BRIDGE_AUTH !== undefined) {
  throw new Error("HYPERION_BRIDGE_AUTH leaked to process.env");
}
if (typeof Bun !== "undefined" && Bun.env && Bun.env.HYPERION_BRIDGE_AUTH !== undefined) {
  throw new Error("HYPERION_BRIDGE_AUTH leaked to Bun.env");
}
let deniedMsg = "";
try {
  await host.workspace.write_file({ path: "blocked.txt", content: "nope" });
  throw new Error("expected blocked.txt write to be denied");
} catch (err) {
  if (!(err instanceof Error) || !err.message.startsWith("HostDeniedError:")) {
    throw err;
  }
  deniedMsg = err.message;
}
console.log(JSON.stringify({ written, readRes, deniedMsg }));
`

	cm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			makeRunCodeResponse("tc-bridge-1", "Exercise host workspace SDK", bunScript),
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				tr := lastToolResult(t, req.Messages, "tc-bridge-1")
				if tr.IsError {
					t.Fatalf("expected step 1 to succeed, got error tool result:\n%s", tr.Text)
				}
				if !strings.Contains(tr.Text, "hello bridge") || !strings.Contains(tr.Text, "HostDeniedError:") {
					t.Fatalf("unexpected step 1 stdout:\n%s", tr.Text)
				}
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Bridge E2E complete."}},
					},
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 50, OutputTokens: 10},
				}, nil, nil
			},
		},
	}

	sess, err := NewSession(cm, sb, Config{
		Model:           "claude-test",
		WorkDir:         workDir,
		TraceDir:        traceRoot,
		SessionID:       sessionID,
		DumpLLMRequests: true,
		Bridge:          bridge,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	var hostEvents []HostCallRecord
	res, err := sess.RunTurn(ctx, "Test host bridge SDK", func(ev Event) {
		if ev.Kind == EventHostCall && ev.HostCall != nil {
			hostEvents = append(hostEvents, *ev.HostCall)
		}
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Reply != "Bridge E2E complete." {
		t.Fatalf("unexpected reply: %q", res.Reply)
	}

	traceDir := sess.TraceDir()
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Session.Close: %v", err)
	}

	if len(hostEvents) != 3 {
		t.Fatalf("expected 3 EventHostCall events, got %d (%+v)", len(hostEvents), hostEvents)
	}

	okData, err := os.ReadFile(filepath.Join(workDir, "ok.txt"))
	if err != nil || string(okData) != "hello bridge" {
		t.Fatalf("unexpected ok.txt (%v): %q", err, string(okData))
	}
	if _, err := os.Stat(filepath.Join(workDir, "blocked.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("blocked.txt should not exist, stat err=%v", err)
	}

	for _, rel := range []string{promptSnapshotFile, filepath.Join(llmCallsDirName, "call_001.json")} {
		if _, err := os.Stat(filepath.Join(traceDir, rel)); err != nil {
			t.Fatalf("expected trace artifact %s: %v", rel, err)
		}
	}

	insp, err := InspectTrace(traceRoot, sessionID)
	if err != nil {
		t.Fatalf("InspectTrace: %v", err)
	}
	if insp.Prompt == nil || insp.Prompt.SessionID != sessionID {
		t.Fatalf("unexpected PromptSnapshot: %+v", insp.Prompt)
	}
	if !strings.Contains(insp.Prompt.SDKDecls, "workspace:") || !strings.Contains(insp.Prompt.SDKDecls, "write_file") {
		t.Fatalf("expected workspace declarations in Prompt.SDKDecls, got:\n%s", insp.Prompt.SDKDecls)
	}
	if len(insp.LLMCalls) != 2 || len(insp.LLMCalls[0].Request.Messages) == 0 {
		t.Fatalf("expected 2 LLMCalls with request messages, got %+v", insp.LLMCalls)
	}
	if len(insp.HostCalls) != 3 {
		t.Fatalf("expected 3 HostCalls in inspection, got %d (%+v)", len(insp.HostCalls), insp.HostCalls)
	}
	if insp.HostCalls[0].Approval != "approved" || insp.HostCalls[1].Approval != "auto" || insp.HostCalls[2].Approval != "denied" {
		t.Fatalf("unexpected HostCalls approvals: %+v", insp.HostCalls)
	}

	var foundScript bool
	for _, ev := range insp.Events {
		if ev.Type == "code_step" && strings.Contains(ev.ScriptContent, "host.workspace.write_file") {
			foundScript = true
		}
	}
	if !foundScript {
		t.Fatalf("expected InspectTrace code_step event with ScriptContent")
	}
}

func TestMCPStdioAndTraceInspectEndToEnd(t *testing.T) {
	t.Run("mcp_stdio_and_bun_end_to_end", func(t *testing.T) {
		sb, err := NewLocalBunSandbox("")
		if err != nil {
			t.Skipf("bun unavailable: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		mcpClient, err := ConnectMCPStdio(ctx, MCPServerConfig{
			Name:    "demo",
			Command: os.Args[0],
			Args:    []string{"-test.run=^TestHelperProcess$"},
			Env:     map[string]string{"GO_WANT_MCP_HELPER": "1"},
		})
		if err != nil {
			t.Fatalf("ConnectMCPStdio: %v", err)
		}
		defer mcpClient.Close()

		var approverCalls []string
		bridge, err := NewHostBridge(mcpClient.Capabilities(), func(_ context.Context, req ApprovalRequest) (bool, string) {
			approverCalls = append(approverCalls, req.Capability)
			if req.Capability == "mcp.demo.mutate" {
				return true, ""
			}
			return false, "unexpected capability"
		})
		if err != nil {
			t.Fatalf("NewHostBridge: %v", err)
		}
		defer bridge.Close(ctx)

		workDir := t.TempDir()
		traceRoot := t.TempDir()
		sessionID := "sess-mcp-e2e"

		bunScript := `
const catalog = await host.mcp.describe();
const serverInfo = await host.mcp.describe("demo");
const toolDetail = await host.mcp.describe("mcp.demo.echo");
if (catalog.mode !== "catalog" || catalog.toolCount !== 2) {
  throw new Error("unexpected catalog: " + JSON.stringify(catalog));
}
if (serverInfo.mode !== "server" || serverInfo.server !== "demo" || serverInfo.tools.length !== 2) {
  throw new Error("unexpected serverInfo: " + JSON.stringify(serverInfo));
}
if (toolDetail.mode !== "detail" || toolDetail.tools.length !== 1 || !toolDetail.tools[0].inputSchema?.properties?.msg) {
  throw new Error("unexpected toolDetail: " + JSON.stringify(toolDetail));
}
const echoOut = await host.mcp.demo.echo({ msg: "hi-mcp" });
const mutOut = await host.mcp.demo.mutate({ item: "x" });
if (echoOut !== "echo:hi-mcp") {
  throw new Error("unexpected echoOut: " + JSON.stringify(echoOut));
}
if (mutOut !== "mutated:x") {
  throw new Error("unexpected mutOut: " + JSON.stringify(mutOut));
}
console.log(JSON.stringify({ echoOut, mutOut }));
`

		cm := &fakeModel{
			provider: "anthropic",
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				makeRunCodeResponse("tc-mcp-1", "Call MCP demo tools", bunScript),
				func(req model.Request) (model.Response, []model.StreamEvent, error) {
					tr := lastToolResult(t, req.Messages, "tc-mcp-1")
					if tr.IsError {
						t.Fatalf("expected MCP step to succeed, got error:\n%s", tr.Text)
					}
					if !strings.Contains(tr.Text, "echo:hi-mcp") || !strings.Contains(tr.Text, "mutated:x") {
						t.Fatalf("unexpected MCP step stdout:\n%s", tr.Text)
					}
					return model.Response{
						Message: model.Message{
							Role:   model.RoleAssistant,
							Blocks: []model.Block{{Kind: model.BlockText, Text: "MCP E2E ok."}},
						},
						StopReason: "end_turn",
					}, nil, nil
				},
			},
		}

		sess, err := NewSession(cm, sb, Config{
			Model:     "claude-test",
			WorkDir:   workDir,
			TraceDir:  traceRoot,
			SessionID: sessionID,
			Bridge:    bridge,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}

		res, err := sess.RunTurn(ctx, "Invoke MCP demo server", nil)
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Reply != "MCP E2E ok." {
			t.Fatalf("unexpected reply: %q", res.Reply)
		}
		if err := sess.Close(ctx); err != nil {
			t.Fatalf("Session.Close: %v", err)
		}

		if len(approverCalls) != 1 || approverCalls[0] != "mcp.demo.mutate" {
			t.Fatalf("expected approver called only for mcp.demo.mutate, got %v", approverCalls)
		}

		insp, err := InspectTrace(traceRoot, sessionID)
		if err != nil {
			t.Fatalf("InspectTrace: %v", err)
		}
		if insp.Prompt == nil {
			t.Fatalf("expected non-nil PromptSnapshot")
		}
		if !strings.Contains(insp.Prompt.SDKDecls, "describe(") ||
			!strings.Contains(insp.Prompt.SDKDecls, "// - demo (2): echo [ro], mutate") ||
			strings.Contains(insp.Prompt.SDKDecls, "Echo a message") {
			t.Fatalf("expected compact lazy mcp catalog in SDKDecls, got:\n%s", insp.Prompt.SDKDecls)
		}

		if len(insp.HostCalls) != 5 {
			t.Fatalf("expected 5 MCP HostCalls (3 describe + 2 tool calls), got %d (%+v)", len(insp.HostCalls), insp.HostCalls)
		}
		for i := 0; i < 3; i++ {
			if insp.HostCalls[i].Capability != "mcp.describe" || insp.HostCalls[i].Approval != "auto" || !insp.HostCalls[i].OK {
				t.Fatalf("unexpected describe HostCallRecord[%d]: %+v", i, insp.HostCalls[i])
			}
		}
		if insp.HostCalls[3].Capability != "mcp.demo.echo" || insp.HostCalls[3].Approval != "auto" || !insp.HostCalls[3].OK {
			t.Fatalf("unexpected echo HostCallRecord: %+v", insp.HostCalls[3])
		}
		if insp.HostCalls[4].Capability != "mcp.demo.mutate" || insp.HostCalls[4].Approval != "approved" || !insp.HostCalls[4].OK {
			t.Fatalf("unexpected mutate HostCallRecord: %+v", insp.HostCalls[4])
		}
	})

	t.Run("inspect_legacy_trace_without_prompt_or_llm_calls", func(t *testing.T) {
		traceRoot := t.TempDir()
		sessionID := "sess-legacy"

		tw, err := NewTraceWriter(traceRoot, sessionID, SessionMeta{
			SessionID: sessionID,
			Provider:  "anthropic",
			Model:     "claude-legacy",
			WorkDir:   t.TempDir(),
			Sandbox:   SandboxSpec{Name: "fake"},
		})
		if err != nil {
			t.Fatalf("NewTraceWriter: %v", err)
		}
		if err := tw.RecordUserMessage(1, "legacy prompt", "legacy prompt"); err != nil {
			t.Fatalf("RecordUserMessage: %v", err)
		}
		_, outPath, relScript, err := tw.PrepareStepScript(1, 1, "Legacy step", `console.log("old");`)
		if err != nil {
			t.Fatalf("PrepareStepScript: %v", err)
		}
		if err := tw.RecordStepResult(1, 1, "Legacy step", relScript, outPath, ExecResult{
			Stdout:   "old\n",
			ExitCode: 0,
		}); err != nil {
			t.Fatalf("RecordStepResult: %v", err)
		}
		if err := tw.RecordTurnSummary(1, 1, model.Usage{InputTokens: 10, OutputTokens: 5}, "end_turn", "completed", ""); err != nil {
			t.Fatalf("RecordTurnSummary: %v", err)
		}
		if err := tw.Close(); err != nil {
			t.Fatalf("TraceWriter.Close: %v", err)
		}

		insp, err := InspectTrace(traceRoot, sessionID)
		if err != nil {
			t.Fatalf("InspectTrace legacy: %v", err)
		}
		if insp.Prompt != nil {
			t.Fatalf("expected nil Prompt for legacy trace, got %+v", insp.Prompt)
		}
		if len(insp.LLMCalls) != 0 || len(insp.HostCalls) != 0 {
			t.Fatalf("expected empty LLMCalls/HostCalls, got llm=%d host=%d", len(insp.LLMCalls), len(insp.HostCalls))
		}
		if insp.Meta.SessionID != sessionID || len(insp.Events) != 4 {
			t.Fatalf("unexpected legacy inspection: meta=%+v events=%d", insp.Meta, len(insp.Events))
		}
		if !strings.Contains(insp.Events[2].ScriptContent, `console.log("old")`) {
			t.Fatalf("expected legacy code_step ScriptContent, got %q", insp.Events[2].ScriptContent)
		}
	})
}

// TestHelperProcess runs a minimal stdio JSON-RPC 2.0 MCP server when spawned
// by TestMCPStdioAndTraceInspectEndToEnd with GO_WANT_MCP_HELPER=1.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_MCP_HELPER") != "1" {
		return
	}
	serveFakeMCPStdio(os.Stdin, os.Stdout)
	os.Exit(0)
}

func serveFakeMCPStdio(r io.Reader, w io.Writer) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	enc := json.NewEncoder(w)

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id,omitempty"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params,omitempty"`
		}
		if err := json.Unmarshal(line, &req); err != nil {
			continue
		}
		// Notifications carry no id and must not receive a JSON-RPC response.
		if len(req.ID) == 0 || bytes.Equal(bytes.TrimSpace(req.ID), []byte("null")) {
			continue
		}

		result, rpcErr := handleFakeMCPMethod(req.Method, req.Params)
		resp := map[string]any{
			"jsonrpc": "2.0",
			"id":      json.RawMessage(req.ID),
		}
		if rpcErr != nil {
			resp["error"] = rpcErr
		} else {
			resp["result"] = result
		}
		_ = enc.Encode(resp)
	}
}

func handleFakeMCPMethod(method string, params json.RawMessage) (any, *rpcError) {
	switch method {
	case "initialize":
		return map[string]any{
			"protocolVersion": mcpProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "demo-mcp", "version": "0.1.0"},
		}, nil
	case "tools/list":
		return map[string]any{
			"tools": []map[string]any{
				{
					"name":        "echo",
					"description": "Echo a message",
					"inputSchema": map[string]any{
						"type":       "object",
						"properties": map[string]any{"msg": map[string]any{"type": "string"}},
						"required":   []string{"msg"},
					},
					"annotations": map[string]any{"readOnlyHint": true},
				},
				{
					"name":        "mutate",
					"description": "Mutate an item",
					"inputSchema": map[string]any{
						"type":       "object",
						"properties": map[string]any{"item": map[string]any{"type": "string"}},
						"required":   []string{"item"},
					},
					"annotations": map[string]any{"readOnlyHint": false},
				},
			},
		}, nil
	case "tools/call":
		return handleFakeMCPToolCall(params)
	default:
		return nil, &rpcError{Code: -32601, Message: "method not found: " + method}
	}
}

func handleFakeMCPToolCall(params json.RawMessage) (any, *rpcError) {
	var call struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &call); err != nil {
		return nil, &rpcError{Code: -32602, Message: "invalid params"}
	}
	switch call.Name {
	case "echo":
		var args struct {
			Msg string `json:"msg"`
		}
		_ = json.Unmarshal(call.Arguments, &args)
		return map[string]any{
			"content": []map[string]any{{"type": "text", "text": "echo:" + args.Msg}},
		}, nil
	case "mutate":
		var args struct {
			Item string `json:"item"`
		}
		_ = json.Unmarshal(call.Arguments, &args)
		return map[string]any{
			"content": []map[string]any{{"type": "text", "text": "mutated:" + args.Item}},
		}, nil
	default:
		return nil, &rpcError{Code: -32602, Message: "unknown tool: " + call.Name}
	}
}

func postBridgeRPC(t *testing.T, addr, authHeader, capability string, args any) (int, map[string]any) {
	t.Helper()
	payload := mustMarshalJSON(t, map[string]any{
		"capability": capability,
		"args":       args,
	})
	req, err := http.NewRequest(http.MethodPost, addr, bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", addr, err)
	}
	defer resp.Body.Close()

	var decoded map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		t.Fatalf("decode bridge response (status %d): %v", resp.StatusCode, err)
	}
	return resp.StatusCode, decoded
}

func findCapability(t *testing.T, caps []Capability, fullName string) Capability {
	t.Helper()
	for _, c := range caps {
		if c.FullName() == fullName {
			return c
		}
	}
	t.Fatalf("capability %q not found", fullName)
	return Capability{}
}

func mustMarshalJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return data
}

func makeRunCodeResponse(id, intent, code string) func(model.Request) (model.Response, []model.StreamEvent, error) {
	return func(model.Request) (model.Response, []model.StreamEvent, error) {
		args, _ := json.Marshal(runCodeArgs{Intent: intent, Code: code})
		return model.Response{
			Message: model.Message{
				Role: model.RoleAssistant,
				Blocks: []model.Block{{
					Kind:  model.BlockToolCall,
					ID:    id,
					Name:  "run_code",
					Input: args,
				}},
			},
			StopReason: "tool_use",
			Usage:      model.Usage{InputTokens: 80, OutputTokens: 30},
		}, nil, nil
	}
}

func TestResumeSession_HostBridgeCapabilityAlignment(t *testing.T) {
	ctx := context.Background()
	spec := SandboxSpec{
		Name:       "fake-bun",
		Language:   "typescript",
		Network:    "full",
		Filesystem: FilesystemWorkspaceRW,
	}

	makeDemoBridge := func(t *testing.T) *HostBridge {
		t.Helper()
		bridge, err := NewHostBridge([]Capability{
			{
				Namespace:   "mcp.demo",
				Name:        "echo",
				Description: "Echo a message",
				Risk:        RiskReadOnly,
				Invoke: func(context.Context, json.RawMessage) (any, error) {
					return map[string]any{"ok": true}, nil
				},
			},
		}, nil)
		if err != nil {
			t.Fatalf("NewHostBridge: %v", err)
		}
		return bridge
	}

	seedSession := func(t *testing.T, exts ...Extension) (traceRoot, workDir, sessionID, origSystemPrompt string) {
		t.Helper()
		traceRoot = t.TempDir()
		workDir = t.TempDir()
		sessionID = "sess-resume-bridge"

		bridge := makeDemoBridge(t)
		defer func() { _ = bridge.Close(ctx) }()

		cm := &fakeModel{
			provider: "anthropic",
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				testTextResponse("Turn 1 with MCP ok.", model.Usage{InputTokens: 20, OutputTokens: 5}),
			},
		}
		sess, err := NewSession(cm, &fakeSandbox{spec: spec}, Config{
			Model:      "claude-test",
			WorkDir:    workDir,
			TraceDir:   traceRoot,
			SessionID:  sessionID,
			Bridge:     bridge,
			Extensions: exts,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		origSystemPrompt = sess.SystemPrompt()
		if !strings.Contains(origSystemPrompt, "declare const host:") || !strings.Contains(origSystemPrompt, "demo") {
			t.Fatalf("expected original SystemPrompt to advertise MCP demo bridge:\n%s", origSystemPrompt)
		}
		if _, err := sess.RunTurn(ctx, "Initial turn", nil); err != nil {
			t.Fatalf("Turn 1 failed: %v", err)
		}
		if err := sess.Close(ctx); err != nil {
			t.Fatalf("sess.Close: %v", err)
		}
		return traceRoot, workDir, sessionID, origSystemPrompt
	}

	t.Run("resumed_without_bridge_drops_stale_host_declarations", func(t *testing.T) {
		traceRoot, _, sessionID, _ := seedSession(t)

		var capturedPrelude string
		sb := &fakeSandbox{
			spec: spec,
			results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
				func(req ExecRequest) (ExecResult, []StreamChunk, error) {
					capturedPrelude = req.PreludeCode
					return ExecResult{Stdout: "ok\n", ExitCode: 0}, nil, nil
				},
			},
		}
		cm := &fakeModel{
			provider: "anthropic",
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				makeRunCodeResponse("tc-resume-1", "Check runtime", `console.log(typeof globalThis.host);`),
				testTextResponse("Resumed without bridge ok.", model.Usage{InputTokens: 25, OutputTokens: 6}),
			},
		}

		resumed, err := ResumeSession(cm, sb, Config{TraceDir: traceRoot}, sessionID)
		if err != nil {
			t.Fatalf("ResumeSession without bridge: %v", err)
		}
		if snap := resumed.PromptSnapshot(); snap.SDKDecls != "" {
			t.Fatalf("expected empty PromptSnapshot.SDKDecls when resumed without Bridge, got:\n%s", snap.SDKDecls)
		}
		if !strings.Contains(resumed.SystemPrompt(), defaultSDKDecls) {
			t.Fatalf("expected defaultSDKDecls in resumed SystemPrompt, got:\n%s", resumed.SystemPrompt())
		}
		if strings.Contains(resumed.SystemPrompt(), "declare const host:") || strings.Contains(resumed.SystemPrompt(), "mcp.demo") || strings.Contains(resumed.SystemPrompt(), "demo (1)") {
			t.Fatalf("resumed SystemPrompt leaked stale host declarations:\n%s", resumed.SystemPrompt())
		}

		if _, err := resumed.RunTurn(ctx, "Continue without MCP", nil); err != nil {
			t.Fatalf("resumed.RunTurn: %v", err)
		}
		if err := resumed.Close(ctx); err != nil {
			t.Fatalf("resumed.Close: %v", err)
		}

		if len(cm.requests) == 0 || cm.requests[0].System != resumed.SystemPrompt() {
			t.Fatalf("expected outbound resumed request System to match resumed.SystemPrompt()")
		}
		if strings.Contains(capturedPrelude, "globalThis.host") {
			t.Fatalf("expected no globalThis.host injection in PreludeCode when resumed without Bridge")
		}

		insp, err := InspectTrace(traceRoot, sessionID)
		if err != nil {
			t.Fatalf("InspectTrace: %v", err)
		}
		if insp.Prompt == nil || !strings.Contains(insp.Prompt.SDKDecls, "demo") {
			t.Fatalf("expected persisted prompt.json to keep original Turn 1 SDKDecls for historical audit, got %+v", insp.Prompt)
		}
	})

	t.Run("resumed_with_extensions_and_without_bridge_keeps_extensions_only", func(t *testing.T) {
		skillsExt := &fullSeamExtension{
			recordingExtension: recordingExtension{extName: "skills"},
			sysSection:         "## Skills Registry\n- audit: inspect code",
		}
		traceRoot, _, sessionID, _ := seedSession(t, skillsExt)

		resumed, err := ResumeSession(&fakeModel{provider: "anthropic"}, &fakeSandbox{spec: spec}, Config{
			TraceDir:   traceRoot,
			Extensions: []Extension{skillsExt},
		}, sessionID)
		if err != nil {
			t.Fatalf("ResumeSession with extensions and no bridge: %v", err)
		}
		defer func() { _ = resumed.Close(ctx) }()

		gotPrompt := resumed.SystemPrompt()
		if !strings.Contains(gotPrompt, "## Skills Registry") {
			t.Fatalf("expected resumed SystemPrompt to retain extension section, got:\n%s", gotPrompt)
		}
		if !strings.Contains(gotPrompt, defaultSDKDecls) || strings.Contains(gotPrompt, "declare const host:") {
			t.Fatalf("expected resumed SystemPrompt to omit stale host declarations, got:\n%s", gotPrompt)
		}
		if resumed.PromptSnapshot().SDKDecls != "" {
			t.Fatalf("expected empty SDKDecls in PromptSnapshot, got %q", resumed.PromptSnapshot().SDKDecls)
		}
	})

	t.Run("resumed_with_matching_bridge_preserves_byte_identical_system_prompt", func(t *testing.T) {
		traceRoot, _, sessionID, origSystemPrompt := seedSession(t)

		bridge2 := makeDemoBridge(t)
		defer func() { _ = bridge2.Close(ctx) }()

		var capturedPrelude string
		sb := &fakeSandbox{
			spec: spec,
			results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
				func(req ExecRequest) (ExecResult, []StreamChunk, error) {
					capturedPrelude = req.PreludeCode
					return ExecResult{Stdout: "ok\n", ExitCode: 0}, nil, nil
				},
			},
		}
		cm := &fakeModel{
			provider: "anthropic",
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				makeRunCodeResponse("tc-resume-bridge", "Check host", `console.log(typeof globalThis.host);`),
				testTextResponse("Resumed with bridge ok.", model.Usage{InputTokens: 25, OutputTokens: 6}),
			},
		}

		resumed, err := ResumeSession(cm, sb, Config{
			TraceDir: traceRoot,
			Bridge:   bridge2,
		}, sessionID)
		if err != nil {
			t.Fatalf("ResumeSession with matching bridge: %v", err)
		}
		if resumed.SystemPrompt() != origSystemPrompt {
			t.Fatalf("expected byte-identical SystemPrompt when resumed with matching Bridge:\ngot:\n%s\nwant:\n%s", resumed.SystemPrompt(), origSystemPrompt)
		}
		if _, err := resumed.RunTurn(ctx, "Continue with MCP", nil); err != nil {
			t.Fatalf("resumed.RunTurn: %v", err)
		}
		if err := resumed.Close(ctx); err != nil {
			t.Fatalf("resumed.Close: %v", err)
		}
		if !strings.Contains(capturedPrelude, "globalThis.host") {
			t.Fatalf("expected globalThis.host in PreludeCode when Bridge is re-attached")
		}
	})

	t.Run("resumed_with_explicit_sdk_decls_without_bridge_honors_override", func(t *testing.T) {
		traceRoot, _, sessionID, _ := seedSession(t)
		customDecls := "declare const host: { customPing(): Promise<string>; };"

		resumed, err := ResumeSession(&fakeModel{provider: "anthropic"}, &fakeSandbox{spec: spec}, Config{
			TraceDir: traceRoot,
			SDKDecls: customDecls,
		}, sessionID)
		if err != nil {
			t.Fatalf("ResumeSession with explicit SDKDecls: %v", err)
		}
		defer func() { _ = resumed.Close(ctx) }()

		if resumed.PromptSnapshot().SDKDecls != customDecls {
			t.Fatalf("expected explicit SDKDecls %q, got %q", customDecls, resumed.PromptSnapshot().SDKDecls)
		}
		if !strings.Contains(resumed.SystemPrompt(), customDecls) || strings.Contains(resumed.SystemPrompt(), "demo (1)") {
			t.Fatalf("expected explicit SDKDecls without stale demo decls, got:\n%s", resumed.SystemPrompt())
		}
	})
}
