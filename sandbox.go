// Package hyperion implements a minimal, code-first agent runtime with a
// pluggable execution sandbox, cache-safe system prompt, and replayable traces.
//
// 本文件（sandbox.go）定义了整套 Harness 与具体执行环境之间唯一的抽象接缝（Execution Seam）：
// 上层循环（loop.go）只依赖 Sandbox 接口与 ExecRequest/ExecResult 契约，不关心底层是本地 Bun、
// macOS Seatbelt、Docker 容器还是远端 Worker。密钥管理、权限审批与 HostBridge 能力代理留在宿主进程内，
// 沙箱只负责代码隔离执行与输出采集。
package hyperion

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrSandboxClosed is returned when Exec is invoked after Sandbox.Close has completed.
var ErrSandboxClosed = errors.New("hyperion: sandbox is closed")

const (
	// FilesystemWorkspaceRW indicates the sandbox may read and write inside WorkDir.
	FilesystemWorkspaceRW = "workspace-rw"
	// FilesystemWorkspaceRO indicates the sandbox is restricted from mutating WorkDir.
	FilesystemWorkspaceRO = "workspace-ro"
	// FilesystemNone indicates the sandbox has no local filesystem access (e.g. QuickJS isolate).
	FilesystemNone = "none"
)

// Sandbox is the sole execution seam for running agent-authored code.
// Implementations (local Bun, macOS seatbelt, Docker, remote workers) own
// isolation while host capability proxies and secrets remain in the host process.
//
// 错误语义约定（非常关键）：
//   - 脚本运行出错（语法错误、非零 exit code、超时）必须返回「合法 ExecResult + err == nil」，
//     这样 RunTurn 会把 stderr 打包成 is_error=true 的 tool_result 喂回给模型，让模型自纠错；
//   - 只有沙箱基础设施本身故障（如进程起不来、管道损坏）或 ctx 取消时才返回非 nil 的 Go error。
type Sandbox interface {
	// Spec describes runtime capabilities for prompt assembly and trace metadata.
	Spec() SandboxSpec

	// Exec executes a code step, streaming chunks via onChunk and returning the final result.
	// Non-zero script exit codes return a populated ExecResult with a nil Go error so the
	// model can inspect stderr and self-correct.
	Exec(ctx context.Context, req ExecRequest, onChunk func(StreamChunk)) (ExecResult, error)

	// Close releases any persistent sandbox resources.
	Close(ctx context.Context) error
}

// SandboxSpec declares the environment exposed by a Sandbox implementation.
type SandboxSpec struct {
	Name        string `json:"name"`
	Language    string `json:"language"`
	RuntimeInfo string `json:"runtime_info"`
	Network     string `json:"network"`
	Filesystem  string `json:"filesystem"`
	NoShell     bool   `json:"no_shell,omitempty"`
}

// ExecRequest describes a single code execution step.
//
// 关键字段设计考量：
//   - ScriptPath：TraceWriter 会先写好 steps/NNN_*.ts，沙箱直接执行该文件而非另建临时副本，
//     保证模型实际运行的代码与 trace 落盘脚本逐字节一致，事后可直接 `bun run` 独立回放。
//   - PreludeCode：取代原先绑定 Bun 的 PreloadPath 文件路径，只传抽象源码；各 Sandbox 实现
//     自行按原生方式加载（如 LocalBunSandbox 按内容哈希写盘并挂 --preload，Python/容器沙箱走各自入口）。
//   - BridgeAuth：单步级（per-step）临时 Bearer Token，exec 结束立即 revoke，避免跨步重放或泄露。
type ExecRequest struct {
	StepID      string
	Intent      string
	Code        string
	WorkDir     string
	ScriptPath  string        // When set, execute this pre-written trace script directly.
	PreludeCode string        // Optional runtime prelude source injected by the Sandbox using its native mechanism (Bun --preload, Node --import, container mount, Python launcher, etc.).
	Timeout     time.Duration // <= 0 defaults to sandbox standard timeout.
	BridgeAddr  string        // Host capability proxy URL.
	BridgeAuth  string        // Single-step bearer token for host capability proxy.
}

// CmdResult holds the structured result of one runCmd invocation, captured via
// the HYPERION_CMD_LOG side-channel log file written by the runtime prelude.
type CmdResult struct {
	ExitCode   int   `json:"exit_code"`
	TimedOut   bool  `json:"timed_out"`
	DurationMS int64 `json:"duration_ms"`
}

// ExecResult captures the finalized outcome of one Sandbox.Exec call.
type ExecResult struct {
	Stdout       string        `json:"stdout"`
	Stderr       string        `json:"stderr"`
	ExitCode     int           `json:"exit_code"`
	Duration     time.Duration `json:"duration"`
	TimedOut     bool          `json:"timed_out"`
	Truncated    bool          `json:"truncated"`
	ScriptPath   string        `json:"script_path,omitempty"`
	ChangedFiles []string      `json:"changed_files,omitempty"`
	// CmdResults contains one entry per runCmd call in execution order, populated
	// from the HYPERION_CMD_LOG side-channel. Empty when the sandbox does not support
	// the side-channel or the script made no runCmd calls.
	CmdResults []CmdResult `json:"cmd_results,omitempty"`
}

// StreamChunk delivers incremental stdout or stderr output from a running step.
type StreamChunk struct {
	Stream string // "stdout" | "stderr"
	Text   string
}

// SandboxCloseEvent provides context to SandboxCloseHook callbacks during teardown.
type SandboxCloseEvent struct {
	Spec SandboxSpec
}

// SandboxCloseHook runs during sandbox teardown before underlying resources are released.
type SandboxCloseHook func(ctx context.Context, ev SandboxCloseEvent) error

// closeHookList 供通用装饰器 hookedSandbox 与具体实现（如 LocalBunSandbox）复用，
// 避免每新增一种沙箱都重写一遍并发安全的钩子管理。
type closeHookList struct {
	mu    sync.Mutex
	hooks []SandboxCloseHook
}

func (l *closeHookList) add(hook SandboxCloseHook) {
	if hook == nil {
		return
	}
	l.mu.Lock()
	l.hooks = append(l.hooks, hook)
	l.mu.Unlock()
}

func (l *closeHookList) run(ctx context.Context, ev SandboxCloseEvent) error {
	// 先拷贝切片再解锁：防止 hook 回调内部重入导致死锁，也不长时间持锁阻塞外部。
	l.mu.Lock()
	hooks := make([]SandboxCloseHook, len(l.hooks))
	copy(hooks, l.hooks)
	l.mu.Unlock()

	// 按注册先后（FIFO）逐个执行，单个 hook 报错不短路后续清理逻辑，最终合并返回全部错误。
	var errs []error
	for _, h := range hooks {
		if h == nil {
			continue
		}
		if err := h(ctx, ev); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

type hookedSandbox struct {
	inner     Sandbox
	hooks     closeHookList
	closeOnce sync.Once
	closeErr  error
}

// WithCloseHooks wraps sb so that non-nil hooks run in registration order before
// sb.Close(ctx) is called. Close is idempotent across repeated calls.
//
// 用装饰器扩展关闭生命周期而不是直接往 Sandbox 核心接口里塞 OnClose 方法，
// 可以保持最小实现（如测试 stub 或第三方 Sandbox）零改动成本；
// 若传入的 hooks 全为 nil 则直接原样返回 sb，避免多一层无用包装。
func WithCloseHooks(sb Sandbox, hooks ...SandboxCloseHook) Sandbox {
	if sb == nil {
		return nil
	}
	wrapped := &hookedSandbox{inner: sb}
	for _, h := range hooks {
		wrapped.hooks.add(h)
	}
	if len(wrapped.hooks.hooks) == 0 {
		return sb
	}
	return wrapped
}

func (h *hookedSandbox) Spec() SandboxSpec {
	return h.inner.Spec()
}

func (h *hookedSandbox) Exec(ctx context.Context, req ExecRequest, onChunk func(StreamChunk)) (ExecResult, error) {
	return h.inner.Exec(ctx, req, onChunk)
}

func (h *hookedSandbox) Close(ctx context.Context) error {
	return h.closeWith(ctx, h.inner.Spec(), h.inner)
}

func (h *hookedSandbox) closeWith(ctx context.Context, spec SandboxSpec, inner Sandbox) error {
	// 用 sync.Once 保证即使 Session.Close 与外层 defer 重复调用 Close，钩子也只触发一次；
	// 并且严格在 inner.Close 释放沙箱资源之前执行（比如要采集沙箱快照或工作区 diff 时资源仍可用）。
	h.closeOnce.Do(func() {
		hookErr := h.hooks.run(ctx, SandboxCloseEvent{Spec: spec})
		innerErr := inner.Close(ctx)
		h.closeErr = errors.Join(hookErr, innerErr)
	})
	return h.closeErr
}

// readOnlyEnforcer is an optional unexported interface implemented by sandboxes
// (such as *LocalBunSandbox and *hookedSandbox) that can upgrade a read-write
// instance into an OS-enforced read-only view without mutating the original handle.
type readOnlyEnforcer interface {
	enforceReadOnly() Sandbox
}

var _ readOnlyEnforcer = (*hookedSandbox)(nil)

func (h *hookedSandbox) enforceReadOnly() Sandbox {
	if h == nil || h.inner == nil {
		return h
	}
	enforcer, ok := h.inner.(readOnlyEnforcer)
	if !ok {
		return nil
	}
	enforcedInner := enforcer.enforceReadOnly()
	if enforcedInner == nil {
		return nil
	}
	return &readOnlyHookedSandbox{
		parent: h,
		inner:  enforcedInner,
	}
}

type readOnlyHookedSandbox struct {
	parent *hookedSandbox
	inner  Sandbox
}

func (r *readOnlyHookedSandbox) Spec() SandboxSpec {
	return r.inner.Spec()
}

func (r *readOnlyHookedSandbox) Exec(ctx context.Context, req ExecRequest, onChunk func(StreamChunk)) (ExecResult, error) {
	return r.inner.Exec(ctx, req, onChunk)
}

func (r *readOnlyHookedSandbox) Close(ctx context.Context) error {
	return r.parent.closeWith(ctx, r.inner.Spec(), r.inner)
}

type readOnlySpecSandbox struct {
	inner Sandbox
}

func withReadOnlySpec(sb Sandbox) Sandbox {
	if sb == nil || isReadOnlySpec(sb.Spec()) || isNoFilesystemSpec(sb.Spec()) {
		return sb
	}
	if enforcer, ok := sb.(readOnlyEnforcer); ok {
		if enforced := enforcer.enforceReadOnly(); enforced != nil {
			return enforced
		}
	}
	return &readOnlySpecSandbox{inner: sb}
}

func (r *readOnlySpecSandbox) Spec() SandboxSpec {
	spec := r.inner.Spec()
	spec.Filesystem = FilesystemWorkspaceRO
	return spec
}

func (r *readOnlySpecSandbox) Exec(ctx context.Context, req ExecRequest, onChunk func(StreamChunk)) (ExecResult, error) {
	return r.inner.Exec(ctx, req, onChunk)
}

func (r *readOnlySpecSandbox) Close(ctx context.Context) error {
	return r.inner.Close(ctx)
}
