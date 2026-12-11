package sdk

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"hyperion"
	"hyperion/model"
)

// StreamingBehavior defines how SubmitPrompt behaves when a turn is already active.
type StreamingBehavior string

const (
	StreamingReject   StreamingBehavior = "reject"
	StreamingSteer    StreamingBehavior = "steer"
	StreamingFollowUp StreamingBehavior = "follow_up"
)

// PromptDisposition indicates whether SubmitPrompt started a new turn or queued input.
type PromptDisposition string

const (
	DispositionStarted PromptDisposition = "started"
	DispositionQueued  PromptDisposition = "queued"
)

// PromptSubmission describes the immediate disposition of SubmitPrompt.
type PromptSubmission struct {
	Disposition PromptDisposition
	TurnID      string                 // Set when Disposition == DispositionStarted
	Done        <-chan TurnDoneOutcome // Closed when the submitted turn finishes (nil when DispositionQueued)
}

// TurnDoneOutcome carries the terminal result and error of an asynchronous turn started by SubmitPrompt.
type TurnDoneOutcome struct {
	Result hyperion.TurnResult
	Err    error
}

// SetModelRequest configures a mid-session model switch with optional provider and reasoning overrides.
type SetModelRequest struct {
	Query           string
	Provider        string
	ReasoningEffort string
}

// SessionState is a concurrency-safe, JSON-serializable snapshot of a Session's live state.
type SessionState struct {
	SessionID       string                  `json:"session_id"`
	WorkDir         string                  `json:"work_dir"`
	TraceDir        string                  `json:"trace_dir,omitempty"`
	TraceFile       string                  `json:"trace_file,omitempty"`
	Provider        string                  `json:"provider"`
	Model           string                  `json:"model"`
	RequestModel    string                  `json:"request_model"`
	ReasoningEffort string                  `json:"reasoning_effort,omitempty"`
	ReadOnly        bool                    `json:"read_only"`
	SafetyMode      hyperion.SafetyMode     `json:"safety_mode,omitempty"`
	SandboxRuntime  hyperion.SandboxRuntime `json:"sandbox_runtime,omitempty"`
	Busy            bool                    `json:"busy"`
	Closed          bool                    `json:"closed"`
	ActiveTurnID    string                  `json:"active_turn_id,omitempty"`
	Turns           int                     `json:"turns"`
	Steps           int                     `json:"steps"`
	Messages        int                     `json:"messages"`
	PendingSteering int                     `json:"pending_steering"`
	PendingFollowUp int                     `json:"pending_follow_up"`
	Sandbox         hyperion.SandboxSpec    `json:"sandbox"`
	HostCapCount    int                     `json:"host_cap_count"`
	TotalUsage      model.Usage             `json:"total_usage"`
	// ContextWindow is the model context window the compaction policy is using;
	// PromptTokens is the prompt size of the most recent model call (current occupancy).
	ContextWindow int64 `json:"context_window,omitempty"`
	PromptTokens  int64 `json:"prompt_tokens,omitempty"`
}

type sessionSubEntry struct {
	id uint64
	fn func(hyperion.Event)
}

type sessionSandboxConfig struct {
	workDir        string
	bunBin         string
	osSandbox      hyperion.OSSandboxConfig
	customSandbox  hyperion.Sandbox
	sandboxFactory SandboxFactory
	ownsSandbox    bool
}

// Session wraps a core *hyperion.Session with managed HostBridge/MCP ownership,
// model runtime switching, race-free SubmitPrompt, and persistent event subscriptions.
type Session struct {
	core    *hyperion.Session
	bridge  *ManagedBridge
	modelRT *ModelRuntime
	sbCfg   sessionSandboxConfig

	metaMu       sync.RWMutex
	provider     string
	displayModel string
	requestModel string

	opMu          sync.Mutex
	closed        bool
	closing       bool
	active        bool
	activeKind    string
	activeTurnID  string
	activeCancel  context.CancelFunc
	activeAborted bool
	idleCh        chan struct{}
	closeErr      error

	subMu     sync.RWMutex
	subs      []sessionSubEntry
	nextSubID uint64
	unsubCore func()
}

func newSession(
	core *hyperion.Session,
	bridge *ManagedBridge,
	modelRT *ModelRuntime,
	provider, displayModel, requestModel string,
	sbCfg sessionSandboxConfig,
) *Session {
	s := &Session{
		core:         core,
		bridge:       bridge,
		modelRT:      modelRT,
		sbCfg:        sbCfg,
		provider:     strings.TrimSpace(provider),
		displayModel: strings.TrimSpace(displayModel),
		requestModel: strings.TrimSpace(requestModel),
	}
	if core != nil {
		s.unsubCore = core.AddEventSink(s.dispatchEvent)
	}
	return s
}

// Prompt executes a single turn synchronously, streaming live events to onEvent.
func (s *Session) Prompt(ctx context.Context, text string, onEvent func(hyperion.Event)) (hyperion.TurnResult, error) {
	return s.PromptWithBlocks(ctx, text, nil, onEvent)
}

// PromptWithBlocks executes a single turn synchronously with optional extra blocks (such as BlockImage),
// streaming live events to onEvent.
func (s *Session) PromptWithBlocks(ctx context.Context, text string, extraBlocks []model.Block, onEvent func(hyperion.Event)) (hyperion.TurnResult, error) {
	sub, err := s.SubmitPromptWithBlocks(ctx, text, extraBlocks, StreamingReject, onEvent)
	if err != nil {
		return hyperion.TurnResult{}, err
	}
	out := <-sub.Done
	return out.Result, out.Err
}

// SubmitPrompt atomically reserves the turn slot and cancel handle before returning
// DispositionStarted (or routes to Steer/FollowUp when already busy), ensuring an immediate
// Abort() cancels the turn and every started turn emits an authoritative EventTurnEnd.
func (s *Session) SubmitPrompt(ctx context.Context, text string, behavior StreamingBehavior, onEvent func(hyperion.Event)) (PromptSubmission, error) {
	return s.SubmitPromptWithBlocks(ctx, text, nil, behavior, onEvent)
}

// SubmitPromptWithBlocks atomically reserves the turn slot and cancel handle with optional
// extra blocks (such as BlockImage) before returning DispositionStarted, or queues via SteerWithBlocks/FollowUpWithBlocks.
func (s *Session) SubmitPromptWithBlocks(ctx context.Context, text string, extraBlocks []model.Block, behavior StreamingBehavior, onEvent func(hyperion.Event)) (PromptSubmission, error) {
	if s == nil || s.core == nil {
		return PromptSubmission{}, hyperion.ErrSessionClosed
	}
	effectiveBehavior, err := normalizeStreamingBehavior(behavior)
	if err != nil {
		return PromptSubmission{}, err
	}
	clonedBlocks := cloneSDKBlocks(extraBlocks)
	if strings.TrimSpace(text) == "" && !hasValidSDKImageBlock(clonedBlocks) {
		return PromptSubmission{}, errors.New("hyperion/sdk: user prompt is empty")
	}

	s.opMu.Lock()
	if s.closed || s.closing || s.core.IsClosed() {
		s.opMu.Unlock()
		return PromptSubmission{}, hyperion.ErrSessionClosed
	}
	if s.active || s.core.IsBusy() {
		s.opMu.Unlock()
		return s.queueWhileBusyWithBlocks(text, clonedBlocks, effectiveBehavior)
	}

	turnNum := s.core.TurnCount() + 1
	turnID := fmt.Sprintf("t%d", turnNum)
	baseCtx := ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	runCtx, cancel := context.WithCancel(baseCtx)
	done := make(chan TurnDoneOutcome, 1)
	idleCh := make(chan struct{})

	s.active = true
	s.activeKind = "turn"
	s.activeTurnID = turnID
	s.activeCancel = cancel
	s.activeAborted = false
	s.idleCh = idleCh
	s.opMu.Unlock()

	go s.runSubmittedTurn(runCtx, cancel, turnNum, turnID, text, clonedBlocks, onEvent, idleCh, done)

	return PromptSubmission{
		Disposition: DispositionStarted,
		TurnID:      turnID,
		Done:        done,
	}, nil
}

func (s *Session) queueWhileBusyWithBlocks(text string, extraBlocks []model.Block, behavior StreamingBehavior) (PromptSubmission, error) {
	switch behavior {
	case StreamingReject:
		return PromptSubmission{}, hyperion.ErrSessionBusy
	case StreamingSteer:
		if err := s.core.SteerWithBlocks(text, extraBlocks); err != nil {
			return PromptSubmission{}, err
		}
		return PromptSubmission{Disposition: DispositionQueued}, nil
	case StreamingFollowUp:
		if err := s.core.FollowUpWithBlocks(text, extraBlocks); err != nil {
			return PromptSubmission{}, err
		}
		return PromptSubmission{Disposition: DispositionQueued}, nil
	default:
		return PromptSubmission{}, fmt.Errorf("hyperion/sdk: unsupported streaming behavior %q", behavior)
	}
}

func (s *Session) runSubmittedTurn(
	runCtx context.Context,
	cancel context.CancelFunc,
	turnNum int,
	turnID string,
	text string,
	extraBlocks []model.Block,
	onEvent func(hyperion.Event),
	idleCh chan struct{},
	done chan<- TurnDoneOutcome,
) {
	var sawTurnEnd atomic.Bool
	wrappedOnEvent := func(ev hyperion.Event) {
		if ev.Kind == hyperion.EventTurnEnd {
			sawTurnEnd.Store(true)
		}
		if onEvent != nil {
			onEvent(ev)
		}
	}

	res, err := s.core.RunTurnWithBlocks(runCtx, text, extraBlocks, wrappedOnEvent)
	if !sawTurnEnd.Load() {
		outcome := classifySDKTurnOutcome(runCtx, err)
		if res.Turn == 0 {
			res.Turn = turnNum
		}
		if res.TurnID == "" {
			res.TurnID = turnID
		}
		res.Outcome = outcome

		var errText string
		if err != nil {
			errText = hyperion.ScrubText(err.Error())
		}
		endEv := hyperion.Event{
			Kind:       hyperion.EventTurnEnd,
			Turn:       res.Turn,
			TurnID:     res.TurnID,
			Step:       res.Steps,
			Outcome:    outcome,
			StopReason: res.StopReason,
			Reply:      res.Reply,
			Error:      errText,
			TurnUsage:  res.Usage,
			TotalUsage: s.core.TotalUsage(),
		}
		if onEvent != nil {
			onEvent(endEv)
		}
		s.dispatchEvent(endEv)
	}

	// Release active slot and close idleCh BEFORE delivering on done so callers unblocked
	// by <-sub.Done always observe an idle session on immediate State/Close/SubmitPrompt calls.
	s.finishActiveOp(cancel, idleCh)
	done <- TurnDoneOutcome{Result: res, Err: err}
	close(done)
}

// Steer queues a mid-turn course-correction message delivered before the next model step.
func (s *Session) Steer(text string) error {
	return s.SteerWithBlocks(text, nil)
}

// SteerWithBlocks queues a mid-turn course-correction message with optional extra blocks.
func (s *Session) SteerWithBlocks(text string, extraBlocks []model.Block) error {
	if s == nil || s.core == nil || s.IsClosed() {
		return hyperion.ErrSessionClosed
	}
	return s.core.SteerWithBlocks(text, extraBlocks)
}

// FollowUp queues a follow-up prompt executed after the active turn settles.
func (s *Session) FollowUp(text string) error {
	return s.FollowUpWithBlocks(text, nil)
}

// FollowUpWithBlocks queues a follow-up prompt with optional extra blocks executed after the active turn settles.
func (s *Session) FollowUpWithBlocks(text string, extraBlocks []model.Block) error {
	if s == nil || s.core == nil || s.IsClosed() {
		return hyperion.ErrSessionClosed
	}
	return s.core.FollowUpWithBlocks(text, extraBlocks)
}

func cloneSDKBlocks(blocks []model.Block) []model.Block {
	if len(blocks) == 0 {
		return nil
	}
	out := make([]model.Block, len(blocks))
	for i, blk := range blocks {
		if blk.Input != nil {
			blk.Input = slices.Clone(blk.Input)
		}
		out[i] = blk
	}
	return out
}

func hasValidSDKImageBlock(blocks []model.Block) bool {
	return slices.ContainsFunc(blocks, func(b model.Block) bool {
		return b.Kind == model.BlockImage && strings.TrimSpace(b.MediaType) != "" && strings.TrimSpace(b.Data) != ""
	})
}

// ClearQueue atomically drains all queued steering and follow-up messages in FIFO order.
func (s *Session) ClearQueue() (steering, followUp []string) {
	if s == nil || s.core == nil {
		return nil, nil
	}
	return s.core.ClearQueue()
}

// Abort idempotently cancels the currently running turn or compaction operation.
// Returns true if an active operation was newly signaled to cancel.
func (s *Session) Abort() bool {
	if s == nil || s.core == nil {
		return false
	}
	s.opMu.Lock()
	cancel := s.activeCancel
	alreadyAborted := s.activeAborted
	if cancel != nil && !alreadyAborted {
		s.activeAborted = true
	}
	s.opMu.Unlock()

	if cancel != nil {
		if alreadyAborted {
			return false
		}
		cancel()
		_ = s.core.Abort()
		return true
	}
	return s.core.Abort()
}

// WaitForIdle blocks until no turn or compaction operation is active, or ctx finishes.
func (s *Session) WaitForIdle(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		s.opMu.Lock()
		ch := s.idleCh
		s.opMu.Unlock()
		if ch == nil {
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Compact forces an immediate HARD baseline compaction into m[0].
func (s *Session) Compact(ctx context.Context) (hyperion.CompactionResult, error) {
	return s.CompactWithInstructions(ctx, "")
}

// CompactWithInstructions forces an immediate HARD baseline compaction with optional summarizer instructions.
func (s *Session) CompactWithInstructions(ctx context.Context, instructions string) (hyperion.CompactionResult, error) {
	if s == nil || s.core == nil {
		return hyperion.CompactionResult{}, hyperion.ErrSessionClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}

	s.opMu.Lock()
	if s.closed || s.closing || s.core.IsClosed() {
		s.opMu.Unlock()
		return hyperion.CompactionResult{}, hyperion.ErrSessionClosed
	}
	if s.active || s.core.IsBusy() {
		s.opMu.Unlock()
		return hyperion.CompactionResult{}, hyperion.ErrSessionBusy
	}
	opCtx, cancel := context.WithCancel(ctx)
	idleCh := make(chan struct{})
	s.active = true
	s.activeKind = "compact"
	s.activeTurnID = ""
	s.activeCancel = cancel
	s.activeAborted = false
	s.idleCh = idleCh
	s.opMu.Unlock()

	defer s.finishActiveOp(cancel, idleCh)
	return s.core.CompactWithInstructions(opCtx, instructions)
}

// SetModel resolves query via the session's ModelRuntime, builds a retry-wrapped client,
// switches the active model, and returns the scrubbed ModelSpec.
func (s *Session) SetModel(query string) (ModelSpec, error) {
	return s.SetModelWithOptions(SetModelRequest{Query: query})
}

// SetModelWithOptions switches the active model with optional provider and reasoning effort overrides.
func (s *Session) SetModelWithOptions(req SetModelRequest) (ModelSpec, error) {
	if s == nil || s.core == nil {
		return ModelSpec{}, hyperion.ErrSessionClosed
	}
	if err := s.checkIdleForMutation(); err != nil {
		return ModelSpec{}, err
	}
	if s.modelRT == nil {
		return ModelSpec{}, errors.New("hyperion/sdk: session has no model runtime configured")
	}
	query := strings.TrimSpace(req.Query)
	provider := strings.TrimSpace(req.Provider)
	if query == "" && provider == "" {
		return ModelSpec{}, ErrModelNotFound
	}

	resolved, err := s.modelRT.Resolve(ModelResolveRequest{
		Provider: provider,
		Model:    query,
	})
	if err != nil {
		return ModelSpec{}, err
	}
	client, err := s.modelRT.BuildClient(resolved)
	if err != nil {
		return ModelSpec{}, err
	}

	effort := strings.TrimSpace(req.ReasoningEffort)
	if effort == "" {
		effort = s.core.Stats().ReasoningEffort
	}
	if err := s.core.SetModel(client, resolved.RequestModel, effort); err != nil {
		return ModelSpec{}, err
	}
	if resolved.Spec.ContextWindow > 0 {
		if err := s.core.SetContextWindowTokens(resolved.Spec.ContextWindow); err != nil {
			return ModelSpec{}, err
		}
	}

	s.metaMu.Lock()
	s.provider = resolved.Provider
	s.displayModel = resolved.DisplayModel
	s.requestModel = resolved.RequestModel
	s.metaMu.Unlock()

	return scrubModelSpec(resolved.Spec), nil
}

// SetModelClient switches directly to a caller-provided model.Client without using ModelRuntime.
func (s *Session) SetModelClient(client model.Client, modelName, reasoningEffort string) error {
	if s == nil || s.core == nil {
		return hyperion.ErrSessionClosed
	}
	if err := s.checkIdleForMutation(); err != nil {
		return err
	}
	if err := s.core.SetModel(client, modelName, reasoningEffort); err != nil {
		return err
	}
	trimmed := strings.TrimSpace(modelName)
	s.metaMu.Lock()
	s.provider = client.Provider()
	s.displayModel = trimmed
	s.requestModel = trimmed
	s.metaMu.Unlock()
	return nil
}

// SetReasoningEffort updates the active reasoning effort level without changing the model client.
func (s *Session) SetReasoningEffort(level string) error {
	if s == nil || s.core == nil {
		return hyperion.ErrSessionClosed
	}
	if err := s.checkIdleForMutation(); err != nil {
		return err
	}
	return s.core.SetReasoningEffort(level)
}

// Subscribe registers fn for live hyperion.Event notifications on this session and returns
// an idempotent unsubscribe function safe to call from inside fn.
func (s *Session) Subscribe(fn func(hyperion.Event)) func() {
	if s == nil || fn == nil {
		return func() {}
	}
	s.subMu.Lock()
	s.nextSubID++
	subID := s.nextSubID
	s.subs = append(s.subs, sessionSubEntry{id: subID, fn: fn})
	s.subMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.subMu.Lock()
			s.subs = slices.DeleteFunc(s.subs, func(entry sessionSubEntry) bool {
				return entry.id == subID
			})
			s.subMu.Unlock()
		})
	}
}

// AddTraceObserver registers obs on the underlying TraceWriter and returns an idempotent unsubscribe func.
func (s *Session) AddTraceObserver(obs hyperion.TraceObserver) func() {
	if s == nil || s.core == nil {
		return func() {}
	}
	return s.core.AddTraceObserver(obs)
}

// State returns an atomic, concurrency-safe snapshot of session metadata, counters, and usage.
func (s *Session) State() SessionState {
	if s == nil || s.core == nil {
		return SessionState{Closed: true}
	}
	stats := s.core.Stats()
	snap := s.core.PromptSnapshot()

	s.metaMu.RLock()
	provider := firstNonEmpty(s.provider, stats.Provider)
	displayModel := firstNonEmpty(s.displayModel, stats.Model)
	requestModel := firstNonEmpty(s.requestModel, stats.Model)
	s.metaMu.RUnlock()

	s.opMu.Lock()
	busy := s.active || s.core.IsBusy()
	closed := s.closed || s.core.IsClosed()
	activeTurnID := firstNonEmpty(s.activeTurnID, s.core.ActiveTurnID())
	s.opMu.Unlock()

	hostCapCount := 0
	if s.bridge != nil {
		hostCapCount = s.bridge.CapCount
	}

	return SessionState{
		SessionID:       s.core.SessionID(),
		WorkDir:         s.core.WorkDir(),
		TraceDir:        s.core.TraceDir(),
		TraceFile:       s.core.TraceFile(),
		Provider:        provider,
		Model:           displayModel,
		RequestModel:    requestModel,
		ReasoningEffort: stats.ReasoningEffort,
		ReadOnly:        s.core.IsReadOnly(),
		SafetyMode:      s.core.SafetyMode(),
		SandboxRuntime:  s.core.SandboxRuntime(),
		Busy:            busy,
		Closed:          closed,
		ActiveTurnID:    activeTurnID,
		Turns:           stats.Turns,
		Steps:           stats.Steps,
		Messages:        stats.Messages,
		PendingSteering: s.core.PendingSteering(),
		PendingFollowUp: s.core.PendingFollowUp(),
		Sandbox:         snap.Sandbox,
		HostCapCount:    hostCapCount,
		TotalUsage:      stats.TotalUsage,
		ContextWindow:   stats.ContextWindow,
		PromptTokens:    stats.PromptTokens,
	}
}

// IsClosed reports whether this session has been closed.
func (s *Session) IsClosed() bool {
	if s == nil || s.core == nil {
		return true
	}
	s.opMu.Lock()
	closed := s.closed || s.closing
	s.opMu.Unlock()
	return closed || s.core.IsClosed()
}

// Messages returns a concurrency-safe deep clone of the full append-only transcript.
func (s *Session) Messages() []hyperion.SequencedMessage {
	if s == nil || s.core == nil {
		return nil
	}
	return s.core.Messages()
}

// Transcript returns the full append-only history (alias of Messages).
func (s *Session) Transcript() []hyperion.SequencedMessage { return s.Messages() }

// ProjectedMessages returns the compacted wire view sent to the LLM.
func (s *Session) ProjectedMessages() []hyperion.SequencedMessage {
	if s == nil || s.core == nil {
		return nil
	}
	return s.core.ProjectedMessages()
}

// PromptSnapshot returns the session's static prompt, tool schemas, runtime helpers, and SDK declarations.
func (s *Session) PromptSnapshot() hyperion.PromptSnapshot {
	if s == nil || s.core == nil {
		return hyperion.PromptSnapshot{}
	}
	return s.core.PromptSnapshot()
}

// EffectiveSessionEnv returns the rendered <session_env> block for this session.
func (s *Session) EffectiveSessionEnv() string {
	if s == nil || s.core == nil {
		return ""
	}
	return s.core.EffectiveSessionEnv()
}

// MCPServers returns connected logical MCP servers and their mounted tool names for this session.
func (s *Session) MCPServers() []hyperion.MCPServerInfo {
	if s == nil || s.bridge == nil {
		return nil
	}
	return s.bridge.MCPServers()
}

// SetSafetyMode switches the session's SafetyMode (readonly, request, auto, or turbo) while idle,
// updating OS sandbox enforcement, HostBridge capability filtering/approval, and recording a mode_change trace event.
func (s *Session) SetSafetyMode(ctx context.Context, mode hyperion.SafetyMode) error {
	parsed, err := hyperion.ParseSafetyMode(string(mode))
	if err != nil {
		return err
	}
	return s.SetSandboxConfig(ctx, parsed, "")
}

// SetSandboxRuntime switches the session's SandboxRuntime (bun or quickjs) while idle
// and records a mode_change trace event.
func (s *Session) SetSandboxRuntime(ctx context.Context, rt hyperion.SandboxRuntime) error {
	parsed, err := hyperion.ParseSandboxRuntime(string(rt))
	if err != nil {
		return err
	}
	return s.SetSandboxConfig(ctx, "", parsed)
}

// SetSandboxConfig atomically updates SafetyMode and/or SandboxRuntime while idle.
func (s *Session) SetSandboxConfig(ctx context.Context, mode hyperion.SafetyMode, rt hyperion.SandboxRuntime) error {
	return s.SetSandboxConfigWithOSSandbox(ctx, mode, rt, nil)
}

// SetSandboxConfigWithOSSandbox is SetSandboxConfig plus an optional
// replacement OS sandbox policy. A nil cfg keeps the session's current
// policy; a non-nil cfg is normalized (empty NetworkAccess becomes "full",
// a nil DenyReadDirs becomes the default credential directories) and takes
// effect for the rebuilt sandbox from this call on.
func (s *Session) SetSandboxConfigWithOSSandbox(ctx context.Context, mode hyperion.SafetyMode, rt hyperion.SandboxRuntime, osSandbox *hyperion.OSSandboxConfig) error {
	if s == nil || s.core == nil {
		return hyperion.ErrSessionClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.checkIdleForMutation(); err != nil {
		return err
	}

	prevMode := s.core.SafetyMode()
	if prevMode == "" {
		if s.core.IsReadOnly() {
			prevMode = hyperion.SafetyModeReadOnly
		} else {
			prevMode = hyperion.SafetyModeAuto
		}
	}
	prevRuntime := s.core.SandboxRuntime()
	if prevRuntime == "" {
		prevRuntime = hyperion.SandboxRuntimeBun
	}

	nextMode := mode
	if nextMode == "" {
		nextMode = prevMode
	} else {
		parsed, err := hyperion.ParseSafetyMode(string(nextMode))
		if err != nil {
			return err
		}
		nextMode = parsed
	}
	nextRuntime := rt
	if nextRuntime == "" {
		nextRuntime = prevRuntime
	} else {
		parsed, err := hyperion.ParseSandboxRuntime(string(nextRuntime))
		if err != nil {
			return err
		}
		nextRuntime = parsed
	}

	var nextBridge *hyperion.HostBridge
	if s.bridge != nil {
		var err error
		nextBridge, err = s.bridge.ApplySafetyMode(nextMode)
		if err != nil {
			return err
		}
	}

	nextOSCfg := s.sbCfg.osSandbox
	if osSandbox != nil {
		normalized, err := hyperion.NormalizeOSSandboxConfig(*osSandbox)
		if err != nil {
			return err
		}
		nextOSCfg = normalized
	}

	buildOpts := Options{
		BunBin:         s.sbCfg.bunBin,
		Sandbox:        s.sbCfg.customSandbox,
		SandboxFactory: s.sbCfg.sandboxFactory,
	}
	// When explicitly switching runtime (e.g. bun -> quickjs), bypass a single-instance customSandbox if not set.
	nextSB, ownsNew, err := resolveSessionSandbox(buildOpts, nextMode, nextRuntime, s.sbCfg.workDir, nextOSCfg, nextBridge)
	if err != nil {
		if s.bridge != nil {
			_, _ = s.bridge.ApplySafetyMode(prevMode)
		}
		return err
	}

	oldSB, err := s.core.ApplySandboxTransition(nextMode, nextRuntime, nextSB, nextBridge, "")
	if err != nil {
		if ownsNew && nextSB != nil {
			_ = nextSB.Close(ctx)
		}
		if s.bridge != nil {
			_, _ = s.bridge.ApplySafetyMode(prevMode)
		}
		return err
	}

	if oldSB != nil && s.sbCfg.ownsSandbox {
		_ = oldSB.Close(ctx)
	}
	s.sbCfg.ownsSandbox = ownsNew
	s.sbCfg.osSandbox = nextOSCfg
	return nil
}

// Core returns the underlying *hyperion.Session for advanced low-level integrations.
func (s *Session) Core() *hyperion.Session {
	if s == nil {
		return nil
	}
	return s.core
}

// Close idempotently releases the core hyperion.Session, HostBridge, and MCPClients in LIFO order.
// Returns hyperion.ErrSessionBusy if a turn or compaction is currently running.
func (s *Session) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	s.opMu.Lock()
	if s.closed {
		err := s.closeErr
		s.opMu.Unlock()
		return err
	}
	if s.active || s.closing || (s.core != nil && s.core.IsBusy()) {
		s.opMu.Unlock()
		return hyperion.ErrSessionBusy
	}
	s.closing = true
	s.opMu.Unlock()

	var errs []error
	if s.unsubCore != nil {
		s.unsubCore()
	}
	if s.core != nil {
		if err := s.core.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if s.bridge != nil {
		if err := s.bridge.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	closeErr := errors.Join(errs...)

	s.opMu.Lock()
	s.closed = true
	s.closing = false
	s.closeErr = closeErr
	s.opMu.Unlock()
	return closeErr
}

func (s *Session) checkIdleForMutation() error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if s.closed || s.closing || s.core.IsClosed() {
		return hyperion.ErrSessionClosed
	}
	if s.active || s.core.IsBusy() {
		return hyperion.ErrSessionBusy
	}
	return nil
}

func (s *Session) finishActiveOp(cancel context.CancelFunc, idleCh chan struct{}) {
	s.opMu.Lock()
	s.active = false
	s.activeKind = ""
	s.activeTurnID = ""
	s.activeCancel = nil
	s.activeAborted = false
	if s.idleCh == idleCh {
		s.idleCh = nil
	}
	s.opMu.Unlock()

	cancel()
	close(idleCh)
}

func (s *Session) dispatchEvent(ev hyperion.Event) {
	s.subMu.RLock()
	subs := slices.Clone(s.subs)
	s.subMu.RUnlock()
	for _, entry := range subs {
		entry.fn(ev)
	}
}

func normalizeStreamingBehavior(b StreamingBehavior) (StreamingBehavior, error) {
	switch StreamingBehavior(strings.ToLower(strings.TrimSpace(string(b)))) {
	case "", StreamingReject:
		return StreamingReject, nil
	case StreamingSteer:
		return StreamingSteer, nil
	case StreamingFollowUp:
		return StreamingFollowUp, nil
	default:
		return "", fmt.Errorf("hyperion/sdk: unsupported streaming behavior %q", b)
	}
}

func classifySDKTurnOutcome(ctx context.Context, err error) hyperion.TurnOutcome {
	if err == nil {
		return hyperion.TurnCompleted
	}
	if errors.Is(err, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return hyperion.TurnCanceled
	}
	return hyperion.TurnFailed
}
