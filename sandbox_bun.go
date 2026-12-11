package hyperion

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"hyperion/internal/scrub"
)

const (
	defaultBunTimeout = 120 * time.Second
	bunVersionTimeout = 3 * time.Second
	maxStreamRetain   = 512 * 1024
	streamReadChunk   = 4096
	termGracePeriod   = 2 * time.Second
	retainedCapNotice = "\n... [sandbox stream retained cap reached at 512 KiB] ...\n"
)

func init() {
	RegisterSandboxRuntime(SandboxRuntimeBun, func(opts SandboxBuildOptions) (Sandbox, error) {
		mode := opts.Mode
		if mode == "" {
			mode = SafetyModeAuto
		}
		return NewLocalBunSandboxWithOptions(LocalBunOptions{
			BunBin:     opts.BunBin,
			ReadOnly:   mode == SafetyModeReadOnly,
			SafetyMode: mode,
			OSSandbox:  opts.OSSandbox,
		})
	})
}

// LocalBunOptions configures a LocalBunSandbox instance.
type LocalBunOptions struct {
	BunBin     string
	ReadOnly   bool
	SafetyMode SafetyMode
	OSSandbox  OSSandboxConfig
}

// LocalBunSandbox executes agent-authored TypeScript snippets using a local Bun runtime.
type LocalBunSandbox struct {
	bunBin     string
	readOnly   bool
	safetyMode SafetyMode
	osSandbox  OSSandboxConfig
	spec       SandboxSpec

	mu         sync.Mutex
	closed     bool
	preludeDir string
	preludes   map[[32]byte]string

	closeHooks closeHookList
	closeOnce  sync.Once
	closeErr   error
}

var (
	_ Sandbox          = (*LocalBunSandbox)(nil)
	_ readOnlyEnforcer = (*LocalBunSandbox)(nil)
	_ Sandbox          = (*readOnlyLocalBunSandbox)(nil)
)

type readOnlyLocalBunSandbox struct {
	base *LocalBunSandbox
	spec SandboxSpec
}

func (s *LocalBunSandbox) enforceReadOnly() Sandbox {
	if s == nil || s.readOnly {
		return s
	}
	spec := s.spec
	spec.Filesystem = FilesystemWorkspaceRO
	return &readOnlyLocalBunSandbox{
		base: s,
		spec: spec,
	}
}

func (r *readOnlyLocalBunSandbox) Spec() SandboxSpec {
	return r.spec
}

func (r *readOnlyLocalBunSandbox) Exec(ctx context.Context, req ExecRequest, onChunk func(StreamChunk)) (ExecResult, error) {
	return r.base.execWithMode(ctx, req, onChunk, true)
}

func (r *readOnlyLocalBunSandbox) Close(ctx context.Context) error {
	return r.base.closeWithSpec(ctx, r.spec)
}

// NewLocalBunSandbox locates and verifies the Bun binary and returns a read-write Sandbox.
func NewLocalBunSandbox(bunBin string) (*LocalBunSandbox, error) {
	return NewLocalBunSandboxWithOptions(LocalBunOptions{BunBin: bunBin})
}

// NewLocalBunSandboxWithOptions locates and verifies the Bun binary and returns a Sandbox configured with opts.
func NewLocalBunSandboxWithOptions(opts LocalBunOptions) (*LocalBunSandbox, error) {
	resolved, err := resolveBunBinary(opts.BunBin)
	if err != nil {
		return nil, err
	}
	ver, err := probeBunVersion(resolved)
	if err != nil {
		return nil, err
	}
	mode := opts.SafetyMode
	readOnly := opts.ReadOnly
	if readOnly && mode == "" {
		mode = SafetyModeReadOnly
	} else if mode == SafetyModeReadOnly {
		readOnly = true
	} else if mode == "" {
		// Preserve legacy unrestricted behavior for direct callers of NewLocalBunSandbox("").
		mode = SafetyModeTurbo
	}
	osCfg, err := NormalizeOSSandboxConfig(opts.OSSandbox)
	if err != nil {
		return nil, err
	}

	filesystem := FilesystemWorkspaceRW
	if readOnly {
		filesystem = FilesystemWorkspaceRO
	}
	network := "full"
	if mode != SafetyModeTurbo && osCfg.NetworkAccess == NetworkAccessBridgeOnly {
		network = string(NetworkAccessBridgeOnly)
	}
	return &LocalBunSandbox{
		bunBin:     resolved,
		readOnly:   readOnly,
		safetyMode: mode,
		osSandbox:  osCfg,
		spec: SandboxSpec{
			Name:        "local-bun",
			Language:    "typescript",
			RuntimeInfo: fmt.Sprintf("Bun %s (TypeScript, top-level await)", ver),
			Network:     network,
			Filesystem:  filesystem,
		},
	}, nil
}

// Spec returns the runtime capabilities advertised by LocalBunSandbox.
func (s *LocalBunSandbox) Spec() SandboxSpec {
	return s.spec
}

// OnClose registers a hook to execute when Close is called, before internal
// prelude temp directories are removed.
func (s *LocalBunSandbox) OnClose(hook SandboxCloseHook) {
	s.closeHooks.add(hook)
}

// Exec runs req in a Bun child process with sanitized env, streamed output, and process-group timeouts.
func (s *LocalBunSandbox) Exec(ctx context.Context, req ExecRequest, onChunk func(StreamChunk)) (ExecResult, error) {
	return s.execWithMode(ctx, req, onChunk, s.readOnly)
}

func (s *LocalBunSandbox) execWithMode(ctx context.Context, req ExecRequest, onChunk func(StreamChunk), readOnly bool) (ExecResult, error) {
	if s.isClosed() {
		return ExecResult{}, ErrSandboxClosed
	}

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = defaultBunTimeout
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	scriptPath, cleanup, err := prepareScript(req)
	if err != nil {
		return ExecResult{}, err
	}
	if cleanup != nil {
		defer cleanup()
	}

	bunArgs := []string{"run", scriptPath}
	if strings.TrimSpace(req.PreludeCode) != "" {
		preludePath, err := s.ensurePreludeFile(req.PreludeCode)
		if err != nil {
			return ExecResult{}, err
		}
		bunArgs = []string{"run", "--preload", preludePath, scriptPath}
	}
	// Pass the materialized temporary path to the OS sandbox so read-only
	// runtimes can mount it even though the public request had no ScriptPath.
	sandboxReq := req
	sandboxReq.ScriptPath = scriptPath
	cmd, err := s.buildExecCommand(sandboxReq, bunArgs, readOnly)
	if err != nil {
		return ExecResult{}, err
	}
	if req.WorkDir != "" {
		cmd.Dir = req.WorkDir
	}
	cmd.Env = buildChildEnv(req)
	// runCmd in the runtime prelude appends one JSON line per invocation to this
	// side-channel log, so inner exit codes survive stdout head truncation and are
	// never confused with markers echoed from files the script happens to cat/grep.
	cmdLogPath, cmdLogCleanup := createCmdLogFile()
	if cmdLogPath != "" {
		defer cmdLogCleanup()
		cmd.Env = append(cmd.Env, "HYPERION_CMD_LOG="+cmdLogPath)
	}
	// Isolate child into its own process group so timeouts terminate descendant processes too.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return ExecResult{}, fmt.Errorf("attach stdout pipe: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = stdoutPipe.Close()
		return ExecResult{}, fmt.Errorf("attach stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return ExecResult{}, fmt.Errorf("start bun process: %w", err)
	}
	start := time.Now()

	doneCh := make(chan struct{})
	go watchCancellation(execCtx, cmd.Process.Pid, doneCh)

	stdoutText, stdoutTrunc, stderrText, stderrTrunc := drainPipes(stdoutPipe, stderrPipe, onChunk)
	waitErr := cmd.Wait()
	close(doneCh)

	exitCode, err := extractExitCode(waitErr)
	if err != nil {
		return ExecResult{}, err
	}

	res := ExecResult{
		Stdout:    stdoutText,
		Stderr:    stderrText,
		ExitCode:  exitCode,
		Duration:  time.Since(start),
		TimedOut:  errors.Is(execCtx.Err(), context.DeadlineExceeded),
		Truncated: stdoutTrunc || stderrTrunc,
	}
	if cmdLogPath != "" {
		res.CmdResults = readCmdLog(cmdLogPath)
	}
	if req.ScriptPath != "" {
		res.ScriptPath = req.ScriptPath
	}
	return res, nil
}

// maxCmdLogBytes caps the side-channel log we are willing to parse, so a
// runaway script spawning millions of commands cannot balloon memory here.
const maxCmdLogBytes = 1 << 20

// createCmdLogFile makes an empty temp log file for runCmd results and returns
// its path plus a cleanup func. Failure to create the file is non-fatal: the
// returned path is empty and Exec proceeds without the side-channel.
func createCmdLogFile() (string, func()) {
	f, err := os.CreateTemp("", "hyperion-cmdlog-*.jsonl")
	if err != nil {
		return "", func() {}
	}
	path := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", func() {}
	}
	return path, func() { _ = os.Remove(path) }
}

// readCmdLog parses the side-channel log into CmdResults, one JSON object per
// line. Unreadable or malformed entries are ignored: this is best-effort
// metadata and must never fail the step.
func readCmdLog(path string) []CmdResult {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, maxCmdLogBytes))
	if err != nil {
		return nil
	}
	var results []CmdResult
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var cr CmdResult
		if err := json.Unmarshal([]byte(line), &cr); err != nil {
			continue
		}
		results = append(results, cr)
	}
	return results
}

// Close runs registered close hooks in registration order and removes any
// materialized prelude directory. Close is idempotent.
func (s *LocalBunSandbox) Close(ctx context.Context) error {
	return s.closeWithSpec(ctx, s.spec)
}

func (s *LocalBunSandbox) closeWithSpec(ctx context.Context, spec SandboxSpec) error {
	s.closeOnce.Do(func() {
		hookErr := s.closeHooks.run(ctx, SandboxCloseEvent{Spec: spec})

		s.mu.Lock()
		s.closed = true
		dir := s.preludeDir
		s.preludeDir = ""
		s.preludes = nil
		s.mu.Unlock()

		var rmErr error
		if dir != "" {
			if err := os.RemoveAll(dir); err != nil {
				rmErr = fmt.Errorf("remove bun prelude dir: %w", err)
			}
		}
		s.closeErr = errors.Join(hookErr, rmErr)
	})
	return s.closeErr
}

func (s *LocalBunSandbox) isClosed() bool {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	return closed
}

func (s *LocalBunSandbox) ensurePreludeFile(code string) (string, error) {
	sum := sha256.Sum256([]byte(code))

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return "", ErrSandboxClosed
	}
	if path, ok := s.preludes[sum]; ok {
		return path, nil
	}
	if s.preludeDir == "" {
		dir, err := os.MkdirTemp("", "hyperion-bun-prelude-*")
		if err != nil {
			return "", fmt.Errorf("create bun prelude dir: %w", err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			_ = os.RemoveAll(dir)
			return "", fmt.Errorf("chmod bun prelude dir: %w", err)
		}
		s.preludeDir = dir
	}
	if s.preludes == nil {
		s.preludes = make(map[[32]byte]string)
	}

	name := fmt.Sprintf("prelude_%s.ts", hex.EncodeToString(sum[:8]))
	path := filepath.Join(s.preludeDir, name)
	if err := os.WriteFile(path, []byte(code), 0o600); err != nil {
		return "", fmt.Errorf("write bun prelude file: %w", err)
	}
	s.preludes[sum] = path
	return path, nil
}

func resolveBunBinary(bunBin string) (string, error) {
	if bunBin != "" {
		p, err := exec.LookPath(bunBin)
		if err != nil {
			return "", fmt.Errorf("bun binary %q not found: %w", bunBin, err)
		}
		return p, nil
	}
	if p, err := exec.LookPath("bun"); err == nil {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("bun not found in PATH and failed to resolve home directory: %w", err)
	}
	fallback := filepath.Join(home, ".bun", "bin", "bun")
	p, err := exec.LookPath(fallback)
	if err != nil {
		return "", fmt.Errorf("bun not found in PATH or %s: %w", fallback, err)
	}
	return p, nil
}

func probeBunVersion(bunBin string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), bunVersionTimeout)
	defer cancel()

	out, err := exec.CommandContext(ctx, bunBin, "--version").CombinedOutput()
	trimmed := strings.TrimSpace(string(out))
	if err != nil {
		return "", fmt.Errorf("verify bun %q (--version): %w (%s)", bunBin, err, scrub.ScrubText(trimmed))
	}
	if trimmed == "" {
		return "", fmt.Errorf("verify bun %q (--version): empty version output", bunBin)
	}
	return trimmed, nil
}

func prepareScript(req ExecRequest) (string, func(), error) {
	if req.ScriptPath != "" {
		return req.ScriptPath, nil, nil
	}
	tempDir, err := os.MkdirTemp("", "hyperion-bun-*")
	if err != nil {
		return "", nil, fmt.Errorf("create temp script directory: %w", err)
	}
	path := filepath.Join(tempDir, "step.ts")
	cleanup := func() { _ = os.RemoveAll(tempDir) }

	if err := os.WriteFile(path, []byte(req.Code), 0o600); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("write temp script: %w", err)
	}
	return path, cleanup, nil
}

func buildChildEnv(req ExecRequest) []string {
	var extra []string
	if req.BridgeAddr != "" {
		extra = append(extra, "HYPERION_BRIDGE_ADDR="+req.BridgeAddr)
	}
	if req.BridgeAuth != "" {
		extra = append(extra, "HYPERION_BRIDGE_AUTH="+req.BridgeAuth)
	}
	return scrub.ScrubChildEnv(os.Environ(), extra)
}

func watchCancellation(ctx context.Context, pgid int, doneCh <-chan struct{}) {
	select {
	case <-doneCh:
		return
	case <-ctx.Done():
	}

	// Signal the entire process group (-pgid) first, escalating to SIGKILL after grace period.
	_ = syscall.Kill(-pgid, syscall.SIGTERM)

	timer := time.NewTimer(termGracePeriod)
	defer timer.Stop()

	select {
	case <-doneCh:
		return
	case <-timer.C:
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
}

func drainPipes(stdout, stderr io.Reader, onChunk func(StreamChunk)) (string, bool, string, bool) {
	var (
		wg          sync.WaitGroup
		mu          sync.Mutex
		stdoutText  string
		stderrText  string
		stdoutTrunc bool
		stderrTrunc bool
	)

	wg.Add(2)
	go func() {
		defer wg.Done()
		stdoutText, stdoutTrunc = readStream(stdout, "stdout", onChunk, &mu)
	}()
	go func() {
		defer wg.Done()
		stderrText, stderrTrunc = readStream(stderr, "stderr", onChunk, &mu)
	}()
	wg.Wait()

	return stdoutText, stdoutTrunc, stderrText, stderrTrunc
}

func readStream(r io.Reader, streamName string, onChunk func(StreamChunk), mu *sync.Mutex) (string, bool) {
	var retained bytes.Buffer
	buf := make([]byte, streamReadChunk)
	truncated := false

	// Coalesce chunk emission so a chatty step does not produce one wire frame
	// per 4 KiB read. close() below drains synchronously, guaranteeing every
	// step_chunk is emitted before this function returns (i.e. before step_end).
	coalescer := newStreamCoalescer(streamName, onChunk, mu)
	defer coalescer.close()

	for {
		n, err := r.Read(buf)
		if n > 0 {
			truncated = appendCapped(&retained, buf[:n]) || truncated
			coalescer.write(buf[:n])
		}
		if err != nil {
			break
		}
	}
	if !truncated {
		return strings.ToValidUTF8(retained.String(), ""), false
	}
	trimmed := trimTrailingIncompleteUTF8(retained.Bytes())
	clean := strings.ToValidUTF8(string(trimmed), "")
	return clean + retainedCapNotice, true
}

// Stream coalescing thresholds: emit when the pending buffer reaches
// streamCoalesceBytes, or when streamCoalesceWindow elapses since the window
// opened (so a burst followed by silence still reaches the client promptly).
const (
	streamCoalesceBytes  = 16 * 1024
	streamCoalesceWindow = 16 * time.Millisecond
)

// streamCoalescer buffers stdout/stderr bytes read from a running step and
// forwards them to onChunk in larger batches. It is safe for one writer plus a
// timer, and guarantees zero callbacks after close() returns.
//
// Lock ordering: c.mu is held while calling onChunk, and onChunk is serialized
// against the peer stream through chunkMu. Nothing re-enters a coalescer, so
// this cannot deadlock.
type streamCoalescer struct {
	streamName string
	onChunk    func(StreamChunk)
	chunkMu    *sync.Mutex

	mu      sync.Mutex
	pending []byte
	timer   *time.Timer
	closed  bool
}

func newStreamCoalescer(streamName string, onChunk func(StreamChunk), chunkMu *sync.Mutex) *streamCoalescer {
	return &streamCoalescer{streamName: streamName, onChunk: onChunk, chunkMu: chunkMu}
}

func (c *streamCoalescer) write(chunk []byte) {
	if c == nil || c.onChunk == nil || len(chunk) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.pending = append(c.pending, chunk...)
	if len(c.pending) >= streamCoalesceBytes {
		c.flushLocked(false)
		return
	}
	if c.timer == nil {
		c.timer = time.AfterFunc(streamCoalesceWindow, c.flushTimer)
	}
}

// flushTimer enforces the maximum latency invariant: bytes sitting in a silent
// stream are flushed when the window elapses rather than waiting for more reads.
func (c *streamCoalescer) flushTimer() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.timer = nil
	if c.closed {
		return
	}
	c.flushLocked(false)
}

// close flushes everything still pending and permanently silences the coalescer.
func (c *streamCoalescer) close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	c.flushLocked(true)
}

// flushLocked emits the pending batch. Non-final flushes hold back a trailing
// incomplete multi-byte rune (at most utf8.UTFMax-1 bytes) so a rune split
// across reads is never emitted half-formed; the final flush sanitizes.
func (c *streamCoalescer) flushLocked(final bool) {
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	if len(c.pending) == 0 || c.onChunk == nil {
		c.pending = nil
		return
	}
	data := c.pending
	if !final {
		complete := trimTrailingIncompleteUTF8(data)
		held := append([]byte(nil), data[len(complete):]...)
		data = complete
		c.pending = held
	} else {
		c.pending = nil
	}
	if len(data) == 0 {
		return
	}
	text := string(data)
	if final {
		text = strings.ToValidUTF8(text, "")
	}
	if c.chunkMu != nil {
		c.chunkMu.Lock()
		c.onChunk(StreamChunk{Stream: c.streamName, Text: text})
		c.chunkMu.Unlock()
		return
	}
	c.onChunk(StreamChunk{Stream: c.streamName, Text: text})
}

func trimTrailingIncompleteUTF8(raw []byte) []byte {
	limit := max(0, len(raw)-(utf8.UTFMax-1))
	for i := len(raw) - 1; i >= limit; i-- {
		if !utf8.RuneStart(raw[i]) {
			continue
		}
		if raw[i] >= utf8.RuneSelf && !utf8.FullRune(raw[i:]) {
			return raw[:i]
		}
		return raw
	}
	return raw
}

func appendCapped(dst *bytes.Buffer, chunk []byte) bool {
	if dst.Len() >= maxStreamRetain {
		return true
	}
	rem := maxStreamRetain - dst.Len()
	if len(chunk) <= rem {
		dst.Write(chunk)
		return false
	}
	dst.Write(chunk[:rem])
	return true
}

func extractExitCode(waitErr error) (int, error) {
	if waitErr == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		return exitErr.ExitCode(), nil
	}
	return 0, waitErr
}

func (s *LocalBunSandbox) buildExecCommand(req ExecRequest, bunArgs []string, readOnly bool) (*exec.Cmd, error) {
	mode := s.safetyMode
	if readOnly {
		mode = SafetyModeReadOnly
	}
	if mode == "" || mode == SafetyModeTurbo {
		return exec.Command(s.bunBin, bunArgs...), nil
	}
	return buildOSSandboxedCommand(osSandboxRequest{
		Mode:       mode,
		WorkDir:    req.WorkDir,
		ScriptPath: req.ScriptPath,
		BridgeAddr: req.BridgeAddr,
		Config:     s.osSandbox,
	}, s.bunBin, bunArgs)
}

func buildTraceScriptAllowRule(realWorkDir, scriptPath string) string {
	trimmedScript := strings.TrimSpace(scriptPath)
	if trimmedScript == "" {
		return ""
	}
	candidate := joinWorkspacePath(realWorkDir, trimmedScript)
	realScript, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		realDir, dirErr := filepath.EvalSymlinks(filepath.Dir(candidate))
		if dirErr != nil {
			return ""
		}
		realScript = filepath.Join(realDir, filepath.Base(candidate))
	}
	realScriptDir := filepath.Dir(realScript)
	rel, within := relWithinRoot(realWorkDir, realScriptDir)
	if !within {
		return ""
	}
	if rel == "." {
		return fmt.Sprintf("(allow file-write* (literal \"%s\"))", escapeSBPLString(realScript))
	}
	return fmt.Sprintf("(allow file-write* (subpath \"%s\"))", escapeSBPLString(realScriptDir))
}

var sbplStringEscaper = strings.NewReplacer(
	`\`, `\\`,
	`"`, `\"`,
	"\n", `\n`,
	"\r", `\r`,
)

func escapeSBPLString(raw string) string {
	return sbplStringEscaper.Replace(raw)
}
