package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hyperion"
	"hyperion/model"
)

type fakeSession struct {
	mu               sync.Mutex
	state            StateData
	messages         []hyperion.SequencedMessage
	steering         []string
	steeredBlocks    [][]model.Block
	followUp         []string
	lastPromptBlocks []model.Block
	approvalForEdits bool
	abortCount       int
	onRunTurn        func(ctx context.Context, s *fakeSession, prompt string, onEvent func(hyperion.Event)) (hyperion.TurnResult, error)
	onCompact        func(ctx context.Context, instructions string) (hyperion.CompactionResult, error)
	activeCancel     context.CancelFunc
}

func newFakeSession(id string) *fakeSession {
	return &fakeSession{
		state: StateData{
			ProtocolVersion: ProtocolVersion,
			SessionID:       id,
			WorkDir:         "/tmp/work",
			TraceDir:        "/tmp/traces/" + id,
			TraceFile:       "/tmp/traces/" + id + "/trace.jsonl",
			Provider:        "anthropic",
			Model:           "anthropic/claude-sonnet",
			ReasoningEffort: "medium",
			SafetyMode:      hyperion.SafetyModeAuto,
			SandboxRuntime:  hyperion.SandboxRuntimeBun,
			ContextWindow:   200000,
			Sandbox:         hyperion.SandboxSpec{Name: "fake", Language: "ts", Filesystem: hyperion.FilesystemWorkspaceRW},
		},
	}
}

func (s *fakeSession) RunTurn(ctx context.Context, prompt string, onEvent func(hyperion.Event)) (hyperion.TurnResult, error) {
	return s.RunTurnWithBlocks(ctx, prompt, nil, onEvent)
}

func (s *fakeSession) RunTurnWithBlocks(ctx context.Context, prompt string, blocks []model.Block, onEvent func(hyperion.Event)) (hyperion.TurnResult, error) {
	runCtx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	s.activeCancel = cancel
	s.state.Busy = true
	s.lastPromptBlocks = slices.Clone(blocks)
	hook := s.onRunTurn
	s.mu.Unlock()

	defer func() {
		cancel()
		s.mu.Lock()
		s.activeCancel = nil
		s.state.Busy = false
		s.state.ActiveTurnID = ""
		s.mu.Unlock()
	}()

	if hook != nil {
		return hook(runCtx, s, prompt, onEvent)
	}

	s.mu.Lock()
	s.state.Turns++
	turn := s.state.Turns
	turnID := fmt.Sprintf("t%d", turn)
	s.state.ActiveTurnID = turnID
	seq := len(s.messages) + 1
	userBlocks := make([]model.Block, 0, 1+len(blocks))
	if prompt != "" || len(blocks) == 0 {
		userBlocks = append(userBlocks, model.Block{Kind: model.BlockText, Text: prompt})
	}
	userBlocks = append(userBlocks, blocks...)
	s.messages = append(s.messages,
		hyperion.SequencedMessage{Seq: seq, Msg: model.Message{Role: model.RoleUser, Blocks: userBlocks}},
		hyperion.SequencedMessage{Seq: seq + 1, Msg: model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "echo:" + prompt}}}},
	)
	s.state.Messages = len(s.messages)
	s.mu.Unlock()

	onEvent(hyperion.Event{Kind: hyperion.EventTurnStart, Turn: turn, TurnID: turnID, Prompt: prompt})
	onEvent(hyperion.Event{Kind: hyperion.EventTextDelta, Turn: turn, TurnID: turnID, Text: "echo:" + prompt})
	res := hyperion.TurnResult{
		Turn:       turn,
		TurnID:     turnID,
		Steps:      1,
		Reply:      "echo:" + prompt,
		StopReason: "end_turn",
		Outcome:    hyperion.TurnCompleted,
		Usage:      model.Usage{InputTokens: 12, OutputTokens: 6},
	}
	onEvent(hyperion.Event{
		Kind:       hyperion.EventTurnEnd,
		Turn:       turn,
		TurnID:     turnID,
		Step:       1,
		Outcome:    hyperion.TurnCompleted,
		StopReason: "end_turn",
		Reply:      res.Reply,
		TurnUsage:  res.Usage,
	})
	return res, nil
}

func (s *fakeSession) Steer(text string) error {
	return s.SteerWithBlocks(text, nil)
}

func (s *fakeSession) SteerWithBlocks(text string, blocks []model.Block) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.steering = append(s.steering, text)
	if len(blocks) > 0 {
		s.steeredBlocks = append(s.steeredBlocks, slices.Clone(blocks))
	}
	s.state.PendingSteering = len(s.steering)
	return nil
}

func (s *fakeSession) FollowUp(text string) error {
	return s.FollowUpWithBlocks(text, nil)
}

func (s *fakeSession) FollowUpWithBlocks(text string, _ []model.Block) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.followUp = append(s.followUp, text)
	s.state.PendingFollowUp = len(s.followUp)
	return nil
}

func (s *fakeSession) ClearQueue() (steering, followUp []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	steering = slices.Clone(s.steering)
	followUp = slices.Clone(s.followUp)
	s.steering = nil
	s.followUp = nil
	s.state.PendingSteering = 0
	s.state.PendingFollowUp = 0
	return steering, followUp
}

func (s *fakeSession) Abort() {
	s.mu.Lock()
	s.abortCount++
	cancel := s.activeCancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *fakeSession) Compact(ctx context.Context, instructions string) (hyperion.CompactionResult, error) {
	s.mu.Lock()
	hook := s.onCompact
	s.mu.Unlock()
	if hook != nil {
		return hook(ctx, instructions)
	}
	return hyperion.CompactionResult{
		Performed:     true,
		Kind:          hyperion.PassHardFold,
		FirstKeptSeq:  3,
		CompartmentID: 1,
		ArchivedCount: 2,
		Summary:       "compacted:" + instructions,
		Usage:         model.Usage{InputTokens: 50, OutputTokens: 20},
	}, nil
}

func (s *fakeSession) Messages() []hyperion.SequencedMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.messages)
}

func (s *fakeSession) State() StateData {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

type fakeRuntime struct {
	mu           sync.Mutex
	active       *fakeSession
	sessions     map[string]*fakeSession
	models       []ModelInfo
	nextSessNum  int
	closedCount  atomic.Int32
	forkHook     func(ctx context.Context, req ForkParams) (ForkData, error)
	setModelHook func(ctx context.Context, req SetModelParams) (SetModelData, error)
}

func newFakeRuntime() *fakeRuntime {
	initial := newFakeSession("sess-1")
	return &fakeRuntime{
		active: initial,
		sessions: map[string]*fakeSession{
			"sess-1": initial,
		},
		models: []ModelInfo{
			{
				Provider:       "anthropic",
				ID:             "claude-sonnet",
				DisplayName:    "Claude Sonnet",
				API:            "anthropic",
				Source:         "builtin",
				Reasoning:      true,
				ThinkingLevels: []string{"off", "low", "medium", "high"},
				ContextWindow:  200000,
			},
			{
				Provider:    "openai",
				ID:          "gpt-5",
				DisplayName: "GPT-5",
				API:         "openai-responses",
				Source:      "local",
				Reasoning:   true,
			},
		},
		nextSessNum: 1,
	}
}

func (r *fakeRuntime) Session() SessionBackend {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active
}

func (r *fakeRuntime) ListModels(_ context.Context) ([]ModelInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.models), nil
}

func (r *fakeRuntime) SetModel(ctx context.Context, req SetModelParams) (SetModelData, error) {
	r.mu.Lock()
	hook := r.setModelHook
	r.mu.Unlock()
	if hook != nil {
		return hook(ctx, req)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if req.Model == "missing-model" {
		return SetModelData{}, NewRPCError(ErrCodeNotFound, "model not found")
	}
	provider := req.Provider
	modelName := req.Model
	if p, rest, ok := strings.Cut(req.Model, "/"); ok && provider == "" {
		provider = p
		modelName = rest
	}
	if provider == "" {
		provider = r.active.state.Provider
	}
	r.active.mu.Lock()
	r.active.state.Provider = provider
	r.active.state.Model = provider + "/" + modelName
	if req.ReasoningEffort != "" {
		r.active.state.ReasoningEffort = req.ReasoningEffort
	}
	effort := r.active.state.ReasoningEffort
	r.active.mu.Unlock()
	return SetModelData{Provider: provider, Model: provider + "/" + modelName, ReasoningEffort: effort}, nil
}

func (r *fakeRuntime) SetThinkingLevel(_ context.Context, level string) (string, error) {
	r.mu.Lock()
	sess := r.active
	r.mu.Unlock()
	sess.mu.Lock()
	sess.state.ReasoningEffort = level
	sess.mu.Unlock()
	return level, nil
}

func (r *fakeRuntime) SetMode(_ context.Context, req SetModeParams) (StateData, error) {
	r.mu.Lock()
	sess := r.active
	r.mu.Unlock()
	sess.mu.Lock()
	if req.SafetyMode != "" {
		sess.state.SafetyMode = req.SafetyMode
		sess.state.ReadOnly = req.SafetyMode == hyperion.SafetyModeReadOnly
	}
	if req.SandboxRuntime != "" {
		sess.state.SandboxRuntime = req.SandboxRuntime
	}
	st := sess.state
	sess.mu.Unlock()
	return st, nil
}

func (r *fakeRuntime) ListSessions(_ context.Context, req ListSessionsParams) ([]SessionInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]SessionInfo, 0, len(r.sessions))
	for _, s := range r.sessions {
		st := s.State()
		if !req.AllWorkspaces && req.WorkDir != "" && st.WorkDir != req.WorkDir {
			continue
		}
		out = append(out, SessionInfo{
			SessionID: st.SessionID,
			Provider:  st.Provider,
			Model:     st.Model,
			WorkDir:   st.WorkDir,
			TraceRoot: "/tmp/traces",
			Turns:     st.Turns,
			Steps:     st.Steps,
			UpdatedAt: time.Date(2026, 11, 29, 13, 0, 0, 0, time.UTC),
		})
	}
	return out, nil
}

func (r *fakeRuntime) NewSession(_ context.Context, req NewSessionParams) (StateData, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextSessNum++
	id := fmt.Sprintf("sess-%d", r.nextSessNum)
	ns := newFakeSession(id)
	if req.WorkDir != "" {
		ns.state.WorkDir = req.WorkDir
	}
	if req.Model != "" {
		ns.state.Model = req.Model
	}
	if req.ReasoningEffort != "" {
		ns.state.ReasoningEffort = req.ReasoningEffort
	}
	if req.ReadOnly != nil {
		ns.state.ReadOnly = *req.ReadOnly
		if *req.ReadOnly {
			ns.state.SafetyMode = hyperion.SafetyModeReadOnly
		} else if ns.state.SafetyMode == hyperion.SafetyModeReadOnly {
			ns.state.SafetyMode = hyperion.SafetyModeAuto
		}
	}
	if req.ApprovalForEdits != nil {
		ns.approvalForEdits = *req.ApprovalForEdits
	}
	if req.SafetyMode != "" {
		ns.state.SafetyMode = req.SafetyMode
		ns.state.ReadOnly = req.SafetyMode == hyperion.SafetyModeReadOnly
	}
	if req.SandboxRuntime != "" {
		ns.state.SandboxRuntime = req.SandboxRuntime
	}
	r.sessions[id] = ns
	r.active = ns
	return ns.State(), nil
}

func (r *fakeRuntime) SwitchSession(ctx context.Context, sessionID, traceRoot string) (StateData, error) {
	return r.SwitchSessionWithParams(ctx, SwitchSessionParams{
		SessionID: sessionID,
		TraceRoot: traceRoot,
	})
}

func (r *fakeRuntime) SwitchSessionWithParams(_ context.Context, req SwitchSessionParams) (StateData, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	target, ok := r.sessions[req.SessionID]
	if !ok {
		return StateData{}, NewRPCError(ErrCodeNotFound, fmt.Sprintf("session %q not found", req.SessionID))
	}
	target.mu.Lock()
	if req.Model != "" {
		target.state.Model = req.Model
	}
	if req.ReasoningEffort != "" {
		target.state.ReasoningEffort = req.ReasoningEffort
	}
	if req.ReadOnly != nil {
		target.state.ReadOnly = *req.ReadOnly
		if *req.ReadOnly {
			target.state.SafetyMode = hyperion.SafetyModeReadOnly
		} else if target.state.SafetyMode == hyperion.SafetyModeReadOnly {
			target.state.SafetyMode = hyperion.SafetyModeAuto
		}
	}
	if req.ApprovalForEdits != nil {
		target.approvalForEdits = *req.ApprovalForEdits
	}
	if req.SafetyMode != "" {
		target.state.SafetyMode = req.SafetyMode
		target.state.ReadOnly = req.SafetyMode == hyperion.SafetyModeReadOnly
	}
	if req.SandboxRuntime != "" {
		target.state.SandboxRuntime = req.SandboxRuntime
	}
	target.mu.Unlock()
	r.active = target
	return target.State(), nil
}

func (r *fakeRuntime) ForkSession(ctx context.Context, req ForkParams) (ForkData, error) {
	r.mu.Lock()
	hook := r.forkHook
	r.mu.Unlock()
	if hook != nil {
		return hook(ctx, req)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	parent := r.active
	parentState := parent.State()
	r.nextSessNum++
	id := fmt.Sprintf("sess-%d", r.nextSessNum)
	forked := newFakeSession(id)
	forked.state.WorkDir = parentState.WorkDir
	forked.state.Model = parentState.Model
	forkedSeq := len(parent.messages)
	forkedTurn := parentState.Turns
	if req.BeforeTurn > 0 {
		forkedTurn = max(0, req.BeforeTurn-1)
		forkedSeq = forkedTurn * 2
	} else if req.ThroughSeq > 0 {
		forkedSeq = req.ThroughSeq
	}
	forked.state.Turns = forkedTurn
	r.sessions[id] = forked
	r.active = forked
	return ForkData{
		SessionID:       id,
		ParentSessionID: parentState.SessionID,
		ForkedFromSeq:   forkedSeq,
		ForkedFromTurn:  forkedTurn,
		State:           forked.State(),
	}, nil
}

func (r *fakeRuntime) Close(_ context.Context) error {
	r.closedCount.Add(1)
	return nil
}

type pipeHarness struct {
	rt             *fakeRuntime
	srv            *Server
	approvalBridge *ApprovalBridge
	dialogBridge   *DialogBridge
	clientIn       *io.PipeReader
	serverOut      *io.PipeWriter
	serverIn       *io.PipeReader
	clientOut      *io.PipeWriter
	serveErrCh     chan error
	waitOnce       sync.Once
	serveErr       error
}

func (h *pipeHarness) waitServe() error {
	h.waitOnce.Do(func() {
		h.serveErr = <-h.serveErrCh
	})
	return h.serveErr
}

func newPipeHarness(t *testing.T, rt *fakeRuntime, ab *ApprovalBridge, db *DialogBridge, maxLineLen int) *pipeHarness {
	t.Helper()
	if rt == nil {
		rt = newFakeRuntime()
	}
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	srv := NewServer(rt, ServerOptions{
		In:             serverIn,
		Out:            serverOut,
		MaxLineLen:     maxLineLen,
		ApprovalBridge: ab,
		DialogBridge:   db,
	})
	serveErrCh := make(chan error, 1)
	go func() {
		err := srv.Serve(context.Background())
		_ = serverOut.Close()
		serveErrCh <- err
	}()
	h := &pipeHarness{
		rt:             rt,
		srv:            srv,
		approvalBridge: ab,
		dialogBridge:   db,
		clientIn:       clientIn,
		serverOut:      serverOut,
		serverIn:       serverIn,
		clientOut:      clientOut,
		serveErrCh:     serveErrCh,
	}
	t.Cleanup(func() {
		_ = clientOut.Close()
		_ = srv.Close()
		_ = clientIn.Close()
		_ = h.waitServe()
	})
	return h
}

func TestServerPromptResponseStrictlyBeforeTurnStart(t *testing.T) {
	// Run multiple rounds to verify response(prompt) is ALWAYS emitted before turn_start.
	for round := range 10 {
		rt := newFakeRuntime()
		h := newPipeHarness(t, rt, nil, nil, 0)
		fw := NewFrameWriter(h.clientOut)
		fr := NewFrameReader(h.clientIn, DefaultMaxLineLen)

		if err := fw.WriteJSON(map[string]any{
			"id":      "p1",
			"type":    CmdPrompt,
			"message": fmt.Sprintf("hello-%d", round),
		}); err != nil {
			t.Fatalf("write prompt: %v", err)
		}

		// Frame 0 MUST be response(command:"prompt", disposition:"started", turn_id:"t1").
		f0, err := fr.ReadFrame()
		if err != nil {
			t.Fatalf("round %d read frame 0: %v", round, err)
		}
		var resp Response
		if err := json.Unmarshal(f0, &resp); err != nil {
			t.Fatalf("decode frame 0: %v", err)
		}
		if resp.Type != EventTypeResponse || resp.ID != "p1" || resp.Command != CmdPrompt || !resp.Success {
			t.Fatalf("round %d frame 0 must be prompt response, got %s", round, string(f0))
		}
		var pd PromptData
		if err := json.Unmarshal(resp.Data, &pd); err != nil {
			t.Fatalf("decode PromptData: %v", err)
		}
		if pd.Disposition != DispositionStarted || pd.TurnID != "t1" {
			t.Fatalf("unexpected PromptData: %+v", pd)
		}

		// Frame 1 MUST be turn_start(turn_id:"t1").
		f1, err := fr.ReadFrame()
		if err != nil {
			t.Fatalf("round %d read frame 1: %v", round, err)
		}
		env1, _ := ParseEventEnvelope(f1)
		tsEv, ok := env1.AsTurnStart()
		if !ok || tsEv.TurnID != "t1" {
			t.Fatalf("round %d frame 1 must be turn_start(t1), got %s", round, string(f1))
		}

		// Drain until turn_end and verify single authoritative turn_end.
		turnEnds := 0
		for {
			raw, err := fr.ReadFrame()
			if err != nil {
				t.Fatalf("read event: %v", err)
			}
			env, _ := ParseEventEnvelope(raw)
			if env.Type == EventTypeTurnEnd {
				turnEnds++
				te, ok := env.AsTurnEnd()
				if !ok || te.TurnID != "t1" || te.Outcome != hyperion.TurnCompleted {
					t.Fatalf("unexpected turn_end: %+v", te)
				}
				break
			}
		}
		if turnEnds != 1 {
			t.Fatalf("turnEnds = %d, want 1", turnEnds)
		}

		_ = h.clientOut.Close()
		if err := h.waitServe(); err != nil {
			t.Fatalf("Serve error on EOF: %v", err)
		}
	}
}

func TestServerParseAndValidationErrorCodes(t *testing.T) {
	rt := newFakeRuntime()
	rt.forkHook = func(_ context.Context, req ForkParams) (ForkData, error) {
		if req.ThroughSeq == 99 {
			return ForkData{}, hyperion.ErrInvalidForkBoundary
		}
		return ForkData{}, NewRPCError(ErrCodeInternal, "boom")
	}

	h := newPipeHarness(t, rt, nil, nil, 128)
	fr := NewFrameReader(h.clientIn, DefaultMaxLineLen)

	sendRaw := func(line string) Response {
		t.Helper()
		if _, err := io.WriteString(h.clientOut, line+"\n"); err != nil {
			t.Fatalf("write raw: %v", err)
		}
		raw, err := fr.ReadFrame()
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		var resp Response
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("unmarshal response: %v (%q)", err, string(raw))
		}
		return resp
	}

	cases := []struct {
		name     string
		line     string
		wantCode string
		wantCmd  string
		wantID   string
	}{
		{"malformed_json", `{not valid`, ErrCodeParseError, "parse", ""},
		{"non_object_json", `[1,2,3]`, ErrCodeParseError, "parse", ""},
		{"oversized_line", `{"type":"get_state","pad":"` + strings.Repeat("z", 200) + `"}`, ErrCodeParseError, "parse", ""},
		{"missing_type", `{"id":"e1"}`, ErrCodeInvalidArgs, "parse", "e1"},
		{"unknown_cmd", `{"id":"e2","type":"no_such_cmd"}`, ErrCodeUnknownCommand, "no_such_cmd", "e2"},
		{"empty_prompt", `{"id":"e3","type":"prompt","message":"   "}`, ErrCodeInvalidArgs, CmdPrompt, "e3"},
		{"bad_streaming_behavior", `{"id":"e4","type":"prompt","message":"hi","streaming_behavior":"nope"}`, ErrCodeInvalidArgs, CmdPrompt, "e4"},
		{"steer_idle", `{"id":"e5","type":"steer","message":"redirect"}`, ErrCodeNoActiveTurn, CmdSteer, "e5"},
		{"follow_up_idle", `{"id":"e6","type":"follow_up","message":"next"}`, ErrCodeNoActiveTurn, CmdFollowUp, "e6"},
		{"bad_thinking", `{"id":"e7","type":"set_thinking_level","level":"galaxy"}`, ErrCodeInvalidArgs, CmdSetThinkingLevel, "e7"},
		{"empty_set_mode", `{"id":"e18","type":"set_mode"}`, ErrCodeInvalidArgs, CmdSetMode, "e18"},
		{"bad_set_mode_safety", `{"id":"e19","type":"set_mode","safety_mode":"yolo"}`, ErrCodeInvalidArgs, CmdSetMode, "e19"},
		{"bad_set_mode_runtime", `{"id":"e20","type":"set_mode","sandbox_runtime":"wasm"}`, ErrCodeInvalidArgs, CmdSetMode, "e20"},
		{"bad_new_session_safety", `{"id":"e21","type":"new_session","safety_mode":"yolo"}`, ErrCodeInvalidArgs, CmdNewSession, "e21"},
		{"bad_switch_safety", `{"id":"e22","type":"switch_session","session_id":"sess-1","safety_mode":"yolo"}`, ErrCodeInvalidArgs, CmdSwitchSession, "e22"},
		{"empty_set_model", `{"id":"e8","type":"set_model","model":""}`, ErrCodeInvalidArgs, CmdSetModel, "e8"},
		{"missing_model", `{"id":"e9","type":"set_model","model":"missing-model"}`, ErrCodeNotFound, CmdSetModel, "e9"},
		{"empty_switch", `{"id":"e10","type":"switch_session","session_id":""}`, ErrCodeInvalidArgs, CmdSwitchSession, "e10"},
		{"bad_switch_thinking", `{"id":"e17","type":"switch_session","session_id":"sess-1","reasoning_effort":"galaxy"}`, ErrCodeInvalidArgs, CmdSwitchSession, "e17"},
		{"missing_switch", `{"id":"e11","type":"switch_session","session_id":"ghost"}`, ErrCodeNotFound, CmdSwitchSession, "e11"},
		{"fork_mutually_exclusive", `{"id":"e12","type":"fork","before_turn":2,"through_seq":4}`, ErrCodeInvalidArgs, CmdFork, "e12"},
		{"fork_invalid_boundary", `{"id":"e13","type":"fork","through_seq":99}`, ErrCodeInvalidArgs, CmdFork, "e13"},
		{"fork_internal_error", `{"id":"e14","type":"fork"}`, ErrCodeInternal, CmdFork, "e14"},
		{"approval_unsupported", `{"id":"e15","type":"approval_response","request_id":"apr-1","allow":true}`, ErrCodeUnsupported, CmdApprovalResponse, "e15"},
		{"dialog_unsupported", `{"id":"e16","type":"dialog_response","request_id":"dlg-1","confirmed":true}`, ErrCodeUnsupported, CmdDialogResponse, "e16"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := sendRaw(tc.line)
			if resp.Success {
				t.Fatalf("expected failure for %s, got success: %+v", tc.name, resp)
			}
			if resp.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q (resp=%+v)", resp.Code, tc.wantCode, resp)
			}
			if resp.Command != tc.wantCmd {
				t.Fatalf("command = %q, want %q", resp.Command, tc.wantCmd)
			}
			if resp.ID != tc.wantID {
				t.Fatalf("id = %q, want %q", resp.ID, tc.wantID)
			}
		})
	}

	// Verify server remained healthy after parse/oversize errors.
	okResp := sendRaw(`{"id":"ok1","type":"get_state"}`)
	if !okResp.Success || okResp.ID != "ok1" {
		t.Fatalf("expected healthy get_state after errors, got %+v", okResp)
	}
}

func TestServerStreamingBehaviorAndSteerPreemption(t *testing.T) {
	rt := newFakeRuntime()
	turn1Entered := make(chan struct{})
	releaseTurn1 := make(chan struct{})

	var callCount atomic.Int32
	rt.active.onRunTurn = func(ctx context.Context, s *fakeSession, prompt string, onEvent func(hyperion.Event)) (hyperion.TurnResult, error) {
		n := callCount.Add(1)
		s.mu.Lock()
		s.state.Turns++
		turn := s.state.Turns
		tid := fmt.Sprintf("t%d", turn)
		s.mu.Unlock()

		onEvent(hyperion.Event{Kind: hyperion.EventTurnStart, Turn: turn, TurnID: tid, Prompt: prompt})
		if n == 1 {
			close(turn1Entered)
			select {
			case <-ctx.Done():
				onEvent(hyperion.Event{
					Kind:    hyperion.EventTurnEnd,
					Turn:    turn,
					TurnID:  tid,
					Outcome: hyperion.TurnCanceled,
					Error:   ctx.Err().Error(),
				})
				return hyperion.TurnResult{Turn: turn, TurnID: tid, Outcome: hyperion.TurnCanceled}, ctx.Err()
			case <-releaseTurn1:
			}
		}
		onEvent(hyperion.Event{Kind: hyperion.EventTextDelta, Turn: turn, TurnID: tid, Text: "done:" + prompt})
		res := hyperion.TurnResult{Turn: turn, TurnID: tid, Steps: 1, Reply: "done:" + prompt, StopReason: "end_turn", Outcome: hyperion.TurnCompleted}
		onEvent(hyperion.Event{Kind: hyperion.EventTurnEnd, Turn: turn, TurnID: tid, Step: 1, Outcome: hyperion.TurnCompleted, StopReason: "end_turn", Reply: res.Reply})
		return res, nil
	}

	h := newPipeHarness(t, rt, nil, nil, 0)
	client := NewClient(h.clientIn, h.clientOut)
	defer client.Close()

	var (
		evMu   sync.Mutex
		events []EventEnvelope
	)
	turn1CanceledCh := make(chan TurnEndEvent, 1)
	turn2CompletedCh := make(chan TurnEndEvent, 1)

	client.Subscribe(func(ev EventEnvelope) {
		evMu.Lock()
		events = append(events, ev)
		evMu.Unlock()
		if te, ok := ev.AsTurnEnd(); ok {
			if te.TurnID == "t1" {
				turn1CanceledCh <- te
			} else if te.TurnID == "t2" {
				turn2CompletedCh <- te
			}
		}
	})

	ctx := context.Background()
	p1, err := client.Prompt(ctx, "long task", StreamingReject)
	if err != nil || p1.Disposition != DispositionStarted || p1.TurnID != "t1" {
		t.Fatalf("Prompt(t1) = %+v, err=%v", p1, err)
	}
	<-turn1Entered

	// Verify get_state reflects active turn.
	st, err := client.GetState(ctx)
	if err != nil || !st.Busy || st.ActiveTurnID != "t1" {
		t.Fatalf("expected busy state with t1, got %+v err=%v", st, err)
	}

	// streaming_behavior:"reject" (default) must return code "busy".
	if _, err := client.Prompt(ctx, "rejected", StreamingReject); err == nil {
		t.Fatal("expected busy error on reject")
	} else if rpcErr, ok := err.(*RPCError); !ok || rpcErr.Code != ErrCodeBusy {
		t.Fatalf("expected RPCError busy, got %#v", err)
	}

	// streaming_behavior:"steer" queues steering on t1.
	qSteer, err := client.Prompt(ctx, "steer-1", StreamingSteer)
	if err != nil || qSteer.Disposition != DispositionQueued || qSteer.TurnID != "t1" || qSteer.Queue != "steer" {
		t.Fatalf("Prompt(steer) = %+v, err=%v", qSteer, err)
	}

	// streaming_behavior:"follow_up" queues follow-up on t1.
	qFollow, err := client.Prompt(ctx, "follow-1", StreamingFollowUp)
	if err != nil || qFollow.Disposition != DispositionQueued || qFollow.TurnID != "t1" || qFollow.Queue != "follow_up" {
		t.Fatalf("Prompt(follow_up) = %+v, err=%v", qFollow, err)
	}

	// Explicit steer{preempt:false} also queues onto t1.
	sQueued, err := client.Steer(ctx, "steer-2", false)
	if err != nil || sQueued.Disposition != DispositionQueued || sQueued.TurnID != "t1" {
		t.Fatalf("Steer(preempt=false) = %+v, err=%v", sQueued, err)
	}

	// Explicit follow_up queues onto t1.
	fQueued, err := client.FollowUp(ctx, "follow-2")
	if err != nil || fQueued.Disposition != DispositionQueued || fQueued.TurnID != "t1" {
		t.Fatalf("FollowUp = %+v, err=%v", fQueued, err)
	}

	// clear_queue drains and returns FIFO slices.
	cleared, err := client.ClearQueue(ctx)
	if err != nil {
		t.Fatalf("ClearQueue: %v", err)
	}
	if !slices.Equal(cleared.Steering, []string{"steer-1", "steer-2"}) || !slices.Equal(cleared.FollowUp, []string{"follow-1", "follow-2"}) {
		t.Fatalf("unexpected cleared queues: %+v", cleared)
	}

	// Queue stale items again to verify steer{preempt:true} clears them atomically.
	_, _ = client.Steer(ctx, "stale-steer", false)
	_, _ = client.FollowUp(ctx, "stale-follow")

	// Server-atomic preemption: cancels t1 with stop_reason:"preempted" and starts t2.
	preemptRes, err := client.Steer(ctx, "urgent pivot", true)
	if err != nil {
		t.Fatalf("Steer(preempt=true): %v", err)
	}
	if preemptRes.Disposition != DispositionPreempted || preemptRes.TurnID != "t2" || preemptRes.CanceledTurnID != "t1" {
		t.Fatalf("unexpected preempt response: %+v", preemptRes)
	}

	select {
	case te1 := <-turn1CanceledCh:
		if te1.Outcome != hyperion.TurnCanceled || te1.StopReason != "preempted" {
			t.Fatalf("expected t1 canceled/preempted, got %+v", te1)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for t1 turn_end")
	}

	select {
	case te2 := <-turn2CompletedCh:
		if te2.Outcome != hyperion.TurnCompleted || te2.Reply != "done:urgent pivot" {
			t.Fatalf("unexpected t2 turn_end: %+v", te2)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for t2 turn_end")
	}

	// Stale queues must have been cleared by preemption.
	afterClear, err := client.ClearQueue(ctx)
	if err != nil || len(afterClear.Steering) != 0 || len(afterClear.FollowUp) != 0 {
		t.Fatalf("expected empty queues after preemption, got %+v err=%v", afterClear, err)
	}

	// Preempt when idle starts a fresh turn cleanly without canceled_turn_id.
	idlePreempt, err := client.Steer(ctx, "fresh from idle", true)
	if err != nil || idlePreempt.Disposition != DispositionPreempted || idlePreempt.TurnID != "t3" || idlePreempt.CanceledTurnID != "" {
		t.Fatalf("unexpected idle preempt response: %+v err=%v", idlePreempt, err)
	}
}

func TestServerAbortActiveTurnAndContextCancelAndClosedCode(t *testing.T) {
	t.Run("abort_active_turn", func(t *testing.T) {
		rt := newFakeRuntime()
		started := make(chan struct{})
		rt.active.onRunTurn = func(ctx context.Context, _ *fakeSession, _ string, onEvent func(hyperion.Event)) (hyperion.TurnResult, error) {
			onEvent(hyperion.Event{Kind: hyperion.EventTurnStart, Turn: 1, TurnID: "t1", Prompt: "wait"})
			close(started)
			<-ctx.Done()
			return hyperion.TurnResult{Turn: 1, TurnID: "t1", Outcome: hyperion.TurnCanceled}, ctx.Err()
		}

		h := newPipeHarness(t, rt, nil, nil, 0)
		client := NewClient(h.clientIn, h.clientOut)
		defer client.Close()

		turnEndCh := make(chan TurnEndEvent, 1)
		client.Subscribe(func(ev EventEnvelope) {
			if te, ok := ev.AsTurnEnd(); ok {
				turnEndCh <- te
			}
		})

		ctx := context.Background()
		if _, err := client.Prompt(ctx, "wait", StreamingReject); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		<-started

		ab, err := client.Abort(ctx)
		if err != nil || !ab.Aborted || ab.TurnID != "t1" {
			t.Fatalf("Abort active turn = %+v, err=%v", ab, err)
		}

		select {
		case te := <-turnEndCh:
			if te.TurnID != "t1" || te.Outcome != hyperion.TurnCanceled {
				t.Fatalf("unexpected canceled turn_end: %+v", te)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for canceled turn_end")
		}
	})

	t.Run("closed_error_code_mapping", func(t *testing.T) {
		rt := newFakeRuntime()
		rt.setModelHook = func(_ context.Context, _ SetModelParams) (SetModelData, error) {
			return SetModelData{}, hyperion.ErrSessionClosed
		}
		h := newPipeHarness(t, rt, nil, nil, 0)
		client := NewClient(h.clientIn, h.clientOut)
		defer client.Close()

		_, err := client.SetModel(context.Background(), SetModelParams{Model: "claude"})
		if rpcErr, ok := err.(*RPCError); !ok || rpcErr.Code != ErrCodeClosed {
			t.Fatalf("expected RPCError closed, got %#v", err)
		}
	})

	t.Run("serve_context_cancel_drains_turn", func(t *testing.T) {
		rt := newFakeRuntime()
		started := make(chan struct{})
		rt.active.onRunTurn = func(ctx context.Context, _ *fakeSession, _ string, onEvent func(hyperion.Event)) (hyperion.TurnResult, error) {
			onEvent(hyperion.Event{Kind: hyperion.EventTurnStart, Turn: 1, TurnID: "t1", Prompt: "block"})
			close(started)
			<-ctx.Done()
			return hyperion.TurnResult{Turn: 1, TurnID: "t1", Outcome: hyperion.TurnCanceled}, ctx.Err()
		}

		serverIn, clientOut := io.Pipe()
		clientIn, serverOut := io.Pipe()
		defer clientOut.Close()
		defer clientIn.Close()

		srvCtx, srvCancel := context.WithCancel(context.Background())
		srv := NewServer(rt, ServerOptions{In: serverIn, Out: serverOut})
		errCh := make(chan error, 1)
		go func() {
			err := srv.Serve(srvCtx)
			_ = serverOut.Close()
			errCh <- err
		}()

		client := NewClient(clientIn, clientOut)
		defer client.Close()

		if _, err := client.Prompt(context.Background(), "block", StreamingReject); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		<-started
		srvCancel()

		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("expected Serve to return context.Canceled, got %v", err)
		}
		if rt.closedCount.Load() != 1 {
			t.Fatalf("expected backend closed once on ctx cancel, got %d", rt.closedCount.Load())
		}
	})
}

func TestApprovalBridgeAllowDenyTimeoutAndDisconnect(t *testing.T) {
	t.Run("unbound_fail_closed", func(t *testing.T) {
		b := NewApprovalBridge(ApprovalBridgeOptions{Timeout: time.Second})
		allow, reason := b.Approver()(context.Background(), hyperion.ApprovalRequest{Capability: "mcp.test.write", Risk: hyperion.RiskMutating})
		if allow || reason == "" {
			t.Fatalf("unbound bridge must fail closed, got allow=%v reason=%q", allow, reason)
		}
	})

	t.Run("allow_and_deny_via_rpc", func(t *testing.T) {
		ab := NewApprovalBridge(ApprovalBridgeOptions{Timeout: 5 * time.Second})
		rt := newFakeRuntime()
		h := newPipeHarness(t, rt, ab, nil, 0)
		client := NewClient(h.clientIn, h.clientOut)
		defer client.Close()

		resolvedCh := make(chan ApprovalResolvedEvent, 4)
		client.Subscribe(func(ev EventEnvelope) {
			if ar, ok := ev.AsApprovalResolved(); ok {
				resolvedCh <- ar
			}
		})

		client.SetApprovalHandler(func(_ context.Context, req ApprovalRequestEvent) (bool, string) {
			if req.Capability == "mcp.allow.op" {
				return true, "approved by user"
			}
			return false, "denied by policy"
		})

		allow, reason := ab.Approver()(context.Background(), hyperion.ApprovalRequest{
			Turn:       1,
			Step:       2,
			Capability: "mcp.allow.op",
			Risk:       hyperion.RiskMutating,
			Args:       json.RawMessage(`{"x":1}`),
		})
		if !allow || reason != "approved by user" {
			t.Fatalf("allow call got (%v, %q)", allow, reason)
		}
		ev1 := <-resolvedCh
		if !ev1.Allow || ev1.Source != ApprovalSourceClient {
			t.Fatalf("unexpected resolved event 1: %+v", ev1)
		}

		allow, reason = ab.Approver()(context.Background(), hyperion.ApprovalRequest{
			Turn:       1,
			Step:       3,
			Capability: "mcp.deny.op",
			Risk:       hyperion.RiskMutating,
		})
		if allow || reason != "denied by policy" {
			t.Fatalf("deny call got (%v, %q)", allow, reason)
		}
		ev2 := <-resolvedCh
		if ev2.Allow || ev2.Source != ApprovalSourceClient {
			t.Fatalf("unexpected resolved event 2: %+v", ev2)
		}

		// Unknown request_id returns not_found.
		err := client.RespondApproval(context.Background(), ApprovalResponseParams{RequestID: "apr-missing", Allow: true})
		if rpcErr, ok := err.(*RPCError); !ok || rpcErr.Code != ErrCodeNotFound {
			t.Fatalf("expected not_found for unknown approval id, got %#v", err)
		}
	})

	t.Run("timeout_fail_closed", func(t *testing.T) {
		ab := NewApprovalBridge(ApprovalBridgeOptions{Timeout: 60 * time.Millisecond})
		h := newPipeHarness(t, newFakeRuntime(), ab, nil, 0)
		client := NewClient(h.clientIn, h.clientOut)
		defer client.Close()

		// Handler intentionally blocks until ctx canceled by server's approval_resolved(timeout).
		client.SetApprovalHandler(func(ctx context.Context, _ ApprovalRequestEvent) (bool, string) {
			<-ctx.Done()
			return true, "too late"
		})

		resolvedCh := make(chan ApprovalResolvedEvent, 1)
		client.Subscribe(func(ev EventEnvelope) {
			if ar, ok := ev.AsApprovalResolved(); ok {
				resolvedCh <- ar
			}
		})

		allow, reason := ab.Approver()(context.Background(), hyperion.ApprovalRequest{
			Turn:       1,
			Step:       1,
			Capability: "mcp.slow.op",
			Risk:       hyperion.RiskMutating,
		})
		if allow || !strings.Contains(reason, "timed out") {
			t.Fatalf("expected timeout denial, got (%v, %q)", allow, reason)
		}
		select {
		case ar := <-resolvedCh:
			if ar.Allow || ar.Source != ApprovalSourceTimeout {
				t.Fatalf("expected timeout approval_resolved, got %+v", ar)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for approval_resolved(timeout)")
		}
	})

	t.Run("ctx_canceled_fail_closed", func(t *testing.T) {
		ab := NewApprovalBridge(ApprovalBridgeOptions{Timeout: 5 * time.Second})
		h := newPipeHarness(t, newFakeRuntime(), ab, nil, 0)
		client := NewClient(h.clientIn, h.clientOut)
		defer client.Close()

		reqSeen := make(chan struct{})
		client.SetApprovalHandler(func(ctx context.Context, _ ApprovalRequestEvent) (bool, string) {
			close(reqSeen)
			<-ctx.Done()
			return true, "ignored"
		})
		resolvedCh := make(chan ApprovalResolvedEvent, 1)
		client.Subscribe(func(ev EventEnvelope) {
			if ar, ok := ev.AsApprovalResolved(); ok {
				resolvedCh <- ar
			}
		})

		reqCtx, cancel := context.WithCancel(context.Background())
		go func() {
			<-reqSeen
			cancel()
		}()

		allow, reason := ab.Approver()(reqCtx, hyperion.ApprovalRequest{
			Turn:       1,
			Step:       1,
			Capability: "mcp.cancel.op",
			Risk:       hyperion.RiskMutating,
		})
		if allow || !strings.Contains(reason, "canceled") {
			t.Fatalf("expected canceled denial, got (%v, %q)", allow, reason)
		}
		select {
		case ar := <-resolvedCh:
			if ar.Allow || ar.Source != ApprovalSourceCanceled {
				t.Fatalf("expected canceled approval_resolved, got %+v", ar)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for approval_resolved(canceled)")
		}
	})

	t.Run("scrubs_secrets_in_args_and_reason", func(t *testing.T) {
		ab := NewApprovalBridge(ApprovalBridgeOptions{Timeout: 5 * time.Second})
		h := newPipeHarness(t, newFakeRuntime(), ab, nil, 0)
		client := NewClient(h.clientIn, h.clientOut)
		defer client.Close()

		const (
			secretKey    = "sk-ant-api03-supersecretkey1234567890"
			secretBearer = "Bearer tok_supersecret9876543210"
			secretReason = "denied because sk-proj-reasonsecret1234567890 leaked"
		)

		reqCh := make(chan ApprovalRequestEvent, 2)
		resolvedCh := make(chan ApprovalResolvedEvent, 2)
		client.Subscribe(func(ev EventEnvelope) {
			if ar, ok := ev.AsApprovalRequest(); ok {
				reqCh <- ar
			}
			if res, ok := ev.AsApprovalResolved(); ok {
				resolvedCh <- res
			}
		})

		client.SetApprovalHandler(func(_ context.Context, _ ApprovalRequestEvent) (bool, string) {
			return false, secretReason
		})

		// 1. Valid JSON args containing secrets must stay valid JSON with secrets redacted.
		allow, reason := ab.Approver()(context.Background(), hyperion.ApprovalRequest{
			Turn:       1,
			Step:       1,
			Capability: "mcp.http.post",
			Risk:       hyperion.RiskMutating,
			Args:       json.RawMessage(fmt.Sprintf(`{"api_key":%q,"auth":%q,"note":"safe"}`, secretKey, secretBearer)),
		})
		if allow {
			t.Fatal("expected denial")
		}
		if strings.Contains(reason, "reasonsecret") {
			t.Fatalf("returned reason leaked secret: %q", reason)
		}

		reqEv := <-reqCh
		argsStr := string(reqEv.Args)
		if !json.Valid(reqEv.Args) {
			t.Fatalf("scrubbed args must remain valid JSON: %s", argsStr)
		}
		if strings.Contains(argsStr, "supersecret") {
			t.Fatalf("approval_request args leaked secret on wire: %s", argsStr)
		}
		if !strings.Contains(argsStr, `"note":"safe"`) {
			t.Fatalf("expected non-secret JSON field preserved: %s", argsStr)
		}

		resEv := <-resolvedCh
		if strings.Contains(resEv.Reason, "reasonsecret") {
			t.Fatalf("approval_resolved reason leaked secret on wire: %q", resEv.Reason)
		}

		// 2. Malformed raw args containing a secret must still redact and encode as valid JSON.
		_, _ = ab.Approver()(context.Background(), hyperion.ApprovalRequest{
			Turn:       1,
			Step:       2,
			Capability: "mcp.http.raw",
			Risk:       hyperion.RiskMutating,
			Args:       json.RawMessage(`{broken ` + secretKey),
		})
		reqEv2 := <-reqCh
		if !json.Valid(reqEv2.Args) || strings.Contains(string(reqEv2.Args), "supersecret") {
			t.Fatalf("malformed approval_request args not safely scrubbed: %s", string(reqEv2.Args))
		}
		_ = <-resolvedCh
	})

	t.Run("disconnect_fail_closed", func(t *testing.T) {
		ab := NewApprovalBridge(ApprovalBridgeOptions{Timeout: 5 * time.Second})
		h := newPipeHarness(t, newFakeRuntime(), ab, nil, 0)

		// Read approval_request frame directly, then close stdin EOF without replying.
		reqSeen := make(chan struct{})
		go func() {
			fr := NewFrameReader(h.clientIn, DefaultMaxLineLen)
			if _, err := fr.ReadFrame(); err == nil {
				close(reqSeen)
			}
			_, _ = io.Copy(io.Discard, h.clientIn)
		}()

		type result struct {
			allow  bool
			reason string
		}
		resCh := make(chan result, 1)
		go func() {
			a, r := ab.Approver()(context.Background(), hyperion.ApprovalRequest{
				Turn:       1,
				Step:       1,
				Capability: "mcp.disconnect.op",
				Risk:       hyperion.RiskMutating,
			})
			resCh <- result{a, r}
		}()

		<-reqSeen
		_ = h.clientOut.Close() // Simulate client disconnect (stdin EOF).

		select {
		case got := <-resCh:
			if got.allow {
				t.Fatalf("disconnect must fail closed, got %+v", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Approver hung after client disconnect")
		}
	})
}

func TestDialogBridgeFlows(t *testing.T) {
	db := NewDialogBridge(2 * time.Second)
	h := newPipeHarness(t, newFakeRuntime(), nil, db, 0)
	client := NewClient(h.clientIn, h.clientOut)
	defer client.Close()

	notifyCh := make(chan NotifyEvent, 1)
	client.Subscribe(func(ev EventEnvelope) {
		if n, ok := ev.AsNotify(); ok {
			notifyCh <- n
		}
	})

	client.SetDialogHandler(func(_ context.Context, req DialogRequestEvent) DialogResponseParams {
		switch req.Kind {
		case DialogKindConfirm:
			return DialogResponseParams{Confirmed: true}
		case DialogKindSelect:
			return DialogResponseParams{Value: req.Options[1]}
		case DialogKindInput:
			return DialogResponseParams{Value: "typed-value"}
		default:
			return DialogResponseParams{Canceled: true}
		}
	})

	ctx := context.Background()
	ok, err := db.Confirm(ctx, "Proceed?", "Apply patch")
	if err != nil || !ok {
		t.Fatalf("Confirm = (%v, %v)", ok, err)
	}
	chosen, accepted, err := db.Select(ctx, "Pick one", []string{"alpha", "beta"})
	if err != nil || !accepted || chosen != "beta" {
		t.Fatalf("Select = (%q, %v, %v)", chosen, accepted, err)
	}
	val, accepted, err := db.Input(ctx, "Enter tag", "v1.0.0")
	if err != nil || !accepted || val != "typed-value" {
		t.Fatalf("Input = (%q, %v, %v)", val, accepted, err)
	}

	// Default handler (nil) auto-cancels dialogs.
	client.SetDialogHandler(nil)
	val, accepted, err = db.Input(ctx, "Canceled?", "")
	if err != nil || accepted || val != "" {
		t.Fatalf("nil DialogHandler should cancel cleanly, got (%q, %v, %v)", val, accepted, err)
	}

	// Notify emits fire-and-forget notification event.
	db.Notify("warning", "disk nearly full", "sandbox")
	select {
	case n := <-notifyCh:
		if n.Level != "warning" || n.Message != "disk nearly full" || n.Source != "sandbox" {
			t.Fatalf("unexpected notify event: %+v", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for notify event")
	}

	// Unknown dialog request_id returns not_found.
	err = client.RespondDialog(ctx, DialogResponseParams{RequestID: "dlg-missing", Confirmed: true})
	if rpcErr, ok := err.(*RPCError); !ok || rpcErr.Code != ErrCodeNotFound {
		t.Fatalf("expected not_found for unknown dialog id, got %#v", err)
	}
}

func TestServerOutOfOrderIDCorrelationAndCompactAbort(t *testing.T) {
	rt := newFakeRuntime()
	compactStarted := make(chan struct{})
	releaseCompact := make(chan struct{})

	rt.active.onCompact = func(ctx context.Context, instructions string) (hyperion.CompactionResult, error) {
		close(compactStarted)
		select {
		case <-ctx.Done():
			return hyperion.CompactionResult{}, ctx.Err()
		case <-releaseCompact:
			return hyperion.CompactionResult{Performed: true, Summary: "done:" + instructions}, nil
		}
	}

	h := newPipeHarness(t, rt, nil, nil, 0)
	client := NewClient(h.clientIn, h.clientOut)
	defer client.Close()

	ctx := context.Background()
	compactErrCh := make(chan error, 1)
	go func() {
		_, err := client.Compact(ctx, "keep tests")
		compactErrCh <- err
	}()

	<-compactStarted

	// While compact is blocked, get_state responds immediately (out-of-order relative to compact).
	st, err := client.GetState(ctx)
	if err != nil || !st.Busy {
		t.Fatalf("expected busy state during compact, got %+v err=%v", st, err)
	}

	// abort cancels the in-flight compaction and waits until idle.
	ab, err := client.Abort(ctx)
	if err != nil || !ab.Aborted {
		t.Fatalf("Abort during compact = %+v, err=%v", ab, err)
	}

	select {
	case cErr := <-compactErrCh:
		if cErr == nil {
			t.Fatal("expected canceled error from aborted compact")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Compact caller did not unblock after abort")
	}

	// Session is idle again after abort.
	stAfter, err := client.GetState(ctx)
	if err != nil || stAfter.Busy {
		t.Fatalf("expected idle state after compact abort, got %+v err=%v", stAfter, err)
	}
}

func TestServerSessionLifecycleAndSessionChangedEvents(t *testing.T) {
	rt := newFakeRuntime()
	h := newPipeHarness(t, rt, nil, nil, 0)
	client := NewClient(h.clientIn, h.clientOut)
	defer client.Close()

	var (
		mu      sync.Mutex
		changes []SessionChangedEvent
	)
	client.Subscribe(func(ev EventEnvelope) {
		if sc, ok := ev.AsSessionChanged(); ok {
			mu.Lock()
			changes = append(changes, sc)
			mu.Unlock()
		}
	})

	ctx := context.Background()

	// Run a turn on sess-1 first so fork has turns.
	if _, err := client.PromptAndWait(ctx, "hello", nil); err != nil {
		t.Fatalf("PromptAndWait: %v", err)
	}

	ro := true
	s2, err := client.NewSession(ctx, NewSessionParams{WorkDir: "/tmp/ws2", ReadOnly: &ro})
	if err != nil || s2.SessionID != "sess-2" || !s2.ReadOnly {
		t.Fatalf("NewSession = %+v err=%v", s2, err)
	}

	s1Back, err := client.SwitchSession(ctx, "sess-1", "")
	if err != nil || s1Back.SessionID != "sess-1" {
		t.Fatalf("SwitchSession = %+v err=%v", s1Back, err)
	}

	forked, err := client.Fork(ctx, ForkParams{BeforeTurn: 1})
	if err != nil || forked.ParentSessionID != "sess-1" || forked.SessionID != "sess-3" {
		t.Fatalf("Fork = %+v err=%v", forked, err)
	}

	mu.Lock()
	gotChanges := slices.Clone(changes)
	mu.Unlock()

	if len(gotChanges) != 3 {
		t.Fatalf("got %d session_changed events, want 3: %+v", len(gotChanges), gotChanges)
	}
	if gotChanges[0].Reason != SessionChangeNew || gotChanges[0].PreviousSessionID != "sess-1" || gotChanges[0].SessionID != "sess-2" {
		t.Fatalf("unexpected change[0]: %+v", gotChanges[0])
	}
	if gotChanges[1].Reason != SessionChangeSwitch || gotChanges[1].PreviousSessionID != "sess-2" || gotChanges[1].SessionID != "sess-1" {
		t.Fatalf("unexpected change[1]: %+v", gotChanges[1])
	}
	if gotChanges[2].Reason != SessionChangeFork || gotChanges[2].PreviousSessionID != "sess-1" || gotChanges[2].SessionID != "sess-3" {
		t.Fatalf("unexpected change[2]: %+v", gotChanges[2])
	}
}

func TestServerOrderlyShutdownDrainsActiveWork(t *testing.T) {
	ab := NewApprovalBridge(ApprovalBridgeOptions{Timeout: 5 * time.Second})
	rt := newFakeRuntime()
	waitingApproval := make(chan struct{})
	approvalDenied := make(chan bool, 1)

	rt.active.onRunTurn = func(ctx context.Context, _ *fakeSession, _ string, onEvent func(hyperion.Event)) (hyperion.TurnResult, error) {
		onEvent(hyperion.Event{Kind: hyperion.EventTurnStart, Turn: 1, TurnID: "t1", Prompt: "need approval"})
		close(waitingApproval)
		allow, _ := ab.Approver()(ctx, hyperion.ApprovalRequest{Turn: 1, Step: 1, Capability: "mcp.test.mut", Risk: hyperion.RiskMutating})
		approvalDenied <- !allow
		return hyperion.TurnResult{Turn: 1, TurnID: "t1", Outcome: hyperion.TurnCanceled}, context.Canceled
	}

	h := newPipeHarness(t, rt, ab, nil, 0)
	// Raw writer/reader so no Client auto-approval fires before shutdown.
	fw := NewFrameWriter(h.clientOut)
	fr := NewFrameReader(h.clientIn, DefaultMaxLineLen)

	if err := fw.WriteJSON(map[string]any{"id": "p1", "type": CmdPrompt, "message": "need approval"}); err != nil {
		t.Fatalf("write prompt: %v", err)
	}

	// Read outbound frames concurrently so unbuffered io.Pipe never backpressures server writes.
	framesCh := make(chan []byte, 32)
	readDone := make(chan error, 1)
	go func() {
		for {
			raw, err := fr.ReadFrame()
			if err != nil {
				if errors.Is(err, io.EOF) {
					readDone <- nil
				} else {
					readDone <- err
				}
				close(framesCh)
				return
			}
			framesCh <- raw
		}
	}()

	<-waitingApproval

	// Send shutdown while turn is blocked inside ApprovalBridge.Approver.
	if err := fw.WriteJSON(map[string]any{"id": "s1", "type": CmdShutdown}); err != nil {
		t.Fatalf("write shutdown: %v", err)
	}

	var sawShutdownResp bool
	var sawTurnEnd bool
	for raw := range framesCh {
		if bytes.Contains(raw, []byte(`"command":"shutdown"`)) {
			var resp Response
			if err := json.Unmarshal(raw, &resp); err == nil && resp.ID == "s1" && resp.Success {
				sawShutdownResp = true
			}
		}
		if env, err := ParseEventEnvelope(raw); err == nil && env.Type == EventTypeTurnEnd {
			sawTurnEnd = true
		}
	}
	if err := <-readDone; err != nil {
		t.Fatalf("read frame: %v", err)
	}

	if err := h.waitServe(); err != nil {
		t.Fatalf("Serve returned error on shutdown: %v", err)
	}
	if !sawShutdownResp {
		t.Fatal("missing shutdown response")
	}
	if !sawTurnEnd {
		t.Fatal("expected turn_end emitted during shutdown drain")
	}
	if denied := <-approvalDenied; !denied {
		t.Fatal("expected pending approval to fail closed during shutdown")
	}
	if got := rt.closedCount.Load(); got != 1 {
		t.Fatalf("backend.Close called %d times, want 1", got)
	}
}

func TestServerUsageEventContextWindowAndCallUsage(t *testing.T) {
	rt := newFakeRuntime()
	rt.active.onRunTurn = func(_ context.Context, _ *fakeSession, prompt string, onEvent func(hyperion.Event)) (hyperion.TurnResult, error) {
		onEvent(hyperion.Event{Kind: hyperion.EventTurnStart, Turn: 1, TurnID: "t1", Prompt: prompt})
		onEvent(hyperion.Event{
			Kind:       hyperion.EventUsage,
			Turn:       1,
			TurnID:     "t1",
			CallUsage:  model.Usage{InputTokens: 50, OutputTokens: 10},
			TurnUsage:  model.Usage{InputTokens: 50, OutputTokens: 10},
			TotalUsage: model.Usage{InputTokens: 50, OutputTokens: 10},
		})
		onEvent(hyperion.Event{
			Kind:       hyperion.EventUsage,
			Turn:       1,
			TurnID:     "t1",
			CallUsage:  model.Usage{InputTokens: 80, OutputTokens: 20},
			TurnUsage:  model.Usage{InputTokens: 130, OutputTokens: 30},
			TotalUsage: model.Usage{InputTokens: 130, OutputTokens: 30},
		})
		return hyperion.TurnResult{
			Turn:    1,
			TurnID:  "t1",
			Outcome: hyperion.TurnCompleted,
			Usage:   model.Usage{InputTokens: 130, OutputTokens: 30},
		}, nil
	}

	h := newPipeHarness(t, rt, nil, nil, 0)
	client := NewClient(h.clientIn, h.clientOut)
	defer client.Close()

	var usages []UsageEvent
	if _, err := client.PromptAndWait(context.Background(), "usage check", func(ev EventEnvelope) {
		if u, ok := ev.AsUsage(); ok {
			usages = append(usages, u)
		}
	}); err != nil {
		t.Fatalf("PromptAndWait: %v", err)
	}
	if len(usages) != 2 {
		t.Fatalf("got %d usage events, want 2", len(usages))
	}
	if usages[0].ContextWindow != 200000 || usages[1].ContextWindow != 200000 {
		t.Fatalf("expected context_window=200000, got %+v", usages)
	}
	if usages[0].CallUsage.InputTokens != 50 || usages[1].CallUsage.InputTokens != 80 {
		t.Fatalf("expected per-call CallUsage, got %+v", usages)
	}
	if usages[1].TurnUsage.InputTokens != 130 || usages[1].TotalUsage.OutputTokens != 30 {
		t.Fatalf("unexpected cumulative TurnUsage/TotalUsage: %+v", usages[1])
	}
}

func TestServerMultimodalPromptAndSteer(t *testing.T) {
	rt := newFakeRuntime()
	img := model.ImageBlock("image/png", "AQIDBA==")

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	rt.active.onRunTurn = func(_ context.Context, s *fakeSession, prompt string, onEvent func(hyperion.Event)) (hyperion.TurnResult, error) {
		n := calls.Add(1)
		onEvent(hyperion.Event{Kind: hyperion.EventTurnStart, Turn: int(n), Prompt: prompt})
		if n == 1 {
			close(started)
			<-release
		}
		return hyperion.TurnResult{Turn: int(n), Outcome: hyperion.TurnCompleted, Reply: "done"}, nil
	}

	h := newPipeHarness(t, rt, nil, nil, 0)
	client := NewClient(h.clientIn, h.clientOut)
	defer client.Close()

	ctx := context.Background()

	// Empty message AND empty blocks must still fail with invalid_args.
	if _, err := client.PromptWithParams(ctx, PromptParams{Message: "  "}); err == nil {
		t.Fatal("expected invalid_args for empty prompt without blocks")
	} else if rpcErr, ok := err.(*RPCError); !ok || rpcErr.Code != ErrCodeInvalidArgs {
		t.Fatalf("expected invalid_args, got %#v", err)
	}
	if _, err := client.SteerWithParams(ctx, SteerParams{Message: "  "}); err == nil {
		t.Fatal("expected invalid_args for empty steer without blocks")
	} else if rpcErr, ok := err.(*RPCError); !ok || rpcErr.Code != ErrCodeInvalidArgs {
		t.Fatalf("expected invalid_args, got %#v", err)
	}

	// Image-only prompt (empty message, non-empty blocks).
	p1, err := client.PromptWithParams(ctx, PromptParams{
		Message: "",
		Blocks:  []model.Block{img},
	})
	if err != nil || p1.Disposition != DispositionStarted {
		t.Fatalf("image-only PromptWithParams = %+v, err=%v", p1, err)
	}
	<-started

	// StreamingSteer via prompt with empty message + blocks.
	pSteer, err := client.PromptWithParams(ctx, PromptParams{
		Blocks:            []model.Block{img},
		StreamingBehavior: StreamingSteer,
	})
	if err != nil || pSteer.Disposition != DispositionQueued || pSteer.Queue != "steer" {
		t.Fatalf("StreamingSteer PromptWithParams = %+v, err=%v", pSteer, err)
	}

	// Queued steer via steer command with empty message + blocks.
	stRes, err := client.SteerWithParams(ctx, SteerParams{
		Blocks: []model.Block{img},
	})
	if err != nil || stRes.Disposition != DispositionQueued {
		t.Fatalf("queued SteerWithParams = %+v, err=%v", stRes, err)
	}

	close(release)

	// Wait for t1 turn_end by starting preemptive image-only steer (or check state).
	// Give t1 a brief moment or use Subscribe to await turn_end.
	t1Done := make(chan struct{})
	unsub := client.Subscribe(func(ev EventEnvelope) {
		if ev.Type == EventTypeTurnEnd && ev.TurnID == p1.TurnID {
			select {
			case <-t1Done:
			default:
				close(t1Done)
			}
		}
	})
	if st, err := client.GetState(ctx); err == nil && !st.Busy {
		select {
		case <-t1Done:
		default:
			close(t1Done)
		}
	}
	<-t1Done
	unsub()

	rt.active.mu.Lock()
	gotPromptBlocks := slices.Clone(rt.active.lastPromptBlocks)
	gotSteeredBlocks := slices.Clone(rt.active.steeredBlocks)
	rt.active.mu.Unlock()
	if len(gotPromptBlocks) != 1 || gotPromptBlocks[0].Kind != model.BlockImage {
		t.Fatalf("expected 1 image block on prompt, got %+v", gotPromptBlocks)
	}
	if len(gotSteeredBlocks) != 2 {
		t.Fatalf("expected 2 steered block batches, got %d", len(gotSteeredBlocks))
	}

	// Preemptive steer with blocks.
	endCh := make(chan TurnEndEvent, 1)
	client.Subscribe(func(ev EventEnvelope) {
		if te, ok := ev.AsTurnEnd(); ok && te.TurnID == "t2" {
			endCh <- te
		}
	})
	preRes, err := client.SteerWithParams(ctx, SteerParams{
		Blocks:  []model.Block{img},
		Preempt: true,
	})
	if err != nil || preRes.Disposition != DispositionPreempted || preRes.TurnID != "t2" {
		t.Fatalf("preempt SteerWithParams = %+v, err=%v", preRes, err)
	}
	<-endCh
}

type legacyOnlySession struct {
	inner *fakeSession
}

func (s *legacyOnlySession) RunTurn(ctx context.Context, prompt string, onEvent func(hyperion.Event)) (hyperion.TurnResult, error) {
	return s.inner.RunTurn(ctx, prompt, onEvent)
}
func (s *legacyOnlySession) Steer(text string) error                        { return s.inner.Steer(text) }
func (s *legacyOnlySession) FollowUp(text string) error                     { return s.inner.FollowUp(text) }
func (s *legacyOnlySession) ClearQueue() ([]string, []string)               { return s.inner.ClearQueue() }
func (s *legacyOnlySession) Abort()                                         { s.inner.Abort() }
func (s *legacyOnlySession) Compact(ctx context.Context, ins string) (hyperion.CompactionResult, error) {
	return s.inner.Compact(ctx, ins)
}
func (s *legacyOnlySession) Messages() []hyperion.SequencedMessage { return s.inner.Messages() }
func (s *legacyOnlySession) State() StateData                      { return s.inner.State() }

type legacyOnlyRuntime struct {
	inner *fakeRuntime
	sess  *legacyOnlySession
}

func (r *legacyOnlyRuntime) Session() SessionBackend                 { return r.sess }
func (r *legacyOnlyRuntime) ListModels(ctx context.Context) ([]ModelInfo, error) {
	return r.inner.ListModels(ctx)
}
func (r *legacyOnlyRuntime) SetModel(ctx context.Context, req SetModelParams) (SetModelData, error) {
	return r.inner.SetModel(ctx, req)
}
func (r *legacyOnlyRuntime) SetThinkingLevel(ctx context.Context, level string) (string, error) {
	return r.inner.SetThinkingLevel(ctx, level)
}
func (r *legacyOnlyRuntime) ListSessions(ctx context.Context, req ListSessionsParams) ([]SessionInfo, error) {
	return r.inner.ListSessions(ctx, req)
}
func (r *legacyOnlyRuntime) NewSession(ctx context.Context, req NewSessionParams) (StateData, error) {
	return r.inner.NewSession(ctx, req)
}
func (r *legacyOnlyRuntime) SwitchSession(ctx context.Context, sessionID, traceRoot string) (StateData, error) {
	return r.inner.SwitchSession(ctx, sessionID, traceRoot)
}
func (r *legacyOnlyRuntime) ForkSession(ctx context.Context, req ForkParams) (ForkData, error) {
	return r.inner.ForkSession(ctx, req)
}
func (r *legacyOnlyRuntime) Close(ctx context.Context) error { return r.inner.Close(ctx) }

func TestServerUnsupportedOptionalExtensions(t *testing.T) {
	inner := newFakeRuntime()
	rt := &legacyOnlyRuntime{inner: inner, sess: &legacyOnlySession{inner: inner.active}}
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	srv := NewServer(rt, ServerOptions{In: serverIn, Out: serverOut})
	serveDone := make(chan error, 1)
	go func() {
		err := srv.Serve(context.Background())
		_ = serverOut.Close()
		serveDone <- err
	}()
	client := NewClient(clientIn, clientOut)
	t.Cleanup(func() {
		_ = client.Close()
		_ = srv.Close()
		_ = clientIn.Close()
		<-serveDone
	})

	ctx := context.Background()
	img := model.ImageBlock("image/png", "AQID")

	if _, err := client.PromptWithParams(ctx, PromptParams{Blocks: []model.Block{img}}); err == nil {
		t.Fatal("expected unsupported error for multimodal prompt on legacy backend")
	} else if rpcErr, ok := err.(*RPCError); !ok || rpcErr.Code != ErrCodeUnsupported {
		t.Fatalf("expected ErrCodeUnsupported, got %#v", err)
	}

	if _, err := client.SteerWithParams(ctx, SteerParams{Blocks: []model.Block{img}, Preempt: true}); err == nil {
		t.Fatal("expected unsupported error for multimodal preempt steer on legacy backend")
	} else if rpcErr, ok := err.(*RPCError); !ok || rpcErr.Code != ErrCodeUnsupported {
		t.Fatalf("expected ErrCodeUnsupported, got %#v", err)
	}

	ro := true
	if _, err := client.SwitchSessionWithParams(ctx, SwitchSessionParams{SessionID: "sess-1", ReadOnly: &ro}); err == nil {
		t.Fatal("expected unsupported error for switch_session overrides on legacy backend")
	} else if rpcErr, ok := err.(*RPCError); !ok || rpcErr.Code != ErrCodeUnsupported {
		t.Fatalf("expected ErrCodeUnsupported, got %#v", err)
	}

	if _, err := client.SwitchSessionWithParams(ctx, SwitchSessionParams{SessionID: "sess-1", SafetyMode: hyperion.SafetyModeRequest}); err == nil {
		t.Fatal("expected unsupported error for switch_session safety_mode override on legacy backend")
	} else if rpcErr, ok := err.(*RPCError); !ok || rpcErr.Code != ErrCodeUnsupported {
		t.Fatalf("expected ErrCodeUnsupported, got %#v", err)
	}

	if _, err := client.SetMode(ctx, SetModeParams{SafetyMode: hyperion.SafetyModeTurbo}); err == nil {
		t.Fatal("expected unsupported error for set_mode on legacy backend")
	} else if rpcErr, ok := err.(*RPCError); !ok || rpcErr.Code != ErrCodeUnsupported {
		t.Fatalf("expected ErrCodeUnsupported, got %#v", err)
	}

	// Plain switch_session without overrides must still succeed on legacy RuntimeBackend.
	if st, err := client.SwitchSession(ctx, "sess-1", ""); err != nil || st.SessionID != "sess-1" {
		t.Fatalf("plain SwitchSession failed on legacy backend: %+v, err=%v", st, err)
	}
}

func TestServerSetModeAndSessionModeOverrides(t *testing.T) {
	rt := newFakeRuntime()
	started := make(chan struct{})
	release := make(chan struct{})
	rt.active.onRunTurn = func(_ context.Context, _ *fakeSession, prompt string, onEvent func(hyperion.Event)) (hyperion.TurnResult, error) {
		onEvent(hyperion.Event{Kind: hyperion.EventTurnStart, Turn: 1, Prompt: prompt})
		close(started)
		<-release
		return hyperion.TurnResult{Turn: 1, Outcome: hyperion.TurnCompleted, Reply: "done"}, nil
	}

	h := newPipeHarness(t, rt, nil, nil, 0)
	client := NewClient(h.clientIn, h.clientOut)
	defer client.Close()

	ctx := context.Background()

	// 1. Initial get_state reflects auto + bun.
	st0, err := client.GetState(ctx)
	if err != nil || st0.SafetyMode != hyperion.SafetyModeAuto || st0.SandboxRuntime != hyperion.SandboxRuntimeBun || st0.ReadOnly {
		t.Fatalf("initial GetState = %+v, err=%v", st0, err)
	}

	// 2. set_mode updates safety_mode and sandbox_runtime, reflected by get_state.
	st1, err := client.SetMode(ctx, SetModeParams{
		SafetyMode:     hyperion.SafetyModeReadOnly,
		SandboxRuntime: hyperion.SandboxRuntimeQuickJS,
	})
	if err != nil || st1.SafetyMode != hyperion.SafetyModeReadOnly || st1.SandboxRuntime != hyperion.SandboxRuntimeQuickJS || !st1.ReadOnly || st1.ProtocolVersion != ProtocolVersion {
		t.Fatalf("SetMode(readonly, quickjs) = %+v, err=%v", st1, err)
	}
	got1, err := client.GetState(ctx)
	if err != nil || got1.SafetyMode != hyperion.SafetyModeReadOnly || got1.SandboxRuntime != hyperion.SandboxRuntimeQuickJS || !got1.ReadOnly {
		t.Fatalf("GetState after SetMode = %+v, err=%v", got1, err)
	}

	// 3. Partial set_mode (safety_mode only) preserves sandbox_runtime.
	st2, err := client.SetMode(ctx, SetModeParams{SafetyMode: hyperion.SafetyModeRequest})
	if err != nil || st2.SafetyMode != hyperion.SafetyModeRequest || st2.SandboxRuntime != hyperion.SandboxRuntimeQuickJS || st2.ReadOnly {
		t.Fatalf("SetMode(request) = %+v, err=%v", st2, err)
	}

	// 4. Invalid set_mode returns invalid_args without mutating state.
	if _, err := client.SetMode(ctx, SetModeParams{}); err == nil {
		t.Fatal("expected invalid_args for empty SetMode")
	} else if rpcErr, ok := err.(*RPCError); !ok || rpcErr.Code != ErrCodeInvalidArgs {
		t.Fatalf("expected invalid_args, got %#v", err)
	}
	if _, err := client.SetMode(ctx, SetModeParams{SafetyMode: "invalid"}); err == nil {
		t.Fatal("expected invalid_args for invalid safety_mode")
	} else if rpcErr, ok := err.(*RPCError); !ok || rpcErr.Code != ErrCodeInvalidArgs {
		t.Fatalf("expected invalid_args, got %#v", err)
	}

	// 5. Busy rejection while a turn is active.
	endCh := make(chan TurnEndEvent, 1)
	unsub := client.Subscribe(func(ev EventEnvelope) {
		if te, ok := ev.AsTurnEnd(); ok {
			endCh <- te
		}
	})
	defer unsub()

	if _, err := client.Prompt(ctx, "hold turn", StreamingReject); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	<-started

	if _, err := client.SetMode(ctx, SetModeParams{SafetyMode: hyperion.SafetyModeTurbo}); err == nil {
		t.Fatal("expected busy error for SetMode during active turn")
	} else if rpcErr, ok := err.(*RPCError); !ok || rpcErr.Code != ErrCodeBusy {
		t.Fatalf("expected ErrCodeBusy, got %#v", err)
	}

	close(release)
	<-endCh

	// Verify state was untouched by the rejected busy call.
	afterBusy, err := client.GetState(ctx)
	if err != nil || afterBusy.SafetyMode != hyperion.SafetyModeRequest {
		t.Fatalf("GetState after rejected busy SetMode = %+v, err=%v", afterBusy, err)
	}

	// 6. new_session and switch_session with safety_mode and sandbox_runtime.
	created, err := client.NewSession(ctx, NewSessionParams{
		SafetyMode:     hyperion.SafetyModeTurbo,
		SandboxRuntime: hyperion.SandboxRuntimeQuickJS,
	})
	if err != nil || created.SafetyMode != hyperion.SafetyModeTurbo || created.SandboxRuntime != hyperion.SandboxRuntimeQuickJS || created.ReadOnly {
		t.Fatalf("NewSession(turbo, quickjs) = %+v, err=%v", created, err)
	}

	switched, err := client.SwitchSessionWithParams(ctx, SwitchSessionParams{
		SessionID:      "sess-1",
		SafetyMode:     hyperion.SafetyModeReadOnly,
		SandboxRuntime: hyperion.SandboxRuntimeBun,
	})
	if err != nil || switched.SessionID != "sess-1" || switched.SafetyMode != hyperion.SafetyModeReadOnly || switched.SandboxRuntime != hyperion.SandboxRuntimeBun || !switched.ReadOnly {
		t.Fatalf("SwitchSessionWithParams(readonly, bun) = %+v, err=%v", switched, err)
	}
	reflected, err := client.GetState(ctx)
	if err != nil || reflected.SafetyMode != hyperion.SafetyModeReadOnly || reflected.SandboxRuntime != hyperion.SandboxRuntimeBun || !reflected.ReadOnly {
		t.Fatalf("GetState after SwitchSessionWithParams = %+v, err=%v", reflected, err)
	}
}
