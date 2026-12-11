package hyperion

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"hyperion/model"
)

func TestReplaySlimTraceMaterializesCodeFromAssistantMessage(t *testing.T) {
	root := t.TempDir()
	workDir := t.TempDir()
	tw, err := NewTraceWriter(root, "slim-replay", SessionMeta{
		SessionID: "slim-replay",
		WorkDir:   workDir,
		Sandbox:   SandboxSpec{Name: "fake", Language: "typescript", Filesystem: FilesystemWorkspaceRO},
	})
	if err != nil {
		t.Fatalf("NewTraceWriter: %v", err)
	}
	for step, code := range []string{`console.log("one")`, `console.log("two")`} {
		callID := fmt.Sprintf("call-%d", step+1)
		input, _ := json.Marshal(runCodeArgs{Intent: fmt.Sprintf("step %d", step+1), Code: code})
		if err := tw.RecordAssistantMessage(1, model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockToolCall, ID: callID, Name: runCodeToolName, Input: input}}}); err != nil {
			t.Fatalf("RecordAssistantMessage: %v", err)
		}
		if err := tw.RecordCallStepResult(callID, 1, step+1, fmt.Sprintf("step %d", step+1), "", "", ExecResult{Stdout: "ok\n"}); err != nil {
			t.Fatalf("RecordCallStepResult: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "slim-replay", "steps")); !os.IsNotExist(err) {
		t.Fatalf("slim trace unexpectedly has steps directory, stat err=%v", err)
	}

	sb := &fakeSandbox{
		spec: SandboxSpec{Name: "fake", Language: "typescript", Filesystem: FilesystemWorkspaceRO},
		results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
			func(req ExecRequest) (ExecResult, []StreamChunk, error) {
				if req.ScriptPath != "" || req.Code != `console.log("one")` {
					t.Fatalf("unexpected first replay request: %+v", req)
				}
				return ExecResult{Stdout: "one\n"}, nil, nil
			},
			func(req ExecRequest) (ExecResult, []StreamChunk, error) {
				if req.ScriptPath != "" || req.Code != `console.log("two")` {
					t.Fatalf("unexpected second replay request: %+v", req)
				}
				return ExecResult{Stdout: "two\n"}, nil, nil
			},
		},
	}
	results, err := ReplayTrace(context.Background(), sb, root, "slim-replay", 0)
	if err != nil {
		t.Fatalf("ReplayTrace: %v", err)
	}
	if len(results) != 2 || results[0].Stdout != "one\n" || results[1].Stdout != "two\n" {
		t.Fatalf("unexpected replay results: %+v", results)
	}
}

func TestStepPreludeStandaloneBareBunRunAndBridgeCoexistence(t *testing.T) {
	bunBin, err := resolveBunBinary("")
	if err != nil {
		t.Skipf("bun unavailable: %v", err)
	}
	ctx := context.Background()
	workDir := t.TempDir()
	traceRoot := t.TempDir()
	sessionID := "sess-standalone-prelude"

	fixturePath := filepath.Join(workDir, "ledger.sql")
	fixtureBody := "-- line 1\nSELECT customer_id, balance FROM t_quota_account;\n-- line 3\n"
	if err := os.WriteFile(fixturePath, []byte(fixtureBody), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	sb, err := NewLocalBunSandbox(bunBin)
	if err != nil {
		t.Fatalf("NewLocalBunSandbox: %v", err)
	}

	bridge, err := NewHostBridge([]Capability{{
		Namespace:   "audit",
		Name:        "ping",
		Description: "Return static pong.",
		Risk:        RiskReadOnly,
		Invoke: func(context.Context, json.RawMessage) (any, error) {
			return map[string]any{"pong": true}, nil
		},
	}}, nil)
	if err != nil {
		_ = sb.Close(ctx)
		t.Fatalf("NewHostBridge: %v", err)
	}
	defer func() { _ = bridge.Close(ctx) }()

	stepCode := `const span = await readSpan("ledger.sql", 2, 2);
const hostTag = typeof host !== "undefined" && typeof host.call === "function" ? "has_host" : "no_host";
console.log(span + "\nTAG=" + hostTag);`

	cm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			testToolCallResponse("tc-prelude-1", "读取配额账本 SQL 第 2 行并核验运行环境", stepCode, model.Usage{}),
			assertLivePreludeToolResult(t, "tc-prelude-1", "2: SELECT customer_id, balance FROM t_quota_account;"),
		},
	}

	sess, err := NewSession(cm, sb, Config{
		Model:     "claude-test",
		WorkDir:   workDir,
		TraceDir:  traceRoot,
		SessionID: sessionID,
		Bridge:    bridge,
	})
	if err != nil {
		_ = sb.Close(ctx)
		t.Fatalf("NewSession: %v", err)
	}
	if _, err := sess.RunTurn(ctx, "check ledger.sql", nil); err != nil {
		_ = sess.Close(ctx)
		t.Fatalf("RunTurn: %v", err)
	}
	traceDir := sess.TraceDir()
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("sess.Close: %v", err)
	}
	if _, err := os.Stat(filepath.Join(traceDir, "steps")); !os.IsNotExist(err) {
		t.Fatalf("slim RunTurn should not persist steps directory, stat err=%v", err)
	}
}

func TestSetPreludeCodeRefreshAndHostCallLiveTokenPreserved(t *testing.T) {
	bunBin, err := resolveBunBinary("")
	if err != nil {
		t.Skipf("bun unavailable: %v", err)
	}
	ctx := context.Background()
	workDir := t.TempDir()
	traceRoot := t.TempDir()

	// 1. Verify SetPreludeCode refreshes _prelude.ts when updated with new code.
	tw, err := NewTraceWriter(traceRoot, "sess-prelude-refresh", SessionMeta{
		SessionID: "sess-prelude-refresh",
		WorkDir:   workDir,
		Sandbox:   SandboxSpec{Name: "local-bun", Language: "typescript"},
	})
	if err != nil {
		t.Fatalf("NewTraceWriter: %v", err)
	}
	tw.SetPreludeCode("globalThis.__ver = 1;")
	if _, _, _, err := tw.PrepareStepScript(1, 1, "first", "console.log(1);"); err != nil {
		t.Fatalf("PrepareStepScript 1: %v", err)
	}
	tw.SetPreludeCode("globalThis.__ver = 2;")
	if _, _, _, err := tw.PrepareStepScript(1, 2, "second", "console.log(2);"); err != nil {
		t.Fatalf("PrepareStepScript 2: %v", err)
	}
	_ = tw.Close()

	refreshed, err := os.ReadFile(filepath.Join(tw.Dir(), "steps", stepPreludeFileName))
	if err != nil {
		t.Fatalf("read refreshed _prelude.ts: %v", err)
	}
	if !strings.Contains(string(refreshed), "globalThis.__ver = 2;") {
		t.Fatalf("expected _prelude.ts to refresh when SetPreludeCode changes, got:\n%s", string(refreshed))
	}

	// 2. Verify live HostBridge RPC works when both --preload AND import "./_prelude.ts" are present.
	sb, err := NewLocalBunSandbox(bunBin)
	if err != nil {
		t.Fatalf("NewLocalBunSandbox: %v", err)
	}
	defer func() { _ = sb.Close(ctx) }()

	bridge, err := NewHostBridge([]Capability{{
		Namespace: "svc",
		Name:      "echo",
		Risk:      RiskReadOnly,
		Invoke: func(_ context.Context, raw json.RawMessage) (any, error) {
			return string(raw), nil
		},
	}}, nil)
	if err != nil {
		t.Fatalf("NewHostBridge: %v", err)
	}
	defer func() { _ = bridge.Close(ctx) }()

	cm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			testToolCallResponse("tc-host-1", "Invoke host echo", `const r = await host.svc.echo({ ok: 1 }); console.log("HOST_RES=" + r);`, model.Usage{}),
			assertLivePreludeToolResult(t, "tc-host-1", "HOST_RES="),
		},
	}
	sess, err := NewSession(cm, sb, Config{
		Model:     "claude-test",
		WorkDir:   workDir,
		TraceDir:  traceRoot,
		SessionID: "sess-bridge-live",
		Bridge:    bridge,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()
	if _, err := sess.RunTurn(ctx, "call host", nil); err != nil {
		t.Fatalf("RunTurn with live host bridge: %v", err)
	}
}

func TestReplayTraceAndCLI(t *testing.T) {
	bunBin, err := resolveBunBinary("")
	if err != nil {
		t.Skipf("bun unavailable: %v", err)
	}
	ctx := context.Background()
	workDir := t.TempDir()
	traceRoot := t.TempDir()
	sessionID := "sess-replay-e2e"

	if err := os.WriteFile(filepath.Join(workDir, "notes.txt"), []byte("row-alpha\nrow-beta\nrow-gamma\n"), 0o600); err != nil {
		t.Fatalf("write notes.txt: %v", err)
	}

	sbCreate, err := NewLocalBunSandbox(bunBin)
	if err != nil {
		t.Fatalf("NewLocalBunSandbox: %v", err)
	}
	cm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			testToolCallResponse("tc-r1", "核验第一段内容", `console.log(await readSpan("notes.txt", 1, 1));`, model.Usage{}),
			testToolCallResponse("tc-r2", "核验第二段内容", `console.log(await readSpan("notes.txt", 2, 3));`, model.Usage{}),
			testTextResponse("done", model.Usage{}),
		},
	}
	sess, err := NewSession(cm, sbCreate, Config{
		Model:     "claude-test",
		WorkDir:   workDir,
		TraceDir:  traceRoot,
		SessionID: sessionID,
	})
	if err != nil {
		_ = sbCreate.Close(ctx)
		t.Fatalf("NewSession: %v", err)
	}
	if _, err := sess.RunTurn(ctx, "read notes", nil); err != nil {
		_ = sess.Close(ctx)
		t.Fatalf("RunTurn: %v", err)
	}
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("sess.Close: %v", err)
	}

	sbReplay, err := NewLocalBunSandboxWithOptions(LocalBunOptions{BunBin: bunBin, ReadOnly: true})
	if err != nil {
		t.Fatalf("NewLocalBunSandboxWithOptions: %v", err)
	}
	defer func() { _ = sbReplay.Close(ctx) }()

	allResults, err := ReplayTrace(ctx, sbReplay, traceRoot, sessionID, 0)
	if err != nil {
		t.Fatalf("ReplayTrace(all): %v", err)
	}
	if len(allResults) != 2 {
		t.Fatalf("expected 2 replayed results, got %d", len(allResults))
	}
	if allResults[0].ExitCode != 0 || !strings.Contains(allResults[0].Stdout, "1: row-alpha") {
		t.Fatalf("unexpected step 1 replay result: %+v", allResults[0])
	}
	if allResults[1].ExitCode != 0 || !strings.Contains(allResults[1].Stdout, "2: row-beta") {
		t.Fatalf("unexpected step 2 replay result: %+v", allResults[1])
	}

	singleResults, err := ReplayTrace(ctx, sbReplay, traceRoot, sessionID, 2)
	if err != nil {
		t.Fatalf("ReplayTrace(step=2): %v", err)
	}
	if len(singleResults) != 1 || !strings.Contains(singleResults[0].Stdout, "3: row-gamma") {
		t.Fatalf("unexpected single step replay result: %+v", singleResults)
	}

	if _, err := ReplayTrace(ctx, sbReplay, traceRoot, sessionID, 99); err == nil {
		t.Fatal("expected error for missing step 99")
	}
	if _, err := ReplayTrace(ctx, sbReplay, traceRoot, sessionID, -1); err == nil {
		t.Fatal("expected error for negative stepNum")
	}

	// Build hyperion CLI binary once and verify offline `-replay` modes without any API keys.
	binPath := filepath.Join(t.TempDir(), "hyperion-test-bin")
	buildCmd := exec.CommandContext(ctx, "go", "build", "-o", binPath, "./cmd/hyperion")
	if buildOut, buildErr := buildCmd.CombinedOutput(); buildErr != nil {
		t.Fatalf("go build ./cmd/hyperion failed (%v):\n%s", buildErr, string(buildOut))
	}

	cleanEnv := append(os.Environ(),
		"ANTHROPIC_API_KEY=",
		"OPENAI_API_KEY=",
		"HYPERION_MODEL=",
		"HOME="+t.TempDir(),
	)

	// Writing to a writable session's replay is opt-in.
	refuseCmd := exec.CommandContext(ctx, binPath, "-trace-dir", traceRoot, "-cwd", workDir, "-replay", sessionID)
	refuseCmd.Env = cleanEnv
	if refuseOut, refuseErr := refuseCmd.CombinedOutput(); refuseErr == nil {
		t.Fatalf("expected CLI replay of writable session to be refused without -read-only/-replay-writes, output:\n%s", string(refuseOut))
	}

	for _, args := range [][]string{
		{"-trace-dir", traceRoot, "-all", "-read-only", "-replay", "latest"},
		{"-trace-dir", traceRoot, "-cwd", workDir, "-read-only", "-replay", sessionID + ":2"},
		{"-trace-dir", traceRoot, "-cwd", workDir, "-replay-writes", "-replay", sessionID, "1"},
	} {
		cliCmd := exec.CommandContext(ctx, binPath, args...)
		cliCmd.Env = cleanEnv
		cliOut, cliErr := cliCmd.CombinedOutput()
		if cliErr != nil {
			t.Fatalf("hyperion %v failed (%v):\n%s", args, cliErr, string(cliOut))
		}
		outStr := string(cliOut)
		if !strings.Contains(outStr, "[replay]") || !strings.Contains(outStr, "exit=0") || !strings.Contains(outStr, "duration=") {
			t.Fatalf("unexpected CLI replay output for %v:\n%s", args, outStr)
		}
	}

	// Verify -read-only enforcement on -replay when a step attempts to mutate the workspace on macOS.
	if runtime.GOOS == "darwin" {
		mutSessionID := "sess-mutating-step"
		tw, err := NewTraceWriter(traceRoot, mutSessionID, SessionMeta{
			SessionID: mutSessionID,
			WorkDir:   workDir,
			Sandbox:   sbCreate.Spec(),
		})
		if err != nil {
			t.Fatalf("NewTraceWriter mutating: %v", err)
		}
		_, outPath, relScript, err := tw.PrepareStepScript(1, 1, "Attempt write", `import * as fs from "node:fs"; fs.writeFileSync("forbidden.txt", "boom");`)
		if err != nil {
			t.Fatalf("PrepareStepScript mutating: %v", err)
		}
		_ = tw.RecordStepResult(1, 1, "Attempt write", relScript, outPath, ExecResult{ExitCode: 0})
		_ = tw.Close()

		roCmd := exec.CommandContext(ctx, binPath, "-trace-dir", traceRoot, "-cwd", workDir, "-read-only", "-replay", mutSessionID)
		roCmd.Env = cleanEnv
		roOut, roErr := roCmd.CombinedOutput()
		if roErr == nil {
			t.Fatalf("expected -read-only -replay to fail on workspace write, output:\n%s", string(roOut))
		}
		if _, statErr := os.Stat(filepath.Join(workDir, "forbidden.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("expected forbidden.txt to be blocked by -read-only, statErr=%v", statErr)
		}
	}
}

func TestReplayTraceWithOptionsWorkDirOverride(t *testing.T) {
	bunBin, err := resolveBunBinary("")
	if err != nil {
		t.Skipf("bun unavailable: %v", err)
	}
	ctx := context.Background()
	origDir := t.TempDir()
	cloneDir := t.TempDir()
	traceRoot := t.TempDir()
	sessionID := "sess-replay-workdir-override"

	if err := os.WriteFile(filepath.Join(origDir, "source.txt"), []byte("from-orig\n"), 0o600); err != nil {
		t.Fatalf("write orig source.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cloneDir, "source.txt"), []byte("from-clone\n"), 0o600); err != nil {
		t.Fatalf("write clone source.txt: %v", err)
	}

	sb, err := NewLocalBunSandbox(bunBin)
	if err != nil {
		t.Fatalf("NewLocalBunSandbox: %v", err)
	}
	defer func() { _ = sb.Close(ctx) }()

	tw, err := NewTraceWriter(traceRoot, sessionID, SessionMeta{
		SessionID: sessionID,
		WorkDir:   origDir,
		Sandbox:   sb.Spec(),
	})
	if err != nil {
		t.Fatalf("NewTraceWriter: %v", err)
	}
	tw.SetPreludeCode(BuildRuntimePrelude(sb.Spec(), nil, "").Code)
	_, out1, rel1, err := tw.PrepareStepScript(1, 1, "Read source file", `console.log(await readSpan("source.txt", 1, 1));`)
	if err != nil {
		t.Fatalf("PrepareStepScript 1: %v", err)
	}
	if err := tw.RecordStepResult(1, 1, "Read source file", rel1, out1, ExecResult{ExitCode: 0}); err != nil {
		t.Fatalf("RecordStepResult 1: %v", err)
	}
	_, out2, rel2, err := tw.PrepareStepScript(1, 2, "Write marker in cwd", `await Bun.write("replayed.txt", "done\n"); console.log("WROTE_MARKER");`)
	if err != nil {
		t.Fatalf("PrepareStepScript 2: %v", err)
	}
	if err := tw.RecordStepResult(1, 2, "Write marker in cwd", rel2, out2, ExecResult{ExitCode: 0}); err != nil {
		t.Fatalf("RecordStepResult 2: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tw.Close: %v", err)
	}

	// A writable session must not be replayed implicitly: the recorded steps may
	// contain destructive side effects. Both the refusal and the explicit opt-in
	// are covered here.
	if _, err := ReplayTraceWithOptions(ctx, sb, traceRoot, sessionID, 0, ReplayOptions{WorkDir: cloneDir}); err == nil {
		t.Fatal("expected writable-session replay to be refused without AllowWrites")
	}

	// Replaying with opts.WorkDir=cloneDir must execute inside cloneDir without touching origDir.
	overrideRes, err := ReplayTraceWithOptions(ctx, sb, traceRoot, sessionID, 0, ReplayOptions{WorkDir: cloneDir, AllowWrites: true})
	if err != nil {
		t.Fatalf("ReplayTraceWithOptions(cloneDir): %v", err)
	}
	if len(overrideRes) != 2 {
		t.Fatalf("expected 2 results, got %d", len(overrideRes))
	}
	if overrideRes[0].ExitCode != 0 || !strings.Contains(overrideRes[0].Stdout, "1: from-clone") || strings.Contains(overrideRes[0].Stdout, "from-orig") {
		t.Fatalf("expected step 1 to read cloneDir, got: %+v", overrideRes[0])
	}
	if overrideRes[1].ExitCode != 0 || !strings.Contains(overrideRes[1].Stdout, "WROTE_MARKER") {
		t.Fatalf("expected step 2 to succeed in cloneDir, got: %+v", overrideRes[1])
	}
	if _, statErr := os.Stat(filepath.Join(cloneDir, "replayed.txt")); statErr != nil {
		t.Fatalf("expected replayed.txt in cloneDir, stat err=%v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(origDir, "replayed.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("expected origDir to stay untouched when WorkDir override is set, stat err=%v", statErr)
	}

	// Blank / whitespace WorkDir falls back to loaded.Meta.WorkDir (origDir).
	fallbackRes, err := ReplayTraceWithOptions(ctx, sb, traceRoot, sessionID, 1, ReplayOptions{WorkDir: "   ", AllowWrites: true})
	if err != nil {
		t.Fatalf("ReplayTraceWithOptions(blank): %v", err)
	}
	if len(fallbackRes) != 1 || !strings.Contains(fallbackRes[0].Stdout, "1: from-orig") {
		t.Fatalf("expected blank WorkDir to fall back to origDir, got: %+v", fallbackRes)
	}
}

func TestReplayWriteGateSingleAxisAndTargetOrder(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	rwSpec := SandboxSpec{Name: "stub", Language: "typescript", Filesystem: FilesystemWorkspaceRW}
	roSpec := SandboxSpec{Name: "stub", Language: "typescript", Filesystem: FilesystemWorkspaceRO}
	sb := noopExecSandbox{} // writable spec, no bun required

	// 1. A workspace-ro session replayed into a writable sandbox must still be refused:
	// the replay sandbox alone decides whether side effects may run.
	traceRoot := t.TempDir()
	roSessionID := "sess-ro-meta-writable-sandbox"
	writeReplayTraceFixture(t, traceRoot, roSessionID, workDir, roSpec, `console.log("ro");`)
	_, err := ReplayTraceWithOptions(ctx, sb, traceRoot, roSessionID, 0, ReplayOptions{})
	if err == nil {
		t.Fatal("expected workspace-ro session replayed into a writable sandbox to be refused without AllowWrites")
	}
	for _, want := range []string{"-replay-writes", "ReplayOptions.AllowWrites", "read-only workspace"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal missing %q: %v", want, err)
		}
	}

	// 2. The same replay succeeds once AllowWrites opts in.
	results, err := ReplayTraceWithOptions(ctx, sb, traceRoot, roSessionID, 0, ReplayOptions{AllowWrites: true})
	if err != nil {
		t.Fatalf("expected AllowWrites to permit workspace-ro session replay: %v", err)
	}
	if len(results) != 1 || results[0].ExitCode != 0 {
		t.Fatalf("expected 1 successful replayed step, got %+v", results)
	}

	// 3. A zero-step trace replays as an empty result instead of being refused.
	emptyTraceRoot := t.TempDir()
	emptySessionID := "sess-zero-steps"
	tw, err := NewTraceWriter(emptyTraceRoot, emptySessionID, SessionMeta{SessionID: emptySessionID, WorkDir: workDir, Sandbox: rwSpec})
	if err != nil {
		t.Fatalf("NewTraceWriter(%s): %v", emptySessionID, err)
	}
	// Flush the trace to disk without recording any code_step.
	if err := tw.RecordModeChange(ModeChangeRecord{Turn: 1}); err != nil {
		t.Fatalf("RecordModeChange(%s): %v", emptySessionID, err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tw.Close(%s): %v", emptySessionID, err)
	}
	emptyResults, err := ReplayTraceWithOptions(ctx, sb, emptyTraceRoot, emptySessionID, 0, ReplayOptions{})
	if err != nil {
		t.Fatalf("zero-step trace must not be refused, got: %v", err)
	}
	if len(emptyResults) != 0 {
		t.Fatalf("expected no replay results for zero-step trace, got %d", len(emptyResults))
	}

	// 4. A missing step on a writable session is reported as missing, not as a write refusal:
	// target selection runs before the write gate.
	rwTraceRoot := t.TempDir()
	rwSessionID := "sess-rw-missing-step"
	writeReplayTraceFixture(t, rwTraceRoot, rwSessionID, workDir, rwSpec, `console.log("rw");`)
	if _, err := ReplayTraceWithOptions(ctx, sb, rwTraceRoot, rwSessionID, 99, ReplayOptions{}); err == nil {
		t.Fatal("expected error for missing step 99")
	} else if !strings.Contains(err.Error(), "not found") || strings.Contains(err.Error(), "refusing to replay") {
		t.Fatalf("expected a missing-step error before the write gate, got: %v", err)
	}

	// 5. Default refusal for a writable session without AllowWrites is preserved.
	if _, err := ReplayTraceWithOptions(ctx, sb, rwTraceRoot, rwSessionID, 0, ReplayOptions{}); err == nil {
		t.Fatal("expected writable-session replay to be refused without AllowWrites")
	}
}

func TestMergeModeChangeFilesystemNeverDowngradesWritable(t *testing.T) {
	cases := []struct {
		name, cur, next, want string
	}{
		{"rw is never downgraded to ro", FilesystemWorkspaceRW, FilesystemWorkspaceRO, FilesystemWorkspaceRW},
		{"ro upgrades to rw", FilesystemWorkspaceRO, FilesystemWorkspaceRW, FilesystemWorkspaceRW},
		{"empty next inherits rw", FilesystemWorkspaceRW, "", FilesystemWorkspaceRW},
		{"empty next inherits ro", FilesystemWorkspaceRO, "", FilesystemWorkspaceRO},
		{"empty current adopts ro", "", FilesystemWorkspaceRO, FilesystemWorkspaceRO},
		{"other modes apply as recorded", FilesystemWorkspaceRW, FilesystemNone, FilesystemNone},
	}
	for _, tc := range cases {
		merged := mergeModeChangeSandbox(
			SandboxSpec{Filesystem: tc.cur, Network: "none"},
			SandboxSpec{Filesystem: tc.next, Network: "full"},
		)
		if merged.Filesystem != tc.want {
			t.Fatalf("%s: merged filesystem = %q, want %q", tc.name, merged.Filesystem, tc.want)
		}
		// Non-filesystem fields from the latest mode_change still win.
		if merged.Network != "full" {
			t.Fatalf("%s: merged network = %q, want latest", tc.name, merged.Network)
		}
	}
}

func writeReplayTraceFixture(t *testing.T, traceRoot, sessionID, workDir string, spec SandboxSpec, stepCode string) {
	t.Helper()
	tw, err := NewTraceWriter(traceRoot, sessionID, SessionMeta{SessionID: sessionID, WorkDir: workDir, Sandbox: spec})
	if err != nil {
		t.Fatalf("NewTraceWriter(%s): %v", sessionID, err)
	}
	_, outPath, relScript, err := tw.PrepareStepScript(1, 1, "Replay gate step", stepCode)
	if err != nil {
		t.Fatalf("PrepareStepScript(%s): %v", sessionID, err)
	}
	if err := tw.RecordStepResult(1, 1, "Replay gate step", relScript, outPath, ExecResult{ExitCode: 0}); err != nil {
		t.Fatalf("RecordStepResult(%s): %v", sessionID, err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close(%s): %v", sessionID, err)
	}
}

func TestUnicodeSlugifyIntentAndRelativeTruncationGuidance(t *testing.T) {
	cases := []struct {
		intent string
		want   string
	}{
		{"Run initial check!", "run-initial-check"},
		{"排查配额账本与 SQL 迁移逻辑", "排查配额账本与-sql-迁移逻辑"},
		{"检查 ArticleService 状态流转 (13)", "检查-articleservice-状态流转-13"},
		{"检查 ArticleStateMachine 状态流转 (13 states)", "检查-articlestatemachine-状态流转-13-state"},
		{"   --- 🚀 ??? ---   ", "step"},
		{"", "step"},
	}
	for _, tc := range cases {
		if got := slugifyIntent(tc.intent); got != tc.want {
			t.Fatalf("slugifyIntent(%q) = %q, want %q", tc.intent, got, tc.want)
		}
	}

	// Verify 48-byte UTF-8-safe truncation never splits multi-byte Chinese runes or leaves trailing hyphens.
	longCJK := strings.Repeat("配额对账", 10) // 10 * 12 = 120 bytes
	slug := slugifyIntent(longCJK)
	if len(slug) > maxSlugLen || !utf8.ValidString(slug) || strings.HasSuffix(slug, "-") || slug == "step" {
		t.Fatalf("unexpected truncated CJK slug %q (len=%d valid=%t)", slug, len(slug), utf8.ValidString(slug))
	}
	mixedBoundary := strings.Repeat("a", 46) + "-界" // '-' at byte 47, 3-byte rune would exceed 48 bytes
	mixedSlug := slugifyIntent(mixedBoundary)
	if len(mixedSlug) > maxSlugLen || !utf8.ValidString(mixedSlug) || strings.HasSuffix(mixedSlug, "-") {
		t.Fatalf("unexpected mixed boundary slug %q (len=%d)", mixedSlug, len(mixedSlug))
	}

	// Verify FormatToolResult normalizes steps/<basename> and includes search_history(ref=...) hint.
	bigStdout := strings.Repeat("line_payload_1234567890\n", 2100)
	formatted := FormatToolResult(ExecResult{
		Stdout:     bigStdout,
		ExitCode:   0,
		ScriptPath: "steps/005_排查配额账本.ts",
	}, "/var/folders/trace/sess-1/steps/005_排查配额账本.out.txt")

	for _, want := range []string{
		"full_output_file: steps/005_排查配额账本.out.txt",
		// 2,100 rows * 24 B = 50,400 B: head cut at 24,576 B = 1,024 rows, tail starts at 42,208 B
		// (row 1,759), plus the 6-line step-file header -> omitted file lines 1,031-1,765.
		`call search_history(ref="steps/005_排查配额账本.out.txt", start_line=1031, end_line=1765) to inspect omitted lines (file line numbers)] ...`,
	} {
		if !strings.Contains(formatted, want) {
			t.Fatalf("FormatToolResult missing %q in:\n%s", want, formatted)
		}
	}

	// Verify prompt.go clarifies globalThis.readSpan without redefining or importing.
	tsPrompt := BuildSystemPrompt(SandboxSpec{Name: "local-bun", Language: "typescript", Filesystem: "workspace-ro"}, "")
	wantPromptLine := "- Preloaded on globalThis (call directly as await readSpan(...) without redefining or importing):"
	if !strings.Contains(tsPrompt, wantPromptLine) {
		t.Fatalf("BuildSystemPrompt missing %q in:\n%s", wantPromptLine, tsPrompt)
	}
}

func assertLivePreludeToolResult(t *testing.T, toolUseID, wantSubstr string) func(model.Request) (model.Response, []model.StreamEvent, error) {
	t.Helper()
	return func(req model.Request) (model.Response, []model.StreamEvent, error) {
		tr := lastToolResult(t, req.Messages, toolUseID)
		if tr.IsError || !strings.Contains(tr.Text, wantSubstr) {
			t.Fatalf("expected tool result %s to succeed with %q, got:\n%s", toolUseID, wantSubstr, tr.Text)
		}
		return testTextResponse("verified", model.Usage{})(req)
	}
}
