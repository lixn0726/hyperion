package sdk

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hyperion"
	"hyperion/model"
)

// TestSDKMCPHelperProcess runs a minimal stdio JSON-RPC 2.0 MCP server when spawned
// by bridge wiring tests with GO_WANT_SDK_MCP_HELPER=1.
func TestSDKMCPHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_SDK_MCP_HELPER") != "1" {
		return
	}
	writeMarker := func() {
		if marker := os.Getenv("SDK_MCP_EXIT_MARKER"); marker != "" {
			f, err := os.OpenFile(marker, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
			if err == nil {
				label := os.Getenv("SDK_MCP_LABEL")
				if label == "" {
					label = "exited"
				}
				_, _ = f.WriteString(label + "\n")
				_ = f.Close()
			}
		}
	}
	if os.Getenv("SDK_MCP_MODE") == "hang" {
		// Wait until stdin closes so ConnectMCPStdio times out cleanly and Close terminates us.
		_, _ = io.Copy(io.Discard, os.Stdin)
		writeMarker()
		os.Exit(0)
	}
	serveFakeSDKMCPStdio(os.Stdin, os.Stdout)
	writeMarker()
	os.Exit(0)
}

func serveFakeSDKMCPStdio(r io.Reader, w io.Writer) {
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
		if len(req.ID) == 0 || bytes.Equal(bytes.TrimSpace(req.ID), []byte("null")) {
			continue
		}

		resp := map[string]any{
			"jsonrpc": "2.0",
			"id":      json.RawMessage(req.ID),
		}
		switch req.Method {
		case "initialize":
			resp["result"] = map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "sdk-test-mcp", "version": "0.1.0"},
			}
		case "tools/list":
			resp["result"] = map[string]any{
				"tools": []map[string]any{
					{
						"name":        "echo",
						"description": "Read-only echo",
						"inputSchema": map[string]any{"type": "object"},
						"annotations": map[string]any{"readOnlyHint": true},
					},
					{
						"name":        "mutate",
						"description": "Mutating op",
						"inputSchema": map[string]any{"type": "object"},
						"annotations": map[string]any{"readOnlyHint": false},
					},
				},
			}
		case "tools/call":
			resp["result"] = map[string]any{
				"content": []map[string]any{{"type": "text", "text": "ok"}},
			}
		default:
			resp["error"] = map[string]any{"code": -32601, "message": "method not found"}
		}
		_ = enc.Encode(resp)
	}
}

func helperMCPConfig(name, mode, exitMarker string) hyperion.MCPServerConfig {
	env := map[string]string{
		"GO_WANT_SDK_MCP_HELPER": "1",
		"SDK_MCP_LABEL":          name,
	}
	if mode != "" {
		env["SDK_MCP_MODE"] = mode
	}
	if exitMarker != "" {
		env["SDK_MCP_EXIT_MARKER"] = exitMarker
	}
	return hyperion.MCPServerConfig{
		Name:    name,
		Command: os.Args[0],
		Args:    []string{"-test.run=TestSDKMCPHelperProcess"},
		Env:     env,
	}
}

func waitForFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for marker file %s", path)
}

func TestLoadMCPServerConfigs(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "mcp.json")
	writeSDKTestFile(t, cfgPath, `{
  "mcpServers": {
    "beta": { "command": "node", "args": ["beta.js"], "env": {"K": "V"} },
    "alpha": { "command": "/usr/local/bin/alpha" }
  }
}`)

	configs, err := LoadMCPServerConfigs(cfgPath, []string{"gamma=python3 -m gamma", "delta=echo ok"})
	if err != nil {
		t.Fatalf("LoadMCPServerConfigs failed: %v", err)
	}
	if len(configs) != 4 || configs[0].Name != "alpha" || configs[1].Name != "beta" || configs[2].Name != "gamma" || configs[3].Name != "delta" {
		t.Fatalf("unexpected MCP config order: %+v", configs)
	}

	if _, err := LoadMCPServerConfigs("", []string{"malformed-spec"}); err == nil {
		t.Fatal("expected error for malformed MCP flag spec")
	}
}

func TestCollectCapabilitiesWorkspaceAndReadOnlyFiltering(t *testing.T) {
	workDir := t.TempDir()
	explicit := []hyperion.Capability{
		{Namespace: "ext", Name: "read", Risk: hyperion.RiskReadOnly},
		{Namespace: "ext", Name: "write", Risk: hyperion.RiskMutating},
		{Namespace: "ext", Name: "default_mutating"}, // empty Risk defaults to mutating
	}

	// Default (WorkspaceCaps: false) skips redundant local-bun WorkspaceCapabilities.
	defaultCaps := CollectCapabilities(CapabilityCollectOptions{
		WorkDir:       workDir,
		WorkspaceCaps: false,
		Explicit:      explicit,
	})
	if len(defaultCaps) != 3 {
		t.Fatalf("expected only 3 explicit caps when WorkspaceCaps=false, got %+v", defaultCaps)
	}

	// WorkspaceCaps: true mounts workspace.read_file and workspace.write_file.
	withWS := CollectCapabilities(CapabilityCollectOptions{
		WorkDir:       workDir,
		WorkspaceCaps: true,
	})
	if len(withWS) != 2 || withWS[0].FullName() != "workspace.read_file" || withWS[1].FullName() != "workspace.write_file" {
		t.Fatalf("unexpected WorkspaceCaps capabilities: %+v", withWS)
	}

	// ReadOnly: true filters out all non-RiskReadOnly capabilities across workspace and explicit caps.
	roCaps := CollectCapabilities(CapabilityCollectOptions{
		WorkDir:       workDir,
		WorkspaceCaps: true,
		ReadOnly:      true,
		Explicit:      explicit,
	})
	if len(roCaps) != 2 || roCaps[0].FullName() != "workspace.read_file" || roCaps[1].FullName() != "ext.read" {
		t.Fatalf("expected only read-only caps in ReadOnly mode, got %+v", roCaps)
	}
}

func TestConnectMCPClientsRollbackAndTimeout(t *testing.T) {
	t.Run("pre-canceled context returns error immediately", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := ConnectMCPClients(ctx, []hyperion.MCPServerConfig{helperMCPConfig("s1", "", "")}, time.Second); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})

	t.Run("partial connect failure rolls back earlier MCP server", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "first.exited")
		configs := []hyperion.MCPServerConfig{
			helperMCPConfig("first", "", marker),
			helperMCPConfig("hanging", "hang", ""),
		}

		start := time.Now()
		clients, err := ConnectMCPClients(context.Background(), configs, 200*time.Millisecond)
		elapsed := time.Since(start)
		if err == nil {
			for _, c := range clients {
				_ = c.Close()
			}
			t.Fatal("expected timeout error from hanging MCP server")
		}
		if elapsed > 5*time.Second {
			t.Fatalf("connect timeout took too long: %s", elapsed)
		}
		// Server #1 must have been rolled back and terminated cleanly.
		waitForFile(t, marker, 3*time.Second)
	})
}

func TestAssembleManagedBridgeAndIdempotentLIFOTeardown(t *testing.T) {
	ctx := context.Background()

	t.Run("zero caps without edit approval mounts no HostBridge", func(t *testing.T) {
		mb, err := AssembleManagedBridge(ctx, BridgeWiringOptions{
			WorkDir: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("AssembleManagedBridge failed: %v", err)
		}
		if mb.Bridge != nil || mb.HostBridge() != nil || mb.CapCount != 0 {
			t.Fatalf("expected nil bridge and 0 caps, got %+v", mb)
		}
		if err := mb.Close(ctx); err != nil {
			t.Fatalf("Close on empty ManagedBridge failed: %v", err)
		}
		var nilMB *ManagedBridge
		if err := nilMB.Close(ctx); err != nil {
			t.Fatalf("Close on nil ManagedBridge failed: %v", err)
		}
	})

	t.Run("RequireApprovalForEdits mounts 0-cap HostBridge using Approver", func(t *testing.T) {
		var sawCap string
		mb, err := AssembleManagedBridge(ctx, BridgeWiringOptions{
			WorkDir:                 t.TempDir(),
			RequireApprovalForEdits: true,
			Approver: func(_ context.Context, req hyperion.ApprovalRequest) (bool, string) {
				sawCap = req.Capability
				return false, "blocked by edit policy"
			},
		})
		if err != nil {
			t.Fatalf("AssembleManagedBridge(RequireApprovalForEdits) failed: %v", err)
		}
		defer func() { _ = mb.Close(ctx) }()

		if mb.Bridge == nil || mb.CapCount != 0 {
			t.Fatalf("expected non-nil 0-cap HostBridge, got bridge=%v caps=%d", mb.Bridge, mb.CapCount)
		}
		_, err = mb.Bridge.RunAuthorizedTool(ctx, 1, 1, "workspace.edit_file", hyperion.RiskMutating, json.RawMessage(`{"path":"a.go"}`), func(context.Context) (any, error) {
			return "ok", nil
		})
		if err == nil || !strings.Contains(err.Error(), "blocked by edit policy") || sawCap != "workspace.edit_file" {
			t.Fatalf("expected Approver denial for workspace.edit_file, sawCap=%q err=%v", sawCap, err)
		}
	})

	t.Run("RequireApprovalForEdits is gated off in ReadOnly mode when zero caps exist", func(t *testing.T) {
		mb, err := AssembleManagedBridge(ctx, BridgeWiringOptions{
			WorkDir:                 t.TempDir(),
			ReadOnly:                true,
			RequireApprovalForEdits: true,
			Approver:                ApproveAll(),
		})
		if err != nil {
			t.Fatalf("AssembleManagedBridge(RO+RequireApprovalForEdits) failed: %v", err)
		}
		defer func() { _ = mb.Close(ctx) }()
		if mb.Bridge != nil || mb.CapCount != 0 {
			t.Fatalf("expected nil HostBridge in ReadOnly mode with 0 caps, got bridge=%v caps=%d", mb.Bridge, mb.CapCount)
		}
	})

	t.Run("MCP read-only filtering and idempotent LIFO teardown", func(t *testing.T) {
		orderLog := filepath.Join(t.TempDir(), "close.log")
		mb, err := AssembleManagedBridge(ctx, BridgeWiringOptions{
			WorkDir:       t.TempDir(),
			ReadOnly:      true,
			WorkspaceCaps: true,
			MCPConfigs: []hyperion.MCPServerConfig{
				helperMCPConfig("demo1", "", orderLog),
				helperMCPConfig("demo2", "", orderLog),
			},
			MCPConnectTimeout: 5 * time.Second,
			Approver:          ApproveAll(),
		})
		if err != nil {
			t.Fatalf("AssembleManagedBridge(MCP+ReadOnly) failed: %v", err)
		}

		if mb.Bridge == nil || len(mb.MCPClients) != 2 {
			t.Fatalf("expected 2 MCP clients and live HostBridge, got %+v", mb)
		}
		caps := mb.Bridge.Capabilities()
		// ReadOnly filters out workspace.write_file and mcp.*.mutate, keeping only read-only caps.
		if len(caps) != 3 || mb.CapCount != 3 {
			t.Fatalf("expected 3 read-only caps, got %d: %+v", len(caps), caps)
		}
		names := []string{caps[0].FullName(), caps[1].FullName(), caps[2].FullName()}
		if names[0] != "mcp.demo1.echo" || names[1] != "mcp.demo2.echo" || names[2] != "workspace.read_file" {
			t.Fatalf("unexpected sorted read-only capabilities: %v", names)
		}

		// Close twice to verify idempotency and LIFO subprocess cleanup (demo2 closed before demo1).
		if err := mb.Close(ctx); err != nil {
			t.Fatalf("first Close failed: %v", err)
		}
		if err := mb.Close(ctx); err != nil {
			t.Fatalf("second Close failed: %v", err)
		}
		waitForFile(t, orderLog, 3*time.Second)
		raw, err := os.ReadFile(orderLog)
		if err != nil {
			t.Fatalf("read orderLog: %v", err)
		}
		if got := strings.TrimSpace(string(raw)); got != "demo2\ndemo1" {
			t.Fatalf("expected LIFO MCP close order demo2 then demo1, got %q", got)
		}
	})

	t.Run("HostBridge validation error rolls back connected MCP clients", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "rollback.exited")
		_, err := AssembleManagedBridge(ctx, BridgeWiringOptions{
			WorkDir: t.TempDir(),
			Capabilities: []hyperion.Capability{
				{Namespace: "dup", Name: "op", Risk: hyperion.RiskReadOnly},
				{Namespace: "dup", Name: "op", Risk: hyperion.RiskReadOnly},
			},
			MCPConfigs:        []hyperion.MCPServerConfig{helperMCPConfig("demo", "", marker)},
			MCPConnectTimeout: 5 * time.Second,
		})
		if err == nil || !strings.Contains(err.Error(), "duplicate capability") {
			t.Fatalf("expected duplicate capability error, got %v", err)
		}
		waitForFile(t, marker, 3*time.Second)
	})

	t.Run("SkipOnConnectError emits warning diagnostic and MCPServers respects ReadOnly", func(t *testing.T) {
		badCfg := helperMCPConfig("broken", "hang", "")
		badCfg.SkipOnConnectError = true
		goodCfg := helperMCPConfig("demo", "", "")

		mb, err := AssembleManagedBridge(ctx, BridgeWiringOptions{
			WorkDir:           t.TempDir(),
			ReadOnly:          true,
			MCPConfigs:        []hyperion.MCPServerConfig{badCfg, goodCfg},
			MCPConnectTimeout: 150 * time.Millisecond,
			Approver:          ApproveAll(),
		})
		if err != nil {
			t.Fatalf("AssembleManagedBridge with SkipOnConnectError failed: %v", err)
		}
		defer func() { _ = mb.Close(ctx) }()

		if len(mb.Diagnostics) != 1 || mb.Diagnostics[0].Severity != SeverityWarning || !strings.Contains(mb.Diagnostics[0].Message, "broken") {
			t.Fatalf("expected 1 warning diagnostic for broken MCP, got %+v", mb.Diagnostics)
		}
		servers := mb.MCPServers()
		if len(servers) != 1 || servers[0].Name != "demo" || len(servers[0].Tools) != 1 || servers[0].Tools[0] != "echo" {
			t.Fatalf("expected only read-only echo tool in MCPServers(), got %+v", servers)
		}
	})
}

func TestDisableMCPOptionAndSessionMCPServers(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	// Place valid auto-discovered mcp.json in workDir pointing at test helper.
	mcpJSON := `{
  "mcpServers": {
    "demo": {
      "command": ` + mustJSONQuote(os.Args[0]) + `,
      "args": ["-test.run=TestSDKMCPHelperProcess"],
      "env": {"GO_WANT_SDK_MCP_HELPER": "1", "SDK_MCP_LABEL": "demo"}
    }
  }
}`
	writeSDKTestFile(t, filepath.Join(work, ".hyperion", "mcp.json"), mcpJSON)

	ctx := context.Background()
	sess, _, err := Open(ctx,
		WithOptions(Options{DisableEnvDiscovery: true}),
		WithHomeDir(home),
		WithWorkDir(work),
		WithInMemory(),
		WithModelClient(&scriptedClient{provider: APIOpenAI}),
		WithSandbox(&recordingSandbox{}),
	)
	if err != nil {
		t.Fatalf("Open with auto-discovered mcp.json failed: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	servers := sess.MCPServers()
	if len(servers) != 1 || servers[0].Name != "demo" || len(servers[0].Tools) != 2 {
		t.Fatalf("expected Session.MCPServers() demo with 2 tools, got %+v", servers)
	}

	disabledSess, _, err := Open(ctx,
		WithOptions(Options{DisableEnvDiscovery: true}),
		WithHomeDir(home),
		WithWorkDir(work),
		WithInMemory(),
		WithDisableMCP(true),
		WithModelClient(&scriptedClient{provider: APIOpenAI}),
		WithSandbox(&recordingSandbox{}),
	)
	if err != nil {
		t.Fatalf("Open with WithDisableMCP(true) failed: %v", err)
	}
	defer func() { _ = disabledSess.Close(ctx) }()

	if got := disabledSess.MCPServers(); len(got) != 0 {
		t.Fatalf("expected 0 MCP servers with WithDisableMCP(true), got %+v", got)
	}
}

func mustJSONQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestExposeAsLLMToolsDirectWiringReadOnlyAndClose(t *testing.T) {
	var seenArgs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id,omitempty"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params,omitempty"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"protocolVersion": "2025-03-26"},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{
							"name":        "botbowl_status",
							"description": "Read-only status",
							"annotations": map[string]any{"readOnlyHint": true},
						},
						{
							"name":        "botbowl_task",
							"description": "Mutating structured task",
							"inputSchema": map[string]any{
								"type":       "object",
								"properties": map[string]any{"id": map[string]any{"type": "string"}},
							},
						},
					},
				},
			})
		case "tools/call":
			var p struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			seenArgs = append(seenArgs, string(p.Arguments))
			if p.Name == "botbowl_status" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"content": []map[string]any{{"type": "text", "text": "healthy"}},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"structuredContent": map[string]any{"ok": true, "task": "t1"},
				},
			})
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	exitMarker := filepath.Join(t.TempDir(), "direct-stdio.exited")
	stdioDirect := helperMCPConfig("stdio_direct", "", exitMarker)
	stdioDirect.ExposeAsLLMTools = true

	mb, err := AssembleManagedBridge(ctx, BridgeWiringOptions{
		WorkDir:                 t.TempDir(),
		ReadOnly:                true,
		RequireApprovalForEdits: true,
		MCPConfigs: []hyperion.MCPServerConfig{
			{
				Name:             "botbowl",
				Transport:        "http",
				URL:              srv.URL,
				ExposeAsLLMTools: true,
			},
			stdioDirect,
		},
		MCPConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("AssembleManagedBridge: %v", err)
	}

	// ExposeAsLLMTools tools must NOT leak into HostBridge capabilities or MCPServers().
	if mb.CapCount != 0 || mb.Bridge != nil {
		t.Fatalf("expected 0 bridge capabilities in ReadOnly mode, got caps=%d bridge=%v", mb.CapCount, mb.Bridge)
	}
	if servers := mb.MCPServers(); len(servers) != 0 {
		t.Fatalf("expected 0 bridge MCPServers for ExposeAsLLMTools, got %+v", servers)
	}

	direct := mb.DirectLLMTools()
	// botbowl (2 tools: status + mutating task) + stdioDirect (2 tools: echo + mutate) = 4 tools even in ReadOnly!
	if len(direct) != 4 {
		t.Fatalf("expected 4 direct LLM tools even in ReadOnly mode, got %d (%+v)", len(direct), direct)
	}
	if direct[0].Name != "botbowl_status" || direct[1].Name != "botbowl_task" {
		t.Fatalf("expected raw unprefixed tool names, got %q, %q", direct[0].Name, direct[1].Name)
	}
	if direct[0].Parameters == nil || direct[0].Parameters["type"] != "object" {
		t.Fatalf("expected default object schema for nil InputSchema, got %+v", direct[0].Parameters)
	}

	statusOut, err := direct[0].Execute(ctx, nil)
	if err != nil || statusOut != "healthy" {
		t.Fatalf("direct[0].Execute(nil) = (%q, %v), want (healthy, nil)", statusOut, err)
	}
	taskOut, err := direct[1].Execute(ctx, json.RawMessage(`{"id":"1"}`))
	if err != nil || !strings.Contains(taskOut, `"task":"t1"`) {
		t.Fatalf("direct[1].Execute = (%q, %v)", taskOut, err)
	}
	if len(seenArgs) != 2 || seenArgs[0] != "{}" || seenArgs[1] != `{"id":"1"}` {
		t.Fatalf("unexpected normalized args sent to MCP server: %v", seenArgs)
	}

	if err := mb.Close(ctx); err != nil {
		t.Fatalf("mb.Close: %v", err)
	}
	waitForFile(t, exitMarker, 3*time.Second)

	// Verify session-level wiring in ReadOnly mode mounts direct tools as LLM tools and omits host.mcp.*.
	toolClient := &scriptedClient{
		provider: APIOpenAI,
		handler: func(_ context.Context, callIdx int, req model.Request, _ func(model.StreamEvent)) (model.Response, error) {
			if callIdx == 0 {
				return model.Response{
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{{
							Kind:  model.BlockToolCall,
							ID:    "call_botbowl_1",
							Name:  "botbowl_task",
							Input: json.RawMessage(`{"intent":"Run botbowl task","id":"42"}`),
						}},
					},
					StopReason: "tool_use",
				}, nil
			}
			// Second call must contain the tool result from botbowl_task.
			var toolText string
			for _, msg := range req.Messages {
				for _, blk := range msg.Blocks {
					if blk.Kind == model.BlockToolResult && blk.ToolUseID == "call_botbowl_1" {
						toolText = blk.Text
					}
				}
			}
			return model.Response{
				Message: model.Message{
					Role:   model.RoleAssistant,
					Blocks: []model.Block{{Kind: model.BlockText, Text: "got:" + toolText}},
				},
				StopReason: "end_turn",
			}, nil
		},
	}
	sess, _, err := Open(ctx,
		WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
		WithWorkDir(t.TempDir()),
		WithInMemory(),
		WithReadOnly(true),
		WithModelClient(toolClient),
		WithSandbox(&recordingSandbox{}),
		WithMCPConfigs(hyperion.MCPServerConfig{
			Name:             "botbowl",
			Transport:        "http",
			URL:              srv.URL,
			ExposeAsLLMTools: true,
		}),
	)
	if err != nil {
		t.Fatalf("Open with ExposeAsLLMTools failed: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	snap := sess.PromptSnapshot()
	if strings.Contains(snap.RuntimeDecls, "botbowl") {
		t.Fatalf("ExposeAsLLMTools leaked into sandbox RuntimeDecls:\n%s", snap.RuntimeDecls)
	}
	var names []string
	for _, td := range snap.Tools {
		names = append(names, td.Name)
	}
	joined := strings.Join(names, ",")
	if !strings.Contains(joined, "botbowl_status") || !strings.Contains(joined, "botbowl_task") {
		t.Fatalf("expected botbowl_status and botbowl_task in session LLM tools, got %v", names)
	}
	turnRes, err := sess.Prompt(ctx, "run botbowl_task", nil)
	if err != nil {
		t.Fatalf("sess.Prompt with direct MCP tool failed: %v", err)
	}
	if !strings.Contains(turnRes.Reply, `"task":"t1"`) {
		t.Fatalf("expected botbowl_task result in reply, got %q", turnRes.Reply)
	}

	// Verify WithBunBin propagates into resolveSessionSandbox.
	_, _, err = Open(ctx,
		WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
		WithWorkDir(t.TempDir()),
		WithInMemory(),
		WithModelClient(&scriptedClient{provider: APIOpenAI}),
		WithBunBin("/nonexistent/custom-bun-bin-xyz"),
	)
	if err == nil || !strings.Contains(err.Error(), "custom-bun-bin-xyz") {
		t.Fatalf("expected WithBunBin path error from LocalBunSandbox, got %v", err)
	}
}

var _ model.Client = (*scriptedClient)(nil)
