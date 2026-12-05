package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hyperion/model"
)

func emptyEnvLookup(string) string { return "" }

func mapEnvLookup(env map[string]string) func(string) string {
	return func(k string) string { return env[k] }
}

func TestModelSpecJSONNeverSerializesSecrets(t *testing.T) {
	spec := ModelSpec{
		ID:           "gw/gpt-6.2-sol",
		RequestModel: "gpt-6.2-sol",
		Provider:     "gw",
		API:          APIOpenAIResponses,
		BaseURL:      "https://gw.example.com/v1",
		APIKey:       "sk-super-secret-value-123",
		Headers:      map[string]string{"Authorization": "Bearer top-secret-header", "ChatGPT-Account-Id": "acct-secret"},
		Source:       "pi-models",
	}

	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("json.Marshal(ModelSpec): %v", err)
	}
	out := string(raw)
	for _, secret := range []string{"sk-super-secret-value-123", "top-secret-header", "acct-secret", "Authorization", "ChatGPT-Account-Id"} {
		if strings.Contains(out, secret) {
			t.Fatalf("ModelSpec JSON leaked secret %q: %s", secret, out)
		}
	}
	if !strings.Contains(out, `"id":"gw/gpt-6.2-sol"`) {
		t.Fatalf("ModelSpec JSON missing id: %s", out)
	}
}

func TestNewModelRuntimeDiagnosticsAndScrubbing(t *testing.T) {
	home := t.TempDir()
	// Malformed pi models.json, valid codex config: must emit warning diagnostic and still load codex.
	writeSDKTestFile(t, filepath.Join(home, ".pi", "agent", "models.json"), `{corrupt`)
	writeSDKTestFile(t, filepath.Join(home, ".codex", "auth.json"), `{
  "tokens": {
    "access_token": "tok-secret-codex",
    "account_id": "acct-secret-codex"
  }
}`)

	rt, diags := NewModelRuntime(ModelRuntimeOptions{
		HomeDir:   home,
		EnvLookup: emptyEnvLookup,
	})
	if len(diags) != 1 || diags[0].Severity != SeverityWarning || diags[0].Source != "pi-models" {
		t.Fatalf("expected 1 pi-models warning diagnostic, got %+v", diags)
	}

	listed := rt.List()
	if len(listed) != 1 || listed[0].ID != defaultCodexModel {
		t.Fatalf("expected codex model still loaded, got %+v", listed)
	}
	if listed[0].APIKey != "" || len(listed[0].Headers) != 0 {
		t.Fatalf("List() leaked credentials: %+v", listed[0])
	}

	found, err := rt.Find(defaultCodexModel)
	if err != nil {
		t.Fatalf("Find(%q) failed: %v", defaultCodexModel, err)
	}
	if found.APIKey != "" || len(found.Headers) != 0 {
		t.Fatalf("Find() leaked credentials: %+v", found)
	}

	// Malformed settings.json emits warning diagnostic without losing models.json entries.
	home2 := t.TempDir()
	writeSDKTestFile(t, filepath.Join(home2, ".pi", "agent", "models.json"), `{
  "providers": {
    "p": { "api": "openai-completions", "apiKey": "sk-p", "models": [{ "id": "m1" }] }
  }
}`)
	writeSDKTestFile(t, filepath.Join(home2, ".pi", "agent", "settings.json"), `{bad-settings`)
	rt2, diags2 := NewModelRuntime(ModelRuntimeOptions{
		HomeDir:   home2,
		EnvLookup: emptyEnvLookup,
	})
	if len(diags2) != 1 || diags2[0].Severity != SeverityWarning {
		t.Fatalf("expected warning diagnostic for bad settings.json, got %+v", diags2)
	}
	if len(rt2.List()) != 1 {
		t.Fatalf("expected model loaded despite bad settings.json, got %+v", rt2.List())
	}
}

func TestModelRuntimeFindMatchingAndErrors(t *testing.T) {
	rt := NewInMemoryModelRuntime(
		ModelSpec{ID: "codex/gpt-6.2-sol", RequestModel: "gpt-6.2-sol", Provider: "codex", API: APIOpenAIResponses, APIKey: "sk-1"},
		ModelSpec{ID: "huanling/gpt-6.2-sol", RequestModel: "gpt-6.2-sol", Provider: "huanling", API: "openai-completions", APIKey: "sk-2"},
		ModelSpec{ID: "magpie/sub/unique-model", RequestModel: "sub/unique-model", Provider: "magpie", API: APIOpenAI, APIKey: "sk-3"},
	)

	// Exact ID match.
	s, err := rt.Find("huanling/gpt-6.2-sol")
	if err != nil || s.ID != "huanling/gpt-6.2-sol" {
		t.Fatalf("exact match failed: spec=%+v err=%v", s, err)
	}

	// Unique wire/raw model ID match.
	s, err = rt.Find("sub/unique-model")
	if err != nil || s.ID != "magpie/sub/unique-model" {
		t.Fatalf("wire ID match failed: spec=%+v err=%v", s, err)
	}

	// Unique "/<query>" suffix match.
	s, err = rt.Find("unique-model")
	if err != nil || s.ID != "magpie/sub/unique-model" {
		t.Fatalf("suffix match failed: spec=%+v err=%v", s, err)
	}

	// Ambiguous query returns ErrModelAmbiguous with matched IDs.
	_, err = rt.Find("gpt-6.2-sol")
	if !errors.Is(err, ErrModelAmbiguous) {
		t.Fatalf("expected ErrModelAmbiguous, got %v", err)
	}
	if !strings.Contains(err.Error(), "codex/gpt-6.2-sol") || !strings.Contains(err.Error(), "huanling/gpt-6.2-sol") {
		t.Fatalf("ambiguous error missing candidate IDs: %v", err)
	}

	// Missing and empty queries return ErrModelNotFound.
	if _, err := rt.Find("no-such-model"); !errors.Is(err, ErrModelNotFound) {
		t.Fatalf("expected ErrModelNotFound, got %v", err)
	}
	if _, err := rt.Find("   "); !errors.Is(err, ErrModelNotFound) {
		t.Fatalf("expected ErrModelNotFound for blank query, got %v", err)
	}
}

func TestModelRuntimeResolvePrecedence(t *testing.T) {
	t.Run("zero-flag auto-picks local gateway GPT and preserves wire model and headers", func(t *testing.T) {
		home := t.TempDir()
		writeSDKTestFile(t, filepath.Join(home, ".pi", "agent", "models.json"), `{
  "providers": {
    "magpie": {
      "baseUrl": "https://magpie.example.com/v1",
      "apiKey": "sk-magpie-key",
      "headers": { "ChatGPT-Account-Id": "acct-pi-1" },
      "models": [
        { "id": "huanling-gpt-daily/gpt-6.2-sol", "api": "openai-completions" },
        { "id": "codex/gpt-6.2-sol", "api": "openai-responses" }
      ]
    }
  }
}`)
		rt, diags := NewModelRuntime(ModelRuntimeOptions{HomeDir: home, EnvLookup: emptyEnvLookup})
		if len(diags) != 0 {
			t.Fatalf("unexpected diagnostics: %+v", diags)
		}

		res, err := rt.Resolve(ModelResolveRequest{Headers: map[string]string{"X-Extra": "1"}})
		if err != nil {
			t.Fatalf("Resolve failed: %v", err)
		}
		if res.Provider != APIOpenAIResponses || res.DisplayModel != "magpie/codex/gpt-6.2-sol" || res.RequestModel != "codex/gpt-6.2-sol" {
			t.Fatalf("unexpected resolved model: %+v", res)
		}
		if res.APIKey != "sk-magpie-key" || res.Headers["ChatGPT-Account-Id"] != "acct-pi-1" || res.Headers["X-Extra"] != "1" {
			t.Fatalf("unexpected auth/headers: %+v", res)
		}
		if res.Spec.APIKey != "" || len(res.Spec.Headers) != 0 {
			t.Fatalf("ResolvedModel.Spec leaked secrets: %+v", res.Spec)
		}
	})

	t.Run("ModelHint hit and fallback produce accurate FallbackMessage", func(t *testing.T) {
		rt := NewInMemoryModelRuntime(
			ModelSpec{ID: "magpie/codex/gpt-6.2-sol", RequestModel: "codex/gpt-6.2-sol", Provider: "magpie", API: APIOpenAIResponses, BaseURL: "https://m.example.com/v1", APIKey: "sk-m"},
			ModelSpec{ID: "ant/claude-sonnet-4-5", RequestModel: "claude-sonnet-4-5", Provider: "ant", API: "anthropic-messages", BaseURL: "https://a.example.com", APIKey: "sk-a"},
		)

		// Exact hint match -> no fallback message.
		hit, err := rt.Resolve(ModelResolveRequest{ModelHint: "ant/claude-sonnet-4-5"})
		if err != nil {
			t.Fatalf("Resolve(hit) failed: %v", err)
		}
		if hit.Provider != APIAnthropic || hit.DisplayModel != "ant/claude-sonnet-4-5" || hit.FallbackMessage != "" {
			t.Fatalf("unexpected hit result: %+v", hit)
		}

		// Unavailable hint -> falls back to default local GPT with FallbackMessage.
		fb, err := rt.Resolve(ModelResolveRequest{ModelHint: "removed/old-model"})
		if err != nil {
			t.Fatalf("Resolve(fallback) failed: %v", err)
		}
		if fb.DisplayModel != "magpie/codex/gpt-6.2-sol" {
			t.Fatalf("expected fallback to magpie/codex/gpt-6.2-sol, got %+v", fb)
		}
		if !strings.Contains(fb.FallbackMessage, "removed/old-model") || !strings.Contains(fb.FallbackMessage, "magpie/codex/gpt-6.2-sol") {
			t.Fatalf("unexpected FallbackMessage: %q", fb.FallbackMessage)
		}
	})

	t.Run("ModelHint matching env default does not emit bogus fallback", func(t *testing.T) {
		rt, _ := NewModelRuntime(ModelRuntimeOptions{
			DisableLocalDiscovery: true,
			EnvLookup:             mapEnvLookup(map[string]string{"ANTHROPIC_API_KEY": "sk-ant-env"}),
		})
		res, err := rt.Resolve(ModelResolveRequest{ModelHint: defaultAnthropicModel})
		if err != nil {
			t.Fatalf("Resolve failed: %v", err)
		}
		if res.DisplayModel != defaultAnthropicModel || res.FallbackMessage != "" {
			t.Fatalf("expected no fallback message when resolved matches hint, got %+v", res)
		}
	})

	t.Run("provider codex with and without local config", func(t *testing.T) {
		home := t.TempDir()
		writeSDKTestFile(t, filepath.Join(home, ".codex", "auth.json"), `{"tokens":{"access_token":"tok-1","account_id":"acct-1"}}`)
		writeSDKTestFile(t, filepath.Join(home, ".codex", "config.toml"), `model = "gpt-6.2-sol"`)

		rt, _ := NewModelRuntime(ModelRuntimeOptions{HomeDir: home, EnvLookup: emptyEnvLookup})
		res, err := rt.Resolve(ModelResolveRequest{Provider: "codex"})
		if err != nil {
			t.Fatalf("Resolve codex failed: %v", err)
		}
		if res.Provider != APIOpenAIResponses || res.APIKey != "tok-1" || res.Headers["ChatGPT-Account-Id"] != "acct-1" {
			t.Fatalf("unexpected codex resolution: %+v", res)
		}

		// Missing codex config without key fails with ErrAuthRequired.
		emptyRT := NewInMemoryModelRuntime()
		if _, err := emptyRT.Resolve(ModelResolveRequest{Provider: "codex"}); !errors.Is(err, ErrAuthRequired) {
			t.Fatalf("expected ErrAuthRequired for missing codex config, got %v", err)
		}
		// Missing codex config with explicit key succeeds on openai-responses.
		resOverride, err := emptyRT.Resolve(ModelResolveRequest{Provider: "codex", APIKey: "sk-explicit", Model: "o3"})
		if err != nil {
			t.Fatalf("Resolve codex with explicit key failed: %v", err)
		}
		if resOverride.Provider != APIOpenAIResponses || resOverride.RequestModel != "o3" || resOverride.APIKey != "sk-explicit" {
			t.Fatalf("unexpected codex override result: %+v", resOverride)
		}
	})

	t.Run("keyless local OpenAI-compatible Ollama allowed while Anthropic requires key", func(t *testing.T) {
		rt, _ := NewModelRuntime(ModelRuntimeOptions{
			DisableLocalDiscovery: true,
			EnvLookup:             emptyEnvLookup,
		})

		ollama, err := rt.Resolve(ModelResolveRequest{
			Provider:   "openai",
			Model:      "llama3.3",
			BaseURL:    "http://localhost:11434/v1",
			BaseURLSet: true,
		})
		if err != nil {
			t.Fatalf("keyless Ollama failed: %v", err)
		}
		if ollama.Provider != APIOpenAI || ollama.RequestModel != "llama3.3" || ollama.APIKey != "" || ollama.BaseURL != "http://localhost:11434/v1" {
			t.Fatalf("unexpected Ollama result: %+v", ollama)
		}

		// OpenAI without BaseURL and without key must fail with ErrAuthRequired.
		if _, err := rt.Resolve(ModelResolveRequest{Provider: "openai", Model: "gpt-4o"}); !errors.Is(err, ErrAuthRequired) {
			t.Fatalf("expected ErrAuthRequired for openai without key/baseURL, got %v", err)
		}

		// Anthropic requires API key even when BaseURL is set.
		if _, err := rt.Resolve(ModelResolveRequest{Provider: "anthropic", BaseURL: "http://localhost:8080", BaseURLSet: true}); !errors.Is(err, ErrAuthRequired) {
			t.Fatalf("expected ErrAuthRequired for anthropic without key, got %v", err)
		}

		// Unsupported provider fails with ErrProviderInvalid.
		if _, err := rt.Resolve(ModelResolveRequest{Provider: "unknown-vendor"}); !errors.Is(err, ErrProviderInvalid) {
			t.Fatalf("expected ErrProviderInvalid, got %v", err)
		}

		// OPENAI_BASE_URL env also enables keyless OpenAI-compatible resolution.
		rtEnvURL, _ := NewModelRuntime(ModelRuntimeOptions{
			DisableLocalDiscovery: true,
			EnvLookup:             mapEnvLookup(map[string]string{"OPENAI_BASE_URL": "http://127.0.0.1:11434/v1"}),
		})
		resEnvURL, err := rtEnvURL.Resolve(ModelResolveRequest{Provider: "openai", Model: "qwen2.5"})
		if err != nil || resEnvURL.BaseURL != "http://127.0.0.1:11434/v1" {
			t.Fatalf("expected keyless env OPENAI_BASE_URL resolution, got res=%+v err=%v", resEnvURL, err)
		}
	})

	t.Run("runtime API key and request override precedence and zero env leak to custom BaseURL", func(t *testing.T) {
		rt, _ := NewModelRuntime(ModelRuntimeOptions{
			DisableLocalDiscovery: true,
			EnvLookup:             mapEnvLookup(map[string]string{"OPENAI_API_KEY": "sk-official-env"}),
		})
		if err := rt.Register(ModelSpec{
			ID:      "ollama/llama3",
			API:     APIOpenAI,
			BaseURL: "http://127.0.0.1:11434/v1",
		}); err != nil {
			t.Fatalf("Register ollama failed: %v", err)
		}

		// Must NOT leak OPENAI_API_KEY to local Ollama catalog spec with custom BaseURL.
		resOllama, err := rt.Resolve(ModelResolveRequest{Model: "ollama/llama3"})
		if err != nil {
			t.Fatalf("Resolve ollama failed: %v", err)
		}
		if resOllama.APIKey != "" {
			t.Fatalf("leaked env OPENAI_API_KEY into keyless local BaseURL spec: %q", resOllama.APIKey)
		}

		// Runtime key overrides env key; explicit request key overrides runtime key.
		rt.SetRuntimeAPIKey("openai", "sk-runtime-override")
		resRT, err := rt.Resolve(ModelResolveRequest{Provider: "openai", Model: "gpt-4o"})
		if err != nil || resRT.APIKey != "sk-runtime-override" {
			t.Fatalf("expected runtime key override, got res=%+v err=%v", resRT, err)
		}
		resReq, err := rt.Resolve(ModelResolveRequest{Provider: "openai", Model: "gpt-4o", APIKey: "sk-req-override", APIKeySet: true})
		if err != nil || resReq.APIKey != "sk-req-override" {
			t.Fatalf("expected request key override, got res=%+v err=%v", resReq, err)
		}
	})
}

func TestModelRuntimeBuildClientRetryMiddlewareAndFactory(t *testing.T) {
	t.Run("retries transient 503 and forwards custom headers and middleware", func(t *testing.T) {
		var attempts atomic.Int32
		var observedHeader, observedAuth string
		var mu sync.Mutex

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			mu.Lock()
			observedHeader = r.Header.Get("X-Custom-SDK")
			observedAuth = r.Header.Get("Authorization")
			mu.Unlock()
			if n == 1 {
				http.Error(w, "temporary unavailable", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w,
				"data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n"+
					"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2}}\n\n"+
					"data: [DONE]\n\n")
		}))
		defer srv.Close()

		var mwCalls atomic.Int32
		mw := func(next model.Client) model.Client {
			return clientFunc{
				provider: next.Provider(),
				stream: func(ctx context.Context, req model.Request, onEvent func(model.StreamEvent)) (model.Response, error) {
					mwCalls.Add(1)
					return next.Stream(ctx, req, onEvent)
				},
			}
		}

		rt, _ := NewModelRuntime(ModelRuntimeOptions{
			DisableLocalDiscovery: true,
			DisableEnvDiscovery:   true,
			HTTPClient:            srv.Client(),
			StreamIdleTimeout:     5 * time.Second,
			DefaultRetryPolicy: &model.RetryPolicy{
				MaxAttempts: 3,
				BaseDelay:   1 * time.Millisecond,
				MaxDelay:    5 * time.Millisecond,
			},
			Middlewares: []model.Middleware{mw},
		})

		resolved, err := rt.Resolve(ModelResolveRequest{
			Provider:   APIOpenAI,
			Model:      "gpt-test",
			BaseURL:    srv.URL,
			BaseURLSet: true,
			APIKey:     "sk-retry-test",
			APIKeySet:  true,
			Headers:    map[string]string{"X-Custom-SDK": "present"},
		})
		if err != nil {
			t.Fatalf("Resolve failed: %v", err)
		}

		client, err := rt.BuildClient(resolved)
		if err != nil {
			t.Fatalf("BuildClient failed: %v", err)
		}
		if client.Provider() != "openai" {
			t.Fatalf("Provider() = %q, want openai", client.Provider())
		}

		resp, err := client.Stream(context.Background(), model.Request{
			Model:    resolved.RequestModel,
			Messages: []model.Message{{Role: model.RoleUser, Blocks: []model.Block{{Kind: model.BlockText, Text: "hi"}}}},
		}, nil)
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		if attempts.Load() != 2 || mwCalls.Load() != 2 {
			t.Fatalf("expected 2 attempts and 2 middleware calls, got attempts=%d mw=%d", attempts.Load(), mwCalls.Load())
		}
		mu.Lock()
		gotHeader, gotAuth := observedHeader, observedAuth
		mu.Unlock()
		if gotHeader != "present" || gotAuth != "Bearer sk-retry-test" {
			t.Fatalf("unexpected headers: X-Custom-SDK=%q Authorization=%q", gotHeader, gotAuth)
		}
		if len(resp.Message.Blocks) != 1 || resp.Message.Blocks[0].Text != "ok" {
			t.Fatalf("unexpected stream response: %+v", resp)
		}
	})

	t.Run("custom ClientFactory supports custom API and rejects invalid API", func(t *testing.T) {
		rt := NewInMemoryModelRuntime()
		if err := rt.Register(ModelSpec{ID: "acme/v1", API: "acme-rpc"}); !errors.Is(err, ErrProviderInvalid) {
			t.Fatalf("expected ErrProviderInvalid before registering factory, got %v", err)
		}

		var gotResolved ResolvedModel
		rt.SetClientFactory("acme-rpc", func(r ResolvedModel) (model.Client, error) {
			gotResolved = r
			return clientFunc{
				provider: "acme-rpc",
				stream: func(context.Context, model.Request, func(model.StreamEvent)) (model.Response, error) {
					return model.Response{
						Message: model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "from-factory"}}},
					}, nil
				},
			}, nil
		})
		if err := rt.Register(ModelSpec{ID: "acme/v1", API: "acme-rpc", BaseURL: "https://acme.internal"}); err != nil {
			t.Fatalf("Register after SetClientFactory failed: %v", err)
		}

		res, err := rt.Resolve(ModelResolveRequest{Model: "acme/v1"})
		if err != nil {
			t.Fatalf("Resolve custom API failed: %v", err)
		}
		client, err := rt.BuildClient(res)
		if err != nil {
			t.Fatalf("BuildClient custom API failed: %v", err)
		}
		resp, err := client.Stream(context.Background(), model.Request{Model: res.RequestModel}, nil)
		if err != nil || len(resp.Message.Blocks) != 1 || resp.Message.Blocks[0].Text != "from-factory" {
			t.Fatalf("unexpected custom client response: resp=%+v err=%v", resp, err)
		}
		if gotResolved.BaseURL != "https://acme.internal" {
			t.Fatalf("factory received wrong BaseURL: %+v", gotResolved)
		}

		// Unsupported provider in BuildClient returns ErrProviderInvalid.
		if _, err := rt.BuildClient(ResolvedModel{Provider: "missing-api"}); !errors.Is(err, ErrProviderInvalid) {
			t.Fatalf("expected ErrProviderInvalid from BuildClient, got %v", err)
		}
	})

	t.Run("concurrent access is race-free", func(t *testing.T) {
		rt := NewInMemoryModelRuntime(ModelSpec{
			ID: "p/m0", API: APIOpenAI, APIKey: "sk-0",
		})
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				_ = rt.Register(ModelSpec{
					ID: fmt.Sprintf("p/m%d", idx), API: APIOpenAI, APIKey: "sk-k",
				})
				rt.SetRuntimeAPIKey("openai", "sk-rt")
				_ = rt.List()
				_, _ = rt.Find("p/m0")
				if res, err := rt.Resolve(ModelResolveRequest{Model: "p/m0"}); err == nil {
					_, _ = rt.BuildClient(res)
				}
			}(i)
		}
		wg.Wait()
	})
}

type clientFunc struct {
	provider string
	stream   func(ctx context.Context, req model.Request, onEvent func(model.StreamEvent)) (model.Response, error)
}

func (c clientFunc) Provider() string { return c.provider }
func (c clientFunc) Stream(ctx context.Context, req model.Request, onEvent func(model.StreamEvent)) (model.Response, error) {
	return c.stream(ctx, req, onEvent)
}
