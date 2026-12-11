# Hyperion 后续优化 TODO

> 来源于 Ion 真实会话接入诊断（`20261130T093759Z_7a9caa283a0f`）与架构复盘。

- [x] **P0（已通过移除 Magpie MCP Hub 接入直接消除）**：移除 `magpie/mcp.go` 及 `magpie.Load` 自动连接 Magpie MCP Hub 逻辑（保留网关模型发现与本地 skills 发现），直接消除 74 个工具 / `31,268` 字符（89%）的冷启动膨胀与套娃 `mcp.magpie.run_code`；后续若通过 `-mcp` / `-mcp-config` 显式挂载大量 stdio MCP，再视需要做 [sdkgen.go](../sdkgen.go) 懒发现瘦身。

- [x] **P1：首字超时（TTFT）拆分与重试状态可见性**（[model/sse.go](../model/sse.go)、[model/middleware.go](../model/middleware.go)、[rpc/protocol.go](../rpc/protocol.go)）
  - **已落地**：`FirstByteTimeout` / `ErrFirstByteTimeout`，并将 `StreamRetry` → `EventModelRetry` → RPC `model_retry` → CLI 状态链路打通。
  - **依据**：同一会话 Turn 2 Step 15 因上游假死撞上 `DefaultStreamIdleTimeout = 120s` 触发 `WithRetry`，总耗时达 `226.64s`（重试时 `cache_read=45,792`、命中率 `99.9%`），期间 Ion GUI 无任何状态提示形同卡死；同时默认 `reasoning_effort=max` 拉高常态延迟。
  - **方案**：拆分首帧超时与流中空闲超时；重试触发时向上透传状态事件供 Ion GUI 展示；Ion 侧常规任务默认不强开 `max` 推理档位。

- [x] **P1：统一权限与执行模式（`readonly` / `request` / `auto` / `turbo`）**（[sdk/options.go](../sdk/options.go)、[rpc/protocol.go](../rpc/protocol.go)、[cmd/hyperion/main.go](../cmd/hyperion/main.go)）
  - **已落地**：`SafetyMode` 四档语义与 OS sandbox 已贯通 core / SDK / RPC / CLI。
  - **现状与痛点**：目前仅拆了布尔开关 `ReadOnly`（`workspace-ro`/`workspace-rw`）与底层 `Approver` 回调，缺少一等执行模式语义；接入 Ion（RPC `ApprovalBridge`）后需要频繁手动逐条点确认，Ion 端也缺乏统一模式切换入口。
  - **方案**：在 `sdk` / `rpc` / CLI 统一收敛为三档无重叠权限模式——**`read-only`**（OS 级工作区硬只读 + 禁用写工具与写 MCP，仅留只读能力）、**`auto`**（主力默认：本地工作区读写、脚本及只读 MCP 自动放行，仅跨边界写 MCP / 高危 Host 能力弹审批）、**`yolo`**（本地与外部写能力全部自动放行 `ApproveAll`）；刻意不设 `ask` 档（避免在 `run_code` 可本地直写的情况下造成假安全感），并支持在 `settings.json`、`new_session` 及运行期动态切换，与 Ion 前端模式选择器对齐。

- [x] **P2：多模态图片块支持**（[model/types.go](../model/types.go)、各 model client、`rpc`）
  - **已落地**：`model.BlockImage` 已贯通 anthropic / openai / openai-responses / trace / SDK / RPC。
  - **依据**：`model.BlockKind` 目前仅支持 `text` / `thinking` / `tool_call` / `tool_result`，接入 Ion GUI 贴截图排查时需补图片输入能力。

- [x] **P2：Trace 碎文件按需瘦身**（[trace.go](../trace.go)、[trace_replay.go](../trace_replay.go)、[sandbox_bun.go](../sandbox_bun.go)）
  - **已落地**：临时脚本执行、从 `trace.jsonl` 按需物化 replay / inspect，以及按阈值落盘 `.out.txt`。
  - **依据**：当前每步 `run_code` 均重复落盘 `steps/NNN_*.ts`（`code` 已完整保存在 `trace.jsonl`）及任意大小的 `steps/NNN_*.out.txt`，长会话目录文件数偏多。
  - **方案**：执行脚本写临时文件用完即删，`-replay` 按需从 `trace.jsonl` 物化；`.out.txt` 仅在输出超过阈值（如 `> 4 KiB` / `> 12 KiB`）时落盘。

- [x] **P2：通用 stdio/HTTP MCP 声明懒发现**（[sdkgen.go](../sdkgen.go)、[mcp_catalog.go](../mcp_catalog.go)、[mcp_http.go](../mcp_http.go)）
  - **已落地**：支持 stdio 与 Streamable HTTP MCP 统一挂载、自动发现 `~/.hyperion/mcp.json` / `<workDir>/.hyperion/mcp.json` 与可选 Magpie Hub 兼容拆分；静态系统前缀仅输出紧凑目录（server + tool 名与 `[ro]` 标记），并在沙箱提供只读 `host.mcp.describe(...)` 按需查询完整描述与 `inputSchema`，压低冷启动 token 并保住 KV Cache。

- [x] **search_history 结构化筛选与 workspace 分流**
  - **已落地**：支持 `event_type` / `path_glob` / `turn_range` 且允许省略 query，并通过两阶段 `summary.json` triage 缩小 workspace 扫描范围。

- [ ] **可选扩展（按需，不进内核）：只读 `ExperienceExtension`**（[extension_hooks.go](../extension_hooks.go)、[sdk/resources.go](../sdk/resources.go)）
  - **方案**：若后续有刚需，做成薄只读插件，按 `git-common-dir` 自动挂载 workspace 对应的 `experience.md` 或在改文件前附带最近 `git log` 的 `Decision:` 提示；经验提炼与维护继续留在外部 Skill，不耦合进内核。
