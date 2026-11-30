package rpc

import (
	"context"
	"time"

	"hydrion"
	"hydrion/model"
)

// JSONSession is the minimal session contract required by one-shot JSON mode
// (WriteJSONMode). Both *hydrion.Session and SDK session adapters satisfy it.
type JSONSession interface {
	RunTurn(ctx context.Context, prompt string, onEvent func(hydrion.Event)) (hydrion.TurnResult, error)
}

// SessionBackend is the narrow active-session seam consumed by rpc.Server.
type SessionBackend interface {
	JSONSession
	Steer(text string) error
	FollowUp(text string) error
	ClearQueue() (steering, followUp []string)
	Abort()
	Compact(ctx context.Context, instructions string) (hydrion.CompactionResult, error)
	Messages() []hydrion.SequencedMessage
	State() StateData
}

// RuntimeBackend is the narrow runtime management seam consumed by rpc.Server.
// Package rpc intentionally avoids importing hydrion/sdk so core protocol types
// remain decoupled from SDK bootstrapping.
type RuntimeBackend interface {
	Session() SessionBackend
	ListModels(ctx context.Context) ([]ModelInfo, error)
	SetModel(ctx context.Context, req SetModelParams) (SetModelData, error)
	SetThinkingLevel(ctx context.Context, level string) (string, error)
	ListSessions(ctx context.Context, req ListSessionsParams) ([]SessionInfo, error)
	NewSession(ctx context.Context, req NewSessionParams) (StateData, error)
	SwitchSession(ctx context.Context, sessionID, traceRoot string) (StateData, error)
	ForkSession(ctx context.Context, req ForkParams) (ForkData, error)
	Close(ctx context.Context) error
}

// StateData is the wire payload returned by get_state, new_session, switch_session, and fork.state.
type StateData struct {
	ProtocolVersion int                 `json:"protocol_version"`
	SessionID       string              `json:"session_id"`
	WorkDir         string              `json:"work_dir"`
	TraceDir        string              `json:"trace_dir,omitempty"`
	TraceFile       string              `json:"trace_file,omitempty"`
	Provider        string              `json:"provider"`
	Model           string              `json:"model"`
	ReasoningEffort string              `json:"reasoning_effort,omitempty"`
	ReadOnly        bool                `json:"read_only"`
	Busy            bool                `json:"busy"`
	ActiveTurnID    string              `json:"active_turn_id,omitempty"`
	Turns           int                 `json:"turns"`
	Steps           int                 `json:"steps"`
	Messages        int                 `json:"messages"`
	PendingSteering int                 `json:"pending_steering"`
	PendingFollowUp int                 `json:"pending_follow_up"`
	TotalUsage      model.Usage         `json:"total_usage"`
	Sandbox         hydrion.SandboxSpec `json:"sandbox"`
}

// SequencedMessageView is one message item returned by get_messages.
type SequencedMessageView struct {
	Seq     int           `json:"seq"`
	Turn    int           `json:"turn"`
	Message model.Message `json:"message"`
}

// ModelInfo describes one discoverable model returned by list_models.
// Credentials and headers are intentionally absent from wire DTOs.
type ModelInfo struct {
	Provider       string   `json:"provider"`
	ID             string   `json:"id"`
	DisplayName    string   `json:"display_name,omitempty"`
	API            string   `json:"api"`
	Source         string   `json:"source,omitempty"`
	Reasoning      bool     `json:"reasoning"`
	ThinkingLevels []string `json:"thinking_levels,omitempty"`
	ContextWindow  int64    `json:"context_window,omitempty"`
}

// SessionInfo summarizes one saved session returned by list_sessions.
type SessionInfo struct {
	SessionID       string      `json:"session_id"`
	ParentSessionID string      `json:"parent_session_id,omitempty"`
	Provider        string      `json:"provider"`
	Model           string      `json:"model"`
	WorkDir         string      `json:"work_dir"`
	TraceRoot       string      `json:"trace_root"`
	Turns           int         `json:"turns"`
	Steps           int         `json:"steps"`
	FirstPrompt     string      `json:"first_prompt,omitempty"`
	TotalUsage      model.Usage `json:"total_usage"`
	UpdatedAt       time.Time   `json:"updated_at"`
}

// CompactionData is the wire payload for compact responses and compaction events.
type CompactionData struct {
	Performed     bool             `json:"performed"`
	Kind          hydrion.PassKind `json:"kind"`
	FirstKeptSeq  int              `json:"first_kept_seq"`
	CompartmentID int              `json:"compartment_id"`
	ArchivedCount int              `json:"archived_count"`
	Summary       string           `json:"summary"`
	Usage         model.Usage      `json:"usage"`
}

// CompactionDataFromResult converts a root hydrion.CompactionResult into CompactionData.
func CompactionDataFromResult(res hydrion.CompactionResult) CompactionData {
	return CompactionData{
		Performed:     res.Performed,
		Kind:          res.Kind,
		FirstKeptSeq:  res.FirstKeptSeq,
		CompartmentID: res.CompartmentID,
		ArchivedCount: res.ArchivedCount,
		Summary:       res.Summary,
		Usage:         res.Usage,
	}
}

// SetModelParams carries stdin parameters for the set_model command.
type SetModelParams struct {
	Model           string `json:"model"`
	Provider        string `json:"provider,omitempty"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

// SetModelData is the response payload for set_model.
type SetModelData struct {
	Provider        string `json:"provider"`
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

// ListSessionsParams carries stdin parameters for list_sessions.
type ListSessionsParams struct {
	WorkDir       string `json:"work_dir,omitempty"`
	AllWorkspaces bool   `json:"all_workspaces,omitempty"`
}

// NewSessionParams carries stdin parameters for new_session.
type NewSessionParams struct {
	WorkDir         string `json:"work_dir,omitempty"`
	Model           string `json:"model,omitempty"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	ReadOnly        *bool  `json:"read_only,omitempty"`
}

// ForkParams carries stdin parameters for fork.
// BeforeTurn and ThroughSeq are mutually exclusive; omitting both clones the full history.
type ForkParams struct {
	BeforeTurn int `json:"before_turn,omitempty"`
	ThroughSeq int `json:"through_seq,omitempty"`
}

// ForkData is the response payload for fork.
type ForkData struct {
	SessionID       string    `json:"session_id"`
	ParentSessionID string    `json:"parent_session_id"`
	ForkedFromSeq   int       `json:"forked_from_seq"`
	ForkedFromTurn  int       `json:"forked_from_turn,omitempty"`
	State           StateData `json:"state"`
}
