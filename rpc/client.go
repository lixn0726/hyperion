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
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	defaultStderrBufferBytes = 16 << 10
	defaultShutdownTimeout   = 500 * time.Millisecond
	processExitGracePeriod   = 2 * time.Second
)

// ProcessOptions configures spawning a `hyperion -mode rpc` child process via DialProcess.
type ProcessOptions struct {
	BinaryPath string   // defaults to exec.LookPath("hyperion")
	Args       []string // extra CLI flags; "-mode", "rpc" are prepended automatically
	Dir        string
	Env        []string // appended to os.Environ()
	MaxLineLen int
}

type clientConfig struct {
	maxLineLen        int
	stderrBufferBytes int
}

// ClientOption configures NewClient behavior.
type ClientOption func(*clientConfig)

// WithMaxLineLen overrides the maximum LF-JSONL frame size read by Client.
func WithMaxLineLen(n int) ClientOption {
	return func(cfg *clientConfig) {
		if n > 0 {
			cfg.maxLineLen = n
		}
	}
}

// WithStderrBufferBytes overrides the rolling stderr tail buffer capacity (default 16 KiB).
func WithStderrBufferBytes(n int) ClientOption {
	return func(cfg *clientConfig) {
		if n > 0 {
			cfg.stderrBufferBytes = n
		}
	}
}

// ApprovalHandler decides an incoming approval_request event on the client side.
type ApprovalHandler func(ctx context.Context, req ApprovalRequestEvent) (allow bool, reason string)

// DialogHandler answers an incoming dialog_request event on the client side.
type DialogHandler func(ctx context.Context, req DialogRequestEvent) DialogResponseParams

type subscriberEntry struct {
	id uint64
	fn func(EventEnvelope)
}

type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newTailBuffer(maxBytes int) *tailBuffer {
	if maxBytes <= 0 {
		maxBytes = defaultStderrBufferBytes
	}
	return &tailBuffer{max: maxBytes}
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	if b == nil || len(p) == 0 {
		return len(p), nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(p) >= b.max {
		b.buf = append(b.buf[:0], p[len(p)-b.max:]...)
		return len(p), nil
	}
	b.buf = append(b.buf, p...)
	if overflow := len(b.buf) - b.max; overflow > 0 {
		copy(b.buf, b.buf[overflow:])
		b.buf = b.buf[:b.max]
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// Client is the first-party Go client for Hyperion's LF-JSONL RPC protocol.
// It supports concurrent out-of-order id-correlated RPC calls, ordered event
// subscriptions, fail-closed approval handling, and race-free PromptAndWait.
type Client struct {
	reader *FrameReader
	writer *FrameWriter
	closer io.Closer

	nextID atomic.Uint64

	pendingMu sync.Mutex
	pending   map[string]chan Response

	subMu       sync.RWMutex
	nextSubID   uint64
	subscribers []subscriberEntry

	handlerMu         sync.RWMutex
	approvalHandler   ApprovalHandler
	dialogHandler     DialogHandler
	inFlightApprovals map[string]context.CancelFunc

	handlerCtx    context.Context
	handlerCancel context.CancelFunc
	handlerWG     sync.WaitGroup

	done    chan struct{}
	closing chan struct{}

	errMu    sync.RWMutex
	finalErr error

	closeOnce sync.Once
	closeErr  error

	// Optional subprocess state managed by DialProcess.
	cmd        *exec.Cmd
	procDone   chan struct{}
	procErrMu  sync.Mutex
	procErr    error
	stderrBuf  *tailBuffer
	stderrDone chan struct{}
}

// DialProcess spawns a `hyperion -mode rpc` subprocess and returns a connected Client.
func DialProcess(ctx context.Context, opts ProcessOptions) (*Client, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	binPath := strings.TrimSpace(opts.BinaryPath)
	if binPath == "" {
		found, err := exec.LookPath("hyperion")
		if err != nil {
			return nil, fmt.Errorf("rpc: locate hyperion binary: %w", err)
		}
		binPath = found
	}

	args := make([]string, 0, 2+len(opts.Args))
	args = append(args, "-mode", "rpc")
	args = append(args, opts.Args...)

	cmd := exec.Command(binPath, args...)
	cmd.Dir = opts.Dir
	if len(opts.Env) > 0 {
		cmd.Env = append(os.Environ(), opts.Env...)
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("rpc: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("rpc: stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("rpc: stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		return nil, fmt.Errorf("rpc: start %q: %w", binPath, err)
	}

	var clientOpts []ClientOption
	if opts.MaxLineLen > 0 {
		clientOpts = append(clientOpts, WithMaxLineLen(opts.MaxLineLen))
	}
	c := newClientWithConfig(stdout, stdin, clientOpts...)
	c.cmd = cmd
	c.procDone = make(chan struct{})
	c.stderrDone = make(chan struct{})

	go func() {
		defer close(c.stderrDone)
		_, _ = io.Copy(c.stderrBuf, stderr)
	}()
	go func() {
		defer close(c.procDone)
		waitErr := cmd.Wait()
		c.procErrMu.Lock()
		c.procErr = waitErr
		c.procErrMu.Unlock()
	}()
	go c.readLoop()

	return c, nil
}

// NewClient wraps an existing LF-JSONL reader/writer pair (such as io.Pipe) in a Client.
func NewClient(r io.Reader, w io.WriteCloser, opts ...ClientOption) *Client {
	c := newClientWithConfig(r, w, opts...)
	go c.readLoop()
	return c
}

func newClientWithConfig(r io.Reader, w io.WriteCloser, opts ...ClientOption) *Client {
	cfg := clientConfig{
		maxLineLen:        DefaultMaxLineLen,
		stderrBufferBytes: defaultStderrBufferBytes,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	hCtx, hCancel := context.WithCancel(context.Background())
	return &Client{
		reader:            NewFrameReader(r, cfg.maxLineLen),
		writer:            NewFrameWriter(w),
		closer:            w,
		pending:           make(map[string]chan Response),
		inFlightApprovals: make(map[string]context.CancelFunc),
		handlerCtx:        hCtx,
		handlerCancel:     hCancel,
		done:              make(chan struct{}),
		closing:           make(chan struct{}),
		stderrBuf:         newTailBuffer(cfg.stderrBufferBytes),
	}
}

// Subscribe registers fn for all wire events emitted by the server.
// Returned unsubscribe function is idempotent and safe to call from any goroutine.
func (c *Client) Subscribe(fn func(EventEnvelope)) (unsubscribe func()) {
	if c == nil || fn == nil {
		return func() {}
	}
	c.subMu.Lock()
	c.nextSubID++
	id := c.nextSubID
	c.subscribers = append(c.subscribers, subscriberEntry{id: id, fn: fn})
	c.subMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			c.subMu.Lock()
			c.subscribers = slices.DeleteFunc(c.subscribers, func(e subscriberEntry) bool {
				return e.id == id
			})
			c.subMu.Unlock()
		})
	}
}

// SetApprovalHandler registers the handler invoked on approval_request events.
// When unset (nil), Client automatically replies fail-closed (allow: false).
func (c *Client) SetApprovalHandler(fn ApprovalHandler) {
	if c == nil {
		return
	}
	c.handlerMu.Lock()
	c.approvalHandler = fn
	c.handlerMu.Unlock()
}

// SetDialogHandler registers the handler invoked on dialog_request events.
// When unset (nil), Client automatically replies with canceled: true.
func (c *Client) SetDialogHandler(fn DialogHandler) {
	if c == nil {
		return
	}
	c.handlerMu.Lock()
	c.dialogHandler = fn
	c.handlerMu.Unlock()
}

// Done closes when the client's reader loop exits (EOF, stream error, or process exit).
func (c *Client) Done() <-chan struct{} {
	return c.done
}

// Err returns the terminal stream or process error observed after Done closes, or nil on clean EOF.
func (c *Client) Err() error {
	if c == nil {
		return nil
	}
	c.errMu.RLock()
	defer c.errMu.RUnlock()
	return c.finalErr
}

// Stderr returns the rolling tail of captured subprocess stderr bytes.
func (c *Client) Stderr() string {
	if c == nil || c.stderrBuf == nil {
		return ""
	}
	return c.stderrBuf.String()
}

// Close gracefully shuts down the server (best-effort shutdown RPC), closes the
// outbound stream, and for DialProcess escalates EOF -> SIGTERM -> SIGKILL while
// reaping all background goroutines. Close is idempotent.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		var errs []error

		select {
		case <-c.done:
		default:
			shutCtx, cancel := context.WithTimeout(context.Background(), defaultShutdownTimeout)
			_ = c.Shutdown(shutCtx)
			cancel()
		}

		c.handlerCancel()
		close(c.closing)

		if c.closer != nil {
			if err := c.closer.Close(); err != nil && !errors.Is(err, os.ErrClosed) && !errors.Is(err, io.ErrClosedPipe) {
				errs = append(errs, err)
			}
		}

		if c.cmd != nil {
			c.reapProcess()
			<-c.done
			if c.stderrDone != nil {
				<-c.stderrDone
			}
		}

		c.handlerWG.Wait()
		c.closeErr = errors.Join(errs...)
	})
	return c.closeErr
}

func (c *Client) reapProcess() {
	if c.procDone == nil {
		return
	}
	select {
	case <-c.procDone:
		return
	case <-time.After(processExitGracePeriod):
	}

	if c.cmd.Process != nil {
		if err := c.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			_ = c.cmd.Process.Kill()
		}
	}

	select {
	case <-c.procDone:
		return
	case <-time.After(processExitGracePeriod):
	}

	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	<-c.procDone
}

func (c *Client) readLoop() {
	var streamErr error
	defer func() {
		if streamErr != nil {
			c.errMu.Lock()
			c.finalErr = streamErr
			c.errMu.Unlock()
		}
		c.handlerCancel()
		close(c.done)
	}()

	for {
		raw, err := c.reader.ReadFrame()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				streamErr = err
			}
			return
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			continue
		}

		var hdr RequestHeader
		if err := json.Unmarshal(trimmed, &hdr); err != nil {
			continue
		}
		if hdr.Type == EventTypeResponse {
			var resp Response
			if err := json.Unmarshal(trimmed, &resp); err != nil {
				continue
			}
			c.deliverResponse(resp)
			continue
		}

		env, err := ParseEventEnvelope(trimmed)
		if err != nil {
			continue
		}
		c.dispatchEvent(env)
	}
}

func (c *Client) deliverResponse(resp Response) {
	if resp.ID == "" {
		return
	}
	c.pendingMu.Lock()
	ch, ok := c.pending[resp.ID]
	if ok {
		delete(c.pending, resp.ID)
	}
	c.pendingMu.Unlock()
	if ok {
		ch <- resp
	}
}

func (c *Client) dispatchEvent(env EventEnvelope) {
	if env.Type == EventTypeApprovalResolved {
		if resolved, ok := env.AsApprovalResolved(); ok && resolved.RequestID != "" {
			c.cancelInFlightApproval(resolved.RequestID)
		}
	}

	c.subMu.RLock()
	subs := slices.Clone(c.subscribers)
	c.subMu.RUnlock()
	for _, sub := range subs {
		sub.fn(env)
	}

	switch env.Type {
	case EventTypeApprovalRequest:
		if req, ok := env.AsApprovalRequest(); ok {
			// Register per-request cancel before spawning so an immediate
			// approval_resolved frame can never race ahead of handler startup.
			reqCtx, cancel := context.WithCancel(c.handlerCtx)
			c.handlerMu.Lock()
			c.inFlightApprovals[req.RequestID] = cancel
			c.handlerMu.Unlock()

			c.handlerWG.Add(1)
			go func() {
				defer c.handlerWG.Done()
				c.handleApprovalRequest(reqCtx, cancel, req)
			}()
		}
	case EventTypeDialogRequest:
		if req, ok := env.AsDialogRequest(); ok {
			c.handlerWG.Add(1)
			go func() {
				defer c.handlerWG.Done()
				c.handleDialogRequest(req)
			}()
		}
	}
}

func (c *Client) cancelInFlightApproval(requestID string) {
	c.handlerMu.Lock()
	cancel, ok := c.inFlightApprovals[requestID]
	if ok {
		delete(c.inFlightApprovals, requestID)
	}
	c.handlerMu.Unlock()
	if ok && cancel != nil {
		cancel()
	}
}

func (c *Client) handleApprovalRequest(reqCtx context.Context, cancel context.CancelFunc, req ApprovalRequestEvent) {
	c.handlerMu.RLock()
	handler := c.approvalHandler
	c.handlerMu.RUnlock()

	defer func() {
		c.handlerMu.Lock()
		delete(c.inFlightApprovals, req.RequestID)
		c.handlerMu.Unlock()
		cancel()
	}()

	var (
		allow  bool
		reason string
	)
	if handler == nil {
		allow = false
		reason = "no approval handler registered"
	} else {
		allow, reason = handler(reqCtx, req)
	}

	if reqCtx.Err() != nil {
		return
	}
	_ = c.RespondApproval(reqCtx, ApprovalResponseParams{
		RequestID: req.RequestID,
		Allow:     allow,
		Reason:    reason,
	})
}

func (c *Client) handleDialogRequest(req DialogRequestEvent) {
	c.handlerMu.RLock()
	handler := c.dialogHandler
	c.handlerMu.RUnlock()

	var resp DialogResponseParams
	if handler == nil {
		resp = DialogResponseParams{
			RequestID: req.RequestID,
			Canceled:  true,
		}
	} else {
		resp = handler(c.handlerCtx, req)
		resp.RequestID = req.RequestID
	}

	if c.handlerCtx.Err() != nil {
		return
	}
	_ = c.RespondDialog(c.handlerCtx, resp)
}

func (c *Client) call(ctx context.Context, cmd string, buildFrame func(RequestHeader) any, dst any) error {
	if c == nil {
		return errors.New("rpc: client is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	id := fmt.Sprintf("r%d", c.nextID.Add(1))
	ch := make(chan Response, 1)

	c.pendingMu.Lock()
	select {
	case <-c.done:
		c.pendingMu.Unlock()
		return c.closedError()
	case <-c.closing:
		c.pendingMu.Unlock()
		return NewRPCError(ErrCodeClosed, "rpc client is closed")
	default:
	}
	c.pending[id] = ch
	c.pendingMu.Unlock()

	frame := buildFrame(RequestHeader{ID: id, Type: cmd})
	if err := c.writer.WriteJSON(frame); err != nil {
		c.deletePending(id)
		return err
	}

	select {
	case resp := <-ch:
		if !resp.Success {
			return &RPCError{
				Code:    cmp.Or(resp.Code, ErrCodeInternal),
				Command: cmp.Or(resp.Command, cmd),
				Message: cmp.Or(resp.Error, "rpc command failed"),
			}
		}
		if dst != nil && len(resp.Data) > 0 {
			if err := json.Unmarshal(resp.Data, dst); err != nil {
				return fmt.Errorf("rpc: decode %s response: %w", cmd, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.deletePending(id)
		return ctx.Err()
	case <-c.done:
		c.deletePending(id)
		return c.closedError()
	case <-c.closing:
		c.deletePending(id)
		return NewRPCError(ErrCodeClosed, "rpc client closed")
	}
}

func (c *Client) deletePending(id string) {
	c.pendingMu.Lock()
	delete(c.pending, id)
	c.pendingMu.Unlock()
}

func (c *Client) closedError() error {
	if err := c.Err(); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

// Typed RPC methods (all 19 commands + race-free PromptAndWait).

func (c *Client) GetState(ctx context.Context) (StateData, error) {
	var out StateData
	err := c.call(ctx, CmdGetState, func(h RequestHeader) any { return h }, &out)
	return out, err
}

func (c *Client) GetMessages(ctx context.Context) ([]SequencedMessageView, error) {
	var out MessagesData
	err := c.call(ctx, CmdGetMessages, func(h RequestHeader) any { return h }, &out)
	if err != nil {
		return nil, err
	}
	if out.Messages == nil {
		return []SequencedMessageView{}, nil
	}
	return out.Messages, nil
}

func (c *Client) ListModels(ctx context.Context) ([]ModelInfo, error) {
	var out ListModelsData
	err := c.call(ctx, CmdListModels, func(h RequestHeader) any { return h }, &out)
	if err != nil {
		return nil, err
	}
	if out.Models == nil {
		return []ModelInfo{}, nil
	}
	return out.Models, nil
}

func (c *Client) SetModel(ctx context.Context, req SetModelParams) (SetModelData, error) {
	var out SetModelData
	err := c.call(ctx, CmdSetModel, func(h RequestHeader) any {
		return struct {
			RequestHeader
			SetModelParams
		}{RequestHeader: h, SetModelParams: req}
	}, &out)
	return out, err
}

func (c *Client) SetThinkingLevel(ctx context.Context, level string) (string, error) {
	var out SetThinkingLevelData
	err := c.call(ctx, CmdSetThinkingLevel, func(h RequestHeader) any {
		return struct {
			RequestHeader
			SetThinkingLevelParams
		}{RequestHeader: h, SetThinkingLevelParams: SetThinkingLevelParams{Level: level}}
	}, &out)
	return out.Level, err
}

func (c *Client) SetMode(ctx context.Context, req SetModeParams) (StateData, error) {
	var out StateData
	err := c.call(ctx, CmdSetMode, func(h RequestHeader) any {
		return struct {
			RequestHeader
			SetModeParams
		}{RequestHeader: h, SetModeParams: req}
	}, &out)
	return out, err
}

func (c *Client) Prompt(ctx context.Context, message string, behavior StreamingBehavior) (PromptData, error) {
	return c.PromptWithParams(ctx, PromptParams{
		Message:           message,
		StreamingBehavior: behavior,
	})
}

func (c *Client) PromptWithParams(ctx context.Context, req PromptParams) (PromptData, error) {
	var out PromptData
	err := c.call(ctx, CmdPrompt, func(h RequestHeader) any {
		return struct {
			RequestHeader
			PromptParams
		}{RequestHeader: h, PromptParams: req}
	}, &out)
	return out, err
}

// PromptAndWait subscribes before submitting the prompt so zero events can be
// missed between the prompt response and early turn_start/turn_end frames.
// onEvent runs on the caller's goroutine so callbacks may safely invoke Client RPCs.
func (c *Client) PromptAndWait(ctx context.Context, message string, onEvent func(EventEnvelope)) (TurnEndEvent, error) {
	return c.PromptAndWaitWithParams(ctx, PromptParams{
		Message:           message,
		StreamingBehavior: StreamingReject,
	}, onEvent)
}

// PromptAndWaitWithParams subscribes before submitting req so zero events can be
// missed between the prompt response and early turn_start/turn_end frames.
// When req.StreamingBehavior is empty, it defaults to StreamingReject.
func (c *Client) PromptAndWaitWithParams(ctx context.Context, req PromptParams, onEvent func(EventEnvelope)) (TurnEndEvent, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req.StreamingBehavior == "" {
		req.StreamingBehavior = StreamingReject
	}

	var (
		qMu   sync.Mutex
		queue []EventEnvelope
	)
	notify := make(chan struct{}, 1)

	unsub := c.Subscribe(func(ev EventEnvelope) {
		qMu.Lock()
		queue = append(queue, ev)
		qMu.Unlock()
		select {
		case notify <- struct{}{}:
		default:
		}
	})
	defer unsub()

	promptRes, err := c.PromptWithParams(ctx, req)
	if err != nil {
		return TurnEndEvent{}, err
	}
	targetTurnID := promptRes.TurnID

	drainBatch := func() (TurnEndEvent, bool, error) {
		for {
			qMu.Lock()
			if len(queue) == 0 {
				qMu.Unlock()
				return TurnEndEvent{}, false, nil
			}
			batch := queue
			queue = nil
			qMu.Unlock()

			for _, ev := range batch {
				if ev.TurnID != targetTurnID {
					continue
				}
				if onEvent != nil {
					onEvent(ev)
				}
				if ev.Type == EventTypeTurnEnd {
					endEv, ok := ev.AsTurnEnd()
					if !ok {
						return TurnEndEvent{}, true, errors.New("rpc: failed to decode turn_end event")
					}
					return endEv, true, nil
				}
			}
		}
	}

	for {
		if endEv, finished, err := drainBatch(); finished {
			return endEv, err
		}
		select {
		case <-notify:
		case <-ctx.Done():
			return TurnEndEvent{}, ctx.Err()
		case <-c.done:
			if endEv, finished, err := drainBatch(); finished {
				return endEv, err
			}
			return TurnEndEvent{}, c.closedError()
		case <-c.closing:
			if endEv, finished, err := drainBatch(); finished {
				return endEv, err
			}
			return TurnEndEvent{}, NewRPCError(ErrCodeClosed, "rpc client closed")
		}
	}
}

func (c *Client) Steer(ctx context.Context, message string, preempt bool) (SteerData, error) {
	return c.SteerWithParams(ctx, SteerParams{Message: message, Preempt: preempt})
}

func (c *Client) SteerWithParams(ctx context.Context, req SteerParams) (SteerData, error) {
	var out SteerData
	err := c.call(ctx, CmdSteer, func(h RequestHeader) any {
		return struct {
			RequestHeader
			SteerParams
		}{RequestHeader: h, SteerParams: req}
	}, &out)
	return out, err
}

func (c *Client) FollowUp(ctx context.Context, message string) (FollowUpData, error) {
	var out FollowUpData
	err := c.call(ctx, CmdFollowUp, func(h RequestHeader) any {
		return struct {
			RequestHeader
			FollowUpParams
		}{RequestHeader: h, FollowUpParams: FollowUpParams{Message: message}}
	}, &out)
	return out, err
}

func (c *Client) ClearQueue(ctx context.Context) (ClearQueueData, error) {
	var out ClearQueueData
	err := c.call(ctx, CmdClearQueue, func(h RequestHeader) any { return h }, &out)
	if err != nil {
		return ClearQueueData{}, err
	}
	if out.Steering == nil {
		out.Steering = []string{}
	}
	if out.FollowUp == nil {
		out.FollowUp = []string{}
	}
	return out, nil
}

func (c *Client) Abort(ctx context.Context) (AbortData, error) {
	var out AbortData
	err := c.call(ctx, CmdAbort, func(h RequestHeader) any { return h }, &out)
	return out, err
}

func (c *Client) Compact(ctx context.Context, instructions string) (CompactionData, error) {
	var out CompactionData
	err := c.call(ctx, CmdCompact, func(h RequestHeader) any {
		return struct {
			RequestHeader
			CompactParams
		}{RequestHeader: h, CompactParams: CompactParams{Instructions: instructions}}
	}, &out)
	return out, err
}

func (c *Client) ListSessions(ctx context.Context, req ListSessionsParams) ([]SessionInfo, error) {
	var out ListSessionsData
	err := c.call(ctx, CmdListSessions, func(h RequestHeader) any {
		return struct {
			RequestHeader
			ListSessionsParams
		}{RequestHeader: h, ListSessionsParams: req}
	}, &out)
	if err != nil {
		return nil, err
	}
	if out.Sessions == nil {
		return []SessionInfo{}, nil
	}
	return out.Sessions, nil
}

func (c *Client) NewSession(ctx context.Context, req NewSessionParams) (StateData, error) {
	var out StateData
	err := c.call(ctx, CmdNewSession, func(h RequestHeader) any {
		return struct {
			RequestHeader
			NewSessionParams
		}{RequestHeader: h, NewSessionParams: req}
	}, &out)
	return out, err
}

func (c *Client) SwitchSession(ctx context.Context, sessionID, traceRoot string) (StateData, error) {
	return c.SwitchSessionWithParams(ctx, SwitchSessionParams{
		SessionID: sessionID,
		TraceRoot: traceRoot,
	})
}

func (c *Client) SwitchSessionWithParams(ctx context.Context, req SwitchSessionParams) (StateData, error) {
	var out StateData
	err := c.call(ctx, CmdSwitchSession, func(h RequestHeader) any {
		return struct {
			RequestHeader
			SwitchSessionParams
		}{RequestHeader: h, SwitchSessionParams: req}
	}, &out)
	return out, err
}

func (c *Client) Fork(ctx context.Context, req ForkParams) (ForkData, error) {
	var out ForkData
	err := c.call(ctx, CmdFork, func(h RequestHeader) any {
		return struct {
			RequestHeader
			ForkParams
		}{RequestHeader: h, ForkParams: req}
	}, &out)
	return out, err
}

func (c *Client) RespondApproval(ctx context.Context, req ApprovalResponseParams) error {
	var out ResolvedData
	return c.call(ctx, CmdApprovalResponse, func(h RequestHeader) any {
		return struct {
			RequestHeader
			ApprovalResponseParams
		}{RequestHeader: h, ApprovalResponseParams: req}
	}, &out)
}

func (c *Client) RespondDialog(ctx context.Context, req DialogResponseParams) error {
	var out ResolvedData
	return c.call(ctx, CmdDialogResponse, func(h RequestHeader) any {
		return struct {
			RequestHeader
			DialogResponseParams
		}{RequestHeader: h, DialogResponseParams: req}
	}, &out)
}

func (c *Client) Shutdown(ctx context.Context) error {
	var out ShutdownData
	return c.call(ctx, CmdShutdown, func(h RequestHeader) any { return h }, &out)
}
