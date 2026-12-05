// extension_hooks.go defines optional capability interfaces implemented by Extensions
// and deterministic registration-order dispatchers on ExtensionRegistry:
//   - PromptContributor: static system prompt sections and per-workspace <session_env> sections.
//   - RuntimePreludeContributor: language-matched in-sandbox helper code and ambient declarations.
//   - TurnLifecycleHook: pre-turn prompt rewrite/validation and post-turn outcome observation.
//   - ToolCallInterceptor: unified before/after middleware across built-in and extension tool calls.
package hyperion

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"hyperion/model"
)

// PromptContributor is an optional interface implemented by Extensions that append
// cache-safe static guidance to the system prompt or workspace metadata inside <session_env>.
type PromptContributor interface {
	SystemPromptSection() string
	SessionEnvSection(workDir string) string
}

// PromptGuidelineContributor is an optional interface implemented by Extensions that
// contribute concise, tool- or capability-scoped bullet guidelines into section 1
// of the default system prompt.
type PromptGuidelineContributor interface {
	SystemPromptGuidelines() []string
}

// RuntimePreludeContributor is an optional interface implemented by Extensions that
// inject language-matched helper code and TypeScript declarations into BuildRuntimePrelude.
type RuntimePreludeContributor interface {
	RuntimePrelude(language string) (code string, typeDecls string)
}

// TurnLifecycleHook is an optional interface implemented by Extensions that inspect,
// expand, or reject user prompts before message recording and observe final turn results.
type TurnLifecycleHook interface {
	BeforeTurn(ctx context.Context, turn int, prompt *string) error
	AfterTurn(ctx context.Context, res TurnResult, turnErr error)
}

// ToolCallInterceptor is an optional interface implemented by Extensions that intercept,
// rewrite, short-circuit, or audit built-in and extension tool calls.
type ToolCallInterceptor interface {
	BeforeToolCall(ctx context.Context, turn, step int, call *model.Block) (*model.Block, error)
	AfterToolCall(ctx context.Context, turn, step int, call model.Block, result *model.Block)
}

// SystemPromptSections collects non-empty static system prompt sections from registered
// PromptContributor extensions in deterministic registration order.
func (r *ExtensionRegistry) SystemPromptSections() []string {
	var sections []string
	for _, ext := range r.snapshot() {
		contributor, ok := ext.(PromptContributor)
		if !ok {
			continue
		}
		if section := strings.TrimSpace(contributor.SystemPromptSection()); section != "" {
			sections = append(sections, section)
		}
	}
	return sections
}

// SystemPromptGuidelines collects non-empty static prompt guidelines from registered
// PromptGuidelineContributor extensions in deterministic registration order.
func (r *ExtensionRegistry) SystemPromptGuidelines() []string {
	var guidelines []string
	for _, ext := range r.snapshot() {
		contributor, ok := ext.(PromptGuidelineContributor)
		if !ok {
			continue
		}
		for _, raw := range contributor.SystemPromptGuidelines() {
			if trimmed := strings.TrimSpace(raw); trimmed != "" {
				guidelines = append(guidelines, trimmed)
			}
		}
	}
	return guidelines
}

// SessionEnvSections collects non-empty per-workspace <session_env> sections from registered
// PromptContributor extensions in deterministic registration order.
func (r *ExtensionRegistry) SessionEnvSections(workDir string) []string {
	var sections []string
	for _, ext := range r.snapshot() {
		contributor, ok := ext.(PromptContributor)
		if !ok {
			continue
		}
		if section := strings.TrimSpace(contributor.SessionEnvSection(workDir)); section != "" {
			sections = append(sections, section)
		}
	}
	return sections
}

// RuntimePreludes collects non-empty sandbox prelude code snippets and type declarations
// from registered RuntimePreludeContributor extensions in deterministic registration order.
func (r *ExtensionRegistry) RuntimePreludes(language string) ([]string, []string) {
	return collectRuntimePreludes(language, r.snapshot())
}

func collectRuntimePreludes(language string, extensions []Extension) ([]string, []string) {
	var codes []string
	var typeDecls []string
	for _, ext := range extensions {
		contributor, ok := ext.(RuntimePreludeContributor)
		if !ok {
			continue
		}
		code, decls := contributor.RuntimePrelude(language)
		if trimmedCode := strings.TrimSpace(code); trimmedCode != "" {
			codes = append(codes, trimmedCode)
		}
		if trimmedDecls := strings.TrimSpace(decls); trimmedDecls != "" {
			typeDecls = append(typeDecls, trimmedDecls)
		}
	}
	return codes, typeDecls
}

// BeforeTurn runs each TurnLifecycleHook.BeforeTurn in registration order, allowing
// in-place prompt expansion or early rejection before user message recording.
func (r *ExtensionRegistry) BeforeTurn(ctx context.Context, turn int, prompt *string) error {
	if prompt == nil {
		return errors.New("hyperion: turn prompt pointer is nil")
	}
	for _, ext := range r.snapshot() {
		hook, ok := ext.(TurnLifecycleHook)
		if !ok {
			continue
		}
		if err := hook.BeforeTurn(ctx, turn, prompt); err != nil {
			return fmt.Errorf("extension %s before turn: %w", strings.TrimSpace(ext.Name()), err)
		}
	}
	return nil
}

// AfterTurn notifies each TurnLifecycleHook.AfterTurn in registration order once a turn exits.
func (r *ExtensionRegistry) AfterTurn(ctx context.Context, res TurnResult, turnErr error) {
	for _, ext := range r.snapshot() {
		hook, ok := ext.(TurnLifecycleHook)
		if !ok {
			continue
		}
		hook.AfterTurn(ctx, res, turnErr)
	}
}

// BeforeToolCall runs each ToolCallInterceptor.BeforeToolCall in registration order.
// Returning a non-nil *model.Block immediately short-circuits tool execution with that block.
func (r *ExtensionRegistry) BeforeToolCall(ctx context.Context, turn, step int, call *model.Block) (*model.Block, error) {
	if call == nil {
		return nil, nil
	}
	for _, ext := range r.snapshot() {
		interceptor, ok := ext.(ToolCallInterceptor)
		if !ok {
			continue
		}
		shortCircuit, err := interceptor.BeforeToolCall(ctx, turn, step, call)
		if err != nil {
			return nil, fmt.Errorf("extension %s before tool call: %w", strings.TrimSpace(ext.Name()), err)
		}
		if shortCircuit != nil {
			cloned := cloneBlock(*shortCircuit)
			return &cloned, nil
		}
	}
	return nil, nil
}

// AfterToolCall runs each ToolCallInterceptor.AfterToolCall in registration order.
func (r *ExtensionRegistry) AfterToolCall(ctx context.Context, turn, step int, call model.Block, result *model.Block) {
	if result == nil {
		return
	}
	for _, ext := range r.snapshot() {
		interceptor, ok := ext.(ToolCallInterceptor)
		if !ok {
			continue
		}
		interceptor.AfterToolCall(ctx, turn, step, cloneBlock(call), result)
	}
}

func cloneBlock(blk model.Block) model.Block {
	if blk.Input != nil {
		blk.Input = slices.Clone(blk.Input)
	}
	return blk
}
