// session.go owns Session construction, resume hydration, configuration, and teardown:
//   - NewSession / ResumeSession: assemble static prompt, BuiltInToolDefs, ContextManager, and ExtensionRegistry.
//   - AddEventSink / Stats / Compact / SetModel / Close: thread-safe inspection, live event fan-out, and LIFO release.
package hyperion

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hyperion/model"
)

const (
	sessionStateIdle   int32 = 0
	sessionStateBusy   int32 = 1
	sessionStateClosed int32 = 2
)

var (
	// ErrSessionBusy indicates another session operation (RunTurn, Compact, SetModel, or Close) is already in progress.
	ErrSessionBusy = errors.New("hyperion: session operation already in progress")
	// ErrSessionClosed indicates the session has already been closed.
	ErrSessionClosed = errors.New("hyperion: session is closed")
)

// CloseHook runs during Session.Close after sandbox teardown and before trace finalization.
type CloseHook func(ctx context.Context) error

// Config configures a code-first harness Session.
type Config struct {
	Model, WorkDir, TraceDir, SessionID string
	MaxSteps, MaxTokens                 int
	// MaxTextOnlyContinuations caps the TOTAL number of internal text-only
	// continuations per turn (see textOnlyContinuationCaps): back-to-back
	// no-tool nudges are separately capped at 2 in a row, reset by any
	// tool_use. Zero means the default total (12); a negative value (e.g. -1)
	// disables the guard entirely.
	MaxTextOnlyContinuations   int
	ReasoningEffort            string
	DumpLLMRequests, ReadOnly  bool
	SafetyMode                 SafetyMode
	SandboxRuntime             SandboxRuntime
	Approver                   Approver
	SynthesizeOnMaxSteps       bool
	SDKDecls                   string
	SystemPromptPrefixOverride string
	Bridge                     *HostBridge
	OnSandboxClose             []SandboxCloseHook
	Context                    ContextPolicy
	Extensions                 []Extension
	EventSinks                 []func(Event)
	TraceObservers             []TraceObserver
	OnClose                    []CloseHook
}

// SessionStats summarizes live session counters, active model settings, and cumulative usage.
//
// ContextWindow is the model context window the compaction policy is actually
// using and PromptTokens is the prompt size of the most recent model call, i.e.
// the closest single reading of "how full the context is". Both are reported so
// a caller never has to re-derive the window by name or mistake the cumulative
// TotalUsage ledger for the current occupancy.
type SessionStats struct {
	Turns, Steps, Messages, ProjectedMessages int
	Provider                                  string
	Model, ReasoningEffort                    string
	TotalUsage                                model.Usage
	ContextWindow                             int64
	PromptTokens                              int64
}

// BuiltInToolDefs returns the static built-in tool schemas exposed to the model.
// Keeping tool definitions deterministic across turns preserves prompt cache prefixes.
func BuiltInToolDefs() []model.ToolDef {
	return []model.ToolDef{RunCodeToolDef(), EditFileToolDef(), SearchHistoryToolDef()}
}

func builtInToolDefsForMode(readOnly bool) []model.ToolDef {
	if readOnly {
		return []model.ToolDef{RunCodeToolDef(), SearchHistoryToolDef()}
	}
	return BuiltInToolDefs()
}

func builtInToolDefsForSpec(spec SandboxSpec, readOnly bool) []model.ToolDef {
	if readOnly || isNoFilesystemSpec(spec) {
		return []model.ToolDef{RunCodeToolDef(), SearchHistoryToolDef()}
	}
	return BuiltInToolDefs()
}

// Session owns conversation state, static prompt/tools, context compaction, extensions, and trace persistence.
type Session struct {
	metaMu                             sync.RWMutex
	client                             model.Client
	sandbox                            Sandbox
	cfg                                Config
	bridge                             *HostBridge
	prelude                            RuntimePrelude
	systemPrompt                       string
	messages                           []SequencedMessage // append-only transcript
	lastMsgSeq, turns, steps, llmCalls int
	hasBaseline                        bool
	lastInputTokens                    int64
	lastResponseAt                     time.Time
	contextMgr                         *ContextManager
	extensions                         *ExtensionRegistry
	trace                              traceSink
	queue                              turnQueue
	opState                            atomic.Int32
	totalUsage                         model.Usage
	sinkMu                             sync.RWMutex
	eventSinks                         []eventSinkEntry
	nextSinkID                         uint64
	closeHooks                         []CloseHook
	activeMu                           sync.Mutex
	activeCancel                       context.CancelFunc
	activeAborted                      bool
	activeTurnID                       string
}

// NewSession validates dependencies, builds the static system prompt, registers extensions, and initializes tracing.
func NewSession(client model.Client, sandbox Sandbox, cfg Config) (*Session, error) {
	if err := validateSessionDeps(client, sandbox); err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.Model) == "" {
		return nil, errors.New("hyperion: model name is required")
	}
	cfg.WorkDir = resolveWorkDir(cfg.WorkDir)
	cfg.MaxSteps = cmp.Or(max(0, cfg.MaxSteps), defaultMaxSteps)
	if strings.TrimSpace(cfg.SessionID) == "" {
		cfg.SessionID = generateSessionID()
	}
	normalizeSessionModeConfig(&cfg, sandbox)
	sandbox = prepareSessionSandbox(sandbox, cfg)

	var trace traceSink = noopTraceSink{}
	if strings.TrimSpace(cfg.TraceDir) != "" {
		tw, err := NewTraceWriter(cfg.TraceDir, cfg.SessionID, SessionMeta{
			SessionID:       cfg.SessionID,
			Provider:        client.Provider(),
			Model:           cfg.Model,
			ReasoningEffort: strings.TrimSpace(cfg.ReasoningEffort),
			WorkDir:         cfg.WorkDir,
			GitHead:         detectGitHead(cfg.WorkDir),
			SafetyMode:      cfg.SafetyMode,
			SandboxRuntime:  cfg.SandboxRuntime,
			Sandbox:         sandbox.Spec(),
		})
		if err != nil {
			return nil, err
		}
		tw.SetDumpLLMRequests(cfg.DumpLLMRequests)
		registerTraceObservers(tw, cfg.TraceObservers)
		trace = tw
	}

	sess, err := assembleSession(client, sandbox, cfg, trace, cfg.SDKDecls)
	if err != nil {
		_ = trace.Close()
		return nil, err
	}
	_ = trace.SavePromptSnapshot(sess.PromptSnapshot())
	return sess, nil
}

// ResumeSession loads persisted state for sessionID from cfg.TraceDir, hydrates context state,
// and opens trace.jsonl in append mode for subsequent turns.
func ResumeSession(client model.Client, sandbox Sandbox, cfg Config, sessionID string) (*Session, error) {
	if err := validateSessionDeps(client, sandbox); err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.TraceDir) == "" {
		return nil, errors.New("hyperion: trace directory is required")
	}
	if strings.TrimSpace(sessionID) == "" {
		return nil, errors.New("hyperion: session id is required")
	}

	loaded, err := LoadTrace(cfg.TraceDir, sessionID)
	if err != nil {
		return nil, err
	}
	tw, err := OpenTraceWriter(cfg.TraceDir, sessionID)
	if err != nil {
		return nil, err
	}

	cfg.WorkDir = resolveWorkDir(cmp.Or(strings.TrimSpace(cfg.WorkDir), loaded.Meta.WorkDir))
	cfg.Model = cmp.Or(strings.TrimSpace(cfg.Model), loaded.Meta.Model)
	if cfg.Model == "" {
		_ = tw.Close()
		return nil, errors.New("hyperion: model name is required")
	}
	cfg.ReasoningEffort = cmp.Or(strings.TrimSpace(cfg.ReasoningEffort), loaded.Meta.ReasoningEffort)
	if cfg.SafetyMode == "" && !cfg.ReadOnly && loaded.Meta.SafetyMode != "" {
		cfg.SafetyMode = loaded.Meta.SafetyMode
	}
	if cfg.SandboxRuntime == "" && loaded.Meta.SandboxRuntime != "" {
		cfg.SandboxRuntime = loaded.Meta.SandboxRuntime
	}
	normalizeSessionModeConfig(&cfg, sandbox)
	cfg.MaxSteps = cmp.Or(max(0, cfg.MaxSteps), defaultMaxSteps)
	cfg.SessionID = loaded.Meta.SessionID
	tw.SetDumpLLMRequests(cfg.DumpLLMRequests)
	registerTraceObservers(tw, cfg.TraceObservers)

	if cfg.Model != loaded.Meta.Model || cfg.ReasoningEffort != loaded.Meta.ReasoningEffort {
		_ = tw.RecordModelChange(ModelChangeRecord{
			Turn:            loaded.Turns,
			Provider:        client.Provider(),
			Model:           cfg.Model,
			ReasoningEffort: cfg.ReasoningEffort,
		})
	}
	sandbox = prepareSessionSandbox(sandbox, cfg)
	if (cfg.SafetyMode != "" && cfg.SafetyMode != loaded.Meta.SafetyMode) ||
		(cfg.SandboxRuntime != "" && cfg.SandboxRuntime != loaded.Meta.SandboxRuntime) {
		specCopy := sandbox.Spec()
		_ = tw.RecordModeChange(ModeChangeRecord{
			Turn:           loaded.Turns,
			SafetyMode:     cfg.SafetyMode,
			SandboxRuntime: cfg.SandboxRuntime,
			Sandbox:        &specCopy,
		})
	}

	savedSnap, _ := tw.LoadPromptSnapshot()
	// Never inherit savedSnap.SDKDecls when cfg.Bridge == nil: without an attached
	// HostBridge, BuildRuntimePrelude does not inject globalThis.host, so advertising
	// stale host.* / MCP declarations in the system prompt would cause runtime errors
	// (e.g. resuming with -no-mcp or disconnected MCP servers).
	sess, err := assembleSession(client, sandbox, cfg, tw, cfg.SDKDecls)
	if err != nil {
		_ = tw.Close()
		return nil, err
	}
	if len(cfg.Extensions) == 0 && cfg.Bridge == nil && strings.TrimSpace(cfg.SDKDecls) == "" &&
		strings.TrimSpace(cfg.SystemPromptPrefixOverride) == "" &&
		savedSnap != nil && savedSnap.Sandbox == sess.effectiveSpec() &&
		!hasHostSDKDecls(savedSnap.SDKDecls) {
		if savedSnap.RuntimeDecls != "" {
			sess.prelude.HelperDecls = savedSnap.RuntimeDecls
		}
		if savedSnap.SystemPrompt != "" {
			sess.systemPrompt = savedSnap.SystemPrompt
		}
	}
	if len(loaded.Transcript) > 0 {
		sess.messages = CloneSequencedMessages(loaded.Transcript)
	} else {
		sess.messages = CloneSequencedMessages(loaded.SequencedMessages)
	}
	sess.lastMsgSeq = loaded.LastSeq
	sess.totalUsage = loaded.TotalUsage
	sess.turns = loaded.Turns
	sess.steps = loaded.Steps
	sess.llmCalls = max(loaded.LLMCalls, countSavedLLMCalls(tw.Dir()))
	sess.contextMgr.HydrateFromTrace(loaded.SessionEnvHeader, loaded.LatestCompaction, loaded.Compartments, loaded.ToolArtifacts)
	sess.hasBaseline = sess.contextMgr.HasBaseline()
	return sess, nil
}

func validateSessionDeps(client model.Client, sandbox Sandbox) error {
	if client == nil {
		return errors.New("hyperion: model client is required")
	}
	if sandbox == nil {
		return errors.New("hyperion: sandbox is required")
	}
	return nil
}

func prepareSessionSandbox(sandbox Sandbox, cfg Config) Sandbox {
	if cfg.ReadOnly {
		sandbox = withReadOnlySpec(sandbox)
	}
	if len(cfg.OnSandboxClose) > 0 {
		// Wrap CloseHook at the outermost layer so Session.Close invokes cleanup callbacks uniformly.
		sandbox = WithCloseHooks(sandbox, cfg.OnSandboxClose...)
	}
	return sandbox
}

func assembleSession(client model.Client, sandbox Sandbox, cfg Config, trace traceSink, sdkHint string) (*Session, error) {
	if cfg.ReadOnly {
		sandbox = withReadOnlySpec(sandbox)
	}
	sess := &Session{
		client:     client,
		sandbox:    sandbox,
		cfg:        cfg,
		bridge:     cfg.Bridge,
		trace:      trace,
		closeHooks: slices.Clone(cfg.OnClose),
	}
	spec := sess.effectiveSpec()
	sess.contextMgr = NewContextManager(
		cfg.Context,
		sess.activeModelConfig,
		func(rec CompactionRecord) error {
			err := sess.trace.RecordCompaction(rec)
			sess.advanceLastSeq(sess.trace.LastSeq())
			return err
		},
		func(usage model.Usage) { sess.addTotalUsage(usage) },
	)
	sess.contextMgr.SetRecordCompartment(sess.trace.RecordCompartment)
	sess.contextMgr.SetOnCompacted(func(res CompactionResult) {
		if res.Performed {
			sess.recordBaselineState(true)
		}
	})
	ordered := append([]Extension{sess.contextMgr}, cfg.Extensions...)
	reg, err := NewExtensionRegistry(ordered...)
	if err != nil {
		return nil, err
	}
	if err := reg.SetReservedToolNames(runCodeToolName, editFileToolName, searchHistoryToolName); err != nil {
		_ = reg.Close(context.Background())
		return nil, err
	}
	sess.extensions = reg
	sess.prelude = BuildRuntimePrelude(spec, cfg.Bridge, sdkHint, reg.snapshot()...)
	if trace != nil {
		trace.SetPreludeCode(sess.prelude.Code)
	}
	sess.systemPrompt = BuildSystemPromptWithOptions(SystemPromptOptions{
		Sandbox:           spec,
		RuntimeDecls:      sess.prelude.HelperDecls,
		RuntimeGuidelines: sess.prelude.HelperGuidelines,
		ActiveTools:       sess.activeTools(),
		ExtraGuidelines:   reg.SystemPromptGuidelines(),
		SDKDecls:          sess.prelude.HostDecls,
		PrefixOverride:    cfg.SystemPromptPrefixOverride,
		Sections:          reg.SystemPromptSections(),
	})
	for _, sink := range cfg.EventSinks {
		if sink != nil {
			_ = sess.AddEventSink(sink)
		}
	}
	return sess, nil
}

func hasHostSDKDecls(decls string) bool {
	trimmed := strings.TrimSpace(decls)
	return trimmed != "" && trimmed != defaultSDKDecls
}

func normalizeSessionModeConfig(cfg *Config, sandbox Sandbox) {
	if cfg == nil {
		return
	}
	if cfg.SafetyMode == SafetyModeReadOnly {
		cfg.ReadOnly = true
	} else if cfg.ReadOnly && cfg.SafetyMode == "" {
		cfg.SafetyMode = SafetyModeReadOnly
	}
	if cfg.SandboxRuntime == "" && sandbox != nil {
		switch strings.ToLower(strings.TrimSpace(sandbox.Spec().Name)) {
		case "local-bun":
			cfg.SandboxRuntime = SandboxRuntimeBun
		case "quickjs":
			cfg.SandboxRuntime = SandboxRuntimeQuickJS
		}
	}
}

func (s *Session) isReadOnly() bool {
	s.metaMu.RLock()
	ro := s.cfg.ReadOnly || s.cfg.SafetyMode == SafetyModeReadOnly
	sb := s.sandbox
	s.metaMu.RUnlock()
	return ro || (sb != nil && isReadOnlySpec(sb.Spec()))
}

func (s *Session) effectiveSpec() SandboxSpec {
	s.metaMu.RLock()
	ro := s.cfg.ReadOnly || s.cfg.SafetyMode == SafetyModeReadOnly
	sb := s.sandbox
	s.metaMu.RUnlock()
	var spec SandboxSpec
	if sb != nil {
		spec = sb.Spec()
	}
	if ro && !isNoFilesystemSpec(spec) {
		spec.Filesystem = FilesystemWorkspaceRO
	}
	return spec
}

func (s *Session) activeTools() []model.ToolDef {
	builtInDefs := builtInToolDefsForSpec(s.effectiveSpec(), s.isReadOnly())
	builtIns := make([]model.ToolDef, 0, len(builtInDefs))
	for _, td := range builtInDefs {
		builtIns = append(builtIns, wrapToolWithIntent(td))
	}
	if s.extensions == nil {
		return builtIns
	}
	extTools := s.extensions.Tools()
	if len(extTools) == 0 {
		return builtIns
	}
	seen := make(map[string]struct{}, len(builtIns)+len(extTools))
	merged := make([]model.ToolDef, 0, len(builtIns)+len(extTools))
	for _, td := range builtIns {
		seen[td.Name] = struct{}{}
		merged = append(merged, td)
	}
	// Direct LLM tools keep their host-side schema verbatim: no required
	// `intent` injection (see isIntentExemptTool).
	intentExempt := s.intentExemptToolNames()
	for _, td := range extTools {
		name := strings.TrimSpace(td.Name)
		if _, dup := seen[name]; name == "" || dup {
			continue
		}
		seen[name] = struct{}{}
		if _, exempt := intentExempt[name]; exempt || isIntentExemptDirectToolName(name) {
			merged = append(merged, td)
			continue
		}
		merged = append(merged, wrapToolWithIntent(td))
	}
	return merged
}

func (s *Session) beginOperation() (func(), error) {
	for {
		switch s.opState.Load() {
		case sessionStateClosed:
			return nil, ErrSessionClosed
		case sessionStateBusy:
			return nil, ErrSessionBusy
		default:
			if s.opState.CompareAndSwap(sessionStateIdle, sessionStateBusy) {
				return func() { s.opState.CompareAndSwap(sessionStateBusy, sessionStateIdle) }, nil
			}
		}
	}
}

// SystemPrompt returns the immutable system prompt used across all turns.
func (s *Session) SystemPrompt() string { return s.systemPrompt }

// PromptSnapshot returns the session's static prompt, tool schemas, runtime helpers, and host SDK declarations.
func (s *Session) PromptSnapshot() PromptSnapshot {
	client, modelName, _ := s.activeModelConfig()
	return PromptSnapshot{
		SessionID:    s.cfg.SessionID,
		Provider:     client.Provider(),
		Model:        modelName,
		WorkDir:      s.cfg.WorkDir,
		Sandbox:      s.effectiveSpec(),
		SystemPrompt: s.systemPrompt,
		Tools:        s.activeTools(),
		RuntimeDecls: s.prelude.HelperDecls,
		SDKDecls:     s.prelude.HostDecls,
	}
}

// SessionID returns the session identifier.
func (s *Session) SessionID() string { return s.cfg.SessionID }

// WorkDir returns the configured workspace directory for this session.
func (s *Session) WorkDir() string { return s.cfg.WorkDir }

// Extensions returns the session's active ExtensionRegistry.
func (s *Session) Extensions() *ExtensionRegistry { return s.extensions }

// SetModel switches the active model client, model ID, and reasoning effort mid-session
// and records a model_change event in the session trace.
func (s *Session) SetModel(client model.Client, modelName, reasoningEffort string) error {
	release, err := s.beginOperation()
	if err != nil {
		return err
	}
	defer release()
	if client == nil {
		return errors.New("hyperion: model client is required")
	}
	trimmedModel := strings.TrimSpace(modelName)
	if trimmedModel == "" {
		return errors.New("hyperion: model name is required")
	}
	trimmedEffort := strings.TrimSpace(reasoningEffort)
	s.metaMu.Lock()
	s.client, s.cfg.Model, s.cfg.ReasoningEffort = client, trimmedModel, trimmedEffort
	currentTurn := s.turns
	s.metaMu.Unlock()
	return s.trace.RecordModelChange(ModelChangeRecord{
		Turn:            currentTurn,
		Provider:        client.Provider(),
		Model:           trimmedModel,
		ReasoningEffort: trimmedEffort,
	})
}

// SetReasoningEffort updates the active reasoning effort mid-session without changing the
// model client or model ID, and records a model_change event in the session trace.
func (s *Session) SetReasoningEffort(level string) error {
	release, err := s.beginOperation()
	if err != nil {
		return err
	}
	defer release()
	trimmedEffort := strings.TrimSpace(level)
	s.metaMu.Lock()
	s.cfg.ReasoningEffort = trimmedEffort
	client, modelName, currentTurn := s.client, s.cfg.Model, s.turns
	s.metaMu.Unlock()
	var provider string
	if client != nil {
		provider = client.Provider()
	}
	return s.trace.RecordModelChange(ModelChangeRecord{
		Turn:            currentTurn,
		Provider:        provider,
		Model:           modelName,
		ReasoningEffort: trimmedEffort,
	})
}

// Compact forces an immediate HARD baseline compaction into m[0] and persists a CompactionRecord.
func (s *Session) Compact(ctx context.Context) (CompactionResult, error) {
	return s.CompactWithInstructions(ctx, "")
}

// Messages returns a concurrency-safe deep clone of the full append-only transcript.
// Compaction never deletes from this history; use ProjectedMessages for the wire view.
func (s *Session) Messages() []SequencedMessage {
	if s == nil {
		return nil
	}
	return s.snapshotMessages()
}

// Transcript is an alias for Messages: the complete append-only history.
func (s *Session) Transcript() []SequencedMessage { return s.Messages() }

// ProjectedMessages returns the compacted wire view (m0/m1 summaries + uncovered tail)
// that would be sent to the LLM, without mutating the transcript.
func (s *Session) ProjectedMessages() []SequencedMessage {
	if s == nil {
		return nil
	}
	transcript := s.snapshotMessages()
	if s.contextMgr == nil {
		return transcript
	}
	return s.contextMgr.ProjectedMessages(transcript)
}

// Abort idempotently cancels an active RunTurn, Compact, or CompactWithInstructions call,
// returning true if an in-flight operation was newly signaled to cancel.
func (s *Session) Abort() bool {
	if s == nil {
		return false
	}
	s.activeMu.Lock()
	cancel := s.activeCancel
	alreadyAborted := s.activeAborted
	if cancel != nil && !alreadyAborted {
		s.activeAborted = true
	}
	s.activeMu.Unlock()
	if cancel == nil || alreadyAborted {
		return false
	}
	cancel()
	return true
}

// ActiveTurnID returns the stable turn identifier ("t<N>") while a turn is running, or "" otherwise.
func (s *Session) ActiveTurnID() string {
	if s == nil {
		return ""
	}
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	return s.activeTurnID
}

// EffectiveSessionEnv returns the rendered <session_env> block for this session's
// workspace, effective sandbox specification, and registered PromptContributor extensions.
func (s *Session) EffectiveSessionEnv() string {
	if s == nil {
		return ""
	}
	var envSections []string
	if s.extensions != nil {
		envSections = s.extensions.SessionEnvSections(s.cfg.WorkDir)
	}
	return BuildSessionEnvBlockWithSections(s.cfg.WorkDir, s.effectiveSpec(), envSections...)
}

// AddTraceObserver registers obs on the session's TraceWriter and returns an idempotent
// unsubscribe function (a no-op when tracing is disabled).
func (s *Session) AddTraceObserver(obs TraceObserver) func() {
	if s == nil || obs == nil || s.trace == nil {
		return func() {}
	}
	return s.trace.AddObserver(obs)
}

// Provider returns the active model client's provider identifier.
func (s *Session) Provider() string {
	if s == nil {
		return ""
	}
	client, _, _ := s.activeModelConfig()
	if client == nil {
		return ""
	}
	return client.Provider()
}

// IsBusy reports whether an exclusive session operation is currently running.
func (s *Session) IsBusy() bool {
	return s != nil && s.opState.Load() == sessionStateBusy
}

// IsClosed reports whether the session has been closed.
func (s *Session) IsClosed() bool {
	return s != nil && s.opState.Load() == sessionStateClosed
}

// SafetyMode returns the active SafetyMode for this session (or "" if unset on raw NewSession).
func (s *Session) SafetyMode() SafetyMode {
	if s == nil {
		return ""
	}
	s.metaMu.RLock()
	mode := s.cfg.SafetyMode
	ro := s.cfg.ReadOnly
	s.metaMu.RUnlock()
	if mode == "" && ro {
		return SafetyModeReadOnly
	}
	return mode
}

// SandboxRuntime returns the active SandboxRuntime for this session.
func (s *Session) SandboxRuntime() SandboxRuntime {
	if s == nil {
		return ""
	}
	s.metaMu.RLock()
	rt := s.cfg.SandboxRuntime
	s.metaMu.RUnlock()
	return rt
}

// SandboxSpec returns the effective SandboxSpec advertised by the active sandbox.
func (s *Session) SandboxSpec() SandboxSpec {
	if s == nil {
		return SandboxSpec{}
	}
	return s.effectiveSpec()
}

// ApplySandboxTransition atomically switches safety mode, sandbox runtime, sandbox instance,
// and optional HostBridge while idle, refreshing prelude and system prompt only when capability
// surfaces change, and persists a mode_change trace event. It returns the previous Sandbox if replaced.
func (s *Session) ApplySandboxTransition(
	mode SafetyMode,
	runtime SandboxRuntime,
	newSandbox Sandbox,
	newBridge *HostBridge,
	sdkHint string,
) (Sandbox, error) {
	release, err := s.beginOperation()
	if err != nil {
		return nil, err
	}
	defer release()

	s.metaMu.Lock()
	prevSandbox := s.sandbox
	effectiveMode := mode
	if effectiveMode == "" {
		effectiveMode = s.cfg.SafetyMode
	}
	effectiveRuntime := runtime
	if effectiveRuntime == "" {
		effectiveRuntime = s.cfg.SandboxRuntime
	}
	nextSandbox := newSandbox
	if nextSandbox == nil {
		nextSandbox = s.sandbox
	}
	nextCfg := s.cfg
	nextCfg.SafetyMode = effectiveMode
	nextCfg.ReadOnly = effectiveMode == SafetyModeReadOnly
	nextCfg.SandboxRuntime = effectiveRuntime
	nextCfg.Bridge = newBridge
	if strings.TrimSpace(sdkHint) != "" {
		nextCfg.SDKDecls = sdkHint
	}
	if nextSandbox != prevSandbox {
		nextSandbox = prepareSessionSandbox(nextSandbox, nextCfg)
	} else if nextCfg.ReadOnly {
		nextSandbox = withReadOnlySpec(nextSandbox)
	}

	s.cfg = nextCfg
	s.sandbox = nextSandbox
	s.bridge = newBridge
	currentTurn := s.turns
	s.metaMu.Unlock()

	spec := s.effectiveSpec()
	var extSnapshot []Extension
	var extGuidelines []string
	var extSections []string
	if s.extensions != nil {
		extSnapshot = s.extensions.snapshot()
		extGuidelines = s.extensions.SystemPromptGuidelines()
		extSections = s.extensions.SystemPromptSections()
	}
	newPrelude := BuildRuntimePrelude(spec, newBridge, nextCfg.SDKDecls, extSnapshot...)
	newPrompt := BuildSystemPromptWithOptions(SystemPromptOptions{
		Sandbox:           spec,
		RuntimeDecls:      newPrelude.HelperDecls,
		RuntimeGuidelines: newPrelude.HelperGuidelines,
		ActiveTools:       s.activeTools(),
		ExtraGuidelines:   extGuidelines,
		SDKDecls:          newPrelude.HostDecls,
		PrefixOverride:    nextCfg.SystemPromptPrefixOverride,
		Sections:          extSections,
	})

	s.metaMu.Lock()
	promptChanged := newPrompt != s.systemPrompt
	s.prelude = newPrelude
	s.systemPrompt = newPrompt
	s.metaMu.Unlock()

	if s.trace != nil {
		s.trace.SetPreludeCode(newPrelude.Code)
		if promptChanged {
			_ = s.trace.SavePromptSnapshot(s.PromptSnapshot())
		}
		specCopy := spec
		if err := s.trace.RecordModeChange(ModeChangeRecord{
			Turn:           currentTurn,
			SafetyMode:     effectiveMode,
			SandboxRuntime: effectiveRuntime,
			Sandbox:        &specCopy,
		}); err != nil {
			if nextSandbox != prevSandbox {
				return prevSandbox, err
			}
			return nil, err
		}
	}

	if nextSandbox != prevSandbox {
		return prevSandbox, nil
	}
	return nil, nil
}

// IsReadOnly reports whether the session is effectively running in read-only mode.
func (s *Session) IsReadOnly() bool {
	return s != nil && s.isReadOnly()
}

// Stats returns an atomic, concurrency-safe snapshot of session counters, model settings, and usage.
func (s *Session) Stats() SessionStats {
	s.metaMu.RLock()
	msgCount := len(s.messages)
	transcriptSnap := CloneSequencedMessages(s.messages)
	client := s.client
	modelName := s.cfg.Model
	promptTokens := s.lastInputTokens
	stats := SessionStats{
		Turns:           s.turns,
		Steps:           s.steps,
		Messages:        msgCount,
		Model:           modelName,
		ReasoningEffort: s.cfg.ReasoningEffort,
		TotalUsage:      s.totalUsage,
		PromptTokens:    promptTokens,
	}
	s.metaMu.RUnlock()
	if s.contextMgr != nil {
		stats.ContextWindow = s.contextMgr.EffectiveContextWindow(modelName)
		stats.ProjectedMessages = len(s.contextMgr.ProjectedMessages(transcriptSnap))
	} else {
		stats.ProjectedMessages = msgCount
	}
	if client != nil {
		stats.Provider = client.Provider()
	}
	return stats
}

// ContextWindowTokens returns the model context window the compaction policy is using.
// It is the value callers should render as the context gauge denominator; it comes from
// the resolved ModelSpec whenever one was discovered, and only falls back to a name-based
// estimate when the catalog has no window for the model.
func (s *Session) ContextWindowTokens() int64 {
	if s == nil {
		return 0
	}
	return s.Stats().ContextWindow
}

// SetContextWindowTokens overrides the model context window used for compaction thresholds.
// Passing 0 restores the catalog/name-derived value.
func (s *Session) SetContextWindowTokens(tokens int64) error {
	if s == nil {
		return ErrSessionClosed
	}
	release, err := s.beginOperation()
	if err != nil {
		return err
	}
	defer release()
	tokens = max(int64(0), tokens)
	s.metaMu.Lock()
	s.cfg.Context.ContextWindowTokens = tokens
	s.metaMu.Unlock()
	if s.contextMgr != nil {
		s.contextMgr.SetContextWindowTokens(tokens)
	}
	return nil
}

// LastPromptTokens returns the prompt size of the most recent model call, or 0 before the first call.
func (s *Session) LastPromptTokens() int64 {
	if s == nil {
		return 0
	}
	return s.Stats().PromptTokens
}

// setLastPromptTokens records the prompt size of the latest model call so Stats,
// which may be read from another goroutine, never races the turn loop.
func (s *Session) setLastPromptTokens(n int64) {
	s.metaMu.Lock()
	s.lastInputTokens = n
	s.metaMu.Unlock()
}

// TotalUsage returns cumulative token usage across all turns and compactions in this session.
func (s *Session) TotalUsage() model.Usage { return s.Stats().TotalUsage }

// TurnCount returns the number of turns started in this session.
func (s *Session) TurnCount() int { return s.Stats().Turns }

// StepCount returns the number of tool steps executed in this session.
func (s *Session) StepCount() int { return s.Stats().Steps }

// MessageCount returns the number of messages in the full append-only transcript.
func (s *Session) MessageCount() int { return s.Stats().Messages }

// TraceDir returns the session trace directory, or "" if tracing is disabled.
func (s *Session) TraceDir() string { return s.trace.Dir() }

// TraceFile returns the path to trace.jsonl, or "" if tracing is disabled.
func (s *Session) TraceFile() string { return s.trace.FilePath() }

// Close closes extensions, then sandbox resources (running close hooks while trace remains open),
// and finally closes the trace writer. Returns ErrSessionBusy if an operation is currently running.
func (s *Session) Close(ctx context.Context) error {
	for {
		switch s.opState.Load() {
		case sessionStateClosed:
			return nil
		case sessionStateBusy:
			return ErrSessionBusy
		default:
			if s.opState.CompareAndSwap(sessionStateIdle, sessionStateClosed) {
				return s.closeResources(ctx)
			}
		}
	}
}

func (s *Session) closeResources(ctx context.Context) error {
	var errs []error
	if err := s.extensions.Close(ctx); err != nil {
		errs = append(errs, err)
	}
	if s.sandbox != nil {
		if err := s.sandbox.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	for i := len(s.closeHooks) - 1; i >= 0; i-- {
		if hook := s.closeHooks[i]; hook != nil {
			if err := hook(ctx); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if s.trace != nil {
		_ = s.trace.RecordSessionEnd()
		if err := s.trace.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Session) beginCancelable(ctx context.Context) (context.Context, func()) {
	opCtx, cancel := context.WithCancel(ctx)
	s.activeMu.Lock()
	s.activeCancel = cancel
	s.activeAborted = false
	s.activeMu.Unlock()
	return opCtx, func() {
		s.activeMu.Lock()
		s.activeCancel = nil
		s.activeAborted = false
		s.activeTurnID = ""
		s.activeMu.Unlock()
		cancel()
	}
}

func (s *Session) setActiveTurnID(turnID string) {
	s.activeMu.Lock()
	s.activeTurnID = turnID
	s.activeMu.Unlock()
}

func registerTraceObservers(tw *TraceWriter, observers []TraceObserver) {
	for _, obs := range observers {
		if obs != nil {
			_ = tw.AddObserver(obs)
		}
	}
}

func (s *Session) activeModelConfig() (model.Client, string, string) {
	s.metaMu.RLock()
	defer s.metaMu.RUnlock()
	return s.client, s.cfg.Model, s.cfg.ReasoningEffort
}

func (s *Session) incrementTurn() int {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	s.turns++
	return s.turns
}

func (s *Session) incrementStep() int {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	s.steps++
	return s.steps
}

func (s *Session) addTotalUsage(usage model.Usage) model.Usage {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	s.totalUsage.Add(usage)
	return s.totalUsage
}

func (s *Session) recordBaselineState(active bool) {
	s.metaMu.Lock()
	s.hasBaseline = active
	s.metaMu.Unlock()
}

func (s *Session) advanceLastSeq(traceSeq int) {
	s.metaMu.Lock()
	s.lastMsgSeq = max(s.lastMsgSeq, traceSeq)
	s.metaMu.Unlock()
}

func (s *Session) nextSeqLocked(traceSeq int) int {
	seq := traceSeq
	if seq <= s.lastMsgSeq {
		seq = s.lastMsgSeq + 1
	}
	s.lastMsgSeq = seq
	return seq
}

func (s *Session) now() time.Time {
	if s.cfg.Context.Clock != nil {
		return s.cfg.Context.Clock()
	}
	return time.Now()
}

func countSavedLLMCalls(traceDir string) int {
	entries, err := os.ReadDir(filepath.Join(traceDir, llmCallsDirName))
	if err != nil {
		return 0
	}
	count := 0
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
			count++
		}
	}
	return count
}

func resolveWorkDir(workDir string) string {
	if strings.TrimSpace(workDir) != "" {
		return workDir
	}
	if wd, err := os.Getwd(); err == nil {
		return wd
	}
	return "."
}

func generateSessionID() string {
	var entropy [6]byte
	_, _ = rand.Read(entropy[:])
	return time.Now().UTC().Format("20060102T150405Z") + "_" + hex.EncodeToString(entropy[:])
}
