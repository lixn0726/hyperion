package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hyperion"
	"hyperion/magpie"
	"hyperion/model"
	"hyperion/sdk"
	"hyperion/tui"
)

func TestTranslateEvent(t *testing.T) {
	t.Run("core event mappings", func(t *testing.T) {
		ev, ok := translateEvent(hyperion.Event{
			Kind:   hyperion.EventTurnStart,
			TurnID: "t1",
			Prompt: "hello",
		}, 0)
		if !ok || ev.Kind != tui.EventTurnStart || ev.TurnID != "t1" || ev.Text != "hello" {
			t.Fatalf("unexpected TurnStart: ok=%v ev=%+v", ok, ev)
		}

		ev, ok = translateEvent(hyperion.Event{
			Kind:       hyperion.EventTurnEnd,
			TurnID:     "t1",
			Outcome:    hyperion.TurnCompleted,
			StopReason: "end_turn",
			Reply:      "done",
			TurnUsage:  model.Usage{InputTokens: 100, OutputTokens: 50, CacheReadTokens: 20},
			TotalUsage: model.Usage{InputTokens: 300, OutputTokens: 120, CacheReadTokens: 80},
		}, 420)
		if !ok || ev.Kind != tui.EventTurnEnd || ev.Outcome != "completed" || ev.StopReason != "end_turn" {
			t.Fatalf("unexpected TurnEnd: ok=%v ev=%+v", ok, ev)
		}
		if ev.TotalUsage == nil || ev.TotalUsage.PromptTokens != 420 || ev.TotalUsage.OutputTokens != 120 {
			t.Fatalf("unexpected TurnEnd TotalUsage: %+v", ev.TotalUsage)
		}

		ev, ok = translateEvent(hyperion.Event{Kind: hyperion.EventTextDelta, TurnID: "t1", Text: "hi"}, 0)
		if !ok || ev.Kind != tui.EventTextDelta || ev.Text != "hi" {
			t.Fatalf("unexpected TextDelta: %+v", ev)
		}
		ev, ok = translateEvent(hyperion.Event{Kind: hyperion.EventThinkingDelta, TurnID: "t1", Text: "hmm"}, 0)
		if !ok || ev.Kind != tui.EventThinkingDelta || ev.Text != "hmm" {
			t.Fatalf("unexpected ThinkingDelta: %+v", ev)
		}

		ev, ok = translateEvent(hyperion.Event{
			Kind:       hyperion.EventToolStart,
			ToolCallID: "c1",
			ToolName:   "read_file",
			Intent:     "读取文件",
			ToolInput:  json.RawMessage(`{"path":"a.go"}`),
		}, 0)
		if !ok || ev.Kind != tui.EventToolStart || ev.ToolIntent != "读取文件" || ev.ToolInput != `{"path":"a.go"}` {
			t.Fatalf("unexpected ToolStart: %+v", ev)
		}

		ev, ok = translateEvent(hyperion.Event{
			Kind:       hyperion.EventToolEnd,
			ToolCallID: "c1",
			ToolName:   "read_file",
			ToolOutput: "permission denied",
			ToolError:  true,
			DurationMS: 12,
		}, 0)
		if !ok || ev.Kind != tui.EventToolEnd || ev.ToolError != "permission denied" || ev.ToolOutput != "" {
			t.Fatalf("unexpected ToolEnd error: %+v", ev)
		}

		ev, ok = translateEvent(hyperion.Event{
			Kind:       hyperion.EventStepStart,
			Step:       2,
			Intent:     "list files",
			Code:       "console.log(1)",
			ToolCallID: "c2",
		}, 0)
		if !ok || ev.Kind != tui.EventStepStart || ev.StepNumber != 2 || ev.StepIntent != "list files" {
			t.Fatalf("unexpected StepStart: %+v", ev)
		}

		ev, ok = translateEvent(hyperion.Event{
			Kind:   hyperion.EventStepChunk,
			Step:   2,
			Stream: "stdout",
			Text:   "1\n",
		}, 0)
		if !ok || ev.Kind != tui.EventStepChunk || ev.Stream != "stdout" || ev.Text != "1\n" {
			t.Fatalf("unexpected StepChunk: %+v", ev)
		}

		ev, ok = translateEvent(hyperion.Event{
			Kind: hyperion.EventStepEnd,
			Step: 2,
			Result: &hyperion.ExecResult{
				ExitCode: 1,
				Duration: 250 * time.Millisecond,
			},
		}, 0)
		if !ok || ev.Kind != tui.EventStepEnd || ev.StepExitCode != 1 || !ev.StepFailed || ev.DurationMS != 250 {
			t.Fatalf("unexpected StepEnd: %+v", ev)
		}

		ev, ok = translateEvent(hyperion.Event{
			Kind: hyperion.EventHostCall,
			Step: 2,
			HostCall: &hyperion.HostCallRecord{
				Capability: "fs.write",
				Risk:       hyperion.RiskMutating,
				DurationMS: 5,
			},
		}, 0)
		if !ok || ev.Kind != tui.EventHostCall || ev.HostCapability != "fs.write" || ev.HostRisk != "mutating" {
			t.Fatalf("unexpected HostCall: %+v", ev)
		}
		if _, ok := translateEvent(hyperion.Event{Kind: hyperion.EventHostCall}, 0); ok {
			t.Fatalf("expected nil HostCall to be ignored")
		}

		ev, ok = translateEvent(hyperion.Event{Kind: hyperion.EventSteering, Text: "focus"}, 0)
		if !ok || ev.Kind != tui.EventSteering || ev.Text != "focus" {
			t.Fatalf("unexpected Steering: %+v", ev)
		}
		ev, ok = translateEvent(hyperion.Event{Kind: hyperion.EventFollowUp, Text: "next"}, 0)
		if !ok || ev.Kind != tui.EventFollowUp || ev.Text != "next" {
			t.Fatalf("unexpected FollowUp: %+v", ev)
		}

		ev, ok = translateEvent(hyperion.Event{
			Kind: hyperion.EventCompaction,
			Compaction: &hyperion.CompactionResult{
				ArchivedCount: 6,
				FirstKeptSeq:  7,
				Usage:         model.Usage{InputTokens: 500},
			},
		}, 0)
		if !ok || ev.Kind != tui.EventCompaction || ev.CompactedTokens != 500 || !strings.Contains(ev.CompactionNote, "6") {
			t.Fatalf("unexpected Compaction: %+v", ev)
		}

		ev, ok = translateEvent(hyperion.Event{
			Kind:       hyperion.EventUsage,
			TotalUsage: model.Usage{InputTokens: 1000, OutputTokens: 200},
		}, 777)
		if !ok || ev.Kind != tui.EventUsage || ev.TotalUsage == nil || ev.TotalUsage.PromptTokens != 777 {
			t.Fatalf("unexpected Usage: %+v", ev)
		}

		if _, ok := translateEvent(hyperion.Event{Kind: hyperion.EventKind("unknown")}, 0); ok {
			t.Fatalf("expected unknown event to return false")
		}
	})
}

func TestHydrateHistory(t *testing.T) {
	msgs := []hyperion.SequencedMessage{
		{
			Seq: 1,
			Msg: model.Message{
				Role:   model.RoleUser,
				Blocks: []model.Block{{Kind: model.BlockText, Text: "check files"}},
			},
		},
		{
			Seq: 2,
			Msg: model.Message{
				Role: model.RoleAssistant,
				Blocks: []model.Block{
					{Kind: model.BlockThinking, Text: "need to inspect"},
					{Kind: model.BlockText, Text: "Checking now."},
					{Kind: model.BlockToolCall, ID: "tc-1", Name: "run_code", Input: json.RawMessage(`{"code":"ls"}`)},
					{Kind: model.BlockToolCall, ID: "tc-2", Name: "read_file", Input: json.RawMessage(`{"path":"missing"}`)},
				},
			},
		},
		{
			Seq: 3,
			Msg: model.Message{
				Role: model.RoleUser,
				Blocks: []model.Block{
					{Kind: model.BlockToolResult, ToolUseID: "tc-1", Text: "main.go"},
					{Kind: model.BlockToolResult, ToolUseID: "tc-2", Text: "not found", IsError: true},
				},
			},
		},
	}

	items := hydrateHistory(msgs)
	if len(items) != 4 {
		t.Fatalf("expected 4 history items, got %d: %+v", len(items), items)
	}
	if items[0].Role != "user" || items[0].Text != "check files" {
		t.Fatalf("unexpected item[0]: %+v", items[0])
	}
	if items[1].Role != "assistant" || items[1].Thinking != "need to inspect" || items[1].Text != "Checking now." {
		t.Fatalf("unexpected item[1]: %+v", items[1])
	}
	if items[2].Role != "tool" || items[2].ToolName != "run_code" || items[2].ToolOutput != "main.go" || items[2].ToolError != "" {
		t.Fatalf("unexpected item[2]: %+v", items[2])
	}
	if items[3].Role != "tool" || items[3].ToolName != "read_file" || items[3].ToolError != "not found" || items[3].ToolOutput != "" {
		t.Fatalf("unexpected item[3]: %+v", items[3])
	}
}

func TestDetectGitBranch(t *testing.T) {
	t.Run("normal repo and nested subdir", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/feat/tui-wire\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		sub := filepath.Join(root, "cmd", "app")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		if got := detectGitBranch(root); got != "feat/tui-wire" {
			t.Fatalf("root branch = %q, want %q", got, "feat/tui-wire")
		}
		if got := detectGitBranch(sub); got != "feat/tui-wire" {
			t.Fatalf("subdir branch = %q, want %q", got, "feat/tui-wire")
		}
	})

	t.Run("worktree gitdir file", func(t *testing.T) {
		base := t.TempDir()
		actualGitDir := filepath.Join(base, "main-repo", ".git", "worktrees", "wt1")
		if err := os.MkdirAll(actualGitDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(actualGitDir, "HEAD"), []byte("ref: refs/heads/wt-branch\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		wtDir := filepath.Join(base, "wt1")
		if err := os.MkdirAll(wtDir, 0o755); err != nil {
			t.Fatal(err)
		}
		rel, err := filepath.Rel(wtDir, actualGitDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+rel+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := detectGitBranch(wtDir); got != "wt-branch" {
			t.Fatalf("worktree branch = %q, want %q", got, "wt-branch")
		}
	})

	t.Run("detached HEAD", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("abcdef1234567890abcdef1234567890abcdef12\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := detectGitBranch(root); got != "abcdef1" {
			t.Fatalf("detached HEAD = %q, want %q", got, "abcdef1")
		}
	})
}

func TestFormatSkillPrompt(t *testing.T) {
	entry := magpie.SkillEntry{
		Name: "tdd",
		Path: "/skills/tdd/SKILL.md",
	}
	base := formatSkillPrompt(entry, "Write tests first.", "")
	if !strings.Contains(base, `<skill name="tdd">`) || !strings.Contains(base, "Write tests first.") {
		t.Fatalf("unexpected base skill prompt: %q", base)
	}
	if strings.Contains(base, "User request:") {
		t.Fatalf("did not expect User request section when extraArgs is empty: %q", base)
	}

	withExtra := formatSkillPrompt(entry, "Write tests first.", "implement parser")
	if !strings.Contains(withExtra, "User request:\nimplement parser") {
		t.Fatalf("missing extra request in skill prompt: %q", withExtra)
	}
}

func TestApproveFlow(t *testing.T) {
	t.Run("allow once and deny", func(t *testing.T) {
		b := newSDKBackend(nil, t.TempDir(), nil)
		defer b.Close(context.Background())

		go func() {
			p := <-b.ApprovalRequests()
			p.Respond(tui.ApprovalDecision{Allowed: true})

			p2 := <-b.ApprovalRequests()
			p2.Respond(tui.ApprovalDecision{Allowed: false, Reason: "too risky"})
		}()

		req := hyperion.ApprovalRequest{Turn: 1, Step: 1, Capability: "fs.write", Risk: hyperion.RiskMutating}
		allowed, _ := b.approve(context.Background(), req)
		if !allowed {
			t.Fatalf("expected first approval to be allowed")
		}
		allowed, reason := b.approve(context.Background(), req)
		if allowed || reason != "too risky" {
			t.Fatalf("expected second approval denied with reason, got allowed=%v reason=%q", allowed, reason)
		}
	})

	t.Run("allow session and reset", func(t *testing.T) {
		b := newSDKBackend(nil, t.TempDir(), nil)
		defer b.Close(context.Background())

		req := hyperion.ApprovalRequest{Capability: "shell.exec", Risk: hyperion.RiskMutating}
		go func() {
			p := <-b.ApprovalRequests()
			p.Respond(tui.ApprovalDecision{Allowed: true, AllowSession: true})
		}()

		allowed, _ := b.approve(context.Background(), req)
		if !allowed {
			t.Fatalf("expected allow-session approval to succeed")
		}

		// Second call must fast-path without blocking on approvalCh.
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		allowed, _ = b.approve(ctx, req)
		if !allowed {
			t.Fatalf("expected cached session approval fast-path")
		}

		// After session reset, approval must be requested again.
		b.resetSessionTracking()
		ctx2, cancel2 := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel2()
		allowed, _ = b.approve(ctx2, req)
		if allowed {
			t.Fatalf("expected fail-closed after session reset when no responder is attached")
		}
	})

	t.Run("context cancel and close fail closed", func(t *testing.T) {
		b := newSDKBackend(nil, t.TempDir(), nil)
		req := hyperion.ApprovalRequest{Capability: "fs.delete", Risk: hyperion.RiskMutating}

		// Cancel while waiting for receiver to pick up.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if allowed, _ := b.approve(ctx, req); allowed {
			t.Fatalf("expected canceled context to fail closed")
		}

		// Close while waiting for decision after pickup.
		picked := make(chan struct{})
		go func() {
			<-b.ApprovalRequests()
			close(picked)
		}()
		done := make(chan bool, 1)
		go func() {
			allowed, _ := b.approve(context.Background(), req)
			done <- allowed
		}()

		<-picked
		if err := b.Close(context.Background()); err != nil {
			t.Fatalf("Close error: %v", err)
		}
		if allowed := <-done; allowed {
			t.Fatalf("expected Close to fail closed waiting approval")
		}
	})
}

func TestMagpieProviderCurrentModelAndDefaultThinking(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workDir := t.TempDir()

	specs := []sdk.ModelSpec{
		{
			ID:             "boomfirst-gemini/gemini-4",
			RequestModel:   "boomfirst-gemini/gemini-4",
			Provider:       "boomfirst-gemini",
			DisplayName:    "Gemini 4 Carbon",
			API:            sdk.APIOpenAI,
			BaseURL:        "http://127.0.0.1:1/v1",
			APIKey:         "magpie-local",
			ContextWindow:  1000000,
			ThinkingLevels: nil,
		},
		{
			ID:              "codex/gpt-6-luna",
			RequestModel:    "codex/gpt-6-luna",
			Provider:        "codex",
			DisplayName:     "GPT-6-Luna · ChatGPT",
			API:             sdk.APIOpenAIResponses,
			BaseURL:         "http://127.0.0.1:1/v1",
			APIKey:          "magpie-local",
			ContextWindow:   272000,
			ThinkingLevels:  []string{"low", "medium", "high", "xhigh"},
			DefaultThinking: "high",
		},
	}

	makeEnv := func() *magpie.Environment {
		mr := sdk.NewInMemoryModelRuntime(specs...)
		return &magpie.Environment{
			ModelRuntime: mr,
			DefaultModel: "codex/gpt-6-luna",
			Models:       mr.List(),
		}
	}

	t.Run("default thinking and active Magpie provider/current badge", func(t *testing.T) {
		env := makeEnv()
		b := newSDKBackend(env, workDir, nil)
		rt, err := initRuntime(context.Background(), cliConfig{readOnly: true}, workDir, env, b)
		if err != nil {
			t.Fatalf("initRuntime failed: %v", err)
		}
		b.setRuntime(rt)
		defer b.Close(context.Background())

		// Core session stores transport API ("openai-responses"), while TUI state shows Magpie provider ("codex").
		if got := rt.Session().State().Provider; got != sdk.APIOpenAIResponses {
			t.Fatalf("expected raw session provider %q, got %q", sdk.APIOpenAIResponses, got)
		}

		st := b.State()
		if st.Provider != "codex" {
			t.Fatalf("State.Provider = %q, want %q", st.Provider, "codex")
		}
		if st.DisplayModel != "GPT-6-Luna · ChatGPT" {
			t.Fatalf("State.DisplayModel = %q, want %q", st.DisplayModel, "GPT-6-Luna · ChatGPT")
		}
		if st.ReasoningEffort != "high" {
			t.Fatalf("State.ReasoningEffort = %q, want %q", st.ReasoningEffort, "high")
		}

		models := b.ListModels()
		var currentIDs []string
		for _, m := range models {
			if m.Current {
				currentIDs = append(currentIDs, m.ID)
			}
		}
		if len(currentIDs) != 1 || currentIDs[0] != "codex/gpt-6-luna" {
			t.Fatalf("ListModels current IDs = %v, want [codex/gpt-6-luna]", currentIDs)
		}

		// /new preserves model default thinking when unset.
		if err := b.NewSession(context.Background()); err != nil {
			t.Fatalf("NewSession failed: %v", err)
		}
		if got := b.State().ReasoningEffort; got != "high" {
			t.Fatalf("ReasoningEffort after NewSession = %q, want %q", got, "high")
		}

		// Switching to non-reasoning model updates Provider, Current, and clears effort.
		if err := b.SwitchModel(context.Background(), "boomfirst-gemini/gemini-4"); err != nil {
			t.Fatalf("SwitchModel failed: %v", err)
		}
		st = b.State()
		if st.Provider != "boomfirst-gemini" || st.ReasoningEffort != "" {
			t.Fatalf("after SwitchModel state = (provider=%q effort=%q), want (boomfirst-gemini, \"\")", st.Provider, st.ReasoningEffort)
		}
		currentIDs = nil
		for _, m := range b.ListModels() {
			if m.Current {
				currentIDs = append(currentIDs, m.ID)
			}
		}
		if len(currentIDs) != 1 || currentIDs[0] != "boomfirst-gemini/gemini-4" {
			t.Fatalf("ListModels current IDs after switch = %v, want [boomfirst-gemini/gemini-4]", currentIDs)
		}
	})

	t.Run("explicit thinking flag is preserved", func(t *testing.T) {
		env := makeEnv()
		b := newSDKBackend(env, workDir, nil)
		rt, err := initRuntime(context.Background(), cliConfig{readOnly: true, thinking: "low"}, workDir, env, b)
		if err != nil {
			t.Fatalf("initRuntime failed: %v", err)
		}
		b.setRuntime(rt)
		defer b.Close(context.Background())

		if got := b.State().ReasoningEffort; got != "low" {
			t.Fatalf("ReasoningEffort with explicit -thinking = %q, want %q", got, "low")
		}
	})
}

func TestResolveProgName(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "hyperion-tui"},
		{"   ", "hyperion-tui"},
		{".", "hyperion-tui"},
		{"/", "hyperion-tui"},
		{"hyperion", "hyperion"},
		{"/Users/felix/.local/bin/hyperion", "hyperion"},
		{"./hyperion-tui", "hyperion-tui"},
	}
	for _, tc := range cases {
		if got := resolveProgName(tc.in); got != tc.want {
			t.Fatalf("resolveProgName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestParseFlagsAndListMCPServers(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workDir := t.TempDir()

	cfg, err := parseFlags("hyperion", []string{
		"-cwd", workDir,
		"-mcp", "alpha=https://example.com/mcp",
		"-mcp", "beta=echo hi",
		"-mcp-config", "mcp.json",
		"-no-mcp",
	}, io.Discard)
	if err != nil {
		t.Fatalf("parseFlags failed: %v", err)
	}
	if cfg.mcpConfig != "mcp.json" || !cfg.noMCP || len(cfg.mcpSpecs) != 2 {
		t.Fatalf("unexpected parsed flags: %+v", cfg)
	}

	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
					{"name": "lookup", "annotations": map[string]any{"readOnlyHint": true}},
				},
			},
		})
	}))
	defer mcpSrv.Close()

	mr := sdk.NewInMemoryModelRuntime(sdk.ModelSpec{
		ID:      "codex/gpt-6-luna",
		API:     sdk.APIOpenAIResponses,
		BaseURL: "http://127.0.0.1:1/v1",
		APIKey:  "magpie-local",
	})
	env := &magpie.Environment{
		ModelRuntime: mr,
		DefaultModel: "codex/gpt-6-luna",
		Models:       mr.List(),
	}
	b := newSDKBackend(env, workDir, nil)
	rt, err := initRuntime(context.Background(), cliConfig{
		readOnly: true,
		mcpSpecs: repeatableArgs{"docs=" + mcpSrv.URL},
	}, workDir, env, b)
	if err != nil {
		t.Fatalf("initRuntime with MCP failed: %v", err)
	}
	b.setRuntime(rt)
	defer b.Close(context.Background())

	servers := b.ListMCPServers()
	if len(servers) != 1 || servers[0].Name != "docs" || servers[0].Transport != "http" || servers[0].ToolCount != 1 || servers[0].Tools[0] != "lookup" {
		t.Fatalf("unexpected ListMCPServers(): %+v", servers)
	}
}

func TestParseFlagsSafetyModeAndSandboxRuntime(t *testing.T) {
	cases := []struct {
		name        string
		args        []string
		wantMode    string
		wantRuntime string
		wantErr     bool
	}{
		{
			name:        "valid safety-mode and sandbox-runtime",
			args:        []string{"-safety-mode", "request", "-sandbox-runtime", "quickjs"},
			wantMode:    "request",
			wantRuntime: "quickjs",
		},
		{
			name:        "normalizes aliases",
			args:        []string{"-safety-mode", "ro", "-sandbox-runtime", "local-bun"},
			wantMode:    "readonly",
			wantRuntime: "bun",
		},
		{
			name:     "consistent read-only and safety-mode readonly",
			args:     []string{"-read-only", "-safety-mode", "readonly"},
			wantMode: "readonly",
		},
		{
			name:    "conflicting read-only and safety-mode turbo rejected",
			args:    []string{"-read-only", "-safety-mode", "turbo"},
			wantErr: true,
		},
		{
			name:    "conflicting read-only=false and safety-mode readonly rejected",
			args:    []string{"-read-only=false", "-safety-mode", "readonly"},
			wantErr: true,
		},
		{
			name:    "invalid safety-mode rejected",
			args:    []string{"-safety-mode", "yolo"},
			wantErr: true,
		},
		{
			name:    "invalid sandbox-runtime rejected",
			args:    []string{"-sandbox-runtime", "deno"},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var errBuf strings.Builder
			cfg, err := parseFlags("hyperion-tui", tc.args, &errBuf)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for args %v, got nil", tc.args)
				}
				if errBuf.Len() == 0 {
					t.Errorf("expected error message written to stderr for args %v", tc.args)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseFlags(%v) failed: %v", tc.args, err)
			}
			if cfg.safetyMode != tc.wantMode || cfg.sandboxRuntime != tc.wantRuntime {
				t.Fatalf("got (mode=%q, runtime=%q), want (%q, %q)", cfg.safetyMode, cfg.sandboxRuntime, tc.wantMode, tc.wantRuntime)
			}
		})
	}
}

func TestSDKBackendModeAndSandboxSwitching(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workDir := t.TempDir()

	mr := sdk.NewInMemoryModelRuntime(sdk.ModelSpec{
		ID:      "codex/gpt-6-luna",
		API:     sdk.APIOpenAIResponses,
		BaseURL: "http://127.0.0.1:1/v1",
		APIKey:  "magpie-local",
	})
	env := &magpie.Environment{
		ModelRuntime: mr,
		DefaultModel: "codex/gpt-6-luna",
		Models:       mr.List(),
	}

	b := newSDKBackend(env, workDir, nil)
	rt, err := initRuntime(context.Background(), cliConfig{
		safetyMode:     "request",
		sandboxRuntime: "bun",
		noMCP:          true,
	}, workDir, env, b)
	if err != nil {
		t.Fatalf("initRuntime failed: %v", err)
	}
	b.setRuntime(rt)
	defer b.Close(context.Background())

	st := b.State()
	if st.SafetyMode != "request" || st.SandboxRuntime != "bun" || st.ReadOnly {
		t.Fatalf("initial State() = (safety=%q runtime=%q ro=%v), want (request, bun, false)", st.SafetyMode, st.SandboxRuntime, st.ReadOnly)
	}

	modes := b.ListSafetyModes()
	if len(modes) != 4 {
		t.Fatalf("ListSafetyModes() returned %d options, want 4", len(modes))
	}
	var currentModes []string
	for _, m := range modes {
		if m.Current {
			currentModes = append(currentModes, m.ID)
		}
	}
	if len(currentModes) != 1 || currentModes[0] != "request" {
		t.Fatalf("current safety modes = %v, want [request]", currentModes)
	}

	// Switch to readonly and verify State + ReadOnly + ListSafetyModes update.
	if err := b.SetSafetyMode(context.Background(), "readonly"); err != nil {
		t.Fatalf("SetSafetyMode(readonly) failed: %v", err)
	}
	st = b.State()
	if st.SafetyMode != "readonly" || !st.ReadOnly {
		t.Fatalf("after readonly State() = (safety=%q ro=%v), want (readonly, true)", st.SafetyMode, st.ReadOnly)
	}

	// Switch to turbo.
	if err := b.SetSafetyMode(context.Background(), "turbo"); err != nil {
		t.Fatalf("SetSafetyMode(turbo) failed: %v", err)
	}
	st = b.State()
	if st.SafetyMode != "turbo" || st.ReadOnly {
		t.Fatalf("after turbo State() = (safety=%q ro=%v), want (turbo, false)", st.SafetyMode, st.ReadOnly)
	}

	// Invalid safety mode fails cleanly.
	if err := b.SetSafetyMode(context.Background(), "invalid"); err == nil {
		t.Fatal("expected error for invalid safety mode")
	}

	// Inspect sandbox runtimes: bun is current, unavailable runtimes are clearly annotated.
	runtimes := b.ListSandboxRuntimes()
	if len(runtimes) != 2 {
		t.Fatalf("ListSandboxRuntimes() returned %d options, want 2", len(runtimes))
	}
	for _, opt := range runtimes {
		if opt.ID == "bun" && !opt.Current {
			t.Errorf("expected bun runtime to be marked Current")
		}
		if opt.ID == "quickjs" && !hyperion.IsSandboxRuntimeRegistered(hyperion.SandboxRuntimeQuickJS) {
			if !strings.Contains(opt.Description, "unavailable") {
				t.Errorf("expected unregistered quickjs runtime description to note unavailability, got %q", opt.Description)
			}
		}
	}

	if err := b.SetSandboxRuntime(context.Background(), "bun"); err != nil {
		t.Fatalf("SetSandboxRuntime(bun) failed: %v", err)
	}
	if err := b.SetSandboxRuntime(context.Background(), "invalid"); err == nil {
		t.Fatal("expected error for invalid sandbox runtime")
	}
}
