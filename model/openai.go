package model

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"hydrion/internal/scrub"
)

const defaultOpenAIBaseURL = "https://api.openai.com/v1"

var _ Client = (*OpenAIClient)(nil)

// OpenAIClient streams turns against an OpenAI-compatible Chat Completions API.
type OpenAIClient struct {
	APIKey            string
	BaseURL           string
	Headers           map[string]string
	HTTPClient        *http.Client
	StreamIdleTimeout time.Duration
}

// Provider returns the provider identifier ("openai").
func (c *OpenAIClient) Provider() string {
	return "openai"
}

// Stream sends a streaming Chat Completions request and returns the finalized
// assistant message, normalized stop reason, and token usage.
func (c *OpenAIClient) Stream(ctx context.Context, req Request, onEvent func(StreamEvent)) (Response, error) {
	payload := buildOpenAIRequest(req)
	required := map[string]string{
		"content-type": "application/json",
		"accept":       "text/event-stream",
	}
	if c.APIKey != "" {
		required["Authorization"] = "Bearer " + c.APIKey
	}
	headers := mergeRequestHeaders(req.SessionID, true, c.Headers, required)

	resp, err := openSSEStream(ctx, c.HTTPClient, resolveOpenAIEndpoint(c.BaseURL), headers, payload)
	if err != nil {
		return Response{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	state := newOpenAIStreamState(onEvent)
	if err := readSSEBody(ctx, resp.Body, resolveStreamIdleTimeout(c.StreamIdleTimeout), state.consumeEvent); err != nil {
		return Response{}, err
	}
	return state.finalize(), nil
}

func resolveOpenAIEndpoint(baseURL string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = defaultOpenAIBaseURL
	}
	if strings.HasSuffix(base, "/chat/completions") {
		return base
	}
	return base + "/chat/completions"
}

type openAIStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type openAIToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type openAITool struct {
	Type     string             `json:"type"`
	Function openAIToolFunction `json:"function"`
}

type openAIToolCallFunc struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type openAIToolCall struct {
	ID       string             `json:"id"`
	Type     string             `json:"type"`
	Function openAIToolCallFunc `json:"function"`
}

type openAIMessage struct {
	Role             string           `json:"role"`
	Content          string           `json:"content,omitempty"`
	ReasoningContent string           `json:"reasoning_content,omitempty"`
	ToolCallID       string           `json:"tool_call_id,omitempty"`
	ToolCalls        []openAIToolCall `json:"tool_calls,omitempty"`
}

type openAIRequest struct {
	Model           string              `json:"model"`
	Messages        []openAIMessage     `json:"messages"`
	Tools           []openAITool        `json:"tools,omitempty"`
	Stream          bool                `json:"stream"`
	StreamOptions   openAIStreamOptions `json:"stream_options"`
	MaxTokens       int                 `json:"max_tokens,omitempty"`
	ReasoningEffort string              `json:"reasoning_effort,omitempty"`
}

func buildOpenAIRequest(req Request) openAIRequest {
	out := openAIRequest{
		Model:           req.Model,
		Messages:        convertOpenAIMessages(req.System, req.Messages),
		Stream:          true,
		StreamOptions:   openAIStreamOptions{IncludeUsage: true},
		MaxTokens:       req.MaxTokens,
		ReasoningEffort: strings.TrimSpace(req.ReasoningEffort),
	}

	if len(req.Tools) > 0 {
		out.Tools = make([]openAITool, len(req.Tools))
		for i, t := range req.Tools {
			params := t.Parameters
			if params == nil {
				params = map[string]any{}
			}
			out.Tools[i] = openAITool{
				Type: "function",
				Function: openAIToolFunction{
					Name:        t.Name,
					Description: t.Description,
					Parameters:  params,
				},
			}
		}
	}
	return out
}

func convertOpenAIMessages(system string, msgs []Message) []openAIMessage {
	out := make([]openAIMessage, 0, len(msgs)+1)
	if system != "" {
		out = append(out, openAIMessage{Role: "system", Content: system})
	}
	for _, msg := range msgs {
		switch msg.Role {
		case RoleAssistant:
			out = append(out, convertOpenAIAssistant(msg.Blocks))
		default:
			out = append(out, convertOpenAIUser(msg.Blocks)...)
		}
	}
	return out
}

func convertOpenAIUser(blocks []Block) []openAIMessage {
	var out []openAIMessage
	var text strings.Builder
	hasTextBlock := false

	flushText := func() {
		if !hasTextBlock {
			return
		}
		out = append(out, openAIMessage{Role: "user", Content: text.String()})
		text.Reset()
		hasTextBlock = false
	}

	for _, b := range blocks {
		switch b.Kind {
		case BlockToolResult:
			flushText()
			out = append(out, openAIMessage{
				Role:       "tool",
				ToolCallID: b.ToolUseID,
				Content:    b.Text,
			})
		case BlockThinking:
			continue
		default:
			text.WriteString(b.Text)
			hasTextBlock = true
		}
	}
	flushText()
	return out
}

func convertOpenAIAssistant(blocks []Block) openAIMessage {
	var text strings.Builder
	var thinkingParts []string
	var toolCalls []openAIToolCall
	for _, b := range blocks {
		switch b.Kind {
		case BlockToolCall:
			toolCalls = append(toolCalls, openAIToolCall{
				ID:   b.ID,
				Type: "function",
				Function: openAIToolCallFunc{
					Name:      b.Name,
					Arguments: string(rawJSONOrEmptyObj(b.Input)),
				},
			})
		case BlockThinking:
			if !b.Redacted && b.Text != "" {
				thinkingParts = append(thinkingParts, b.Text)
			}
		case BlockText, "":
			text.WriteString(b.Text)
		}
	}
	return openAIMessage{
		Role:             "assistant",
		Content:          text.String(),
		ReasoningContent: strings.Join(thinkingParts, "\n"),
		ToolCalls:        toolCalls,
	}
}

type openAIPendingToolCall struct {
	id   string
	name string
	args strings.Builder
}

type openAIStreamState struct {
	onEvent    func(StreamEvent)
	done       bool
	thinking   strings.Builder
	text       strings.Builder
	toolCalls  map[int]*openAIPendingToolCall
	stopReason string
	usage      Usage
}

func newOpenAIStreamState(onEvent func(StreamEvent)) *openAIStreamState {
	return &openAIStreamState{
		onEvent:   onEvent,
		toolCalls: make(map[int]*openAIPendingToolCall),
	}
}

type openAIChoiceDelta struct {
	Content          string `json:"content"`
	ReasoningContent string `json:"reasoning_content"`
	Reasoning        string `json:"reasoning"`
	ToolCalls        []struct {
		Index    int    `json:"index"`
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

type openAIUsage struct {
	PromptTokens        int64 `json:"prompt_tokens"`
	CompletionTokens    int64 `json:"completion_tokens"`
	PromptCacheHitToken int64 `json:"prompt_cache_hit_tokens"`
	PromptTokensDetails struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func (s *openAIStreamState) consumeEvent(ev sseEvent) error {
	if s.done || ev.Data == "" {
		return nil
	}
	if ev.Data == "[DONE]" {
		s.done = true
		return nil
	}

	var chunk struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
		Choices []struct {
			Delta        openAIChoiceDelta `json:"delta"`
			FinishReason string            `json:"finish_reason"`
		} `json:"choices"`
		Usage *openAIUsage `json:"usage"`
	}
	if err := json.Unmarshal([]byte(ev.Data), &chunk); err != nil {
		return fmt.Errorf("decode openai chunk: %w", err)
	}
	if chunk.Error != nil {
		return fmt.Errorf("openai stream error: %s", scrub.ScrubText(chunk.Error.Message))
	}

	if len(chunk.Choices) > 0 {
		s.applyChoice(chunk.Choices[0].Delta, chunk.Choices[0].FinishReason)
	}
	if chunk.Usage != nil {
		s.applyUsage(chunk.Usage)
	}
	return nil
}

func (s *openAIStreamState) applyChoice(delta openAIChoiceDelta, finishReason string) {
	if reasoning := firstNonEmpty(delta.ReasoningContent, delta.Reasoning); reasoning != "" {
		s.thinking.WriteString(reasoning)
		if s.onEvent != nil {
			s.onEvent(StreamEvent{Kind: StreamThinkingDelta, Text: reasoning})
		}
	}
	if delta.Content != "" {
		s.text.WriteString(delta.Content)
		if s.onEvent != nil {
			s.onEvent(StreamEvent{Kind: StreamTextDelta, Text: delta.Content})
		}
	}
	for _, tc := range delta.ToolCalls {
		entry := s.ensureToolCall(tc.Index)
		if tc.ID != "" {
			entry.id = tc.ID
		}
		if tc.Function.Name != "" {
			entry.name = tc.Function.Name
		}
		if tc.Function.Arguments != "" {
			entry.args.WriteString(tc.Function.Arguments)
		}
	}
	if finishReason != "" {
		s.stopReason = mapOpenAIFinishReason(finishReason)
	}
}

func (s *openAIStreamState) ensureToolCall(index int) *openAIPendingToolCall {
	if entry, ok := s.toolCalls[index]; ok {
		return entry
	}
	entry := &openAIPendingToolCall{}
	s.toolCalls[index] = entry
	return entry
}

func (s *openAIStreamState) applyUsage(u *openAIUsage) {
	cached := u.PromptTokensDetails.CachedTokens
	if cached == 0 && u.PromptCacheHitToken > 0 {
		cached = u.PromptCacheHitToken
	}
	s.usage = Usage{
		InputTokens:     max(0, u.PromptTokens-cached),
		OutputTokens:    u.CompletionTokens,
		CacheReadTokens: cached,
	}
}

func mapOpenAIFinishReason(reason string) string {
	switch reason {
	case "tool_calls":
		return "tool_use"
	case "stop":
		return "end_turn"
	case "length":
		return "max_tokens"
	default:
		return reason
	}
}

func (s *openAIStreamState) finalize() Response {
	var blocks []Block
	if s.thinking.Len() > 0 {
		blocks = append(blocks, Block{
			Kind: BlockThinking,
			Text: s.thinking.String(),
		})
	}
	if s.text.Len() > 0 {
		blocks = append(blocks, Block{
			Kind: BlockText,
			Text: s.text.String(),
		})
	}

	if len(s.toolCalls) > 0 {
		indices := make([]int, 0, len(s.toolCalls))
		for idx := range s.toolCalls {
			indices = append(indices, idx)
		}
		slices.Sort(indices)

		for _, idx := range indices {
			tc := s.toolCalls[idx]
			raw := strings.TrimSpace(tc.args.String())
			if raw == "" {
				raw = "{}"
			}
			blocks = append(blocks, Block{
				Kind:  BlockToolCall,
				ID:    tc.id,
				Name:  tc.name,
				Input: json.RawMessage(raw),
			})
		}
	}

	return Response{
		Message: Message{
			Role:   RoleAssistant,
			Blocks: blocks,
		},
		StopReason: s.stopReason,
		Usage:      s.usage,
	}
}
