# `hydrion` Harness 设计演进与经验沉淀日志

> 创建日期：2026-11-24  
> 适用范围：Code-First Agent Harness（单工具 `run_code` + 可插拔 `Sandbox` + Executable Trace）  
> 关联实测报告：[code-observation-report-2026-11-24.md](file:///Users/felix/FelixProjects/hydrion/docs/code-observation-report-2026-11-24.md)

这份日志沉淀了本轮从「零基础工具纯写码实验」到「补齐运行时薄 helper 与生命周期扩展点」过程中的全部关键认知——包括踩过的坑、明确否决的方案、以及最终拍板采纳的设计，每条均保留可追溯的**信息来源**。

---

## 一、踩过的坑（实测暴露的缺陷与学费）

### 1. 本地 `workspace-rw` 沙箱下，内置 `host.workspace.*` 能力是「虚设」且有审批旁路
- **现象与教训**：在同时注入 `host.workspace.read_file` / `write_file` 时，模型（GPT）调用 `host.*` 的次数为 **0**，直接用 `node:fs/promises` 扫盘（1 步读完 23 个 Go 文件）。不仅白占 Prompt Token，沙箱内 `Bun.write` 还会直接绕过宿主审批网关。
- **信息来源**：
  - Exp 1B 对照会话 `20261124T121756Z_3401d5`（[prompt.json](file:///Users/felix/.hydrion/traces/20261124T121756Z_3401d5/prompt.json)、[001_go-cli-trace-jsonl.ts](file:///Users/felix/.hydrion/traces/20261124T121756Z_3401d5/steps/001_go-cli-trace-jsonl.ts)）
  - 实测汇总：`host_calls = 0`，对比 `-no-workspace-caps` 开关实现 [cmd/hydrion/main.go](file:///Users/felix/FelixProjects/hydrion/cmd/hydrion/main.go)

### 2. 无专用编辑辅助时，模型用裸 `String.replace` 局部改码极易翻车
- **现象与教训**：面对小文件（Exp 2），模型整文件 `Bun.write` 很稳；但在局部修补时（Exp 3），手写 JS `src.replace("line[i] == ' '", ...)` 暴露两大缺陷：① JS `replace` 只替第一处且静默不报错；② 手误把跳过空白的条件写反成 `!unicode.IsSpace`，直到打印全文件才察觉。另外还要防范替换文本里的 `$&` / `$1` 被 `String.replace` 当成特殊反向引用。
- **信息来源**：
  - Exp 3 会话 `20261124T121811Z_e20174`（[007_unicode.ts](file:///Users/felix/.hydrion/traces/20261124T121811Z_e20174/steps/007_unicode.ts) 翻车现场 → [008_step.ts](file:///Users/felix/.hydrion/traces/20261124T121811Z_e20174/steps/008_step.ts) 纠正）

### 3. 「过度设计临时脚本」+ 跨语言 API 幻觉 + 上下文锚定导致 2.5 倍 Token 浪费
- **现象与教训**：同一道「统计 Go 代码行和导出函数」题，Exp 1B 用 6 行 JS 状态机 **21ms** 一次过（总输入 ~113K tokens）；Exp 1A 为了“编译器级严谨”用 TS 字符串生成 Go 程序再 `go run`，结果把 `text/scanner` 的 `ScanIdents` 等常量幻觉套到 `go/scanner` 上——甚至 `go doc go/scanner` 查完后下一轮仍被前文代码锚定继续粘错，连败 6 步，总输入飙到 ~290K tokens。
- **信息来源**：
  - Exp 1A 会话 `20261124T121237Z_eced9a`（[007_go-ast-go.ts](file:///Users/felix/.hydrion/traces/20261124T121237Z_eced9a/steps/007_go-ast-go.ts) → [013_go-scanner.ts](file:///Users/felix/.hydrion/traces/20261124T121237Z_eced9a/steps/013_go-scanner.ts) → [014_go-scanner.ts](file:///Users/felix/.hydrion/traces/20261124T121237Z_eced9a/steps/014_go-scanner.ts) → [016_0-go-token.ts](file:///Users/felix/.hydrion/traces/20261124T121237Z_eced9a/steps/016_0-go-token.ts)）

### 4. 上游网关中途路由切换会导致 KV Cache 归零，拉低均值命中率
- **现象与教训**：`hydrion` 自身单步稳态 Cache Hit 已达 **95%~99.4%**，但 Exp 1A 均值被拉低到 74.0%，原因是 `call#09` 在消息增长（82.4KB → 86.1KB）时总 Input Token 反而骤降 ~4.8K 且 `cache_read` 跌至 `0`——说明代理网关中途换了不同上游账号/前缀。短会话（3~4 次调用）则受冷启动和 1,024 token 最小缓存阈值影响，均摊偏低（~35%）。
- **信息来源**：
  - Exp 1A `trace.jsonl` 与请求快照对比（[call_008.json](file:///Users/felix/.hydrion/traces/20261124T121237Z_eced9a/llm_calls/call_008.json) vs [call_009.json](file:///Users/felix/.hydrion/traces/20261124T121237Z_eced9a/llm_calls/call_009.json)、[Exp 2 call_001.json](file:///Users/felix/.hydrion/traces/20261124T121804Z_bc3a85/llm_calls/call_001.json)）

### 5. 独立脚本遗漏 `import { $ } from "bun"` 与 `/tmp` 临时文件残留
- **现象与教训**：模型容易受 REPL 习惯影响假设 `$` 全局可用（导致 `ReferenceError: $ is not defined`），且在沙箱内顺手把临时程序写进 `/tmp/hydrion_stats.go` 后不会自觉清理。
- **信息来源**：
  - Exp 3 `20261124T121811Z_e20174`（[004_go.out.txt](file:///Users/felix/.hydrion/traces/20261124T121811Z_e20174/steps/004_go.out.txt)）
  - Exp 1A `20261124T121237Z_eced9a`（[016_0-go-token.ts](file:///Users/felix/.hydrion/traces/20261124T121237Z_eced9a/steps/016_0-go-token.ts#L26)）

### 6. 仅靠 `intent + code` 仍缺模型自身的 `thinking / reasoning` 块
- **现象与教训**：`steps/*.ts` 能 100% 复盘“做了什么”，但遇到像 Exp 1A 连错 6 步的情况，没有持久化模型推理链时看不到“为什么连续猜错”。
- **信息来源**：
  - 流式解析实现对比：[model/anthropic.go](file:///Users/felix/FelixProjects/hydrion/model/anthropic.go)、[model/openai_responses.go](file:///Users/felix/FelixProjects/hydrion/model/openai_responses.go)

---

## 二、拒绝过的设计（明确不走的方向）

### 1. 拒绝给 LLM 暴露传统基础 Tool（如 pi 的 `read` / `write` / `edit` / `bash`）
- **原因**：多 Tool Schema 膨胀（5k~25k tokens）、大量中间脏数据进上下文、且多轮碎片调用严重推高 $O(N^2)$ 历史输入成本；人类审查工具调用记录远不如审查一段可复现、可读的 TypeScript 脚本。
- **信息来源**：用户核心架构目标 + Exp 4（`20261124T121819Z_ec78a4`）3 步完成 67KB 脏日志清洗对比。

### 2. 拒绝把 Bun 专属 `--preload` 文件路径硬编码进通用 `Sandbox` 契约
- **原因**：原 `ExecRequest.PreloadPath` 把宿主路径和 Bun `--preload` 绑定死了，一旦未来接入 Docker / Firecracker / Python / Node 沙箱就会卡壳。改由通用 `PreludeCode` 传递源码，各 `Sandbox` 用自己原生的机制加载。
- **信息来源**：对 [sandbox.go](file:///Users/felix/FelixProjects/hydrion/sandbox.go) 原 `PreloadPath` 设计讨论与重构。

### 3. 拒绝在本地可直写工作区下继续默认强依赖 `host.workspace.*`
- **原因**：实测证明模型会主动绕开它，保留它只增加噪声。`HostBridge` 应该聚焦「沙箱拿不到的能力」（外部 MCP、带密钥 API、受控 DB 等），或者配合真正只读/隔离的沙箱使用。
- **信息来源**：Exp 1A vs Exp 1B A/B 实测及 `-no-workspace-caps` 参数（[cmd/hydrion/main.go](file:///Users/felix/FelixProjects/hydrion/cmd/hydrion/main.go)）。

---

## 三、欣赏、接受并落盘的设计（当前已采纳的架构原则）

### 1. Code-First 经济账与可复现 Trace 模型
- **核心收益**：用少量代码 Output 换掉庞大的 Tool Schema 和海量中间 Tool Result Input；更重要的是每步生成的 `steps/NNN_*.ts` 对人类高度可读，且对确定性本地计算/数据管道可独立 `bun run` 复现。
- **边界认知**：代码脚本在**确定性输入下**（只读分析、数据清洗）高度可复现；涉及本地文件原地修改、时间戳、外部网络/MCP 副作用时，需配合 git 快照或 `host_call` 录制才能实现严格重放。
- **信息来源**：Exp 4（[002_analyze-access-jsonl-line-validi.ts](file:///Users/felix/.hydrion/traces/20261124T121819Z_ec78a4/steps/002_analyze-access-jsonl-line-validi.ts)）、Exp 2（[003_remove-the-leftover-fmt-import-t.ts](file:///Users/felix/.hydrion/traces/20261124T121804Z_bc3a85/steps/003_remove-the-leftover-fmt-import-t.ts)）、[trace.go](file:///Users/felix/FelixProjects/hydrion/trace.go)

### 2. 「LLM 接口单工具 + 沙箱运行时薄 Helper」分层（`editFile`）
- **核心设计**：LLM 依然只面对唯一的 `run_code` 工具；而在 JS/TS 沙箱运行时里预加载极薄的 `editFile(path, oldText, newText)`：
  - 强制唯一匹配（0 次或 >1 次直接抛 `EditFileError`）；
  - 用切片拼接避免 `$&` / `$1` 反转义陷阱；
  - 同目录临时文件 + `rename` 原子写入，并返回统一 diff 给模型自检。
- **信息来源**：Exp 3 编辑缺陷复盘 → [runtime_prelude.go](file:///Users/felix/FelixProjects/hydrion/runtime_prelude.go) & [runtime_prelude_test.go](file:///Users/felix/FelixProjects/hydrion/runtime_prelude_test.go)
- **后续变更（2026-12）**：该沙箱 `editFile` 助手已删除，编辑统一走一等公民 `edit_file` 工具。原因：助手参数是宿主语言字符串字面量，文件正文仍要穿过 JS 转义层；工具参数是 JSON，正文不经过任何宿主语言字符串。14 任务对照中，只留工具的配置为 0 次变更失败，只留助手为 5 次（其中 2 次是 `${...}` / 反引号转义）。本条保留为当时的决策记录。

### 3. 沙箱无关的 `PreludeCode` 与 `Sandbox` 关闭 Hook 扩展点
- **核心设计**：
  - `ExecRequest.PreludeCode` 传抽象源码，`BuildRuntimePrelude` 按 `SandboxSpec.Language` 自动决定是否注入 JS helper，`LocalBunSandbox` 内部按 SHA-256 缓存写盘并映射 `--preload`。
  - `SandboxCloseHook` + `WithCloseHooks` + `LocalBunSandbox.OnClose` + `Config.OnSandboxClose`，在释放底层沙箱资源前（且在 `Session.Close` 关闭 `TraceWriter` 之前）提供统一的清理/审计/导出扩展点。
- **信息来源**：本轮工程重构（[sandbox.go](file:///Users/felix/FelixProjects/hydrion/sandbox.go)、[sandbox_bun.go](file:///Users/felix/FelixProjects/hydrion/sandbox_bun.go)、[loop.go](file:///Users/felix/FelixProjects/hydrion/loop.go)）

### 4. Prompt 中嵌入两条硬工程纪律
- **核心设计**：
  1. 优先用沙箱原生语言写最简单的 5~20 行脚本，非必要不跨语言生成临时程序；
  2. 临时脚本在语法、库 API 或运行时上连续报错 2 次，必须弃用该写法、降级换更直接的方案，避免上下文锚定死磕。
- **信息来源**：Exp 1A 死磕复盘 → [prompt.go](file:///Users/felix/FelixProjects/hydrion/prompt.go)

---

## 四、后续待演进方向

1. **补齐模型 Reasoning / Thinking Trace 落盘**：在 `model/types.go` 及各流式客户端（Anthropic `thinking` / OpenAI Responses `reasoning`）中解析并写入 `trace.jsonl` 与 `-inspect`。
2. **多模型横向对比基准**：用本轮沉淀下来的固定实验集（Exp 1A/2/3/4）跑 Claude 与 Gemini，对比不同模型在原生 TS 倾向、`editFile` 采纳率、步数与 Token 成本上的差异。
3. **沙箱强隔离与状态快照**：探索只读/Seatbelt/容器沙箱，以及利用新增的 `OnSandboxClose` hook 做工作区 diff 归档或沙箱审计摘要落盘。
