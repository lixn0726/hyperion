// repl.go implements the interactive hydrion REPL, table-dispatched slash commands,
// shared stdin reader, and streaming turn progress renderer.
package main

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

	"hydrion"
	"hydrion/internal/scrub"
	"hydrion/model"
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
	rawLine  string
	fields   []string
	sess     *hydrion.Session
	traceDir string
	sigCh    <-chan os.Signal
}

type replCommandAction func(replCommandContext) (matched bool, quit bool)

var replSlashCommands = map[string]replCommandAction{
	"/usage":    runUsageSlashCmd,
	"/trace":    runTraceSlashCmd,
	"/sessions": runSessionsSlashCmd,
	"/prompt":   runPromptSlashCmd,
	"/inspect":  runInspectSlashCmd,
	"/compact":  runCompactSlashCmd,
	"/steer":    runSteerSlashCmd,
	"/help":     runHelpSlashCmd,
	"/quit":     runQuitSlashCmd,
	"/exit":     runQuitSlashCmd,
}

func runAgentSession(opts options) error {
	client, err := buildClient(opts)
	if err != nil {
		return err
	}
	mcpConfigs, err := loadMCPServerConfigs(opts.mcpConfig, opts.mcpSpecs)
	if err != nil {
		return err
	}
	mcpClients, err := connectMCPClients(mcpConfigs)
	if err != nil {
		return err
	}
	defer closeMCPClients(mcpClients)

	var lines <-chan stdinLine
	if opts.prompt == "" {
		// Create a single stdin reader shared by both the REPL loop and approval prompts.
		lines = startStdinReader(os.Stdin)
	}

	caps := collectCapabilities(opts, mcpClients)
	var bridge *hydrion.HostBridge
	if len(caps) > 0 {
		approver := newTerminalApprover(opts.autoApprove, lines, os.Stdin, os.Stderr)
		bridge, err = hydrion.NewHostBridge(caps, approver)
		if err != nil {
			return err
		}
		defer func() { _ = bridge.Close(context.Background()) }()
	}

	sandbox, err := hydrion.NewLocalBunSandboxWithOptions(hydrion.LocalBunOptions{
		ReadOnly: opts.readOnly,
	})
	if err != nil {
		return err
	}
	return launchSessionRuntime(opts, client, sandbox, bridge, len(caps), lines)
}

func launchSessionRuntime(
	opts options,
	client model.Client,
	sandbox hydrion.Sandbox,
	bridge *hydrion.HostBridge,
	capCount int,
	lines <-chan stdinLine,
) error {
	sess, err := openConfiguredSession(opts, client, sandbox, bridge)
	if err != nil {
		_ = sandbox.Close(context.Background())
		return err
	}
	defer func() { _ = sess.Close(context.Background()) }()

	printSessionHeader(opts, sandbox.Spec(), sess, capCount)
	if opts.resumeSessionID != "" {
		fmt.Fprintf(os.Stderr, "[resumed] session=%s turns=%d steps=%d messages=%d\n",
			sess.SessionID(), sess.TurnCount(), sess.StepCount(), sess.MessageCount())
	}
	if opts.prompt != "" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return executeTurn(ctx, sess, opts.prompt)
	}
	return runREPL(sess, opts.baseTraceDir, lines)
}

func openConfiguredSession(opts options, client model.Client, sandbox hydrion.Sandbox, bridge *hydrion.HostBridge) (*hydrion.Session, error) {
	traceDir := opts.traceDir
	if opts.resumeSessionID == "" && !opts.traceDirSet && strings.TrimSpace(opts.baseTraceDir) != "" {
		traceDir = hydrion.WorkspaceTraceDir(opts.baseTraceDir, opts.cwd)
	}
	cfg := hydrion.Config{
		Model:                opts.effectiveModel(),
		WorkDir:              opts.cwd,
		TraceDir:             traceDir,
		MaxSteps:             opts.maxSteps,
		ReasoningEffort:      opts.reasoningEffort,
		DumpLLMRequests:      opts.dumpLLMRequests,
		ReadOnly:             opts.readOnly,
		SynthesizeOnMaxSteps: true,
		Bridge:               bridge,
	}
	if opts.resumeSessionID != "" {
		return hydrion.ResumeSession(client, sandbox, cfg, opts.resumeSessionID)
	}
	return hydrion.NewSession(client, sandbox, cfg)
}

func printSessionHeader(opts options, spec hydrion.SandboxSpec, sess *hydrion.Session, capCount int) {
	hostCaps := "none"
	if capCount > 0 {
		hostCaps = fmt.Sprintf("%d", capCount)
	}
	fmt.Fprintf(os.Stderr, "[session] provider=%s model=%s sandbox=%s (%s) host_caps=%s\n",
		opts.provider, opts.model, spec.Name, spec.RuntimeInfo, hostCaps)
	if dir := sess.TraceDir(); dir != "" {
		fmt.Fprintf(os.Stderr, "[trace] %s\n", dir)
	} else {
		fmt.Fprintln(os.Stderr, "[trace] disabled")
	}
}

func executeTurn(ctx context.Context, sess *hydrion.Session, prompt string) error {
	var state turnRenderState
	res, err := sess.RunTurn(ctx, prompt, func(ev hydrion.Event) {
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

func renderEvent(state *turnRenderState, ev hydrion.Event) {
	renderEventTo(os.Stdout, os.Stderr, state, ev)
}

func renderEventTo(out, errOut io.Writer, state *turnRenderState, ev hydrion.Event) {
	switch ev.Kind {
	case hydrion.EventTextDelta:
		renderTextDelta(out, state, ev.Text)
	case hydrion.EventThinkingDelta:
		// Keep model reasoning out of user-facing stdout so -p output remains pure final reply.
	case hydrion.EventStepStart:
		renderStepStart(errOut, ev)
	case hydrion.EventStepChunk:
		fmt.Fprint(errOut, ev.Text)
	case hydrion.EventStepEnd:
		if ev.Result != nil {
			fmt.Fprintf(errOut, "\n[step %03d done] exit=%d duration=%s\n",
				ev.Step, ev.Result.ExitCode, formatDuration(ev.Result.Duration))
		}
	case hydrion.EventCompaction:
		if ev.Compaction != nil && ev.Compaction.Performed {
			fmt.Fprintf(errOut, "\n[compact] auto kind=%s first_kept_seq=%d%s\n",
				ev.Compaction.Kind, ev.Compaction.FirstKeptSeq, formatCompactionMetadata(*ev.Compaction))
		}
	case hydrion.EventHostCall:
		renderLiveHostCall(errOut, ev.HostCall)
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

func renderStepStart(errOut io.Writer, ev hydrion.Event) {
	script := firstNonEmpty(ev.ScriptPath, "inline")
	fmt.Fprintf(errOut, "\n[step %03d] %s (%s)\n", ev.Step, scrub.ScrubText(ev.Intent), script)
	if strings.TrimSpace(ev.Code) == "" {
		return
	}
	fmt.Fprintln(errOut, "--- code ---")
	fmt.Fprintln(errOut, strings.TrimRight(scrub.ScrubText(ev.Code), "\n"))
	fmt.Fprintln(errOut, "--- output ---")
}

func renderLiveHostCall(errOut io.Writer, hc *hydrion.HostCallRecord) {
	if hc == nil {
		return
	}
	approvalLabel := firstNonEmpty(hc.Approval, string(hc.Risk))
	if hc.Error != "" {
		fmt.Fprintf(errOut, "\n  ↳ [host] %s (%s) ok=%t %dms err=%s\n",
			hc.Capability, approvalLabel, hc.OK, hc.DurationMS, scrub.ScrubText(hc.Error))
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

func runREPL(sess *hydrion.Session, traceDir string, lines <-chan stdinLine) error {
	if lines == nil {
		lines = startStdinReader(os.Stdin)
	}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	for {
		fmt.Fprint(os.Stderr, "hydrion> ")
		done, err := stepREPLInput(sess, traceDir, lines, sigCh)
		if done || err != nil {
			return err
		}
	}
}

func stepREPLInput(sess *hydrion.Session, traceDir string, lines <-chan stdinLine, sigCh <-chan os.Signal) (bool, error) {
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
		return dispatchREPLLine(strings.TrimSpace(item.text), sess, traceDir, sigCh), nil
	}
}

func dispatchREPLLine(line string, sess *hydrion.Session, traceDir string, sigCh <-chan os.Signal) bool {
	if line == "" {
		return false
	}
	if matched, quit := dispatchSlashCommand(line, sess, traceDir, sigCh); matched {
		return quit
	}
	if err := runInteractiveTurn(sess, line, sigCh); err != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", scrub.ScrubText(err.Error()))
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

func dispatchREPLCommand(cmd string, sess *hydrion.Session, traceDir string) (bool, bool) {
	return dispatchSlashCommand(cmd, sess, traceDir, nil)
}

func dispatchSlashCommand(cmd string, sess *hydrion.Session, traceDir string, sigCh <-chan os.Signal) (bool, bool) {
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return false, false
	}
	action, exists := replSlashCommands[fields[0]]
	if !exists {
		return false, false
	}
	return action(replCommandContext{
		rawLine:  cmd,
		fields:   fields,
		sess:     sess,
		traceDir: traceDir,
		sigCh:    sigCh,
	})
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
		fmt.Fprintf(os.Stderr, "error: %s\n", scrub.ScrubText(err.Error()))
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
		fmt.Fprintf(os.Stderr, "error: %s\n", scrub.ScrubText(err.Error()))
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
		fmt.Fprintf(os.Stderr, "error: %s\n", scrub.ScrubText(err.Error()))
		return true, false
	}
	fmt.Fprintf(os.Stderr, "[steer] queued (%d pending)\n", req.sess.PendingSteering())
	return true, false
}

func runHelpSlashCmd(req replCommandContext) (bool, bool) {
	if len(req.fields) != 1 {
		return false, false
	}
	fmt.Fprintln(os.Stderr, "Commands: /compact, /prompt, /inspect [full], /sessions [all], /trace, /usage, /steer <msg>, /help, /quit")
	return true, false
}

func runQuitSlashCmd(req replCommandContext) (bool, bool) {
	if len(req.fields) != 1 {
		return false, false
	}
	return true, true
}

func runInteractiveTurn(sess *hydrion.Session, prompt string, sigCh <-chan os.Signal) error {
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
