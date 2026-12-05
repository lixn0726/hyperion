package hyperion

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBridgeDynamicCapabilitiesMiddlewareAndConcurrency(t *testing.T) {
	ctx := context.Background()
	var middlewareOrder []string
	var orderMu sync.Mutex

	bridge, err := NewHostBridge([]Capability{
		{
			Namespace: "alpha",
			Name:      "read",
			Risk:      RiskReadOnly,
			Invoke: func(_ context.Context, raw json.RawMessage) (any, error) {
				return map[string]any{"raw": string(raw)}, nil
			},
		},
	}, func(_ context.Context, req ApprovalRequest) (bool, string) {
		// Re-entrant read inside approver must never deadlock against bridge.mu.
		if len(req.Capability) == 0 {
			return false, "missing capability"
		}
		return true, ""
	})
	if err != nil {
		t.Fatalf("NewHostBridge: %v", err)
	}
	defer bridge.Close(ctx)

	bridge.UseMiddleware(nil)
	bridge.UseMiddleware(func(callCtx context.Context, meta ApprovalRequest, next func(context.Context, json.RawMessage) (any, error)) (any, error) {
		// Re-entrant bridge.Capabilities() inside middleware must be lock-safe.
		_ = bridge.Capabilities()
		orderMu.Lock()
		middlewareOrder = append(middlewareOrder, "mw1:"+meta.Capability)
		orderMu.Unlock()

		rewritten := json.RawMessage(`{"injected":"mw1"}`)
		if len(bytes.TrimSpace(meta.Args)) > 2 {
			rewritten = meta.Args
		}
		return next(callCtx, rewritten)
	})
	bridge.UseMiddleware(func(callCtx context.Context, meta ApprovalRequest, next func(context.Context, json.RawMessage) (any, error)) (any, error) {
		orderMu.Lock()
		middlewareOrder = append(middlewareOrder, "mw2:"+string(meta.Args))
		orderMu.Unlock()
		return next(callCtx, meta.Args)
	})

	if err := bridge.RegisterCapability(Capability{
		Namespace: "alpha",
		Name:      "read",
		Risk:      RiskReadOnly,
	}); err == nil {
		t.Fatal("expected duplicate RegisterCapability error")
	}
	if err := bridge.RegisterCapability(Capability{
		Namespace: "call",
		Name:      "reserved",
	}); err == nil {
		t.Fatal("expected reserved call.* RegisterCapability error")
	}

	if err := bridge.RegisterCapability(Capability{
		Namespace: "beta",
		Name:      "mutate",
		Risk:      RiskMutating,
		Invoke: func(_ context.Context, raw json.RawMessage) (any, error) {
			return map[string]any{"received": json.RawMessage(raw)}, nil
		},
	}); err != nil {
		t.Fatalf("RegisterCapability(beta.mutate): %v", err)
	}

	tok, revoke := bridge.IssueStepToken(3, 4)
	defer revoke()

	status, body := postBridgeRPC(t, bridge.Addr(), "Bearer "+tok, "beta.mutate", map[string]any{})
	if status != http.StatusOK {
		t.Fatalf("expected 200 for dynamically registered capability, got %d (%v)", status, body)
	}
	orderMu.Lock()
	gotOrder := strings.Join(middlewareOrder, "|")
	orderMu.Unlock()
	if gotOrder != `mw1:beta.mutate|mw2:{"injected":"mw1"}` {
		t.Fatalf("unexpected middleware execution order/args: %s", gotOrder)
	}

	// Concurrent RegisterCapability, UseMiddleware, Capabilities(), and /rpc traffic under -race.
	var wg sync.WaitGroup
	for worker := 0; worker < 6; worker++ {
		wg.Add(2)
		go func(id int) {
			defer wg.Done()
			capName := fmt.Sprintf("dyn_%d", id)
			if regErr := bridge.RegisterCapability(Capability{
				Namespace: "dyn",
				Name:      capName,
				Risk:      RiskReadOnly,
				InputSchema: map[string]any{
					"type":       "object",
					"properties": map[string]any{"k": map[string]any{"type": "string"}},
				},
				Invoke: func(_ context.Context, _ json.RawMessage) (any, error) {
					return id, nil
				},
			}); regErr != nil {
				t.Errorf("RegisterCapability(%s): %v", capName, regErr)
			}
			bridge.UseMiddleware(func(c context.Context, _ ApprovalRequest, next func(context.Context, json.RawMessage) (any, error)) (any, error) {
				return next(c, json.RawMessage(`{}`))
			})
		}(worker)
		go func() {
			defer wg.Done()
			for iter := 0; iter < 15; iter++ {
				_ = bridge.Capabilities()
				code, _ := postBridgeRPC(t, bridge.Addr(), "Bearer "+tok, "alpha.read", map[string]any{"x": iter})
				if code != http.StatusOK {
					t.Errorf("concurrent alpha.read status = %d, want 200", code)
				}
			}
		}()
	}
	wg.Wait()
}

func TestBridgeDeepCloneInputSchemaAndRPCFramingHardening(t *testing.T) {
	ctx := context.Background()
	callerSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"nested": map[string]any{"type": "string"},
		},
		"required": []string{"nested"},
		"anyOf": []map[string]any{
			{"type": "string"},
		},
	}

	bridge, err := NewHostBridge([]Capability{
		{
			Namespace:   "schema",
			Name:        "check",
			Risk:        RiskReadOnly,
			InputSchema: callerSchema,
			Invoke: func(_ context.Context, _ json.RawMessage) (any, error) {
				return nil, errors.New("leaked step token " + "hbr_0123456789abcdef0123456789abcdef")
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("NewHostBridge: %v", err)
	}
	defer bridge.Close(ctx)

	// Mutate original caller map after NewHostBridge.
	callerSchema["properties"].(map[string]any)["nested"].(map[string]any)["type"] = "CORRUPTED_CALLER"
	callerSchema["required"].([]string)[0] = "CORRUPTED_REQ"

	// Mutate first Capabilities() snapshot deeply.
	snap1 := bridge.Capabilities()
	snap1[0].InputSchema["properties"].(map[string]any)["nested"].(map[string]any)["type"] = "CORRUPTED_SNAP"
	snap1[0].InputSchema["required"].([]string)[0] = "CORRUPTED_SNAP_REQ"
	snap1[0].InputSchema["anyOf"].([]map[string]any)[0]["type"] = "CORRUPTED_ANYOF"

	snap2 := bridge.Capabilities()
	if got := snap2[0].InputSchema["properties"].(map[string]any)["nested"].(map[string]any)["type"]; got != "string" {
		t.Fatalf("nested properties map mutated across Capabilities(): got %v", got)
	}
	if got := snap2[0].InputSchema["required"].([]string)[0]; got != "nested" {
		t.Fatalf("required slice mutated across Capabilities(): got %v", got)
	}
	if got := snap2[0].InputSchema["anyOf"].([]map[string]any)[0]["type"]; got != "string" {
		t.Fatalf("anyOf slice mutated across Capabilities(): got %v", got)
	}

	tok, revoke := bridge.IssueStepToken(1, 1)
	defer revoke()

	// Reject trailing non-whitespace JSON tokens after the RPC object.
	for _, rawBody := range []string{
		`{"capability":"schema.check"}{"capability":"evil"}`,
		`{"capability":"schema.check"} null`,
		`{"capability":"schema.check"} trailing`,
	} {
		req, _ := http.NewRequest(http.MethodPost, bridge.Addr(), strings.NewReader(rawBody))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, doErr := http.DefaultClient.Do(req)
		if doErr != nil {
			t.Fatalf("POST trailing JSON: %v", doErr)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("body %q: status = %d, want 400", rawBody, resp.StatusCode)
		}
	}

	// Verify hbr_ token redaction in bridge error responses and oversized header rejection (MaxHeaderBytes: 64 KiB).
	status, errPayload := postBridgeRPC(t, bridge.Addr(), "Bearer "+tok, "schema.check", map[string]any{})
	if status != http.StatusInternalServerError {
		t.Fatalf("expected 500 from failing invoke, got %d", status)
	}
	if errText, _ := errPayload["error"].(string); strings.Contains(errText, "hbr_") || !strings.Contains(errText, "[REDACTED]") {
		t.Fatalf("expected hbr_ token redacted in RPC error response, got %q", errText)
	}

	hugeReq, _ := http.NewRequest(http.MethodPost, bridge.Addr(), strings.NewReader(`{"capability":"schema.check"}`))
	hugeReq.Header.Set("Authorization", "Bearer "+tok)
	hugeReq.Header.Set("X-Oversized", strings.Repeat("a", 80<<10))
	hugeResp, err := http.DefaultClient.Do(hugeReq)
	if err != nil {
		t.Fatalf("POST oversized header: %v", err)
	}
	_ = hugeResp.Body.Close()
	if hugeResp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("oversized header status = %d, want 431", hugeResp.StatusCode)
	}
}

func TestMCPPaginationGuardsAndWorkingDir(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	customDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	cfgPath := filepath.Join(t.TempDir(), "mcp.json")
	cfgPayload := map[string]any{
		"mcpServers": map[string]any{
			"paged": map[string]any{
				"command": os.Args[0],
				"args":    []string{"-test.run=^TestMCPHardeningHelperProcess$"},
				"cwd":     customDir,
				"env": map[string]string{
					"GO_WANT_MCP_HARDENING_HELPER": "1",
					"MCP_HELPER_MODE":              "multipage",
				},
			},
		},
	}
	if writeErr := os.WriteFile(cfgPath, mustMarshalJSON(t, cfgPayload), 0o600); writeErr != nil {
		t.Fatalf("write mcp config: %v", writeErr)
	}

	loaded, err := LoadMCPConfigFile(cfgPath)
	if err != nil || len(loaded) != 1 || loaded[0].Dir != customDir {
		t.Fatalf("LoadMCPConfigFile = (%+v, %v), want Dir=%q", loaded, err, customDir)
	}

	client, err := ConnectMCPStdio(ctx, loaded[0])
	if err != nil {
		t.Fatalf("ConnectMCPStdio(multipage): %v", err)
	}
	defer client.Close()

	caps := client.Capabilities()
	if len(caps) != 3 {
		t.Fatalf("expected 3 tools across 3 pages, got %d (%+v)", len(caps), caps)
	}
	caps[0].InputSchema["properties"].(map[string]any)["x"].(map[string]any)["type"] = "MUTATED"
	if got := client.Capabilities()[0].InputSchema["properties"].(map[string]any)["x"].(map[string]any)["type"]; got != "string" {
		t.Fatalf("MCPClient.Capabilities() did not deep-clone InputSchema: got %v", got)
	}

	cwdCap := findCapability(t, caps, "mcp.paged.tool_page_3")
	cwdOut, err := cwdCap.Invoke(ctx, json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("invoke tool_page_3: %v", err)
	}
	resolvedGot, err := filepath.EvalSymlinks(fmt.Sprint(cwdOut))
	if err != nil || resolvedGot != customDir {
		t.Fatalf("MCP child cwd = %q (resolved %q, err %v), want %q", cwdOut, resolvedGot, err, customDir)
	}

	for _, mode := range []struct {
		envVal  string
		wantErr string
	}{
		{envVal: "cycle", wantErr: "repeated pagination cursor"},
		{envVal: "runaway", wantErr: "exceeded maximum pagination pages"},
	} {
		_, connErr := ConnectMCPStdio(ctx, MCPServerConfig{
			Name:    mode.envVal,
			Command: os.Args[0],
			Args:    []string{"-test.run=^TestMCPHardeningHelperProcess$"},
			Env: map[string]string{
				"GO_WANT_MCP_HARDENING_HELPER": "1",
				"MCP_HELPER_MODE":              mode.envVal,
			},
		})
		if connErr == nil || !strings.Contains(connErr.Error(), mode.wantErr) {
			t.Fatalf("mode %s: ConnectMCPStdio err = %v, want substring %q", mode.envVal, connErr, mode.wantErr)
		}
	}
}

func TestMCPHardeningHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_MCP_HARDENING_HELPER") != "1" {
		return
	}
	mode := os.Getenv("MCP_HELPER_MODE")
	scanner := bufio.NewScanner(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	pageSeq := 0

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var req struct {
			ID     json.RawMessage `json:"id,omitempty"`
			Method string          `json:"method"`
			Params struct {
				Cursor string `json:"cursor"`
			} `json:"params"`
		}
		if json.Unmarshal(line, &req) != nil || len(req.ID) == 0 || bytes.Equal(bytes.TrimSpace(req.ID), []byte("null")) {
			continue
		}

		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": mcpProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "paged-mcp", "version": "0.1.0"},
			}
		case "tools/list":
			pageSeq++
			result = buildHardeningToolsPage(mode, req.Params.Cursor, pageSeq)
		case "tools/call":
			wd, _ := os.Getwd()
			result = map[string]any{
				"content": []map[string]any{{"type": "text", "text": wd}},
			}
		}
		_ = enc.Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  result,
		})
	}
	os.Exit(0)
}

func buildHardeningToolsPage(mode, cursor string, pageSeq int) map[string]any {
	makeTool := func(name string) map[string]any {
		return map[string]any{
			"name": name,
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{"x": map[string]any{"type": "string"}},
			},
			"annotations": map[string]any{"readOnlyHint": true},
		}
	}
	switch mode {
	case "cycle":
		if cursor == "" {
			return map[string]any{"tools": []any{makeTool("t1")}, "nextCursor": "cur-a"}
		}
		return map[string]any{"tools": []any{makeTool("t2")}, "nextCursor": "cur-a"}
	case "runaway":
		return map[string]any{
			"tools":      []any{makeTool(fmt.Sprintf("t_%d", pageSeq))},
			"nextCursor": fmt.Sprintf("cur_%d", pageSeq),
		}
	default:
		switch cursor {
		case "":
			return map[string]any{"tools": []any{makeTool("tool_page_1")}, "nextCursor": "p2"}
		case "p2":
			return map[string]any{"tools": []any{makeTool("tool_page_2")}, "nextCursor": "p3"}
		default:
			return map[string]any{"tools": []any{makeTool("tool_page_3")}}
		}
	}
}

func TestBunSandboxPostCloseReturnsErrSandboxClosedWithoutTempLeak(t *testing.T) {
	sb, err := NewLocalBunSandbox("")
	if err != nil {
		t.Skipf("bun unavailable: %v", err)
	}

	ctx := context.Background()
	res, err := sb.Exec(ctx, ExecRequest{
		Code:        `console.log(globalThis.__preloaded);`,
		PreludeCode: `globalThis.__preloaded = "ready";`,
	}, nil)
	if err != nil || res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "ready" {
		t.Fatalf("initial Exec = (%+v, %v)", res, err)
	}

	sb.mu.Lock()
	createdPreludeDir := sb.preludeDir
	sb.mu.Unlock()
	if createdPreludeDir == "" {
		t.Fatal("expected materialized preludeDir before Close")
	}

	if closeErr := sb.Close(ctx); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
	if _, statErr := os.Stat(createdPreludeDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected preludeDir %q removed on Close, statErr=%v", createdPreludeDir, statErr)
	}

	for _, prelude := range []string{"", `globalThis.__afterClose = 1;`} {
		_, execErr := sb.Exec(ctx, ExecRequest{
			Code:        `console.log("should-not-run");`,
			PreludeCode: prelude,
		}, nil)
		if !errors.Is(execErr, ErrSandboxClosed) {
			t.Fatalf("post-Close Exec(prelude=%q) = %v, want ErrSandboxClosed", prelude, execErr)
		}
	}

	sb.mu.Lock()
	afterCloseDir := sb.preludeDir
	sb.mu.Unlock()
	if afterCloseDir != "" {
		t.Fatalf("leaked post-Close preludeDir %q", afterCloseDir)
	}
}
