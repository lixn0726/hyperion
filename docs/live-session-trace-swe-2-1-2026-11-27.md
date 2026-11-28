# Hydrion 真实会话 Trace 与 `m[0] / m[1]` 消息构造实录（Pi `swe-2-1`）

> **采集时间**：2026-11-27  
> **模型配置**：Pi 本地模型配置（`~/.pi/agent/models.json`）→ `magpie/devin/swe-2-1`（`openai-completions`）  
> **任务类型**：3 轮纯只读代码审查（`hydrion` 核心循环、扩展注册表、`m[0]/m[1]` 压缩器、原子 `edit_file`）  
> **只读校验**：运行前后全仓 `.go` 源码 SHA-256 逐文件比对 **100% 未改动（0 字节变更）**  
> **真实落盘目录**：`/Users/felix/.hydrion/traces/--Users-felix-FelixProjects-hydrion--/20261127T092349Z_38b661/`

---

## 一、会话演进全时间线与真实缓存命中数据

本次会话在同一条连续 Trace（`20261127T092349Z_38b661`）中完整跑通了 **4 个上下文演进阶段**：

1. **阶段 A（Turn 1，`call_001` ～ `call_007`）**：未压缩原生对话态。首条消息注入 `<session_env>`，模型连续发起 6 次只读 `run_code` 读取 `loop.go`、`session.go`、`extension.go`、`tool_exec.go`，输入从 `1,310` 增长至 `17,299` tokens。
2. **阶段 B（手动 `/compact` → `PassHardFold`，`seq=15`）**：将 Turn 1 的 14 条原始消息（`seq=1..14`）折叠进冰封基线槽 **`m[0]`**（`first_kept_seq = 15`），并把 `<session_env>` 原样钉在 `m[0]` 顶部。
3. **阶段 C（Turn 2，`call_008` ～ `call_013`）**：带着 `m[0]` 基线继续审查 `compaction.go` 与 `edit_tool.go`（5 次只读 `run_code`）。首包输入从 `17,299` 骤降至 **`3,201` tokens**，且在 `call_013` 触发服务端真实前缀缓存命中：**`cache_read_tokens = 16,896`（缓存命中率 `96.2%`！）**。
4. **阶段 D（Turn 3 续聊自动触发 `PassSoftDelta`，`call_014`）**：越过 `75%` 软水位但未达硬水位且缓存未过期——**`m[0]`（`9,215` 字节）与 `call_008..call_013` 保持逐字节 100% 一致**，新滑出的 Turn 2 前半截被独立总结进增量槽 **`m[1]`（`<context_delta>`）**，同时滑出最近 1 步窗口的大体积 `run_code` 输出被顺风车归档为 `steps/010_edit-tool-go-120.out.txt` 指针，输入再次从 `~17,558` 压回 **`6,091` tokens**。

### 14 次真实 LLM 请求（`llm_calls/call_001.json` ～ `call_014.json`）明细表

| `call_seq` | Turn | Step | 消息数 | `input_tokens` | `cache_read` | `output_tokens` | 缓存命中率 | 阶段说明 |
| :---: | :---: | :---: | :---: | ---: | ---: | ---: | ---: | :--- |
| `1` | 1 | 0 | 1 | 1,310 | 0 | 164 | 0.0% | 首轮开局：`[<session_env> + Turn 1 提问]` |
| `2` | 1 | 1 | 3 | 5,400 | 0 | 127 | 0.0% | 追加 step 001（扫描仓库 Go 文件） |
| `3` | 1 | 2 | 5 | 8,844 | 0 | 154 | 0.0% | 追加 step 002（读取核心 4 文件） |
| `4` | 1 | 3 | 7 | 11,437 | 0 | 121 | 0.0% | 追加 step 003（续读 `session.go`） |
| `5` | 1 | 4 | 9 | 14,857 | 0 | 101 | 0.0% | 追加 step 004（读取 `extension.go` / `tool_exec.go`） |
| `6` | 1 | 5 | 11 | 16,125 | 0 | 133 | 0.0% | 追加 step 005（读取 `tool_exec.go` 尾部） |
| `7` | 1 | 6 | 13 | 16,700 | 0 | 2,390 | 0.0% | 追加 step 006，模型输出 Turn 1 完整审查报告 |
| — | **1→2** | — | — | *(17,299)* | *(0)* | *(2,289)* | — | **执行 `/compact`（`PassHardFold`）**：生成 `m[0]`，写入 `compaction (seq=15, first_kept_seq=15)` |
| `8` | 2 | 6 | **2** | **3,201** | 0 | 411 | 0.0% | **压缩立竿见影**：消息数 `14 → 2`（`[m[0], Turn 2 提问]`） |
| `9` | 2 | 7 | 4 | 6,990 | 0 | 179 | 0.0% | 追加 step 007（读取 `compaction.go` 前段） |
| `10` | 2 | 8 | 6 | 10,950 | 0 | 310 | 0.0% | 追加 step 008（读取 `compaction.go` 中段） |
| `11` | 2 | 9 | 8 | 14,126 | 0 | 115 | 0.0% | 追加 step 009（读取 `compaction.go` 末段 + `edit_tool.go` 前段） |
| `12` | 2 | 10 | 10 | 17,295 | 0 | 310 | 0.0% | 追加 step 010（读取 `edit_tool.go` 120～385 行） |
| `13` | 2 | 11 | 12 | **662** | **16,896** | 1,716 | **96.2%** | 追加 step 011，**服务端真实命中 `16,896` 缓存 tokens！** |
| `14` | 3 | 11 | **8** | **6,091** | 0 | 146 | — | **自动触发 `PassSoftDelta`**：`m[0]` 零字节变动 + 新增 `m[1]` + step 010 归档指针 |

---

## 二、`m[0]` 与 `m[1]` 真实落盘 JSON 解剖（直接取自 `call_014.json`）

用程序对 `call_008.json`、`call_013.json`、`call_014.json` 中的 `request.Messages[0]`（即 `m[0]`）做逐字节比对结果如下：

```json
{
  "len8": 9215,
  "eq_8_13": true,
  "eq_8_14": true
}
```

也就是说：即使在 Turn 3 触发了 `PassSoftDelta` 增量压缩，`messages[0]`（`9,215` 字节）依然与压缩前 **100% 逐字节相等**。

下面展示真实落盘文件 `llm_calls/call_014.json` 中完整的 `8` 条 `request.Messages` 结构（为便于阅读，长段落仅折叠中间重复行，所有外层标签、字段与指针均为 **100% 原始落盘内容**）：

### 1. `messages[0]` —— 冰封基线槽 `m[0]`（置顶 `<session_env>` + `<context_checkpoint>` + `cache_breakpoint: true`）

```json
{
  "role": "user",
  "blocks": [
    {
      "kind": "text",
      "cache_breakpoint": true,
      "text": "<session_env>\ncwd: /Users/felix/FelixProjects/hydrion\nhost_os: darwin\nhost_arch: arm64\nsandbox_runtime: Bun 1.4.2 (TypeScript, top-level await)\nsandbox_network: full\nsandbox_filesystem: workspace-rw\n</session_env>\n\n<context_checkpoint>\n# Unified Checkpoint\n\n## Goals\n- Perform a **strictly read-only code review** of the hydrion repository’s core loop and extension mechanism.\n- Scope: `loop.go`, `session.go`, `extension.go`, `tool_exec.go`\n...\n## Key Decisions\n- Reviewed only the root-level core files, excluding benchmark workspace copies...\n- Treated the assistant↔tool protocol invariant as central: every `tool_call` must receive exactly one paired `tool_result`...\n## Files Modified\n- **None.** No files were created, modified, or deleted.\n## Verification Status\n- `loop.go`: 313 lines inspected.\n- `session.go`: 385 lines inspected.\n- `extension.go`: 242 lines inspected.\n- `tool_exec.go`: 339 lines inspected.\n### Verified findings\n1. Extension tools are advertised but cannot execute...\n2. Session mutable state lacks concurrency protection...\n...\n### Archived read-only step artifacts\n- `steps/001_locate-the-core-go-source-files.out.txt`\n- `steps/002_read-the-four-core-files-at-repo.out.txt`\n- `steps/003_read-remainder-of-session-go-lin.out.txt`\n- `steps/004_read-extension-go-and-tool-exec.out.txt`\n- `steps/005_read-remainder-of-tool-exec-go-l.out.txt`\n- `steps/006_read-middle-section-of-tool-exec.out.txt`\n## Open Next Steps\n1. Decide the intended extension-tool architecture...\n</context_checkpoint>"
    }
  ]
}
```

### 2. `messages[1]` —— 增量缓冲槽 `m[1]`（`PassSoftDelta` 独立生成的 `<context_delta>`，零重复 `m[0]` 旧账）

```json
{
  "role": "user",
  "blocks": [
    {
      "kind": "text",
      "text": "<context_delta>\n## Goals\n\n- Continue the read-only review to `compaction.go` and `edit_tool.go`, specifically examining the m[0]/m[1] cache strategy and atomic file editing for boundary issues, then produce a consolidated overall assessment combining prior findings.\n\n## Key Decisions\n\n- Read `compaction.go` (586 lines) and `edit_tool.go` in chunked read-only passes due to 12 KiB stdout truncation; staged combined extraction into `/tmp/review_extract.txt` (505 lines) for continued reading.\n\n## Files Modified\n\n- None in the repository (read-only constraint upheld). Only scratch extraction written to `/tmp/review_extract.txt`.\n\n## Verification Status\n\n- `compaction.go` inspected read-only: lines 1–~230, 230–~472, 470–end (586). Key facts verified:\n  - Two-slot wire projection: frozen `m[0]` baseline (`CacheBreakpoint: true`) + `m[1]` deltas + live raw tail; pass kinds `PassSteadyHit`/`PassSoftDelta`/`PassHardFold`.\n  - `freezeStaleToolOutputs` replaces stale `tool_result` text with archive pointers `steps/*.out.txt`-style refs; `applyFrozenBlocks` rewrites cloned blocks only.\n  - `renderProjectedMessages` drops leading orphaned tool-result blocks (`!keptAnyTail && hasToolResultBlock`).\n  - `findSafeTailBoundary`/`isUnsafeSplitAt` protect straddled `(tool_call, tool_result)` pairs when choosing fold splits.\n- `edit_tool.go` partially inspected (first ~120 lines): `ApplyAtomicFileEdits` does workspace confinement, regular-file/UTF-8 validation, in-memory resolution of all hunks before `writeAtomicallyWithPerm` preserving `fileStat.Mode().Perm()`...\n\n### Newly archived step artifacts\n\n- `steps/007_compaction-go-edit-tool-go.out.txt` (script `steps/007_compaction-go-edit-tool-go.ts`)\n- `steps/008_compaction-go-edit-tool-go.out.txt` (script `steps/008_compaction-go-edit-tool-go.ts`)\n- `steps/009_compaction-go-470-edit-tool-go.ts`\n\n## Open Next Steps\n\n1. Finish reading remaining `edit_tool.go` lines (~120–end)...\n2. Analyze identified boundary concerns...\n3. Produce the final consolidated overall assessment...\n</context_delta>"
    }
  ]
}
```

### 3. `messages[2..7]` —— 受保护的原生 `Live Tail`（含顺风车指针归档 vs 最近步保留原文）

注意对比 **`messages[3]`（老一步的大体积输出，已被折叠成 1 行落盘指针）** 与 **`messages[5]`（最近 1 步输出，保持 100% 原文）**：

```json
[
  // messages[2]: Step 010 的 assistant tool_call（成对保留，绝不与 messages[3] 劈开！）
  {
    "role": "assistant",
    "blocks": [
      {
        "kind": "tool_call",
        "id": "dv_Y2FsbF84MzhmODZhZmQ3NjgwYjUxI2RhNTAwYTVjNjg0YzQ5ZDdhNzcxMzRlOTNlYmZlODE2",
        "name": "run_code",
        "input": {
          "intent": "读取 edit_tool.go 剩余部分（120 行之后）完成只读检查。",
          "code": "const lines = require(\"node:fs\").readFileSync(\"/tmp/review_extract.txt\", \"utf8\").split(\"\\n\");\nconsole.log(lines.slice(240).join(\"\\n\"));\n"
        }
      }
    ]
  },
  // messages[3]: Step 010 的 user tool_result —— 原本 9,745 字节已被顺风车折叠成一行文件指针！
  {
    "role": "user",
    "blocks": [
      {
        "kind": "tool_result",
        "tool_use_id": "dv_Y2FsbF84MzhmODZhZmQ3NjgwYjUxI2RhNTAwYTVjNjg0YzQ5ZDdhNzcxMzRlOTNlYmZlODE2",
        "text": "[step output archived (9745 bytes) -> steps/010_edit-tool-go-120.out.txt; inspect via run_code if needed]"
      }
    ]
  },
  // messages[4]: Step 011 的 assistant tool_call（最近 1 步）
  {
    "role": "assistant",
    "blocks": [
      {
        "kind": "tool_call",
        "id": "dv_Y2FsbF9iOWNmNDY2MGFlNmZlZWVmI2I3NTIyMzk3YmE1ZTQzMDU5NDEwNzU4ZTc1ZGU1NjNh",
        "name": "run_code",
        "input": {
          "intent": "读取 edit_tool.go 385 行以后的 diff 构建与工作区路径解析逻辑，收尾只读检查。",
          "code": "import { readFileSync } from \"node:fs\";\nconst lines = readFileSync(\"edit_tool.go\", \"utf8\").split(\"\\n\");\nlines.slice(385).forEach((l, i) => console.log(String(i + 386).padStart(4) + \"  \" + l));\nconsole.log(`total lines: ${lines.length}`);\n"
        }
      }
    ]
  },
  // messages[5]: Step 011 的 user tool_result —— 处于 KeepRecentRawSteps 保护期内，保留完整原文！
  {
    "role": "user",
    "blocks": [
      {
        "kind": "tool_result",
        "tool_use_id": "dv_Y2FsbF9iOWNmNDY2MGFlNmZlZWVmI2I3NTIyMzk3YmE1ZTQzMDU5NDEwNzU4ZTc1ZGU1NjNh",
        "text": "exit_code: 0\nduration_ms: 12\ntimed_out: false\nscript: /Users/felix/.hydrion/traces/--Users-felix-FelixProjects-hydrion--/20261127T092349Z_38b661/steps/011_edit-tool-go-385-diff.ts\n\n[stdout]\ntotal lines: 385"
      }
    ]
  },
  // messages[6]: Turn 2 模型的完整审查回复
  {
    "role": "assistant",
    "blocks": [
      {
        "kind": "text",
        "text": "diff 构建与路径解析在其他文件中，核心逻辑已覆盖。结合两轮检查，以下是精炼汇总...\n（完整正文见下方第三节）"
      }
    ]
  },
  // messages[7]: Turn 3 用户最新提问
  {
    "role": "user",
    "blocks": [
      {
        "kind": "text",
        "text": "请基于前面两轮审查结论，直接用 5 行以内总结最值得优先落地的 3 个小改进点（无需再调用工具读取文件，严禁修改任何文件）。"
      }
    ]
  }
]
```

---

## 三、`swe-2-1` 对 `hydrion` 的三轮真实只读 Review 原文归档

### Turn 1 输出（审查 `loop.go`、`session.go`、`extension.go`、`tool_exec.go`）

> **高严重度**
> 1. **扩展工具「只广告、不执行」——协议边界断裂**（`tool_exec.go` `executeToolCall`）：`dispatch` 的 switch 只处理 `run_code` / `edit_file`；而 `session.go` 中 `sess.tools = append(BuiltInToolDefs(), reg.Tools()...)` 会把扩展贡献的工具 schema 发给模型。模型一旦调用扩展工具，必然落入 `default` 分支返回 `unknown tool` 错误，`Extension` 接口尚无 `Execute` 方法（属于为第三步外部插件预留的接口切面）。
> 2. **Session 整体无并发重入守卫**：`ExtensionRegistry` 有 `sync.RWMutex`、`turnQueue` 支持跨 goroutine 注入 steering，但 `Session` 本体未加 `runMu` 重入保护；两个 goroutine 误对同一 `Session` 并发调 `RunTurn` 或并发调 `SetModel`/`Compact` 会产生竞争。
> 3. **`streamStep` 对 `contextMgr.onCompacted` 的临时绑定**：若 `Compact()` 从另一 goroutine 与 `RunTurn` 并发调用存在竞争。
>
> **中/低严重度**
> 4. 动态 `Register`/`Unregister` 扩展后 `sess.tools` 保持静态不刷新（注：这是为了守住顶层 `Tools` 缓存前缀的有意取舍）。
> 5. `bindBridgeStepCallbacks` 在共享同一个 `HostBridge` 实例时会覆盖已有 `OnCall` 回调。
> 6. `s.trace.Record*` 与 `AfterModelCall` 错误采用静默降级，缺少可观测日志回调。
> 7. `resolveStepTimeout` 在传 `0` 时交由沙箱默认超时（`LocalBunSandbox` 默认 `60s`）兜底，自定义 `Sandbox` 实现需注意同样兜底默认超时。
> 8. `generateSessionID` 随机后缀为 3 字节（24 bit），建议扩至 6～8 字节降低同秒高并发碰撞概率。
> 9. `run_code` 的 `sandbox execution failed: %v` 分支建议与 `edit_file` 一致补上 `scrub.ScrubText`。
>
> **做得好的地方**
> - **1:1 `tool_call <-> tool_result` 协议不变量**维护扎实：取消、steering 插队、`max_tokens` 截断三条路径都做了前向补全；
> - `max_tokens` 截断时拒跑残缺参数；
> - `CloneSequencedMessages` / `WireMessages` 深拷贝彻底隔离了扩展投影与原始历史；
> - `Unregister` 锁外关闭扩展、快照读保证确定性顺序。

### Turn 2 输出（经 `/compact` 注入 `m[0]` 后，继续审查 `compaction.go` 与 `edit_tool.go`）

> **`compaction.go` 观察**
> - 双槽缓存投影（`m[0]` / `m[1]`）、配对保护、归档逃逸通道（`steps/*.out.txt` + frozen 引用）设计清晰成熟；
> - 建议后续为 `Session` 增加统一的单飞互斥锁（`runMu`），防止外部在 `RunTurn` 进行中并发调用 `Session.Compact`；
> - 自动摘要失败当前走静默 Fail-open，建议后续挂入诊断事件方便观察限流重试成本。
>
> **`edit_tool.go` 观察**
> - `findExactMatches` 重叠匹配检测、`hasOverlappingSpans`、空 `old_text`、no-op 拒绝、UTF-8 校验、歧义拒绝与写前权限保持（`writeAtomicallyWithPerm`）均已到位，整体匹配子逻辑完成度很高；
> - 可选加固项：`stagedFile.Sync()` 落盘刷新、超大文件读取体积上限（如 10～50 MB）、并发 `run_code` 写同文件的 mtime 乐观锁检测。

### Turn 3 输出（经自动 `PassSoftDelta` 注入 `m[0] + m[1]` 后，高性价比改进 Top 3）

> 1. **统一 timeout 语义**：在 `resolveStepTimeout` 层显式归一化默认 `60s` 并 clamp 到 `300s`，不依赖各具体 Sandbox 自行兜底。
> 2. **提升会话 ID 熵**：`generateSessionID` 随机字节从 3 增至 6～8 个——一行改动消除同秒高并发碰撞风险。
> 3. **错误可观测性**：`trace.Record*` 与自动 summarizer 降级错误发出轻量诊断事件或日志钩子，兼顾 Fail-open 与可观测性。

---

## 四、如何在本地直接翻看这份原始 Trace？

你可以随时用以下命令或直接打开对应文件查看全部原始落盘产物：

```bash
# 1. 用内置查看器展开查看该会话全部 14 次调用的消息树（含 cache_breakpoint=true 标记）
go run ./cmd/hydrion -inspect 20261127T092349Z_38b661 -inspect-full

# 2. 直接对比压缩前（call_007）、仅含 m[0]（call_008 / call_013）与同时含 m[0]+m[1]（call_014）的原始报文
ls -lh ~/.hydrion/traces/--Users-felix-FelixProjects-hydrion--/20261127T092349Z_38b661/llm_calls/
```
