// repl.go implements the interactive hyperion REPL, table-dispatched slash commands,
// shared stdin reader, and streaming turn progress renderer over hyperion/sdk.
package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"hyperion"
	"hyperion/model"
	"hyperion/sdk"
)

type turnRenderState struct {
	streamedText    bool
	endsWithNewline bool
}

type stdinLine struct {
	text string
	err  error
}

type replCommandContext struct {
	rawLine    string
	fields     []string
	sess       *hyperion.Session
	sdkSess    *sdk.Session
	traceDir   string
	sigCh      <-chan os.Signal
	mcpServers func() []hyperion.MCPServerInfo
}

type replCommandAction func(replCommandContext) (matched bool, quit bool)

var replSlashCommands = map[string]replCommandAction{
	"/mode":     runModeSlashCmd,
	"/sandbox":  runSandboxSlashCmd,
	"/usage":    runUsageSlashCmd,
	"/trace":    runTraceSlashCmd,
	"/sessions": runSessionsSlashCmd,
	"/prompt":   runPromptSlashCmd,
	"/inspect":  runInspectSlashCmd,
	"/compact":  runCompactSlashCmd,
	"/mcp":      runMCPSlashCmd,
	"/steer":    runSteerSlashCmd,
	"/help":     runHelpSlashCmd,
	"/quit":     runQuitSlashCmd,
	"/exit":     runQuitSlashCmd,
}

func runInteractiveOrPrintMode(opts options, mode string) error {
	var (
		prompt string
		lines  <-chan stdinLine
		err    error
	)
	if mode == modePrint {
		prompt, err = resolveSingleShotPrompt(opts.prompt, os.Stdin, modePrint)
		if err != nil {
			return err
		}
	} else {
		// Create a single stdin reader shared by both the REPL loop and approval prompts.
		lines = startStdinReader(os.Stdin)
	}

	approver := newTerminalApprover(opts.autoApprove, lines, os.Stdin, os.Stderr)
	rt, err := sdk.NewRuntime(context.Background(), opts.sdkOptions(approver, false)...)
	if err != nil {
		return err
	}
	defer func() { _ = rt.Close(context.Background()) }()

	printDiagnostics(os.Stderr, rt.Diagnostics())

	sess := rt.Session()
	st := sess.State()
	printSessionHeader(st)
	if opts.continueLast || strings.TrimSpace(opts.resume) != "" {
		fmt.Fprintf(os.Stderr, "[resumed] session=%s turns=%d steps=%d messages=%d\n",
			st.SessionID, st.Turns, st.Steps, st.Messages)
	}

	if mode == modePrint {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		go func() {
			<-ctx.Done()
			_ = sess.Abort()
		}()
		return executeTurn(ctx, sess.Core(), prompt)
	}
	return runREPLWithSDK(sess, rt.Services().SessionManager.BaseTraceDir(), lines)
}

func printSessionHeader(st sdk.SessionState) {
	printSessionHeaderTo(os.Stderr, st)
}

func printSessionHeaderTo(w io.Writer, st sdk.SessionState) {
	hostCaps := "none"
	if st.HostCapCount > 0 {
		hostCaps = fmt.Sprintf("%d", st.HostCapCount)
	}
	safetyMode := st.SafetyMode
	if safetyMode == "" {
		if st.ReadOnly {
			safetyMode = hyperion.SafetyModeReadOnly
		} else {
			safetyMode = hyperion.SafetyModeAuto
		}
	}
	sandboxRuntime := st.SandboxRuntime
	if sandboxRuntime == "" {
		sandboxRuntime = hyperion.SandboxRuntimeBun
	}
	fmt.Fprintf(w, "[session] provider=%s model=%s safety_mode=%s sandbox_runtime=%s sandbox=%s (%s) host_caps=%s\n",
		st.Provider, st.Model, safetyMode, sandboxRuntime, st.Sandbox.Name, st.Sandbox.RuntimeInfo, hostCaps)
	if st.TraceDir != "" {
		fmt.Fprintf(w, "[trace] %s\n", st.TraceDir)
	} else {
		fmt.Fprintln(w, "[trace] disabled")
	}
}

func executeTurn(ctx context.Context, sess *hyperion.Session, prompt string) error {
	var state turnRenderState
	res, err := sess.RunTurn(ctx, prompt, func(ev hyperion.Event) {
		renderEvent(&state, ev)
	})
	if !state.streamedText && res.Reply != "" {
		renderTextDelta(os.Stdout, &state, res.Reply)
	}
	if state.streamedText && !state.endsWithNewline {
		fmt.Fprintln(os.Stdout)
	}
	if err != nil {
		if hasUsage(res.Usage) {
			printUsage("usage", res.Usage)
		}
		return err
	}
	if res.StopReason == "max_steps_synthesized" {
		fmt.Fprintf(os.Stderr, "[max-steps] step budget (%d) reached; synthesized final response\n", res.Steps)
	}
	printUsage("usage", res.Usage)
	return nil
}

func renderEvent(state *turnRenderState, ev hyperion.Event) {
	renderEventTo(os.Stdout, os.Stderr, state, ev)
}

func renderEventTo(out, errOut io.Writer, state *turnRenderState, ev hyperion.Event) {
	switch ev.Kind {
	case hyperion.EventModelRetry:
		if ev.ModelRetry != nil {
			fmt.Fprintf(errOut, "\n[model retry] attempt=%d/%d delay=%dms reason=%s\n",
				ev.ModelRetry.Attempt,
				ev.ModelRetry.MaxAttempts,
				ev.ModelRetry.DelayMS,
				hyperion.ScrubText(ev.ModelRetry.Reason))
		}
	case hyperion.EventTextDelta:
		renderTextDelta(out, state, ev.Text)
	case hyperion.EventThinkingDelta:
		// Keep model reasoning out of user-facing stdout so -p output remains pure final reply.
	case hyperion.EventStepStart:
		renderStepStart(errOut, ev)
	case hyperion.EventStepChunk:
		fmt.Fprint(errOut, ev.Text)
	case hyperion.EventStepEnd:
		if ev.Result != nil {
			fmt.Fprintf(errOut, "\n[step %03d done] exit=%d duration=%s\n",
				ev.Step, ev.Result.ExitCode, formatDuration(ev.Result.Duration))
		}
	case hyperion.EventCompaction:
		if ev.Compaction != nil && ev.Compaction.Performed {
			fmt.Fprintf(errOut, "\n[compact] auto kind=%s first_kept_seq=%d%s\n",
				ev.Compaction.Kind, ev.Compaction.FirstKeptSeq, formatCompactionMetadata(*ev.Compaction))
		}
	case hyperion.EventHostCall:
		renderLiveHostCall(errOut, ev.HostCall)
	case hyperion.EventTurnEnd:
		if ev.Meter != nil {
			fmt.Fprintf(errOut, "\n[meter] %s\n", formatTurnMeter(ev.Meter))
		}
	}
}

// formatTurnMeter renders the one-line per-turn dashboard: how big the context
// grew, how much of it came from cache, and what the turn cost in steps and time.
func formatTurnMeter(m *hyperion.TurnMeter) string {
	parts := []string{
		fmt.Sprintf("steps=%d", m.Steps),
		fmt.Sprintf("llm_calls=%d", m.LLMCalls),
		fmt.Sprintf("ctx=%s", formatTokenCount(m.ContextTokens)),
		fmt.Sprintf("elapsed=%s", formatDuration(time.Duration(m.ElapsedMS)*time.Millisecond)),
		fmt.Sprintf("cache_hit=%.1f%%", m.CacheHitRatio*100),
	}
	return strings.Join(parts, " ")
}

func formatTokenCount(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

func renderTextDelta(out io.Writer, state *turnRenderState, text string) {
	if text == "" {
		return
	}
	fmt.Fprint(out, text)
	state.streamedText = true
	state.endsWithNewline = strings.HasSuffix(text, "\n")
}

func renderStepStart(errOut io.Writer, ev hyperion.Event) {
	script := firstNonEmpty(ev.ScriptPath, "inline")
	fmt.Fprintf(errOut, "\n[step %03d] %s (%s)\n", ev.Step, hyperion.ScrubText(ev.Intent), script)
	if strings.TrimSpace(ev.Code) == "" {
		return
	}
	fmt.Fprintln(errOut, "--- code ---")
	fmt.Fprintln(errOut, strings.TrimRight(hyperion.ScrubText(ev.Code), "\n"))
	fmt.Fprintln(errOut, "--- output ---")
}

func renderLiveHostCall(errOut io.Writer, hc *hyperion.HostCallRecord) {
	if hc == nil {
		return
	}
	approvalLabel := firstNonEmpty(hc.Approval, string(hc.Risk))
	if hc.Error != "" {
		fmt.Fprintf(errOut, "\n  ↳ [host] %s (%s) ok=%t %dms err=%s\n",
			hc.Capability, approvalLabel, hc.OK, hc.DurationMS, hyperion.ScrubText(hc.Error))
		return
	}
	fmt.Fprintf(errOut, "\n  ↳ [host] %s (%s) ok=%t %dms\n",
		hc.Capability, approvalLabel, hc.OK, hc.DurationMS)
}

func formatDuration(d time.Duration) time.Duration {
	if d < time.Millisecond {
		return d.Round(time.Microsecond)
	}
	return d.Round(time.Millisecond)
}

func hasUsage(u model.Usage) bool {
	return u.InputTokens > 0 || u.OutputTokens > 0 || u.CacheReadTokens > 0 || u.CacheWriteTokens > 0
}

func printUsage(label string, u model.Usage) {
	fmt.Fprintf(os.Stderr, "[%s] in=%d cache_read=%d cache_write=%d out=%d (cache hit: %.1f%%)\n",
		label, u.InputTokens, u.CacheReadTokens, u.CacheWriteTokens, u.OutputTokens, u.CacheHitRatio()*100)
}

func runREPL(sess *hyperion.Session, traceDir string, lines <-chan stdinLine) error {
	return runREPLWithMCP(sess, traceDir, lines, nil)
}

func runREPLWithSDK(sdkSess *sdk.Session, traceDir string, lines <-chan stdinLine) error {
	return runREPLLoop(sdkSess.Core(), sdkSess, traceDir, lines, sdkSess.MCPServers)
}

func runREPLWithMCP(sess *hyperion.Session, traceDir string, lines <-chan stdinLine, mcpLister func() []hyperion.MCPServerInfo) error {
	return runREPLLoop(sess, nil, traceDir, lines, mcpLister)
}

func runREPLLoop(sess *hyperion.Session, sdkSess *sdk.Session, traceDir string, lines <-chan stdinLine, mcpLister func() []hyperion.MCPServerInfo) error {
	if lines == nil {
		lines = startStdinReader(os.Stdin)
	}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	for {
		fmt.Fprint(os.Stderr, "hyperion> ")
		done, err := stepREPLInput(sess, sdkSess, traceDir, lines, sigCh, mcpLister)
		if done || err != nil {
			return err
		}
	}
}

func stepREPLInput(sess *hyperion.Session, sdkSess *sdk.Session, traceDir string, lines <-chan stdinLine, sigCh <-chan os.Signal, mcpLister func() []hyperion.MCPServerInfo) (bool, error) {
	select {
	case <-sigCh:
		fmt.Fprintln(os.Stderr)
		return true, nil
	case item, ok := <-lines:
		if !ok {
			fmt.Fprintln(os.Stderr)
			return true, nil
		}
		if item.err != nil {
			return true, fmt.Errorf("read stdin: %w", item.err)
		}
		return dispatchREPLLine(strings.TrimSpace(item.text), sess, sdkSess, traceDir, sigCh, mcpLister), nil
	}
}

func dispatchREPLLine(line string, sess *hyperion.Session, sdkSess *sdk.Session, traceDir string, sigCh <-chan os.Signal, mcpLister func() []hyperion.MCPServerInfo) bool {
	if line == "" {
		return false
	}
	if matched, quit := dispatchSlashCommand(line, sess, sdkSess, traceDir, sigCh, mcpLister); matched {
		return quit
	}
	if err := runInteractiveTurn(sess, line, sigCh); err != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", hyperion.ScrubText(err.Error()))
	}
	return false
}

func startStdinReader(r io.Reader) <-chan stdinLine {
	ch := make(chan stdinLine)
	go func() {
		defer close(ch)
		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 0, 64*1024), maxScannerTokenBytes)
		for scanner.Scan() {
			ch <- stdinLine{text: scanner.Text()}
		}
		if err := scanner.Err(); err != nil {
			ch <- stdinLine{err: err}
		}
	}()
	return ch
}

func dispatchREPLCommand(cmd string, sess *hyperion.Session, traceDir string) (bool, bool) {
	return dispatchSlashCommand(cmd, sess, nil, traceDir, nil, nil)
}

func dispatchREPLCommandWithSDK(cmd string, sdkSess *sdk.Session, traceDir string) (bool, bool) {
	var coreSess *hyperion.Session
	var mcpLister func() []hyperion.MCPServerInfo
	if sdkSess != nil {
		coreSess = sdkSess.Core()
		mcpLister = sdkSess.MCPServers
	}
	return dispatchSlashCommand(cmd, coreSess, sdkSess, traceDir, nil, mcpLister)
}

func dispatchSlashCommand(cmd string, sess *hyperion.Session, sdkSess *sdk.Session, traceDir string, sigCh <-chan os.Signal, mcpLister func() []hyperion.MCPServerInfo) (bool, bool) {
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return false, false
	}
	action, exists := replSlashCommands[fields[0]]
	if !exists {
		return false, false
	}
	return action(replCommandContext{
		rawLine:    cmd,
		fields:     fields,
		sess:       sess,
		sdkSess:    sdkSess,
		traceDir:   traceDir,
		sigCh:      sigCh,
		mcpServers: mcpLister,
	})
}

func runModeSlashCmd(req replCommandContext) (bool, bool) {
	if len(req.fields) > 2 {
		fmt.Fprintln(os.Stderr, "[mode] usage: /mode [readonly|request|auto|turbo]")
		return true, false
	}
	if len(req.fields) == 1 {
		current := activeREPLSafetyMode(req)
		fmt.Fprintf(os.Stderr, "[mode] current=%s\n", current)
		for _, info := range hyperion.AllSafetyModes() {
			marker := " "
			if info.Mode == current {
				marker = "*"
			}
			fmt.Fprintf(os.Stderr, "  %s %-10s %s — %s\n", marker, info.Mode, info.Title, info.Description)
		}
		return true, false
	}
	mode, err := hyperion.ParseSafetyMode(req.fields[1])
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", hyperion.ScrubText(err.Error()))
		return true, false
	}
	if req.sdkSess == nil {
		fmt.Fprintln(os.Stderr, "error: switching safety mode requires an SDK session")
		return true, false
	}
	if err := req.sdkSess.SetSafetyMode(context.Background(), mode); err != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", hyperion.ScrubText(err.Error()))
		return true, false
	}
	st := req.sdkSess.State()
	fmt.Fprintf(os.Stderr, "[mode] safety_mode=%s sandbox=%s (%s)\n", st.SafetyMode, st.Sandbox.Name, st.Sandbox.RuntimeInfo)
	return true, false
}

func runSandboxSlashCmd(req replCommandContext) (bool, bool) {
	if len(req.fields) > 2 {
		fmt.Fprintln(os.Stderr, "[sandbox] usage: /sandbox [bun|quickjs]")
		return true, false
	}
	if len(req.fields) == 1 {
		current := activeREPLSandboxRuntime(req)
		fmt.Fprintf(os.Stderr, "[sandbox] current=%s\n", current)
		for _, info := range hyperion.AllSandboxRuntimes() {
			marker := " "
			if info.Runtime == current {
				marker = "*"
			}
			desc := info.Description
			if !hyperion.IsSandboxRuntimeRegistered(info.Runtime) {
				desc += " (unavailable in this build)"
			}
			fmt.Fprintf(os.Stderr, "  %s %-10s %s — %s\n", marker, info.Runtime, info.Title, desc)
		}
		return true, false
	}
	rt, err := hyperion.ParseSandboxRuntime(req.fields[1])
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", hyperion.ScrubText(err.Error()))
		return true, false
	}
	if req.sdkSess == nil {
		fmt.Fprintln(os.Stderr, "error: switching sandbox runtime requires an SDK session")
		return true, false
	}
	if err := req.sdkSess.SetSandboxRuntime(context.Background(), rt); err != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", hyperion.ScrubText(err.Error()))
		return true, false
	}
	st := req.sdkSess.State()
	fmt.Fprintf(os.Stderr, "[sandbox] sandbox_runtime=%s sandbox=%s (%s)\n", st.SandboxRuntime, st.Sandbox.Name, st.Sandbox.RuntimeInfo)
	return true, false
}

func activeREPLSafetyMode(req replCommandContext) hyperion.SafetyMode {
	if req.sdkSess != nil {
		st := req.sdkSess.State()
		if st.SafetyMode != "" {
			return st.SafetyMode
		}
		if st.ReadOnly {
			return hyperion.SafetyModeReadOnly
		}
		return hyperion.SafetyModeAuto
	}
	if req.sess != nil {
		if m := req.sess.SafetyMode(); m != "" {
			return m
		}
		if req.sess.IsReadOnly() {
			return hyperion.SafetyModeReadOnly
		}
	}
	return hyperion.SafetyModeAuto
}

func activeREPLSandboxRuntime(req replCommandContext) hyperion.SandboxRuntime {
	if req.sdkSess != nil {
		if rt := req.sdkSess.State().SandboxRuntime; rt != "" {
			return rt
		}
	}
	if req.sess != nil {
		if rt := req.sess.SandboxRuntime(); rt != "" {
			return rt
		}
	}
	return hyperion.SandboxRuntimeBun
}

func runUsageSlashCmd(req replCommandContext) (bool, bool) {
	if len(req.fields) != 1 {
		return false, false
	}
	printUsage("usage", req.sess.TotalUsage())
	return true, false
}

func runTraceSlashCmd(req replCommandContext) (bool, bool) {
	if len(req.fields) != 1 {
		return false, false
	}
	dir := req.sess.TraceDir()
	if dir == "" {
		fmt.Fprintln(os.Stderr, "[trace] disabled")
		return true, false
	}
	fmt.Fprintf(os.Stderr, "[trace] dir=%s\n[trace] file=%s\n", dir, req.sess.TraceFile())
	return true, false
}

func runSessionsSlashCmd(req replCommandContext) (bool, bool) {
	if len(req.fields) > 2 || (len(req.fields) == 2 && req.fields[1] != "all") {
		return false, false
	}
	if strings.TrimSpace(req.traceDir) == "" {
		fmt.Fprintln(os.Stderr, "[trace] disabled")
		return true, false
	}
	includeAll := len(req.fields) == 2 && req.fields[1] == "all"
	filterDir := req.sess.WorkDir()
	if includeAll {
		filterDir = ""
	}
	if err := printSavedSessionsWithScope(os.Stderr, req.traceDir, filterDir, includeAll); err != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", hyperion.ScrubText(err.Error()))
	}
	return true, false
}

func runPromptSlashCmd(req replCommandContext) (bool, bool) {
	if len(req.fields) != 1 {
		return false, false
	}
	printCurrentPrompt(os.Stderr, req.sess)
	return true, false
}

func runInspectSlashCmd(req replCommandContext) (bool, bool) {
	if len(req.fields) > 2 || (len(req.fields) == 2 && req.fields[1] != "full") {
		return false, false
	}
	sessTraceDir := req.sess.TraceDir()
	if sessTraceDir == "" {
		fmt.Fprintln(os.Stderr, "[trace] disabled")
		return true, false
	}
	showFull := len(req.fields) == 2 && req.fields[1] == "full"
	if err := printSessionInspection(os.Stderr, filepath.Dir(sessTraceDir), req.sess.SessionID(), showFull); err != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", hyperion.ScrubText(err.Error()))
	}
	return true, false
}

func runCompactSlashCmd(req replCommandContext) (bool, bool) {
	if len(req.fields) != 1 {
		return false, false
	}
	runCompactCommand(os.Stderr, req.sess, req.sigCh)
	return true, false
}

func runSteerSlashCmd(req replCommandContext) (bool, bool) {
	if len(req.fields) < 2 {
		return false, false
	}
	msg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(req.rawLine), "/steer"))
	if err := req.sess.Steer(msg); err != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", hyperion.ScrubText(err.Error()))
		return true, false
	}
	fmt.Fprintf(os.Stderr, "[steer] queued (%d pending)\n", req.sess.PendingSteering())
	return true, false
}

func runMCPSlashCmd(req replCommandContext) (bool, bool) {
	if len(req.fields) != 1 {
		return false, false
	}
	var servers []hyperion.MCPServerInfo
	if req.mcpServers != nil {
		servers = req.mcpServers()
	}
	if len(servers) == 0 {
		fmt.Fprintln(os.Stderr, "[mcp] no servers connected")
		return true, false
	}
	for _, srv := range servers {
		fmt.Fprintf(os.Stderr, "[mcp] %s (%s, %d tools): %s\n",
			srv.Name, srv.Transport, len(srv.Tools), strings.Join(srv.Tools, ", "))
	}
	return true, false
}

func runHelpSlashCmd(req replCommandContext) (bool, bool) {
	if len(req.fields) != 1 {
		return false, false
	}
	fmt.Fprintln(os.Stderr, "Commands: /mode [readonly|request|auto|turbo], /sandbox [bun|quickjs], /compact, /mcp, /prompt, /inspect [full], /sessions [all], /trace, /usage, /steer <msg>, /help, /quit")
	return true, false
}

func runQuitSlashCmd(req replCommandContext) (bool, bool) {
	if len(req.fields) != 1 {
		return false, false
	}
	return true, true
}

func runInteractiveTurn(sess *hyperion.Session, prompt string, sigCh <-chan os.Signal) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- executeTurn(ctx, sess, prompt)
	}()

	select {
	case err := <-done:
		return finalizeInteractiveTurn(err)
	case <-sigCh:
		_ = sess.Abort()
		cancel()
		return finalizeInteractiveTurn(<-done)
	}
}

func finalizeInteractiveTurn(err error) error {
	if errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "\n[turn canceled]")
		return nil
	}
	return err
}
