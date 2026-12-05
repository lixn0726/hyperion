package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hyperion"
	"hyperion/model"
	"hyperion/rpc"
	"hyperion/sdk"
)

func clearHarnessEnv(t *testing.T) {
	t.Helper()
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_BASE_URL", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("HYPERION_MODEL", "")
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

func TestResumeOptionsAndInheritanceViaSDK(t *testing.T) {
	t.Run("reject -resume and -continue together", func(t *testing.T) {
		clearHarnessEnv(t)
		if _, err := parseOptions([]string{"-resume", "sess-1", "-continue"}); err == nil || !strings.Contains(err.Error(), "-resume") {
			t.Fatalf("expected error for -resume + -continue in parseOptions, got %v", err)
		}
	})

	t.Run("-continue inherits Meta.Model and Meta.WorkDir via SDK", func(t *testing.T) {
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

		opts, err := parseOptions([]string{"-trace-dir", traceDir, "-continue"})
		if err != nil {
			t.Fatalf("parseOptions failed: %v", err)
		}

		sdkOpts := append(opts.sdkOptions(nil, false), sdk.WithHomeDir(home), sdk.WithSandbox(stubSandbox{}))
		res, err := sdk.CreateSession(context.Background(), sdkOpts...)
		if err != nil {
			t.Fatalf("sdk.CreateSession(-continue) failed: %v", err)
		}
		defer func() { _ = res.Session.Close(context.Background()) }()

		st := res.Session.State()
		if st.SessionID != "sess-new" {
			t.Fatalf("expected resumed session sess-new, got %q", st.SessionID)
		}
		if st.Provider != sdk.APIAnthropic || st.Model != "anthropic-proxy/claude-sonnet-4-5" {
			t.Fatalf("expected inherited model anthropic-proxy/claude-sonnet-4-5, got provider=%q model=%q", st.Provider, st.Model)
		}
		wantCwd, _ := filepath.Abs(savedWorkDir)
		if st.WorkDir != wantCwd {
			t.Fatalf("expected inherited cwd %q, got %q", wantCwd, st.WorkDir)
		}
	})

	t.Run("-resume respects explicit -cwd and -model and falls back when Meta.Model is absent", func(t *testing.T) {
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
		opts, err := parseOptions([]string{"-trace-dir", traceDir, "-resume", "sess-missing", "-cwd", explicitWorkDir})
		if err != nil {
			t.Fatalf("parseOptions failed: %v", err)
		}
		res, err := sdk.CreateSession(context.Background(), append(opts.sdkOptions(nil, false), sdk.WithHomeDir(home), sdk.WithSandbox(stubSandbox{}))...)
		if err != nil {
			t.Fatalf("sdk.CreateSession(-resume fallback) failed: %v", err)
		}
		defer func() { _ = res.Session.Close(context.Background()) }()

		st := res.Session.State()
		wantExplicitCwd, _ := filepath.Abs(explicitWorkDir)
		if st.SessionID != "sess-missing-model" || st.WorkDir != wantExplicitCwd {
			t.Fatalf("expected sess-missing-model in %q, got id=%q dir=%q", wantExplicitCwd, st.SessionID, st.WorkDir)
		}
		if st.Model != "magpie/codex/gpt-6.2-sol" || st.Provider != sdk.APIOpenAIResponses || res.ModelFallback == "" {
			t.Fatalf("expected fallback to magpie/codex/gpt-6.2-sol with ModelFallback, got state=%+v fallback=%q", st, res.ModelFallback)
		}

		// Explicit -model overrides Meta.Model while inheriting Meta.WorkDir.
		optsModel, err := parseOptions([]string{"-trace-dir", traceDir, "-resume", "sess-missing-model", "-model", "huanling-gpt-daily/gpt-6.2-sol"})
		if err != nil {
			t.Fatalf("parseOptions explicit model failed: %v", err)
		}
		resModel, err := sdk.CreateSession(context.Background(), append(optsModel.sdkOptions(nil, false), sdk.WithHomeDir(home), sdk.WithSandbox(stubSandbox{}))...)
		if err != nil {
			t.Fatalf("sdk.CreateSession(explicit model) failed: %v", err)
		}
		defer func() { _ = resModel.Session.Close(context.Background()) }()

		stM := resModel.Session.State()
		wantSavedCwd, _ := filepath.Abs(savedWorkDir)
		if stM.Model != "magpie/huanling-gpt-daily/gpt-6.2-sol" || stM.Provider != sdk.APIOpenAI || stM.WorkDir != wantSavedCwd {
			t.Fatalf("unexpected explicit model resume state: %+v", stM)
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

	sessionID := "sess-inspect-2026"
	workDir := t.TempDir()
	tw, err := hyperion.NewTraceWriter(traceDir, sessionID, hyperion.SessionMeta{
		SessionID:       sessionID,
		Provider:        "anthropic-messages",
		Model:           "claude-sonnet-4-5",
		ReasoningEffort: "medium",
		WorkDir:         workDir,
		Sandbox:         hyperion.SandboxSpec{Name: "bun", RuntimeInfo: "bun 1.2.0"},
	})
	if err != nil {
		t.Fatalf("NewTraceWriter failed: %v", err)
	}
	if err := tw.SavePromptSnapshot(hyperion.PromptSnapshot{
		SessionID:    sessionID,
		Provider:     "anthropic-messages",
		Model:        "claude-sonnet-4-5",
		WorkDir:      workDir,
		Sandbox:      hyperion.SandboxSpec{Name: "bun", RuntimeInfo: "bun 1.2.0"},
		SystemPrompt: "SYSTEM_PROMPT_MARKER",
		Tools:        []model.ToolDef{hyperion.RunCodeToolDef()},
		SDKDecls:     "declare namespace host { function ping(): Promise<string>; }",
	}); err != nil {
		t.Fatalf("SavePromptSnapshot failed: %v", err)
	}

	if err := tw.RecordUserMessage(1, "inspect me", "ENV_HEADER\n\ninspect me"); err != nil {
		t.Fatalf("RecordUserMessage failed: %v", err)
	}
	if err := tw.RecordLLMCall(hyperion.LLMCallSnapshot{
		CallSeq:    1,
		Turn:       1,
		Step:       0,
		DurationMS: 123,
		StopReason: "tool_use",
		Usage:      model.Usage{InputTokens: 100, CacheReadTokens: 400, OutputTokens: 50},
		Request: model.Request{
			Model:  "claude-sonnet-4-5",
			System: "SYSTEM_PROMPT_MARKER",
			Messages: []model.Message{{
				Role:   model.RoleUser,
				Blocks: []model.Block{{Kind: model.BlockText, Text: "UNWRITTEN_CALL1_PAYLOAD"}},
			}},
		},
	}); err != nil {
		t.Fatalf("RecordLLMCall #1 failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(traceDir, sessionID, "llm_calls", "call_001.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no llm_calls/call_001.json when DumpLLMRequests is false, stat err=%v", err)
	}

	if err := tw.RecordAssistantMessage(1, model.Message{
		Role: model.RoleAssistant,
		Blocks: []model.Block{{
			Kind:  model.BlockToolCall,
			ID:    "call_1",
			Name:  "run_code",
			Input: json.RawMessage(`{"intent":"check workspace","code":"console.log('hi')"}`),
		}},
	}); err != nil {
		t.Fatalf("RecordAssistantMessage failed: %v", err)
	}

	_, outPath, relScript, err := tw.PrepareStepScript(1, 1, "check workspace", "console.log('SCRIPT_BODY_MARKER')")
	if err != nil {
		t.Fatalf("PrepareStepScript failed: %v", err)
	}
	if err := tw.RecordHostCall(hyperion.HostCallRecord{
		Turn: 1, Step: 1, Seq: 1, Capability: "workspace.read_file",
		Risk: hyperion.RiskReadOnly, Approval: "auto", Args: json.RawMessage(`{"path":"README.md"}`),
		OK: true, DurationMS: 7, ResultPreview: `{"content":"hello"}`,
	}); err != nil {
		t.Fatalf("RecordHostCall failed: %v", err)
	}
	if err := tw.RecordStepResult(1, 1, "check workspace", relScript, outPath, hyperion.ExecResult{
		ScriptPath: relScript, Stdout: "STEP_OUTPUT_MARKER\n", ExitCode: 0, Duration: 42 * time.Millisecond,
	}); err != nil {
		t.Fatalf("RecordStepResult failed: %v", err)
	}
	if err := tw.RecordToolResults(1, []model.Block{{Kind: model.BlockToolResult, ToolUseID: "call_1", Text: "exit=0"}}); err != nil {
		t.Fatalf("RecordToolResults failed: %v", err)
	}
	if err := tw.RecordTurnSummary(1, 1, model.Usage{InputTokens: 100, CacheReadTokens: 400, OutputTokens: 50}, "end_turn", "completed", ""); err != nil {
		t.Fatalf("RecordTurnSummary failed: %v", err)
	}
	if err := tw.RecordCompaction(hyperion.CompactionRecord{Turn: 1, Summary: "COMPACT_SUMMARY_MARKER", FirstKeptSeq: 2, TokensBefore: 12000}); err != nil {
		t.Fatalf("RecordCompaction failed: %v", err)
	}
	if err := tw.RecordModelChange(hyperion.ModelChangeRecord{Turn: 2, Provider: "openai-responses", Model: "codex/gpt-6.2-sol", ReasoningEffort: "high"}); err != nil {
		t.Fatalf("RecordModelChange failed: %v", err)
	}

	tw.SetDumpLLMRequests(true)
	if err := tw.RecordLLMCall(hyperion.LLMCallSnapshot{
		CallSeq: 2, Turn: 2, Step: 1, DurationMS: 55, StopReason: "end_turn",
		Usage: model.Usage{InputTokens: 200, CacheReadTokens: 200, OutputTokens: 25},
		Request: model.Request{
			Model:  "codex/gpt-6.2-sol",
			System: "SYSTEM_PROMPT_MARKER",
			Messages: []model.Message{{
				Role:   model.RoleUser,
				Blocks: []model.Block{{Kind: model.BlockText, Text: "OUTBOUND_USER_PAYLOAD"}},
			}},
		},
	}); err != nil {
		t.Fatalf("RecordLLMCall #2 failed: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tw.Close failed: %v", err)
	}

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
	if strings.Contains(compactOut, "OUTBOUND_USER_PAYLOAD") {
		t.Fatalf("did not expect full outbound messages without -inspect-full, got:\n%s", compactOut)
	}

	var fullBuf bytes.Buffer
	if err := printSessionInspection(&fullBuf, traceDir, "latest", true); err != nil {
		t.Fatalf("printSessionInspection latest full failed: %v", err)
	}
	fullOut := fullBuf.String()
	if !strings.Contains(fullOut, "ENV_HEADER") || !strings.Contains(fullOut, "OUTBOUND_USER_PAYLOAD") {
		t.Fatalf("expected reconstructed call #1 and dumped call #2 in full inspect:\n%s", fullOut)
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
	if !opts.autoApprove || opts.mcpConfig != cfgPath || len(opts.mcpSpecs) != 2 {
		t.Fatalf("unexpected MCP options: %+v", opts)
	}

	configs, err := sdk.LoadMCPServerConfigs(opts.mcpConfig, opts.mcpSpecs)
	if err != nil {
		t.Fatalf("sdk.LoadMCPServerConfigs failed: %v", err)
	}
	if len(configs) != 4 || configs[0].Name != "alpha" || configs[1].Name != "beta" || configs[2].Name != "gamma" || configs[3].Name != "delta" {
		t.Fatalf("unexpected server order/names: %+v", configs)
	}
	if _, err := sdk.LoadMCPServerConfigs("", []string{"missing-equals"}); err == nil {
		t.Fatal("expected error for malformed -mcp spec")
	}
}

func TestTerminalApprover(t *testing.T) {
	req := hyperion.ApprovalRequest{
		Turn:       1,
		Step:       2,
		Capability: "workspace.write_file",
		Risk:       hyperion.RiskMutating,
		Args:       json.RawMessage(`{"path":"note.txt","content":"hi"}`),
	}

	t.Run("autoApprove allows immediately via sdk.ApproveAll", func(t *testing.T) {
		var errBuf bytes.Buffer
		approver := newTerminalApprover(true, nil, nil, &errBuf)
		allowed, reason := approver(context.Background(), req)
		if !allowed || reason != "" || errBuf.Len() != 0 {
			t.Fatalf("unexpected auto-approve result: allowed=%v reason=%q out=%q", allowed, reason, errBuf.String())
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
				t.Fatalf("got allowed=%v reason=%q, want allowed=%v reason=%q", allowed, reason, tc.wantAllowed, tc.wantReason)
			}
		}
		if !strings.Contains(errBuf.String(), "[approve] workspace.write_file (mutating)") {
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

	t.Run("single-shot non-TTY fails closed via sdk.DenyAll", func(t *testing.T) {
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
		if allowed || reason != nonTTYApprovalDenyReason {
			t.Fatalf("expected non-TTY fail closed, got allowed=%v reason=%q", allowed, reason)
		}
	})
}

func TestRenderEventStepStartPrintsCode(t *testing.T) {
	var outBuf, errBuf bytes.Buffer
	var state turnRenderState

	renderEventTo(&outBuf, &errBuf, &state, hyperion.Event{
		Kind:       hyperion.EventStepStart,
		Step:       1,
		Intent:     "Inspect workspace files",
		Code:       "const x = 'sk-ant-secret-123456';\nconsole.log(42);\n",
		ScriptPath: "/tmp/trace/steps/001_inspect.ts",
	})
	renderEventTo(&outBuf, &errBuf, &state, hyperion.Event{
		Kind:   hyperion.EventStepChunk,
		Step:   1,
		Stream: "stdout",
		Text:   "42\n",
	})
	renderEventTo(&outBuf, &errBuf, &state, hyperion.Event{
		Kind: hyperion.EventTextDelta,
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

func (stubSandbox) Spec() hyperion.SandboxSpec {
	return hyperion.SandboxSpec{Name: "stub", Language: "typescript"}
}
func (stubSandbox) Exec(context.Context, hyperion.ExecRequest, func(hyperion.StreamChunk)) (hyperion.ExecResult, error) {
	return hyperion.ExecResult{}, nil
}
func (stubSandbox) Close(context.Context) error { return nil }

func TestNoWorkspaceCapsSwitch(t *testing.T) {
	clearHarnessEnv(t)
	t.Setenv("OPENAI_API_KEY", "sk-test-noworkspace")

	workDir := t.TempDir()

	defaultOpts, err := parseOptions([]string{"-provider", "openai", "-cwd", workDir})
	if err != nil {
		t.Fatalf("parseOptions default failed: %v", err)
	}
	if defaultOpts.effectiveWorkspaceCaps() || defaultOpts.readOnly {
		t.Fatalf("unexpected default switches: %+v", defaultOpts)
	}
	if leanCaps := sdk.CollectCapabilities(sdk.CapabilityCollectOptions{WorkDir: workDir, WorkspaceCaps: defaultOpts.effectiveWorkspaceCaps()}); len(leanCaps) != 0 {
		t.Fatalf("expected 0 default capabilities, got %+v", leanCaps)
	}

	wsOpts, err := parseOptions([]string{"-provider", "openai", "-cwd", workDir, "-workspace-caps"})
	if err != nil || !wsOpts.effectiveWorkspaceCaps() {
		t.Fatalf("parseOptions -workspace-caps failed: opts=%+v err=%v", wsOpts, err)
	}
	mountedCaps := sdk.CollectCapabilities(sdk.CapabilityCollectOptions{WorkDir: workDir, WorkspaceCaps: wsOpts.effectiveWorkspaceCaps()})
	if len(mountedCaps) != 2 || mountedCaps[0].FullName() != "workspace.read_file" || mountedCaps[1].FullName() != "workspace.write_file" {
		t.Fatalf("unexpected -workspace-caps capabilities: %+v", mountedCaps)
	}

	overrideOpts, err := parseOptions([]string{"-provider", "openai", "-cwd", workDir, "-workspace-caps", "-no-workspace-caps"})
	if err != nil || overrideOpts.effectiveWorkspaceCaps() {
		t.Fatalf("expected -no-workspace-caps override, got opts=%+v err=%v", overrideOpts, err)
	}

	roWsOpts, err := parseOptions([]string{"-provider", "openai", "-cwd", workDir, "-trace-dir", t.TempDir(), "-workspace-caps", "-read-only"})
	if err != nil || !roWsOpts.readOnly || !roWsOpts.effectiveWorkspaceCaps() {
		t.Fatalf("parseOptions -workspace-caps -read-only failed: opts=%+v err=%v", roWsOpts, err)
	}
	roRes, err := sdk.CreateSession(context.Background(), append(roWsOpts.sdkOptions(nil, false), sdk.WithModelClient(stubModelClient{}), sdk.WithSandbox(stubSandbox{}))...)
	if err != nil {
		t.Fatalf("sdk.CreateSession(-read-only) failed: %v", err)
	}
	defer func() { _ = roRes.Session.Close(context.Background()) }()

	roSnap := roRes.Session.PromptSnapshot()
	if roSnap.Sandbox.Filesystem != hyperion.FilesystemWorkspaceRO || roRes.Session.State().HostCapCount != 1 {
		t.Fatalf("expected workspace-ro and 1 RO cap, got state=%+v", roRes.Session.State())
	}
	if strings.Contains(roSnap.RuntimeDecls, "editFile") {
		t.Fatalf("expected -read-only RuntimeDecls to omit editFile")
	}
	for _, toolDef := range roSnap.Tools {
		if toolDef.Name == "edit_file" {
			t.Fatalf("expected -read-only session tools to omit edit_file")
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

	bucketA := hyperion.WorkspaceTraceDir(baseTraceDir, wsA)
	bucketB := hyperion.WorkspaceTraceDir(baseTraceDir, wsB)

	tA := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	tLegacyA := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	tB := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)

	writeTestTrace(t, bucketA, "sess-wsA-001", "openai-responses", "codex/gpt-6.2-sol", wsA, "prompt wsA bucket", 1, tA)
	writeTestTrace(t, baseTraceDir, "sess-legacyA-002", "openai-responses", "codex/gpt-6.2-sol", wsA, "prompt wsA legacy", 2, tLegacyA)
	writeTestTrace(t, bucketB, "sess-wsB-003", "openai-responses", "codex/gpt-6.2-sol", wsB, "prompt wsB bucket", 3, tB)

	t.Run("parseOptions flags and sessionScopeWorkDir", func(t *testing.T) {
		relDir := "."
		absRel, _ := filepath.Abs(relDir)

		optsList, err := parseOptions([]string{"-list-sessions", "-cwd", relDir})
		if err != nil || !optsList.listSessions || optsList.cwd != absRel || optsList.sessionScopeWorkDir() != absRel {
			t.Fatalf("unexpected scoped list opts: opts=%+v err=%v", optsList, err)
		}
		optsListAll, err := parseOptions([]string{"-list-sessions", "-cwd", wsA, "-all"})
		if err != nil || !optsListAll.allSessions || optsListAll.sessionScopeWorkDir() != "" {
			t.Fatalf("expected empty scope with -all, got opts=%+v err=%v", optsListAll, err)
		}
		optsCustomDir, err := parseOptions([]string{"-list-sessions", "-trace-dir", baseTraceDir})
		if err != nil || !optsCustomDir.traceDirSet || optsCustomDir.sessionScopeWorkDir() != "" {
			t.Fatalf("expected empty scope when -trace-dir set without -cwd, got opts=%+v err=%v", optsCustomDir, err)
		}
		optsCustomBoth, err := parseOptions([]string{"-inspect", "latest", "-trace-dir", baseTraceDir, "-cwd", relDir, "-dump-llm-requests"})
		if err != nil || !optsCustomBoth.dumpLLMRequests || optsCustomBoth.sessionScopeWorkDir() != absRel {
			t.Fatalf("expected abs cwd scope when both -trace-dir and -cwd set, got opts=%+v err=%v", optsCustomBoth, err)
		}
	})

	t.Run("-list-sessions scoped vs -all", func(t *testing.T) {
		var scopedBuf bytes.Buffer
		if err := printSavedSessionsWithScope(&scopedBuf, baseTraceDir, wsA, false); err != nil {
			t.Fatalf("printSavedSessionsWithScope scoped failed: %v", err)
		}
		scopedOut := scopedBuf.String()
		if strings.Contains(scopedOut, "WORK_DIR") || strings.Contains(scopedOut, "sess-wsB-003") {
			t.Fatalf("unexpected scoped output:\n%s", scopedOut)
		}
		if !strings.Contains(scopedOut, "sess-legacyA-002") || !strings.Contains(scopedOut, "sess-wsA-001") {
			t.Fatalf("missing wsA sessions:\n%s", scopedOut)
		}

		var allBuf bytes.Buffer
		if err := printSavedSessionsWithScope(&allBuf, baseTraceDir, "", true); err != nil {
			t.Fatalf("printSavedSessionsWithScope all failed: %v", err)
		}
		allOut := allBuf.String()
		for _, want := range []string{"WORK_DIR", "sess-wsB-003", "sess-legacyA-002", "sess-wsA-001", wsA, wsB} {
			if !strings.Contains(allOut, want) {
				t.Fatalf("expected %q in -all listing:\n%s", want, allOut)
			}
		}
	})

	t.Run("-continue scoped vs -all and empty workspace error", func(t *testing.T) {
		sm := sdk.NewSessionManager(baseTraceDir)
		locA, err := sm.Open(wsA, "", false)
		if err != nil || locA.SessionID != "sess-legacyA-002" {
			t.Fatalf("expected sess-legacyA-002, got loc=%+v err=%v", locA, err)
		}
		locAll, err := sm.Open(wsA, "", true)
		if err != nil || locAll.SessionID != "sess-wsB-003" {
			t.Fatalf("expected sess-wsB-003, got loc=%+v err=%v", locAll, err)
		}
		if _, err := sm.Open(wsEmpty, "", false); err == nil || !strings.Contains(err.Error(), "-all") {
			t.Fatalf("expected workspace empty error hinting -all, got %v", err)
		}
	})

	t.Run("REPL /sessions, /sessions all, and /inspect", func(t *testing.T) {
		sess, err := hyperion.ResumeSession(stubModelClient{}, stubSandbox{}, hyperion.Config{
			Model:    "codex/gpt-6.2-sol",
			WorkDir:  wsA,
			TraceDir: bucketA,
		}, "sess-wsA-001")
		if err != nil {
			t.Fatalf("ResumeSession failed: %v", err)
		}
		defer func() { _ = sess.Close(context.Background()) }()

		out := captureREPLStderr(t, func() {
			for _, cmd := range []string{"/sessions", "/sessions all", "/inspect"} {
				handled, quit := dispatchREPLCommand(cmd, sess, baseTraceDir)
				if !handled || quit {
					t.Errorf("%s returned handled=%v quit=%v", cmd, handled, quit)
				}
			}
		})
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

func seedMultiTurnSession(t *testing.T, sess *hyperion.Session, client *recordingModelClient) {
	t.Helper()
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

	sess, err := hyperion.NewSession(client, stubSandbox{}, hyperion.Config{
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
		if !matched || quit || stderrOut != "[compact] nothing to compact\n" || len(client.requests) != 0 {
			t.Fatalf("unexpected empty /compact: matched=%v quit=%v out=%q calls=%d", matched, quit, stderrOut, len(client.requests))
		}
	})

	t.Run("extra arguments fall through as normal prompt", func(t *testing.T) {
		var matched, quit bool
		stderrOut := captureREPLStderr(t, func() {
			matched, quit = dispatchREPLCommand("/compact extra-arg", sess, traceDir)
		})
		if matched || quit || stderrOut != "" {
			t.Fatalf("expected fallthrough for /compact extra-arg: matched=%v quit=%v out=%q", matched, quit, stderrOut)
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
		if !matched || quit || len(client.requests) != callsBeforeCompact+1 {
			t.Fatalf("unexpected /compact execution: matched=%v quit=%v calls=%d", matched, quit, len(client.requests))
		}
		for _, want := range []string{"[compact] kind=hard_fold first_kept_seq=", "compartment=C1", "in=310 out=45"} {
			if !strings.Contains(stderrOut, want) {
				t.Fatalf("expected stderr to contain %q, got %q", want, stderrOut)
			}
		}
		if !hasCompactionTraceRecord(t, sess.TraceFile(), wantSummary) {
			t.Fatalf("expected compaction event with summary %q in %s", wantSummary, sess.TraceFile())
		}
	})

	t.Run("compaction error scrubs secrets", func(t *testing.T) {
		errClient := &recordingModelClient{usage: model.Usage{InputTokens: 80, OutputTokens: 20}}
		errSess, err := hyperion.NewSession(errClient, stubSandbox{}, hyperion.Config{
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

		stderrOut := captureREPLStderr(t, func() {
			dispatchREPLCommand("/compact", errSess, traceDir)
		})
		if !strings.Contains(stderrOut, "[REDACTED]") || strings.Contains(stderrOut, "sk-ant-secret-987654321") {
			t.Fatalf("expected scrubbed stderr error, got %q", stderrOut)
		}
	})
}

func TestREPLSlashTableCommands_HelpSteerAndQuit(t *testing.T) {
	sess, err := hyperion.NewSession(&recordingModelClient{}, stubSandbox{}, hyperion.Config{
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

func TestSidecarCLIFlagsAppendPromptApprovalBunBinAndListModelsJSON(t *testing.T) {
	t.Run("append-system-prompt-file reads files and errors cleanly when missing", func(t *testing.T) {
		clearHarnessEnv(t)
		dir := t.TempDir()
		p1 := filepath.Join(dir, "rule1.md")
		p2 := filepath.Join(dir, "rule2.md")
		writeTestFile(t, p1, "RULE_ALPHA")
		writeTestFile(t, p2, "RULE_BETA")

		opts, err := parseOptions([]string{
			"-append-system-prompt-file", p1,
			"-append-system-prompt-file", p2,
		})
		if err != nil {
			t.Fatalf("parseOptions failed: %v", err)
		}

		sdkOpts := append([]sdk.Option{
			sdk.WithOptions(sdk.Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
		}, opts.sdkOptions(nil, false)...)
		sdkOpts = append(sdkOpts,
			sdk.WithInMemory(),
			sdk.WithWorkDir(dir),
			sdk.WithModelClient(stubModelClient{}),
			sdk.WithSandbox(stubSandbox{}),
		)
		res, err := sdk.CreateSession(context.Background(), sdkOpts...)
		if err != nil {
			t.Fatalf("sdk.CreateSession failed: %v", err)
		}
		defer func() { _ = res.Session.Close(context.Background()) }()

		sys := res.Session.PromptSnapshot().SystemPrompt
		if !strings.Contains(sys, "RULE_ALPHA") || !strings.Contains(sys, "RULE_BETA") {
			t.Fatalf("expected appended prompt files in SystemPrompt, got:\n%s", sys)
		}

		if _, err := parseOptions([]string{"-append-system-prompt-file", filepath.Join(dir, "missing.md")}); err == nil || !strings.Contains(err.Error(), "append-system-prompt-file") {
			t.Fatalf("expected clean error for unreadable -append-system-prompt-file, got %v", err)
		}
	})

	t.Run("system-prompt-file replaces default prefix while preserving appended sections and errors cleanly when missing", func(t *testing.T) {
		clearHarnessEnv(t)
		dir := t.TempDir()
		prefixFile := filepath.Join(dir, "system.md")
		appendFile := filepath.Join(dir, "append.md")
		writeTestFile(t, prefixFile, "You are a dedicated migration auditor.")
		writeTestFile(t, appendFile, "APPENDED_EXTRA_GUIDANCE")

		opts, err := parseOptions([]string{
			"-system-prompt-file", prefixFile,
			"-append-system-prompt-file", appendFile,
		})
		if err != nil {
			t.Fatalf("parseOptions failed: %v", err)
		}
		if strings.TrimSpace(opts.systemPromptPrefix) != "You are a dedicated migration auditor." {
			t.Fatalf("unexpected systemPromptPrefix: %q", opts.systemPromptPrefix)
		}

		sdkOpts := append([]sdk.Option{
			sdk.WithOptions(sdk.Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
		}, opts.sdkOptions(nil, false)...)
		sdkOpts = append(sdkOpts,
			sdk.WithInMemory(),
			sdk.WithWorkDir(dir),
			sdk.WithModelClient(stubModelClient{}),
			sdk.WithSandbox(stubSandbox{}),
		)
		res, err := sdk.CreateSession(context.Background(), sdkOpts...)
		if err != nil {
			t.Fatalf("sdk.CreateSession failed: %v", err)
		}
		defer func() { _ = res.Session.Close(context.Background()) }()

		sys := res.Session.PromptSnapshot().SystemPrompt
		if !strings.HasPrefix(sys, "You are a dedicated migration auditor.\n") {
			t.Fatalf("expected overridden prefix at start of SystemPrompt, got:\n%s", sys)
		}
		if strings.Contains(sys, "You are a code-first engineering agent.") {
			t.Fatalf("default persona leaked when -system-prompt-file was set:\n%s", sys)
		}
		if !strings.Contains(sys, "APPENDED_EXTRA_GUIDANCE") {
			t.Fatalf("expected appended section preserved with -system-prompt-file:\n%s", sys)
		}

		if _, err := parseOptions([]string{"-system-prompt-file", filepath.Join(dir, "missing.md")}); err == nil || !strings.Contains(err.Error(), "system-prompt-file") {
			t.Fatalf("expected clean error for unreadable -system-prompt-file, got %v", err)
		}
	})

	t.Run("approval-for-edits tracking and bun-bin wiring", func(t *testing.T) {
		clearHarnessEnv(t)
		optsExplicitFalse, err := parseOptions([]string{"-approval-for-edits=false", "-bun-bin", "/nonexistent/sidecar-bun"})
		if err != nil {
			t.Fatalf("parseOptions failed: %v", err)
		}
		if !optsExplicitFalse.approvalForEditsSet || optsExplicitFalse.approvalForEdits {
			t.Fatalf("expected approvalForEditsSet=true approvalForEdits=false, got %+v", optsExplicitFalse)
		}
		if optsExplicitFalse.bunBin != "/nonexistent/sidecar-bun" {
			t.Fatalf("unexpected bunBin: %q", optsExplicitFalse.bunBin)
		}

		requireEditApproval := !optsExplicitFalse.autoApprove
		if optsExplicitFalse.approvalForEditsSet {
			requireEditApproval = optsExplicitFalse.approvalForEdits
		}
		if requireEditApproval {
			t.Fatal("expected explicit -approval-for-edits=false to override !autoApprove")
		}

		bunOpts := append([]sdk.Option{
			sdk.WithOptions(sdk.Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
		}, optsExplicitFalse.sdkOptions(nil, false)...)
		bunOpts = append(bunOpts,
			sdk.WithInMemory(),
			sdk.WithWorkDir(t.TempDir()),
			sdk.WithModelClient(stubModelClient{}),
		)
		_, err = sdk.CreateSession(context.Background(), bunOpts...)
		if err == nil || !strings.Contains(err.Error(), "sidecar-bun") {
			t.Fatalf("expected -bun-bin path error from LocalBunSandbox, got %v", err)
		}
	})

	t.Run("list-models-json with -no-magpie and with mock Magpie gateway", func(t *testing.T) {
		clearHarnessEnv(t)
		home := t.TempDir()
		writeTestFile(t, filepath.Join(home, ".pi", "agent", "models.json"), `{
  "providers": {
    "local-pi": {
      "api": "openai-completions",
      "baseUrl": "https://local.example.com/v1",
      "apiKey": "sk-secret-do-not-leak",
      "models": [{ "id": "local-fast", "name": "Local Fast", "reasoning": true, "contextWindow": 64000 }]
    }
  }
}`)

		optsNoMagpie, err := parseOptions([]string{"-list-models-json", "-no-magpie", "-magpie-addr", "127.0.0.1:1"})
		if err != nil {
			t.Fatalf("parseOptions -list-models-json failed: %v", err)
		}
		if !optsNoMagpie.listModelsJSON || !optsNoMagpie.noMagpie {
			t.Fatalf("unexpected opts: %+v", optsNoMagpie)
		}

		var buf bytes.Buffer
		if err := printModelsJSON(context.Background(), &buf, home, optsNoMagpie); err != nil {
			t.Fatalf("printModelsJSON(-no-magpie) failed: %v", err)
		}
		if strings.Contains(buf.String(), "sk-secret-do-not-leak") {
			t.Fatalf("JSON output leaked API key: %s", buf.String())
		}

		var parsed rpc.ListModelsData
		if err := json.Unmarshal(buf.Bytes(), &parsed); err != nil {
			t.Fatalf("unmarshal list-models-json output: %v\nraw=%s", err, buf.String())
		}
		if len(parsed.Models) != 1 || parsed.Models[0].ID != "local-pi/local-fast" || parsed.Models[0].ContextWindow != 64000 {
			t.Fatalf("unexpected local models JSON: %+v", parsed.Models)
		}

		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/models" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"data": [{
					"id": "devin/claude-opus-5-5",
					"owned_by": "devin",
					"magpie_label": "Claude Opus 5.5",
					"context_window": 200000,
					"native_endpoints": ["/v1/messages"],
					"reasoning": true,
					"reasoning_levels": ["medium", "high"]
				}]
			}`))
		}))
		defer gw.Close()

		optsMagpie, err := parseOptions([]string{"-list-models-json", "-magpie-addr", gw.URL})
		if err != nil {
			t.Fatalf("parseOptions -magpie-addr failed: %v", err)
		}
		var magpieBuf bytes.Buffer
		if err := printModelsJSON(context.Background(), &magpieBuf, home, optsMagpie); err != nil {
			t.Fatalf("printModelsJSON(magpie) failed: %v", err)
		}
		var magpieParsed rpc.ListModelsData
		if err := json.Unmarshal(magpieBuf.Bytes(), &magpieParsed); err != nil {
			t.Fatalf("unmarshal magpie list-models-json: %v", err)
		}
		if len(magpieParsed.Models) != 2 {
			t.Fatalf("expected 2 merged models (local + magpie), got %+v", magpieParsed.Models)
		}

		// Graceful degradation when Magpie is unreachable.
		optsBadGW, _ := parseOptions([]string{"-list-models-json", "-magpie-addr", "http://127.0.0.1:1"})
		var degradedBuf bytes.Buffer
		if err := printModelsJSON(context.Background(), &degradedBuf, home, optsBadGW); err != nil {
			t.Fatalf("expected graceful degradation on unreachable Magpie, got %v", err)
		}
		var degradedParsed rpc.ListModelsData
		if err := json.Unmarshal(degradedBuf.Bytes(), &degradedParsed); err != nil || len(degradedParsed.Models) != 1 {
			t.Fatalf("expected fallback to 1 local model, got %+v (err=%v)", degradedParsed, err)
		}

		// Verify -magpie-config-dir gateway.json discovery and Anthropic Magpie model auth resolution.
		magpieDir := t.TempDir()
		addr := strings.TrimPrefix(gw.URL, "http://")
		writeTestFile(t, filepath.Join(magpieDir, "gateway.json"), `{"addr":"`+addr+`"}`)
		optsCfgDir, err := parseOptions([]string{"-magpie-config-dir", magpieDir, "-model", "devin/claude-opus-5-5"})
		if err != nil {
			t.Fatalf("parseOptions -magpie-config-dir failed: %v", err)
		}
		mr, magpieEnv := buildCLIModelRuntime(context.Background(), home, t.TempDir(), optsCfgDir, true)
		if magpieEnv == nil {
			t.Fatal("expected non-nil magpieEnv from -magpie-config-dir")
		}
		defer func() { _ = magpieEnv.Close() }()
		resolved, err := mr.Resolve(sdk.ModelResolveRequest{Model: "devin/claude-opus-5-5"})
		if err != nil {
			t.Fatalf("expected Anthropic Magpie model to resolve cleanly, got %v", err)
		}
		if resolved.APIKey != "magpie" || resolved.Provider != sdk.APIAnthropic {
			t.Fatalf("unexpected resolved Magpie model: %+v", resolved)
		}
		if len(magpieEnv.MCPServers) != 1 {
			t.Fatalf("expected 1 Magpie Hub MCP server when includeMagpieMCP=true, got %+v", magpieEnv.MCPServers)
		}
	})

	t.Run("resume missing session preserves session not found message", func(t *testing.T) {
		clearHarnessEnv(t)
		traceDir := t.TempDir()
		err := run([]string{"-mode", "rpc", "-trace-dir", traceDir, "-resume", "does-not-exist", "-no-magpie"})
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "session not found") {
			t.Fatalf("expected 'session not found' error, got %v", err)
		}
	})
}
