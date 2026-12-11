package rpc

import (
	"encoding/json"
	"testing"
	"time"

	"hyperion"
	"hyperion/model"
)

func TestModelRetryEventRoundTrip(t *testing.T) {
	ts := time.Date(2026, 12, 5, 1, 2, 3, 4000000, time.UTC)
	wire, ok := EncodeHyperionEvent(hyperion.Event{
		Kind:   hyperion.EventModelRetry,
		Turn:   3,
		TurnID: "t3",
		ModelRetry: &model.StreamRetryInfo{
			Attempt:     2,
			MaxAttempts: 4,
			DelayMS:     750,
			Reason:      "upstream returned 503",
		},
	}, ts)
	if !ok {
		t.Fatal("EncodeHyperionEvent returned ok=false")
	}
	raw, err := json.Marshal(wire)
	if err != nil {
		t.Fatalf("marshal retry event: %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("unmarshal retry event: %v", err)
	}
	if got := fields["type"]; got != EventTypeModelRetry {
		t.Fatalf("type = %#v, want %q", got, EventTypeModelRetry)
	}
	if got := fields["max_attempts"]; got != float64(4) {
		t.Fatalf("max_attempts = %#v, want 4", got)
	}
	if got := fields["delay_ms"]; got != float64(750) {
		t.Fatalf("delay_ms = %#v, want 750", got)
	}

	env, err := ParseEventEnvelope(raw)
	if err != nil {
		t.Fatalf("ParseEventEnvelope: %v", err)
	}
	got, ok := env.AsModelRetry()
	if !ok {
		t.Fatal("AsModelRetry returned false")
	}
	if got.TS != "2026-12-05T01:02:03.004Z" || got.TurnID != "t3" || got.Attempt != 2 || got.Reason != "upstream returned 503" {
		t.Fatalf("unexpected ModelRetryEvent: %+v", got)
	}
}

func TestAsModelRetryRejectsOtherEventType(t *testing.T) {
	env, err := ParseEventEnvelope([]byte(`{"type":"text_delta","ts":"2026-12-05T01:02:03Z"}`))
	if err != nil {
		t.Fatalf("ParseEventEnvelope: %v", err)
	}
	if _, ok := env.AsModelRetry(); ok {
		t.Fatal("AsModelRetry returned true for text_delta")
	}
}
