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

const fakeAnthropicSecret = "sk-ant-api03-secret1234567890abcdef"

type toolExecutorExtension struct {
	recordingExtension
	executeFn func(context.Context, model.Block) (model.Block, error)
}

var (
	_ Extension    = (*toolExecutorExtension)(nil)
	_ ToolExecutor = (*toolExecutorExtension)(nil)
)

func (e *toolExecutorExtension) ExecuteTool(ctx context.Context, call model.Block) (model.Block, error) {
	if e.executeFn != nil {
		return e.executeFn(ctx, call)
	}
	return model.Block{}, nil
}

func lookupTicketToolDef() model.ToolDef {
	return model.ToolDef{
		Name:        "lookup_ticket",
		Description: "Look up an incident ticket by identifier.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"ticket_id": map[string]any{"type": "string"},
			},
			"required": []string{"ticket_id"},
		},
	}
}

func assertToolOrder(t *testing.T, label string, got []model.ToolDef, want []string) {
	t.Helper()
	gotNames := availableToolNames(got)
	if !slices.Equal(gotNames, want) {
		t.Fatalf("%s tool order = %v, want %v", label, gotNames, want)
	}
}

func TestCustomExtensionToolExecutorDispatchAndErrors(t *testing.T) {
	t.Run("dispatch scrubs secret normalizes block and increments step count", func(t *testing.T) {
		ctx := context.Background()
		var callsMu sync.Mutex
		var observedCalls []model.Block

		ticketExt := &toolExecutorExtension{
			recordingExtension: recordingExtension{
				extName: "ticket-provider",
				tools:   []model.ToolDef{lookupTicketToolDef()},
			},
			executeFn: func(_ context.Context, call model.Block) (model.Block, error) {
				callsMu.Lock()
				observedCalls = append(observedCalls, call)
				callsMu.Unlock()
				// Intentionally return unnormalized Kind and ToolUseID plus a raw secret token.
				return model.Block{
					Kind:      model.BlockText,
					ToolUseID: "unnormalized-id",
					Text:      "ticket=INC-42 token=" + fakeAnthropicSecret + " status=open",
				}, nil
			},
		}

		wantTools := []string{"run_code", "edit_file", "search_history", "lookup_ticket"}
		client := &fakeModel{
			provider: "anthropic",
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				func(req model.Request) (model.Response, []model.StreamEvent, error) {
					assertToolOrder(t, "step 1 request", req.Tools, wantTools)
					return model.Response{
						Message: model.Message{
							Role: model.RoleAssistant,
							Blocks: []model.Block{{
								Kind:  model.BlockToolCall,
								ID:    "call-lookup-1",
								Name:  "lookup_ticket",
								Input: json.RawMessage(`{"intent":"Lookup ticket INC-42","ticket_id":"INC-42"}`),
							}},
						},
						StopReason: "tool_use",
					}, nil, nil
				},
				func(req model.Request) (model.Response, []model.StreamEvent, error) {
					assertToolOrder(t, "step 2 request", req.Tools, wantTools)
					toolRes := lastToolResult(t, req.Messages, "call-lookup-1")
					if toolRes.Kind != model.BlockToolResult || toolRes.ToolUseID != "call-lookup-1" || toolRes.IsError {
						t.Fatalf("expected normalized non-error BlockToolResult, got %+v", toolRes)
					}
					if strings.Contains(toolRes.Text, fakeAnthropicSecret) || !strings.Contains(toolRes.Text, "token=[REDACTED]") {
						t.Fatalf("expected scrubbed tool output, got %q", toolRes.Text)
					}
					return model.Response{
						Message: model.Message{
							Role:   model.RoleAssistant,
							Blocks: []model.Block{{Kind: model.BlockText, Text: "Ticket INC-42 is open."}},
						},
						StopReason: "end_turn",
					}, nil, nil
				},
			},
		}

		sess, err := NewSession(client, &fakeSandbox{spec: SandboxSpec{Name: "fake"}}, Config{
			Model:      "claude-test",
			WorkDir:    t.TempDir(),
			Extensions: []Extension{ticketExt},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer func() { _ = sess.Close(ctx) }()

		assertToolOrder(t, "PromptSnapshot", sess.PromptSnapshot().Tools, wantTools)

		turnRes, err := sess.RunTurn(ctx, "check ticket INC-42", nil)
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if turnRes.Reply != "Ticket INC-42 is open." {
			t.Fatalf("unexpected reply %q", turnRes.Reply)
		}
		if turnRes.Steps != 1 || sess.StepCount() != 1 {
			t.Fatalf("step counts = (turn=%d, session=%d), want (1, 1)", turnRes.Steps, sess.StepCount())
		}
		if len(observedCalls) != 1 || observedCalls[0].ID != "call-lookup-1" || string(observedCalls[0].Input) != `{"ticket_id":"INC-42"}` {
			t.Fatalf("unexpected ExecuteTool calls: %+v", observedCalls)
		}

		storedBlock := sess.messages[2].Msg.Blocks[0]
		if storedBlock.Kind != model.BlockToolResult || storedBlock.ToolUseID != "call-lookup-1" || strings.Contains(storedBlock.Text, fakeAnthropicSecret) {
			t.Fatalf("unexpected stored BlockToolResult in sess.messages: %+v", storedBlock)
		}
	})

	t.Run("extension without ToolExecutor returns IsError BlockToolResult without aborting turn", func(t *testing.T) {
		ctx := context.Background()
		catalogOnlyExt := &recordingExtension{
			extName: "catalog-only",
			tools: []model.ToolDef{{
				Name:        "inspect_audit",
				Description: "Advertised without ToolExecutor.",
				Parameters:  map[string]any{"type": "object"},
			}},
		}

		client := &fakeModel{
			provider: "anthropic",
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				func(model.Request) (model.Response, []model.StreamEvent, error) {
					return model.Response{
						Message: model.Message{
							Role: model.RoleAssistant,
							Blocks: []model.Block{{
								Kind:  model.BlockToolCall,
								ID:    "call-no-executor",
								Name:  "inspect_audit",
								Input: json.RawMessage(`{"intent":"Inspect audit"}`),
							}},
						},
						StopReason: "tool_use",
					}, nil, nil
				},
				func(req model.Request) (model.Response, []model.StreamEvent, error) {
					toolRes := lastToolResult(t, req.Messages, "call-no-executor")
					if toolRes.Kind != model.BlockToolResult || !toolRes.IsError {
						t.Fatalf("expected IsError BlockToolResult, got %+v", toolRes)
					}
					if !strings.Contains(toolRes.Text, "has no ToolExecutor implementation") {
						t.Fatalf("unexpected error text %q", toolRes.Text)
					}
					return model.Response{
						Message: model.Message{
							Role:   model.RoleAssistant,
							Blocks: []model.Block{{Kind: model.BlockText, Text: "Observed missing executor cleanly."}},
						},
						StopReason: "end_turn",
					}, nil, nil
				},
			},
		}

		sess, err := NewSession(client, &fakeSandbox{spec: SandboxSpec{Name: "fake"}}, Config{
			Model:      "claude-test",
			WorkDir:    t.TempDir(),
			Extensions: []Extension{catalogOnlyExt},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer func() { _ = sess.Close(ctx) }()

		turnRes, err := sess.RunTurn(ctx, "try inspect_audit", nil)
		if err != nil {
			t.Fatalf("expected RunTurn not to abort, got: %v", err)
		}
		if turnRes.Reply != "Observed missing executor cleanly." || sess.StepCount() != 1 {
			t.Fatalf("unexpected turn outcome: reply=%q steps=%d", turnRes.Reply, sess.StepCount())
		}
	})

	t.Run("ExecuteTool error with live ctx scrubs into IsError result vs cancelled ctx aborts with 1:1 tool_results", func(t *testing.T) {
		ctx := context.Background()
		turnCtx, cancelTurn := context.WithCancel(ctx)
		defer cancelTurn()

		ticketExt := &toolExecutorExtension{
			recordingExtension: recordingExtension{
				extName: "ticket-provider",
				tools:   []model.ToolDef{lookupTicketToolDef()},
			},
			executeFn: func(execCtx context.Context, call model.Block) (model.Block, error) {
				if call.ID == "call-live-err" {
					return model.Block{}, errors.New("backend auth failed with key=" + fakeAnthropicSecret)
				}
				if call.ID == "call-cancel-1" {
					cancelTurn()
					return model.Block{}, execCtx.Err()
				}
				return model.Block{Text: "recovered-ok"}, nil
			},
		}

		client := &fakeModel{
			provider: "anthropic",
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				// Turn 1, Step 1: tool error while ctx is live.
				func(model.Request) (model.Response, []model.StreamEvent, error) {
					return model.Response{
						Message: model.Message{
							Role: model.RoleAssistant,
							Blocks: []model.Block{{
								Kind:  model.BlockToolCall,
								ID:    "call-live-err",
								Name:  "lookup_ticket",
								Input: json.RawMessage(`{"intent":"Lookup ticket INC-500","ticket_id":"INC-500"}`),
							}},
						},
						StopReason: "tool_use",
					}, nil, nil
				},
				// Turn 1, Step 2: verify scrubbed IsError BlockToolResult without aborting.
				func(req model.Request) (model.Response, []model.StreamEvent, error) {
					toolRes := lastToolResult(t, req.Messages, "call-live-err")
					if toolRes.Kind != model.BlockToolResult || !toolRes.IsError {
						t.Fatalf("expected IsError BlockToolResult on live ctx error, got %+v", toolRes)
					}
					if strings.Contains(toolRes.Text, fakeAnthropicSecret) || !strings.Contains(toolRes.Text, "key=[REDACTED]") {
						t.Fatalf("expected scrubbed error message, got %q", toolRes.Text)
					}
					return model.Response{
						Message: model.Message{
							Role:   model.RoleAssistant,
							Blocks: []model.Block{{Kind: model.BlockText, Text: "Live tool error reported."}},
						},
						StopReason: "end_turn",
					}, nil, nil
				},
				// Turn 2: batch of 2 tool calls where first call cancels turnCtx.
				func(model.Request) (model.Response, []model.StreamEvent, error) {
					return model.Response{
						Message: model.Message{
							Role: model.RoleAssistant,
							Blocks: []model.Block{
								{
									Kind:  model.BlockToolCall,
									ID:    "call-cancel-1",
									Name:  "lookup_ticket",
									Input: json.RawMessage(`{"intent":"Lookup ticket INC-1","ticket_id":"INC-1"}`),
								},
								{
									Kind:  model.BlockToolCall,
									ID:    "call-cancel-2",
									Name:  "lookup_ticket",
									Input: json.RawMessage(`{"intent":"Lookup ticket INC-2","ticket_id":"INC-2"}`),
								},
							},
						},
						StopReason: "tool_use",
					}, nil, nil
				},
				// Turn 3: follow-up turn proves 1:1 tool_results pairing stayed valid.
				func(req model.Request) (model.Response, []model.StreamEvent, error) {
					if len(req.Messages) != 8 {
						t.Fatalf("expected 8 wire messages on follow-up turn, got %d", len(req.Messages))
					}
					priorResults := req.Messages[len(req.Messages)-2].Blocks
					if len(priorResults) != 2 || !priorResults[0].IsError || !priorResults[1].IsError {
						t.Fatalf("expected 2 forward-completed error tool_results before follow-up prompt, got %+v", priorResults)
					}
					return model.Response{
						Message: model.Message{
							Role:   model.RoleAssistant,
							Blocks: []model.Block{{Kind: model.BlockText, Text: "Session history intact after cancel."}},
						},
						StopReason: "end_turn",
					}, nil, nil
				},
			},
		}

		sess, err := NewSession(client, &fakeSandbox{spec: SandboxSpec{Name: "fake"}}, Config{
			Model:      "claude-test",
			WorkDir:    t.TempDir(),
			Extensions: []Extension{ticketExt},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer func() { _ = sess.Close(ctx) }()

		liveRes, err := sess.RunTurn(ctx, "lookup failing ticket", nil)
		if err != nil {
			t.Fatalf("expected live ctx tool error not to abort turn, got: %v", err)
		}
		if liveRes.Reply != "Live tool error reported." {
			t.Fatalf("unexpected live-error turn reply %q", liveRes.Reply)
		}

		_, err = sess.RunTurn(turnCtx, "lookup batch then cancel", nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled on cancelled ctx tool error, got: %v", err)
		}

		if len(sess.messages) != 7 {
			t.Fatalf("expected 7 canonical messages (4 from turn 1 + 3 forward-completed in turn 2), got %d", len(sess.messages))
		}
		assistantCalls := sess.messages[5].Msg.Blocks
		pairedResults := sess.messages[6].Msg.Blocks
		if len(assistantCalls) != 2 || len(pairedResults) != 2 {
			t.Fatalf("expected 1:1 2 tool_calls <-> 2 tool_results, got calls=%+v results=%+v", assistantCalls, pairedResults)
		}
		for idx, wantID := range []string{"call-cancel-1", "call-cancel-2"} {
			blk := pairedResults[idx]
			if blk.Kind != model.BlockToolResult || blk.ToolUseID != wantID || !blk.IsError || !strings.Contains(blk.Text, "aborted") {
				t.Fatalf("unexpected forward-completed block[%d]: %+v", idx, blk)
			}
		}

		recoverRes, err := sess.RunTurn(ctx, "continue after cancel", nil)
		if err != nil || recoverRes.Reply != "Session history intact after cancel." {
			t.Fatalf("subsequent RunTurn after cancel failed: res=%+v err=%v", recoverRes, err)
		}
	})
}

func TestCustomExtensionDynamicRegistrationAndClose(t *testing.T) {
	ctx := context.Background()
	builtInOrder := []string{"run_code", "edit_file", "search_history"}
	withDynamicOrder := []string{"run_code", "edit_file", "search_history", "lookup_ticket"}

	dynExt := &toolExecutorExtension{
		recordingExtension: recordingExtension{
			extName: "dynamic-tickets",
			tools:   []model.ToolDef{lookupTicketToolDef()},
		},
		executeFn: func(_ context.Context, _ model.Block) (model.Block, error) {
			return model.Block{Text: "dynamic-ticket-resolved"}, nil
		},
	}

	client := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			// Turn 1 (after Register): lookup_ticket is advertised and executable.
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				assertToolOrder(t, "turn 1 step 1", req.Tools, withDynamicOrder)
				return model.Response{
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{{
							Kind:  model.BlockToolCall,
							ID:    "call-dyn-1",
							Name:  "lookup_ticket",
							Input: json.RawMessage(`{"intent":"Lookup dynamic ticket DYN-1","ticket_id":"DYN-1"}`),
						}},
					},
					StopReason: "tool_use",
				}, nil, nil
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				toolRes := lastToolResult(t, req.Messages, "call-dyn-1")
				if toolRes.IsError || toolRes.Text != "dynamic-ticket-resolved" {
					t.Fatalf("unexpected dynamic tool result: %+v", toolRes)
				}
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Dynamic extension worked."}},
					},
					StopReason: "end_turn",
				}, nil, nil
			},
			// Turn 2 (after Unregister): lookup_ticket is gone and returns unknown tool error.
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				assertToolOrder(t, "turn 2 step 1", req.Tools, builtInOrder)
				return model.Response{
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{{
							Kind:  model.BlockToolCall,
							ID:    "call-unreg-1",
							Name:  "lookup_ticket",
							Input: json.RawMessage(`{"ticket_id":"DYN-2"}`),
						}},
					},
					StopReason: "tool_use",
				}, nil, nil
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				toolRes := lastToolResult(t, req.Messages, "call-unreg-1")
				wantMsg := `unknown tool "lookup_ticket"; available tools: run_code, edit_file, search_history`
				if !toolRes.IsError || toolRes.Text != wantMsg {
					t.Fatalf("unregistered tool result = %+v, want IsError with %q", toolRes, wantMsg)
				}
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Fell back after unregister."}},
					},
					StopReason: "end_turn",
				}, nil, nil
			},
		},
	}

	sess, err := NewSession(client, &fakeSandbox{spec: SandboxSpec{Name: "fake"}}, Config{
		Model:   "claude-test",
		WorkDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	assertToolOrder(t, "initial snapshot", sess.PromptSnapshot().Tools, builtInOrder)

	if err := sess.Extensions().Register(dynExt); err != nil {
		t.Fatalf("Register(dynExt): %v", err)
	}
	assertToolOrder(t, "registered snapshot", sess.PromptSnapshot().Tools, withDynamicOrder)

	turn1, err := sess.RunTurn(ctx, "use dynamic extension", nil)
	if err != nil || turn1.Reply != "Dynamic extension worked." {
		t.Fatalf("turn 1 failed: res=%+v err=%v", turn1, err)
	}

	if err := sess.Extensions().Unregister(ctx, dynExt.Name()); err != nil {
		t.Fatalf("Unregister(dynExt): %v", err)
	}
	if dynExt.closeCalls.Load() != 1 {
		t.Fatalf("expected Unregister to close dynExt once, got %d", dynExt.closeCalls.Load())
	}
	assertToolOrder(t, "unregistered snapshot", sess.PromptSnapshot().Tools, builtInOrder)

	turn2, err := sess.RunTurn(ctx, "call unregistered tool", nil)
	if err != nil || turn2.Reply != "Fell back after unregister." {
		t.Fatalf("turn 2 failed: res=%+v err=%v", turn2, err)
	}

	if err := sess.Close(ctx); err != nil {
		t.Fatalf("sess.Close: %v", err)
	}
	postCloseErr := sess.Extensions().Register(&recordingExtension{extName: "post-close"})
	if postCloseErr == nil || !strings.Contains(postCloseErr.Error(), "extension registry is closed") {
		t.Fatalf("Register after Session.Close = %v, want 'extension registry is closed'", postCloseErr)
	}
}

func TestNestedSchemaDeepCloneProtection(t *testing.T) {
	schemaExt := &recordingExtension{
		extName: "nested-schema-ext",
		tools: []model.ToolDef{{
			Name:        "structured_search",
			Description: "Search with nested JSON schema.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type": "string",
					},
				},
				"required": []string{"query"},
				"examples": []any{
					map[string]any{"query": "baseline"},
				},
			},
		}},
	}

	reg, err := NewExtensionRegistry(schemaExt)
	if err != nil {
		t.Fatalf("NewExtensionRegistry: %v", err)
	}

	firstTools := reg.Tools()
	if len(firstTools) != 1 {
		t.Fatalf("len(Tools()) = %d, want 1", len(firstTools))
	}

	// Mutate every level: root map, nested maps, []string slice, and []any nested map.
	firstTools[0].Parameters["type"] = "array"
	firstTools[0].Parameters["injected_root"] = true

	firstProps := firstTools[0].Parameters["properties"].(map[string]any)
	firstQuery := firstProps["query"].(map[string]any)
	firstQuery["type"] = "integer"
	firstQuery["corrupted"] = true
	firstProps["extra_prop"] = map[string]any{"type": "boolean"}

	firstRequired := firstTools[0].Parameters["required"].([]string)
	firstRequired[0] = "mutated_field"

	firstExamples := firstTools[0].Parameters["examples"].([]any)
	firstExampleMap := firstExamples[0].(map[string]any)
	firstExampleMap["query"] = "mutated_example"
	firstExamples[0] = "overwritten"

	secondTools := reg.Tools()
	if gotType := secondTools[0].Parameters["type"]; gotType != "object" {
		t.Fatalf("root Parameters[type] = %v, want \"object\"", gotType)
	}
	if _, leaked := secondTools[0].Parameters["injected_root"]; leaked {
		t.Fatalf("root map mutation leaked into subsequent Tools() snapshot")
	}

	secondProps := secondTools[0].Parameters["properties"].(map[string]any)
	if _, leaked := secondProps["extra_prop"]; leaked {
		t.Fatalf("nested properties map mutation leaked into subsequent Tools() snapshot")
	}
	secondQuery := secondProps["query"].(map[string]any)
	if gotQueryType := secondQuery["type"]; gotQueryType != "string" {
		t.Fatalf("nested query[type] = %v, want \"string\"", gotQueryType)
	}
	if _, leaked := secondQuery["corrupted"]; leaked {
		t.Fatalf("nested query map key leaked into subsequent Tools() snapshot")
	}

	secondRequired := secondTools[0].Parameters["required"].([]string)
	if !slices.Equal(secondRequired, []string{"query"}) {
		t.Fatalf("required slice = %v, want [query]", secondRequired)
	}

	secondExamples := secondTools[0].Parameters["examples"].([]any)
	secondExampleMap, ok := secondExamples[0].(map[string]any)
	if !ok || secondExampleMap["query"] != "baseline" {
		t.Fatalf("examples []any nested map = %#v, want map[query:baseline]", secondExamples[0])
	}
}

func TestSessionSingleFlightGuardAndSequentialRecovery(t *testing.T) {
	ctx := context.Background()
	enteredGate := make(chan struct{})
	releaseGate := make(chan struct{})

	gatedSandbox := &fakeSandbox{
		spec: SandboxSpec{Name: "fake"},
		results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				close(enteredGate)
				<-releaseGate
				return ExecResult{Stdout: "gated-step-ok\n", ExitCode: 0}, nil, nil
			},
		},
	}

	primaryClient := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				stepInput, _ := json.Marshal(runCodeArgs{Intent: "Wait on gate", Code: `console.log("gate")`})
				return model.Response{
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{{
							Kind:  model.BlockToolCall,
							ID:    "tc-gated-1",
							Name:  "run_code",
							Input: stepInput,
						}},
					},
					StopReason: "tool_use",
				}, nil, nil
			},
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Initial gated turn done."}},
					},
					StopReason: "end_turn",
				}, nil, nil
			},
		},
	}

	secondaryClient := &fakeModel{
		provider: "openai",
		responses: []func(req model.Request) (model.Response, []model.StreamEvent, error){
			// Call 1: sequential Compact(ctx) summarization on "other-model" with default inherited effort capped from "high" to "low".
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				if req.Model != "other-model" || req.ReasoningEffort != "low" {
					t.Errorf("Compact request model/effort = (%q, %q), want (\"other-model\", \"low\")", req.Model, req.ReasoningEffort)
				}
				summaryJSON := `{"importance":80,"p1":"## Goals\nCompleted gated step.\n## Key Decisions\nSingle-flight verified.\n## Files Modified\nNone.\n## Verification Status\ngated-step-ok\n## Open Next Steps\nRun sequential turn.","p2":"- Completed gated step.","p3":"Completed initial gated step.","p4":"initial gated turn"}`
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: summaryJSON}},
					},
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 40, OutputTokens: 30},
				}, nil, nil
			},
			// Call 2: sequential RunTurn(ctx, ...) on "other-model" / "high".
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				if req.Model != "other-model" || req.ReasoningEffort != "high" {
					t.Errorf("Sequential RunTurn model/effort = (%q, %q), want (\"other-model\", \"high\")", req.Model, req.ReasoningEffort)
				}
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Sequential turn after release succeeded."}},
					},
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 50, OutputTokens: 20},
				}, nil, nil
			},
		},
	}

	sess, err := NewSession(primaryClient, gatedSandbox, Config{
		Model:     "claude-initial",
		WorkDir:   t.TempDir(),
		TraceDir:  t.TempDir(),
		SessionID: "sess-single-flight",
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	type turnOutcome struct {
		result TurnResult
		err    error
	}
	firstTurnCh := make(chan turnOutcome, 1)
	go func() {
		res, runErr := sess.RunTurn(ctx, "start gated turn", nil)
		firstTurnCh <- turnOutcome{result: res, err: runErr}
	}()

	<-enteredGate

	var (
		contendersWG          sync.WaitGroup
		concurrentTurnErr     error
		concurrentCompactErr  error
		concurrentSetModelErr error
	)
	contendersWG.Add(3)
	go func() {
		defer contendersWG.Done()
		_, concurrentTurnErr = sess.RunTurn(ctx, "concurrent turn", nil)
	}()
	go func() {
		defer contendersWG.Done()
		_, concurrentCompactErr = sess.Compact(ctx)
	}()
	go func() {
		defer contendersWG.Done()
		concurrentSetModelErr = sess.SetModel(secondaryClient, "other-model", "high")
	}()
	contendersWG.Wait()

	if !errors.Is(concurrentTurnErr, ErrSessionBusy) {
		t.Fatalf("concurrent RunTurn error = %v, want ErrSessionBusy", concurrentTurnErr)
	}
	if !errors.Is(concurrentCompactErr, ErrSessionBusy) {
		t.Fatalf("concurrent Compact error = %v, want ErrSessionBusy", concurrentCompactErr)
	}
	if !errors.Is(concurrentSetModelErr, ErrSessionBusy) {
		t.Fatalf("concurrent SetModel error = %v, want ErrSessionBusy", concurrentSetModelErr)
	}

	close(releaseGate)
	firstOutcome := <-firstTurnCh
	if firstOutcome.err != nil {
		t.Fatalf("initial gated RunTurn failed: %v", firstOutcome.err)
	}
	if firstOutcome.result.Reply != "Initial gated turn done." || firstOutcome.result.Steps != 1 {
		t.Fatalf("unexpected initial gated TurnResult: %+v", firstOutcome.result)
	}

	if err := sess.SetModel(secondaryClient, "other-model", "high"); err != nil {
		t.Fatalf("sequential SetModel failed: %v", err)
	}

	compactRes, err := sess.Compact(ctx)
	if err != nil {
		t.Fatalf("sequential Compact failed: %v", err)
	}
	if !compactRes.Performed || compactRes.Kind != PassHardFold {
		t.Fatalf("expected performed hard-fold compaction, got %+v", compactRes)
	}

	finalRes, err := sess.RunTurn(ctx, "sequential follow-up turn", nil)
	if err != nil {
		t.Fatalf("sequential RunTurn failed: %v", err)
	}
	if finalRes.Reply != "Sequential turn after release succeeded." {
		t.Fatalf("unexpected sequential RunTurn reply %q", finalRes.Reply)
	}
}
