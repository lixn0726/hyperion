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
	"time"

	"hyperion/sdk"
)

func TestLoadGatewayModelsAndRouting(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)

	workDir := t.TempDir()
	configDir := filepath.Join(homeDir, ".config", "magpie")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"data": []map[string]any{
				{
					"id":               "devin/claude-opus-5-5",
					"owned_by":         "devin",
					"display_name":     "Claude Opus 5.5",
					"magpie_label":     "Claude Opus 5.5 · Devin",
					"context_window":   200000,
					"native_endpoints": []string{"/v1/messages"},
					"reasoning":        true,
					"reasoning_levels": []string{"low", "medium", "high"},
				},
				{
					"id":               "codex/gpt-6.2-sol",
					"owned_by":         "codex",
					"display_name":     "GPT-6.2 Sol",
					"magpie_label":     "GPT-6.2 Sol · ChatGPT",
					"context_window":   256000,
					"native_endpoints": []string{"/v1/responses"},
					"reasoning":        true,
					"reasoning_levels": []string{"low", "medium"},
				},
				{
					"id":               "huanling-gpt-daily/gpt-6.2-astra",
					"owned_by":         "huanling-gpt-daily",
					"display_name":     "GPT-6.2 Astra",
					"context_length":   922000,
					"native_endpoints": []string{"/v1/chat/completions"},
					"reasoning":        true,
					"reasoning_levels": []string{"minimal", "xhigh"},
				},
				{
					"id":               "boomfirst-gemini/gemini-4",
					"context_window":   1000000,
					"reasoning":        false,
					"reasoning_levels": []string{"low", "high"},
				},
				{
					"id": "plain-model",
				},
			},
		})
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	gwBytes, _ := json.Marshal(map[string]any{"addr": addr, "pid": 12345})
	if err := os.WriteFile(filepath.Join(configDir, "gateway.json"), gwBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	env, diags, err := Load(context.Background(), LoadOptions{
		WorkDir:       workDir,
		ConfigDir:     configDir,
		DisableSkills: true,
	})
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	defer func() { _ = env.Close() }()

	if len(diags) != 0 {
		t.Fatalf("expected 0 diagnostics, got %+v", diags)
	}
	if env.GatewayAddr != addr {
		t.Fatalf("GatewayAddr = %q, want %q", env.GatewayAddr, addr)
	}
	if len(env.Models) != 5 {
		t.Fatalf("len(Models) = %d, want 5", len(env.Models))
	}

	byID := make(map[string]sdk.ModelSpec, len(env.Models))
	for _, m := range env.Models {
		if m.APIKey != "" {
			t.Errorf("model %q APIKey should be scrubbed in Environment.Models, got %q", m.ID, m.APIKey)
		}
		if m.Source != "magpie" {
			t.Errorf("model %q Source = %q, want magpie", m.ID, m.Source)
		}
		byID[m.ID] = m
	}

	// /v1/messages -> APIAnthropic, BaseURL WITHOUT /v1.
	anthropic := byID["devin/claude-opus-5-5"]
	if anthropic.API != sdk.APIAnthropic {
		t.Errorf("anthropic API = %q, want %q", anthropic.API, sdk.APIAnthropic)
	}
	if anthropic.BaseURL != srv.URL {
		t.Errorf("anthropic BaseURL = %q, want %q (no /v1)", anthropic.BaseURL, srv.URL)
	}
	if anthropic.DisplayName != "Claude Opus 5.5 · Devin" {
		t.Errorf("anthropic DisplayName = %q", anthropic.DisplayName)
	}
	if anthropic.DefaultThinking != "high" {
		t.Errorf("anthropic DefaultThinking = %q, want high", anthropic.DefaultThinking)
	}

	// /v1/responses -> APIOpenAIResponses, BaseURL WITH /v1.
	responses := byID["codex/gpt-6.2-sol"]
	if responses.API != sdk.APIOpenAIResponses {
		t.Errorf("responses API = %q, want %q", responses.API, sdk.APIOpenAIResponses)
	}
	if responses.BaseURL != srv.URL+"/v1" {
		t.Errorf("responses BaseURL = %q, want %q", responses.BaseURL, srv.URL+"/v1")
	}
	if responses.DefaultThinking != "medium" {
		t.Errorf("responses DefaultThinking = %q, want medium", responses.DefaultThinking)
	}

	// /v1/chat/completions -> APIOpenAI, BaseURL WITH /v1, fallback first thinking level & context_length.
	chat := byID["huanling-gpt-daily/gpt-6.2-astra"]
	if chat.API != sdk.APIOpenAI {
		t.Errorf("chat API = %q, want %q", chat.API, sdk.APIOpenAI)
	}
	if chat.BaseURL != srv.URL+"/v1" {
		t.Errorf("chat BaseURL = %q, want %q", chat.BaseURL, srv.URL+"/v1")
	}
	if chat.DisplayName != "GPT-6.2 Astra" {
		t.Errorf("chat DisplayName = %q, want GPT-6.2 Astra", chat.DisplayName)
	}
	if chat.ContextWindow != 922000 {
		t.Errorf("chat ContextWindow = %d, want 922000", chat.ContextWindow)
	}
	if chat.DefaultThinking != "minimal" {
		t.Errorf("chat DefaultThinking = %q, want minimal", chat.DefaultThinking)
	}

	// Omitted native_endpoints -> APIOpenAI, BaseURL WITH /v1, provider from prefix, reasoning=false -> "".
	omitted := byID["boomfirst-gemini/gemini-4"]
	if omitted.API != sdk.APIOpenAI || omitted.BaseURL != srv.URL+"/v1" {
		t.Errorf("omitted routing = (%q, %q), want (%q, %q)", omitted.API, omitted.BaseURL, sdk.APIOpenAI, srv.URL+"/v1")
	}
	if omitted.Provider != "boomfirst-gemini" {
		t.Errorf("omitted Provider = %q, want boomfirst-gemini", omitted.Provider)
	}
	if omitted.DefaultThinking != "" {
		t.Errorf("omitted DefaultThinking = %q, want empty when reasoning=false", omitted.DefaultThinking)
	}

	// Unprefixed model with empty owned_by -> Provider "magpie", DisplayName = ID.
	plain := byID["plain-model"]
	if plain.Provider != "magpie" || plain.DisplayName != "plain-model" {
		t.Errorf("plain model = (%q, %q), want (magpie, plain-model)", plain.Provider, plain.DisplayName)
	}

	// Verify ModelRuntime resolves every transport cleanly with the magpie API key and builds a client.
	for _, id := range []string{"devin/claude-opus-5-5", "codex/gpt-6.2-sol", "boomfirst-gemini/gemini-4"} {
		resolved, err := env.ModelRuntime.Resolve(sdk.ModelResolveRequest{Model: id})
		if err != nil {
			t.Fatalf("Resolve(%q) failed: %v", id, err)
		}
		if resolved.APIKey != "magpie" {
			t.Errorf("Resolve(%q).APIKey = %q, want magpie", id, resolved.APIKey)
		}
		if resolved.RequestModel != id {
			t.Errorf("Resolve(%q).RequestModel = %q, want %q", id, resolved.RequestModel, id)
		}
		if _, err := env.ModelRuntime.BuildClient(resolved); err != nil {
			t.Errorf("BuildClient(%q) failed: %v", id, err)
		}
	}

	// No hints configured -> fallback prefers codex/*.
	if env.DefaultModel != "codex/gpt-6.2-sol" {
		t.Errorf("DefaultModel = %q, want codex/gpt-6.2-sol", env.DefaultModel)
	}
}

func TestDefaultModelSelectionAndStaleFiltering(t *testing.T) {
	liveModels := []sdk.ModelSpec{
		{ID: "alpha/model-a"},
		{ID: "codex/gpt-6.2-sol"},
		{ID: "devin/claude-opus-5-5"},
	}

	t.Run("ignores stale hints and falls back to codex", func(t *testing.T) {
		home := t.TempDir()
		work := t.TempDir()
		cfg := filepath.Join(home, ".config", "magpie")
		writeJSONFile(t, filepath.Join(work, ".hyperion", "settings.json"), map[string]any{"default_model": "stale/work-model"})
		writeJSONFile(t, filepath.Join(home, ".hyperion", "settings.json"), map[string]any{"default_model": "stale/home-model"})
		writeJSONFile(t, filepath.Join(home, ".pi", "agent", "settings.json"), map[string]any{"defaultModel": "codex/gpt-6.1-sol"})
		writeJSONFile(t, filepath.Join(cfg, "applied.json"), map[string]any{
			"pi": map[string]any{"fields": map[string]any{"model": "magpie/huanling-gpt-daily/gpt-6-astra"}},
		})

		got := pickDefaultModel(liveModels, work, home, cfg)
		if got != "codex/gpt-6.2-sol" {
			t.Fatalf("pickDefaultModel = %q, want codex/gpt-6.2-sol", got)
		}
	})

	t.Run("accepts live applied.json hint with magpie/ prefix", func(t *testing.T) {
		home := t.TempDir()
		work := t.TempDir()
		cfg := filepath.Join(home, ".config", "magpie")
		writeJSONFile(t, filepath.Join(cfg, "applied.json"), map[string]any{
			"pi": map[string]any{"fields": map[string]any{"model": "magpie/devin/claude-opus-5-5"}},
		})

		got := pickDefaultModel(liveModels, work, home, cfg)
		if got != "devin/claude-opus-5-5" {
			t.Fatalf("pickDefaultModel = %q, want devin/claude-opus-5-5", got)
		}
	})

	t.Run("workspace hyperion settings overrides home and pi settings", func(t *testing.T) {
		home := t.TempDir()
		work := t.TempDir()
		cfg := filepath.Join(home, ".config", "magpie")
		writeJSONFile(t, filepath.Join(work, ".hyperion", "settings.json"), map[string]any{"default_model": "alpha/model-a"})
		writeJSONFile(t, filepath.Join(home, ".hyperion", "settings.json"), map[string]any{"default_model": "devin/claude-opus-5-5"})
		writeJSONFile(t, filepath.Join(home, ".pi", "agent", "settings.json"), map[string]any{"defaultModel": "codex/gpt-6.2-sol"})

		got := pickDefaultModel(liveModels, work, home, cfg)
		if got != "alpha/model-a" {
			t.Fatalf("pickDefaultModel = %q, want alpha/model-a", got)
		}
	})

	t.Run("falls back to first sorted model when no codex exists", func(t *testing.T) {
		nonCodex := []sdk.ModelSpec{
			{ID: "alpha/model-a"},
			{ID: "devin/claude-opus-5-5"},
		}
		got := pickDefaultModel(nonCodex, t.TempDir(), t.TempDir(), t.TempDir())
		if got != "alpha/model-a" {
			t.Fatalf("pickDefaultModel = %q, want alpha/model-a", got)
		}
	})

	t.Run("empty models returns empty default", func(t *testing.T) {
		if got := pickDefaultModel(nil, "", "", ""); got != "" {
			t.Fatalf("pickDefaultModel(nil) = %q, want empty", got)
		}
	})
}

func TestLoadOfflineAndMissingGatewayErrors(t *testing.T) {
	t.Run("missing gateway.json gives actionable error", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		cfgDir := filepath.Join(home, ".config", "magpie")

		_, _, err := Load(context.Background(), LoadOptions{
			ConfigDir:     cfgDir,
			DisableSkills: true,
		})
		if err == nil {
			t.Fatal("expected error for missing gateway.json")
		}
		if !strings.Contains(err.Error(), "gateway.json") || !strings.Contains(strings.ToLower(err.Error()), "magpie") {
			t.Fatalf("error not actionable: %v", err)
		}
	})

	t.Run("offline gateway gives actionable error", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		srv := httptest.NewServer(http.NotFoundHandler())
		deadAddr := strings.TrimPrefix(srv.URL, "http://")
		srv.Close() // immediately offline

		cfgDir := filepath.Join(home, ".config", "magpie")
		writeJSONFile(t, filepath.Join(cfgDir, "gateway.json"), map[string]any{"addr": deadAddr})

		_, _, err := Load(context.Background(), LoadOptions{
			ConfigDir:     cfgDir,
			DisableSkills: true,
			HTTPTimeout:   2 * time.Second,
		})
		if err == nil {
			t.Fatal("expected error for offline gateway")
		}
		if !strings.Contains(err.Error(), "gateway.json") || !strings.Contains(strings.ToLower(err.Error()), "magpie") {
			t.Fatalf("error not actionable: %v", err)
		}
	})

	t.Run("empty models list returns warning diagnostic", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
		}))
		defer srv.Close()

		env, diags, err := Load(context.Background(), LoadOptions{
			GatewayAddr:   srv.URL,
			DisableSkills: true,
		})
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		defer func() { _ = env.Close() }()

		if len(env.Models) != 0 || env.DefaultModel != "" {
			t.Fatalf("expected empty models/default, got models=%d default=%q", len(env.Models), env.DefaultModel)
		}
		if len(diags) != 1 || diags[0].Severity != sdk.SeverityWarning || diags[0].Source != "magpie.models" {
			t.Fatalf("unexpected diagnostics: %+v", diags)
		}
	})
}

func writeJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRouteModelTransportRespectsNativeEndpointOrder(t *testing.T) {
	const base = "http://127.0.0.1:8123"

	cases := []struct {
		name       string
		endpoints  []string
		wantAPI    string
		wantSuffix string
	}{
		{
			name:       "chat first wins over responses and messages",
			endpoints:  []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"},
			wantAPI:    sdk.APIOpenAI,
			wantSuffix: "/v1",
		},
		{
			name:       "responses first wins over chat",
			endpoints:  []string{"/v1/responses", "/v1/chat/completions"},
			wantAPI:    sdk.APIOpenAIResponses,
			wantSuffix: "/v1",
		},
		{
			name:       "messages first wins over chat",
			endpoints:  []string{"/v1/messages", "/v1/chat/completions"},
			wantAPI:    sdk.APIAnthropic,
			wantSuffix: "",
		},
		{
			name:       "messages only",
			endpoints:  []string{"/v1/messages"},
			wantAPI:    sdk.APIAnthropic,
			wantSuffix: "",
		},
		{
			name:       "unknown entries are skipped",
			endpoints:  []string{"/v1/embeddings", "/v1/chat/completions/"},
			wantAPI:    sdk.APIOpenAI,
			wantSuffix: "/v1",
		},
		{
			name:       "empty defaults to chat completions",
			endpoints:  nil,
			wantAPI:    sdk.APIOpenAI,
			wantSuffix: "/v1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api, gotBase := routeModelTransport(tc.endpoints, base)
			if api != tc.wantAPI {
				t.Fatalf("api = %q, want %q", api, tc.wantAPI)
			}
			if want := base + tc.wantSuffix; gotBase != want {
				t.Fatalf("baseURL = %q, want %q", gotBase, want)
			}
		})
	}
}
