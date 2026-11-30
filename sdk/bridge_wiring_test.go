package sdk

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hydrion"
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

func helperMCPConfig(name, mode, exitMarker string) hydrion.MCPServerConfig {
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
	return hydrion.MCPServerConfig{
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
	explicit := []hydrion.Capability{
		{Namespace: "ext", Name: "read", Risk: hydrion.RiskReadOnly},
		{Namespace: "ext", Name: "write", Risk: hydrion.RiskMutating},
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
		if _, err := ConnectMCPClients(ctx, []hydrion.MCPServerConfig{helperMCPConfig("s1", "", "")}, time.Second); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})

	t.Run("partial connect failure rolls back earlier MCP server", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "first.exited")
		configs := []hydrion.MCPServerConfig{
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
			Approver: func(_ context.Context, req hydrion.ApprovalRequest) (bool, string) {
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
		_, err = mb.Bridge.RunAuthorizedTool(ctx, 1, 1, "workspace.edit_file", hydrion.RiskMutating, json.RawMessage(`{"path":"a.go"}`), func(context.Context) (any, error) {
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
			MCPConfigs: []hydrion.MCPServerConfig{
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
			Capabilities: []hydrion.Capability{
				{Namespace: "dup", Name: "op", Risk: hydrion.RiskReadOnly},
				{Namespace: "dup", Name: "op", Risk: hydrion.RiskReadOnly},
			},
			MCPConfigs:        []hydrion.MCPServerConfig{helperMCPConfig("demo", "", marker)},
			MCPConnectTimeout: 5 * time.Second,
		})
		if err == nil || !strings.Contains(err.Error(), "duplicate capability") {
			t.Fatalf("expected duplicate capability error, got %v", err)
		}
		waitForFile(t, marker, 3*time.Second)
	})
}
