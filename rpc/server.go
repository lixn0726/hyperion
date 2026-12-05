package rpc

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hyperion"
	"hyperion/model"
)

type followUpBlocksBackend interface {
	FollowUpWithBlocks(text string, blocks []model.Block) error
}

// ServerOptions configures an rpc.Server instance.
type ServerOptions struct {
	In             io.Reader
	Out            io.Writer
	MaxLineLen     int
	ApprovalBridge *ApprovalBridge // optional; wired to approval_response and active turn_id
	DialogBridge   *DialogBridge   // optional; wired to dialog_response and active turn_id
}

type activeTurn struct {
	id        string
	turn      int
	sess      SessionBackend
	cancel    context.CancelFunc
	done      chan struct{}
	preempted atomic.Bool
}

type readFrameResult struct {
	raw []byte
	err error
}

// Server reads LF-JSONL commands from stdin, dispatches them against a
// RuntimeBackend, and streams ordered responses and delta-only events to stdout.
type Server struct {
	backend        RuntimeBackend
	in             io.Reader
	out            io.Writer
	maxLineLen     int
	writer         *FrameWriter
	approvalBridge *ApprovalBridge
	dialogBridge   *DialogBridge

	mu            sync.Mutex
	serving       bool
	closed        bool
	serveDone     chan struct{}
	serveCancel   context.CancelFunc
	active        *activeTurn
	compacting    bool
	compactSess   SessionBackend
	compactCancel context.CancelFunc
	compactDone   chan struct{}
	lastSessionID string
	lastTurnNum   int

	closeChOnce sync.Once
	closeCh     chan struct{}
	backendOnce sync.Once
	backendErr  error
}

// NewServer constructs a Server over backend and binds any provided approval
// or dialog bridges to the server's serialized FrameWriter.
func NewServer(backend RuntimeBackend, opts ServerOptions) *Server {
	s := &Server{
		backend:        backend,
		in:             opts.In,
		out:            opts.Out,
		maxLineLen:     opts.MaxLineLen,
		writer:         NewFrameWriter(opts.Out),
		approvalBridge: opts.ApprovalBridge,
		dialogBridge:   opts.DialogBridge,
		closeCh:        make(chan struct{}),
	}
	if s.approvalBridge != nil && s.out != nil {
		s.approvalBridge.bind(s.writer.WriteJSON, s.activeTurnID)
	}
	if s.dialogBridge != nil && s.out != nil {
		s.dialogBridge.bind(s.writer.WriteJSON, s.activeTurnID)
	}
	return s
}

// Serve runs the stdin command loop until a shutdown command, stdin EOF,
// Close(), or ctx cancellation. Before returning, Serve cancels/drains any
// active turn or compaction, fails pending approvals/dialogs, and closes the backend.
func (s *Server) Serve(ctx context.Context) error {
	if s == nil {
		return errors.New("rpc: server is nil")
	}
	if s.backend == nil {
		return errors.New("rpc: runtime backend is required")
	}
	if s.in == nil || s.out == nil {
		return errors.New("rpc: stdin and stdout streams are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	serveCtx, serveCancel := context.WithCancel(ctx)
	serveDone := make(chan struct{})

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		serveCancel()
		return nil
	}
	if s.serving {
		s.mu.Unlock()
		serveCancel()
		return errors.New("rpc: server is already serving")
	}
	s.serving = true
	s.serveDone = serveDone
	s.serveCancel = serveCancel
	s.mu.Unlock()

	stopRead := make(chan struct{})
	defer func() {
		close(stopRead)
		serveCancel()
		s.drainAndClose("rpc server disconnected")
		s.mu.Lock()
		s.serving = false
		s.serveCancel = nil
		s.mu.Unlock()
		close(serveDone)
	}()

	framesCh := make(chan readFrameResult)
	go func() {
		fr := NewFrameReader(s.in, s.maxLineLen)
		for {
			raw, err := fr.ReadFrame()
			select {
			case framesCh <- readFrameResult{raw: raw, err: err}:
			case <-stopRead:
				return
			}
			if err != nil && !errors.Is(err, ErrFrameTooLong) {
				return
			}
		}
	}()

	for {
		select {
		case <-serveCtx.Done():
			return serveCtx.Err()
		case <-s.closeCh:
			return nil
		case item := <-framesCh:
			if item.err != nil {
				if errors.Is(item.err, io.EOF) {
					return nil
				}
				if errors.Is(item.err, ErrFrameTooLong) {
					if err := s.writeError("", "parse", ErrCodeParseError, item.err.Error()); err != nil {
						return err
					}
					continue
				}
				return item.err
			}
			if len(bytes.TrimSpace(item.raw)) == 0 {
				continue
			}
			stop, err := s.dispatchFrame(serveCtx, item.raw)
			if err != nil {
				return err
			}
			if stop {
				return nil
			}
		}
	}
}

// Close signals Serve to stop, cancels and drains active work, fails pending
// approvals/dialogs, and closes the RuntimeBackend idempotently.
func (s *Server) Close() error {
	if s == nil {
		return nil
	}
	s.closeChOnce.Do(func() {
		close(s.closeCh)
	})

	s.mu.Lock()
	s.closed = true
	serveCancel := s.serveCancel
	serveDone := s.serveDone
	s.mu.Unlock()

	if serveCancel != nil {
		serveCancel()
	}
	if serveDone != nil {
		<-serveDone
	}
	return s.drainAndClose("rpc server closed")
}

func (s *Server) drainAndClose(reason string) error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()

	s.drainActiveWork(reason)
	if s.approvalBridge != nil {
		s.approvalBridge.unbind()
	}
	if s.dialogBridge != nil {
		s.dialogBridge.unbind()
	}
	return s.closeBackendOnce(context.Background())
}

func (s *Server) drainActiveWork(reason string) {
	if s.approvalBridge != nil {
		s.approvalBridge.FailAll(reason)
	}
	if s.dialogBridge != nil {
		s.dialogBridge.FailAll(reason)
	}

	for {
		s.mu.Lock()
		active := s.active
		compactCancel := s.compactCancel
		compactSess := s.compactSess
		compactDone := s.compactDone
		s.mu.Unlock()

		if active == nil && compactDone == nil {
			return
		}
		if active != nil {
			active.cancel()
			if active.sess != nil {
				active.sess.Abort()
			}
			<-active.done
		}
		if compactDone != nil {
			if compactCancel != nil {
				compactCancel()
			}
			if compactSess != nil {
				compactSess.Abort()
			}
			<-compactDone
		}
	}
}

func (s *Server) closeBackendOnce(ctx context.Context) error {
	s.backendOnce.Do(func() {
		if s.backend != nil {
			s.backendErr = s.backend.Close(ctx)
		}
	})
	return s.backendErr
}

func (s *Server) activeTurnID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active != nil {
		return s.active.id
	}
	return ""
}

func (s *Server) isBusy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active != nil || s.compacting
}

func (s *Server) dispatchFrame(serveCtx context.Context, raw []byte) (stop bool, err error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false, nil
	}
	if trimmed[0] != '{' {
		return false, s.writeError("", "parse", ErrCodeParseError, "expected JSON object command frame")
	}

	var hdr RequestHeader
	if err := json.Unmarshal(trimmed, &hdr); err != nil {
		return false, s.writeError("", "parse", ErrCodeParseError, fmt.Sprintf("invalid JSON: %v", err))
	}
	if strings.TrimSpace(hdr.Type) == "" {
		return false, s.writeError(hdr.ID, "parse", ErrCodeInvalidArgs, "missing required command type")
	}

	switch hdr.Type {
	case CmdGetState:
		return false, s.handleGetState(hdr.ID)
	case CmdGetMessages:
		return false, s.handleGetMessages(hdr.ID)
	case CmdListModels:
		return false, s.handleListModels(serveCtx, hdr.ID)
	case CmdSetModel:
		return false, s.handleSetModel(serveCtx, hdr.ID, trimmed)
	case CmdSetThinkingLevel:
		return false, s.handleSetThinkingLevel(serveCtx, hdr.ID, trimmed)
	case CmdSetMode:
		return false, s.handleSetMode(serveCtx, hdr.ID, trimmed)
	case CmdPrompt:
		return false, s.handlePrompt(serveCtx, hdr.ID, trimmed)
	case CmdSteer:
		return false, s.handleSteer(serveCtx, hdr.ID, trimmed)
	case CmdFollowUp:
		return false, s.handleFollowUp(hdr.ID, trimmed)
	case CmdClearQueue:
		return false, s.handleClearQueue(hdr.ID)
	case CmdAbort:
		return false, s.handleAbort(hdr.ID)
	case CmdCompact:
		return false, s.handleCompact(serveCtx, hdr.ID, trimmed)
	case CmdListSessions:
		return false, s.handleListSessions(serveCtx, hdr.ID, trimmed)
	case CmdNewSession:
		return false, s.handleNewSession(serveCtx, hdr.ID, trimmed)
	case CmdSwitchSession:
		return false, s.handleSwitchSession(serveCtx, hdr.ID, trimmed)
	case CmdFork:
		return false, s.handleFork(serveCtx, hdr.ID, trimmed)
	case CmdApprovalResponse:
		return false, s.handleApprovalResponse(hdr.ID, trimmed)
	case CmdDialogResponse:
		return false, s.handleDialogResponse(hdr.ID, trimmed)
	case CmdShutdown:
		return true, s.handleShutdown(hdr.ID)
	default:
		return false, s.writeError(hdr.ID, hdr.Type, ErrCodeUnknownCommand, fmt.Sprintf("unknown command %q", hdr.Type))
	}
}

func (s *Server) handleGetState(reqID string) error {
	sess := s.backend.Session()
	if sess == nil {
		return s.writeError(reqID, CmdGetState, ErrCodeInternal, "no active session")
	}
	st := sess.State()
	st.ProtocolVersion = ProtocolVersion

	s.mu.Lock()
	if s.active != nil {
		st.Busy = true
		st.ActiveTurnID = s.active.id
	} else if s.compacting {
		st.Busy = true
	}
	s.mu.Unlock()

	return s.writeOK(reqID, CmdGetState, st)
}

func (s *Server) handleGetMessages(reqID string) error {
	sess := s.backend.Session()
	if sess == nil {
		return s.writeError(reqID, CmdGetMessages, ErrCodeInternal, "no active session")
	}
	rawMsgs := sess.Messages()
	views := make([]SequencedMessageView, len(rawMsgs))
	for i, m := range rawMsgs {
		views[i] = SequencedMessageView{
			Seq:     m.Seq,
			Message: m.Msg,
		}
	}
	return s.writeOK(reqID, CmdGetMessages, MessagesData{Messages: views})
}

func (s *Server) handleListModels(ctx context.Context, reqID string) error {
	models, err := s.backend.ListModels(ctx)
	if err != nil {
		return s.writeBackendError(reqID, CmdListModels, err)
	}
	if models == nil {
		models = []ModelInfo{}
	}
	return s.writeOK(reqID, CmdListModels, ListModelsData{Models: models})
}

func (s *Server) handleSetModel(ctx context.Context, reqID string, raw []byte) error {
	var params SetModelParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return s.writeError(reqID, CmdSetModel, ErrCodeInvalidArgs, fmt.Sprintf("invalid set_model arguments: %v", err))
	}
	params.Model = strings.TrimSpace(params.Model)
	if params.Model == "" {
		return s.writeError(reqID, CmdSetModel, ErrCodeInvalidArgs, "model is required")
	}
	if params.ReasoningEffort != "" {
		norm, ok := normalizeThinkingLevel(params.ReasoningEffort)
		if !ok {
			return s.writeError(reqID, CmdSetModel, ErrCodeInvalidArgs, fmt.Sprintf("invalid reasoning_effort %q", params.ReasoningEffort))
		}
		params.ReasoningEffort = norm
	}
	if s.isBusy() {
		return s.writeError(reqID, CmdSetModel, ErrCodeBusy, "cannot switch model while a turn or compaction is active")
	}
	res, err := s.backend.SetModel(ctx, params)
	if err != nil {
		return s.writeBackendError(reqID, CmdSetModel, err)
	}
	return s.writeOK(reqID, CmdSetModel, res)
}

func (s *Server) handleSetThinkingLevel(ctx context.Context, reqID string, raw []byte) error {
	var params SetThinkingLevelParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return s.writeError(reqID, CmdSetThinkingLevel, ErrCodeInvalidArgs, fmt.Sprintf("invalid set_thinking_level arguments: %v", err))
	}
	level, ok := normalizeThinkingLevel(params.Level)
	if !ok {
		return s.writeError(reqID, CmdSetThinkingLevel, ErrCodeInvalidArgs, fmt.Sprintf("invalid thinking level %q", params.Level))
	}
	if s.isBusy() {
		return s.writeError(reqID, CmdSetThinkingLevel, ErrCodeBusy, "cannot change thinking level while a turn or compaction is active")
	}
	applied, err := s.backend.SetThinkingLevel(ctx, level)
	if err != nil {
		return s.writeBackendError(reqID, CmdSetThinkingLevel, err)
	}
	return s.writeOK(reqID, CmdSetThinkingLevel, SetThinkingLevelData{Level: applied})
}

func (s *Server) handleSetMode(ctx context.Context, reqID string, raw []byte) error {
	var params SetModeParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return s.writeError(reqID, CmdSetMode, ErrCodeInvalidArgs, fmt.Sprintf("invalid set_mode arguments: %v", err))
	}
	mode, runtime, err := normalizeModeOverrides(params.SafetyMode, params.SandboxRuntime)
	if err != nil {
		return s.writeError(reqID, CmdSetMode, ErrCodeInvalidArgs, err.Error())
	}
	if mode == "" && runtime == "" {
		return s.writeError(reqID, CmdSetMode, ErrCodeInvalidArgs, "safety_mode or sandbox_runtime is required")
	}
	params.SafetyMode = mode
	params.SandboxRuntime = runtime
	if s.isBusy() {
		return s.writeError(reqID, CmdSetMode, ErrCodeBusy, "cannot change mode while a turn or compaction is active")
	}
	modeBackend, ok := s.backend.(ModeControlBackend)
	if !ok {
		return s.writeError(reqID, CmdSetMode, ErrCodeUnsupported, "backend does not support set_mode")
	}
	st, err := modeBackend.SetMode(ctx, params)
	if err != nil {
		return s.writeBackendError(reqID, CmdSetMode, err)
	}
	st.ProtocolVersion = ProtocolVersion
	return s.writeOK(reqID, CmdSetMode, st)
}

func normalizeModeOverrides(mode hyperion.SafetyMode, runtime hyperion.SandboxRuntime) (hyperion.SafetyMode, hyperion.SandboxRuntime, error) {
	var (
		normMode    hyperion.SafetyMode
		normRuntime hyperion.SandboxRuntime
	)
	if raw := strings.TrimSpace(string(mode)); raw != "" {
		parsed, err := hyperion.ParseSafetyMode(raw)
		if err != nil {
			return "", "", err
		}
		normMode = parsed
	}
	if raw := strings.TrimSpace(string(runtime)); raw != "" {
		parsed, err := hyperion.ParseSandboxRuntime(raw)
		if err != nil {
			return "", "", err
		}
		normRuntime = parsed
	}
	return normMode, normRuntime, nil
}

func (s *Server) handlePrompt(serveCtx context.Context, reqID string, raw []byte) error {
	var params PromptParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return s.writeError(reqID, CmdPrompt, ErrCodeInvalidArgs, fmt.Sprintf("invalid prompt arguments: %v", err))
	}
	if strings.TrimSpace(params.Message) == "" && len(params.Blocks) == 0 {
		return s.writeError(reqID, CmdPrompt, ErrCodeInvalidArgs, "message or blocks is required")
	}
	behavior := params.StreamingBehavior
	if behavior == "" {
		behavior = StreamingReject
	}
	switch behavior {
	case StreamingReject, StreamingSteer, StreamingFollowUp:
	default:
		return s.writeError(reqID, CmdPrompt, ErrCodeInvalidArgs, fmt.Sprintf("invalid streaming_behavior %q", behavior))
	}

	s.mu.Lock()
	active := s.active
	compacting := s.compacting
	s.mu.Unlock()

	if compacting {
		return s.writeError(reqID, CmdPrompt, ErrCodeBusy, "compaction is in progress")
	}
	if active != nil {
		switch behavior {
		case StreamingReject:
			return s.writeError(reqID, CmdPrompt, ErrCodeBusy, "a turn is already in progress")
		case StreamingSteer:
			if len(params.Blocks) > 0 {
				mm, ok := active.sess.(MultimodalSessionBackend)
				if !ok {
					return s.writeError(reqID, CmdPrompt, ErrCodeUnsupported, "active session backend does not support multimodal steer")
				}
				if err := mm.SteerWithBlocks(params.Message, params.Blocks); err != nil {
					return s.writeBackendError(reqID, CmdPrompt, err)
				}
			} else if err := active.sess.Steer(params.Message); err != nil {
				return s.writeBackendError(reqID, CmdPrompt, err)
			}
			return s.writeOK(reqID, CmdPrompt, PromptData{
				Disposition: DispositionQueued,
				TurnID:      active.id,
				Queue:       "steer",
			})
		case StreamingFollowUp:
			if len(params.Blocks) > 0 {
				fb, ok := active.sess.(followUpBlocksBackend)
				if !ok {
					return s.writeError(reqID, CmdPrompt, ErrCodeUnsupported, "active session backend does not support multimodal follow_up")
				}
				if err := fb.FollowUpWithBlocks(params.Message, params.Blocks); err != nil {
					return s.writeBackendError(reqID, CmdPrompt, err)
				}
			} else if err := active.sess.FollowUp(params.Message); err != nil {
				return s.writeBackendError(reqID, CmdPrompt, err)
			}
			return s.writeOK(reqID, CmdPrompt, PromptData{
				Disposition: DispositionQueued,
				TurnID:      active.id,
				Queue:       "follow_up",
			})
		}
	}

	return s.startTurnAndRespond(serveCtx, reqID, CmdPrompt, params.Message, params.Blocks, func(turnID string) any {
		return PromptData{
			Disposition: DispositionStarted,
			TurnID:      turnID,
		}
	})
}

func (s *Server) handleSteer(serveCtx context.Context, reqID string, raw []byte) error {
	var params SteerParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return s.writeError(reqID, CmdSteer, ErrCodeInvalidArgs, fmt.Sprintf("invalid steer arguments: %v", err))
	}
	if strings.TrimSpace(params.Message) == "" && len(params.Blocks) == 0 {
		return s.writeError(reqID, CmdSteer, ErrCodeInvalidArgs, "message or blocks is required")
	}

	s.mu.Lock()
	active := s.active
	compacting := s.compacting
	s.mu.Unlock()

	if compacting {
		return s.writeError(reqID, CmdSteer, ErrCodeBusy, "compaction is in progress")
	}
	if !params.Preempt {
		if active == nil {
			return s.writeError(reqID, CmdSteer, ErrCodeNoActiveTurn, "no active turn to steer")
		}
		if len(params.Blocks) > 0 {
			mm, ok := active.sess.(MultimodalSessionBackend)
			if !ok {
				return s.writeError(reqID, CmdSteer, ErrCodeUnsupported, "active session backend does not support multimodal steer")
			}
			if err := mm.SteerWithBlocks(params.Message, params.Blocks); err != nil {
				return s.writeBackendError(reqID, CmdSteer, err)
			}
		} else if err := active.sess.Steer(params.Message); err != nil {
			return s.writeBackendError(reqID, CmdSteer, err)
		}
		return s.writeOK(reqID, CmdSteer, SteerData{
			Disposition: DispositionQueued,
			TurnID:      active.id,
		})
	}

	if len(params.Blocks) > 0 {
		sess := s.backend.Session()
		if sess == nil {
			return s.writeError(reqID, CmdSteer, ErrCodeInternal, "no active session")
		}
		if _, ok := sess.(MultimodalSessionBackend); !ok {
			return s.writeError(reqID, CmdSteer, ErrCodeUnsupported, "active session backend does not support multimodal blocks")
		}
	}

	// Server-atomic preemption: clear stale queues, cancel the active turn and wait
	// for its clean turn_end{outcome:"canceled", stop_reason:"preempted"}, then start
	// the replacement turn immediately.
	canceledTurnID := ""
	if active != nil {
		canceledTurnID = active.id
		active.sess.ClearQueue()
		active.preempted.Store(true)
		active.cancel()
		active.sess.Abort()
		<-active.done
	}
	if sess := s.backend.Session(); sess != nil {
		sess.ClearQueue()
	}

	return s.startTurnAndRespond(serveCtx, reqID, CmdSteer, params.Message, params.Blocks, func(turnID string) any {
		return SteerData{
			Disposition:    DispositionPreempted,
			TurnID:         turnID,
			CanceledTurnID: canceledTurnID,
		}
	})
}

func (s *Server) handleFollowUp(reqID string, raw []byte) error {
	var params FollowUpParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return s.writeError(reqID, CmdFollowUp, ErrCodeInvalidArgs, fmt.Sprintf("invalid follow_up arguments: %v", err))
	}
	if strings.TrimSpace(params.Message) == "" {
		return s.writeError(reqID, CmdFollowUp, ErrCodeInvalidArgs, "message is required")
	}

	s.mu.Lock()
	active := s.active
	s.mu.Unlock()
	if active == nil {
		return s.writeError(reqID, CmdFollowUp, ErrCodeNoActiveTurn, "no active turn for follow_up")
	}
	if err := active.sess.FollowUp(params.Message); err != nil {
		return s.writeBackendError(reqID, CmdFollowUp, err)
	}
	return s.writeOK(reqID, CmdFollowUp, FollowUpData{
		Disposition: DispositionQueued,
		TurnID:      active.id,
	})
}

func (s *Server) handleClearQueue(reqID string) error {
	sess := s.backend.Session()
	if sess == nil {
		return s.writeError(reqID, CmdClearQueue, ErrCodeInternal, "no active session")
	}
	steering, followUp := sess.ClearQueue()
	if steering == nil {
		steering = []string{}
	}
	if followUp == nil {
		followUp = []string{}
	}
	return s.writeOK(reqID, CmdClearQueue, ClearQueueData{
		Steering: steering,
		FollowUp: followUp,
	})
}

func (s *Server) handleAbort(reqID string) error {
	s.mu.Lock()
	active := s.active
	compactCancel := s.compactCancel
	compactSess := s.compactSess
	compactDone := s.compactDone
	s.mu.Unlock()

	if active != nil {
		active.cancel()
		if active.sess != nil {
			active.sess.Abort()
		}
		<-active.done
		return s.writeOK(reqID, CmdAbort, AbortData{
			Aborted: true,
			TurnID:  active.id,
		})
	}
	if compactDone != nil {
		if compactCancel != nil {
			compactCancel()
		}
		if compactSess != nil {
			compactSess.Abort()
		}
		<-compactDone
		return s.writeOK(reqID, CmdAbort, AbortData{Aborted: true})
	}

	if sess := s.backend.Session(); sess != nil {
		sess.Abort()
	}
	return s.writeOK(reqID, CmdAbort, AbortData{Aborted: false})
}

func (s *Server) handleCompact(serveCtx context.Context, reqID string, raw []byte) error {
	var params CompactParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return s.writeError(reqID, CmdCompact, ErrCodeInvalidArgs, fmt.Sprintf("invalid compact arguments: %v", err))
	}
	sess := s.backend.Session()
	if sess == nil {
		return s.writeError(reqID, CmdCompact, ErrCodeInternal, "no active session")
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return s.writeError(reqID, CmdCompact, ErrCodeClosed, "rpc server is closed")
	}
	if s.active != nil || s.compacting {
		s.mu.Unlock()
		return s.writeError(reqID, CmdCompact, ErrCodeBusy, "a turn or compaction is already in progress")
	}
	compactCtx, cancel := context.WithCancel(serveCtx)
	done := make(chan struct{})
	s.compacting = true
	s.compactSess = sess
	s.compactCancel = cancel
	s.compactDone = done
	s.mu.Unlock()

	// Run compaction off the stdin command loop so abort and get_state remain responsive.
	go func() {
		defer close(done)
		defer cancel()
		res, err := sess.Compact(compactCtx, params.Instructions)

		s.mu.Lock()
		s.compacting = false
		s.compactSess = nil
		s.compactCancel = nil
		s.compactDone = nil
		s.mu.Unlock()

		if err != nil {
			_ = s.writeBackendError(reqID, CmdCompact, err)
			return
		}
		_ = s.writeOK(reqID, CmdCompact, CompactionDataFromResult(res))
	}()
	return nil
}

func (s *Server) handleListSessions(ctx context.Context, reqID string, raw []byte) error {
	var params ListSessionsParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return s.writeError(reqID, CmdListSessions, ErrCodeInvalidArgs, fmt.Sprintf("invalid list_sessions arguments: %v", err))
	}
	sessions, err := s.backend.ListSessions(ctx, params)
	if err != nil {
		return s.writeBackendError(reqID, CmdListSessions, err)
	}
	if sessions == nil {
		sessions = []SessionInfo{}
	}
	return s.writeOK(reqID, CmdListSessions, ListSessionsData{Sessions: sessions})
}

func (s *Server) handleNewSession(ctx context.Context, reqID string, raw []byte) error {
	var params NewSessionParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return s.writeError(reqID, CmdNewSession, ErrCodeInvalidArgs, fmt.Sprintf("invalid new_session arguments: %v", err))
	}
	if params.ReasoningEffort != "" {
		norm, ok := normalizeThinkingLevel(params.ReasoningEffort)
		if !ok {
			return s.writeError(reqID, CmdNewSession, ErrCodeInvalidArgs, fmt.Sprintf("invalid reasoning_effort %q", params.ReasoningEffort))
		}
		params.ReasoningEffort = norm
	}
	mode, runtime, err := normalizeModeOverrides(params.SafetyMode, params.SandboxRuntime)
	if err != nil {
		return s.writeError(reqID, CmdNewSession, ErrCodeInvalidArgs, err.Error())
	}
	params.SafetyMode = mode
	params.SandboxRuntime = runtime
	if s.isBusy() {
		return s.writeError(reqID, CmdNewSession, ErrCodeBusy, "cannot create session while a turn or compaction is active")
	}

	prevID := s.currentSessionID()
	st, err := s.backend.NewSession(ctx, params)
	if err != nil {
		return s.writeBackendError(reqID, CmdNewSession, err)
	}
	st.ProtocolVersion = ProtocolVersion
	s.resetTurnCounter(st.SessionID)

	if err := s.emitSessionChanged(SessionChangeNew, prevID, st); err != nil {
		return err
	}
	return s.writeOK(reqID, CmdNewSession, st)
}

func (s *Server) handleSwitchSession(ctx context.Context, reqID string, raw []byte) error {
	var params SwitchSessionParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return s.writeError(reqID, CmdSwitchSession, ErrCodeInvalidArgs, fmt.Sprintf("invalid switch_session arguments: %v", err))
	}
	params.SessionID = strings.TrimSpace(params.SessionID)
	params.TraceRoot = strings.TrimSpace(params.TraceRoot)
	params.Model = strings.TrimSpace(params.Model)
	if params.SessionID == "" {
		return s.writeError(reqID, CmdSwitchSession, ErrCodeInvalidArgs, "session_id is required")
	}
	if params.ReasoningEffort != "" {
		norm, ok := normalizeThinkingLevel(params.ReasoningEffort)
		if !ok {
			return s.writeError(reqID, CmdSwitchSession, ErrCodeInvalidArgs, fmt.Sprintf("invalid reasoning_effort %q", params.ReasoningEffort))
		}
		params.ReasoningEffort = norm
	}
	mode, runtime, err := normalizeModeOverrides(params.SafetyMode, params.SandboxRuntime)
	if err != nil {
		return s.writeError(reqID, CmdSwitchSession, ErrCodeInvalidArgs, err.Error())
	}
	params.SafetyMode = mode
	params.SandboxRuntime = runtime
	if s.isBusy() {
		return s.writeError(reqID, CmdSwitchSession, ErrCodeBusy, "cannot switch session while a turn or compaction is active")
	}

	prevID := s.currentSessionID()
	var (
		st StateData
	)
	if optBackend, ok := s.backend.(SwitchSessionOptionsBackend); ok {
		st, err = optBackend.SwitchSessionWithParams(ctx, params)
	} else if params.Model != "" || params.ReasoningEffort != "" || params.ReadOnly != nil || params.ApprovalForEdits != nil || params.SafetyMode != "" || params.SandboxRuntime != "" {
		return s.writeError(reqID, CmdSwitchSession, ErrCodeUnsupported, "backend does not support switch_session overrides")
	} else {
		st, err = s.backend.SwitchSession(ctx, params.SessionID, params.TraceRoot)
	}
	if err != nil {
		return s.writeBackendError(reqID, CmdSwitchSession, err)
	}
	st.ProtocolVersion = ProtocolVersion
	s.resetTurnCounter(st.SessionID)

	if err := s.emitSessionChanged(SessionChangeSwitch, prevID, st); err != nil {
		return err
	}
	return s.writeOK(reqID, CmdSwitchSession, st)
}

func (s *Server) handleFork(ctx context.Context, reqID string, raw []byte) error {
	var params ForkParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return s.writeError(reqID, CmdFork, ErrCodeInvalidArgs, fmt.Sprintf("invalid fork arguments: %v", err))
	}
	if params.BeforeTurn < 0 || params.ThroughSeq < 0 {
		return s.writeError(reqID, CmdFork, ErrCodeInvalidArgs, "fork boundary must be non-negative")
	}
	if params.BeforeTurn > 0 && params.ThroughSeq > 0 {
		return s.writeError(reqID, CmdFork, ErrCodeInvalidArgs, "before_turn and through_seq are mutually exclusive")
	}
	if s.isBusy() {
		return s.writeError(reqID, CmdFork, ErrCodeBusy, "cannot fork session while a turn or compaction is active")
	}

	prevID := s.currentSessionID()
	data, err := s.backend.ForkSession(ctx, params)
	if err != nil {
		return s.writeBackendError(reqID, CmdFork, err)
	}
	data.State.ProtocolVersion = ProtocolVersion
	if data.SessionID == "" {
		data.SessionID = data.State.SessionID
	}
	if data.ParentSessionID == "" {
		data.ParentSessionID = prevID
	}
	s.resetTurnCounter(data.SessionID)

	if err := s.emitSessionChanged(SessionChangeFork, prevID, data.State); err != nil {
		return err
	}
	return s.writeOK(reqID, CmdFork, data)
}

func (s *Server) handleApprovalResponse(reqID string, raw []byte) error {
	var params ApprovalResponseParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return s.writeError(reqID, CmdApprovalResponse, ErrCodeInvalidArgs, fmt.Sprintf("invalid approval_response arguments: %v", err))
	}
	if strings.TrimSpace(params.RequestID) == "" {
		return s.writeError(reqID, CmdApprovalResponse, ErrCodeInvalidArgs, "request_id is required")
	}
	if s.approvalBridge == nil {
		return s.writeError(reqID, CmdApprovalResponse, ErrCodeUnsupported, "approval bridge is not configured")
	}
	if err := s.approvalBridge.Resolve(params.RequestID, params.Allow, params.Reason); err != nil {
		return s.writeBackendError(reqID, CmdApprovalResponse, err)
	}
	return s.writeOK(reqID, CmdApprovalResponse, ResolvedData{Resolved: true})
}

func (s *Server) handleDialogResponse(reqID string, raw []byte) error {
	var params DialogResponseParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return s.writeError(reqID, CmdDialogResponse, ErrCodeInvalidArgs, fmt.Sprintf("invalid dialog_response arguments: %v", err))
	}
	if strings.TrimSpace(params.RequestID) == "" {
		return s.writeError(reqID, CmdDialogResponse, ErrCodeInvalidArgs, "request_id is required")
	}
	if s.dialogBridge == nil {
		return s.writeError(reqID, CmdDialogResponse, ErrCodeUnsupported, "dialog bridge is not configured")
	}
	if err := s.dialogBridge.Resolve(params); err != nil {
		return s.writeBackendError(reqID, CmdDialogResponse, err)
	}
	return s.writeOK(reqID, CmdDialogResponse, ResolvedData{Resolved: true})
}

func (s *Server) handleShutdown(reqID string) error {
	closeErr := s.drainAndClose("rpc server shutting down")
	if closeErr != nil {
		return s.writeBackendError(reqID, CmdShutdown, closeErr)
	}
	return s.writeOK(reqID, CmdShutdown, ShutdownData{OK: true})
}

func (s *Server) startTurnAndRespond(
	serveCtx context.Context,
	reqID, cmd, prompt string,
	blocks []model.Block,
	buildResp func(turnID string) any,
) error {
	sess := s.backend.Session()
	if sess == nil {
		return s.writeError(reqID, cmd, ErrCodeInternal, "no active session")
	}
	var mmSess MultimodalSessionBackend
	if len(blocks) > 0 {
		var ok bool
		mmSess, ok = sess.(MultimodalSessionBackend)
		if !ok {
			return s.writeError(reqID, cmd, ErrCodeUnsupported, "active session backend does not support multimodal blocks")
		}
	}
	st := sess.State()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return s.writeError(reqID, cmd, ErrCodeClosed, "rpc server is closed")
	}
	if s.active != nil || s.compacting {
		s.mu.Unlock()
		return s.writeError(reqID, cmd, ErrCodeBusy, "a turn or compaction is already in progress")
	}
	if st.SessionID != s.lastSessionID {
		s.lastSessionID = st.SessionID
		s.lastTurnNum = 0
	}
	turnNum := max(st.Turns, s.lastTurnNum) + 1
	s.lastTurnNum = turnNum
	turnID := fmt.Sprintf("t%d", turnNum)

	turnCtx, turnCancel := context.WithCancel(serveCtx)
	active := &activeTurn{
		id:     turnID,
		turn:   turnNum,
		sess:   sess,
		cancel: turnCancel,
		done:   make(chan struct{}),
	}
	s.active = active
	s.mu.Unlock()

	// Ordering invariant: response(prompt/steer) is written strictly before
	// launching the turn goroutine so turn_start can never precede response.
	if err := s.writeOK(reqID, cmd, buildResp(turnID)); err != nil {
		s.mu.Lock()
		if s.active == active {
			s.active = nil
		}
		s.mu.Unlock()
		turnCancel()
		close(active.done)
		return err
	}

	go s.runActiveTurn(turnCtx, active, prompt, blocks, mmSess)
	return nil
}

func (s *Server) runActiveTurn(turnCtx context.Context, active *activeTurn, prompt string, blocks []model.Block, mmSess MultimodalSessionBackend) {
	var (
		sawTurnStart   bool
		sawTurnEnd     bool
		pendingTurnEnd *TurnEndEvent
	)

	defer func() {
		// Clear s.active BEFORE writing turn_end so any client that immediately
		// sends prompt/set_model/fork upon observing turn_end sees an idle server.
		s.mu.Lock()
		if s.active == active {
			s.active = nil
		}
		s.mu.Unlock()
		if pendingTurnEnd != nil {
			_ = s.writer.WriteJSON(*pendingTurnEnd)
		}
		active.cancel()
		close(active.done)
	}()

	emitSyntheticTurnStart := func() {
		sawTurnStart = true
		_ = s.writer.WriteJSON(TurnStartEvent{
			Type:   EventTypeTurnStart,
			TS:     formatTimestamp(time.Now()),
			TurnID: active.id,
			Turn:   active.turn,
			Prompt: prompt,
		})
	}

	onEvent := func(ev hyperion.Event) {
		ev.TurnID = active.id
		if ev.Turn == 0 {
			ev.Turn = active.turn
		}

		switch ev.Kind {
		case hyperion.EventTurnStart:
			if sawTurnStart {
				return
			}
			sawTurnStart = true
		case hyperion.EventTurnEnd:
			if !sawTurnStart {
				emitSyntheticTurnStart()
			}
			if sawTurnEnd {
				return
			}
			if active.preempted.Load() && (ev.Outcome != hyperion.TurnCompleted || turnCtx.Err() != nil) {
				ev.Outcome = hyperion.TurnCanceled
				ev.StopReason = "preempted"
			}
			sawTurnEnd = true
			if wireEv, ok := EncodeHyperionEvent(ev, time.Now()); ok {
				if te, isTE := wireEv.(TurnEndEvent); isTE {
					pendingTurnEnd = &te
				}
			}
			return
		default:
			if !sawTurnStart {
				emitSyntheticTurnStart()
			}
		}

		if wireEv, ok := EncodeHyperionEvent(ev, time.Now()); ok {
			if usageEv, isUsage := wireEv.(UsageEvent); isUsage && usageEv.ContextWindow == 0 {
				if cw := active.sess.State().ContextWindow; cw > 0 {
					usageEv.ContextWindow = cw
				}
				wireEv = usageEv
			}
			_ = s.writer.WriteJSON(wireEv)
		}
	}

	var (
		res     hyperion.TurnResult
		turnErr error
	)
	if len(blocks) > 0 {
		res, turnErr = mmSess.RunTurnWithBlocks(turnCtx, prompt, blocks, onEvent)
	} else {
		res, turnErr = active.sess.RunTurn(turnCtx, prompt, onEvent)
	}

	if !sawTurnStart {
		emitSyntheticTurnStart()
	}
	if !sawTurnEnd {
		outcome, stopReason, errText := settleTurnOutcome(turnCtx, res, turnErr, active.preempted.Load())
		te := TurnEndEvent{
			Type:       EventTypeTurnEnd,
			TS:         formatTimestamp(time.Now()),
			TurnID:     active.id,
			Turn:       active.turn,
			Outcome:    outcome,
			StopReason: stopReason,
			Steps:      res.Steps,
			Reply:      res.Reply,
			Error:      errText,
			Usage:      res.Usage,
		}
		pendingTurnEnd = &te
	}
}

func settleTurnOutcome(
	ctx context.Context,
	res hyperion.TurnResult,
	turnErr error,
	preempted bool,
) (hyperion.TurnOutcome, string, string) {
	var errText string
	if turnErr != nil {
		errText = hyperion.ScrubText(turnErr.Error())
	}
	if preempted && (turnErr != nil || ctx.Err() != nil) {
		return hyperion.TurnCanceled, "preempted", errText
	}
	if turnErr == nil {
		return cmp.Or(res.Outcome, hyperion.TurnCompleted), res.StopReason, ""
	}
	if errors.Is(turnErr, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return hyperion.TurnCanceled, res.StopReason, errText
	}
	return hyperion.TurnFailed, res.StopReason, errText
}

func (s *Server) currentSessionID() string {
	if s.backend == nil {
		return ""
	}
	if sess := s.backend.Session(); sess != nil {
		return sess.State().SessionID
	}
	return ""
}

func (s *Server) resetTurnCounter(sessionID string) {
	s.mu.Lock()
	s.lastSessionID = sessionID
	s.lastTurnNum = 0
	s.mu.Unlock()
}

func (s *Server) emitSessionChanged(reason, prevID string, st StateData) error {
	return s.writer.WriteJSON(SessionChangedEvent{
		Type:              EventTypeSessionChanged,
		TS:                formatTimestamp(time.Now()),
		Reason:            reason,
		SessionID:         st.SessionID,
		PreviousSessionID: prevID,
		WorkDir:           st.WorkDir,
		TraceDir:          st.TraceDir,
		TraceFile:         st.TraceFile,
	})
}

func (s *Server) writeOK(reqID, cmd string, data any) error {
	var raw json.RawMessage
	if data != nil {
		b, err := json.Marshal(data)
		if err != nil {
			return s.writeError(reqID, cmd, ErrCodeInternal, fmt.Sprintf("marshal response data: %v", err))
		}
		raw = b
	}
	return s.writer.WriteJSON(Response{
		ID:      reqID,
		Type:    EventTypeResponse,
		Command: cmd,
		Success: true,
		Data:    raw,
	})
}

func (s *Server) writeError(reqID, cmd, code, msg string) error {
	return s.writer.WriteJSON(Response{
		ID:      reqID,
		Type:    EventTypeResponse,
		Command: cmd,
		Success: false,
		Error:   hyperion.ScrubText(msg),
		Code:    code,
	})
}

func (s *Server) writeBackendError(reqID, cmd string, err error) error {
	code := classifyRPCErrorCode(err)
	msg := err.Error()
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) && rpcErr.Message != "" {
		msg = rpcErr.Message
	}
	return s.writeError(reqID, cmd, code, msg)
}

func classifyRPCErrorCode(err error) string {
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) && rpcErr.Code != "" {
		return rpcErr.Code
	}
	switch {
	case errors.Is(err, hyperion.ErrSessionBusy):
		return ErrCodeBusy
	case errors.Is(err, hyperion.ErrSessionClosed):
		return ErrCodeClosed
	case errors.Is(err, hyperion.ErrInvalidForkBoundary):
		return ErrCodeInvalidArgs
	case errors.Is(err, hyperion.ErrSandboxRuntimeUnavailable):
		return ErrCodeUnsupported
	case errors.Is(err, os.ErrNotExist):
		return ErrCodeNotFound
	default:
		return ErrCodeInternal
	}
}
