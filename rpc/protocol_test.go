package rpc

import (
	"encoding/json"
	"testing"
	"time"

	"hyperion"
	"hyperion/model"
)

func TestEncodeHyperionEventAllKinds(t *testing.T) {
	ts := time.Date(2026, 11, 29, 13, 15, 0, 123000000, time.UTC)

	cases := []struct {
		name      string
		ev        hyperion.Event
		wantType  string
		checkJSON func(t *testing.T, m map[string]any)
	}{
		{
			name: "turn_start",
			ev: hyperion.Event{
				Kind:   hyperion.EventTurnStart,
				Turn:   1,
				TurnID: "t1",
				Prompt: "hello world",
			},
			wantType: EventTypeTurnStart,
			checkJSON: func(t *testing.T, m map[string]any) {
				assertField(t, m, "turn_id", "t1")
				assertField(t, m, "prompt", "hello world")
			},
		},
		{
			name: "text_delta",
			ev: hyperion.Event{
				Kind: hyperion.EventTextDelta,
				Turn: 1,
				Text: "chunk",
			},
			wantType: EventTypeTextDelta,
			checkJSON: func(t *testing.T, m map[string]any) {
				assertField(t, m, "turn_id", "t1")
				assertField(t, m, "delta", "chunk")
			},
		},
		{
			name: "thinking_delta",
			ev: hyperion.Event{
				Kind:   hyperion.EventThinkingDelta,
				Turn:   1,
				TurnID: "t1",
				Text:   "hmm",
			},
			wantType: EventTypeThinkingDelta,
			checkJSON: func(t *testing.T, m map[string]any) {
				assertField(t, m, "delta", "hmm")
			},
		},
		{
			name: "tool_start",
			ev: hyperion.Event{
				Kind:       hyperion.EventToolStart,
				Turn:       1,
				TurnID:     "t1",
				Step:       2,
				ToolCallID: "call_1",
				ToolName:   "edit_file",
				Intent:     "更新配置",
				ToolInput:  json.RawMessage(`{"path":"a.go"}`),
			},
			wantType: EventTypeToolStart,
			checkJSON: func(t *testing.T, m map[string]any) {
				assertField(t, m, "call_id", "call_1")
				assertField(t, m, "tool_name", "edit_file")
				assertField(t, m, "intent", "更新配置")
				in, ok := m["input"].(map[string]any)
				if !ok || in["path"] != "a.go" {
					t.Fatalf("unexpected input: %#v", m["input"])
				}
			},
		},
		{
			name: "tool_end",
			ev: hyperion.Event{
				Kind:       hyperion.EventToolEnd,
				Turn:       1,
				TurnID:     "t1",
				Step:       2,
				ToolCallID: "call_1",
				ToolName:   "edit_file",
				ToolOutput: "ok",
				ToolError:  true,
				DurationMS: 42,
			},
			wantType: EventTypeToolEnd,
			checkJSON: func(t *testing.T, m map[string]any) {
				assertField(t, m, "call_id", "call_1")
				assertField(t, m, "tool_name", "edit_file")
				assertField(t, m, "output_preview", "ok")
				assertField(t, m, "is_error", true)
				assertField(t, m, "duration_ms", float64(42))
			},
		},
		{
			name: "step_start",
			ev: hyperion.Event{
				Kind:       hyperion.EventStepStart,
				Turn:       1,
				TurnID:     "t1",
				Step:       1,
				ToolCallID: "call_rc",
				Intent:     "list files",
				Code:       "console.log(1)",
				ScriptPath: "steps/001.ts",
			},
			wantType: EventTypeStepStart,
			checkJSON: func(t *testing.T, m map[string]any) {
				assertField(t, m, "call_id", "call_rc")
				assertField(t, m, "intent", "list files")
				assertField(t, m, "code", "console.log(1)")
				assertField(t, m, "script_path", "steps/001.ts")
			},
		},
		{
			name: "step_chunk",
			ev: hyperion.Event{
				Kind:       hyperion.EventStepChunk,
				Turn:       1,
				TurnID:     "t1",
				Step:       1,
				ToolCallID: "call_rc",
				Stream:     "stdout",
				Text:       "out\n",
			},
			wantType: EventTypeStepChunk,
			checkJSON: func(t *testing.T, m map[string]any) {
				assertField(t, m, "stream", "stdout")
				assertField(t, m, "delta", "out\n")
			},
		},
		{
			name: "step_end",
			ev: hyperion.Event{
				Kind:       hyperion.EventStepEnd,
				Turn:       1,
				TurnID:     "t1",
				Step:       1,
				ToolCallID: "call_rc",
				Result:     &hyperion.ExecResult{Stdout: "done", ExitCode: 0},
			},
			wantType: EventTypeStepEnd,
			checkJSON: func(t *testing.T, m map[string]any) {
				res, ok := m["result"].(map[string]any)
				if !ok || res["stdout"] != "done" {
					t.Fatalf("unexpected step result: %#v", m["result"])
				}
			},
		},
		{
			name: "host_call",
			ev: hyperion.Event{
				Kind:       hyperion.EventHostCall,
				Turn:       1,
				TurnID:     "t1",
				Step:       1,
				ToolCallID: "call_rc",
				HostCall: &hyperion.HostCallRecord{
					Capability: "mcp.github.create_issue",
					Approval:   "approved",
					OK:         true,
				},
			},
			wantType: EventTypeHostCall,
			checkJSON: func(t *testing.T, m map[string]any) {
				hc, ok := m["host_call"].(map[string]any)
				if !ok || hc["capability"] != "mcp.github.create_issue" {
					t.Fatalf("unexpected host_call: %#v", m["host_call"])
				}
			},
		},
		{
			name: "steering",
			ev: hyperion.Event{
				Kind:   hyperion.EventSteering,
				Turn:   1,
				TurnID: "t1",
				Text:   "change direction",
			},
			wantType: EventTypeSteering,
			checkJSON: func(t *testing.T, m map[string]any) {
				assertField(t, m, "text", "change direction")
			},
		},
		{
			name: "follow_up",
			ev: hyperion.Event{
				Kind:   hyperion.EventFollowUp,
				Turn:   1,
				TurnID: "t1",
				Text:   "and run tests",
			},
			wantType: EventTypeFollowUp,
			checkJSON: func(t *testing.T, m map[string]any) {
				assertField(t, m, "text", "and run tests")
			},
		},
		{
			name: "compaction",
			ev: hyperion.Event{
				Kind:   hyperion.EventCompaction,
				Turn:   1,
				TurnID: "t1",
				Compaction: &hyperion.CompactionResult{
					Performed:     true,
					Kind:          hyperion.PassHardFold,
					FirstKeptSeq:  5,
					CompartmentID: 2,
					Summary:       "compacted",
				},
			},
			wantType: EventTypeCompaction,
			checkJSON: func(t *testing.T, m map[string]any) {
				c, ok := m["compaction"].(map[string]any)
				if !ok || c["summary"] != "compacted" || c["first_kept_seq"] != float64(5) {
					t.Fatalf("unexpected compaction: %#v", m["compaction"])
				}
			},
		},
		{
			name: "usage",
			ev: hyperion.Event{
				Kind:       hyperion.EventUsage,
				Turn:       1,
				TurnID:     "t1",
				CallUsage:  model.Usage{InputTokens: 40, OutputTokens: 15, CacheReadTokens: 10},
				TurnUsage:  model.Usage{InputTokens: 100, OutputTokens: 50},
				TotalUsage: model.Usage{InputTokens: 200, OutputTokens: 90},
			},
			wantType: EventTypeUsage,
			checkJSON: func(t *testing.T, m map[string]any) {
				cu := m["call_usage"].(map[string]any)
				tu := m["turn_usage"].(map[string]any)
				tot := m["total_usage"].(map[string]any)
				if cu["input_tokens"] != float64(40) || cu["output_tokens"] != float64(15) || cu["cache_read_tokens"] != float64(10) {
					t.Fatalf("unexpected call_usage: %#v", cu)
				}
				if tu["input_tokens"] != float64(100) || tot["output_tokens"] != float64(90) {
					t.Fatalf("unexpected usage: %#v / %#v", tu, tot)
				}
			},
		},
		{
			name: "turn_end",
			ev: hyperion.Event{
				Kind:       hyperion.EventTurnEnd,
				Turn:       1,
				TurnID:     "t1",
				Step:       3,
				Outcome:    hyperion.TurnFailed,
				StopReason: "max_steps",
				Reply:      "partial",
				Error:      "hit step budget",
				TurnUsage:  model.Usage{InputTokens: 1200, OutputTokens: 340, CacheReadTokens: 800},
			},
			wantType: EventTypeTurnEnd,
			checkJSON: func(t *testing.T, m map[string]any) {
				assertField(t, m, "turn_id", "t1")
				assertField(t, m, "outcome", "failed")
				assertField(t, m, "stop_reason", "max_steps")
				assertField(t, m, "steps", float64(3))
				assertField(t, m, "reply", "partial")
				assertField(t, m, "error", "hit step budget")
				u := m["usage"].(map[string]any)
				if u["cache_read_tokens"] != float64(800) {
					t.Fatalf("unexpected turn_end usage: %#v", u)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wire, ok := EncodeHyperionEvent(tc.ev, ts)
			if !ok {
				t.Fatalf("EncodeHyperionEvent returned ok=false for %q", tc.ev.Kind)
			}
			raw, err := json.Marshal(wire)
			if err != nil {
				t.Fatalf("marshal wire event: %v", err)
			}
			var decoded map[string]any
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("unmarshal wire event: %v", err)
			}
			assertField(t, decoded, "type", tc.wantType)
			assertField(t, decoded, "ts", ts.Format(time.RFC3339Nano))
			tc.checkJSON(t, decoded)

			env, err := ParseEventEnvelope(raw)
			if err != nil {
				t.Fatalf("ParseEventEnvelope: %v", err)
			}
			if env.Type != tc.wantType {
				t.Fatalf("envelope type = %q, want %q", env.Type, tc.wantType)
			}
		})
	}

	if _, ok := EncodeHyperionEvent(hyperion.Event{Kind: "unknown_kind"}, ts); ok {
		t.Fatal("expected unknown event kind to return ok=false")
	}
}

func TestEncodeHyperionEventMalformedToolInput(t *testing.T) {
	wire, ok := EncodeHyperionEvent(hyperion.Event{
		Kind:       hyperion.EventToolStart,
		Turn:       1,
		TurnID:     "t1",
		Step:       1,
		ToolCallID: "c1",
		ToolName:   "run_code",
		ToolInput:  json.RawMessage(`{invalid json`),
	}, time.Now())
	if !ok {
		t.Fatal("expected ok=true")
	}
	if _, err := json.Marshal(wire); err != nil {
		t.Fatalf("malformed ToolInput must still serialize cleanly: %v", err)
	}
}

func TestUsageEventContextWindowRoundTrip(t *testing.T) {
	raw, err := json.Marshal(UsageEvent{
		Type:          EventTypeUsage,
		TS:            "2026-12-02T12:00:00Z",
		TurnID:        "t2",
		Turn:          2,
		CallUsage:     model.Usage{InputTokens: 11, OutputTokens: 7},
		TurnUsage:     model.Usage{InputTokens: 22, OutputTokens: 14},
		TotalUsage:    model.Usage{InputTokens: 55, OutputTokens: 30},
		ContextWindow: 200000,
	})
	if err != nil {
		t.Fatalf("marshal UsageEvent: %v", err)
	}
	env, err := ParseEventEnvelope(raw)
	if err != nil {
		t.Fatalf("ParseEventEnvelope: %v", err)
	}
	ev, ok := env.AsUsage()
	if !ok {
		t.Fatal("AsUsage returned false")
	}
	if ev.ContextWindow != 200000 || ev.CallUsage.InputTokens != 11 || ev.CallUsage.OutputTokens != 7 {
		t.Fatalf("unexpected decoded UsageEvent: %+v", ev)
	}
}

func assertField(t *testing.T, m map[string]any, key string, want any) {
	t.Helper()
	got, exists := m[key]
	if !exists {
		t.Fatalf("missing key %q in %v", key, m)
	}
	if got != want {
		t.Fatalf("field %q = %#v (%T), want %#v (%T)", key, got, got, want, want)
	}
}
