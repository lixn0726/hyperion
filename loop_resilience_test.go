package hyperion

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"hyperion/model"
)

func TestRunTurnEmitsModelRetryEvent(t *testing.T) {
	client := &fakeModel{
		provider: "test",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
						Message: model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "done"}}},
					}, []model.StreamEvent{{
						Kind:  model.StreamRetry,
						Retry: &model.StreamRetryInfo{Attempt: 1, MaxAttempts: 3, DelayMS: 25, Reason: "temporary upstream failure"},
					}}, nil
			},
		},
	}
	sess, err := NewSession(client, &fakeSandbox{spec: SandboxSpec{Name: "fake"}}, Config{Model: "test", WorkDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	var retry Event
	_, err = sess.RunTurn(context.Background(), "hello", func(ev Event) {
		if ev.Kind == EventModelRetry {
			retry = ev
		}
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if retry.ModelRetry == nil || retry.Turn != 1 || retry.TurnID != "t1" {
		t.Fatalf("unexpected retry event envelope: %+v", retry)
	}
	if retry.ModelRetry.Attempt != 1 || retry.ModelRetry.DelayMS != 25 || retry.ModelRetry.Reason != "temporary upstream failure" {
		t.Fatalf("unexpected retry payload: %+v", retry.ModelRetry)
	}
}

func TestMaxTokensTruncatedToolCallsNotExecuted(t *testing.T) {
	ctx := context.Background()
	sb := &fakeSandbox{
		spec: SandboxSpec{Name: "fake"},
	}
	cm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{
								Kind:  model.BlockToolCall,
								ID:    "tc-trunc-1",
								Name:  "run_code",
								Input: json.RawMessage(`{"intent":"truncated","code":"console.log(1)"}`),
							},
							{
								Kind:  model.BlockToolCall,
								ID:    "tc-trunc-2",
								Name:  "run_code",
								Input: json.RawMessage(`{"intent":"truncated2","code":"console.log(2)"}`),
							},
						},
					},
					StopReason: "max_tokens",
				}, nil, nil
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				r1 := lastToolResult(t, req.Messages, "tc-trunc-1")
				r2 := lastToolResult(t, req.Messages, "tc-trunc-2")
				if !r1.IsError || !strings.Contains(r1.Text, "max_tokens") {
					t.Fatalf("expected truncated error tool result for tc-trunc-1, got %+v", r1)
				}
				if !r2.IsError || !strings.Contains(r2.Text, "max_tokens") {
					t.Fatalf("expected truncated error tool result for tc-trunc-2, got %+v", r2)
				}
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Recovered shorter response."}},
					},
					StopReason: "end_turn",
				}, nil, nil
			},
		},
	}

	sess, err := NewSession(cm, sb, Config{
		Model:   "claude-test",
		WorkDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	res, err := sess.RunTurn(ctx, "do big work", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Reply != "Recovered shorter response." {
		t.Fatalf("unexpected reply: %q", res.Reply)
	}
	if res.Steps != 0 {
		t.Fatalf("expected 0 sandbox steps executed on max_tokens truncation, got %d", res.Steps)
	}
	if len(sb.reqs) != 0 {
		t.Fatalf("expected fakeSandbox never called on max_tokens truncation, got %d calls", len(sb.reqs))
	}
}

func TestStreamStepErrorRollsBackUnansweredPrompt(t *testing.T) {
	ctx := context.Background()
	traceRoot := t.TempDir()
	networkErr := errors.New("502 bad gateway")

	cm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{}, nil, networkErr
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				if len(req.Messages) != 1 || req.Messages[0].Role != model.RoleUser {
					t.Fatalf("expected rolled-back clean history with 1 user message, got %+v", req.Messages)
				}
				if !strings.Contains(req.Messages[0].Blocks[0].Text, "retry prompt") {
					t.Fatalf("expected retry prompt text, got %q", req.Messages[0].Blocks[0].Text)
				}
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Recovered after rollback."}},
					},
					StopReason: "end_turn",
				}, nil, nil
			},
		},
	}

	sess, err := NewSession(cm, &fakeSandbox{spec: SandboxSpec{Name: "fake"}}, Config{
		Model:     "claude-test",
		WorkDir:   t.TempDir(),
		TraceDir:  traceRoot,
		SessionID: "sess-rollback",
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	if _, err := sess.RunTurn(ctx, "first attempt", nil); !errors.Is(err, networkErr) {
		t.Fatalf("expected %v, got %v", networkErr, err)
	}
	if sess.MessageCount() != 0 {
		t.Fatalf("expected MessageCount() == 0 after unanswered streamStep rollback, got %d", sess.MessageCount())
	}

	res, err := sess.RunTurn(ctx, "retry prompt", nil)
	if err != nil {
		t.Fatalf("retry RunTurn failed: %v", err)
	}
	if res.Reply != "Recovered after rollback." {
		t.Fatalf("unexpected reply: %q", res.Reply)
	}
	if sess.MessageCount() != 2 {
		t.Fatalf("expected 2 messages (user + assistant) after retry, got %d", sess.MessageCount())
	}
}

func TestMidBatchCancelForwardCompletesToolResults(t *testing.T) {
	turnCtx, cancelTurn := context.WithCancel(context.Background())
	traceRoot := t.TempDir()

	sb := &fakeSandbox{
		spec: SandboxSpec{Name: "fake"},
		results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{Stdout: "first-ok\n", ExitCode: 0}, nil, nil
			},
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				cancelTurn()
				return ExecResult{}, nil, context.Canceled
			},
		},
	}

	cm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				a1, _ := json.Marshal(runCodeArgs{Intent: "step 1", Code: `console.log(1)`})
				a2, _ := json.Marshal(runCodeArgs{Intent: "step 2", Code: `console.log(2)`})
				a3, _ := json.Marshal(runCodeArgs{Intent: "step 3", Code: `console.log(3)`})
				return model.Response{
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{Kind: model.BlockToolCall, ID: "tc-1", Name: "run_code", Input: a1},
							{Kind: model.BlockToolCall, ID: "tc-2", Name: "run_code", Input: a2},
							{Kind: model.BlockToolCall, ID: "tc-3", Name: "run_code", Input: a3},
						},
					},
					StopReason: "tool_use",
				}, nil, nil
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				// Next RunTurn in the SAME session must receive 3 matched tool_results before the new user prompt.
				if len(req.Messages) != 4 {
					t.Fatalf("expected 4 messages (user, assistant[3 calls], user[3 results], user[next]), got %d", len(req.Messages))
				}
				trBlocks := req.Messages[2].Blocks
				if len(trBlocks) != 3 {
					t.Fatalf("expected 3 paired tool_results, got %d (%+v)", len(trBlocks), trBlocks)
				}
				if trBlocks[0].ToolUseID != "tc-1" || trBlocks[0].IsError || !strings.Contains(trBlocks[0].Text, "first-ok") {
					t.Fatalf("unexpected tc-1 tool result: %+v", trBlocks[0])
				}
				for idx, id := range []string{"tc-2", "tc-3"} {
					blk := trBlocks[idx+1]
					if blk.ToolUseID != id || !blk.IsError || !strings.Contains(blk.Text, "aborted") {
						t.Fatalf("expected synthetic aborted tool_result for %s, got %+v", id, blk)
					}
				}
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Continued cleanly in same session."}},
					},
					StopReason: "end_turn",
				}, nil, nil
			},
		},
	}

	sess, err := NewSession(cm, sb, Config{
		Model:     "claude-test",
		WorkDir:   t.TempDir(),
		TraceDir:  traceRoot,
		SessionID: "sess-forward-complete",
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	_, err = sess.RunTurn(turnCtx, "run three steps", nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if sess.MessageCount() != 3 {
		t.Fatalf("expected 3 messages (user + assistant + paired tool_results), got %d", sess.MessageCount())
	}

	res2, err := sess.RunTurn(context.Background(), "continue after cancel", nil)
	if err != nil {
		t.Fatalf("subsequent RunTurn failed: %v", err)
	}
	if res2.Reply != "Continued cleanly in same session." {
		t.Fatalf("unexpected reply: %q", res2.Reply)
	}
	if err := sess.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	insp, err := InspectTrace(traceRoot, "sess-forward-complete")
	if err != nil {
		t.Fatalf("InspectTrace: %v", err)
	}
	var toolResultsCount int
	for _, ev := range insp.Events {
		if ev.Type == "tool_results" {
			toolResultsCount = len(ev.Blocks)
		}
	}
	if toolResultsCount != 3 {
		t.Fatalf("expected 3 tool_results persisted in trace.jsonl, got %d", toolResultsCount)
	}
}

func TestSteeringAndFollowUpDualQueues(t *testing.T) {
	ctx := context.Background()
	var sess *Session

	if err := (&Session{}).Steer("   "); err == nil {
		t.Fatal("expected empty steering message to fail")
	}
	if err := (&Session{}).FollowUp("  "); err == nil {
		t.Fatal("expected empty follow-up message to fail")
	}

	sb := &fakeSandbox{
		spec: SandboxSpec{Name: "fake"},
		results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				// Queue mid-turn steering while a tool executes, plus two follow-ups for after inner loop settles.
				if err := sess.Steer("steer-during-tool"); err != nil {
					t.Errorf("Steer during tool: %v", err)
				}
				if err := sess.FollowUp("followup-1"); err != nil {
					t.Errorf("FollowUp 1: %v", err)
				}
				if err := sess.FollowUp("followup-2"); err != nil {
					t.Errorf("FollowUp 2: %v", err)
				}
				return ExecResult{Stdout: "tool-1\n", ExitCode: 0}, nil, nil
			},
		},
	}

	var callOrder []string
	cm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				callOrder = append(callOrder, "llm-1:initial")
				args, _ := json.Marshal(runCodeArgs{Intent: "run step 1", Code: `console.log(1)`})
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockToolCall, ID: "tc-q1", Name: "run_code", Input: args}},
					},
					StopReason: "tool_use",
				}, nil, nil
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				last := req.Messages[len(req.Messages)-1]
				if extractText(last) != "steer-during-tool" {
					t.Fatalf("expected steering message right after tool_results, got %+v", last)
				}
				callOrder = append(callOrder, "llm-2:after-steer1")
				// Queue one more steering message right as the model tries to return final text.
				if err := sess.Steer("steer-before-exit"); err != nil {
					t.Errorf("Steer before exit: %v", err)
				}
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Inner reply 1"}},
					},
					StopReason: "end_turn",
				}, nil, nil
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				last := req.Messages[len(req.Messages)-1]
				if extractText(last) != "steer-before-exit" {
					t.Fatalf("expected second steering message to prevent exit, got %+v", last)
				}
				callOrder = append(callOrder, "llm-3:after-steer2")
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Inner settled"}},
					},
					StopReason: "end_turn",
				}, nil, nil
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				last := req.Messages[len(req.Messages)-1]
				if extractText(last) != "followup-1" {
					t.Fatalf("expected followup-1 after inner loop settled, got %+v", last)
				}
				callOrder = append(callOrder, "llm-4:followup-1")
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "FollowUp 1 reply"}},
					},
					StopReason: "end_turn",
				}, nil, nil
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				last := req.Messages[len(req.Messages)-1]
				if extractText(last) != "followup-2" {
					t.Fatalf("expected followup-2 in FIFO order, got %+v", last)
				}
				callOrder = append(callOrder, "llm-5:followup-2")
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Final after followup-2"}},
					},
					StopReason: "end_turn",
				}, nil, nil
			},
		},
	}

	var err error
	sess, err = NewSession(cm, sb, Config{
		Model:   "claude-test",
		WorkDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	var queueEvents []string
	res, err := sess.RunTurn(ctx, "initial prompt", func(ev Event) {
		if ev.Kind == EventSteering || ev.Kind == EventFollowUp {
			queueEvents = append(queueEvents, string(ev.Kind)+":"+ev.Text)
		}
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Reply != "Final after followup-2" {
		t.Fatalf("unexpected final reply: %q", res.Reply)
	}
	if sess.PendingSteering() != 0 || sess.PendingFollowUp() != 0 {
		t.Fatalf("expected queues drained, got steering=%d followUp=%d", sess.PendingSteering(), sess.PendingFollowUp())
	}

	wantOrder := []string{
		"llm-1:initial",
		"llm-2:after-steer1",
		"llm-3:after-steer2",
		"llm-4:followup-1",
		"llm-5:followup-2",
	}
	if !slices.Equal(callOrder, wantOrder) {
		t.Fatalf("callOrder = %v, want %v", callOrder, wantOrder)
	}
	wantEvents := []string{
		"steering:steer-during-tool",
		"steering:steer-before-exit",
		"follow_up:followup-1",
		"follow_up:followup-2",
	}
	if !slices.Equal(queueEvents, wantEvents) {
		t.Fatalf("queueEvents = %v, want %v", queueEvents, wantEvents)
	}
}

func TestQueueConcurrencyRace(t *testing.T) {
	ctx := context.Background()
	var sess *Session
	sb := &fakeSandbox{
		spec: SandboxSpec{Name: "fake"},
		results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				var wg sync.WaitGroup
				for i := 0; i < 4; i++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						_ = sess.Steer("concurrent-steer")
						_ = sess.PendingSteering()
						_ = sess.FollowUp("concurrent-followup")
						_ = sess.PendingFollowUp()
					}()
				}
				wg.Wait()
				return ExecResult{Stdout: "ok\n", ExitCode: 0}, nil, nil
			},
		},
	}

	cm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				args, _ := json.Marshal(runCodeArgs{Intent: "step", Code: `console.log(1)`})
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockToolCall, ID: "tc-r1", Name: "run_code", Input: args}},
					},
					StopReason: "tool_use",
				}, nil, nil
			},
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "done"}},
					},
					StopReason: "end_turn",
				}, nil, nil
			},
		},
	}

	var err error
	sess, err = NewSession(cm, sb, Config{
		Model:    "claude-test",
		WorkDir:  t.TempDir(),
		MaxSteps: 10,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	// Drain until all 4 queued follow-ups also complete.
	for i := 0; i < 4; i++ {
		cm.responses = append(cm.responses, func(model.Request) (model.Response, []model.StreamEvent, error) {
			return model.Response{
				Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "ok"}}},
				StopReason: "end_turn",
			}, nil, nil
		})
	}

	if _, err := sess.RunTurn(ctx, "race test", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if sess.PendingSteering() != 0 || sess.PendingFollowUp() != 0 {
		t.Fatalf("expected all concurrent queues drained, got steering=%d followUp=%d", sess.PendingSteering(), sess.PendingFollowUp())
	}
}

func TestMidBatchSteeringSkipsRemainingToolCalls(t *testing.T) {
	ctx := context.Background()
	traceRoot := t.TempDir()
	var sess *Session

	sb := &fakeSandbox{
		spec: SandboxSpec{Name: "fake"},
		results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				if err := sess.Steer("stop remaining steps and summarize"); err != nil {
					t.Errorf("Steer during tc-1: %v", err)
				}
				return ExecResult{Stdout: "step-1-ok\n", ExitCode: 0}, nil, nil
			},
		},
	}

	cm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				a1, _ := json.Marshal(runCodeArgs{Intent: "step 1", Code: `console.log(1)`})
				a2, _ := json.Marshal(runCodeArgs{Intent: "step 2", Code: `console.log(2)`})
				a3, _ := json.Marshal(runCodeArgs{Intent: "step 3", Code: `console.log(3)`})
				return model.Response{
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{Kind: model.BlockToolCall, ID: "tc-1", Name: "run_code", Input: a1},
							{Kind: model.BlockToolCall, ID: "tc-2", Name: "run_code", Input: a2},
							{Kind: model.BlockToolCall, ID: "tc-3", Name: "run_code", Input: a3},
						},
					},
					StopReason: "tool_use",
				}, nil, nil
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				if len(req.Messages) != 4 {
					t.Fatalf("expected 4 messages (user, assistant[3 calls], user[3 results], user[steer]), got %d", len(req.Messages))
				}
				trBlocks := req.Messages[2].Blocks
				if len(trBlocks) != 3 {
					t.Fatalf("expected 3 paired tool_results, got %d (%+v)", len(trBlocks), trBlocks)
				}
				if trBlocks[0].ToolUseID != "tc-1" || trBlocks[0].IsError || !strings.Contains(trBlocks[0].Text, "step-1-ok") {
					t.Fatalf("unexpected tc-1 tool result: %+v", trBlocks[0])
				}
				for idx, id := range []string{"tc-2", "tc-3"} {
					blk := trBlocks[idx+1]
					if blk.ToolUseID != id || !blk.IsError || !strings.Contains(blk.Text, "skipped") || !strings.Contains(blk.Text, "steering") {
						t.Fatalf("expected synthetic skipped-for-steering tool_result for %s, got %+v", id, blk)
					}
				}
				steerMsg := req.Messages[3]
				if steerMsg.Role != model.RoleUser || extractText(steerMsg) != "stop remaining steps and summarize" {
					t.Fatalf("expected steering user message after tool_results, got %+v", steerMsg)
				}
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Summarized after step 1."}},
					},
					StopReason: "end_turn",
				}, nil, nil
			},
		},
	}

	var err error
	sess, err = NewSession(cm, sb, Config{
		Model:     "claude-test",
		WorkDir:   t.TempDir(),
		TraceDir:  traceRoot,
		SessionID: "sess-mid-batch-steer",
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	var steered []string
	res, err := sess.RunTurn(ctx, "run three steps", func(ev Event) {
		if ev.Kind == EventSteering {
			steered = append(steered, ev.Text)
		}
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Reply != "Summarized after step 1." {
		t.Fatalf("unexpected reply: %q", res.Reply)
	}
	if len(sb.reqs) != 1 || res.Steps != 1 || sess.StepCount() != 1 || sess.PendingSteering() != 0 {
		t.Fatalf("expected exactly 1 step executed and steering drained, got reqs=%d res.Steps=%d StepCount=%d pending=%d",
			len(sb.reqs), res.Steps, sess.StepCount(), sess.PendingSteering())
	}
	if !slices.Equal(steered, []string{"stop remaining steps and summarize"}) {
		t.Fatalf("unexpected steering events: %v", steered)
	}
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	insp, err := InspectTrace(traceRoot, "sess-mid-batch-steer")
	if err != nil {
		t.Fatalf("InspectTrace: %v", err)
	}
	var codeSteps, toolResultsCount int
	for _, ev := range insp.Events {
		switch ev.Type {
		case "code_step":
			codeSteps++
		case "tool_results":
			toolResultsCount = len(ev.Blocks)
		}
	}
	if codeSteps != 1 {
		t.Fatalf("expected 1 code_step event in trace.jsonl, got %d", codeSteps)
	}
	if toolResultsCount != 3 {
		t.Fatalf("expected 3 tool_results blocks in trace.jsonl, got %d", toolResultsCount)
	}
}

func TestSteeringQueuedDuringStreamSkipsEntireToolBatch(t *testing.T) {
	ctx := context.Background()
	var sess *Session
	sb := &fakeSandbox{spec: SandboxSpec{Name: "fake"}}

	cm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				if err := sess.Steer("abort that plan"); err != nil {
					t.Errorf("Steer during stream: %v", err)
				}
				a1, _ := json.Marshal(runCodeArgs{Intent: "step a", Code: `console.log("a")`})
				a2, _ := json.Marshal(runCodeArgs{Intent: "step b", Code: `console.log("b")`})
				return model.Response{
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{Kind: model.BlockToolCall, ID: "tc-a", Name: "run_code", Input: a1},
							{Kind: model.BlockToolCall, ID: "tc-b", Name: "run_code", Input: a2},
						},
					},
					StopReason: "tool_use",
				}, nil, nil
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				if len(req.Messages) != 4 {
					t.Fatalf("expected 4 messages, got %d", len(req.Messages))
				}
				trBlocks := req.Messages[2].Blocks
				if len(trBlocks) != 2 {
					t.Fatalf("expected 2 paired tool_results, got %d", len(trBlocks))
				}
				for idx, id := range []string{"tc-a", "tc-b"} {
					blk := trBlocks[idx]
					if blk.ToolUseID != id || !blk.IsError || !strings.Contains(blk.Text, "skipped") || !strings.Contains(blk.Text, "steering") {
						t.Fatalf("expected skipped tool_result for %s, got %+v", id, blk)
					}
				}
				steerMsg := req.Messages[3]
				if steerMsg.Role != model.RoleUser || extractText(steerMsg) != "abort that plan" {
					t.Fatalf("expected steering user message, got %+v", steerMsg)
				}
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Aborted plan as requested."}},
					},
					StopReason: "end_turn",
				}, nil, nil
			},
		},
	}

	var err error
	sess, err = NewSession(cm, sb, Config{
		Model:   "claude-test",
		WorkDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	res, err := sess.RunTurn(ctx, "start plan", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Reply != "Aborted plan as requested." {
		t.Fatalf("unexpected reply: %q", res.Reply)
	}
	if len(sb.reqs) != 0 || res.Steps != 0 || sess.StepCount() != 0 || sess.PendingSteering() != 0 {
		t.Fatalf("expected 0 sandbox calls/steps and drained steering, got reqs=%d res.Steps=%d StepCount=%d pending=%d",
			len(sb.reqs), res.Steps, sess.StepCount(), sess.PendingSteering())
	}
}

func TestSynthesizeOnMaxStepsGracefulFinalTurnAndResume(t *testing.T) {
	ctx := context.Background()
	traceRoot := t.TempDir()
	workDir := t.TempDir()
	sessionID := "sess-max-steps-synth"

	sb := &fakeSandbox{
		spec: SandboxSpec{Name: "fake"},
		results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{Stdout: "EVIDENCE_FACT_ALPHA\n", ExitCode: 0}, nil, nil
			},
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{Stdout: "EVIDENCE_FACT_BETA\n", ExitCode: 0}, nil, nil
			},
		},
	}

	cm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			// Iteration 1 (step 1 of 2): tool call.
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				if len(req.Tools) == 0 {
					t.Fatalf("expected tools enabled on step 1")
				}
				a1, _ := json.Marshal(runCodeArgs{Intent: "gather alpha", Code: `console.log("alpha")`})
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockToolCall, ID: "tc-s1", Name: "run_code", Input: a1}},
					},
					StopReason: "tool_use",
					Usage:      model.Usage{InputTokens: 100, OutputTokens: 20},
				}, nil, nil
			},
			// Iteration 2 (step 2 of 2): tool call exhausts MaxSteps=2.
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				a2, _ := json.Marshal(runCodeArgs{Intent: "gather beta", Code: `console.log("beta")`})
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockToolCall, ID: "tc-s2", Name: "run_code", Input: a2}},
					},
					StopReason: "tool_use",
					Usage:      model.Usage{InputTokens: 150, OutputTokens: 25},
				}, nil, nil
			},
			// Final synthesis call (step budget exhausted): tools[] kept identical to normal steps
			// to preserve the cache prefix; the synthesis prompt suppresses tool calls instead.
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				if len(req.Tools) == 0 {
					t.Fatal("expected non-empty Tools on final synthesis step (cache-prefix preservation)")
				}
				lastMsg := req.Messages[len(req.Messages)-1]
				if lastMsg.Role != model.RoleUser || !strings.Contains(extractText(lastMsg), "[Step budget reached: do not call any more tools.") {
					t.Fatalf("expected transient synthesis prompt as final user message, got %+v", lastMsg)
				}
				reply := "Synthesized report with EVIDENCE_FACT_ALPHA and EVIDENCE_FACT_BETA."
				// Also include a stray BlockToolCall to verify sanitizeSynthesisMessage strips it cleanly.
				strayArgs, _ := json.Marshal(runCodeArgs{Intent: "ignored", Code: `console.log("never")`})
				return model.Response{
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{Kind: model.BlockText, Text: reply},
							{Kind: model.BlockToolCall, ID: "tc-stray", Name: "run_code", Input: strayArgs},
						},
					},
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 200, OutputTokens: 60},
				}, []model.StreamEvent{{Kind: model.StreamTextDelta, Text: reply}}, nil
			},
		},
	}

	sess, err := NewSession(cm, sb, Config{
		Model:                "claude-test",
		WorkDir:              workDir,
		TraceDir:             traceRoot,
		SessionID:            sessionID,
		MaxSteps:             2,
		SynthesizeOnMaxSteps: true,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	var streamed strings.Builder
	res, err := sess.RunTurn(ctx, "Audit alpha and beta.", func(ev Event) {
		if ev.Kind == EventTextDelta {
			streamed.WriteString(ev.Text)
		}
	})
	if err != nil {
		t.Fatalf("expected graceful synthesis instead of ErrMaxStepsReached, got err=%v", err)
	}
	wantReply := "Synthesized report with EVIDENCE_FACT_ALPHA and EVIDENCE_FACT_BETA."
	if res.StopReason != "max_steps_synthesized" || res.Reply != wantReply || streamed.String() != wantReply {
		t.Fatalf("unexpected synthesis result: res=%+v streamed=%q", res, streamed.String())
	}
	if res.Steps != 2 || len(sb.reqs) != 2 {
		t.Fatalf("expected exactly 2 sandbox steps executed, got res.Steps=%d sb.reqs=%d", res.Steps, len(sb.reqs))
	}
	wantUsage := model.Usage{InputTokens: 450, OutputTokens: 105}
	if res.Usage != wantUsage {
		t.Fatalf("Usage = %+v, want %+v", res.Usage, wantUsage)
	}
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Resume session for Turn 2 and verify clean message pairing without transient synthesis prompt clutter or stray tool_call.
	cm2 := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				for idx, msg := range req.Messages {
					if strings.Contains(extractText(msg), "[Step budget reached:") {
						t.Fatalf("transient synthesis prompt leaked into Turn 2 message[%d]: %+v", idx, msg)
					}
					for _, blk := range msg.Blocks {
						if blk.Kind == model.BlockToolCall && blk.ID == "tc-stray" {
							t.Fatalf("unpaired stray tool_call leaked into Turn 2 history: %+v", msg)
						}
					}
				}
				prevAssistant := req.Messages[len(req.Messages)-2]
				if prevAssistant.Role != model.RoleAssistant || extractText(prevAssistant) != wantReply {
					t.Fatalf("expected Turn 1 synthesized assistant message before Turn 2 user prompt, got %+v", prevAssistant)
				}
				return model.Response{
					Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "Turn 2 follow-up complete."}}},
					StopReason: "end_turn",
				}, nil, nil
			},
		},
	}
	resumed, err := ResumeSession(cm2, &fakeSandbox{spec: SandboxSpec{Name: "fake"}}, Config{
		TraceDir:             traceRoot,
		MaxSteps:             2,
		SynthesizeOnMaxSteps: true,
	}, sessionID)
	if err != nil {
		t.Fatalf("ResumeSession: %v", err)
	}
	defer func() { _ = resumed.Close(ctx) }()

	res2, err := resumed.RunTurn(ctx, "Now deliver Turn 2 migration plan.", nil)
	if err != nil || res2.Reply != "Turn 2 follow-up complete." {
		t.Fatalf("resumed Turn 2 failed: res=%+v err=%v", res2, err)
	}
}
