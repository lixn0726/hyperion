package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"hyperion"
	"hyperion/model"
)

func TestRuntimeLifecycleSwitchForkAndPersistentSubscribe(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceDir := t.TempDir()

	mr := NewInMemoryModelRuntime(
		ModelSpec{ID: "gw/m1", RequestModel: "m1", Provider: "gw", API: APIOpenAI, APIKey: "sk-1"},
	)
	client := &scriptedClient{provider: APIOpenAI}
	mr.SetClientFactory(APIOpenAI, func(ResolvedModel) (model.Client, error) {
		return client, nil
	})

	var sandboxCount atomic.Int32
	var approverCalls atomic.Int32
	rt, err := NewRuntime(ctx,
		WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
		WithWorkDir(workDir),
		WithTraceDir(traceDir),
		WithModelRuntime(mr),
		WithModel("gw/m1"),
		WithSandboxFactory(func(readOnly bool) (hyperion.Sandbox, error) {
			sandboxCount.Add(1)
			fs := hyperion.FilesystemWorkspaceRW
			if readOnly {
				fs = hyperion.FilesystemWorkspaceRO
			}
			return &recordingSandbox{
				spec: hyperion.SandboxSpec{Name: "stub", Language: "typescript", Network: "none", Filesystem: fs},
			}, nil
		}),
		WithApprovalForEdits(true),
		WithApprover(func(context.Context, hyperion.ApprovalRequest) (bool, string) {
			approverCalls.Add(1)
			return true, ""
		}),
	)
	if err != nil {
		t.Fatalf("NewRuntime failed: %v", err)
	}
	defer func() { _ = rt.Close(ctx) }()

	if rt.Services() == nil || rt.Session() == nil {
		t.Fatal("expected non-nil Services and initial Session")
	}
	if models := rt.ListModels(); len(models) != 1 || models[0].ID != "gw/m1" || models[0].APIKey != "" {
		t.Fatalf("unexpected ListModels: %+v", models)
	}

	var (
		mu       sync.Mutex
		turnEnds []string
		changes  []SessionChangedEvent
	)
	unsubEv := rt.Subscribe(func(ev hyperion.Event) {
		if ev.Kind == hyperion.EventTurnEnd {
			mu.Lock()
			turnEnds = append(turnEnds, ev.TurnID+":"+string(ev.Outcome))
			mu.Unlock()
		}
	})
	defer unsubEv()

	unsubCh := rt.OnSessionChanged(func(ev SessionChangedEvent) {
		mu.Lock()
		changes = append(changes, ev)
		mu.Unlock()
	})
	defer unsubCh()

	// 1. Run 2 turns on initial session s1 so it persists to disk.
	s1 := rt.Session()
	s1ID := s1.State().SessionID
	if _, err := s1.Prompt(ctx, "turn one", nil); err != nil {
		t.Fatalf("s1 turn 1 failed: %v", err)
	}
	if _, err := s1.Prompt(ctx, "turn two", nil); err != nil {
		t.Fatalf("s1 turn 2 failed: %v", err)
	}

	// 2. Fork s1 with UpToTurn: 1 -> creates s2 with 1 turn, parent link, and consistent explicit TraceDir layout.
	s2, err := rt.Fork(ctx, ForkOptions{NewSessionID: "forked-t1", UpToTurn: 1})
	if err != nil {
		t.Fatalf("Runtime.Fork(UpToTurn=1) failed: %v", err)
	}
	if s2.State().SessionID != "forked-t1" || s2.State().Turns != 1 {
		t.Fatalf("unexpected forked session state: %+v", s2.State())
	}
	if filepath.Clean(filepath.Dir(s2.State().TraceDir)) != filepath.Clean(traceDir) {
		t.Fatalf("expected explicit flat traceDir %q for fork, got %q", traceDir, s2.State().TraceDir)
	}
	if !s1.IsClosed() {
		t.Fatal("expected previous session s1 to be closed after Fork")
	}
	if _, err := s2.Prompt(ctx, "turn two on fork", nil); err != nil {
		t.Fatalf("s2 prompt failed: %v", err)
	}

	// 3. Fork s2 with BeforeTurn: 1 -> valid 0-turn fork in custom TargetWorkDir.
	altWorkDir := t.TempDir()
	s3, err := rt.Fork(ctx, ForkOptions{NewSessionID: "forked-zero", BeforeTurn: 1, TargetWorkDir: altWorkDir})
	if err != nil {
		t.Fatalf("Runtime.Fork(BeforeTurn=1) failed: %v", err)
	}
	if s3.State().SessionID != "forked-zero" || s3.State().Turns != 0 || !hyperion.SameWorkDir(s3.State().WorkDir, altWorkDir) {
		t.Fatalf("unexpected 0-turn forked session state: %+v", s3.State())
	}

	// 4. Failed SwitchSession must leave active session s3 intact.
	if _, err := rt.SwitchSession(ctx, "no-such-session"); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("expected ErrSessionNotFound, got %v", err)
	}
	if rt.Session() != s3 || s3.IsClosed() {
		t.Fatal("failed SwitchSession corrupted active session")
	}

	// 5. SwitchSession back to s1.
	s1Resumed, err := rt.SwitchSession(ctx, s1ID)
	if err != nil {
		t.Fatalf("SwitchSession(%s) failed: %v", s1ID, err)
	}
	if s1Resumed.State().SessionID != s1ID || s1Resumed.State().Turns != 2 {
		t.Fatalf("unexpected resumed s1 state: %+v", s1Resumed.State())
	}
	if _, err := s1Resumed.Prompt(ctx, "turn three on s1", nil); err != nil {
		t.Fatalf("s1Resumed prompt failed: %v", err)
	}

	// 6. NewSession opens a fresh session inheriting Approver + SandboxFactory.
	s4, err := rt.NewSession(ctx)
	if err != nil {
		t.Fatalf("NewSession failed: %v", err)
	}
	if s4.State().SessionID == s1ID || s4.State().Turns != 0 {
		t.Fatalf("unexpected NewSession state: %+v", s4.State())
	}
	// Verify Approver flowed into NewSession via HostBridge.
	if s4.bridge == nil || s4.bridge.Bridge == nil {
		t.Fatal("expected HostBridge from RequireApprovalForEdits on NewSession")
	}
	if _, err := s4.bridge.Bridge.RunAuthorizedTool(ctx, 1, 1, "edit_file", hyperion.RiskMutating, json.RawMessage(`{}`), func(context.Context) (any, error) {
		return "ok", nil
	}); err != nil {
		t.Fatalf("Approver failed on NewSession: %v", err)
	}
	if approverCalls.Load() != 1 {
		t.Fatalf("expected inherited Approver to be invoked once, got %d", approverCalls.Load())
	}
	if _, err := s4.Prompt(ctx, "turn one on new session", nil); err != nil {
		t.Fatalf("s4 prompt failed: %v", err)
	}

	// 7. Verify ListSessions(true) sees all persisted sessions across workdirs.
	locs, err := rt.ListSessions(true)
	if err != nil || len(locs) < 4 {
		t.Fatalf("ListSessions(true) expected >=4 sessions, got %d err=%v", len(locs), err)
	}

	// 8. Verify Runtime.Subscribe received turn_end events across ALL 4 sessions without re-subscribing!
	mu.Lock()
	gotEnds := strings.Join(turnEnds, ",")
	gotChanges := append([]SessionChangedEvent(nil), changes...)
	mu.Unlock()
	if gotEnds != "t1:completed,t2:completed,t2:completed,t3:completed,t1:completed" {
		t.Fatalf("Runtime.Subscribe missed events across transitions: got %q", gotEnds)
	}
	if len(gotChanges) != 4 ||
		gotChanges[0].Reason != "fork" || gotChanges[0].PreviousSessionID != s1ID ||
		gotChanges[1].Reason != "fork" || gotChanges[1].PreviousSessionID != "forked-t1" ||
		gotChanges[2].Reason != "switch" || gotChanges[2].PreviousSessionID != "forked-zero" ||
		gotChanges[3].Reason != "new" || gotChanges[3].PreviousSessionID != s1ID {
		t.Fatalf("unexpected OnSessionChanged sequence: %+v", gotChanges)
	}
	if sandboxCount.Load() != 5 {
		t.Fatalf("expected SandboxFactory called 5 times, got %d", sandboxCount.Load())
	}
}

func TestRuntimeCloseDrainsBusyTurnAndRejectsInMemoryFork(t *testing.T) {
	ctx := context.Background()
	started := make(chan struct{})
	blockingClient := &scriptedClient{
		provider: APIOpenAI,
		handler: func(callCtx context.Context, _ int, _ model.Request, _ func(model.StreamEvent)) (model.Response, error) {
			select {
			case <-started:
			default:
				close(started)
			}
			<-callCtx.Done()
			return model.Response{}, callCtx.Err()
		},
	}

	svc, err := CreateServices(ctx,
		WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
		WithWorkDir(t.TempDir()),
	)
	if err != nil {
		t.Fatalf("CreateServices: %v", err)
	}

	rt, err := NewRuntimeFromServices(ctx, svc,
		WithInMemory(),
		WithModelClient(blockingClient),
		WithSandbox(&recordingSandbox{}),
	)
	if err != nil {
		t.Fatalf("NewRuntimeFromServices: %v", err)
	}

	// Forking an in-memory session fails clearly without closing the session.
	if _, err := rt.Fork(ctx, ForkOptions{}); err == nil || !strings.Contains(err.Error(), "in-memory") {
		t.Fatalf("expected in-memory fork error, got %v", err)
	}

	// Start a blocking turn; NewSession while busy must return ErrSessionBusy.
	sub, err := rt.Session().SubmitPrompt(ctx, "hang", StreamingReject, nil)
	if err != nil {
		t.Fatalf("SubmitPrompt: %v", err)
	}
	<-started
	if _, err := rt.NewSession(ctx); !errors.Is(err, hyperion.ErrSessionBusy) {
		t.Fatalf("expected ErrSessionBusy during active turn, got %v", err)
	}

	// Runtime.Close aborts, drains, closes cleanly, and is idempotent.
	if err := rt.Close(ctx); err != nil {
		t.Fatalf("Runtime.Close failed: %v", err)
	}
	<-sub.Done
	if rt.Session() != nil {
		t.Fatal("expected nil Session after Runtime.Close")
	}
	if err := rt.Close(ctx); err != nil {
		t.Fatalf("second Runtime.Close failed: %v", err)
	}
	if _, err := rt.NewSession(ctx); !errors.Is(err, hyperion.ErrSessionClosed) {
		t.Fatalf("expected ErrSessionClosed after Runtime.Close, got %v", err)
	}
}

func TestRuntimeReadOnlyToWritableNewSessionEnforcesEditApproval(t *testing.T) {
	ctx := context.Background()
	var sawCap string
	rt, err := NewRuntime(ctx,
		WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
		WithInMemory(),
		WithWorkDir(t.TempDir()),
		WithModelClient(&scriptedClient{provider: APIOpenAI}),
		WithSandboxFactory(func(readOnly bool) (hyperion.Sandbox, error) {
			fs := hyperion.FilesystemWorkspaceRW
			if readOnly {
				fs = hyperion.FilesystemWorkspaceRO
			}
			return &recordingSandbox{
				spec: hyperion.SandboxSpec{Name: "stub", Language: "typescript", Network: "none", Filesystem: fs},
			}, nil
		}),
		WithReadOnly(true),
		WithApprovalForEdits(true),
		WithApprover(func(_ context.Context, req hyperion.ApprovalRequest) (bool, string) {
			sawCap = req.Capability
			return false, "denied edit on transitioned writable session"
		}),
	)
	if err != nil {
		t.Fatalf("NewRuntime(ReadOnly+ApprovalForEdits) failed: %v", err)
	}
	defer func() { _ = rt.Close(ctx) }()

	// Initial read-only session needs no 0-cap HostBridge.
	if s0 := rt.Session(); !s0.State().ReadOnly || (s0.bridge != nil && s0.bridge.Bridge != nil) {
		t.Fatalf("expected read-only initial session without HostBridge, got ro=%v bridge=%v", s0.State().ReadOnly, s0.bridge)
	}

	// Switching to a new writable session must mount HostBridge and enforce the inherited Approver.
	sRW, err := rt.NewSession(ctx, WithReadOnly(false))
	if err != nil {
		t.Fatalf("NewSession(WithReadOnly(false)) failed: %v", err)
	}
	if sRW.State().ReadOnly || sRW.bridge == nil || sRW.bridge.Bridge == nil {
		t.Fatalf("expected writable session with HostBridge for edit approvals, got ro=%v bridge=%v", sRW.State().ReadOnly, sRW.bridge)
	}
	if _, err := sRW.bridge.Bridge.RunAuthorizedTool(ctx, 1, 1, "workspace.edit_file", hyperion.RiskMutating, json.RawMessage(`{"path":"a.go"}`), func(context.Context) (any, error) {
		return "ok", nil
	}); err == nil || !strings.Contains(err.Error(), "denied edit on transitioned writable session") || sawCap != "workspace.edit_file" {
		t.Fatalf("expected Approver enforcement on transitioned writable session, sawCap=%q err=%v", sawCap, err)
	}
}
