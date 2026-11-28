# Hydrion Cheatbook Benchmark Suite (`3 Arms × 9 Tasks`)

用于实测 **Code Trace Cheatbook（二级按需拉取可执行代码片）** 相对 **Baseline（Arm 0）** 与 **Prose-Only（Arm 1，纯文字经验）** 的真实提效、省 Token（保 KV Cache）及防负迁移效果。

## 目录结构

- `cheatbook/`：5 张手工从真实 `~/.hydrion/traces/` 蒸馏出的卡片（含 `tier`、`when_to_use`、`limitations`、`Pitfalls`）
- `arms/`：3 组对照 `AGENTS.md` 模板（`arm0` 空基线、`arm1` 同信息量纯文字、`arm2` `< 200 tokens` 索引表按需拉卡）
- `setup_fixtures.ts`：确定性夹具与真值清单生成器（不改动仓库现有 `.go` 文件，全量落盘到 `.runs/<run_id>/`）
- `tasks.ts`：9 道题（桶 A 调研诊断 `A1~A4`、桶 B 改码闭环 `B1~B3`、桶 C 负迁移与 raw-string 诱饵 `C1~C2`）及确定性 Oracle 判分器
- `run_bench.ts`：一键串联执行器（按题交错跑 3 Arms，防时段/网关漂移偏差）
- `score_bench.ts`：Trace 解析器与 Markdown 战报生成器
- `bench_self_test.ts`：全量夹具 + 正反 Oracle（含 `C2` 诱饵陷阱验证）自测

## 常用运行命令（在 `~/FelixProjects/hydrion` 下执行）

```bash
# 1. 运行前自检（确保 9 个 Oracle 与夹具全绿，零 LLM 消耗）
bun test ./benchmarks/cheatbook-eval/bench_self_test.ts

# 2. 干跑预演（编译 hydrion 并生成全部 27 个工作区，不调大模型）
bun ./benchmarks/cheatbook-eval/run_bench.ts --dry-run --run-id dryrun_test

# 3. 跑核心 5 题快测（A1, A3, B2, C1, C2 × 3 Arms = 15 次，约 15~25 分钟）
bun ./benchmarks/cheatbook-eval/run_bench.ts --quick --model magpie/devin/swe-2-1

# 4. 跑全量 9 题（27 次，指定固定模型避免路由差异）
bun ./benchmarks/cheatbook-eval/run_bench.ts --model magpie/devin/swe-2-1

# 5. 只跑调研主战场（Bucket A）或防负迁移专测（Bucket C）
bun ./benchmarks/cheatbook-eval/run_bench.ts --bucket A --model magpie/devin/swe-2-1
bun ./benchmarks/cheatbook-eval/run_bench.ts --bucket C --model magpie/devin/swe-2-1

# 6. 中断续跑 & 重新生成战报
bun ./benchmarks/cheatbook-eval/run_bench.ts --resume <run_id>
bun ./benchmarks/cheatbook-eval/score_bench.ts --run-dir ./benchmarks/cheatbook-eval/.runs/<run_id>
```

> 战报输出路径：`benchmarks/cheatbook-eval/.runs/<run_id>/benchmark-report.md`
