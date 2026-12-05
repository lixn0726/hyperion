# Hyperion Wire Protocol & RPC Client (`hyperion/rpc`)

`hyperion/rpc` defines Hyperion's out-of-process wire protocol (`ProtocolVersion = 1`) for headless frontends, IDE adapters, and multi-language hosts, alongside a first-party Go `rpc.Client` and one-shot `-mode json` writer.

**Core guarantees:**
- **Zero external dependencies**: pure Go stdlib + `hyperion` + `hyperion/model` (plus optional `rpc.NewSDKBackend(*sdk.Runtime)` adapter in `rpc/sdk_backend.go`).
- **Strict LF-only JSONL framing**: one compact UTF-8 JSON object per line terminated by `\n` (`0x0A`), stripping optional preceding `\r` (`0x0D`) and **never** splitting on Unicode `U+2028` / `U+2029`.
- **Stdout exclusivity (`StdoutGuard`)**: duplicates raw fd 1 (`CloseOnExec`) for protocol frames and redirects fd 1 / `os.Stdout` to stderr so stray logs and sandboxed child processes can never corrupt the JSONL stream.
- **Native turn correlation & settlement**: every turn-scoped event carries `turn_id` (`t1`, `t2`, ...); `response(prompt)` is always written strictly before `turn_start`, and every started turn emits **exactly one** `turn_start` and **exactly one** authoritative `turn_end`.
- **Fail-closed approvals**: mutating host capabilities bridge over `approval_request` ↔ `approval_response` with server-side timeouts and automatic fail-closed denial on timeout, cancellation, or client disconnect.

---

## 1. Framing & Stdout Exclusivity

### 1.1 LF-JSONL Wire Framing (`rpc/framing.go`)
- `ProtocolVersion = 1`, `DefaultMaxLineLen = 16 << 20` (16 MiB, configurable).
- `FrameReader.ReadFrame()` reads strictly up to `'\n'`, trims an optional single trailing `'\r'`, and never treats `U+2028`, `U+2029`, or embedded `'\r'` as frame separators. Oversized lines are drained to the next `'\n'` and return `ErrFrameTooLong` while keeping subsequent frames aligned.
- `FrameWriter.WriteJSON(v)` marshals compact single-line JSON + `'\n'` and writes atomically under a mutex.

### 1.2 Stdout Exclusivity (`rpc/stdout_guard_*.go`)
Before constructing the SDK runtime in `-mode rpc` or `-mode json`, callers acquire `StdoutGuard`:
```go
guard, err := rpc.AcquireStdoutGuard()
if err != nil {
    return err
}
defer guard.Close()
// Write protocol frames ONLY to guard.ProtocolWriter().
```
On Unix (`//go:build unix`), `AcquireStdoutGuard()` duplicates fd 1 with `syscall.CloseOnExec` (so Bun/MCP child processes cannot inherit the protocol descriptor) and redirects fd 1 to stderr (`Dup2` on BSD/macOS, `Dup3` on Linux). Non-Unix platforms swap `os.Stdout = os.Stderr`. `Close()` restores stdout idempotently.

### 1.3 Four Flat Top-Level Record Families
Every frame can be dispatched by peeking `{"type": "...", "id": "..."}`:
1. **Command (stdin)**: `{"id":"r1","type":"<cmd>", ...}` (`id` optional string, echoed verbatim).
2. **Response (stdout)**:
   - Success: `{"id":"r1","type":"response","command":"<cmd>","success":true,"data":{...}}`
   - Failure: `{"id":"r1","type":"response","command":"<cmd>","success":false,"error":"...","code":"..."}`
   - Malformed/oversized JSON: `{"type":"response","command":"parse","success":false,"code":"parse_error","error":"..."}`
3. **Event (stdout)**: `{"type":"<event>","ts":"2026-11-29T13:15:00.123Z","turn_id":"t1","turn":1, ...}`
4. **Bidirectional Approval / Dialog**: server emits `approval_request` or `dialog_request` carrying a unique `request_id`; client replies with `approval_response` or `dialog_response` (which receives a normal `response` ack, returning `not_found` for unknown/expired IDs).

---

## 2. Error Codes (`Response.Code`)

| Code | Meaning |
|---|---|
| `parse_error` | Malformed JSON, non-object frame, or frame exceeded `MaxLineLen` |
| `unknown_command` | Unrecognized command `type` |
| `invalid_args` | Missing/invalid parameters, ambiguous lookup, invalid thinking level, or invalid fork boundary |
| `busy` | Operation rejected because a turn or compaction is already in progress |
| `no_active_turn` | `steer` (`preempt: false`) or `follow_up` called while idle |
| `not_found` | Unknown model, session, or expired/unknown approval/dialog `request_id` |
| `unsupported` | Feature or bridge not configured (e.g. `approval_response` with no `ApprovalBridge`, or forking an in-memory session) |
| `closed` | Server, runtime, or session is already closed |
| `internal` | Unexpected backend or internal failure |

---

## 3. Lean Command Set (18 Commands)

| Command (`type`) | Stdin Params | `response.data` on `success: true` |
|---|---|---|
| `get_state` | — | `StateData`: `{protocol_version, session_id, work_dir, trace_dir?, trace_file?, provider, model, reasoning_effort?, read_only, busy, active_turn_id?, turns, steps, messages, pending_steering, pending_follow_up, total_usage, context_window?, sandbox}` |
| `get_messages` | — | `{messages: [{seq, turn, message: model.Message}]}` |
| `list_models` | — | `{models: [{provider, id, display_name?, api, source?, reasoning, thinking_levels?, context_window?}]}` (never includes API keys or headers) |
| `set_model` | `{model, provider?, reasoning_effort?}` (`model` accepts `"provider/id"` or bare `id`) | `{provider, model, reasoning_effort?}` |
| `set_thinking_level` | `{level}` (`""\|"off"\|"minimal"\|"low"\|"medium"\|"high"\|"xhigh"\|"max"`) | `{level}` |
| `prompt` | `{message, blocks?: model.Block[], streaming_behavior?: "reject"\|"steer"\|"follow_up"}` (requires non-empty `message` or `blocks`; default `"reject"`) | `{disposition: "started"\|"queued", turn_id, queue?: "steer"\|"follow_up"}` |
| `steer` | `{message, blocks?: model.Block[], preempt?: bool}` (requires non-empty `message` or `blocks`; default `false`) | `{disposition: "queued"\|"preempted", turn_id, canceled_turn_id?}` |
| `follow_up` | `{message}` | `{disposition: "queued", turn_id}` |
| `clear_queue` | — | `{steering: string[], follow_up: string[]}` |
| `abort` | — | `{aborted: bool, turn_id?}` (cancels active turn or compaction and awaits idle) |
| `compact` | `{instructions?}` | `{performed, kind, first_kept_seq, compartment_id, archived_count, summary, usage}` |
| `list_sessions` | `{work_dir?, all_workspaces?: bool}` | `{sessions: [{session_id, parent_session_id?, provider, model, work_dir, trace_root, turns, steps, first_prompt?, total_usage, updated_at}]}` |
| `new_session` | `{work_dir?, model?, reasoning_effort?, read_only?: bool, approval_for_edits?: bool}` | `StateData` (+ emits `session_changed{reason:"new"}`) |
| `switch_session` | `{session_id, trace_root?, model?, reasoning_effort?, read_only?: bool, approval_for_edits?: bool}` | `StateData` (+ emits `session_changed{reason:"switch"}`) |
| `fork` | `{before_turn?: int, through_seq?: int}` (mutually exclusive; both omitted = clone latest) | `{session_id, parent_session_id, forked_from_seq, forked_from_turn?, state: StateData}` (+ emits `session_changed{reason:"fork"}`) |
| `approval_response` | `{request_id, allow: bool, reason?}` | `{resolved: true}` |
| `dialog_response` | `{request_id, confirmed?: bool, value?: string, canceled?: bool}` | `{resolved: true}` |
| `shutdown` | — | `{ok: true}` (cancels/drains active work, fails pending approvals, closes backend, flushes response, exits `Serve`) |

### Ordering & Concurrency Semantics
- **Prompt ordering**: `Server` reserves the active turn slot and synchronously writes `response(command:"prompt", disposition:"started", turn_id:"tN")` **before** spawning the turn goroutine, so `turn_start(turn_id:"tN")` can never precede `response`.
- **Native steer (`preempt: false`)**: calls `Session.Steer(message)` so Hyperion skips remaining tool calls in the current batch and injects the steer before the next model step inside the **same `turn_id`**. Returns `code: "no_active_turn"` if idle.
- **Server-atomic preemption (`preempt: true`)**: clears stale queues, cancels active turn `t1` and waits for its clean `turn_end{turn_id:"t1", outcome:"canceled", stop_reason:"preempted"}`, then writes `response(command:"steer", disposition:"preempted", turn_id:"t2", canceled_turn_id:"t1")` strictly before starting `t2`. If already idle, starts a fresh turn immediately with `canceled_turn_id` omitted.
- **Out-of-order `id` correlation**: `compact` runs off the stdin loop so `get_state` and `abort` remain immediately responsive and correlate via `id`.

---

## 4. Delta-Only Streaming Events (stdout)

Every turn-scoped event carries `"turn_id":"t<N>"` and `"turn":<N>`. Cumulative partial message snapshots are never emitted on the wire.

| Event (`type`) | Payload Fields |
|---|---|
| `session_header` | **Line 1 of `-mode json` ONLY**: `{ts, protocol_version, trace_version, session_id, provider, model, reasoning_effort?, work_dir, trace_dir?, trace_file?, sandbox}` |
| `turn_start` | `{ts, turn_id, turn, prompt}` |
| `text_delta` | `{ts, turn_id, turn, delta}` |
| `thinking_delta` | `{ts, turn_id, turn, delta}` |
| `tool_start` | `{ts, turn_id, turn, step, call_id, tool_name, input?}` |
| `tool_end` | `{ts, turn_id, turn, step, call_id, tool_name, is_error, output_preview, duration_ms}` |
| `step_start` | `{ts, turn_id, turn, step, call_id?, intent, code, script_path?}` |
| `step_chunk` | `{ts, turn_id, turn, step, call_id?, stream, delta}` |
| `step_end` | `{ts, turn_id, turn, step, call_id?, result?}` |
| `host_call` | `{ts, turn_id, turn, step, call_id?, host_call?}` |
| `steering` | `{ts, turn_id, turn, text}` |
| `follow_up` | `{ts, turn_id, turn, text}` |
| `compaction` | `{ts, turn_id?, turn?, compaction?}` |
| `usage` | `{ts, turn_id, turn, call_usage?, turn_usage, total_usage, context_window?}` |
| `turn_end` | **Single authoritative terminal event per turn**: `{ts, turn_id, turn, outcome: "completed"\|"failed"\|"canceled", stop_reason?, steps, reply?, error?, usage}` |
| `session_changed` | `{ts, reason: "new"\|"switch"\|"fork", session_id, previous_session_id?, work_dir, trace_dir?, trace_file?}` |
| `approval_request` | `{ts, request_id, turn_id?, turn, step, capability, risk, args?, timeout_ms?}` |
| `approval_resolved` | `{ts, request_id, turn_id?, allow, reason?, source: "client"\|"timeout"\|"canceled"\|"disconnected"}` |
| `dialog_request` | `{ts, request_id, turn_id?, kind: "confirm"\|"select"\|"input", title, message?, options?, placeholder?, timeout_ms?}` |
| `notify` | `{ts, level, message, source?}` |

---

## 5. Bidirectional Approval & Dialog Bridges (`rpc/approval_bridge.go`)

Construct `ApprovalBridge` *before* constructing `sdk.Runtime` to break the initialization cycle:
```go
approvalBridge := rpc.NewApprovalBridge(rpc.ApprovalBridgeOptions{
    Timeout: 5 * time.Minute, // 0 defaults to 5m; < 0 disables server timer
})
rt, err := sdk.NewRuntime(ctx, sdk.WithApprover(approvalBridge.Approver()))
srv := rpc.NewServer(rpc.NewSDKBackend(rt), rpc.ServerOptions{
    In:             os.Stdin,
    Out:            guard.ProtocolWriter(),
    ApprovalBridge: approvalBridge,
})
```
- Always **fail-closed** when unbound, timed out, canceled, or when the client disconnects (`FailAll`).
- Emits **exactly one** `approval_resolved` per `approval_request`.
- `DialogBridge` follows the same pending-request table pattern for `Confirm`, `Select`, `Input`, and fire-and-forget `Notify`.

---

## 6. One-Shot JSON Mode (`-mode json`, `rpc/json_mode.go`)

```bash
hyperion -mode json -p "List exported packages in go.mod"
```
`rpc.WriteJSONMode(ctx, sess, opts)`:
1. Writes `SessionHeader` (`type: "session_header"`, `protocol_version: 1`, `trace_version: 2`) as line 1.
2. Streams delta-only wire events for each prompt.
3. Guarantees a terminal `turn_end` even if `RunTurn` fails during preflight or cancellation.
4. Returns `JSONModeResult.ExitCode == 0` iff every prompt ended with `outcome == "completed"` (otherwise `1`).

---

## 7. First-Party Go RPC Client (`rpc/client.go`)

See [`examples/sdk/06-rpc-client/main.go`](../examples/sdk/06-rpc-client/main.go) for a complete runnable example.

```go
client, err := rpc.DialProcess(ctx, rpc.ProcessOptions{
    BinaryPath: "hyperion",
    Args:       []string{"-read-only"},
})
if err != nil {
    return err
}
defer client.Close()

client.SetApprovalHandler(func(ctx context.Context, req rpc.ApprovalRequestEvent) (bool, string) {
    return false, "read-only host denies mutations"
})

endEv, err := client.PromptAndWait(ctx, "Summarize go.mod", func(ev rpc.EventEnvelope) {
    if d, ok := ev.AsTextDelta(); ok {
        fmt.Print(d.Delta)
    }
})
```
- **Race-free `PromptAndWait`**: subscribes before submitting `prompt` and delivers `onEvent` on the caller's goroutine (never inside the reader loop), so callbacks can safely call `client.Steer`, `client.Abort`, or `client.GetState` without deadlocking.
- **Safe defaults**: unset `ApprovalHandler` auto-replies `allow: false` (fail-closed); unset `DialogHandler` auto-replies `canceled: true`.
- **Graceful teardown**: `Client.Close()` sends best-effort `shutdown`, closes stdin EOF, escalates `SIGTERM` -> `SIGKILL` for `DialProcess`, and captures a rolling 16 KiB stderr tail accessible via `client.Stderr()`.

---

## 8. Host / Frontend Integration Mapping (e.g. Ion)

| Host / Frontend Need | Direct `hyperion/rpc` Mapping |
|---|---|
| Turn boundary & terminal outcome | Native `turn_id` on every event + single authoritative `turn_end{turn_id, outcome, stop_reason, error, reply, usage}` |
| Mid-turn steering & preemption | `steer{message}` (native mid-batch skip inside same `turn_id`) or `steer{message, preempt:true}` (atomic server cancel + new `turn_id`, zero client suppression flags) |
| Permission / approval UI | Direct 1:1 `approval_request` ↔ `approval_response` + terminal `approval_resolved` on timeout/cancel/disconnect |
| Revert / branch before user message | Deterministic `fork{before_turn: userMessageIndex + 1}` or `fork{through_seq: seq}` |
| History & model discovery | `get_messages` / `list_models` over RPC (or in-process `sdk.SessionManager.ReadHistory` / `sdk.ModelRuntime.List`) |
| Tool & step timeline folding | `tool_start`/`tool_end` and `step_start`/`step_chunk`/`step_end` share `call_id` for direct item upsert |
