# Magic Context 源码设计调研报告（@cortexkit/pi-magic-context × hydrion 借鉴评估）

> 日期：2026-11-27 · 调研人：@mc-scout（Ion Botbowl T-4）
> 上游源码：`git clone --depth 1 https://github.com/cortexkit/magic-context`（master，pi-plugin v0.49.85）→ `/tmp/magic-context-src`
> 对照目标：hydrion（零依赖 Go Code-First Agent Harness，`/Users/felix/FelixProjects/hydrion`）
> 关联文档：[outcome-engineering-research-2026-11-27.md](./outcome-engineering-research-2026-11-27.md)（交叉点见 §5，不重复其内容）

---

## 0. 速览结论（TL;DR）

Magic Context 的本质是**一个架在模型请求正前方的确定性"请求变换层"（transform）**：每次 LLM 调用前重写消息数组与系统提示词，把所有上下文管理决策（删什么、摘要什么、缓存何时允许破）集中在**每次 pass 内统一裁决**，并以"provider prompt cache 稳定性"作为最高优化目标。它的规模是**巨兽级**——TypeScript 核心 24.4 万行 + pi 适配层 7.2 万行 + Rust 移植 22.5 万行、约 1470 个测试文件——hydrion 全仓 Go 仅约 6 千行。

**关键对照发现：hydrion 的 `compaction.go` 已经实现了 magic-context 最核心的 m[0]/m[1] 双槽 + 三级 pass 分类学（SOFT+/SOFT/HARD）——注释里甚至直接沿用其术语——但该机制目前未接线进 `loop.go` 的 `streamStep`，属于"已建成未通电"状态。** 因此本报告的借鉴建议分为两类：(a) 通电并补强已有骨架；(b) 引入 hydrion 完全没有的机制。

最值得借鉴的 5 项（优先级排序，详见 §4）：

1. **后台化压缩管线（异步 Historian）：摘要生成不阻塞主循环** —— 治 hydrion 当前"SOFT delta 在 BeforeModelCall 里同步等摘要模型返回"的结构病；Go goroutine 实现成本极低。
2. **ride-the-bust 纪律：一切删除只在"反正要重建缓存"的 pass 上落地，删除自身永不主动 bust** —— 纯策略改进，零依赖零成本，直接提升 cache 命中率。
3. **agent 主导的细粒度 ctx_reduce（标记-清除）+ seq 复用** —— hydrion trace.jsonl v2 已有 per-message `seq` 序号，天然就是 §N§ 标签的等价物。
4. **纯文本项目记忆（pinboard 哲学）+ m[1] 增量注入路径** —— 不要 embedding，用 AGENTS.md 式 markdown + 已有 m[0]/m[1] 通道。
5. **compartment 多档摘要 + importance 衰减渲染** —— 摘要一次生成四档细节，渲染时按年龄/重要性/预算压力选档，"摘要质量随时间优雅退化"。

明确**不建议借鉴**：本地 embedding/ONNX runtime、SQLite 单库多 harness 共享、dreamer 夜间养护舰队、caveman 文本压缩、全量 lane 复刻（smart drops/age reclaim/emergency tiers）。理由见 §4.4。

---

## 1. Magic Context 架构剖析

### 1.0 全局形态

- **制品形态**：npm 插件三件套（OpenCode 1.x/2.x、Pi/OMP）+ Rust 模块 `ck-mc` + Tauri dashboard + CLI。Pi 侧包名 `@cortexkit/pi-magic-context`（monorepo `packages/pi-plugin`），复用 OpenCode 包的核心（`packages/plugin/src`，构建期以 `@magic-context/core` alias 引入）。
- **核心机制一句话**：host 每次要把消息发给模型前，把整个消息数组交给 transform；transform **重写该数组**——注入 `<session-history>` 摘要头、打上 §N§ 标签、应用排队中的删除、重放此前所有决策的逐字节 replay——然后交还 host 发送。transform 自身**不做任何模型调用**；摘要和养护全部跑在隐藏子会话（historian/dreamer）里。（`ARCHITECTURE.md` "How a session is managed"）
- **最高优化目标不是"省 token"而是"provider prompt cache 稳定"**：长会话中 cached prefix 占成本大头，任何 prefix 字节的改动都会使其后全部内容按全价重读。整条架构围绕"何时允许 bust 缓存、bust 到哪一层"组织。

### 1.1 §N§ 标签体系与 ctx_reduce 标记-清除（stamp & sweep）

**标签（tag）**：每一段可删除内容（消息文本 part、工具调用、文件 part）在写入时获得会话内递增编号 `§N§`，持久化在 `tags` 表，原始内容存入 `source_contents`（`ctx_expand` 与 replay 的数据源）。token 计数在 tag 插入时算好一次，后续所有边界/提示/nudge 算术直接求和，绝不重算。（`docs/architecture/reclaim.md`）

**标记（stamp）**：agent 调用 `ctx_reduce` 传入 tag 号或区间（`"3-5"`、`"1,2,9"`），**只是往 `pending_ops` 队列里写一行 drop 意图**——消息当下仍在桌面上完整可读。这就是 system prompt 里"stamp 不是删除"语义的技术实现。

**清除（sweep）**：排队的 drop **只在下一次"反正要重建缓存前缀"的 pass 上搭车落地**（invariant 4："Automatic reclaim is ride-only"）。落地形态分两种：

- 文本 part → 替换为占位符 `[dropped §N§]`（**全系统唯一一种占位符字符串**，是 tag 号的纯函数——任何"从当前内容重新推导字节"的做法都被明令禁止，因为占位符若在两次 pass 间不一致就会 bust 缓存）；
- 工具调用 → **"real or absent"铁律**：最新 20 个工具调用窗口内且输入字节 ≤1024 的，保留真实参数骨架、仅输出变占位符（`skeleton_real`）；其余整对删除（`full`）。**参数位置绝不写任何合成值**——这是血泪教训：早期把参数截断成 `whic...[truncated]` 后，模型会把截断值抄进新调用真去执行；后来改成 `{"dropped": ...}` marker，模型又抄 marker 陷入拒绝循环（有个 worker 连撞 68 次）。若模型抄袭已删除内容，`dropped-input-guard.ts` 在执行前拦截并提示用 `ctx_expand` 找回原文。

**恢复**：`ctx_expand(tag=N)` 或 `ctx_expand(start,end)` 从 `source_contents`/raw history 原文取回——所以任何删除都不丢信息，这是整个体系敢删的底气。

**删除决策一次做出、永久 replay**：`drop_mode` 持久化，之后每次 pass 逐字节重放同一形态，绝不重新裁决（defer pass 必须 byte-identical，invariant 2）。

### 1.2 m[0]/m[1] 双槽缓存布局 —— 全系统的拱顶石

压缩后的历史渲染成会话开头的**两条合成 user 消息**：

- **m[0]（冻结基线）**：`<project-docs>`（根目录 ARCHITECTURE.md+STRUCTURE.md）+ `<user-profile>` + 衰减渲染后的 `<session-history>` + 预算化的 `<project-memory>` + 记忆壁画图（mural）。**常规轮次绝不变更**，地位等同 system prompt。
- **m[1]（易变增量）**：自上次 m[0] 物化以来的所有新增——新记忆（靠 `maxMemoryId` 水位线）、`<memory-updates>` 替代/归档增量、最新 compartments（全细节档）。永不渲染为空（Anthropic cache-breakpoint 结构要求）。

**pass 三级分类学**（每次 pass 必居其一）：

| 级别 | 行为 | 缓存破坏点 |
|---|---|---|
| **Defer（cache_hit）** | 逐字节重放一切，仅追加新消息 | 无（稳态，绝大多数 pass） |
| **SOFT+** | m[0]/m[1] 逐字节不变，删除落在会话体内 | 第一个变化的消息处 |
| **SOFT** | m[1] 重渲（新摘要/记忆以增量形式出现），m[0] 不变 | m[1] 断点处 |
| **HARD（fold）** | m[0] 重新物化：m[1] 折叠进新基线、摘要按年龄重新选档、m[1] 重置 | 整个前缀——但**只在缓存反正已死时发生**（模型/系统提示词变更、TTL 过期、host 原生压缩完成等），所以"免费" |

**mutation gate（每 pass 统一裁决）**：所有变更 lane（排队 drop、启发式清理、m[1] 刷新、应急删除……）共享同一个 per-pass 许可 `reclaimRidePermitted = prefixMutationPermitted(gate) && hasReclaimRide(rideSignals)`。ride signals 枚举了"反正要重建"的时刻：hard fold、force band（≥85%）、`/ctx-flush`、published history、subagent execute pass、invariant-3 的有界 execute reclaim 等。**任何 lane 若对许可有独立否决权即视为缺陷**——文档记载 2026-09-07 一次事故：age sweep 绕过了压住 m[1] 刷新的 historian veto，导致一次阈值跨越产生两次付费 bust。

**invariant 3 的有界例外**：删除队列通常只搭车；唯一例外是主会话 execute pass 上"摘要来不了（historian 没在跑也没待发）且排队 drop 价值 ≥ 可用窗口 2%（或连续第三次被压制的 execute pass）"时，该 pass 自己做一次有界重建。`ctx_reduce` 自身永不启动重建。

### 1.3 后台压缩（historian）——不打断主循环的实现

这是 magic-context 与 host 原生 compaction 的本质区别：**压缩决策与摘要生成分离，摘要生成在隐藏子进程中异步完成，主循环从不为之停顿**。

流水线（`docs/architecture/historian.md`）：

1. **触发**（`compartment-trigger.ts`）：transform 内每 pass 用**内存中的消息尾**做廉价检查（稳态不读库）。触发条件：force band 压力 / commit 簇（≥3 个以提交收尾的工作阶段）/ 未摘要尾部达触发预算 3 倍 / 预测余量不足。触发预算 = 可用窗口 5%，钳制 5k–50k tokens。
2. **边界**（`protected-tail-boundary.ts`）：按**真实 token 数**而非 user 轮数保护活跃尾部（`N = clamp(usable × 0.3 × (1 − usage), floor, ceiling)`）；tool arc（调用+结果对）**永不拆散**——边界遇到 arc 向后退缩，arc  oversized 时整个纳入；"开放" arc（无结果的调用）只在近期才阻止边界。
3. **生产**（`compartment-runner-incremental.ts`）：historian 模型在**独立隐藏会话**中运行（Pi 上 = 独立 `pi --print --mode json --no-session` 子进程，加载精简版 `subagent-entry.js`，递归守卫**不注册 context hook**，故不可能自我递归）。prompt 组成：跨项目种子示例（60 篇语料库按重要度分带轮换选 3，**不用 embedding**）+ 本会话参考 compartments + 项目记忆（用于事实去重）+ 原始 chunk。发送前用校准 token 比检查 prompt 是否装得下 producer 窗口（装不下先丢参考再缩 chunk，<1000 tokens 直接拒跑）。
4. **校验与发布**：compartment 的 ordinal 区间必须严格递增不重叠；含叙述性内容的空洞拒绝重读；**discard-last 规则**——最后一个 compartment 缺少前瞻上下文故不可靠，几乎吃满 chunk 时丢弃之、下轮重读。发布在单事务内完成：存 compartments、事实提升为项目记忆、为已摘要消息排队 drop、compaction marker 移动作为 pending blob 同事务写入（崩溃不会让 marker 与 compartments 失步）。**发布本身绝不 bust 缓存**——新历史在下一次反正要重建的 pass 上经 m[1] 现身，再于下次 HARD fold 并入 m[0]。
5. **渲染**：见下节衰减公式。

**"compaction checkpoint"语义**：在 Pi 上，magic-context 通过 `session_before_compact` 返回 `{cancel:true}` **接管并取消 host 原生压缩**，改为自己 staging 一个压缩 marker（`pending_pi_compaction_marker_state`），在下一次物化 pass 上 drain——此后 host 的 `getBranch()` 只返回压缩尾巴；同时**模型可见的裁剪每 pass 独立执行**，即使 JSONL marker 因崩溃滞后也不影响正确性。这与 hydrion 的 `CompactionRecord`（含 `first_kept_seq`）是同一概念的不同实现，详见 §2 对照。

**无 historian veto**：historian 在跑时变更照常进行，安全性来自**disjoint-DB 模型**——historian 只读 host 原始消息库，drop/启发式只写 magic-context 自己的库和内存中的出站 wire，两侧不相交；在跑任务的指纹 `computeRawRangeFingerprint` 只哈希原始内容（id/类型/长度），不碰 tag/drop 状态，故并发 drop 不会使在跑任务失效。

### 1.4 session-history 归档结构与衰减渲染

每个 compartment 是一次 historian 产出的"一段工作的摘要"，含：

- **四个释义档（paraphrase tiers）P1–P4**：P1 全细节 → P4 仅存锚点（标题+区间）；
- **importance 1–100**：充当衰减率；
- episode 类型、`<facts>`（五类记忆事实）、`<events>`。

渲染是**纯确定性函数、零模型调用**（`decay-render.ts`/`decay-curve.ts`）：

```
H = H50 · 2^((importance − 50) / D) / max(p, 0.10)      H50 = 24, D = 25
z = (年龄，以 compartment 数计) / H
tier = P1 if z < 0.201, P2 if z < 0.729, P3 if z < 1.322, P4 if z < 2.587, 否则归档省略
```

其中 `p` 是预算压力（历史预算默认 = 可用窗口的 15%）。重要性越高半衰期越长（75 翻倍、100 翻两番）；压力越大衰减越快；档位边界取自相邻档实测 token 成本的几何均值。**重新选档只发生在 HARD fold**（因为会改 m[0] 字节）——SOFT pass 绝不重选档。

`<session-history>` 在会话中的呈现即 system prompt 所描述：每段一个标题 `## start-end · date · title` + 摘要正文，标题本身是指向档案的指针，`ctx_expand(start,end)` 可整段取回原文。

### 1.5 ctx_search 检索实现 —— embedding、FTS5 与统一搜索

（`docs/architecture/memory-and-search.md`）

- **embedding**：默认 **Transformers.js + ONNX 本地推理**（`Xenova/all-MiniLM-L6-v2`），runtime 自动选择：Node/Bun≥1.4 用原生 `onnxruntime-node`，老 Bun 回退 WASM（钉死单线程防 worker 饿死宿主事件循环），双失败则本会话禁用并指向 doctor。另有 `openai-compatible` 任意端点、`synapse`（subc 守护进程内认证嵌入服务）与 `off`。**向量就是 SQLite 里的裸 blob，用 `Float32Array` 在内存算余弦**——不用向量扩展因为 `bun:sqlite` 加载不了扩展。
- **原始消息索引**：`message-index.ts` 维护 **FTS5** 全文索引，live 事件增量写入 + 异步 reconciler 补洞；单条失败会压低 per-session dirty floor 让 reconciler 回卷覆盖。
- **git commit 索引**（可选开关）：dream timer 索引 HEAD 可达提交（跳过 merge，默认 365 天/2000 条上限）并嵌入提交信息。
- **统一搜索** `search.ts`：一次查询跨五源（memory / primer / note / git_commit / message），全文分与向量分融合；显式调用时做 multi-probe（从 query 提取字面符号/命令/路径融合结果）；**已经看得到的结果会被隐藏**（已渲染进 `<session-history>` 的记忆、仍在 live tail 的近期消息）并报告压制数量；支持 `from`/`to` 日期界。
- **auto-search**：新 user 消息到达时异步跑搜索，把模糊的"似曾相识"提示**附加到该 user 消息本身**（`<ctx-search-hint>`），幂等、只挂在触发消息上、绝不改缓存前缀——它是**诱导 agent 主动调用 ctx_search 的诱饵，而非直接注入内容**，这个克制很有意思。

### 1.6 project-memory（pinboard）与 ctx_note（intention tray + 外部检查器）

**记忆**（`ctx_memory`）：项目作用域的短事实，五个分类（`PROJECT_RULES / ARCHITECTURE / CONSTRAINTS / CONFIG_VALUES / NAMING`），规范化内容哈希精确去重，带 importance/scope 分类、检索计数、dreamer 维护的验证状态。项目身份 = `git:<root commit sha>` 或 `dir:<hash>`。**三个写入者**：historian 事实提升、agent 的 `ctx_memory`（write/update/archive/merge/get）、dreamer。

**记忆进入 prompt 的路径（cache-neutral）**：基线在 m[0]；会话内新增经 `maxMemoryId` 水位线进 m[1]，非新增型变更（update/archive/merge）写 `memory_mutation_log` 行、以 `<memory-updates>` 增量渲染进 m[1]；两者都在下一次自然 HARD fold 并入 m[0]。**只有会话外写入者**（dashboard）才 bump `project_memory_epoch` 强制 fold——因为它没有别的信号通道。workspaces 跨仓共享只读记忆（默认仅 CONSTRAINTS 类），指纹变更触发一次 HARD fold。

**ctx_note（intention tray）**：会话便签（active/dismissed）+ **smart note**：携带 `surface_condition` 的便签是项目级的，由 dreamer 的 `evaluate-smart-notes` 任务**把条件编译成检查程序、在沙箱中周期性评估**，条件成立时才浮出到会话。条件被要求"外部检查器自己查得到"（仓库状态、release、网页），**绝不能是只有本对话才知道的事**——这是一个把"定时唤醒/条件唤醒"产品化的机制。dreamer 禁用时直接拒绝写 smart note（否则会永远 pending）。

**dreamer**（`docs/architecture/dreamer.md`）：进程级 15 分钟 ticker + cron 调度 + 按冲突域的 lease（记忆类任务共享 `memory:<project>` 租约、BEGIN IMMEDIATE 原子写、60s 心跳续约）。任务清单：map-memories（记忆→ backing 文件映射）、verify/verify-broad（对照代码验证记忆，带 host 侧安全阀：拒绝削弱过半内容的 update）、curate（按类轮换清理）、classify-memories、retrospective（从用户摩擦中学习）、maintain-docs（**只产提案绝不直接改文档**；提案经严格校验——mc:protected 区域逐字节不变、预算内、标题结构合法——落盘为 diff 供人审）、evaluate-smart-notes、review-user-memories（跨项目用户画像）、compress-cues（记忆壁画）、promote/refresh-primers。门控（gate）是廉价计数（"有无活干"），闲置项目零模型调用。

### 1.7 周边机制：calibration、nudges、real-or-absent、caveman

- **tokenizer calibration**（`docs/architecture/calibration.md`）：本地 token 估算与各家 provider 实测之间的比率表（`provider/model` 前缀 → system/tools/prose 三个比率），带 family fallback 继承规则；**per-session 冻结快照**——决策读取的比率只在 cache-busting pass 上才允许换新，否则同一阈值在 defer pass 间漂移会破坏 replay 不变式。未测量的模型按 `max(2, 表中最大比率)` 保守放大。
- **nudges（双通道提醒）**（`nudges.md`）：每 pass 测量尾巴的 `{U,T}`（T=可删内容总质量，U=其中仍可删部分），按 U/T 比分 quiet/gentle/firm/urgent 四档。Channel 1 把 `<system-reminder>` **附加在刚完成的工具输出末尾**——借 host 持久化天然逐字节 replay；触发规则有上行穿越一次性完整版、带内增量阈值冷静版、合规宽限（agent 刚 reduce 过就闭嘴）三态。Channel 2 是天花板提醒，经跨进程 lease 以 synthetic user 消息在事件边界注入（Pi 上 `pi.sendMessage(..., {deliverAs:"steer", triggerTurn:true})`），每 tail 周期最多一次。
- **caveman 压缩**：确定性地把老旧长文本去 filler/hedging/冠词助动词（lite/full/ultra 按年龄分桶），**始终从 `source_contents` 原始文本计算**而非从已压缩中间态——深度变化收敛到相同字节。
- **signed-thinking hold**：Anthropic 签名思维块与前缀字节绑定，prefix-bound 模型上重度推理后**故意不重建**（holding），例外表精确到 pass 类型。

### 1.8 与 Pi harness 的集成方式

（`docs/architecture/pi.md` + `packages/pi-plugin/PARITY.md`）

- **核心钩子**：`pi.on("context")`——Pi 每次模型调用前把消息数组交给扩展，transform 原地重写。Pi 与 OpenCode 的关键差异：**Pi 每 pass 从 JSONL 重建 `AgentMessage[]`**，稳定身份来自 JSONL entry id（`SessionEntry.id`），tag/边界/LKG 全部 keyed on 它。
- **钩子全家桶**（`index.ts` 行号）：`session_start`（L2089）、`agent_start`（L2149）、`before_agent_start`（L2459）、`agent_end`（L2810）、`tool_execution_start/end`（L2885/2945，Channel 1 提醒挂载点）、`session_before_compact`（L3010，返回 cancel 接管压缩）、`message_end`（L3044，剥 tag 前缀）、`session_shutdown`（L3242）、`session_before_switch`（L3381）。
- **§N§ 前缀的双面处理**：prompt 要求模型每条回复以 `§N§ ` 开头（自证其视角与 transform 一致）；用户不可见——`message_end` 钩子在持久化前剥掉，live stream 经 `message_update` 原地改写 delta（该依赖 host 事件顺序，有真实会话回归测试守护）。
- **fail-closed 哲学**：存储打不开/迁移不了 → transform 每 pass 大声拒绝，绝不让 prompt 失控裸奔；`SQLITE_BUSY` 时回放 LKG slot（最后成功服务的请求字节，含严格校验）或拒转，**绝不发送 unmanaged prompt**。
- **规模佐证**：`context-handler.ts` 单文件 13,785 行，`index.ts` 3,442 行——复杂度主要花在边界情况与缓存不变式的防御上。

---

## 2. 与 hydrion 现状逐条对照

### 2.0 震惊的既成事实：hydrion 已在哲学上"半复制"了 magic-context

`compaction.go` 的注释直接沿用 magic-context 术语（L19-21："SOFT+: m[0] and m[1] replay byte-identically"）。说明 hydrion 作者在写 compaction.go 时已吸收其设计。但 **grep 全仓确认：`NewContextManager` 在 `cmd/` 与 `loop.go` 中零引用，`Config`（loop.go L66-80）无 Extensions 字段，`streamStep`（loop.go L619）直接把 `s.messages` 裸发给模型——compaction/extension 机制是已建成未接线的孤岛**。（仅 `compaction` trace 事件的渲染在 `cmd/hydrion/inspect.go` L173-196 存在。）

### 2.1 对照表

| Magic Context 设计 | hydrion 等价物 | 状态与差距 |
|---|---|---|
| m[0]/m[1] 双槽 + 三级 pass（SOFT+/SOFT/HARD） | `compaction.go` L19-21 PassKind、L423 `renderProjectedMessages`（Seq=0 合成双 user 消息 + `<context_checkpoint>`/`<context_delta>`）、L340 `classifyPass` | **思路同源、实现层次更简**：hydrion 的 SOFT delta/HARD fold 判定只看 token 估算 + TTL + 模型切换，无 historian 发布驱动；且未接线 |
| compaction checkpoint / cut（裁剪点之前不再发送原文） | `trace.go` L41-48 `CompactionRecord{Seq, FirstKeptSeq, Summary}` + L752-800 `buildMessages` 投影时跳过 `seq < FirstKeptSeq` + `FormatCompactionCheckpoint`（L73）注入 `<context_checkpoint>` | **已有等价物且是 trace 原生的**：hydrion 的 checkpoint 直接落在 trace.jsonl v2 里，resume 时投影重建——这点甚至比 mc 的 host/marker 双写更简洁 |
| provider cache  TTL 过期 = 免费 HARD fold 时机 | `compaction.go` L357 `isCacheExpired` + `classifyPass` 中 expired→HARD | 已有（同款思路） |
| 缓存稳定的静态 system prompt | `prompt.go` L26 `BuildSystemPrompt` 注释明言"绝不塞时间戳"；`prompt.go` L97 `BuildSessionEnvBlock` 首轮一次注入 | 已有（且 mc 也是这么做的——project-docs 进 m[0] 而非 system） |
| 决策确定性 replay（defer pass 逐字节） | `compaction.go` L361 `freezeStaleToolOutputs` + L376 `freezeMessageBlocks`：`frozenArchiveText` 一次裁决永久重放（"[step output archived (N bytes) -> path]"） | **思想相通、层次不同**：hydrion 目前只有 step 输出归档这一个 lane 用了 freeze-and-replay；mc 把它泛化为所有 strip/drop 的统一模式 |
| 受保护尾部 + tool arc 不拆散 | `compaction.go` L388 `findSafeTailBoundary` + L470 `isUnsafeSplitAt`（不在 tool_call/tool_result 间断开） | 已有简版（mc 还有"开放 arc 只在近期阻止边界"、"oversize arc 整体纳入"等精细规则） |
| trace 原始记录与上下文投影分离 | `trace.go` 全量事件落盘（含 scrub）+ `buildMessages` 投影 + `inspect.go` L252 `InspectTrace` 重组时间线 | **架构位置相同**：hydrion 的 trace.jsonl ≈ mc 的 host raw store + `source_contents`；投影层 hydrion 已有雏形。这是后续一切借鉴的地基 |
| 崩溃韧性 | `trace.go` L980 `sanitizeTraceTail`（截尾修复）、L752 `rollbackUnansweredOnError`（未应答用户消息回滚）、loop.go L527-555 tool_result 1:1 配对不变式 | hydrion 在协议不变式上甚至更讲究（mc 靠 host 保证） |
| §N§ 标签 + ctx_reduce 标记-清除 | **无** | 完全没有。但 trace.jsonl v2 的 per-message `seq`（trace.go L183/192/202 事件均带 seq）天然可作为标签空间，改造成本远低于 mc 的 tags 表 |
| ctx_expand 原文恢复 | **半个**：步骤完整输出落盘 `steps/*.out.txt`，归档占位符里就写着 `inspect via run_code if needed`——agent 可用 run_code 自助取回 | 思路相通！但仅限 step 输出，且是"文件系统即档案"而非结构化检索；消息文本/对话内容无 expand 通道（但 trace.jsonl 里有全文，理论上可恢复） |
| 后台 historian（不打断主循环） | **无，且现状相反**：`compaction.go` L186-213 `executeAutoPass` 在 `BeforeModelCall` 内**同步**调用摘要模型（L283 `requestSummary` 走 client.Stream 阻塞等待） | **最大结构差距**。mc 的 historian 是隐藏子进程异步跑、发布后搭车注入；hydrion 目前会在用户等待的关键路径上凭空多一次完整 LLM 往返 |
| compartment 多档摘要 + 重要性衰减 | **无**：hydrion 的 checkpoint 是单档 markdown（`hardFoldSystemPrompt` 固定五节结构） | 完全没有。mc 的 P1-P4 + importance + 衰减曲线是"摘要随时间优雅退化"的核心 |
| 摘要验证/丢弃规则（discard-last、ordinal 递增校验） | **无**：hydrion 摘要非结构化 markdown，无验证 | 完全没有（成本也低——见 §4） |
| 项目记忆 pinboard（ctx_memory） | **无**（仅 AGENTS.md 首轮静态注入，prompt.go L115 `appendProjectDoc`） | 完全没有跨会话/跨轮持久知识层 |
| ctx_note / smart note / dreamer | **无** | 完全没有（且不建议照搬，见 §4.4） |
| ctx_search 统一检索（embedding+FTS5） | **无** | 完全没有 |
| nudges（{U,T} 测量 + 双通道提醒） | **无** | 完全没有 |
| tokenizer calibration | **无**：`compaction.go` L499 `estimateTextTokens = len/4` 粗放估算，且无 provider 反馈校准回路 | 完全没有，但 hydrion 有 `llm_calls/call_NNN.json` 实测 usage 落盘——校准数据唾手可得 |
| fail-closed / LKG replay | **无**：摘要失败时 hydrion 选择 fail-open（L196 注释"transient errors never abort the user's turn"，跳过本轮压缩） | 哲学不同但各有道理：mc 管理的是"永不停止的会话"所以不敢裸奔；hydrion 单轮压缩失败代价小 |
| subagent 子进程执行隐藏任务 | **无**：hydrion 是单进程库，无子代理概念 | 完全没有——但 Go goroutine + 独立 client 即可实现等价物，无需进程隔离 |

### 2.2 层次差异总结

- **hydrion 的 trace.jsonl 同时扮演 mc 的"host raw store"+"source_contents"+"session file"三重角色**，而且是纯 append-only JSONL——比 mc 的 SQLite 多表 schema 简单一个数量级，这为零依赖借鉴提供了独特的简洁路径。
- **hydrion 的投影层（`renderProjectedMessages`）已经是"每 pass 从 canonical 状态确定性重建 wire"的正确架构**——缺的只是更丰富的 lane 和异步化。
- mc 的大量复杂度来自**多 host 适配 + provider 边角**（签名思维块、OMP 事件顺序、三 host 共享单库）——hydrion 自有 model 层、单 harness，这些复杂度**不需要继承**。

---

## 3. 规模与成本认知（为什么必须"抄思想不抄代码"）

| 维度 | Magic Context | hydrion |
|---|---|---|
| 核心代码量 | TS 核心 243,923 行（771 文件）+ pi 适配 72,221 行 + Rust 225,193 行 | 全仓 Go ≈ 6,000 行（不含测试/benchmarks 副本） |
| 测试文件 | ≈ 1,470 个 `.test.ts`（大量 issue-NNN 回归测试，每个纪念一次线上事故） | 6 个 `_test.go` |
| 存储 | 机器级共享 SQLite（context.db，版本栅栏+迁移链+跨进程 lease）+ Rust store.db 双库一致性单元 | append-only trace.jsonl，无锁无迁移 |
| 运行时依赖 | Transformers.js/ONNX、FTS5、bun/node sqlite、subc daemon、Tauri dashboard | **零**（Go 标准库） |
| 复杂度来源 | 缓存不变式防御 × 3 host 适配 × provider 边角 × 后台任务舰队 | 单 harness、自研 model 层、单工具循环 |

mc 自己的 PARITY.md 和 ARCHITECTURE.md 是最好的"思想提取器"：所有负载承重的不变量（invariants 1-4）、mutation gate 公式、衰减公式、protected tail 公式都以纯文本写明，**移植这些公式和纪律不需要移植任何代码**。

---

## 4. 借鉴价值评估（优先级排序）

### P1. 后台化压缩管线：异步 historian，摘要永不阻塞主循环 ★最推荐

- **借鉴什么**：压缩分两个阶段——(a) transform 内做廉价的触发判定与边界决议（同步、微秒级）；(b) 摘要生产扔到后台，完成后作为"待发布"结果暂存，**在下一次自然 pass 上搭车注入**。主循环只承担 O(1) 检查。
- **为什么适合 hydrion**：mc 用独立子进程是因为 JS 宿主插件模型的限制；hydrion 是 Go——**goroutine + 独立 model.Client 就是天然的异步 historian**，连进程隔离都不需要。这直接治愈当前最大结构病：`executeAutoPass`（compaction.go L186）在 `BeforeModelCall` 关键路径上同步等摘要 LLM 往返，用户每次压缩都要白等几秒到几十秒，且若摘要模型慢/挂则拖死整轮。
- **落在哪**：`compaction.go` 重构（`executeAutoPass` → 触发判定 + 异步任务派发；新增 `pendingPublication` 状态与"搭车注入"路径）；`loop.go`/`cmd` 完成 ContextManager 接线。摘要失败时 fail-open 跳过即可（hydrion 现有哲学，无需引入 mc 的 fail-closed）。
- **成本量级**：**中**（300-500 行 Go + 接线工作）。注意并发安全：historian goroutine 读 messages 快照 vs 主循环 append——Go 里拷贝切片头即可，比 mc 的 disjoint-DB 问题简单得多。

### P2. ride-the-bust 纪律：删除与变更只在"反正要重建"的 pass 上落地 ★性价比最高

- **借鉴什么**：不是机制而是**一条纪律 + 一个 gate**：枚举 hydrion 的 ride signals（TTL 过期、模型切换、压缩发布落地、force 阈值、显式 /compact），一切上下文变更（step 输出归档冻结、未来的 drop、记忆注入）**只在这些 pass 上首次应用**，其余 pass 必须逐字节 replay。hydrion 的 `freezeStaleToolOutputs` 已经是这个模式的原型——把它从"每 pass 都跑一遍"改为"发现-冻结于 bust pass、replay 于所有 pass"。
- **为什么适合**：纯策略改进，零依赖、零新存储，直接提升 cache 命中率（hydrion 实测稳态 cache hit 已 95-99%，这个纪律是保住它的前提）。mc 的教训原文值得刻在注释里："A lane that could first-apply on a defer pass would change tail bytes and bust everything after them."
- **落在哪**：`compaction.go` `BeforeModelCall`（L116）内部重构 pass 分类与许可裁决；`classifyPass`（L340）扩展为完整的 gate。
- **成本量级**：**小**（100-200 行重构）。建议与 P1 一起做，因为异步发布的注入本身就是最重要的 ride signal。

### P3. agent 主导的细粒度删除：trace seq 即标签，stamp-and-sweep 的零依赖实现

- **借鉴什么**：ctx_reduce 的核心语义——agent 主动标记"这段上下文我用完了"，harness 排队后在下次 bust 时细粒度删除（文本→`[dropped seq=N]` 占位符；工具输出大→整对移除），原文永存 trace 可恢复。hydrion **不需要 mc 的 tags 表**：trace.jsonl v2 事件已带单调递增 `seq`，`SequencedMessage`（extension.go L18）已把 seq 带进投影层——**seq 就是现成的 §N§**。
- **为什么适合**：(a) 删除决策可持久化为 trace 事件流里的新事件类型（如 `drop` 事件含 seq 区间），replay 时投影层重放——与现有 `compaction` 事件的处理方式完全同构（trace.go `applyCompaction`），不引入任何新存储；(b) hydrion 单工具循环的工具输出主要就是 step 输出，已有归档机制覆盖了"大输出"场景的一半，细粒度 drop 补上"agent 认为没用的小垃圾"（失败的尝试、冗余读取、长 reasoning）；(c) prompt 端只需在 system prompt 加一段 desk 隐喻说明（可直接改写 mc 的 desk 文案，它写得很精炼）。
- **关键简化（不抄的部分）**：不要 §N§ 前缀自证机制（那是 mc 为了验证 transform 一致性的调试手段，成本高）；不要 newest-20 skeleton 窗口的复杂规则——hydrion 的 run_code 输入是代码（有价值、通常不大），输出是文本，**输出永远可以安全替换为占位符指针**（`[dropped seq=N; full text in trace]`），因为恢复通道就是 run_code 读 trace 文件。real-or-absent 的惨痛教训在 hydrion 不适用——单工具 schema 里不存在"抄袭参数位置"的攻击面。
- **落在哪**：新 lane 进 `compaction.go` 投影管线；`run_code` 工具参数不变（agent 用特殊 intent 或新增第二个小工具 `ctx_reduce`——**需要权衡：多一个工具会破坏 tools[] 静态性吗？**答：不会，因为 tools[] 从会话开始就静态包含它。这也提示若做记忆工具应一并规划进初始 tools[]）。
- **成本量级**：**中**（300-400 行含 trace 事件、投影、prompt 文案、测试）。

### P4. 纯文本项目记忆：pinboard 哲学 + m[1] 增量通道，拒绝 embedding

- **借鉴什么**：(a) `<project-memory>` pinboard 概念——跨会话持久的项目事实，以 `#id: fact` 行式呈现；(b) **记忆进入 prompt 的 cache-neutral 路径**——新增经水位线进 m[1] 增量，下次 HARD fold 并入 m[0]，永不为此单独 bust；(c) "agent 自主书写"——`ctx_memory` 工具让 agent 把"费了几轮才查到的事"钉上板子。
- **零依赖实现路径**：记忆存储 = **工作区或用户目录下的 markdown 文件**（如 `~/.hydrion/memory/<project-hash>.md` 或仓内 `.hydrion/memory.md`），append 写一行即"pin"；读取注入走已有 m[0]/m[1] 渲染管线。项目身份直接抄 mc 的 `git:<root commit sha>` 回退 `dir:<hash>`（二十行 Go）。**不要 embedding、不要 FTS、不要向量**——记忆体量是几十到几百条事实，线性扫描注入预算内即可；检索需求由 P5 的 trace 侧方案或 agent 自己的 run_code（grep）覆盖。
- **为什么适合**：AGENTS.md 首轮注入（prompt.go L115）已经验证了"markdown 即记忆载体"在 hydrion 哲学下成立；m[0]/m[1] 通道已存在。这是"零依赖哲学不但不阻碍、反而比 mc 更简洁"的典型——mc 需要 mutation log + epoch + watermark 三套机制是因为它要协调多 host 多进程并发写一个 SQLite，hydrion 单进程单会话只需要水位线。
- **落在哪**：新文件 `memory.go`（存储/水位线）+ `compaction.go` 渲染管线加 memory 块 + system prompt 增加 pinboard 说明。可选第二个静态工具 `ctx_memory`（write 一行动作足够，update/archive 可后置）。
- **成本量级**：**小-中**（200-300 行）。

### P5. compartment 多档摘要 + 重要性衰减渲染

- **借鉴什么**：摘要不再是单档 markdown，而是每次压缩产出**带 importance 评分（1-100）和 ordinal 区间的结构化 compartment**（XML/JSON 段落），渲染时按年龄×重要性×预算压力**确定性地选详略档**。hydrion 可简化为两档（full/brief）而非四档，衰减公式直接抄：`H = 24 · 2^((importance-50)/25) / max(p, 0.10)`。
- **为什么适合**：当前 hydrion 的 checkpoint 是整体重写的统一 markdown（`hardFoldSystemPrompt` 要求 dedup 五节），随着会话变长，早期细节被反复折叠进越来越压缩的基线——**信息毁灭是单调的**。compartment 化后，每段历史独立衰减，重要的（importance 高）衰减慢，且因为原始 trace 永存，`ctx_expand` 式恢复永远可能（hydrion 里 = run_code 读 trace.jsonl 对应 seq 区间——**trace 事件里的 seq 区间标题就是天然的档案指针**）。渲染是纯函数零依赖。
- **落在哪**：`compaction.go` 摘要 prompt 与存储格式升级（compartment 段落入 trace 的 compaction 事件或独立事件类型）；`renderProjectedMessages` 增加选档逻辑。**注意这需要 trace format v3**——compaction 事件结构变化，LoadTrace 需兼容 v2。
- **成本量级**：**中-大**（400-600 行 + 格式迁移）。建议排在 P1-P3 之后，因为它依赖异步管线才发挥价值（多档摘要的 LLM 成本更高，更不能阻塞主循环）。

### 4.4 明确不建议借鉴（含理由与替代思路）

| mc 设计 | 不建议理由 | hydrion 替代思路 |
|---|---|---|
| **本地 embedding（Transformers.js/ONNX）** | 直接违背零依赖哲学：要引入 ONNX runtime 或 WASM 推理，体积、复杂度、跨平台成本全灭。且 mc 自己的嵌入检索质量依赖持续的索引维护舰队（backfill、reconciler、dirty floor）——是系统性负担 | **检索需求分层拆解**：(a) 会话内历史检索 = trace.jsonl 是结构化 JSONL，`grep`/jq 已极强，agent 用 run_code 自助检索（可在 prompt 里教它）；(b) 跨记忆检索 = pinboard 记忆是小型文本，不需要向量；(c) 真需要语义搜索的场景，host bridge 本来就是"沙箱拿不到的能力"的逃生舱——未来可作为可选 MCP 能力挂载，而非内建 |
| **SQLite 单库多 harness 共享 + schema fence 迁移链** | mc 需要它因为三 host 多进程并发；hydrion 单进程 append-only JSONL 已满足一切，引入 SQLite = 引入 CGO 或纯 Go SQLite 依赖，双输 | trace.jsonl 事件流继续演进（version 字段已有先例） |
| **dreamer 夜间养护舰队**（verify/curate/retrospective/maintain-docs 等 12 个 cron 任务） | 这是"Memory that manages itself"愿景的核心但也是最重的部分：lease、cron、门控、失败分类、child session 生命周期……在 mc 里占数万行。hydrion 是**库不是守护进程**，没有"夜间"概念 | 其**思想**可吸收进 P4：记忆写入时要求附带来源（文件路径/行号），verify 可由 agent 在会话内顺手做（run_code 检查 backing 文件），无需后台舰队。`maintain-docs` 的"只产提案不直接改文档"原则值得作为 prompt 纪律 |
| **smart note + surface_condition 外部检查器** | 需要一个周期性评估的沙箱执行器——没有 dreamer 就没有载体，单独为它建调度器不值 | hydrion 无此需求场景（它是任务型 harness 而非终身伴侣型）；若未来需要，turn_queue.go 的 steering 机制已是注入通道 |
| **caveman 文本压缩**（去冠词助动词） | 对中文/代码混合内容收益存疑，且"散文压缩"与 hydrion 的 step 输出归档相比性价比低 | step 输出归档（已有）+ 细粒度 drop（P3）已覆盖大头 |
| **smart drops / age reclaim / emergency tiers 全套自动 lane** | mc 的自动 lane 复杂度源于"agent 不主动 reduce 时的兜底"；在 hydrion 单工具循环里，上下文主体是 step 输出（已有归档）+ 少量对话文本，自动 lane 的边际收益远低于多工具 harness | 先做好 P3 让 agent 主动管理；观察实测后再决定是否需要兜底。唯二值得提前吸收的子规则：**protected window**（最新 N tokens 永不可删，compaction.go 已有 ProtectedTailTokens 雏形）与 **tool arc 完整性**（已有） |
| **§N§ 前缀自证 + 流式剥离** | 要求模型每条回复打 tag 前缀再从用户视野剥除——mc 用它验证 transform 一致性，但 prompt 成本、流式改写复杂度、模型不听话的风险都不小 | hydrion 用投影层内部 seq 即可，无需模型可见的标签协议；如需要验证一致性，`llm_calls/` 请求快照对比（已有）是零成本替代 |
| **nudges 双通道** | 机制本身不错，但它解决的"agent 忘了 reduce"问题在 P3 落地后才存在，且 Channel 1 借工具输出挂载提醒的做法在单工具循环里会污染 step 输出归档的纯净性 | 简化版：压缩/删除后在 `<context_checkpoint>` 或 m[1] 增量里附一行"当前可删质量 U≈X tokens"——借已有通道零成本实现 |
| **signed-thinking hold / prefix-bound 特殊处理** | Anthropic 签名思维块确实存在，但 hydrion 的 thinking 块尚未落盘（设计日志第四节第 1 条已知缺口），问题未发生前不必预设 | 落盘 thinking 时参考 mc 教训：**prefix-bound 模型上删除旧思维块会使新签名失效**——要么整段清除要么全留 |

---

## 5. 与 outcome-engineering 报告的交叉点（简要呼应）

两份调研在一个深层问题上交汇：**trace 到底是"证据"还是"上下文来源"？**

- OE 报告把 trace.jsonl 定位为**不可伪造的审计证据**（Executable Trace + grader 验证回路）；mc 的视角则把原始历史当作**上下文管理的原料仓**（`source_contents` + raw store），上下文投影只是它的一个视图。
- hydrion 恰好两者兼备：trace.jsonl 既是 append-only 证据链（version 2 的 seq/compaction checkpoint 已具证据效力），又已是投影重建的数据源（`buildMessages`）。**本报告的 P1-P5 全部建立在"trace 是不可变原料、上下文是确定性投影"这一共同地基上**——这与 OE 报告"verification 一等事件入 trace"的方向天然兼容：未来的 verification 事件、drop 事件、compartment 事件都只是事件流里的新类型，证据链与上下文管线共享同一真相源，互不污染。
- 一个具体协同点：mc 的 discard-last/ordinal 校验说明**摘要本身也需要被验证**（grader 思想在 context 层的应用）；hydrion 若做 P5，摘要质量校验可以复用 OE 报告提议的 grader/oracle hook 而非另起炉灶。

---

## 6. 行动建议汇总（落地顺序）

| 序 | 事项 | 模块 | 成本 | 前置 |
|---|---|---|---|---|
| 0 | **接线现有 ContextManager**（loop.go streamStep 接入 ExtensionRegistry/OutboundCall） | loop.go / extension.go / cmd | 小 | 无——这是"已建未通电"部分，且是一切的载体 |
| 1 | P2 ride-the-bust 纪律 + gate 重构 | compaction.go | 小 | 0 |
| 2 | P1 异步 historian（goroutine + 待发布搭车注入） | compaction.go | 中 | 0/1 |
| 3 | P4 纯文本项目记忆 + m[1] 增量注入 | 新 memory.go + compaction.go | 小-中 | 0 |
| 4 | P3 seq-based ctx_reduce（drop 事件 + 占位符投影） | compaction.go + trace.go(v3?) + prompt.go | 中 | 1/2 |
| 5 | P5 compartment 多档衰减渲染 | compaction.go + trace format v3 | 中-大 | 2 |

每一步都应配 benchmarks/cheatbook-eval 的回归对比（cache hit 率与 token 成本是最直接的量化指标——hydrion 实测传统稳态 95%+ 的 cache hit 是现有资产，任何改动不应显著拉低它）。

---

## 附录 A：主要取证来源

- 上游仓 `cortexkit/magic-context`（master @ 2026-11-27 浅克隆）：`ARCHITECTURE.md`（含 mc:protected 缓存稳定性核心契约）、`docs/architecture/{pi,historian,memory-and-search,reclaim,calibration,nudges,dreamer,storage}.md`、`packages/pi-plugin/PARITY.md`、`packages/plugin/src/agents/magic-context-prompt.ts`、`packages/pi-plugin/src/tools/ctx-note.ts`、`packages/pi-plugin/src/index.ts`（钩子注册行号）。
- hydrion 仓：`compaction.go`（L19-21/116/186/340/357/361/388/423/463/499）、`trace.go`（L41/73/183/192/202/217/499/752/959/980）、`loop.go`（L66/407/456/527/619/660）、`extension.go`（L18/31/87/192）、`prompt.go`（L26/97/115）、`inspect.go`（L252/378/539）、`cmd/hydrion/inspect.go`（L173-196）、`docs/harness-design-journal.md`、`README.md`。
- 本 session system prompt 中的 Magic Context 工作机制描述（与源码文档交叉验证一致）。

## 附录 B：mc 关键公式速查（可直接移植）

```
触发预算   triggerBudget = clamp(usable × 5%, 5000, 50000)
保护尾部   N = clamp(round(usable × 0.3 × (1 − usage)), floor, ceiling)
           floor = clamp(usable × 8%, 2000, 12000)；ceiling = min(96000, usable × 40%, usable − 余量)
force band usage ≥ max(85%, execute阈值 + 2)
保护窗口   protected = clamp(round(0.05 × usableSoft), min(16000, round(0.08 × usableSoft)), 64000)
衰减半衰期 H = 24 · 2^((importance − 50) / 25) / max(p, 0.10)；z = age/H → P1/P2/P3/P4/archived
execute    例外重建条件：无摘要可来 ∧ (排队drop ≥ usable × 2% ∨ 连续第3次execute被压制)
```
