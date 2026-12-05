package hyperion

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hyperion/model"
)

// readTurnSummaries parses every turn_summary event persisted in trace.jsonl.
func readTurnSummaries(t *testing.T, traceRoot, sessionID string) []turnSummaryEvent {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(traceRoot, sessionID, "trace.jsonl"))
	if err != nil {
		t.Fatalf("read trace.jsonl: %v", err)
	}
	var out []turnSummaryEvent
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var env struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			t.Fatalf("unmarshal trace line: %v", err)
		}
		if env.Type != "turn_summary" {
			continue
		}
		var ev turnSummaryEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("unmarshal turn_summary: %v", err)
		}
		out = append(out, ev)
	}
	return out
}

// TestMaxStepsSynthesisToolCallOnlyFallsBackToDeterministicText covers a synthesis step whose
// sanitized reply carries no text: the turn must still return a non-empty fallback, report the
// empty synthesis stop reason, and never persist a blank assistant text block.
func TestMaxStepsSynthesisToolCallOnlyFallsBackToDeterministicText(t *testing.T) {
	ctx := context.Background()
	traceRoot := t.TempDir()
	sessionID := "sess-synthesis-empty"

	var strayArgs json.RawMessage
	cm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			// Step 1 exhausts MaxSteps=1 with a tool call.
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				args, _ := json.Marshal(runCodeArgs{Intent: "gather", Code: `console.log("gather")`})
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockToolCall, ID: "tc-1", Name: "run_code", Input: args}},
					},
					StopReason: "tool_use",
				}, nil, nil
			},
			// Synthesis step returns only a tool call plus a blank text block: nothing usable.
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				strayArgs, _ = json.Marshal(runCodeArgs{Intent: "ignored", Code: `console.log("never")`})
				return model.Response{
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{Kind: model.BlockText, Text: "  \n\t "},
							{Kind: model.BlockToolCall, ID: "tc-stray", Name: "run_code", Input: strayArgs},
						},
					},
					StopReason: "tool_use",
				}, nil, nil
			},
			// Turn 2 verifies the persisted history carries no blank assistant text block.
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				for idx, msg := range req.Messages {
					if msg.Role != model.RoleAssistant {
						continue
					}
					for _, blk := range msg.Blocks {
						if blk.Kind == model.BlockText && strings.TrimSpace(blk.Text) == "" {
							t.Fatalf("blank assistant text block leaked into history at message[%d]: %+v", idx, msg)
						}
					}
				}
				prev := req.Messages[len(req.Messages)-2]
				if prev.Role != model.RoleAssistant || extractText(prev) != maxStepsSynthesisFallback {
					t.Fatalf("expected fallback synthesis reply before Turn 2 prompt, got %+v", prev)
				}
				return model.Response{
					Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "turn 2 ok"}}},
					StopReason: "end_turn",
				}, nil, nil
			},
		},
	}

	sess, err := NewSession(cm, noopExecSandbox{}, Config{
		Model:                "claude-test",
		WorkDir:              t.TempDir(),
		TraceDir:             traceRoot,
		SessionID:            sessionID,
		MaxSteps:             1,
		SynthesizeOnMaxSteps: true,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	res, err := sess.RunTurn(ctx, "gather evidence", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.StopReason != maxStepsSynthesisEmptyStop {
		t.Fatalf("StopReason = %q, want %q", res.StopReason, maxStepsSynthesisEmptyStop)
	}
	if strings.TrimSpace(res.Reply) == "" || res.Reply != maxStepsSynthesisFallback {
		t.Fatalf("Reply = %q, want deterministic fallback %q", res.Reply, maxStepsSynthesisFallback)
	}
	if res.Outcome != TurnCompleted {
		t.Fatalf("Outcome = %q, want %q", res.Outcome, TurnCompleted)
	}

	insp, err := InspectTrace(traceRoot, sessionID)
	if err != nil {
		t.Fatalf("InspectTrace: %v", err)
	}
	var assistantMsgs int
	for _, ev := range insp.Events {
		if ev.Type != "assistant_message" || ev.Message == nil {
			continue
		}
		assistantMsgs++
		for _, blk := range ev.Message.Blocks {
			if blk.Kind == model.BlockText && strings.TrimSpace(blk.Text) == "" {
				t.Fatalf("blank assistant text block persisted in trace: %+v", *ev.Message)
			}
			if blk.Kind == model.BlockToolCall && blk.ID == "tc-stray" {
				t.Fatalf("stray synthesis tool_call persisted in trace: %+v", *ev.Message)
			}
		}
	}
	if assistantMsgs != 2 {
		t.Fatalf("assistant_message events = %d, want 2 (tool step + synthesis)", assistantMsgs)
	}

	// Turn 2 exercises the in-memory history built from the fallback message.
	if _, err := sess.RunTurn(ctx, "continue", nil); err != nil {
		t.Fatalf("RunTurn turn 2: %v", err)
	}

	summaries := readTurnSummaries(t, traceRoot, sessionID)
	if len(summaries) != 2 {
		t.Fatalf("turn_summary events = %d, want 2 (one per turn)", len(summaries))
	}
	if summaries[0].Outcome != string(TurnCompleted) || summaries[0].StopReason != maxStepsSynthesisEmptyStop {
		t.Fatalf("turn 1 summary = %+v, want completed/%s", summaries[0], maxStepsSynthesisEmptyStop)
	}
}

// TestTurnSummaryOutcomeMatchesTurnResultOnCancel pins that the deferred turn_summary write uses
// res.Outcome, so a canceled/preempted turn is never logged as completed.
func TestTurnSummaryOutcomeMatchesTurnResultOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	traceRoot := t.TempDir()
	sessionID := "sess-cancel-outcome"

	cm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				args, _ := json.Marshal(runCodeArgs{Intent: "step", Code: `console.log("step")`})
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockToolCall, ID: "tc-1", Name: "run_code", Input: args}},
					},
					StopReason: "tool_use",
				}, nil, nil
			},
			// Second step simulates an external preempt: the turn context is canceled mid-flight.
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				cancel()
				return model.Response{}, nil, context.Canceled
			},
		},
	}

	sess, err := NewSession(cm, noopExecSandbox{}, Config{
		Model:     "claude-test",
		WorkDir:   t.TempDir(),
		TraceDir:  traceRoot,
		SessionID: sessionID,
		MaxSteps:  4,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	var turnEnd *Event
	res, err := sess.RunTurn(ctx, "work until preempted", func(ev Event) {
		if ev.Kind == EventTurnEnd {
			evCopy := ev
			turnEnd = &evCopy
		}
	})
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if res.Outcome != TurnCanceled {
		t.Fatalf("TurnResult.Outcome = %q, want %q", res.Outcome, TurnCanceled)
	}
	if turnEnd == nil {
		t.Fatal("expected EventTurnEnd")
	}
	if turnEnd.Outcome != res.Outcome {
		t.Fatalf("EventTurnEnd.Outcome = %q, TurnResult.Outcome = %q", turnEnd.Outcome, res.Outcome)
	}

	summaries := readTurnSummaries(t, traceRoot, sessionID)
	if len(summaries) != 1 {
		t.Fatalf("turn_summary events = %d, want exactly 1 (single deferred write)", len(summaries))
	}
	if summaries[0].Outcome != string(res.Outcome) {
		t.Fatalf("turn_summary.outcome = %q, TurnResult.Outcome = %q", summaries[0].Outcome, res.Outcome)
	}
	if summaries[0].Outcome == string(TurnCompleted) {
		t.Fatal("canceled turn was logged as completed in trace")
	}
	if summaries[0].Error == "" {
		t.Fatal("expected scrubbed error text on canceled turn_summary")
	}
}
