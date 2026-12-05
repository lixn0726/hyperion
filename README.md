# hyperion

零外部依赖的 Code-First Agent Harness（Go 标准库 + 嵌入式 Go SDK `hyperion/sdk` + LF-JSONL 线协议 `hyperion/rpc` + 可插拔 `Sandbox` + 宿主 Capability Proxy + 多维 Extension 接缝 + 双槽渐进衰减上下文压缩 + 可回放/可分叉 v2 Executable Trace）。

## 核心设计

1. **Code-First 精简静态工具集（`tool_exec.go` / `edit_tool.go` / `search_tool.go` / `search_snippet.go`）**：模型面对确定性的内建工具定义（`run_code` 沙箱脚本执行、`edit_file` 工作区多 hunk 原子精确替换并返回 unified diff 与结构化 `file_edit` 追踪事件、`search_history` 跨已衰减分段、归档消息与 `steps/*.out.txt` 的 BM25 + 短语检索、跨源摘要去重、自适应摘要预算，以及 `TraceDir` 边界内的 `ref` + `start_line`/`end_line` 行段直读——含当前活跃轮次 `> 12 KiB` 截断步骤输出的即时穿透分页与受限路径归一化），只读模式下自动隐藏并拦截 `edit_file`，跨轮次保持 Prompt Cache 前缀稳定。
2. **可插拔 `Sandbox`、只读沙箱隔离与多语言 Runtime Prelude（`sandbox.go` / `sandbox_bun.go` / `runtime_prelude.go`）**：执行环境与宿主能力解耦；`ExecRequest.PreludeCode` 由具体沙箱按原生机制注入（默认 `LocalBunSandbox` 注入 `readSpan(path, startLine?, endLine?)` 按行区间读取助手、`runCmd(command, opts?)` 高保真命令执行助手——非零退出码不抛异常且按 `512 KiB` Head+Tail UTF-8 安全保留输出——与支持单处、单对象 `{ oldText, newText }` 及多 hunk 全有或全无原子替换的 `editFile` 助手并映射至 `--preload`，默认步超时 `120s`、上限 `600s` 并在超时返回附可操作 `timeout_hint`，子进程标准流采用 `512 KiB` UTF-8 安全保留上限，关闭后拦截返回 `ErrSandboxClosed`）；支持 `Config.ReadOnly` 与 `NewLocalBunSandboxWithOptions(LocalBunOptions{ReadOnly: true})`（`workspace-ro` 自动裁剪 `editFile` 并在 macOS 下经 `sandbox-exec` 强制拦截工作区写入），以及 `RuntimePreludeContributor` 与 `WithCloseHooks` 扩展点。
3. **Extension 能力接缝与双槽渐进衰减上下文管理（`extension.go` / `extension_hooks.go` / `compaction.go` / `context_projection.go` / `context_wire.go` / `decay.go`）**：`Session.messages` 保留带单调 `Seq` 的只读历史事实（含跨工具轮与 `ResumeSession` 原样保留的 `BlockThinking` 推理块，不泄漏至最终回复/stdout 且在摘要转录与归档检索中自动跳过），扩展按注册序确定性执行；内建 `ContextManager` 采用 `m[0]` 双独立缓存断点文本块（首块固定 `<session_env>` 保前缀缓存命中 + 次块 `<context_checkpoint>` 衰减基线）+ `m[1]` 增量 `P1` 分段的双槽投影（`PassSteadyHit` / `PassSoftDelta` / `PassHardFold`），配合零分配二分预算压力求解器（`SolveBudgetPressure`）将不可变 `Compartment`（含 `duration_ms` / `model` / `reasoning_effort` 遥测字段）在 `P1..P5` 间连续衰减；支持独立 Historian 模型路由（默认将继承自会话的 `max`/`xhigh`/`high` 推理强度收敛至 `low`，显式配置原样透传）、可选自定义摘要指令 `CompactWithInstructions`、增量缓存 `TraceSearchCache`、零 LLM 硬折叠与交互式 `/compact`（`cmd/hyperion/compact.go`）。
4. **Capability Proxy、懒加载 MCP 与权限审批（`bridge.go` / `workspace_caps.go` / `sdkgen.go` / `mcp_catalog.go` / `mcp_client.go` / `mcp_transport.go` / `mcp_http.go`）**：外部 stdio 与 Streamable HTTP MCP 服务（支持分页 `tools/list`、`Mcp-Session-Id` 会话维护、`text/event-stream` SSE 响应、自定义 `cwd`、以及对 Magpie `/mcp/magpie/hub` 的 `<server>__<tool>` 自动拆组与套娃过滤）和工作区能力经 `globalThis.host` 暴露给沙箱；系统提示词对 MCP 工具仅渲染精简懒加载目录，沙箱内按需调用只读 `host.mcp.describe(...)` 查询完整描述与 `inputSchema` 后直调 `host.mcp.<server>.<tool>(args)`，压低冷启动膨胀并保住 KV Cache；密钥严格留在宿主进程，写操作支持人工审批。
5. **v2 Executable Trace 单一真相源、可分叉历史与独立回放（`trace.go` / `trace_fork.go` / `trace_workspace.go` / `trace_replay.go` / `trace_loader.go` / `trace_format.go` / `trace_index.go` / `inspect.go` / `inspect_reconstruct.go`）**：默认按工作区分桶落盘至 `~/.hyperion/traces/--<cwd>--/<session_id>/`，原子持久化 `prompt.json`、`summary.json`、`session_start` 基线 `git_head`、写模式步级 `changed_files` 变更清单、结构化 `file_edit` 变更记录、`Compartment` 遥测元数据、惰性物化的幂等运行时预加载 `steps/_prelude.ts`、自动带 `import "./_prelude.ts"` 可直接裸跑 `bun run` 的 `steps/NNN_*.ts`、最高 `512 KiB` UTF-8 安全脱敏输出 `steps/NNN_*.out.txt`（在线工具回传采用 `12 KiB` Head `9 KiB` + Tail `3 KiB` 截断，附相对路径 `steps/*.out.txt` 与内联 `search_history(ref=...)` 分页提示）及 `version: 2` 的 `trace.jsonl`；支持 `ForkTrace`（`BeforeTurn` / `UpToTurn` / `UpToSeq` 边界校验与产物受限拷贝）、`ReplayTrace` / `ReplayTraceWithOptions` 与 `hyperion -replay <session> [step]`（支持 `-cwd` 覆盖回放工作目录，且自动继承原会话 `workspace-ro` 只读属性）、O(1) 尾部快速校验与崩溃恢复、`TraceObserver` 锁外实时扇出，以及经 `EvalSymlinks` 严格路径禁锢的 `-inspect` / `-inspect-full` 请求重建。
6. **嵌入式 Go SDK（`hyperion/sdk`）与出进程线协议（`hyperion/rpc`）**：
   - **`hyperion/sdk`**：零外部依赖、零 stdout/stderr 噪音的高层 Go SDK（`sdk.Open` / `CreateSession` / `CreateServices` / `NewRuntime`），提供 Pi/Codex 本机模型与凭证发现（`ModelRuntime`，API Key / Headers 严格 `json:"-"`）、分层配置（`SettingsStore`）、Prompt Cache 安全的技能与资源加载（`ResourceLoader`）、简洁的工具/钩子/审批预设（`ToolSpec` / `Hooks` / `AllowCapabilities` / `WithApprovalTimeout`）、原子回滚的 `ManagedBridge`、无竞态 `SubmitPrompt`，以及跨 `NewSession`/`SwitchSession`/`Fork` 持续有效的 `Runtime.Subscribe`。
   - **`hyperion/rpc`**：纯标准库严格 LF-JSONL 线协议（`ProtocolVersion = 1`，绝不按 `U+2028`/`U+2029` 切分）、Unix `StdoutGuard`（`dup` + `CloseOnExec` 独占协议输出并将 fd 1 重定向至 stderr）、18 条精简 RPC 命令、原生 `turn_id` 与单次权威 `turn_end` 结算、服务端原子 `steer{preempt:true}` 抢占、Fail-Closed 双向 `approval_request`/`dialog_request` 桥接、一次性 `-mode json`（`WriteJSONMode`），以及一等 Go `rpc.Client`（`DialProcess` + 无竞态 `PromptAndWait`）。

## 开发指南与观测沉淀

- [Hyperion Go SDK 使用指南（`hyperion/sdk`）](docs/sdk.md)
- [Hyperion 线协议与 RPC 客户端规范（`hyperion/rpc` / `-mode rpc` / `-mode json`）](docs/rpc.md)
- [渐进式 Go SDK & RPC 示例集合（`examples/sdk/`）](examples/sdk/)
- [2026-11-24 Code-Only 实测观测报告](docs/code-observation-report-2026-11-24.md)
- [Harness 设计演进日志（踩坑 / 否决 / 采纳清单）](docs/harness-design-journal.md)
- [2026-11-27 Outcome Engineering 调研报告（概念考证 × hyperion 架构对照 × 优先级建议）](docs/outcome-engineering-research-2026-11-27.md)
- [2026-11-27 Magic Context 源码设计调研（pi/magic-context × hyperion 借鉴评估）](docs/magic-context-design-research-2026-11-27.md)
- [2026-11-27 Extension 系统评审记录](docs/extension-system-review-2026-11-27.md)

## 目录结构

```text
hyperion/
├── go.mod                      # module hyperion（仅依赖 Go 标准库）
├── sdk/                        # 嵌入式 Go SDK（hyperion/sdk，零外部依赖）
│   ├── sdk.go                  # Open / CreateSession / CreateSessionFromServices（原子资源回滚）
│   ├── options.go              # Options / With* 选项构造器
│   ├── services.go             # Services / CreateServices 两阶段依赖装配与非致命 Diagnostics
│   ├── runtime.go              # Runtime（NewSession / SwitchSession / Fork 与跨切换持久化 Subscribe）
│   ├── session.go              # Session（Prompt / 无竞态 SubmitPrompt / Steer / FollowUp / Compact / SetModel）
│   ├── model_runtime.go        # ModelRuntime、模型解析/回退、凭据校验与 WithRetry 客户端工厂
│   ├── local_discovery.go      # 零依赖 Pi（~/.pi/agent/models.json）与 Codex（~/.codex/）发现
│   ├── session_manager.go      # SessionManager（Create / Open / Fork / List / ReadHistory / Inspect / Replay）
│   ├── settings.go             # 分层 SettingsStore（~/.hyperion/settings.json + <workDir>/.hyperion/settings.json）
│   ├── resources.go            # ResourceLoader、SkillDoc 与 Prompt Cache 安全扩展桥接
│   ├── extensions.go           # ToolSpec / ToolFunc / Hooks 与 Approver 预设（ApproveAll / AllowCapabilities 等）
│   ├── bridge_wiring.go        # ManagedBridge（有界超时 MCP 连接、只读过滤与 LIFO 回收）
│   └── errors.go               # 结构化哨兵错误与 Diagnostic 定义
├── rpc/                        # LF-JSONL 线协议、RPC 服务端、JSON 模式与 Go 客户端（hyperion/rpc）
│   ├── framing.go              # ProtocolVersion=1、严格 LF-only FrameReader（不切 U+2028/U+2029）与 FrameWriter
│   ├── stdout_guard_*.go       # StdoutGuard（Unix dup+CloseOnExec 独占协议 stdout 并重定向 fd 1 至 stderr）
│   ├── protocol.go             # 9 种错误码、18 条命令/事件线结构、EventEnvelope 与 EncodeHyperionEvent
│   ├── backend.go              # 窄接口 JSONSession / SessionBackend / RuntimeBackend 与脱敏线 DTO
│   ├── sdk_backend.go          # NewSDKBackend(*sdk.Runtime) 适配器
│   ├── approval_bridge.go      # Fail-Closed ApprovalBridge 与无头 DialogBridge
│   ├── server.go               # Server（18 命令分发、response-before-turn_start 排序、原子 steer 抢占与优雅排水）
│   ├── json_mode.go            # WriteJSONMode（-mode json：session_header + 增量事件 + 终态 turn_end）
│   └── client.go               # 一等 Go RPC Client（DialProcess / NewClient / Subscribe / 无竞态 PromptAndWait）
├── cmd/hyperion/                # 瘦 CLI / REPL / 模式壳层（基于 hyperion/sdk 与 hyperion/rpc）
│   ├── main.go                 # 参数解析（含 -mode repl|print|json|rpc / -read-only / -replay / -workspace-caps）
│   ├── repl.go                 # 交互式 REPL、表驱动斜杠命令分发与流式事件渲染
│   ├── compact.go              # /compact 手动上下文压缩命令与终端回显
│   ├── inspect.go              # -inspect / -inspect-full 会话审计渲染器（含 BlockThinking / file_edit / Compartment 遥测）
│   ├── replay.go               # -replay 离线步骤回放命令（委托 sdk.SessionManager）
│   ├── sessions.go             # -list-sessions / -continue / -resume 会话列表与渲染
│   ├── models.go               # -list-models 脱敏本机模型列表渲染（委托 sdk.DiscoverLocalModels）
│   └── approval.go             # 终端交互式写操作审批器
├── examples/sdk/               # 渐进式可运行 Go 示例（01-minimal ~ 06-rpc-client）
├── docs/                       # SDK 指南（sdk.md）、RPC 规范（rpc.md）与架构设计沉淀
├── internal/scrub/
│   └── scrub.go                # 子进程环境变量白名单清洗、内建与自定义正则密钥脱敏
├── model/
│   ├── types.go                # Client 接口、Request / Response / BlockThinking / StreamThinkingDelta / Usage 模型契约
│   ├── sse.go                  # SSE 帧解析器、非注释帧空闲看门狗（DefaultStreamIdleTimeout = 120s）与 HTTPStatusError
│   ├── middleware.go           # Middleware / WrapClient 与零流式泄漏 WithRetry 重试装饰器
│   ├── anthropic.go            # Anthropic Messages SSE 客户端（thinking/redacted_thinking、自动 Prompt Cache 断点与 StreamIdleTimeout）
│   ├── openai.go               # OpenAI Chat Completions SSE 客户端（reasoning_content 双向透传与 StreamIdleTimeout）
│   └── openai_responses.go     # OpenAI Responses SSE 客户端（reasoning 事件解码与 StreamIdleTimeout）
├── session.go                  # Session 构造、Config.ReadOnly / SynthesizeOnMaxSteps / OnClose、ResumeSession 水合与并发安全 Stats
├── loop.go                     # Session.RunTurn 双层循环、EventTurnStart/End、TurnID/Outcome、SynthesizeOnMaxSteps 与消息快照修剪
├── tool_exec.go                # 内建/扩展工具分发、EventToolStart/End、只读模式 edit_file 拦截、file_edit 追踪与 1:1 tool_result 补全
├── edit_tool.go                # edit_file 多 hunk 原子精确替换与工作区边界校验
├── diff.go                     # 有界线性回退 Myers 差分与紧凑 unified diff 生成
├── search_tool.go              # search_history BM25 + 短语检索、候选打分排序与 TraceSearchCache
├── search_snippet.go           # O(L) 滑窗摘录、自适应摘要预算、跨源去重与受限 ref 行段直读（含活跃轮 >12 KiB 截断穿透）
├── extension.go                # 核心 Extension / ToolExecutor 契约、OutboundCall 与 ExtensionRegistry
├── extension_hooks.go          # 可选扩展能力接缝（Prompt / RuntimePrelude / Turn / ToolCall 钩子）
├── compaction.go               # ContextManager 双槽压缩编排、CompactWithInstructions、Historian 路由与持久化
├── context_projection.go       # 纯函数水位判定、BlockThinking 令牌估算、归档候选过滤与外发消息投影入口
├── context_wire.go             # m[0] 双块缓存断点（<session_env> + <context_checkpoint>）、陈旧输出冻结与摘要转录（跳过思维块）
├── decay.go                    # Compartment 多分辨率 P1..P5（含 duration_ms/model/reasoning_effort）、零分配预算压力求解与衰减渲染
├── turn_queue.go               # 并发安全的 mid-turn Steer、FollowUp 与 ClearQueue 队列
├── scrub.go                    # 导出脱敏包装（RegisterScrubPattern / ScrubText / ScrubChildEnv）
├── sandbox.go                  # Sandbox 契约、FilesystemWorkspaceRW/RO 与 WithCloseHooks 关闭扩展点
├── sandbox_bun.go              # LocalBunSandbox 实现（512 KiB UTF-8 安全流保留上限与 macOS sandbox-exec 写保护）
├── runtime_prelude.go          # BuildRuntimePrelude 与内建沙箱辅助函数（readSpan / runCmd / 单对象与多 hunk editFile 及只读自动裁剪）
├── bridge.go                   # HostBridge 本地回环 RPC、单步令牌、动态能力注册与中间件链
├── workspace_caps.go           # WorkspaceCapabilities 与防符号链接逃逸的工作区路径约束
├── sdkgen.go                   # 自动生成 TypeScript declare const host 与预加载代理脚本
├── mcp_catalog.go              # MCP 懒加载精简目录格式化与只读 host.mcp.describe(...) 查询
├── mcp_client.go               # 统一 stdio/HTTP MCPServerConfig 解析、Magpie Hub 兼容拆组与分页 tools/list
├── mcp_transport.go            # 标准库 stdio JSON-RPC 2.0 帧传输、并发请求复用与子进程回收
├── mcp_http.go                 # Streamable HTTP MCP 传输（JSON / SSE、Mcp-Session-Id 与 DELETE 关闭）
├── prompt.go                   # Cache-Safe 静态 BuildSystemPrompt（感知只读、globalThis 预加载、构建批次纪律与 12 KiB 截断边界）与 BuildSessionEnvBlock
├── trace.go                    # TraceWriter v2 惰性落盘（含 file_edit / Compartment 遥测）、SetPreludeCode 绑定与 TraceObserver 锁外扇出
├── trace_fork.go               # ForkTrace v2 会话分叉（BeforeTurn / UpToTurn / UpToSeq 边界校验与受限产物拷贝）
├── trace_workspace.go          # 纯 Go Git HEAD 基线锚点探测（支持 worktree/packed-refs）与写模式步级 changed_files 快照比对
├── trace_replay.go             # steps/_prelude.ts 幂等预加载物化与 ReplayTrace / ReplayTraceWithOptions 离线步骤回放
├── trace_loader.go             # LoadTrace、O(1) 尾部快速校验 sanitizeTraceTail 与 v2 历史重建
├── trace_format.go             # JSONL 事件结构（含 file_edit）、redacted 思维块免脱敏保护与 12 KiB Head+Tail 截断 FormatToolResult
├── trace_index.go              # 工作区分桶映射、原子 summary.json 写入与会话索引检索
├── inspect.go                  # InspectTrace、PromptSnapshot / LLMCallSnapshot / FileEditRecord 与时间线解码
└── inspect_reconstruct.go      # 外发 LLM 请求完整重建与 EvalSymlinks 严格禁锢的产物读取
```

## Extension Points & Pluggability（扩展接缝参考）

### 1. Session & Extension Capabilities（`extension.go` / `extension_hooks.go` / `session.go` / `loop.go`）

核心 `Extension` 保持最小签名，可选能力接口由 `ExtensionRegistry` 按注册序在锁外确定性调度（可通过 `Config.Extensions` 静态传入，或经 `(*Session).Extensions().Register` / `Unregister` 动态挂载）：

- **`Extension`**：`Name() string`、`Tools() []model.ToolDef`、`BeforeModelCall(ctx context.Context, call *OutboundCall) error`、`AfterModelCall(ctx context.Context, resp model.Response, observedAt time.Time) error`、`Close(ctx context.Context) error`（`Session.Close` 按 LIFO 逆序回收）。
- **`ToolExecutor`**：`ExecuteTool(ctx context.Context, call model.Block) (model.Block, error)` —— 执行 `Extension.Tools()` 声明的自定义工具，输出自动归一化并脱敏。
- **`PromptContributor`**：`SystemPromptSection() string` 与 `SessionEnvSection(workDir string) string` —— 分别向静态系统前缀（`BuildSystemPromptWithSections`）与首轮 `<session_env>`（`BuildSessionEnvBlockWithSections`，位于 `</session_env>` 之前）注入确定性段落，不破坏跨轮次及 `ResumeSession` 的 Prompt Cache 命中。
- **`RuntimePreludeContributor`**：`RuntimePrelude(language string) (code string, typeDecls string)` —— 按沙箱语言向 `BuildRuntimePrelude` 注入沙箱内辅助代码及类型声明（同步写入 `PromptSnapshot.RuntimeDecls`、系统提示词与 `steps/_prelude.ts`）。
- **`TurnLifecycleHook`**：`BeforeTurn(ctx context.Context, turn int, prompt *string) error`（在记录用户消息前展开斜杠宏或拒绝非法输入，自动校验改写后非空并保护首轮 `<session_env>` 注入）与 `AfterTurn(ctx context.Context, res TurnResult, turnErr error)`（每轮退出时触发一次）。
- **`ToolCallInterceptor`**：`BeforeToolCall(ctx context.Context, turn, step int, call *model.Block) (*model.Block, error)`（统一拦截内建 `run_code` / `edit_file` / `search_history` 与扩展工具；返回非 `nil` `*model.Block` 直接短路执行，返回 `error` 在 `ctx.Err() != nil` 时中止批次否则转为 `IsError: true` 的 `BlockToolResult`，严格维持 1:1 `tool_call <-> tool_result` 配对）与 `AfterToolCall(ctx context.Context, turn, step int, call model.Block, result *model.Block)`。
- **步数上限优雅收尾（`Config.SynthesizeOnMaxSteps`）**：CLI 与 `hyperion/sdk` 默认开启、核心 `hyperion.Session` 默认 `false`（保持既有 `ErrMaxStepsReached` 契约）；开启后当单轮工具循环耗尽 `Config.MaxSteps` 时，自动追加一次不挂载工具（`Tools: nil`）的综合收尾请求并返回 `StopReason = "max_steps_synthesized"`，同时保持后续多轮续聊与 `ResumeSession` 的消息配对完整。
- **实时事件流与并发安全状态读取**：`Config.EventSinks`（`[]func(Event)`）与 `(*Session).AddEventSink(sink func(Event)) func()` 支持多路订阅及回调内安全重入退订；`(*Session).Stats() SessionStats`（及 `TotalUsage` / `TurnCount` / `StepCount` / `MessageCount` / `PromptSnapshot`）在 `RunTurn` 运行期间可跨 goroutine 无竞态轮询。

### 2. Context & Compaction（`compaction.go` / `context_projection.go` / `context_wire.go` / `decay.go`）

`Config.Context`（`ContextPolicy`）提供零破坏性的压缩路由与度量扩展字段：

- **独立 Historian 摘要模型路由与分段遥测**：`ContextPolicy.SummaryClient`（`model.Client`）、`ContextPolicy.SummaryModel`（`string`）、`ContextPolicy.SummaryReasoningEffort`（`string`）可将分段摘要卸载至轻量/低延迟模型，不污染主会话模型与推理强度；未显式指定摘要模型与推理强度时，自动将主会话的 `max`/`xhigh`/`high` 收敛为 `low` 以降低 `/compact` 延迟与推理开销（显式设置 `SummaryReasoningEffort` 则原样采用），并将实际 `duration_ms`、`model`、`reasoning_effort` 持久化至 `Compartment` 供 `trace.jsonl` 与 `-inspect` 直接审计。
- **自定义分词与分段观测**：`ContextPolicy.TokenEstimator`（`func(text string) int64`）替换默认字节估算并接入水位判定与预算求解（计入未压缩 `BlockThinking` 长度）；`ContextPolicy.CompartmentObserver`（`func(Compartment)`）在每次生成不可变 `Compartment` 时接收深拷贝通知。

### 3. Trace, Standalone Replay & Observability（`trace.go` / `trace_replay.go`）

- **独立可执行 `steps/_prelude.ts` 与 `ReplayTrace`**：`(*TraceWriter).SetPreludeCode` 将会话运行时预加载惰性落盘为幂等 `steps/_prelude.ts`（在线 `--preload` 已挂载 `readSpan` / `host` 时自动跳过重复初始化以保护单步令牌），并在 `steps/NNN_*.ts` 头部注入 `import "./_prelude.ts"`，使单步脚本可直接裸跑 `bun run`；`ReplayTrace` / `ReplayTraceWithOptions(ctx, sb, traceRoot, sessionID, stepNum, ReplayOptions{WorkDir})` 与 CLI `hyperion -replay <session> [step]` 支持全会话或单步离线重放、`-cwd` 覆盖回放目录，以及自动继承原会话 `workspace-ro` 只读沙箱属性。
- **`file_edit` 结构化审计与 `TraceObserver` 实时订阅**：一等 `edit_file` 工具成功落盘后自动追加 `file_edit`（`FileEditRecord`：`path` / `edits_applied` / `bytes_written` / `tool_use_id`）至 `trace.jsonl` 并由 `LoadTrace` / `InspectTrace` 解码展示；`type TraceObserver func(TraceObservation)` 配合 `(*TraceWriter).AddObserver(obs TraceObserver) (unsubscribe func())`，每当 `trace.jsonl` 追加事件时在 `TraceWriter` 内部锁外推送带独立拷贝 `RawJSON` 的 `TraceObservation`，便于对接 WebSocket、OpenTelemetry 或外部存储而无死锁风险。

### 4. HostBridge, MCP & Sandbox（`bridge.go` / `mcp_client.go` / `sandbox.go` / `sandbox_bun.go`）

- **`HostBridge` 动态能力与中间件**：`(*HostBridge).RegisterCapability(capDef Capability) error` 支持运行期动态挂载宿主能力（深拷贝 `InputSchema`）；`type CapabilityMiddleware func(ctx context.Context, meta ApprovalRequest, next func(context.Context, json.RawMessage) (any, error)) (any, error)` 与 `(*HostBridge).UseMiddleware(mw CapabilityMiddleware)` 在锁外包裹授权后的能力执行链。
- **MCP 配置扩展**：`MCPServerConfig` 统一支持 `stdio`（`Dir`/`cwd` 指定子进程工作目录）与 Streamable HTTP（`URL`、`Headers`），SDK 自动非致命发现 `~/.hyperion/mcp.json` 与 `<workDir>/.hyperion/mcp.json`（可通过 `-no-mcp` / `WithDisableMCP(true)` 关闭），`cmd/hyperion` 与 `cmd/hyperion-tui` 均支持 `-mcp`、`-mcp-config`、`-no-mcp` 与 `/mcp`，且 `magpie` 集成改为可选兼容（网关不可达时 TUI 自动降级为独立模式）。
- **只读会话与自定义 `Sandbox`**：设置 `Config.ReadOnly: true` 或使用 `NewLocalBunSandboxWithOptions(LocalBunOptions{ReadOnly: true})`（`FilesystemWorkspaceRO` / `"workspace-ro"`）可一键开启只读会话——自动隐藏并拒绝 `edit_file`、裁剪运行时 `editFile` 助手，并在 macOS 下以 `sandbox-exec` 强制拒绝工作区写入（保留工作区内嵌 `-trace-dir` 落盘权限）；`LocalBunSandbox` 对子进程 `stdout`/`stderr` 提供 `512 KiB` UTF-8 安全保留上限（离线 `.out.txt` 完整落盘，在线模型上下文按 `12 KiB` 截断并支持当前轮 `search_history(ref="steps/...")` 行段分页直读）；实现 `Sandbox` 接口即可替换为容器或远端执行器，并通过 `Config.OnSandboxClose` / `WithCloseHooks` 绑定回收逻辑。

### 5. Model Transport & Secret Scrubbing（`model/middleware.go` / `model/sse.go` / `internal/scrub/scrub.go`）

- **跨厂商思维链保真（`model.BlockThinking` / `model.StreamThinkingDelta`）**：OpenAI Chat Completions（`reasoning_content` / `reasoning`）、Anthropic Messages（带签名 `thinking` 与不透明 `redacted_thinking`）及 OpenAI Responses 统一归一化至 `BlockThinking`（含 `Signature` / `Redacted`）；未压缩工具调用轮次与 `ResumeSession` 原样回传以保留交错推理与 KV Cache 前缀，流式 `EventThinkingDelta` 与 `TurnResult.Reply` 严格隔离不污染 `-p` 标准输出，落盘脱敏跳过 `Redacted: true` 不透明密文负载。
- **非注释 SSE 空闲看门狗（`StreamIdleTimeout`）**：`AnthropicClient`、`OpenAIClient` 与 `OpenAIResponsesClient` 均内置 `StreamIdleTimeout`（`0` 默认启用 `model.DefaultStreamIdleTimeout = 120s`，`< 0` 显式禁用），仅在收到实际 `event:` / `data:` 帧时刷新计时器而忽略 `: keepalive` 注释心跳；僵尸流超时后主动关闭响应体并返回可解包 `model.ErrStreamIdleTimeout` 的传输错误。
- **`model.Client` 装饰器链与安全重试**：`model.Middleware`（`func(Client) Client`）与 `model.WrapClient(base Client, middlewares ...Middleware) Client` 组合横切逻辑；`model.WithRetry(policy model.RetryPolicy) model.Middleware` 识别 `*model.HTTPStatusError`（含 `StatusCode` 与解析后的 `RetryAfter`）及首增量前的连接/空闲超时错误，**仅在尚未向外发射任何 `StreamEvent` 增量时**执行退避重试，流中卡死则直接安全中止以杜绝重复拼接。
- **自定义脱敏规则**：`hyperion.RegisterScrubPattern(re *regexp.Regexp, replacement string)`（并发安全，底层委托 `internal/scrub`）可在内建凭证规则（Bearer、`sk-ant-`、`sk-`、`gh*`、`hbr_`、`AIza`、`xox[baprs]-` 等）之上追加团队私有密钥脱敏模式，全局生效于工具结果、审批线帧与落盘 Trace。

## 快速开始

```bash
cd ~/FelixProjects/hyperion

# 1. 查看本机自动发现的模型（读取 ~/.pi/agent/models.json 与 ~/.codex/）
go run ./cmd/hyperion -list-models

# 2. 交互式 REPL（实时显示每步生成的源码与输出，支持 /compact、/prompt、/inspect [full]、/usage、/sessions、/quit）
go run ./cmd/hyperion

# 3. 单次执行与只读沙箱模式（local-bun 默认跳过冗余 host.workspace.*，可用 -workspace-caps 按需挂载；-read-only 启用只读会话与 OS 级写保护）
go run ./cmd/hyperion -p "读取当前目录的 go.mod 并统计所有 .go 文件行数"
go run ./cmd/hyperion -read-only -p "只读审计当前仓库的模块职责与锁顺序，不要修改任何文件"

# 4. 跨重启续聊、历史审计与离线步骤回放
go run ./cmd/hyperion -list-sessions
go run ./cmd/hyperion -continue
go run ./cmd/hyperion -inspect latest
go run ./cmd/hyperion -inspect latest -inspect-full
go run ./cmd/hyperion -replay latest
go run ./cmd/hyperion -read-only -replay latest 1
# 可写会话的回放会重放写入副作用，需显式 -replay-writes 选择加入（与 -read-only 互斥，否则报错）
go run ./cmd/hyperion -replay-writes -replay latest 1

# 5. 挂载外部 stdio MCP Server（或通过 -mcp-config 指定 mcpServers JSON）
go run ./cmd/hyperion -mcp 'fs=npx -y @modelcontextprotocol/server-filesystem .'

# 6. 非交互 JSON 事件流（-mode json）与双向 LF-JSONL RPC 模式（-mode rpc）
go run ./cmd/hyperion -mode json -read-only -p "列出 go.mod 与主要包结构"
go run ./cmd/hyperion -mode rpc -read-only

# 7. 运行渐进式 Go SDK & RPC 示例（详见 docs/sdk.md 与 docs/rpc.md）
go run ./examples/sdk/01-minimal
go run ./examples/sdk/06-rpc-client -bin ./hyperion
```

### Go SDK 极简嵌入（5 行 Happy Path）

```go
sess, diags, err := sdk.Open(ctx) // 自动发现本机模型/凭证、Bun 沙箱、工作区 Trace 与重试中间件
if err != nil {
	return err
}
defer sess.Close(ctx)
_ = diags
res, err := sess.Prompt(ctx, "总结 go.mod 和核心包职责", nil)
```

更多用法与完整契约请参阅 [docs/sdk.md](docs/sdk.md)、[docs/rpc.md](docs/rpc.md) 及 [examples/sdk/](examples/sdk/)。
