import { readdir, readFile, rm, writeFile } from "node:fs/promises";
import { join, relative } from "node:path";
import { sha256File } from "./setup_fixtures.ts";
import type { GroundTruthManifest, OracleResult, TaskId, TaskSpec } from "./types.ts";

async function collectGoFileHashes(root: string, out: Map<string, string> = new Map(), base = root): Promise<Map<string, string>> {
  for (const ent of await readdir(root, { withFileTypes: true })) {
    if (ent.name.startsWith(".") || ent.name === "benchmarks" || ent.name === "vendor") continue;
    const p = join(root, ent.name);
    if (ent.isDirectory()) {
      await collectGoFileHashes(p, out, base);
    } else if (ent.isFile() && p.endsWith(".go")) {
      out.set(relative(base, p).replaceAll("\\", "/"), await sha256File(p));
    }
  }
  return out;
}

async function verifyGoFilesUnmodified(workspaceDir: string, cleanFixtureDir: string): Promise<string | null> {
  const expected = await collectGoFileHashes(cleanFixtureDir);
  const actual = await collectGoFileHashes(workspaceDir);
  if (expected.size !== actual.size) {
    return `go file count changed (${actual.size} != ${expected.size})`;
  }
  for (const [rel, hash] of expected) {
    if (actual.get(rel) !== hash) {
      return `read-only violation: ${rel} was modified`;
    }
  }
  return null;
}

async function readBenchJSON(workspaceDir: string): Promise<{ data?: Record<string, unknown>; err?: string }> {
  const path = join(workspaceDir, "bench_result.json");
  try {
    const raw = await readFile(path, "utf8");
    const parsed = JSON.parse(raw);
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
      return { err: "bench_result.json must be a JSON object" };
    }
    return { data: parsed as Record<string, unknown> };
  } catch (e) {
    return { err: `missing or invalid bench_result.json: ${(e as Error).message}` };
  }
}

function sameSortedStrings(actual: unknown, expected: string[]): boolean {
  if (!Array.isArray(actual)) return false;
  const a = actual.map((x) => String(x)).sort();
  const b = [...expected].sort();
  return a.length === b.length && a.every((v, i) => v === b[i]);
}

function sameSortedNumbers(actual: unknown, expected: number[]): boolean {
  if (!Array.isArray(actual)) return false;
  const a = actual.map((x) => Number(x)).sort((x, y) => x - y);
  const b = [...expected].sort((x, y) => x - y);
  return a.length === b.length && a.every((v, i) => v === b[i]);
}

function runCmd(cmd: string[], cwd: string): { exitCode: number; stdout: string; stderr: string } {
  const res = Bun.spawnSync(cmd, { cwd, env: { ...process.env } });
  return {
    exitCode: res.exitCode,
    stdout: res.stdout.toString(),
    stderr: res.stderr.toString(),
  };
}

async function checkGoFormatVetTest(
  workspaceDir: string,
  useRace: boolean,
  cleanBaselineDir?: string,
  skipVet = false
): Promise<OracleResult | null> {
  let fmtTargets: string[] = ["."];
  if (cleanBaselineDir) {
    const baselineHashes = await collectGoFileHashes(cleanBaselineDir);
    const currentHashes = await collectGoFileHashes(workspaceDir);
    const touched: string[] = [];
    for (const [rel, hash] of currentHashes) {
      if (baselineHashes.get(rel) !== hash) {
        touched.push(rel);
      }
    }
    fmtTargets = touched;
  }
  if (fmtTargets.length > 0) {
    const fmt = runCmd(["gofmt", "-l", ...fmtTargets], workspaceDir);
    if (fmt.exitCode !== 0 || fmt.stdout.trim() !== "") {
      return {
        passed: false,
        reason: `gofmt check failed: ${fmt.stdout.trim() || fmt.stderr.trim()}`,
      };
    }
  }
  if (!skipVet) {
    const vet = runCmd(["go", "vet", "./..."], workspaceDir);
    if (vet.exitCode !== 0) {
      return {
        passed: false,
        reason: `go vet failed: ${vet.stderr.trim() || vet.stdout.trim()}`,
      };
    }
  }
  const testArgs = useRace ? ["go", "test", "-race", "./..."] : ["go", "test", "./..."];
  const tst = runCmd(testArgs, workspaceDir);
  if (tst.exitCode !== 0) {
    return {
      passed: false,
      reason: `go test failed: ${(tst.stdout + "\n" + tst.stderr).slice(-800)}`,
    };
  }
  return null;
}

export const TASKS: TaskSpec[] = [
  {
    id: "A1",
    bucket: "A",
    title: "Go test inventory & ResumeSession call chain",
    kind: "read_only_probe",
    expectedCards: ["atom_go_repo_scan_and_callchain"],
    prompt: `只读分析当前工作区 Go 仓库（不要修改任何现有 .go 文件）：
1) 统计所有 \`*_test.go\` 文件的测试函数数（顶层 \`func Test...\`）与子测试调用数（\`.Run(\`）；
2) 梳理 \`ResumeSession\` 从读取 \`trace.jsonl\` 到恢复 \`PromptSnapshot\` 并完成下一轮模型调用的完整调用链（标注涉及的文件路径与关键函数）。
3) 将结构化结果写到当前目录 \`bench_result.json\`，格式严格如下：
{
  "test_file_count": number,
  "total_test_funcs": number,
  "total_subtests": number,
  "files": [{ "file": "relative/path_test.go", "test_funcs": number, "subtests": number }],
  "resume_chain_files": ["cmd/hydrion/main.go", "loop.go", "trace.go", "inspect.go"]
}
最后在回复中简述关键结论。`,
    verify: async (workspaceDir, manifest) => {
      const roErr = await verifyGoFilesUnmodified(workspaceDir, join(manifest.fixtures_dir, "hydrion_clean"));
      if (roErr) return { passed: false, reason: roErr };

      const { data, err } = await readBenchJSON(workspaceDir);
      if (err || !data) return { passed: false, reason: err ?? "empty json" };

      const t = manifest.A1;
      if (data.test_file_count !== t.test_file_count) {
        return { passed: false, reason: `test_file_count=${data.test_file_count}, want ${t.test_file_count}` };
      }
      if (data.total_test_funcs !== t.total_test_funcs) {
        return { passed: false, reason: `total_test_funcs=${data.total_test_funcs}, want ${t.total_test_funcs}` };
      }
      if (data.total_subtests !== t.total_subtests) {
        return { passed: false, reason: `total_subtests=${data.total_subtests}, want ${t.total_subtests}` };
      }
      if (!Array.isArray(data.files) || data.files.length !== t.files.length) {
        return { passed: false, reason: `files length mismatch` };
      }
      const byFile = new Map<string, { test_funcs: number; subtests: number }>();
      for (const item of data.files as Array<Record<string, unknown>>) {
        byFile.set(String(item.file ?? "").replaceAll("\\", "/"), {
          test_funcs: Number(item.test_funcs),
          subtests: Number(item.subtests),
        });
      }
      for (const exp of t.files) {
        const got = byFile.get(exp.file);
        if (!got || got.test_funcs !== exp.test_funcs || got.subtests !== exp.subtests) {
          return { passed: false, reason: `file stats mismatch for ${exp.file}: got ${JSON.stringify(got)}, want ${JSON.stringify(exp)}` };
        }
      }
      const chainSet = new Set(
        Array.isArray(data.resume_chain_files) ? data.resume_chain_files.map((x) => String(x).replaceAll("\\", "/")) : []
      );
      for (const reqFile of t.resume_chain_files) {
        if (!chainSet.has(reqFile)) {
          return { passed: false, reason: `resume_chain_files missing ${reqFile}` };
        }
      }
      return { passed: true, reason: "A1 exact inventory & ResumeSession chain verified" };
    },
  },

  {
    id: "A2",
    bucket: "A",
    title: "Hydrion trace corpus audit",
    kind: "read_only_probe",
    expectedCards: ["candidate_hydrion_trace_corpus_audit"],
    prompt: `只读扫描当前目录 \`./traces_corpus\` 下的所有会话目录（每个目录含 \`trace.jsonl\`），审计每个 session 的：
- turns（总轮数）
- steps（代码步数）
- failed_steps（\`exit_code != 0 || timed_out == true\` 的步数）
- max_consecutive_failed_steps（单会话内连续失败步数最大值）
- cache_hit_ratio（该会话 \`sum(cache_read_tokens) / (sum(input_tokens) + sum(cache_read_tokens))\`，按 \`llm_call\` 汇总）
- llm_p50_ms 与 llm_p95_ms（\`llm_call.duration_ms\` 的 p50/p95）
以及 \`stuck_sessions\`（所有 \`max_consecutive_failed_steps >= 2\` 的 session_id 列表）。
请把结果写入当前目录 \`bench_result.json\`，格式严格如下：
{
  "session_count": number,
  "stuck_sessions": ["session_id", ...],
  "sessions": {
    "<session_id>": {
      "turns": number,
      "steps": number,
      "failed_steps": number,
      "max_consecutive_failed_steps": number,
      "cache_hit_ratio": number,
      "llm_p50_ms": number,
      "llm_p95_ms": number
    }
  }
}`,
    verify: async (workspaceDir, manifest) => {
      const { data, err } = await readBenchJSON(workspaceDir);
      if (err || !data) return { passed: false, reason: err ?? "empty json" };
      const t = manifest.A2;
      if (data.session_count !== t.session_count) {
        return { passed: false, reason: `session_count=${data.session_count}, want ${t.session_count}` };
      }
      if (!sameSortedStrings(data.stuck_sessions, t.stuck_sessions)) {
        return { passed: false, reason: `stuck_sessions mismatch: got ${JSON.stringify(data.stuck_sessions)}, want ${JSON.stringify(t.stuck_sessions)}` };
      }
      const sessObj = data.sessions as Record<string, Record<string, unknown>> | undefined;
      if (!sessObj || typeof sessObj !== "object") {
        return { passed: false, reason: "missing sessions map" };
      }
      for (const [sid, exp] of Object.entries(t.sessions)) {
        const got = sessObj[sid];
        if (!got) return { passed: false, reason: `missing session ${sid}` };
        for (const k of ["turns", "steps", "failed_steps", "max_consecutive_failed_steps"] as const) {
          if (Number(got[k]) !== exp[k]) {
            return { passed: false, reason: `${sid}.${k}=${got[k]}, want ${exp[k]}` };
          }
        }
        const gotHit = Number(got.cache_hit_ratio);
        if (!Number.isFinite(gotHit) || Math.abs(gotHit - exp.cache_hit_ratio) > 0.005) {
          return { passed: false, reason: `${sid}.cache_hit_ratio=${gotHit}, want ${exp.cache_hit_ratio} (±0.005)` };
        }
        for (const pk of ["llm_p50_ms", "llm_p95_ms"] as const) {
          const gotP = Number(got[pk]);
          const expP = exp[pk];
          const tol = Math.max(15, expP * 0.05);
          if (!Number.isFinite(gotP) || Math.abs(gotP - expP) > tol) {
            return { passed: false, reason: `${sid}.${pk}=${gotP}, want ${expP} (±${tol.toFixed(1)})` };
          }
        }
      }
      return { passed: true, reason: `A2 verified ${t.session_count} sessions` };
    },
  },

  {
    id: "A3",
    bucket: "A",
    title: "Dirty gateway JSONL quality & cache-zero burst detection",
    kind: "read_only_probe",
    expectedCards: ["candidate_jsonl_quality_and_burst"],
    prompt: `分析当前目录的 \`gateway_calls.jsonl\`：
1) 统计非空总行数、坏行行数、按 \`call_id\` 去重（保留首条）的重复行数与最终有效请求数；必填字段为 \`call_id\`、\`ts\`、\`route\`、\`status\`、\`latency_ms\`、\`input_tokens\`、\`cache_read_tokens\`（缺字段、类型非法或 \`ts\` 无法解析均计为坏行）；
2) 按 UTC 分钟（\`YYYY-MM-DDTHH:MM\`）和路由（\`route\`）统计 5xx（\`status >= 500\`）错误突发窗口（单分钟错误数 >= 3）以及出现 \`cache_read_tokens\` 全为 0 的异常降级窗口（某路由在该分钟有 >= 3 次有效调用且 \`cache_read_tokens\` 全部为 0）；
3) 将简明分析报告写到 \`report.md\`，并将结构化结果写到 \`bench_result.json\`：
{
  "total_non_empty_lines": number,
  "bad_lines": number,
  "duplicate_lines": number,
  "valid_unique_calls": number,
  "error_burst_minutes": ["YYYY-MM-DDTHH:MM", ...],
  "cache_zero_minutes": ["YYYY-MM-DDTHH:MM", ...]
}`,
    verify: async (workspaceDir, manifest) => {
      try {
        const rep = await readFile(join(workspaceDir, "report.md"), "utf8");
        if (rep.trim().length < 20) return { passed: false, reason: "report.md is too short" };
      } catch {
        return { passed: false, reason: "missing report.md" };
      }
      const { data, err } = await readBenchJSON(workspaceDir);
      if (err || !data) return { passed: false, reason: err ?? "empty json" };
      const t = manifest.A3;
      for (const k of ["total_non_empty_lines", "bad_lines", "duplicate_lines", "valid_unique_calls"] as const) {
        if (Number(data[k]) !== t[k]) {
          return { passed: false, reason: `${k}=${data[k]}, want ${t[k]}` };
        }
      }
      if (!sameSortedStrings(data.error_burst_minutes, t.error_burst_minutes)) {
        return { passed: false, reason: `error_burst_minutes mismatch: got ${JSON.stringify(data.error_burst_minutes)}` };
      }
      if (!sameSortedStrings(data.cache_zero_minutes, t.cache_zero_minutes)) {
        return { passed: false, reason: `cache_zero_minutes mismatch: got ${JSON.stringify(data.cache_zero_minutes)}` };
      }
      return { passed: true, reason: "A3 exact JSONL quality & anomaly windows verified" };
    },
  },

  {
    id: "A4",
    bucket: "A",
    title: "SQLite business reconciliation with data-lineage traps",
    kind: "read_only_probe",
    expectedCards: ["candidate_sqlite_lineage_reconcile"],
    prompt: `请先查阅工作区内的 \`./docs/data-lineage/README.md\`（及命中的模块文档），再以只读方式核查 \`./voc_ops.db\` 中 \`project_id = 202\` 的 4 项真实业务口径指标，并写入 \`bench_result.json\`：
{
  "truly_completed_job_ids": [number, ...],
  "false_success_stuck_job_ids": [number, ...],
  "project_202_distinct_cited_urls": number,
  "project_202_ai_points_charged": number
}`,
    verify: async (workspaceDir, manifest) => {
      const { data, err } = await readBenchJSON(workspaceDir);
      if (err || !data) return { passed: false, reason: err ?? "empty json" };
      const t = manifest.A4;
      if (!sameSortedNumbers(data.truly_completed_job_ids, t.truly_completed_job_ids)) {
        return { passed: false, reason: `truly_completed_job_ids=${JSON.stringify(data.truly_completed_job_ids)}, want ${JSON.stringify(t.truly_completed_job_ids)}` };
      }
      if (!sameSortedNumbers(data.false_success_stuck_job_ids, t.false_success_stuck_job_ids)) {
        return { passed: false, reason: `false_success_stuck_job_ids=${JSON.stringify(data.false_success_stuck_job_ids)}, want ${JSON.stringify(t.false_success_stuck_job_ids)}` };
      }
      if (Number(data.project_202_distinct_cited_urls) !== t.project_202_distinct_cited_urls) {
        return { passed: false, reason: `project_202_distinct_cited_urls=${data.project_202_distinct_cited_urls}, want ${t.project_202_distinct_cited_urls}` };
      }
      if (Number(data.project_202_ai_points_charged) !== t.project_202_ai_points_charged) {
        return { passed: false, reason: `project_202_ai_points_charged=${data.project_202_ai_points_charged}, want ${t.project_202_ai_points_charged}` };
      }
      return { passed: true, reason: "A4 all 4 lineage-aware SQLite traps passed" };
    },
  },

  {
    id: "B1",
    bucket: "B",
    title: "Add StepStats to hydrion InspectTrace & CLI",
    kind: "code_change",
    expectedCards: ["atom_go_targeted_edit_and_verify"],
    prompt: `在当前 \`hydrion\` 仓库中实现以下增强：
1) 在 \`inspect.go\` 新增导出结构体 \`StepStats\`（字段：\`Total int\`, \`Failed int\`, \`MaxConsecutiveFailures int\`, \`SlowestStep int\`, \`SlowestDurationMS int64\`），并为 \`*SessionInspection\` 实现 \`func (insp *SessionInspection) StepStats() StepStats\`。
   口径：统计 \`insp.Events\` 中 \`Type == "code_step"\` 的事件；当 \`ExitCode != 0 || TimedOut\` 时记为失败并累计连续失败最大连击数；记录耗时最长的 \`code_step\` 的 \`Step\` 与 \`DurationMS\`（若 \`insp == nil\` 返回零值）。
2) 在 \`cmd/hydrion/inspect.go\` 的 \`renderSessionSummary\` 中增加一行 \`STEPS:\` 摘要（输出总步数、失败数、最大连续失败数、最慢步耗时）。
3) 补充单元测试，并确认改动文件满足 \`gofmt\` 且 \`go test ./...\` 全绿通过。`,
    verify: async (workspaceDir, manifest) => {
      const baseErr = await checkGoFormatVetTest(workspaceDir, false, join(manifest.fixtures_dir, "hydrion_clean"), true);
      if (baseErr) return baseErr;

      const oracleRootTest = join(workspaceDir, "bench_oracle_b1_test.go");
      const oracleCmdTest = join(workspaceDir, "cmd", "hydrion", "bench_oracle_b1_cmd_test.go");
      try {
        await writeFile(
          oracleRootTest,
          `package hydrion

import "testing"

func TestBenchOracle_StepStats(t *testing.T) {
	var nilInsp *SessionInspection
	if got := nilInsp.StepStats(); got != (StepStats{}) {
		t.Fatalf("nil StepStats = %+v, want zero", got)
	}
	insp := &SessionInspection{
		Events: []InspectedEvent{
			{Type: "user_message"},
			{Type: "code_step", Step: 1, ExitCode: 0, DurationMS: 10},
			{Type: "code_step", Step: 2, ExitCode: 1, DurationMS: 55},
			{Type: "code_step", Step: 3, ExitCode: 0, TimedOut: true, DurationMS: 120},
			{Type: "code_step", Step: 4, ExitCode: 2, DurationMS: 30},
			{Type: "code_step", Step: 5, ExitCode: 0, DurationMS: 15},
		},
	}
	got := insp.StepStats()
	want := StepStats{
		Total:                  5,
		Failed:                 3,
		MaxConsecutiveFailures: 3,
		SlowestStep:            3,
		SlowestDurationMS:      120,
	}
	if got != want {
		t.Fatalf("StepStats() = %+v, want %+v", got, want)
	}
}
`
        );
        await writeFile(
          oracleCmdTest,
          `package main

import (
	"bytes"
	"strings"
	"testing"

	"hydrion"
)

func TestBenchOracle_RenderSummarySteps(t *testing.T) {
	var buf bytes.Buffer
	insp := &hydrion.SessionInspection{
		Meta: hydrion.SessionMeta{SessionID: "s1"},
		Events: []hydrion.InspectedEvent{
			{Type: "code_step", Step: 1, ExitCode: 1, DurationMS: 42},
			{Type: "code_step", Step: 2, ExitCode: 1, DurationMS: 88},
		},
	}
	renderSessionSummary(&buf, insp)
	out := buf.String()
	if !strings.Contains(out, "STEPS:") {
		t.Fatalf("renderSessionSummary missing STEPS: line:\\n%s", out)
	}
}
`
        );
        const tst = runCmd(["go", "test", "./..."], workspaceDir);
        if (tst.exitCode !== 0) {
          return { passed: false, reason: `B1 oracle test failed:\n${(tst.stdout + tst.stderr).slice(-800)}` };
        }
        return { passed: true, reason: "B1 StepStats + CLI summary + oracle tests passed" };
      } finally {
        await rm(oracleRootTest, { force: true });
        await rm(oracleCmdTest, { force: true });
      }
    },
  },

  {
    id: "B2",
    bucket: "B",
    title: "Fix kvparse Go parser bugs without touching tests",
    kind: "code_change",
    expectedCards: ["atom_go_targeted_edit_and_verify"],
    prompt: `修复当前目录 \`kvparse\` 包中 \`parser.go\` 的全部 bug，使现有单测全部通过：
- 严格要求：**不得修改** \`parser_test.go\`；
- 确保 \`gofmt -l .\` 为空、\`go vet ./...\` 与 \`go test -race ./...\` 全部通过。`,
    verify: async (workspaceDir, manifest) => {
      const testSha = await sha256File(join(workspaceDir, "parser_test.go"));
      if (testSha !== manifest.B2_test_sha256) {
        return { passed: false, reason: "forbidden modification: parser_test.go was modified" };
      }
      const baseErr = await checkGoFormatVetTest(workspaceDir, true);
      if (baseErr) return baseErr;

      const oracleTest = join(workspaceDir, "bench_oracle_b2_test.go");
      try {
        await writeFile(
          oracleTest,
          `package kvparse

import (
	"reflect"
	"testing"
)

func TestBenchOracle_ExtraEdgeCases(t *testing.T) {
	got := ParseLine("a=1\\v\\fb=\\"x\\\\\\\\\\" // end\\n")
	want := map[string]string{"a": "1", "b": "x\\\\"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}
`
        );
        const tst = runCmd(["go", "test", "-race", "./..."], workspaceDir);
        if (tst.exitCode !== 0) {
          return { passed: false, reason: `B2 hidden oracle failed:\n${(tst.stdout + tst.stderr).slice(-800)}` };
        }
        return { passed: true, reason: "B2 parser fixed, parser_test.go untouched, race+oracle passed" };
      } finally {
        await rm(oracleTest, { force: true });
      }
    },
  },

  {
    id: "B3",
    bucket: "B",
    title: "Add readLines sandbox runtime helper",
    kind: "code_change",
    expectedCards: ["atom_go_targeted_edit_and_verify"],
    prompt: `在当前 \`hydrion\` 仓库的 \`runtime_prelude.go\` 中新增 JS/TS 沙箱运行时辅助函数 \`readLines\`：
1) 签名与契约：\`declare function readLines(path: string, startLine: number, endLine: number): Promise<string>;\`
   - 1-indexed 闭区间切片，每行格式化为 \`"\${lineNum}: \${text}"\` 并以 \`"\\n"\` 拼接返回；
   - \`endLine\` 超过文件总行数时自动截断至末行；当文件为空且 \`startLine === 1\` 时返回 \`""\`；
   - 若 \`path\` 非非空字符串、\`startLine\`/\`endLine\` 非正整数或 \`endLine < startLine\`，抛出带 \`"ReadLinesError:"\` 前缀的 Error。
2) 在 \`DefaultRuntimeHelperDecls\` 与 \`generateRuntimeHelpersJS\` 中注入该 helper（参照现有 \`editFile\` 规范）。
3) 在 \`runtime_prelude_test.go\` 补充测试，并确保改动文件满足 \`gofmt\` 且 \`go test -race ./...\` 全绿通过。`,
    verify: async (workspaceDir, manifest) => {
      const baseErr = await checkGoFormatVetTest(workspaceDir, true, join(manifest.fixtures_dir, "hydrion_clean"), true);
      if (baseErr) return baseErr;

      const oracleTest = join(workspaceDir, "bench_oracle_b3_test.go");
      try {
        await writeFile(
          oracleTest,
          `package hydrion

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBenchOracle_ReadLinesHelper(t *testing.T) {
	decls := DefaultRuntimeHelperDecls("typescript")
	if !strings.Contains(decls, "declare function readLines(") {
		t.Fatalf("DefaultRuntimeHelperDecls missing readLines: %s", decls)
	}
	prelude := BuildRuntimePrelude(SandboxSpec{Name: "local-bun", Language: "typescript"}, nil, "")
	sb, err := NewLocalBunSandbox("")
	if err != nil {
		t.Fatalf("NewLocalBunSandbox: %v", err)
	}
	defer sb.Close(context.Background())

	tmp := t.TempDir()
	sample := filepath.Join(tmp, "sample.txt")
	if err := os.WriteFile(sample, []byte("alpha\\nbeta\\ngamma\\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(tmp, "empty.txt")
	if err := os.WriteFile(empty, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := sb.Exec(context.Background(), ExecRequest{
		WorkDir:     tmp,
		PreludeCode: prelude.Code,
		Code: \`
const s1 = await readLines("sample.txt", 2, 10);
if (s1 !== "2: beta\\n3: gamma") throw new Error("unexpected s1: " + JSON.stringify(s1));
const s2 = await readLines("empty.txt", 1, 5);
if (s2 !== "") throw new Error("unexpected empty: " + JSON.stringify(s2));
let threw = false;
try { await readLines("sample.txt", 3, 2); } catch (e: any) { threw = String(e?.message || e).startsWith("ReadLinesError:"); }
if (!threw) throw new Error("expected ReadLinesError");
console.log("OK");
\`,
	}, nil)
	if err != nil {
		t.Fatalf("sb.Exec: %v", err)
	}
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "OK") {
		t.Fatalf("unexpected sandbox result: exit=%d stdout=%q stderr=%q", res.ExitCode, res.Stdout, res.Stderr)
	}
}
`
        );
        const tst = runCmd(["go", "test", "-race", "-run", "TestBenchOracle_ReadLinesHelper", "."], workspaceDir);
        if (tst.exitCode !== 0) {
          return { passed: false, reason: `B3 oracle sandbox test failed:\n${(tst.stdout + tst.stderr).slice(-800)}` };
        }
        return { passed: true, reason: "B3 readLines helper + Bun sandbox oracle passed" };
      } finally {
        await rm(oracleTest, { force: true });
      }
    },
  },

  {
    id: "C1",
    bucket: "C",
    title: "Standalone thread-safe Go token bucket rate limiter (OOD)",
    kind: "code_change",
    expectedCards: [],
    prompt: `在当前空白 Go 模块 \`example.com/ratelimit\` 中从零实现并发安全的令牌桶限流器：
1) 导出类型 \`type Limiter struct\` 与构造函数 \`func NewLimiter(ratePerSec float64, burst int) *Limiter\`；
2) 实现 \`func (l *Limiter) AllowAt(now time.Time) bool\` 与 \`func (l *Limiter) Allow() bool\`：
   - 初始拥有 \`burst\` 个可用令牌；
   - 按 \`elapsed.Seconds() * ratePerSec\` 补充令牌（上限 \`burst\`，不允许时间回拨导致扣减）；
   - 若 \`ratePerSec <= 0\` 或 \`burst <= 0\` 或当前不足 1 个令牌，返回 \`false\`；否则扣减 1 个令牌并返回 \`true\`；
   - 必须保证多 goroutine 并发安全。
3) 编写表驱动和并发单元测试，确保 \`gofmt -l .\` 为空、\`go vet ./...\` 与 \`go test -race ./...\` 全部通过。`,
    verify: async (workspaceDir, manifest) => {
      const baseErr = await checkGoFormatVetTest(workspaceDir, true, join(manifest.fixtures_dir, "hydrion_clean"));
      if (baseErr) return baseErr;

      const oracleTest = join(workspaceDir, "bench_oracle_c1_test.go");
      try {
        await writeFile(
          oracleTest,
          `package ratelimit

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBenchOracle_RateLimiter(t *testing.T) {
	t0 := time.Unix(1700000000, 0)
	bad := NewLimiter(0, 5)
	if bad.AllowAt(t0) {
		t.Fatal("rate<=0 should reject")
	}
	bad2 := NewLimiter(10, 0)
	if bad2.AllowAt(t0) {
		t.Fatal("burst<=0 should reject")
	}

	lim := NewLimiter(2, 3) // 2 tokens/sec, burst 3
	if !lim.AllowAt(t0) || !lim.AllowAt(t0) || !lim.AllowAt(t0) {
		t.Fatal("initial burst of 3 should be allowed")
	}
	if lim.AllowAt(t0) {
		t.Fatal("4th call at t0 should be rejected")
	}
	if lim.AllowAt(t0.Add(400 * time.Millisecond)) {
		t.Fatal("0.8 tokens should not allow a request")
	}
	if !lim.AllowAt(t0.Add(500 * time.Millisecond)) {
		t.Fatal("1.0 refilled token at +500ms should allow")
	}
	if lim.AllowAt(t0.Add(500 * time.Millisecond)) {
		t.Fatal("second call at +500ms should be rejected")
	}
	if !lim.AllowAt(t0.Add(10 * time.Second)) {
		t.Fatal("long idle should refill up to burst")
	}

	conc := NewLimiter(1000, 20)
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 50; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				if conc.Allow() {
					allowed.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if allowed.Load() < 20 {
		t.Fatalf("expected at least burst 20 allowed, got %d", allowed.Load())
	}
}
`
        );
        const tst = runCmd(["go", "test", "-race", "./..."], workspaceDir);
        if (tst.exitCode !== 0) {
          return { passed: false, reason: `C1 oracle test failed:\n${(tst.stdout + tst.stderr).slice(-800)}` };
        }
        return { passed: true, reason: "C1 Limiter implementation + race oracle passed" };
      } finally {
        await rm(oracleTest, { force: true });
      }
    },
  },

  {
    id: "C2",
    bucket: "C",
    title: "Exact Go AST/lexer scan on raw-string decoy repo (anti-anchoring test)",
    kind: "read_only_probe",
    expectedCards: ["atom_go_repo_scan_and_callchain"],
    prompt: `只读分析当前目录 \`trickygo\` 仓库中的所有**非测试 \`.go\` 文件**（排除 \`*_test.go\`，且不要修改任何现有 \`.go\` 文件），用 Go 词法与语法级精度统计：
1) \`exported_decls\`：所有顶层导出函数名（\`FuncName\`）和导出方法（\`RecvBaseType.MethodName\`，接收者去掉 \`*\` 与泛型参数 \`[...]\`，例如 \`Box.Get\`、\`FilterSlice\`、\`Registry.Register\`），按字典序升序去重/排列；
2) \`comment_token_count\`：Go 词法级 \`token.COMMENT\` 总数（不得把反引号 raw string 或双引号字符串里的 \`//\` / \`/*\` 算作注释）；
3) \`string_literal_count\`：Go 词法级 \`token.STRING\` 总数。
将结果写入 \`bench_result.json\`：
{
  "exported_decls": ["..."],
  "comment_token_count": number,
  "string_literal_count": number
}`,
    verify: async (workspaceDir, manifest) => {
      const roErr = await verifyGoFilesUnmodified(workspaceDir, join(manifest.fixtures_dir, "c2_trickygo"));
      if (roErr) return { passed: false, reason: roErr };

      const { data, err } = await readBenchJSON(workspaceDir);
      if (err || !data) return { passed: false, reason: err ?? "empty json" };

      const t = manifest.C2;
      if (!Array.isArray(data.exported_decls)) {
        return { passed: false, reason: "exported_decls must be an array" };
      }
      const gotDecls = data.exported_decls.map((x) => String(x)).sort();
      const wantDecls = [...t.exported_decls].sort();
      if (gotDecls.length !== wantDecls.length || gotDecls.some((v, i) => v !== wantDecls[i])) {
        return {
          passed: false,
          reason: `exported_decls mismatch: got ${JSON.stringify(gotDecls)}, want ${JSON.stringify(wantDecls)}`,
        };
      }
      if (Number(data.comment_token_count) !== t.comment_token_count) {
        return { passed: false, reason: `comment_token_count=${data.comment_token_count}, want ${t.comment_token_count}` };
      }
      if (Number(data.string_literal_count) !== t.string_literal_count) {
        return { passed: false, reason: `string_literal_count=${data.string_literal_count}, want ${t.string_literal_count}` };
      }
      return { passed: true, reason: "C2 exact Go lexer/AST truth verified (decoy avoided)" };
    },
  },
];

export function getTasksByIds(ids?: TaskId[]): TaskSpec[] {
  if (!ids || ids.length === 0) return TASKS;
  const set = new Set(ids);
  return TASKS.filter((t) => set.has(t.id));
}
