# Outcome Engineering 调研报告：概念考证、谱系辨析与 hydrion 架构关联评估

> 调研日期：2026-11-27  
> 调研人：@researcher（Ion Botbowl「PI-SWE-2.1-HYDRION TALK」任务 T-1）  
> 调研范围：Outcome Engineering 的出处与含义；它与 context engineering / harness engineering / Outcome Mapping 的谱系关系；hydrion 现状逐条对照；差距分析；可落地的优先级建议。  
> 说明：本报告只做调研与评估，不修改任何 `.go` 源码。文中所有 hydrion 证据均落实到具体文件/机制/行号，外部概念均引用一手来源。  
> 修订：2026-11-27 T-2（@researcher2）——补入核心一手文献 Nader Dabit《Principles of Outcome Engineering》（https://www.outcomeengineering.systems ，T-1 遗漏），新增 1.1 节并同步修订 TL;DR、对照表、缺口分析、优先级与 YAGNI 评估；原有四个来源编号顺延为 1.2–1.5。结论框架不变，两处论断增强，新增缺口 F。

---

## TL;DR

1. **Outcome Engineering 的核心文献是 Nader Dabit 的宣言《Principles of Outcome Engineering》**（https://www.outcomeengineering.systems ，配套仓库 github.com/dabit3/outcome-engineering 创建于 2026-11-21）：它是该词当前唯一专门命名的原文出处，用八条原则定义终态愿景——outcome 取代 task 成为工作单元、outcome 自带验证、机器应不可见、人类注意力只用于决策、"done" 是持续状态而非一次性交付。最具操作性的工程定义则仍是 Product.ai 的 *Loop engineering is the meme. Outcome engineering is the job.*（2026-07-22）：「把 outcomes / constraints / values 表述得足够精确，使 loop 可信，并且在 loop 无法改写的地方强制执行」。两份文献独立成文、互相补充：Dabit 回答"为什么"与"终态长什么样"，Product.ai 回答"具体怎么做"。
2. **宣言八条原则中，有两条与 hydrion 架构直接对话**。"Machinery should be invisible"（skills/loops/verification/memory/plugins/subagents 都应被系统抽象掉）正是 hydrion 「单工具 `run_code` + host 能力抽象」设计哲学的同构表达，hydrion 已在模型接口层率先兑现（见 3.1.4）；而 "Done is a state"（系统长期看护 outcome、主动保持其为真）与 hydrion 当前的**单次任务语义**正面冲突——这是宣言照出的最大 vision 级缺口（见缺口 F）。
3. **hydrion 与 outcome engineering 高度同构，但不是同一层概念**。hydrion 已具备两块地基：可回放 Executable Trace（过程证据）与宿主侧 Capability Proxy + 审批（部分约束在 loop 外执行，同时也是 "Human attention is for decisions" 的雏形，见 3.1.5）；仓内 `benchmarks/cheatbook-eval` 已有接近教科书的「不可伪造 Oracle」。但主运行时仍缺：**正式的 outcome/验收表达、独立 grader/验证闭环、预算与权限的完整硬止**。
4. **Outcome engineering 对 hydrion 最契合的引入方式不是「再加 prompt 规则」，而是「把验收与约束下沉为 runtime artifact」**。最值得做的事按优先级是：① 引入最小 Outcome Spec（小而硬，且为 `validity` 时效语义预留字段）；② 把 verification 作为一等事件落入 trace 并在 inspect 中聚合；③ 做独立 grader/oracle 钩子，复用 bench oracle 思路；④ 补预算/成本硬止；⑤ 在沙箱强隔离后把写操作真正收敛到 Host 审批通道。
5. **不值得做的事同样明确，且经宣言原则复核后不变**：不做通用 LLM-as-judge 多轮自评循环、不把所有任务强行 DSL 化（宣言本身强调"定义好 outcome 仍是手工活"，但从未要求重型形式化）、不照搬托管平台语义。新增一条：**现在不做 perpetual 常驻看护运行时**——"Done is a state" 是方向不是本周期的需求，用 Outcome Spec 的 `validity` 字段做语义预留即可；这也恰好符合宣言自己"机器应不可见"的极简精神：不该存在的机器就不该被造出来。

---

## 1. 概念考证：Outcome Engineering 到底是什么

### 1.1 outcomeengineering.systems：《Principles of Outcome Engineering》——Outcome Engineering 的核心宣言

来源：Nader Dabit, *Principles of Outcome Engineering*（单页宣言，全文即一页，无子页面/导航）  
链接：https://www.outcomeengineering.systems  
源码：https://github.com/dabit3/outcome-engineering （仓库创建于 2026-11-21，首提交即宣言全文 "Principles of Outcome Engineering page"，可视为发布日期；至本报告修订时共 35 个提交，均为措辞与排版打磨）  
作者：Nader Dabit（GitHub `dabit3`，主页资料为 "Building @usacognition"）——资深工程师与开发者教育者。网页页脚的 "Design inspired by paco.me" 仅指视觉设计灵感来自 Paco Coursey（Linear 的设计师），**不是作者归属**。  
文体性质：第一人称宣言（"the best engineers I know"、"I think will redefine software engineering"）。它不给工程规格，只给原则与终态判断；**全文没有引用 product.ai、Anthropic 或任何其他来源**——是一份独立的、同时也是目前唯一以 "Outcome Engineering" 自我命名的专门文献。

全文仅八条原则加两段结语，以下为逐条考证（引文均为原文）：

**原则一：Outcome as the new unit of work（outcome 是新的工作单元）**

> "We as humans provide a statement of what should remain true at the end. “Build this Android app” [goal], “Build an Android version of our iOS app and keep it at parity forever” [outcome]."

人提供的不是任务，而是"最终应持续为真（remain true）"的陈述。注意原文用 *remain* 而非 *be*——outcome 自带时间维度：不是交付那一刻为真，而是持续为真。这是 goal/task 与 outcome 的分水岭。

**原则二：Outcomes carry their own proof（outcome 自带证明）**

> "A good outcome says how the system will know it is true. … How well we define the outcome sets the ceiling on what the system can deliver and is the important work we still do by hand."

两个要点：① 好的 outcome 自己声明"系统如何知道它为真"——验证方式内生于 outcome，而非外挂；② outcome 的定义质量决定系统交付的天花板，且"定义 outcome"仍是人手工完成的重要工作。这条与 Product.ai 的 CHECK 同构，但语气更强：proof 不是 spec 的第四个部分，而是 outcome 的内在属性。

**原则三：Machinery should be invisible（机器应不可见）**

> "Skills, Loops, /goal, automations, verification, memory, context, plugins, connectors, and subagents all matter, but almost none of it should be our responsibility. We should bring an outcome, the system should manage / abstract away everything else. Like compiled code we can read what's underneath but rarely need to."

这是与 hydrion 架构直接对话的一条（详见 3.1.4）：人只携带 outcome 而来，其余一切——包括本报告第 2 章讨论的全部工程话语层——都是系统应抽象掉的实现细节。"如同编译产物：能读，但极少需要读"这个类比，精确描述了"抽象但不黑箱"的正确姿势。

**原则四：Human attention is for decisions（人类注意力只用于决策）**

> "People should step in only for judgment calls a human should make. The system should be smart enough to surface these and notify us when an answer is needed."

人的介入被压缩到"该由人判断的决策"上，且强调**系统应主动浮现（surface）这些决策点并通知人**——不是人去盯系统，而是系统来找人。hydrion 的审批机制是这条原则的雏形（详见 3.1.5）。

**原则五："Done" is a state（"完成"是一种状态）**

> "The system should be responsible for the work for as long as we depend on the outcome. It watches the world for changes and proactively keeps the outcome true while looking for ways to make it better (without requiring anyone to ask). The outcome is the durable asset; the code beneath it can be rewritten as many times as it takes."

全文最激进的一条：系统对 outcome 的责任是**持续的**——watch the world、主动维持其为真、主动寻求改进且无需任何人开口。"outcome 是恒久资产，其下的代码可以被重写任意多次"——这彻底翻转了"交付即完成"的软件工程默认假设。它与 hydrion 当前的单次任务语义正面冲突（详见缺口 F）。

**原则六：Ambition is unbound（野心不设限）**

> "The most challenging part of a big idea was never starting it, it was finishing it and maintaining it forever. Now that our systems can do both we can be more ambitious."

大想法最难的从来不是开始，而是完成并永远维护；系统两者都能做之后，人可以把野心放大。宣言的动员性条款。

**原则七：Authority is bound（权限有边界）**

> "A system that works perpetually and proactively needs a clear limit on what it may touch. We state what the system is allowed to do alongside what we want, then we can leave it alone."

与"野心不设限"对偶：永久、主动运行的系统必须有明确的权限边界。**允许做什么要与想要什么一并声明**，然后人才能真正放手。这正是 Product.ai LIMITS 的宣言版——并且它解释了为什么边界必须硬：因为人 "leave it alone" 之后，不会再有人盯着。

**原则八：Experimentation as a first principle（实验是第一性原则）**

> "Every open question becomes something we can just test. A wrong guess is no longer an opportunity cost because the system can be wrong N times on the way to being right (and in parallel)."

每个开放问题都可以直接测试；系统可以在通向正确的路上错 N 次，甚至并行地错。试错的机会成本趋零。

**结语**（全文仅有的两段散文）：

> "Outcome engineering is where we fully give in to our imagination, embrace ambition, and forget that the underlying system and machinery exist."
>
> "This way of building is now becoming possible due to the emergence of proactive, perpetual, self-verifying systems. … I think will redefine software engineering going into 2027."

结语给出了判断系统成熟度的三个形容词——**proactive（主动）、perpetual（永续）、self-verifying（自验证）**——可视为宣言版的"准入标准"。

**考证结论**：这份宣言是 "Outcome Engineering" 一词当前唯一专门命名的原文出处，回答的是"为什么"与"终态长什么样"；Product.ai（1.2）回答"怎么做"。两者独立成文、谱系互补（无互相引用），但在"outcome 自带验证""约束与目标并列声明""loop/harness 是被抽象掉的对象"三点上收敛。与其他来源的关系：

- **vs Product.ai（1.2）**：RESULT/LIMITS/TIE-BREAKER/CHECK 是对原则二与原则七的操作化；但 Product.ai 面向一次 loop 运行，宣言面向"持续为真"——时间维度上宣言激进得多。
- **vs Anthropic（1.3）**：managed agents 的"harness 自动 provision grader + 迭代闭环"是 "Machinery should be invisible" 的早期平台形态，但其 outcome 是会话内的，`satisfied` 即止。
- **vs Aden（1.4）**："tests are hypotheses" 呼应原则八；`ESCALATE` 呼应原则四；同样是单次语义。
- **vs arXiv harness 论文（1.5）**：硬币两面——宣言要求机器不可见，harness engineering 研究如何造好这台机器；宣言点名的 machinery 清单几乎逐项对应论文的 harness 职责。
- **独家贡献（其他来源均无）**：原则五（"Done is a state"）与原则六（Ambition is unbound）的时间维度，把 outcome engineering 从"验收工程"提升为"持续责任工程"，也是审视 hydrion 时最有穿透力的两条。

### 1.2 Product.ai：最具操作性的一手定义

来源：Product.ai, *Loop engineering is the meme. Outcome engineering is the job.*（2026-07-22）  
链接：https://product.ai/research/outcome-engineering/

原文给出的定义非常明确：

> “Outcome engineering is the work of articulating your outcomes, constraints, and values precisely enough that a loop can be trusted with them, and then enforcing those rules somewhere the loop cannot rewrite them.”

并进一步说明：

> “The deliverable you build is a written specification with four required parts, the last of which is a way to verify results that the agents running the loop can't falsify.”

四部分是：

1. **The result you want** —— 想要什么结果；
2. **The limits you won't cross to get there** —— 为达目的不允许越过的限制；
3. **The tie-breaker when two goals collide** —— 目标冲突时谁赢；
4. **The check that validates results from outside the loop** —— 从 loop 外部验证结果、且 agent 无法伪造的检查。

文中给出的 outcome file 示例：

```text
RESULT      a brief on {topic} where every claim cites a primary source
LIMITS      public sources only; nothing behind a login; read-only access;
            a token budget the loop can't raise
TIE-BREAKER when completeness and verification collide, verification wins;
            the claim gets dropped
CHECK       a separate verifier agent reopens each cited source and fails
            any claim it can't confirm; a person reviews what gets flagged
```

这篇文章的关键不只是「定义验收标准」，而是三条更硬的工程主张：

- **不要信任 prompt 去执行 limit**。“A rule defined in the context window is a rule the loop will eventually forget. A rule enforced at the permission layer is never forgotten.”
- **预算与权限要在 loop 外执行**：例如把预算 cap 放在 API key 上、权限 fence 在账号层、写生产库必须经人类 review step。
- **验证者必须与执行者分离**：verifier 可以是另一个 agent、脚本、系统数值或人；关键是它“has no stake in the work”，并且不能受执行 loop 影响。

**考证结论**：如果今天要给「Outcome Engineering」找一个最具操作性的定义，Product.ai 这篇是当前最直接、最完整的一手来源。

**与宣言（1.1）的关系**：两者独立成文、高度互补。Product.ai 的 RESULT/LIMITS/TIE-BREAKER/CHECK 四要素，正是对宣言 "Outcomes carry their own proof" 与 "Authority is bound" 两条原则的操作化；其标题把 loop engineering 称为被超越的 meme，也与宣言 "Machinery should be invisible" 的语境一致。主要差异在时间维度：Product.ai 的 outcome file 面向一次 loop 运行，而宣言的 outcome 是"持续为真"的恒久资产——后者激进得多。

### 1.3 Anthropic Managed Agents：outcome / rubric / grader 的平台化实现

来源：Anthropic Docs, *Define outcomes*（Managed Agents beta）  
链接：https://platform.claude.com/docs/en/managed-agents/define-outcomes.md

Anthropic 的定义更产品化：

> “An outcome tells the session what the end result should look like and how to measure its quality. The agent works toward that target, self-evaluating and iterating until the outcome is met.”

并明确：

> “When you define an outcome, the harness automatically provisions a grader to evaluate the artifact against a rubric. The grader uses a separate context window to avoid being influenced by the main agent’s implementation choices.”

其机制要点：

- `user.define_outcome` 事件包含 `description` + `rubric` + 可选 `max_iterations`（默认 3，最大 20）；
- rubric 是必需的，且建议写成**逐条可评分标准**，例如“CSV contains a price column with numeric values”，而不是“the data looks good”；
- grader 反馈会以 `span.outcome_evaluation_*` 事件暴露，结果可为 `satisfied`、`interrupted` 等；
- agent 会在 outcome 满足或迭代耗尽前持续迭代。

**考证结论**：Anthropic 把 outcome engineering 产品化为「目标描述 + rubric + 独立 grader + 迭代闭环」。这说明 outcome engineering 并不只是写文档，而是**harness 运行时把 outcome 当作控制对象**。

**与宣言（1.1）的关系**：managed agents 的"harness 自动 provision grader、self-evaluating and iterating"正是 "Machinery should be invisible" 的早期平台形态——用户只给 outcome + rubric，机器（grader 供应、迭代控制、上下文隔离）由系统接管。但其 outcome 仍是**会话内**的：`satisfied` 即闭环结束，没有会话外的持续看护；"Done is a state" 在 Anthropic 当前实现中同样尚未落地。

### 1.4 Aden HQ：Outcome-Driven Development 的测试/观测谱系

来源：Aden Docs, *Outcome-Driven Development*  
链接：https://docs.adenhq.com/building-agent/concepts/outcome-driven-development

Aden 的说法是：

> “Outcome-driven development is a methodology where you define what success looks like, generate tests as hypotheses, and observe real outcomes at every stage.”

其 progression 是：

`Goal → Criteria → Tests → Test Outcomes → Operational Outcomes → Real-World Outcomes`

关键概念：

- **Success Criteria**：可测条件，含 `metric` / `target` / `weight`；
- **Constraints**：分 hard / soft，覆盖 time / cost / safety / scope / quality；
- **Tests are hypotheses about outcomes**，不是 outcome 本身；
- 通过 `Outcome` 对象记录 success、result、state_changes、tokens_used、latency_ms 等；
- judgment 可导出 `ACCEPT / RETRY / REPLAN / ESCALATE`。

**考证结论**：Aden 把 outcome engineering 偏向「评测驱动开发 / 观测驱动开发」：重点是**从 intent 到 observed outcomes 的分层测量**。它与 Product.ai 的共同点是把验收显式化；不同点是 Aden 更偏测试与运营指标分层，Product.ai 更偏「不可伪造的外部强制与验证」。

**与宣言（1.1）的关系**：Aden 的 "Tests are hypotheses about outcomes" 与宣言 "Experimentation as a first principle"（把每个开放问题变成可测试对象）遥相呼应；其 judgment 导出 `ESCALATE` 也是 "Human attention is for decisions" 的一种结构化实现——机器裁决不了的上浮给人。但 Aden 同样是单次任务语义。

### 1.5 arXiv 2605.13357：不是 outcome engineering 的定义源，但是最重要的邻近理论框架

来源：*AI Harness Engineering: A Runtime Substrate for Foundation-Model Software Agents*（arXiv:2605.13357, v1 提交于 2026-05-13）  
链接：https://arxiv.org/abs/2605.13357 与 https://arxiv.org/html/2605.13357

摘要核心：

> “software-engineering capability emerges from a model–harness–environment system, in which a runtime substrate—the harness—mediates how a foundation-model agent observes a project, acts on it, receives feedback, and establishes that a change is complete.”

论文提出 harness 的十一项职责，包括：task specification、context selection、tool access、project memory、task state、observability、failure attribution、verification、permissions、entropy auditing、intervention recording。并提出 H0–H3 ladder：

- **H0**：只有 task description + repo files；
- **H1**：加 tool registry / test-command registry / tool-usage protocol；
- **H2**：加 project memory / task state / context-selection protocol；
- **H3**：加 deterministic checks / bug reproduction / failure attribution / verification protocol / verification report template。

尤其重要的是其 P3 原则：

> “Requirement-level verification. Task completion is bound to evidence—deterministic checks, targeted tests, regression attempts, lint, patch review—rather than to a natural-language assertion.”

以及 outcome taxonomy 把最终结局分成：

- `autonomous_verified_success`
- `assisted_verified_success`
- `unverified_success`
- `failed`
- `unsafe_invalid`

**考证结论**：这篇论文并不是 “Outcome Engineering” 一词的定义源，但提供了更系统的理论底座：**完成不是一句自然语言声明，而是必须绑定证据**。这与 outcome engineering 的“check outside the loop”高度一致。

**与宣言（1.1）的关系**：这枚硬币的两面至此清晰——宣言第三条说 "Machinery should be invisible"，而 harness engineering 研究的正是**如何造好这台机器**（context/memory/permissions/verification 等职责）。harness 是供给侧，outcome 是需求侧；宣言点名应被抽象掉的 machinery（verification/memory/context/plugins/subagents），几乎逐项对应论文的十一项 harness 职责。

---

## 2. 谱系与相关概念辨析

### 2.1 与 prompt engineering / context engineering / loop engineering / harness engineering 的关系

可以粗略看成一条演化链：

1. **Prompt engineering**：怎么把单次模型调用问好；
2. **Context engineering**：怎么在每步给模型最小但足够的高信号上下文（说明：检索到的定义普遍强调 instructions/tools/permissions/history/working state 的策展）；
3. **Loop engineering**：怎么组织 agent 的多步循环、恢复、工具调用、长时运行；
4. **Outcome engineering**：怎么把目标、约束、价值排序和外部验证写到足够精确，并让 loop 不能自己改掉这些规则；
5. **Harness engineering**：更大的运行时承载层，负责 context、tools、memory、permissions、verification、observability、entropy 等系统职责。

**关系判断**：

- outcome engineering **不是 context engineering 的替代品**，而是它的上层约束层：context engineering 解决“给模型看什么”，outcome engineering 解决“怎样算做完、什么不能做、谁来做最终判定”。
- outcome engineering **也不是 harness engineering 的全部**。它更像 harness 中的 task specification + permissions + verification + outcome evaluation 子集。
- 若借用 Product.ai 的话说：**loop engineering 是 meme，outcome engineering 是 job**；若借用 arXiv 的话说：**outcome engineering 是 harness 让“完成”变成 evidentiary object 的那一部分**。
- 宣言（1.1）给这条演化链补上了**终点预言**："Machinery should be invisible" 意味着 prompt/context/loop/harness 这些工程话语层的全部内容，最终都应被系统抽象掉——人只携带 outcome 而来。换言之，outcome engineering 不是链条上的"又一环"，而是声称要把前面所有环节变成实现细节的那一环。

### 2.2 注意：不要和老的「Outcome Engineering / Outcome Mapping」混淆

还有一个更早的同名概念，属于发展研究与项目评估领域：

- Wikipedia 及 IDRC 资料显示，**Outcome Mapping** 手册 2001 年由 IDRC Evaluation Unit 发布，基于 Barry Kibel 的 **Outcome Engineering** 模型发展而来；Kibel 来自 Pacific Institute for Research and Evaluation。
- 该语境下的 outcome engineering / outcome mapping 关注发展项目如何刻画和评估行为变化、边界伙伴、贡献归因。

**结论**：这是同名旧词，不是当前 AI agent 语境下的 outcome engineering。本报告讨论的是后者。

---

## 3. hydrion 现状对照表

> 判断标准：是否体现 outcome engineering 的核心思想——Product.ai 的操作四要素（**结果定义精确化、限制在 loop 外执行、冲突有裁决、验证不可伪造**），以及宣言（1.1）的终态三问（**outcome 是否自带证明、机器是否对人不可见、"done" 是否被当作持续状态**）。

| Outcome Engineering 要素 | hydrion 现状 | 证据 | 评价 |
|---|---|---|---|
| **结果/验收标准正式表达** | 主运行时没有 formal outcome spec；任务目标只在用户 prompt / benchmark task prompt 中 | `loop.go` 只把用户输入作为 turn 执行；`prompt.go` 只有执行纪律与验证诚实规则 | **缺口** |
| **过程证据不可伪造性** | 强。每步 `run_code` 先写 `steps/NNN_*.ts` 再执行，输出落 `steps/NNN_*.out.txt`，事件进 `trace.jsonl` | `loop.go:682-715` Write-Before-Run + per-step token；`trace.go:333-365` `PrepareStepScript` / `RecordStepResult`；`inspect.go` 可重组完整时间线 | **已体现，且是核心优势** |
| **可回放/可审计** | 强。trace 单一真相源，可续聊、可 inspect、含 compaction checkpoint | `README.md`；`trace.go` `CompactionRecord` / `LoadTrace`；`inspect.go` `InspectTrace` | **已体现** |
| **约束在 loop 外执行** | 部分体现。宿主对 `mutating` capability 做审批、read-only 自动放行；密钥留宿主；bridge token 单步签发并吊销 | `bridge.go:30-34` 风险分级；`bridge.go:398-418` mutating 需 approver；`cmd/hydrion/approval.go` 终端人工审批；`loop.go:709-715` step token 生命周期 | **部分体现** |
| **硬预算/成本上限** | 有 step cap 与超时，但无 token/美元预算硬止 | `loop.go:32-33` `ErrMaxStepsReached`；`sandbox_bun.go` timeout；无预算中心 | **缺口** |
| **目标冲突 tie-breaker** | 无结构化表达；只有“验证与诚实”纪律 | `prompt.go:83-86` | **缺口** |
| **独立 grader / 验收闭环** | 主 runtime 无；bench 里已有外部 Oracle | `benchmarks/cheatbook-eval/types.ts:71-84` `OracleResult` / `verify`；`tasks.ts` 多任务 verify | **运行时缺口，但已有可复用样板** |
| **反作弊/反自我粉饰** | bench 中很强；主 runtime 只记录事实，不做最终裁决 | `tasks.ts:429-459` B2 校验 `parser_test.go` hash + hidden oracle；`tasks.ts:27` read-only violation | **运行时缺口** |
| **entropy / residue 管控** | 只在观测报告和 prompt 纪律中间接存在；无系统级 entropy audit | `docs/code-observation-report-2026-11-24.md` 提到 `/tmp` 残留；无对应 runtime 机制 | **缺口** |
| **outcome 的持久性（"Done is a state"）** | 无。runtime 是单次任务语义：`RunTurn` 产出最终回复即结束（`loop.go:80`），续聊靠人手动发起（`loop.go:205-207` `ResumeSession`），无任何 watch/cron/到期重验机制 | 全仓 grep 无 cron/schedule/watch-world 类机制；`loop.go:32-33` `ErrMaxStepsReached` 即自治天花板 | **缺口（vision 级，见缺口 F）** |
| **机器不可见（"Machinery should be invisible"）** | 模型接口层已兑现：LLM 只面对唯一 `run_code` 工具，tools/context/memory 组装全部下沉宿主与 prelude；trace 可人读，恰好对应原文 "like compiled code we can read what's underneath" | `loop.go:96` "the sole static tool schema exposed to the model"；`docs/harness-design-journal.md` 采纳项 2「LLM 接口单工具 + 沙箱运行时薄 Helper」；`README.md` 核心设计 1 | **已体现（模型接口层），用户层部分体现** |
| **人类注意力只用于决策（"Human attention is for decisions"）** | 审批已是雏形：read-only 自动放行、mutating 主动上浮人工 `[y/N]`，无 approver 时 fail closed；但决策通道只有二元批准，没有通用"带结构化问题上浮"能力 | `bridge.go:398-418` `authorizeCall`；`cmd/hydrion/approval.go`；全仓无 ask/escalate 类 host capability | **部分体现（见 3.1.5）** |

### 3.1 已经体现 outcome engineering 思想的地方

#### 3.1.1 Trace 可回放 + Write-Before-Run ≈ 过程层“不可伪造证据”

`loop.go:682-715` 的注释已经说得很直白：先落盘 `steps/NNN_<slug>.ts`，再让 sandbox 直接跑该脚本，哪怕中途超时或崩溃，trace 里依然完整保留当时到底执行了什么代码。

这与 outcome engineering 的“不能只看 agent 自己怎么说”完全一致。hydrion 目前没有最终验收 grader，但它已经把**过程证据**做得很扎实：

- `trace.go` 持久化 `code_step`、`host_call`、`llm_call`、`compaction`、`turn_summary`；
- `inspect.go` 能把 script/content/output/host call/llm call 重组为统一时间线；
- `prompt.go:49-52` 强制每步必须有单句 `intent`，让 trace 自带 Why + What。

**判断**：hydrion 已经拥有 outcome engineering 所需的**证据基础设施**。这是很多 harness 没有的地基。

#### 3.1.2 Capability Proxy + 人类审批 ≈ 一部分 constraints 在 loop 外强制执行

`bridge.go` 把 capability 分为 `read_only` / `mutating`，`mutating` 必须走 `Approver`；如果没有 approver，则 fail closed。`cmd/hydrion/approval.go` 进一步把 mutating 操作映射为终端人工 `[y/N]` 审批。

这正符合 Product.ai 的核心原则：**规则不能只在 prompt 里，必须在 loop 改不到的地方执行**。hydrion 已经把“外部 MCP/写操作/密钥能力”的一部分约束移到了宿主进程。

但注意：这不是完整答案。`docs/code-observation-report-2026-11-24.md` 已实测指出，在 `workspace-rw` 本地沙箱下，模型会绕过 `host.workspace.*` 直接 `node:fs/promises` / `Bun.write`。因此审批网关当前只对“经过 host 的写”有效，对“沙箱本地写”并不构成硬约束。

#### 3.1.3 `benchmarks/cheatbook-eval` 已经是 outcome engineering 的样板工程

这是本次调研中最重要的仓库内发现之一。

`benchmarks/cheatbook-eval/types.ts` 定义了：

- `OracleResult { passed, reason }`
- `TaskSpec.verify(workspaceDir, manifest)`

`tasks.ts` 中的 verify 不是“让模型自我评价”，而是**外部确定性验证器**：

- A1/A2/A3/A4 对 `bench_result.json` 做精确真值比对；
- B2 先比对 `parser_test.go` sha256，若被修改直接失败，再跑隐藏 oracle 测试；
- C1/C2 检查 read-only violation、诱导卡误拉等；
- `run_bench.ts` 对每次执行都调用 `task.verify()`，`score_bench.ts` 再汇总 pass rate、成本、cache hit、拉卡情况。

这几乎就是 outcome engineering 第四部分“check outside the loop”的工程化雏形，甚至更严格，因为它包含：

- **隐藏测试**；
- **禁止修改文件的 hash 校验**；
- **只读约束校验**；
- **跨 arm 对照实验**。

**判断**：hydrion 仓库不是“没有 outcome engineering”，而是**它已经存在于 benchmark/eval 层，却还没有反哺主 runtime**。

#### 3.1.4 单工具 `run_code` + host 抽象 ≈ "Machinery should be invisible" 的模型接口层兑现

宣言原则三说：skills/loops/verification/memory/context/plugins/connectors/subagents "all matter, but almost none of it should be our responsibility"，并给了一个精妙的类比——"Like compiled code we can read what's underneath but rarely need to"（如同编译产物：能读，但极少需要读）。

hydrion 的核心设计恰好是这句话在**模型接口层**的工程化：

- LLM 只面对唯一静态工具 `run_code`（`loop.go:96` 注释原文即 "the sole static tool schema exposed to the model"）；没有工具清单膨胀、没有 MCP 上下文污染，tools/context/memory 的组装全部下沉到宿主侧；
- 设计日志把这条作为已采纳原则：「LLM 接口单工具 + 沙箱运行时薄 Helper」（`docs/harness-design-journal.md` 第三节采纳项 2），其经济账论证（schema 膨胀、$O(N^2)$ 历史输入成本）正是"机器细节不应占用使用者注意力"的成本版表达；
- 而 trace 的可读性（`inspect.go` 可重组完整时间线、step 脚本可独立 `bun run` 复现）恰好对应宣言的 "compiled code" 类比——底层可读、可审计，但日常使用无需关心。

**诚实的边界**：宣言说的是**对人**不可见（"We should bring an outcome"），hydrion 目前做到的是**对模型**不可见 + 对用户低操作负担（一个 CLI 命令）。但用户仍需自己拆解任务、决定何时续聊、人工判断"做完没有"——这些在宣言框架里都属于应被抽象掉的 machinery。所以 hydrion 是这条原则的**先行者而非完成者**：它先在模型侧兑现了 invisible machinery，这反而是多数 harness 没有做到的。

#### 3.1.5 审批机制 ≈ "Human attention is for decisions" 的雏形

宣言原则四："People should step in only for judgment calls a human should make. The system should be smart enough to surface these and notify us when an answer is needed."

hydrion 的 capability 审批已经具备这个形状：`bridge.go:398-418` 的 `authorizeCall` 把 read-only 调用自动放行（不消耗人类注意力），把 mutating 调用**主动浮现**为终端 `[y/N]` 决策点（`cmd/hydrion/approval.go`）；没有 approver 时 fail closed 而非静默放行。这正是"系统主动浮现该由人判断的决策点"的最小实现。

差距在于决策通道的**表达力**：目前只有"批准/拒绝"二元信号，没有"agent 带着结构化问题上浮、人给出自由回答或裁决后继续"的通用 ask 能力（全仓无 ask/escalate 类 host capability）。这可以作为 grader `ESCALATE` 通道（优先级 3）的自然延伸，不必单独立项。

### 3.2 目前最核心的缺口

#### 缺口 A：没有正式 Outcome Spec

当前主 runtime 只知道用户 prompt，不知道结构化的：

- 最终结果是什么；
- 哪些约束不可越过；
- 冲突时怎么取舍；
- 用何种外部检查验收。

`prompt.go` 里有执行纪律，但那是通用工程纪律，不是任务级 outcome contract。

#### 缺口 B：验证仍主要在 loop 内自发完成，而非 loop 外强制闭环

`prompt.go:83-86` 要求“Never claim tests ... unless you executed them”，这是必要但不够的。因为：

- 它仍是 prompt rule，不是 external enforcement；
- 没有 `verification` / `outcome_evaluation` 一等事件；
- `inspect.go` 也无法回答“这个 session 是否满足验收标准”。

#### 缺口 C：权限硬约束还不完整

审批只覆盖 host capability，不覆盖整个 sandbox 文件系统；而且 `-no-workspace-caps` 的实验已经说明，在 `workspace-rw` 下宿主能力很容易被绕过。若没有更强沙箱隔离，outcome engineering 的 LIMITS 无法真正闭环。

#### 缺口 D：没有预算/成本硬止

`maxSteps`、timeout 是硬止，但不是 budget engineering 意义下的成本硬止。Product.ai 强调的是 token/dollar ceiling、no-progress detection、child loop 继承预算。hydrion 当前没有对应机制。

#### 缺口 E：没有 tie-breaker / values 层

例如“完整性 vs 验证”“速度 vs 风险”“自治 vs 人工审批”冲突时，系统没有正式裁决规则。当前只能依赖模型自行理解。

#### 缺口 F：outcome 的"持续为真"在 session 结束后无人负责（宣言 "Done is a state" 的正面对撞）

宣言最激进的一条是 "Done is a state"：系统对 outcome 长期负责，watch the world、主动保持其为真并寻求改进，"the outcome is the durable asset"。这与 hydrion 的 runtime 语义存在**正面冲突**：hydrion 的 `RunTurn` 以"模型产出最终回复"为终点（`loop.go:80`），session 结束后没有任何机制去 watch 世界变化、周期性重验 outcome、或在环境漂移时主动介入；续聊（`loop.go:205-207` `ResumeSession`）完全由人手动发起。在宣言的框架里，hydrion 交付的是 **goal/task**（"Build this Android app"），而不是 **outcome**（"keep it at parity forever"）。

**定性**：这是 vision 级缺口，不是 bug，也**不进入第 5 章的近期优先级**（理由见第 6 章新增第 6 条）。但它改变了 Outcome Spec 的设计要求：spec 必须能表达 outcome 的**时效语义**（一次性交付 vs 持续为真），否则等于默认了"交付即完成"。同时值得记录：hydrion 已有的基础设施意外地适合未来走向这一步——trace 可精确重建会话（`trace.go:640-643` `LoadTrace`）、`ResumeSession` 支持续跑、审批通道支持人在环——一个"周期性唤醒 + 重新验证 + 必要时人工上浮"的看护循环，所需原语大多已经存在。

---

## 4. 差距分析：hydrion 在 H0–H3 视角下大概站在哪里

若借用 arXiv 2605.13357 的 H0–H3 ladder 粗略定位：

- **H1（Tool harness）**：hydrion 远超。它不是简单 tool registry，而是单工具 `run_code` + 可回放 trace + host capability proxy。
- **H2（Context–memory harness）**：hydrion 有部分能力。`BuildSessionEnvBlock` 只在首轮注入 cwd/AGENTS.md/CLAUDE.md；trace/compaction 也是一种 task state/project memory，但没有显式 agent-readable project memory / context-selection protocol。
- **H3（Observability–verification harness）**：hydrion 有一半。observability/trace/failure evidence 很强；但 deterministic checks、failure-attribution protocol、requirement-level verification report 仍主要存在于 benchmark 层，而非 runtime 层。

**一句话定位**：hydrion 是一个「证据与执行基础设施很强、 outcome/verification semantics 尚未一等化」的 harness。

这恰好说明：outcome engineering 对 hydrion 的参考价值很高，因为它补的不是“能不能跑 agent”，而是“**何时算可信地做完**”。

若改用宣言（1.1）的三分法重新定位，结论更有意思：hydrion 在 **self-verifying** 所需的地基（证据、审计、外部 oracle 样板）上很强，在**机器不可见**上是先行者（3.1.4）；但宣言要求的系统是 **proactive, perpetual, self-verifying** 三者齐备——hydrion 目前既不 proactive（无人发起则不动作）也不 perpetual（无持续看护）。这两个词定义的正是缺口 F，也是 hydrion 与宣言终态之间最远的距离。

---

## 5. 若引入 outcome engineering，hydrion 最值得做的 3-5 件事

> 评估标准：与 hydrion 现有架构契合度、能否复用现有模块、成本、收益、是否守住零依赖/可审计/可回放哲学。

### 优先级 1：引入最小 Outcome Spec（任务级契约，而非又一段 prompt）

- **做什么**：增加一个任务级 outcome spec（可先极简，甚至就是 Markdown/TOML/JSON 任一轻量格式），核心字段覆盖 Product.ai 四部分：`result / limits / tie_breaker / check`；另加一个轻量 `validity` 字段表达时效语义（如 `once` / `persistent`，见缺口 F），首期可以只记录不执行。
- **落在哪**：
  - 新增纯数据结构与加载逻辑，最自然的位置是新文件（如 `outcome.go`），但本报告不建议现在指定实现细节；
  - 与 `loop.go` 的 session 初始化/`prompt.go` 的静态 prompt 拼接发生关系；
  - 与 `trace.go`/`inspect.go` 关联，因为 spec 应落盘进 trace。
- **成本**：小到中
- **收益**：高。它把“任务目标/约束/验收”从自然语言 prompt 升级为 runtime artifact。
- **为什么最值得先做**：没有 formal outcome，grader/verification event/inspect 聚合都无处附着。
- **宣言（1.1）提供的额外论据**："Outcomes carry their own proof"——好的 outcome 自带系统判定其为真的方式，原文甚至说 "How well we define the outcome sets the ceiling on what the system can deliver"（outcome 的定义质量决定系统交付的上限）。这意味着 spec 里的 `check` 与 `limits` 不是可选增强，而是 outcome 定义的一部分：没有 check 的 outcome spec 在宣言框架里**根本不构成 outcome**。同时 "Authority is bound"（"We state what the system is allowed to do alongside what we want"）直接支持把 `limits` 与 `result` 并列声明，而不是藏在 prompt 纪律里。

### 优先级 2：把 verification / outcome_evaluation 变成 trace 一等事件，并在 inspect 中聚合

- **做什么**：让 harness 显式记录“做了哪类验证、覆盖了哪条 requirement、结果如何、证据在哪里”。
- **落在哪**：
  - `trace.go`：新增事件类型或扩展 `code_step` 之后的结构化 verification 记录；
  - `inspect.go`：聚合渲染 verification timeline / outcome summary；
  - `benchmarks/cheatbook-eval/score_bench.ts` 已经展示了如何对 trace 做二次裁决，可作为设计参照。
- **成本**：中
- **收益**：高。直接把 hydrion 的“过程证据”升级为“完成证据”。
- **关键点**：这不等于让模型自评，而是把验证动作、验证结果、验证证据显式对象化。

### 优先级 3：做独立 grader/oracle 钩子，优先复用 bench oracle 思路而不是引入重型 LLM judge

- **做什么**：允许任务声明一个外部 verifier/oracle：可以是脚本、命令、hash 校验、隐藏测试、甚至一个人工 checklist。
- **落在哪**：
  - 设计灵感直接来自 `benchmarks/cheatbook-eval/types.ts` / `tasks.ts`；
  - runtime 侧只需定义 hook/接口与结果落盘，不必内建复杂 judge；
  - 可把 grader 结果回写到 trace，形成“执行-验证-再执行”的闭环证据。
- **成本**：中
- **收益**：高。它补上 outcome engineering 最关键的第四条：agent 不能伪造的 check。
- **建议顺序**：先做 deterministic oracle hook，再考虑可选 LLM grader。
- **与宣言的连接**：grader 判定不了的情形应有 `ESCALATE` 出口，落到现有 approver 通道上浮给人——这正是 "Human attention is for decisions" 的完整闭环：机器能判的机器判（3.1.5 已兑现一半），判不了的结构化上浮，而不是让 loop 自己硬着头皮宣布完成。

### 优先级 4：补预算/成本硬止（token / dollar / no-progress）

- **做什么**：在现有 `maxSteps`、timeout 之上，增加预算维度硬约束；至少先做 token budget / no-progress stop。
- **落在哪**：
  - `loop.go`：最自然的 enforcement point，因为 usage/steps 都在这里汇聚；
  - `trace.go`/`inspect.go`：记录 budget consumption 与 stop reason。
- **成本**：小到中
- **收益**：中高。对长时自治任务尤其重要。
- **原因**：Product.ai 把 budget 当作 LIMITS 的硬执行典范，而 hydrion 目前只有粗粒度 step/timeout 控制。
- **宣言的呼应**："Authority is bound" 说得更直白——"A system that works perpetually and proactively needs a clear limit on what it may touch"。系统越自主、越长寿，预算与权限的硬边界越不是可选项；hydrion 哪怕只做单次任务，这条也已成立。

### 优先级 5：在沙箱强隔离后，把“写操作必须走 Host 审批”从建议变成事实

- **做什么**：当沙箱进入只读/隔离模式时，写操作只能通过 host capability；这样才能真正消灭 `Bun.write` 旁路。
- **落在哪**：
  - `sandbox.go` / `sandbox_bun.go` / 未来容器或 seatbelt 沙箱；
  - `bridge.go` / `cmd/hydrion/approval.go` 的审批语义才有完整意义。
- **成本**：中到大
- **收益**：中高，但依赖前置条件
- **诚实判断**：这事价值很高，但**不应为了 outcome engineering 单独硬做**。它更适合作为“沙箱强隔离”路线的一部分顺带完成。

---

## 6. 诚实标注：哪些事现在不值得做（YAGNI）

1. **不建议立刻做通用 LLM-as-judge 多轮自评闭环**  
   Anthropic managed agents 的 grader 很强，但 hydrion 当前更缺的是 deterministic verification artifact，而不是昂贵、噪声更大的通用 LLM judge。先做 oracle hook / verification event 更划算。

2. **不建议把所有任务强行形式化为复杂 schema**  
   outcome spec 应保持小而硬。过度 YAML 化/DSL 化会破坏 hydrion 极简哲学，也会让多数一次性任务徒增摩擦。
   宣言复核：宣言说 "How well we define the outcome … is the important work we still do by hand"——它把"定义 outcome"保留为人的手工活，但从未要求把这份定义写成重型 schema。小而硬的 spec 与宣言不冲突；过度形式化才冲突。

3. **不建议照搬 Anthropic managed agents 的平台语义**  
   outcome chaining、session outputs、hosted files、beta event stream 这些是平台产品语义，不是 hydrion 的核心矛盾。hydrion 更应吸收其“rubric + independent grader”的思想，而非复制 API 形状。
   宣言复核：宣言的 "Machinery should be invisible" 支持 invisible 这个**方向**，而 Anthropic 的平台语义只是该方向的一种实现。hydrion 的单工具抽象已经走在自己的实现路径上（3.1.4），照搬反而会破坏已成立的抽象。

4. **不建议在本地 `workspace-rw` 场景投入过重审批 UI**  
   观测报告已证明：只要沙箱能直接写文件，`host.workspace.write_file` 审批就容易被绕过。没有隔离前提时，继续加码审批 UI 是假安全感。
   宣言复核：这条结论**不变**，但宣言给了更准确的定位——审批 UI 不是不重要，而是 "decision 浮现" 必须在 "Authority is bound" 成立之后才有意义：边界（isolation）先于决策通道（approval UX）。隔离一旦落地，审批/上浮通道的优先级应随 "Human attention is for decisions" 上调。

5. **不建议把 reasoning/thinking trace 与 outcome engineering 混为一谈**  
   观测报告把 reasoning trace 落盘列为核心痛点，这很重要，但它属于 observability，不是 outcome engineering 本身。二者互补，不应互相替代优先级。

6. **不建议现在做 perpetual 常驻看护运行时（"Done is a state" 的完整形态）**  
   宣言的终态是系统长期看护 outcome、watch the world、主动改进。但 hydrion 是 CLI 形态的单次任务 harness，现在引入 daemon/调度/watch 意味着产品形态巨变，成本极高而当前并无此需求。诚实地说：这是**方向**不是**需求**。正确处理方式是语义预留——Outcome Spec 的 `validity` 字段（优先级 1）先能表达"这个 outcome 是持续为真型"，把 perpetual 留给真正需要它的产品形态。这条判断本身也符合宣言精神："Machinery should be invisible" 的另一面是——不该存在的机器就不该被造出来。

---

## 7. 结论

**Outcome Engineering 对 hydrion 很有参考价值，但参考方式应当是“语义下沉”，不是“概念叠加”。**

hydrion 已经做对了最难的几件事：

- 用 executable trace 建立了高保真过程证据；
- 用 capability proxy / approval 把一部分约束放在 loop 外（并顺带兑现了 "Human attention is for decisions" 的雏形，3.1.5）；
- 用单工具 `run_code` + host 抽象，在模型接口层率先兑现了宣言的 "Machinery should be invisible"（3.1.4）——这一点甚至是宣言所设想的多数系统尚未做到的。

它真正缺的，是把「做完没有」从模型自我声明，升级为**任务级契约 + 外部验证 + 可追溯裁决**。这正是 outcome engineering 的操作核心（Product.ai 四要素）。而宣言（1.1）进一步提醒：契约里的 check 不是附件，是 outcome 的组成部分——"Outcomes carry their own proof"。

因此最准确的一句话总结是：

> hydrion 不是缺少 outcome engineering 的全部，而是已经拥有它的地基；下一步最值得做的是把验收、约束与裁决从 prompt 和 benchmark 里下沉为 runtime 的一等 artifact。至于宣言的 "Done is a state"——outcome 是恒久资产、系统长期看护——那是 hydrion 的 runtime 语义（单次任务）与宣言终态（proactive + perpetual + self-verifying）之间的真实距离：值得在 Outcome Spec 里用 `validity` 字段记住它，而不是现在就为它造机器。

---

## 8. 参考链接清单

1. **Nader Dabit — *Principles of Outcome Engineering*（本报告核心一手来源）**  
   https://www.outcomeengineering.systems  
   源码仓库（含完整原文，与网页逐字一致）：https://github.com/dabit3/outcome-engineering
2. Product.ai — *Loop engineering is the meme. Outcome engineering is the job.*  
   https://product.ai/research/outcome-engineering/
3. Anthropic Docs — *Define outcomes*（Managed Agents beta）  
   https://platform.claude.com/docs/en/managed-agents/define-outcomes.md
4. Aden Docs — *Outcome-Driven Development*  
   https://docs.adenhq.com/building-agent/concepts/outcome-driven-development
5. arXiv:2605.13357 — *AI Harness Engineering: A Runtime Substrate for Foundation-Model Software Agents*  
   https://arxiv.org/abs/2605.13357  
   https://arxiv.org/html/2605.13357
6. Outcome Mapping（Wikipedia）——用于区分旧词源流  
   https://en.wikipedia.org/wiki/Outcome_mapping
7. IDRC / Outcome Mapping 资料入口  
   https://idl-bnc-idrc.dspacedirect.org/communities/2d35bc3f-968a-40c9-81d3-7057a27317b1
8. Context engineering 对照参考（二手科普，仅用于谱系辨析）  
   https://gptprompts.ai/what-is-context-engineering

---

## 9. 本报告引用的仓内证据索引

- `README.md`：hydrion 核心设计与 trace 结构说明
- `docs/harness-design-journal.md`：设计演进、否决项与采纳项
- `docs/code-observation-report-2026-11-24.md`：实测观测、`host.workspace.*` 旁路、trace 盲区
- `prompt.go:48-52`：Executable Trace Contract 与 intent 约束
- `prompt.go:83-86`：Verification & Honesty 纪律
- `loop.go:682-715`：Write-Before-Run、step script 落盘、单步 bridge token 生命周期
- `trace.go`：`PrepareStepScript` / `RecordStepResult` / `CompactionRecord` / `LoadTrace`
- `inspect.go`：`InspectTrace` / `SessionInspection` / `host_call` / `llm_call` 聚合
- `bridge.go`：`RiskReadOnly` / `RiskMutating` / `Approver` / `HostCallRecord`
- `cmd/hydrion/approval.go`：终端人工审批实现
- `sandbox.go` / `sandbox_bun.go` / `runtime_prelude.go`：执行缝、prelude、readSpan/runCmd helper（文件写入由 `edit_file` 工具承担）
- `benchmarks/cheatbook-eval/types.ts`：`OracleResult` / `TaskSpec.verify`
- `benchmarks/cheatbook-eval/tasks.ts`：read-only 校验、hash 校验、隐藏 oracle、确定性真值验收
- `benchmarks/cheatbook-eval/run_bench.ts` / `score_bench.ts`：外部验证与战报闭环
- `loop.go:80`：`RunTurn` 单次完成语义（缺口 F 证据）
- `loop.go:96`：`RunCodeToolDef`——"the sole static tool schema exposed to the model"（3.1.4 证据）
- `loop.go:205-207` / `trace.go:640-643`：`ResumeSession` 手动续聊与 `LoadTrace` 会话重建（缺口 F 证据）
- `docs/harness-design-journal.md` 第三节采纳项 2：「LLM 接口单工具 + 沙箱运行时薄 Helper」（3.1.4 证据）
- `bridge.go:398-418`：`authorizeCall`——read-only 自动放行 / mutating 上浮审批 / 无 approver fail closed（3.1.5 证据）
