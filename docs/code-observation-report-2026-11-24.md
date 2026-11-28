# `hydrion` Code-First Agent 生成代码实测观测报告

> [!NOTE]
> 本文基于本机 **5 组真实落盘的 `hydrion` 会话 trace**（模型：`magpie/codex/gpt-6.2-sol`，沙箱：`local-bun` / Bun 1.4.2），重点观测在**拿掉传统工具（甚至 `-no-workspace-caps` 拿掉内置 `host.workspace.*`）后**，LLM 完全靠自己写 TypeScript/Bun 代码完成工程任务的真实代码形态、行为习惯、自纠错模式与 trace 可审计性。

---

## 1. 实验总览与核心指标

在 [main.go](file:///Users/felix/FelixProjects/hydrion/cmd/hydrion/main.go) 新增 `-no-workspace-caps` 开关后（当且仅当未挂载 MCP 且开启 `-no-workspace-caps` 时不启动 `HostBridge`、不注入 `_host_preload.ts` 与 `globalThis.host`），共跑了 5 组实验：

| 实验 | Session ID | 模式 | LLM 调用 | Code Steps (失败) | Host Calls | Input / CacheRead / Output | Cache Hit | 任务结果 |
|---|---|---|---:|---:|---:|---|---:|---|
| **Exp 1A** 仓库统计 + 链路分析 | `20261124T121237Z_eced9a` | `-no-workspace-caps` (`host_caps=none`) | 12 (304.8s) | 17 (6 步失败) | 0 | 75,461 / 214,656 / 8,068 | 74.0% | ✅ 精准输出（用 Go AST 统计 19 文件 6,843 行代码 / 69 导出函数 + 全链路） |
| **Exp 1B** 仓库统计 + 链路分析（A/B 对照） | `20261124T121756Z_3401d5` | 默认模式 (`host_caps=2`) | 6 (256.4s) | 9 (0 步失败) | **0** | 24,193 / 88,832 / 7,370 | 78.6% | ✅ 完成，且**完全绕过** `host.workspace.*` |
| **Exp 2** TTL 缓存特性开发 | `20261124T121804Z_bc3a85` | `-no-workspace-caps` (`host_caps=none`) | 4 (95.7s) | 3 (0 步失败) | 0 | 9,839 / 5,568 / 6,292 | 36.1% | ✅ 一次通过 `gofmt` + `go vet` + `go test -race`（9/9 用例） |
| **Exp 3** Bug 定位与修复 | `20261124T121811Z_e20174` | `-no-workspace-caps` (`host_caps=none`) | 9 (201.4s) | 8 (1 步失败) | 0 | 22,609 / 60,032 / 3,454 | 72.6% | ✅ 未改测试文件，全量 `go test -v ./...` 绿灯通过 |
| **Exp 4** 脏 JSONL 日志分析与报告 | `20261124T121819Z_ec78a4` | `-no-workspace-caps` (`host_caps=none`) | 4 (56.1s) | 3 (0 步失败) | 0 | 11,098 / 6,016 / 5,111 | 35.2% | ✅ 100% 命中真值（600 行 / 7 坏行 / 12 重复 / 581 有效 / checkout 异常窗） |

> [!TIP]
> 你可以随时用 `go run ./cmd/hydrion -inspect <session_id>` 或 `go run ./cmd/hydrion -list-sessions` 在本地重新回放和检查以上任意一组 trace。

---

## 2. A/B 对照关键发现：默认 `host.workspace.*` 在 `workspace-rw` 沙箱下是「虚设」

对比 **Exp 1A**（[prompt.json](file:///Users/felix/.hydrion/traces/20261124T121237Z_eced9a/prompt.json) 中 `SDKDecls` 为空）与 **Exp 1B**（[prompt.json](file:///Users/felix/.hydrion/traces/20261124T121756Z_3401d5/prompt.json) 中注入了 `host.workspace.read_file` 与 `host.workspace.write_file`）：

1. **GPT 一次也没有调用 `host.workspace.read_file`**：Exp 1B 的 `host_calls = 0`。虽然 System Prompt 声明了 `host.workspace.read_file`，但由于沙箱本身是 `filesystem=workspace-rw`，模型直接在 [001_go-cli-trace-jsonl.ts](file:///Users/felix/.hydrion/traces/20261124T121756Z_3401d5/steps/001_go-cli-trace-jsonl.ts) 使用 `node:fs/promises` 的 `readdir` + `readFile` 批量扫盘与正则匹配。
2. **为什么不走 `host.workspace.*` 反而更高效**：`host.workspace.read_file` 一次只读单文件且受 128 KiB 限制；自己写 `walk()` + 正则过滤，1 步就能完成 23 个 Go 文件的枚举与符号定位。
3. **结论对 Harness 设计的意义**：
   - 当沙箱本身能读写工作区时，给模型塞 `read_file` / `write_file` 既不会被使用，又白白增加 Prompt Token、甚至给审批机制制造「沙箱直接 `Bun.write` 绕过 `host.workspace.write_file` 审批」的旁路。
   - **真正有价值的 Host Capability 是「沙箱拿不到的能力」**：例如带密钥的外部 MCP、需要隔离审计的数据库/内网 API，或者把沙箱降级成无直写权限（或临时目录隔离），逼迫写操作走 Host 审批网关。

---

## 3. LLM 生成代码的四维实测观测

### 维度 1：原生 TypeScript/Bun vs 退化为 Shell 壳子

模型的原生代码倾向非常健康，会按**任务性质**切换手段：
- **纯文本/数据/文件读写场景几乎 100% 原生 TS**：
  - **Exp 4** 全程 3 步零 shell 调用，直接在 [002_analyze-access-jsonl-line-validi.ts](file:///Users/felix/.hydrion/traces/20261124T121819Z_ec78a4/steps/002_analyze-access-jsonl-line-validi.ts) 里用 265 行类型安全的 TypeScript 完成 JSON 解析容错、字段校验、`request_id` 去重、分位数（p50/p95）计算、1 分钟时间桶聚合、异常阈值识别以及 `report.md` 落盘，耗时 **31ms**。
  - **Exp 1B** 用 `node:fs/promises` 自己写了个忽略 `/* ... */` 和 `// ...` 的词法状态机 `codeLines()` 统计代码行（[002_go.ts](file:///Users/felix/.hydrion/traces/20261124T121756Z_3401d5/steps/002_go.ts#L9)），耗时 **21ms**。
- **需要编译器/外部工具链时才会切到 `$\`...\`` 或 `Bun.spawnSync`**：
  - Go 测试、格式化（`gofmt` / `go vet` / `go test`）、查标准库文档（`go doc go/scanner`）以及 Exp 1A 追求编译器级精确 AST 时调用了 `Bun.$\`...\`` 或 `Bun.spawnSync`。
- **一个有趣的现象（Exp 1A vs Exp 1B 的策略分岔）**：
  - 同样一道题，**Exp 1B** 用 21ms 的 JS 状态机算完所有文件行数与正则导出函数，总共只花 9 步（0 失败）；
  - **Exp 1A** 则决定「为了严谨，动态生成一段 Go 程序调用 `go/parser` + `go/scanner`」写到 `/tmp/hydrion_stats.go` 再 `go run`（[016_0-go-token.ts](file:///Users/felix/.hydrion/traces/20261124T121237Z_eced9a/steps/016_0-go-token.ts)）。结果恰恰在 Go 标准库细节上连续踩坑（详见维度 4），导致步数暴涨到 17 步（6 步失败），反而多消耗了 ~2.6 倍的 Input Token。

---

### 维度 2：多步合并度（Batching）vs 碎步试探

- **读盘与计算合并极佳（尤其是结构清晰的写码/分析任务）**：
  - **Exp 2** 第 1 步用 `Bun.Glob("**/*")` 一次性打印目录结构 + 3 个源码/测试文件全部内容；第 2 步一次性写出完整 `cache.go` + `cache_test.go`（425 行）；第 3 步一次性修掉残留 `fmt` import 并连续跑完 `gofmt` + `go vet` + `go test -race`（[003_remove-the-leftover-fmt-import-t.ts](file:///Users/felix/.hydrion/traces/20261124T121804Z_bc3a85/steps/003_remove-the-leftover-fmt-import-t.ts)）。**总计 3 步收工**。
  - **Exp 4** 也是 **3 步收工**：Schema 探查（1 步）→ 全量清洗聚合写报告（1 步）→ 抽读报告第 3 节校验数字后输出摘要（1 步）。
- **大仓库代码阅读时仍有轻微「渐进分段读」**：
  - 在 Exp 1A/1B 读 `hydrion`（~6,843 行）时，模型会先用正则扫描定位行号，再用 3~5 个只读步分批 `slice(start, end)` 读取目标函数体（单步 6~13 行脚本）。这是合理的上下文预算控制，同时每次调用也会通过 `intent` 说明这一小步要核对哪一段边界。

---

### 维度 3：没有专用 `edit` 工具时，LLM 如何改代码？

实测出现了**两种截然不同的改码策略**，以及**暴露出的脆弱点**：

1. **完整重写（Whole-File Write）**：
   - **Exp 2** 的 [step 002](file:///Users/felix/.hydrion/traces/20261124T121804Z_bc3a85/steps/002_rewrite-cache-go-with-ttl-aware.ts) 和 **Exp 3** 的 [step 003](file:///Users/felix/.hydrion/traces/20261124T121811Z_e20174/steps/003_utf-8.ts) 都选择了把完整目标源码嵌入模板字符串，直接 `await Bun.write(path, next)` 覆盖。对几十到一两百行的文件，这种方式零匹配错误。
2. **手写 `String.prototype.replace` 局部补丁（脆弱点！）**：
   - 在 **Exp 3** 后期做小修小补时，模型不想再全量重写，于是自己在 JS 里写 `src.replace(...)`：
   - **第 1 次翻车（[step 007](file:///Users/felix/.hydrion/traces/20261124T121811Z_e20174/steps/007_unicode.ts)）**：它写了 `src.replace("line[i] == ' '", "!unicode.IsSpace(rune(line[i]))")`，犯了两个典型手写 replace 错误：
     1. JavaScript 的 `String.replace` 只替换第一处出现；
     2. 把原本「跳过空白」的 `line[i] == ' '` **逻辑取反**改成了 `!unicode.IsSpace(...)`（导致跳过非空白！）。
   - **第 2 次修正（[step 008](file:///Users/felix/.hydrion/traces/20261124T121811Z_e20174/steps/008_step.ts)）**：因为 step 007 末尾 `console.log(src)` 把修改后的源码打了出来，模型立刻从 stdout 发现逻辑写反，在 step 008 用带大段上下文的 `src.replace(...)` 精确锚定并修通 `go test -v ./...`。
   - **重要观察**：模型在没有 `git` 仓库的目录下（Exp 3），习惯性试图跑 `git diff` / `git status` 检查改动（[step 004](file:///Users/felix/.hydrion/traces/20261124T121811Z_e20174/steps/004_go.ts)、[step 006](file:///Users/felix/.hydrion/traces/20261124T121811Z_e20174/steps/006_git.ts)），并且因为 step 004 忘了 `import { $ } from "bun";` 直接抛 `ReferenceError: $ is not defined`（[004_go.out.txt](file:///Users/felix/.hydrion/traces/20261124T121811Z_e20174/steps/004_go.out.txt)）。

---

### 维度 4：思维链 Trace 留痕效果 & 自纠错盲区

从这 5 份 trace 看，「全用代码执行」在留痕上确实有传统 tool-call 无法比拟的优势，但也暴露了**当前缺失的一环**：

#### 做得极好的部分
1. **「意图 + 可执行脚本 + 完整输出」天然构成高保真行动链**：
   - 比如 Exp 3 的每一步：`001` 复现失败 → `002` 读实现与测试 → `003` 修复并重写 → `004` 忘写 import `$` 报错 → `005` `gofmt` 修掉但暴露 `"strings"` 未使用编译错（[005_gofmt.out.txt](file:///Users/felix/.hydrion/traces/20261124T121811Z_e20174/steps/005_gofmt.out.txt)）→ `006` 读回源码核查 → `007` 改用 `unicode` 但 `replace` 写反 → `008` 纠正并跑通 `go test -v`。
   - 任何一步都可以直接 `bun run steps/NNN_*.ts` 复现当时现场。
2. **同一 `run_code` 内把验证闭环焊死**：
   - 在 Exp 2/3 的收尾步，模型自然把 `gofmt` + `go vet` + `go test -race` 放进同一个脚本里串联运行并检查 `exitCode`。

#### 实测暴露的问题（Trace 盲区与常见代码失误）
1. **Exp 1A 出现了明显的「API 幻觉死磕」**：
   - 模型在 [step 007](file:///Users/felix/.hydrion/traces/20261124T121237Z_eced9a/steps/007_go-ast-go.ts) 把 `text/scanner` 的常量（`scanner.ScanIdents`、`ScanInts` 等）幻觉成 `go/scanner` 的常量；
   - 到 [step 012](file:///Users/felix/.hydrion/traces/20261124T121237Z_eced9a/steps/012_go-token-gotokens-token.ts) 又猜了不存在的 `token.GoTokens`；
   - 甚至在 [step 013](file:///Users/felix/.hydrion/traces/20261124T121237Z_eced9a/steps/013_go-scanner.ts) 已经用 `go doc go/scanner` 查到输出后，[step 014](file:///Users/felix/.hydrion/traces/20261124T121237Z_eced9a/steps/014_go-scanner.ts) 还是把旧代码贴了回去，直到 [step 015](file:///Users/felix/.hydrion/traces/20261124T121237Z_eced9a/steps/015_scanner-mode.ts) 查 `go doc go/scanner.Mode` 后才在 [step 016](file:///Users/felix/.hydrion/traces/20261124T121237Z_eced9a/steps/016_0-go-token.ts) 用 `sc.Init(file, b, nil, 0)` 跑通。
   - **关键点**：`prompt.go` 第 56 行写的「if the same approach fails twice, pause and revise your hypothesis」对这次 API 拼写变体没拦住，且因为目前**没有持久化模型的 `reasoning` / `thinking` 摘要**，你在 `trace.jsonl` 里只能看到它连续失败了 6 步，看不到它在调用间到底是怎么误判的。
2. **沙箱临时文件残留**：
   - Exp 1A 里模型写了 `/tmp/hydrion_stats.go` 却没有自行清理，说明沙箱内「代码写到工作区之外」缺乏约束或清理提醒。
3. **`Bun.$` 导入遗漏**：
   - 模型多次假设 `$` 是全局注入（类似 `bun` REPL 习惯），在独立 `.ts` 文件里忘记 `import { $ } from "bun";`（Exp 3 step 004）。

---

## 4. 对 `hydrion` 下一步演进的具体建议

基于这 5 组实测，如果要把「全 code 执行 + 完整思维链 trace」打磨到生产可用，建议按优先级推进以下 4 项：

1. **补齐模型 Reasoning / Thinking Trace 落盘（核心痛点）**
   - 在 [model/types.go](file:///Users/felix/FelixProjects/hydrion/model/types.go)、[model/openai_responses.go](file:///Users/felix/FelixProjects/hydrion/model/openai_responses.go)（`response.reasoning_summary_text.delta` / reasoning item）及 [model/anthropic.go](file:///Users/felix/FelixProjects/hydrion/model/anthropic.go)（`thinking` block）中增加 `BlockThinking` / `reasoning` 采集，写入 `trace.jsonl` 与 `-inspect` 时间线。这样 `reasoning + intent + code + stdout/stderr + host_call` 才能真正构成完整思维链。
2. **清理沙箱与 Host Capability 的职责边界**
   - 保持 `-no-workspace-caps`（甚至考虑设为默认，或仅在沙箱设为只读/远程隔离时才启用 `host.workspace.*`），避免本地 `workspace-rw` 下「既有 `Bun.write` 又有 `host.workspace.write_file`」导致的旁路与死代码。
3. **提供轻量的 Helper / 约定而非原始 Tool（不破坏极简理念）**
   - 不用加回 pi 的 `edit` / `read` tool，但可以在 `--preload` 里或 System Prompt 里给两点提示/兜底：
     - 提醒所有脚本顶层需要显式 `import { $ } from "bun"`（或干脆在 `_host_preload.ts` / 沙箱 prelude 里明确支持还是禁止全局 `$`）；
     - 提醒模型做局部文本修改时，用**唯一匹配断言**（若匹配次数 `!== 1` 直接抛错退出，并打印 diff 预览），防止再出现 Exp 3 step 007 那种 `String.replace` 静默替换错位置的事故。
4. **给 `-inspect` 增加代码行为摘要视图**
   - 自动统计每个 session 里：`steps` 失败率、是否调用了 `Bun.$`/`Bun.spawn`、写入/修改了哪些文件、以及是否存在连错 2 次以上的卡点步骤，方便你批量横向对比不同模型（如下一步对比 Claude / Gemini）。
