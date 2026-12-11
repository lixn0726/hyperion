package quickjs_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"hyperion"
	"hyperion/sandbox/quickjs"
)

func TestSpecAndRegistration(t *testing.T) {
	if !hyperion.IsSandboxRuntimeRegistered(hyperion.SandboxRuntimeQuickJS) {
		t.Fatalf("expected %q runtime to be registered via init()", hyperion.SandboxRuntimeQuickJS)
	}

	sb, err := hyperion.BuildSandbox(hyperion.SandboxRuntimeQuickJS, hyperion.SandboxBuildOptions{})
	if err != nil {
		t.Fatalf("BuildSandbox(quickjs): %v", err)
	}
	defer func() { _ = sb.Close(context.Background()) }()

	got := sb.Spec()
	want := hyperion.SandboxSpec{
		Name:        "quickjs",
		Language:    "javascript",
		RuntimeInfo: "QuickJS-NG (wazero, ES2023, isolated)",
		Network:     "bridge-only",
		Filesystem:  hyperion.FilesystemNone,
		NoShell:     true,
	}
	if got != want {
		t.Fatalf("Spec() = %+v, want %+v", got, want)
	}
}

func TestBasicJS_TopLevelAwait_AndStreamingConsole(t *testing.T) {
	sb, err := quickjs.NewSandbox(quickjs.Options{})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	defer func() { _ = sb.Close(context.Background()) }()

	var chunks []hyperion.StreamChunk
	res, err := sb.Exec(context.Background(), hyperion.ExecRequest{
		StepID: "001",
		Code: `
const val = await Promise.resolve(21);
console.log("answer", val * 2, { ok: true });
console.info("info-line");
console.warn("warn-line");
console.error("err-line");
`,
	}, func(c hyperion.StreamChunk) {
		chunks = append(chunks, c)
	})
	if err != nil {
		t.Fatalf("Exec returned unexpected error: %v", err)
	}
	if res.ExitCode != 0 || res.TimedOut || res.Truncated {
		t.Fatalf("unexpected ExecResult: %+v", res)
	}
	wantStdout := "answer 42 {\"ok\":true}\ninfo-line\n"
	wantStderr := "warn-line\nerr-line\n"
	if res.Stdout != wantStdout {
		t.Fatalf("Stdout = %q, want %q", res.Stdout, wantStdout)
	}
	if res.Stderr != wantStderr {
		t.Fatalf("Stderr = %q, want %q", res.Stderr, wantStderr)
	}
	// Output is coalesced, so the streamed text must reassemble byte-for-byte.
	// Batching itself is covered by TestStreamCoalescingBatchesConsoleWrites.
	var streamedStdout, streamedStderr strings.Builder
	for _, c := range chunks {
		switch c.Stream {
		case "stdout":
			streamedStdout.WriteString(c.Text)
		case "stderr":
			streamedStderr.WriteString(c.Text)
		}
	}
	if streamedStdout.String() != wantStdout {
		t.Fatalf("streamed stdout = %q, want %q (%d chunks)", streamedStdout.String(), wantStdout, len(chunks))
	}
	if streamedStderr.String() != wantStderr {
		t.Fatalf("streamed stderr = %q, want %q (%d chunks)", streamedStderr.String(), wantStderr, len(chunks))
	}
}

func TestFreshIsolatePerExecNoStateLeak(t *testing.T) {
	sb, err := quickjs.NewSandbox(quickjs.Options{})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	defer func() { _ = sb.Close(context.Background()) }()

	res1, err := sb.Exec(context.Background(), hyperion.ExecRequest{
		Code: `globalThis.leakedSecret = "secret-123"; console.log(globalThis.leakedSecret);`,
	}, nil)
	if err != nil || res1.ExitCode != 0 {
		t.Fatalf("step 1 failed: res=%+v err=%v", res1, err)
	}

	res2, err := sb.Exec(context.Background(), hyperion.ExecRequest{
		Code: `console.log(typeof globalThis.leakedSecret);`,
	}, nil)
	if err != nil || res2.ExitCode != 0 {
		t.Fatalf("step 2 failed: res=%+v err=%v", res2, err)
	}
	if strings.TrimSpace(res2.Stdout) != "undefined" {
		t.Fatalf("state leaked across Exec calls: stdout=%q", res2.Stdout)
	}
}

func TestHostBridgeDirectInvocation_ApprovalAndMCP(t *testing.T) {
	var (
		mu              sync.Mutex
		approverCalls   []hyperion.ApprovalRequest
		auditRecords    []hyperion.HostCallRecord
		allowMutating   = true
		denyReasonText  = "policy blocks write"
	)

	caps := []hyperion.Capability{
		{
			Namespace:   "math",
			Name:        "add",
			Description: "Add two numbers",
			Risk:        hyperion.RiskReadOnly,
			Invoke: func(_ context.Context, raw json.RawMessage) (any, error) {
				var in struct {
					A int `json:"a"`
					B int `json:"b"`
				}
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, err
				}
				return map[string]any{"sum": in.A + in.B}, nil
			},
		},
		{
			Namespace:   "mcp.db",
			Name:        "query",
			Description: "Run read-only SQL query",
			Risk:        hyperion.RiskReadOnly,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"sql": map[string]any{"type": "string"},
				},
				"required": []string{"sql"},
			},
			Invoke: func(_ context.Context, raw json.RawMessage) (any, error) {
				var in struct {
					SQL string `json:"sql"`
				}
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, err
				}
				return map[string]any{"rows": []map[string]any{{"sql": in.SQL, "count": 7}}}, nil
			},
		},
		{
			Namespace:   "mcp.db",
			Name:        "deleteRow",
			Description: "Delete a row from DB",
			Risk:        hyperion.RiskMutating,
			Invoke: func(_ context.Context, raw json.RawMessage) (any, error) {
				var in struct {
					ID int `json:"id"`
				}
				_ = json.Unmarshal(raw, &in)
				return map[string]any{"deleted": in.ID}, nil
			},
		},
	}

	bridge, err := hyperion.NewHostBridge(caps, func(_ context.Context, req hyperion.ApprovalRequest) (bool, string) {
		mu.Lock()
		defer mu.Unlock()
		approverCalls = append(approverCalls, req)
		if allowMutating {
			return true, ""
		}
		return false, denyReasonText
	})
	if err != nil {
		t.Fatalf("NewHostBridge: %v", err)
	}
	defer func() { _ = bridge.Close(context.Background()) }()

	bridge.SetOnCall(func(rec hyperion.HostCallRecord) {
		mu.Lock()
		auditRecords = append(auditRecords, rec)
		mu.Unlock()
	})

	sb, err := hyperion.BuildSandbox(hyperion.SandboxRuntimeQuickJS, hyperion.SandboxBuildOptions{
		Bridge: bridge,
	})
	if err != nil {
		t.Fatalf("BuildSandbox: %v", err)
	}
	defer func() { _ = sb.Close(context.Background()) }()

	token, revoke := bridge.IssueStepToken(1, 1)
	defer revoke()

	// 1. Read-only calls + mcp.describe + approved mutating call.
	res, err := sb.Exec(context.Background(), hyperion.ExecRequest{
		StepID:     "001",
		BridgeAuth: token,
		Code: `
const addRes = await host.call("math.add", { a: 19, b: 23 });
const qRes = await host.mcp.db.query({ sql: "SELECT 1" });
const descObj = await host.mcp.describe({ server: "db" });
const descStr = await host.mcp.describe("db");
const delRes = await host.mcp.db.deleteRow({ id: 99 });
console.log(JSON.stringify({
  sum: addRes.sum,
  count: qRes.rows[0].count,
  descHasQuery: JSON.stringify(descObj).includes("mcp.db.query"),
  descStrHasQuery: JSON.stringify(descStr).includes("mcp.db.query"),
  deleted: delRes.deleted,
}));
`,
	}, nil)
	if err != nil {
		t.Fatalf("Exec err: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("Exec failed (exit=%d): stdout=%q stderr=%q", res.ExitCode, res.Stdout, res.Stderr)
	}

	var out struct {
		Sum             int  `json:"sum"`
		Count           int  `json:"count"`
		DescHasQuery    bool `json:"descHasQuery"`
		DescStrHasQuery bool `json:"descStrHasQuery"`
		Deleted         int  `json:"deleted"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &out); err != nil {
		t.Fatalf("unmarshal stdout %q: %v", res.Stdout, err)
	}
	if out.Sum != 42 || out.Count != 7 || !out.DescHasQuery || !out.DescStrHasQuery || out.Deleted != 99 {
		t.Fatalf("unexpected bridge call results: %+v", out)
	}

	mu.Lock()
	if len(approverCalls) != 1 || approverCalls[0].Capability != "mcp.db.deleteRow" {
		t.Fatalf("expected approver called only once for mutating capability, got %+v", approverCalls)
	}
	allowMutating = false
	mu.Unlock()

	// 2. Mutating denial propagates HostDeniedError to JS and audits "denied".
	token2, revoke2 := bridge.IssueStepToken(1, 2)
	defer revoke2()

	resDenied, err := sb.Exec(context.Background(), hyperion.ExecRequest{
		StepID:     "002",
		BridgeAuth: token2,
		Code: `
try {
  await host.mcp.db.deleteRow({ id: 100 });
  console.log("UNEXPECTED_SUCCESS");
} catch (err) {
  console.log("CAUGHT:" + err.message);
}
`,
	}, nil)
	if err != nil || resDenied.ExitCode != 0 {
		t.Fatalf("denial script failed: res=%+v err=%v", resDenied, err)
	}
	if !strings.Contains(resDenied.Stdout, "HostDeniedError:") || !strings.Contains(resDenied.Stdout, denyReasonText) {
		t.Fatalf("expected HostDeniedError with reason %q, got stdout=%q", denyReasonText, resDenied.Stdout)
	}

	mu.Lock()
	defer mu.Unlock()
	last := auditRecords[len(auditRecords)-1]
	if last.Capability != "mcp.db.deleteRow" || last.Approval != "denied" {
		t.Fatalf("expected last audit record to be denied deleteRow, got %+v", last)
	}
}

func TestHostBridgeLoopbackHTTPFallback(t *testing.T) {
	bridge, err := hyperion.NewHostBridge([]hyperion.Capability{
		{
			Namespace: "kv",
			Name:      "get",
			Risk:      hyperion.RiskReadOnly,
			Invoke: func(_ context.Context, raw json.RawMessage) (any, error) {
				var in struct {
					Key string `json:"key"`
				}
				_ = json.Unmarshal(raw, &in)
				return map[string]any{"value": "v:" + in.Key}, nil
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("NewHostBridge: %v", err)
	}
	defer func() { _ = bridge.Close(context.Background()) }()

	// Bridge is nil -> sandbox falls back to loopback HTTP POST via req.BridgeAddr.
	sb, err := quickjs.NewSandbox(quickjs.Options{})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	defer func() { _ = sb.Close(context.Background()) }()

	token, revoke := bridge.IssueStepToken(1, 1)
	defer revoke()

	res, err := sb.Exec(context.Background(), hyperion.ExecRequest{
		BridgeAddr: bridge.Addr(),
		BridgeAuth: token,
		Code:       `const r = await host.kv.get({ key: "alpha" }); console.log(r.value);`,
	}, nil)
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("HTTP bridge fallback failed: res=%+v err=%v", res, err)
	}
	if strings.TrimSpace(res.Stdout) != "v:alpha" {
		t.Fatalf("stdout = %q, want v:alpha", res.Stdout)
	}
}

func TestIsolationNoHostGlobalsOrExternalAccess(t *testing.T) {
	sb, err := quickjs.NewSandbox(quickjs.Options{})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	defer func() { _ = sb.Close(context.Background()) }()

	res, err := sb.Exec(context.Background(), hyperion.ExecRequest{
		Code: `
const checks = {
  Bun: typeof globalThis.Bun,
  require: typeof globalThis.require,
  process: typeof globalThis.process,
  fetch: typeof globalThis.fetch,
  std: typeof globalThis.std,
  os: typeof globalThis.os,
  bjson: typeof globalThis.bjson,
  print: typeof globalThis.print,
  host: typeof globalThis.host,
  hostCall: typeof globalThis.host.call,
};
console.log(JSON.stringify(checks));
`,
	}, nil)
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("isolation check failed: res=%+v err=%v", res, err)
	}

	var got map[string]string
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &got); err != nil {
		t.Fatalf("unmarshal %q: %v", res.Stdout, err)
	}
	for _, forbidden := range []string{"Bun", "require", "process", "fetch", "std", "os", "bjson", "print"} {
		if got[forbidden] != "undefined" {
			t.Fatalf("expected global %q to be undefined, got %q", forbidden, got[forbidden])
		}
	}
	if got["hostCall"] != "function" {
		t.Fatalf("expected host.call to be function, got %q", got["hostCall"])
	}

	// Even if a script dynamically imports QuickJS's built-in qjs:os / qjs:std,
	// WASI only mounts an empty read-only directory with no host files or env.
	resFS, err := sb.Exec(context.Background(), hyperion.ExecRequest{
		Code: `
const osMod = await import("qjs:os");
const stdMod = await import("qjs:std");
const [entries] = osMod.readdir("/");
const nonDot = (entries || []).filter((e) => e !== "." && e !== "..");
const etcPasswd = stdMod.loadFile("/etc/passwd");
const envKeys = Object.keys(stdMod.getenviron ? stdMod.getenviron() : {});
let writeBlocked = false;
try {
  const f = stdMod.open("/escape.txt", "w");
  writeBlocked = f === null;
  if (f) f.close();
} catch {
  writeBlocked = true;
}
console.log(JSON.stringify({ nonDot, etcPasswd, envKeys, writeBlocked }));
`,
	}, nil)
	if err != nil || resFS.ExitCode != 0 {
		t.Fatalf("fs isolation probe failed: res=%+v err=%v", resFS, err)
	}
	var fsOut struct {
		NonDot       []string `json:"nonDot"`
		EtcPasswd    any      `json:"etcPasswd"`
		EnvKeys      []string `json:"envKeys"`
		WriteBlocked bool     `json:"writeBlocked"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(resFS.Stdout)), &fsOut); err != nil {
		t.Fatalf("unmarshal fs probe %q: %v", resFS.Stdout, err)
	}
	if len(fsOut.NonDot) != 0 || fsOut.EtcPasswd != nil || len(fsOut.EnvKeys) != 0 || !fsOut.WriteBlocked {
		t.Fatalf("expected empty read-only WASI mount and zero env, got %+v", fsOut)
	}
}

func TestInfiniteLoopTimeoutInterruption(t *testing.T) {
	sb, err := quickjs.NewSandbox(quickjs.Options{})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	defer func() { _ = sb.Close(context.Background()) }()

	start := time.Now()
	res, err := sb.Exec(context.Background(), hyperion.ExecRequest{
		Timeout: 150 * time.Millisecond,
		Code:    `while (true) {}`,
	}, nil)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("expected err == nil on timeout, got %v", err)
	}
	if !res.TimedOut {
		t.Fatalf("expected TimedOut=true, got %+v", res)
	}
	if res.ExitCode != 124 {
		t.Fatalf("expected ExitCode=124, got %d", res.ExitCode)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("infinite loop timeout took too long: %v", elapsed)
	}
	t.Logf("infinite loop interrupted in %v", elapsed)
}

func TestMemoryLimitOOMResilience(t *testing.T) {
	sb, err := quickjs.NewSandbox(quickjs.Options{
		MaxMemoryBytes: 4 << 20, // 4 MiB
	})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	defer func() { _ = sb.Close(context.Background()) }()

	cases := []struct {
		name string
		code string
	}{
		{
			name: "string_doubling",
			code: `let s = "x"; for (let i = 0; i < 28; i++) { s = s + s; } console.log(s.length);`,
		},
		{
			name: "large_typed_array",
			code: `const buf = new Uint8Array(8 * 1024 * 1024); console.log(buf.length);`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := sb.Exec(context.Background(), hyperion.ExecRequest{
				Timeout: 5 * time.Second,
				Code:    tc.code,
			}, nil)
			if err != nil {
				t.Fatalf("expected err == nil on OOM, got %v", err)
			}
			if res.ExitCode == 0 {
				t.Fatalf("expected non-zero exit code on OOM, got %+v", res)
			}
			if strings.TrimSpace(res.Stderr) == "" {
				t.Fatalf("expected non-empty stderr describing OOM, got %+v", res)
			}
			t.Logf("OOM safely contained (exit=%d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
		})
	}

	// Subsequent execution on the same Sandbox must still succeed cleanly.
	res2, err := sb.Exec(context.Background(), hyperion.ExecRequest{
		Code: `console.log("recovered-ok");`,
	}, nil)
	if err != nil || res2.ExitCode != 0 || strings.TrimSpace(res2.Stdout) != "recovered-ok" {
		t.Fatalf("sandbox failed to recover after OOM: res=%+v err=%v", res2, err)
	}
}

func TestSyntaxAndRuntimeErrorsReturnExecResult(t *testing.T) {
	sb, err := quickjs.NewSandbox(quickjs.Options{})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	defer func() { _ = sb.Close(context.Background()) }()

	cases := []struct {
		name    string
		code    string
		wantSub string
	}{
		{name: "syntax_error", code: `const x = (1 + ;`, wantSub: "SyntaxError"},
		{name: "runtime_throw", code: `throw new Error("boom-123");`, wantSub: "boom-123"},
		{name: "rejected_promise", code: `await Promise.reject(new Error("async-boom"));`, wantSub: "async-boom"},
		{name: "stack_overflow", code: `function rec(n) { return rec(n + 1); } rec(0);`, wantSub: "stack"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := sb.Exec(context.Background(), hyperion.ExecRequest{Code: tc.code}, nil)
			if err != nil {
				t.Fatalf("expected err == nil, got %v", err)
			}
			if res.ExitCode != 1 {
				t.Fatalf("ExitCode = %d, want 1 (stderr=%q)", res.ExitCode, res.Stderr)
			}
			if !strings.Contains(res.Stderr, tc.wantSub) {
				t.Fatalf("Stderr = %q, want substring %q", res.Stderr, tc.wantSub)
			}
		})
	}
}

func TestBasicTypeScriptAnnotations(t *testing.T) {
	sb, err := quickjs.NewSandbox(quickjs.Options{})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	defer func() { _ = sb.Close(context.Background()) }()

	res, err := sb.Exec(context.Background(), hyperion.ExecRequest{
		Code: `
interface User {
  id: number;
  name: string;
}
type ResultMap = Record<string, unknown> | null;

const count: number = 3;
const label: string = "a: number as any";
const user = ({ id: 1, name: "Ada" }) as User;

function greet(u: User, prefix?: string): string {
  return (prefix ? prefix : "hi") + ":" + u.name;
}

const double = (n: number): number => n * 2;
const obj = { a: 1, b: count > 2 ? "yes" : "no" };
const out: ResultMap = { msg: greet(user), dbl: double(count), label, obj };
console.log(JSON.stringify(out));
`,
	}, nil)
	if err != nil {
		t.Fatalf("Exec err: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("TS snippet failed (exit=%d): stderr=%q", res.ExitCode, res.Stderr)
	}
	want := `{"msg":"hi:Ada","dbl":6,"label":"a: number as any","obj":{"a":1,"b":"yes"}}`
	if strings.TrimSpace(res.Stdout) != want {
		t.Fatalf("Stdout = %q, want %q", strings.TrimSpace(res.Stdout), want)
	}
}

func TestStreamRetentionCapAndUTF8Safety(t *testing.T) {
	sb, err := quickjs.NewSandbox(quickjs.Options{})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	defer func() { _ = sb.Close(context.Background()) }()

	var streamedBytes int
	res, err := sb.Exec(context.Background(), hyperion.ExecRequest{
		Code: `
const line = "你好世界".repeat(100);
for (let i = 0; i < 600; i++) {
  console.log(line);
}
`,
	}, func(c hyperion.StreamChunk) {
		if c.Stream == "stdout" {
			streamedBytes += len(c.Text)
		}
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("Exec failed: res=%+v err=%v", res, err)
	}
	if !res.Truncated {
		t.Fatalf("expected Truncated=true for >512 KiB stdout")
	}
	if !utf8.ValidString(res.Stdout) {
		t.Fatalf("retained stdout is not valid UTF-8")
	}
	if !strings.Contains(res.Stdout, "512 KiB") {
		t.Fatalf("expected 512 KiB cap notice in stdout tail")
	}
	if streamedBytes <= 512*1024 {
		t.Fatalf("expected full streamed output > 512 KiB, got %d", streamedBytes)
	}
}

// TestStreamCoalescingBatchesConsoleWrites verifies that chatty console output
// is coalesced into far fewer frames than console.log calls, that the streamed
// text reassembles byte-for-byte, and that no chunk arrives after Exec returns.
func TestStreamCoalescingBatchesConsoleWrites(t *testing.T) {
	sb, err := quickjs.NewSandbox(quickjs.Options{})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	defer func() { _ = sb.Close(context.Background()) }()

	const lines = 500
	var mu sync.Mutex
	var streamed strings.Builder
	calls, stdoutChunks := 0, 0

	res, err := sb.Exec(context.Background(), hyperion.ExecRequest{
		StepID: "coalesce",
		Code:   `for (let i = 0; i < 500; i++) console.log("行号-" + i);`,
	}, func(c hyperion.StreamChunk) {
		mu.Lock()
		calls++
		if c.Stream == "stdout" {
			stdoutChunks++
			streamed.WriteString(c.Text)
		}
		mu.Unlock()
	})
	if err != nil {
		t.Fatalf("Exec returned unexpected error: %v", err)
	}
	if res.ExitCode != 0 || res.TimedOut || res.Truncated {
		t.Fatalf("unexpected ExecResult: %+v", res)
	}

	mu.Lock()
	callsAtReturn, gotChunks, gotText := calls, stdoutChunks, streamed.String()
	mu.Unlock()

	var want strings.Builder
	for i := 0; i < lines; i++ {
		fmt.Fprintf(&want, "行号-%d\n", i)
	}
	if gotText != want.String() {
		t.Fatalf("streamed stdout mismatch: got %d bytes, want %d bytes", len(gotText), want.Len())
	}
	if res.Stdout != gotText {
		t.Fatalf("retained Stdout differs from streamed text")
	}
	if !utf8.ValidString(gotText) {
		t.Fatalf("streamed stdout is not valid UTF-8")
	}
	if gotChunks == 0 {
		t.Fatalf("expected at least one streamed stdout chunk")
	}
	if gotChunks >= lines/5 {
		t.Fatalf("expected coalescing: got %d chunks for %d console.log calls", gotChunks, lines)
	}
	t.Logf("coalesced %d console.log calls into %d streamed chunks", lines, gotChunks)

	// The coalescing window is 16ms; well past it, zero callbacks may fire.
	time.Sleep(150 * time.Millisecond)
	mu.Lock()
	late := calls - callsAtReturn
	mu.Unlock()
	if late != 0 {
		t.Fatalf("got %d onChunk callbacks after Exec returned, want 0", late)
	}
}

func TestCloseIdempotentAndRejectsSubsequentExec(t *testing.T) {
	sb, err := quickjs.NewSandbox(quickjs.Options{})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	if err := sb.Close(context.Background()); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := sb.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	_, err = sb.Exec(context.Background(), hyperion.ExecRequest{Code: `console.log(1);`}, nil)
	if !errors.Is(err, hyperion.ErrSandboxClosed) {
		t.Fatalf("Exec after Close err = %v, want ErrSandboxClosed", err)
	}
}

func TestShortLivedIsolateLatency(t *testing.T) {
	sb, err := quickjs.NewSandbox(quickjs.Options{})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	defer func() { _ = sb.Close(context.Background()) }()

	const runs = 20
	durations := make([]time.Duration, 0, runs)
	for i := 0; i < runs; i++ {
		res, err := sb.Exec(context.Background(), hyperion.ExecRequest{
			Code: `const x = await Promise.resolve(1 + 2); console.log(x);`,
		}, nil)
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("run %d failed: res=%+v err=%v", i, res, err)
		}
		durations = append(durations, res.Duration)
	}
	slices.Sort(durations)
	p50 := durations[len(durations)/2]
	p95 := durations[(len(durations)*95)/100]
	t.Logf("short-lived QuickJS isolate latency over %d runs: min=%v p50=%v p95=%v max=%v",
		runs, durations[0], p50, p95, durations[len(durations)-1])
}

func TestConcurrentExecIsolation(t *testing.T) {
	sb, err := quickjs.NewSandbox(quickjs.Options{})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	defer func() { _ = sb.Close(context.Background()) }()

	const workers = 6
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			label := string(rune('A' + id))
			code := "globalThis.worker = \"" + label + "\"; const v = await Promise.resolve(globalThis.worker); console.log(v);"
			res, execErr := sb.Exec(context.Background(), hyperion.ExecRequest{Code: code}, nil)
			if execErr != nil {
				errCh <- execErr
				return
			}
			if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != label {
				errCh <- errors.New("unexpected output: " + res.Stdout + " / " + res.Stderr)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("concurrent Exec failed: %v", e)
	}
}
