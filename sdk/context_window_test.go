package sdk

import (
	"context"
	"strings"
	"testing"

	"hyperion"
	"hyperion/model"
)

// newContextWindowRuntime registers model specs that differ only in their catalog
// context window, mirroring gateways that expose several routes per model name.
func newContextWindowRuntime(t *testing.T) *ModelRuntime {
	t.Helper()
	mr := NewInMemoryModelRuntime(
		ModelSpec{ID: "trae-cn/minimax-m4", RequestModel: "trae-cn/minimax-m4", Provider: "magpie", API: APIOpenAI, APIKey: "sk", ContextWindow: 116_000},
		ModelSpec{ID: "workbuddy-ai/minimax-m4", RequestModel: "workbuddy-ai/minimax-m4", Provider: "magpie", API: APIOpenAI, APIKey: "sk", ContextWindow: 1_000_000},
		ModelSpec{ID: "magpie/no-window-model", RequestModel: "no-window-model", Provider: "magpie", API: APIOpenAI, APIKey: "sk"},
		ModelSpec{ID: "big/one-mebibyte", RequestModel: "big/one-mebibyte", Provider: "magpie", API: APIOpenAI, APIKey: "sk", ContextWindow: 1_048_576},
	)
	mr.SetClientFactory(APIOpenAI, func(ResolvedModel) (model.Client, error) {
		return &scriptedClient{
			provider: APIOpenAI,
			handler: func(_ context.Context, _ int, _ model.Request, _ func(model.StreamEvent)) (model.Response, error) {
				return model.Response{
					Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "ok"}}},
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 1200, OutputTokens: 30, CacheReadTokens: 100},
				}, nil
			},
		}, nil
	})
	return mr
}

func TestContextWindowSeededFromModelSpec(t *testing.T) {
	ctx := context.Background()

	sess, _, err := Open(ctx,
		WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
		WithWorkDir(t.TempDir()),
		WithTraceDir(t.TempDir()),
		WithModelRuntime(newContextWindowRuntime(t)),
		WithModel("trae-cn/minimax-m4"),
		WithSandbox(&recordingSandbox{}),
	)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	if got := sess.State().ContextWindow; got != 116_000 {
		t.Fatalf("State().ContextWindow = %d, want catalog window 116000", got)
	}
	if got := sess.Core().ContextWindowTokens(); got != 116_000 {
		t.Fatalf("core context window = %d, want 116000 (compaction must use the catalog value, not a name guess)", got)
	}
}

func TestContextWindowCatalogValueBeatsNameGuess(t *testing.T) {
	ctx := context.Background()

	// A 1M-window model whose name contains no "1m" hint must still use 1M,
	// and a 116k model must not inherit the 200k default.
	sess, _, err := Open(ctx,
		WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
		WithWorkDir(t.TempDir()),
		WithTraceDir(t.TempDir()),
		WithModelRuntime(newContextWindowRuntime(t)),
		WithModel("workbuddy-ai/minimax-m4"),
		WithSandbox(&recordingSandbox{}),
	)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	if got := sess.Core().ContextWindowTokens(); got != 1_000_000 {
		t.Fatalf("core context window = %d, want catalog window 1000000", got)
	}
}

func TestContextWindowExplicitPolicyWins(t *testing.T) {
	ctx := context.Background()

	sess, _, err := Open(ctx,
		WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
		WithWorkDir(t.TempDir()),
		WithTraceDir(t.TempDir()),
		WithModelRuntime(newContextWindowRuntime(t)),
		WithModel("trae-cn/minimax-m4"),
		WithContextPolicy(hyperion.ContextPolicy{ContextWindowTokens: 32_000}),
		WithSandbox(&recordingSandbox{}),
	)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	if got := sess.Core().ContextWindowTokens(); got != 32_000 {
		t.Fatalf("core context window = %d, want explicit 32000", got)
	}
}

func TestContextWindowUpdatesOnModelSwitch(t *testing.T) {
	ctx := context.Background()

	sess, _, err := Open(ctx,
		WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
		WithWorkDir(t.TempDir()),
		WithTraceDir(t.TempDir()),
		WithModelRuntime(newContextWindowRuntime(t)),
		WithModel("trae-cn/minimax-m4"),
		WithSandbox(&recordingSandbox{}),
	)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	if _, err := sess.SetModel("workbuddy-ai/minimax-m4"); err != nil {
		t.Fatalf("SetModel failed: %v", err)
	}
	if got := sess.State().ContextWindow; got != 1_000_000 {
		t.Fatalf("State().ContextWindow after switch = %d, want 1000000", got)
	}
	if got := sess.Core().ContextWindowTokens(); got != 1_000_000 {
		t.Fatalf("core context window after switch = %d, want 1000000", got)
	}
}

func TestContextPromptTokensReportedInState(t *testing.T) {
	ctx := context.Background()

	mr := newContextWindowRuntime(t)
	sess, _, err := Open(ctx,
		WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
		WithWorkDir(t.TempDir()),
		WithTraceDir(t.TempDir()),
		WithModelRuntime(mr),
		WithModel("trae-cn/minimax-m4"),
		WithSandbox(&recordingSandbox{}),
	)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	if _, err := sess.Prompt(ctx, "hello", nil); err != nil {
		t.Fatalf("Prompt failed: %v", err)
	}

	// The last call reported input=1200 + cacheRead=100, so current occupancy is 1300.
	if got := sess.State().PromptTokens; got != 1300 {
		t.Fatalf("State().PromptTokens = %d, want 1300 (last call prompt size)", got)
	}
	if got := sess.Core().LastPromptTokens(); got != 1300 {
		t.Fatalf("core LastPromptTokens = %d, want 1300", got)
	}
}

// TestContextPromptTokensIgnoresImpossibleReport mirrors the minimax-m4 incident: a
// gateway reported a ~5x prompt size that no request could have contained. The session
// must keep showing the calibrated occupancy instead of the bogus figure.
func TestContextPromptTokensIgnoresImpossibleReport(t *testing.T) {
	ctx := context.Background()

	mr := newContextWindowRuntime(t)
	client := &scriptedClient{
		provider: APIOpenAI,
		handler: func(_ context.Context, callIdx int, _ model.Request, _ func(model.StreamEvent)) (model.Response, error) {
			usage := model.Usage{InputTokens: 0, OutputTokens: 40, CacheReadTokens: 1000}
			if callIdx == 1 {
				usage = model.Usage{InputTokens: 0, OutputTokens: 11278, CacheReadTokens: 599668}
			}
			return model.Response{
				Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "ok"}}},
				StopReason: "end_turn",
				Usage:      usage,
			}, nil
		},
	}
	mr.SetClientFactory(APIOpenAI, func(ResolvedModel) (model.Client, error) { return client, nil })

	sess, _, err := Open(ctx,
		WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
		WithWorkDir(t.TempDir()),
		WithTraceDir(t.TempDir()),
		WithModelRuntime(mr),
		WithModel("workbuddy-ai/minimax-m4"), // 1M window: no fold should interfere
		WithSandbox(&recordingSandbox{}),
	)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	if _, err := sess.Prompt(ctx, "first", nil); err != nil {
		t.Fatalf("Prompt 1 failed: %v", err)
	}
	if got := sess.State().PromptTokens; got != 1000 {
		t.Fatalf("after first prompt PromptTokens = %d, want 1000", got)
	}

	if _, err := sess.Prompt(ctx, "second", nil); err != nil {
		t.Fatalf("Prompt 2 failed: %v", err)
	}
	if got := sess.State().PromptTokens; got >= 10_000 {
		t.Fatalf("impossible provider report leaked into state: PromptTokens = %d", got)
	}
}
func TestContextWindowOneMebibyteSpecSeeded(t *testing.T) {
	ctx := context.Background()

	sess, diags, err := Open(ctx,
		WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
		WithWorkDir(t.TempDir()),
		WithTraceDir(t.TempDir()),
		WithModelRuntime(newContextWindowRuntime(t)),
		WithModel("big/one-mebibyte"),
		WithSandbox(&recordingSandbox{}),
	)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	// A 1,048,576 catalog window puts the soft watermark at 786,432 tokens, so a
	// 161,804-token prompt must never trigger compaction for this model.
	if got := sess.Core().ContextWindowTokens(); got != 1_048_576 {
		t.Fatalf("core context window = %d, want 1048576", got)
	}
	if got := sess.State().ContextWindow; got != 1_048_576 {
		t.Fatalf("State().ContextWindow = %d, want 1048576", got)
	}
	for _, d := range diags {
		if strings.Contains(d.Message, "no catalog context window") {
			t.Fatalf("unexpected fallback warning for a model with a catalog window: %+v", d)
		}
	}
}

func TestContextWindowNoCatalogWindowFallsBackWithWarning(t *testing.T) {
	ctx := context.Background()

	sess, diags, err := Open(ctx,
		WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
		WithWorkDir(t.TempDir()),
		WithTraceDir(t.TempDir()),
		WithModelRuntime(newContextWindowRuntime(t)),
		WithModel("magpie/no-window-model"),
		WithSandbox(&recordingSandbox{}),
	)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	// No catalog window and no explicit policy: the 200K name heuristic applies
	// (soft watermark 150,000, so 161,804 prompt tokens do compact), and opening
	// the session must say so via a warning diagnostic instead of keeping silent.
	if got := sess.Core().ContextWindowTokens(); got != 200_000 {
		t.Fatalf("core context window = %d, want 200000 name-heuristic fallback", got)
	}
	found := false
	for _, d := range diags {
		if d.Severity == SeverityWarning && strings.Contains(d.Message, "no catalog context window") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected warning diagnostic about missing catalog context window, got %+v", diags)
	}
}
