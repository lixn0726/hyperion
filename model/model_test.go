package model

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReadSSE(t *testing.T) {
	raw := ": keep-alive\r\n" +
		"event: ping\r\n" +
		"data: hello\r\n" +
		"data: world\r\n" +
		"\r\n" +
		": another comment\n" +
		"event: final\n" +
		"data: tail"

	var got []sseEvent
	err := readSSE(context.Background(), strings.NewReader(raw), func(ev sseEvent) error {
		got = append(got, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("readSSE failed: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 events, got %d: %+v", len(got), got)
	}
	if got[0].Event != "ping" || got[0].Data != "hello\nworld" {
		t.Fatalf("unexpected first event: %+v", got[0])
	}
	if got[1].Event != "final" || got[1].Data != "tail" {
		t.Fatalf("unexpected second event: %+v", got[1])
	}
}

func TestReadSSEContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := readSSE(ctx, strings.NewReader("data: ignored\n\n"), func(sseEvent) error {
		t.Fatal("callback must not run after context cancellation")
		return nil
	})
	if err != context.Canceled {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestEndpointResolution(t *testing.T) {
	anthropicCases := map[string]string{
		"":                                    "https://api.anthropic.com/v1/messages",
		"https://proxy.example.com/":          "https://proxy.example.com/v1/messages",
		"https://proxy.example.com/v1":        "https://proxy.example.com/v1/messages",
		"https://proxy.example.com/v1/":       "https://proxy.example.com/v1/messages",
		"https://proxy.example.com/messages":  "https://proxy.example.com/messages",
		"https://proxy.example.com/messages/": "https://proxy.example.com/messages",
	}
	for in, want := range anthropicCases {
		if got := resolveAnthropicEndpoint(in); got != want {
			t.Errorf("resolveAnthropicEndpoint(%q) = %q, want %q", in, got, want)
		}
	}

	openAICases := map[string]string{
		"":                              "https://api.openai.com/v1/chat/completions",
		"https://proxy.example.com/v1/": "https://proxy.example.com/v1/chat/completions",
		"https://proxy.example.com/chat/completions":  "https://proxy.example.com/chat/completions",
		"https://proxy.example.com/chat/completions/": "https://proxy.example.com/chat/completions",
	}
	for in, want := range openAICases {
		if got := resolveOpenAIEndpoint(in); got != want {
			t.Errorf("resolveOpenAIEndpoint(%q) = %q, want %q", in, got, want)
		}
	}

	responsesCases := map[string]string{
		"":                                      "https://api.openai.com/v1/responses",
		"https://api.openai.com/v1":             "https://api.openai.com/v1/responses",
		"https://api.openai.com/v1/":            "https://api.openai.com/v1/responses",
		"https://chatgpt.com/backend-api/codex": "https://chatgpt.com/backend-api/codex/responses",
		"https://proxy.example.com/responses":   "https://proxy.example.com/responses",
		"https://proxy.example.com/responses/":  "https://proxy.example.com/responses",
	}
	for in, want := range responsesCases {
		if got := resolveOpenAIResponsesEndpoint(in); got != want {
			t.Errorf("resolveOpenAIResponsesEndpoint(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAnthropicTextAndPromptCache(t *testing.T) {
	var capturedPath string
	var capturedHeaders http.Header
	var capturedBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedPath = r.URL.Path
		capturedHeaders = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &capturedBody); err != nil {
			t.Fatalf("unmarshal request body: %v", err)
		}

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ""+
			"event: message_start\n"+
			`data: {"type":"message_start","message":{"usage":{"input_tokens":120,"cache_read_input_tokens":800,"cache_creation_input_tokens":80,"output_tokens":1}}}`+"\n\n"+
			"event: content_block_start\n"+
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`+"\n\n"+
			"event: content_block_delta\n"+
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello, "}}`+"\n\n"+
			"event: content_block_delta\n"+
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"world!"}}`+"\n\n"+
			"event: content_block_stop\n"+
			`data: {"type":"content_block_stop","index":0}`+"\n\n"+
			"event: message_delta\n"+
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":15}}`+"\n\n"+
			"event: message_stop\n"+
			`data: {"type":"message_stop"}`+"\n\n")
	}))
	defer srv.Close()

	client := &AnthropicClient{
		APIKey:  "sk-ant-test-key-123456",
		BaseURL: srv.URL,
		Headers: map[string]string{
			"X-Custom-Trace": "trace-ant-1",
			"x-api-key":      "should-not-override",
			"":               "ignored-empty-key",
		},
	}
	if client.Provider() != "anthropic" {
		t.Fatalf("unexpected provider %q", client.Provider())
	}

	req := Request{
		Model:  "claude-sonnet-4-5",
		System: "You are concise.",
		Tools: []ToolDef{
			{Name: "first_tool", Description: "first", Parameters: map[string]any{"type": "object"}},
			{Name: "last_tool", Description: "last", Parameters: map[string]any{"type": "object"}},
		},
		Messages: []Message{
			{
				Role: RoleUser,
				Blocks: []Block{
					{Kind: BlockText, Text: "earlier"},
					{Kind: BlockText, Text: "latest"},
				},
			},
		},
	}

	var deltas []string
	resp, err := client.Stream(context.Background(), req, func(ev StreamEvent) {
		if ev.Kind == StreamTextDelta {
			deltas = append(deltas, ev.Text)
		}
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}

	if capturedPath != "/v1/messages" {
		t.Fatalf("unexpected path: %s", capturedPath)
	}
	if got := capturedHeaders.Get("x-api-key"); got != "sk-ant-test-key-123456" {
		t.Fatalf("unexpected x-api-key: %q", got)
	}
	if got := capturedHeaders.Get("anthropic-version"); got != "2023-06-01" {
		t.Fatalf("unexpected anthropic-version: %q", got)
	}
	if got := capturedHeaders.Get("X-Custom-Trace"); got != "trace-ant-1" {
		t.Fatalf("unexpected X-Custom-Trace: %q", got)
	}

	assertAnthropicCacheBreakpoints(t, capturedBody)

	if got := strings.Join(deltas, ""); got != "Hello, world!" {
		t.Fatalf("unexpected deltas: %q", got)
	}
	if resp.StopReason != "end_turn" {
		t.Fatalf("unexpected stop reason: %q", resp.StopReason)
	}
	if resp.Message.Role != RoleAssistant || len(resp.Message.Blocks) != 1 {
		t.Fatalf("unexpected message: %+v", resp.Message)
	}
	if resp.Message.Blocks[0].Text != "Hello, world!" {
		t.Fatalf("unexpected block text: %q", resp.Message.Blocks[0].Text)
	}
	wantUsage := Usage{InputTokens: 120, OutputTokens: 15, CacheReadTokens: 800, CacheWriteTokens: 80}
	if resp.Usage != wantUsage {
		t.Fatalf("usage = %+v, want %+v", resp.Usage, wantUsage)
	}
	if ratio := resp.Usage.CacheHitRatio(); ratio != 0.8 {
		t.Fatalf("CacheHitRatio = %v, want 0.8", ratio)
	}
}

func assertAnthropicCacheBreakpoints(t *testing.T, body map[string]any) {
	t.Helper()
	if body["max_tokens"] != float64(8192) {
		t.Fatalf("expected default max_tokens 8192, got %v", body["max_tokens"])
	}
	sysList, ok := body["system"].([]any)
	if !ok || len(sysList) != 1 {
		t.Fatalf("expected 1 system block, got %T %v", body["system"], body["system"])
	}
	assertHasEphemeralCache(t, sysList[0], "system[0]")

	tools, ok := body["tools"].([]any)
	if !ok || len(tools) != 2 {
		t.Fatalf("expected 2 tools, got %v", body["tools"])
	}
	for i := range tools {
		if _, has := tools[i].(map[string]any)["cache_control"]; has {
			t.Fatalf("tools[%d] should not have cache_control when a system breakpoint already covers it", i)
		}
	}

	msgs, ok := body["messages"].([]any)
	if !ok || len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %v", body["messages"])
	}
	content := msgs[0].(map[string]any)["content"].([]any)
	if _, has := content[0].(map[string]any)["cache_control"]; has {
		t.Fatal("non-final content block should not have cache_control")
	}
	assertHasEphemeralCache(t, content[1], "messages[0].content[1]")
}

func assertHasEphemeralCache(t *testing.T, node any, label string) {
	t.Helper()
	m, ok := node.(map[string]any)
	if !ok {
		t.Fatalf("%s is not an object: %T", label, node)
	}
	cc, ok := m["cache_control"].(map[string]any)
	if !ok || cc["type"] != "ephemeral" {
		t.Fatalf("%s missing ephemeral cache_control: %v", label, m["cache_control"])
	}
}

func TestAnthropicToolUseMultiChunk(t *testing.T) {
	var capturedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &capturedBody)

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ""+
			"event: content_block_start\n"+
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"read_file"}}`+"\n\n"+
			"event: content_block_delta\n"+
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}`+"\n\n"+
			"event: content_block_delta\n"+
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"go.mod\"}"}}`+"\n\n"+
			"event: content_block_stop\n"+
			`data: {"type":"content_block_stop","index":0}`+"\n\n"+
			"event: content_block_start\n"+
			`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_2","name":"pwd"}}`+"\n\n"+
			"event: content_block_stop\n"+
			`data: {"type":"content_block_stop","index":1}`+"\n\n"+
			"event: message_delta\n"+
			`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":22}}`+"\n\n")
	}))
	defer srv.Close()

	client := &AnthropicClient{APIKey: "sk-ant-123456", BaseURL: srv.URL + "/v1"}
	req := Request{
		Model:     "claude-sonnet-4-5",
		MaxTokens: 1024,
		Messages: []Message{
			{Role: RoleAssistant, Blocks: []Block{{Kind: BlockToolCall, ID: "toolu_0", Name: "ping"}}},
			{Role: RoleUser, Blocks: []Block{{Kind: BlockToolResult, ToolUseID: "toolu_0", Text: "err", IsError: true}}},
		},
	}

	resp, err := client.Stream(context.Background(), req, nil)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if resp.StopReason != "tool_use" {
		t.Fatalf("stop reason = %q, want tool_use", resp.StopReason)
	}
	if len(resp.Message.Blocks) != 2 {
		t.Fatalf("expected 2 blocks, got %+v", resp.Message.Blocks)
	}
	b0 := resp.Message.Blocks[0]
	if b0.Kind != BlockToolCall || b0.ID != "toolu_1" || b0.Name != "read_file" || string(b0.Input) != `{"path":"go.mod"}` {
		t.Fatalf("unexpected block 0: %+v", b0)
	}
	b1 := resp.Message.Blocks[1]
	if b1.Kind != BlockToolCall || b1.ID != "toolu_2" || string(b1.Input) != `{}` {
		t.Fatalf("unexpected block 1: %+v", b1)
	}

	// Verify converted tool_use (with empty input -> {}) and tool_result fields on outbound request.
	msgs := capturedBody["messages"].([]any)
	asstBlock := msgs[0].(map[string]any)["content"].([]any)[0].(map[string]any)
	if asstBlock["type"] != "tool_use" {
		t.Fatalf("expected tool_use block, got %v", asstBlock)
	}
	if _, ok := asstBlock["input"].(map[string]any); !ok {
		t.Fatalf("expected empty object input for BlockToolCall, got %T %v", asstBlock["input"], asstBlock["input"])
	}
	resBlock := msgs[1].(map[string]any)["content"].([]any)[0].(map[string]any)
	if resBlock["type"] != "tool_result" || resBlock["tool_use_id"] != "toolu_0" || resBlock["is_error"] != true {
		t.Fatalf("unexpected tool_result block: %v", resBlock)
	}
}

func TestAnthropicErrorScrubbing(t *testing.T) {
	const apiKey = "sk-ant-secretvalue12345"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("x-test-case") {
		case "sse":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"auth_error\",\"message\":\"bad key "+apiKey+"\"}}\n\n")
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "unauthorized: invalid key "+apiKey+" with Bearer secretbearertoken123")
		}
	}))
	defer srv.Close()

	client := &AnthropicClient{APIKey: apiKey, BaseURL: srv.URL}
	_, err := client.Stream(context.Background(), Request{Model: "claude-sonnet-4-5"}, nil)
	if err == nil {
		t.Fatal("expected HTTP 401 error")
	}
	if strings.Contains(err.Error(), apiKey) || strings.Contains(err.Error(), "secretbearertoken123") {
		t.Fatalf("API key leaked in error: %v", err)
	}
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("expected [REDACTED] in error, got: %v", err)
	}

	// Verify SSE error event scrubbing.
	client.HTTPClient = &http.Client{
		Transport: headerInjectorTransport{base: http.DefaultTransport, key: "x-test-case", val: "sse"},
	}
	_, err = client.Stream(context.Background(), Request{Model: "claude-sonnet-4-5"}, nil)
	if err == nil {
		t.Fatal("expected SSE error")
	}
	if strings.Contains(err.Error(), apiKey) || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("expected scrubbed SSE error, got: %v", err)
	}
}

func TestOpenAITextAndPromptCache(t *testing.T) {
	var capturedPath string
	var capturedAuth string
	var capturedCustomHeader string
	var capturedBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedPath = r.URL.Path
		capturedAuth = r.Header.Get("Authorization")
		capturedCustomHeader = r.Header.Get("X-Org-ID")
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &capturedBody); err != nil {
			t.Fatalf("unmarshal request: %v", err)
		}

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ""+
			`data: {"choices":[{"delta":{"content":"Hi "}}]}`+"\n\n"+
			`data: {"choices":[{"delta":{"content":"there"},"finish_reason":"stop"}]}`+"\n\n"+
			`data: {"choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":42,"prompt_tokens_details":{"cached_tokens":750}}}`+"\n\n"+
			"data: [DONE]\n\n")
	}))
	defer srv.Close()

	client := &OpenAIClient{
		APIKey:  "sk-openai-secret-999999",
		BaseURL: srv.URL + "/v1",
		Headers: map[string]string{
			"X-Org-ID":      "org-42",
			"authorization": "Bearer evil-override",
			"":              "ignored",
		},
	}
	if client.Provider() != "openai" {
		t.Fatalf("unexpected provider %q", client.Provider())
	}

	req := Request{
		Model:  "gpt-4o",
		System: "Be brief.",
		Tools: []ToolDef{
			{Name: "lookup", Description: "Lookup item", Parameters: map[string]any{"type": "object"}},
		},
		Messages: []Message{
			{Role: RoleAssistant, Blocks: []Block{{Kind: BlockToolCall, ID: "call_1", Name: "lookup", Input: json.RawMessage(`{"q":"a"}`)}}},
			{Role: RoleUser, Blocks: []Block{
				{Kind: BlockToolResult, ToolUseID: "call_1", Text: "found"},
				{Kind: BlockText, Text: "summarize"},
			}},
		},
	}

	var deltas []string
	resp, err := client.Stream(context.Background(), req, func(ev StreamEvent) {
		if ev.Kind == StreamTextDelta {
			deltas = append(deltas, ev.Text)
		}
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}

	if capturedPath != "/v1/chat/completions" {
		t.Fatalf("unexpected path: %s", capturedPath)
	}
	if capturedAuth != "Bearer sk-openai-secret-999999" {
		t.Fatalf("unexpected Authorization header: %q", capturedAuth)
	}
	if capturedCustomHeader != "org-42" {
		t.Fatalf("unexpected X-Org-ID header: %q", capturedCustomHeader)
	}
	if _, hasMaxTokens := capturedBody["max_tokens"]; hasMaxTokens {
		t.Fatalf("max_tokens should be omitted when <= 0, got %v", capturedBody["max_tokens"])
	}
	streamOpts, ok := capturedBody["stream_options"].(map[string]any)
	if !ok || streamOpts["include_usage"] != true {
		t.Fatalf("expected stream_options.include_usage=true, got %v", capturedBody["stream_options"])
	}

	msgs := capturedBody["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("expected 4 OpenAI messages (system, assistant, tool, user), got %d: %v", len(msgs), msgs)
	}
	if msgs[0].(map[string]any)["role"] != "system" ||
		msgs[1].(map[string]any)["role"] != "assistant" ||
		msgs[2].(map[string]any)["role"] != "tool" ||
		msgs[3].(map[string]any)["role"] != "user" {
		t.Fatalf("unexpected message roles: %v", msgs)
	}

	if got := strings.Join(deltas, ""); got != "Hi there" {
		t.Fatalf("unexpected deltas: %q", got)
	}
	if resp.StopReason != "end_turn" {
		t.Fatalf("stop reason = %q, want end_turn", resp.StopReason)
	}
	wantUsage := Usage{InputTokens: 250, OutputTokens: 42, CacheReadTokens: 750}
	if resp.Usage != wantUsage {
		t.Fatalf("usage = %+v, want %+v", resp.Usage, wantUsage)
	}
}

func TestOpenAIToolCallsMultiChunkAndFallbackCacheUsage(t *testing.T) {
	var capturedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &capturedBody)

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ""+
			`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_b","function":{"name":"second","arguments":"{\"b\":"}}]}}]}`+"\n\n"+
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","function":{"name":"first","arguments":"{\"a\":1}"}}]}}]}`+"\n\n"+
			`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"2}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n"+
			`data: {"choices":[],"usage":{"prompt_tokens":300,"completion_tokens":18,"prompt_cache_hit_tokens":500}}`+"\n\n"+
			"data: [DONE]\n\n")
	}))
	defer srv.Close()

	client := &OpenAIClient{APIKey: "sk-test-123456", BaseURL: srv.URL}
	resp, err := client.Stream(context.Background(), Request{
		Model:     "deepseek-chat",
		MaxTokens: 2048,
		Messages:  []Message{{Role: RoleUser, Blocks: []Block{{Kind: BlockText, Text: "go"}}}},
	}, nil)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}

	if capturedBody["max_tokens"] != float64(2048) {
		t.Fatalf("expected max_tokens=2048, got %v", capturedBody["max_tokens"])
	}
	if resp.StopReason != "tool_use" {
		t.Fatalf("stop reason = %q, want tool_use", resp.StopReason)
	}
	if len(resp.Message.Blocks) != 2 {
		t.Fatalf("expected 2 tool call blocks, got %+v", resp.Message.Blocks)
	}
	if resp.Message.Blocks[0].ID != "call_a" || string(resp.Message.Blocks[0].Input) != `{"a":1}` {
		t.Fatalf("unexpected tool call 0: %+v", resp.Message.Blocks[0])
	}
	if resp.Message.Blocks[1].ID != "call_b" || string(resp.Message.Blocks[1].Input) != `{"b":2}` {
		t.Fatalf("unexpected tool call 1: %+v", resp.Message.Blocks[1])
	}
	// Cached hit tokens exceeding prompt_tokens should clamp InputTokens to 0.
	wantUsage := Usage{InputTokens: 0, OutputTokens: 18, CacheReadTokens: 500}
	if resp.Usage != wantUsage {
		t.Fatalf("usage = %+v, want %+v", resp.Usage, wantUsage)
	}
}

func TestOpenAIErrorScrubbing(t *testing.T) {
	const apiKey = "sk-openai-leaktest987654"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "upstream failure for Bearer "+apiKey+" and key "+apiKey)
	}))
	defer srv.Close()

	client := &OpenAIClient{APIKey: apiKey, BaseURL: srv.URL}
	_, err := client.Stream(context.Background(), Request{Model: "gpt-4o"}, nil)
	if err == nil {
		t.Fatal("expected HTTP 500 error")
	}
	if strings.Contains(err.Error(), apiKey) {
		t.Fatalf("API key leaked in error: %v", err)
	}
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("expected [REDACTED] in error, got: %v", err)
	}
}

func TestOpenAIResponsesStreamingAndTools(t *testing.T) {
	var capturedPath string
	var capturedHeaders http.Header
	var capturedBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedPath = r.URL.Path
		capturedHeaders = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &capturedBody); err != nil {
			t.Fatalf("unmarshal request: %v", err)
		}

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ""+
			`data: {"type":"response.output_text.delta","delta":"Checking "}`+"\n\n"+
			`data: {"type":"response.output_text.delta","delta":"files."}`+"\n\n"+
			`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file","arguments":""}}`+"\n\n"+
			`data: {"type":"response.output_item.added","output_index":2,"item":{"id":"fc_2","type":"function_call","call_id":"call_2","name":"pwd","arguments":""}}`+"\n\n"+
			`data: {"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"path\":"}`+"\n\n"+
			`data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"\"go.mod\"}"}`+"\n\n"+
			`data: {"type":"response.function_call_arguments.done","item_id":"fc_1","arguments":"{\"path\":\"go.mod\"}"}`+"\n\n"+
			`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file","arguments":"{\"path\":\"go.mod\"}"}}`+"\n\n"+
			`data: {"type":"response.output_item.done","output_index":2,"item":{"id":"fc_2","type":"function_call","call_id":"call_2","name":"pwd"}}`+"\n\n"+
			`data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":1000,"output_tokens":55,"input_tokens_details":{"cached_tokens":750}}}}`+"\n\n"+
			"data: [DONE]\n\n")
	}))
	defer srv.Close()

	client := &OpenAIResponsesClient{
		APIKey:  "sk-resp-secret-123456",
		BaseURL: srv.URL + "/backend-api/codex",
		Headers: map[string]string{
			"X-Codex-Origin": "ion-cli",
			"authorization":  "Bearer evil-override",
			"Authorization":  "Bearer also-evil",
			"":               "ignored",
		},
	}
	if client.Provider() != "openai-responses" {
		t.Fatalf("unexpected provider %q", client.Provider())
	}

	req := Request{
		Model:  "gpt-5.3-codex",
		System: "Be precise.",
		Tools: []ToolDef{
			{Name: "read_file", Description: "Read a file", Parameters: map[string]any{"type": "object"}},
		},
		Messages: []Message{
			{Role: RoleUser, Blocks: []Block{{Kind: BlockText, Text: "inspect"}}},
			{Role: RoleAssistant, Blocks: []Block{
				{Kind: BlockText, Text: "sure"},
				{Kind: BlockToolCall, ID: "call_0", Name: "pwd"},
			}},
			{Role: RoleUser, Blocks: []Block{
				{Kind: BlockToolResult, ToolUseID: "call_0", Text: "/repo"},
			}},
		},
	}

	var deltas []string
	resp, err := client.Stream(context.Background(), req, func(ev StreamEvent) {
		if ev.Kind == StreamTextDelta {
			deltas = append(deltas, ev.Text)
		}
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}

	if capturedPath != "/backend-api/codex/responses" {
		t.Fatalf("unexpected path: %s", capturedPath)
	}
	if got := capturedHeaders.Get("Authorization"); got != "Bearer sk-resp-secret-123456" {
		t.Fatalf("unexpected Authorization: %q", got)
	}
	if got := capturedHeaders.Get("X-Codex-Origin"); got != "ion-cli" {
		t.Fatalf("unexpected X-Codex-Origin: %q", got)
	}
	if store, ok := capturedBody["store"].(bool); !ok || store {
		t.Fatalf("expected store=false, got %v", capturedBody["store"])
	}
	if capturedBody["instructions"] != "Be precise." {
		t.Fatalf("unexpected instructions: %v", capturedBody["instructions"])
	}
	if _, hasMax := capturedBody["max_output_tokens"]; hasMax {
		t.Fatalf("max_output_tokens should be omitted when <= 0, got %v", capturedBody["max_output_tokens"])
	}
	if _, hasCacheKey := capturedBody["prompt_cache_key"]; hasCacheKey {
		t.Fatalf("prompt_cache_key should be omitted when SessionID is empty, got %v", capturedBody["prompt_cache_key"])
	}

	tools := capturedBody["tools"].([]any)
	tool0 := tools[0].(map[string]any)
	if tool0["type"] != "function" || tool0["name"] != "read_file" {
		t.Fatalf("unexpected responses tool: %v", tool0)
	}

	input := capturedBody["input"].([]any)
	if len(input) != 4 {
		t.Fatalf("expected 4 input items, got %d: %v", len(input), input)
	}
	if input[0].(map[string]any)["type"] != "message" || input[0].(map[string]any)["role"] != "user" {
		t.Fatalf("unexpected input[0]: %v", input[0])
	}
	if input[1].(map[string]any)["type"] != "message" || input[1].(map[string]any)["role"] != "assistant" {
		t.Fatalf("unexpected input[1]: %v", input[1])
	}
	if input[2].(map[string]any)["type"] != "function_call" || input[2].(map[string]any)["arguments"] != "{}" {
		t.Fatalf("unexpected input[2]: %v", input[2])
	}
	if input[3].(map[string]any)["type"] != "function_call_output" || input[3].(map[string]any)["call_id"] != "call_0" {
		t.Fatalf("unexpected input[3]: %v", input[3])
	}

	if got := strings.Join(deltas, ""); got != "Checking files." {
		t.Fatalf("unexpected deltas: %q", got)
	}
	if resp.StopReason != "tool_use" {
		t.Fatalf("stopReason = %q, want tool_use", resp.StopReason)
	}
	if len(resp.Message.Blocks) != 3 {
		t.Fatalf("expected 3 blocks (text + 2 tool calls), got %+v", resp.Message.Blocks)
	}
	if resp.Message.Blocks[0].Kind != BlockText || resp.Message.Blocks[0].Text != "Checking files." {
		t.Fatalf("unexpected text block: %+v", resp.Message.Blocks[0])
	}
	if resp.Message.Blocks[1].ID != "call_1" || string(resp.Message.Blocks[1].Input) != `{"path":"go.mod"}` {
		t.Fatalf("unexpected tool call 1: %+v", resp.Message.Blocks[1])
	}
	if resp.Message.Blocks[2].ID != "call_2" || string(resp.Message.Blocks[2].Input) != `{}` {
		t.Fatalf("unexpected tool call 2: %+v", resp.Message.Blocks[2])
	}
	wantUsage := Usage{InputTokens: 250, OutputTokens: 55, CacheReadTokens: 750}
	if resp.Usage != wantUsage {
		t.Fatalf("usage = %+v, want %+v", resp.Usage, wantUsage)
	}
}

func TestOpenAIResponsesStopReasonsAndFallbackText(t *testing.T) {
	t.Run("end_turn_and_message_done_fallback", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, ""+
				"event: response.output_item.done\n"+
				`data: {"output_index":0,"item":{"type":"message","content":[{"type":"output_text","text":"fallback answer"}]}}`+"\n\n"+
				`data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":50,"output_tokens":10,"input_tokens_details":{"cached_tokens":80}}}}`+"\n\n")
		}))
		defer srv.Close()

		client := &OpenAIResponsesClient{APIKey: "sk-test-123456", BaseURL: srv.URL}
		resp, err := client.Stream(context.Background(), Request{Model: "gpt-5.3-codex"}, nil)
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		if resp.StopReason != "end_turn" {
			t.Fatalf("stopReason = %q, want end_turn", resp.StopReason)
		}
		if len(resp.Message.Blocks) != 1 || resp.Message.Blocks[0].Text != "fallback answer" {
			t.Fatalf("unexpected blocks: %+v", resp.Message.Blocks)
		}
		if resp.Usage != (Usage{InputTokens: 0, OutputTokens: 10, CacheReadTokens: 80}) {
			t.Fatalf("unexpected usage: %+v", resp.Usage)
		}
	})

	t.Run("incomplete_maps_to_max_tokens", func(t *testing.T) {
		var capturedBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &capturedBody)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, ""+
				`data: {"type":"response.output_text.delta","delta":"partial"}`+"\n\n"+
				`data: {"type":"response.incomplete","response":{"status":"incomplete","usage":{"input_tokens":20,"output_tokens":100}}}`+"\n\n")
		}))
		defer srv.Close()

		client := &OpenAIResponsesClient{APIKey: "sk-test-123456", BaseURL: srv.URL}
		resp, err := client.Stream(context.Background(), Request{Model: "gpt-5.3-codex", MaxTokens: 100}, nil)
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		if capturedBody["max_output_tokens"] != float64(100) {
			t.Fatalf("expected max_output_tokens=100, got %v", capturedBody["max_output_tokens"])
		}
		if resp.StopReason != "max_tokens" {
			t.Fatalf("stopReason = %q, want max_tokens", resp.StopReason)
		}
	})
}

func TestOpenAIResponsesErrorScrubbing(t *testing.T) {
	const apiKey = "sk-resp-secretvalue987654"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("x-test-case") {
		case "failed":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"type":"response.failed","response":{"status":"failed","error":{"code":"auth_error","message":"rejected key `+apiKey+`"}}}`+"\n\n")
		case "error":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"type":"error","code":"rate_limit","message":"bad Bearer `+apiKey+`"}`+"\n\n")
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "unauthorized: bad Bearer "+apiKey)
		}
	}))
	defer srv.Close()

	client := &OpenAIResponsesClient{APIKey: apiKey, BaseURL: srv.URL}
	_, err := client.Stream(context.Background(), Request{Model: "gpt-5.3-codex"}, nil)
	if err == nil {
		t.Fatal("expected HTTP 401 error")
	}
	if strings.Contains(err.Error(), apiKey) || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("expected scrubbed HTTP 401 error, got: %v", err)
	}

	for _, tc := range []string{"failed", "error"} {
		client.HTTPClient = &http.Client{
			Transport: headerInjectorTransport{base: http.DefaultTransport, key: "x-test-case", val: tc},
		}
		_, err = client.Stream(context.Background(), Request{Model: "gpt-5.3-codex"}, nil)
		if err == nil {
			t.Fatalf("expected SSE %s error", tc)
		}
		if strings.Contains(err.Error(), apiKey) || !strings.Contains(err.Error(), "[REDACTED]") {
			t.Fatalf("expected scrubbed SSE %s error, got: %v", tc, err)
		}
	}
}

type headerInjectorTransport struct {
	base http.RoundTripper
	key  string
	val  string
}

func (t headerInjectorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set(t.key, t.val)
	return t.base.RoundTrip(clone)
}

func TestSessionAffinityHeadersAndPromptCacheKey(t *testing.T) {
	newCaptureServer := func(ssePayload string, headers *http.Header, body *map[string]any) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			*headers = r.Header.Clone()
			raw, _ := io.ReadAll(r.Body)
			if body != nil {
				if err := json.Unmarshal(raw, body); err != nil {
					t.Fatalf("unmarshal request: %v", err)
				}
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, ssePayload)
		}))
	}

	assertHeader := func(t *testing.T, h http.Header, key, want string) {
		t.Helper()
		if got := h.Get(key); got != want {
			t.Fatalf("header %q = %q, want %q", key, got, want)
		}
	}

	t.Run("openai_responses_default_affinity_and_cache_key", func(t *testing.T) {
		var hdrs http.Header
		var body map[string]any
		srv := newCaptureServer(
			`data: {"type":"response.completed","response":{"status":"completed"}}`+"\n\n",
			&hdrs,
			&body,
		)
		defer srv.Close()

		client := &OpenAIResponsesClient{APIKey: "sk-resp-123456", BaseURL: srv.URL}
		if _, err := client.Stream(context.Background(), Request{
			SessionID: "  sess-resp-1  ",
			Model:     "gpt-5.3-codex",
		}, nil); err != nil {
			t.Fatalf("Stream failed: %v", err)
		}

		if got := body["prompt_cache_key"]; got != "sess-resp-1" {
			t.Fatalf("prompt_cache_key = %v, want %q", got, "sess-resp-1")
		}
		assertHeader(t, hdrs, "X-Session-Affinity", "sess-resp-1")
		assertHeader(t, hdrs, "X-Client-Request-Id", "sess-resp-1")
		assertHeader(t, hdrs, "Session_id", "sess-resp-1")
		assertHeader(t, hdrs, "Authorization", "Bearer sk-resp-123456")
	})

	t.Run("openai_default_affinity", func(t *testing.T) {
		var hdrs http.Header
		srv := newCaptureServer("data: [DONE]\n\n", &hdrs, nil)
		defer srv.Close()

		client := &OpenAIClient{APIKey: "sk-oai-123456", BaseURL: srv.URL}
		if _, err := client.Stream(context.Background(), Request{
			SessionID: "sess-oai-1",
			Model:     "gpt-4o",
		}, nil); err != nil {
			t.Fatalf("Stream failed: %v", err)
		}

		assertHeader(t, hdrs, "X-Session-Affinity", "sess-oai-1")
		assertHeader(t, hdrs, "X-Client-Request-Id", "sess-oai-1")
		assertHeader(t, hdrs, "Session_id", "sess-oai-1")
		assertHeader(t, hdrs, "Authorization", "Bearer sk-oai-123456")
	})

	t.Run("anthropic_default_affinity_omits_session_id", func(t *testing.T) {
		var hdrs http.Header
		srv := newCaptureServer("event: message_stop\ndata: {}\n\n", &hdrs, nil)
		defer srv.Close()

		client := &AnthropicClient{APIKey: "sk-ant-123456", BaseURL: srv.URL}
		if _, err := client.Stream(context.Background(), Request{
			SessionID: "sess-ant-1",
			Model:     "claude-sonnet-4-5",
		}, nil); err != nil {
			t.Fatalf("Stream failed: %v", err)
		}

		assertHeader(t, hdrs, "X-Session-Affinity", "sess-ant-1")
		assertHeader(t, hdrs, "X-Client-Request-Id", "sess-ant-1")
		if _, hasSessionID := hdrs[http.CanonicalHeaderKey("session_id")]; hasSessionID {
			t.Fatalf("anthropic must not send session_id by default, got %v", hdrs[http.CanonicalHeaderKey("session_id")])
		}
		assertHeader(t, hdrs, "x-api-key", "sk-ant-123456")
	})

	t.Run("custom_headers_override_affinity_not_auth", func(t *testing.T) {
		var respHdrs http.Header
		respSrv := newCaptureServer(
			`data: {"type":"response.completed","response":{"status":"completed"}}`+"\n\n",
			&respHdrs,
			nil,
		)
		defer respSrv.Close()

		respClient := &OpenAIResponsesClient{
			APIKey:  "sk-resp-real",
			BaseURL: respSrv.URL,
			Headers: map[string]string{
				"x-session-affinity":  "custom-affinity",
				"X-Client-Request-Id": "custom-req-id",
				"session_id":          "custom-session",
				"authorization":       "Bearer evil-override",
			},
		}
		if _, err := respClient.Stream(context.Background(), Request{
			SessionID: "sess-default",
			Model:     "gpt-5.3-codex",
		}, nil); err != nil {
			t.Fatalf("OpenAIResponses Stream failed: %v", err)
		}
		assertHeader(t, respHdrs, "X-Session-Affinity", "custom-affinity")
		assertHeader(t, respHdrs, "X-Client-Request-Id", "custom-req-id")
		assertHeader(t, respHdrs, "Session_id", "custom-session")
		assertHeader(t, respHdrs, "Authorization", "Bearer sk-resp-real")

		var antHdrs http.Header
		antSrv := newCaptureServer("event: message_stop\ndata: {}\n\n", &antHdrs, nil)
		defer antSrv.Close()

		antClient := &AnthropicClient{
			APIKey:  "sk-ant-real",
			BaseURL: antSrv.URL,
			Headers: map[string]string{
				"X-Session-Affinity":  "ant-custom-affinity",
				"x-client-request-id": "ant-custom-req",
				"x-api-key":           "evil-ant-override",
			},
		}
		if _, err := antClient.Stream(context.Background(), Request{
			SessionID: "sess-default",
			Model:     "claude-sonnet-4-5",
		}, nil); err != nil {
			t.Fatalf("Anthropic Stream failed: %v", err)
		}
		assertHeader(t, antHdrs, "X-Session-Affinity", "ant-custom-affinity")
		assertHeader(t, antHdrs, "X-Client-Request-Id", "ant-custom-req")
		assertHeader(t, antHdrs, "x-api-key", "sk-ant-real")
	})

	t.Run("whitespace_session_id_omits_affinity_and_cache_key", func(t *testing.T) {
		var hdrs http.Header
		var body map[string]any
		srv := newCaptureServer(
			`data: {"type":"response.completed","response":{"status":"completed"}}`+"\n\n",
			&hdrs,
			&body,
		)
		defer srv.Close()

		client := &OpenAIResponsesClient{APIKey: "sk-resp-123456", BaseURL: srv.URL}
		if _, err := client.Stream(context.Background(), Request{
			SessionID: "   \t ",
			Model:     "gpt-5.3-codex",
		}, nil); err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		if _, ok := body["prompt_cache_key"]; ok {
			t.Fatalf("expected prompt_cache_key omitted, got %v", body["prompt_cache_key"])
		}
		for _, key := range []string{"X-Session-Affinity", "X-Client-Request-Id", "Session_id"} {
			if _, ok := hdrs[key]; ok {
				t.Fatalf("expected header %q omitted, got %v", key, hdrs[key])
			}
		}
	})
}

func TestOpenAIResponsesIncompleteWithToolCallsReportsMaxTokens(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_trunc","name":"run_code"}}`,
		``,
		`data: {"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_1","delta":"{\"intent\":\"partial\",\"code\":\"console.log("}`,
		``,
		`data: {"type":"response.incomplete","response":{"status":"incomplete","usage":{"input_tokens":50,"output_tokens":100}}}`,
		``,
	}, "\n")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse)
	}))
	defer srv.Close()

	client := &OpenAIResponsesClient{APIKey: "sk-resp-test", BaseURL: srv.URL}
	resp, err := client.Stream(context.Background(), Request{Model: "gpt-6.2-sol"}, nil)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if resp.StopReason != "max_tokens" {
		t.Fatalf("expected StopReason=max_tokens when incomplete even with tool calls, got %q", resp.StopReason)
	}
	if len(resp.Message.Blocks) != 1 || resp.Message.Blocks[0].Kind != BlockToolCall {
		t.Fatalf("expected 1 streamed BlockToolCall preserved, got %+v", resp.Message.Blocks)
	}
}

func TestAnthropicMergesAdjacentSameRoleMessages(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_stop\ndata: {}\n\n")
	}))
	defer srv.Close()

	client := &AnthropicClient{APIKey: "sk-ant-test", BaseURL: srv.URL}
	_, err := client.Stream(context.Background(), Request{
		Model: "claude-sonnet-4-5",
		Messages: []Message{
			{Role: RoleUser, Blocks: []Block{{Kind: BlockText, Text: "start"}}},
			{Role: RoleAssistant, Blocks: []Block{{Kind: BlockToolCall, ID: "t1", Name: "run_code", Input: json.RawMessage(`{"intent":"x","code":"y"}`)}}},
			{Role: RoleUser, Blocks: []Block{{Kind: BlockToolResult, ToolUseID: "t1", Text: "ok"}}},
			{Role: RoleUser, Blocks: []Block{{Kind: BlockText, Text: "steering note"}}},
			{Role: RoleUser, Blocks: nil},
		},
	}, nil)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}

	rawMsgs, ok := body["messages"].([]any)
	if !ok || len(rawMsgs) != 3 {
		t.Fatalf("expected 3 merged alternating messages, got %#v", body["messages"])
	}
	third, ok := rawMsgs[2].(map[string]any)
	if !ok || third["role"] != "user" {
		t.Fatalf("expected 3rd message role=user, got %#v", rawMsgs[2])
	}
	content, ok := third["content"].([]any)
	if !ok || len(content) != 2 {
		t.Fatalf("expected 2 merged content blocks (tool_result + text), got %#v", third["content"])
	}
}

func TestOpenAIResponsesReasoningEffort(t *testing.T) {
	withEffort := buildOpenAIResponsesRequest(Request{
		Model:           "codex/gpt-6.2-sol",
		ReasoningEffort: " medium ",
	})
	rawWith, err := json.Marshal(withEffort)
	if err != nil {
		t.Fatalf("marshal withEffort: %v", err)
	}
	if !strings.Contains(string(rawWith), `"reasoning":{"effort":"medium"}`) {
		t.Fatalf("expected reasoning effort in payload, got %s", rawWith)
	}

	withoutEffort := buildOpenAIResponsesRequest(Request{
		Model: "codex/gpt-6.2-sol",
	})
	rawWithout, err := json.Marshal(withoutEffort)
	if err != nil {
		t.Fatalf("marshal withoutEffort: %v", err)
	}
	if strings.Contains(string(rawWithout), `"reasoning"`) {
		t.Fatalf("expected reasoning omitted when empty, got %s", rawWithout)
	}
}

func TestUsagePromptTokens(t *testing.T) {
	var zero Usage
	if got := zero.PromptTokens(); got != 0 {
		t.Fatalf("Usage{}.PromptTokens() = %d, want 0", got)
	}

	usage := Usage{
		InputTokens:      120,
		OutputTokens:     45,
		CacheReadTokens:  800,
		CacheWriteTokens: 80,
	}
	if got := usage.PromptTokens(); got != 1000 {
		t.Fatalf("PromptTokens() = %d, want 1000", got)
	}

	usage.Add(Usage{InputTokens: 30, OutputTokens: 15, CacheReadTokens: 50, CacheWriteTokens: 20})
	if got := usage.PromptTokens(); got != 1100 {
		t.Fatalf("PromptTokens() after Add = %d, want 1100", got)
	}
}

func TestAnthropicExplicitCacheBreakpointsAndCap(t *testing.T) {
	t.Run("pinned_two_block_m0_plus_tail_yields_four_breakpoints", func(t *testing.T) {
		req := Request{
			Model:  "claude-sonnet-4-5",
			System: "You are concise.",
			Tools: []ToolDef{
				{Name: "run_code", Description: "run", Parameters: map[string]any{"type": "object"}},
				{Name: "edit_file", Description: "edit", Parameters: map[string]any{"type": "object"}},
			},
			Messages: []Message{
				{
					Role: RoleUser,
					Blocks: []Block{
						{Kind: BlockText, Text: "<session_env>cwd: /repo</session_env>", CacheBreakpoint: true},
						{Kind: BlockText, Text: "<context_checkpoint>folded history</context_checkpoint>", CacheBreakpoint: true},
					},
				},
				{
					Role:   RoleAssistant,
					Blocks: []Block{{Kind: BlockToolCall, ID: "call_1", Name: "run_code", Input: json.RawMessage(`{"code":"1"}`)}},
				},
				{
					Role:   RoleUser,
					Blocks: []Block{{Kind: BlockToolResult, ToolUseID: "call_1", Text: "ok"}},
				},
			},
		}

		raw, body := marshalAnthropicPayload(t, req)
		if count := countCacheControlMarkers(body); count != 4 {
			t.Fatalf("expected 4 cache_control markers, got %d in %s", count, raw)
		}

		sysList := body["system"].([]any)
		assertHasEphemeralCache(t, sysList[0], "system[0]")

		tools := body["tools"].([]any)
		for i := range tools {
			if _, has := tools[i].(map[string]any)["cache_control"]; has {
				t.Fatalf("tools[%d] should not have cache_control when a system breakpoint already covers it", i)
			}
		}

		msgs := body["messages"].([]any)
		if len(msgs) != 3 {
			t.Fatalf("expected 3 alternating messages, got %d: %s", len(msgs), raw)
		}

		firstContent := msgs[0].(map[string]any)["content"].([]any)
		if len(firstContent) != 2 {
			t.Fatalf("expected two m[0] blocks in messages[0].content, got %d blocks", len(firstContent))
		}
		assertHasEphemeralCache(t, firstContent[0], "messages[0].content[0] (session_env)")
		assertHasEphemeralCache(t, firstContent[1], "messages[0].content[1] (context_checkpoint)")

		secondContent := msgs[1].(map[string]any)["content"].([]any)
		if _, has := secondContent[0].(map[string]any)["cache_control"]; has {
			t.Fatal("messages[1].content[0] should not have cache_control")
		}

		thirdContent := msgs[2].(map[string]any)["content"].([]any)
		assertHasEphemeralCache(t, thirdContent[0], "messages[2].content[0] (live tail)")
	})

	t.Run("five_explicit_breakpoints_capped_at_four_total", func(t *testing.T) {
		fiveMarkedMessages := []Message{
			{Role: RoleUser, Blocks: []Block{{Kind: BlockText, Text: "b0", CacheBreakpoint: true}}},
			{Role: RoleAssistant, Blocks: []Block{{Kind: BlockText, Text: "b1", CacheBreakpoint: true}}},
			{Role: RoleUser, Blocks: []Block{{Kind: BlockText, Text: "b2", CacheBreakpoint: true}}},
			{Role: RoleAssistant, Blocks: []Block{{Kind: BlockText, Text: "b3", CacheBreakpoint: true}}},
			{Role: RoleUser, Blocks: []Block{{Kind: BlockText, Text: "b4", CacheBreakpoint: true}}},
		}

		rawWithPrefix, bodyWithPrefix := marshalAnthropicPayload(t, Request{
			Model:    "claude-sonnet-4-5",
			System:   "Static system prompt",
			Tools:    []ToolDef{{Name: "run_code", Parameters: map[string]any{"type": "object"}}},
			Messages: fiveMarkedMessages,
		})
		if count := countCacheControlMarkers(bodyWithPrefix); count != 4 {
			t.Fatalf("expected 4 total cache_control markers with system+tools, got %d in %s", count, rawWithPrefix)
		}
		if rawCount := strings.Count(rawWithPrefix, `"cache_control"`); rawCount != 4 {
			t.Fatalf("expected 4 raw cache_control occurrences, got %d in %s", rawCount, rawWithPrefix)
		}

		msgsWithPrefix := bodyWithPrefix["messages"].([]any)
		// system breakpoint (1) + two latest explicit message pins + rolling tail = 4.
		for idx := 0; idx <= 1; idx++ {
			midBlock := msgsWithPrefix[idx].(map[string]any)["content"].([]any)[0].(map[string]any)
			if _, has := midBlock["cache_control"]; has {
				t.Fatalf("messages[%d] should have cache_control cleared due to 4-breakpoint cap", idx)
			}
		}
		assertHasEphemeralCache(t, msgsWithPrefix[2].(map[string]any)["content"].([]any)[0], "messages[2] (latest explicit)")
		assertHasEphemeralCache(t, msgsWithPrefix[3].(map[string]any)["content"].([]any)[0], "messages[3] (latest explicit)")
		assertHasEphemeralCache(t, msgsWithPrefix[4].(map[string]any)["content"].([]any)[0], "messages[4] (rolling tail)")

		rawMessagesOnly, bodyMessagesOnly := marshalAnthropicPayload(t, Request{
			Model:    "claude-sonnet-4-5",
			Messages: fiveMarkedMessages,
		})
		if count := countCacheControlMarkers(bodyMessagesOnly); count != 4 {
			t.Fatalf("expected 4 total cache_control markers without system/tools, got %d in %s", count, rawMessagesOnly)
		}
		msgsOnly := bodyMessagesOnly["messages"].([]any)
		if _, has := msgsOnly[0].(map[string]any)["content"].([]any)[0].(map[string]any)["cache_control"]; has {
			t.Fatal("messages[0] should have cache_control cleared (latest-first drops earliest)")
		}
		for idx := 1; idx <= 3; idx++ {
			assertHasEphemeralCache(t, msgsOnly[idx].(map[string]any)["content"].([]any)[0], fmt.Sprintf("messages[%d] (latest explicit slot)", idx))
		}
		assertHasEphemeralCache(t, msgsOnly[4].(map[string]any)["content"].([]any)[0], "messages[4] (rolling tail)")
	})

	t.Run("single_marked_block_is_not_double_counted", func(t *testing.T) {
		raw, body := marshalAnthropicPayload(t, Request{
			Model:  "claude-sonnet-4-5",
			System: "Static",
			Tools:  []ToolDef{{Name: "run_code", Parameters: map[string]any{"type": "object"}}},
			Messages: []Message{
				{Role: RoleUser, Blocks: []Block{{Kind: BlockText, Text: "only block", CacheBreakpoint: true}}},
			},
		})
		if count := countCacheControlMarkers(body); count != 2 {
			t.Fatalf("expected 2 cache_control markers (system + single message block), got %d in %s", count, raw)
		}
	})
}

func marshalAnthropicPayload(t *testing.T, req Request) (string, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(buildAnthropicRequest(req))
	if err != nil {
		t.Fatalf("marshal anthropic request: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal anthropic request: %v", err)
	}
	return string(raw), body
}

func countCacheControlMarkers(node any) int {
	switch typed := node.(type) {
	case map[string]any:
		total := 0
		if _, has := typed["cache_control"]; has {
			total++
		}
		for _, child := range typed {
			total += countCacheControlMarkers(child)
		}
		return total
	case []any:
		total := 0
		for _, item := range typed {
			total += countCacheControlMarkers(item)
		}
		return total
	default:
		return 0
	}
}

func TestImageBlockSerialization(t *testing.T) {
	img := ImageBlock("  image/png  ", "  iVBORw0KGgo=  ")
	if img.Kind != BlockImage || img.MediaType != "image/png" || img.Data != "iVBORw0KGgo=" {
		t.Fatalf("ImageBlock = %+v, want trimmed BlockImage", img)
	}
	invalidImg := Block{Kind: BlockImage, MediaType: "image/png", Data: ""}

	t.Run("anthropic_image_and_skip_invalid", func(t *testing.T) {
		raw, body := marshalAnthropicPayload(t, Request{
			Model: "claude-sonnet-4-5",
			Messages: []Message{
				{
					Role: RoleUser,
					Blocks: []Block{
						{Kind: BlockText, Text: "describe"},
						img,
						invalidImg,
					},
				},
			},
		})
		msgs := body["messages"].([]any)
		content := msgs[0].(map[string]any)["content"].([]any)
		if len(content) != 2 {
			t.Fatalf("expected 2 blocks (text + valid image), got %d in %s", len(content), raw)
		}
		imgNode := content[1].(map[string]any)
		if imgNode["type"] != "image" {
			t.Fatalf("expected type=image, got %v", imgNode["type"])
		}
		src := imgNode["source"].(map[string]any)
		if src["type"] != "base64" || src["media_type"] != "image/png" || src["data"] != "iVBORw0KGgo=" {
			t.Fatalf("unexpected anthropic image source: %+v", src)
		}
		assertHasEphemeralCache(t, imgNode, "anthropic image tail")
	})

	t.Run("openai_chat_text_only_plain_string_vs_multimodal_array", func(t *testing.T) {
		textOnly := buildOpenAIRequest(Request{
			Model: "gpt-4o",
			Messages: []Message{
				{Role: RoleUser, Blocks: []Block{{Kind: BlockText, Text: "plain text"}, invalidImg}},
			},
		})
		rawTextOnly, err := json.Marshal(textOnly)
		if err != nil {
			t.Fatalf("marshal text-only openai req: %v", err)
		}
		var textBody map[string]any
		if err := json.Unmarshal(rawTextOnly, &textBody); err != nil {
			t.Fatalf("unmarshal text-only openai req: %v", err)
		}
		textMsg := textBody["messages"].([]any)[0].(map[string]any)
		if contentStr, ok := textMsg["content"].(string); !ok || contentStr != "plain text" {
			t.Fatalf("expected plain string content for text-only message, got %T %#v", textMsg["content"], textMsg["content"])
		}

		multimodal := buildOpenAIRequest(Request{
			Model: "gpt-4o",
			Messages: []Message{
				{
					Role: RoleUser,
					Blocks: []Block{
						{Kind: BlockToolResult, ToolUseID: "call_1", Text: "ok"},
						{Kind: BlockText, Text: "analyze "},
						{Kind: BlockText, Text: "this"},
						img,
						invalidImg,
					},
				},
				{
					Role:   RoleUser,
					Blocks: []Block{{Kind: BlockText, Text: ""}, ImageBlock("image/jpeg", "/9j/4AAQ")},
				},
			},
		})
		rawMM, err := json.Marshal(multimodal)
		if err != nil {
			t.Fatalf("marshal multimodal openai req: %v", err)
		}
		var mmBody map[string]any
		if err := json.Unmarshal(rawMM, &mmBody); err != nil {
			t.Fatalf("unmarshal multimodal openai req: %v", err)
		}
		msgs := mmBody["messages"].([]any)
		if len(msgs) != 3 {
			t.Fatalf("expected 3 messages (tool, user mm, user image-only), got %d: %s", len(msgs), rawMM)
		}
		if msgs[0].(map[string]any)["role"] != "tool" || msgs[0].(map[string]any)["content"] != "ok" {
			t.Fatalf("unexpected tool message: %v", msgs[0])
		}
		parts := msgs[1].(map[string]any)["content"].([]any)
		if len(parts) != 2 {
			t.Fatalf("expected 2 content parts (text + image_url), got %v", parts)
		}
		if parts[0].(map[string]any)["type"] != "text" || parts[0].(map[string]any)["text"] != "analyze this" {
			t.Fatalf("unexpected text part: %v", parts[0])
		}
		imgPart := parts[1].(map[string]any)
		if imgPart["type"] != "image_url" || imgPart["image_url"].(map[string]any)["url"] != "data:image/png;base64,iVBORw0KGgo=" {
			t.Fatalf("unexpected image_url part: %v", imgPart)
		}
		imgOnlyParts := msgs[2].(map[string]any)["content"].([]any)
		if len(imgOnlyParts) != 1 || imgOnlyParts[0].(map[string]any)["type"] != "image_url" {
			t.Fatalf("expected image-only message to omit empty text part, got %v", imgOnlyParts)
		}
	})

	t.Run("openai_responses_input_image", func(t *testing.T) {
		req := buildOpenAIResponsesRequest(Request{
			Model: "gpt-5.3-codex",
			Messages: []Message{
				{
					Role: RoleUser,
					Blocks: []Block{
						{Kind: BlockText, Text: "inspect image"},
						img,
						invalidImg,
					},
				},
				{
					Role:   RoleUser,
					Blocks: []Block{{Kind: BlockText, Text: ""}, ImageBlock("image/webp", "UklGRg==")},
				},
			},
		})
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatalf("marshal responses req: %v", err)
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("unmarshal responses req: %v", err)
		}
		input := body["input"].([]any)
		if len(input) != 2 {
			t.Fatalf("expected 2 input items, got %d: %s", len(input), raw)
		}
		c0 := input[0].(map[string]any)["content"].([]any)
		if len(c0) != 2 {
			t.Fatalf("expected 2 parts in input[0], got %v", c0)
		}
		if c0[0].(map[string]any)["type"] != "input_text" || c0[0].(map[string]any)["text"] != "inspect image" {
			t.Fatalf("unexpected c0[0]: %v", c0[0])
		}
		if c0[1].(map[string]any)["type"] != "input_image" || c0[1].(map[string]any)["image_url"] != "data:image/png;base64,iVBORw0KGgo=" {
			t.Fatalf("unexpected c0[1]: %v", c0[1])
		}
		if _, hasText := c0[1].(map[string]any)["text"]; hasText {
			t.Fatalf("input_image must omit text field, got %v", c0[1])
		}
		c1 := input[1].(map[string]any)["content"].([]any)
		if len(c1) != 1 || c1[0].(map[string]any)["type"] != "input_image" || c1[0].(map[string]any)["image_url"] != "data:image/webp;base64,UklGRg==" {
			t.Fatalf("expected image-only responses item without empty input_text, got %v", c1)
		}
	})
}

func TestToolSchemaIntentIsSerializedFirst(t *testing.T) {
	schema := map[string]any{
		"required":             []any{"intent", "code"},
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"code":   map[string]any{"type": "string"},
			"intent": map[string]any{"type": "string"},
		},
	}
	tool := ToolDef{Name: "run_code", Description: "run code", Parameters: schema}
	assertIntentBefore := func(t *testing.T, raw []byte, key string) {
		t.Helper()
		needle := `"properties":{"intent":`
		if !bytes.Contains(raw, []byte(needle)) {
			t.Fatalf("%s schema did not place intent first: %s", key, raw)
		}
	}

	raw, err := json.Marshal(tool)
	if err != nil {
		t.Fatal(err)
	}
	assertIntentBefore(t, raw, "tool")

	for name, raw := range map[string][]byte{
		"anthropic": mustMarshal(t, buildAnthropicRequest(Request{Tools: []ToolDef{tool}})),
		"openai":    mustMarshal(t, buildOpenAIRequest(Request{Tools: []ToolDef{tool}})),
		"responses": mustMarshal(t, buildOpenAIResponsesRequest(Request{Tools: []ToolDef{tool}})),
	} {
		assertIntentBefore(t, raw, name)
	}
}

func mustMarshal(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestAnthropicMessageDeltaOverridesEstimatedUsage(t *testing.T) {
	state := newAnthropicStreamState(nil)

	// Gateway-translated message_start: estimated input, no cache reads.
	if err := state.consumeEvent(sseEvent{
		Event: "message_start",
		Data:  `{"type":"message_start","message":{"usage":{"input_tokens":65513,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":1}}}`,
	}); err != nil {
		t.Fatalf("message_start: %v", err)
	}

	// Final real usage arrives in message_delta.
	if err := state.consumeEvent(sseEvent{
		Event: "message_delta",
		Data:  `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":486,"cache_read_input_tokens":90752,"cache_creation_input_tokens":120,"output_tokens":15}}`,
	}); err != nil {
		t.Fatalf("message_delta: %v", err)
	}

	resp := state.finalize()
	want := Usage{InputTokens: 486, OutputTokens: 15, CacheReadTokens: 90752, CacheWriteTokens: 120}
	if resp.Usage != want {
		t.Fatalf("Usage = %+v, want %+v", resp.Usage, want)
	}
}

func TestAnthropicMessageDeltaPreservesInputUsageWhenOmitted(t *testing.T) {
	state := newAnthropicStreamState(nil)

	if err := state.consumeEvent(sseEvent{
		Event: "message_start",
		Data:  `{"type":"message_start","message":{"usage":{"input_tokens":120,"cache_read_input_tokens":800,"cache_creation_input_tokens":80,"output_tokens":1}}}`,
	}); err != nil {
		t.Fatalf("message_start: %v", err)
	}

	// Standard Anthropic message_delta only carries output_tokens.
	if err := state.consumeEvent(sseEvent{
		Event: "message_delta",
		Data:  `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":15}}`,
	}); err != nil {
		t.Fatalf("message_delta: %v", err)
	}

	resp := state.finalize()
	want := Usage{InputTokens: 120, OutputTokens: 15, CacheReadTokens: 800, CacheWriteTokens: 80}
	if resp.Usage != want {
		t.Fatalf("Usage = %+v, want %+v", resp.Usage, want)
	}
}

func TestAnthropicMessageDeltaZeroOutputTokensKeepsPriorValue(t *testing.T) {
	state := newAnthropicStreamState(nil)

	if err := state.consumeEvent(sseEvent{
		Event: "message_start",
		Data:  `{"type":"message_start","message":{"usage":{"input_tokens":10,"output_tokens":7}}}`,
	}); err != nil {
		t.Fatalf("message_start: %v", err)
	}
	if err := state.consumeEvent(sseEvent{
		Event: "message_delta",
		Data:  `{"type":"message_delta","delta":{},"usage":{"output_tokens":0}}`,
	}); err != nil {
		t.Fatalf("message_delta: %v", err)
	}

	if got := state.finalize().Usage.OutputTokens; got != 7 {
		t.Fatalf("OutputTokens = %d, want 7 (0 must not wipe prior positive value)", got)
	}
}
