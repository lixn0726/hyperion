// extension.go defines the session-level Extension seam and deterministic ExtensionRegistry:
//   - Canonical history stays untouched in Session.messages (SequencedMessage with immutable trace Seq).
//   - Extensions inspect or rewrite only the per-step OutboundCall projection before model streaming.
//   - Optional capability interfaces (PromptContributor, RuntimePreludeContributor, TurnLifecycleHook,
//     and ToolCallInterceptor) live in extension_hooks.go.
package hyperion

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"hyperion/model"
)

// SequencedMessage pairs a conversation message with its immutable 1-based trace sequence ID.
// Synthetic projection messages (such as m[0]/m[1] history headers) carry Seq == 0.
type SequencedMessage struct {
	Seq int
	Msg model.Message
}

// ArchivedOutputRef binds a unique tool_use ID to its persisted step output artifact relative to TraceDir.
type ArchivedOutputRef struct {
	OutFile   string `json:"out_file"`
	ByteCount int    `json:"byte_count,omitempty"`
}

// OutboundCall carries a mutable copy of the outbound model request context
// inspected or projected by registered Extensions right before streaming.
type OutboundCall struct {
	Turn   int
	Model  string
	System string
	// Tools is the tool schema slice sent with this call; compaction token
	// estimation counts its serialized size so large schemas are not invisible.
	Tools           []model.ToolDef
	Messages        []SequencedMessage
	LastInputTokens int64
	LastResponseAt  time.Time
	OnCompacted     func(CompactionResult)
}

// WireMessages extracts the provider-facing model.Message slice from c.Messages.
func (c *OutboundCall) WireMessages() []model.Message {
	if c == nil || len(c.Messages) == 0 {
		return nil
	}
	wire := make([]model.Message, len(c.Messages))
	for i, entry := range c.Messages {
		wire[i] = cloneMessage(entry.Msg)
	}
	return wire
}

// CloneSequencedMessages returns a deep block-level copy of msgs so extensions can
// rewrite outbound views without mutating canonical session history.
func CloneSequencedMessages(msgs []SequencedMessage) []SequencedMessage {
	if msgs == nil {
		return nil
	}
	cloned := make([]SequencedMessage, len(msgs))
	for i, entry := range msgs {
		cloned[i] = SequencedMessage{
			Seq: entry.Seq,
			Msg: cloneMessage(entry.Msg),
		}
	}
	return cloned
}

func cloneMessage(msg model.Message) model.Message {
	if msg.Blocks == nil {
		return model.Message{Role: msg.Role}
	}
	blocks := make([]model.Block, len(msg.Blocks))
	for i, blk := range msg.Blocks {
		blocks[i] = cloneBlock(blk)
	}
	return model.Message{
		Role:   msg.Role,
		Blocks: blocks,
	}
}

// Extension defines the session-scoped lifecycle seam for built-in and external
// extensions (context projection, tool providers, telemetry).
type Extension interface {
	Name() string
	Tools() []model.ToolDef
	BeforeModelCall(ctx context.Context, call *OutboundCall) error
	AfterModelCall(ctx context.Context, resp model.Response, observedAt time.Time) error
	Close(ctx context.Context) error
}

// ToolExecutor is an optional interface implemented by Extensions that execute
// custom tools advertised via Extension.Tools().
type ToolExecutor interface {
	ExecuteTool(ctx context.Context, call model.Block) (model.Block, error)
}

// ExtensionRegistry maintains an insertion-ordered, concurrency-safe collection
// of active Extensions. Snapshot reads guarantee deterministic order for prompt cache stability.
type ExtensionRegistry struct {
	mu            sync.RWMutex
	order         []Extension
	byName        map[string]int
	reservedTools map[string]struct{}
	closed        bool
}

// NewExtensionRegistry builds an ExtensionRegistry populated with initial extensions in order.
func NewExtensionRegistry(initial ...Extension) (*ExtensionRegistry, error) {
	reg := &ExtensionRegistry{
		byName: make(map[string]int, len(initial)),
	}
	for _, ext := range initial {
		if err := reg.Register(ext); err != nil {
			return nil, err
		}
	}
	return reg, nil
}

// Register appends ext if non-nil and its trimmed name is non-empty and unique.
func (r *ExtensionRegistry) Register(ext Extension) error {
	if r == nil {
		return errors.New("extension registry is nil")
	}
	if ext == nil {
		return errors.New("extension must not be nil")
	}
	name := strings.TrimSpace(ext.Name())
	if name == "" {
		return errors.New("extension name must not be empty")
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return errors.New("extension registry is closed")
	}
	if r.byName == nil {
		r.byName = make(map[string]int)
	}
	if _, exists := r.byName[name]; exists {
		return fmt.Errorf("extension %q already registered", name)
	}
	if err := r.validateExtensionToolsLocked(name, ext.Tools()); err != nil {
		return err
	}
	r.byName[name] = len(r.order)
	r.order = append(r.order, ext)
	return nil
}

// SetReservedToolNames declares built-in tool names that extensions must not shadow,
// validating any already-registered extensions atomically.
func (r *ExtensionRegistry) SetReservedToolNames(names ...string) error {
	if r == nil {
		return errors.New("extension registry is nil")
	}
	reserved := make(map[string]struct{}, len(names))
	for _, raw := range names {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			reserved[trimmed] = struct{}{}
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	seen := make(map[string]string)
	for _, ext := range r.order {
		extName := strings.TrimSpace(ext.Name())
		for _, tool := range ext.Tools() {
			toolName := strings.TrimSpace(tool.Name)
			if toolName == "" {
				continue
			}
			if _, isReserved := reserved[toolName]; isReserved {
				return fmt.Errorf("extension %q tool %q collides with built-in tool", extName, toolName)
			}
			if owner, dup := seen[toolName]; dup {
				return fmt.Errorf("extension %q tool %q collides with extension %q", extName, toolName, owner)
			}
			seen[toolName] = extName
		}
	}
	r.reservedTools = reserved
	return nil
}

func (r *ExtensionRegistry) validateExtensionToolsLocked(extName string, candidateTools []model.ToolDef) error {
	seenInCandidate := make(map[string]struct{}, len(candidateTools))
	for _, tool := range candidateTools {
		toolName := strings.TrimSpace(tool.Name)
		if toolName == "" {
			continue
		}
		if _, isReserved := r.reservedTools[toolName]; isReserved {
			return fmt.Errorf("extension %q tool %q collides with built-in tool", extName, toolName)
		}
		if _, dupSelf := seenInCandidate[toolName]; dupSelf {
			return fmt.Errorf("extension %q advertises duplicate tool %q", extName, toolName)
		}
		seenInCandidate[toolName] = struct{}{}
		for _, existing := range r.order {
			if extensionAdvertisesTool(existing, toolName) {
				return fmt.Errorf("extension %q tool %q collides with extension %q", extName, toolName, strings.TrimSpace(existing.Name()))
			}
		}
	}
	return nil
}

// Unregister removes the named extension while preserving remaining registration order,
// then closes the removed extension outside the registry lock.
func (r *ExtensionRegistry) Unregister(ctx context.Context, name string) error {
	if r == nil {
		return errors.New("extension registry is nil")
	}
	trimmed := strings.TrimSpace(name)

	r.mu.Lock()
	idx, exists := r.byName[trimmed]
	if !exists {
		r.mu.Unlock()
		return fmt.Errorf("extension %q is not registered", trimmed)
	}
	removed := r.order[idx]
	r.order = slices.Delete(r.order, idx, idx+1)
	delete(r.byName, trimmed)
	for i := idx; i < len(r.order); i++ {
		r.byName[strings.TrimSpace(r.order[i].Name())] = i
	}
	r.mu.Unlock()

	return removed.Close(ctx)
}

// Names returns registered extension names in deterministic registration order.
func (r *ExtensionRegistry) Names() []string {
	exts := r.snapshot()
	names := make([]string, len(exts))
	for i, ext := range exts {
		names[i] = strings.TrimSpace(ext.Name())
	}
	return names
}

// Tools returns all extension-contributed tool definitions in registration order.
func (r *ExtensionRegistry) Tools() []model.ToolDef {
	exts := r.snapshot()
	var tools []model.ToolDef
	for _, ext := range exts {
		for _, tool := range ext.Tools() {
			// Deep-clone JSON schema maps so callers cannot mutate shared extension state.
			tool.Parameters = cloneSchemaMap(tool.Parameters)
			tools = append(tools, tool)
		}
	}
	return tools
}

// ExecuteTool dispatches a tool call to the first registered Extension advertising call.Name.
func (r *ExtensionRegistry) ExecuteTool(ctx context.Context, call model.Block) (model.Block, bool, error) {
	for _, ext := range r.snapshot() {
		if !extensionAdvertisesTool(ext, call.Name) {
			continue
		}
		executor, ok := ext.(ToolExecutor)
		if !ok {
			return model.Block{
				Kind:      model.BlockToolResult,
				ToolUseID: call.ID,
				Text:      fmt.Sprintf("tool %q advertised by extension %q has no ToolExecutor implementation", call.Name, strings.TrimSpace(ext.Name())),
				IsError:   true,
			}, true, nil
		}
		blk, err := executor.ExecuteTool(ctx, call)
		if err != nil {
			return blk, true, err
		}
		blk.Kind = model.BlockToolResult
		blk.ToolUseID = call.ID
		return blk, true, nil
	}
	return model.Block{}, false, nil
}

func extensionAdvertisesTool(ext Extension, toolName string) bool {
	for _, tool := range ext.Tools() {
		if tool.Name == toolName {
			return true
		}
	}
	return false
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

// BeforeModelCall runs each extension's outbound projection hook in registration order.
func (r *ExtensionRegistry) BeforeModelCall(ctx context.Context, call *OutboundCall) error {
	for _, ext := range r.snapshot() {
		if err := ext.BeforeModelCall(ctx, call); err != nil {
			return fmt.Errorf("extension %s before model call: %w", strings.TrimSpace(ext.Name()), err)
		}
	}
	return nil
}

// AfterModelCall runs each extension's post-call observation hook in registration order.
func (r *ExtensionRegistry) AfterModelCall(ctx context.Context, resp model.Response, observedAt time.Time) error {
	for _, ext := range r.snapshot() {
		if err := ext.AfterModelCall(ctx, resp, observedAt); err != nil {
			return fmt.Errorf("extension %s after model call: %w", strings.TrimSpace(ext.Name()), err)
		}
	}
	return nil
}

// Close detaches all registered extensions idempotently and closes them in LIFO order.
func (r *ExtensionRegistry) Close(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	r.closed = true
	exts := r.order
	r.order = nil
	r.byName = nil
	r.mu.Unlock()

	var closeErrs []error
	for i := len(exts) - 1; i >= 0; i-- {
		if err := exts[i].Close(ctx); err != nil {
			closeErrs = append(closeErrs, fmt.Errorf("close extension %s: %w", strings.TrimSpace(exts[i].Name()), err))
		}
	}
	return errors.Join(closeErrs...)
}

func (r *ExtensionRegistry) snapshot() []Extension {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Clone(r.order)
}
