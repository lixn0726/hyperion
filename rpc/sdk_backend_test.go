package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hyperion"
	"hyperion/model"
	"hyperion/sdk"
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
	execFn   func(ctx context.Context, req hyperion.ExecRequest, onChunk func(hyperion.StreamChunk)) (hyperion.ExecResult, error)
}

func (s *scriptedSandbox) Spec() hyperion.SandboxSpec {
	fs := hyperion.FilesystemWorkspaceRW
	if s.readOnly {
		fs = hyperion.FilesystemWorkspaceRO
	}
	return hyperion.SandboxSpec{
		Name:        "scripted-sandbox",
		Language:    "typescript",
		RuntimeInfo: "test-runtime",
		Network:     "none",
		Filesystem:  fs,
	}
}

func (s *scriptedSandbox) Exec(ctx context.Context, req hyperion.ExecRequest, onChunk func(hyperion.StreamChunk)) (hyperion.ExecResult, error) {
	if s.execFn != nil {
		return s.execFn(ctx, req, onChunk)
	}
	if onChunk != nil {
		onChunk(hyperion.StreamChunk{Stream: "stdout", Text: "exec-ok\n"})
	}
	return hyperion.ExecResult{Stdout: "exec-ok\n", ExitCode: 0}, nil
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
	sandboxExecFn  func(ctx context.Context, req hyperion.ExecRequest, onChunk func(hyperion.StreamChunk)) (hyperion.ExecResult, error)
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
		sdk.WithSandboxFactory(func(readOnly bool) (hyperion.Sandbox, error) {
			return &scriptedSandbox{
				readOnly: readOnly,
				execFn: func(ctx context.Context, req hyperion.ExecRequest, onChunk func(hyperion.StreamChunk)) (hyperion.ExecResult, error) {
					h.sandboxMu.Lock()
					fn := h.sandboxExecFn
					h.sandboxMu.Unlock()
					if fn != nil {
						return fn(ctx, req, onChunk)
					}
					return hyperion.ExecResult{Stdout: "ok", ExitCode: 0}, nil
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
	if err != nil || end1.Outcome != hyperion.TurnCompleted || end1.Reply != "reply:turn one" {
		t.Fatalf("PromptAndWait(1) = %+v, err=%v", end1, err)
	}
	end2, err := h.client.PromptAndWait(ctx, "turn two", nil)
	if err != nil || end2.Outcome != hyperion.TurnCompleted || end2.Reply != "reply:turn two" {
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
	h.sandboxExecFn = func(ctx context.Context, _ hyperion.ExecRequest, _ func(hyperion.StreamChunk)) (hyperion.ExecResult, error) {
		if stepCount.Add(1) == 1 {
			close(tool1Started)
			select {
			case <-releaseTool1:
			case <-ctx.Done():
				return hyperion.ExecResult{}, ctx.Err()
			}
		}
		return hyperion.ExecResult{Stdout: "step-out", ExitCode: 0}, nil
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
		if te.Outcome != hyperion.TurnCompleted || te.Reply != "steered-complete" {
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
	if te2.Outcome != hyperion.TurnCanceled || te2.StopReason != "preempted" {
		t.Fatalf("expected t2 canceled/preempted, got %+v", te2)
	}
	te3 := <-t3EndCh
	if te3.Outcome != hyperion.TurnCompleted || te3.Reply != "preempt-reply:fast override" {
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
	mutCap := hyperion.Capability{
		Namespace:   "demo",
		Name:        "deploy",
		Description: "Mutating test capability requiring RPC approval",
		Risk:        hyperion.RiskMutating,
		Invoke: func(_ context.Context, args json.RawMessage) (any, error) {
			capInvoked.Add(1)
			return map[string]any{"deployed": true, "args": json.RawMessage(args)}, nil
		},
	}

	h := newSDKRPCHarness(t, sdk.WithCapabilities(mutCap))

	// Inside fake Sandbox.Exec, invoke the REAL HostBridge HTTP /rpc endpoint with step bearer auth.
	h.sandboxMu.Lock()
	h.sandboxExecFn = func(ctx context.Context, req hyperion.ExecRequest, _ func(hyperion.StreamChunk)) (hyperion.ExecResult, error) {
		if req.BridgeAddr == "" || req.BridgeAuth == "" {
			return hyperion.ExecResult{}, errors.New("expected HostBridge address and bearer token")
		}
		body := `{"capability":"demo.deploy","args":{"env":"staging"}}`
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, req.BridgeAddr, strings.NewReader(body))
		if err != nil {
			return hyperion.ExecResult{}, err
		}
		httpReq.Header.Set("Authorization", "Bearer "+req.BridgeAuth)
		httpReq.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(httpReq)
		if err != nil {
			return hyperion.ExecResult{}, err
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			return hyperion.ExecResult{}, fmt.Errorf("bridge status %d: %s", resp.StatusCode, string(raw))
		}
		return hyperion.ExecResult{Stdout: string(raw), ExitCode: 0}, nil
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
	if endEv.Outcome != hyperion.TurnCompleted || endEv.Reply != "deploy finished" {
		t.Fatalf("unexpected TurnEndEvent: %+v", endEv)
	}
	if approvedCap.Load() != "demo.deploy" || capInvoked.Load() != 1 {
		t.Fatalf("expected demo.deploy approved and invoked once, got cap=%v invoked=%d", approvedCap.Load(), capInvoked.Load())
	}
	if !sawApprovalReq || !sawApprovalResolved || !sawHostCall {
		t.Fatalf("missing expected bridge events: req=%v resolved=%v hostCall=%v", sawApprovalReq, sawApprovalResolved, sawHostCall)
	}
}

func TestSDKBackendCallUsageContextWindowAndMaxStepsSynthesis(t *testing.T) {
	h := newSDKRPCHarness(t, sdk.WithMaxSteps(2))
	ctx := context.Background()

	// Initial state reflects anthropic/claude-sonnet context_window=200000.
	st0, err := h.client.GetState(ctx)
	if err != nil || st0.ContextWindow != 200000 {
		t.Fatalf("initial GetState = %+v, err=%v", st0, err)
	}

	// Turn 1: 2 tool-loop steps + 1 max-steps synthesis call = 3 EventUsage events with distinct CallUsage.
	var step atomic.Int32
	h.anthropicModel.setHandler(func(_ context.Context, req model.Request, onEvent func(model.StreamEvent)) (model.Response, error) {
		n := step.Add(1)
		switch n {
		case 1:
			return model.Response{
				Message: model.Message{
					Role: model.RoleAssistant,
					Blocks: []model.Block{{
						Kind:  model.BlockToolCall,
						ID:    "c1",
						Name:  "run_code",
						Input: json.RawMessage(`{"intent":"step 1","code":"console.log(1)"}`),
					}},
				},
				StopReason: "tool_use",
				Usage:      model.Usage{InputTokens: 10, OutputTokens: 5, CacheReadTokens: 2},
			}, nil
		case 2:
			return model.Response{
				Message: model.Message{
					Role: model.RoleAssistant,
					Blocks: []model.Block{{
						Kind:  model.BlockToolCall,
						ID:    "c2",
						Name:  "run_code",
						Input: json.RawMessage(`{"intent":"step 2","code":"console.log(2)"}`),
					}},
				},
				StopReason: "tool_use",
				Usage:      model.Usage{InputTokens: 25, OutputTokens: 8, CacheWriteTokens: 4},
			}, nil
		default:
			reply := "synthesized summary"
			onEvent(model.StreamEvent{Kind: model.StreamTextDelta, Text: reply})
			return model.Response{
				Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: reply}}},
				StopReason: "end_turn",
				Usage:      model.Usage{InputTokens: 40, OutputTokens: 12},
			}, nil
		}
	})

	var usages []UsageEvent
	end1, err := h.client.PromptAndWait(ctx, "trigger max steps", func(ev EventEnvelope) {
		if u, ok := ev.AsUsage(); ok {
			usages = append(usages, u)
		}
	})
	if err != nil {
		t.Fatalf("PromptAndWait(t1): %v", err)
	}
	if end1.Outcome != hyperion.TurnCompleted || end1.Reply != "synthesized summary" {
		t.Fatalf("unexpected t1 TurnEndEvent: %+v", end1)
	}
	if len(usages) != 3 {
		t.Fatalf("got %d UsageEvents, want 3: %+v", len(usages), usages)
	}
	wantCalls := []model.Usage{
		{InputTokens: 10, OutputTokens: 5, CacheReadTokens: 2},
		{InputTokens: 25, OutputTokens: 8, CacheWriteTokens: 4},
		{InputTokens: 40, OutputTokens: 12},
	}
	for i, want := range wantCalls {
		if usages[i].CallUsage != want {
			t.Fatalf("usage[%d].CallUsage = %+v, want %+v", i, usages[i].CallUsage, want)
		}
		if usages[i].ContextWindow != 200000 {
			t.Fatalf("usage[%d].ContextWindow = %d, want 200000", i, usages[i].ContextWindow)
		}
		if usages[i].TurnID != "t1" {
			t.Fatalf("usage[%d].TurnID = %q, want t1", i, usages[i].TurnID)
		}
	}
	if usages[2].TurnUsage != (model.Usage{InputTokens: 75, OutputTokens: 25, CacheReadTokens: 2, CacheWriteTokens: 4}) {
		t.Fatalf("unexpected TurnUsage on synthesis step: %+v", usages[2].TurnUsage)
	}

	// Switch to openai/gpt-5 (context_window=400000) and verify UsageEvent & GetState update.
	if _, err := h.client.SetModel(ctx, SetModelParams{Model: "openai/gpt-5"}); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	st1, err := h.client.GetState(ctx)
	if err != nil || st1.ContextWindow != 400000 {
		t.Fatalf("GetState after SetModel = %+v, err=%v", st1, err)
	}

	var t2Usages []UsageEvent
	if _, err := h.client.PromptAndWait(ctx, "second model", func(ev EventEnvelope) {
		if u, ok := ev.AsUsage(); ok {
			t2Usages = append(t2Usages, u)
		}
	}); err != nil {
		t.Fatalf("PromptAndWait(t2): %v", err)
	}
	if len(t2Usages) != 1 || t2Usages[0].ContextWindow != 400000 || t2Usages[0].CallUsage != (model.Usage{InputTokens: 20, OutputTokens: 10}) {
		t.Fatalf("unexpected t2 UsageEvents: %+v", t2Usages)
	}
}

func TestSDKBackendMultimodalPromptAndSteer(t *testing.T) {
	h := newSDKRPCHarness(t)
	ctx := context.Background()

	toolStarted := make(chan struct{})
	releaseTool := make(chan struct{})
	h.sandboxMu.Lock()
	h.sandboxExecFn = func(_ context.Context, _ hyperion.ExecRequest, _ func(hyperion.StreamChunk)) (hyperion.ExecResult, error) {
		close(toolStarted)
		<-releaseTool
		return hyperion.ExecResult{Stdout: "ok", ExitCode: 0}, nil
	}
	h.sandboxMu.Unlock()

	var (
		mu       sync.Mutex
		requests []model.Request
		callNum  int
	)
	h.anthropicModel.setHandler(func(_ context.Context, req model.Request, onEvent func(model.StreamEvent)) (model.Response, error) {
		mu.Lock()
		callNum++
		n := callNum
		requests = append(requests, req)
		mu.Unlock()

		if n == 1 {
			return model.Response{
				Message: model.Message{
					Role: model.RoleAssistant,
					Blocks: []model.Block{{
						Kind:  model.BlockToolCall,
						ID:    "call_mm_1",
						Name:  "run_code",
						Input: json.RawMessage(`{"intent":"pause for steer","code":"console.log(1)"}`),
					}},
				},
				StopReason: "tool_use",
			}, nil
		}
		reply := "saw images"
		onEvent(model.StreamEvent{Kind: model.StreamTextDelta, Text: reply})
		return model.Response{
			Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: reply}}},
			StopReason: "end_turn",
		}, nil
	})

	img1 := model.ImageBlock("image/png", "AQIDBA==")
	img2 := model.ImageBlock("image/jpeg", "/9j/4AAQ")

	endCh := make(chan TurnEndEvent, 1)
	h.client.Subscribe(func(ev EventEnvelope) {
		if te, ok := ev.AsTurnEnd(); ok && te.TurnID == "t1" {
			endCh <- te
		}
	})

	// Image-only prompt (empty message).
	p1, err := h.client.PromptWithParams(ctx, PromptParams{
		Message: "",
		Blocks:  []model.Block{img1},
	})
	if err != nil || p1.Disposition != DispositionStarted {
		t.Fatalf("PromptWithParams = %+v, err=%v", p1, err)
	}
	<-toolStarted

	// Image-only steer while turn is active.
	stRes, err := h.client.SteerWithParams(ctx, SteerParams{
		Message: "",
		Blocks:  []model.Block{img2},
	})
	if err != nil || stRes.Disposition != DispositionQueued {
		t.Fatalf("SteerWithParams = %+v, err=%v", stRes, err)
	}
	close(releaseTool)

	select {
	case te := <-endCh:
		if te.Outcome != hyperion.TurnCompleted || te.Reply != "saw images" {
			t.Fatalf("unexpected TurnEndEvent: %+v", te)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for multimodal turn_end")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) < 2 {
		t.Fatalf("expected at least 2 model calls, got %d", len(requests))
	}
	countImages := func(msgs []model.Message) int {
		n := 0
		for _, m := range msgs {
			for _, b := range m.Blocks {
				if b.Kind == model.BlockImage {
					n++
				}
			}
		}
		return n
	}
	if got := countImages(requests[0].Messages); got != 1 {
		t.Fatalf("expected 1 image in initial prompt request, got %d", got)
	}
	if got := countImages(requests[1].Messages); got != 2 {
		t.Fatalf("expected 2 images after multimodal steer, got %d", got)
	}
}

func TestSDKBackendNewAndSwitchSessionModeOverrides(t *testing.T) {
	h := newSDKRPCHarness(t)
	ctx := context.Background()

	var approvalCount atomic.Int32
	h.client.SetApprovalHandler(func(_ context.Context, req ApprovalRequestEvent) (bool, string) {
		approvalCount.Add(1)
		return true, "ok"
	})

	// Run one turn on sess-1 so it persists a trace before switching away.
	if _, err := h.client.PromptAndWait(ctx, "persist sess-1", nil); err != nil {
		t.Fatalf("PromptAndWait(sess-1): %v", err)
	}
	st1, err := h.client.GetState(ctx)
	if err != nil {
		t.Fatalf("GetState(sess-1): %v", err)
	}
	if err := os.WriteFile(filepath.Join(st1.WorkDir, "note.txt"), []byte("before\n"), 0o644); err != nil {
		t.Fatalf("write note.txt: %v", err)
	}

	// 1. new_session with read_only=true and approval_for_edits=false.
	roTrue := true
	editAppFalse := false
	st2, err := h.client.NewSession(ctx, NewSessionParams{
		ReadOnly:         &roTrue,
		ApprovalForEdits: &editAppFalse,
	})
	if err != nil || !st2.ReadOnly || st2.SessionID == st1.SessionID {
		t.Fatalf("NewSession(read_only=true) = %+v, err=%v", st2, err)
	}

	// 2. new_session with read_only=false and approval_for_edits=true -> edit_file requires approval.
	roFalse := false
	editAppTrue := true
	st3, err := h.client.NewSession(ctx, NewSessionParams{
		ReadOnly:         &roFalse,
		ApprovalForEdits: &editAppTrue,
	})
	if err != nil || st3.ReadOnly {
		t.Fatalf("NewSession(read_only=false, approval_for_edits=true) = %+v, err=%v", st3, err)
	}

	var editTurnStep atomic.Int32
	editInput := json.RawMessage(`{"intent":"Update note","path":"note.txt","edits":[{"old_text":"before","new_text":"after"}]}`)
	h.anthropicModel.setHandler(func(_ context.Context, _ model.Request, onEvent func(model.StreamEvent)) (model.Response, error) {
		if editTurnStep.Add(1) == 1 {
			return model.Response{
				Message: model.Message{
					Role: model.RoleAssistant,
					Blocks: []model.Block{{
						Kind:  model.BlockToolCall,
						ID:    "call_edit_1",
						Name:  "edit_file",
						Input: editInput,
					}},
				},
				StopReason: "tool_use",
			}, nil
		}
		reply := "edited"
		onEvent(model.StreamEvent{Kind: model.StreamTextDelta, Text: reply})
		return model.Response{
			Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: reply}}},
			StopReason: "end_turn",
		}, nil
	})

	if endEv, err := h.client.PromptAndWait(ctx, "write note.txt", nil); err != nil || endEv.Outcome != hyperion.TurnCompleted {
		t.Fatalf("PromptAndWait(edit_file) = %+v, err=%v", endEv, err)
	}
	if approvalCount.Load() != 1 {
		t.Fatalf("expected 1 edit_file approval request when approval_for_edits=true, got %d", approvalCount.Load())
	}

	// 3. switch_session back to sess-1 with read_only=true, model=openai/gpt-5, reasoning_effort=high, approval_for_edits=false.
	switched, err := h.client.SwitchSessionWithParams(ctx, SwitchSessionParams{
		SessionID:        st1.SessionID,
		Model:            "openai/gpt-5",
		ReasoningEffort:  "high",
		ReadOnly:         &roTrue,
		ApprovalForEdits: &editAppFalse,
	})
	if err != nil {
		t.Fatalf("SwitchSessionWithParams: %v", err)
	}
	if switched.SessionID != st1.SessionID || !switched.ReadOnly || switched.Model != "openai/gpt-5" || switched.ReasoningEffort != "high" || switched.ContextWindow != 400000 {
		t.Fatalf("unexpected SwitchSessionWithParams state: %+v", switched)
	}

	// 4. switch_session again with read_only=false and approval_for_edits=false -> edit_file runs WITHOUT approval!
	switchedRW, err := h.client.SwitchSessionWithParams(ctx, SwitchSessionParams{
		SessionID:        st1.SessionID,
		Model:            "anthropic/claude-sonnet",
		ReadOnly:         &roFalse,
		ApprovalForEdits: &editAppFalse,
	})
	if err != nil || switchedRW.ReadOnly || switchedRW.ContextWindow != 200000 {
		t.Fatalf("SwitchSessionWithParams(rw) = %+v, err=%v", switchedRW, err)
	}

	editTurnStep.Store(0)
	editInput = json.RawMessage(`{"intent":"Finalize note","path":"note.txt","edits":[{"old_text":"after","new_text":"final"}]}`)
	if endEv, err := h.client.PromptAndWait(ctx, "write note.txt again", nil); err != nil || endEv.Outcome != hyperion.TurnCompleted {
		t.Fatalf("PromptAndWait(edit_file no approval) = %+v, err=%v", endEv, err)
	}
	if approvalCount.Load() != 1 {
		t.Fatalf("expected approval count to remain 1 when approval_for_edits=false, got %d", approvalCount.Load())
	}
	gotContent, err := os.ReadFile(filepath.Join(st1.WorkDir, "note.txt"))
	if err != nil || string(gotContent) != "final\n" {
		t.Fatalf("unexpected note.txt content: %q, err=%v", string(gotContent), err)
	}
}

func TestSDKBackendSetModeAndSessionSafetyMode(t *testing.T) {
	h := newSDKRPCHarness(t)
	ctx := context.Background()

	// 1. Initial get_state reflects auto + bun.
	st0, err := h.client.GetState(ctx)
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	if st0.SafetyMode != hyperion.SafetyModeAuto || st0.SandboxRuntime != hyperion.SandboxRuntimeBun || st0.ReadOnly {
		t.Fatalf("unexpected initial mode state: %+v", st0)
	}

	// Persist initial session so switch_session can locate it later.
	if _, err := h.client.PromptAndWait(ctx, "seed session", nil); err != nil {
		t.Fatalf("PromptAndWait: %v", err)
	}
	origSessionID := st0.SessionID

	// 2. set_mode to readonly -> reflected in response and get_state.
	stRO, err := h.client.SetMode(ctx, SetModeParams{SafetyMode: hyperion.SafetyModeReadOnly})
	if err != nil {
		t.Fatalf("SetMode(readonly): %v", err)
	}
	if stRO.SafetyMode != hyperion.SafetyModeReadOnly || !stRO.ReadOnly || stRO.SandboxRuntime != hyperion.SandboxRuntimeBun {
		t.Fatalf("unexpected SetMode(readonly) state: %+v", stRO)
	}
	gotRO, err := h.client.GetState(ctx)
	if err != nil || gotRO.SafetyMode != hyperion.SafetyModeReadOnly || !gotRO.ReadOnly {
		t.Fatalf("GetState after SetMode(readonly) = %+v, err=%v", gotRO, err)
	}

	// 3. set_mode to turbo + quickjs -> reflected in response and get_state.
	stTurbo, err := h.client.SetMode(ctx, SetModeParams{
		SafetyMode:     hyperion.SafetyModeTurbo,
		SandboxRuntime: hyperion.SandboxRuntimeQuickJS,
	})
	if err != nil {
		t.Fatalf("SetMode(turbo, quickjs): %v", err)
	}
	if stTurbo.SafetyMode != hyperion.SafetyModeTurbo || stTurbo.ReadOnly || stTurbo.SandboxRuntime != hyperion.SandboxRuntimeQuickJS {
		t.Fatalf("unexpected SetMode(turbo, quickjs) state: %+v", stTurbo)
	}
	gotTurbo, err := h.client.GetState(ctx)
	if err != nil || gotTurbo.SafetyMode != hyperion.SafetyModeTurbo || gotTurbo.SandboxRuntime != hyperion.SandboxRuntimeQuickJS || gotTurbo.ReadOnly {
		t.Fatalf("GetState after SetMode(turbo, quickjs) = %+v, err=%v", gotTurbo, err)
	}

	// 4. Invalid set_mode -> invalid_args.
	if _, err := h.client.SetMode(ctx, SetModeParams{SafetyMode: "not-a-mode"}); err == nil {
		t.Fatal("expected invalid_args for invalid safety_mode")
	} else if rpcErr, ok := err.(*RPCError); !ok || rpcErr.Code != ErrCodeInvalidArgs {
		t.Fatalf("expected ErrCodeInvalidArgs, got %#v", err)
	}

	// 5. Busy rejection while a turn is active.
	turnStarted := make(chan struct{})
	releaseTurn := make(chan struct{})
	h.anthropicModel.setHandler(func(_ context.Context, _ model.Request, onEvent func(model.StreamEvent)) (model.Response, error) {
		close(turnStarted)
		<-releaseTurn
		onEvent(model.StreamEvent{Kind: model.StreamTextDelta, Text: "ok"})
		return model.Response{
			Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "ok"}}},
			StopReason: "end_turn",
		}, nil
	})
	turnDone := make(chan TurnEndEvent, 1)
	unsub := h.client.Subscribe(func(ev EventEnvelope) {
		if te, ok := ev.AsTurnEnd(); ok {
			turnDone <- te
		}
	})
	defer unsub()

	if _, err := h.client.Prompt(ctx, "in flight", StreamingReject); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	<-turnStarted
	if _, err := h.client.SetMode(ctx, SetModeParams{SafetyMode: hyperion.SafetyModeRequest}); err == nil {
		t.Fatal("expected busy error for SetMode during active turn")
	} else if rpcErr, ok := err.(*RPCError); !ok || rpcErr.Code != ErrCodeBusy {
		t.Fatalf("expected ErrCodeBusy, got %#v", err)
	}
	close(releaseTurn)
	<-turnDone
	h.anthropicModel.setHandler(nil)

	// 6. new_session with safety_mode + sandbox_runtime.
	created, err := h.client.NewSession(ctx, NewSessionParams{
		SafetyMode:     hyperion.SafetyModeRequest,
		SandboxRuntime: hyperion.SandboxRuntimeQuickJS,
	})
	if err != nil {
		t.Fatalf("NewSession(request, quickjs): %v", err)
	}
	if created.SafetyMode != hyperion.SafetyModeRequest || created.SandboxRuntime != hyperion.SandboxRuntimeQuickJS || created.ReadOnly {
		t.Fatalf("unexpected NewSession state: %+v", created)
	}

	// 7. switch_session with safety_mode + sandbox_runtime.
	switched, err := h.client.SwitchSessionWithParams(ctx, SwitchSessionParams{
		SessionID:      origSessionID,
		SafetyMode:     hyperion.SafetyModeReadOnly,
		SandboxRuntime: hyperion.SandboxRuntimeBun,
	})
	if err != nil {
		t.Fatalf("SwitchSessionWithParams(readonly, bun): %v", err)
	}
	if switched.SessionID != origSessionID || switched.SafetyMode != hyperion.SafetyModeReadOnly || switched.SandboxRuntime != hyperion.SandboxRuntimeBun || !switched.ReadOnly {
		t.Fatalf("unexpected SwitchSessionWithParams state: %+v", switched)
	}
	gotSwitched, err := h.client.GetState(ctx)
	if err != nil || gotSwitched.SafetyMode != hyperion.SafetyModeReadOnly || gotSwitched.SandboxRuntime != hyperion.SandboxRuntimeBun || !gotSwitched.ReadOnly {
		t.Fatalf("GetState after SwitchSessionWithParams = %+v, err=%v", gotSwitched, err)
	}
}

func TestSDKBackendStateReportsContextOccupancy(t *testing.T) {
	h := newSDKRPCHarness(t)
	ctx := context.Background()

	st0, err := h.client.GetState(ctx)
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	if st0.ContextWindow != 200000 {
		t.Fatalf("initial ContextWindow = %d, want 200000", st0.ContextWindow)
	}
	if st0.PromptTokens != 0 {
		t.Fatalf("initial PromptTokens = %d, want 0", st0.PromptTokens)
	}

	h.anthropicModel.setHandler(func(_ context.Context, _ model.Request, onEvent func(model.StreamEvent)) (model.Response, error) {
		onEvent(model.StreamEvent{Kind: model.StreamTextDelta, Text: "ok"})
		return model.Response{
			Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "ok"}}},
			StopReason: "end_turn",
			Usage:      model.Usage{InputTokens: 100, OutputTokens: 10, CacheReadTokens: 40},
		}, nil
	})

	var usageWindow int64
	if _, err := h.client.PromptAndWait(ctx, "hi", func(ev EventEnvelope) {
		if u, ok := ev.AsUsage(); ok {
			usageWindow = u.ContextWindow
		}
	}); err != nil {
		t.Fatalf("PromptAndWait: %v", err)
	}
	if usageWindow != 200000 {
		t.Fatalf("UsageEvent.ContextWindow = %d, want 200000", usageWindow)
	}

	st1, err := h.client.GetState(ctx)
	if err != nil {
		t.Fatalf("GetState after turn: %v", err)
	}
	// Occupancy is the last call's prompt size (input + cache read), not the cumulative ledger.
	if st1.PromptTokens != 140 {
		t.Fatalf("PromptTokens = %d, want 140", st1.PromptTokens)
	}
	if st1.ContextWindow != 200000 {
		t.Fatalf("ContextWindow after turn = %d, want 200000", st1.ContextWindow)
	}
}
