// Package model defines the minimal, provider-neutral streaming LLM contract
// used by the code-first harness, along with native SSE clients for Anthropic
// Messages and OpenAI-compatible Chat Completions.
package model

import (
	"context"
	"encoding/json"
	"strings"
)

// Role identifies who authored a conversation message.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// BlockKind distinguishes thinking, text, tool calls, and tool results within a message.
type BlockKind string

const (
	BlockText       BlockKind = "text"
	BlockThinking   BlockKind = "thinking"
	BlockToolCall   BlockKind = "tool_call"
	BlockToolResult BlockKind = "tool_result"
	BlockImage      BlockKind = "image"
)

// Block is one structured part of a Message.
type Block struct {
	Kind            BlockKind       `json:"kind"`
	Text            string          `json:"text,omitempty"`
	Signature       string          `json:"signature,omitempty"`
	Redacted        bool            `json:"redacted,omitempty"`
	ID              string          `json:"id,omitempty"`
	Name            string          `json:"name,omitempty"`
	Input           json.RawMessage `json:"input,omitempty"`
	ToolUseID       string          `json:"tool_use_id,omitempty"`
	IsError         bool            `json:"is_error,omitempty"`
	CacheBreakpoint bool            `json:"cache_breakpoint,omitempty"`
	MediaType       string          `json:"media_type,omitempty"`
	Data            string          `json:"data,omitempty"`
}

// ImageBlock constructs a base64-encoded image block with trimmed media type and payload.
func ImageBlock(mediaType, base64Data string) Block {
	return Block{
		Kind:      BlockImage,
		MediaType: strings.TrimSpace(mediaType),
		Data:      strings.TrimSpace(base64Data),
	}
}

func isValidImageBlock(b Block) bool {
	return b.Kind == BlockImage && strings.TrimSpace(b.MediaType) != "" && strings.TrimSpace(b.Data) != ""
}

func imageDataURL(b Block) string {
	return "data:" + strings.TrimSpace(b.MediaType) + ";base64," + strings.TrimSpace(b.Data)
}

// Message is one turn entry in the conversation history.
type Message struct {
	Role   Role    `json:"role"`
	Blocks []Block `json:"blocks"`
}

// ToolDef declares a static tool exposed to the model.
type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// MarshalJSON keeps tool schemas deterministic and advertises intent first.
func (t ToolDef) MarshalJSON() ([]byte, error) {
	type toolDefJSON struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Parameters  any    `json:"parameters"`
	}
	return json.Marshal(toolDefJSON{
		Name:        t.Name,
		Description: t.Description,
		Parameters:  OrderedToolParameters(t.Parameters),
	})
}

// Request carries everything needed for one streaming model call.
// System and Tools should remain byte-identical across turns to preserve prompt caching.
type Request struct {
	SessionID       string
	Model           string
	System          string
	Messages        []Message
	Tools           []ToolDef
	MaxTokens       int
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

// Usage holds normalized token accounting for one or more model responses.
// InputTokens always excludes cached tokens so callers can compute cache hit ratios uniformly.
type Usage struct {
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
}

// Add accumulates another Usage snapshot into u.
func (u *Usage) Add(other Usage) {
	u.InputTokens += other.InputTokens
	u.OutputTokens += other.OutputTokens
	u.CacheReadTokens += other.CacheReadTokens
	u.CacheWriteTokens += other.CacheWriteTokens
}

// PromptTokens returns total prompt tokens across uncached, cache-read, and cache-write buckets.
func (u Usage) PromptTokens() int64 {
	return u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens
}

// CacheHitRatio returns the fraction of input context served from cache (0..1).
func (u Usage) CacheHitRatio() float64 {
	totalInput := u.PromptTokens()
	if totalInput <= 0 {
		return 0
	}
	return float64(u.CacheReadTokens) / float64(totalInput)
}

// StreamEventKind identifies incremental callbacks emitted during Stream.
type StreamEventKind string

const (
	StreamTextDelta     StreamEventKind = "text_delta"
	StreamThinkingDelta StreamEventKind = "thinking_delta"
	// StreamRetry marks a failed pre-stream attempt before the retry backoff.
	// Retry notifications are informational and must not count as model output.
	StreamRetry StreamEventKind = "retry"
)

// StreamRetryInfo reports a scheduled pre-stream retry attempt and backoff delay.
type StreamRetryInfo struct {
	Attempt     int    `json:"attempt"`
	MaxAttempts int    `json:"max_attempts"`
	DelayMS     int64  `json:"delay_ms"`
	Reason      string `json:"reason"`
}

// StreamEvent represents one incremental token/text delta from the model.
type StreamEvent struct {
	Kind  StreamEventKind
	Text  string
	Retry *StreamRetryInfo
}

// Response is the finalized result returned once Stream finishes.
type Response struct {
	Message    Message
	StopReason string
	Usage      Usage
}

// Client streams a single model turn and returns its finalized message and usage.
type Client interface {
	Provider() string
	Stream(ctx context.Context, req Request, onEvent func(StreamEvent)) (Response, error)
}
