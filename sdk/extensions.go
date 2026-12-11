package sdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"hyperion"
	"hyperion/model"
)

// ToolHandler executes a custom extension tool given raw JSON arguments and returns
// its textual tool output (or an error converted into a tool error result by hyperion).
type ToolHandler func(ctx context.Context, input json.RawMessage) (string, error)

// ToolSpec defines one custom LLM-callable tool exposed via NewToolExtension.
type ToolSpec struct {
	Name             string
	Description      string
	Parameters       map[string]any
	PromptGuidelines []string
	// Direct marks the tool as a first-class direct LLM tool (e.g. from
	// ManagedBridge.DirectLLMTools): hyperion then skips required-`intent`
	// injection/enforcement and the host schema is advertised verbatim.
	Direct  bool
	Execute ToolHandler
}

type toolExtension struct {
	name       string
	defs       []model.ToolDef
	handlers   map[string]ToolHandler
	guidelines []string
	direct     []string
}

var (
	_ hyperion.Extension                  = (*toolExtension)(nil)
	_ hyperion.ToolExecutor               = (*toolExtension)(nil)
	_ hyperion.PromptGuidelineContributor = (*toolExtension)(nil)
	_ hyperion.IntentExemptToolProvider   = (*toolExtension)(nil)
)

// NewToolExtension bundles one or more ToolSpecs into a single hyperion.Extension
// implementing hyperion.ToolExecutor and hyperion.PromptGuidelineContributor.
func NewToolExtension(name string, tools ...ToolSpec) hyperion.Extension {
	ext := &toolExtension{
		name:     strings.TrimSpace(name),
		defs:     make([]model.ToolDef, 0, len(tools)),
		handlers: make(map[string]ToolHandler, len(tools)),
	}
	for _, spec := range tools {
		toolName := strings.TrimSpace(spec.Name)
		params := cloneSchemaMap(spec.Parameters)
		if params == nil {
			params = map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			}
		}
		ext.defs = append(ext.defs, model.ToolDef{
			Name:        toolName,
			Description: strings.TrimSpace(spec.Description),
			Parameters:  params,
		})
		if toolName != "" {
			ext.handlers[toolName] = spec.Execute
			if spec.Direct {
				ext.direct = append(ext.direct, toolName)
			}
		}
		for _, g := range spec.PromptGuidelines {
			if trimmed := strings.TrimSpace(g); trimmed != "" {
				ext.guidelines = append(ext.guidelines, trimmed)
			}
		}
	}
	return ext
}

// ToolFunc wraps a single ToolHandler as a ready-to-register hyperion.Extension.
func ToolFunc(name, description string, parameters map[string]any, fn ToolHandler) hyperion.Extension {
	trimmed := strings.TrimSpace(name)
	extName := ""
	if trimmed != "" {
		extName = "tool." + trimmed
	}
	return NewToolExtension(extName, ToolSpec{
		Name:        trimmed,
		Description: description,
		Parameters:  parameters,
		Execute:     fn,
	})
}

func (e *toolExtension) Name() string { return e.name }

func (e *toolExtension) SystemPromptGuidelines() []string {
	return slices.Clone(e.guidelines)
}

// IntentExemptToolNames implements hyperion.IntentExemptToolProvider:
// direct tools keep their host schema and need no required `intent`.
func (e *toolExtension) IntentExemptToolNames() []string {
	return slices.Clone(e.direct)
}

func (e *toolExtension) Tools() []model.ToolDef {
	if len(e.defs) == 0 {
		return nil
	}
	out := make([]model.ToolDef, len(e.defs))
	for i, def := range e.defs {
		def.Parameters = cloneSchemaMap(def.Parameters)
		out[i] = def
	}
	return out
}

func (e *toolExtension) BeforeModelCall(context.Context, *hyperion.OutboundCall) error { return nil }
func (e *toolExtension) AfterModelCall(context.Context, model.Response, time.Time) error {
	return nil
}
func (e *toolExtension) Close(context.Context) error { return nil }

func (e *toolExtension) ExecuteTool(ctx context.Context, call model.Block) (model.Block, error) {
	handler := e.handlers[call.Name]
	if handler == nil {
		return model.Block{
			Kind:      model.BlockToolResult,
			ToolUseID: call.ID,
			Text:      fmt.Sprintf("tool %q has no handler", call.Name),
			IsError:   true,
		}, nil
	}

	input := json.RawMessage(`{}`)
	if trimmed := bytes.TrimSpace(call.Input); len(trimmed) > 0 {
		input = slices.Clone(trimmed)
	}
	out, err := handler(ctx, input)
	if err != nil {
		return model.Block{}, err
	}
	return model.Block{
		Kind:      model.BlockToolResult,
		ToolUseID: call.ID,
		Text:      out,
	}, nil
}

// Hooks collects optional callbacks across every hyperion.Extension lifecycle and
// capability interface so callers can register lightweight hooks without boilerplate.
type Hooks struct {
	SystemPromptSection    func() string
	SystemPromptGuidelines func() []string
	SessionEnvSection      func(workDir string) string
	RuntimePrelude         func(language string) (code, typeDecls string)
	BeforeTurn             func(ctx context.Context, turn int, prompt *string) error
	AfterTurn              func(ctx context.Context, res hyperion.TurnResult, turnErr error)
	BeforeToolCall         func(ctx context.Context, turn, step int, call *model.Block) (*model.Block, error)
	AfterToolCall          func(ctx context.Context, turn, step int, call model.Block, result *model.Block)
	BeforeModelCall        func(ctx context.Context, call *hyperion.OutboundCall) error
	AfterModelCall         func(ctx context.Context, resp model.Response, observedAt time.Time) error
	Close                  func(ctx context.Context) error
}

type hooksExtension struct {
	name  string
	hooks Hooks
}

var (
	_ hyperion.Extension                  = (*hooksExtension)(nil)
	_ hyperion.PromptContributor          = (*hooksExtension)(nil)
	_ hyperion.PromptGuidelineContributor = (*hooksExtension)(nil)
	_ hyperion.RuntimePreludeContributor  = (*hooksExtension)(nil)
	_ hyperion.TurnLifecycleHook          = (*hooksExtension)(nil)
	_ hyperion.ToolCallInterceptor        = (*hooksExtension)(nil)
)

// NewHooksExtension adapts a Hooks struct into a hyperion.Extension implementing
// PromptContributor, PromptGuidelineContributor, RuntimePreludeContributor,
// TurnLifecycleHook, and ToolCallInterceptor.
func NewHooksExtension(name string, hooks Hooks) hyperion.Extension {
	return &hooksExtension{
		name:  strings.TrimSpace(name),
		hooks: hooks,
	}
}

func (h *hooksExtension) Name() string           { return h.name }
func (h *hooksExtension) Tools() []model.ToolDef { return nil }

func (h *hooksExtension) SystemPromptSection() string {
	if h.hooks.SystemPromptSection == nil {
		return ""
	}
	return h.hooks.SystemPromptSection()
}

func (h *hooksExtension) SystemPromptGuidelines() []string {
	if h.hooks.SystemPromptGuidelines == nil {
		return nil
	}
	return h.hooks.SystemPromptGuidelines()
}

func (h *hooksExtension) SessionEnvSection(workDir string) string {
	if h.hooks.SessionEnvSection == nil {
		return ""
	}
	return h.hooks.SessionEnvSection(workDir)
}

func (h *hooksExtension) RuntimePrelude(language string) (string, string) {
	if h.hooks.RuntimePrelude == nil {
		return "", ""
	}
	return h.hooks.RuntimePrelude(language)
}

func (h *hooksExtension) BeforeTurn(ctx context.Context, turn int, prompt *string) error {
	if h.hooks.BeforeTurn == nil {
		return nil
	}
	return h.hooks.BeforeTurn(ctx, turn, prompt)
}

func (h *hooksExtension) AfterTurn(ctx context.Context, res hyperion.TurnResult, turnErr error) {
	if h.hooks.AfterTurn != nil {
		h.hooks.AfterTurn(ctx, res, turnErr)
	}
}

func (h *hooksExtension) BeforeToolCall(ctx context.Context, turn, step int, call *model.Block) (*model.Block, error) {
	if h.hooks.BeforeToolCall == nil {
		return nil, nil
	}
	return h.hooks.BeforeToolCall(ctx, turn, step, call)
}

func (h *hooksExtension) AfterToolCall(ctx context.Context, turn, step int, call model.Block, result *model.Block) {
	if h.hooks.AfterToolCall != nil {
		h.hooks.AfterToolCall(ctx, turn, step, call, result)
	}
}

func (h *hooksExtension) BeforeModelCall(ctx context.Context, call *hyperion.OutboundCall) error {
	if h.hooks.BeforeModelCall == nil {
		return nil
	}
	return h.hooks.BeforeModelCall(ctx, call)
}

func (h *hooksExtension) AfterModelCall(ctx context.Context, resp model.Response, observedAt time.Time) error {
	if h.hooks.AfterModelCall == nil {
		return nil
	}
	return h.hooks.AfterModelCall(ctx, resp, observedAt)
}

func (h *hooksExtension) Close(ctx context.Context) error {
	if h.hooks.Close == nil {
		return nil
	}
	return h.hooks.Close(ctx)
}

// ApproveAll returns an Approver that unconditionally allows every capability call.
func ApproveAll() hyperion.Approver {
	return func(context.Context, hyperion.ApprovalRequest) (bool, string) {
		return true, ""
	}
}

// DenyAll returns an Approver that unconditionally denies every capability call with reason.
func DenyAll(reason string) hyperion.Approver {
	msg := strings.TrimSpace(reason)
	if msg == "" {
		msg = "denied"
	}
	return func(context.Context, hyperion.ApprovalRequest) (bool, string) {
		return false, msg
	}
}

// AllowCapabilities returns an Approver that permits only the listed full capability names
// (for example "workspace.write_file" or "mcp.github.create_issue") and denies all others.
func AllowCapabilities(fullNames ...string) hyperion.Approver {
	allowed := make(map[string]struct{}, len(fullNames))
	for _, raw := range fullNames {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			allowed[trimmed] = struct{}{}
		}
	}
	return func(_ context.Context, req hyperion.ApprovalRequest) (bool, string) {
		capName := strings.TrimSpace(req.Capability)
		if _, ok := allowed[capName]; ok {
			return true, ""
		}
		return false, fmt.Sprintf("capability %q is not in allowlist", capName)
	}
}

// WithApprovalTimeout wraps inner so each approval decision fails closed if it exceeds timeout
// or if the caller's context is canceled.
func WithApprovalTimeout(timeout time.Duration, inner hyperion.Approver) hyperion.Approver {
	if inner == nil {
		return DenyAll("no approver configured")
	}
	if timeout <= 0 {
		return inner
	}
	return func(ctx context.Context, req hyperion.ApprovalRequest) (bool, string) {
		if ctx == nil {
			ctx = context.Background()
		}
		if err := ctx.Err(); err != nil {
			return false, "approval canceled"
		}

		tctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		type decision struct {
			allowed bool
			reason  string
		}
		done := make(chan decision, 1)
		go func() {
			allowed, reason := inner(tctx, req)
			done <- decision{allowed: allowed, reason: reason}
		}()

		select {
		case res := <-done:
			return res.allowed, res.reason
		case <-tctx.Done():
			if errors.Is(tctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
				return false, fmt.Sprintf("approval timed out after %s", timeout)
			}
			return false, "approval canceled"
		}
	}
}

func cloneSchemaMap(schema map[string]any) map[string]any {
	if schema == nil {
		return nil
	}
	cloned := make(map[string]any, len(schema))
	for key, val := range schema {
		cloned[key] = cloneSchemaValue(val)
	}
	return cloned
}

func cloneSchemaValue(val any) any {
	switch typed := val.(type) {
	case map[string]any:
		return cloneSchemaMap(typed)
	case []map[string]any:
		if typed == nil {
			return []map[string]any(nil)
		}
		cloned := make([]map[string]any, len(typed))
		for i, item := range typed {
			cloned[i] = cloneSchemaMap(item)
		}
		return cloned
	case []any:
		if typed == nil {
			return []any(nil)
		}
		cloned := make([]any, len(typed))
		for i, item := range typed {
			cloned[i] = cloneSchemaValue(item)
		}
		return cloned
	case []string:
		return slices.Clone(typed)
	case []int:
		return slices.Clone(typed)
	case []int64:
		return slices.Clone(typed)
	case []float64:
		return slices.Clone(typed)
	case []bool:
		return slices.Clone(typed)
	case []byte:
		return slices.Clone(typed)
	default:
		return val
	}
}
