package tui

import (
	"context"
	"os"

	"hyperion/tui/internal/termui"
)

// EventKind identifies the kind of streaming or lifecycle event emitted by a Backend.
type EventKind string

const (
	EventTurnStart     EventKind = "turn_start"
	EventTurnEnd       EventKind = "turn_end"
	EventTextDelta     EventKind = "text_delta"
	EventThinkingDelta EventKind = "thinking_delta"
	EventToolStart     EventKind = "tool_start"
	EventToolEnd       EventKind = "tool_end"
	EventStepStart     EventKind = "step_start"
	EventStepChunk     EventKind = "step_chunk"
	EventStepEnd       EventKind = "step_end"
	EventHostCall      EventKind = "host_call"
	EventSteering      EventKind = "steering"
	EventFollowUp      EventKind = "follow_up"
	EventCompaction    EventKind = "compaction"
	EventUsage         EventKind = "usage"
	EventSessionChange EventKind = "session_change"
	EventNotice        EventKind = "notice"
)

// Usage tracks token usage counters and the latest prompt size for context-window display.
type Usage struct {
	InputTokens     int64
	OutputTokens    int64
	CacheReadTokens int64
	PromptTokens    int64 // latest single-call prompt tokens for ctx%
}

// Event carries a single backend event into the TUI event loop.
type Event struct {
	Kind            EventKind
	TurnID          string
	Text            string // TextDelta, ThinkingDelta, StepChunk, Steering/FollowUp text, Notice
	Stream          string // StepChunk: "stdout"|"stderr"
	ToolCallID      string
	ToolName        string
	ToolIntent      string
	ToolInput       string
	ToolOutput      string
	ToolError       string
	DurationMS      int64
	StepNumber      int
	StepIntent      string
	StepCode        string
	StepExitCode    int
	StepFailed      bool
	HostCapability  string
	HostRisk        string
	Outcome         string // TurnEnd: "completed"|"failed"|"canceled"
	StopReason      string
	Error           string
	CompactedTokens int64
	CompactionNote  string
	Usage           *Usage
	TotalUsage      *Usage
	Meter           *TurnMeter // TurnEnd: per-turn cost/context summary
}

// TurnMeter reports one turn's context size, cache hit ratio, spend, and elapsed
// time so the transcript can show what the turn actually cost.
type TurnMeter struct {
	ContextTokens int64
	Steps         int
	LLMCalls      int
	ElapsedMS     int64
	CacheHitRatio float64
}

// SubmitMode selects how a prompt submitted while busy is queued.
type SubmitMode int

const (
	SubmitSteer    SubmitMode = iota // Enter while busy -> steer
	SubmitFollowUp                   // Option+Enter while busy -> follow-up
)

// SubmitResult reports whether a prompt started a new turn or was queued.
type SubmitResult struct {
	Queued bool // true if queued as steer/follow-up; false if started new turn immediately
	TurnID string
}

// SessionState captures the current session metadata rendered in the editor chrome and footer.
type SessionState struct {
	SessionID       string
	WorkDir         string
	GitBranch       string
	Provider        string
	Model           string
	DisplayModel    string
	ReasoningEffort string
	ThinkingLevels  []string
	ContextWindow   int64
	ReadOnly        bool
	SafetyMode      string
	SandboxRuntime  string
	Busy            bool
	PendingSteering []string
	PendingFollowUp []string
	TotalUsage      Usage
}

// ModelOption represents a selectable model entry for /model and model cycling.
type ModelOption struct {
	ID             string
	Provider       string
	DisplayName    string
	ContextWindow  int64
	ThinkingLevels []string
	Current        bool
}

// ModeOption represents a selectable safety mode or sandbox runtime entry for /mode and /sandbox.
type ModeOption struct {
	ID          string
	Title       string
	Description string
	Current     bool
}

// SessionSummary represents a resumable session entry for /resume.
type SessionSummary struct {
	SessionID string
	UpdatedAt string
	Turns     int
	Preview   string
	Current   bool
}

// SkillInfo describes an installed skill surfaced by /skills and /skill.
type SkillInfo struct {
	Name        string
	Description string
	Path        string
	Source      string
}

// MCPServerInfo describes a connected MCP server surfaced by /mcp.
type MCPServerInfo struct {
	Name      string
	Transport string
	Endpoint  string
	ToolCount int
	Tools     []string
}

// Diagnostic represents a startup or runtime diagnostic emitted by the backend.
type Diagnostic struct {
	Level   string // "info"|"warning"|"error"
	Source  string
	Message string
}

// HistoryItem represents a historical transcript entry loaded on startup or session switch.
type HistoryItem struct {
	Role       string // "user"|"assistant"|"tool"|"compaction"|"notice"
	Text       string
	Thinking   string
	ToolName   string
	ToolIntent string
	ToolInput  string
	ToolOutput string
	ToolError  string
}

// ApprovalRequest describes an action requiring interactive user confirmation.
type ApprovalRequest struct {
	Turn       int
	Step       int
	Capability string
	Risk       string
	ArgsJSON   string
}

// ApprovalDecision records the user's answer to an ApprovalRequest.
type ApprovalDecision struct {
	Allowed      bool
	AllowSession bool
	Reason       string
}

// PendingApproval pairs an interactive approval request with its response callback.
type PendingApproval struct {
	Request ApprovalRequest
	Respond func(ApprovalDecision)
}

// Backend decouples package tui from concrete runtime and model-provider implementations.
type Backend interface {
	State() SessionState
	Diagnostics() []Diagnostic
	History() []HistoryItem
	Subscribe(fn func(Event)) (unsubscribe func())
	Submit(ctx context.Context, text string, mode SubmitMode) (SubmitResult, error)
	Abort() bool
	ClearQueue() (steering, followUp []string)
	ListModels() []ModelOption
	SwitchModel(ctx context.Context, modelID string) error
	SetThinking(ctx context.Context, level string) error
	Compact(ctx context.Context, instructions string) error
	NewSession(ctx context.Context) error
	ListSessions(ctx context.Context) ([]SessionSummary, error)
	SwitchSession(ctx context.Context, sessionID string) error
	ListSkills() []SkillInfo
	BuildSkillPrompt(name, extraArgs string) (string, error)
	ListMCPServers() []MCPServerInfo
	ApprovalRequests() <-chan PendingApproval
	Close(ctx context.Context) error
}

// ModeSwitchBackend is an optional Backend extension enabling /mode and /sandbox switching.
type ModeSwitchBackend interface {
	ListSafetyModes() []ModeOption
	SetSafetyMode(ctx context.Context, mode string) error
	ListSandboxRuntimes() []ModeOption
	SetSandboxRuntime(ctx context.Context, runtime string) error
}

// Options configures a TUI session started via Run.
type Options struct {
	Terminal termui.Terminal // Optional; nil creates real macOS OS terminal
	Version  string          // Shown in compact header (default "0.1")
	In       *os.File        // Optional stdin (default os.Stdin)
	Out      *os.File        // Optional stdout (default os.Stdout)
}
