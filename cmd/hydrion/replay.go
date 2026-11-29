package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"hydrion"
	"hydrion/internal/scrub"
)

func runReplayCommand(w io.Writer, opts options) error {
	sessionQuery, stepNum, err := parseReplayTarget(opts.replay, opts.extraArgs)
	if err != nil {
		return err
	}
	loc, err := hydrion.FindTraceLocation(opts.baseTraceDir, opts.sessionScopeWorkDir(), sessionQuery)
	if err != nil {
		return err
	}
	sandbox, err := hydrion.NewLocalBunSandboxWithOptions(hydrion.LocalBunOptions{
		ReadOnly: opts.readOnly,
	})
	if err != nil {
		return err
	}
	defer func() { _ = sandbox.Close(context.Background()) }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	results, err := hydrion.ReplayTrace(ctx, sandbox, loc.TraceRoot, loc.SessionID, stepNum)
	if err != nil {
		return err
	}
	return renderReplaySummary(w, loc, results, opts.readOnly)
}

func parseReplayTarget(rawTarget string, extraArgs []string) (sessionQuery string, stepNum int, err error) {
	trimmed := strings.TrimSpace(rawTarget)
	if trimmed == "" {
		return "", 0, errors.New("session query is required for -replay")
	}
	if colonIdx := strings.LastIndexByte(trimmed, ':'); colonIdx >= 0 {
		if len(extraArgs) > 0 {
			return "", 0, fmt.Errorf("unexpected positional arguments with %q: %s", trimmed, strings.Join(extraArgs, " "))
		}
		sessionPart := strings.TrimSpace(trimmed[:colonIdx])
		stepPart := strings.TrimSpace(trimmed[colonIdx+1:])
		parsedStep, convErr := strconv.Atoi(stepPart)
		if sessionPart == "" || convErr != nil || parsedStep <= 0 {
			return "", 0, fmt.Errorf("invalid -replay target %q (expected '<session>' or '<session>:<positive_step>')", rawTarget)
		}
		return sessionPart, parsedStep, nil
	}
	if len(extraArgs) == 0 {
		return trimmed, 0, nil
	}
	if len(extraArgs) > 1 {
		return "", 0, fmt.Errorf("unexpected extra arguments for -replay: %s", strings.Join(extraArgs, " "))
	}
	parsedStep, convErr := strconv.Atoi(strings.TrimSpace(extraArgs[0]))
	if convErr != nil || parsedStep <= 0 {
		return "", 0, fmt.Errorf("invalid -replay step %q (must be a positive integer)", extraArgs[0])
	}
	return trimmed, parsedStep, nil
}

func renderReplaySummary(w io.Writer, loc hydrion.TracedSessionLocation, results []hydrion.ExecResult, readOnly bool) error {
	fmt.Fprintf(w, "[replay] session=%s work_dir=%s steps=%d read_only=%t\n",
		loc.SessionID, firstNonEmpty(loc.WorkDir, "-"), len(results), readOnly)
	var failed int
	for i, res := range results {
		scriptName := filepath.Base(res.ScriptPath)
		if scriptName == "" || scriptName == "." {
			scriptName = fmt.Sprintf("step_%03d", i+1)
		}
		fmt.Fprintf(w, "[replay %d/%d] %s exit=%d duration=%s timed_out=%t\n",
			i+1, len(results), scrub.ScrubText(scriptName), res.ExitCode, formatDuration(res.Duration), res.TimedOut)
		if res.ExitCode != 0 || res.TimedOut {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("replay finished with %d/%d failed step(s)", failed, len(results))
	}
	return nil
}
