package rpc

import (
	"cmp"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"hydrion"
	"hydrion/sdk"
)

type sdkRuntimeBackend struct {
	rt *sdk.Runtime
}

type sdkSessionBackend struct {
	sess *sdk.Session
}

// NewSDKBackend adapts a live *sdk.Runtime into the narrow rpc.RuntimeBackend
// interface consumed by rpc.Server. Session() resolves dynamically on every
// call so NewSession, SwitchSession, and Fork transitions stay transparent.
func NewSDKBackend(rt *sdk.Runtime) RuntimeBackend {
	return &sdkRuntimeBackend{rt: rt}
}

func (b *sdkRuntimeBackend) Session() SessionBackend {
	if b == nil || b.rt == nil {
		return nil
	}
	sess := b.rt.Session()
	if sess == nil {
		return nil
	}
	return &sdkSessionBackend{sess: sess}
}

func (b *sdkRuntimeBackend) ListModels(_ context.Context) ([]ModelInfo, error) {
	if b == nil || b.rt == nil {
		return nil, NewRPCError(ErrCodeClosed, "sdk runtime is not initialized")
	}
	specs := b.rt.ListModels()
	out := make([]ModelInfo, 0, len(specs))
	for _, spec := range specs {
		out = append(out, modelInfoFromSDK(spec))
	}
	return out, nil
}

func (b *sdkRuntimeBackend) SetModel(_ context.Context, req SetModelParams) (SetModelData, error) {
	if b == nil || b.rt == nil {
		return SetModelData{}, NewRPCError(ErrCodeClosed, "sdk runtime is not initialized")
	}
	sess := b.rt.Session()
	if sess == nil {
		return SetModelData{}, NewRPCError(ErrCodeClosed, "no active session")
	}
	if _, err := sess.SetModelWithOptions(sdk.SetModelRequest{
		Query:           req.Model,
		Provider:        req.Provider,
		ReasoningEffort: req.ReasoningEffort,
	}); err != nil {
		return SetModelData{}, wrapSDKError(err)
	}
	st := sess.State()
	return SetModelData{
		Provider:        st.Provider,
		Model:           st.Model,
		ReasoningEffort: st.ReasoningEffort,
	}, nil
}

func (b *sdkRuntimeBackend) SetThinkingLevel(_ context.Context, level string) (string, error) {
	if b == nil || b.rt == nil {
		return "", NewRPCError(ErrCodeClosed, "sdk runtime is not initialized")
	}
	sess := b.rt.Session()
	if sess == nil {
		return "", NewRPCError(ErrCodeClosed, "no active session")
	}
	if err := sess.SetReasoningEffort(level); err != nil {
		return "", wrapSDKError(err)
	}
	return sess.State().ReasoningEffort, nil
}

func (b *sdkRuntimeBackend) ListSessions(_ context.Context, req ListSessionsParams) ([]SessionInfo, error) {
	if b == nil || b.rt == nil {
		return nil, NewRPCError(ErrCodeClosed, "sdk runtime is not initialized")
	}

	var (
		locs []hydrion.TracedSessionLocation
		err  error
	)
	if !req.AllWorkspaces && strings.TrimSpace(req.WorkDir) != "" {
		svc := b.rt.Services()
		if svc == nil || svc.SessionManager == nil {
			return nil, NewRPCError(ErrCodeUnsupported, "session manager is not configured")
		}
		locs, err = svc.SessionManager.List(req.WorkDir, false)
	} else {
		locs, err = b.rt.ListSessions(req.AllWorkspaces)
	}
	if err != nil {
		return nil, wrapSDKError(err)
	}

	out := make([]SessionInfo, 0, len(locs))
	for _, loc := range locs {
		out = append(out, sessionInfoFromTraceLocation(loc))
	}
	return out, nil
}

func (b *sdkRuntimeBackend) NewSession(ctx context.Context, req NewSessionParams) (StateData, error) {
	if b == nil || b.rt == nil {
		return StateData{}, NewRPCError(ErrCodeClosed, "sdk runtime is not initialized")
	}
	var opts []sdk.Option
	if wd := strings.TrimSpace(req.WorkDir); wd != "" {
		opts = append(opts, sdk.WithWorkDir(wd))
	}
	if m := strings.TrimSpace(req.Model); m != "" {
		opts = append(opts, sdk.WithModel(m))
	}
	if effort := strings.TrimSpace(req.ReasoningEffort); effort != "" {
		opts = append(opts, sdk.WithReasoningEffort(effort))
	}
	if req.ReadOnly != nil {
		opts = append(opts, sdk.WithReadOnly(*req.ReadOnly))
	}

	sess, err := b.rt.NewSession(ctx, opts...)
	if err != nil {
		return StateData{}, wrapSDKError(err)
	}
	return stateDataFromSDK(sess.State()), nil
}

func (b *sdkRuntimeBackend) SwitchSession(ctx context.Context, sessionID, traceRoot string) (StateData, error) {
	if b == nil || b.rt == nil {
		return StateData{}, NewRPCError(ErrCodeClosed, "sdk runtime is not initialized")
	}
	var opts []sdk.Option
	if root := strings.TrimSpace(traceRoot); root != "" {
		opts = append(opts, sdk.WithTraceDir(root))
	}
	sess, err := b.rt.SwitchSession(ctx, sessionID, opts...)
	if err != nil {
		return StateData{}, wrapSDKError(err)
	}
	return stateDataFromSDK(sess.State()), nil
}

func (b *sdkRuntimeBackend) ForkSession(ctx context.Context, req ForkParams) (ForkData, error) {
	if b == nil || b.rt == nil {
		return ForkData{}, NewRPCError(ErrCodeClosed, "sdk runtime is not initialized")
	}
	var fallbackParent string
	if cur := b.rt.Session(); cur != nil {
		fallbackParent = cur.State().SessionID
	}

	forkOpts := sdk.ForkOptions{
		BeforeTurn: req.BeforeTurn,
		UpToSeq:    req.ThroughSeq,
	}
	sess, err := b.rt.Fork(ctx, forkOpts)
	if err != nil {
		return ForkData{}, wrapSDKError(err)
	}

	st := stateDataFromSDK(sess.State())
	parentID := fallbackParent
	forkedFromSeq := 0
	forkedFromTurn := st.Turns

	if st.TraceDir != "" {
		if loaded, loadErr := hydrion.LoadTrace(filepath.Dir(st.TraceDir), st.SessionID); loadErr == nil {
			parentID = cmp.Or(loaded.Meta.ParentSessionID, parentID)
			forkedFromSeq = loaded.Meta.ForkedFromSeq
			forkedFromTurn = loaded.Meta.ForkedFromTurn
		}
	}

	return ForkData{
		SessionID:       st.SessionID,
		ParentSessionID: parentID,
		ForkedFromSeq:   forkedFromSeq,
		ForkedFromTurn:  forkedFromTurn,
		State:           st,
	}, nil
}

func (b *sdkRuntimeBackend) Close(ctx context.Context) error {
	if b == nil || b.rt == nil {
		return nil
	}
	return wrapSDKError(b.rt.Close(ctx))
}

func (s *sdkSessionBackend) RunTurn(ctx context.Context, prompt string, onEvent func(hydrion.Event)) (hydrion.TurnResult, error) {
	if s == nil || s.sess == nil {
		return hydrion.TurnResult{}, hydrion.ErrSessionClosed
	}
	return s.sess.Prompt(ctx, prompt, onEvent)
}

func (s *sdkSessionBackend) Steer(text string) error {
	if s == nil || s.sess == nil {
		return NewRPCError(ErrCodeClosed, "no active session")
	}
	return wrapSDKError(s.sess.Steer(text))
}

func (s *sdkSessionBackend) FollowUp(text string) error {
	if s == nil || s.sess == nil {
		return NewRPCError(ErrCodeClosed, "no active session")
	}
	return wrapSDKError(s.sess.FollowUp(text))
}

func (s *sdkSessionBackend) ClearQueue() (steering, followUp []string) {
	if s == nil || s.sess == nil {
		return nil, nil
	}
	return s.sess.ClearQueue()
}

func (s *sdkSessionBackend) Abort() {
	if s == nil || s.sess == nil {
		return
	}
	_ = s.sess.Abort()
}

func (s *sdkSessionBackend) Compact(ctx context.Context, instructions string) (hydrion.CompactionResult, error) {
	if s == nil || s.sess == nil {
		return hydrion.CompactionResult{}, NewRPCError(ErrCodeClosed, "no active session")
	}
	res, err := s.sess.CompactWithInstructions(ctx, instructions)
	return res, wrapSDKError(err)
}

func (s *sdkSessionBackend) Messages() []hydrion.SequencedMessage {
	if s == nil || s.sess == nil {
		return nil
	}
	return s.sess.Messages()
}

func (s *sdkSessionBackend) State() StateData {
	if s == nil || s.sess == nil {
		return StateData{ProtocolVersion: ProtocolVersion}
	}
	return stateDataFromSDK(s.sess.State())
}

func stateDataFromSDK(st sdk.SessionState) StateData {
	return StateData{
		ProtocolVersion: ProtocolVersion,
		SessionID:       st.SessionID,
		WorkDir:         st.WorkDir,
		TraceDir:        st.TraceDir,
		TraceFile:       st.TraceFile,
		Provider:        st.Provider,
		Model:           st.Model,
		ReasoningEffort: st.ReasoningEffort,
		ReadOnly:        st.ReadOnly,
		Busy:            st.Busy,
		ActiveTurnID:    st.ActiveTurnID,
		Turns:           st.Turns,
		Steps:           st.Steps,
		Messages:        st.Messages,
		PendingSteering: st.PendingSteering,
		PendingFollowUp: st.PendingFollowUp,
		TotalUsage:      st.TotalUsage,
		Sandbox:         st.Sandbox,
	}
}

func modelInfoFromSDK(spec sdk.ModelSpec) ModelInfo {
	// Explicitly project only public metadata so APIKey and Headers can never cross the wire.
	return ModelInfo{
		Provider:       spec.Provider,
		ID:             spec.ID,
		DisplayName:    spec.DisplayName,
		API:            spec.API,
		Source:         spec.Source,
		Reasoning:      len(spec.ThinkingLevels) > 0 || strings.TrimSpace(spec.DefaultThinking) != "",
		ThinkingLevels: slices.Clone(spec.ThinkingLevels),
		ContextWindow:  spec.ContextWindow,
	}
}

func sessionInfoFromTraceLocation(loc hydrion.TracedSessionLocation) SessionInfo {
	return SessionInfo{
		SessionID:       loc.SessionID,
		ParentSessionID: loc.ParentSessionID,
		Provider:        loc.Provider,
		Model:           loc.Model,
		WorkDir:         loc.WorkDir,
		TraceRoot:       loc.TraceRoot,
		Turns:           loc.Turns,
		Steps:           loc.Steps,
		FirstPrompt:     loc.FirstPrompt,
		TotalUsage:      loc.TotalUsage,
		UpdatedAt:       loc.UpdatedAt,
	}
}

func wrapSDKError(err error) error {
	if err == nil {
		return nil
	}
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) {
		return err
	}
	switch {
	case errors.Is(err, sdk.ErrModelNotFound), errors.Is(err, sdk.ErrSessionNotFound):
		return NewRPCError(ErrCodeNotFound, err.Error())
	case errors.Is(err, sdk.ErrModelAmbiguous),
		errors.Is(err, sdk.ErrSessionAmbiguous),
		errors.Is(err, sdk.ErrProviderInvalid),
		errors.Is(err, hydrion.ErrInvalidForkBoundary):
		return NewRPCError(ErrCodeInvalidArgs, err.Error())
	case errors.Is(err, hydrion.ErrSessionBusy):
		return NewRPCError(ErrCodeBusy, err.Error())
	case errors.Is(err, hydrion.ErrSessionClosed):
		return NewRPCError(ErrCodeClosed, err.Error())
	case strings.Contains(err.Error(), "cannot fork an in-memory session"):
		return NewRPCError(ErrCodeUnsupported, err.Error())
	default:
		return err
	}
}
