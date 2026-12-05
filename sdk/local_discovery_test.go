package sdk

import (
	"os"
	"path/filepath"
	"testing"
)

func writeSDKTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestDiscoverPiModels(t *testing.T) {
	t.Run("empty home or missing files", func(t *testing.T) {
		specs, defModel, err := DiscoverPiModels("")
		if err != nil || len(specs) != 0 || defModel != "" {
			t.Fatalf("expected empty result for blank homeDir, got specs=%+v def=%q err=%v", specs, defModel, err)
		}

		home := t.TempDir()
		specs, defModel, err = DiscoverPiModels(home)
		if err != nil || len(specs) != 0 || defModel != "" {
			t.Fatalf("expected empty result for missing models.json, got specs=%+v def=%q err=%v", specs, defModel, err)
		}
	})

	t.Run("deterministic order header merge and defaultModel", func(t *testing.T) {
		home := t.TempDir()
		modelsJSON := `{
  "providers": {
    "huanling-gpt-daily": {
      "api": "openai-completions",
      "baseUrl": "https://huanling.example.com/v1",
      "apiKey": "sk-huanling-secret",
      "headers": {
        "X-Provider": "huanling",
        "X-Override": "from-provider"
      },
      "models": [
        { "id": "   " },
        {
          "id": "gpt-6.2-sol",
          "name": "GPT 6.2 Sol Daily",
          "contextWindow": 256000,
          "headers": {
            "X-Override": "from-model",
            "X-Model": "sol"
          }
        },
        {
          "id": "huanling-gpt-daily/already-prefixed",
          "api": "openai-responses",
          "baseUrl": "https://override.example.com/v1",
          "apiKey": "sk-model-override"
        }
      ]
    },
    "codex": {
      "api": "openai-responses",
      "baseUrl": "https://chatgpt.com/backend-api/codex",
      "apiKey": "sk-codex-pi-secret",
      "models": [
        { "id": "gpt-6.2-sol", "name": "Codex GPT 6.2 Sol" }
      ]
    },
    "anthropic-proxy": {
      "api": "anthropic-messages",
      "baseUrl": "https://anthropic.example.com",
      "apiKey": "sk-ant-proxy-secret",
      "models": [
        { "id": "claude-sonnet-4-5", "name": "Claude Sonnet 4.5" }
      ]
    }
  }
}`
		writeSDKTestFile(t, filepath.Join(home, ".pi", "agent", "models.json"), modelsJSON)
		writeSDKTestFile(t, filepath.Join(home, ".pi", "agent", "settings.json"), `{"defaultModel":"anthropic-proxy/claude-sonnet-4-5"}`)

		specs, defModel, err := DiscoverPiModels(home)
		if err != nil {
			t.Fatalf("DiscoverPiModels failed: %v", err)
		}
		if defModel != "anthropic-proxy/claude-sonnet-4-5" {
			t.Fatalf("unexpected defaultModel %q", defModel)
		}
		if len(specs) != 4 {
			t.Fatalf("expected 4 specs, got %d: %+v", len(specs), specs)
		}
		// Providers sorted deterministically: anthropic-proxy, codex, huanling-gpt-daily.
		if specs[0].ID != "anthropic-proxy/claude-sonnet-4-5" ||
			specs[1].ID != "codex/gpt-6.2-sol" ||
			specs[2].ID != "huanling-gpt-daily/gpt-6.2-sol" ||
			specs[3].ID != "huanling-gpt-daily/already-prefixed" {
			t.Fatalf("unexpected spec order: %+v", specs)
		}

		huanling := specs[2]
		if huanling.API != "openai-completions" || huanling.BaseURL != "https://huanling.example.com/v1" || huanling.APIKey != "sk-huanling-secret" {
			t.Fatalf("unexpected huanling spec: %+v", huanling)
		}
		if huanling.WireModelID() != "gpt-6.2-sol" || huanling.ContextWindow != 256000 || huanling.Source != "pi-models" {
			t.Fatalf("unexpected wire/context/source: %+v", huanling)
		}
		if huanling.Headers["X-Provider"] != "huanling" ||
			huanling.Headers["X-Override"] != "from-model" ||
			huanling.Headers["X-Model"] != "sol" {
			t.Fatalf("unexpected merged headers: %+v", huanling.Headers)
		}

		overridden := specs[3]
		if overridden.API != "openai-responses" || overridden.BaseURL != "https://override.example.com/v1" || overridden.APIKey != "sk-model-override" {
			t.Fatalf("expected model-level overrides, got %+v", overridden)
		}
	})

	t.Run("reasoning flag populates thinking levels", func(t *testing.T) {
		home := t.TempDir()
		modelsJSON := `{
  "providers": {
    "magpie": {
      "api": "openai-completions",
      "baseUrl": "https://magpie.example.com/v1",
      "models": [
        { "id": "reasoning-model", "name": "Reasoning", "reasoning": true },
        { "id": "plain-model", "name": "Plain", "reasoning": false }
      ]
    }
  }
}`
		writeSDKTestFile(t, filepath.Join(home, ".pi", "agent", "models.json"), modelsJSON)
		specs, _, err := DiscoverPiModels(home)
		if err != nil {
			t.Fatalf("DiscoverPiModels failed: %v", err)
		}
		if len(specs) != 2 {
			t.Fatalf("expected 2 specs, got %d: %+v", len(specs), specs)
		}
		wantLevels := []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}
		if len(specs[0].ThinkingLevels) != len(wantLevels) {
			t.Fatalf("reasoning model ThinkingLevels = %v, want %v", specs[0].ThinkingLevels, wantLevels)
		}
		for i, lvl := range wantLevels {
			if specs[0].ThinkingLevels[i] != lvl {
				t.Fatalf("ThinkingLevels[%d] = %q, want %q", i, specs[0].ThinkingLevels[i], lvl)
			}
		}
		if len(specs[1].ThinkingLevels) != 0 {
			t.Fatalf("non-reasoning model should have empty ThinkingLevels, got %v", specs[1].ThinkingLevels)
		}
	})

	t.Run("invalid models.json returns error", func(t *testing.T) {
		home := t.TempDir()
		writeSDKTestFile(t, filepath.Join(home, ".pi", "agent", "models.json"), `{not-json`)
		if _, _, err := DiscoverPiModels(home); err == nil {
			t.Fatal("expected parse error for invalid models.json")
		}
	})
}

func TestDiscoverCodexConfig(t *testing.T) {
	t.Run("blank home or missing files", func(t *testing.T) {
		if spec, err := DiscoverCodexConfig(""); err != nil || spec != nil {
			t.Fatalf("expected (nil, nil) for blank home, got %+v %v", spec, err)
		}
		if spec, err := DiscoverCodexConfig(t.TempDir()); err != nil || spec != nil {
			t.Fatalf("expected (nil, nil) for missing files, got %+v %v", spec, err)
		}
	})

	t.Run("tokens and toml comments quotes crlf and section boundary", func(t *testing.T) {
		home := t.TempDir()
		writeSDKTestFile(t, filepath.Join(home, ".codex", "auth.json"), `{
  "tokens": {
    "access_token": "tok-secret-access",
    "account_id": "acct-secret-123"
  }
}`)
		writeSDKTestFile(t, filepath.Join(home, ".codex", "config.toml"),
			"# top-level comment\r\n"+
				"model = \"gpt-6.2-sol\" # inline comment\r\n"+
				"openai_base_url = 'https://codex.example.com/v1#keep-in-quotes' # trailing comment\r\n"+
				"\r\n"+
				"[profiles.other]\r\n"+
				"model = \"should-not-override-top-level\"\r\n"+
				"openai_base_url = \"https://wrong.example.com\"\r\n")

		spec, err := DiscoverCodexConfig(home)
		if err != nil {
			t.Fatalf("DiscoverCodexConfig failed: %v", err)
		}
		if spec == nil {
			t.Fatal("expected non-nil codex spec")
		}
		if spec.API != APIOpenAIResponses || spec.Provider != "codex" || spec.Source != "codex" {
			t.Fatalf("unexpected codex metadata: %+v", spec)
		}
		if spec.ID != "gpt-6.2-sol" || spec.WireModelID() != "gpt-6.2-sol" {
			t.Fatalf("unexpected codex model id: %+v", spec)
		}
		if spec.BaseURL != "https://codex.example.com/v1#keep-in-quotes" {
			t.Fatalf("unexpected BaseURL %q", spec.BaseURL)
		}
		if spec.APIKey != "tok-secret-access" || spec.Headers["ChatGPT-Account-Id"] != "acct-secret-123" {
			t.Fatalf("unexpected auth/headers: %+v", spec)
		}
	})

	t.Run("tokens default base URL", func(t *testing.T) {
		home := t.TempDir()
		writeSDKTestFile(t, filepath.Join(home, ".codex", "auth.json"), `{"tokens":{"access_token":"tok-1"}}`)
		spec, err := DiscoverCodexConfig(home)
		if err != nil || spec == nil {
			t.Fatalf("DiscoverCodexConfig failed: spec=%+v err=%v", spec, err)
		}
		if spec.BaseURL != defaultCodexTokenBaseURL {
			t.Fatalf("BaseURL = %q, want %q", spec.BaseURL, defaultCodexTokenBaseURL)
		}
		if spec.ID != defaultCodexModel {
			t.Fatalf("ID = %q, want %q", spec.ID, defaultCodexModel)
		}
	})

	t.Run("OPENAI_API_KEY overrides tokens and uses OpenAI base URL", func(t *testing.T) {
		home := t.TempDir()
		writeSDKTestFile(t, filepath.Join(home, ".codex", "auth.json"), `{
  "OPENAI_API_KEY": "sk-codex-direct",
  "tokens": {
    "access_token": "tok-ignored",
    "account_id": "acct-ignored"
  }
}`)
		spec, err := DiscoverCodexConfig(home)
		if err != nil || spec == nil {
			t.Fatalf("DiscoverCodexConfig failed: spec=%+v err=%v", spec, err)
		}
		if spec.APIKey != "sk-codex-direct" {
			t.Fatalf("APIKey = %q, want sk-codex-direct", spec.APIKey)
		}
		if spec.BaseURL != defaultCodexKeyBaseURL {
			t.Fatalf("BaseURL = %q, want %q", spec.BaseURL, defaultCodexKeyBaseURL)
		}
		if len(spec.Headers) != 0 {
			t.Fatalf("expected no headers when using OPENAI_API_KEY, got %+v", spec.Headers)
		}
	})

	t.Run("invalid auth.json returns error", func(t *testing.T) {
		home := t.TempDir()
		writeSDKTestFile(t, filepath.Join(home, ".codex", "auth.json"), `{invalid`)
		if _, err := DiscoverCodexConfig(home); err == nil {
			t.Fatal("expected parse error for invalid auth.json")
		}
	})
}

func TestDiscoverLocalModels(t *testing.T) {
	home := t.TempDir()
	writeSDKTestFile(t, filepath.Join(home, ".pi", "agent", "models.json"), `{
  "providers": {
    "alpha": {
      "api": "openai-completions",
      "baseUrl": "https://alpha.example.com/v1",
      "models": [{ "id": "m1" }]
    }
  }
}`)
	writeSDKTestFile(t, filepath.Join(home, ".codex", "auth.json"), `{"OPENAI_API_KEY":"sk-c"}`)

	specs, err := DiscoverLocalModels(home)
	if err != nil {
		t.Fatalf("DiscoverLocalModels failed: %v", err)
	}
	if len(specs) != 2 {
		t.Fatalf("expected 2 specs, got %d: %+v", len(specs), specs)
	}
	if specs[0].ID != "alpha/m1" || specs[1].Source != "codex" {
		t.Fatalf("unexpected combined specs: %+v", specs)
	}
}

func TestPickDefaultLocalModel(t *testing.T) {
	if _, ok := PickDefaultLocalModel(nil, ""); ok {
		t.Fatal("expected ok=false for empty specs")
	}

	specs := []ModelSpec{
		{Provider: "local", ID: "local/gpt-oss-120b", API: "openai-completions"},
		{Provider: "other", ID: "other/gpt-5.2", API: "openai-completions"},
		{Provider: "codex", ID: "codex/gpt-5.4", API: "openai-responses"},
		{Provider: "codex", ID: "codex/gpt-6.2-sol", API: "openai-responses", Headers: map[string]string{"K": "V"}},
	}
	got, ok := PickDefaultLocalModel(specs, "local/gpt-oss-120b")
	if !ok || got.ID != "codex/gpt-6.2-sol" {
		t.Fatalf("expected codex/gpt-6.2-sol, got %+v ok=%v", got, ok)
	}
	// Mutating returned headers must not mutate input slice.
	got.Headers["K"] = "mutated"
	if specs[3].Headers["K"] != "V" {
		t.Fatal("PickDefaultLocalModel did not clone headers")
	}

	// Gateway rawID match codex/gpt-6.2-sol ahead of huanling-gpt-daily.
	gatewaySpecs := []ModelSpec{
		{Provider: "magpie", ID: "magpie/huanling-gpt-daily/gpt-6.2-sol", RequestModel: "huanling-gpt-daily/gpt-6.2-sol", API: "openai-completions"},
		{Provider: "magpie", ID: "magpie/codex/gpt-6.2-sol", RequestModel: "codex/gpt-6.2-sol", API: "openai-responses"},
	}
	got, ok = PickDefaultLocalModel(gatewaySpecs, "")
	if !ok || got.ID != "magpie/codex/gpt-6.2-sol" {
		t.Fatalf("expected magpie/codex/gpt-6.2-sol, got %+v ok=%v", got, ok)
	}

	// Gateway rawID prefix codex/gpt-* match.
	gatewayPrefix := []ModelSpec{
		{Provider: "magpie", ID: "magpie/huanling-gpt-daily/gpt-6.2-sol", RequestModel: "huanling-gpt-daily/gpt-6.2-sol", API: "openai-completions"},
		{Provider: "magpie", ID: "magpie/codex/gpt-5.4", RequestModel: "codex/gpt-5.4", API: "openai-responses"},
	}
	got, ok = PickDefaultLocalModel(gatewayPrefix, "")
	if !ok || got.ID != "magpie/codex/gpt-5.4" {
		t.Fatalf("expected magpie/codex/gpt-5.4, got %+v ok=%v", got, ok)
	}

	// Prefer real GPT over gpt-oss.
	noCodex := []ModelSpec{
		{Provider: "local", ID: "local/gpt-oss-120b", API: "openai-completions"},
		{Provider: "other", ID: "other/gpt-4o", API: "openai-completions"},
	}
	got, ok = PickDefaultLocalModel(noCodex, "")
	if !ok || got.ID != "other/gpt-4o" {
		t.Fatalf("expected other/gpt-4o over gpt-oss, got %+v ok=%v", got, ok)
	}

	// Fallback to preferred, then first spec when no GPT exists.
	nonGPT := []ModelSpec{
		{Provider: "ant", ID: "ant/claude-haiku", API: "anthropic-messages"},
		{Provider: "ant", ID: "ant/claude-sonnet", API: "anthropic-messages"},
	}
	got, ok = PickDefaultLocalModel(nonGPT, "ant/claude-sonnet")
	if !ok || got.ID != "ant/claude-sonnet" {
		t.Fatalf("expected preferred ant/claude-sonnet, got %+v ok=%v", got, ok)
	}
	got, ok = PickDefaultLocalModel(nonGPT, "does-not-exist")
	if !ok || got.ID != "ant/claude-haiku" {
		t.Fatalf("expected first spec fallback ant/claude-haiku, got %+v ok=%v", got, ok)
	}
}
