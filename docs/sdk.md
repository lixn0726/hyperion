# Hydrion Go SDK (`hydrion/sdk`)

`hydrion/sdk` is the first-party, zero-dependency Go embedding library for Hydrion. It turns the core code-first harness (`hydrion`) into a clean, composable SDK covering model/auth discovery, retry-wrapped provider clients, layered settings, cache-safe prompt/skill resources, ergonomic custom tools & hooks, managed MCP/HostBridge lifecycles, v2 session tracing & forking, and multi-session runtime transitions.

**Core guarantees:**
- **Pure Go stdlib** (+ `hydrion` and `hydrion/model`; zero third-party `require` dependencies).
- **Library-clean**: zero writes to `os.Stdout`/`os.Stderr`, zero `os.Exit` calls; non-fatal discovery/config issues are surfaced as structured `[]sdk.Diagnostic`.
- **Credential-safe**: `ModelSpec.APIKey` and `ModelSpec.Headers` are tagged `json:"-"`, and `ModelRuntime.List()`, `Find()`, and `ResolvedModel.Spec` always return scrubbed copies.
- **Atomic resource ownership**: halfway failures during MCP connect, `HostBridge` creation, `Sandbox` init, or `NewSession`/`ResumeSession` cleanly roll back already-opened resources in LIFO order.

---

## Quick Start (5-Line Happy Path)

```go
package main

import (
	"context"
	"fmt"
	"log"

	"hydrion/sdk"
)

func main() {
	ctx := context.Background()
	sess, diags, err := sdk.Open(ctx) // auto-discovers model/auth, Bun sandbox, workspace trace, retry
	if err != nil {
		log.Fatal(err)
	}
	defer sess.Close(ctx)
	_ = diags

	res, err := sess.Prompt(ctx, "Summarize go.mod and exported packages", nil)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(res.Reply)
}
```

### Progressive Examples

Run or inspect the progressive walkthrough in `examples/sdk/`:

| Example | Focus |
|---|---|
| [`examples/sdk/01-minimal`](../examples/sdk/01-minimal/main.go) | Zero-config `sdk.Open` + `Prompt` + `Close` |
| [`examples/sdk/02-streaming-and-steer`](../examples/sdk/02-streaming-and-steer/main.go) | Live streaming events, race-free `SubmitPrompt`, `Steer`, `FollowUp`, `Abort` |
| [`examples/sdk/03-custom-tools-and-hooks`](../examples/sdk/03-custom-tools-and-hooks/main.go) | `ToolSpec`, `ToolFunc`, `Hooks`, `Skills`, approval presets |
| [`examples/sdk/04-sessions-and-fork`](../examples/sdk/04-sessions-and-fork/main.go) | `SessionManager` (`InMemory`, `Create`, `ContinueRecent`, `Open`, `Fork`, offline `List`/`ReadHistory`/`Inspect`) |
| [`examples/sdk/05-runtime-full-control`](../examples/sdk/05-runtime-full-control/main.go) | Two-phase `CreateServices` + `NewRuntimeFromServices`, persistent `Runtime.Subscribe` across switches/forks |
| [`examples/sdk/06-rpc-client`](../examples/sdk/06-rpc-client/main.go) | Out-of-process `rpc.DialProcess`, approval handler, `PromptAndWait`, `Fork`, graceful `Close` |

---

## Architecture Layers (Hydrion vs. Pi-SDK)

Hydrion follows the same clean separation of concerns as `pi-coding-agent`'s SDK/RPC architecture while staying idiomatic Go:

| Layer | Package | Responsibility |
|---|---|---|
| **Kernel** | `hydrion`, `hydrion/model` | Dual-loop agent runtime, `Sandbox` seam (Bun / Seatbelt RO), `HostBridge`, stdio `MCPClient`, KV-cache-safe prompts, compaction, v2 trace/fork/replay, SSE model clients & retry middleware. |
| **SDK** | `hydrion/sdk` | High-level embedding API: `Open`, `CreateSession`, `Services`, `Runtime`, `Session`, `ModelRuntime` + Pi/Codex discovery, `SessionManager`, `SettingsStore`, `ResourceLoader`, ergonomic `Tools`/`Hooks`/`Approver` presets, `ManagedBridge`. |
| **Wire / Process Mode** | `hydrion/rpc` | Strict LF-only JSONL protocol over stdin/stdout (`hydrion -mode rpc` & `-mode json`), `StdoutGuard`, approval/dialog bridges, and first-party Go RPC `Client`. |
| **CLI Shell** | `cmd/hydrion` | Flag parsing, terminal REPL/print renderer, TTY approver, delegating runtime & protocol work to `hydrion/sdk` and `hydrion/rpc`. |

---

## Entry Points & Dependency Injection

Pick the entry point that matches your control level:

1. **`sdk.Open(ctx, opts...) (*Session, []Diagnostic, error)`** — shortest path for a single session.
2. **`sdk.CreateSession(ctx, opts...) (*CreateSessionResult, error)`** — returns the `Session`, backing `Services`, `Diagnostics`, and any `ModelFallback` message.
3. **`sdk.CreateServices(ctx, opts...)` + `sdk.CreateSessionFromServices(ctx, svc, opts...)`** — build shared `ModelRuntime`, `SessionManager`, `Settings`, and `Resources` once, then open multiple sessions.
4. **`sdk.NewRuntime(ctx, opts...)` / `sdk.NewRuntimeFromServices(ctx, svc, opts...)`** — manages session transitions (`NewSession`, `SwitchSession`, `Fork`) with persistent `Runtime.Subscribe` event streams and `OnSessionChanged` notifications.

Key defaults in `sdk.Options`:
- `SynthesizeOnMaxSteps` defaults to `true` (pass `sdk.WithSynthesizeOnMaxSteps(false)` for strict `hydrion.ErrMaxStepsReached`).
- `WorkspaceCaps` defaults to `false` (skipping redundant `host.workspace.*` RPCs for `local-bun` unless opted in via `sdk.WithWorkspaceCaps(true)`).
- `ReadOnly` (`sdk.WithReadOnly(true)`) enforces OS-level read-only sandbox views, omits `edit_file`, and filters out all non-`RiskReadOnly` workspace, explicit, and MCP capabilities.

---

## `ModelRuntime` & Local Discovery

`sdk.NewModelRuntime` discovers models without external dependencies:
- **Pi config**: `~/.pi/agent/models.json` (provider/model overrides and merged headers) + `~/.pi/agent/settings.json` (`defaultModel`).
- **Codex config**: `~/.codex/auth.json` (`OPENAI_API_KEY` or `tokens.access_token` + `ChatGPT-Account-Id`) + top-level `~/.codex/config.toml` (`model`, `openai_base_url`).
- **Environment variables**: `ANTHROPIC_API_KEY`, `ANTHROPIC_BASE_URL`, `OPENAI_API_KEY`, `OPENAI_BASE_URL`, `HYDRION_MODEL` (disable via `DisableEnvDiscovery: true` or override via `EnvLookup`).

Resolution capabilities:
- **Zero-config selection**: `PickDefaultLocalModel` prefers Codex GPT models (`codex/gpt-6.2-sol` -> `codex/gpt-*`), then OpenAI-family GPT models excluding `gpt-oss`, then `defaultModel`, then first discovered model.
- **Keyless local OpenAI-compatible servers (e.g. Ollama)**: allowed when `BaseURL` (or `OPENAI_BASE_URL`) is provided on `openai` / `openai-responses`; Anthropic always requires an API key (`ErrAuthRequired`).
- **Resume fallback (`ModelHint`)**: if a resumed session's saved model is unavailable or ambiguous, `Resolve` falls back cleanly and populates `ResolvedModel.FallbackMessage` / `CreateSessionResult.ModelFallback`.
- **Programmatic extension**: `NewInMemoryModelRuntime(specs...)`, `Register(spec)`, `SetRuntimeAPIKey(provider, key)`, and `SetClientFactory(api, fn)` for custom transports or test doubles. Every built client is automatically wrapped with `model.WithRetry` and configured `Middlewares`.

---

## `Session` Runtime Contract

`sdk.Session` provides concurrency-safe turn execution and inspection:

- **Synchronous**: `res, err := sess.Prompt(ctx, text, onEvent)`
- **Race-free async**: `sub, err := sess.SubmitPrompt(ctx, text, behavior, onEvent)`
  - Atomically reserves the active turn slot, `ActiveTurnID`, and cancel handle *before* returning `PromptSubmission{Disposition: DispositionStarted, TurnID, Done}`.
  - Calling `sess.Abort()` immediately after `SubmitPrompt` always cancels the turn and guarantees an authoritative `hydrion.EventTurnEnd` (even if a `BeforeTurn` hook rejects the prompt).
  - When already busy, `StreamingBehavior` selects `StreamingReject` (`hydrion.ErrSessionBusy`), `StreamingSteer` (`DispositionQueued`), or `StreamingFollowUp` (`DispositionQueued`).
- **Queue & control**: `Steer(text)`, `FollowUp(text)`, `ClearQueue() (steering, followUp []string)`, `Abort() bool`, `WaitForIdle(ctx)`.
- **Compaction & mid-session model switching**: `Compact(ctx)`, `CompactWithInstructions(ctx, instructions)`, `SetModel(query)`, `SetModelWithOptions(SetModelRequest{Query, Provider, ReasoningEffort})`, `SetModelClient(...)`, `SetReasoningEffort(level)`.
- **Inspection & subscriptions**: `State() SessionState` (including `ActiveTurnID`), `Messages()`, `PromptSnapshot()`, `EffectiveSessionEnv()`, `Subscribe(fn) func()`, `AddTraceObserver(obs) func()`, `Core() *hydrion.Session`.
- **Teardown**: `Close(ctx)` is idempotent and releases `core.Session` -> `HostBridge` -> `MCPClients` in LIFO order.

---

## `SessionManager` & v2 Trace Forking

`sdk.SessionManager` supports both live and offline session operations over workspace-bucketed (`--<cwd>--`) and legacy flat trace directories:

- **Targets**: `InMemory(workDir)`, `Create(workDir, explicitTraceDir)`, `ContinueRecent(workDir, allWorkspaces)`, `Open(workDir, query, allWorkspaces)`.
- **Offline inspection & replay**: `List`, `Find`, `ReadHistory`, `Inspect`, `PlanReplay` (auto-inherits `workspace-ro` read-only policy unless `ReadOnlyExplicit` overrides it), `Replay`, and `ParseReplayTarget`.
- **v2 Forking (`Fork` / `Runtime.Fork`)**:
  - `BeforeTurn > 0`: copies turns `< BeforeTurn` (`BeforeTurn: 1` produces a valid 0-turn fork preserving session metadata, `ParentSessionID`, `ForkedFromTurn: 0`, and `ForkedFromSeq: 0`).
  - `UpToTurn > 0`: inclusive turn cut (keeps turns `<= UpToTurn`).
  - `UpToSeq > 0`: inclusive sequence cut; rejects boundaries that split an assistant `tool_call`/`tool_result` pair with `hydrion.ErrInvalidForkBoundary`.
  - All zero: clones full history.

---

## Extending Hydrion: Tools, Hooks, Resources, Settings & Approval

- **Custom Tools**: use `sdk.WithTools(sdk.ToolSpec{Name, Description, Parameters, Execute})` or `sdk.ToolFunc(name, desc, params, fn)`. Nil `Parameters` default to a valid JSON object schema.
- **Lifecycle Hooks**: `sdk.WithHooks(name, sdk.Hooks{...})` adapts optional callbacks across `PromptContributor`, `RuntimePreludeContributor`, `TurnLifecycleHook`, `ToolCallInterceptor`, and `Extension`.
- **Cache-Safe Resources**: `sdk.DefaultResourceLoader` loads append system prompts, session env sections, inline `Skills`, `SkillPaths` (single `.md` files or directories with `*.md` / `<subdir>/SKILL.md` + YAML frontmatter), extensions, and MCP configs (`MCPConfigs`, `MCPConfigFile`, `MCPFlagSpecs`). `sdk.NewResourcesExtension` freezes prompt sections at session construction so KV-cache prefixes stay byte-identical.
- **Layered Settings**: `sdk.NewFileSettingsStore(homeDir, workDir)` layers `~/.hydrion/settings.json` beneath `<workDir>/.hydrion/settings.json` (allowing explicit workspace `false` to override global `true`, emitting non-fatal `Diagnostic` warnings on invalid JSON, and saving atomically). `sdk.NewInMemorySettingsStore` provides hermetic test isolation.
- **Approval Presets & Managed Bridge**: `sdk.ApproveAll()`, `sdk.DenyAll(reason)`, `sdk.AllowCapabilities(fullNames...)`, and `sdk.WithApprovalTimeout(d, inner)` compose cleanly with `sdk.WithApprover(...)` and `sdk.WithApprovalForEdits(true)`. `AssembleManagedBridge` connects stdio MCP servers with bounded per-server timeouts (`DefaultMCPConnectTimeout = 15s`), rolls back partial connects, filters `RiskMutating` when `ReadOnly` is true, and closes `HostBridge` + `MCPClients` in LIFO order.

---

## Sentinel Errors & Diagnostics

Check structured sentinel errors with `errors.Is`:
- `sdk.ErrModelNotFound`, `sdk.ErrModelAmbiguous`, `sdk.ErrAuthRequired`, `sdk.ErrProviderInvalid`
- `sdk.ErrSessionNotFound`, `sdk.ErrSessionAmbiguous`
- Plus core sentinels `hydrion.ErrSessionBusy`, `hydrion.ErrSessionClosed`, `hydrion.ErrMaxStepsReached`, `hydrion.ErrInvalidForkBoundary`.

Non-fatal issues (malformed optional `~/.pi/agent/models.json`, unreadable settings/skill files, resumed model fallbacks) are returned in `[]sdk.Diagnostic` (`SeverityWarning` / `SeverityError`) instead of failing startup or printing to stderr.

---

## Out-of-Process / Wire Integration (`hydrion/rpc`)

For non-Go hosts or IDE/editor frontends that integrate with Hydrion as a subprocess rather than embedding `hydrion/sdk` in-process, run `hydrion -mode rpc` (bidirectional LF-delimited JSONL RPC over stdio) or `hydrion -mode json` (non-interactive event stream). Both wire modes are implemented in package `hydrion/rpc` on top of `hydrion/sdk`.
