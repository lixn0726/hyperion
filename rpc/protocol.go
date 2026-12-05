package rpc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"hyperion"
	"hyperion/model"
)

// Wire error codes returned in Response.Code.
const (
	ErrCodeParseError     = "parse_error"
	ErrCodeUnknownCommand = "unknown_command"
	ErrCodeInvalidArgs    = "invalid_args"
	ErrCodeBusy           = "busy"
	ErrCodeNoActiveTurn   = "no_active_turn"
	ErrCodeNotFound       = "not_found"
	ErrCodeUnsupported    = "unsupported"
	ErrCodeClosed         = "closed"
	ErrCodeInternal       = "internal"
)

// Lean RPC command names (19 commands).
const (
	CmdGetState         = "get_state"
	CmdGetMessages      = "get_messages"
	CmdListModels       = "list_models"
	CmdSetModel         = "set_model"
	CmdSetThinkingLevel = "set_thinking_level"
	CmdSetMode          = "set_mode"
	CmdPrompt           = "prompt"
	CmdSteer            = "steer"
	CmdFollowUp         = "follow_up"
	CmdClearQueue       = "clear_queue"
	CmdAbort            = "abort"
	CmdCompact          = "compact"
	CmdListSessions     = "list_sessions"
	CmdNewSession       = "new_session"
	CmdSwitchSession    = "switch_session"
	CmdFork             = "fork"
	CmdApprovalResponse = "approval_response"
	CmdDialogResponse   = "dialog_response"
	CmdShutdown         = "shutdown"
)

// StreamingBehavior controls how prompt behaves when a turn is already active.
type StreamingBehavior string

const (
	StreamingReject   StreamingBehavior = "reject"
	StreamingSteer    StreamingBehavior = "steer"
	StreamingFollowUp StreamingBehavior = "follow_up"
)

// Turn command disposition values.
const (
	DispositionStarted   = "started"
	DispositionQueued    = "queued"
	DispositionPreempted = "preempted"
)

// Event wire types emitted on stdout.
const (
	EventTypeResponse         = "response"
	EventTypeSessionHeader    = "session_header"
	EventTypeTurnStart        = "turn_start"
	EventTypeTextDelta        = "text_delta"
	EventTypeThinkingDelta    = "thinking_delta"
	EventTypeToolStart        = "tool_start"
	EventTypeToolEnd          = "tool_end"
	EventTypeStepStart        = "step_start"
	EventTypeStepChunk        = "step_chunk"
	EventTypeStepEnd          = "step_end"
	EventTypeHostCall         = "host_call"
	EventTypeSteering         = "steering"
	EventTypeFollowUp         = "follow_up"
	EventTypeCompaction       = "compaction"
	EventTypeUsage            = "usage"
	EventTypeTurnEnd          = "turn_end"
	EventTypeSessionChanged   = "session_changed"
	EventTypeApprovalRequest  = "approval_request"
	EventTypeApprovalResolved = "approval_resolved"
	EventTypeDialogRequest    = "dialog_request"
	EventTypeNotify           = "notify"
)

// Approval resolution sources.
const (
	ApprovalSourceClient       = "client"
	ApprovalSourceTimeout      = "timeout"
	ApprovalSourceCanceled     = "canceled"
	ApprovalSourceDisconnected = "disconnected"
)

// Dialog request kinds.
const (
	DialogKindConfirm = "confirm"
	DialogKindSelect  = "select"
	DialogKindInput   = "input"
)

// Session change reasons.
const (
	SessionChangeNew    = "new"
	SessionChangeSwitch = "switch"
	SessionChangeFork   = "fork"
)

// RPCError represents a structured protocol error carrying a wire error code.
// Backends may return *RPCError to control the exact Response.Code emitted by Server,
// and Client methods return *RPCError whenever the server replies with success=false.
type RPCError struct {
	Code    string `json:"code"`
	Command string `json:"command,omitempty"`
	Message string `json:"error"`
}

// NewRPCError constructs a structured protocol error with the given wire code.
func NewRPCError(code, message string) *RPCError {
	return &RPCError{Code: code, Message: message}
}

func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	if e.Command != "" {
		return fmt.Sprintf("rpc %s (%s): %s", e.Command, e.Code, e.Message)
	}
	if e.Code != "" {
		return fmt.Sprintf("rpc (%s): %s", e.Code, e.Message)
	}
	return e.Message
}

// RequestHeader is the minimal top-level dispatch header peeked from every stdin frame.
type RequestHeader struct {
	ID   string `json:"id,omitempty"`
	Type string `json:"type"`
}

// Response is the stdout record emitted for every stdin command.
type Response struct {
	ID      string          `json:"id,omitempty"`
	Type    string          `json:"type"` // always "response"
	Command string          `json:"command"`
	Success bool            `json:"success"`
	Data    json.RawMessage `json:"data,omitempty"`
	Error   string          `json:"error,omitempty"`
	Code    string          `json:"code,omitempty"`
}

// Command parameter structs for the remaining commands not already defined in backend.go.

type SetThinkingLevelParams struct {
	Level string `json:"level"`
}

type PromptParams struct {
	Message           string            `json:"message"`
	Blocks            []model.Block     `json:"blocks,omitempty"`
	StreamingBehavior StreamingBehavior `json:"streaming_behavior,omitempty"`
}

type SteerParams struct {
	Message string        `json:"message"`
	Blocks  []model.Block `json:"blocks,omitempty"`
	Preempt bool          `json:"preempt,omitempty"`
}

type FollowUpParams struct {
	Message string `json:"message"`
}

type CompactParams struct {
	Instructions string `json:"instructions,omitempty"`
}

type SwitchSessionParams struct {
	SessionID        string                  `json:"session_id"`
	TraceRoot        string                  `json:"trace_root,omitempty"`
	Model            string                  `json:"model,omitempty"`
	ReasoningEffort  string                  `json:"reasoning_effort,omitempty"`
	ReadOnly         *bool                   `json:"read_only,omitempty"`
	ApprovalForEdits *bool                   `json:"approval_for_edits,omitempty"`
	SafetyMode       hyperion.SafetyMode     `json:"safety_mode,omitempty"`
	SandboxRuntime   hyperion.SandboxRuntime `json:"sandbox_runtime,omitempty"`
}

type ApprovalResponseParams struct {
	RequestID string `json:"request_id"`
	Allow     bool   `json:"allow"`
	Reason    string `json:"reason,omitempty"`
}

type DialogResponseParams struct {
	RequestID string `json:"request_id"`
	Confirmed bool   `json:"confirmed,omitempty"`
	Value     string `json:"value,omitempty"`
	Canceled  bool   `json:"canceled,omitempty"`
}

// Response data structs for the remaining commands.

type MessagesData struct {
	Messages []SequencedMessageView `json:"messages"`
}

type ListModelsData struct {
	Models []ModelInfo `json:"models"`
}

type SetThinkingLevelData struct {
	Level string `json:"level"`
}

type PromptData struct {
	Disposition string `json:"disposition"`
	TurnID      string `json:"turn_id"`
	Queue       string `json:"queue,omitempty"`
}

type SteerData struct {
	Disposition    string `json:"disposition"`
	TurnID         string `json:"turn_id"`
	CanceledTurnID string `json:"canceled_turn_id,omitempty"`
}

type FollowUpData struct {
	Disposition string `json:"disposition"`
	TurnID      string `json:"turn_id"`
}

type ClearQueueData struct {
	Steering []string `json:"steering"`
	FollowUp []string `json:"follow_up"`
}

type AbortData struct {
	Aborted bool   `json:"aborted"`
	TurnID  string `json:"turn_id,omitempty"`
}

type ListSessionsData struct {
	Sessions []SessionInfo `json:"sessions"`
}

type ResolvedData struct {
	Resolved bool `json:"resolved"`
}

type ShutdownData struct {
	OK bool `json:"ok"`
}

// Outbound event wire structs.

type TurnStartEvent struct {
	Type   string `json:"type"`
	TS     string `json:"ts"`
	TurnID string `json:"turn_id"`
	Turn   int    `json:"turn"`
	Prompt string `json:"prompt"`
}

type TextDeltaEvent struct {
	Type   string `json:"type"`
	TS     string `json:"ts"`
	TurnID string `json:"turn_id"`
	Turn   int    `json:"turn"`
	Delta  string `json:"delta"`
}

type ThinkingDeltaEvent struct {
	Type   string `json:"type"`
	TS     string `json:"ts"`
	TurnID string `json:"turn_id"`
	Turn   int    `json:"turn"`
	Delta  string `json:"delta"`
}

type ToolStartEvent struct {
	Type     string          `json:"type"`
	TS       string          `json:"ts"`
	TurnID   string          `json:"turn_id"`
	Turn     int             `json:"turn"`
	Step     int             `json:"step"`
	CallID   string          `json:"call_id"`
	ToolName string          `json:"tool_name"`
	Intent   string          `json:"intent,omitempty"`
	Input    json.RawMessage `json:"input,omitempty"`
}

type ToolEndEvent struct {
	Type          string `json:"type"`
	TS            string `json:"ts"`
	TurnID        string `json:"turn_id"`
	Turn          int    `json:"turn"`
	Step          int    `json:"step"`
	CallID        string `json:"call_id"`
	ToolName      string `json:"tool_name"`
	IsError       bool   `json:"is_error"`
	OutputPreview string `json:"output_preview"`
	DurationMS    int64  `json:"duration_ms"`
}

type StepStartEvent struct {
	Type       string `json:"type"`
	TS         string `json:"ts"`
	TurnID     string `json:"turn_id"`
	Turn       int    `json:"turn"`
	Step       int    `json:"step"`
	CallID     string `json:"call_id,omitempty"`
	Intent     string `json:"intent"`
	Code       string `json:"code"`
	ScriptPath string `json:"script_path,omitempty"`
}

type StepChunkEvent struct {
	Type   string `json:"type"`
	TS     string `json:"ts"`
	TurnID string `json:"turn_id"`
	Turn   int    `json:"turn"`
	Step   int    `json:"step"`
	CallID string `json:"call_id,omitempty"`
	Stream string `json:"stream"`
	Delta  string `json:"delta"`
}

type StepEndEvent struct {
	Type   string               `json:"type"`
	TS     string               `json:"ts"`
	TurnID string               `json:"turn_id"`
	Turn   int                  `json:"turn"`
	Step   int                  `json:"step"`
	CallID string               `json:"call_id,omitempty"`
	Result *hyperion.ExecResult `json:"result,omitempty"`
}

type HostCallEvent struct {
	Type     string                   `json:"type"`
	TS       string                   `json:"ts"`
	TurnID   string                   `json:"turn_id"`
	Turn     int                      `json:"turn"`
	Step     int                      `json:"step"`
	CallID   string                   `json:"call_id,omitempty"`
	HostCall *hyperion.HostCallRecord `json:"host_call,omitempty"`
}

type SteeringEvent struct {
	Type   string `json:"type"`
	TS     string `json:"ts"`
	TurnID string `json:"turn_id"`
	Turn   int    `json:"turn"`
	Text   string `json:"text"`
}

type FollowUpEvent struct {
	Type   string `json:"type"`
	TS     string `json:"ts"`
	TurnID string `json:"turn_id"`
	Turn   int    `json:"turn"`
	Text   string `json:"text"`
}

type CompactionEvent struct {
	Type       string          `json:"type"`
	TS         string          `json:"ts"`
	TurnID     string          `json:"turn_id,omitempty"`
	Turn       int             `json:"turn,omitempty"`
	Compaction *CompactionData `json:"compaction,omitempty"`
}

type UsageEvent struct {
	Type          string      `json:"type"`
	TS            string      `json:"ts"`
	TurnID        string      `json:"turn_id"`
	Turn          int         `json:"turn"`
	CallUsage     model.Usage `json:"call_usage,omitempty"`
	TurnUsage     model.Usage `json:"turn_usage"`
	TotalUsage    model.Usage `json:"total_usage"`
	ContextWindow int64       `json:"context_window,omitempty"`
}

type TurnEndEvent struct {
	Type       string               `json:"type"`
	TS         string               `json:"ts"`
	TurnID     string               `json:"turn_id"`
	Turn       int                  `json:"turn"`
	Outcome    hyperion.TurnOutcome `json:"outcome"`
	StopReason string               `json:"stop_reason,omitempty"`
	Steps      int                  `json:"steps"`
	Reply      string               `json:"reply,omitempty"`
	Error      string               `json:"error,omitempty"`
	Usage      model.Usage          `json:"usage"`
}

type SessionChangedEvent struct {
	Type              string `json:"type"`
	TS                string `json:"ts"`
	Reason            string `json:"reason"`
	SessionID         string `json:"session_id"`
	PreviousSessionID string `json:"previous_session_id,omitempty"`
	WorkDir           string `json:"work_dir"`
	TraceDir          string `json:"trace_dir,omitempty"`
	TraceFile         string `json:"trace_file,omitempty"`
}

type ApprovalRequestEvent struct {
	Type       string             `json:"type"`
	TS         string             `json:"ts"`
	RequestID  string             `json:"request_id"`
	TurnID     string             `json:"turn_id,omitempty"`
	Turn       int                `json:"turn"`
	Step       int                `json:"step"`
	Capability string             `json:"capability"`
	Risk       hyperion.RiskLevel `json:"risk"`
	Args       json.RawMessage    `json:"args,omitempty"`
	TimeoutMS  int64              `json:"timeout_ms,omitempty"`
}

type ApprovalResolvedEvent struct {
	Type      string `json:"type"`
	TS        string `json:"ts"`
	RequestID string `json:"request_id"`
	TurnID    string `json:"turn_id,omitempty"`
	Allow     bool   `json:"allow"`
	Reason    string `json:"reason,omitempty"`
	Source    string `json:"source"`
}

type DialogRequestEvent struct {
	Type        string   `json:"type"`
	TS          string   `json:"ts"`
	RequestID   string   `json:"request_id"`
	TurnID      string   `json:"turn_id,omitempty"`
	Kind        string   `json:"kind"`
	Title       string   `json:"title"`
	Message     string   `json:"message,omitempty"`
	Options     []string `json:"options,omitempty"`
	Placeholder string   `json:"placeholder,omitempty"`
	TimeoutMS   int64    `json:"timeout_ms,omitempty"`
}

type NotifyEvent struct {
	Type    string `json:"type"`
	TS      string `json:"ts"`
	Level   string `json:"level"`
	Message string `json:"message"`
	Source  string `json:"source,omitempty"`
}

// EventEnvelope wraps any decoded wire event frame while retaining the raw JSON
// for typed decoding via Decode or As* helpers.
type EventEnvelope struct {
	Type   string          `json:"type"`
	TS     string          `json:"ts,omitempty"`
	TurnID string          `json:"turn_id,omitempty"`
	Turn   int             `json:"turn,omitempty"`
	Raw    json.RawMessage `json:"-"`
}

// ParseEventEnvelope parses the top-level routing fields of a wire event frame
// and retains an immutable copy of raw.
func ParseEventEnvelope(raw []byte) (EventEnvelope, error) {
	var env EventEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return EventEnvelope{}, err
	}
	env.Raw = slices.Clone(raw)
	return env, nil
}

// Decode unmarshals the raw event JSON into dst.
func (e EventEnvelope) Decode(dst any) error {
	return json.Unmarshal(e.Raw, dst)
}

func (e EventEnvelope) AsTurnStart() (TurnStartEvent, bool) {
	return decodeEnvelopeAs[TurnStartEvent](e, EventTypeTurnStart)
}

func (e EventEnvelope) AsTextDelta() (TextDeltaEvent, bool) {
	return decodeEnvelopeAs[TextDeltaEvent](e, EventTypeTextDelta)
}

func (e EventEnvelope) AsThinkingDelta() (ThinkingDeltaEvent, bool) {
	return decodeEnvelopeAs[ThinkingDeltaEvent](e, EventTypeThinkingDelta)
}

func (e EventEnvelope) AsToolStart() (ToolStartEvent, bool) {
	return decodeEnvelopeAs[ToolStartEvent](e, EventTypeToolStart)
}

func (e EventEnvelope) AsToolEnd() (ToolEndEvent, bool) {
	return decodeEnvelopeAs[ToolEndEvent](e, EventTypeToolEnd)
}

func (e EventEnvelope) AsStepStart() (StepStartEvent, bool) {
	return decodeEnvelopeAs[StepStartEvent](e, EventTypeStepStart)
}

func (e EventEnvelope) AsStepChunk() (StepChunkEvent, bool) {
	return decodeEnvelopeAs[StepChunkEvent](e, EventTypeStepChunk)
}

func (e EventEnvelope) AsStepEnd() (StepEndEvent, bool) {
	return decodeEnvelopeAs[StepEndEvent](e, EventTypeStepEnd)
}

func (e EventEnvelope) AsHostCall() (HostCallEvent, bool) {
	return decodeEnvelopeAs[HostCallEvent](e, EventTypeHostCall)
}

func (e EventEnvelope) AsSteering() (SteeringEvent, bool) {
	return decodeEnvelopeAs[SteeringEvent](e, EventTypeSteering)
}

func (e EventEnvelope) AsFollowUp() (FollowUpEvent, bool) {
	return decodeEnvelopeAs[FollowUpEvent](e, EventTypeFollowUp)
}

func (e EventEnvelope) AsCompaction() (CompactionEvent, bool) {
	return decodeEnvelopeAs[CompactionEvent](e, EventTypeCompaction)
}

func (e EventEnvelope) AsUsage() (UsageEvent, bool) {
	return decodeEnvelopeAs[UsageEvent](e, EventTypeUsage)
}

func (e EventEnvelope) AsTurnEnd() (TurnEndEvent, bool) {
	return decodeEnvelopeAs[TurnEndEvent](e, EventTypeTurnEnd)
}

func (e EventEnvelope) AsSessionChanged() (SessionChangedEvent, bool) {
	return decodeEnvelopeAs[SessionChangedEvent](e, EventTypeSessionChanged)
}

func (e EventEnvelope) AsApprovalRequest() (ApprovalRequestEvent, bool) {
	return decodeEnvelopeAs[ApprovalRequestEvent](e, EventTypeApprovalRequest)
}

func (e EventEnvelope) AsApprovalResolved() (ApprovalResolvedEvent, bool) {
	return decodeEnvelopeAs[ApprovalResolvedEvent](e, EventTypeApprovalResolved)
}

func (e EventEnvelope) AsDialogRequest() (DialogRequestEvent, bool) {
	return decodeEnvelopeAs[DialogRequestEvent](e, EventTypeDialogRequest)
}

func (e EventEnvelope) AsNotify() (NotifyEvent, bool) {
	return decodeEnvelopeAs[NotifyEvent](e, EventTypeNotify)
}

func decodeEnvelopeAs[T any](e EventEnvelope, wantType string) (T, bool) {
	var zero T
	if e.Type != wantType || len(e.Raw) == 0 {
		return zero, false
	}
	var out T
	if err := json.Unmarshal(e.Raw, &out); err != nil {
		return zero, false
	}
	return out, true
}

// EncodeHyperionEvent maps a root hyperion.Event into its canonical RPC wire event struct.
// Returns (nil, false) for unrecognized event kinds.
func EncodeHyperionEvent(ev hyperion.Event, ts time.Time) (any, bool) {
	stamp := formatTimestamp(ts)
	turnID := ev.TurnID
	if turnID == "" && ev.Turn > 0 {
		turnID = fmt.Sprintf("t%d", ev.Turn)
	}

	switch ev.Kind {
	case hyperion.EventTurnStart:
		return TurnStartEvent{
			Type:   EventTypeTurnStart,
			TS:     stamp,
			TurnID: turnID,
			Turn:   ev.Turn,
			Prompt: ev.Prompt,
		}, true
	case hyperion.EventTextDelta:
		return TextDeltaEvent{
			Type:   EventTypeTextDelta,
			TS:     stamp,
			TurnID: turnID,
			Turn:   ev.Turn,
			Delta:  ev.Text,
		}, true
	case hyperion.EventThinkingDelta:
		return ThinkingDeltaEvent{
			Type:   EventTypeThinkingDelta,
			TS:     stamp,
			TurnID: turnID,
			Turn:   ev.Turn,
			Delta:  ev.Text,
		}, true
	case hyperion.EventToolStart:
		return ToolStartEvent{
			Type:     EventTypeToolStart,
			TS:       stamp,
			TurnID:   turnID,
			Turn:     ev.Turn,
			Step:     ev.Step,
			CallID:   ev.ToolCallID,
			ToolName: ev.ToolName,
			Intent:   ev.Intent,
			Input:    safeRawJSON(ev.ToolInput),
		}, true
	case hyperion.EventToolEnd:
		return ToolEndEvent{
			Type:          EventTypeToolEnd,
			TS:            stamp,
			TurnID:        turnID,
			Turn:          ev.Turn,
			Step:          ev.Step,
			CallID:        ev.ToolCallID,
			ToolName:      ev.ToolName,
			IsError:       ev.ToolError,
			OutputPreview: ev.ToolOutput,
			DurationMS:    ev.DurationMS,
		}, true
	case hyperion.EventStepStart:
		return StepStartEvent{
			Type:       EventTypeStepStart,
			TS:         stamp,
			TurnID:     turnID,
			Turn:       ev.Turn,
			Step:       ev.Step,
			CallID:     ev.ToolCallID,
			Intent:     ev.Intent,
			Code:       ev.Code,
			ScriptPath: ev.ScriptPath,
		}, true
	case hyperion.EventStepChunk:
		return StepChunkEvent{
			Type:   EventTypeStepChunk,
			TS:     stamp,
			TurnID: turnID,
			Turn:   ev.Turn,
			Step:   ev.Step,
			CallID: ev.ToolCallID,
			Stream: ev.Stream,
			Delta:  ev.Text,
		}, true
	case hyperion.EventStepEnd:
		return StepEndEvent{
			Type:   EventTypeStepEnd,
			TS:     stamp,
			TurnID: turnID,
			Turn:   ev.Turn,
			Step:   ev.Step,
			CallID: ev.ToolCallID,
			Result: ev.Result,
		}, true
	case hyperion.EventHostCall:
		return HostCallEvent{
			Type:     EventTypeHostCall,
			TS:       stamp,
			TurnID:   turnID,
			Turn:     ev.Turn,
			Step:     ev.Step,
			CallID:   ev.ToolCallID,
			HostCall: ev.HostCall,
		}, true
	case hyperion.EventSteering:
		return SteeringEvent{
			Type:   EventTypeSteering,
			TS:     stamp,
			TurnID: turnID,
			Turn:   ev.Turn,
			Text:   ev.Text,
		}, true
	case hyperion.EventFollowUp:
		return FollowUpEvent{
			Type:   EventTypeFollowUp,
			TS:     stamp,
			TurnID: turnID,
			Turn:   ev.Turn,
			Text:   ev.Text,
		}, true
	case hyperion.EventCompaction:
		var comp *CompactionData
		if ev.Compaction != nil {
			converted := CompactionDataFromResult(*ev.Compaction)
			comp = &converted
		}
		return CompactionEvent{
			Type:       EventTypeCompaction,
			TS:         stamp,
			TurnID:     turnID,
			Turn:       ev.Turn,
			Compaction: comp,
		}, true
	case hyperion.EventUsage:
		return UsageEvent{
			Type:       EventTypeUsage,
			TS:         stamp,
			TurnID:     turnID,
			Turn:       ev.Turn,
			CallUsage:  ev.CallUsage,
			TurnUsage:  ev.TurnUsage,
			TotalUsage: ev.TotalUsage,
		}, true
	case hyperion.EventTurnEnd:
		return TurnEndEvent{
			Type:       EventTypeTurnEnd,
			TS:         stamp,
			TurnID:     turnID,
			Turn:       ev.Turn,
			Outcome:    ev.Outcome,
			StopReason: ev.StopReason,
			Steps:      ev.Step,
			Reply:      ev.Reply,
			Error:      ev.Error,
			Usage:      ev.TurnUsage,
		}, true
	default:
		return nil, false
	}
}

func formatTimestamp(ts time.Time) string {
	if ts.IsZero() {
		ts = time.Now()
	}
	return ts.UTC().Format(time.RFC3339Nano)
}

func safeRawJSON(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	if json.Valid(trimmed) {
		return trimmed
	}
	// Preserve malformed raw tool input as a JSON string so wire framing never fails.
	encoded, err := json.Marshal(string(trimmed))
	if err != nil {
		return nil
	}
	return encoded
}

func normalizeThinkingLevel(level string) (string, bool) {
	normalized := strings.ToLower(strings.TrimSpace(level))
	switch normalized {
	case "", "off", "minimal", "low", "medium", "high", "xhigh", "max":
		return normalized, true
	default:
		return "", false
	}
}
