package rpc

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"hyperion"
	"hyperion/model"
)

func TestClientAllCommandsAndPromptAndWait(t *testing.T) {
	ab := NewApprovalBridge(ApprovalBridgeOptions{Timeout: 5 * time.Second})
	db := NewDialogBridge(5 * time.Second)
	rt := newFakeRuntime()
	h := newPipeHarness(t, rt, ab, db, 0)

	client := NewClient(h.clientIn, h.clientOut)
	defer client.Close()

	ctx := context.Background()

	st, err := client.GetState(ctx)
	if err != nil || st.ProtocolVersion != ProtocolVersion || st.SessionID != "sess-1" {
		t.Fatalf("GetState = %+v, err=%v", st, err)
	}

	models, err := client.ListModels(ctx)
	if err != nil || len(models) != 2 {
		t.Fatalf("ListModels = %+v, err=%v", models, err)
	}

	sm, err := client.SetModel(ctx, SetModelParams{Model: "openai/gpt-5", ReasoningEffort: "high"})
	if err != nil || sm.Provider != "openai" || sm.Model != "openai/gpt-5" || sm.ReasoningEffort != "high" {
		t.Fatalf("SetModel = %+v, err=%v", sm, err)
	}

	lvl, err := client.SetThinkingLevel(ctx, "low")
	if err != nil || lvl != "low" {
		t.Fatalf("SetThinkingLevel = (%q, %v)", lvl, err)
	}

	// PromptAndWait must receive every event in order AND allow invoking Client RPCs inside onEvent without deadlocking.
	var seenTypes []string
	var innerStateErr error
	endEv, err := client.PromptAndWait(ctx, "hello client", func(ev EventEnvelope) {
		seenTypes = append(seenTypes, ev.Type)
		if ev.Type == EventTypeTextDelta {
			_, innerStateErr = client.GetState(ctx)
		}
	})
	if err != nil {
		t.Fatalf("PromptAndWait: %v", err)
	}
	if innerStateErr != nil {
		t.Fatalf("GetState inside PromptAndWait callback failed: %v", innerStateErr)
	}
	if endEv.TurnID != "t1" || endEv.Outcome != hyperion.TurnCompleted || endEv.Reply != "echo:hello client" {
		t.Fatalf("unexpected TurnEndEvent: %+v", endEv)
	}
	if !slices.Equal(seenTypes, []string{EventTypeTurnStart, EventTypeTextDelta, EventTypeTurnEnd}) {
		t.Fatalf("unexpected event sequence: %v", seenTypes)
	}

	msgs, err := client.GetMessages(ctx)
	if err != nil || len(msgs) != 2 {
		t.Fatalf("GetMessages = %d msgs, err=%v", len(msgs), err)
	}

	comp, err := client.Compact(ctx, "focus on rpc")
	if err != nil || !comp.Performed || comp.Summary != "compacted:focus on rpc" {
		t.Fatalf("Compact = %+v, err=%v", comp, err)
	}

	abIdle, err := client.Abort(ctx)
	if err != nil || abIdle.Aborted {
		t.Fatalf("idle Abort = %+v, err=%v", abIdle, err)
	}

	sessions, err := client.ListSessions(ctx, ListSessionsParams{AllWorkspaces: true})
	if err != nil || len(sessions) != 1 {
		t.Fatalf("ListSessions = %+v, err=%v", sessions, err)
	}

	// Default ApprovalHandler (unset) must auto-reply fail-closed.
	allow, reason := ab.Approver()(ctx, hyperion.ApprovalRequest{
		Turn:       2,
		Step:       1,
		Capability: "mcp.danger.delete",
		Risk:       hyperion.RiskMutating,
	})
	if allow || !strings.Contains(reason, "no approval handler") {
		t.Fatalf("unset ApprovalHandler must fail closed, got (%v, %q)", allow, reason)
	}

	// Graceful Close sends shutdown and is idempotent.
	if err := client.Close(); err != nil {
		t.Fatalf("first client.Close: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("second client.Close: %v", err)
	}

	select {
	case <-client.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("client.Done did not close after Close")
	}
	if err := client.Err(); err != nil {
		t.Fatalf("expected nil client.Err on graceful shutdown, got %v", err)
	}
}

func TestClientConcurrentOutOfOrderCalls(t *testing.T) {
	rt := newFakeRuntime()
	h := newPipeHarness(t, rt, nil, nil, 0)
	client := NewClient(h.clientIn, h.clientOut)
	defer client.Close()

	ctx := context.Background()
	const workers = 10
	var wg sync.WaitGroup
	wg.Add(workers)
	errCh := make(chan error, workers)
	for i := range workers {
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				st, err := client.GetState(ctx)
				if err != nil || st.SessionID != "sess-1" {
					errCh <- fmt.Errorf("worker %d GetState: %+v %v", idx, st, err)
				}
			} else {
				models, err := client.ListModels(ctx)
				if err != nil || len(models) != 2 {
					errCh <- fmt.Errorf("worker %d ListModels: %d %v", idx, len(models), err)
				}
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestTailBufferRollingCapacity(t *testing.T) {
	tb := newTailBuffer(8)
	_, _ = tb.Write([]byte("12345"))
	_, _ = tb.Write([]byte("67890"))
	if got := tb.String(); got != "34567890" {
		t.Fatalf("tail = %q, want %q", got, "34567890")
	}
	_, _ = tb.Write([]byte("abcdefghijkl"))
	if got := tb.String(); got != "efghijkl" {
		t.Fatalf("tail after large write = %q, want %q", got, "efghijkl")
	}
}

// TestHelperRPCProcess acts as a real child RPC server process for TestDialProcessEndToEnd.
func TestHelperRPCProcess(t *testing.T) {
	if os.Getenv("GO_WANT_RPC_HELPER_PROCESS") != "1" {
		return
	}
	guard, err := AcquireStdoutGuard()
	if err != nil {
		fmt.Fprintf(os.Stderr, "stdout guard error: %v\n", err)
		os.Exit(2)
	}
	defer guard.Close()

	// Stray stdout log must be redirected to stderr by StdoutGuard.
	fmt.Println("helper-stray-stdout-log")
	fmt.Fprintln(os.Stderr, "helper-stderr-ready")

	rt := newFakeRuntime()
	srv := NewServer(rt, ServerOptions{
		In:  os.Stdin,
		Out: guard.ProtocolWriter(),
	})
	if err := srv.Serve(context.Background()); err != nil {
		fmt.Fprintf(os.Stderr, "serve error: %v\n", err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestDialProcessEndToEnd(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	// Pass "-test.run=^TestHelperRPCProcess$" BEFORE "-mode rpc" isn't needed if we
	// verify Go's test flag parsing; instead invoke via "-test.run" using Args after
	// DialProcess prepends "-mode rpc"? Wait: Go's testing.Init rejects unknown flags
	// like "-mode", so we use a tiny sh wrapper script or test binary that ignores -mode!
	// Write a tiny executable wrapper in t.TempDir() that verifies "-mode rpc" was
	// prepended and execs our test binary with -test.run=^TestHelperRPCProcess$.
	wrapperPath := t.TempDir() + "/hyperion-helper.sh"
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" != "-mode" ] || [ "$2" != "rpc" ]; then
  echo "expected -mode rpc, got: $*" >&2
  exit 3
fi
exec %q -test.run=^TestHelperRPCProcess$
`, exe)
	if err := os.WriteFile(wrapperPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write wrapper: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := DialProcess(ctx, ProcessOptions{
		BinaryPath: wrapperPath,
		Args:       []string{"-model", "test-model"},
		Env:        []string{"GO_WANT_RPC_HELPER_PROCESS=1"},
	})
	if err != nil {
		t.Fatalf("DialProcess: %v", err)
	}
	defer client.Close()

	st, err := client.GetState(ctx)
	if err != nil || st.SessionID != "sess-1" {
		t.Fatalf("DialProcess GetState = %+v, err=%v (stderr=%q)", st, err, client.Stderr())
	}

	endEv, err := client.PromptAndWait(ctx, "via subprocess", nil)
	if err != nil || endEv.Reply != "echo:via subprocess" {
		t.Fatalf("DialProcess PromptAndWait = %+v, err=%v", endEv, err)
	}

	if err := client.Close(); err != nil {
		t.Fatalf("DialProcess Close: %v", err)
	}

	stderr := client.Stderr()
	if !strings.Contains(stderr, "helper-stderr-ready") {
		t.Fatalf("expected helper stderr captured, got %q", stderr)
	}
	if !strings.Contains(stderr, "helper-stray-stdout-log") {
		t.Fatalf("expected StdoutGuard redirected stdout log into stderr, got %q", stderr)
	}
}

func TestClientWithParamsMethods(t *testing.T) {
	rt := newFakeRuntime()
	h := newPipeHarness(t, rt, nil, nil, 0)
	client := NewClient(h.clientIn, h.clientOut)
	defer client.Close()

	ctx := context.Background()
	img := model.ImageBlock("image/png", "AQID")

	endEv, err := client.PromptAndWaitWithParams(ctx, PromptParams{
		Blocks: []model.Block{img},
	}, nil)
	if err != nil || endEv.Outcome != hyperion.TurnCompleted {
		t.Fatalf("PromptAndWaitWithParams = %+v, err=%v", endEv, err)
	}

	preemptEndCh := make(chan TurnEndEvent, 1)
	unsub := client.Subscribe(func(ev EventEnvelope) {
		if te, ok := ev.AsTurnEnd(); ok && te.TurnID == "t2" {
			preemptEndCh <- te
		}
	})
	defer unsub()

	preemptRes, err := client.SteerWithParams(ctx, SteerParams{
		Blocks:  []model.Block{img},
		Preempt: true,
	})
	if err != nil || preemptRes.Disposition != DispositionPreempted || preemptRes.TurnID != "t2" {
		t.Fatalf("SteerWithParams = %+v, err=%v", preemptRes, err)
	}
	<-preemptEndCh

	ro := true
	editApp := true
	switched, err := client.SwitchSessionWithParams(ctx, SwitchSessionParams{
		SessionID:        "sess-1",
		Model:            "openai/gpt-5",
		ReasoningEffort:  "high",
		ReadOnly:         &ro,
		ApprovalForEdits: &editApp,
	})
	if err != nil || switched.SessionID != "sess-1" || switched.Model != "openai/gpt-5" || switched.ReasoningEffort != "high" || !switched.ReadOnly {
		t.Fatalf("SwitchSessionWithParams = %+v, err=%v", switched, err)
	}
}
