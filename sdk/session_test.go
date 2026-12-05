package sdk

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"hyperion"
	"hyperion/model"
)

type scriptedClient struct {
	provider string
	mu       sync.Mutex
	calls    []model.Request
	handler  func(ctx context.Context, callIdx int, req model.Request, onEvent func(model.StreamEvent)) (model.Response, error)
}

func (c *scriptedClient) Provider() string {
	if c.provider == "" {
		return APIOpenAI
	}
	return c.provider
}

func (c *scriptedClient) Stream(ctx context.Context, req model.Request, onEvent func(model.StreamEvent)) (model.Response, error) {
	c.mu.Lock()
	idx := len(c.calls)
	c.calls = append(c.calls, req)
	h := c.handler
	c.mu.Unlock()
	if h != nil {
		return h(ctx, idx, req, onEvent)
	}
	if onEvent != nil {
		onEvent(model.StreamEvent{Kind: model.StreamTextDelta, Text: "ok"})
	}
	return model.Response{
		Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "ok"}}},
		StopReason: "end_turn",
		Usage:      model.Usage{InputTokens: 10, OutputTokens: 3},
	}, nil
}

func (c *scriptedClient) recordedCalls() []model.Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]model.Request, len(c.calls))
	copy(out, c.calls)
	return out
}

func TestSessionSubmitPromptRaceFreeAbortAndStreamingBehavior(t *testing.T) {
	ctx := context.Background()

	t.Run("SubmitPrompt reserves slot and ActiveTurnID before returning and Abort cancels cleanly", func(t *testing.T) {
		started := make(chan struct{})
		client := &scriptedClient{
			provider: APIAnthropic,
			handler: func(callCtx context.Context, _ int, _ model.Request, _ func(model.StreamEvent)) (model.Response, error) {
				close(started)
				<-callCtx.Done()
				return model.Response{}, callCtx.Err()
			},
		}

		sess, _, err := Open(ctx,
			WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
			WithInMemory(),
			WithWorkDir(t.TempDir()),
			WithModelClient(client),
			WithModel("claude-test"),
			WithSandbox(&recordingSandbox{}),
		)
		if err != nil {
			t.Fatalf("Open failed: %v", err)
		}
		defer func() { _ = sess.Close(ctx) }()

		var (
			evMu   sync.Mutex
			events []hyperion.Event
		)
		unsub := sess.Subscribe(func(ev hyperion.Event) {
			evMu.Lock()
			events = append(events, ev)
			evMu.Unlock()
		})
		defer unsub()

		sub, err := sess.SubmitPrompt(ctx, "long prompt", StreamingReject, nil)
		if err != nil {
			t.Fatalf("SubmitPrompt failed: %v", err)
		}
		if sub.Disposition != DispositionStarted || sub.TurnID != "t1" || sub.Done == nil {
			t.Fatalf("unexpected PromptSubmission: %+v", sub)
		}

		// Immediately after SubmitPrompt returns, State must show Busy and ActiveTurnID == "t1".
		st := sess.State()
		if !st.Busy || st.ActiveTurnID != "t1" {
			t.Fatalf("expected Busy=true ActiveTurnID=t1 immediately after SubmitPrompt, got %+v", st)
		}

		// Close while busy must return ErrSessionBusy without poisoning later Close.
		if err := sess.Close(ctx); !errors.Is(err, hyperion.ErrSessionBusy) {
			t.Fatalf("expected ErrSessionBusy on Close while running, got %v", err)
		}

		// Concurrent SubmitPrompt with StreamingReject returns ErrSessionBusy.
		if _, err := sess.SubmitPrompt(ctx, "second", StreamingReject, nil); !errors.Is(err, hyperion.ErrSessionBusy) {
			t.Fatalf("expected ErrSessionBusy for StreamingReject, got %v", err)
		}

		// Queue steer & follow-up while busy, then verify ClearQueue returns exact items.
		if qSub, err := sess.SubmitPrompt(ctx, "steer msg", StreamingSteer, nil); err != nil || qSub.Disposition != DispositionQueued {
			t.Fatalf("StreamingSteer failed: sub=%+v err=%v", qSub, err)
		}
		if qSub, err := sess.SubmitPrompt(ctx, "followup msg", StreamingFollowUp, nil); err != nil || qSub.Disposition != DispositionQueued {
			t.Fatalf("StreamingFollowUp failed: sub=%+v err=%v", qSub, err)
		}
		steers, followUps := sess.ClearQueue()
		if len(steers) != 1 || steers[0] != "steer msg" || len(followUps) != 1 || followUps[0] != "followup msg" {
			t.Fatalf("ClearQueue returned steers=%v followUps=%v", steers, followUps)
		}

		// Wait for stream start, then Abort twice (second call must be idempotent false).
		<-started
		if !sess.Abort() {
			t.Fatal("first Abort() returned false")
		}
		if sess.Abort() {
			t.Fatal("second Abort() should be idempotent false")
		}

		outcome := <-sub.Done
		if !errors.Is(outcome.Err, context.Canceled) || outcome.Result.Outcome != hyperion.TurnCanceled || outcome.Result.TurnID != "t1" {
			t.Fatalf("unexpected canceled outcome: %+v", outcome)
		}
		if err := sess.WaitForIdle(ctx); err != nil {
			t.Fatalf("WaitForIdle failed: %v", err)
		}
		// Immediately after <-sub.Done, session must be idle and Close must succeed.
		if stAfter := sess.State(); stAfter.Busy || stAfter.ActiveTurnID != "" {
			t.Fatalf("expected idle state after <-sub.Done, got %+v", stAfter)
		}

		// Exactly one authoritative EventTurnEnd with TurnCanceled must have been emitted.
		evMu.Lock()
		turnEnds := 0
		for _, ev := range events {
			if ev.Kind == hyperion.EventTurnEnd {
				turnEnds++
				if ev.TurnID != "t1" || ev.Outcome != hyperion.TurnCanceled {
					t.Fatalf("unexpected EventTurnEnd: %+v", ev)
				}
			}
		}
		evMu.Unlock()
		if turnEnds != 1 {
			t.Fatalf("expected exactly 1 EventTurnEnd, got %d", turnEnds)
		}
		if err := sess.Close(ctx); err != nil {
			t.Fatalf("Close after idle failed: %v", err)
		}
		// Idempotent second Close.
		if err := sess.Close(ctx); err != nil {
			t.Fatalf("second Close failed: %v", err)
		}
	})

	t.Run("BeforeTurn rejection in SubmitPrompt still emits guaranteed EventTurnEnd", func(t *testing.T) {
		sess, _, err := Open(ctx,
			WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
			WithInMemory(),
			WithWorkDir(t.TempDir()),
			WithModelClient(&scriptedClient{}),
			WithSandbox(&recordingSandbox{}),
			WithHooks("reject-hook", Hooks{
				BeforeTurn: func(context.Context, int, *string) error {
					return errors.New("policy rejected prompt")
				},
			}),
		)
		if err != nil {
			t.Fatalf("Open failed: %v", err)
		}
		defer func() { _ = sess.Close(ctx) }()

		var subEnds, cbEnds []hyperion.Event
		var mu sync.Mutex
		sess.Subscribe(func(ev hyperion.Event) {
			if ev.Kind == hyperion.EventTurnEnd {
				mu.Lock()
				subEnds = append(subEnds, ev)
				mu.Unlock()
			}
		})

		sub, err := sess.SubmitPrompt(ctx, "blocked", StreamingReject, func(ev hyperion.Event) {
			if ev.Kind == hyperion.EventTurnEnd {
				mu.Lock()
				cbEnds = append(cbEnds, ev)
				mu.Unlock()
			}
		})
		if err != nil {
			t.Fatalf("SubmitPrompt failed: %v", err)
		}
		out := <-sub.Done
		if out.Err == nil || !strings.Contains(out.Err.Error(), "policy rejected prompt") || out.Result.Outcome != hyperion.TurnFailed {
			t.Fatalf("unexpected BeforeTurn failure outcome: %+v", out)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(subEnds) != 1 || len(cbEnds) != 1 || subEnds[0].TurnID != "t1" || subEnds[0].Outcome != hyperion.TurnFailed {
			t.Fatalf("expected single EventTurnEnd on both sub and callback: sub=%+v cb=%+v", subEnds, cbEnds)
		}
	})
}

func TestSessionSetModelCompactAndObservers(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceDir := t.TempDir()

	mr := NewInMemoryModelRuntime(
		ModelSpec{ID: "gw/model-a", RequestModel: "model-a", Provider: "gw", API: APIOpenAI, APIKey: "sk-a"},
		ModelSpec{ID: "gw/model-b", RequestModel: "model-b", Provider: "gw", API: APIAnthropic, APIKey: "sk-b"},
	)

	var builtModels []string
	var mu sync.Mutex
	factoryClient := &scriptedClient{
		provider: APIOpenAI,
		handler: func(_ context.Context, _ int, req model.Request, _ func(model.StreamEvent)) (model.Response, error) {
			// Return valid compartment JSON when summarizing compaction.
			if strings.Contains(req.System, "Summarize ONLY") {
				return model.Response{
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{{
							Kind: model.BlockText,
							Text: `{"importance":85,"p1":"Compacted summary preserving custom focus.","p2":"Compacted.","p3":"Compacted.","p4":"compact"}`,
						}},
					},
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 50, OutputTokens: 20},
				}, nil
			}
			return model.Response{
				Message: model.Message{
					Role:   model.RoleAssistant,
					Blocks: []model.Block{{Kind: model.BlockText, Text: "reply:" + req.Model + "\n" + strings.Repeat("context detail ", 800)}},
				},
				StopReason: "end_turn",
				Usage:      model.Usage{InputTokens: 40, OutputTokens: 15},
			}, nil
		},
	}
	mr.SetClientFactory(APIOpenAI, func(r ResolvedModel) (model.Client, error) {
		mu.Lock()
		builtModels = append(builtModels, r.RequestModel)
		mu.Unlock()
		return factoryClient, nil
	})
	mr.SetClientFactory(APIAnthropic, func(r ResolvedModel) (model.Client, error) {
		mu.Lock()
		builtModels = append(builtModels, r.RequestModel)
		mu.Unlock()
		return &scriptedClient{provider: APIAnthropic, handler: factoryClient.handler}, nil
	})

	var observedTraceTypes []string
	var obsMu sync.Mutex
	sess, _, err := Open(ctx,
		WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
		WithWorkDir(workDir),
		WithTraceDir(traceDir),
		WithModelRuntime(mr),
		WithModel("gw/model-a"),
		WithReasoningEffort("low"),
		WithSandbox(&recordingSandbox{}),
		WithTraceObservers(func(obs hyperion.TraceObservation) {
			obsMu.Lock()
			observedTraceTypes = append(observedTraceTypes, obs.EventType)
			obsMu.Unlock()
		}),
	)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	// Verify initial state, PromptSnapshot, EffectiveSessionEnv, and Core.
	if st := sess.State(); st.Model != "gw/model-a" || st.RequestModel != "model-a" || st.Provider != APIOpenAI || st.ReasoningEffort != "low" {
		t.Fatalf("unexpected initial state: %+v", st)
	}
	if sess.Core() == nil || !strings.Contains(sess.EffectiveSessionEnv(), "<session_env>") || sess.PromptSnapshot().SessionID == "" {
		t.Fatal("unexpected Core / EffectiveSessionEnv / PromptSnapshot")
	}

	// SetModelWithOptions switches model & effort and returns scrubbed spec.
	spec, err := sess.SetModelWithOptions(SetModelRequest{
		Query:           "gw/model-b",
		ReasoningEffort: "high",
	})
	if err != nil {
		t.Fatalf("SetModelWithOptions failed: %v", err)
	}
	if spec.ID != "gw/model-b" || spec.APIKey != "" || len(spec.Headers) != 0 {
		t.Fatalf("unexpected/unscrubbed ModelSpec returned: %+v", spec)
	}
	if st := sess.State(); st.Model != "gw/model-b" || st.RequestModel != "model-b" || st.Provider != APIAnthropic || st.ReasoningEffort != "high" {
		t.Fatalf("state not updated after SetModelWithOptions: %+v", st)
	}

	// SetModel(query) preserves current ReasoningEffort ("high").
	if _, err := sess.SetModel("gw/model-a"); err != nil {
		t.Fatalf("SetModel failed: %v", err)
	}
	if st := sess.State(); st.Model != "gw/model-a" || st.ReasoningEffort != "high" {
		t.Fatalf("SetModel did not preserve ReasoningEffort: %+v", st)
	}

	// SetReasoningEffort updates effort alone.
	if err := sess.SetReasoningEffort("medium"); err != nil {
		t.Fatalf("SetReasoningEffort failed: %v", err)
	}
	if sess.State().ReasoningEffort != "medium" {
		t.Fatalf("ReasoningEffort = %q, want medium", sess.State().ReasoningEffort)
	}

	// SetModelClient switches directly.
	if err := sess.SetModelClient(factoryClient, "direct-model", "xhigh"); err != nil {
		t.Fatalf("SetModelClient failed: %v", err)
	}
	if st := sess.State(); st.Model != "direct-model" || st.RequestModel != "direct-model" || st.ReasoningEffort != "xhigh" {
		t.Fatalf("unexpected state after SetModelClient: %+v", st)
	}

	// Run 4 heavy turns so CompactWithInstructions has enough history to summarize.
	pad := strings.Repeat("detailed workspace log entry ", 800)
	for i := range 4 {
		if _, err := sess.Prompt(ctx, "turn "+string(rune('1'+i))+"\n"+pad, nil); err != nil {
			t.Fatalf("Prompt %d failed: %v", i+1, err)
		}
	}
	if len(sess.Messages()) == 0 {
		t.Fatal("expected non-empty Messages() after turns")
	}

	compRes, err := sess.CompactWithInstructions(ctx, "PRESERVE_CUSTOM_SQL_MARKER")
	if err != nil {
		t.Fatalf("CompactWithInstructions failed: %v", err)
	}
	if !compRes.Performed {
		t.Fatalf("expected compaction Performed=true, got %+v", compRes)
	}
	calls := factoryClient.recordedCalls()
	lastReq := calls[len(calls)-1]
	foundMarker := false
	for _, msg := range lastReq.Messages {
		for _, blk := range msg.Blocks {
			if strings.Contains(blk.Text, "PRESERVE_CUSTOM_SQL_MARKER") {
				foundMarker = true
			}
		}
	}
	if !foundMarker && !strings.Contains(lastReq.System, "PRESERVE_CUSTOM_SQL_MARKER") {
		t.Fatalf("expected custom compaction instructions in summarizer request")
	}

	obsMu.Lock()
	sawObs := len(observedTraceTypes)
	obsMu.Unlock()
	if sawObs == 0 {
		t.Fatal("expected TraceObserver to receive trace events")
	}
}

func TestSessionMultimodalBlocks(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceDir := t.TempDir()

	inFlight := make(chan struct{})
	releaseFirst := make(chan struct{})
	var callNum atomic.Int32
	client := &scriptedClient{
		provider: APIAnthropic,
		handler: func(_ context.Context, _ int, req model.Request, _ func(model.StreamEvent)) (model.Response, error) {
			n := callNum.Add(1)
			if n == 1 {
				close(inFlight)
				<-releaseFirst
			}
			return model.Response{
				Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "saw-blocks"}}},
				StopReason: "end_turn",
			}, nil
		},
	}

	mr := NewInMemoryModelRuntime(ModelSpec{ID: "gw/mm", RequestModel: "mm", Provider: "gw", API: APIAnthropic, APIKey: "sk-mm"})
	mr.SetClientFactory(APIAnthropic, func(ResolvedModel) (model.Client, error) { return client, nil })

	sess, _, err := Open(ctx,
		WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
		WithWorkDir(workDir),
		WithTraceDir(traceDir),
		WithModelRuntime(mr),
		WithModel("gw/mm"),
		WithSandbox(&recordingSandbox{}),
	)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	img := model.ImageBlock("image/png", "iVBORw0KGgo=")
	if _, err := sess.SubmitPromptWithBlocks(ctx, "", nil, StreamingReject, nil); err == nil {
		t.Fatal("expected empty text with nil blocks to fail")
	}

	sub, err := sess.SubmitPromptWithBlocks(ctx, "", []model.Block{img}, StreamingReject, nil)
	if err != nil {
		t.Fatalf("SubmitPromptWithBlocks failed: %v", err)
	}
	<-inFlight

	// Queue image-only steer and follow-up via SubmitPromptWithBlocks & direct helpers while busy.
	qSub, err := sess.SubmitPromptWithBlocks(ctx, "", []model.Block{model.ImageBlock("image/jpeg", "/9j/4AAQ")}, StreamingSteer, nil)
	if err != nil || qSub.Disposition != DispositionQueued {
		t.Fatalf("SubmitPromptWithBlocks steer = %+v, err=%v", qSub, err)
	}
	if err := sess.FollowUpWithBlocks("after", []model.Block{model.ImageBlock("image/webp", "UklGRg==")}); err != nil {
		t.Fatalf("FollowUpWithBlocks failed: %v", err)
	}
	if st := sess.State(); st.PendingSteering != 1 || st.PendingFollowUp != 1 {
		t.Fatalf("unexpected pending counts: %+v", st)
	}
	close(releaseFirst)

	out := <-sub.Done
	if out.Err != nil || out.Result.Outcome != hyperion.TurnCompleted {
		t.Fatalf("SubmitPromptWithBlocks outcome = %+v", out)
	}

	calls := client.recordedCalls()
	if len(calls) != 3 {
		t.Fatalf("expected 3 model calls (initial + steer + follow-up), got %d", len(calls))
	}
	if _, err := sess.PromptWithBlocks(ctx, "second", []model.Block{img}, nil); err != nil {
		t.Fatalf("PromptWithBlocks failed: %v", err)
	}
}
