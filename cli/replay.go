package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"hyperion"
	"hyperion/sdk"
)

func runReplayCommand(w io.Writer, opts options) error {
	sessionQuery, stepNum, err := sdk.ParseReplayTarget(opts.replay, opts.extraArgs)
	if err != nil {
		return err
	}
	sm := sdk.NewSessionManager(opts.baseTraceDir)
	workDirOverride := ""
	if opts.cwdSet {
		workDirOverride = strings.TrimSpace(opts.cwd)
	}
	plan, err := sm.PlanReplay(opts.sessionScopeWorkDir(), sessionQuery, sdk.ReplayPlanOptions{
		WorkDirOverride:  workDirOverride,
		ReadOnly:         opts.readOnly,
		ReadOnlyExplicit: opts.readOnlySet,
		AllowWrites:      opts.replayWrites,
		AllWorkspaces:    opts.allSessions,
	})
	if err != nil {
		return err
	}

	sandbox, err := hyperion.NewLocalBunSandboxWithOptions(hyperion.LocalBunOptions{
		ReadOnly: plan.ReadOnly,
	})
	if err != nil {
		return err
	}
	defer func() { _ = sandbox.Close(context.Background()) }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	results, err := sm.Replay(ctx, sandbox, plan, stepNum)
	if err != nil {
		return err
	}
	return renderReplaySummary(w, plan.Location.SessionID, plan.WorkDir, results, plan.ReadOnly)
}

func renderReplaySummary(w io.Writer, sessionID, workDir string, results []hyperion.ExecResult, readOnly bool) error {
	fmt.Fprintf(w, "[replay] session=%s work_dir=%s steps=%d read_only=%t\n",
		sessionID, firstNonEmpty(workDir, "-"), len(results), readOnly)
	var failed int
	for i, res := range results {
		scriptName := filepath.Base(res.ScriptPath)
		if scriptName == "" || scriptName == "." {
			scriptName = fmt.Sprintf("step_%03d", i+1)
		}
		fmt.Fprintf(w, "[replay %d/%d] %s exit=%d duration=%s timed_out=%t\n",
			i+1, len(results), hyperion.ScrubText(scriptName), res.ExitCode, formatDuration(res.Duration), res.TimedOut)
		if res.ExitCode != 0 || res.TimedOut {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("replay finished with %d/%d failed step(s)", failed, len(results))
	}
	return nil
}
