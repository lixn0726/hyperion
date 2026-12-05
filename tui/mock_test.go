package tui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"hyperion/tui/internal/termui"
)

// mockTerminal implements termui.Terminal for deterministic, race-free TUI tests.
type mockTerminal struct {
	mu          sync.Mutex
	cols        int
	rows        int
	inCh        chan []byte
	pending     []byte
	out         bytes.Buffer
	resizeCh    chan struct{}
	enterCount  int
	restoreCnt  int
	closed      bool
	isTTY       bool
	writeNotify chan struct{}
}

func newMockTerminal(cols, rows int) *mockTerminal {
	return &mockTerminal{
		cols:        cols,
		rows:        rows,
		inCh:        make(chan []byte, 128),
		resizeCh:    make(chan struct{}, 8),
		isTTY:       true,
		writeNotify: make(chan struct{}, 1),
	}
}

func (m *mockTerminal) EnterRaw() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.enterCount++
	return nil
}

func (m *mockTerminal) Restore() error {
	m.mu.Lock()
	m.restoreCnt++
	alreadyClosed := m.closed
	m.closed = true
	m.mu.Unlock()
	if !alreadyClosed {
		close(m.inCh)
	}
	return nil
}

func (m *mockTerminal) Size() (int, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cols, m.rows
}

func (m *mockTerminal) SetSize(cols, rows int) {
	m.mu.Lock()
	m.cols = cols
	m.rows = rows
	m.mu.Unlock()
	select {
	case m.resizeCh <- struct{}{}:
	default:
	}
}

func (m *mockTerminal) Read(p []byte) (int, error) {
	m.mu.Lock()
	if len(m.pending) > 0 {
		n := copy(p, m.pending)
		m.pending = m.pending[n:]
		m.mu.Unlock()
		return n, nil
	}
	m.mu.Unlock()

	chunk, ok := <-m.inCh
	if !ok {
		return 0, io.EOF
	}
	n := copy(p, chunk)
	if n < len(chunk) {
		m.mu.Lock()
		m.pending = append(m.pending, chunk[n:]...)
		m.mu.Unlock()
	}
	return n, nil
}

func (m *mockTerminal) Write(p []byte) (int, error) {
	m.mu.Lock()
	n, err := m.out.Write(p)
	m.mu.Unlock()
	select {
	case m.writeNotify <- struct{}{}:
	default:
	}
	return n, err
}

func (m *mockTerminal) ResizeCh() <-chan struct{} {
	return m.resizeCh
}

func (m *mockTerminal) IsTTY() bool {
	return m.isTTY
}

func (m *mockTerminal) SendInput(s string) {
	m.inCh <- []byte(s)
}

func (m *mockTerminal) Output() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.out.String()
}

func (m *mockTerminal) StrippedOutput() string {
	return termui.StripANSI(m.Output())
}

func (m *mockTerminal) WaitForOutput(t *testing.T, substr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if strings.Contains(m.StrippedOutput(), substr) {
			return
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			t.Fatalf("timed out waiting for output containing %q; got:\n%s", substr, m.StrippedOutput())
		}
		select {
		case <-m.writeNotify:
		case <-time.After(min(rem, 15*time.Millisecond)):
		}
	}
}

func (m *mockTerminal) RestoreCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.restoreCnt
}

type submittedCall struct {
	Text string
	Mode SubmitMode
}

// mockBackend implements Backend with full thread-safety for race-checked tests.
type mockBackend struct {
	mu                sync.Mutex
	state             SessionState
	diagnostics       []Diagnostic
	history           []HistoryItem
	models            []ModelOption
	sessions          []SessionSummary
	sessionHist       map[string][]HistoryItem
	skills            []SkillInfo
	mcpServers        []MCPServerInfo
	subscribers       map[int]func(Event)
	nextSubID         int
	approvalCh        chan PendingApproval
	submits           []submittedCall
	abortCount        int
	compactCalls      []string
	compactFn         func(ctx context.Context, instructions string) error
	newSessCount      int
	switchedSess      []string
	submitErr         error
	emitSessionChange bool
}

func newMockBackend() *mockBackend {
	return &mockBackend{
		state: SessionState{
			SessionID:       "sess-1234567890",
			WorkDir:         "/tmp/project",
			GitBranch:       "main",
			Provider:        "magpie",
			Model:           "gpt-6.1",
			DisplayModel:    "gpt-6.1",
			ReasoningEffort: "high",
			ThinkingLevels:  []string{"off", "low", "medium", "high"},
			ContextWindow:   200000,
		},
		models: []ModelOption{
			{ID: "gpt-6.1", Provider: "magpie", DisplayName: "GPT 6.1", ContextWindow: 200000, ThinkingLevels: []string{"off", "low", "medium", "high"}, Current: true},
			{ID: "claude-4.5", Provider: "anthropic", DisplayName: "Claude 4.5", ContextWindow: 200000, ThinkingLevels: []string{"off", "medium", "high"}},
			{ID: "gemini-3", Provider: "google", DisplayName: "Gemini 3", ContextWindow: 1000000, ThinkingLevels: []string{"low", "high"}},
		},
		sessions: []SessionSummary{
			{SessionID: "sess-1234567890", UpdatedAt: "2026-11-30 12:00", Turns: 3, Preview: "current session", Current: true},
			{SessionID: "sess-abcdef9999", UpdatedAt: "2026-11-29 18:00", Turns: 7, Preview: "refactor renderer"},
		},
		sessionHist: map[string][]HistoryItem{
			"sess-abcdef9999": {
				{Role: "user", Text: "Old question"},
				{Role: "assistant", Thinking: "Old reasoning", Text: "Old answer"},
			},
		},
		skills: []SkillInfo{
			{Name: "code-review", Description: "Review branch diff", Source: "local", Path: "/skills/code-review"},
			{Name: "tdd", Description: "Test-driven loop", Source: "global", Path: "/skills/tdd"},
		},
		mcpServers: []MCPServerInfo{
			{Name: "github", Transport: "stdio", Endpoint: "gh-mcp", ToolCount: 2, Tools: []string{"list_prs", "get_issue"}},
		},
		subscribers: make(map[int]func(Event)),
		approvalCh:  make(chan PendingApproval, 16),
	}
}

func (b *mockBackend) State() SessionState {
	b.mu.Lock()
	defer b.mu.Unlock()
	cp := b.state
	cp.ThinkingLevels = append([]string(nil), b.state.ThinkingLevels...)
	cp.PendingSteering = append([]string(nil), b.state.PendingSteering...)
	cp.PendingFollowUp = append([]string(nil), b.state.PendingFollowUp...)
	return cp
}

func (b *mockBackend) Diagnostics() []Diagnostic {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]Diagnostic(nil), b.diagnostics...)
}

func (b *mockBackend) History() []HistoryItem {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]HistoryItem(nil), b.history...)
}

func (b *mockBackend) Subscribe(fn func(Event)) func() {
	b.mu.Lock()
	id := b.nextSubID
	b.nextSubID++
	b.subscribers[id] = fn
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		delete(b.subscribers, id)
		b.mu.Unlock()
	}
}

func (b *mockBackend) Emit(ev Event) {
	b.mu.Lock()
	subs := make([]func(Event), 0, len(b.subscribers))
	for _, fn := range b.subscribers {
		subs = append(subs, fn)
	}
	b.mu.Unlock()
	for _, fn := range subs {
		fn(ev)
	}
}

func (b *mockBackend) Submit(_ context.Context, text string, mode SubmitMode) (SubmitResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.submitErr != nil {
		return SubmitResult{}, b.submitErr
	}
	b.submits = append(b.submits, submittedCall{Text: text, Mode: mode})
	if b.state.Busy {
		if mode == SubmitFollowUp {
			b.state.PendingFollowUp = append(b.state.PendingFollowUp, text)
		} else {
			b.state.PendingSteering = append(b.state.PendingSteering, text)
		}
		return SubmitResult{Queued: true, TurnID: "turn-busy"}, nil
	}
	b.state.Busy = true
	return SubmitResult{Queued: false, TurnID: "turn-1"}, nil
}

func (b *mockBackend) Abort() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.abortCount++
	wasBusy := b.state.Busy
	b.state.Busy = false
	return wasBusy
}

func (b *mockBackend) ClearQueue() ([]string, []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st := append([]string(nil), b.state.PendingSteering...)
	fu := append([]string(nil), b.state.PendingFollowUp...)
	b.state.PendingSteering = nil
	b.state.PendingFollowUp = nil
	return st, fu
}

func (b *mockBackend) ListModels() []ModelOption {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]ModelOption, len(b.models))
	copy(out, b.models)
	return out
}

func (b *mockBackend) SwitchModel(_ context.Context, modelID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	found := false
	for i := range b.models {
		if b.models[i].ID == modelID {
			b.models[i].Current = true
			b.state.Model = b.models[i].ID
			b.state.Provider = b.models[i].Provider
			b.state.DisplayModel = b.models[i].DisplayName
			b.state.ContextWindow = b.models[i].ContextWindow
			b.state.ThinkingLevels = append([]string(nil), b.models[i].ThinkingLevels...)
			found = true
		} else {
			b.models[i].Current = false
		}
	}
	if !found {
		return errors.New("unknown model: " + modelID)
	}
	return nil
}

func (b *mockBackend) SetThinking(_ context.Context, level string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state.ReasoningEffort = level
	return nil
}

func (b *mockBackend) Compact(ctx context.Context, instructions string) error {
	b.mu.Lock()
	b.compactCalls = append(b.compactCalls, instructions)
	fn := b.compactFn
	b.mu.Unlock()
	if fn != nil {
		return fn(ctx, instructions)
	}
	b.Emit(Event{
		Kind:            EventCompaction,
		CompactedTokens: 12000,
		CompactionNote:  "Compacted context summary",
	})
	return nil
}

func (b *mockBackend) NewSession(_ context.Context) error {
	b.mu.Lock()
	b.newSessCount++
	b.state.SessionID = "sess-new00001"
	b.history = nil
	emit := b.emitSessionChange
	b.mu.Unlock()
	if emit {
		b.Emit(Event{Kind: EventSessionChange})
	}
	return nil
}

func (b *mockBackend) ListSessions(_ context.Context) ([]SessionSummary, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]SessionSummary, len(b.sessions))
	copy(out, b.sessions)
	return out, nil
}

func (b *mockBackend) SwitchSession(_ context.Context, sessionID string) error {
	b.mu.Lock()
	b.switchedSess = append(b.switchedSess, sessionID)
	b.state.SessionID = sessionID
	b.history = append([]HistoryItem(nil), b.sessionHist[sessionID]...)
	for i := range b.sessions {
		b.sessions[i].Current = b.sessions[i].SessionID == sessionID
	}
	emit := b.emitSessionChange
	b.mu.Unlock()
	if emit {
		b.Emit(Event{Kind: EventSessionChange})
	}
	return nil
}

func (b *mockBackend) ListSkills() []SkillInfo {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]SkillInfo(nil), b.skills...)
}

func (b *mockBackend) BuildSkillPrompt(name, extraArgs string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, s := range b.skills {
		if s.Name == name {
			if extraArgs != "" {
				return "[skill:" + name + "] " + extraArgs, nil
			}
			return "[skill:" + name + "]", nil
		}
	}
	return "", errors.New("unknown skill")
}

func (b *mockBackend) ListMCPServers() []MCPServerInfo {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]MCPServerInfo(nil), b.mcpServers...)
}

func (b *mockBackend) ApprovalRequests() <-chan PendingApproval {
	return b.approvalCh
}

func (b *mockBackend) Close(_ context.Context) error {
	return nil
}

func (b *mockBackend) Submits() []submittedCall {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]submittedCall(nil), b.submits...)
}

func (b *mockBackend) AbortCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.abortCount
}

// modeSwitchMockBackend extends mockBackend with ModeSwitchBackend for /mode and /sandbox tests.
type modeSwitchMockBackend struct {
	*mockBackend
	safetyModes     []ModeOption
	sandboxRuntimes []ModeOption
}

var _ ModeSwitchBackend = (*modeSwitchMockBackend)(nil)

func newModeSwitchMockBackend() *modeSwitchMockBackend {
	base := newMockBackend()
	base.state.SafetyMode = "auto"
	base.state.SandboxRuntime = "bun"
	return &modeSwitchMockBackend{
		mockBackend: base,
		safetyModes: []ModeOption{
			{ID: "readonly", Title: "Read-Only", Description: "Inspect only. No file writes or mutating tools."},
			{ID: "request", Title: "Request", Description: "Every code run, file edit, and mutating action requires approval."},
			{ID: "auto", Title: "Auto", Description: "OS-sandboxed to workspace. Ask before sensitive host actions.", Current: true},
			{ID: "turbo", Title: "Turbo", Description: "Unrestricted local execution. Auto-approve all operations."},
		},
		sandboxRuntimes: []ModeOption{
			{ID: "bun", Title: "Bun", Description: "Local TypeScript runtime with workspace files and shell.", Current: true},
			{ID: "quickjs", Title: "QuickJS", Description: "Isolated in-process JS runtime (HostBridge only, no local FS or shell)."},
		},
	}
}

func (b *modeSwitchMockBackend) ListSafetyModes() []ModeOption {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]ModeOption, len(b.safetyModes))
	copy(out, b.safetyModes)
	return out
}

func (b *modeSwitchMockBackend) SetSafetyMode(_ context.Context, mode string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	normalized := strings.ToLower(strings.TrimSpace(mode))
	found := false
	for i := range b.safetyModes {
		if b.safetyModes[i].ID == normalized {
			found = true
			break
		}
	}
	if !found {
		return errors.New("unknown safety mode: " + mode)
	}
	for i := range b.safetyModes {
		b.safetyModes[i].Current = b.safetyModes[i].ID == normalized
	}
	b.state.SafetyMode = normalized
	b.state.ReadOnly = normalized == "readonly"
	return nil
}

func (b *modeSwitchMockBackend) ListSandboxRuntimes() []ModeOption {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]ModeOption, len(b.sandboxRuntimes))
	copy(out, b.sandboxRuntimes)
	return out
}

func (b *modeSwitchMockBackend) SetSandboxRuntime(_ context.Context, runtime string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	normalized := strings.ToLower(strings.TrimSpace(runtime))
	found := false
	for i := range b.sandboxRuntimes {
		if b.sandboxRuntimes[i].ID == normalized {
			found = true
			break
		}
	}
	if !found {
		return errors.New("unknown sandbox runtime: " + runtime)
	}
	for i := range b.sandboxRuntimes {
		b.sandboxRuntimes[i].Current = b.sandboxRuntimes[i].ID == normalized
	}
	b.state.SandboxRuntime = normalized
	return nil
}
