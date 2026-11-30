package sdk

import "errors"

// Sentinel errors returned by the Hydrion SDK for predictable error classification
// across CLI, RPC, and programmatic Go callers.
var (
	ErrModelNotFound    = errors.New("hydrion/sdk: model not found")
	ErrModelAmbiguous   = errors.New("hydrion/sdk: model query is ambiguous")
	ErrAuthRequired     = errors.New("hydrion/sdk: provider credentials required")
	ErrProviderInvalid  = errors.New("hydrion/sdk: unsupported provider")
	ErrSessionNotFound  = errors.New("hydrion/sdk: session not found")
	ErrSessionAmbiguous = errors.New("hydrion/sdk: session query is ambiguous")
)

// DiagnosticSeverity classifies a non-fatal SDK discovery or configuration issue.
type DiagnosticSeverity string

const (
	SeverityWarning DiagnosticSeverity = "warning"
	SeverityError   DiagnosticSeverity = "error"
)

// Diagnostic reports a structured, non-fatal issue encountered while discovering
// local models, loading layered settings, or loading optional resources.
type Diagnostic struct {
	Severity DiagnosticSeverity `json:"severity"`
	Source   string             `json:"source"`
	Message  string             `json:"message"`
	Err      error              `json:"-"`
}
