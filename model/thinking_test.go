package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBlockThinkingContractAndJSONRoundTrip(t *testing.T) {
	if BlockThinking != "thinking" {
		t.Fatalf("BlockThinking = %q, want %q", BlockThinking, "thinking")
	}
	if StreamThinkingDelta != "thinking_delta" {
		t.Fatalf("StreamThinkingDelta = %q, want %q", StreamThinkingDelta, "thinking_delta")
	}

	cases := []struct {
		name        string
		block       Block
		wantContain []string
		wantOmit    []string
	}{
		{
			name:        "signed_thinking",
			block:       Block{Kind: BlockThinking, Text: "step 1", Signature: "sig_abc"},
			wantContain: []string{`"kind":"thinking"`, `"text":"step 1"`, `"signature":"sig_abc"`},
			wantOmit:    []string{`"redacted"`},
		},
		{
			name:        "redacted_thinking",
			block:       Block{Kind: BlockThinking, Text: "opaque_payload", Redacted: true},
			wantContain: []string{`"kind":"thinking"`, `"text":"opaque_payload"`, `"redacted":true`},
			wantOmit:    []string{`"signature"`},
		},
		{
			name:        "plain_text_omits_thinking_fields",
			block:       Block{Kind: BlockText, Text: "hello"},
			wantContain: []string{`"kind":"text"`, `"text":"hello"`},
			wantOmit:    []string{`"signature"`, `"redacted"`},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.block)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			s := string(raw)
			for _, sub := range tc.wantContain {
				if !strings.Contains(s, sub) {
					t.Fatalf("json %s missing %s", s, sub)
				}
			}
			for _, sub := range tc.wantOmit {
				if strings.Contains(s, sub) {
					t.Fatalf("json %s should omit %s", s, sub)
				}
			}

			var decoded Block
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if decoded.Kind != tc.block.Kind ||
				decoded.Text != tc.block.Text ||
				decoded.Signature != tc.block.Signature ||
				decoded.Redacted != tc.block.Redacted {
				t.Fatalf("round-trip mismatch: got %+v, want %+v", decoded, tc.block)
			}
		})
	}
}

func TestOpenAIThinkingStreamingAndMultiTurnRoundTrip(t *testing.T) {
	t.Run("reasoning_content_streaming_order_and_round_trip", func(t *testing.T) {
		var turn int
		var capturedBodies []map[string]any

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			turn++
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatalf("unmarshal request: %v", err)
			}
			capturedBodies = append(capturedBodies, body)

			w.Header().Set("Content-Type", "text/event-stream")
			if turn == 1 {
				_, _ = io.WriteString(w, ""+
					`data: {"choices":[{"delta":{"reasoning_content":"Let me inspect "}}]}`+"\n\n"+
					`data: {"choices":[{"delta":{"reasoning_content":"go.mod first."}}]}`+"\n\n"+
					`data: {"choices":[{"delta":{"content":"Checking file."}}]}`+"\n\n"+
					`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"read_file","arguments":"{\"path\":\"go.mod\"}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n"+
					"data: [DONE]\n\n")
				return
			}
			_, _ = io.WriteString(w, ""+
				`data: {"choices":[{"delta":{"reasoning_content":"Got module name."}}]}`+"\n\n"+
				`data: {"choices":[{"delta":{"content":"Done."},"finish_reason":"stop"}]}`+"\n\n"+
				"data: [DONE]\n\n")
		}))
		defer srv.Close()

		client := &OpenAIClient{APIKey: "sk-test-123456", BaseURL: srv.URL}

		var events []StreamEvent
		resp1, err := client.Stream(context.Background(), Request{
			Model:    "deepseek-reasoner",
			Messages: []Message{{Role: RoleUser, Blocks: []Block{{Kind: BlockText, Text: "check go.mod"}}}},
		}, func(ev StreamEvent) {
			events = append(events, ev)
		})
		if err != nil {
			t.Fatalf("turn 1 Stream failed: %v", err)
		}

		// Verify stream events preserve thinking deltas before text deltas.
		if len(events) != 3 {
			t.Fatalf("expected 3 stream events, got %+v", events)
		}
		if events[0] != (StreamEvent{Kind: StreamThinkingDelta, Text: "Let me inspect "}) ||
			events[1] != (StreamEvent{Kind: StreamThinkingDelta, Text: "go.mod first."}) ||
			events[2] != (StreamEvent{Kind: StreamTextDelta, Text: "Checking file."}) {
			t.Fatalf("unexpected stream events: %+v", events)
		}

		// Verify finalized block ordering: BlockThinking -> BlockText -> BlockToolCall.
		if len(resp1.Message.Blocks) != 3 {
			t.Fatalf("expected 3 blocks, got %+v", resp1.Message.Blocks)
		}
		if resp1.Message.Blocks[0].Kind != BlockThinking || resp1.Message.Blocks[0].Text != "Let me inspect go.mod first." {
			t.Fatalf("unexpected block[0]: %+v", resp1.Message.Blocks[0])
		}
		if resp1.Message.Blocks[1].Kind != BlockText || resp1.Message.Blocks[1].Text != "Checking file." {
			t.Fatalf("unexpected block[1]: %+v", resp1.Message.Blocks[1])
		}
		if resp1.Message.Blocks[2].Kind != BlockToolCall || resp1.Message.Blocks[2].ID != "call_1" {
			t.Fatalf("unexpected block[2]: %+v", resp1.Message.Blocks[2])
		}

		// Turn 2: feed Turn 1 assistant message back + tool result + extra user thinking (must be ignored)
		// + another assistant turn containing multiple thinking blocks and a redacted block.
		_, err = client.Stream(context.Background(), Request{
			Model: "deepseek-reasoner",
			Messages: []Message{
				{Role: RoleUser, Blocks: []Block{{Kind: BlockText, Text: "check go.mod"}}},
				resp1.Message,
				{Role: RoleUser, Blocks: []Block{
					{Kind: BlockToolResult, ToolUseID: "call_1", Text: "module hyperion"},
					{Kind: BlockThinking, Text: "stray user thinking must be ignored"},
					{Kind: BlockText, Text: "continue"},
				}},
				{Role: RoleAssistant, Blocks: []Block{
					{Kind: BlockThinking, Text: "part one"},
					{Kind: BlockThinking, Text: "opaque-anthropic-redacted", Redacted: true},
					{Kind: BlockThinking, Text: "part two"},
					{Kind: BlockToolCall, ID: "call_2", Name: "pwd"},
				}},
				{Role: RoleUser, Blocks: []Block{
					{Kind: BlockToolResult, ToolUseID: "call_2", Text: "/repo"},
				}},
			},
		}, nil)
		if err != nil {
			t.Fatalf("turn 2 Stream failed: %v", err)
		}

		msgs := capturedBodies[1]["messages"].([]any)
		// Expected: user, assistant(turn1), tool(call_1), user("continue"), assistant(multi-thinking), tool(call_2)
		if len(msgs) != 6 {
			t.Fatalf("expected 6 outbound OpenAI messages, got %d: %#v", len(msgs), msgs)
		}

		asst1 := msgs[1].(map[string]any)
		if asst1["reasoning_content"] != "Let me inspect go.mod first." {
			t.Fatalf("asst1 reasoning_content = %#v, want full turn-1 thinking", asst1["reasoning_content"])
		}
		if asst1["content"] != "Checking file." {
			t.Fatalf("asst1 content = %#v, want only BlockText (no thinking mixed in)", asst1["content"])
		}

		userContinue := msgs[3].(map[string]any)
		if userContinue["role"] != "user" || userContinue["content"] != "continue" {
			t.Fatalf("stray user thinking leaked or corrupted user message: %#v", userContinue)
		}

		asst2 := msgs[4].(map[string]any)
		if asst2["reasoning_content"] != "part one\npart two" {
			t.Fatalf("asst2 reasoning_content = %#v, want joined non-redacted thinking", asst2["reasoning_content"])
		}
		if _, hasContent := asst2["content"]; hasContent {
			t.Fatalf("asst2 should omit content when no BlockText exists, got %#v", asst2["content"])
		}
	})

	t.Run("reasoning_fallback_and_duplicate_field_precedence", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, ""+
				`data: {"choices":[{"delta":{"reasoning":"fallback-1 "}}]}`+"\n\n"+
				`data: {"choices":[{"delta":{"reasoning_content":"primary-2 ","reasoning":"duplicate-ignored"}}]}`+"\n\n"+
				`data: {"choices":[{"delta":{"reasoning":"fallback-3","content":"answer"},"finish_reason":"stop"}]}`+"\n\n"+
				"data: [DONE]\n\n")
		}))
		defer srv.Close()

		client := &OpenAIClient{APIKey: "sk-test-123456", BaseURL: srv.URL}
		var thinkingDeltas []string
		var textDeltas []string
		resp, err := client.Stream(context.Background(), Request{Model: "o3-mini"}, func(ev StreamEvent) {
			switch ev.Kind {
			case StreamThinkingDelta:
				thinkingDeltas = append(thinkingDeltas, ev.Text)
			case StreamTextDelta:
				textDeltas = append(textDeltas, ev.Text)
			}
		})
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}

		wantThinking := "fallback-1 primary-2 fallback-3"
		if got := strings.Join(thinkingDeltas, ""); got != wantThinking {
			t.Fatalf("thinking deltas = %q, want %q", got, wantThinking)
		}
		if got := strings.Join(textDeltas, ""); got != "answer" {
			t.Fatalf("text deltas = %q, want %q", got, "answer")
		}
		if len(resp.Message.Blocks) != 2 {
			t.Fatalf("expected 2 blocks, got %+v", resp.Message.Blocks)
		}
		if resp.Message.Blocks[0].Kind != BlockThinking || resp.Message.Blocks[0].Text != wantThinking {
			t.Fatalf("unexpected thinking block: %+v", resp.Message.Blocks[0])
		}
		if resp.Message.Blocks[1].Kind != BlockText || resp.Message.Blocks[1].Text != "answer" {
			t.Fatalf("unexpected text block: %+v", resp.Message.Blocks[1])
		}
	})

	t.Run("plain_assistant_omits_reasoning_content", func(t *testing.T) {
		req := buildOpenAIRequest(Request{
			Model: "gpt-4o",
			Messages: []Message{
				{Role: RoleAssistant, Blocks: []Block{{Kind: BlockText, Text: "plain"}}},
			},
		})
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if strings.Contains(string(raw), "reasoning_content") {
			t.Fatalf("expected reasoning_content omitted when empty: %s", raw)
		}
	})
}

func TestAnthropicThinkingStreamingRoundTripAndCacheBreakpoints(t *testing.T) {
	t.Run("sse_thinking_signature_redacted_and_interleaved_order", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, ""+
				"event: content_block_start\n"+
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`+"\n\n"+
				"event: content_block_delta\n"+
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"First "}}`+"\n\n"+
				"event: content_block_delta\n"+
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"thought."}}`+"\n\n"+
				"event: content_block_delta\n"+
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_part1_"}}`+"\n\n"+
				"event: content_block_delta\n"+
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_part2"}}`+"\n\n"+
				"event: content_block_stop\n"+
				`data: {"type":"content_block_stop","index":0}`+"\n\n"+
				"event: content_block_start\n"+
				`data: {"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"ErUBCkYIBRgCKk=="}}`+"\n\n"+
				"event: content_block_stop\n"+
				`data: {"type":"content_block_stop","index":1}`+"\n\n"+
				"event: content_block_start\n"+
				`data: {"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}`+"\n\n"+
				"event: content_block_delta\n"+
				`data: {"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"Calling tool."}}`+"\n\n"+
				"event: content_block_stop\n"+
				`data: {"type":"content_block_stop","index":2}`+"\n\n"+
				"event: content_block_start\n"+
				`data: {"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"toolu_1","name":"run_code"}}`+"\n\n"+
				"event: content_block_delta\n"+
				`data: {"type":"content_block_delta","index":3,"delta":{"type":"input_json_delta","partial_json":"{\"code\":\"1\"}"}}`+"\n\n"+
				"event: content_block_stop\n"+
				`data: {"type":"content_block_stop","index":3}`+"\n\n"+
				"event: message_delta\n"+
				`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":40}}`+"\n\n")
		}))
		defer srv.Close()

		client := &AnthropicClient{APIKey: "sk-ant-123456", BaseURL: srv.URL}
		var events []StreamEvent
		resp, err := client.Stream(context.Background(), Request{Model: "claude-sonnet-4-5"}, func(ev StreamEvent) {
			events = append(events, ev)
		})
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}

		// signature_delta and redacted_thinking must not emit StreamEvents.
		if len(events) != 3 {
			t.Fatalf("expected 3 stream events (2 thinking + 1 text), got %+v", events)
		}
		if events[0] != (StreamEvent{Kind: StreamThinkingDelta, Text: "First "}) ||
			events[1] != (StreamEvent{Kind: StreamThinkingDelta, Text: "thought."}) ||
			events[2] != (StreamEvent{Kind: StreamTextDelta, Text: "Calling tool."}) {
			t.Fatalf("unexpected stream events: %+v", events)
		}

		if len(resp.Message.Blocks) != 4 {
			t.Fatalf("expected 4 blocks in exact index order, got %+v", resp.Message.Blocks)
		}
		b0 := resp.Message.Blocks[0]
		if b0.Kind != BlockThinking || b0.Text != "First thought." || b0.Signature != "sig_part1_sig_part2" || b0.Redacted {
			t.Fatalf("unexpected block[0]: %+v", b0)
		}
		b1 := resp.Message.Blocks[1]
		if b1.Kind != BlockThinking || b1.Text != "ErUBCkYIBRgCKk==" || b1.Signature != "" || !b1.Redacted {
			t.Fatalf("unexpected block[1]: %+v", b1)
		}
		b2 := resp.Message.Blocks[2]
		if b2.Kind != BlockText || b2.Text != "Calling tool." {
			t.Fatalf("unexpected block[2]: %+v", b2)
		}
		b3 := resp.Message.Blocks[3]
		if b3.Kind != BlockToolCall || b3.ID != "toolu_1" || string(b3.Input) != `{"code":"1"}` {
			t.Fatalf("unexpected block[3]: %+v", b3)
		}

		// Verify outbound round-trip of the streamed assistant message back to Anthropic.
		_, body := marshalAnthropicPayload(t, Request{
			Model: "claude-sonnet-4-5",
			Messages: []Message{
				{Role: RoleUser, Blocks: []Block{{Kind: BlockText, Text: "go"}}},
				resp.Message,
				{Role: RoleUser, Blocks: []Block{{Kind: BlockToolResult, ToolUseID: "toolu_1", Text: "ok"}}},
			},
		})
		msgs := body["messages"].([]any)
		asstContent := msgs[1].(map[string]any)["content"].([]any)
		if len(asstContent) != 4 {
			t.Fatalf("expected 4 outbound assistant blocks, got %d: %#v", len(asstContent), asstContent)
		}
		out0 := asstContent[0].(map[string]any)
		if out0["type"] != "thinking" || out0["thinking"] != "First thought." || out0["signature"] != "sig_part1_sig_part2" {
			t.Fatalf("unexpected outbound thinking block: %#v", out0)
		}
		if _, hasCC := out0["cache_control"]; hasCC {
			t.Fatalf("thinking block must not have cache_control: %#v", out0)
		}
		out1 := asstContent[1].(map[string]any)
		if out1["type"] != "redacted_thinking" || out1["data"] != "ErUBCkYIBRgCKk==" {
			t.Fatalf("unexpected outbound redacted_thinking block: %#v", out1)
		}
		if _, hasCC := out1["cache_control"]; hasCC {
			t.Fatalf("redacted_thinking block must not have cache_control: %#v", out1)
		}
	})

	t.Run("unsigned_cross_provider_thinking_dropped_and_empty_messages_skipped", func(t *testing.T) {
		raw, body := marshalAnthropicPayload(t, Request{
			Model: "claude-sonnet-4-5",
			Messages: []Message{
				{Role: RoleUser, Blocks: []Block{
					{Kind: BlockThinking, Text: "user thinking ignored", Signature: "sig_ignore"},
					{Kind: BlockText, Text: "hello"},
				}},
				// Assistant message with ONLY unsigned OpenAI thinking -> dropped completely.
				{Role: RoleAssistant, Blocks: []Block{
					{Kind: BlockThinking, Text: "unsigned openai thought only"},
				}},
				// Adjacent user message should merge cleanly with first user message because empty assistant was dropped.
				{Role: RoleUser, Blocks: []Block{{Kind: BlockText, Text: "follow up"}}},
				// Assistant message with unsigned thinking + signed thinking + text -> unsigned dropped, others preserved.
				{Role: RoleAssistant, Blocks: []Block{
					{Kind: BlockThinking, Text: "unsigned openai thought"},
					{Kind: BlockThinking, Text: "signed anthropic thought", Signature: "sig_ok"},
					{Kind: BlockText, Text: "final reply"},
				}},
			},
		})

		if strings.Contains(raw, "unsigned openai thought") || strings.Contains(raw, "user thinking ignored") {
			t.Fatalf("unsigned or user thinking leaked into Anthropic payload: %s", raw)
		}

		msgs := body["messages"].([]any)
		if len(msgs) != 2 {
			t.Fatalf("expected 2 alternating messages after dropping unsigned-only assistant, got %d: %s", len(msgs), raw)
		}
		userContent := msgs[0].(map[string]any)["content"].([]any)
		if len(userContent) != 2 {
			t.Fatalf("expected 2 merged user text blocks, got %#v", userContent)
		}
		asstContent := msgs[1].(map[string]any)["content"].([]any)
		if len(asstContent) != 2 {
			t.Fatalf("expected signed thinking + text in assistant message, got %#v", asstContent)
		}
		if asstContent[0].(map[string]any)["type"] != "thinking" || asstContent[1].(map[string]any)["type"] != "text" {
			t.Fatalf("unexpected assistant block order: %#v", asstContent)
		}
	})

	t.Run("cache_breakpoints_skip_thinking_tail_and_clear_explicit_thinking_breakpoint", func(t *testing.T) {
		raw, body := marshalAnthropicPayload(t, Request{
			Model:  "claude-sonnet-4-5",
			System: "Static system",
			Tools:  []ToolDef{{Name: "run_code", Parameters: map[string]any{"type": "object"}}},
			Messages: []Message{
				{Role: RoleUser, Blocks: []Block{{Kind: BlockText, Text: "turn 1"}}},
				{Role: RoleAssistant, Blocks: []Block{
					// Explicit breakpoint on thinking must be cleared and NOT consume the 1 remaining explicit budget slot.
					{Kind: BlockThinking, Text: "early thought", Signature: "sig_1", CacheBreakpoint: true},
					{Kind: BlockText, Text: "pinned text", CacheBreakpoint: true},
				}},
				{Role: RoleUser, Blocks: []Block{{Kind: BlockText, Text: "last cacheable block"}}},
				// Trailing assistant message ends with thinking + redacted_thinking only.
				{Role: RoleAssistant, Blocks: []Block{
					{Kind: BlockThinking, Text: "tail thought", Signature: "sig_2", CacheBreakpoint: true},
					{Kind: BlockThinking, Text: "tail redacted", Redacted: true, CacheBreakpoint: true},
				}},
			},
		})

		if count := countCacheControlMarkers(body); count != 3 {
			t.Fatalf("expected 3 cache_control markers (system, pinned text, last non-thinking tail), got %d in %s", count, raw)
		}

		tools := body["tools"].([]any)
		for i := range tools {
			if _, has := tools[i].(map[string]any)["cache_control"]; has {
				t.Fatalf("tools[%d] should not have cache_control when a system breakpoint already covers it", i)
			}
		}

		msgs := body["messages"].([]any)
		asst1 := msgs[1].(map[string]any)["content"].([]any)
		if _, has := asst1[0].(map[string]any)["cache_control"]; has {
			t.Fatalf("asst1 thinking block must not have cache_control: %#v", asst1[0])
		}
		assertHasEphemeralCache(t, asst1[1], "asst1 pinned text")

		user2 := msgs[2].(map[string]any)["content"].([]any)
		assertHasEphemeralCache(t, user2[0], "user2 last non-thinking block (rolling tail)")

		asst2 := msgs[3].(map[string]any)["content"].([]any)
		for i, blk := range asst2 {
			if _, has := blk.(map[string]any)["cache_control"]; has {
				t.Fatalf("asst2[%d] thinking/redacted block must not have cache_control: %#v", i, blk)
			}
		}
	})

	t.Run("all_thinking_messages_attach_zero_message_breakpoints", func(t *testing.T) {
		raw, body := marshalAnthropicPayload(t, Request{
			Model: "claude-sonnet-4-5",
			Messages: []Message{
				{Role: RoleAssistant, Blocks: []Block{
					{Kind: BlockThinking, Text: "only thought", Signature: "sig_only", CacheBreakpoint: true},
					{Kind: BlockThinking, Text: "only redacted", Redacted: true, CacheBreakpoint: true},
				}},
			},
		})
		if count := countCacheControlMarkers(body); count != 0 {
			t.Fatalf("expected 0 cache_control markers when only thinking blocks exist, got %d in %s", count, raw)
		}

		// Also verify applyMessageCacheBreakpoints clears pre-existing CacheControl on thinking blocks directly.
		direct := []anthropicMessage{
			{
				Role: "assistant",
				Content: []anthropicContentBlock{
					{Type: "thinking", Thinking: "t", Signature: "s", CacheControl: &anthropicCacheControl{Type: "ephemeral"}},
					{Type: "redacted_thinking", Data: "d", CacheControl: &anthropicCacheControl{Type: "ephemeral"}},
				},
			},
		}
		applyMessageCacheBreakpoints(direct, 2, &anthropicCacheControl{Type: "ephemeral"})
		for i, blk := range direct[0].Content {
			if blk.CacheControl != nil {
				t.Fatalf("direct[%d] thinking block still has CacheControl=%+v", i, blk.CacheControl)
			}
		}
	})
}

func TestOpenAIResponsesThinkingDecodingAndOutboundNonLeakage(t *testing.T) {
	t.Run("outbound_never_leaks_thinking_into_assistant_or_user_text", func(t *testing.T) {
		req := buildOpenAIResponsesRequest(Request{
			Model: "gpt-5.3-codex",
			Messages: []Message{
				{Role: RoleUser, Blocks: []Block{
					{Kind: BlockThinking, Text: "SECRET_USER_THOUGHT"},
					{Kind: BlockText, Text: "inspect repo"},
				}},
				{Role: RoleAssistant, Blocks: []Block{
					{Kind: BlockThinking, Text: "SECRET_PLAN_1", Signature: "sig_x"},
					{Kind: BlockText, Text: "visible reply"},
					{Kind: BlockToolCall, ID: "call_1", Name: "pwd"},
				}},
				{Role: RoleUser, Blocks: []Block{
					{Kind: BlockToolResult, ToolUseID: "call_1", Text: "/repo"},
				}},
				// Assistant turn with thinking + tool call only (no BlockText): must NOT emit an assistant message item.
				{Role: RoleAssistant, Blocks: []Block{
					{Kind: BlockThinking, Text: "SECRET_PLAN_2"},
					{Kind: BlockThinking, Text: "SECRET_REDACTED", Redacted: true},
					{Kind: BlockToolCall, ID: "call_2", Name: "run_code", Input: json.RawMessage(`{"code":"1"}`)},
				}},
				// Assistant turn with thinking only: emits zero items.
				{Role: RoleAssistant, Blocks: []Block{
					{Kind: BlockThinking, Text: "SECRET_PLAN_3"},
				}},
			},
		})

		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatalf("marshal responses request: %v", err)
		}
		for _, secret := range []string{"SECRET_USER_THOUGHT", "SECRET_PLAN_1", "SECRET_PLAN_2", "SECRET_REDACTED", "SECRET_PLAN_3"} {
			if strings.Contains(string(raw), secret) {
				t.Fatalf("thinking text %q leaked into OpenAI Responses payload: %s", secret, raw)
			}
		}

		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		input := body["input"].([]any)
		// Expected: user("inspect repo"), assistant("visible reply"), function_call(call_1), function_call_output(call_1), function_call(call_2)
		if len(input) != 5 {
			t.Fatalf("expected 5 input items, got %d: %s", len(input), raw)
		}
		if input[1].(map[string]any)["type"] != "message" || input[1].(map[string]any)["role"] != "assistant" {
			t.Fatalf("unexpected input[1]: %#v", input[1])
		}
		if input[4].(map[string]any)["type"] != "function_call" || input[4].(map[string]any)["call_id"] != "call_2" {
			t.Fatalf("unexpected input[4] (thinking-only prefix must not emit message item): %#v", input[4])
		}
	})

	t.Run("sse_reasoning_summary_text_delta_deduplicates_item_done", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, ""+
				`data: {"type":"response.reasoning_summary_text.delta","output_index":0,"delta":"Analyzing "}`+"\n\n"+
				`data: {"type":"response.reasoning_summary_text.delta","output_index":0,"delta":"imports."}`+"\n\n"+
				`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"Analyzing imports."}]}}`+"\n\n"+
				`data: {"type":"response.output_text.delta","delta":"All clean."}`+"\n\n"+
				`data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":100,"output_tokens":20}}}`+"\n\n")
		}))
		defer srv.Close()

		client := &OpenAIResponsesClient{APIKey: "sk-resp-test", BaseURL: srv.URL}
		var events []StreamEvent
		resp, err := client.Stream(context.Background(), Request{Model: "gpt-5.3-codex"}, func(ev StreamEvent) {
			events = append(events, ev)
		})
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}

		if len(events) != 3 {
			t.Fatalf("expected 3 events, got %+v", events)
		}
		if events[0] != (StreamEvent{Kind: StreamThinkingDelta, Text: "Analyzing "}) ||
			events[1] != (StreamEvent{Kind: StreamThinkingDelta, Text: "imports."}) ||
			events[2] != (StreamEvent{Kind: StreamTextDelta, Text: "All clean."}) {
			t.Fatalf("unexpected events: %+v", events)
		}
		if len(resp.Message.Blocks) != 2 {
			t.Fatalf("expected [BlockThinking, BlockText], got %+v", resp.Message.Blocks)
		}
		if resp.Message.Blocks[0].Kind != BlockThinking || resp.Message.Blocks[0].Text != "Analyzing imports." {
			t.Fatalf("unexpected thinking block: %+v", resp.Message.Blocks[0])
		}
		if resp.Message.Blocks[1].Kind != BlockText || resp.Message.Blocks[1].Text != "All clean." {
			t.Fatalf("unexpected text block: %+v", resp.Message.Blocks[1])
		}
		if resp.StopReason != "end_turn" {
			t.Fatalf("stopReason = %q, want end_turn", resp.StopReason)
		}
	})

	t.Run("sse_reasoning_item_done_fallback_without_deltas", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, ""+
				`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"Step 1"},{"type":"summary_text","text":"Step 2"}]}}`+"\n\n"+
				`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_1","type":"message","content":[{"type":"output_text","text":"Done"}]}}`+"\n\n"+
				`data: {"type":"response.completed","response":{"status":"completed"}}`+"\n\n")
		}))
		defer srv.Close()

		client := &OpenAIResponsesClient{APIKey: "sk-resp-test", BaseURL: srv.URL}
		resp, err := client.Stream(context.Background(), Request{Model: "gpt-5.3-codex"}, nil)
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		if len(resp.Message.Blocks) != 2 {
			t.Fatalf("expected 2 blocks, got %+v", resp.Message.Blocks)
		}
		if resp.Message.Blocks[0].Kind != BlockThinking || resp.Message.Blocks[0].Text != "Step 1\nStep 2" {
			t.Fatalf("unexpected fallback thinking block: %+v", resp.Message.Blocks[0])
		}
		if resp.Message.Blocks[1].Kind != BlockText || resp.Message.Blocks[1].Text != "Done" {
			t.Fatalf("unexpected text block: %+v", resp.Message.Blocks[1])
		}
	})
}

func TestWithRetryNeverRetriesAfterThinkingDelta(t *testing.T) {
	t.Run("non_nil_onEvent_thinking_delta_blocks_retry", func(t *testing.T) {
		var calls atomic.Int32
		base := &stubModelClient{
			provider: "openai",
			streamFn: func(_ context.Context, _ Request, onEvent func(StreamEvent)) (Response, error) {
				calls.Add(1)
				if onEvent != nil {
					onEvent(StreamEvent{Kind: StreamThinkingDelta, Text: "thinking..."})
				}
				return Response{}, io.ErrUnexpectedEOF
			},
		}

		wrapped := WrapClient(base, WithRetry(RetryPolicy{
			MaxAttempts: 3,
			BaseDelay:   time.Millisecond,
			OnRetry: func(attempt int, err error, delay time.Duration) {
				t.Errorf("OnRetry must not fire after StreamThinkingDelta (attempt=%d err=%v delay=%v)", attempt, err, delay)
			},
		}))

		var got []StreamEvent
		_, err := wrapped.Stream(context.Background(), Request{Model: "deepseek-reasoner"}, func(ev StreamEvent) {
			got = append(got, ev)
		})
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("expected io.ErrUnexpectedEOF, got %v", err)
		}
		if calls.Load() != 1 || len(got) != 1 || got[0].Kind != StreamThinkingDelta {
			t.Fatalf("expected 1 attempt and 1 thinking delta, calls=%d got=%+v", calls.Load(), got)
		}
	})

	t.Run("nil_onEvent_sse_thinking_delta_still_blocks_retry", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Fatal("ResponseWriter does not support Hijacker")
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				t.Fatalf("Hijack: %v", err)
			}
			_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n")
			chunk := "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"think1\"}}]}\n\n"
			_, _ = rw.WriteString(fmt.Sprintf("%x\r\n%s\r\n", len(chunk), chunk))
			_ = rw.Flush()
			_ = conn.Close()
		}))
		defer srv.Close()

		wrapped := WrapClient(
			&OpenAIClient{APIKey: "sk-test-123456", BaseURL: srv.URL},
			WithRetry(RetryPolicy{MaxAttempts: 3, BaseDelay: time.Millisecond}),
		)
		if _, err := wrapped.Stream(context.Background(), Request{Model: "deepseek-reasoner"}, nil); err == nil {
			t.Fatal("expected mid-stream unexpected EOF error")
		}
		if calls.Load() != 1 {
			t.Fatalf("expected 1 attempt after thinking delta even with nil onEvent, got %d", calls.Load())
		}
	})
}
