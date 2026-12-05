// Command 04-sessions-and-fork demonstrates SessionManager lifecycle operations:
// InMemory, Create, ContinueRecent, Open, v2 Fork (UpToTurn and BeforeTurn),
// and offline List, ReadHistory, and Inspect.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"hyperion/sdk"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	ctx := context.Background()
	workDir := sdk.DefaultWorkDir()
	traceDir, err := os.MkdirTemp("", "hyperion-sdk-sessions-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(traceDir) }()

	sm := sdk.NewSessionManager(traceDir)

	// 1. In-memory target (zero trace persistence).
	inMemTarget := sm.InMemory(workDir)
	fmt.Printf("[in-memory target] mode=%s trace_root=%q\n", inMemTarget.Mode, inMemTarget.TraceRoot)

	// 2. Persisted session using workspace-bucketed Create target.
	createTarget := sm.Create(workDir, "")
	fmt.Printf("[create target]    mode=%s trace_root=%s\n", createTarget.Mode, createTarget.TraceRoot)

	sess, _, err := sdk.Open(ctx,
		sdk.WithWorkDir(workDir),
		sdk.WithSessionManager(sm),
	)
	if err != nil {
		return err
	}
	if _, err := sess.Prompt(ctx, "Turn 1: reply with the word ALPHA.", nil); err != nil {
		_ = sess.Close(ctx)
		return err
	}
	if _, err := sess.Prompt(ctx, "Turn 2: reply with the word BETA.", nil); err != nil {
		_ = sess.Close(ctx)
		return err
	}
	parentID := sess.State().SessionID
	if err := sess.Close(ctx); err != nil {
		return err
	}

	// 3. Offline List, ReadHistory, and Inspect (no model or sandbox required).
	saved, err := sm.List(workDir, false)
	if err != nil {
		return err
	}
	fmt.Printf("[list] found %d session(s) for %s\n", len(saved), filepath.Base(workDir))

	hist, err := sm.ReadHistory(workDir, parentID, false)
	if err != nil {
		return err
	}
	insp, err := sm.Inspect(workDir, parentID, false)
	if err != nil {
		return err
	}
	fmt.Printf("[inspect] id=%s turns=%d messages=%d events=%d\n",
		insp.Meta.SessionID, hist.Turns, len(hist.SequencedMessages), len(insp.Events))

	// 4. ContinueRecent and Open by prefix.
	recent, err := sm.ContinueRecent(workDir, false)
	if err != nil {
		return err
	}
	prefix := parentID
	if len(prefix) > 8 {
		prefix = prefix[:8]
	}
	opened, err := sm.Open(workDir, prefix, false)
	if err != nil {
		return err
	}
	fmt.Printf("[resolve] continue_recent=%s open_prefix(%s)=%s\n", recent.SessionID, prefix, opened.SessionID)

	// 5. Fork at turn 1 (inclusive UpToTurn) and before turn 1 (valid 0-turn fork).
	forkTurn1, err := sm.Fork(workDir, parentID, sdk.ForkOptions{
		NewSessionID: parentID + "_t1",
		UpToTurn:     1,
	})
	if err != nil {
		return err
	}
	forkZero, err := sm.Fork(workDir, parentID, sdk.ForkOptions{
		NewSessionID: parentID + "_zero",
		BeforeTurn:   1,
	})
	if err != nil {
		return err
	}
	fmt.Printf("[fork] turn1=%s (parent=%s from_turn=%d) zero=%s (parent=%s from_turn=%d)\n",
		forkTurn1.SessionID, forkTurn1.ResumeMeta.ParentSessionID, forkTurn1.ResumeMeta.ForkedFromTurn,
		forkZero.SessionID, forkZero.ResumeMeta.ParentSessionID, forkZero.ResumeMeta.ForkedFromTurn)

	// 6. Resume the forked turn-1 branch and continue independently.
	resumed, _, err := sdk.Open(ctx,
		sdk.WithWorkDir(workDir),
		sdk.WithSessionManager(sm),
		sdk.WithResume(forkTurn1.SessionID, false),
	)
	if err != nil {
		return err
	}
	defer func() { _ = resumed.Close(ctx) }()

	branchRes, err := resumed.Prompt(ctx, "Continue from Turn 1 and reply with GAMMA.", nil)
	if err != nil {
		return err
	}
	fmt.Printf("[forked branch reply] %s\n", branchRes.Reply)
	return nil
}
