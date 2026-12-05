package hyperion

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMCPHTTPTransportJSONSSEAndSessionLifecycle(t *testing.T) {
	var (
		mu             sync.Mutex
		sawInitialized bool
		sawSessionIDs  []string
		sawDelete      bool
		sawCustomHdr   string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			mu.Lock()
			sawDelete = r.Header.Get("Mcp-Session-Id") == "sess-http-42"
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		mu.Lock()
		if sid := r.Header.Get("Mcp-Session-Id"); sid != "" {
			sawSessionIDs = append(sawSessionIDs, sid)
		}
		sawCustomHdr = r.Header.Get("X-Custom-MCP")
		mu.Unlock()

		var req struct {
			ID     json.RawMessage `json:"id,omitempty"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		w.Header().Set("Mcp-Session-Id", "sess-http-42")
		if req.Method == "notifications/initialized" {
			mu.Lock()
			sawInitialized = true
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			return
		}

		switch req.Method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": mcpHTTPProtocolVersion,
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]any{"name": "http-test", "version": "1.0.0"},
				},
			})
		case "tools/list":
			var params struct {
				Cursor string `json:"cursor"`
			}
			_ = json.Unmarshal(req.Params, &params)
			w.Header().Set("Content-Type", "application/json")
			if params.Cursor == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"tools": []map[string]any{{
							"name":        "alpha_read",
							"description": "Read via HTTP JSON",
							"inputSchema": map[string]any{
								"type":       "object",
								"properties": map[string]any{"q": map[string]any{"type": "string"}},
								"required":   []string{"q"},
							},
							"annotations": map[string]any{"readOnlyHint": true},
						}},
						"nextCursor": "page-2",
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{{
						"name":        "beta_sse",
						"description": "Call via SSE stream",
						"inputSchema": map[string]any{
							"type":       "object",
							"properties": map[string]any{"val": map[string]any{"type": "string"}},
						},
					}},
				},
			})
		case "tools/call":
			var params struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &params)
			if params.Name == "beta_sse" {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, ": keepalive comment\n\n")
				payload, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"content": []map[string]any{{"type": "text", "text": "sse:" + string(params.Arguments)}},
					},
				})
				_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", payload)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "json:" + string(params.Arguments)}},
				},
			})
		default:
			http.Error(w, "unknown method", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := ConnectMCP(ctx, MCPServerConfig{
		Name:    "remote",
		URL:     srv.URL,
		Headers: map[string]string{"X-Custom-MCP": "ok"},
	})
	if err != nil {
		t.Fatalf("ConnectMCP(http) failed: %v", err)
	}

	caps := client.Capabilities()
	if len(caps) != 2 {
		t.Fatalf("expected 2 capabilities, got %d (%+v)", len(caps), caps)
	}
	if caps[0].FullName() != "mcp.remote.alpha_read" || caps[0].Risk != RiskReadOnly {
		t.Fatalf("unexpected cap[0]: %+v", caps[0])
	}
	if caps[1].FullName() != "mcp.remote.beta_sse" || caps[1].Risk != RiskMutating {
		t.Fatalf("unexpected cap[1]: %+v", caps[1])
	}

	outJSON, err := caps[0].Invoke(ctx, json.RawMessage(`{"q":"hello"}`))
	if err != nil || outJSON != `json:{"q":"hello"}` {
		t.Fatalf("json tool invoke = (%v, %v)", outJSON, err)
	}
	outSSE, err := caps[1].Invoke(ctx, json.RawMessage(`{"val":"stream"}`))
	if err != nil || outSSE != `sse:{"val":"stream"}` {
		t.Fatalf("sse tool invoke = (%v, %v)", outSSE, err)
	}

	infos := client.ServerInfos()
	if len(infos) != 1 || infos[0].Transport != "http" || infos[0].Endpoint != srv.URL || len(infos[0].Tools) != 2 {
		t.Fatalf("unexpected ServerInfos: %+v", infos)
	}

	if err := client.Close(); err != nil {
		t.Fatalf("client.Close failed: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("idempotent client.Close failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !sawInitialized || !sawDelete || sawCustomHdr != "ok" || len(sawSessionIDs) < 3 {
		t.Fatalf("unexpected HTTP lifecycle: init=%v delete=%v hdr=%q sids=%v", sawInitialized, sawDelete, sawCustomHdr, sawSessionIDs)
	}
}

func TestMCPHTTPTransportErrorsAndPaginationGuards(t *testing.T) {
	t.Run("http_error_scrubs_secrets", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprint(w, "rejected Bearer topsecret_token_123456 and sk-ant-secretkey123456")
		}))
		defer srv.Close()

		_, err := ConnectMCPHTTP(context.Background(), MCPServerConfig{Name: "bad", URL: srv.URL})
		if err == nil {
			t.Fatal("expected HTTP 401 error")
		}
		if strings.Contains(err.Error(), "topsecret_token") || strings.Contains(err.Error(), "sk-ant-") || !strings.Contains(err.Error(), "[REDACTED]") {
			t.Fatalf("expected secrets redacted in HTTP error, got: %v", err)
		}
	})

	t.Run("pagination_cycle_and_runaway", func(t *testing.T) {
		for _, mode := range []struct {
			name    string
			wantErr string
		}{
			{name: "cycle", wantErr: "repeated pagination cursor"},
			{name: "runaway", wantErr: "exceeded maximum pagination pages"},
		} {
			pageSeq := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					ID     json.RawMessage `json:"id,omitempty"`
					Method string          `json:"method"`
					Params struct {
						Cursor string `json:"cursor"`
					} `json:"params"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				if req.Method == "notifications/initialized" {
					w.WriteHeader(http.StatusAccepted)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if req.Method == "initialize" {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result":  map[string]any{"protocolVersion": mcpHTTPProtocolVersion},
					})
					return
				}
				pageSeq++
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  buildHardeningToolsPage(mode.name, req.Params.Cursor, pageSeq),
				})
			}))

			_, err := ConnectMCPHTTP(context.Background(), MCPServerConfig{Name: mode.name, URL: srv.URL})
			srv.Close()
			if err == nil || !strings.Contains(err.Error(), mode.wantErr) {
				t.Fatalf("mode %s: got err=%v, want %q", mode.name, err, mode.wantErr)
			}
		}
	})
}

func TestLoadMCPConfigFileAndParseMCPFlagSpecUnified(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "mcp.json")
	raw := `{
  "mcpServers": {
    "local": { "command": "node", "args": ["srv.js"], "env": {"K": "V"} },
    "disabled_one": { "command": "echo", "disabled": true },
    "disabled_two": { "url": "https://example.com/mcp", "enabled": false },
    "magpie_hub": { "type": "http", "url": "http://127.0.0.1:3425/mcp/magpie/hub", "headers": {"Authorization": "Bearer abc123456"} },
    "remote": { "url": "https://api.example.com/mcp" }
  }
}`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatalf("write mcp.json: %v", err)
	}

	cfgs, err := LoadMCPConfigFile(cfgPath)
	if err != nil {
		t.Fatalf("LoadMCPConfigFile: %v", err)
	}
	if len(cfgs) != 3 {
		t.Fatalf("expected 3 enabled configs, got %d (%+v)", len(cfgs), cfgs)
	}
	if cfgs[0].Name != "local" || cfgs[0].Transport != "stdio" {
		t.Fatalf("unexpected local config: %+v", cfgs[0])
	}
	if cfgs[1].Name != "magpie_hub" || cfgs[1].Transport != "http" || !cfgs[1].DeriveServerFromToolPrefix || len(cfgs[1].ExcludeTools) != 4 {
		t.Fatalf("expected Magpie Hub auto defaults, got: %+v", cfgs[1])
	}
	if cfgs[2].Name != "remote" || cfgs[2].Transport != "http" || cfgs[2].DeriveServerFromToolPrefix {
		t.Fatalf("unexpected remote config: %+v", cfgs[2])
	}

	httpFlag, err := ParseMCPFlagSpec("hub=http://127.0.0.1:3425/mcp/magpie/hub/claude")
	if err != nil {
		t.Fatalf("ParseMCPFlagSpec(http): %v", err)
	}
	if httpFlag.Transport != "http" || !httpFlag.DeriveServerFromToolPrefix || len(httpFlag.ExcludeTools) != 4 {
		t.Fatalf("unexpected ParseMCPFlagSpec(http): %+v", httpFlag)
	}

	stdioFlag, err := ParseMCPFlagSpec("fs=npx -y @mcp/fs /tmp")
	if err != nil {
		t.Fatalf("ParseMCPFlagSpec(stdio): %v", err)
	}
	if stdioFlag.Transport != "stdio" || stdioFlag.Command != "npx" || len(stdioFlag.Args) != 3 {
		t.Fatalf("unexpected ParseMCPFlagSpec(stdio): %+v", stdioFlag)
	}
}

func TestMagpieHubPrefixSplittingAndMetaToolExclusion(t *testing.T) {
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
				"result":  map[string]any{"protocolVersion": mcpHTTPProtocolVersion},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{"name": "run_code", "description": "nested code"},
						{"name": "find_tools", "description": "nested find"},
						{"name": "call_tool", "description": "nested call"},
						{"name": "get_skill", "description": "nested skill"},
						{
							"name":        "context7__query-docs",
							"description": "Query docs",
							"annotations": map[string]any{"readOnlyHint": true},
						},
						{
							"name":        "github__create_issue",
							"description": "Create issue",
						},
					},
				},
			})
		case "tools/call":
			var params struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(req.Params, &params)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "called:" + params.Name}},
				},
			})
		}
	}))
	defer srv.Close()

	cfg, err := ParseMCPFlagSpec("magpie=" + srv.URL + "/mcp/magpie/hub")
	if err != nil {
		t.Fatalf("ParseMCPFlagSpec: %v", err)
	}
	client, err := ConnectMCP(context.Background(), cfg)
	if err != nil {
		t.Fatalf("ConnectMCP: %v", err)
	}
	defer client.Close()

	caps := client.Capabilities()
	if len(caps) != 2 {
		t.Fatalf("expected 2 non-meta capabilities, got %d (%+v)", len(caps), caps)
	}
	if caps[0].FullName() != "mcp.context7.query_docs" || caps[0].Risk != RiskReadOnly {
		t.Fatalf("unexpected cap[0]: %+v", caps[0])
	}
	if caps[1].FullName() != "mcp.github.create_issue" || caps[1].Risk != RiskMutating {
		t.Fatalf("unexpected cap[1]: %+v", caps[1])
	}

	// Verify underlying invocation still passes the original wire name (<server>__<tool>).
	res, err := caps[0].Invoke(context.Background(), json.RawMessage(`{}`))
	if err != nil || res != "called:context7__query-docs" {
		t.Fatalf("unexpected wire invocation result: (%v, %v)", res, err)
	}

	infos := client.ServerInfos()
	if len(infos) != 2 || infos[0].Name != "context7" || infos[1].Name != "github" {
		t.Fatalf("unexpected split ServerInfos: %+v", infos)
	}
}

func TestLazyMCPDeclsStayCompactWhilePreservingNonMCPDecls(t *testing.T) {
	caps := append([]Capability{}, WorkspaceCapabilities(t.TempDir())...)
	for i := 0; i < 75; i++ {
		srv := fmt.Sprintf("srv%02d", i/15)
		caps = append(caps, Capability{
			Namespace:   "mcp." + srv,
			Name:        fmt.Sprintf("tool_%02d", i),
			Description: strings.Repeat("Very verbose MCP tool description with examples and caveats. ", 8),
			Risk:        RiskReadOnly,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":   map[string]any{"type": "string"},
					"filters": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"limit":   map[string]any{"type": "integer"},
				},
				"required": []string{"query"},
			},
		})
	}

	decls := GenerateSDKDecls(caps)
	if len(decls) >= 4096 {
		t.Fatalf("expected lazy SDKDecls < 4 KiB for 75 verbose MCP tools, got %d bytes:\n%s", len(decls), decls)
	}
	// Non-MCP workspace capabilities must keep full TypeScript signatures.
	if !strings.Contains(decls, "workspace: {") || !strings.Contains(decls, "read_file(args: { path: string })") {
		t.Fatalf("expected full workspace TS decls preserved, got:\n%s", decls)
	}
	// MCP schemas & descriptions must NOT be dumped into static decls.
	if strings.Contains(decls, "Very verbose MCP tool description") || strings.Contains(decls, "filters?: string[]") {
		t.Fatalf("MCP tool descriptions/schemas leaked into static SDKDecls:\n%s", decls)
	}
	if !strings.Contains(decls, "describe(") || !strings.Contains(decls, "// - srv00 (15):") {
		t.Fatalf("expected compact lazy MCP catalog in SDKDecls, got:\n%s", decls)
	}
}

func TestDescribeMCPCapabilitiesAndHostBridgeVirtualDescribe(t *testing.T) {
	caps := []Capability{
		{
			Namespace:   "workspace",
			Name:        "read_file",
			Description: "Read file",
			Risk:        RiskReadOnly,
		},
		{
			Namespace:   "mcp.context7",
			Name:        "query_docs",
			Description: "Retrieve library documentation for a resolved library ID",
			Risk:        RiskReadOnly,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"libraryId": map[string]any{"type": "string"},
					"query":     map[string]any{"type": "string"},
				},
				"required": []string{"libraryId", "query"},
			},
		},
		{
			Namespace:   "mcp.github",
			Name:        "create_issue",
			Description: "Open a new issue in a GitHub repository",
			Risk:        RiskMutating,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"title": map[string]any{"type": "string"},
				},
				"required": []string{"title"},
			},
		},
	}

	// 1. Empty -> catalog mode (no inputSchema)
	catAny, err := describeMCPCapabilities(caps, nil)
	if err != nil {
		t.Fatalf("describe(empty): %v", err)
	}
	catJSON, _ := json.Marshal(catAny)
	if !strings.Contains(string(catJSON), `"mode":"catalog"`) || strings.Contains(string(catJSON), "inputSchema") {
		t.Fatalf("unexpected catalog result: %s", catJSON)
	}

	// 2. Exact tool -> detail mode (with signature & inputSchema)
	detAny, err := describeMCPCapabilities(caps, json.RawMessage(`"mcp.context7.query_docs"`))
	if err != nil {
		t.Fatalf("describe(exact): %v", err)
	}
	detJSON, _ := json.Marshal(detAny)
	if !strings.Contains(string(detJSON), `"mode":"detail"`) || !strings.Contains(string(detJSON), `"libraryId"`) {
		t.Fatalf("unexpected detail result: %s", detJSON)
	}

	// 3. Server match -> server mode
	srvAny, err := describeMCPCapabilities(caps, json.RawMessage(`"github"`))
	if err != nil {
		t.Fatalf("describe(server): %v", err)
	}
	srvJSON, _ := json.Marshal(srvAny)
	if !strings.Contains(string(srvJSON), `"mode":"server"`) || !strings.Contains(string(srvJSON), `"create_issue"`) {
		t.Fatalf("unexpected server result: %s", srvJSON)
	}

	// 4. Keyword search -> search mode
	searchAny, err := describeMCPCapabilities(caps, json.RawMessage(`{"query":"documentation"}`))
	if err != nil {
		t.Fatalf("describe(search): %v", err)
	}
	searchJSON, _ := json.Marshal(searchAny)
	if !strings.Contains(string(searchJSON), `"mode":"search"`) || !strings.Contains(string(searchJSON), `"mcp.context7.query_docs"`) {
		t.Fatalf("unexpected search result: %s", searchJSON)
	}

	// HostBridge serves mcp.describe virtually as RiskReadOnly without altering Capabilities() count.
	approverCalled := false
	bridge, err := NewHostBridge(caps, func(_ context.Context, _ ApprovalRequest) (bool, string) {
		approverCalled = true
		return false, "should not be called for read-only mcp.describe"
	})
	if err != nil {
		t.Fatalf("NewHostBridge: %v", err)
	}
	defer bridge.Close(context.Background())

	if got := len(bridge.Capabilities()); got != 3 {
		t.Fatalf("expected Capabilities() len unchanged at 3, got %d", got)
	}

	tok, revoke := bridge.IssueStepToken(1, 1)
	defer revoke()
	status, resp := postBridgeRPC(t, bridge.Addr(), "Bearer "+tok, "mcp.describe", map[string]any{"query": "github"})
	if status != http.StatusOK || approverCalled {
		t.Fatalf("expected 200 auto-approved mcp.describe without calling approver, got status=%d approverCalled=%v resp=%v", status, approverCalled, resp)
	}
}

func TestMCPConfigExposeAsLLMToolsAndCallTimeoutSec(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "mcp.json")
	raw := `{
  "mcpServers": {
    "botbowl": {
      "type": "http",
      "url": "https://botbowl.example.com/mcp",
      "exposeAsLLMTools": true,
      "callTimeoutSec": 300
    }
  }
}`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatalf("write mcp.json: %v", err)
	}

	cfgs, err := LoadMCPConfigFile(cfgPath)
	if err != nil {
		t.Fatalf("LoadMCPConfigFile: %v", err)
	}
	if len(cfgs) != 1 || !cfgs[0].ExposeAsLLMTools || cfgs[0].CallTimeoutSec != 300 {
		t.Fatalf("expected ExposeAsLLMTools=true and CallTimeoutSec=300, got %+v", cfgs)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id,omitempty"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if req.Method == "tools/call" {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(3 * time.Second):
			}
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"protocolVersion": mcpHTTPProtocolVersion},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{{"name": "slow_op", "description": "Slow op"}},
				},
			})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": "done"}}},
			})
		}
	}))
	defer srv.Close()

	// Even with a 10s parent deadline, CallTimeoutSec=1 must bound tools/call to ~1s.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := ConnectMCP(ctx, MCPServerConfig{
		Name:             "botbowl",
		URL:              srv.URL,
		ExposeAsLLMTools: true,
		CallTimeoutSec:   1,
	})
	if err != nil {
		t.Fatalf("ConnectMCP: %v", err)
	}
	defer client.Close()

	gotCfg := client.Config()
	if !gotCfg.ExposeAsLLMTools || gotCfg.CallTimeoutSec != 1 {
		t.Fatalf("MCPClient.Config() lost new fields: %+v", gotCfg)
	}

	start := time.Now()
	_, err = client.Capabilities()[0].Invoke(ctx, json.RawMessage(`{}`))
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected CallTimeoutSec=1 to time out slow tools/call")
	}
	if elapsed > 2500*time.Millisecond {
		t.Fatalf("expected timeout near 1s, took %s", elapsed)
	}
}
