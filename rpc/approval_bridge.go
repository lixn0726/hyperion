package rpc

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"hyperion"
)

const (
	// DefaultApprovalTimeout is the default server-side wait limit for approval_request.
	DefaultApprovalTimeout = 5 * time.Minute
	// DefaultDialogTimeout is the default server-side wait limit for dialog_request.
	DefaultDialogTimeout = 60 * time.Second
)

// ApprovalBridgeOptions configures ApprovalBridge.
type ApprovalBridgeOptions struct {
	// Timeout caps how long Approver waits for a client approval_response.
	// Zero defaults to DefaultApprovalTimeout (5m); negative values disable
	// the server-side timer (ctx cancellation and FailAll still apply).
	Timeout time.Duration
}

type approvalDecision struct {
	allow  bool
	reason string
	source string
}

type pendingApproval struct {
	id     string
	turnID string
	ch     chan approvalDecision
}

// ApprovalBridge maps hyperion.Approver calls onto bidirectional RPC
// approval_request / approval_response / approval_resolved frames.
// It always fails closed when unbound, timed out, canceled, or disconnected.
type ApprovalBridge struct {
	timeout time.Duration

	mu           sync.Mutex
	emit         func(any) error
	activeTurnID func() string
	nextID       uint64
	pending      map[string]*pendingApproval
}

// NewApprovalBridge creates a standalone ApprovalBridge that can be injected
// into hyperion/sdk via Approver() before constructing rpc.Server.
func NewApprovalBridge(opts ApprovalBridgeOptions) *ApprovalBridge {
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = DefaultApprovalTimeout
	}
	return &ApprovalBridge{
		timeout: timeout,
		pending: make(map[string]*pendingApproval),
	}
}

func (b *ApprovalBridge) bind(emit func(any) error, activeTurnID func() string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.emit = emit
	b.activeTurnID = activeTurnID
	b.mu.Unlock()
}

func (b *ApprovalBridge) unbind() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.emit = nil
	b.activeTurnID = nil
	b.mu.Unlock()
}

// Approver returns a fail-closed hyperion.Approver backed by this bridge.
func (b *ApprovalBridge) Approver() hyperion.Approver {
	return func(ctx context.Context, req hyperion.ApprovalRequest) (bool, string) {
		if b == nil {
			return false, "rpc approval bridge is not configured"
		}
		return b.requestApproval(ctx, req)
	}
}

func (b *ApprovalBridge) requestApproval(ctx context.Context, req hyperion.ApprovalRequest) (bool, string) {
	b.mu.Lock()
	emit := b.emit
	if emit == nil {
		b.mu.Unlock()
		return false, "rpc approval bridge is not bound"
	}
	b.nextID++
	reqID := fmt.Sprintf("apr-%d", b.nextID)
	turnID := ""
	if b.activeTurnID != nil {
		turnID = b.activeTurnID()
	}
	if turnID == "" && req.Turn > 0 {
		turnID = fmt.Sprintf("t%d", req.Turn)
	}
	entry := &pendingApproval{
		id:     reqID,
		turnID: turnID,
		ch:     make(chan approvalDecision, 1),
	}
	b.pending[reqID] = entry
	b.mu.Unlock()

	var timeoutMS int64
	if b.timeout > 0 {
		timeoutMS = b.timeout.Milliseconds()
	}
	wireReq := ApprovalRequestEvent{
		Type:       EventTypeApprovalRequest,
		TS:         formatTimestamp(time.Now()),
		RequestID:  reqID,
		TurnID:     turnID,
		Turn:       req.Turn,
		Step:       req.Step,
		Capability: req.Capability,
		Risk:       req.Risk,
		Args:       scrubRawJSON(req.Args),
		TimeoutMS:  timeoutMS,
	}
	if err := emit(wireReq); err != nil {
		b.popPending(reqID)
		return false, hyperion.ScrubText(fmt.Sprintf("failed to emit approval request: %v", err))
	}

	var timerC <-chan time.Time
	if b.timeout > 0 {
		timer := time.NewTimer(b.timeout)
		defer timer.Stop()
		timerC = timer.C
	}

	select {
	case dec := <-entry.ch:
		return dec.allow, dec.reason
	case <-ctx.Done():
		return b.resolveLocally(entry, "approval canceled", ApprovalSourceCanceled)
	case <-timerC:
		return b.resolveLocally(entry, "approval timed out", ApprovalSourceTimeout)
	}
}

func (b *ApprovalBridge) popPending(requestID string) (*pendingApproval, func(any) error, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	entry, ok := b.pending[requestID]
	if !ok {
		return nil, nil, false
	}
	delete(b.pending, requestID)
	return entry, b.emit, true
}

func (b *ApprovalBridge) resolveLocally(entry *pendingApproval, reason, source string) (bool, string) {
	_, emit, claimed := b.popPending(entry.id)
	if !claimed {
		// Another goroutine (Resolve or FailAll) already popped and delivered the decision.
		dec := <-entry.ch
		return dec.allow, dec.reason
	}
	scrubbedReason := hyperion.ScrubText(reason)
	if emit != nil {
		_ = emit(ApprovalResolvedEvent{
			Type:      EventTypeApprovalResolved,
			TS:        formatTimestamp(time.Now()),
			RequestID: entry.id,
			TurnID:    entry.turnID,
			Allow:     false,
			Reason:    scrubbedReason,
			Source:    source,
		})
	}
	return false, scrubbedReason
}

// Resolve completes an in-flight approval request with the client's decision
// and emits approval_resolved with source "client".
func (b *ApprovalBridge) Resolve(requestID string, allow bool, reason string) error {
	if b == nil {
		return NewRPCError(ErrCodeUnsupported, "approval bridge is not configured")
	}
	id := strings.TrimSpace(requestID)
	if id == "" {
		return NewRPCError(ErrCodeInvalidArgs, "request_id is required")
	}
	entry, emit, ok := b.popPending(id)
	if !ok {
		return NewRPCError(ErrCodeNotFound, fmt.Sprintf("unknown or expired approval request %q", id))
	}
	scrubbedReason := hyperion.ScrubText(reason)
	entry.ch <- approvalDecision{
		allow:  allow,
		reason: scrubbedReason,
		source: ApprovalSourceClient,
	}
	if emit != nil {
		_ = emit(ApprovalResolvedEvent{
			Type:      EventTypeApprovalResolved,
			TS:        formatTimestamp(time.Now()),
			RequestID: entry.id,
			TurnID:    entry.turnID,
			Allow:     allow,
			Reason:    scrubbedReason,
			Source:    ApprovalSourceClient,
		})
	}
	return nil
}

// FailAll denies every pending approval request (fail-closed) and emits
// best-effort approval_resolved events with source "disconnected".
func (b *ApprovalBridge) FailAll(reason string) {
	if b == nil {
		return
	}
	finalReason := hyperion.ScrubText(cmp.Or(strings.TrimSpace(reason), "approval bridge closed"))

	b.mu.Lock()
	entries := make([]*pendingApproval, 0, len(b.pending))
	for _, entry := range b.pending {
		entries = append(entries, entry)
	}
	clear(b.pending)
	emit := b.emit
	b.mu.Unlock()

	for _, entry := range entries {
		entry.ch <- approvalDecision{
			allow:  false,
			reason: finalReason,
			source: ApprovalSourceDisconnected,
		}
		if emit != nil {
			_ = emit(ApprovalResolvedEvent{
				Type:      EventTypeApprovalResolved,
				TS:        formatTimestamp(time.Now()),
				RequestID: entry.id,
				TurnID:    entry.turnID,
				Allow:     false,
				Reason:    finalReason,
				Source:    ApprovalSourceDisconnected,
			})
		}
	}
}

func scrubRawJSON(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	scrubbed := []byte(hyperion.ScrubText(string(trimmed)))
	if json.Valid(scrubbed) {
		return scrubbed
	}
	encoded, err := json.Marshal(string(scrubbed))
	if err != nil {
		return nil
	}
	return encoded
}

type dialogOutcome struct {
	resp DialogResponseParams
	err  error
}

type pendingDialog struct {
	id string
	ch chan dialogOutcome
}

// DialogBridge mediates optional headless interactive prompts (confirm, select,
// input) and fire-and-forget notifications over the RPC wire protocol.
type DialogBridge struct {
	timeout time.Duration

	mu           sync.Mutex
	emit         func(any) error
	activeTurnID func() string
	nextID       uint64
	pending      map[string]*pendingDialog
}

// NewDialogBridge constructs a DialogBridge. Zero timeout defaults to
// DefaultDialogTimeout (60s); negative values disable the server timer.
func NewDialogBridge(timeout time.Duration) *DialogBridge {
	if timeout == 0 {
		timeout = DefaultDialogTimeout
	}
	return &DialogBridge{
		timeout: timeout,
		pending: make(map[string]*pendingDialog),
	}
}

func (d *DialogBridge) bind(emit func(any) error, activeTurnID func() string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.emit = emit
	d.activeTurnID = activeTurnID
	d.mu.Unlock()
}

func (d *DialogBridge) unbind() {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.emit = nil
	d.activeTurnID = nil
	d.mu.Unlock()
}

// Confirm emits a confirm dialog_request and waits for the client's response.
// Returns (false, nil) if declined or canceled; returns an error if unbound, timed out, or disconnected.
func (d *DialogBridge) Confirm(ctx context.Context, title, message string) (bool, error) {
	resp, err := d.request(ctx, DialogRequestEvent{
		Kind:    DialogKindConfirm,
		Title:   title,
		Message: message,
	})
	if err != nil {
		return false, err
	}
	if resp.Canceled {
		return false, nil
	}
	return resp.Confirmed, nil
}

// Select emits a select dialog_request and returns (value, accepted, err).
// If the client cancels the dialog, accepted is false with a nil error.
func (d *DialogBridge) Select(ctx context.Context, title string, options []string) (string, bool, error) {
	resp, err := d.request(ctx, DialogRequestEvent{
		Kind:    DialogKindSelect,
		Title:   title,
		Options: slices.Clone(options),
	})
	if err != nil {
		return "", false, err
	}
	if resp.Canceled {
		return "", false, nil
	}
	return resp.Value, true, nil
}

// Input emits an input dialog_request and returns (value, accepted, err).
// If the client cancels the dialog, accepted is false with a nil error.
func (d *DialogBridge) Input(ctx context.Context, title, placeholder string) (string, bool, error) {
	resp, err := d.request(ctx, DialogRequestEvent{
		Kind:        DialogKindInput,
		Title:       title,
		Placeholder: placeholder,
	})
	if err != nil {
		return "", false, err
	}
	if resp.Canceled {
		return "", false, nil
	}
	return resp.Value, true, nil
}

// Notify emits a non-blocking notify event to the RPC client.
func (d *DialogBridge) Notify(level, message, source string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	emit := d.emit
	d.mu.Unlock()
	if emit == nil {
		return
	}
	_ = emit(NotifyEvent{
		Type:    EventTypeNotify,
		TS:      formatTimestamp(time.Now()),
		Level:   cmp.Or(strings.TrimSpace(level), "info"),
		Message: message,
		Source:  source,
	})
}

func (d *DialogBridge) request(ctx context.Context, ev DialogRequestEvent) (DialogResponseParams, error) {
	if d == nil {
		return DialogResponseParams{}, errors.New("rpc: dialog bridge is not configured")
	}

	d.mu.Lock()
	emit := d.emit
	if emit == nil {
		d.mu.Unlock()
		return DialogResponseParams{}, errors.New("rpc: dialog bridge is not bound")
	}
	d.nextID++
	reqID := fmt.Sprintf("dlg-%d", d.nextID)
	turnID := ""
	if d.activeTurnID != nil {
		turnID = d.activeTurnID()
	}
	entry := &pendingDialog{
		id: reqID,
		ch: make(chan dialogOutcome, 1),
	}
	d.pending[reqID] = entry
	d.mu.Unlock()

	ev.Type = EventTypeDialogRequest
	ev.TS = formatTimestamp(time.Now())
	ev.RequestID = reqID
	ev.TurnID = turnID
	if d.timeout > 0 {
		ev.TimeoutMS = d.timeout.Milliseconds()
	}

	if err := emit(ev); err != nil {
		d.popPending(reqID)
		return DialogResponseParams{}, fmt.Errorf("rpc: emit dialog request: %w", err)
	}

	var timerC <-chan time.Time
	if d.timeout > 0 {
		timer := time.NewTimer(d.timeout)
		defer timer.Stop()
		timerC = timer.C
	}

	select {
	case out := <-entry.ch:
		return out.resp, out.err
	case <-ctx.Done():
		if _, claimed := d.popPending(reqID); !claimed {
			out := <-entry.ch
			return out.resp, out.err
		}
		return DialogResponseParams{}, ctx.Err()
	case <-timerC:
		if _, claimed := d.popPending(reqID); !claimed {
			out := <-entry.ch
			return out.resp, out.err
		}
		return DialogResponseParams{}, fmt.Errorf("rpc: dialog request %q timed out: %w", reqID, context.DeadlineExceeded)
	}
}

func (d *DialogBridge) popPending(requestID string) (*pendingDialog, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	entry, ok := d.pending[requestID]
	if !ok {
		return nil, false
	}
	delete(d.pending, requestID)
	return entry, true
}

// Resolve completes an in-flight dialog request from the client's dialog_response command.
func (d *DialogBridge) Resolve(req DialogResponseParams) error {
	if d == nil {
		return NewRPCError(ErrCodeUnsupported, "dialog bridge is not configured")
	}
	id := strings.TrimSpace(req.RequestID)
	if id == "" {
		return NewRPCError(ErrCodeInvalidArgs, "request_id is required")
	}
	entry, ok := d.popPending(id)
	if !ok {
		return NewRPCError(ErrCodeNotFound, fmt.Sprintf("unknown or expired dialog request %q", id))
	}
	req.RequestID = id
	entry.ch <- dialogOutcome{resp: req}
	return nil
}

// FailAll unblocks every pending dialog request with an error.
func (d *DialogBridge) FailAll(reason string) {
	if d == nil {
		return
	}
	err := errors.New(cmp.Or(strings.TrimSpace(reason), "dialog bridge closed"))

	d.mu.Lock()
	entries := make([]*pendingDialog, 0, len(d.pending))
	for _, entry := range d.pending {
		entries = append(entries, entry)
	}
	clear(d.pending)
	d.mu.Unlock()

	for _, entry := range entries {
		entry.ch <- dialogOutcome{err: err}
	}
}
