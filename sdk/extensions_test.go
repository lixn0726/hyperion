package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"hyperion"
	"hyperion/model"
)

func TestToolExtensionAndToolFunc(t *testing.T) {
	params := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string"},
		},
		"required": []string{"name"},
	}

	greetExt := ToolFunc("greet", "Greet a caller", params, func(_ context.Context, input json.RawMessage) (string, error) {
		var args struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(input, &args); err != nil {
			return "", err
		}
		return "hello " + args.Name, nil
	})
	// Mutating original schema map must not affect extension.
	params["type"] = "mutated"

	multiExt := NewToolExtension("multi",
		ToolSpec{
			Name:        "empty_input",
			Description: "Accepts default empty JSON object",
			Execute: func(_ context.Context, input json.RawMessage) (string, error) {
				return string(input), nil
			},
		},
		ToolSpec{
			Name:        "failing_tool",
			Description: "Returns an error",
			Execute: func(context.Context, json.RawMessage) (string, error) {
				return "", errors.New("boom")
			},
		},
		ToolSpec{
			Name:        "nil_handler",
			Description: "No execute handler",
		},
	)

	reg, err := hyperion.NewExtensionRegistry(greetExt, multiExt)
	if err != nil {
		t.Fatalf("NewExtensionRegistry: %v", err)
	}

	tools := reg.Tools()
	if len(tools) != 4 {
		t.Fatalf("expected 4 tools, got %d", len(tools))
	}
	if tools[0].Name != "greet" || tools[0].Parameters["type"] != "object" {
		t.Fatalf("unexpected greet tool def: %+v", tools[0])
	}
	if tools[1].Parameters["type"] != "object" {
		t.Fatalf("expected default object schema when Parameters is nil, got %+v", tools[1].Parameters)
	}

	// Execute greet.
	blk, matched, err := reg.ExecuteTool(context.Background(), model.Block{
		Kind:  model.BlockToolCall,
		ID:    "c1",
		Name:  "greet",
		Input: json.RawMessage(`{"name":"hyperion"}`),
	})
	if err != nil || !matched || blk.IsError || blk.Text != "hello hyperion" || blk.ToolUseID != "c1" {
		t.Fatalf("unexpected greet result: blk=%+v matched=%v err=%v", blk, matched, err)
	}

	// Execute with nil input -> normalized to {}.
	blk, matched, err = reg.ExecuteTool(context.Background(), model.Block{
		Kind: model.BlockToolCall,
		ID:   "c2",
		Name: "empty_input",
	})
	if err != nil || !matched || blk.Text != "{}" {
		t.Fatalf("expected normalized '{}' input, got blk=%+v matched=%v err=%v", blk, matched, err)
	}

	// Handler error propagates so hyperion can convert/cancel appropriately.
	_, matched, err = reg.ExecuteTool(context.Background(), model.Block{
		Kind: model.BlockToolCall,
		ID:   "c3",
		Name: "failing_tool",
	})
	if !matched || err == nil || err.Error() != "boom" {
		t.Fatalf("expected handler error 'boom', got matched=%v err=%v", matched, err)
	}

	// Nil handler returns IsError tool_result block.
	blk, matched, err = reg.ExecuteTool(context.Background(), model.Block{
		Kind: model.BlockToolCall,
		ID:   "c4",
		Name: "nil_handler",
	})
	if err != nil || !matched || !blk.IsError || !strings.Contains(blk.Text, "no handler") {
		t.Fatalf("expected IsError block for nil handler, got blk=%+v matched=%v err=%v", blk, matched, err)
	}
}

func TestToolExtensionPromptGuidelineContributor(t *testing.T) {
	inputGuidelines := []string{"  First rule  ", "", "   ", "Second rule"}
	ext := NewToolExtension("guided",
		ToolSpec{
			Name:             "tool_a",
			Description:      "Tool A",
			PromptGuidelines: inputGuidelines,
		},
		ToolSpec{
			Name:             "tool_b",
			Description:      "Tool B",
			PromptGuidelines: []string{"Third rule"},
		},
	)

	// Mutating caller's input slice after construction must not affect the extension.
	inputGuidelines[0] = "MUTATED_INPUT"

	contributor, ok := ext.(hyperion.PromptGuidelineContributor)
	if !ok {
		t.Fatal("expected NewToolExtension to implement hyperion.PromptGuidelineContributor")
	}

	got := contributor.SystemPromptGuidelines()
	want := []string{"First rule", "Second rule", "Third rule"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("SystemPromptGuidelines = %+v, want %+v", got, want)
	}

	// Mutating returned slice must not mutate internal state (defensive copy).
	got[0] = "MUTATED_OUTPUT"
	again := contributor.SystemPromptGuidelines()
	if strings.Join(again, "|") != strings.Join(want, "|") {
		t.Fatalf("expected defensive copy from SystemPromptGuidelines, got %+v", again)
	}

	// Verify ExtensionRegistry collects guidelines in order.
	reg, err := hyperion.NewExtensionRegistry(ext)
	if err != nil {
		t.Fatalf("NewExtensionRegistry: %v", err)
	}
	if regGot := reg.SystemPromptGuidelines(); strings.Join(regGot, "|") != strings.Join(want, "|") {
		t.Fatalf("registry.SystemPromptGuidelines = %+v, want %+v", regGot, want)
	}

	// Tool extension without guidelines returns nil/empty.
	emptyExt := NewToolExtension("plain", ToolSpec{Name: "plain_tool", Description: "Plain"})
	if emptyGot := emptyExt.(hyperion.PromptGuidelineContributor).SystemPromptGuidelines(); len(emptyGot) != 0 {
		t.Fatalf("expected empty guidelines for tool without PromptGuidelines, got %+v", emptyGot)
	}
}

func TestHooksExtensionDispatchAndNilSafety(t *testing.T) {
	// Zero-value Hooks must be nil-safe across every interface.
	noopReg, err := hyperion.NewExtensionRegistry(NewHooksExtension("noop", Hooks{}))
	if err != nil {
		t.Fatalf("NewExtensionRegistry(noop): %v", err)
	}
	prompt := "hello"
	if err := noopReg.BeforeTurn(context.Background(), 1, &prompt); err != nil {
		t.Fatalf("noop BeforeTurn: %v", err)
	}
	noopReg.AfterTurn(context.Background(), hyperion.TurnResult{}, nil)
	if sc, err := noopReg.BeforeToolCall(context.Background(), 1, 1, &model.Block{Name: "run_code"}); sc != nil || err != nil {
		t.Fatalf("noop BeforeToolCall: sc=%+v err=%v", sc, err)
	}
	noopReg.AfterToolCall(context.Background(), 1, 1, model.Block{}, &model.Block{})
	if err := noopReg.BeforeModelCall(context.Background(), &hyperion.OutboundCall{}); err != nil {
		t.Fatalf("noop BeforeModelCall: %v", err)
	}
	if err := noopReg.AfterModelCall(context.Background(), model.Response{}, time.Now()); err != nil {
		t.Fatalf("noop AfterModelCall: %v", err)
	}
	if err := noopReg.Close(context.Background()); err != nil {
		t.Fatalf("noop Close: %v", err)
	}

	// Populated Hooks must dispatch every callback.
	var trace []string
	ext := NewHooksExtension("full-hooks", Hooks{
		SystemPromptSection: func() string { return "SYS_SEC" },
		SessionEnvSection:   func(workDir string) string { return "ENV:" + workDir },
		RuntimePrelude:      func(lang string) (string, string) { return "const x = 1;", "declare const x: number;" },
		BeforeTurn: func(_ context.Context, turn int, p *string) error {
			trace = append(trace, "before_turn")
			*p = *p + "!"
			return nil
		},
		AfterTurn: func(_ context.Context, res hyperion.TurnResult, _ error) {
			trace = append(trace, "after_turn:"+res.Reply)
		},
		BeforeToolCall: func(_ context.Context, _, _ int, call *model.Block) (*model.Block, error) {
			trace = append(trace, "before_tool:"+call.Name)
			return &model.Block{Kind: model.BlockToolResult, Text: "short"}, nil
		},
		AfterToolCall: func(_ context.Context, _, _ int, call model.Block, result *model.Block) {
			trace = append(trace, "after_tool:"+call.Name)
			result.Text += "+audited"
		},
		BeforeModelCall: func(_ context.Context, call *hyperion.OutboundCall) error {
			trace = append(trace, "before_model")
			call.System = "updated"
			return nil
		},
		AfterModelCall: func(_ context.Context, resp model.Response, _ time.Time) error {
			trace = append(trace, "after_model:"+resp.StopReason)
			return nil
		},
		Close: func(context.Context) error {
			trace = append(trace, "close")
			return nil
		},
	})

	reg, err := hyperion.NewExtensionRegistry(ext)
	if err != nil {
		t.Fatalf("NewExtensionRegistry(full): %v", err)
	}
	if secs := reg.SystemPromptSections(); len(secs) != 1 || secs[0] != "SYS_SEC" {
		t.Fatalf("unexpected SystemPromptSections: %+v", secs)
	}
	if envs := reg.SessionEnvSections("/repo"); len(envs) != 1 || envs[0] != "ENV:/repo" {
		t.Fatalf("unexpected SessionEnvSections: %+v", envs)
	}
	codes, decls := reg.RuntimePreludes("typescript")
	if len(codes) != 1 || codes[0] != "const x = 1;" || len(decls) != 1 || decls[0] != "declare const x: number;" {
		t.Fatalf("unexpected RuntimePreludes: codes=%+v decls=%+v", codes, decls)
	}

	if err := reg.BeforeTurn(context.Background(), 1, &prompt); err != nil || prompt != "hello!" {
		t.Fatalf("BeforeTurn: prompt=%q err=%v", prompt, err)
	}
	reg.AfterTurn(context.Background(), hyperion.TurnResult{Reply: "done"}, nil)

	callBlk := model.Block{Kind: model.BlockToolCall, ID: "tc1", Name: "run_code"}
	sc, err := reg.BeforeToolCall(context.Background(), 1, 1, &callBlk)
	if err != nil || sc == nil || sc.Text != "short" {
		t.Fatalf("BeforeToolCall: sc=%+v err=%v", sc, err)
	}
	reg.AfterToolCall(context.Background(), 1, 1, callBlk, sc)
	if sc.Text != "short+audited" {
		t.Fatalf("AfterToolCall did not mutate result: %+v", sc)
	}

	outCall := &hyperion.OutboundCall{}
	if err := reg.BeforeModelCall(context.Background(), outCall); err != nil || outCall.System != "updated" {
		t.Fatalf("BeforeModelCall: sys=%q err=%v", outCall.System, err)
	}
	if err := reg.AfterModelCall(context.Background(), model.Response{StopReason: "end_turn"}, time.Now()); err != nil {
		t.Fatalf("AfterModelCall: %v", err)
	}
	if err := reg.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	wantTrace := []string{
		"before_turn",
		"after_turn:done",
		"before_tool:run_code",
		"after_tool:run_code",
		"before_model",
		"after_model:end_turn",
		"close",
	}
	if strings.Join(trace, ",") != strings.Join(wantTrace, ",") {
		t.Fatalf("trace mismatch:\n got: %v\nwant: %v", trace, wantTrace)
	}
}

func TestApprovalPresets(t *testing.T) {
	req := hyperion.ApprovalRequest{
		Turn:       1,
		Step:       1,
		Capability: "workspace.write_file",
		Risk:       hyperion.RiskMutating,
	}

	t.Run("ApproveAll", func(t *testing.T) {
		ok, reason := ApproveAll()(context.Background(), req)
		if !ok || reason != "" {
			t.Fatalf("ApproveAll = (%v, %q), want (true, \"\")", ok, reason)
		}
	})

	t.Run("DenyAll", func(t *testing.T) {
		ok, reason := DenyAll("policy blocked")(context.Background(), req)
		if ok || reason != "policy blocked" {
			t.Fatalf("DenyAll = (%v, %q), want (false, \"policy blocked\")", ok, reason)
		}
		ok, reason = DenyAll("  ")(context.Background(), req)
		if ok || reason != "denied" {
			t.Fatalf("DenyAll(blank) = (%v, %q), want (false, \"denied\")", ok, reason)
		}
	})

	t.Run("AllowCapabilities", func(t *testing.T) {
		approver := AllowCapabilities("workspace.write_file", "mcp.demo.mutate")
		if ok, reason := approver(context.Background(), req); !ok || reason != "" {
			t.Fatalf("allowed cap rejected: (%v, %q)", ok, reason)
		}
		deniedReq := hyperion.ApprovalRequest{Capability: "mcp.demo.delete", Risk: hyperion.RiskMutating}
		if ok, reason := approver(context.Background(), deniedReq); ok || !strings.Contains(reason, "mcp.demo.delete") {
			t.Fatalf("unexpected allowlist denial: (%v, %q)", ok, reason)
		}
	})

	t.Run("WithApprovalTimeout", func(t *testing.T) {
		// Nil inner fails closed.
		if ok, reason := WithApprovalTimeout(50*time.Millisecond, nil)(context.Background(), req); ok || reason == "" {
			t.Fatalf("expected nil inner to fail closed, got (%v, %q)", ok, reason)
		}

		// Fast inner decision passes through.
		fast := WithApprovalTimeout(200*time.Millisecond, ApproveAll())
		if ok, reason := fast(context.Background(), req); !ok || reason != "" {
			t.Fatalf("fast approval failed: (%v, %q)", ok, reason)
		}

		// Blocking inner times out cleanly.
		release := make(chan struct{})
		defer close(release)
		slow := WithApprovalTimeout(25*time.Millisecond, func(ctx context.Context, _ hyperion.ApprovalRequest) (bool, string) {
			select {
			case <-ctx.Done():
				return false, "inner canceled"
			case <-release:
				return true, ""
			}
		})
		if ok, reason := slow(context.Background(), req); ok || !strings.Contains(reason, "timed out") {
			t.Fatalf("expected timeout denial, got (%v, %q)", ok, reason)
		}

		// Pre-canceled parent context reports cancellation instead of timeout.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if ok, reason := fast(ctx, req); ok || !strings.Contains(reason, "canceled") {
			t.Fatalf("expected canceled denial, got (%v, %q)", ok, reason)
		}
	})
}
