package sdk

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"hyperion"
)

// SessionChangedEvent is delivered to Runtime.OnSessionChanged listeners whenever
// the runtime transitions to a newly created, switched, or forked session.
type SessionChangedEvent struct {
	Reason            string // "new" | "switch" | "fork"
	PreviousSessionID string
	Session           *Session
}

type runtimeEventSub struct {
	id uint64
	fn func(hyperion.Event)
}

type runtimeChangeSub struct {
	id uint64
	fn func(SessionChangedEvent)
}

// Runtime manages a live Session lifecycle over shared Services, supporting seamless
// NewSession, SwitchSession, and Fork transitions with persistent event subscriptions.
type Runtime struct {
	services          *Services
	baseOpts          Options
	includeBaseOptRes bool

	opMu sync.Mutex // Serializes NewSession / SwitchSession / Fork / Close

	mu           sync.RWMutex
	session      *Session
	unsubSession func()
	diagnostics  []Diagnostic
	closed       bool
	closeErr     error

	subMu      sync.RWMutex
	eventSubs  []runtimeEventSub
	changeSubs []runtimeChangeSub
	nextSubID  uint64
}

// NewRuntime initializes Services and opens the initial Session under a managed Runtime.
func NewRuntime(ctx context.Context, opts ...Option) (*Runtime, error) {
	svc, err := CreateServices(ctx, opts...)
	if err != nil {
		return nil, err
	}
	baseOpts := applyOptions(opts)
	return newRuntimeWithServices(ctx, svc, baseOpts, false)
}

// NewRuntimeFromServices opens the initial Session under a managed Runtime using pre-built Services.
func NewRuntimeFromServices(ctx context.Context, svc *Services, opts ...Option) (*Runtime, error) {
	if svc == nil {
		return nil, errors.New("hyperion/sdk: services must not be nil")
	}
	baseOpts := applyOptions(opts)
	return newRuntimeWithServices(ctx, svc, baseOpts, true)
}

func newRuntimeWithServices(ctx context.Context, svc *Services, baseOpts Options, includeBaseOptRes bool) (*Runtime, error) {
	res, err := createSessionWithOptions(ctx, svc, baseOpts, includeBaseOptRes, nil)
	if err != nil {
		return nil, err
	}

	rt := &Runtime{
		services:          svc,
		baseOpts:          cloneOptions(baseOpts),
		includeBaseOptRes: includeBaseOptRes,
		diagnostics:       slices.Clone(res.Diagnostics),
	}
	rt.adoptSessionLocked(res.Session)
	return rt, nil
}

// Services returns the shared Services backing this Runtime.
func (r *Runtime) Services() *Services {
	if r == nil {
		return nil
	}
	return r.services
}

// Session returns the currently active Session (or nil if the Runtime is closed).
func (r *Runtime) Session() *Session {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.session
}

// Diagnostics returns a copy of non-fatal startup and transition Diagnostics.
func (r *Runtime) Diagnostics() []Diagnostic {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Clone(r.diagnostics)
}

// Subscribe registers fn for live hyperion.Event notifications across the active session
// AND automatically persists across NewSession, SwitchSession, and Fork transitions.
func (r *Runtime) Subscribe(fn func(hyperion.Event)) func() {
	if r == nil || fn == nil {
		return func() {}
	}
	r.subMu.Lock()
	r.nextSubID++
	subID := r.nextSubID
	r.eventSubs = append(r.eventSubs, runtimeEventSub{id: subID, fn: fn})
	r.subMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			r.subMu.Lock()
			r.eventSubs = slices.DeleteFunc(r.eventSubs, func(entry runtimeEventSub) bool {
				return entry.id == subID
			})
			r.subMu.Unlock()
		})
	}
}

// OnSessionChanged registers fn to be notified after NewSession, SwitchSession, or Fork succeeds.
func (r *Runtime) OnSessionChanged(fn func(SessionChangedEvent)) func() {
	if r == nil || fn == nil {
		return func() {}
	}
	r.subMu.Lock()
	r.nextSubID++
	subID := r.nextSubID
	r.changeSubs = append(r.changeSubs, runtimeChangeSub{id: subID, fn: fn})
	r.subMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			r.subMu.Lock()
			r.changeSubs = slices.DeleteFunc(r.changeSubs, func(entry runtimeChangeSub) bool {
				return entry.id == subID
			})
			r.subMu.Unlock()
		})
	}
}

// NewSession opens a fresh session inheriting Runtime base options (such as Approver,
// SandboxFactory, and ReadOnly), closes the previous idle session, and emits SessionChangedEvent("new").
func (r *Runtime) NewSession(ctx context.Context, opts ...Option) (*Session, error) {
	if r == nil {
		return nil, hyperion.ErrSessionClosed
	}
	r.opMu.Lock()
	defer r.opMu.Unlock()

	oldSess, err := r.requireIdleActiveSession()
	if err != nil {
		return nil, err
	}

	merged, includeOptRes := r.mergeTransitionOptions(opts, func(o *Options) {
		if o.SessionMode != SessionModeInMemory {
			o.SessionMode = SessionModeCreate
		}
		o.SessionQuery = ""
	})

	res, err := createSessionWithOptions(ctx, r.services, merged, includeOptRes, nil)
	if err != nil {
		return nil, err
	}
	return r.commitTransition(ctx, "new", oldSess, res)
}

// SwitchSession opens a saved session matching query, closes the previous idle session,
// and emits SessionChangedEvent("switch"). If query fails, the active session stays intact.
func (r *Runtime) SwitchSession(ctx context.Context, query string, opts ...Option) (*Session, error) {
	if r == nil {
		return nil, hyperion.ErrSessionClosed
	}
	r.opMu.Lock()
	defer r.opMu.Unlock()

	oldSess, err := r.requireIdleActiveSession()
	if err != nil {
		return nil, err
	}

	merged, includeOptRes := r.mergeTransitionOptions(opts, func(o *Options) {
		o.SessionMode = SessionModeResume
		o.SessionQuery = query
		// Allow the switched session to inherit its saved WorkDir unless per-call opts override it.
		o.WorkDir = ""
		o.WorkDirExplicit = false
	})

	res, err := createSessionWithOptions(ctx, r.services, merged, includeOptRes, nil)
	if err != nil {
		return nil, err
	}
	return r.commitTransition(ctx, "switch", oldSess, res)
}

// Fork clones a validated prefix of the currently active persisted session into a new v2 trace,
// switches to the forked session, closes the previous idle session, and emits SessionChangedEvent("fork").
func (r *Runtime) Fork(ctx context.Context, forkOpts ForkOptions, sessionOpts ...Option) (*Session, error) {
	if r == nil {
		return nil, hyperion.ErrSessionClosed
	}
	r.opMu.Lock()
	defer r.opMu.Unlock()

	oldSess, err := r.requireIdleActiveSession()
	if err != nil {
		return nil, err
	}
	if oldSess == nil {
		return nil, ErrSessionNotFound
	}

	st := oldSess.State()
	if strings.TrimSpace(st.TraceDir) == "" || strings.TrimSpace(st.TraceFile) == "" {
		return nil, errors.New("hyperion/sdk: cannot fork an in-memory session without a persisted trace")
	}
	if _, statErr := os.Stat(st.TraceFile); statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: active session %q has no persisted trace events yet", ErrSessionNotFound, st.SessionID)
		}
		return nil, fmt.Errorf("stat active trace file: %w", statErr)
	}

	sourceTraceRoot := filepath.Dir(st.TraceDir)
	effectiveForkOpts := forkOpts
	if strings.TrimSpace(effectiveForkOpts.TargetTraceRoot) == "" && r.baseOpts.TraceDirExplicit && strings.TrimSpace(r.baseOpts.TraceDir) != "" {
		effectiveForkOpts.TargetTraceRoot = strings.TrimSpace(r.baseOpts.TraceDir)
	}
	target, err := r.services.SessionManager.forkFromLocation(sourceTraceRoot, st.SessionID, st.WorkDir, effectiveForkOpts)
	if err != nil {
		return nil, err
	}

	merged, includeOptRes := r.mergeTransitionOptions(sessionOpts, func(o *Options) {
		o.SessionMode = SessionModeResume
		o.SessionQuery = target.SessionID
		if strings.TrimSpace(forkOpts.TargetWorkDir) != "" {
			o.WorkDir = target.WorkDir
			o.WorkDirExplicit = true
		} else {
			o.WorkDir = ""
			o.WorkDirExplicit = false
		}
	})

	res, err := createSessionWithOptions(ctx, r.services, merged, includeOptRes, &target)
	if err != nil {
		return nil, err
	}
	return r.commitTransition(ctx, "fork", oldSess, res)
}

// ListModels returns a sorted, credential-scrubbed snapshot of all discovered and registered models.
func (r *Runtime) ListModels() []ModelSpec {
	if r == nil || r.services == nil || r.services.ModelRuntime == nil {
		return nil
	}
	return r.services.ModelRuntime.List()
}

// ListSessions lists saved sessions scoped to the active session's WorkDir (or across all workspaces).
func (r *Runtime) ListSessions(includeAll bool) ([]hyperion.TracedSessionLocation, error) {
	if r == nil || r.services == nil || r.services.SessionManager == nil {
		return nil, errors.New("hyperion/sdk: session manager is not configured")
	}
	workDir := r.services.WorkDir
	if sess := r.Session(); sess != nil {
		if activeWD := strings.TrimSpace(sess.State().WorkDir); activeWD != "" {
			workDir = activeWD
		}
	}
	return r.services.SessionManager.List(workDir, includeAll)
}

// Close aborts and drains any active operation on the current session, closes it idempotently,
// and marks the Runtime closed.
func (r *Runtime) Close(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	r.opMu.Lock()
	defer r.opMu.Unlock()

	r.mu.Lock()
	if r.closed {
		err := r.closeErr
		r.mu.Unlock()
		return err
	}
	r.closed = true
	oldSess := r.session
	unsub := r.unsubSession
	r.session = nil
	r.unsubSession = nil
	r.mu.Unlock()

	if unsub != nil {
		unsub()
	}

	var closeErr error
	if oldSess != nil {
		if oldSess.State().Busy {
			oldSess.Abort()
			_ = oldSess.WaitForIdle(ctx)
		}
		closeErr = oldSess.Close(ctx)
	}

	r.mu.Lock()
	r.closeErr = closeErr
	r.mu.Unlock()
	return closeErr
}

func (r *Runtime) requireIdleActiveSession() (*Session, error) {
	r.mu.RLock()
	closed := r.closed
	cur := r.session
	r.mu.RUnlock()

	if closed {
		return nil, hyperion.ErrSessionClosed
	}
	if cur != nil && cur.State().Busy {
		return nil, hyperion.ErrSessionBusy
	}
	return cur, nil
}

func (r *Runtime) mergeTransitionOptions(perCall []Option, adjust func(*Options)) (Options, bool) {
	merged := cloneOptions(r.baseOpts)
	if !r.includeBaseOptRes {
		// Base resource options are already loaded into r.services.Resources; clear them
		// before applying per-call overrides so extensions/MCP configs are never duplicated
		// and a per-call ResourceLoader override is not clobbered by base options.
		merged.SystemPromptPrefixOverride = ""
		merged.AppendPrompt = nil
		merged.AppendSessionEnv = nil
		merged.Skills = nil
		merged.Extensions = nil
		merged.MCPConfigs = nil
		merged.MCPConfigFile = ""
		merged.MCPFlagSpecs = nil
	}
	if adjust != nil {
		adjust(&merged)
	}
	for _, fn := range perCall {
		if fn != nil {
			fn(&merged)
		}
	}
	return merged, r.includeBaseOptRes || len(perCall) > 0
}

func (r *Runtime) commitTransition(ctx context.Context, reason string, oldSess *Session, res *CreateSessionResult) (*Session, error) {
	var prevID string
	if oldSess != nil {
		prevID = oldSess.State().SessionID
	}

	r.mu.Lock()
	oldUnsub := r.unsubSession
	r.adoptSessionLocked(res.Session)
	baseDiagCount := 0
	if r.services != nil {
		baseDiagCount = len(r.services.Diagnostics)
	}
	if len(res.Diagnostics) > baseDiagCount {
		r.diagnostics = append(r.diagnostics, res.Diagnostics[baseDiagCount:]...)
	}
	r.mu.Unlock()

	if oldUnsub != nil {
		oldUnsub()
	}
	if oldSess != nil {
		_ = oldSess.Close(ctx)
	}

	r.dispatchSessionChanged(SessionChangedEvent{
		Reason:            reason,
		PreviousSessionID: prevID,
		Session:           res.Session,
	})
	return res.Session, nil
}

func (r *Runtime) adoptSessionLocked(sess *Session) {
	r.session = sess
	if sess != nil {
		r.unsubSession = sess.Subscribe(r.dispatchEvent)
	} else {
		r.unsubSession = nil
	}
}

func (r *Runtime) dispatchEvent(ev hyperion.Event) {
	r.subMu.RLock()
	subs := slices.Clone(r.eventSubs)
	r.subMu.RUnlock()
	for _, entry := range subs {
		entry.fn(ev)
	}
}

func (r *Runtime) dispatchSessionChanged(ev SessionChangedEvent) {
	r.subMu.RLock()
	subs := slices.Clone(r.changeSubs)
	r.subMu.RUnlock()
	for _, entry := range subs {
		entry.fn(ev)
	}
}
