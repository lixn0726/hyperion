package hyperion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hyperion/model"
)

type blockingModel struct {
	provider  string
	onStream  func(ctx context.Context, req model.Request, onEvent func(model.StreamEvent)) (model.Response, error)
	callCount atomic.Int32
}

func (m *blockingModel) Provider() string {
	if m.provider != "" {
		return m.provider
	}
	return "blocking-model"
}

func (m *blockingModel) Stream(ctx context.Context, req model.Request, onEvent func(model.StreamEvent)) (model.Response, error) {
	m.callCount.Add(1)
	return m.onStream(ctx, req, onEvent)
}

type blockingSandbox struct {
	spec   SandboxSpec
	onExec func(ctx context.Context, req ExecRequest, onChunk func(StreamChunk)) (ExecResult, error)
}

func (s *blockingSandbox) Spec() SandboxSpec { return s.spec }
func (s *blockingSandbox) Exec(ctx context.Context, req ExecRequest, onChunk func(StreamChunk)) (ExecResult, error) {
	return s.onExec(ctx, req, onChunk)
}
func (s *blockingSandbox) Close(context.Context) error { return nil }

type kernelTestExtension struct {
	name          string
	tools         []model.ToolDef
	sessionEnv    string
	beforeTurnFn  func(ctx context.Context, turn int, prompt *string) error
	afterTurnFn   func(ctx context.Context, res TurnResult, turnErr error)
	beforeToolFn  func(ctx context.Context, turn, step int, call *model.Block) (*model.Block, error)
	afterToolFn   func(ctx context.Context, turn, step int, call model.Block, result *model.Block)
	executeToolFn func(ctx context.Context, call model.Block) (model.Block, error)
	closeFn       func(ctx context.Context) error
}

func (e *kernelTestExtension) Name() string                { return e.name }
func (e *kernelTestExtension) Tools() []model.ToolDef      { return e.tools }
func (e *kernelTestExtension) SystemPromptSection() string { return "" }
func (e *kernelTestExtension) SessionEnvSection(string) string {
	return e.sessionEnv
}
func (e *kernelTestExtension) BeforeModelCall(context.Context, *OutboundCall) error { return nil }
func (e *kernelTestExtension) AfterModelCall(context.Context, model.Response, time.Time) error {
	return nil
}
func (e *kernelTestExtension) Close(ctx context.Context) error {
	if e.closeFn != nil {
		return e.closeFn(ctx)
	}
	return nil
}
func (e *kernelTestExtension) BeforeTurn(ctx context.Context, turn int, prompt *string) error {
	if e.beforeTurnFn != nil {
		return e.beforeTurnFn(ctx, turn, prompt)
	}
	return nil
}
func (e *kernelTestExtension) AfterTurn(ctx context.Context, res TurnResult, turnErr error) {
	if e.afterTurnFn != nil {
		e.afterTurnFn(ctx, res, turnErr)
	}
}
func (e *kernelTestExtension) BeforeToolCall(ctx context.Context, turn, step int, call *model.Block) (*model.Block, error) {
	if e.beforeToolFn != nil {
		return e.beforeToolFn(ctx, turn, step, call)
	}
	return nil, nil
}
func (e *kernelTestExtension) AfterToolCall(ctx context.Context, turn, step int, call model.Block, result *model.Block) {
	if e.afterToolFn != nil {
		e.afterToolFn(ctx, turn, step, call, result)
	}
}
func (e *kernelTestExtension) ExecuteTool(ctx context.Context, call model.Block) (model.Block, error) {
	if e.executeToolFn != nil {
		return e.executeToolFn(ctx, call)
	}
	return model.Block{}, nil
}

func TestScrubExports(t *testing.T) {
	RegisterScrubPattern(nil, "[IGNORED]")
	RegisterScrubPattern(regexp.MustCompile(`hyperion_custom_secret_[0-9a-zA-Z]{6,}`), "[CUSTOM_REDACTED]")

	got := ScrubText("auth=Bearer secret_token_123 key=sk-ant-abcdef123456 custom=hyperion_custom_secret_xyz987")
	for _, leaked := range []string{"secret_token_123", "sk-ant-abcdef123456", "hyperion_custom_secret_xyz987"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("ScrubText leaked %q in %q", leaked, got)
		}
	}
	if !strings.Contains(got, "Bearer [REDACTED]") || !strings.Contains(got, "[CUSTOM_REDACTED]") {
		t.Fatalf("unexpected ScrubText output: %q", got)
	}

	env := ScrubChildEnv(
		[]string{
			"PATH=/usr/bin",
			"HOME=/tmp/home",
			"OPENAI_API_KEY=sk-secret123",
			"AWS_SECRET_ACCESS_KEY=aws-secret",
			"MY_CUSTOM_TOKEN=tok-123",
		},
		[]string{"PATH=/custom/bin", "HYPERION_BRIDGE_ADDR=http://127.0.0.1:9999"},
	)
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "PATH=/custom/bin") || !strings.Contains(joined, "HOME=/tmp/home") || !strings.Contains(joined, "HYPERION_BRIDGE_ADDR=http://127.0.0.1:9999") {
		t.Fatalf("ScrubChildEnv missing expected entries: %v", env)
	}
	for _, denied := range []string{"OPENAI_API_KEY", "AWS_SECRET_ACCESS_KEY", "MY_CUSTOM_TOKEN"} {
		if strings.Contains(joined, denied) {
			t.Fatalf("ScrubChildEnv leaked %q: %v", denied, env)
		}
	}
}

func TestSessionAccessorsObserversAndOnCloseLIFO(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceDir := t.TempDir()

	var (
		closeMu    sync.Mutex
		closeOrder []string
	)
	recordClose := func(step string) {
		closeMu.Lock()
		closeOrder = append(closeOrder, step)
		closeMu.Unlock()
	}

	var (
		obsMu       sync.Mutex
		cfgObserved []string
		dynObserved []string
	)

	ext1 := &kernelTestExtension{
		name:       "ext-1",
		sessionEnv: "custom_env_section: alpha",
		closeFn: func(context.Context) error {
			recordClose("ext-1")
			return nil
		},
	}
	ext2 := &kernelTestExtension{
		name: "ext-2",
		closeFn: func(context.Context) error {
			recordClose("ext-2")
			return nil
		},
	}

	sb := &fakeSandbox{
		spec: SandboxSpec{Name: "fake-sb", Language: "typescript", Filesystem: FilesystemWorkspaceRW},
	}
	cm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				if req.ReasoningEffort != "high" {
					t.Errorf("expected ReasoningEffort=high, got %q", req.ReasoningEffort)
				}
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Ack"}},
					},
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 20, OutputTokens: 5},
				}, nil, nil
			},
		},
	}

	var sess *Session
	errHookA := errors.New("hook-a-error")
	sess, err := NewSession(cm, sb, Config{
		Model:           "claude-kernel-test",
		ReasoningEffort: "low",
		WorkDir:         workDir,
		TraceDir:        traceDir,
		ReadOnly:        true,
		Extensions:      []Extension{ext1, ext2},
		OnSandboxClose: []SandboxCloseHook{
			func(context.Context, SandboxCloseEvent) error {
				recordClose("sandbox-hook")
				return nil
			},
		},
		TraceObservers: []TraceObserver{
			func(obs TraceObservation) {
				obsMu.Lock()
				cfgObserved = append(cfgObserved, obs.EventType)
				obsMu.Unlock()
			},
		},
		OnClose: []CloseHook{
			func(context.Context) error {
				recordClose("on-close-1")
				// Trace file must still be open before trace.Close runs.
				if sess.trace.Dir() == "" {
					return errors.New("trace unexpectedly empty")
				}
				return errHookA
			},
			func(context.Context) error {
				recordClose("on-close-2")
				// Verify TraceWriter has not been closed yet by writing a benign model_change.
				if tw, ok := sess.trace.(*TraceWriter); ok {
					tw.mu.Lock()
					closed := tw.closed
					tw.mu.Unlock()
					if closed {
						return errors.New("trace writer already closed during OnClose")
					}
				}
				return nil
			},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	if sess.Provider() != "anthropic" || sess.Stats().Provider != "anthropic" {
		t.Fatalf("Provider mismatch: method=%q stats=%q", sess.Provider(), sess.Stats().Provider)
	}
	if sess.IsBusy() || sess.IsClosed() || !sess.IsReadOnly() || sess.ActiveTurnID() != "" {
		t.Fatalf("unexpected initial state: busy=%v closed=%v ro=%v activeTurn=%q",
			sess.IsBusy(), sess.IsClosed(), sess.IsReadOnly(), sess.ActiveTurnID())
	}

	envBlock := sess.EffectiveSessionEnv()
	if !strings.Contains(envBlock, "sandbox_filesystem: workspace-ro") || !strings.Contains(envBlock, "custom_env_section: alpha") {
		t.Fatalf("unexpected EffectiveSessionEnv:\n%s", envBlock)
	}

	unsub := sess.AddTraceObserver(func(obs TraceObservation) {
		obsMu.Lock()
		dynObserved = append(dynObserved, obs.EventType)
		obsMu.Unlock()
	})
	if err := sess.SetReasoningEffort("high"); err != nil {
		t.Fatalf("SetReasoningEffort: %v", err)
	}
	if sess.Stats().ReasoningEffort != "high" || sess.Stats().Model != "claude-kernel-test" || sess.Provider() != "anthropic" {
		t.Fatalf("unexpected stats after SetReasoningEffort: %+v", sess.Stats())
	}

	unsub()
	unsub() // idempotent

	res, err := sess.RunTurn(ctx, "hello kernel", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.TurnID != "t1" || res.Outcome != TurnCompleted {
		t.Fatalf("unexpected TurnResult: %+v", res)
	}

	// Verify Messages() returns a deep clone isolated from internal state.
	msgs := sess.Messages()
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(msgs))
	}
	msgs[0].Msg.Blocks[0].Text = "MUTATED"
	msgsAgain := sess.Messages()
	if strings.Contains(msgsAgain[0].Msg.Blocks[0].Text, "MUTATED") {
		t.Fatalf("Messages() returned aliased state")
	}

	obsMu.Lock()
	gotCfgObs := slices.Clone(cfgObserved)
	gotDynObs := slices.Clone(dynObserved)
	obsMu.Unlock()
	if !slices.Contains(gotCfgObs, "model_change") || !slices.Contains(gotCfgObs, "user_message") || !slices.Contains(gotCfgObs, "turn_summary") {
		t.Fatalf("Config.TraceObservers missed expected events: %v", gotCfgObs)
	}
	if !slices.Equal(gotDynObs, []string{"model_change"}) {
		t.Fatalf("dynamic observer after unsubscribe should only see model_change, got %v", gotDynObs)
	}

	closeErr := sess.Close(ctx)
	if !errors.Is(closeErr, errHookA) {
		t.Fatalf("expected Close to join OnClose error, got %v", closeErr)
	}
	if !sess.IsClosed() || sess.IsBusy() {
		t.Fatalf("expected closed=true busy=false after Close")
	}
	if err := sess.SetReasoningEffort("medium"); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("expected ErrSessionClosed after Close, got %v", err)
	}

	wantOrder := []string{"ext-2", "ext-1", "sandbox-hook", "on-close-2", "on-close-1"}
	if !slices.Equal(closeOrder, wantOrder) {
		t.Fatalf("teardown order = %v, want %v", closeOrder, wantOrder)
	}
	if tw, ok := sess.trace.(*TraceWriter); ok {
		tw.mu.Lock()
		closed := tw.closed
		tw.mu.Unlock()
		if !closed {
			t.Fatalf("expected TraceWriter to be closed after Session.Close")
		}
	}

	// Verify ResumeSession registers Config.TraceObservers before emitting initial model_change.
	var resumeObs []string
	resumed, err := ResumeSession(&fakeModel{provider: "openai"}, sb, Config{
		Model:           "gpt-resumed",
		ReasoningEffort: "medium",
		TraceDir:        traceDir,
		TraceObservers: []TraceObserver{
			func(obs TraceObservation) {
				resumeObs = append(resumeObs, obs.EventType)
			},
		},
	}, sess.SessionID())
	if err != nil {
		t.Fatalf("ResumeSession: %v", err)
	}
	defer func() { _ = resumed.Close(ctx) }()
	if !slices.Contains(resumeObs, "model_change") {
		t.Fatalf("expected ResumeSession TraceObservers to receive initial model_change, got %v", resumeObs)
	}

	// No-trace session AddTraceObserver is a safe no-op.
	inMem, err := NewSession(&fakeModel{provider: "openai"}, sb, Config{Model: "m1"})
	if err != nil {
		t.Fatalf("NewSession in-memory: %v", err)
	}
	defer func() { _ = inMem.Close(ctx) }()
	noopUnsub := inMem.AddTraceObserver(func(TraceObservation) {})
	noopUnsub()
}

func TestClearQueueAtomicAndConcurrent(t *testing.T) {
	sess, err := NewSession(&fakeModel{}, &fakeSandbox{}, Config{Model: "m1"})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	if st, fu := sess.ClearQueue(); st != nil || fu != nil {
		t.Fatalf("expected nil, nil on empty queue, got %v, %v", st, fu)
	}
	if err := sess.Steer("steer 1"); err != nil {
		t.Fatal(err)
	}
	if err := sess.Steer("steer 2"); err != nil {
		t.Fatal(err)
	}
	if err := sess.FollowUp("follow 1"); err != nil {
		t.Fatal(err)
	}
	if err := sess.FollowUp("follow 2"); err != nil {
		t.Fatal(err)
	}

	st, fu := sess.ClearQueue()
	if !slices.Equal(st, []string{"steer 1", "steer 2"}) || !slices.Equal(fu, []string{"follow 1", "follow 2"}) {
		t.Fatalf("unexpected cleared queues: st=%v fu=%v", st, fu)
	}
	if sess.PendingSteering() != 0 || sess.PendingFollowUp() != 0 {
		t.Fatalf("expected empty queues after ClearQueue, got st=%d fu=%d", sess.PendingSteering(), sess.PendingFollowUp())
	}
	if st2, fu2 := sess.ClearQueue(); st2 != nil || fu2 != nil {
		t.Fatalf("expected nil, nil on second ClearQueue, got %v, %v", st2, fu2)
	}

	// Concurrent stress for race detector.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := range 25 {
				_ = sess.Steer(fmt.Sprintf("s-%d-%d", id, j))
				_ = sess.FollowUp(fmt.Sprintf("f-%d-%d", id, j))
				if j%5 == 0 {
					_, _ = sess.ClearQueue()
				}
			}
		}(i)
	}
	wg.Wait()
	_, _ = sess.ClearQueue()
}

func TestTurnAndToolLifecycleEvents(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "target.txt"), []byte("hello world\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	const secretToken = "sk-ant-toolsecret1234567890"
	var afterTurnSeen []TurnResult
	ext := &kernelTestExtension{
		name: "tool-event-ext",
		tools: []model.ToolDef{{
			Name:        "custom_tool",
			Description: "Custom test tool",
			Parameters:  map[string]any{"type": "object"},
		}},
		beforeTurnFn: func(_ context.Context, _ int, prompt *string) error {
			if *prompt == "reject-me" {
				return errors.New("rejected by hook")
			}
			return nil
		},
		afterTurnFn: func(_ context.Context, res TurnResult, _ error) {
			afterTurnSeen = append(afterTurnSeen, res)
		},
		beforeToolFn: func(_ context.Context, _, _ int, call *model.Block) (*model.Block, error) {
			if call.ID == "call_short" {
				return &model.Block{
					Kind:      model.BlockToolResult,
					ToolUseID: call.ID,
					Text:      "short-circuit secret=" + secretToken,
					IsError:   false,
				}, nil
			}
			if call.ID == "call_hook_err" {
				return nil, errors.New("blocked token=" + secretToken)
			}
			return nil, nil
		},
		executeToolFn: func(_ context.Context, call model.Block) (model.Block, error) {
			return model.Block{
				Kind:      model.BlockToolResult,
				ToolUseID: call.ID,
				Text:      "ext-ok token=" + secretToken,
			}, nil
		},
	}

	runCodePayload, _ := json.Marshal(runCodeArgs{
		Intent: "Run probe with secret",
		Code:   `console.log("token=` + secretToken + `");`,
	})
	editPayload, _ := json.Marshal(map[string]any{
		"intent": "Edit target file",
		"path":   "target.txt",
		"edits":  []FileTextEdit{{OldText: "hello world", NewText: "hello hyperion"}},
	})
	searchPayload, _ := json.Marshal(searchHistoryArgs{Intent: "Search history", Query: "hello"})

	sb := &fakeSandbox{
		spec: SandboxSpec{Name: "fake-sb", Language: "typescript", Filesystem: FilesystemWorkspaceRW},
		results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
			func(req ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{
					Stdout:   "probe ok " + secretToken + "\n",
					ExitCode: 0,
					Duration: 15 * time.Millisecond,
				}, []StreamChunk{{Stream: "stdout", Text: "probe ok\n"}}, nil
			},
		},
	}

	cm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			// Turn 1 step 1: invoke run_code, edit_file, search_history, custom_tool, short-circuit, hook error
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{Kind: model.BlockToolCall, ID: "call_run", Name: runCodeToolName, Input: runCodePayload},
							{Kind: model.BlockToolCall, ID: "call_edit", Name: editFileToolName, Input: editPayload},
							{Kind: model.BlockToolCall, ID: "call_search", Name: searchHistoryToolName, Input: searchPayload},
							{Kind: model.BlockToolCall, ID: "call_ext", Name: "custom_tool", Input: json.RawMessage(`{"intent":"Run custom tool","secret":"` + secretToken + `"}`)},
							{Kind: model.BlockToolCall, ID: "call_short", Name: "custom_tool", Input: json.RawMessage(`{"mode":"cached"}`)},
							{Kind: model.BlockToolCall, ID: "call_hook_err", Name: "custom_tool", Input: json.RawMessage(`{invalid-json ` + secretToken)},
						},
					},
					StopReason: "tool_use",
					Usage:      model.Usage{InputTokens: 100, OutputTokens: 40},
				}, nil, nil
			},
			// Turn 1 step 2: final answer
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "All tools finished."}},
					},
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 120, OutputTokens: 20},
				}, []model.StreamEvent{{Kind: model.StreamTextDelta, Text: "All tools finished."}}, nil
			},
			// Turn 2: model error carrying secret
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{}, nil, errors.New("upstream failed with " + secretToken)
			},
		},
	}

	sess, err := NewSession(cm, sb, Config{
		Model:      "claude-events",
		WorkDir:    workDir,
		TraceDir:   traceDir,
		Extensions: []Extension{ext},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	// Preflight rejection must emit zero events and leave ActiveTurnID empty.
	var preflightEvents []Event
	if _, err := sess.RunTurn(ctx, "reject-me", func(ev Event) { preflightEvents = append(preflightEvents, ev) }); err == nil {
		t.Fatalf("expected BeforeTurn rejection error")
	}
	if len(preflightEvents) != 0 || sess.TurnCount() != 0 || sess.ActiveTurnID() != "" {
		t.Fatalf("preflight failure leaked state: events=%d turns=%d active=%q", len(preflightEvents), sess.TurnCount(), sess.ActiveTurnID())
	}

	// Turn 1: full success with all tool types.
	var events []Event
	res1, err := sess.RunTurn(ctx, "run everything", func(ev Event) {
		events = append(events, ev)
		if ev.TurnID != "t1" {
			t.Errorf("event %s missing TurnID=t1: %+v", ev.Kind, ev)
		}
	})
	if err != nil {
		t.Fatalf("RunTurn 1: %v", err)
	}
	if res1.Turn != 1 || res1.TurnID != "t1" || res1.Outcome != TurnCompleted || res1.StopReason != "end_turn" || res1.Reply != "All tools finished." {
		t.Fatalf("unexpected TurnResult 1: %+v", res1)
	}
	if len(events) < 2 || events[0].Kind != EventTurnStart || events[len(events)-1].Kind != EventTurnEnd {
		t.Fatalf("expected EventTurnStart first and EventTurnEnd last, got first=%v last=%v", events[0].Kind, events[len(events)-1].Kind)
	}
	if events[0].Prompt != "run everything" {
		t.Fatalf("EventTurnStart.Prompt = %q", events[0].Prompt)
	}
	turnEnd := events[len(events)-1]
	if turnEnd.Outcome != TurnCompleted || turnEnd.StopReason != "end_turn" || turnEnd.Reply != "All tools finished." || turnEnd.Error != "" || turnEnd.Step != res1.Steps || turnEnd.TurnUsage != res1.Usage {
		t.Fatalf("unexpected EventTurnEnd: %+v", turnEnd)
	}

	// Verify 1:1 EventToolStart -> EventToolEnd pairing, scrubbing, and nested EventStep* ToolCallID.
	toolStarts := make(map[string]Event)
	toolEnds := make(map[string]Event)
	stepCallIDs := make(map[EventKind]string)
	for _, ev := range events {
		switch ev.Kind {
		case EventToolStart:
			toolStarts[ev.ToolCallID] = ev
			if strings.Contains(string(ev.ToolInput), secretToken) {
				t.Fatalf("EventToolStart leaked secret for %s: %s", ev.ToolCallID, string(ev.ToolInput))
			}
			if len(ev.ToolInput) > 0 && !json.Valid(ev.ToolInput) {
				t.Fatalf("EventToolStart ToolInput is not valid JSON for %s: %s", ev.ToolCallID, string(ev.ToolInput))
			}
		case EventToolEnd:
			toolEnds[ev.ToolCallID] = ev
			if strings.Contains(ev.ToolOutput, secretToken) {
				t.Fatalf("EventToolEnd leaked secret for %s: %s", ev.ToolCallID, ev.ToolOutput)
			}
			if ev.DurationMS < 0 {
				t.Fatalf("negative DurationMS for %s: %d", ev.ToolCallID, ev.DurationMS)
			}
		case EventStepStart, EventStepChunk, EventStepEnd:
			stepCallIDs[ev.Kind] = ev.ToolCallID
		}
	}

	wantToolNames := map[string]string{
		"call_run":      runCodeToolName,
		"call_edit":     editFileToolName,
		"call_search":   searchHistoryToolName,
		"call_ext":      "custom_tool",
		"call_short":    "custom_tool",
		"call_hook_err": "custom_tool",
	}
	for id, wantName := range wantToolNames {
		st, okStart := toolStarts[id]
		en, okEnd := toolEnds[id]
		if !okStart || !okEnd {
			t.Fatalf("missing start/end for %s: start=%v end=%v", id, okStart, okEnd)
		}
		if st.ToolName != wantName || en.ToolName != wantName {
			t.Fatalf("tool name mismatch for %s: start=%q end=%q want=%q", id, st.ToolName, en.ToolName, wantName)
		}
	}
	if toolEnds["call_short"].ToolError || !strings.Contains(toolEnds["call_short"].ToolOutput, "short-circuit secret=[REDACTED]") {
		t.Fatalf("unexpected short-circuit tool_end: %+v", toolEnds["call_short"])
	}
	if !toolEnds["call_hook_err"].ToolError || !strings.Contains(toolEnds["call_hook_err"].ToolOutput, "blocked token=[REDACTED]") {
		t.Fatalf("unexpected hook-error tool_end: %+v", toolEnds["call_hook_err"])
	}
	for _, kind := range []EventKind{EventStepStart, EventStepChunk, EventStepEnd} {
		if stepCallIDs[kind] != "call_run" {
			t.Fatalf("expected %s ToolCallID=call_run, got %q", kind, stepCallIDs[kind])
		}
	}

	// Turn 2: failed turn emits scrubbed EventTurnEnd with TurnFailed.
	var failEvents []Event
	res2, err2 := sess.RunTurn(ctx, "trigger fail", func(ev Event) { failEvents = append(failEvents, ev) })
	if err2 == nil {
		t.Fatalf("expected Turn 2 error")
	}
	if res2.Turn != 2 || res2.TurnID != "t2" || res2.Outcome != TurnFailed {
		t.Fatalf("unexpected failed TurnResult: %+v", res2)
	}
	if len(failEvents) != 2 || failEvents[0].Kind != EventTurnStart || failEvents[1].Kind != EventTurnEnd {
		t.Fatalf("expected [turn_start, turn_end] on immediate model failure, got %+v", failEvents)
	}
	if failEvents[1].Outcome != TurnFailed || strings.Contains(failEvents[1].Error, secretToken) || !strings.Contains(failEvents[1].Error, "[REDACTED]") {
		t.Fatalf("unexpected failed EventTurnEnd: %+v", failEvents[1])
	}
	if len(afterTurnSeen) != 2 || afterTurnSeen[0].Outcome != TurnCompleted || afterTurnSeen[1].Outcome != TurnFailed {
		t.Fatalf("AfterTurn did not receive expected TurnOutcomes: %+v", afterTurnSeen)
	}
}

func TestSessionAbortRunTurnAndCompact(t *testing.T) {
	ctx := context.Background()

	// 1) Abort during blocking model stream in RunTurn.
	streamStarted := make(chan struct{})
	bm := &blockingModel{
		provider: "anthropic",
		onStream: func(callCtx context.Context, _ model.Request, _ func(model.StreamEvent)) (model.Response, error) {
			close(streamStarted)
			<-callCtx.Done()
			return model.Response{}, callCtx.Err()
		},
	}
	sess, err := NewSession(bm, &fakeSandbox{}, Config{Model: "claude-abort"})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	if sess.Abort() {
		t.Fatalf("Abort on idle session must return false")
	}

	var (
		evMu   sync.Mutex
		events []Event
	)
	type turnOut struct {
		res TurnResult
		err error
	}
	done := make(chan turnOut, 1)
	go func() {
		res, turnErr := sess.RunTurn(ctx, "long stream", func(ev Event) {
			evMu.Lock()
			events = append(events, ev)
			evMu.Unlock()
		})
		done <- turnOut{res: res, err: turnErr}
	}()

	<-streamStarted
	if !sess.IsBusy() || sess.ActiveTurnID() != "t1" {
		t.Fatalf("expected busy=true activeTurnID=t1, got busy=%v active=%q", sess.IsBusy(), sess.ActiveTurnID())
	}
	if err := sess.SetReasoningEffort("high"); !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("expected ErrSessionBusy from SetReasoningEffort during active turn, got %v", err)
	}
	if !sess.Abort() {
		t.Fatalf("first Abort during active RunTurn should return true")
	}
	if sess.Abort() {
		t.Fatalf("second Abort during same RunTurn should be idempotent and return false")
	}

	out := <-done
	if !errors.Is(out.err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", out.err)
	}
	if out.res.TurnID != "t1" || out.res.Outcome != TurnCanceled {
		t.Fatalf("unexpected aborted TurnResult: %+v", out.res)
	}
	if sess.IsBusy() || sess.ActiveTurnID() != "" || sess.Abort() {
		t.Fatalf("expected clean idle state after abort")
	}
	evMu.Lock()
	lastEv := events[len(events)-1]
	evMu.Unlock()
	if lastEv.Kind != EventTurnEnd || lastEv.Outcome != TurnCanceled || lastEv.TurnID != "t1" || lastEv.Error == "" {
		t.Fatalf("unexpected EventTurnEnd after abort: %+v", lastEv)
	}

	// 2) Abort mid-tool execution still pairs EventToolStart with EventToolEnd.
	toolStarted := make(chan struct{})
	runArgs, _ := json.Marshal(runCodeArgs{Intent: "Wait forever", Code: "await new Promise(() => {})"})
	cmTool := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{{
							Kind:  model.BlockToolCall,
							ID:    "call_abort_tool",
							Name:  runCodeToolName,
							Input: runArgs,
						}},
					},
					StopReason: "tool_use",
				}, nil, nil
			},
		},
	}
	sbTool := &blockingSandbox{
		spec: SandboxSpec{Name: "blocking-sb", Language: "typescript"},
		onExec: func(execCtx context.Context, _ ExecRequest, _ func(StreamChunk)) (ExecResult, error) {
			close(toolStarted)
			<-execCtx.Done()
			return ExecResult{}, execCtx.Err()
		},
	}
	sessTool, err := NewSession(cmTool, sbTool, Config{Model: "claude-tool-abort"})
	if err != nil {
		t.Fatalf("NewSession tool abort: %v", err)
	}
	defer func() { _ = sessTool.Close(ctx) }()

	var toolEvMu sync.Mutex
	var toolEvs []Event
	toolDone := make(chan turnOut, 1)
	go func() {
		res, turnErr := sessTool.RunTurn(ctx, "run blocking tool", func(ev Event) {
			toolEvMu.Lock()
			toolEvs = append(toolEvs, ev)
			toolEvMu.Unlock()
		})
		toolDone <- turnOut{res: res, err: turnErr}
	}()

	<-toolStarted
	if !sessTool.Abort() {
		t.Fatalf("expected Abort mid-tool to return true")
	}
	toolRes := <-toolDone
	if !errors.Is(toolRes.err, context.Canceled) || toolRes.res.Outcome != TurnCanceled {
		t.Fatalf("unexpected tool abort result: %+v err=%v", toolRes.res, toolRes.err)
	}
	toolEvMu.Lock()
	var sawToolStart, sawToolEnd, sawTurnEnd bool
	for _, ev := range toolEvs {
		switch ev.Kind {
		case EventToolStart:
			if ev.ToolCallID == "call_abort_tool" {
				sawToolStart = true
			}
		case EventToolEnd:
			if ev.ToolCallID == "call_abort_tool" && ev.ToolError {
				sawToolEnd = true
			}
		case EventTurnEnd:
			if ev.Outcome == TurnCanceled {
				sawTurnEnd = true
			}
		}
	}
	toolEvMu.Unlock()
	if !sawToolStart || !sawToolEnd || !sawTurnEnd {
		t.Fatalf("aborted tool turn missing events: toolStart=%v toolEnd=%v turnEnd=%v", sawToolStart, sawToolEnd, sawTurnEnd)
	}

	// 3) Abort during CompactWithInstructions.
	compactStarted := make(chan struct{})
	summaryClient := &blockingModel{
		provider: "anthropic",
		onStream: func(sumCtx context.Context, _ model.Request, _ func(model.StreamEvent)) (model.Response, error) {
			close(compactStarted)
			<-sumCtx.Done()
			return model.Response{}, sumCtx.Err()
		},
	}
	mainModel := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "Turn 1 reply"}}},
					StopReason: "end_turn",
				}, nil, nil
			},
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "Turn 2 reply"}}},
					StopReason: "end_turn",
				}, nil, nil
			},
		},
	}
	sessCompact, err := NewSession(mainModel, &fakeSandbox{}, Config{
		Model: "claude-compact-abort",
		Context: ContextPolicy{
			DisableAutoCompact:  true,
			ProtectedTailTokens: 1,
			SummaryClient:       summaryClient,
		},
	})
	if err != nil {
		t.Fatalf("NewSession compact abort: %v", err)
	}
	defer func() { _ = sessCompact.Close(ctx) }()

	if _, err := sessCompact.RunTurn(ctx, "First prompt for compaction", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := sessCompact.RunTurn(ctx, "Second prompt for compaction", nil); err != nil {
		t.Fatal(err)
	}

	compactErrCh := make(chan error, 1)
	go func() {
		_, cErr := sessCompact.CompactWithInstructions(ctx, "Preserve SQL schema details")
		compactErrCh <- cErr
	}()
	<-compactStarted
	if !sessCompact.Abort() {
		t.Fatalf("expected Abort during CompactWithInstructions to return true")
	}
	if cErr := <-compactErrCh; !errors.Is(cErr, context.Canceled) {
		t.Fatalf("expected context.Canceled from aborted compaction, got %v", cErr)
	}
	if sessCompact.IsBusy() {
		t.Fatalf("session remained busy after aborted compaction")
	}
}

func TestCompactWithInstructionsThreadsSummarizerPrompt(t *testing.T) {
	ctx := context.Background()
	var (
		sumMu      sync.Mutex
		sumPrompts []string
	)
	summaryModel := &blockingModel{
		provider: "anthropic",
		onStream: func(_ context.Context, req model.Request, _ func(model.StreamEvent)) (model.Response, error) {
			sumMu.Lock()
			sumPrompts = append(sumPrompts, extractText(req.Messages[0]))
			sumMu.Unlock()
			return model.Response{
				Message: model.Message{
					Role: model.RoleAssistant,
					Blocks: []model.Block{{
						Kind: model.BlockText,
						Text: `{"importance":80,"p1":"## Goals\nKeep SQL invariants","p2":"Keep SQL invariants","p3":"SQL invariants preserved.","p4":"SQL schema invariants"}`,
					}},
				},
				StopReason: "end_turn",
				Usage:      model.Usage{InputTokens: 50, OutputTokens: 30},
			}, nil
		},
	}
	mainModel := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{Message: model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "R1"}}}, StopReason: "end_turn"}, nil, nil
			},
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{Message: model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "R2"}}}, StopReason: "end_turn"}, nil, nil
			},
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{Message: model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "R3"}}}, StopReason: "end_turn"}, nil, nil
			},
		},
	}

	sess, err := NewSession(mainModel, &fakeSandbox{}, Config{
		Model: "claude-compact-inst",
		Context: ContextPolicy{
			DisableAutoCompact:  true,
			ProtectedTailTokens: 1,
			SummaryClient:       summaryModel,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	if _, err := sess.RunTurn(ctx, "Turn one prompt", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.RunTurn(ctx, "Turn two prompt", nil); err != nil {
		t.Fatal(err)
	}

	res1, err := sess.CompactWithInstructions(ctx, "Focus strictly on migration rollback steps.")
	if err != nil {
		t.Fatalf("CompactWithInstructions: %v", err)
	}
	if !res1.Performed || res1.Kind != PassHardFold {
		t.Fatalf("expected performed hard fold, got %+v", res1)
	}

	// Second compaction without custom instructions via Compact(ctx) omits <compaction_instructions>.
	if _, err := sess.RunTurn(ctx, "Turn three prompt", nil); err != nil {
		t.Fatal(err)
	}
	res2, err := sess.Compact(ctx)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if !res2.Performed {
		t.Fatalf("expected second compaction to perform, got %+v", res2)
	}

	sumMu.Lock()
	defer sumMu.Unlock()
	if len(sumPrompts) != 2 {
		t.Fatalf("expected 2 summarizer prompts, got %d", len(sumPrompts))
	}
	if !strings.Contains(sumPrompts[0], "<compaction_instructions>\nFocus strictly on migration rollback steps.\n</compaction_instructions>") {
		t.Fatalf("first summarizer prompt missing custom instructions:\n%s", sumPrompts[0])
	}
	if strings.Contains(sumPrompts[1], "<compaction_instructions>") {
		t.Fatalf("second summarizer prompt unexpectedly included custom instructions:\n%s", sumPrompts[1])
	}
}

func TestConfigReadOnlyAutoEnforcesLocalBunAndHookedSandbox(t *testing.T) {
	ctx := context.Background()

	t.Run("RW LocalBunSandbox wrapped in WithCloseHooks upgrades to OS-enforced read-only", func(t *testing.T) {
		rwSB, err := NewLocalBunSandbox("")
		if err != nil {
			t.Skipf("bun unavailable: %v", err)
		}
		if rwSB.Spec().Filesystem != FilesystemWorkspaceRW {
			t.Fatalf("expected initial RW sandbox, got %q", rwSB.Spec().Filesystem)
		}

		var hookSpecs []string
		hooked := WithCloseHooks(rwSB, func(_ context.Context, ev SandboxCloseEvent) error {
			hookSpecs = append(hookSpecs, ev.Spec.Filesystem)
			return nil
		})
		nestedHooked := WithCloseHooks(hooked, func(_ context.Context, ev SandboxCloseEvent) error {
			hookSpecs = append(hookSpecs, "outer:"+ev.Spec.Filesystem)
			return nil
		})

		workDir := t.TempDir()
		guarded := filepath.Join(workDir, "guarded.txt")
		if err := os.WriteFile(guarded, []byte("untouched\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		var observedToolOut string
		cm := &fakeModel{
			provider: "anthropic",
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				func(model.Request) (model.Response, []model.StreamEvent, error) {
					args, _ := json.Marshal(runCodeArgs{
						Intent: "Attempt write under Config.ReadOnly auto-upgraded RW LocalBunSandbox",
						Code: `
import fs from "node:fs/promises";
let blocked = false;
try {
  await fs.writeFile("guarded.txt", "mutated");
} catch {
  blocked = true;
}
console.log("WRITE_BLOCKED=" + blocked);
`,
					})
					return model.Response{
						Message: model.Message{
							Role: model.RoleAssistant,
							Blocks: []model.Block{{
								Kind:  model.BlockToolCall,
								ID:    "call_ro_auto",
								Name:  runCodeToolName,
								Input: args,
							}},
						},
						StopReason: "tool_use",
					}, nil, nil
				},
				func(req model.Request) (model.Response, []model.StreamEvent, error) {
					observedToolOut = lastToolResult(t, req.Messages, "call_ro_auto").Text
					return model.Response{
						Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "Done"}}},
						StopReason: "end_turn",
					}, nil, nil
				},
			},
		}

		sess, err := NewSession(cm, nestedHooked, Config{
			Model:    "claude-ro-auto",
			WorkDir:  workDir,
			ReadOnly: true,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}

		// Original RW handle must remain unmutated.
		if rwSB.Spec().Filesystem != FilesystemWorkspaceRW {
			t.Fatalf("original RW LocalBunSandbox.Spec mutated to %q", rwSB.Spec().Filesystem)
		}
		if sess.effectiveSpec().Filesystem != FilesystemWorkspaceRO || !sess.IsReadOnly() {
			t.Fatalf("expected session read-only spec")
		}

		if runtime.GOOS == "darwin" && hasDarwinSeatbelt() {
			if _, err := sess.RunTurn(ctx, "try writing", nil); err != nil {
				t.Fatalf("RunTurn: %v", err)
			}
			if !strings.Contains(observedToolOut, "WRITE_BLOCKED=true") {
				t.Fatalf("expected OS-level seatbelt denial for Config.ReadOnly + RW LocalBunSandbox, got:\n%s", observedToolOut)
			}
			raw, err := os.ReadFile(guarded)
			if err != nil || string(raw) != "untouched\n" {
				t.Fatalf("guarded.txt modified: %q err=%v", string(raw), err)
			}
		}

		if err := sess.Close(ctx); err != nil {
			t.Fatalf("sess.Close: %v", err)
		}
		// Calling Close again on original wrappers must remain idempotent (hooks run once).
		if err := nestedHooked.Close(ctx); err != nil {
			t.Fatalf("nestedHooked.Close: %v", err)
		}
		if err := rwSB.Close(ctx); err != nil {
			t.Fatalf("rwSB.Close: %v", err)
		}
		wantHooks := []string{"outer:workspace-ro", "workspace-ro"}
		if !slices.Equal(hookSpecs, wantHooks) {
			t.Fatalf("hook specs = %v, want %v", hookSpecs, wantHooks)
		}
	})

	t.Run("custom non-LocalBunSandbox preserves readOnlySpecSandbox fallback", func(t *testing.T) {
		customSB := &fakeSandbox{spec: SandboxSpec{Name: "custom", Filesystem: FilesystemWorkspaceRW}}
		upgraded := withReadOnlySpec(customSB)
		if upgraded.Spec().Filesystem != FilesystemWorkspaceRO {
			t.Fatalf("expected workspace-ro, got %q", upgraded.Spec().Filesystem)
		}
		if customSB.Spec().Filesystem != FilesystemWorkspaceRW {
			t.Fatalf("custom sandbox mutated")
		}
	})
}

func TestForkTraceComprehensive(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceRoot := t.TempDir()

	step1Args, _ := json.Marshal(runCodeArgs{Intent: "step one", Code: `console.log("step-1-ok");`})
	step2Args, _ := json.Marshal(runCodeArgs{Intent: "step two", Code: `console.log("step-2-ok");`})

	sb := &fakeSandbox{
		spec: SandboxSpec{Name: "fake-bun", Language: "typescript", Filesystem: FilesystemWorkspaceRW},
		results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{Stdout: "step-1-ok\n", ExitCode: 0, Duration: 5 * time.Millisecond}, nil, nil
			},
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{Stdout: "step-2-ok\n", ExitCode: 0, Duration: 6 * time.Millisecond}, nil, nil
			},
		},
	}

	cm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			// Turn 1: tool call + reply
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockToolCall, ID: "c1", Name: runCodeToolName, Input: step1Args}},
					},
					StopReason: "tool_use",
					Usage:      model.Usage{InputTokens: 100, OutputTokens: 20},
				}, nil, nil
			},
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "Turn 1 done"}}},
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 110, OutputTokens: 15},
				}, nil, nil
			},
			// Turn 2: tool call + reply
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockToolCall, ID: "c2", Name: runCodeToolName, Input: step2Args}},
					},
					StopReason: "tool_use",
					Usage:      model.Usage{InputTokens: 150, OutputTokens: 25},
				}, nil, nil
			},
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "Turn 2 done"}}},
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 160, OutputTokens: 20},
				}, nil, nil
			},
			// Turn 3: text only
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "Turn 3 done"}}},
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 180, OutputTokens: 10},
				}, nil, nil
			},
		},
	}

	parentSess, err := NewSession(cm, sb, Config{
		SessionID:       "parent-sess",
		Model:           "claude-parent",
		ReasoningEffort: "medium",
		WorkDir:         workDir,
		TraceDir:        traceRoot,
		DumpLLMRequests: true,
	})
	if err != nil {
		t.Fatalf("NewSession parent: %v", err)
	}
	for _, prompt := range []string{"Turn 1 prompt", "Turn 2 prompt", "Turn 3 prompt"} {
		if _, err := parentSess.RunTurn(ctx, prompt, nil); err != nil {
			t.Fatalf("parent RunTurn(%q): %v", prompt, err)
		}
	}
	if err := parentSess.Close(ctx); err != nil {
		t.Fatalf("parent Close: %v", err)
	}

	// Sequence layout in parent-sess:
	// Turn 1: seq 1 (user), seq 2 (assistant tool_call c1), seq 3 (tool_results c1), seq 4 (assistant "Turn 1 done")
	// Turn 2: seq 5 (user), seq 6 (assistant tool_call c2), seq 7 (tool_results c2), seq 8 (assistant "Turn 2 done")
	// Turn 3: seq 9 (user), seq 10 (assistant "Turn 3 done")

	t.Run("BeforeTurn=1 creates valid 0-turn fork and resumes cleanly", func(t *testing.T) {
		loc, err := ForkTrace(traceRoot, "parent-sess", ForkTraceOptions{
			NewSessionID: "fork-zero",
			BeforeTurn:   1,
		})
		if err != nil {
			t.Fatalf("ForkTrace BeforeTurn=1: %v", err)
		}
		if loc.SessionID != "fork-zero" || loc.ParentSessionID != "parent-sess" || loc.Turns != 0 || loc.Steps != 0 || loc.FirstPrompt != "" {
			t.Fatalf("unexpected 0-turn fork location: %+v", loc)
		}

		loaded, err := LoadTrace(traceRoot, "fork-zero")
		if err != nil {
			t.Fatalf("LoadTrace fork-zero: %v", err)
		}
		if loaded.Version != TraceFormatVersion || loaded.Meta.ParentSessionID != "parent-sess" || loaded.Meta.ForkedFromTurn != 0 || loaded.Meta.ForkedFromSeq != 0 || len(loaded.Messages) != 0 {
			t.Fatalf("unexpected loaded 0-turn fork: meta=%+v msgs=%d", loaded.Meta, len(loaded.Messages))
		}

		// Resume the 0-turn fork and execute a brand new Turn 1.
		resumeModel := &fakeModel{
			provider: "anthropic",
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				func(req model.Request) (model.Response, []model.StreamEvent, error) {
					if len(req.Messages) != 1 || !strings.Contains(extractText(req.Messages[0]), "<session_env>") {
						t.Fatalf("expected fresh Turn 1 with <session_env> on 0-turn fork, got %+v", req.Messages)
					}
					return model.Response{
						Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "Fresh branch reply"}}},
						StopReason: "end_turn",
					}, nil, nil
				},
			},
		}
		resumed, err := ResumeSession(resumeModel, &fakeSandbox{}, Config{TraceDir: traceRoot}, "fork-zero")
		if err != nil {
			t.Fatalf("ResumeSession fork-zero: %v", err)
		}
		defer func() { _ = resumed.Close(ctx) }()
		res, err := resumed.RunTurn(ctx, "New direction", nil)
		if err != nil || res.Turn != 1 || res.Reply != "Fresh branch reply" {
			t.Fatalf("RunTurn on 0-turn fork failed: res=%+v err=%v", res, err)
		}
	})

	t.Run("UpToTurn=1 copies only turn 1 artifacts and supports Inspect, List, Replay, and Resume", func(t *testing.T) {
		loc, err := ForkTrace(traceRoot, "parent-sess", ForkTraceOptions{
			NewSessionID: "fork-turn1",
			UpToTurn:     1,
		})
		if err != nil {
			t.Fatalf("ForkTrace UpToTurn=1: %v", err)
		}
		if loc.ParentSessionID != "parent-sess" || loc.Turns != 1 || loc.Steps != 1 || loc.FirstPrompt != "Turn 1 prompt" {
			t.Fatalf("unexpected UpToTurn=1 summary: %+v", loc)
		}

		loaded, err := LoadTrace(traceRoot, "fork-turn1")
		if err != nil {
			t.Fatalf("LoadTrace fork-turn1: %v", err)
		}
		if loaded.Meta.ForkedFromTurn != 1 || loaded.Meta.ForkedFromSeq != 4 || len(loaded.Messages) != 4 {
			t.Fatalf("unexpected fork-turn1 trace: meta=%+v msgs=%d", loaded.Meta, len(loaded.Messages))
		}

		// Slim parent traces have no persistent steps directory. The fork keeps
		// the inline run_code source in trace.jsonl and does not invent scripts.
		forkStepsDir := filepath.Join(traceRoot, "fork-turn1", "steps")
		if _, statErr := os.Stat(forkStepsDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected no steps directory in slim fork, stat err=%v", statErr)
		}
		step1Matches, _ := filepath.Glob(filepath.Join(forkStepsDir, "001_*.ts"))
		step2Matches, _ := filepath.Glob(filepath.Join(forkStepsDir, "002_*.ts"))
		if len(step1Matches) != 0 || len(step2Matches) != 0 {
			t.Fatalf("unexpected forked step scripts: step1=%v step2=%v", step1Matches, step2Matches)
		}

		insp, err := InspectTrace(traceRoot, "fork-turn1")
		if err != nil {
			t.Fatalf("InspectTrace fork-turn1: %v", err)
		}
		if insp.Prompt == nil || insp.Prompt.SessionID != "fork-turn1" || len(insp.LLMCalls) != 2 {
			t.Fatalf("unexpected InspectTrace fork-turn1: prompt=%+v llmCalls=%d", insp.Prompt, len(insp.LLMCalls))
		}

		replaySB := &fakeSandbox{
			spec: SandboxSpec{Name: "replay-sb", Language: "typescript"},
			results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
				func(req ExecRequest) (ExecResult, []StreamChunk, error) {
					if req.ScriptPath != "" || !strings.Contains(req.Code, `console.log("step-1-ok");`) {
						t.Errorf("expected replay to materialize forked inline code, got %+v", req)
					}
					return ExecResult{Stdout: "replayed-1\n", ExitCode: 0}, nil, nil
				},
			},
		}
		replayRes, err := ReplayTraceWithOptions(ctx, replaySB, traceRoot, "fork-turn1", 0, ReplayOptions{AllowWrites: true})
		if err != nil || len(replayRes) != 1 || replayRes[0].Stdout != "replayed-1\n" {
			t.Fatalf("ReplayTrace fork-turn1 failed: res=%+v err=%v", replayRes, err)
		}

		// Legacy traces with a pre-existing steps artifact still copy it during a fork.
		legacyPrelude := filepath.Join(traceRoot, "parent-sess", "steps", stepPreludeFileName)
		if err := os.MkdirAll(filepath.Dir(legacyPrelude), 0o700); err != nil {
			t.Fatalf("create legacy steps dir: %v", err)
		}
		if err := os.WriteFile(legacyPrelude, []byte("// legacy prelude\n"), 0o600); err != nil {
			t.Fatalf("write legacy prelude: %v", err)
		}
		if _, err := ForkTrace(traceRoot, "parent-sess", ForkTraceOptions{NewSessionID: "fork-turn1-legacy", UpToTurn: 1}); err != nil {
			t.Fatalf("ForkTrace legacy artifacts: %v", err)
		}
		if !regularFileExists(filepath.Join(traceRoot, "fork-turn1-legacy", "steps", stepPreludeFileName)) {
			t.Fatalf("expected legacy steps/_prelude.ts copied into fork")
		}

		summaries, err := ListTraces(traceRoot)
		if err != nil {
			t.Fatalf("ListTraces: %v", err)
		}
		foundFork := false
		for _, s := range summaries {
			if s.SessionID == "fork-turn1" {
				foundFork = true
				if s.ParentSessionID != "parent-sess" {
					t.Fatalf("ListTraces missing ParentSessionID: %+v", s)
				}
			}
		}
		if !foundFork {
			t.Fatalf("fork-turn1 missing from ListTraces: %+v", summaries)
		}

		// Resume fork-turn1 and verify Turn 2 starts cleanly with Turn 1 history intact.
		resumeModel := &fakeModel{
			provider: "anthropic",
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				func(req model.Request) (model.Response, []model.StreamEvent, error) {
					if len(req.Messages) != 5 {
						t.Fatalf("expected 4 prior messages + 1 new user prompt, got %d", len(req.Messages))
					}
					return model.Response{
						Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "Alt Turn 2"}}},
						StopReason: "end_turn",
					}, nil, nil
				},
			},
		}
		resumed, err := ResumeSession(resumeModel, &fakeSandbox{}, Config{TraceDir: traceRoot}, "fork-turn1")
		if err != nil {
			t.Fatalf("ResumeSession fork-turn1: %v", err)
		}
		defer func() { _ = resumed.Close(ctx) }()
		res, err := resumed.RunTurn(ctx, "Alternate turn 2", nil)
		if err != nil || res.Turn != 2 || res.Reply != "Alt Turn 2" {
			t.Fatalf("resumed fork RunTurn failed: res=%+v err=%v", res, err)
		}
	})

	t.Run("UpToSeq valid boundary and ErrInvalidForkBoundary mid-tool-pair rejection", func(t *testing.T) {
		// seq 2 is Turn 1 assistant_message with tool_call c1 (without tool_results seq 3) -> MUST fail!
		_, err := ForkTrace(traceRoot, "parent-sess", ForkTraceOptions{
			NewSessionID: "fork-bad-seq2",
			UpToSeq:      2,
		})
		if !errors.Is(err, ErrInvalidForkBoundary) {
			t.Fatalf("expected ErrInvalidForkBoundary at seq 2, got %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(traceRoot, "fork-bad-seq2")); !os.IsNotExist(statErr) {
			t.Fatalf("failed fork left target dir behind: %v", statErr)
		}

		// seq 6 is Turn 2 assistant_message with tool_call c2 -> MUST fail!
		_, err = ForkTrace(traceRoot, "parent-sess", ForkTraceOptions{
			NewSessionID: "fork-bad-seq6",
			UpToSeq:      6,
		})
		if !errors.Is(err, ErrInvalidForkBoundary) {
			t.Fatalf("expected ErrInvalidForkBoundary at seq 6, got %v", err)
		}

		// seq 7 is Turn 2 tool_results for c2 -> valid!
		loc, err := ForkTrace(traceRoot, "parent-sess", ForkTraceOptions{
			NewSessionID: "fork-seq7",
			UpToSeq:      7,
		})
		if err != nil {
			t.Fatalf("ForkTrace UpToSeq=7: %v", err)
		}
		loaded, err := LoadTrace(traceRoot, "fork-seq7")
		if err != nil {
			t.Fatalf("LoadTrace fork-seq7: %v", err)
		}
		if loaded.Meta.ForkedFromSeq != 7 || loaded.Meta.ForkedFromTurn != 2 || len(loaded.Messages) != 7 || loc.Steps != 2 {
			t.Fatalf("unexpected fork-seq7 state: meta=%+v msgs=%d loc=%+v", loaded.Meta, len(loaded.Messages), loc)
		}
	})

	t.Run("Full clone with custom TargetTraceRoot and WorkDir + option validation", func(t *testing.T) {
		altRoot := t.TempDir()
		altWorkDir := t.TempDir()
		loc, err := ForkTrace(traceRoot, "parent-sess", ForkTraceOptions{
			TargetTraceRoot: altRoot,
			WorkDir:         altWorkDir,
		})
		if err != nil {
			t.Fatalf("ForkTrace full clone: %v", err)
		}
		if loc.TraceRoot != altRoot || loc.WorkDir != altWorkDir || loc.Turns != 3 || loc.ParentSessionID != "parent-sess" {
			t.Fatalf("unexpected full clone loc: %+v", loc)
		}
		insp, err := InspectTrace(altRoot, loc.SessionID)
		if err != nil || insp.Prompt == nil || insp.Prompt.WorkDir != altWorkDir {
			t.Fatalf("unexpected inspected full clone: insp=%+v err=%v", insp, err)
		}

		// Mutually exclusive cuts rejected.
		if _, err := ForkTrace(traceRoot, "parent-sess", ForkTraceOptions{BeforeTurn: 2, UpToTurn: 1}); err == nil {
			t.Fatalf("expected error for mutually exclusive BeforeTurn + UpToTurn")
		}
		if _, err := ForkTrace(traceRoot, "parent-sess", ForkTraceOptions{UpToTurn: 1, UpToSeq: 4}); err == nil {
			t.Fatalf("expected error for mutually exclusive UpToTurn + UpToSeq")
		}
		if _, err := ForkTrace(traceRoot, "parent-sess", ForkTraceOptions{UpToSeq: -1}); err == nil {
			t.Fatalf("expected error for negative boundary")
		}
		// Duplicate target session rejected without clobbering.
		if _, err := ForkTrace(traceRoot, "parent-sess", ForkTraceOptions{NewSessionID: "parent-sess"}); err == nil {
			t.Fatalf("expected error when target matches source session")
		}
		if _, err := ForkTrace(traceRoot, "parent-sess", ForkTraceOptions{TargetTraceRoot: altRoot, NewSessionID: loc.SessionID}); err == nil {
			t.Fatalf("expected error when target session already exists")
		}
	})

	t.Run("Symlink escaping source trace dir is not copied", func(t *testing.T) {
		outsideDir := t.TempDir()
		secretFile := filepath.Join(outsideDir, "outside.txt")
		if err := os.WriteFile(secretFile, []byte("DO-NOT-COPY"), 0o600); err != nil {
			t.Fatal(err)
		}
		craftedRoot := t.TempDir()
		craftedDir := filepath.Join(craftedRoot, "crafted")
		if err := os.MkdirAll(filepath.Join(craftedDir, "steps"), 0o700); err != nil {
			t.Fatal(err)
		}
		escapeLink := filepath.Join(craftedDir, "steps", "001_escape.ts")
		if err := os.Symlink(secretFile, escapeLink); err != nil {
			t.Fatal(err)
		}
		traceLines := strings.Join([]string{
			`{"type":"session_start","ts":"2026-11-29T00:00:00Z","version":2,"session_id":"crafted","provider":"anthropic","model":"m1","work_dir":"/tmp","sandbox":{"name":"s","language":"typescript"}}`,
			`{"type":"user_message","ts":"2026-11-29T00:00:01Z","seq":1,"turn":1,"text":"hi"}`,
			`{"type":"code_step","ts":"2026-11-29T00:00:02Z","turn":1,"step":1,"intent":"escape","script":"steps/001_escape.ts","out_file":"../outside.txt","exit_code":0,"duration_ms":1,"timed_out":false,"truncated":false}`,
			`{"type":"assistant_message","ts":"2026-11-29T00:00:03Z","seq":2,"turn":1,"message":{"role":"assistant","blocks":[{"kind":"text","text":"done"}]}}`,
			`{"type":"turn_summary","ts":"2026-11-29T00:00:04Z","turn":1,"steps":1,"usage":{}}`,
		}, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(craftedDir, "trace.jsonl"), []byte(traceLines), 0o600); err != nil {
			t.Fatal(err)
		}

		loc, err := ForkTrace(craftedRoot, "crafted", ForkTraceOptions{NewSessionID: "fork-confined"})
		if err != nil {
			t.Fatalf("ForkTrace confined: %v", err)
		}
		if _, err := os.Stat(filepath.Join(craftedRoot, loc.SessionID, "steps", "001_escape.ts")); !os.IsNotExist(err) {
			t.Fatalf("escaping symlink was copied into fork: err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(craftedRoot, loc.SessionID, "outside.txt")); !os.IsNotExist(err) {
			t.Fatalf("traversal artifact was copied into fork: err=%v", err)
		}
	})

	t.Run("BeforeTurn=2 matches UpToTurn=1", func(t *testing.T) {
		loc, err := ForkTrace(traceRoot, "parent-sess", ForkTraceOptions{
			NewSessionID: "fork-before-turn2",
			BeforeTurn:   2,
		})
		if err != nil {
			t.Fatalf("ForkTrace BeforeTurn=2: %v", err)
		}
		loaded, err := LoadTrace(traceRoot, loc.SessionID)
		if err != nil {
			t.Fatalf("LoadTrace BeforeTurn=2: %v", err)
		}
		if loc.Turns != 1 || loc.Steps != 1 || loaded.Meta.ForkedFromTurn != 1 || loaded.Meta.ForkedFromSeq != 4 || len(loaded.Messages) != 4 {
			t.Fatalf("unexpected BeforeTurn=2 fork: loc=%+v meta=%+v msgs=%d", loc, loaded.Meta, len(loaded.Messages))
		}
	})
}

func TestMaxStepsOutcomeAndHostCallToolCallID(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "doc.txt"), []byte("old line\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	bridge, err := NewHostBridge(nil, func(context.Context, ApprovalRequest) (bool, string) {
		return true, "approved"
	})
	if err != nil {
		t.Fatalf("NewHostBridge: %v", err)
	}
	defer func() { _ = bridge.Close(ctx) }()

	editPayload, _ := json.Marshal(map[string]any{
		"intent": "Edit document",
		"path":   "doc.txt",
		"edits":  []FileTextEdit{{OldText: "old line", NewText: "new line"}},
	})
	cm := &fakeModel{
		provider: "openai",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{{
							Kind:  model.BlockToolCall,
							ID:    "call_edit_bridge",
							Name:  editFileToolName,
							Input: editPayload,
						}},
					},
					StopReason: "tool_use",
				}, nil, nil
			},
		},
	}

	sess, err := NewSession(cm, &fakeSandbox{spec: SandboxSpec{Name: "sb", Filesystem: FilesystemWorkspaceRW}}, Config{
		Model:    "gpt-max-steps",
		WorkDir:  workDir,
		MaxSteps: 1,
		Bridge:   bridge,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	var events []Event
	res, turnErr := sess.RunTurn(ctx, "edit and hit max steps", func(ev Event) {
		events = append(events, ev)
	})
	if !errors.Is(turnErr, ErrMaxStepsReached) {
		t.Fatalf("expected ErrMaxStepsReached, got %v", turnErr)
	}
	if res.TurnID != "t1" || res.Outcome != TurnFailed || res.StopReason != "max_steps" {
		t.Fatalf("unexpected max-steps TurnResult: %+v", res)
	}

	var sawHostCall, sawTurnEnd bool
	for _, ev := range events {
		if ev.Kind == EventHostCall {
			sawHostCall = true
			if ev.ToolCallID != "call_edit_bridge" || ev.TurnID != "t1" {
				t.Fatalf("unexpected EventHostCall: %+v", ev)
			}
		}
		if ev.Kind == EventTurnEnd {
			sawTurnEnd = true
			if ev.Outcome != TurnFailed || ev.StopReason != "max_steps" || !strings.Contains(ev.Error, "max steps") {
				t.Fatalf("unexpected max-steps EventTurnEnd: %+v", ev)
			}
		}
	}
	if !sawHostCall || !sawTurnEnd {
		t.Fatalf("missing expected events: hostCall=%v turnEnd=%v", sawHostCall, sawTurnEnd)
	}
}
