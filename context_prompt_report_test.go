package hyperion

import (
	"context"
	"testing"

	"hyperion/model"
)

// TestPromptReportBoundedBySentRequest reproduces the minimax-m4 overflow: after a
// ~120k-token request the gateway reported a 599,668-token prompt. The report cannot
// describe the request we composed, so occupancy must stay near what we sent instead
// of being adopted verbatim (which folded a healthy context and showed 610.9K/116K).
func TestPromptReportBoundedBySentRequest(t *testing.T) {
	ctx := context.Background()
	cm := NewContextManager(ContextPolicy{ContextWindowTokens: 1_000_000}, nil, nil, nil)

	turn := func(seq int, text string, reported int64) int64 {
		t.Helper()
		call := &OutboundCall{
			Turn:   seq,
			Model:  "trae-cn/minimax-m4",
			System: "system",
			Messages: []SequencedMessage{{
				Seq: seq,
				Msg: model.Message{Role: model.RoleUser, Blocks: []model.Block{{Kind: model.BlockText, Text: text}}},
			}},
		}
		if err := cm.BeforeModelCall(ctx, call); err != nil {
			t.Fatalf("BeforeModelCall: %v", err)
		}
		if err := cm.AfterModelCall(ctx, model.Response{Usage: model.Usage{CacheReadTokens: reported}}, cm.lastObservedAt); err != nil {
			t.Fatalf("AfterModelCall: %v", err)
		}
		return cm.LastPromptTokens()
	}

	// First call: nothing to compare against, so the report calibrates the estimate.
	first := turn(1, padCompactionTokens("turn-1", 30_000), 30_000)
	if first != 30_000 {
		t.Fatalf("first accepted report = %d, want 30000", first)
	}

	// Second call adds a few hundred tokens but the provider claims 600k.
	second := turn(2, padCompactionTokens("turn-2", 30_400), 599_668)
	if second >= 100_000 {
		t.Fatalf("impossible report was adopted: occupancy = %d", second)
	}
	if second < 30_000 {
		t.Fatalf("occupancy regressed below the last good observation: got %d", second)
	}

	// A report consistent with the request is still trusted.
	third := turn(3, padCompactionTokens("turn-3", 30_800), 30_900)
	if third != 30_900 {
		t.Fatalf("plausible report = %d, want 30900", third)
	}
}
