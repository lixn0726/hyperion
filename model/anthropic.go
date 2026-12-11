package model

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"hyperion/internal/scrub"
)

const (
	defaultAnthropicBaseURL      = "https://api.anthropic.com"
	anthropicAPIVersion          = "2023-06-01"
	defaultAnthropicMaxTokens    = 8192
	maxAnthropicCacheBreakpoints = 4
)

var _ Client = (*AnthropicClient)(nil)

// AnthropicClient streams turns against the Anthropic Messages API with
// explicit prompt-cache breakpoints on system, tools, and latest turn tail.
type AnthropicClient struct {
	APIKey            string
	BaseURL           string
	Headers           map[string]string
	HTTPClient        *http.Client
	FirstByteTimeout  time.Duration
	StreamIdleTimeout time.Duration
}

// Provider returns the provider identifier ("anthropic").
func (c *AnthropicClient) Provider() string {
	return "anthropic"
}

// Stream sends a streaming Messages request and returns the finalized assistant
// message, stop reason, and normalized token usage.
func (c *AnthropicClient) Stream(ctx context.Context, req Request, onEvent func(StreamEvent)) (Response, error) {
	payload := buildAnthropicRequest(req)
	required := map[string]string{
		"x-api-key":         c.APIKey,
		"anthropic-version": anthropicAPIVersion,
		"content-type":      "application/json",
		"accept":            "text/event-stream",
	}
	headers := mergeRequestHeaders(req.SessionID, false, c.Headers, required)

	firstByteTimeout := resolveFirstByteTimeout(c.FirstByteTimeout)
	started := time.Now()
	resp, err := openSSEStream(ctx, c.HTTPClient, resolveAnthropicEndpoint(c.BaseURL), headers, payload, firstByteTimeout)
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

	state := newAnthropicStreamState(onEvent)
	if err := readSSEBody(ctx, resp.Body, resolveStreamIdleTimeout(c.StreamIdleTimeout), state.consumeEvent, remainingFirstByte); err != nil {
		return Response{}, err
	}
	return state.finalize(), nil
}

func resolveAnthropicEndpoint(baseURL string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = defaultAnthropicBaseURL
	}
	if strings.HasSuffix(base, "/messages") {
		return base
	}
	if strings.HasSuffix(base, "/v1") {
		return base + "/messages"
	}
	return base + "/v1/messages"
}

type anthropicCacheControl struct {
	Type string `json:"type"`
}

type anthropicSystemBlock struct {
	Type         string                 `json:"type"`
	Text         string                 `json:"text"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicTool struct {
	Name         string                 `json:"name"`
	Description  string                 `json:"description,omitempty"`
	InputSchema  any                    `json:"input_schema"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type anthropicContentBlock struct {
	Type         string                 `json:"type"`
	Text         string                 `json:"text,omitempty"`
	Thinking     string                 `json:"thinking,omitempty"`
	Signature    string                 `json:"signature,omitempty"`
	Data         string                 `json:"data,omitempty"`
	Source       *anthropicImageSource  `json:"source,omitempty"`
	ID           string                 `json:"id,omitempty"`
	Name         string                 `json:"name,omitempty"`
	Input        json.RawMessage        `json:"input,omitempty"`
	ToolUseID    string                 `json:"tool_use_id,omitempty"`
	Content      string                 `json:"content,omitempty"`
	IsError      bool                   `json:"is_error,omitempty"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicMessage struct {
	Role    string                  `json:"role"`
	Content []anthropicContentBlock `json:"content"`
}

type anthropicRequest struct {
	Model     string                 `json:"model"`
	MaxTokens int                    `json:"max_tokens"`
	Stream    bool                   `json:"stream"`
	System    []anthropicSystemBlock `json:"system,omitempty"`
	Tools     []anthropicTool        `json:"tools,omitempty"`
	Messages  []anthropicMessage     `json:"messages"`
}

func buildAnthropicRequest(req Request) anthropicRequest {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultAnthropicMaxTokens
	}

	out := anthropicRequest{
		Model:     req.Model,
		MaxTokens: maxTokens,
		Stream:    true,
		Messages:  convertAnthropicMessages(req.Messages),
	}

	ephemeral := &anthropicCacheControl{Type: "ephemeral"}
	remainingBreakpoints := maxAnthropicCacheBreakpoints
	if req.System != "" {
		out.System = []anthropicSystemBlock{{
			Type:         "text",
			Text:         req.System,
			CacheControl: ephemeral,
		}}
		remainingBreakpoints--
	}

	if len(req.Tools) > 0 {
		out.Tools = make([]anthropicTool, len(req.Tools))
		for i, t := range req.Tools {
			out.Tools[i] = anthropicTool{
				Name:        t.Name,
				Description: t.Description,
				InputSchema: OrderedToolParameters(t.Parameters),
			}
		}
		// The system breakpoint caches the tools+system prefix, so a tools
		// breakpoint would be redundant and waste one of the four slots. Only
		// pin tools when there is no system block to cover them.
		if req.System == "" {
			out.Tools[len(out.Tools)-1].CacheControl = ephemeral
			remainingBreakpoints--
		}
	}

	applyMessageCacheBreakpoints(out.Messages, remainingBreakpoints, ephemeral)
	return out
}

// applyMessageCacheBreakpoints enforces Anthropic's 4-breakpoint ceiling across
// system + tools + messages by reserving one slot for the rolling message tail
// and granting remaining slots to explicit breakpoints in latest-first order.
// Keeping the LAST N explicit breakpoints pins the longest stable prefix and
// maximises cache reuse across turns — earlier redundant pins are dropped.
// Thinking and redacted_thinking blocks are excluded because Anthropic rejects
// cache_control on them.
func applyMessageCacheBreakpoints(messages []anthropicMessage, remaining int, ephemeral *anthropicCacheControl) {
	allBlocks := collectMessageContentBlocks(messages)
	cacheable := make([]*anthropicContentBlock, 0, len(allBlocks))
	for _, block := range allBlocks {
		if isAnthropicThinkingBlock(block) {
			block.CacheControl = nil
			continue
		}
		cacheable = append(cacheable, block)
	}
	if len(cacheable) == 0 {
		return
	}
	if remaining <= 0 {
		for _, block := range cacheable {
			block.CacheControl = nil
		}
		return
	}

	// One slot is reserved for the rolling tail (the last cacheable block).
	// Collect indices of all explicit CacheBreakpoint blocks in the non-tail
	// range, then keep only the last explicitBudget of them.
	explicitBudget := remaining - 1
	body := cacheable[:len(cacheable)-1]
	var explicitIdxs []int
	for i, block := range body {
		if block.CacheControl != nil {
			explicitIdxs = append(explicitIdxs, i)
		}
	}
	keepFrom := 0
	if len(explicitIdxs) > explicitBudget {
		keepFrom = len(explicitIdxs) - explicitBudget
	}
	kept := make(map[int]bool, explicitBudget)
	for _, idx := range explicitIdxs[keepFrom:] {
		kept[idx] = true
	}
	for i, block := range body {
		if block.CacheControl != nil && !kept[i] {
			block.CacheControl = nil
		}
	}
	cacheable[len(cacheable)-1].CacheControl = ephemeral
}

func isAnthropicThinkingBlock(block *anthropicContentBlock) bool {
	return block.Type == "thinking" || block.Type == "redacted_thinking"
}

func collectMessageContentBlocks(messages []anthropicMessage) []*anthropicContentBlock {
	var blocks []*anthropicContentBlock
	for msgIdx := range messages {
		content := messages[msgIdx].Content
		for blockIdx := range content {
			blocks = append(blocks, &messages[msgIdx].Content[blockIdx])
		}
	}
	return blocks
}

func convertAnthropicMessages(msgs []Message) []anthropicMessage {
	out := make([]anthropicMessage, 0, len(msgs))
	for _, msg := range msgs {
		if len(msg.Blocks) == 0 {
			continue
		}
		blocks := make([]anthropicContentBlock, 0, len(msg.Blocks))
		for _, b := range msg.Blocks {
			if msg.Role != RoleAssistant && b.Kind == BlockThinking {
				continue
			}
			if converted, ok := convertAnthropicBlock(b); ok {
				blocks = append(blocks, converted)
			}
		}
		if len(blocks) == 0 {
			continue
		}
		role := string(msg.Role)
		// Merge adjacent messages sharing the same role (e.g. tool_results followed by steering/follow-up)
		// because Anthropic Messages API requires strictly alternating user/assistant turns.
		if n := len(out); n > 0 && out[n-1].Role == role {
			out[n-1].Content = append(out[n-1].Content, blocks...)
			continue
		}
		out = append(out, anthropicMessage{
			Role:    role,
			Content: blocks,
		})
	}
	return out
}

func convertAnthropicBlock(b Block) (anthropicContentBlock, bool) {
	var cacheControl *anthropicCacheControl
	if b.CacheBreakpoint {
		cacheControl = &anthropicCacheControl{Type: "ephemeral"}
	}
	switch b.Kind {
	case BlockThinking:
		// Anthropic rejects cache_control on thinking blocks and rejects unsigned thinking blocks.
		if b.Redacted {
			return anthropicContentBlock{
				Type: "redacted_thinking",
				Data: b.Text,
			}, true
		}
		if b.Signature == "" {
			return anthropicContentBlock{}, false
		}
		return anthropicContentBlock{
			Type:      "thinking",
			Thinking:  b.Text,
			Signature: b.Signature,
		}, true
	case BlockToolCall:
		return anthropicContentBlock{
			Type:         "tool_use",
			ID:           b.ID,
			Name:         b.Name,
			Input:        rawJSONOrEmptyObj(b.Input),
			CacheControl: cacheControl,
		}, true
	case BlockToolResult:
		return anthropicContentBlock{
			Type:         "tool_result",
			ToolUseID:    b.ToolUseID,
			Content:      b.Text,
			IsError:      b.IsError,
			CacheControl: cacheControl,
		}, true
	case BlockImage:
		if !isValidImageBlock(b) {
			return anthropicContentBlock{}, false
		}
		return anthropicContentBlock{
			Type: "image",
			Source: &anthropicImageSource{
				Type:      "base64",
				MediaType: strings.TrimSpace(b.MediaType),
				Data:      strings.TrimSpace(b.Data),
			},
			CacheControl: cacheControl,
		}, true
	default:
		return anthropicContentBlock{
			Type:         "text",
			Text:         b.Text,
			CacheControl: cacheControl,
		}, true
	}
}

func rawJSONOrEmptyObj(raw json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(raw)) == 0 {
		return json.RawMessage("{}")
	}
	return raw
}

type anthropicPendingBlock struct {
	kind      BlockKind
	id        string
	name      string
	text      strings.Builder
	signature strings.Builder
	redacted  bool
	input     strings.Builder
	done      bool
}

type anthropicStreamState struct {
	onEvent    func(StreamEvent)
	blocks     map[int]*anthropicPendingBlock
	finalized  map[int]Block
	stopReason string
	usage      Usage
}

func newAnthropicStreamState(onEvent func(StreamEvent)) *anthropicStreamState {
	return &anthropicStreamState{
		onEvent:   onEvent,
		blocks:    make(map[int]*anthropicPendingBlock),
		finalized: make(map[int]Block),
	}
}

func (s *anthropicStreamState) consumeEvent(ev sseEvent) error {
	if ev.Data == "" {
		return nil
	}

	switch ev.Event {
	case "message_start":
		return s.onMessageStart(ev.Data)
	case "content_block_start":
		return s.onBlockStart(ev.Data)
	case "content_block_delta":
		return s.onBlockDelta(ev.Data)
	case "content_block_stop":
		return s.onBlockStop(ev.Data)
	case "message_delta":
		return s.onMessageDelta(ev.Data)
	case "error":
		return parseAnthropicStreamError(ev.Data)
	default:
		return nil
	}
}

func (s *anthropicStreamState) onMessageStart(rawJSON string) error {
	var msg struct {
		Message struct {
			Usage struct {
				InputTokens              int64 `json:"input_tokens"`
				CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
				CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
				OutputTokens             int64 `json:"output_tokens"`
			} `json:"usage"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &msg); err != nil {
		return fmt.Errorf("decode anthropic message_start: %w", err)
	}
	u := msg.Message.Usage
	s.usage.InputTokens = u.InputTokens
	s.usage.CacheReadTokens = u.CacheReadInputTokens
	s.usage.CacheWriteTokens = u.CacheCreationInputTokens
	s.usage.OutputTokens = u.OutputTokens
	return nil
}

func (s *anthropicStreamState) onBlockStart(rawJSON string) error {
	var ev struct {
		Index        int `json:"index"`
		ContentBlock struct {
			Type      string `json:"type"`
			ID        string `json:"id"`
			Name      string `json:"name"`
			Text      string `json:"text"`
			Thinking  string `json:"thinking"`
			Signature string `json:"signature"`
			Data      string `json:"data"`
		} `json:"content_block"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &ev); err != nil {
		return fmt.Errorf("decode anthropic content_block_start: %w", err)
	}

	pb := &anthropicPendingBlock{}
	switch ev.ContentBlock.Type {
	case "tool_use":
		pb.kind = BlockToolCall
		pb.id = ev.ContentBlock.ID
		pb.name = ev.ContentBlock.Name
	case "thinking":
		pb.kind = BlockThinking
		if ev.ContentBlock.Thinking != "" {
			pb.text.WriteString(ev.ContentBlock.Thinking)
		}
		if ev.ContentBlock.Signature != "" {
			pb.signature.WriteString(ev.ContentBlock.Signature)
		}
	case "redacted_thinking":
		pb.kind = BlockThinking
		pb.redacted = true
		if ev.ContentBlock.Data != "" {
			pb.text.WriteString(ev.ContentBlock.Data)
		}
	default:
		pb.kind = BlockText
		if ev.ContentBlock.Text != "" {
			pb.text.WriteString(ev.ContentBlock.Text)
		}
	}
	s.blocks[ev.Index] = pb
	return nil
}

func (s *anthropicStreamState) onBlockDelta(rawJSON string) error {
	var ev struct {
		Index int `json:"index"`
		Delta struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			Thinking    string `json:"thinking"`
			Signature   string `json:"signature"`
			PartialJSON string `json:"partial_json"`
		} `json:"delta"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &ev); err != nil {
		return fmt.Errorf("decode anthropic content_block_delta: %w", err)
	}

	pb, ok := s.blocks[ev.Index]
	if !ok {
		return nil
	}
	switch ev.Delta.Type {
	case "text_delta":
		pb.text.WriteString(ev.Delta.Text)
		if s.onEvent != nil && ev.Delta.Text != "" {
			s.onEvent(StreamEvent{Kind: StreamTextDelta, Text: ev.Delta.Text})
		}
	case "thinking_delta":
		pb.text.WriteString(ev.Delta.Thinking)
		if s.onEvent != nil && ev.Delta.Thinking != "" {
			s.onEvent(StreamEvent{Kind: StreamThinkingDelta, Text: ev.Delta.Thinking})
		}
	case "signature_delta":
		pb.signature.WriteString(ev.Delta.Signature)
	case "input_json_delta":
		pb.input.WriteString(ev.Delta.PartialJSON)
	}
	return nil
}

func (s *anthropicStreamState) onBlockStop(rawJSON string) error {
	var ev struct {
		Index int `json:"index"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &ev); err != nil {
		return fmt.Errorf("decode anthropic content_block_stop: %w", err)
	}
	if pb, ok := s.blocks[ev.Index]; ok {
		s.finalizeBlock(ev.Index, pb)
	}
	return nil
}

func (s *anthropicStreamState) finalizeBlock(idx int, pb *anthropicPendingBlock) {
	if pb.done {
		return
	}
	pb.done = true
	switch pb.kind {
	case BlockToolCall:
		raw := strings.TrimSpace(pb.input.String())
		if raw == "" {
			raw = "{}"
		}
		s.finalized[idx] = Block{
			Kind:  BlockToolCall,
			ID:    pb.id,
			Name:  pb.name,
			Input: json.RawMessage(raw),
		}
	case BlockThinking:
		s.finalized[idx] = Block{
			Kind:      BlockThinking,
			Text:      pb.text.String(),
			Signature: pb.signature.String(),
			Redacted:  pb.redacted,
		}
	default:
		s.finalized[idx] = Block{
			Kind: BlockText,
			Text: pb.text.String(),
		}
	}
}

func (s *anthropicStreamState) onMessageDelta(rawJSON string) error {
	var ev struct {
		Delta struct {
			StopReason string `json:"stop_reason"`
		} `json:"delta"`
		Usage struct {
			InputTokens              *int64 `json:"input_tokens"`
			CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
			CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
			OutputTokens             *int64 `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &ev); err != nil {
		return fmt.Errorf("decode anthropic message_delta: %w", err)
	}
	if ev.Delta.StopReason != "" {
		s.stopReason = ev.Delta.StopReason
	}
	// Gateways translating /v1/chat/completions -> /v1/messages report the real usage here,
	// overriding message_start estimates; standard Anthropic streams omit these fields.
	if ev.Usage.InputTokens != nil {
		s.usage.InputTokens = *ev.Usage.InputTokens
	}
	if ev.Usage.CacheReadInputTokens != nil {
		s.usage.CacheReadTokens = *ev.Usage.CacheReadInputTokens
	}
	if ev.Usage.CacheCreationInputTokens != nil {
		s.usage.CacheWriteTokens = *ev.Usage.CacheCreationInputTokens
	}
	if ev.Usage.OutputTokens != nil && *ev.Usage.OutputTokens > 0 {
		s.usage.OutputTokens = *ev.Usage.OutputTokens
	}
	return nil
}

func parseAnthropicStreamError(rawJSON string) error {
	var ev struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &ev); err != nil {
		return fmt.Errorf("anthropic stream error: %s", scrub.ScrubText(rawJSON))
	}
	msg := scrub.ScrubText(ev.Error.Message)
	if ev.Error.Type != "" {
		return fmt.Errorf("anthropic stream error (%s): %s", ev.Error.Type, msg)
	}
	return fmt.Errorf("anthropic stream error: %s", msg)
}

func (s *anthropicStreamState) finalize() Response {
	indices := make([]int, 0, len(s.blocks))
	for idx, pb := range s.blocks {
		if !pb.done {
			s.finalizeBlock(idx, pb)
		}
		indices = append(indices, idx)
	}
	slices.Sort(indices)

	blocks := make([]Block, 0, len(indices))
	for _, idx := range indices {
		blocks = append(blocks, s.finalized[idx])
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
