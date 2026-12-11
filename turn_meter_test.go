package hyperion

import (
	"context"
	"encoding/json"
	"testing"

	"hyperion/model"
)

// TestTurnEndMeterReportsContextCacheAndCallCounts pins the per-turn dashboard
// emitted with EventTurnEnd: context size, cache hit ratio, step and model-call
// counts, and elapsed time must describe this turn rather than the session.
func TestTurnEndMeterReportsContextCacheAndCallCounts(t *testing.T) {
	workDir := t.TempDir()
	traceDir := t.TempDir()

	client := &scriptedThinkingClient{
		provider: "anthropic",
		turns: []scriptedThinkingTurn{
			{
				resp: model.Response{
					StopReason: "tool_use",
					Usage:      model.Usage{InputTokens: 100, OutputTokens: 40, CacheReadTokens: 300},
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{Kind: model.BlockToolCall, ID: "call_1", Name: "run_code", Input: json.RawMessage(`{"intent":"probe workspace","code":"console.log(1)"}`)},
						},
					},
				},
			},
			{
				resp: model.Response{
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 100, OutputTokens: 20, CacheReadTokens: 300},
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "done"}},
					},
				},
			},
		},
	}

	sess, err := NewSession(client, noopExecSandbox{}, Config{
		Model:    "claude-sonnet-4-5",
		WorkDir:  workDir,
		TraceDir: traceDir,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	var meter *TurnMeter
	if _, err := sess.RunTurn(context.Background(), "probe", func(ev Event) {
		if ev.Kind == EventTurnEnd {
			meter = ev.Meter
		}
	}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	if meter == nil {
		t.Fatal("expected EventTurnEnd to carry a meter")
	}
	if meter.Steps != 1 {
		t.Fatalf("expected 1 step, got %d", meter.Steps)
	}
	if meter.LLMCalls != 2 {
		t.Fatalf("expected 2 llm calls, got %d", meter.LLMCalls)
	}
	// ContextTokens is the prompt size of the most recent call, not the turn sum.
	if meter.ContextTokens != 400 {
		t.Fatalf("expected context tokens 400, got %d", meter.ContextTokens)
	}
	if meter.TurnUsage.PromptTokens() != 800 {
		t.Fatalf("expected turn prompt tokens 800, got %d", meter.TurnUsage.PromptTokens())
	}
	if ratio := meter.CacheHitRatio; ratio < 0.749 || ratio > 0.751 {
		t.Fatalf("expected cache hit ratio 0.75, got %f", ratio)
	}
	if meter.ElapsedMS < 0 {
		t.Fatalf("elapsed must not be negative: %d", meter.ElapsedMS)
	}
}
