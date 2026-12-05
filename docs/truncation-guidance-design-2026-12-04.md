# 截断引导改进设计（草案）

日期：2026-12-04 · 状态：方案 A 已实现并通过全仓测试；L3 探针已就绪，尚未运行（需 API key）

实施记录：
- A 已落地（trace_format.go），旧占位符断言已同步（p0_truncation_test.go、trace_replay_test.go）。
- 实测基线：30 KB 输出的被省略段需 6 页 ref 才能读完，H2 有数据支持；H1、H3 仍未验证。
- L3 探针目前只含 baseline / A / A+C 三个臂；B2 要改 maxRefInspectBytes 常量，运行时无法切换，需单独实验。
- 遗留：trace_format.go 中 noopTraceSink 两行的 gofmt 对齐问题来自已有的未提交改动（RecordModeChange），不是本次引入，未改动。

## 1. 观测（样本极小，仅方向性）
- 本地 5 个 session / 17 个 turn，search_history 真实调用 0 次。
- 两次输出超 12 KiB（22,472 B / 30,475 B）被截断，agent 都是改写后重跑，没有按提示翻页。

## 2. 已核实的代码事实
1. 截断常量：trace_format.go:18-20，12 KiB = 头 9 KiB + 尾 3 KiB。
2. 提示文本：trace_format.go:292，start_line/end_line 只是占位符，agent 得自己猜行号。
3. 行号错位：formatStepOutputFile 在 stdout 前写了 6 行头（4 行元数据、空行、--- stdout ---），stdout 第 N 行 = 文件第 N+6 行；ref 按整个文件编号。
4. 翻页成本：ref 默认 80 行、最多 200 行，单页字节上限 4096（search_snippet.go:20-22）。30 KB 输出被省略约 18 KB，至少约 5 页。
5. 现有断言：p0_truncation_test.go:69 和 :89 精确匹配了提示全文，改文案要同步更新。

## 3. 假设（均未验证）
- H1：占位符让翻页比重跑更贵（先猜行号，还可能差 6 行）。
- H2：单页 4 KB 使翻页要 5 次以上往返，重跑只要 1 次。
- H3：提示把 search_history 当并列选项，而不是默认下一步。

## 4. 设计（每层可单独开关）
- A 精确坐标：提示直接写被省略区间的文件行号。取保守口径：起点 = s[:headEnd] 的换行数 + 1，终点 = s[:tailStart] 的换行数 + 1，各加 6 转成文件行号；omittedLines 的现有计数不变。stderr 的偏移是 6 + stdout 行数 + 2，单独计算。
- B 降低翻页成本：B1 提示写明预计页数；B2 放宽 steps/*.out.txt 的单页字节上限（取值待定，要权衡上下文开销）。
- C 堵住重跑：提示写明重跑同一命令仍会被截断，应在脚本内过滤或聚合后再输出。
- D 提示词：prompt.go:25 的 searchHistoryToolGuideline 补一句截断后的默认下一步。

## 5. 验证
### L1 确定性单测（进 CI）
- 往返：构造带哨兵行的 >12 KiB stdout，走 FormatToolResult，解析提示里的行号，用 SearchSessionHistory(ref) 读回，断言哨兵出现且不差 6 行。
- stderr 截断、空 stdout、无尾换行各一例。
- 翻完全部页能还原全部被省略行。
- 现有 UTF-8 与 scrub 测试保持通过。
### L2 机制测试
- fakeModel + fakeSandbox 驱动 Session，确认截断结果里的 ref 能被同 session 的 search_history 读回。只证明机制通，不证明 agent 愿意翻页。
### L3 行为对照（真实模型，环境变量门控）
- 固定任务：fakeSandbox 首次返回 >12 KiB 输出，needle 埋在被省略的中段，重跑返回同样输出；只有读到 needle 才答得对。
- 四臂 baseline / A / A+C / A+B+C，每臂 N=20。
- 指标：下一步是 search_history 还是 run_code；needle 命中率；到答案的步数。
- 判定：baseline 为 0/20 时，处理臂 ≥6/20 才算有信号（双侧 Fisher 约 0.02）。调用率升而命中率不升，说明翻页成本仍高，转 B2。
### L4 上线后回看
- 真实 trace 中 code_step.truncated 为 true 的 step，用 tool_use_id 和 out_file 关联后续是否出现 search_history。

## 6. 不做
- 不动 12 KiB 上限本身，不做跨会话索引。

## 7. 提交顺序
1. A + 更新 p0_truncation_test.go 两处断言 + L1 往返测试
2. L2 机制测试
3. L3 探针
4. C、B、D 按实验结果逐个合入
