// session.go owns Session construction, resume hydration, configuration, and teardown:
//   - NewSession / ResumeSession: assemble static prompt, BuiltInToolDefs, ContextManager, and ExtensionRegistry.
//   - AddEventSink / Stats / Compact / SetModel / Close: thread-safe inspection, live event fan-out, and LIFO release.
package hydrion

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hydrion/model"
)

const (
	maxInMemoryArchivedMessages = 512

	sessionStateIdle   int32 = 0
	sessionStateBusy   int32 = 1
	sessionStateClosed int32 = 2
)

var (
	// ErrSessionBusy indicates another session operation (RunTurn, Compact, SetModel, or Close) is already in progress.
	ErrSessionBusy = errors.New("hydrion: session operation already in progress")
	// ErrSessionClosed indicates the session has already been closed.
	ErrSessionClosed = errors.New("hydrion: session is closed")
)

// Config configures a code-first harness Session.
type Config struct {
	Model, WorkDir, TraceDir, SessionID string
	MaxSteps, MaxTokens                 int
	ReasoningEffort                     string
	DumpLLMRequests, ReadOnly           bool
	SynthesizeOnMaxSteps                bool
	SDKDecls                            string
	Bridge                              *HostBridge
	OnSandboxClose                      []SandboxCloseHook
	Context                             ContextPolicy
	Extensions                          []Extension
	EventSinks                          []func(Event)
}

// SessionStats summarizes live session counters, active model settings, and cumulative usage.
type SessionStats struct {
	Turns, Steps, Messages int
	Model, ReasoningEffort string
	TotalUsage             model.Usage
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

// Session owns conversation state, static prompt/tools, context compaction, extensions, and trace persistence.
type Session struct {
	metaMu                             sync.RWMutex
	client                             model.Client
	sandbox                            Sandbox
	cfg                                Config
	bridge                             *HostBridge
	prelude                            RuntimePrelude
	systemPrompt                       string
	messages, archivedMessages         []SequencedMessage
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
}

// NewSession validates dependencies, builds the static system prompt, registers extensions, and initializes tracing.
func NewSession(client model.Client, sandbox Sandbox, cfg Config) (*Session, error) {
	if err := validateSessionDeps(client, sandbox); err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.Model) == "" {
		return nil, errors.New("hydrion: model name is required")
	}
	cfg.WorkDir = resolveWorkDir(cfg.WorkDir)
	cfg.MaxSteps = cmp.Or(max(0, cfg.MaxSteps), defaultMaxSteps)
	if strings.TrimSpace(cfg.SessionID) == "" {
		cfg.SessionID = generateSessionID()
	}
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
			Sandbox:         sandbox.Spec(),
		})
		if err != nil {
			return nil, err
		}
		tw.SetDumpLLMRequests(cfg.DumpLLMRequests)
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
		return nil, errors.New("hydrion: trace directory is required")
	}
	if strings.TrimSpace(sessionID) == "" {
		return nil, errors.New("hydrion: session id is required")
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
		return nil, errors.New("hydrion: model name is required")
	}
	cfg.ReasoningEffort = cmp.Or(strings.TrimSpace(cfg.ReasoningEffort), loaded.Meta.ReasoningEffort)
	cfg.MaxSteps = cmp.Or(max(0, cfg.MaxSteps), defaultMaxSteps)
	cfg.SessionID = loaded.Meta.SessionID
	tw.SetDumpLLMRequests(cfg.DumpLLMRequests)

	if cfg.Model != loaded.Meta.Model || cfg.ReasoningEffort != loaded.Meta.ReasoningEffort {
		_ = tw.RecordModelChange(ModelChangeRecord{
			Turn:            loaded.Turns,
			Provider:        client.Provider(),
			Model:           cfg.Model,
			ReasoningEffort: cfg.ReasoningEffort,
		})
	}
	sandbox = prepareSessionSandbox(sandbox, cfg)

	savedSnap, _ := tw.LoadPromptSnapshot()
	sdkHint := cfg.SDKDecls
	// Fall back to saved prompt.json declarations when Bridge/SDKDecls are omitted on resume
	// so the reconstructed system prompt remains byte-identical for prompt cache hits.
	if strings.TrimSpace(sdkHint) == "" && cfg.Bridge == nil && savedSnap != nil {
		sdkHint = savedSnap.SDKDecls
	}

	sess, err := assembleSession(client, sandbox, cfg, tw, sdkHint)
	if err != nil {
		_ = tw.Close()
		return nil, err
	}
	if len(cfg.Extensions) == 0 && cfg.Bridge == nil && strings.TrimSpace(cfg.SDKDecls) == "" &&
		savedSnap != nil && savedSnap.Sandbox == sess.effectiveSpec() {
		if savedSnap.RuntimeDecls != "" {
			sess.prelude.HelperDecls = savedSnap.RuntimeDecls
		}
		if savedSnap.SystemPrompt != "" {
			sess.systemPrompt = savedSnap.SystemPrompt
		}
	}
	sess.messages = loaded.SequencedMessages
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
		return errors.New("hydrion: model client is required")
	}
	if sandbox == nil {
		return errors.New("hydrion: sandbox is required")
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
		client:  client,
		sandbox: sandbox,
		cfg:     cfg,
		bridge:  cfg.Bridge,
		trace:   trace,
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
	sess.systemPrompt = buildSystemPrompt(spec, sess.prelude.HelperDecls, sess.prelude.HostDecls, reg.SystemPromptSections())
	for _, sink := range cfg.EventSinks {
		if sink != nil {
			_ = sess.AddEventSink(sink)
		}
	}
	return sess, nil
}

func (s *Session) isReadOnly() bool {
	return s.cfg.ReadOnly || (s.sandbox != nil && isReadOnlySpec(s.sandbox.Spec()))
}

func (s *Session) effectiveSpec() SandboxSpec {
	var spec SandboxSpec
	if s.sandbox != nil {
		spec = s.sandbox.Spec()
	}
	if s.isReadOnly() {
		spec.Filesystem = FilesystemWorkspaceRO
	}
	return spec
}

func (s *Session) activeTools() []model.ToolDef {
	builtIns := builtInToolDefsForMode(s.isReadOnly())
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
	for _, td := range extTools {
		name := strings.TrimSpace(td.Name)
		if _, dup := seen[name]; name == "" || dup {
			continue
		}
		seen[name] = struct{}{}
		merged = append(merged, td)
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
		return errors.New("hydrion: model client is required")
	}
	trimmedModel := strings.TrimSpace(modelName)
	if trimmedModel == "" {
		return errors.New("hydrion: model name is required")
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

// Compact forces an immediate HARD baseline compaction into m[0] and persists a CompactionRecord.
func (s *Session) Compact(ctx context.Context) (CompactionResult, error) {
	release, err := s.beginOperation()
	if err != nil {
		return CompactionResult{}, err
	}
	defer release()
	if s.contextMgr == nil {
		return CompactionResult{}, nil
	}
	res, err := s.contextMgr.CompactNow(ctx, s.TurnCount(), s.snapshotMessages())
	s.recordBaselineState(s.contextMgr.HasBaseline())
	if err == nil && res.Performed {
		s.lastInputTokens = 0
		s.trimBaselineMessages(res.FirstKeptSeq)
	}
	return res, err
}

// Stats returns an atomic, concurrency-safe snapshot of session counters, model settings, and usage.
func (s *Session) Stats() SessionStats {
	s.metaMu.RLock()
	defer s.metaMu.RUnlock()
	msgCount := len(s.messages)
	if s.hasBaseline {
		msgCount++
	}
	return SessionStats{
		Turns:           s.turns,
		Steps:           s.steps,
		Messages:        msgCount,
		Model:           s.cfg.Model,
		ReasoningEffort: s.cfg.ReasoningEffort,
		TotalUsage:      s.totalUsage,
	}
}

// TotalUsage returns cumulative token usage across all turns and compactions in this session.
func (s *Session) TotalUsage() model.Usage { return s.Stats().TotalUsage }

// TurnCount returns the number of turns started in this session.
func (s *Session) TurnCount() int { return s.Stats().Turns }

// StepCount returns the number of tool steps executed in this session.
func (s *Session) StepCount() int { return s.Stats().Steps }

// MessageCount returns the number of conversation messages currently held in session history,
// counting an active compacted baseline checkpoint plus retained tail messages.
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
	extErr := s.extensions.Close(ctx)
	var sbErr, traceErr error
	if s.sandbox != nil {
		sbErr = s.sandbox.Close(ctx)
	}
	if s.trace != nil {
		traceErr = s.trace.Close()
	}
	return errors.Join(extErr, sbErr, traceErr)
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
