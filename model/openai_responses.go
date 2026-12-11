package model

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"hyperion/internal/scrub"
)

const defaultOpenAIResponsesBaseURL = "https://api.openai.com/v1"

var _ Client = (*OpenAIResponsesClient)(nil)

// OpenAIResponsesClient streams turns against the OpenAI Responses API.
type OpenAIResponsesClient struct {
	APIKey            string
	BaseURL           string
	Headers           map[string]string
	HTTPClient        *http.Client
	FirstByteTimeout  time.Duration
	StreamIdleTimeout time.Duration
}

// Provider returns the provider identifier ("openai-responses").
func (c *OpenAIResponsesClient) Provider() string {
	return "openai-responses"
}

// Stream sends a streaming Responses API request and returns the finalized
// assistant message, normalized stop reason, and token usage.
func (c *OpenAIResponsesClient) Stream(ctx context.Context, req Request, onEvent func(StreamEvent)) (Response, error) {
	payload := buildOpenAIResponsesRequest(req)
	required := map[string]string{
		"content-type": "application/json",
		"accept":       "text/event-stream",
	}
	if c.APIKey != "" {
		required["Authorization"] = "Bearer " + c.APIKey
	}
	headers := mergeRequestHeaders(req.SessionID, true, c.Headers, required)

	firstByteTimeout := resolveFirstByteTimeout(c.FirstByteTimeout)
	started := time.Now()
	resp, err := openSSEStream(ctx, c.HTTPClient, resolveOpenAIResponsesEndpoint(c.BaseURL), headers, payload, firstByteTimeout)
	if err != nil {
		return Response{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	remainingFirstByte := firstByteTimeout
	if firstByteTimeout > 0 {
		remainingFirstByte -= time.Since(started)
		if remainingFirstByte <= 0 {
			return Response{}, &streamTransportError{
				msg:   fmt.Sprintf("sse first byte timeout (%s) waiting for data event", firstByteTimeout),
				cause: ErrFirstByteTimeout,
			}
		}
	}

	state := newResponsesStreamState(onEvent)
	if err := readSSEBody(ctx, resp.Body, resolveStreamIdleTimeout(c.StreamIdleTimeout), state.consumeEvent, remainingFirstByte); err != nil {
		return Response{}, err
	}
	return state.finalize(), nil
}

func resolveOpenAIResponsesEndpoint(baseURL string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = defaultOpenAIResponsesBaseURL
	}
	if strings.HasSuffix(base, "/responses") {
		return base
	}
	return base + "/responses"
}

type responsesTool struct {
	Type        string `json:"type"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters"`
}

type responsesContentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
}

type responsesMessageItem struct {
	Type    string                 `json:"type"`
	Role    string                 `json:"role"`
	Content []responsesContentPart `json:"content"`
}

type responsesFunctionCallItem struct {
	Type      string `json:"type"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type responsesFunctionCallOutputItem struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Output string `json:"output"`
}

type responsesReasoning struct {
	Effort string `json:"effort"`
}

type openAIResponsesRequest struct {
	Model           string              `json:"model"`
	Instructions    string              `json:"instructions,omitempty"`
	Input           []any               `json:"input"`
	Tools           []responsesTool     `json:"tools,omitempty"`
	PromptCacheKey  string              `json:"prompt_cache_key,omitempty"`
	Reasoning       *responsesReasoning `json:"reasoning,omitempty"`
	Stream          bool                `json:"stream"`
	Store           bool                `json:"store"`
	MaxOutputTokens int                 `json:"max_output_tokens,omitempty"`
}

func buildOpenAIResponsesRequest(req Request) openAIResponsesRequest {
	out := openAIResponsesRequest{
		Model:          req.Model,
		Instructions:   req.System,
		Input:          convertResponsesInput(req.Messages),
		Tools:          convertResponsesTools(req.Tools),
		PromptCacheKey: strings.TrimSpace(req.SessionID),
		Stream:         true,
		Store:          false,
	}
	if effort := strings.TrimSpace(req.ReasoningEffort); effort != "" {
		out.Reasoning = &responsesReasoning{Effort: effort}
	}
	if req.MaxTokens > 0 {
		out.MaxOutputTokens = req.MaxTokens
	}
	return out
}

func convertResponsesTools(tools []ToolDef) []responsesTool {
	if len(tools) == 0 {
		return nil
	}
	out := make([]responsesTool, len(tools))
	for i, t := range tools {
		out[i] = responsesTool{
			Type:        "function",
			Name:        t.Name,
			Description: t.Description,
			Parameters:  OrderedToolParameters(t.Parameters),
		}
	}
	return out
}

func convertResponsesInput(msgs []Message) []any {
	out := make([]any, 0, len(msgs))
	for _, msg := range msgs {
		switch msg.Role {
		case RoleAssistant:
			out = append(out, convertResponsesAssistant(msg.Blocks)...)
		default:
			out = append(out, convertResponsesUser(msg.Blocks)...)
		}
	}
	return out
}

func convertResponsesUser(blocks []Block) []any {
	var out []any
	var seg []Block

	flushSeg := func() {
		if len(seg) == 0 {
			return
		}
		if parts := buildResponsesUserParts(seg); len(parts) > 0 {
			out = append(out, responsesMessageItem{
				Type:    "message",
				Role:    "user",
				Content: parts,
			})
		}
		seg = nil
	}

	for _, b := range blocks {
		switch b.Kind {
		case BlockToolResult:
			flushSeg()
			out = append(out, responsesFunctionCallOutputItem{
				Type:   "function_call_output",
				CallID: b.ToolUseID,
				Output: b.Text,
			})
		case BlockThinking:
			continue
		case BlockImage:
			if isValidImageBlock(b) {
				seg = append(seg, b)
			}
		default:
			seg = append(seg, b)
		}
	}
	flushSeg()
	return out
}

func buildResponsesUserParts(blocks []Block) []responsesContentPart {
	hasImage := slices.ContainsFunc(blocks, isValidImageBlock)
	parts := make([]responsesContentPart, 0, len(blocks))
	for _, b := range blocks {
		if isValidImageBlock(b) {
			parts = append(parts, responsesContentPart{
				Type:     "input_image",
				ImageURL: imageDataURL(b),
			})
			continue
		}
		if hasImage && b.Text == "" {
			continue
		}
		parts = append(parts, responsesContentPart{
			Type: "input_text",
			Text: b.Text,
		})
	}
	return parts
}

func convertResponsesAssistant(blocks []Block) []any {
	var out []any
	var text strings.Builder
	var calls []any

	for _, b := range blocks {
		switch b.Kind {
		case BlockToolCall:
			calls = append(calls, responsesFunctionCallItem{
				Type:      "function_call",
				CallID:    b.ID,
				Name:      b.Name,
				Arguments: string(rawJSONOrEmptyObj(b.Input)),
			})
		case BlockThinking:
			continue
		case BlockText, "":
			text.WriteString(b.Text)
		}
	}

	if text.Len() > 0 {
		out = append(out, responsesMessageItem{
			Type:    "message",
			Role:    "assistant",
			Content: []responsesContentPart{{Type: "output_text", Text: text.String()}},
		})
	}
	return append(out, calls...)
}

type responsesPendingCall struct {
	callID string
	name   string
	args   strings.Builder
}

type responsesStreamState struct {
	onEvent          func(StreamEvent)
	thinking         strings.Builder
	sawThinkingDelta bool
	text             strings.Builder
	sawTextDelta     bool
	calls            map[int]*responsesPendingCall
	itemIndex        map[string]int
	status           string
	usage            Usage
}

func newResponsesStreamState(onEvent func(StreamEvent)) *responsesStreamState {
	return &responsesStreamState{
		onEvent:   onEvent,
		calls:     make(map[int]*responsesPendingCall),
		itemIndex: make(map[string]int),
	}
}

func (s *responsesStreamState) consumeEvent(ev sseEvent) error {
	if ev.Data == "" || ev.Data == "[DONE]" {
		return nil
	}

	var envelope struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal([]byte(ev.Data), &envelope); err != nil {
		return fmt.Errorf("decode openai responses event: %w", err)
	}
	eventType := firstNonEmpty(envelope.Type, ev.Event)

	switch eventType {
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		return s.onThinkingDelta(ev.Data)
	case "response.output_text.delta":
		return s.onTextDelta(ev.Data)
	case "response.output_item.added":
		return s.onOutputItemAdded(ev.Data)
	case "response.function_call_arguments.delta":
		return s.onFunctionArgsDelta(ev.Data)
	case "response.function_call_arguments.done":
		return s.onFunctionArgsDone(ev.Data)
	case "response.output_item.done":
		return s.onOutputItemDone(ev.Data)
	case "response.completed", "response.incomplete":
		return s.onResponseDone(ev.Data)
	case "response.failed", "error":
		return parseResponsesStreamError(ev.Data)
	default:
		return nil
	}
}

func (s *responsesStreamState) onThinkingDelta(rawJSON string) error {
	var ev struct {
		Delta string `json:"delta"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &ev); err != nil {
		return fmt.Errorf("decode response reasoning delta: %w", err)
	}
	if ev.Delta == "" {
		return nil
	}
	s.sawThinkingDelta = true
	s.thinking.WriteString(ev.Delta)
	if s.onEvent != nil {
		s.onEvent(StreamEvent{Kind: StreamThinkingDelta, Text: ev.Delta})
	}
	return nil
}

func (s *responsesStreamState) onTextDelta(rawJSON string) error {
	var ev struct {
		Delta string `json:"delta"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &ev); err != nil {
		return fmt.Errorf("decode response.output_text.delta: %w", err)
	}
	if ev.Delta == "" {
		return nil
	}
	s.sawTextDelta = true
	s.text.WriteString(ev.Delta)
	if s.onEvent != nil {
		s.onEvent(StreamEvent{Kind: StreamTextDelta, Text: ev.Delta})
	}
	return nil
}

type responsesStreamItem struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	Summary   []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"summary"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

func (s *responsesStreamState) onOutputItemAdded(rawJSON string) error {
	var ev struct {
		OutputIndex *int                `json:"output_index"`
		Item        responsesStreamItem `json:"item"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &ev); err != nil {
		return fmt.Errorf("decode response.output_item.added: %w", err)
	}
	if ev.Item.Type != "function_call" {
		return nil
	}

	call := s.ensureCall(s.resolveCallIndex(ev.OutputIndex, ev.Item.ID))
	applyResponsesCallMeta(call, ev.Item)
	if ev.Item.Arguments != "" {
		call.args.WriteString(ev.Item.Arguments)
	}
	return nil
}

func (s *responsesStreamState) onFunctionArgsDelta(rawJSON string) error {
	var ev struct {
		OutputIndex *int   `json:"output_index"`
		ItemID      string `json:"item_id"`
		Delta       string `json:"delta"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &ev); err != nil {
		return fmt.Errorf("decode response.function_call_arguments.delta: %w", err)
	}
	call := s.ensureCall(s.resolveCallIndex(ev.OutputIndex, ev.ItemID))
	if ev.Delta != "" {
		call.args.WriteString(ev.Delta)
	}
	return nil
}

func (s *responsesStreamState) onFunctionArgsDone(rawJSON string) error {
	var ev struct {
		OutputIndex *int   `json:"output_index"`
		ItemID      string `json:"item_id"`
		Name        string `json:"name"`
		Arguments   string `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &ev); err != nil {
		return fmt.Errorf("decode response.function_call_arguments.done: %w", err)
	}
	call := s.ensureCall(s.resolveCallIndex(ev.OutputIndex, ev.ItemID))
	if call.name == "" && ev.Name != "" {
		call.name = ev.Name
	}
	if ev.Arguments != "" {
		call.args.Reset()
		call.args.WriteString(ev.Arguments)
	}
	return nil
}

func (s *responsesStreamState) onOutputItemDone(rawJSON string) error {
	var ev struct {
		OutputIndex *int                `json:"output_index"`
		Item        responsesStreamItem `json:"item"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &ev); err != nil {
		return fmt.Errorf("decode response.output_item.done: %w", err)
	}

	switch ev.Item.Type {
	case "function_call":
		call := s.ensureCall(s.resolveCallIndex(ev.OutputIndex, ev.Item.ID))
		applyResponsesCallMeta(call, ev.Item)
		if ev.Item.Arguments != "" {
			call.args.Reset()
			call.args.WriteString(ev.Item.Arguments)
		}
	case "message":
		if s.sawTextDelta {
			return nil
		}
		for _, part := range ev.Item.Content {
			if part.Type == "output_text" && part.Text != "" {
				s.text.WriteString(part.Text)
			}
		}
	case "reasoning":
		if s.sawThinkingDelta {
			return nil
		}
		for _, part := range ev.Item.Summary {
			if (part.Type == "" || part.Type == "summary_text") && part.Text != "" {
				if s.thinking.Len() > 0 {
					s.thinking.WriteByte('\n')
				}
				s.thinking.WriteString(part.Text)
			}
		}
		if s.thinking.Len() == 0 {
			for _, part := range ev.Item.Content {
				if part.Type == "reasoning_text" && part.Text != "" {
					if s.thinking.Len() > 0 {
						s.thinking.WriteByte('\n')
					}
					s.thinking.WriteString(part.Text)
				}
			}
		}
	}
	return nil
}

// resolveCallIndex resolves the target output_index, preferring an explicit
// item_id mapping when output_index is omitted so index 0 is never confused
// with a missing field.
func (s *responsesStreamState) resolveCallIndex(outputIndex *int, itemID string) int {
	if itemID != "" {
		if idx, ok := s.itemIndex[itemID]; ok {
			return idx
		}
	}
	idx := 0
	if outputIndex != nil {
		idx = *outputIndex
	}
	if itemID != "" {
		s.itemIndex[itemID] = idx
	}
	return idx
}

func (s *responsesStreamState) ensureCall(idx int) *responsesPendingCall {
	if call, ok := s.calls[idx]; ok {
		return call
	}
	call := &responsesPendingCall{}
	s.calls[idx] = call
	return call
}

func applyResponsesCallMeta(call *responsesPendingCall, item responsesStreamItem) {
	if item.CallID != "" {
		call.callID = item.CallID
	} else if call.callID == "" && item.ID != "" {
		call.callID = item.ID
	}
	if item.Name != "" {
		call.name = item.Name
	}
}

func (s *responsesStreamState) onResponseDone(rawJSON string) error {
	var ev struct {
		Response struct {
			Status string `json:"status"`
			Usage  *struct {
				InputTokens        int64 `json:"input_tokens"`
				OutputTokens       int64 `json:"output_tokens"`
				InputTokensDetails struct {
					CachedTokens int64 `json:"cached_tokens"`
				} `json:"input_tokens_details"`
			} `json:"usage"`
		} `json:"response"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &ev); err != nil {
		return fmt.Errorf("decode openai responses completion: %w", err)
	}
	if ev.Response.Status != "" {
		s.status = ev.Response.Status
	}
	if u := ev.Response.Usage; u != nil {
		cached := u.InputTokensDetails.CachedTokens
		s.usage = Usage{
			InputTokens:     max(0, u.InputTokens-cached),
			OutputTokens:    u.OutputTokens,
			CacheReadTokens: cached,
		}
	}
	return nil
}

func parseResponsesStreamError(rawJSON string) error {
	var ev struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Error   *struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Response *struct {
			Error *struct {
				Type    string `json:"type"`
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		} `json:"response"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &ev); err != nil {
		return fmt.Errorf("openai responses stream error: %s", scrub.ScrubText(rawJSON))
	}

	kind, msg := ev.Code, ev.Message
	if ev.Error != nil {
		kind = firstNonEmpty(ev.Error.Type, ev.Error.Code, kind)
		msg = firstNonEmpty(ev.Error.Message, msg)
	}
	if ev.Response != nil && ev.Response.Error != nil {
		kind = firstNonEmpty(ev.Response.Error.Type, ev.Response.Error.Code, kind)
		msg = firstNonEmpty(ev.Response.Error.Message, msg)
	}
	if msg == "" {
		return fmt.Errorf("openai responses stream error: %s", scrub.ScrubText(rawJSON))
	}
	msg = scrub.ScrubText(msg)
	if kind != "" {
		return fmt.Errorf("openai responses stream error (%s): %s", kind, msg)
	}
	return fmt.Errorf("openai responses stream error: %s", msg)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func (s *responsesStreamState) finalize() Response {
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

	if len(s.calls) > 0 {
		indices := make([]int, 0, len(s.calls))
		for idx := range s.calls {
			indices = append(indices, idx)
		}
		slices.Sort(indices)

		for _, idx := range indices {
			call := s.calls[idx]
			raw := strings.TrimSpace(call.args.String())
			if raw == "" {
				raw = "{}"
			}
			blocks = append(blocks, Block{
				Kind:  BlockToolCall,
				ID:    call.callID,
				Name:  call.name,
				Input: json.RawMessage(raw),
			})
		}
	}

	stopReason := "end_turn"
	if s.status == "incomplete" {
		stopReason = "max_tokens"
	} else if len(s.calls) > 0 {
		stopReason = "tool_use"
	}

	return Response{
		Message: Message{
			Role:   RoleAssistant,
			Blocks: blocks,
		},
		StopReason: stopReason,
		Usage:      s.usage,
	}
}
