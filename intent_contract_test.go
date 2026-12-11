package hyperion

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"hyperion/model"
)

type intentContractExtension struct {
	input model.Block
	calls int
}

func (e *intentContractExtension) Name() string { return "intent-contract" }

func (e *intentContractExtension) Tools() []model.ToolDef {
	return []model.ToolDef{{
		Name:        "custom_tool",
		Description: "custom tool",
		Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{"value": map[string]any{"type": "string"}},
		},
	}}
}

func (e *intentContractExtension) BeforeModelCall(context.Context, *OutboundCall) error { return nil }
func (e *intentContractExtension) AfterModelCall(context.Context, model.Response, time.Time) error {
	return nil
}
func (e *intentContractExtension) Close(context.Context) error { return nil }
func (e *intentContractExtension) ExecuteTool(_ context.Context, call model.Block) (model.Block, error) {
	e.calls++
	e.input = call
	return model.Block{Text: "ok"}, nil
}

func TestActiveToolsWrapAllSchemasWithIntentFirst(t *testing.T) {
	ext := &intentContractExtension{}
	sess, err := NewSession(&fakeModel{}, noopExecSandbox{}, Config{
		Model: "test-model", WorkDir: t.TempDir(), TraceDir: t.TempDir(), Extensions: []Extension{ext},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(context.Background())

	tools := sess.activeTools()
	if len(tools) != 4 {
		t.Fatalf("active tools = %d, want built-ins plus extension", len(tools))
	}
	for _, tool := range tools {
		params := tool.Parameters
		props, ok := params["properties"].(map[string]any)
		if !ok || props["intent"] == nil {
			t.Fatalf("%s missing wrapped intent: %#v", tool.Name, params)
		}
		required, ok := params["required"].([]string)
		if !ok || !containsString(required, "intent") {
			t.Fatalf("%s required = %#v", tool.Name, params["required"])
		}
		raw, marshalErr := json.Marshal(tool)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if !strings.Contains(string(raw), `"properties":{"intent":`) {
			t.Fatalf("%s intent was not serialized first: %s", tool.Name, raw)
		}
	}
}

func TestToolIntentValidationAndExtensionStripping(t *testing.T) {
	ext := &intentContractExtension{}
	sess, err := NewSession(&fakeModel{}, noopExecSandbox{}, Config{
		Model: "test-model", WorkDir: t.TempDir(), TraceDir: t.TempDir(), Extensions: []Extension{ext},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(context.Background())

	cases := []struct {
		name string
		call model.Block
	}{
		{name: "edit missing", call: model.Block{Name: editFileToolName, ID: "e1", Input: json.RawMessage(`{"path":"x","edits":[]}`)}},
		{name: "edit short", call: model.Block{Name: editFileToolName, ID: "e2", Input: json.RawMessage(`{"intent":"x","path":"x","edits":[]}`)}},
		{name: "search missing", call: model.Block{Name: searchHistoryToolName, ID: "s1", Input: json.RawMessage(`{"query":"x"}`)}},
		{name: "search short", call: model.Block{Name: searchHistoryToolName, ID: "s2", Input: json.RawMessage(`{"intent":"x","query":"x"}`)}},
		{name: "extension missing", call: model.Block{Name: "custom_tool", ID: "c1", Input: json.RawMessage(`{"value":"x"}`)}},
		{name: "extension short", call: model.Block{Name: "custom_tool", ID: "c2", Input: json.RawMessage(`{"intent":"x","value":"x"}`)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := sess.executeToolCall(context.Background(), 1, tc.call, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !result.IsError {
				t.Fatalf("expected intent rejection: %+v", result)
			}
		})
	}

	result, err := sess.executeToolCall(context.Background(), 1, model.Block{
		Name: "custom_tool", ID: "c3", Input: json.RawMessage(`{"intent":"Inspect value","value":"x"}`),
	}, nil)
	if err != nil || result.IsError || ext.calls != 1 {
		t.Fatalf("extension execution = result=%+v err=%v calls=%d", result, err, ext.calls)
	}
	var stripped map[string]any
	if err := json.Unmarshal(ext.input.Input, &stripped); err != nil {
		t.Fatal(err)
	}
	if _, present := stripped["intent"]; present {
		t.Fatalf("extension received injected intent: %s", ext.input.Input)
	}
}

// directToolContractExtension advertises direct LLM tools (subagent_*/botbowl_*)
// plus one provider-declared exempt tool and one ordinary custom tool.
type directToolContractExtension struct {
	input model.Block
	calls int
}

func (e *directToolContractExtension) Name() string { return "direct-contract" }

func (e *directToolContractExtension) Tools() []model.ToolDef {
	mk := func(name string) model.ToolDef {
		return model.ToolDef{Name: name, Description: name, Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{"value": map[string]any{"type": "string"}},
		}}
	}
	return []model.ToolDef{mk("subagent_spawn"), mk("botbowl_task"), mk("external_direct_tool"), mk("custom_tool")}
}

func (e *directToolContractExtension) IntentExemptToolNames() []string {
	return []string{"external_direct_tool"}
}

func (e *directToolContractExtension) BeforeModelCall(context.Context, *OutboundCall) error {
	return nil
}
func (e *directToolContractExtension) AfterModelCall(context.Context, model.Response, time.Time) error {
	return nil
}
func (e *directToolContractExtension) Close(context.Context) error { return nil }
func (e *directToolContractExtension) ExecuteTool(_ context.Context, call model.Block) (model.Block, error) {
	e.calls++
	e.input = call
	return model.Block{Text: "ok"}, nil
}

func schemaRequiresIntent(t *testing.T, params map[string]any) bool {
	t.Helper()
	props, _ := params["properties"].(map[string]any)
	_, hasIntentProp := props["intent"]
	switch req := params["required"].(type) {
	case []string:
		return hasIntentProp || containsString(req, "intent")
	case []any:
		for _, v := range req {
			if v == "intent" {
				return true
			}
		}
		return hasIntentProp
	default:
		return hasIntentProp
	}
}

func TestDirectLLMToolsExemptFromIntent(t *testing.T) {
	ext := &directToolContractExtension{}
	sess, err := NewSession(&fakeModel{}, noopExecSandbox{}, Config{
		Model: "test-model", WorkDir: t.TempDir(), TraceDir: t.TempDir(), Extensions: []Extension{ext},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(context.Background())

	// Schema: direct tools keep host schema verbatim; built-ins and ordinary
	// extension tools still gain required intent.
	for _, td := range sess.activeTools() {
		switch td.Name {
		case "subagent_spawn", "botbowl_task", "external_direct_tool":
			if schemaRequiresIntent(t, td.Parameters) {
				t.Fatalf("%s must be intent-exempt, got %#v", td.Name, td.Parameters)
			}
		case runCodeToolName, editFileToolName, searchHistoryToolName, "custom_tool":
			if !schemaRequiresIntent(t, td.Parameters) {
				t.Fatalf("%s must keep required intent, got %#v", td.Name, td.Parameters)
			}
		}
	}

	// Enforcement: direct tools execute without intent; ordinary custom and
	// built-in run_code/edit_file/search_history still reject missing intent.
	for _, name := range []string{"subagent_spawn", "botbowl_task", "external_direct_tool"} {
		result, err := sess.executeToolCall(context.Background(), 1, model.Block{
			Name: name, ID: "d1", Input: json.RawMessage(`{"value":"x"}`),
		}, nil)
		if err != nil || result.IsError {
			t.Fatalf("%s without intent should execute: result=%+v err=%v", name, result, err)
		}
	}
	for name, input := range map[string]string{
		"custom_tool":         `{"value":"x"}`,
		runCodeToolName:       `{"code":"1"}`,
		editFileToolName:      `{"path":"x","edits":[]}`,
		searchHistoryToolName: `{"query":"x"}`,
	} {
		result, err := sess.executeToolCall(context.Background(), 1, model.Block{
			Name: name, ID: "d2", Input: json.RawMessage(input),
		}, nil)
		if err != nil || !result.IsError {
			t.Fatalf("%s without intent should be rejected: result=%+v err=%v", name, result, err)
		}
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
