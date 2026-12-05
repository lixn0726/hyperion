package hyperion

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hyperion/internal/scrub"
)

// RiskLevel classifies whether a host capability only reads state or mutates it.
type RiskLevel string

const (
	RiskReadOnly RiskLevel = "read_only" // Safe to execute without approval.
	RiskMutating RiskLevel = "mutating"  // Mutates state and requires an Approver.
)

const (
	maxBridgeBodyBytes    = 1 << 20
	maxBridgeHeaderBytes  = 64 << 10
	maxResultPreviewBytes = 2 << 10
)

// Capability describes a host-side function exposed to sandboxed scripts via HostBridge.
type Capability struct {
	Namespace   string
	Name        string
	Description string
	Risk        RiskLevel
	InputSchema map[string]any
	Invoke      func(ctx context.Context, args json.RawMessage) (any, error)
}

// FullName returns the dot-separated capability identifier.
func (c Capability) FullName() string {
	if c.Namespace == "" {
		return c.Name
	}
	return c.Namespace + "." + c.Name
}

// ApprovalRequest carries the metadata inspected by an Approver or CapabilityMiddleware.
type ApprovalRequest struct {
	Turn       int             `json:"turn"`
	Step       int             `json:"step"`
	Capability string          `json:"capability"`
	Risk       RiskLevel       `json:"risk"`
	Args       json.RawMessage `json:"args,omitempty"`
}

// Approver decides whether a mutating capability call may execute.
type Approver func(ctx context.Context, req ApprovalRequest) (allowed bool, reason string)

// CapabilityMiddleware wraps authorized capability execution with cross-cutting logic.
type CapabilityMiddleware func(ctx context.Context, meta ApprovalRequest, next func(context.Context, json.RawMessage) (any, error)) (any, error)

// HostCallRecord captures an audited host capability call for traces and diagnostics.
type HostCallRecord struct {
	Turn          int             `json:"turn"`
	Step          int             `json:"step"`
	Seq           int             `json:"seq"`
	Capability    string          `json:"capability"`
	Risk          RiskLevel       `json:"risk"`
	Approval      string          `json:"approval"` // "auto" | "approved" | "denied"
	Args          json.RawMessage `json:"args,omitempty"`
	OK            bool            `json:"ok"`
	DurationMS    int64           `json:"duration_ms"`
	ResultPreview string          `json:"result_preview,omitempty"`
	Error         string          `json:"error,omitempty"`
}

type stepTokenEntry struct {
	turn int
	step int
	seq  atomic.Int64
}

// HostBridge serves host capabilities over loopback HTTP using per-step bearer tokens.
type HostBridge struct {
	ln       net.Listener
	srv      *http.Server
	approver Approver

	mu          sync.RWMutex
	caps        map[string]Capability
	ordered     []Capability
	middlewares []CapabilityMiddleware
	tokens      map[[32]byte]*stepTokenEntry
	onCall      func(HostCallRecord)
}

// NewHostBridge validates caps, binds a loopback HTTP server on 127.0.0.1:0,
// and starts serving POST /rpc in the background.
func NewHostBridge(caps []Capability, approver Approver) (*HostBridge, error) {
	capMap, ordered, err := validateCapabilities(caps)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen host bridge: %w", err)
	}

	b := &HostBridge{ln: ln, caps: capMap, ordered: ordered, approver: approver, tokens: make(map[[32]byte]*stepTokenEntry)}
	mux := http.NewServeMux()
	mux.HandleFunc("/rpc", b.serveRPC)
	b.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, MaxHeaderBytes: maxBridgeHeaderBytes}
	go func() { _ = b.srv.Serve(ln) }()
	return b, nil
}

func validateCapabilities(caps []Capability) (map[string]Capability, []Capability, error) {
	capMap := make(map[string]Capability, len(caps))
	ordered := make([]Capability, 0, len(caps))
	for _, c := range caps {
		normalized, full, err := prepareCapability(c)
		if err != nil {
			return nil, nil, err
		}
		if _, exists := capMap[full]; exists {
			return nil, nil, fmt.Errorf("duplicate capability %q", full)
		}
		capMap[full] = normalized
		ordered = append(ordered, normalized)
	}
	slices.SortFunc(ordered, compareCapabilities)
	return capMap, ordered, nil
}

func compareCapabilities(a, b Capability) int { return cmp.Compare(a.FullName(), b.FullName()) }

func prepareCapability(c Capability) (Capability, string, error) {
	full := c.FullName()
	if err := validateCapabilityName(c, full); err != nil {
		return Capability{}, "", err
	}
	if c.Risk == "" {
		c.Risk = RiskMutating
	} else if c.Risk != RiskReadOnly && c.Risk != RiskMutating {
		return Capability{}, "", fmt.Errorf("capability %q has invalid risk %q", full, c.Risk)
	}
	c.InputSchema = cloneSchemaMap(c.InputSchema)
	return c, full, nil
}

func validateCapabilityName(c Capability, full string) error {
	if c.Name == "" || full == "" {
		return errors.New("capability name must not be empty")
	}
	if full == "call" || strings.HasPrefix(full, "call.") {
		return fmt.Errorf("capability name %q is reserved for host.call", full)
	}
	for _, seg := range strings.Split(full, ".") {
		if seg == "" {
			return fmt.Errorf("capability %q contains empty namespace segment", full)
		}
	}
	return nil
}

// Addr returns the full RPC endpoint URL for this bridge.
func (b *HostBridge) Addr() string { return "http://" + b.ln.Addr().String() + "/rpc" }

// Capabilities returns a sorted defensive deep copy of the registered capabilities.
func (b *HostBridge) Capabilities() []Capability {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]Capability, len(b.ordered))
	for i, c := range b.ordered {
		c.InputSchema = cloneSchemaMap(c.InputSchema)
		out[i] = c
	}
	return out
}

func (b *HostBridge) hasMCPCapabilities() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, c := range b.ordered {
		if isMCPCapability(c) {
			return true
		}
	}
	return false
}

// RegisterCapability validates and dynamically mounts a new capability onto HostBridge.
func (b *HostBridge) RegisterCapability(capDef Capability) error {
	if b == nil {
		return errors.New("host bridge is nil")
	}
	normalized, full, err := prepareCapability(capDef)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, exists := b.caps[full]; exists {
		return fmt.Errorf("duplicate capability %q", full)
	}
	b.caps[full] = normalized
	b.ordered = append(b.ordered, normalized)
	slices.SortFunc(b.ordered, compareCapabilities)
	return nil
}

// UseMiddleware appends an execution middleware invoked around authorized capability calls.
func (b *HostBridge) UseMiddleware(mw CapabilityMiddleware) {
	if b == nil || mw == nil {
		return
	}
	b.mu.Lock()
	b.middlewares = append(b.middlewares, mw)
	b.mu.Unlock()
}

// SetApprover replaces the active Approver callback in a thread-safe manner.
func (b *HostBridge) SetApprover(approver Approver) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.approver = approver
	b.mu.Unlock()
}

// ReplaceCapabilities validates and atomically swaps the full set of mounted host capabilities.
// Existing MCP client connections stay alive while capability visibility tracks mode transitions.
func (b *HostBridge) ReplaceCapabilities(caps []Capability) error {
	if b == nil {
		return errors.New("host bridge is nil")
	}
	capMap, ordered, err := validateCapabilities(caps)
	if err != nil {
		return err
	}
	b.mu.Lock()
	b.caps = capMap
	b.ordered = ordered
	b.mu.Unlock()
	return nil
}

// InvokeDirect invokes a mounted capability directly in-process using the provided step bearer
// token, applying the same authentication, authorization, middleware, and audit pipeline as /rpc.
func (b *HostBridge) InvokeDirect(ctx context.Context, bearerToken, capability string, rawArgs json.RawMessage) (any, error) {
	if b == nil {
		return nil, errors.New("host bridge is nil")
	}
	tok, ok := b.authenticate("Bearer " + strings.TrimSpace(bearerToken))
	if !ok {
		return nil, errors.New("unauthorized")
	}
	capability = strings.TrimSpace(capability)
	if capability == "" {
		return nil, errors.New("capability is required")
	}
	trimmed := bytes.TrimSpace(rawArgs)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		rawArgs = json.RawMessage(`{}`)
	} else {
		rawArgs = trimmed
	}

	b.mu.RLock()
	capDef, found := b.caps[capability]
	b.mu.RUnlock()
	if !found && capability == mcpDescribeCapabilityName && b.hasMCPCapabilities() {
		capDef = Capability{
			Namespace: "mcp",
			Name:      "describe",
			Risk:      RiskReadOnly,
			Invoke: func(_ context.Context, args json.RawMessage) (any, error) {
				return describeMCPCapabilities(b.Capabilities(), args)
			},
		}
		found = true
	}
	if !found {
		return nil, fmt.Errorf("unknown capability %s", capability)
	}

	seq := int(tok.seq.Add(1))
	approval, deniedReason := b.authorizeCall(ctx, tok, capDef, rawArgs)
	if deniedReason != "" {
		b.emitDeniedRecord(tok.turn, tok.step, seq, capDef, rawArgs, deniedReason)
		return nil, fmt.Errorf("capability %s denied: %s", capDef.FullName(), deniedReason)
	}

	res, rec, err := b.runTimedCall(ctx, tok.turn, tok.step, seq, capDef, approval, rawArgs, func(callCtx context.Context, callArgs json.RawMessage) (any, error) {
		if capDef.Invoke == nil {
			return nil, errors.New("capability has no handler")
		}
		return capDef.Invoke(callCtx, callArgs)
	})
	if err != nil {
		b.emitRecord(rec)
		return nil, err
	}
	rec.ResultPreview = buildResultPreview(res)
	b.emitRecord(rec)
	return res, nil
}

// SetOnCall sets an optional callback invoked after each authorized or denied RPC call.
func (b *HostBridge) SetOnCall(fn func(HostCallRecord)) {
	b.mu.Lock()
	b.onCall = fn
	b.mu.Unlock()
}

// IssueStepToken mints a 256-bit single-step bearer token and an idempotent revoke function.
func (b *HostBridge) IssueStepToken(turn, step int) (token string, revoke func()) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		panic(fmt.Sprintf("crypto/rand failure: %v", err))
	}
	token = "hbr_" + hex.EncodeToString(raw[:])
	digest := sha256.Sum256([]byte(token))

	b.mu.Lock()
	b.tokens[digest] = &stepTokenEntry{turn: turn, step: step}
	b.mu.Unlock()

	var once sync.Once
	return token, func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.tokens, digest)
			b.mu.Unlock()
		})
	}
}

// Close gracefully shuts down the bridge HTTP server.
func (b *HostBridge) Close(ctx context.Context) error { return b.srv.Shutdown(ctx) }

// RunAuthorizedTool checks approval for a host-native tool invocation, executes run when permitted,
// and emits an audited HostCallRecord to any registered OnCall listener.
func (b *HostBridge) RunAuthorizedTool(ctx context.Context, turn, step int, capability string, risk RiskLevel, rawArgs json.RawMessage, run func(context.Context) (any, error)) (any, error) {
	if b == nil {
		return nil, errors.New("host bridge is nil")
	}
	if risk == "" {
		risk = RiskMutating
	}
	stepEntry := &stepTokenEntry{turn: turn, step: step}
	capDef := Capability{Name: capability, Risk: risk}
	approval, deniedReason := b.authorizeCall(ctx, stepEntry, capDef, rawArgs)
	if deniedReason != "" {
		b.emitDeniedRecord(turn, step, 1, capDef, rawArgs, deniedReason)
		return nil, fmt.Errorf("tool %s denied: %s", capDef.FullName(), deniedReason)
	}

	result, rec, runErr := b.runTimedCall(ctx, turn, step, 1, capDef, approval, rawArgs, func(callCtx context.Context, _ json.RawMessage) (any, error) {
		if run == nil {
			return nil, errors.New("tool runner is nil")
		}
		return run(callCtx)
	})
	if runErr != nil {
		b.emitRecord(rec)
		return nil, runErr
	}
	rec.ResultPreview = buildResultPreview(result)
	b.emitRecord(rec)
	return result, nil
}

type bridgeRPCRequest struct {
	Capability string          `json:"capability"`
	Args       json.RawMessage `json:"args"`
}

func (b *HostBridge) serveRPC(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	tok, ok := b.authenticate(r.Header.Get("Authorization"))
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
		return
	}
	req, status, err := decodeRPCRequest(w, r)
	if err != nil {
		writeJSON(w, status, map[string]any{"ok": false, "error": scrub.ScrubText(err.Error())})
		return
	}
	b.mu.RLock()
	capDef, ok := b.caps[req.Capability]
	b.mu.RUnlock()
	if !ok && req.Capability == mcpDescribeCapabilityName && b.hasMCPCapabilities() {
		capDef = Capability{
			Namespace: "mcp",
			Name:      "describe",
			Risk:      RiskReadOnly,
			Invoke: func(_ context.Context, args json.RawMessage) (any, error) {
				return describeMCPCapabilities(b.Capabilities(), args)
			},
		}
		ok = true
	}
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": scrub.ScrubText("unknown capability " + req.Capability)})
		return
	}

	seq := int(tok.seq.Add(1))
	approval, deniedReason := b.authorizeCall(r.Context(), tok, capDef, req.Args)
	if deniedReason != "" {
		b.emitDeniedRecord(tok.turn, tok.step, seq, capDef, req.Args, deniedReason)
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "denied": true, "error": deniedReason})
		return
	}
	b.invokeAndRespond(w, r.Context(), tok, seq, capDef, approval, req.Args)
}

func (b *HostBridge) authenticate(header string) (*stepTokenEntry, bool) {
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return nil, false
	}
	if token = strings.TrimSpace(token); token == "" {
		return nil, false
	}
	digest := sha256.Sum256([]byte(token))
	b.mu.RLock()
	entry := b.tokens[digest]
	b.mu.RUnlock()
	return entry, entry != nil
}

func decodeRPCRequest(w http.ResponseWriter, r *http.Request) (bridgeRPCRequest, int, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBridgeBodyBytes)
	dec := json.NewDecoder(r.Body)
	var req bridgeRPCRequest
	if err := dec.Decode(&req); err != nil {
		status, decErr := classifyDecodeError(err, fmt.Errorf("invalid request body: %w", err))
		return bridgeRPCRequest{}, status, decErr
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		status, decErr := classifyDecodeError(err, errors.New("unexpected trailing JSON tokens in request body"))
		return bridgeRPCRequest{}, status, decErr
	}
	if req.Capability == "" {
		return bridgeRPCRequest{}, http.StatusBadRequest, errors.New("capability is required")
	}
	trimmed := bytes.TrimSpace(req.Args)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		req.Args = json.RawMessage(`{}`)
	} else {
		req.Args = trimmed
	}
	return req, 0, nil
}

func classifyDecodeError(err, fallback error) (int, error) {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		return http.StatusRequestEntityTooLarge, errors.New("request body too large")
	}
	return http.StatusBadRequest, fallback
}

func (b *HostBridge) authorizeCall(ctx context.Context, tok *stepTokenEntry, capDef Capability, args json.RawMessage) (string, string) {
	if capDef.Risk == RiskReadOnly {
		return "auto", ""
	}
	b.mu.RLock()
	approver := b.approver
	b.mu.RUnlock()
	if approver == nil {
		return "", "no approver configured"
	}
	allowed, reason := approver(ctx, ApprovalRequest{Turn: tok.turn, Step: tok.step, Capability: capDef.FullName(), Risk: capDef.Risk, Args: args})
	if allowed {
		return "approved", ""
	}
	if reason == "" {
		reason = "denied"
	}
	return "", scrub.ScrubText(reason)
}

func (b *HostBridge) runTimedCall(ctx context.Context, turn, step, seq int, capDef Capability, approval string, args json.RawMessage, terminal func(context.Context, json.RawMessage) (any, error)) (any, HostCallRecord, error) {
	b.mu.RLock()
	middlewares := slices.Clone(b.middlewares)
	b.mu.RUnlock()

	chain := terminal
	fullName := capDef.FullName()
	for i := len(middlewares) - 1; i >= 0; i-- {
		mw := middlewares[i]
		downstream := chain
		chain = func(callCtx context.Context, callArgs json.RawMessage) (any, error) {
			meta := ApprovalRequest{Turn: turn, Step: step, Capability: fullName, Risk: capDef.Risk, Args: callArgs}
			return mw(callCtx, meta, downstream)
		}
	}

	startedAt := time.Now()
	res, err := chain(ctx, args)
	rec := HostCallRecord{
		Turn: turn, Step: step, Seq: seq, Capability: fullName, Risk: capDef.Risk,
		Approval: approval, Args: scrubArgs(args), OK: err == nil, DurationMS: time.Since(startedAt).Milliseconds(),
	}
	if err != nil {
		rec.Error = scrub.ScrubText(err.Error())
	}
	return res, rec, err
}

func (b *HostBridge) invokeAndRespond(w http.ResponseWriter, ctx context.Context, tok *stepTokenEntry, seq int, capDef Capability, approval string, args json.RawMessage) {
	res, rec, err := b.runTimedCall(ctx, tok.turn, tok.step, seq, capDef, approval, args, func(callCtx context.Context, callArgs json.RawMessage) (any, error) {
		if capDef.Invoke == nil {
			return nil, errors.New("capability has no handler")
		}
		return capDef.Invoke(callCtx, callArgs)
	})
	if err != nil {
		b.emitRecord(rec)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": rec.Error})
		return
	}
	body, marshalErr := json.Marshal(map[string]any{"ok": true, "result": res})
	if marshalErr != nil {
		rec.OK = false
		rec.Error = scrub.ScrubText(marshalErr.Error())
		b.emitRecord(rec)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": rec.Error})
		return
	}
	rec.ResultPreview = buildResultPreview(res)
	b.emitRecord(rec)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (b *HostBridge) emitDeniedRecord(turn, step, seq int, capDef Capability, rawArgs json.RawMessage, reason string) {
	b.emitRecord(HostCallRecord{
		Turn: turn, Step: step, Seq: seq, Capability: capDef.FullName(),
		Risk: capDef.Risk, Approval: "denied", Args: scrubArgs(rawArgs), Error: reason,
	})
}

func (b *HostBridge) emitRecord(rec HostCallRecord) {
	b.mu.RLock()
	fn := b.onCall
	b.mu.RUnlock()
	if fn != nil {
		fn(rec)
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, `{"ok":false,"error":"marshal error"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(encoded)
}

func scrubArgs(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	scrubbed := scrub.ScrubText(string(raw))
	if !json.Valid([]byte(scrubbed)) {
		return nil
	}
	return json.RawMessage(scrubbed)
}

func buildResultPreview(res any) string {
	encoded, err := json.Marshal(res)
	if err != nil {
		return ""
	}
	// Scrub before truncating so secrets straddling the 2 KiB cutoff are still redacted.
	scrubbed := scrub.ScrubText(string(encoded))
	trimmed, _ := truncateUTF8(scrubbed, maxResultPreviewBytes)
	return trimmed
}
