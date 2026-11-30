package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hydrion"
	"hydrion/model"
	"hydrion/sdk"
)

type scriptedModelClient struct {
	provider string
	mu       sync.Mutex
	handler  func(ctx context.Context, req model.Request, onEvent func(model.StreamEvent)) (model.Response, error)
}

func (c *scriptedModelClient) Provider() string { return c.provider }

func (c *scriptedModelClient) setHandler(fn func(ctx context.Context, req model.Request, onEvent func(model.StreamEvent)) (model.Response, error)) {
	c.mu.Lock()
	c.handler = fn
	c.mu.Unlock()
}

func (c *scriptedModelClient) Stream(ctx context.Context, req model.Request, onEvent func(model.StreamEvent)) (model.Response, error) {
	c.mu.Lock()
	fn := c.handler
	c.mu.Unlock()
	if fn != nil {
		return fn(ctx, req, onEvent)
	}
	// Default response: if this is a compaction summarizer call, return valid compartment JSON.
	if strings.Contains(req.System, "<evicted_conversation>") {
		out := `{"importance":80,"p1":"## Goals\nCompacted summary","p2":"Compacted","p3":"Compacted","p4":"compact"}`
		return model.Response{
			Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: out}}},
			StopReason: "end_turn",
			Usage:      model.Usage{InputTokens: 30, OutputTokens: 15},
		}, nil
	}
	lastText := lastUserText(req.Messages)
	reply := fmt.Sprintf("[%s:%s] %s", c.provider, req.Model, lastText)
	onEvent(model.StreamEvent{Kind: model.StreamTextDelta, Text: reply})
	return model.Response{
		Message: model.Message{
			Role:   model.RoleAssistant,
			Blocks: []model.Block{{Kind: model.BlockText, Text: reply}},
		},
		StopReason: "end_turn",
		Usage:      model.Usage{InputTokens: 20, OutputTokens: 10},
	}, nil
}

func lastUserText(msgs []model.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != model.RoleUser {
			continue
		}
		for _, blk := range msgs[i].Blocks {
			if blk.Kind == model.BlockText && strings.TrimSpace(blk.Text) != "" {
				// Strip injected <session_env> prefix if present.
				if _, after, ok := strings.Cut(blk.Text, "</session_env>\n\n"); ok {
					return strings.TrimSpace(after)
				}
				return strings.TrimSpace(blk.Text)
			}
		}
	}
	return ""
}

type scriptedSandbox struct {
	readOnly bool
	execFn   func(ctx context.Context, req hydrion.ExecRequest, onChunk func(hydrion.StreamChunk)) (hydrion.ExecResult, error)
}

func (s *scriptedSandbox) Spec() hydrion.SandboxSpec {
	fs := hydrion.FilesystemWorkspaceRW
	if s.readOnly {
		fs = hydrion.FilesystemWorkspaceRO
	}
	return hydrion.SandboxSpec{
		Name:        "scripted-sandbox",
		Language:    "typescript",
		RuntimeInfo: "test-runtime",
		Network:     "none",
		Filesystem:  fs,
	}
}

func (s *scriptedSandbox) Exec(ctx context.Context, req hydrion.ExecRequest, onChunk func(hydrion.StreamChunk)) (hydrion.ExecResult, error) {
	if s.execFn != nil {
		return s.execFn(ctx, req, onChunk)
	}
	if onChunk != nil {
		onChunk(hydrion.StreamChunk{Stream: "stdout", Text: "exec-ok\n"})
	}
	return hydrion.ExecResult{Stdout: "exec-ok\n", ExitCode: 0}, nil
}

func (s *scriptedSandbox) Close(context.Context) error { return nil }

type sdkRPCHarness struct {
	rt             *sdk.Runtime
	srv            *Server
	client         *Client
	approvalBridge *ApprovalBridge
	anthropicModel *scriptedModelClient
	openaiModel    *scriptedModelClient
	sandboxMu      sync.Mutex
	sandboxExecFn  func(ctx context.Context, req hydrion.ExecRequest, onChunk func(hydrion.StreamChunk)) (hydrion.ExecResult, error)
}

func newSDKRPCHarness(t *testing.T, extraOpts ...sdk.Option) *sdkRPCHarness {
	t.Helper()
	workDir := t.TempDir()
	traceDir := t.TempDir()

	anthropicClient := &scriptedModelClient{provider: "anthropic"}
	openaiClient := &scriptedModelClient{provider: "openai"}

	mr := sdk.NewInMemoryModelRuntime(
		sdk.ModelSpec{
			ID:             "anthropic/claude-sonnet",
			RequestModel:   "claude-sonnet",
			Provider:       "anthropic",
			DisplayName:    "Claude Sonnet",
			API:            sdk.APIAnthropic,
			APIKey:         "sk-ant-super-secret-value",
			Headers:        map[string]string{"X-Secret-Header": "must-never-leak"},
			Source:         "test",
			ThinkingLevels: []string{"off", "low", "medium", "high"},
			ContextWindow:  200000,
		},
		sdk.ModelSpec{
			ID:            "openai/gpt-5",
			RequestModel:  "gpt-5",
			Provider:      "openai",
			DisplayName:   "GPT-5",
			API:           sdk.APIOpenAI,
			APIKey:        "sk-openai-super-secret-value",
			Source:        "test",
			ContextWindow: 400000,
		},
	)
	mr.SetClientFactory(sdk.APIAnthropic, func(_ sdk.ResolvedModel) (model.Client, error) {
		return anthropicClient, nil
	})
	mr.SetClientFactory(sdk.APIOpenAI, func(_ sdk.ResolvedModel) (model.Client, error) {
		return openaiClient, nil
	})

	h := &sdkRPCHarness{
		approvalBridge: NewApprovalBridge(ApprovalBridgeOptions{Timeout: 5 * time.Second}),
		anthropicModel: anthropicClient,
		openaiModel:    openaiClient,
	}

	opts := []sdk.Option{
		sdk.WithWorkDir(workDir),
		sdk.WithTraceDir(traceDir),
		sdk.WithModelRuntime(mr),
		sdk.WithModel("anthropic/claude-sonnet"),
		sdk.WithReasoningEffort("medium"),
		sdk.WithApprover(h.approvalBridge.Approver()),
		sdk.WithSandboxFactory(func(readOnly bool) (hydrion.Sandbox, error) {
			return &scriptedSandbox{
				readOnly: readOnly,
				execFn: func(ctx context.Context, req hydrion.ExecRequest, onChunk func(hydrion.StreamChunk)) (hydrion.ExecResult, error) {
					h.sandboxMu.Lock()
					fn := h.sandboxExecFn
					h.sandboxMu.Unlock()
					if fn != nil {
						return fn(ctx, req, onChunk)
					}
					return hydrion.ExecResult{Stdout: "ok", ExitCode: 0}, nil
				},
			}, nil
		}),
	}
	opts = append(opts, extraOpts...)

	rt, err := sdk.NewRuntime(context.Background(), opts...)
	if err != nil {
		t.Fatalf("sdk.NewRuntime: %v", err)
	}
	h.rt = rt

	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	srv := NewServer(NewSDKBackend(rt), ServerOptions{
		In:             serverIn,
		Out:            serverOut,
		ApprovalBridge: h.approvalBridge,
	})
	h.srv = srv

	serveDone := make(chan error, 1)
	go func() {
		err := srv.Serve(context.Background())
		_ = serverOut.Close()
		serveDone <- err
	}()

	client := NewClient(clientIn, clientOut)
	h.client = client

	t.Cleanup(func() {
		_ = client.Close()
		_ = srv.Close()
		_ = clientIn.Close()
		<-serveDone
	})
	return h
}

func TestSDKBackendEndToEndLifecycleModelsCompactionAndFork(t *testing.T) {
	var (
		compactMu            sync.Mutex
		observedCompactInput string
	)
	h := newSDKRPCHarness(t)
	h.anthropicModel.setHandler(func(_ context.Context, req model.Request, onEvent func(model.StreamEvent)) (model.Response, error) {
		if strings.Contains(req.System, "<evicted_conversation>") {
			compactMu.Lock()
			observedCompactInput = lastUserText(req.Messages)
			compactMu.Unlock()
			out := `{"importance":85,"p1":"## Goals\nKept RPC invariants","p2":"RPC invariants","p3":"Kept invariants","p4":"rpc"}`
			return model.Response{
				Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: out}}},
				StopReason: "end_turn",
				Usage:      model.Usage{InputTokens: 40, OutputTokens: 20},
			}, nil
		}
		reply := "reply:" + lastUserText(req.Messages)
		onEvent(model.StreamEvent{Kind: model.StreamTextDelta, Text: reply})
		return model.Response{
			Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: reply}}},
			StopReason: "end_turn",
			Usage:      model.Usage{InputTokens: 25, OutputTokens: 12},
		}, nil
	})

	ctx := context.Background()

	// 1. get_state
	st, err := h.client.GetState(ctx)
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	if st.ProtocolVersion != ProtocolVersion || st.Provider != "anthropic" || st.Model != "anthropic/claude-sonnet" || st.ReasoningEffort != "medium" {
		t.Fatalf("unexpected initial state: %+v", st)
	}
	initialSessionID := st.SessionID

	// 2. list_models (must never leak APIKey or Headers)
	models, err := h.client.ListModels(ctx)
	if err != nil || len(models) != 2 {
		t.Fatalf("ListModels = %+v, err=%v", models, err)
	}
	rawModels, _ := json.Marshal(models)
	if strings.Contains(string(rawModels), "super-secret") || strings.Contains(string(rawModels), "must-never-leak") {
		t.Fatalf("credentials leaked in list_models wire payload: %s", string(rawModels))
	}

	// 3. set_thinking_level
	lvl, err := h.client.SetThinkingLevel(ctx, "high")
	if err != nil || lvl != "high" {
		t.Fatalf("SetThinkingLevel = (%q, %v)", lvl, err)
	}

	// 4. Two turns via PromptAndWait
	end1, err := h.client.PromptAndWait(ctx, "turn one", nil)
	if err != nil || end1.Outcome != hydrion.TurnCompleted || end1.Reply != "reply:turn one" {
		t.Fatalf("PromptAndWait(1) = %+v, err=%v", end1, err)
	}
	end2, err := h.client.PromptAndWait(ctx, "turn two", nil)
	if err != nil || end2.Outcome != hydrion.TurnCompleted || end2.Reply != "reply:turn two" {
		t.Fatalf("PromptAndWait(2) = %+v, err=%v", end2, err)
	}

	// 5. get_messages
	msgs, err := h.client.GetMessages(ctx)
	if err != nil || len(msgs) != 4 {
		t.Fatalf("GetMessages = %d msgs, err=%v", len(msgs), err)
	}

	// 6. compact with custom instructions
	comp, err := h.client.Compact(ctx, "preserve rpc wire invariants")
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if !comp.Performed {
		t.Fatalf("expected compaction performed, got %+v", comp)
	}
	compactMu.Lock()
	gotCompactInput := observedCompactInput
	compactMu.Unlock()
	if !strings.Contains(gotCompactInput, "preserve rpc wire invariants") {
		t.Fatalf("custom compaction instructions were not threaded to summarizer prompt: %q", gotCompactInput)
	}

	// 7. set_model -> switch to openai/gpt-5 and verify next prompt uses openai client
	sm, err := h.client.SetModel(ctx, SetModelParams{Model: "openai/gpt-5", ReasoningEffort: "low"})
	if err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if sm.Provider != "openai" || sm.Model != "openai/gpt-5" || sm.ReasoningEffort != "low" {
		t.Fatalf("unexpected SetModelData: %+v", sm)
	}
	end3, err := h.client.PromptAndWait(ctx, "after model switch", nil)
	if err != nil || !strings.HasPrefix(end3.Reply, "[openai:gpt-5]") {
		t.Fatalf("expected openai model response after SetModel, got %+v err=%v", end3, err)
	}

	// 8. fork with before_turn: 2 (keeps only turn 1 -> 2 messages)
	forkBefore, err := h.client.Fork(ctx, ForkParams{BeforeTurn: 2})
	if err != nil {
		t.Fatalf("Fork(before_turn=2): %v", err)
	}
	if forkBefore.ParentSessionID != initialSessionID || forkBefore.ForkedFromTurn != 1 || forkBefore.State.Turns != 1 {
		t.Fatalf("unexpected Fork(before_turn=2): %+v", forkBefore)
	}
	forkMsgs, err := h.client.GetMessages(ctx)
	if err != nil || len(forkMsgs) != 2 {
		t.Fatalf("expected 2 messages in before_turn=2 fork, got %d err=%v", len(forkMsgs), err)
	}

	// 9. switch_session back to original session, then fork with through_seq: 4 (keeps turns 1..2)
	switchedBack, err := h.client.SwitchSession(ctx, initialSessionID, "")
	if err != nil || switchedBack.SessionID != initialSessionID {
		t.Fatalf("SwitchSession back = %+v, err=%v", switchedBack, err)
	}
	forkSeq, err := h.client.Fork(ctx, ForkParams{ThroughSeq: 4})
	if err != nil {
		t.Fatalf("Fork(through_seq=4): %v", err)
	}
	if forkSeq.ParentSessionID != initialSessionID || forkSeq.ForkedFromSeq != 4 {
		t.Fatalf("unexpected Fork(through_seq=4): %+v", forkSeq)
	}

	// 10. new_session + list_sessions
	ro := true
	created, err := h.client.NewSession(ctx, NewSessionParams{ReadOnly: &ro})
	if err != nil || !created.ReadOnly || created.SessionID == forkSeq.SessionID {
		t.Fatalf("NewSession = %+v, err=%v", created, err)
	}
	sessions, err := h.client.ListSessions(ctx, ListSessionsParams{AllWorkspaces: true})
	if err != nil || len(sessions) < 3 {
		t.Fatalf("ListSessions = %d sessions, err=%v", len(sessions), err)
	}

	// 11. WriteJSONMode directly against the live SDK session core
	var jsonOut bytes.Buffer
	stNow := h.rt.Session().State()
	jsonRes, err := WriteJSONMode(ctx, h.rt.Session().Core(), JSONModeOptions{
		Out: &jsonOut,
		Header: SessionHeader{
			SessionID: stNow.SessionID,
			Provider:  stNow.Provider,
			Model:     stNow.Model,
			WorkDir:   stNow.WorkDir,
			Sandbox:   stNow.Sandbox,
		},
		Prompts: []string{"json mode ping"},
	})
	if err != nil || jsonRes.ExitCode != 0 || len(jsonRes.Results) != 1 {
		t.Fatalf("WriteJSONMode = %+v, err=%v", jsonRes, err)
	}
	frames := readAllFrames(t, &jsonOut)
	if len(frames) < 4 {
		t.Fatalf("expected >=4 JSON mode frames, got %d", len(frames))
	}
	var hdr SessionHeader
	if err := json.Unmarshal(frames[0], &hdr); err != nil || hdr.Type != EventTypeSessionHeader || hdr.SessionID != stNow.SessionID {
		t.Fatalf("unexpected JSON mode header: %s", string(frames[0]))
	}
}

func TestSDKBackendSteerFollowUpClearQueueAbortAndPreempt(t *testing.T) {
	h := newSDKRPCHarness(t)

	// Part 1: native mid-batch steer (preempt:false) + follow_up + clear_queue
	tool1Started := make(chan struct{})
	releaseTool1 := make(chan struct{})
	var stepCount atomic.Int32
	var sawSteeringUserMsg atomic.Bool

	h.sandboxMu.Lock()
	h.sandboxExecFn = func(ctx context.Context, _ hydrion.ExecRequest, _ func(hydrion.StreamChunk)) (hydrion.ExecResult, error) {
		if stepCount.Add(1) == 1 {
			close(tool1Started)
			select {
			case <-releaseTool1:
			case <-ctx.Done():
				return hydrion.ExecResult{}, ctx.Err()
			}
		}
		return hydrion.ExecResult{Stdout: "step-out", ExitCode: 0}, nil
	}
	h.sandboxMu.Unlock()

	var modelCall atomic.Int32
	h.anthropicModel.setHandler(func(_ context.Context, req model.Request, onEvent func(model.StreamEvent)) (model.Response, error) {
		n := modelCall.Add(1)
		if n == 1 {
			// Emit 2 tool calls so steering during call 1 skips call 2 natively inside t1!
			return model.Response{
				Message: model.Message{
					Role: model.RoleAssistant,
					Blocks: []model.Block{
						{Kind: model.BlockToolCall, ID: "call_1", Name: "run_code", Input: json.RawMessage(`{"intent":"step 1","code":"1"}`)},
						{Kind: model.BlockToolCall, ID: "call_2", Name: "run_code", Input: json.RawMessage(`{"intent":"step 2","code":"2"}`)},
					},
				},
				StopReason: "tool_use",
			}, nil
		}
		if strings.Contains(lastUserText(req.Messages), "steer mid-batch") {
			sawSteeringUserMsg.Store(true)
		}
		reply := "steered-complete"
		onEvent(model.StreamEvent{Kind: model.StreamTextDelta, Text: reply})
		return model.Response{
			Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: reply}}},
			StopReason: "end_turn",
		}, nil
	})

	ctx := context.Background()
	t1EndCh := make(chan TurnEndEvent, 1)
	h.client.Subscribe(func(ev EventEnvelope) {
		if te, ok := ev.AsTurnEnd(); ok && te.TurnID == "t1" {
			t1EndCh <- te
		}
	})

	p1, err := h.client.Prompt(ctx, "run two tools", StreamingReject)
	if err != nil || p1.TurnID != "t1" {
		t.Fatalf("Prompt(t1) = %+v, err=%v", p1, err)
	}
	<-tool1Started

	// Queue follow_up, then clear_queue to verify queue drainage, then queue mid-batch steer.
	if _, err := h.client.FollowUp(ctx, "discard-me"); err != nil {
		t.Fatalf("FollowUp: %v", err)
	}
	cleared, err := h.client.ClearQueue(ctx)
	if err != nil || !slices.Equal(cleared.FollowUp, []string{"discard-me"}) {
		t.Fatalf("ClearQueue = %+v, err=%v", cleared, err)
	}
	sr, err := h.client.Steer(ctx, "steer mid-batch", false)
	if err != nil || sr.Disposition != DispositionQueued || sr.TurnID != "t1" {
		t.Fatalf("Steer(preempt=false) = %+v, err=%v", sr, err)
	}
	close(releaseTool1)

	select {
	case te := <-t1EndCh:
		if te.Outcome != hydrion.TurnCompleted || te.Reply != "steered-complete" {
			t.Fatalf("unexpected t1 turn_end: %+v", te)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for steered t1 completion")
	}
	if !sawSteeringUserMsg.Load() {
		t.Fatal("expected mid-batch steering message delivered before next model call")
	}
	if stepCount.Load() != 1 {
		t.Fatalf("expected second tool call skipped by native steering, ran %d steps", stepCount.Load())
	}

	// Part 2: server-atomic steer{preempt:true} + abort
	t2Entered := make(chan struct{})
	t2EndCh := make(chan TurnEndEvent, 1)
	t3EndCh := make(chan TurnEndEvent, 1)
	h.client.Subscribe(func(ev EventEnvelope) {
		if te, ok := ev.AsTurnEnd(); ok {
			switch te.TurnID {
			case "t2":
				t2EndCh <- te
			case "t3":
				t3EndCh <- te
			}
		}
	})

	var blockStream atomic.Bool
	blockStream.Store(true)
	h.anthropicModel.setHandler(func(ctx context.Context, req model.Request, onEvent func(model.StreamEvent)) (model.Response, error) {
		if blockStream.CompareAndSwap(true, false) {
			close(t2Entered)
			<-ctx.Done()
			return model.Response{}, ctx.Err()
		}
		reply := "preempt-reply:" + lastUserText(req.Messages)
		onEvent(model.StreamEvent{Kind: model.StreamTextDelta, Text: reply})
		return model.Response{
			Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: reply}}},
			StopReason: "end_turn",
		}, nil
	})

	if _, err := h.client.Prompt(ctx, "slow stream", StreamingReject); err != nil {
		t.Fatalf("Prompt(t2): %v", err)
	}
	<-t2Entered

	preemptRes, err := h.client.Steer(ctx, "fast override", true)
	if err != nil || preemptRes.Disposition != DispositionPreempted || preemptRes.CanceledTurnID != "t2" || preemptRes.TurnID != "t3" {
		t.Fatalf("Steer(preempt=true) = %+v, err=%v", preemptRes, err)
	}
	te2 := <-t2EndCh
	if te2.Outcome != hydrion.TurnCanceled || te2.StopReason != "preempted" {
		t.Fatalf("expected t2 canceled/preempted, got %+v", te2)
	}
	te3 := <-t3EndCh
	if te3.Outcome != hydrion.TurnCompleted || te3.Reply != "preempt-reply:fast override" {
		t.Fatalf("unexpected t3 turn_end: %+v", te3)
	}

	// Part 3: explicit abort cancels in-flight turn cleanly
	t4Entered := make(chan struct{})
	h.anthropicModel.setHandler(func(ctx context.Context, _ model.Request, _ func(model.StreamEvent)) (model.Response, error) {
		close(t4Entered)
		<-ctx.Done()
		return model.Response{}, ctx.Err()
	})
	if _, err := h.client.Prompt(ctx, "abort me", StreamingReject); err != nil {
		t.Fatalf("Prompt(t4): %v", err)
	}
	<-t4Entered
	ab, err := h.client.Abort(ctx)
	if err != nil || !ab.Aborted || ab.TurnID != "t4" {
		t.Fatalf("Abort(t4) = %+v, err=%v", ab, err)
	}
}

func TestSDKBackendHostBridgeApprovalRoundtrip(t *testing.T) {
	var capInvoked atomic.Int32
	mutCap := hydrion.Capability{
		Namespace:   "demo",
		Name:        "deploy",
		Description: "Mutating test capability requiring RPC approval",
		Risk:        hydrion.RiskMutating,
		Invoke: func(_ context.Context, args json.RawMessage) (any, error) {
			capInvoked.Add(1)
			return map[string]any{"deployed": true, "args": json.RawMessage(args)}, nil
		},
	}

	h := newSDKRPCHarness(t, sdk.WithCapabilities(mutCap))

	// Inside fake Sandbox.Exec, invoke the REAL HostBridge HTTP /rpc endpoint with step bearer auth.
	h.sandboxMu.Lock()
	h.sandboxExecFn = func(ctx context.Context, req hydrion.ExecRequest, _ func(hydrion.StreamChunk)) (hydrion.ExecResult, error) {
		if req.BridgeAddr == "" || req.BridgeAuth == "" {
			return hydrion.ExecResult{}, errors.New("expected HostBridge address and bearer token")
		}
		body := `{"capability":"demo.deploy","args":{"env":"staging"}}`
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, req.BridgeAddr, strings.NewReader(body))
		if err != nil {
			return hydrion.ExecResult{}, err
		}
		httpReq.Header.Set("Authorization", "Bearer "+req.BridgeAuth)
		httpReq.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(httpReq)
		if err != nil {
			return hydrion.ExecResult{}, err
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			return hydrion.ExecResult{}, fmt.Errorf("bridge status %d: %s", resp.StatusCode, string(raw))
		}
		return hydrion.ExecResult{Stdout: string(raw), ExitCode: 0}, nil
	}
	h.sandboxMu.Unlock()

	var callSeq atomic.Int32
	h.anthropicModel.setHandler(func(_ context.Context, req model.Request, onEvent func(model.StreamEvent)) (model.Response, error) {
		if callSeq.Add(1) == 1 {
			return model.Response{
				Message: model.Message{
					Role: model.RoleAssistant,
					Blocks: []model.Block{{
						Kind:  model.BlockToolCall,
						ID:    "call_bridge_1",
						Name:  "run_code",
						Input: json.RawMessage(`{"intent":"call host capability","code":"await host.demo.deploy({env:'staging'})"}`),
					}},
				},
				StopReason: "tool_use",
			}, nil
		}
		reply := "deploy finished"
		onEvent(model.StreamEvent{Kind: model.StreamTextDelta, Text: reply})
		return model.Response{
			Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: reply}}},
			StopReason: "end_turn",
		}, nil
	})

	var approvedCap atomic.Value
	h.client.SetApprovalHandler(func(_ context.Context, req ApprovalRequestEvent) (bool, string) {
		approvedCap.Store(req.Capability)
		return true, "approved in rpc integration test"
	})

	var (
		sawApprovalReq      bool
		sawApprovalResolved bool
		sawHostCall         bool
	)
	endEv, err := h.client.PromptAndWait(context.Background(), "please deploy", func(ev EventEnvelope) {
		switch ev.Type {
		case EventTypeApprovalRequest:
			sawApprovalReq = true
		case EventTypeApprovalResolved:
			if ar, ok := ev.AsApprovalResolved(); ok && ar.Allow && ar.Source == ApprovalSourceClient {
				sawApprovalResolved = true
			}
		case EventTypeHostCall:
			if hc, ok := ev.AsHostCall(); ok && hc.HostCall != nil && hc.HostCall.Capability == "demo.deploy" && hc.HostCall.OK {
				sawHostCall = true
			}
		}
	})
	if err != nil {
		t.Fatalf("PromptAndWait: %v", err)
	}
	if endEv.Outcome != hydrion.TurnCompleted || endEv.Reply != "deploy finished" {
		t.Fatalf("unexpected TurnEndEvent: %+v", endEv)
	}
	if approvedCap.Load() != "demo.deploy" || capInvoked.Load() != 1 {
		t.Fatalf("expected demo.deploy approved and invoked once, got cap=%v invoked=%d", approvedCap.Load(), capInvoked.Load())
	}
	if !sawApprovalReq || !sawApprovalResolved || !sawHostCall {
		t.Fatalf("missing expected bridge events: req=%v resolved=%v hostCall=%v", sawApprovalReq, sawApprovalResolved, sawHostCall)
	}
}
