// Package quickjs provides an isolated, pure-Go (zero-CGO) QuickJS-NG sandbox
// for Hyperion backed by wazero WebAssembly.
package quickjs

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/fastschema/qjs"
	"hyperion"
)

const (
	defaultMaxMemoryBytes uint64 = 64 << 20 // 64 MiB
	defaultExecTimeout           = 120 * time.Second
	defaultMaxStackBytes         = 2 << 20 // 2 MiB
	timeoutExitCode              = 124
)

var (
	warmupOnce sync.Once
	warmupErr  error
)

func init() {
	hyperion.RegisterSandboxRuntime(hyperion.SandboxRuntimeQuickJS, func(opts hyperion.SandboxBuildOptions) (hyperion.Sandbox, error) {
		return NewSandbox(Options{
			Bridge: opts.Bridge,
		})
	})
}

// Options configures a QuickJS Sandbox instance.
type Options struct {
	Bridge         *hyperion.HostBridge
	MaxMemoryBytes uint64
	DefaultTimeout time.Duration
}

// Sandbox executes isolated JavaScript (and lightweight TypeScript) snippets
// inside a fresh per-step QuickJS-NG WebAssembly isolate with no local
// filesystem, shell, environment variables, or arbitrary network access.
type Sandbox struct {
	bridge         *hyperion.HostBridge
	maxMemoryBytes uint64
	defaultTimeout time.Duration
	spec           hyperion.SandboxSpec

	mu        sync.Mutex
	closed    bool
	emptyCWD  string
	closeOnce sync.Once
	closeErr  error
}

var _ hyperion.Sandbox = (*Sandbox)(nil)

// NewSandbox initializes an isolated QuickJS-NG sandbox and pre-warms the
// shared WebAssembly module compilation with cancellation enabled.
func NewSandbox(opts Options) (*Sandbox, error) {
	maxMem := opts.MaxMemoryBytes
	if maxMem == 0 {
		maxMem = defaultMaxMemoryBytes
	}
	timeout := opts.DefaultTimeout
	if timeout <= 0 {
		timeout = defaultExecTimeout
	}

	emptyDir, err := createEmptyReadOnlyDir()
	if err != nil {
		return nil, err
	}

	if err := ensureCompiledWasmModule(emptyDir); err != nil {
		_ = removeEmptyReadOnlyDir(emptyDir)
		return nil, err
	}

	return &Sandbox{
		bridge:         opts.Bridge,
		maxMemoryBytes: maxMem,
		defaultTimeout: timeout,
		emptyCWD:       emptyDir,
		spec: hyperion.SandboxSpec{
			Name:        "quickjs",
			Language:    "javascript",
			RuntimeInfo: "QuickJS-NG (wazero, ES2023, isolated)",
			Network:     "bridge-only",
			Filesystem:  hyperion.FilesystemNone,
			NoShell:     true,
		},
	}, nil
}

// Spec returns the runtime capabilities advertised by the QuickJS sandbox.
func (s *Sandbox) Spec() hyperion.SandboxSpec {
	return s.spec
}

// Exec runs req in a brand-new QuickJS isolate, streaming console output via
// onChunk and mapping script/OOM/timeout errors to ExecResult with err == nil.
func (s *Sandbox) Exec(ctx context.Context, req hyperion.ExecRequest, onChunk func(hyperion.StreamChunk)) (hyperion.ExecResult, error) {
	if s.isClosed() {
		return hyperion.ExecResult{}, hyperion.ErrSandboxClosed
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return hyperion.ExecResult{
				Stderr:     "execution timed out before start\n",
				ExitCode:   timeoutExitCode,
				TimedOut:   true,
				ScriptPath: req.ScriptPath,
			}, nil
		}
		return hyperion.ExecResult{}, err
	}

	code, err := resolveSourceCode(req)
	if err != nil {
		return hyperion.ExecResult{}, err
	}
	preparedCode := stripBasicTypeScript(code)

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = s.defaultTimeout
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var chunkMu sync.Mutex
	stdoutCap := newStreamCapture("stdout", onChunk, &chunkMu)
	stderrCap := newStreamCapture("stderr", onChunk, &chunkMu)
	// Late/normal paths call Finalize (which flushes and closes); these defers
	// only matter on early returns, where they release the coalescing timers so
	// no chunk can be emitted after Exec has returned.
	defer stdoutCap.Close()
	defer stderrCap.Close()

	start := time.Now()
	rt, err := qjs.New(qjs.Option{
		Context:            execCtx,
		CloseOnContextDone: true,
		CWD:                s.emptyCWD,
		MemoryLimit:        clampMemoryLimit(s.maxMemoryBytes),
		MaxStackSize:       defaultMaxStackBytes,
		Stdout:             stdoutCap,
		Stderr:             stderrCap,
	})
	if err != nil {
		return s.classifyInfraOrTimeoutError(ctx, execCtx, err, req, stdoutCap, stderrCap, start, timeout)
	}
	defer safeCloseRuntime(rt)

	if err := bindSandboxEnvironment(execCtx, rt, s.bridge, req, stdoutCap, stderrCap); err != nil {
		return s.classifyInfraOrTimeoutError(ctx, execCtx, err, req, stdoutCap, stderrCap, start, timeout)
	}

	filename := scriptFilename(req)
	evalErr, panicked := evalSafely(rt, filename, preparedCode)
	duration := time.Since(start)

	if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
		stderrCap.WriteString(fmt.Sprintf("execution timed out after %s\n", timeout))
		return buildExecResult(stdoutCap, stderrCap, timeoutExitCode, duration, true, req.ScriptPath), nil
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return hyperion.ExecResult{}, ctx.Err()
	}

	if evalErr != nil {
		msg := formatEvalError(evalErr, panicked)
		if !strings.HasSuffix(msg, "\n") {
			msg += "\n"
		}
		stderrCap.WriteString(msg)
		return buildExecResult(stdoutCap, stderrCap, 1, duration, false, req.ScriptPath), nil
	}

	return buildExecResult(stdoutCap, stderrCap, 0, duration, false, req.ScriptPath), nil
}

// Close marks the sandbox closed and removes its empty WASI mount directory.
// Close is idempotent.
func (s *Sandbox) Close(_ context.Context) error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		dir := s.emptyCWD
		s.emptyCWD = ""
		s.mu.Unlock()

		if dir != "" {
			s.closeErr = removeEmptyReadOnlyDir(dir)
		}
	})
	return s.closeErr
}

func (s *Sandbox) isClosed() bool {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	return closed
}

func (s *Sandbox) classifyInfraOrTimeoutError(
	parentCtx context.Context,
	execCtx context.Context,
	err error,
	req hyperion.ExecRequest,
	stdoutCap *streamCapture,
	stderrCap *streamCapture,
	start time.Time,
	timeout time.Duration,
) (hyperion.ExecResult, error) {
	if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
		stderrCap.WriteString(fmt.Sprintf("execution timed out after %s\n", timeout))
		return buildExecResult(stdoutCap, stderrCap, timeoutExitCode, time.Since(start), true, req.ScriptPath), nil
	}
	if errors.Is(parentCtx.Err(), context.Canceled) {
		return hyperion.ExecResult{}, parentCtx.Err()
	}
	return hyperion.ExecResult{}, err
}

func evalSafely(rt *qjs.Runtime, filename, code string) (evalErr error, panicked bool) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			evalErr = qjs.AnyToError(r)
		}
	}()

	val, err := rt.Eval(filename, qjs.Code(code), qjs.FlagAsync(), qjs.FlagStrict())
	if val != nil {
		val.Free()
	}
	return err, false
}

func safeCloseRuntime(rt *qjs.Runtime) {
	if rt == nil {
		return
	}
	defer func() {
		_ = recover()
	}()
	rt.Close()
}

func ensureCompiledWasmModule(emptyDir string) error {
	warmupOnce.Do(func() {
		rt, err := qjs.New(qjs.Option{
			Context:            context.Background(),
			CloseOnContextDone: true,
			CWD:                emptyDir,
			MemoryLimit:        clampMemoryLimit(defaultMaxMemoryBytes),
			MaxStackSize:       defaultMaxStackBytes,
		})
		if err != nil {
			warmupErr = fmt.Errorf("compile quickjs wasm module: %w", err)
			return
		}
		safeCloseRuntime(rt)
	})
	return warmupErr
}

func createEmptyReadOnlyDir() (string, error) {
	dir, err := os.MkdirTemp("", "hyperion-quickjs-empty-*")
	if err != nil {
		return "", fmt.Errorf("create empty quickjs cwd: %w", err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("chmod empty quickjs cwd: %w", err)
	}
	return dir, nil
}

func removeEmptyReadOnlyDir(dir string) error {
	_ = os.Chmod(dir, 0o700)
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove empty quickjs cwd: %w", err)
	}
	return nil
}

func resolveSourceCode(req hyperion.ExecRequest) (string, error) {
	if req.Code != "" || strings.TrimSpace(req.ScriptPath) == "" {
		return req.Code, nil
	}
	raw, err := os.ReadFile(req.ScriptPath)
	if err != nil {
		return "", fmt.Errorf("read script %q: %w", req.ScriptPath, err)
	}
	return string(raw), nil
}

func scriptFilename(req hyperion.ExecRequest) string {
	if id := strings.TrimSpace(req.StepID); id != "" {
		return fmt.Sprintf("step_%s.js", id)
	}
	return "step.js"
}

func clampMemoryLimit(bytes uint64) int {
	if bytes > math.MaxInt {
		return math.MaxInt
	}
	return int(bytes)
}

func formatEvalError(err error, panicked bool) string {
	msg := err.Error()
	if panicked {
		// Trim verbose Go stack dumps that fastschema/qjs attaches on WASM traps/OOM.
		if idx := strings.Index(msg, "\nstack: "); idx >= 0 {
			msg = strings.TrimSpace(msg[:idx])
		}
	}
	return msg
}

func buildExecResult(
	stdoutCap *streamCapture,
	stderrCap *streamCapture,
	exitCode int,
	duration time.Duration,
	timedOut bool,
	scriptPath string,
) hyperion.ExecResult {
	stdoutText, stdoutTrunc := stdoutCap.Finalize()
	stderrText, stderrTrunc := stderrCap.Finalize()
	return hyperion.ExecResult{
		Stdout:     stdoutText,
		Stderr:     stderrText,
		ExitCode:   exitCode,
		Duration:   duration,
		TimedOut:   timedOut,
		Truncated:  stdoutTrunc || stderrTrunc,
		ScriptPath: scriptPath,
	}
}
