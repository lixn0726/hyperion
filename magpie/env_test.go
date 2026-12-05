package magpie

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hyperion"
	"hyperion/sdk"
)

func TestLoadEndToEndWiringWithHyperionSDK(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	workDir := t.TempDir()

	writeSkill(t, filepath.Join(workDir, ".hyperion", "skills", "deploy-check"), `---
name: deploy-check
description: Verify deployment manifests before rollout
---
# Deploy Check
Run checklist step by step.
`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"data": [
					{
						"id": "codex/gpt-6.2-sol",
						"owned_by": "codex",
						"magpie_label": "GPT-6.2 Sol · ChatGPT",
						"context_window": 256000,
						"native_endpoints": ["/v1/responses"],
						"reasoning": true,
						"reasoning_levels": ["low", "medium", "high"]
					},
					{
						"id": "devin/claude-opus-5-5",
						"owned_by": "devin",
						"native_endpoints": ["/v1/messages"],
						"reasoning": true,
						"reasoning_levels": ["high"]
					}
				]
			}`))
		case "/mcp/magpie/hub":
			t.Errorf("unexpected request to MCP hub: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	env, diags, err := Load(context.Background(), LoadOptions{
		WorkDir:     workDir,
		GatewayAddr: srv.URL,
	})
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	defer func() { _ = env.Close() }()
	if len(diags) != 0 {
		t.Fatalf("unexpected diagnostics: %+v", diags)
	}

	// Verify env wires directly into sdk.CreateServices and NewResourcesExtension stays compact.
	svc, err := sdk.CreateServices(context.Background(),
		sdk.WithWorkDir(workDir),
		sdk.WithHomeDir(homeDir),
		sdk.WithModelRuntime(env.ModelRuntime),
		sdk.WithResourceLoader(env.ResourceLoader),
		sdk.WithSettingsStore(sdk.NewInMemorySettingsStore(sdk.Settings{})),
	)
	if err != nil {
		t.Fatalf("sdk.CreateServices failed: %v", err)
	}
	if len(svc.Resources.SystemPromptSections) != 0 {
		t.Fatalf("expected svc.Resources.SystemPromptSections empty, got %d", len(svc.Resources.SystemPromptSections))
	}
	if len(svc.Resources.Skills) != len(env.Skills) {
		t.Fatalf("expected %d svc.Resources.Skills, got %d", len(env.Skills), len(svc.Resources.Skills))
	}
	for i, doc := range svc.Resources.Skills {
		if doc.Content != "" || doc.InlineInSystemPrompt || doc.Path == "" {
			t.Fatalf("expected metadata-only SkillDoc at index %d, got %+v", i, doc)
		}
	}
	ext := sdk.NewResourcesExtension(svc.Resources)
	contributor, ok := ext.(hyperion.PromptContributor)
	if !ok {
		t.Fatal("NewResourcesExtension did not implement PromptContributor")
	}
	promptSec := contributor.SystemPromptSection()
	if !strings.Contains(promptSec, "<available_skills>") || !strings.Contains(promptSec, "deploy-check") {
		t.Fatalf("unexpected system prompt section:\n%s", promptSec)
	}
	if strings.Contains(promptSec, "Run checklist step by step.") {
		t.Fatalf("skill body leaked into system prompt section")
	}
}

func TestLiveMagpieSmoke(t *testing.T) {
	if os.Getenv("HYPERION_MAGPIE_LIVE_TEST") == "" {
		t.Skip("set HYPERION_MAGPIE_LIVE_TEST=1 to run against live local Magpie")
	}

	env, diags, err := Load(context.Background(), LoadOptions{
		WorkDir: ".",
	})
	if err != nil {
		t.Fatalf("live Load failed: %v", err)
	}
	defer func() { _ = env.Close() }()

	t.Logf("gateway=%s models=%d default=%q skills=%d diags=%d",
		env.GatewayAddr, len(env.Models), env.DefaultModel, len(env.Skills), len(diags))
	for _, d := range diags {
		t.Logf("diag [%s] %s: %s", d.Severity, d.Source, d.Message)
	}

	if len(env.Models) == 0 {
		t.Fatal("expected active models from live Magpie")
	}
	if env.DefaultModel == "" {
		t.Fatal("expected validated DefaultModel")
	}
	if len(env.Skills) == 0 {
		t.Fatal("expected discovered local skills")
	}

	// Verify every discovered skill has non-empty name and valid compact index.
	res, err := env.ResourceLoader.Load(context.Background(), ".")
	if err != nil {
		t.Fatalf("ResourceLoader.Load failed: %v", err)
	}
	if len(res.SystemPromptSections) != 0 {
		t.Fatalf("expected 0 SystemPromptSections, got %d", len(res.SystemPromptSections))
	}
	if len(res.Skills) != len(env.Skills) {
		t.Fatalf("expected %d LoadedResources.Skills, got %d", len(env.Skills), len(res.Skills))
	}
	for i, doc := range res.Skills {
		if doc.Content != "" || doc.InlineInSystemPrompt || doc.Path == "" {
			t.Fatalf("expected metadata-only SkillDoc at index %d, got %+v", i, doc)
		}
	}
	ext := sdk.NewResourcesExtension(res)
	contributor, ok := ext.(hyperion.PromptContributor)
	if !ok {
		t.Fatal("NewResourcesExtension did not implement PromptContributor")
	}
	index := contributor.SystemPromptSection()
	if !strings.HasPrefix(index, "<available_skills>") || !strings.HasSuffix(index, "</available_skills>") {
		t.Fatalf("unexpected compact skill index envelope:\n%s", index)
	}
	t.Logf("compact <available_skills> index size: %d bytes for %d skills", len(index), len(env.Skills))

	// Check for any skills with unexpectedly empty description (informational).
	emptyDesc := 0
	for _, s := range env.Skills {
		if s.Description == "" {
			emptyDesc++
			t.Logf("empty description skill: %s (%s)", s.Name, s.Path)
		}
	}
	t.Logf("skills with empty description: %d", emptyDesc)
}

func TestMagpieHubMCPCompatDisableAndGracefulFallback(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	workDir := t.TempDir()

	modelsPayload := `{"data":[{"id":"codex/gpt-6.2-sol","owned_by":"codex","native_endpoints":["/v1/responses"]}]}`

	t.Run("disable_mcp_omits_hub_config", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/models" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(modelsPayload))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		env, _, err := Load(context.Background(), LoadOptions{
			WorkDir:     workDir,
			GatewayAddr: srv.URL,
			DisableMCP:  true,
		})
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		res, err := env.ResourceLoader.Load(context.Background(), workDir)
		if err != nil {
			t.Fatalf("ResourceLoader.Load failed: %v", err)
		}
		if len(res.MCPServers) != 0 {
			t.Fatalf("expected 0 MCPServers when DisableMCP=true, got %+v", res.MCPServers)
		}
		if len(env.MCPServers) != 0 {
			t.Fatalf("expected 0 env.MCPServers when DisableMCP=true, got %+v", env.MCPServers)
		}
	})

	t.Run("hub_mcp_splits_namespaces_excludes_meta_and_stays_lazy", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(modelsPayload))
			case "/mcp/magpie/hub":
				var req struct {
					ID     json.RawMessage `json:"id,omitempty"`
					Method string          `json:"method"`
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
						"result":  map[string]any{"protocolVersion": "2025-03-26"},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"tools": []map[string]any{
							{"name": "run_code", "description": "nested"},
							{"name": "find_tools", "description": "nested"},
							{"name": "context7__query-docs", "description": "Query library docs", "annotations": map[string]any{"readOnlyHint": true}},
						},
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		env, _, err := Load(context.Background(), LoadOptions{
			WorkDir:     workDir,
			GatewayAddr: srv.URL,
		})
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		res, err := env.ResourceLoader.Load(context.Background(), workDir)
		if err != nil {
			t.Fatalf("ResourceLoader.Load failed: %v", err)
		}
		if len(res.MCPServers) != 1 || !res.MCPServers[0].SkipOnConnectError || !res.MCPServers[0].DeriveServerFromToolPrefix {
			t.Fatalf("unexpected Hub MCP config: %+v", res.MCPServers)
		}
		if len(env.MCPServers) != 1 || !env.MCPServers[0].SkipOnConnectError || !env.MCPServers[0].DeriveServerFromToolPrefix || !strings.HasSuffix(env.MCPServers[0].URL, "/mcp/magpie/hub") {
			t.Fatalf("unexpected env.MCPServers Hub MCP config: %+v", env.MCPServers)
		}

		mb, err := sdk.AssembleManagedBridge(context.Background(), sdk.BridgeWiringOptions{
			WorkDir:    workDir,
			MCPConfigs: res.MCPServers,
		})
		if err != nil {
			t.Fatalf("AssembleManagedBridge failed: %v", err)
		}
		defer func() { _ = mb.Close(context.Background()) }()

		servers := mb.MCPServers()
		if len(servers) != 1 || servers[0].Name != "context7" || len(servers[0].Tools) != 1 || servers[0].Tools[0] != "query_docs" {
			t.Fatalf("expected split context7 server without meta-tools, got %+v", servers)
		}
		decls := hyperion.GenerateSDKDecls(mb.Bridge.Capabilities())
		if strings.Contains(decls, "run_code") || strings.Contains(decls, "Query library docs") || !strings.Contains(decls, "describe(") {
			t.Fatalf("expected compact lazy decls without run_code/descriptions, got:\n%s", decls)
		}
	})

	t.Run("hub_404_degrades_gracefully_with_warning", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/models" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(modelsPayload))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		env, _, err := Load(context.Background(), LoadOptions{
			WorkDir:     workDir,
			GatewayAddr: srv.URL,
		})
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		res, _ := env.ResourceLoader.Load(context.Background(), workDir)
		mb, err := sdk.AssembleManagedBridge(context.Background(), sdk.BridgeWiringOptions{
			WorkDir:    workDir,
			MCPConfigs: res.MCPServers,
		})
		if err != nil {
			t.Fatalf("expected graceful non-fatal fallback on 404 hub, got err: %v", err)
		}
		defer func() { _ = mb.Close(context.Background()) }()

		if len(mb.Diagnostics) != 1 || mb.Diagnostics[0].Severity != sdk.SeverityWarning {
			t.Fatalf("expected 1 warning diagnostic for unreachable hub, got %+v", mb.Diagnostics)
		}
	})
}
