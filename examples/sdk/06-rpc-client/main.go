// Command 06-rpc-client demonstrates spawning `hyperion -mode rpc` over stdio via
// rpc.DialProcess, registering a fail-closed ApprovalHandler and event subscriber,
// running a race-free PromptAndWait turn, forking the session, and shutting down cleanly.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"hyperion/rpc"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	binaryPath := flag.String("bin", "", "path to hyperion binary (defaults to hyperion in PATH)")
	modelName := flag.String("model", "", "optional -model flag forwarded to hyperion -mode rpc")
	readOnly := flag.Bool("read-only", true, "run the RPC child in read-only sandbox mode")
	flag.Parse()

	prompt := "Summarize go.mod and list the top-level Go packages in this workspace."
	if flag.NArg() > 0 {
		prompt = strings.Join(flag.Args(), " ")
	}

	var extraArgs []string
	if *modelName != "" {
		extraArgs = append(extraArgs, "-model", *modelName)
	}
	if *readOnly {
		extraArgs = append(extraArgs, "-read-only")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	client, err := rpc.DialProcess(ctx, rpc.ProcessOptions{
		BinaryPath: *binaryPath,
		Args:       extraArgs,
	})
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()

	// Explicit fail-closed approval policy for mutating host capabilities.
	client.SetApprovalHandler(func(_ context.Context, req rpc.ApprovalRequestEvent) (bool, string) {
		fmt.Fprintf(os.Stderr, "[approval] %s (risk=%s, turn=%s step=%d)\n",
			req.Capability, req.Risk, req.TurnID, req.Step)
		if req.Risk == "read_only" {
			return true, "read-only capability allowed"
		}
		return false, "denied by example policy"
	})

	// Persistent subscriber receives session transitions, approvals, and tool events.
	unsub := client.Subscribe(func(ev rpc.EventEnvelope) {
		switch ev.Type {
		case rpc.EventTypeSessionChanged:
			if sc, ok := ev.AsSessionChanged(); ok {
				fmt.Fprintf(os.Stderr, "[session_changed] reason=%s %s -> %s\n",
					sc.Reason, sc.PreviousSessionID, sc.SessionID)
			}
		case rpc.EventTypeApprovalResolved:
			if ar, ok := ev.AsApprovalResolved(); ok {
				fmt.Fprintf(os.Stderr, "[approval_resolved] id=%s allow=%v source=%s\n",
					ar.RequestID, ar.Allow, ar.Source)
			}
		}
	})
	defer unsub()

	state, err := client.GetState(ctx)
	if err != nil {
		return fmt.Errorf("get_state: %w", err)
	}
	fmt.Fprintf(os.Stderr, "connected: protocol=v%d session=%s model=%s read_only=%v\n",
		state.ProtocolVersion, state.SessionID, state.Model, state.ReadOnly)

	// PromptAndWait subscribes before sending prompt so zero early events are lost.
	turnEnd, err := client.PromptAndWait(ctx, prompt, func(ev rpc.EventEnvelope) {
		switch ev.Type {
		case rpc.EventTypeTextDelta:
			if d, ok := ev.AsTextDelta(); ok {
				fmt.Print(d.Delta)
			}
		case rpc.EventTypeToolStart:
			if ts, ok := ev.AsToolStart(); ok {
				fmt.Fprintf(os.Stderr, "\n[tool_start] %s (%s)\n", ts.ToolName, ts.CallID)
			}
		case rpc.EventTypeToolEnd:
			if te, ok := ev.AsToolEnd(); ok {
				fmt.Fprintf(os.Stderr, "[tool_end] %s is_error=%v duration=%dms\n",
					te.ToolName, te.IsError, te.DurationMS)
			}
		}
	})
	if err != nil {
		return fmt.Errorf("prompt_and_wait: %w", err)
	}
	fmt.Fprintf(os.Stderr, "\n[turn_end] turn=%s outcome=%s stop_reason=%s steps=%d tokens(in=%d out=%d cache_read=%d)\n",
		turnEnd.TurnID, turnEnd.Outcome, turnEnd.StopReason, turnEnd.Steps,
		turnEnd.Usage.InputTokens, turnEnd.Usage.OutputTokens, turnEnd.Usage.CacheReadTokens)

	// Fork a fresh v2 branch from the persisted session (full clone when bounds are zero).
	forked, err := client.Fork(ctx, rpc.ForkParams{})
	if err != nil {
		fmt.Fprintf(os.Stderr, "[fork skipped] %v\n", err)
	} else {
		fmt.Fprintf(os.Stderr, "[forked] parent=%s -> child=%s (from_seq=%d turns=%d)\n",
			forked.ParentSessionID, forked.SessionID, forked.ForkedFromSeq, forked.State.Turns)
	}

	if err := client.Close(); err != nil {
		return fmt.Errorf("close: %w", err)
	}
	return nil
}
