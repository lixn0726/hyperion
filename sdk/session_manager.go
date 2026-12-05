package sdk

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"hyperion"
)

// SessionMode specifies whether a session runs in memory, creates a new trace, or resumes an existing trace.
type SessionMode string

const (
	SessionModeInMemory SessionMode = "in_memory"
	SessionModeCreate   SessionMode = "create"
	SessionModeResume   SessionMode = "resume"
)

// SessionTarget describes the resolved persistence target for constructing or resuming a Session.
type SessionTarget struct {
	Mode         SessionMode
	WorkDir      string
	BaseTraceDir string
	TraceRoot    string
	SessionID    string
	ResumeMeta   *hyperion.SessionMeta
}

// ForkOptions configures how SessionManager.Fork or Runtime.Fork clones a prefix of a trace.
// At most one of BeforeTurn, UpToTurn, or UpToSeq may be > 0.
type ForkOptions struct {
	TargetWorkDir   string // Defaults to source session's WorkDir
	TargetTraceRoot string // Defaults to WorkspaceTraceDir(sm.baseTraceDir, TargetWorkDir)
	NewSessionID    string
	BeforeTurn      int // > 0: keeps turns < BeforeTurn (BeforeTurn == 1 produces a valid 0-turn fork)
	UpToTurn        int // > 0: inclusive turn cut (keeps turns <= UpToTurn)
	UpToSeq         int // > 0: inclusive seq cut; rejects mid-tool-pair cuts with hyperion.ErrInvalidForkBoundary
	AllWorkspaces   bool
}

// ReplayPlanOptions configures workspace and read-only inheritance when planning a trace replay.
type ReplayPlanOptions struct {
	WorkDirOverride  string
	ReadOnly         bool
	ReadOnlyExplicit bool
	// AllowWrites permits replaying steps from a writable session (re-executes side effects).
	AllowWrites   bool
	AllWorkspaces bool
}

// ReplayPlan contains the resolved trace location, metadata, workspace, and read-only mode for Replay.
type ReplayPlan struct {
	Location   hyperion.TracedSessionLocation
	Meta       hyperion.SessionMeta
	ReplayOpts hyperion.ReplayOptions
	WorkDir    string
	ReadOnly   bool
}

// SessionManager manages session trace locations, listing, lookup, resume, fork, inspect, and replay.
type SessionManager struct {
	baseTraceDir string
}

// DefaultTraceDir returns <homeDir>/.hyperion/traces (falling back to os.UserHomeDir when homeDir is blank).
func DefaultTraceDir(homeDir string) string {
	home := strings.TrimSpace(homeDir)
	if home == "" {
		if resolved, err := os.UserHomeDir(); err == nil {
			home = strings.TrimSpace(resolved)
		}
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".hyperion", "traces")
}

// DefaultWorkDir returns the current process working directory, falling back to ".".
func DefaultWorkDir() string {
	if wd, err := os.Getwd(); err == nil && strings.TrimSpace(wd) != "" {
		return wd
	}
	return "."
}

// NewSessionManager creates a SessionManager rooted at baseTraceDir (which may be empty for in-memory usage).
func NewSessionManager(baseTraceDir string) *SessionManager {
	return &SessionManager{baseTraceDir: strings.TrimSpace(baseTraceDir)}
}

// BaseTraceDir returns the manager's configured base trace directory.
func (m *SessionManager) BaseTraceDir() string {
	if m == nil {
		return ""
	}
	return m.baseTraceDir
}

// InMemory returns a non-persisted SessionTarget for workDir.
func (m *SessionManager) InMemory(workDir string) SessionTarget {
	return SessionTarget{
		Mode:    SessionModeInMemory,
		WorkDir: normalizeWorkDirPath(workDir),
	}
}

// Create builds a new-session SessionTarget. When explicitTraceDir is non-empty, traces
// are written directly into explicitTraceDir; otherwise they are workspace-bucketed under BaseTraceDir.
func (m *SessionManager) Create(workDir, explicitTraceDir string) SessionTarget {
	wd := normalizeWorkDirPath(workDir)
	baseDir := m.BaseTraceDir()

	var traceRoot string
	if trimmed := strings.TrimSpace(explicitTraceDir); trimmed != "" {
		traceRoot = trimmed
	} else if baseDir != "" {
		traceRoot = hyperion.WorkspaceTraceDir(baseDir, wd)
	}

	return SessionTarget{
		Mode:         SessionModeCreate,
		WorkDir:      wd,
		BaseTraceDir: baseDir,
		TraceRoot:    traceRoot,
	}
}

// ContinueRecent locates the most recent saved session in workDir (or across all workspaces).
func (m *SessionManager) ContinueRecent(workDir string, allWorkspaces bool) (SessionTarget, error) {
	return m.Open(workDir, "", allWorkspaces)
}

// Open resolves query (exact ID, unique prefix, "", or "latest") and loads its SessionMeta for resumption.
func (m *SessionManager) Open(workDir, query string, allWorkspaces bool) (SessionTarget, error) {
	loc, err := m.Find(workDir, query, allWorkspaces)
	if err != nil {
		return SessionTarget{}, err
	}
	loaded, err := hyperion.LoadTrace(loc.TraceRoot, loc.SessionID)
	if err != nil {
		return SessionTarget{}, err
	}
	meta := loaded.Meta
	effectiveWorkDir := normalizeWorkDirPath(firstNonEmpty(meta.WorkDir, loc.WorkDir, workDir))
	return SessionTarget{
		Mode:         SessionModeResume,
		WorkDir:      effectiveWorkDir,
		BaseTraceDir: m.BaseTraceDir(),
		TraceRoot:    loc.TraceRoot,
		SessionID:    loc.SessionID,
		ResumeMeta:   &meta,
	}, nil
}

// Fork copies a validated prefix of the session matching sourceQuery into a new v2 trace
// and returns a SessionTarget ready to resume the forked session.
func (m *SessionManager) Fork(preferredWorkDir, sourceQuery string, opts ForkOptions) (SessionTarget, error) {
	loc, err := m.Find(preferredWorkDir, sourceQuery, opts.AllWorkspaces)
	if err != nil {
		return SessionTarget{}, err
	}
	return m.forkFromLocation(loc.TraceRoot, loc.SessionID, firstNonEmpty(loc.WorkDir, preferredWorkDir), opts)
}

func (m *SessionManager) forkFromLocation(sourceTraceRoot, sourceSessionID, sourceWorkDir string, opts ForkOptions) (SessionTarget, error) {
	targetWorkDir := strings.TrimSpace(opts.TargetWorkDir)
	effectiveWorkDir := normalizeWorkDirPath(firstNonEmpty(targetWorkDir, sourceWorkDir))

	targetTraceRoot := strings.TrimSpace(opts.TargetTraceRoot)
	if targetTraceRoot == "" {
		if baseDir := m.BaseTraceDir(); baseDir != "" && effectiveWorkDir != "" {
			targetTraceRoot = hyperion.WorkspaceTraceDir(baseDir, effectiveWorkDir)
		} else {
			targetTraceRoot = sourceTraceRoot
		}
	}

	forkedLoc, err := hyperion.ForkTrace(sourceTraceRoot, sourceSessionID, hyperion.ForkTraceOptions{
		TargetTraceRoot: targetTraceRoot,
		NewSessionID:    opts.NewSessionID,
		WorkDir:         targetWorkDir,
		BeforeTurn:      opts.BeforeTurn,
		UpToTurn:        opts.UpToTurn,
		UpToSeq:         opts.UpToSeq,
	})
	if err != nil {
		return SessionTarget{}, err
	}

	loaded, err := hyperion.LoadTrace(forkedLoc.TraceRoot, forkedLoc.SessionID)
	if err != nil {
		return SessionTarget{}, err
	}
	meta := loaded.Meta
	return SessionTarget{
		Mode:         SessionModeResume,
		WorkDir:      normalizeWorkDirPath(firstNonEmpty(meta.WorkDir, effectiveWorkDir)),
		BaseTraceDir: m.BaseTraceDir(),
		TraceRoot:    forkedLoc.TraceRoot,
		SessionID:    forkedLoc.SessionID,
		ResumeMeta:   &meta,
	}, nil
}

// List discovers saved sessions under BaseTraceDir, optionally filtered to filterWorkDir unless includeAll is true.
func (m *SessionManager) List(filterWorkDir string, includeAll bool) ([]hyperion.TracedSessionLocation, error) {
	baseDir := m.BaseTraceDir()
	if baseDir == "" {
		return nil, errors.New("hyperion/sdk: trace directory is required to list sessions")
	}
	return hyperion.DiscoverTraces(baseDir, strings.TrimSpace(filterWorkDir), includeAll)
}

// Find resolves query against saved sessions under BaseTraceDir, classifying missing
// and ambiguous matches with ErrSessionNotFound and ErrSessionAmbiguous.
func (m *SessionManager) Find(preferredWorkDir, query string, allWorkspaces bool) (hyperion.TracedSessionLocation, error) {
	baseDir := m.BaseTraceDir()
	if baseDir == "" {
		return hyperion.TracedSessionLocation{}, fmt.Errorf("%w: trace directory is required", ErrSessionNotFound)
	}
	scopeDir := strings.TrimSpace(preferredWorkDir)
	if allWorkspaces {
		scopeDir = ""
	}
	loc, err := hyperion.FindTraceLocation(baseDir, scopeDir, query)
	if err != nil {
		return hyperion.TracedSessionLocation{}, classifySessionFindError(err)
	}
	return loc, nil
}

// ReadHistory locates query and loads its full persisted trace history.
func (m *SessionManager) ReadHistory(preferredWorkDir, query string, allWorkspaces bool) (*hyperion.LoadedTrace, error) {
	loc, err := m.Find(preferredWorkDir, query, allWorkspaces)
	if err != nil {
		return nil, err
	}
	return hyperion.LoadTrace(loc.TraceRoot, loc.SessionID)
}

// Inspect locates query and returns a reconstructed SessionInspection for auditing.
func (m *SessionManager) Inspect(preferredWorkDir, query string, allWorkspaces bool) (*hyperion.SessionInspection, error) {
	loc, err := m.Find(preferredWorkDir, query, allWorkspaces)
	if err != nil {
		return nil, err
	}
	return hyperion.InspectTrace(loc.TraceRoot, loc.SessionID)
}

// PlanReplay resolves query and determines the effective workspace and read-only policy
// (auto-inheriting workspace-ro unless opts.ReadOnlyExplicit overrides it).
func (m *SessionManager) PlanReplay(preferredWorkDir, query string, opts ReplayPlanOptions) (ReplayPlan, error) {
	loc, err := m.Find(preferredWorkDir, query, opts.AllWorkspaces)
	if err != nil {
		return ReplayPlan{}, err
	}
	loaded, err := hyperion.LoadTrace(loc.TraceRoot, loc.SessionID)
	if err != nil {
		return ReplayPlan{}, err
	}

	var replayOpts hyperion.ReplayOptions
	if override := strings.TrimSpace(opts.WorkDirOverride); override != "" {
		replayOpts.WorkDir = override
	}
	replayOpts.AllowWrites = opts.AllowWrites
	sessionReadOnly := strings.TrimSpace(loaded.Meta.Sandbox.Filesystem) == hyperion.FilesystemWorkspaceRO
	effectiveReadOnly := opts.ReadOnly || (!opts.ReadOnlyExplicit && sessionReadOnly)

	return ReplayPlan{
		Location:   loc,
		Meta:       loaded.Meta,
		ReplayOpts: replayOpts,
		WorkDir:    firstNonEmpty(replayOpts.WorkDir, loaded.Meta.WorkDir, loc.WorkDir),
		ReadOnly:   effectiveReadOnly,
	}, nil
}

// Replay executes either one step (stepNum > 0) or all recorded code steps (stepNum == 0)
// from plan inside sandbox sb.
func (m *SessionManager) Replay(ctx context.Context, sb hyperion.Sandbox, plan ReplayPlan, stepNum int) ([]hyperion.ExecResult, error) {
	return hyperion.ReplayTraceWithOptions(ctx, sb, plan.Location.TraceRoot, plan.Location.SessionID, stepNum, plan.ReplayOpts)
}

// ParseReplayTarget parses "<session>", "<session>:<step>", or "<session>" with a single
// positional step argument into a session query and 1-based step number (0 for all steps).
func ParseReplayTarget(rawTarget string, extraArgs []string) (sessionQuery string, stepNum int, err error) {
	trimmed := strings.TrimSpace(rawTarget)
	if trimmed == "" {
		return "", 0, errors.New("session query is required for -replay")
	}
	if colonIdx := strings.LastIndexByte(trimmed, ':'); colonIdx >= 0 {
		if len(extraArgs) > 0 {
			return "", 0, fmt.Errorf("unexpected positional arguments with %q: %s", trimmed, strings.Join(extraArgs, " "))
		}
		sessionPart := strings.TrimSpace(trimmed[:colonIdx])
		stepPart := strings.TrimSpace(trimmed[colonIdx+1:])
		parsedStep, convErr := strconv.Atoi(stepPart)
		if sessionPart == "" || convErr != nil || parsedStep <= 0 {
			return "", 0, fmt.Errorf("invalid -replay target %q (expected '<session>' or '<session>:<positive_step>')", rawTarget)
		}
		return sessionPart, parsedStep, nil
	}
	if len(extraArgs) == 0 {
		return trimmed, 0, nil
	}
	if len(extraArgs) > 1 {
		return "", 0, fmt.Errorf("unexpected extra arguments for -replay: %s", strings.Join(extraArgs, " "))
	}
	parsedStep, convErr := strconv.Atoi(strings.TrimSpace(extraArgs[0]))
	if convErr != nil || parsedStep <= 0 {
		return "", 0, fmt.Errorf("invalid -replay step %q (must be a positive integer)", extraArgs[0])
	}
	return trimmed, parsedStep, nil
}

func classifySessionFindError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if strings.Contains(msg, "is ambiguous") {
		return fmt.Errorf("%w: %w", ErrSessionAmbiguous, err)
	}
	if strings.Contains(msg, "no saved session") {
		return fmt.Errorf("%w: %w", ErrSessionNotFound, err)
	}
	return err
}

func normalizeWorkDirPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		trimmed = DefaultWorkDir()
	}
	if abs, err := filepath.Abs(trimmed); err == nil {
		return abs
	}
	return trimmed
}
