package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"hyperion"
	"hyperion/magpie"
	"hyperion/sdk"
	"hyperion/tui"
)

var (
	_ tui.Backend           = (*sdkBackend)(nil)
	_ tui.ModeSwitchBackend = (*sdkBackend)(nil)
)

type sdkBackend struct {
	rt           *sdk.Runtime
	env          *magpie.Environment
	workDir      string
	startupDiags []sdk.Diagnostic

	mu                 sync.Mutex
	latestPromptTokens int64
	pendingSteering    []string
	pendingFollowUp    []string
	allowSession       map[string]bool
	closed             bool
	closeErr           error

	approvalCh chan tui.PendingApproval
	doneCh     chan struct{}
	closeOnce  sync.Once
}

func newSDKBackend(env *magpie.Environment, workDir string, startupDiags []sdk.Diagnostic) *sdkBackend {
	return &sdkBackend{
		env:          env,
		workDir:      workDir,
		startupDiags: slices.Clone(startupDiags),
		allowSession: make(map[string]bool),
		approvalCh:   make(chan tui.PendingApproval),
		doneCh:       make(chan struct{}),
	}
}

func (b *sdkBackend) setRuntime(rt *sdk.Runtime) {
	b.mu.Lock()
	b.rt = rt
	b.mu.Unlock()
}

func (b *sdkBackend) runtime() *sdk.Runtime {
	b.mu.Lock()
	rt := b.rt
	b.mu.Unlock()
	return rt
}

func (b *sdkBackend) session() *sdk.Session {
	if rt := b.runtime(); rt != nil {
		return rt.Session()
	}
	return nil
}

func (b *sdkBackend) recordPromptTokens(n int64) {
	if n <= 0 {
		return
	}
	b.mu.Lock()
	b.latestPromptTokens = n
	b.mu.Unlock()
}

func (b *sdkBackend) promptTokens() int64 {
	b.mu.Lock()
	n := b.latestPromptTokens
	b.mu.Unlock()
	return n
}

func (b *sdkBackend) resetSessionTracking() {
	b.mu.Lock()
	b.latestPromptTokens = 0
	b.pendingSteering = nil
	b.pendingFollowUp = nil
	b.allowSession = make(map[string]bool)
	b.mu.Unlock()
}

func (b *sdkBackend) modelSpecs() []sdk.ModelSpec {
	if rt := b.runtime(); rt != nil {
		if models := rt.ListModels(); len(models) > 0 {
			return models
		}
	}
	if b.env != nil {
		return b.env.Models
	}
	return nil
}

func (b *sdkBackend) findModelSpec(provider, modelID, requestModel string) (sdk.ModelSpec, bool) {
	return findModelSpecIn(b.modelSpecs(), provider, modelID, requestModel)
}

func findModelSpecIn(specs []sdk.ModelSpec, provider, modelID, requestModel string) (sdk.ModelSpec, bool) {
	if len(specs) == 0 {
		return sdk.ModelSpec{}, false
	}
	if modelID != "" {
		for _, s := range specs {
			if s.ID == modelID && matchesProviderOrAPI(s, provider) {
				return s, true
			}
		}
		for _, s := range specs {
			if s.ID == modelID {
				return s, true
			}
		}
	}
	for _, s := range specs {
		if matchesProviderOrAPI(s, provider) && matchesModelSpec(s, modelID, requestModel) {
			return s, true
		}
	}
	for _, s := range specs {
		if matchesModelSpec(s, modelID, requestModel) {
			return s, true
		}
	}
	return sdk.ModelSpec{}, false
}

func matchesProviderOrAPI(s sdk.ModelSpec, provider string) bool {
	if provider == "" {
		return true
	}
	return strings.EqualFold(s.Provider, provider) || (s.API != "" && strings.EqualFold(s.API, provider))
}

func matchesModelSpec(s sdk.ModelSpec, modelID, requestModel string) bool {
	if modelID != "" && (s.ID == modelID || s.DisplayName == modelID || s.WireModelID() == modelID) {
		return true
	}
	if requestModel != "" && (s.RequestModel == requestModel || s.WireModelID() == requestModel || s.ID == requestModel) {
		return true
	}
	return false
}

func applyDefaultThinking(sess *sdk.Session, specs []sdk.ModelSpec) {
	if sess == nil {
		return
	}
	st := sess.State()
	if strings.TrimSpace(st.ReasoningEffort) != "" {
		return
	}
	spec, ok := findModelSpecIn(specs, st.Provider, st.Model, st.RequestModel)
	if !ok {
		return
	}
	if def := strings.TrimSpace(spec.DefaultThinking); def != "" {
		_ = sess.SetReasoningEffort(def)
	}
}

func (b *sdkBackend) State() tui.SessionState {
	wd := b.workDir
	out := tui.SessionState{
		WorkDir: wd,
	}

	sess := b.session()
	var st sdk.SessionState
	if sess != nil {
		st = sess.State()
		if strings.TrimSpace(st.WorkDir) != "" {
			wd = st.WorkDir
		}
		out.SessionID = st.SessionID
		out.WorkDir = wd
		out.Provider = st.Provider
		out.Model = st.Model
		out.DisplayModel = st.Model
		out.ReasoningEffort = st.ReasoningEffort
		out.ReadOnly = st.ReadOnly
		out.SafetyMode = string(st.SafetyMode)
		out.SandboxRuntime = string(st.SandboxRuntime)
		out.Busy = st.Busy
		if spec, ok := b.findModelSpec(st.Provider, st.Model, st.RequestModel); ok {
			if spec.Provider != "" {
				out.Provider = spec.Provider
			}
			if spec.DisplayName != "" {
				out.DisplayModel = spec.DisplayName
			} else if spec.ID != "" {
				out.DisplayModel = spec.ID
			}
			out.ContextWindow = spec.ContextWindow
			out.ThinkingLevels = slices.Clone(spec.ThinkingLevels)
		}
	}

	out.GitBranch = detectGitBranch(wd)

	if st.ContextWindow > 0 {
		out.ContextWindow = st.ContextWindow
	}

	b.mu.Lock()
	promptTokens := b.latestPromptTokens
	if st.PromptTokens > 0 {
		promptTokens = st.PromptTokens
	}
	if sess != nil && st.PendingSteering == 0 {
		b.pendingSteering = nil
	}
	if sess != nil && st.PendingFollowUp == 0 {
		b.pendingFollowUp = nil
	}
	out.PendingSteering = slices.Clone(b.pendingSteering)
	out.PendingFollowUp = slices.Clone(b.pendingFollowUp)
	b.mu.Unlock()

	out.TotalUsage = tui.Usage{
		InputTokens:     st.TotalUsage.InputTokens,
		OutputTokens:    st.TotalUsage.OutputTokens,
		CacheReadTokens: st.TotalUsage.CacheReadTokens,
		PromptTokens:    promptTokens,
	}
	return out
}

func (b *sdkBackend) Diagnostics() []tui.Diagnostic {
	var all []sdk.Diagnostic
	all = append(all, b.startupDiags...)
	if rt := b.runtime(); rt != nil {
		all = append(all, rt.Diagnostics()...)
	}
	if len(all) == 0 {
		return nil
	}
	out := make([]tui.Diagnostic, 0, len(all))
	for _, d := range all {
		level := string(d.Severity)
		if level == "" {
			level = "info"
		}
		out = append(out, tui.Diagnostic{
			Level:   level,
			Source:  d.Source,
			Message: d.Message,
		})
	}
	return out
}

func (b *sdkBackend) History() []tui.HistoryItem {
	sess := b.session()
	if sess == nil {
		return nil
	}
	return hydrateHistory(sess.Messages())
}

func (b *sdkBackend) ListModels() []tui.ModelOption {
	specs := b.modelSpecs()
	if len(specs) == 0 {
		return nil
	}
	var activeSpec sdk.ModelSpec
	var hasActive bool
	if sess := b.session(); sess != nil {
		st := sess.State()
		activeSpec, hasActive = findModelSpecIn(specs, st.Provider, st.Model, st.RequestModel)
	}

	out := make([]tui.ModelOption, 0, len(specs))
	for _, s := range specs {
		display := s.DisplayName
		if display == "" {
			display = s.ID
		}
		isCurrent := hasActive && s.ID == activeSpec.ID && strings.EqualFold(s.Provider, activeSpec.Provider)
		out = append(out, tui.ModelOption{
			ID:             s.ID,
			Provider:       s.Provider,
			DisplayName:    display,
			ContextWindow:  s.ContextWindow,
			ThinkingLevels: slices.Clone(s.ThinkingLevels),
			Current:        isCurrent,
		})
	}
	return out
}

func (b *sdkBackend) ListSkills() []tui.SkillInfo {
	if b.env == nil || len(b.env.Skills) == 0 {
		return nil
	}
	out := make([]tui.SkillInfo, 0, len(b.env.Skills))
	for _, s := range b.env.Skills {
		out = append(out, tui.SkillInfo{
			Name:        s.Name,
			Description: s.Description,
			Path:        s.Path,
			Source:      s.Source,
		})
	}
	return out
}

func (b *sdkBackend) BuildSkillPrompt(name, extraArgs string) (string, error) {
	if b.env == nil {
		return "", errors.New("skills are not available")
	}
	entry, body, err := b.env.ReadSkillBody(name)
	if err != nil {
		return "", err
	}
	return formatSkillPrompt(entry, body, extraArgs), nil
}

func (b *sdkBackend) ListMCPServers() []tui.MCPServerInfo {
	sess := b.session()
	if sess == nil {
		return nil
	}
	servers := sess.MCPServers()
	if len(servers) == 0 {
		return nil
	}
	out := make([]tui.MCPServerInfo, 0, len(servers))
	for _, srv := range servers {
		out = append(out, tui.MCPServerInfo{
			Name:      srv.Name,
			Transport: srv.Transport,
			Endpoint:  srv.Endpoint,
			ToolCount: len(srv.Tools),
			Tools:     slices.Clone(srv.Tools),
		})
	}
	return out
}

func (b *sdkBackend) Subscribe(fn func(tui.Event)) func() {
	rt := b.runtime()
	if rt == nil || fn == nil {
		return func() {}
	}

	unsubEvents := rt.Subscribe(func(ev hyperion.Event) {
		switch ev.Kind {
		case hyperion.EventSteering:
			b.consumeQueuedPreview(true, ev.Text)
		case hyperion.EventFollowUp:
			b.consumeQueuedPreview(false, ev.Text)
		}
		if tev, ok := translateEvent(ev, b.promptTokens()); ok {
			fn(tev)
		}
	})

	unsubChanges := rt.OnSessionChanged(func(_ sdk.SessionChangedEvent) {
		b.resetSessionTracking()
		fn(tui.Event{Kind: tui.EventSessionChange})
	})

	var once sync.Once
	return func() {
		once.Do(func() {
			unsubEvents()
			unsubChanges()
		})
	}
}

func (b *sdkBackend) consumeQueuedPreview(steering bool, text string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if steering {
		b.pendingSteering = removeQueuedText(b.pendingSteering, text)
	} else {
		b.pendingFollowUp = removeQueuedText(b.pendingFollowUp, text)
	}
}

func removeQueuedText(items []string, text string) []string {
	if len(items) == 0 {
		return nil
	}
	for i, item := range items {
		if item == text {
			return append(items[:i], items[i+1:]...)
		}
	}
	return items[1:]
}

func (b *sdkBackend) Submit(ctx context.Context, text string, mode tui.SubmitMode) (tui.SubmitResult, error) {
	sess := b.session()
	if sess == nil {
		return tui.SubmitResult{}, hyperion.ErrSessionClosed
	}

	behavior := sdk.StreamingSteer
	if mode == tui.SubmitFollowUp {
		behavior = sdk.StreamingFollowUp
	}

	sub, err := sess.SubmitPrompt(ctx, text, behavior, nil)
	if err != nil {
		return tui.SubmitResult{}, err
	}
	if sub.Disposition == sdk.DispositionQueued {
		b.mu.Lock()
		if mode == tui.SubmitFollowUp {
			b.pendingFollowUp = append(b.pendingFollowUp, text)
		} else {
			b.pendingSteering = append(b.pendingSteering, text)
		}
		b.mu.Unlock()
		return tui.SubmitResult{Queued: true}, nil
	}
	return tui.SubmitResult{
		Queued: false,
		TurnID: sub.TurnID,
	}, nil
}

func (b *sdkBackend) Abort() bool {
	sess := b.session()
	if sess == nil {
		return false
	}
	return sess.Abort()
}

func (b *sdkBackend) ClearQueue() (steering, followUp []string) {
	b.mu.Lock()
	b.pendingSteering = nil
	b.pendingFollowUp = nil
	b.mu.Unlock()

	sess := b.session()
	if sess == nil {
		return nil, nil
	}
	return sess.ClearQueue()
}

func (b *sdkBackend) SwitchModel(_ context.Context, modelID string) error {
	sess := b.session()
	if sess == nil {
		return hyperion.ErrSessionClosed
	}

	curEffort := strings.TrimSpace(sess.State().ReasoningEffort)
	spec, hasSpec := b.findModelSpec("", modelID, modelID)
	nextEffort, clearEffort := resolveModelThinkingEffort(curEffort, spec, hasSpec)

	if _, err := sess.SetModelWithOptions(sdk.SetModelRequest{
		Query:           modelID,
		ReasoningEffort: nextEffort,
	}); err != nil {
		return err
	}
	if clearEffort {
		return sess.SetReasoningEffort("")
	}
	return nil
}

func resolveModelThinkingEffort(current string, spec sdk.ModelSpec, hasSpec bool) (next string, clear bool) {
	if !hasSpec || current == "" {
		return "", false
	}
	if len(spec.ThinkingLevels) == 0 {
		return "", true
	}
	if matched, ok := matchThinkingLevel(spec.ThinkingLevels, current); ok {
		return matched, false
	}
	if def := strings.TrimSpace(spec.DefaultThinking); def != "" && !strings.EqualFold(def, "off") {
		if matched, ok := matchThinkingLevel(spec.ThinkingLevels, def); ok {
			return matched, false
		}
		return def, false
	}
	return "", true
}

func matchThinkingLevel(levels []string, target string) (string, bool) {
	for _, lv := range levels {
		if strings.EqualFold(lv, target) {
			return lv, true
		}
	}
	return "", false
}

func (b *sdkBackend) SetThinking(_ context.Context, level string) error {
	sess := b.session()
	if sess == nil {
		return hyperion.ErrSessionClosed
	}
	lv := strings.TrimSpace(level)
	if strings.EqualFold(lv, "off") {
		st := sess.State()
		spec, hasSpec := b.findModelSpec(st.Provider, st.Model, st.RequestModel)
		if !hasSpec {
			lv = ""
		} else if _, ok := matchThinkingLevel(spec.ThinkingLevels, "off"); !ok {
			lv = ""
		}
	}
	return sess.SetReasoningEffort(lv)
}

func (b *sdkBackend) ListSafetyModes() []tui.ModeOption {
	var current hyperion.SafetyMode
	if sess := b.session(); sess != nil {
		st := sess.State()
		current = st.SafetyMode
		if current == "" {
			if st.ReadOnly {
				current = hyperion.SafetyModeReadOnly
			} else {
				current = hyperion.SafetyModeAuto
			}
		}
	}
	modes := hyperion.AllSafetyModes()
	out := make([]tui.ModeOption, 0, len(modes))
	for _, m := range modes {
		out = append(out, tui.ModeOption{
			ID:          string(m.Mode),
			Title:       m.Title,
			Description: m.Description,
			Current:     m.Mode == current,
		})
	}
	return out
}

func (b *sdkBackend) SetSafetyMode(ctx context.Context, mode string) error {
	sess := b.session()
	if sess == nil {
		return hyperion.ErrSessionClosed
	}
	parsed, err := hyperion.ParseSafetyMode(mode)
	if err != nil {
		return err
	}
	return sess.SetSafetyMode(ctx, parsed)
}

func (b *sdkBackend) ListSandboxRuntimes() []tui.ModeOption {
	var current hyperion.SandboxRuntime
	if sess := b.session(); sess != nil {
		current = sess.State().SandboxRuntime
		if current == "" {
			current = hyperion.SandboxRuntimeBun
		}
	}
	runtimes := hyperion.AllSandboxRuntimes()
	out := make([]tui.ModeOption, 0, len(runtimes))
	for _, rt := range runtimes {
		desc := rt.Description
		if !hyperion.IsSandboxRuntimeRegistered(rt.Runtime) {
			if desc != "" {
				desc += " (unavailable in this build)"
			} else {
				desc = "unavailable in this build"
			}
		}
		out = append(out, tui.ModeOption{
			ID:          string(rt.Runtime),
			Title:       rt.Title,
			Description: desc,
			Current:     rt.Runtime == current,
		})
	}
	return out
}

func (b *sdkBackend) SetSandboxRuntime(ctx context.Context, runtime string) error {
	sess := b.session()
	if sess == nil {
		return hyperion.ErrSessionClosed
	}
	parsed, err := hyperion.ParseSandboxRuntime(runtime)
	if err != nil {
		return err
	}
	return sess.SetSandboxRuntime(ctx, parsed)
}

func (b *sdkBackend) Compact(ctx context.Context, instructions string) error {
	sess := b.session()
	if sess == nil {
		return hyperion.ErrSessionClosed
	}
	if strings.TrimSpace(instructions) == "" {
		_, err := sess.Compact(ctx)
		return err
	}
	_, err := sess.CompactWithInstructions(ctx, instructions)
	return err
}

func (b *sdkBackend) NewSession(ctx context.Context) error {
	rt := b.runtime()
	if rt == nil {
		return hyperion.ErrSessionClosed
	}
	sess, err := rt.NewSession(ctx)
	if err != nil {
		return err
	}
	applyDefaultThinking(sess, b.modelSpecs())
	return nil
}

func (b *sdkBackend) ListSessions(_ context.Context) ([]tui.SessionSummary, error) {
	rt := b.runtime()
	if rt == nil {
		return nil, hyperion.ErrSessionClosed
	}
	locs, err := rt.ListSessions(false)
	if err != nil {
		return nil, err
	}
	var currentID string
	if sess := b.session(); sess != nil {
		currentID = sess.State().SessionID
	}

	out := make([]tui.SessionSummary, 0, len(locs))
	for _, loc := range locs {
		updatedAt := ""
		if !loc.UpdatedAt.IsZero() {
			updatedAt = loc.UpdatedAt.Local().Format("2006-01-02 15:04")
		}
		out = append(out, tui.SessionSummary{
			SessionID: loc.SessionID,
			UpdatedAt: updatedAt,
			Turns:     loc.Turns,
			Preview:   strings.TrimSpace(loc.FirstPrompt),
			Current:   loc.SessionID == currentID,
		})
	}
	return out, nil
}

func (b *sdkBackend) SwitchSession(ctx context.Context, sessionID string) error {
	rt := b.runtime()
	if rt == nil {
		return hyperion.ErrSessionClosed
	}
	_, err := rt.SwitchSession(ctx, sessionID)
	return err
}

func (b *sdkBackend) approve(ctx context.Context, req hyperion.ApprovalRequest) (bool, string) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return false, "session closed"
	}
	if req.Capability != "" && b.allowSession[req.Capability] {
		b.mu.Unlock()
		return true, "allowed for session"
	}
	b.mu.Unlock()

	replyCh := make(chan tui.ApprovalDecision, 1)
	pending := tui.PendingApproval{
		Request: tui.ApprovalRequest{
			Turn:       req.Turn,
			Step:       req.Step,
			Capability: req.Capability,
			Risk:       string(req.Risk),
			ArgsJSON:   string(req.Args),
		},
		Respond: func(dec tui.ApprovalDecision) {
			select {
			case replyCh <- dec:
			default:
			}
		},
	}

	select {
	case b.approvalCh <- pending:
	case <-ctx.Done():
		return false, "approval canceled"
	case <-b.doneCh:
		return false, "session closed"
	}

	select {
	case dec := <-replyCh:
		if dec.Allowed {
			if dec.AllowSession && req.Capability != "" {
				b.mu.Lock()
				b.allowSession[req.Capability] = true
				b.mu.Unlock()
			}
			return true, dec.Reason
		}
		if reason := strings.TrimSpace(dec.Reason); reason != "" {
			return false, reason
		}
		return false, "denied by user"
	case <-ctx.Done():
		return false, "approval canceled"
	case <-b.doneCh:
		return false, "session closed"
	}
}

func (b *sdkBackend) ApprovalRequests() <-chan tui.PendingApproval {
	return b.approvalCh
}

func (b *sdkBackend) Close(ctx context.Context) error {
	b.closeOnce.Do(func() {
		b.mu.Lock()
		b.closed = true
		rt := b.rt
		b.mu.Unlock()

		close(b.doneCh)

		if ctx == nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
		}

		var errs []error
		if rt != nil {
			if err := rt.Close(ctx); err != nil {
				errs = append(errs, err)
			}
		}
		if b.env != nil {
			if err := b.env.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		b.mu.Lock()
		b.closeErr = errors.Join(errs...)
		b.mu.Unlock()
	})

	b.mu.Lock()
	err := b.closeErr
	b.mu.Unlock()
	return err
}
