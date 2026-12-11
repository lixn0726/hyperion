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
	"testing"
	"time"

	"hyperion"
	"hyperion/model"
)

func TestFirstByteTimeoutOptionFlowsIntoServices(t *testing.T) {
	services, err := CreateServices(context.Background(),
		WithWorkDir(t.TempDir()),
		WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
		WithFirstByteTimeout(37*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("CreateServices: %v", err)
	}
	if services.ModelRuntime.firstByteTimeout != 37*time.Millisecond {
		t.Fatalf("runtime firstByteTimeout = %v, want 37ms", services.ModelRuntime.firstByteTimeout)
	}
}

func TestOpenHappyPathZeroConfigDiscoveryAndEndToEndPrompt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w,
			"data: {\"choices\":[{\"delta\":{\"content\":\"hello from sdk\"}}]}\n\n"+
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":4}}\n\n"+
				"data: [DONE]\n\n")
	}))
	defer srv.Close()

	home := t.TempDir()
	work := t.TempDir()
	writeSDKTestFile(t, filepath.Join(home, ".pi", "agent", "models.json"), `{
  "providers": {
    "local": {
      "api": "openai-completions",
      "baseUrl": "`+srv.URL+`",
      "apiKey": "sk-local-test",
      "models": [{ "id": "gpt-6.2-sol" }]
    }
  }
}`)

	ctx := context.Background()
	sess, diags, err := Open(ctx,
		WithHomeDir(home),
		WithWorkDir(work),
		WithOptions(Options{
			HomeDir:             home,
			WorkDir:             work,
			WorkDirExplicit:     true,
			DisableEnvDiscovery: true,
			Sandbox:             &recordingSandbox{},
		}),
	)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	// The discovery fixture declares no catalog context window, so opening the
	// session emits exactly one warning about the 200K name-heuristic fallback.
	if len(diags) != 1 || diags[0].Severity != SeverityWarning || !strings.Contains(diags[0].Message, "no catalog context window") {
		t.Fatalf("expected 1 context-window fallback warning diagnostic, got %+v", diags)
	}
	res, err := sess.Prompt(ctx, "Say hi", nil)
	if err != nil {
		t.Fatalf("Prompt failed: %v", err)
	}
	if res.Reply != "hello from sdk" || res.Outcome != hyperion.TurnCompleted {
		t.Fatalf("unexpected TurnResult: %+v", res)
	}
	if st := sess.State(); st.Provider != APIOpenAI || st.Model != "local/gpt-6.2-sol" || st.RequestModel != "gpt-6.2-sol" {
		t.Fatalf("unexpected SessionState: %+v", st)
	}
}

func TestCreateSessionDefaultsReadOnlyToolsSkillsAndModelFallback(t *testing.T) {
	ctx := context.Background()

	t.Run("SynthesizeOnMaxSteps defaults to true and honors explicit false", func(t *testing.T) {
		loopToolClient := func() *scriptedClient {
			return &scriptedClient{
				provider: APIOpenAI,
				handler: func(_ context.Context, _ int, req model.Request, _ func(model.StreamEvent)) (model.Response, error) {
					// Detect the synthesis step by the transient prompt injected as the last user message.
					isSynthesisStep := func() bool {
						msgs := req.Messages
						if len(msgs) == 0 {
							return false
						}
						last := msgs[len(msgs)-1]
						if last.Role != model.RoleUser {
							return false
						}
						for _, b := range last.Blocks {
							if b.Kind == model.BlockText && strings.Contains(b.Text, "Step budget reached") {
								return true
							}
						}
						return false
					}()
					if isSynthesisStep {
						return model.Response{
							Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "synthesized answer"}}},
							StopReason: "end_turn",
						}, nil
					}
					return model.Response{
						Message: model.Message{
							Role: model.RoleAssistant,
							Blocks: []model.Block{{
								Kind:  model.BlockToolCall,
								ID:    "tc-loop",
								Name:  "run_code",
								Input: json.RawMessage(`{"intent":"probe","code":"console.log(1)"}`),
							}},
						},
						StopReason: "tool_use",
					}, nil
				},
			}
		}

		// Default: SynthesizeOnMaxSteps == true.
		sessSynth, _, err := Open(ctx,
			WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
			WithInMemory(),
			WithWorkDir(t.TempDir()),
			WithModelClient(loopToolClient()),
			WithSandbox(&recordingSandbox{}),
			WithMaxSteps(1),
		)
		if err != nil {
			t.Fatalf("Open(default synth) failed: %v", err)
		}
		defer func() { _ = sessSynth.Close(ctx) }()

		res, err := sessSynth.Prompt(ctx, "loop once", nil)
		if err != nil || res.StopReason != "max_steps_synthesized" || res.Reply != "synthesized answer" {
			t.Fatalf("expected synthesized stop on max steps, got res=%+v err=%v", res, err)
		}

		// Explicit false: strict hyperion.ErrMaxStepsReached.
		sessStrict, _, err := Open(ctx,
			WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
			WithInMemory(),
			WithWorkDir(t.TempDir()),
			WithModelClient(loopToolClient()),
			WithSandbox(&recordingSandbox{}),
			WithMaxSteps(1),
			WithSynthesizeOnMaxSteps(false),
		)
		if err != nil {
			t.Fatalf("Open(strict) failed: %v", err)
		}
		defer func() { _ = sessStrict.Close(ctx) }()

		if _, err := sessStrict.Prompt(ctx, "loop once", nil); !errors.Is(err, hyperion.ErrMaxStepsReached) {
			t.Fatalf("expected ErrMaxStepsReached when SynthesizeOnMaxSteps=false, got %v", err)
		}
	})

	t.Run("ReadOnly tools skills prompt sections and multiple WithTools calls", func(t *testing.T) {
		sess, _, err := Open(ctx,
			WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
			WithInMemory(),
			WithWorkDir(t.TempDir()),
			WithModelClient(&scriptedClient{}),
			WithSandbox(&recordingSandbox{}),
			WithReadOnly(true),
			WithWorkspaceCaps(true),
			WithAppendSystemPrompt("EXTRA_SYS_RULE"),
			WithAppendSessionEnv("EXTRA_ENV_FACT"),
			WithSkills(SkillDoc{Name: "audit", Description: "Audit skill", Content: "Inspect carefully."}),
			WithTools(ToolSpec{Name: "tool_one", Description: "First", Execute: func(context.Context, json.RawMessage) (string, error) { return "1", nil }}),
			WithTools(ToolSpec{Name: "tool_two", Description: "Second", Execute: func(context.Context, json.RawMessage) (string, error) { return "2", nil }}),
		)
		if err != nil {
			t.Fatalf("Open(ReadOnly+Tools) failed: %v", err)
		}
		defer func() { _ = sess.Close(ctx) }()

		st := sess.State()
		if !st.ReadOnly || st.Sandbox.Filesystem != hyperion.FilesystemWorkspaceRO || st.HostCapCount != 1 {
			t.Fatalf("unexpected ReadOnly state (expected 1 RO workspace cap): %+v", st)
		}

		snap := sess.PromptSnapshot()
		if !strings.Contains(snap.SystemPrompt, "EXTRA_SYS_RULE") || !strings.Contains(snap.SystemPrompt, "Inspect carefully.") {
			t.Fatalf("missing appended system prompt / skill in SystemPrompt:\n%s", snap.SystemPrompt)
		}
		if !strings.Contains(sess.EffectiveSessionEnv(), "EXTRA_ENV_FACT") {
			t.Fatalf("missing EXTRA_ENV_FACT in EffectiveSessionEnv:\n%s", sess.EffectiveSessionEnv())
		}
		var toolNames []string
		for _, td := range snap.Tools {
			toolNames = append(toolNames, td.Name)
			if td.Name == "edit_file" {
				t.Fatal("edit_file must be omitted in ReadOnly mode")
			}
		}
		joined := strings.Join(toolNames, ",")
		if !strings.Contains(joined, "tool_one") || !strings.Contains(joined, "tool_two") {
			t.Fatalf("expected both WithTools registered without extension name collision, got %v", toolNames)
		}
	})

	t.Run("Resume surfaces ModelFallback when saved model is unavailable", func(t *testing.T) {
		traceRoot := t.TempDir()
		ws := t.TempDir()
		bucket := hyperion.WorkspaceTraceDir(traceRoot, ws)
		seedTracedSession(t, bucket, "sess-old-model", ws, "removed-vendor/ancient-model", false, false, time.Now())

		mr := NewInMemoryModelRuntime(
			ModelSpec{ID: "codex/gpt-6.2-sol", RequestModel: "gpt-6.2-sol", Provider: "codex", API: APIOpenAIResponses, APIKey: "sk-fb"},
		)
		mr.SetClientFactory(APIOpenAIResponses, func(ResolvedModel) (model.Client, error) {
			return &scriptedClient{provider: APIOpenAIResponses}, nil
		})

		res, err := CreateSession(ctx,
			WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
			WithTraceDir(traceRoot),
			WithModelRuntime(mr),
			WithResume("sess-old-model", false),
			WithSandbox(&recordingSandbox{}),
		)
		if err != nil {
			t.Fatalf("CreateSession(resume fallback) failed: %v", err)
		}
		defer func() { _ = res.Session.Close(ctx) }()

		if !strings.Contains(res.ModelFallback, "removed-vendor/ancient-model") || !strings.Contains(res.ModelFallback, "codex/gpt-6.2-sol") {
			t.Fatalf("expected ModelFallback explanation, got %q", res.ModelFallback)
		}
		if len(res.Diagnostics) == 0 || !strings.Contains(res.Diagnostics[len(res.Diagnostics)-1].Message, "removed-vendor/ancient-model") {
			t.Fatalf("expected ModelFallback warning diagnostic, got %+v", res.Diagnostics)
		}
		if !hyperion.SameWorkDir(res.Session.State().WorkDir, ws) {
			t.Fatalf("expected resumed session to inherit saved WorkDir %q, got %q", ws, res.Session.State().WorkDir)
		}
	})
}

func TestCreateSessionAtomicRollbackOnMidwayFailure(t *testing.T) {
	ctx := context.Background()

	t.Run("SandboxFactory error rolls back connected MCP server", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "sb-fail.exited")
		_, err := CreateSession(ctx,
			WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
			WithInMemory(),
			WithWorkDir(t.TempDir()),
			WithModelClient(&scriptedClient{}),
			WithMCPConfigs(helperMCPConfig("demo", "", marker)),
			WithMCPConnectTimeout(5*time.Second),
			WithSandboxFactory(func(bool) (hyperion.Sandbox, error) {
				return nil, errors.New("sandbox init exploded")
			}),
		)
		if err == nil || !strings.Contains(err.Error(), "sandbox init exploded") {
			t.Fatalf("expected sandbox init error, got %v", err)
		}
		waitForFile(t, marker, 3*time.Second)
	})

	t.Run("hyperion.NewSession error rolls back owned Sandbox and MCP server", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "sess-fail.exited")
		var createdSB *recordingSandbox

		// Collide with built-in tool "run_code" so hyperion.NewSession fails AFTER Sandbox + MCP are open.
		_, err := CreateSession(ctx,
			WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
			WithInMemory(),
			WithWorkDir(t.TempDir()),
			WithModelClient(&scriptedClient{}),
			WithMCPConfigs(helperMCPConfig("demo", "", marker)),
			WithMCPConnectTimeout(5*time.Second),
			WithSandboxFactory(func(bool) (hyperion.Sandbox, error) {
				createdSB = &recordingSandbox{}
				return createdSB, nil
			}),
			WithTools(ToolSpec{Name: "run_code", Description: "illegal collision"}),
		)
		if err == nil || !strings.Contains(err.Error(), "collides with built-in tool") {
			t.Fatalf("expected built-in tool collision error, got %v", err)
		}
		if createdSB == nil || !createdSB.closed {
			t.Fatalf("expected owned Sandbox to be closed on NewSession rollback, got %+v", createdSB)
		}
		waitForFile(t, marker, 3*time.Second)
	})
}

func TestCreateSessionPromptPrefixOverrideAndToolGuidelines(t *testing.T) {
	ctx := context.Background()

	t.Run("WithTools PromptGuidelines flow into default SystemPrompt", func(t *testing.T) {
		sess, _, err := Open(ctx,
			WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
			WithInMemory(),
			WithWorkDir(t.TempDir()),
			WithModelClient(&scriptedClient{}),
			WithSandbox(&recordingSandbox{}),
			WithTools(ToolSpec{
				Name:        "query_metrics",
				Description: "Query telemetry metrics",
				PromptGuidelines: []string{
					"  Use `query_metrics` before guessing service latency.  ",
					"",
					"Always pass an explicit time window to `query_metrics`.",
				},
				Execute: func(context.Context, json.RawMessage) (string, error) { return "ok", nil },
			}),
		)
		if err != nil {
			t.Fatalf("Open(WithTools guidelines) failed: %v", err)
		}
		defer func() { _ = sess.Close(ctx) }()

		sys := sess.PromptSnapshot().SystemPrompt
		for _, want := range []string{
			"## 1. Execution Model (Code-First)",
			"- Use `query_metrics` before guessing service latency.",
			"- Always pass an explicit time window to `query_metrics`.",
		} {
			if !strings.Contains(sys, want) {
				t.Fatalf("expected %q in SystemPrompt:\n%s", want, sys)
			}
		}
	})

	t.Run("WithSystemPromptPrefixOverride without HostBridge omits host capability sections", func(t *testing.T) {
		sess, _, err := Open(ctx,
			WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
			WithInMemory(),
			WithWorkDir(t.TempDir()),
			WithModelClient(&scriptedClient{}),
			WithSandbox(&recordingSandbox{}),
			WithSystemPromptPrefixOverride("You are a specialized release reviewer."),
			WithAppendSystemPrompt("TRAILING_REVIEW_RULE"),
		)
		if err != nil {
			t.Fatalf("Open(prefix override no bridge) failed: %v", err)
		}
		defer func() { _ = sess.Close(ctx) }()

		sys := sess.PromptSnapshot().SystemPrompt
		if !strings.HasPrefix(sys, "You are a specialized release reviewer.\n") {
			t.Fatalf("expected custom prefix at start of SystemPrompt:\n%s", sys)
		}
		if strings.Contains(sys, "You are a code-first engineering agent.") {
			t.Fatalf("default persona should be replaced by prefix override:\n%s", sys)
		}
		if strings.Contains(sys, "Host Capabilities & Anti-Hallucination") || strings.Contains(sys, "Safety & Approval Boundary") {
			t.Fatalf("host capability / safety sections must be omitted when no HostBridge is mounted:\n%s", sys)
		}
		if !strings.Contains(sys, "TRAILING_REVIEW_RULE") {
			t.Fatalf("expected trailing appended section to be preserved:\n%s", sys)
		}
	})

	t.Run("WithSystemPromptPrefixOverride with WorkspaceCaps preserves host capabilities and safety boundary", func(t *testing.T) {
		sess, _, err := Open(ctx,
			WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
			WithInMemory(),
			WithWorkDir(t.TempDir()),
			WithModelClient(&scriptedClient{}),
			WithSandbox(&recordingSandbox{}),
			WithWorkspaceCaps(true),
			WithSystemPromptPrefixOverride("Custom prefix with host bridge."),
			WithAppendSystemPrompt("TRAILING_CAP_RULE"),
		)
		if err != nil {
			t.Fatalf("Open(prefix override with bridge) failed: %v", err)
		}
		defer func() { _ = sess.Close(ctx) }()

		sys := sess.PromptSnapshot().SystemPrompt
		if !strings.HasPrefix(sys, "Custom prefix with host bridge.\n") {
			t.Fatalf("expected custom prefix at start of SystemPrompt:\n%s", sys)
		}
		if strings.Contains(sys, "You are a code-first engineering agent.") {
			t.Fatalf("default persona should be replaced by prefix override:\n%s", sys)
		}
		for _, want := range []string{
			"## Host Capabilities & Anti-Hallucination",
			"## Safety & Approval Boundary",
			"TRAILING_CAP_RULE",
		} {
			if !strings.Contains(sys, want) {
				t.Fatalf("expected %q in overridden SystemPrompt with HostBridge:\n%s", want, sys)
			}
		}
	})

	t.Run("CreateSessionFromServices inherits and allows overriding SystemPromptPrefixOverride", func(t *testing.T) {
		svc, err := CreateServices(ctx,
			WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
			WithWorkDir(t.TempDir()),
			WithSystemPromptPrefixOverride("Service-level custom prefix."),
		)
		if err != nil {
			t.Fatalf("CreateServices failed: %v", err)
		}

		resInherited, err := CreateSessionFromServices(ctx, svc,
			WithInMemory(),
			WithModelClient(&scriptedClient{}),
			WithSandbox(&recordingSandbox{}),
		)
		if err != nil {
			t.Fatalf("CreateSessionFromServices(inherited) failed: %v", err)
		}
		defer func() { _ = resInherited.Session.Close(ctx) }()
		if !strings.HasPrefix(resInherited.Session.PromptSnapshot().SystemPrompt, "Service-level custom prefix.\n") {
			t.Fatalf("expected inherited service prefix:\n%s", resInherited.Session.PromptSnapshot().SystemPrompt)
		}

		resOverridden, err := CreateSessionFromServices(ctx, svc,
			WithInMemory(),
			WithModelClient(&scriptedClient{}),
			WithSandbox(&recordingSandbox{}),
			WithSystemPromptPrefixOverride("Session-level custom prefix."),
		)
		if err != nil {
			t.Fatalf("CreateSessionFromServices(overridden) failed: %v", err)
		}
		defer func() { _ = resOverridden.Session.Close(ctx) }()
		if !strings.HasPrefix(resOverridden.Session.PromptSnapshot().SystemPrompt, "Session-level custom prefix.\n") {
			t.Fatalf("expected session-level prefix override:\n%s", resOverridden.Session.PromptSnapshot().SystemPrompt)
		}
	})
}
