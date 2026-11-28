package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hydrion"
	"hydrion/model"
)

func clearHarnessEnv(t *testing.T) {
	t.Helper()
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_BASE_URL", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("HYDRION_MODEL", "")
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestDiscoverPiModels(t *testing.T) {
	home := t.TempDir()

	specs, defModel, err := discoverPiModels(home)
	if err != nil {
		t.Fatalf("missing models.json returned error: %v", err)
	}
	if len(specs) != 0 || defModel != "" {
		t.Fatalf("expected empty result for missing models.json, got %+v %q", specs, defModel)
	}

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
        {
          "id": "gpt-6.2-sol",
          "name": "GPT 6.2 Sol Daily",
          "headers": {
            "X-Override": "from-model",
            "X-Model": "sol"
          }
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
	writeTestFile(t, filepath.Join(home, ".pi", "agent", "models.json"), modelsJSON)
	writeTestFile(t, filepath.Join(home, ".pi", "agent", "settings.json"), `{"defaultModel":"anthropic-proxy/claude-sonnet-4-5"}`)

	specs, defModel, err = discoverPiModels(home)
	if err != nil {
		t.Fatalf("discoverPiModels failed: %v", err)
	}
	if defModel != "anthropic-proxy/claude-sonnet-4-5" {
		t.Fatalf("unexpected defaultModel %q", defModel)
	}
	if len(specs) != 3 {
		t.Fatalf("expected 3 specs, got %d", len(specs))
	}
	// Providers must be sorted deterministically: anthropic-proxy, codex, huanling-gpt-daily.
	if specs[0].ModelID != "anthropic-proxy/claude-sonnet-4-5" ||
		specs[1].ModelID != "codex/gpt-6.2-sol" ||
		specs[2].ModelID != "huanling-gpt-daily/gpt-6.2-sol" {
		t.Fatalf("unexpected spec order: %+v", specs)
	}

	huanling := specs[2]
	if huanling.API != "openai-completions" || huanling.BaseURL != "https://huanling.example.com/v1" {
		t.Fatalf("unexpected huanling spec: %+v", huanling)
	}
	if huanling.Headers["X-Provider"] != "huanling" ||
		huanling.Headers["X-Override"] != "from-model" ||
		huanling.Headers["X-Model"] != "sol" {
		t.Fatalf("unexpected merged headers: %+v", huanling.Headers)
	}
}

func TestDiscoverCodexConfig(t *testing.T) {
	t.Run("missing both files", func(t *testing.T) {
		home := t.TempDir()
		spec, err := discoverCodexConfig(home)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if spec != nil {
			t.Fatalf("expected nil spec, got %+v", spec)
		}
	})

	t.Run("tokens and toml with comments and sections", func(t *testing.T) {
		home := t.TempDir()
		writeTestFile(t, filepath.Join(home, ".codex", "auth.json"), `{
  "tokens": {
    "access_token": "tok-secret-access",
    "account_id": "acct-secret-123"
  }
}`)
		writeTestFile(t, filepath.Join(home, ".codex", "config.toml"), `
# top-level comment
model = "gpt-6.2-sol" # inline comment
openai_base_url = 'https://codex.example.com/v1#keep-in-quotes' # trailing comment

[profiles.other]
model = "should-not-override-top-level"
openai_base_url = "https://wrong.example.com"
`)

		spec, err := discoverCodexConfig(home)
		if err != nil {
			t.Fatalf("discoverCodexConfig failed: %v", err)
		}
		if spec == nil {
			t.Fatal("expected non-nil codex spec")
		}
		if spec.API != "openai-responses" {
			t.Fatalf("expected openai-responses, got %q", spec.API)
		}
		if spec.ModelID != "gpt-6.2-sol" {
			t.Fatalf("expected gpt-6.2-sol, got %q", spec.ModelID)
		}
		if spec.BaseURL != "https://codex.example.com/v1#keep-in-quotes" {
			t.Fatalf("unexpected BaseURL %q", spec.BaseURL)
		}
		if spec.APIKey != "tok-secret-access" {
			t.Fatalf("unexpected APIKey %q", spec.APIKey)
		}
		if spec.Headers["ChatGPT-Account-Id"] != "acct-secret-123" {
			t.Fatalf("unexpected Headers: %+v", spec.Headers)
		}
	})

	t.Run("OPENAI_API_KEY fallback base URL and defaults", func(t *testing.T) {
		home := t.TempDir()
		writeTestFile(t, filepath.Join(home, ".codex", "auth.json"), `{
  "OPENAI_API_KEY": "sk-codex-direct",
  "tokens": {
    "access_token": "tok-ignored",
    "account_id": "acct-ignored"
  }
}`)

		spec, err := discoverCodexConfig(home)
		if err != nil {
			t.Fatalf("discoverCodexConfig failed: %v", err)
		}
		if spec == nil {
			t.Fatal("expected non-nil codex spec")
		}
		if spec.APIKey != "sk-codex-direct" {
			t.Fatalf("expected OPENAI_API_KEY to win, got %q", spec.APIKey)
		}
		if spec.BaseURL != "https://api.openai.com/v1" {
			t.Fatalf("expected default OpenAI base URL, got %q", spec.BaseURL)
		}
		if spec.ModelID != "gpt-6.2-sol" {
			t.Fatalf("expected default codex model, got %q", spec.ModelID)
		}
		if len(spec.Headers) != 0 {
			t.Fatalf("expected no ChatGPT-Account-Id header when using OPENAI_API_KEY, got %+v", spec.Headers)
		}
	})
}

func TestFindLocalModel(t *testing.T) {
	specs := []localModelSpec{
		{ProviderName: "codex", ModelID: "codex/gpt-6.2-sol", API: "openai-responses"},
		{ProviderName: "huanling-gpt-daily", ModelID: "huanling-gpt-daily/gpt-6.2-sol", API: "openai-completions"},
		{ProviderName: "anthropic", ModelID: "anthropic/claude-sonnet-4-5", API: "anthropic-messages"},
	}

	exact, err := findLocalModel(specs, "huanling-gpt-daily/gpt-6.2-sol")
	if err != nil {
		t.Fatalf("exact match failed: %v", err)
	}
	if exact.ModelID != "huanling-gpt-daily/gpt-6.2-sol" {
		t.Fatalf("unexpected exact match: %+v", exact)
	}

	suffix, err := findLocalModel(specs, "claude-sonnet-4-5")
	if err != nil {
		t.Fatalf("unique suffix match failed: %v", err)
	}
	if suffix.ModelID != "anthropic/claude-sonnet-4-5" {
		t.Fatalf("unexpected suffix match: %+v", suffix)
	}

	_, err = findLocalModel(specs, "gpt-6.2-sol")
	if err == nil {
		t.Fatal("expected ambiguous suffix error, got nil")
	}
	if !strings.Contains(err.Error(), "codex/gpt-6.2-sol") ||
		!strings.Contains(err.Error(), "huanling-gpt-daily/gpt-6.2-sol") ||
		!strings.Contains(err.Error(), "-list-models") {
		t.Fatalf("ambiguous error missing details: %v", err)
	}

	_, err = findLocalModel(specs, "does-not-exist")
	if !errors.Is(err, errLocalModelNotFound) {
		t.Fatalf("expected errLocalModelNotFound, got %v", err)
	}
}

func TestPickDefaultLocalGPT(t *testing.T) {
	specs := []localModelSpec{
		{ProviderName: "local", ModelID: "local/gpt-oss-120b", API: "openai-completions"},
		{ProviderName: "other", ModelID: "other/gpt-5.2", API: "openai-completions"},
		{ProviderName: "codex", ModelID: "codex/gpt-5.4", API: "openai-responses"},
		{ProviderName: "codex", ModelID: "codex/gpt-6.2-sol", API: "openai-responses"},
	}

	got, ok := pickDefaultLocalGPT(specs, "local/gpt-oss-120b")
	if !ok || got.ModelID != "codex/gpt-6.2-sol" {
		t.Fatalf("expected codex/gpt-6.2-sol, got %+v ok=%v", got, ok)
	}

	// Match rawID codex/gpt-6.2-sol under a gateway provider ahead of huanling-gpt-daily.
	magpieSpecs := []localModelSpec{
		{
			ProviderName: "magpie",
			ModelID:      "magpie/huanling-gpt-daily/gpt-6.2-sol",
			rawID:        "huanling-gpt-daily/gpt-6.2-sol",
			API:          "openai-completions",
		},
		{
			ProviderName: "magpie",
			ModelID:      "magpie/codex/gpt-6.2-sol",
			rawID:        "codex/gpt-6.2-sol",
			API:          "openai-responses",
		},
	}
	got, ok = pickDefaultLocalGPT(magpieSpecs, "")
	if !ok || got.ModelID != "magpie/codex/gpt-6.2-sol" || got.API != "openai-responses" {
		t.Fatalf("expected magpie/codex/gpt-6.2-sol (openai-responses), got %+v ok=%v", got, ok)
	}

	// Match rawID prefix codex/gpt-* case-insensitively under a gateway provider.
	magpiePrefix := []localModelSpec{
		{
			ProviderName: "magpie",
			ModelID:      "magpie/huanling-gpt-daily/gpt-6.2-sol",
			rawID:        "huanling-gpt-daily/gpt-6.2-sol",
			API:          "openai-completions",
		},
		{
			ProviderName: "magpie",
			ModelID:      "magpie/codex/gpt-5.4",
			rawID:        "codex/gpt-5.4",
			API:          "openai-responses",
		},
	}
	got, ok = pickDefaultLocalGPT(magpiePrefix, "")
	if !ok || got.ModelID != "magpie/codex/gpt-5.4" {
		t.Fatalf("expected magpie/codex/gpt-5.4, got %+v ok=%v", got, ok)
	}

	// Exclude gpt-oss when a real gpt-* exists.
	noCodex := []localModelSpec{
		{ProviderName: "local", ModelID: "local/gpt-oss-120b", API: "openai-completions"},
		{ProviderName: "other", ModelID: "other/gpt-4o", API: "openai-completions"},
	}
	got, ok = pickDefaultLocalGPT(noCodex, "")
	if !ok || got.ModelID != "other/gpt-4o" {
		t.Fatalf("expected real gpt model over gpt-oss, got %+v ok=%v", got, ok)
	}

	// Fallback to preferred then first spec if no gpt exists.
	nonGPT := []localModelSpec{
		{ProviderName: "ant", ModelID: "ant/claude-haiku", API: "anthropic-messages"},
		{ProviderName: "ant", ModelID: "ant/claude-sonnet", API: "anthropic-messages"},
	}
	got, ok = pickDefaultLocalGPT(nonGPT, "ant/claude-sonnet")
	if !ok || got.ModelID != "ant/claude-sonnet" {
		t.Fatalf("expected preferred model, got %+v ok=%v", got, ok)
	}
}

func TestResolveOptionsWithHome(t *testing.T) {
	t.Run("zero-flag auto-pick local GPT", func(t *testing.T) {
		clearHarnessEnv(t)
		home := t.TempDir()
		writeTestFile(t, filepath.Join(home, ".pi", "agent", "models.json"), `{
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

		var opts options
		if err := resolveOptionsWithHome(&opts, home); err != nil {
			t.Fatalf("resolveOptionsWithHome failed: %v", err)
		}
		if opts.provider != "openai-responses" {
			t.Fatalf("expected openai-responses, got %q", opts.provider)
		}
		if opts.model != "magpie/codex/gpt-6.2-sol" {
			t.Fatalf("expected magpie/codex/gpt-6.2-sol, got %q", opts.model)
		}
		if opts.effectiveModel() != "codex/gpt-6.2-sol" {
			t.Fatalf("expected upstream model codex/gpt-6.2-sol, got %q", opts.effectiveModel())
		}
		if opts.apiKey != "sk-magpie-key" || opts.headers["ChatGPT-Account-Id"] != "acct-pi-1" {
			t.Fatalf("unexpected auth/headers: key=%q headers=%+v", opts.apiKey, opts.headers)
		}
	})

	t.Run("explicit model selects openai-completions from pi models", func(t *testing.T) {
		clearHarnessEnv(t)
		home := t.TempDir()
		writeTestFile(t, filepath.Join(home, ".pi", "agent", "models.json"), `{
  "providers": {
    "huanling-gpt-daily": {
      "api": "openai-completions",
      "baseUrl": "https://huanling.example.com/v1",
      "apiKey": "sk-huanling-key",
      "models": [{ "id": "gpt-6.2-sol" }]
    },
    "codex": {
      "api": "openai-responses",
      "baseUrl": "https://chatgpt.com/backend-api/codex",
      "apiKey": "sk-codex-key",
      "models": [{ "id": "gpt-6.2-sol" }]
    }
  }
}`)

		opts := options{
			model:    "huanling-gpt-daily/gpt-6.2-sol",
			modelSet: true,
		}
		if err := resolveOptionsWithHome(&opts, home); err != nil {
			t.Fatalf("resolveOptionsWithHome failed: %v", err)
		}
		if opts.provider != "openai-completions" {
			t.Fatalf("expected openai-completions, got %q", opts.provider)
		}
		if opts.baseURL != "https://huanling.example.com/v1" {
			t.Fatalf("unexpected baseURL %q", opts.baseURL)
		}
		if opts.apiKey != "sk-huanling-key" {
			t.Fatalf("unexpected apiKey %q", opts.apiKey)
		}
		if opts.model != "huanling-gpt-daily/gpt-6.2-sol" {
			t.Fatalf("unexpected canonical model %q", opts.model)
		}
		if opts.effectiveModel() != "gpt-6.2-sol" {
			t.Fatalf("expected upstream model gpt-6.2-sol, got %q", opts.effectiveModel())
		}
	})

	t.Run("provider codex reads config.toml and auth.json", func(t *testing.T) {
		clearHarnessEnv(t)
		home := t.TempDir()
		writeTestFile(t, filepath.Join(home, ".codex", "auth.json"), `{
  "tokens": {
    "access_token": "tok-codex-secret",
    "account_id": "acct-codex-999"
  }
}`)
		writeTestFile(t, filepath.Join(home, ".codex", "config.toml"), `
model = "gpt-6.2-sol"
openai_base_url = "https://chatgpt.com/backend-api/codex"
`)

		opts := options{
			provider:    "codex",
			providerSet: true,
		}
		if err := resolveOptionsWithHome(&opts, home); err != nil {
			t.Fatalf("resolveOptionsWithHome failed: %v", err)
		}
		if opts.provider != "openai-responses" {
			t.Fatalf("expected openai-responses, got %q", opts.provider)
		}
		if opts.baseURL != "https://chatgpt.com/backend-api/codex" {
			t.Fatalf("unexpected baseURL %q", opts.baseURL)
		}
		if opts.apiKey != "tok-codex-secret" {
			t.Fatalf("unexpected apiKey %q", opts.apiKey)
		}
		if opts.headers["ChatGPT-Account-Id"] != "acct-codex-999" {
			t.Fatalf("missing ChatGPT-Account-Id header: %+v", opts.headers)
		}
		if opts.model != "gpt-6.2-sol" {
			t.Fatalf("unexpected model %q", opts.model)
		}
	})
}

func TestListModelsNeverLeaksSecrets(t *testing.T) {
	clearHarnessEnv(t)
	home := t.TempDir()

	piKey := "sk-super-secret-pi-key-987654"
	piHeader := "Bearer top-secret-pi-header"
	codexToken := "eyJ-super-secret-codex-token"
	codexAccount := "acct-secret-xyz-999"

	writeTestFile(t, filepath.Join(home, ".pi", "agent", "models.json"), `{
  "providers": {
    "huanling-gpt-daily": {
      "api": "openai-completions",
      "baseUrl": "https://huanling.example.com/v1",
      "apiKey": "`+piKey+`",
      "headers": { "Authorization": "`+piHeader+`" },
      "models": [{ "id": "gpt-6.2-sol", "name": "GPT 6.2 Sol" }]
    }
  }
}`)
	writeTestFile(t, filepath.Join(home, ".codex", "auth.json"), `{
  "tokens": {
    "access_token": "`+codexToken+`",
    "account_id": "`+codexAccount+`"
  }
}`)
	writeTestFile(t, filepath.Join(home, ".codex", "config.toml"), `
model = "gpt-6.2-sol"
openai_base_url = "https://chatgpt.com/backend-api/codex"
`)

	var buf bytes.Buffer
	if err := printLocalModels(&buf, home); err != nil {
		t.Fatalf("printLocalModels failed: %v", err)
	}

	out := buf.String()
	for _, want := range []string{"MODEL_ID", "PROVIDER", "API", "BASE_URL", "SOURCE", "huanling-gpt-daily/gpt-6.2-sol", "openai-completions", "openai-responses", "pi-models", "codex"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected output to contain %q, got:\n%s", want, out)
		}
	}
	for _, secret := range []string{piKey, piHeader, codexToken, codexAccount, "ChatGPT-Account-Id", "Authorization"} {
		if strings.Contains(out, secret) {
			t.Fatalf("output leaked secret %q:\n%s", secret, out)
		}
	}

	opts, err := parseOptions([]string{"-list-models"})
	if err != nil {
		t.Fatalf("parseOptions -list-models failed: %v", err)
	}
	if !opts.listModels {
		t.Fatal("expected listModels=true")
	}
}

func writeTestTrace(t *testing.T, rootDir, sessionID, provider, modelName, workDir, firstPrompt string, steps int, updatedAt time.Time) {
	t.Helper()
	tracePath := filepath.Join(rootDir, sessionID, "trace.jsonl")
	ts := updatedAt.UTC().Format(time.RFC3339Nano)

	startLine, err := json.Marshal(map[string]any{
		"type":       "session_start",
		"ts":         ts,
		"session_id": sessionID,
		"provider":   provider,
		"model":      modelName,
		"work_dir":   workDir,
	})
	if err != nil {
		t.Fatalf("marshal session_start: %v", err)
	}

	var lines []string
	lines = append(lines, string(startLine))

	if firstPrompt != "" {
		userLine, err := json.Marshal(map[string]any{
			"type": "user_message",
			"ts":   ts,
			"turn": 1,
			"text": firstPrompt,
		})
		if err != nil {
			t.Fatalf("marshal user_message: %v", err)
		}
		lines = append(lines, string(userLine))

		summaryLine, err := json.Marshal(map[string]any{
			"type":        "turn_summary",
			"ts":          ts,
			"turn":        1,
			"steps":       steps,
			"stop_reason": "end_turn",
		})
		if err != nil {
			t.Fatalf("marshal turn_summary: %v", err)
		}
		lines = append(lines, string(summaryLine))
	}

	writeTestFile(t, tracePath, strings.Join(lines, "\n")+"\n")
	if err := os.Chtimes(tracePath, updatedAt, updatedAt); err != nil {
		t.Fatalf("chtimes %s: %v", tracePath, err)
	}
}

func TestListSessionsFlagAndPrint(t *testing.T) {
	clearHarnessEnv(t)
	traceDir := t.TempDir()

	opts, err := parseOptions([]string{"-list-sessions", "-trace-dir", traceDir})
	if err != nil {
		t.Fatalf("parseOptions -list-sessions failed without API keys: %v", err)
	}
	if !opts.listSessions || opts.traceDir != traceDir {
		t.Fatalf("unexpected opts: %+v", opts)
	}

	t1 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 21, 12, 30, 0, 0, time.UTC)
	longPrompt := "Line one\nline two\twith extra spaces that certainly exceeds sixty characters in total length"

	writeTestTrace(t, traceDir, "sess-older", "openai-responses", "codex/gpt-6.2-sol", "/tmp/work1", "short prompt", 2, t1)
	writeTestTrace(t, traceDir, "sess-newer", "anthropic-messages", "anthropic-proxy/claude-sonnet-4-5", "/tmp/work2", longPrompt, 5, t2)

	var buf bytes.Buffer
	if err := printSavedSessions(&buf, traceDir); err != nil {
		t.Fatalf("printSavedSessions failed: %v", err)
	}

	out := buf.String()
	for _, want := range []string{"SESSION_ID", "TURNS", "STEPS", "MODEL", "UPDATED", "PROMPT", "sess-newer", "sess-older", "anthropic-proxy/claude-sonnet-4-5", "codex/gpt-6.2-sol"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected output to contain %q, got:\n%s", want, out)
		}
	}

	// Newer session should appear before older session, and prompt should be single-line truncated.
	newerIdx := strings.Index(out, "sess-newer")
	olderIdx := strings.Index(out, "sess-older")
	if newerIdx < 0 || olderIdx < 0 || newerIdx > olderIdx {
		t.Fatalf("expected sess-newer before sess-older, got:\n%s", out)
	}
	if strings.Contains(out, "total length") {
		t.Fatalf("expected long prompt to be truncated, got:\n%s", out)
	}
	if !strings.Contains(out, "...") {
		t.Fatalf("expected truncated prompt ellipsis, got:\n%s", out)
	}
}

func TestResolveResumeSessionID(t *testing.T) {
	traceDir := t.TempDir()
	if _, err := resolveResumeSessionID(traceDir, ""); err == nil || !strings.Contains(err.Error(), "no saved sessions found") {
		t.Fatalf("expected no saved sessions error on empty dir, got %v", err)
	}

	t1 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)

	writeTestTrace(t, traceDir, "alpha-111", "openai-responses", "gpt-6.2-sol", "/tmp/a1", "first", 1, t1)
	writeTestTrace(t, traceDir, "alpha-222", "openai-responses", "gpt-6.2-sol", "/tmp/a2", "second", 2, t2)
	writeTestTrace(t, traceDir, "beta-999", "openai-responses", "gpt-6.2-sol", "/tmp/b9", "third", 3, t3)

	// -continue (empty query) picks the latest session.
	got, err := resolveResumeSessionID(traceDir, "")
	if err != nil {
		t.Fatalf("resolveResumeSessionID -continue failed: %v", err)
	}
	if got != "beta-999" {
		t.Fatalf("expected latest session beta-999, got %q", got)
	}

	// Exact match.
	got, err = resolveResumeSessionID(traceDir, "alpha-111")
	if err != nil || got != "alpha-111" {
		t.Fatalf("expected exact match alpha-111, got %q err=%v", got, err)
	}

	// Unique prefix match.
	got, err = resolveResumeSessionID(traceDir, "alpha-2")
	if err != nil || got != "alpha-222" {
		t.Fatalf("expected unique prefix alpha-222, got %q err=%v", got, err)
	}

	// Ambiguous prefix error.
	if _, err := resolveResumeSessionID(traceDir, "alpha-"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguous prefix error, got %v", err)
	}

	// Missing session error.
	if _, err := resolveResumeSessionID(traceDir, "missing-id"); err == nil || !strings.Contains(err.Error(), "missing-id") {
		t.Fatalf("expected missing session error, got %v", err)
	}
}

func TestResumeOptionsAndInheritance(t *testing.T) {
	t.Run("reject -resume and -continue together", func(t *testing.T) {
		clearHarnessEnv(t)
		if _, err := parseOptions([]string{"-resume", "sess-1", "-continue"}); err == nil || !strings.Contains(err.Error(), "-resume") {
			t.Fatalf("expected error for -resume + -continue in parseOptions, got %v", err)
		}

		opts := options{resume: "sess-1", continueLast: true, traceDir: t.TempDir()}
		if err := resolveOptionsWithHome(&opts, t.TempDir()); err == nil || !strings.Contains(err.Error(), "-resume") {
			t.Fatalf("expected error for -resume + -continue in resolveOptionsWithHome, got %v", err)
		}
	})

	t.Run("-continue inherits Meta.Model and Meta.WorkDir", func(t *testing.T) {
		clearHarnessEnv(t)
		home := t.TempDir()
		traceDir := t.TempDir()
		savedWorkDir := filepath.Join(t.TempDir(), "project-a")

		writeTestFile(t, filepath.Join(home, ".pi", "agent", "models.json"), `{
  "providers": {
    "magpie": {
      "baseUrl": "https://magpie.example.com/v1",
      "apiKey": "sk-magpie-key",
      "models": [
        { "id": "codex/gpt-6.2-sol", "api": "openai-responses" }
      ]
    },
    "anthropic-proxy": {
      "api": "anthropic-messages",
      "baseUrl": "https://anthropic.example.com",
      "apiKey": "sk-ant-proxy",
      "models": [
        { "id": "claude-sonnet-4-5" }
      ]
    }
  }
}`)

		tOld := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
		tNew := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
		writeTestTrace(t, traceDir, "sess-old", "openai-responses", "codex/gpt-6.2-sol", "/tmp/old", "old", 1, tOld)
		writeTestTrace(t, traceDir, "sess-new", "anthropic-messages", "anthropic-proxy/claude-sonnet-4-5", savedWorkDir, "new", 2, tNew)

		opts := options{
			traceDir:     traceDir,
			continueLast: true,
		}
		if err := resolveOptionsWithHome(&opts, home); err != nil {
			t.Fatalf("resolveOptionsWithHome failed: %v", err)
		}
		if opts.resumeSessionID != "sess-new" {
			t.Fatalf("expected resumeSessionID sess-new, got %q", opts.resumeSessionID)
		}
		if opts.provider != "anthropic-messages" || opts.model != "anthropic-proxy/claude-sonnet-4-5" {
			t.Fatalf("expected inherited model anthropic-proxy/claude-sonnet-4-5, got provider=%q model=%q", opts.provider, opts.model)
		}
		wantCwd, _ := filepath.Abs(savedWorkDir)
		if opts.cwd != wantCwd {
			t.Fatalf("expected inherited cwd %q, got %q", wantCwd, opts.cwd)
		}
	})

	t.Run("-resume respects explicit -cwd and -model, and falls back when Meta.Model is absent", func(t *testing.T) {
		clearHarnessEnv(t)
		home := t.TempDir()
		traceDir := t.TempDir()
		savedWorkDir := filepath.Join(t.TempDir(), "saved-dir")
		explicitWorkDir := filepath.Join(t.TempDir(), "explicit-dir")

		writeTestFile(t, filepath.Join(home, ".pi", "agent", "models.json"), `{
  "providers": {
    "magpie": {
      "baseUrl": "https://magpie.example.com/v1",
      "apiKey": "sk-magpie-key",
      "models": [
        { "id": "codex/gpt-6.2-sol", "api": "openai-responses" },
        { "id": "huanling-gpt-daily/gpt-6.2-sol", "api": "openai-completions" }
      ]
    }
  }
}`)

		now := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
		writeTestTrace(t, traceDir, "sess-missing-model", "openai-completions", "removed-provider/old-model", savedWorkDir, "hello", 1, now)

		// Explicit -cwd wins; missing Meta.Model falls back to default local GPT.
		opts := options{
			traceDir: traceDir,
			resume:   "sess-missing",
			cwd:      explicitWorkDir,
			cwdSet:   true,
		}
		if err := resolveOptionsWithHome(&opts, home); err != nil {
			t.Fatalf("resolveOptionsWithHome failed: %v", err)
		}
		if opts.resumeSessionID != "sess-missing-model" {
			t.Fatalf("expected prefix match sess-missing-model, got %q", opts.resumeSessionID)
		}
		wantExplicitCwd, _ := filepath.Abs(explicitWorkDir)
		if opts.cwd != wantExplicitCwd {
			t.Fatalf("expected explicit cwd %q to be preserved, got %q", wantExplicitCwd, opts.cwd)
		}
		if opts.model != "magpie/codex/gpt-6.2-sol" || opts.provider != "openai-responses" {
			t.Fatalf("expected fallback to magpie/codex/gpt-6.2-sol, got provider=%q model=%q", opts.provider, opts.model)
		}

		// Explicit -model overrides Meta.Model while inheriting Meta.WorkDir.
		optsExplicitModel := options{
			traceDir: traceDir,
			resume:   "sess-missing-model",
			model:    "huanling-gpt-daily/gpt-6.2-sol",
			modelSet: true,
		}
		if err := resolveOptionsWithHome(&optsExplicitModel, home); err != nil {
			t.Fatalf("resolveOptionsWithHome with explicit model failed: %v", err)
		}
		if optsExplicitModel.model != "magpie/huanling-gpt-daily/gpt-6.2-sol" || optsExplicitModel.provider != "openai-completions" {
			t.Fatalf("expected explicit model magpie/huanling-gpt-daily/gpt-6.2-sol, got provider=%q model=%q", optsExplicitModel.provider, optsExplicitModel.model)
		}
		wantSavedCwd, _ := filepath.Abs(savedWorkDir)
		if optsExplicitModel.cwd != wantSavedCwd {
			t.Fatalf("expected inherited cwd %q, got %q", wantSavedCwd, optsExplicitModel.cwd)
		}
	})
}

func TestInspectFlagsAndPrintSessionInspection(t *testing.T) {
	clearHarnessEnv(t)
	traceDir := t.TempDir()

	opts, err := parseOptions([]string{"-inspect", "latest", "-inspect-full", "-trace-dir", traceDir})
	if err != nil {
		t.Fatalf("parseOptions -inspect failed without API keys: %v", err)
	}
	if opts.inspect != "latest" || !opts.inspectFull || opts.traceDir != traceDir {
		t.Fatalf("unexpected inspect opts: %+v", opts)
	}

	// Legacy session without prompt.json.
	tOld := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	writeTestTrace(t, traceDir, "sess-legacy", "openai-responses", "gpt-6.2-sol", "/tmp/legacy", "legacy prompt", 1, tOld)

	var legacyBuf bytes.Buffer
	if err := printSessionInspection(&legacyBuf, traceDir, "sess-legacy", false); err != nil {
		t.Fatalf("printSessionInspection legacy failed: %v", err)
	}
	if !strings.Contains(legacyBuf.String(), "no prompt.json") {
		t.Fatalf("expected legacy prompt.json note, got:\n%s", legacyBuf.String())
	}

	// Full session with prompt.json, reconstructed default call #1, opt-in dumped call #2, code_step, host_call, compaction, model_change, and turn_summary.
	sessionID := "sess-inspect-2026"
	workDir := t.TempDir()
	tw, err := hydrion.NewTraceWriter(traceDir, sessionID, hydrion.SessionMeta{
		SessionID:       sessionID,
		Provider:        "anthropic-messages",
		Model:           "claude-sonnet-4-5",
		ReasoningEffort: "medium",
		WorkDir:         workDir,
		Sandbox:         hydrion.SandboxSpec{Name: "bun", RuntimeInfo: "bun 1.2.0"},
	})
	if err != nil {
		t.Fatalf("NewTraceWriter failed: %v", err)
	}
	if err := tw.SavePromptSnapshot(hydrion.PromptSnapshot{
		SessionID:    sessionID,
		Provider:     "anthropic-messages",
		Model:        "claude-sonnet-4-5",
		WorkDir:      workDir,
		Sandbox:      hydrion.SandboxSpec{Name: "bun", RuntimeInfo: "bun 1.2.0"},
		SystemPrompt: "SYSTEM_PROMPT_MARKER",
		Tools:        []model.ToolDef{hydrion.RunCodeToolDef()},
		SDKDecls:     "declare namespace host { function ping(): Promise<string>; }",
	}); err != nil {
		t.Fatalf("SavePromptSnapshot failed: %v", err)
	}

	if err := tw.RecordUserMessage(1, "inspect me", "ENV_HEADER\n\ninspect me"); err != nil {
		t.Fatalf("RecordUserMessage failed: %v", err)
	}
	if err := tw.RecordLLMCall(hydrion.LLMCallSnapshot{
		CallSeq:    1,
		Turn:       1,
		Step:       0,
		DurationMS: 123,
		StopReason: "tool_use",
		Usage: model.Usage{
			InputTokens:     100,
			CacheReadTokens: 400,
			OutputTokens:    50,
		},
		Request: model.Request{
			Model:  "claude-sonnet-4-5",
			System: "SYSTEM_PROMPT_MARKER",
			Messages: []model.Message{
				{
					Role:   model.RoleUser,
					Blocks: []model.Block{{Kind: model.BlockText, Text: "UNWRITTEN_CALL1_PAYLOAD"}},
				},
			},
		},
	}); err != nil {
		t.Fatalf("RecordLLMCall #1 failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(traceDir, sessionID, "llm_calls", "call_001.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no llm_calls/call_001.json when DumpLLMRequests is false, stat err=%v", err)
	}

	if err := tw.RecordAssistantMessage(1, model.Message{
		Role: model.RoleAssistant,
		Blocks: []model.Block{
			{
				Kind:  model.BlockToolCall,
				ID:    "call_1",
				Name:  "run_code",
				Input: json.RawMessage(`{"intent":"check workspace","code":"console.log('hi')"}`),
			},
		},
	}); err != nil {
		t.Fatalf("RecordAssistantMessage failed: %v", err)
	}

	scriptPath, outPath, relScript, err := tw.PrepareStepScript(1, 1, "check workspace", "console.log('SCRIPT_BODY_MARKER')")
	if err != nil {
		t.Fatalf("PrepareStepScript failed: %v", err)
	}
	if err := tw.RecordHostCall(hydrion.HostCallRecord{
		Turn:          1,
		Step:          1,
		Seq:           1,
		Capability:    "workspace.read_file",
		Risk:          hydrion.RiskReadOnly,
		Approval:      "auto",
		Args:          json.RawMessage(`{"path":"README.md"}`),
		OK:            true,
		DurationMS:    7,
		ResultPreview: `{"content":"hello"}`,
	}); err != nil {
		t.Fatalf("RecordHostCall failed: %v", err)
	}
	if err := tw.RecordStepResult(1, 1, "check workspace", relScript, outPath, hydrion.ExecResult{
		ScriptPath: relScript,
		Stdout:     "STEP_OUTPUT_MARKER\n",
		ExitCode:   0,
		Duration:   42 * time.Millisecond,
	}); err != nil {
		t.Fatalf("RecordStepResult failed: %v", err)
	}
	_ = scriptPath
	if err := tw.RecordToolResults(1, []model.Block{
		{Kind: model.BlockToolResult, ToolUseID: "call_1", Text: "exit=0"},
	}); err != nil {
		t.Fatalf("RecordToolResults failed: %v", err)
	}
	if err := tw.RecordTurnSummary(1, 1, model.Usage{InputTokens: 100, CacheReadTokens: 400, OutputTokens: 50}, "end_turn", ""); err != nil {
		t.Fatalf("RecordTurnSummary failed: %v", err)
	}

	if err := tw.RecordCompaction(hydrion.CompactionRecord{
		Turn:         1,
		Summary:      "COMPACT_SUMMARY_MARKER",
		FirstKeptSeq: 2,
		TokensBefore: 12000,
	}); err != nil {
		t.Fatalf("RecordCompaction failed: %v", err)
	}
	if err := tw.RecordModelChange(hydrion.ModelChangeRecord{
		Turn:            2,
		Provider:        "openai-responses",
		Model:           "codex/gpt-6.2-sol",
		ReasoningEffort: "high",
	}); err != nil {
		t.Fatalf("RecordModelChange failed: %v", err)
	}

	// Enable opt-in request dumping for call #2.
	tw.SetDumpLLMRequests(true)
	if err := tw.RecordLLMCall(hydrion.LLMCallSnapshot{
		CallSeq:    2,
		Turn:       2,
		Step:       1,
		DurationMS: 55,
		StopReason: "end_turn",
		Usage: model.Usage{
			InputTokens:     200,
			CacheReadTokens: 200,
			OutputTokens:    25,
		},
		Request: model.Request{
			Model:  "codex/gpt-6.2-sol",
			System: "SYSTEM_PROMPT_MARKER",
			Messages: []model.Message{
				{
					Role:   model.RoleUser,
					Blocks: []model.Block{{Kind: model.BlockText, Text: "OUTBOUND_USER_PAYLOAD"}},
				},
			},
		},
	}); err != nil {
		t.Fatalf("RecordLLMCall #2 failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(traceDir, sessionID, "llm_calls", "call_002.json")); err != nil {
		t.Fatalf("expected llm_calls/call_002.json when DumpLLMRequests is true, stat err=%v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tw.Close failed: %v", err)
	}

	// Ensure sess-inspect-2026 is the latest trace by mtime.
	tNew := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(traceDir, sessionID, "trace.jsonl"), tNew, tNew); err != nil {
		t.Fatalf("chtimes failed: %v", err)
	}

	var compactBuf bytes.Buffer
	if err := printSessionInspection(&compactBuf, traceDir, "sess-inspect", false); err != nil {
		t.Fatalf("printSessionInspection prefix failed: %v", err)
	}
	compactOut := compactBuf.String()
	for _, want := range []string{
		"SESSION_ID: " + sessionID,
		"VERSION:    v2",
		"REASONING:  high",
		"SYSTEM_PROMPT_MARKER",
		"run_code",
		"declare namespace host { function ping(): Promise<string>; }",
		"[seq #1] [turn 1] user_message",
		"llm_call #1",
		"model=claude-sonnet-4-5",
		"cache_hit=80.0%",
		"[seq #2] [turn 1] assistant_message",
		"SCRIPT_BODY_MARKER",
		"STEP_OUTPUT_MARKER",
		"  ↳ [host] workspace.read_file",
		"compaction tokens_before=12000 first_kept_seq=2",
		"COMPACT_SUMMARY_MARKER",
		"model_change provider=openai-responses model=codex/gpt-6.2-sol reasoning_effort=high",
		"llm_call #2",
		"llm_calls/call_002.json",
	} {
		if !strings.Contains(compactOut, want) {
			t.Fatalf("expected compact inspect output to contain %q, got:\n%s", want, compactOut)
		}
	}
	if strings.Contains(compactOut, "llm_calls/call_001.json") {
		t.Fatalf("did not expect llm_calls/call_001.json in compact inspect output, got:\n%s", compactOut)
	}
	if strings.Contains(compactOut, "OUTBOUND_USER_PAYLOAD") {
		t.Fatalf("did not expect full outbound messages without -inspect-full, got:\n%s", compactOut)
	}

	var fullBuf bytes.Buffer
	if err := printSessionInspection(&fullBuf, traceDir, "latest", true); err != nil {
		t.Fatalf("printSessionInspection latest full failed: %v", err)
	}
	fullOut := fullBuf.String()
	// Call #1 should reconstruct ENV_HEADER + inspect me from trace.jsonl (not UNWRITTEN_CALL1_PAYLOAD).
	call1Start := strings.Index(fullOut, "llm_call #1")
	call2Start := strings.Index(fullOut, "llm_call #2")
	if call1Start < 0 || call2Start < 0 || call2Start <= call1Start {
		t.Fatalf("expected llm_call #1 before llm_call #2 in:\n%s", fullOut)
	}
	call1Section := fullOut[call1Start:call2Start]
	if !strings.Contains(call1Section, "ENV_HEADER") || !strings.Contains(call1Section, "inspect me") {
		t.Fatalf("expected reconstructed ENV_HEADER + inspect me in call #1 section, got:\n%s", call1Section)
	}
	if strings.Contains(call1Section, "UNWRITTEN_CALL1_PAYLOAD") {
		t.Fatalf("did not expect unwritten payload in reconstructed call #1 section, got:\n%s", call1Section)
	}

	// Call #2 should display OUTBOUND_USER_PAYLOAD loaded from llm_calls/call_002.json.
	call2Section := fullOut[call2Start:]
	if !strings.Contains(call2Section, "OUTBOUND_USER_PAYLOAD") || !strings.Contains(call2Section, "llm_calls/call_002.json") {
		t.Fatalf("expected OUTBOUND_USER_PAYLOAD and llm_calls/call_002.json in call #2 section, got:\n%s", call2Section)
	}

	insp, err := hydrion.InspectTrace(traceDir, sessionID)
	if err != nil {
		t.Fatalf("InspectTrace failed: %v", err)
	}
	if len(insp.LLMCalls) < 1 || len(insp.LLMCalls[0].Request.Messages) == 0 ||
		insp.LLMCalls[0].Request.Messages[0].Blocks[0].Text != "ENV_HEADER\n\ninspect me" {
		t.Fatalf("expected reconstructed call #1 message to be %q, got %+v", "ENV_HEADER\\n\\ninspect me", insp.LLMCalls)
	}
}

func TestMCPFlagsAndConfigParsing(t *testing.T) {
	clearHarnessEnv(t)
	t.Setenv("OPENAI_API_KEY", "sk-test-mcp")

	cfgPath := filepath.Join(t.TempDir(), "mcp.json")
	writeTestFile(t, cfgPath, `{
  "mcpServers": {
    "beta": {
      "command": "node",
      "args": ["beta.js", "--port", "9000"],
      "env": {"FOO": "bar"}
    },
    "alpha": {
      "command": "/usr/local/bin/alpha-mcp"
    }
  }
}`)

	opts, err := parseOptions([]string{
		"-provider", "openai",
		"-mcp-config", cfgPath,
		"-mcp", "gamma=python3 -m gamma_mcp --stdio",
		"-mcp", "delta=echo hello",
		"-auto-approve",
	})
	if err != nil {
		t.Fatalf("parseOptions with -mcp/-mcp-config failed: %v", err)
	}
	if !opts.autoApprove {
		t.Fatal("expected autoApprove=true")
	}
	if opts.mcpConfig != cfgPath {
		t.Fatalf("unexpected mcpConfig: %q", opts.mcpConfig)
	}
	if len(opts.mcpSpecs) != 2 {
		t.Fatalf("expected 2 -mcp flags, got %v", opts.mcpSpecs)
	}

	configs, err := loadMCPServerConfigs(opts.mcpConfig, opts.mcpSpecs)
	if err != nil {
		t.Fatalf("loadMCPServerConfigs failed: %v", err)
	}
	if len(configs) != 4 {
		t.Fatalf("expected 4 MCP server configs, got %d: %+v", len(configs), configs)
	}
	if configs[0].Name != "alpha" || configs[1].Name != "beta" || configs[2].Name != "gamma" || configs[3].Name != "delta" {
		t.Fatalf("unexpected server order/names: %+v", configs)
	}
	if configs[2].Command != "python3" || len(configs[2].Args) != 3 || configs[2].Args[2] != "--stdio" {
		t.Fatalf("unexpected parsed gamma spec: %+v", configs[2])
	}

	if _, err := loadMCPServerConfigs("", []string{"missing-equals"}); err == nil {
		t.Fatal("expected error for malformed -mcp spec")
	}
}

func TestTerminalApprover(t *testing.T) {
	req := hydrion.ApprovalRequest{
		Turn:       1,
		Step:       2,
		Capability: "workspace.write_file",
		Risk:       hydrion.RiskMutating,
		Args:       json.RawMessage(`{"path":"note.txt","content":"hi"}`),
	}

	t.Run("autoApprove allows immediately", func(t *testing.T) {
		var errBuf bytes.Buffer
		approver := newTerminalApprover(true, nil, nil, &errBuf)
		allowed, reason := approver(context.Background(), req)
		if !allowed || reason != "" {
			t.Fatalf("expected auto-approve to allow, got allowed=%v reason=%q", allowed, reason)
		}
		if errBuf.Len() != 0 {
			t.Fatalf("expected no prompt output on auto-approve, got %q", errBuf.String())
		}
	})

	t.Run("REPL allow and deny via lines channel", func(t *testing.T) {
		lines := make(chan stdinLine, 3)
		lines <- stdinLine{text: "y"}
		lines <- stdinLine{text: "YES"}
		lines <- stdinLine{text: "n"}

		var errBuf bytes.Buffer
		approver := newTerminalApprover(false, lines, nil, &errBuf)

		for _, tc := range []struct {
			wantAllowed bool
			wantReason  string
		}{
			{true, ""},
			{true, ""},
			{false, "denied by user"},
		} {
			allowed, reason := approver(context.Background(), req)
			if allowed != tc.wantAllowed || reason != tc.wantReason {
				t.Fatalf("got allowed=%v reason=%q, want allowed=%v reason=%q",
					allowed, reason, tc.wantAllowed, tc.wantReason)
			}
		}
		if !strings.Contains(errBuf.String(), "[approve] workspace.write_file (mutating)") ||
			!strings.Contains(errBuf.String(), "Allow? [y/N]: ") {
			t.Fatalf("unexpected approval prompt output:\n%s", errBuf.String())
		}
	})

	t.Run("REPL canceled context", func(t *testing.T) {
		lines := make(chan stdinLine)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		var errBuf bytes.Buffer
		approver := newTerminalApprover(false, lines, nil, &errBuf)
		allowed, reason := approver(ctx, req)
		if allowed || reason != "canceled" {
			t.Fatalf("expected canceled denial, got allowed=%v reason=%q", allowed, reason)
		}
	})

	t.Run("single-shot non-TTY fails closed", func(t *testing.T) {
		regularFile := filepath.Join(t.TempDir(), "stdin.txt")
		writeTestFile(t, regularFile, "y\n")
		f, err := os.Open(regularFile)
		if err != nil {
			t.Fatalf("open regularFile: %v", err)
		}
		defer f.Close()

		var errBuf bytes.Buffer
		approver := newTerminalApprover(false, nil, f, &errBuf)
		allowed, reason := approver(context.Background(), req)
		if allowed || reason != "mutating capability requires interactive terminal approval or -auto-approve" {
			t.Fatalf("expected non-TTY fail closed, got allowed=%v reason=%q", allowed, reason)
		}
	})
}

func TestRenderEventStepStartPrintsCode(t *testing.T) {
	var outBuf, errBuf bytes.Buffer
	var state turnRenderState

	renderEventTo(&outBuf, &errBuf, &state, hydrion.Event{
		Kind:       hydrion.EventStepStart,
		Step:       1,
		Intent:     "Inspect workspace files",
		Code:       "const x = 'sk-ant-secret-123456';\nconsole.log(42);\n",
		ScriptPath: "/tmp/trace/steps/001_inspect.ts",
	})
	renderEventTo(&outBuf, &errBuf, &state, hydrion.Event{
		Kind:   hydrion.EventStepChunk,
		Step:   1,
		Stream: "stdout",
		Text:   "42\n",
	})
	renderEventTo(&outBuf, &errBuf, &state, hydrion.Event{
		Kind: hydrion.EventTextDelta,
		Text: "Done",
	})

	gotErr := errBuf.String()
	for _, want := range []string{
		"[step 001] Inspect workspace files (/tmp/trace/steps/001_inspect.ts)",
		"--- code ---",
		"const x = '[REDACTED]';",
		"console.log(42);",
		"--- output ---",
		"42",
	} {
		if !strings.Contains(gotErr, want) {
			t.Fatalf("stderr missing %q in:\n%s", want, gotErr)
		}
	}
	if strings.Contains(gotErr, "sk-ant-secret-123456") {
		t.Fatalf("stderr leaked secret in:\n%s", gotErr)
	}
	if outBuf.String() != "Done" {
		t.Fatalf("stdout = %q, want %q", outBuf.String(), "Done")
	}
}

type stubModelClient struct{}

func (stubModelClient) Provider() string { return "stub" }
func (stubModelClient) Stream(context.Context, model.Request, func(model.StreamEvent)) (model.Response, error) {
	return model.Response{}, errors.New("unused")
}

type stubSandbox struct{}

func (stubSandbox) Spec() hydrion.SandboxSpec {
	return hydrion.SandboxSpec{Name: "stub", Language: "typescript"}
}
func (stubSandbox) Exec(context.Context, hydrion.ExecRequest, func(hydrion.StreamChunk)) (hydrion.ExecResult, error) {
	return hydrion.ExecResult{}, nil
}
func (stubSandbox) Close(context.Context) error { return nil }

func TestNoWorkspaceCapsSwitch(t *testing.T) {
	clearHarnessEnv(t)
	t.Setenv("OPENAI_API_KEY", "sk-test-noworkspace")

	workDir := t.TempDir()

	// By default in local-bun CLI sessions, redundant host.workspace.* capabilities are skipped.
	defaultOpts, err := parseOptions([]string{"-provider", "openai", "-cwd", workDir})
	if err != nil {
		t.Fatalf("parseOptions default failed: %v", err)
	}
	if defaultOpts.workspaceCaps || defaultOpts.noWorkspaceCaps || defaultOpts.readOnly {
		t.Fatalf("unexpected default switches: %+v", defaultOpts)
	}
	if leanCaps := collectCapabilities(defaultOpts, nil); len(leanCaps) != 0 {
		t.Fatalf("expected 0 default capabilities in lean local-bun mode, got %+v", leanCaps)
	}

	// -workspace-caps opts into mounting host.workspace.read_file and host.workspace.write_file.
	wsOpts, err := parseOptions([]string{"-provider", "openai", "-cwd", workDir, "-workspace-caps"})
	if err != nil {
		t.Fatalf("parseOptions -workspace-caps failed: %v", err)
	}
	if !wsOpts.workspaceCaps {
		t.Fatal("expected wsOpts.workspaceCaps=true")
	}
	mountedCaps := collectCapabilities(wsOpts, nil)
	if len(mountedCaps) != 2 || mountedCaps[0].FullName() != "workspace.read_file" || mountedCaps[1].FullName() != "workspace.write_file" {
		t.Fatalf("unexpected -workspace-caps capabilities: %+v", mountedCaps)
	}

	// -no-workspace-caps remains accepted for backward CLI compatibility and overrides -workspace-caps.
	overrideOpts, err := parseOptions([]string{"-provider", "openai", "-cwd", workDir, "-workspace-caps", "-no-workspace-caps"})
	if err != nil {
		t.Fatalf("parseOptions -no-workspace-caps failed: %v", err)
	}
	if !overrideOpts.noWorkspaceCaps {
		t.Fatal("expected overrideOpts.noWorkspaceCaps=true")
	}
	if pureCaps := collectCapabilities(overrideOpts, nil); len(pureCaps) != 0 {
		t.Fatalf("expected 0 capabilities when -no-workspace-caps overrides, got %+v", pureCaps)
	}

	// -workspace-caps + -read-only filters out mutating capabilities (workspace.write_file).
	roWsOpts, err := parseOptions([]string{"-provider", "openai", "-cwd", workDir, "-workspace-caps", "-read-only"})
	if err != nil {
		t.Fatalf("parseOptions -workspace-caps -read-only failed: %v", err)
	}
	if !roWsOpts.readOnly || !roWsOpts.workspaceCaps {
		t.Fatalf("expected readOnly=true and workspaceCaps=true, got %+v", roWsOpts)
	}
	roCaps := collectCapabilities(roWsOpts, nil)
	if len(roCaps) != 1 || roCaps[0].FullName() != "workspace.read_file" {
		t.Fatalf("expected only workspace.read_file in -read-only -workspace-caps mode, got %+v", roCaps)
	}

	traceDir := t.TempDir()
	sess, err := hydrion.NewSession(stubModelClient{}, stubSandbox{}, hydrion.Config{
		Model:    "gpt-test",
		WorkDir:  workDir,
		TraceDir: traceDir,
		Bridge:   nil,
	})
	if err != nil {
		t.Fatalf("NewSession with nil Bridge failed: %v", err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	snap := sess.PromptSnapshot()
	if !strings.Contains(snap.RuntimeDecls, "editFile") {
		t.Fatalf("expected RuntimeDecls to include editFile for stub typescript sandbox, got %q", snap.RuntimeDecls)
	}
	if snap.SDKDecls != "" {
		t.Fatalf("expected empty SDKDecls, got %q", snap.SDKDecls)
	}
	if !strings.Contains(sess.SystemPrompt(), "// No extra host SDK capabilities registered in this session.") {
		t.Fatalf("expected default no-SDK marker in SystemPrompt, got:\n%s", sess.SystemPrompt())
	}

	preloadPath := filepath.Join(sess.TraceDir(), "steps", "_host_preload.ts")
	if _, err := os.Stat(preloadPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no _host_preload.ts when Bridge is nil, stat err=%v", err)
	}

	// Verify openConfiguredSession wires opts.readOnly into Session Config.ReadOnly.
	roTraceDir := t.TempDir()
	roOpts := roWsOpts
	roOpts.baseTraceDir = roTraceDir
	roOpts.traceDir = roTraceDir
	roOpts.traceDirSet = true
	roSess, err := openConfiguredSession(roOpts, stubModelClient{}, stubSandbox{}, nil)
	if err != nil {
		t.Fatalf("openConfiguredSession -read-only failed: %v", err)
	}
	defer func() { _ = roSess.Close(context.Background()) }()

	roSnap := roSess.PromptSnapshot()
	if roSnap.Sandbox.Filesystem != hydrion.FilesystemWorkspaceRO {
		t.Fatalf("expected workspace-ro on -read-only session snapshot, got %q", roSnap.Sandbox.Filesystem)
	}
	if strings.Contains(roSnap.RuntimeDecls, "editFile") {
		t.Fatalf("expected -read-only RuntimeDecls to omit editFile, got %q", roSnap.RuntimeDecls)
	}
	for _, toolDef := range roSnap.Tools {
		if toolDef.Name == "edit_file" {
			t.Fatalf("expected -read-only session tools to omit edit_file, got %+v", roSnap.Tools)
		}
	}
}

func TestWorkspaceScopedCLISessionsContinueInspectResumeAndAll(t *testing.T) {
	clearHarnessEnv(t)
	home := t.TempDir()
	writeTestFile(t, filepath.Join(home, ".pi", "agent", "models.json"), `{
  "providers": {
    "magpie": {
      "baseUrl": "https://magpie.example.com/v1",
      "apiKey": "sk-magpie-key",
      "models": [
        { "id": "codex/gpt-6.2-sol", "api": "openai-responses" }
      ]
    }
  }
}`)

	baseTraceDir := t.TempDir()
	wsA := t.TempDir()
	wsB := t.TempDir()
	wsEmpty := t.TempDir()

	bucketA := hydrion.WorkspaceTraceDir(baseTraceDir, wsA)
	bucketB := hydrion.WorkspaceTraceDir(baseTraceDir, wsB)

	tA := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	tLegacyA := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	tB := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)

	writeTestTrace(t, bucketA, "sess-wsA-001", "openai-responses", "codex/gpt-6.2-sol", wsA, "prompt wsA bucket", 1, tA)
	writeTestTrace(t, baseTraceDir, "sess-legacyA-002", "openai-responses", "codex/gpt-6.2-sol", wsA, "prompt wsA legacy", 2, tLegacyA)
	writeTestTrace(t, bucketB, "sess-wsB-003", "openai-responses", "codex/gpt-6.2-sol", wsB, "prompt wsB bucket", 3, tB)

	t.Run("parseOptions flags and sessionScopeWorkDir", func(t *testing.T) {
		relDir := "."
		absRel, err := filepath.Abs(relDir)
		if err != nil {
			t.Fatalf("filepath.Abs failed: %v", err)
		}

		optsList, err := parseOptions([]string{"-list-sessions", "-cwd", relDir})
		if err != nil {
			t.Fatalf("parseOptions -list-sessions failed: %v", err)
		}
		if !optsList.listSessions || optsList.cwd != absRel || optsList.sessionScopeWorkDir() != absRel {
			t.Fatalf("unexpected scoped list opts: cwd=%q scope=%q", optsList.cwd, optsList.sessionScopeWorkDir())
		}

		optsListAll, err := parseOptions([]string{"-list-sessions", "-cwd", wsA, "-all"})
		if err != nil {
			t.Fatalf("parseOptions -list-sessions -all failed: %v", err)
		}
		if !optsListAll.allSessions || optsListAll.sessionScopeWorkDir() != "" {
			t.Fatalf("expected empty scope with -all, got all=%v scope=%q", optsListAll.allSessions, optsListAll.sessionScopeWorkDir())
		}

		optsCustomDir, err := parseOptions([]string{"-list-sessions", "-trace-dir", baseTraceDir})
		if err != nil {
			t.Fatalf("parseOptions -trace-dir failed: %v", err)
		}
		if !optsCustomDir.traceDirSet || optsCustomDir.baseTraceDir != baseTraceDir || optsCustomDir.sessionScopeWorkDir() != "" {
			t.Fatalf("expected empty scope when -trace-dir set without -cwd, got %+v", optsCustomDir)
		}

		optsCustomBoth, err := parseOptions([]string{"-inspect", "latest", "-trace-dir", baseTraceDir, "-cwd", relDir, "-dump-llm-requests"})
		if err != nil {
			t.Fatalf("parseOptions -inspect with -trace-dir and -cwd failed: %v", err)
		}
		if !optsCustomBoth.dumpLLMRequests || optsCustomBoth.cwd != absRel || optsCustomBoth.sessionScopeWorkDir() != absRel {
			t.Fatalf("expected abs cwd scope when both -trace-dir and -cwd set, got %+v", optsCustomBoth)
		}
	})

	t.Run("-list-sessions scoped vs -all", func(t *testing.T) {
		var scopedBuf bytes.Buffer
		if err := printSavedSessionsWithScope(&scopedBuf, baseTraceDir, wsA, false); err != nil {
			t.Fatalf("printSavedSessionsWithScope scoped failed: %v", err)
		}
		scopedOut := scopedBuf.String()
		if strings.Contains(scopedOut, "WORK_DIR") {
			t.Fatalf("did not expect WORK_DIR column in workspace-scoped output:\n%s", scopedOut)
		}
		if !strings.Contains(scopedOut, "sess-legacyA-002") || !strings.Contains(scopedOut, "sess-wsA-001") {
			t.Fatalf("expected wsA sessions (bucket + legacy), got:\n%s", scopedOut)
		}
		if strings.Contains(scopedOut, "sess-wsB-003") {
			t.Fatalf("did not expect wsB session in wsA list:\n%s", scopedOut)
		}

		var allBuf bytes.Buffer
		if err := printSavedSessionsWithScope(&allBuf, baseTraceDir, "", true); err != nil {
			t.Fatalf("printSavedSessionsWithScope all failed: %v", err)
		}
		allOut := allBuf.String()
		for _, want := range []string{"WORK_DIR", "sess-wsB-003", "sess-legacyA-002", "sess-wsA-001", wsA, wsB} {
			if !strings.Contains(allOut, want) {
				t.Fatalf("expected %q in -all session listing, got:\n%s", want, allOut)
			}
		}
	})

	t.Run("-continue scoped to cwd vs -all and empty workspace error", func(t *testing.T) {
		optsScoped := options{
			baseTraceDir: baseTraceDir,
			traceDir:     baseTraceDir,
			cwd:          wsA,
			cwdSet:       true,
			continueLast: true,
		}
		if err := resolveOptionsWithHome(&optsScoped, home); err != nil {
			t.Fatalf("scoped -continue failed: %v", err)
		}
		if optsScoped.resumeSessionID != "sess-legacyA-002" || optsScoped.traceDir != baseTraceDir {
			t.Fatalf("expected latest wsA session sess-legacyA-002 in %q, got id=%q dir=%q",
				baseTraceDir, optsScoped.resumeSessionID, optsScoped.traceDir)
		}

		optsAll := options{
			baseTraceDir: baseTraceDir,
			traceDir:     baseTraceDir,
			cwd:          wsA,
			cwdSet:       true,
			allSessions:  true,
			continueLast: true,
		}
		if err := resolveOptionsWithHome(&optsAll, home); err != nil {
			t.Fatalf("-continue -all failed: %v", err)
		}
		if optsAll.resumeSessionID != "sess-wsB-003" || optsAll.traceDir != bucketB {
			t.Fatalf("expected global latest sess-wsB-003 in %q, got id=%q dir=%q",
				bucketB, optsAll.resumeSessionID, optsAll.traceDir)
		}

		optsEmpty := options{
			baseTraceDir: baseTraceDir,
			traceDir:     baseTraceDir,
			cwd:          wsEmpty,
			cwdSet:       true,
			continueLast: true,
		}
		if err := resolveOptionsWithHome(&optsEmpty, home); err == nil || !strings.Contains(err.Error(), "-all") {
			t.Fatalf("expected workspace empty error hinting -all, got %v", err)
		}
	})

	t.Run("-inspect latest scoped vs -all", func(t *testing.T) {
		optsInspectA, err := parseOptions([]string{"-inspect", "latest", "-trace-dir", baseTraceDir, "-cwd", wsA})
		if err != nil {
			t.Fatalf("parseOptions -inspect latest failed: %v", err)
		}
		locA, err := hydrion.FindTraceLocation(optsInspectA.baseTraceDir, optsInspectA.sessionScopeWorkDir(), optsInspectA.inspect)
		if err != nil {
			t.Fatalf("FindTraceLocation wsA latest failed: %v", err)
		}
		if locA.SessionID != "sess-legacyA-002" {
			t.Fatalf("expected sess-legacyA-002 for wsA latest, got %+v", locA)
		}

		var bufA bytes.Buffer
		if err := printSessionInspection(&bufA, locA.TraceRoot, locA.SessionID, false); err != nil {
			t.Fatalf("printSessionInspection wsA latest failed: %v", err)
		}
		if !strings.Contains(bufA.String(), "SESSION_ID: sess-legacyA-002") {
			t.Fatalf("unexpected inspect output for wsA:\n%s", bufA.String())
		}

		optsInspectAll, err := parseOptions([]string{"-inspect", "latest", "-trace-dir", baseTraceDir, "-cwd", wsA, "-all"})
		if err != nil {
			t.Fatalf("parseOptions -inspect latest -all failed: %v", err)
		}
		locAll, err := hydrion.FindTraceLocation(optsInspectAll.baseTraceDir, optsInspectAll.sessionScopeWorkDir(), optsInspectAll.inspect)
		if err != nil {
			t.Fatalf("FindTraceLocation -all latest failed: %v", err)
		}
		if locAll.SessionID != "sess-wsB-003" || locAll.TraceRoot != bucketB {
			t.Fatalf("expected sess-wsB-003 in %q for -inspect latest -all, got %+v", bucketB, locAll)
		}

		// Direct printSessionInspection(baseTraceDir, "latest", ...) also works on bucketed roots.
		var bufBucket bytes.Buffer
		if err := printSessionInspection(&bufBucket, baseTraceDir, "latest", false); err != nil {
			t.Fatalf("printSessionInspection on bucketed baseTraceDir failed: %v", err)
		}
		if !strings.Contains(bufBucket.String(), "SESSION_ID: sess-wsB-003") {
			t.Fatalf("expected sess-wsB-003 when querying bucketed baseTraceDir directly, got:\n%s", bufBucket.String())
		}
	})

	t.Run("cross-bucket and legacy -resume prefix", func(t *testing.T) {
		optsCross := options{
			baseTraceDir: baseTraceDir,
			traceDir:     baseTraceDir,
			cwd:          wsA,
			cwdSet:       true,
			resume:       "sess-wsB",
		}
		if err := resolveOptionsWithHome(&optsCross, home); err != nil {
			t.Fatalf("cross-bucket -resume failed: %v", err)
		}
		if optsCross.resumeSessionID != "sess-wsB-003" || optsCross.traceDir != bucketB {
			t.Fatalf("expected cross-bucket match sess-wsB-003 in %q, got id=%q dir=%q",
				bucketB, optsCross.resumeSessionID, optsCross.traceDir)
		}

		optsLegacy := options{
			baseTraceDir: baseTraceDir,
			traceDir:     baseTraceDir,
			cwd:          wsB,
			cwdSet:       true,
			resume:       "sess-legacyA",
		}
		if err := resolveOptionsWithHome(&optsLegacy, home); err != nil {
			t.Fatalf("legacy flat -resume from another workspace failed: %v", err)
		}
		if optsLegacy.resumeSessionID != "sess-legacyA-002" || optsLegacy.traceDir != baseTraceDir {
			t.Fatalf("expected legacy match sess-legacyA-002 in %q, got id=%q dir=%q",
				baseTraceDir, optsLegacy.resumeSessionID, optsLegacy.traceDir)
		}
	})

	t.Run("REPL /sessions, /sessions all, and /inspect", func(t *testing.T) {
		sess, err := hydrion.ResumeSession(stubModelClient{}, stubSandbox{}, hydrion.Config{
			Model:    "codex/gpt-6.2-sol",
			WorkDir:  wsA,
			TraceDir: bucketA,
		}, "sess-wsA-001")
		if err != nil {
			t.Fatalf("ResumeSession failed: %v", err)
		}
		defer func() { _ = sess.Close(context.Background()) }()

		// Capture stderr around REPL commands.
		origStderr := os.Stderr
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatalf("os.Pipe failed: %v", err)
		}
		os.Stderr = w

		for _, cmd := range []string{"/sessions", "/sessions all", "/inspect"} {
			handled, quit := dispatchREPLCommand(cmd, sess, baseTraceDir)
			if !handled || quit {
				_ = w.Close()
				os.Stderr = origStderr
				t.Fatalf("%s returned handled=%v quit=%v", cmd, handled, quit)
			}
		}

		_ = w.Close()
		os.Stderr = origStderr

		var captured bytes.Buffer
		if _, err := captured.ReadFrom(r); err != nil {
			t.Fatalf("ReadFrom pipe failed: %v", err)
		}
		_ = r.Close()

		out := captured.String()
		for _, want := range []string{"sess-wsA-001", "sess-wsB-003", "WORK_DIR", "=== Session Summary ===", "SESSION_ID: sess-wsA-001"} {
			if !strings.Contains(out, want) {
				t.Fatalf("missing %q in REPL output:\n%s", want, out)
			}
		}
	})
}

type recordingModelClient struct {
	requests  []model.Request
	replyText string
	usage     model.Usage
	nextErr   error
}

func (c *recordingModelClient) Provider() string { return "openai" }

func (c *recordingModelClient) Stream(_ context.Context, req model.Request, onEvent func(model.StreamEvent)) (model.Response, error) {
	c.requests = append(c.requests, req)
	if c.nextErr != nil {
		err := c.nextErr
		c.nextErr = nil
		return model.Response{}, err
	}
	if onEvent != nil && c.replyText != "" {
		onEvent(model.StreamEvent{Kind: model.StreamTextDelta, Text: c.replyText})
	}
	return model.Response{
		Message: model.Message{
			Role:   model.RoleAssistant,
			Blocks: []model.Block{{Kind: model.BlockText, Text: c.replyText}},
		},
		StopReason: "end_turn",
		Usage:      c.usage,
	}, nil
}

func captureREPLStderr(t *testing.T, action func()) string {
	t.Helper()
	origStderr := os.Stderr
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe failed: %v", err)
	}
	os.Stderr = writer
	defer func() {
		os.Stderr = origStderr
	}()

	action()

	if err := writer.Close(); err != nil {
		_ = reader.Close()
		t.Fatalf("close pipe writer: %v", err)
	}
	var captured bytes.Buffer
	if _, err := captured.ReadFrom(reader); err != nil {
		_ = reader.Close()
		t.Fatalf("read pipe: %v", err)
	}
	_ = reader.Close()
	return captured.String()
}

func hasCompactionTraceRecord(t *testing.T, tracePath, wantSummary string) bool {
	t.Helper()
	traceBytes, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatalf("read trace.jsonl %s: %v", tracePath, err)
	}
	for _, rawLine := range strings.Split(strings.TrimSpace(string(traceBytes)), "\n") {
		if strings.TrimSpace(rawLine) == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(rawLine), &entry); err != nil {
			t.Fatalf("unmarshal trace line %q: %v", rawLine, err)
		}
		if entry["type"] != "compaction" {
			continue
		}
		summary, _ := entry["summary"].(string)
		firstKept, _ := entry["first_kept_seq"].(float64)
		if strings.Contains(summary, wantSummary) && firstKept >= 1 {
			return true
		}
	}
	return false
}

func seedMultiTurnSession(t *testing.T, sess *hydrion.Session, client *recordingModelClient) {
	t.Helper()
	// Include realistic multi-kilobyte payloads per turn so manual /compact folds
	// older turns whether cut-point selection is turn-based or token-budget-based.
	turnDetail := strings.Repeat("module context checkpoint ", 900)
	for _, label := range []string{
		"Turn 1: inspect module layout",
		"Turn 2: check session state",
		"Turn 3: verify trace persistence",
		"Turn 4: prepare summary handoff",
	} {
		prompt := label + "\n" + turnDetail
		client.replyText = "Ack " + label + "\n" + turnDetail
		if _, err := sess.RunTurn(context.Background(), prompt, nil); err != nil {
			t.Fatalf("RunTurn(%q) failed: %v", label, err)
		}
	}
}

func TestREPLCompactCommand(t *testing.T) {
	workDir := t.TempDir()
	traceDir := t.TempDir()
	client := &recordingModelClient{
		replyText: "Initial turn response.",
		usage:     model.Usage{InputTokens: 80, OutputTokens: 20},
	}

	sess, err := hydrion.NewSession(client, stubSandbox{}, hydrion.Config{
		Model:    "gpt-test",
		WorkDir:  workDir,
		TraceDir: traceDir,
	})
	if err != nil {
		t.Fatalf("NewSession failed: %v", err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	t.Run("fresh empty session outputs nothing to compact", func(t *testing.T) {
		var matched, quit bool
		stderrOut := captureREPLStderr(t, func() {
			matched, quit = dispatchREPLCommand("/compact", sess, traceDir)
		})
		if !matched || quit {
			t.Fatalf("expected matched=true quit=false, got matched=%v quit=%v", matched, quit)
		}
		if stderrOut != "[compact] nothing to compact\n" {
			t.Fatalf("unexpected stderr output: %q", stderrOut)
		}
		if len(client.requests) != 0 {
			t.Fatalf("expected 0 model calls on empty session, got %d", len(client.requests))
		}
	})

	t.Run("extra arguments fall through as normal prompt", func(t *testing.T) {
		var matched, quit bool
		stderrOut := captureREPLStderr(t, func() {
			matched, quit = dispatchREPLCommand("/compact extra-arg", sess, traceDir)
		})
		if matched || quit {
			t.Fatalf("expected matched=false quit=false for /compact with args, got matched=%v quit=%v", matched, quit)
		}
		if stderrOut != "" {
			t.Fatalf("expected empty stderr when falling through, got %q", stderrOut)
		}
	})

	t.Run("multi-turn session triggers summarization and records compaction event", func(t *testing.T) {
		seedMultiTurnSession(t, sess, client)

		callsBeforeCompact := len(client.requests)
		wantSummary := "Summary of prior turns: module layout, session state, and trace persistence verified."
		client.replyText = `{"importance":80,"p1":"` + wantSummary + `","p2":"Verified module layout and trace persistence.","p3":"Verified module layout and trace state.","p4":"module layout & trace persistence"}`
		client.usage = model.Usage{InputTokens: 310, OutputTokens: 45}

		var matched, quit bool
		stderrOut := captureREPLStderr(t, func() {
			matched, quit = dispatchREPLCommand("/compact", sess, traceDir)
		})
		if !matched || quit {
			t.Fatalf("expected matched=true quit=false, got matched=%v quit=%v", matched, quit)
		}
		if len(client.requests) != callsBeforeCompact+1 {
			t.Fatalf("expected /compact to invoke model client once, calls went from %d to %d", callsBeforeCompact, len(client.requests))
		}
		for _, want := range []string{"[compact] kind=hard_fold first_kept_seq=", "compartment=C1", "in=310 out=45"} {
			if !strings.Contains(stderrOut, want) {
				t.Fatalf("expected stderr to contain %q, got %q", want, stderrOut)
			}
		}
		if !hasCompactionTraceRecord(t, sess.TraceFile(), wantSummary) {
			t.Fatalf("expected compaction event with summary %q in %s", wantSummary, sess.TraceFile())
		}
		var inspectBuf bytes.Buffer
		if err := printSessionInspection(&inspectBuf, traceDir, sess.SessionID(), false); err != nil {
			t.Fatalf("printSessionInspection failed: %v", err)
		}
		if !strings.Contains(inspectBuf.String(), "compartment C1") {
			t.Fatalf("expected inspection output to render compartment C1, got:\n%s", inspectBuf.String())
		}
	})

	t.Run("compaction error scrubs secrets", func(t *testing.T) {
		errClient := &recordingModelClient{
			usage: model.Usage{InputTokens: 80, OutputTokens: 20},
		}
		errSess, err := hydrion.NewSession(errClient, stubSandbox{}, hydrion.Config{
			Model:    "gpt-test",
			WorkDir:  t.TempDir(),
			TraceDir: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewSession failed: %v", err)
		}
		defer func() { _ = errSess.Close(context.Background()) }()

		seedMultiTurnSession(t, errSess, errClient)
		errClient.nextErr = errors.New("compact failed: sk-ant-secret-987654321")

		var matched, quit bool
		stderrOut := captureREPLStderr(t, func() {
			matched, quit = dispatchREPLCommand("/compact", errSess, traceDir)
		})
		if !matched || quit {
			t.Fatalf("expected matched=true quit=false on error, got matched=%v quit=%v", matched, quit)
		}
		if !strings.Contains(stderrOut, "error:") || !strings.Contains(stderrOut, "[REDACTED]") {
			t.Fatalf("expected scrubbed error on stderr, got %q", stderrOut)
		}
		if strings.Contains(stderrOut, "sk-ant-secret-987654321") {
			t.Fatalf("stderr leaked secret: %q", stderrOut)
		}
	})
}

func TestREPLSlashTableCommands_HelpSteerAndQuit(t *testing.T) {
	sess, err := hydrion.NewSession(&recordingModelClient{}, stubSandbox{}, hydrion.Config{
		Model:   "gpt-test",
		WorkDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	helpOut := captureREPLStderr(t, func() {
		matched, quit := dispatchREPLCommand("/help", sess, "")
		if !matched || quit {
			t.Fatalf("/help = (%v, %v), want (true, false)", matched, quit)
		}
	})
	if !strings.Contains(helpOut, "/compact") || !strings.Contains(helpOut, "/steer") {
		t.Fatalf("unexpected /help output: %q", helpOut)
	}

	steerOut := captureREPLStderr(t, func() {
		matched, quit := dispatchREPLCommand("/steer focus on unit tests", sess, "")
		if !matched || quit {
			t.Fatalf("/steer = (%v, %v), want (true, false)", matched, quit)
		}
	})
	if sess.PendingSteering() != 1 || !strings.Contains(steerOut, "1 pending") {
		t.Fatalf("unexpected /steer state: pending=%d out=%q", sess.PendingSteering(), steerOut)
	}

	for _, quitCmd := range []string{"/quit", "/exit"} {
		matched, quit := dispatchREPLCommand(quitCmd, sess, "")
		if !matched || !quit {
			t.Fatalf("%s = (%v, %v), want (true, true)", quitCmd, matched, quit)
		}
	}
}
