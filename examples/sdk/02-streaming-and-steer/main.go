// Command 02-streaming-and-steer demonstrates live streaming events, race-free
// SubmitPrompt, mid-turn Steer and FollowUp queueing, and clean Abort on Ctrl-C.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"hyperion"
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

	sess, diags, err := sdk.Open(ctx, sdk.WithInMemory())
	if err != nil {
		return err
	}
	defer func() { _ = sess.Close(ctx) }()

	for _, d := range diags {
		fmt.Fprintf(os.Stderr, "[%s] %s: %s\n", d.Severity, d.Source, d.Message)
	}

	// Wire Ctrl-C / SIGTERM directly to idempotent Session.Abort().
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	go func() {
		if _, ok := <-sigCh; ok {
			if sess.Abort() {
				fmt.Fprintln(os.Stderr, "\n[abort] canceling active turn...")
			}
		}
	}()

	onEvent := func(ev hyperion.Event) {
		switch ev.Kind {
		case hyperion.EventTurnStart:
			fmt.Fprintf(os.Stderr, "[turn %s start] %s\n", ev.TurnID, ev.Prompt)
		case hyperion.EventTextDelta:
			fmt.Print(ev.Text)
		case hyperion.EventToolStart:
			fmt.Fprintf(os.Stderr, "\n[tool start] %s (%s)\n", ev.ToolName, ev.ToolCallID)
		case hyperion.EventToolEnd:
			fmt.Fprintf(os.Stderr, "[tool end] %s (%dms, err=%t)\n", ev.ToolName, ev.DurationMS, ev.ToolError)
		case hyperion.EventSteering:
			fmt.Fprintf(os.Stderr, "\n[steering delivered] %s\n", ev.Text)
		case hyperion.EventFollowUp:
			fmt.Fprintf(os.Stderr, "\n[follow-up started] %s\n", ev.Text)
		case hyperion.EventTurnEnd:
			fmt.Fprintf(os.Stderr, "\n[turn %s end] outcome=%s stop=%s steps=%d\n",
				ev.TurnID, ev.Outcome, ev.StopReason, ev.Step)
		}
	}

	// SubmitPrompt reserves the active turn slot and TurnID before returning.
	sub, err := sess.SubmitPrompt(ctx, "Inspect go.mod and list the top-level Go packages.", sdk.StreamingReject, onEvent)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "[submitted] disposition=%s turn_id=%s\n", sub.Disposition, sub.TurnID)

	// Demonstrate mid-turn steering and post-turn follow-up while the turn is running.
	if sess.State().Busy {
		if err := sess.Steer("Keep the summary under 5 bullet points."); err != nil {
			fmt.Fprintf(os.Stderr, "steer ignored: %v\n", err)
		}
		if _, err := sess.SubmitPrompt(ctx, "Now highlight any zero-dependency guarantees.", sdk.StreamingFollowUp, onEvent); err != nil {
			fmt.Fprintf(os.Stderr, "follow-up ignored: %v\n", err)
		}
	}

	outcome := <-sub.Done
	if err := sess.WaitForIdle(ctx); err != nil {
		return err
	}
	if outcome.Err != nil {
		return fmt.Errorf("turn %s failed (%s): %w", outcome.Result.TurnID, outcome.Result.Outcome, outcome.Err)
	}

	st := sess.State()
	fmt.Fprintf(os.Stderr, "[usage] turns=%d steps=%d in=%d cache_read=%d out=%d (elapsed wait clean at %s)\n",
		st.Turns, st.Steps, st.TotalUsage.InputTokens, st.TotalUsage.CacheReadTokens, st.TotalUsage.OutputTokens, time.Now().Format(time.TimeOnly))
	return nil
}
