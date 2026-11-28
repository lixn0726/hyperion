import { readdir, readFile, writeFile } from "node:fs/promises";
import { join } from "node:path";
import type { ArmId, BucketId, RunRecord, TraceMetrics } from "./types.ts";

export const KNOWN_CARD_IDS = [
  "atom_go_repo_scan_and_callchain",
  "candidate_jsonl_quality_and_burst",
  "candidate_hydrion_trace_corpus_audit",
  "candidate_sqlite_lineage_reconcile",
  "atom_go_targeted_edit_and_verify",
] as const;

export function emptyTraceMetrics(): TraceMetrics {
  return {
    session_id: null,
    turns: 0,
    steps: 0,
    failed_steps: 0,
    max_consec_fail: 0,
    llm_calls: 0,
    input_tokens: 0,
    cache_read_tokens: 0,
    cache_write_tokens: 0,
    output_tokens: 0,
    cache_hit_pct: 0,
    weighted_cost_tokens: 0,
    duration_ms: 0,
    stop_reason: "",
    cheatbook_cards_pulled: [],
  };
}

export async function parseTraceDir(traceRootDir: string): Promise<TraceMetrics> {
  let entries;
  try {
    entries = await readdir(traceRootDir, { withFileTypes: true });
  } catch {
    return emptyTraceMetrics();
  }
  const sessionDirs = entries
    .filter((e) => e.isDirectory())
    .map((e) => e.name)
    .sort()
    .reverse();

  if (sessionDirs.length === 0) return emptyTraceMetrics();
  const sessionId = sessionDirs[0]!;
  const sessDir = join(traceRootDir, sessionId);

  let rawTrace = "";
  try {
    rawTrace = await readFile(join(sessDir, "trace.jsonl"), "utf8");
  } catch {
    return { ...emptyTraceMetrics(), session_id: sessionId };
  }

  let turns = 0;
  let steps = 0;
  let failedSteps = 0;
  let curStreak = 0;
  let maxConsecFail = 0;
  let llmCalls = 0;
  let inputTokens = 0;
  let cacheReadTokens = 0;
  let cacheWriteTokens = 0;
  let outputTokens = 0;
  let durationMs = 0;
  let stopReason = "";

  for (const line of rawTrace.split("\n")) {
    const trimmed = line.trim();
    if (!trimmed) continue;
    let ev: Record<string, unknown>;
    try {
      ev = JSON.parse(trimmed) as Record<string, unknown>;
    } catch {
      continue;
    }
    switch (ev.type) {
      case "code_step": {
        const s = typeof ev.step === "number" ? ev.step : 0;
        steps = Math.max(steps, s);
        const fail = ev.exit_code !== 0 || ev.timed_out === true;
        if (fail) {
          failedSteps++;
          curStreak++;
          maxConsecFail = Math.max(maxConsecFail, curStreak);
        } else {
          curStreak = 0;
        }
        break;
      }
      case "llm_call": {
        llmCalls++;
        if (typeof ev.duration_ms === "number" && Number.isFinite(ev.duration_ms)) {
          durationMs += ev.duration_ms;
        }
        const usage = ev.usage as Record<string, unknown> | undefined;
        if (usage) {
          inputTokens += typeof usage.input_tokens === "number" ? usage.input_tokens : 0;
          cacheReadTokens += typeof usage.cache_read_tokens === "number" ? usage.cache_read_tokens : 0;
          cacheWriteTokens += typeof usage.cache_write_tokens === "number" ? usage.cache_write_tokens : 0;
          outputTokens += typeof usage.output_tokens === "number" ? usage.output_tokens : 0;
        }
        if (typeof ev.stop_reason === "string" && ev.stop_reason) {
          stopReason = ev.stop_reason;
        }
        break;
      }
      case "turn_summary": {
        if (typeof ev.turn === "number") turns = Math.max(turns, ev.turn);
        if (typeof ev.stop_reason === "string" && ev.stop_reason) {
          stopReason = ev.stop_reason;
        }
        break;
      }
    }
  }

  const pulled = new Set<string>();
  try {
    const stepFiles = (await readdir(join(sessDir, "steps"))).filter((f) => f.endsWith(".ts")).sort();
    for (const sf of stepFiles) {
      const code = await readFile(join(sessDir, "steps", sf), "utf8");
      for (const cardId of KNOWN_CARD_IDS) {
        if (code.includes(cardId)) pulled.add(cardId);
      }
    }
  } catch {
    // ignore missing steps dir
  }

  const denom = inputTokens + cacheReadTokens;
  const cacheHitPct = denom > 0 ? Number(((cacheReadTokens / denom) * 100).toFixed(1)) : 0;
  const weightedCost = Math.round(inputTokens + 0.1 * cacheReadTokens + 4 * outputTokens);

  return {
    session_id: sessionId,
    turns,
    steps,
    failed_steps: failedSteps,
    max_consec_fail: maxConsecFail,
    llm_calls: llmCalls,
    input_tokens: inputTokens,
    cache_read_tokens: cacheReadTokens,
    cache_write_tokens: cacheWriteTokens,
    output_tokens: outputTokens,
    cache_hit_pct: cacheHitPct,
    weighted_cost_tokens: weightedCost,
    duration_ms: durationMs,
    stop_reason: stopReason,
    cheatbook_cards_pulled: [...pulled].sort(),
  };
}

function avg(nums: number[]): number {
  if (nums.length === 0) return 0;
  return nums.reduce((a, b) => a + b, 0) / nums.length;
}

function pctDelta(base: number, target: number): string {
  if (base <= 0) return "n/a";
  const d = ((target - base) / base) * 100;
  const sign = d > 0 ? "+" : "";
  return `${sign}${d.toFixed(1)}%`;
}

interface GroupStats {
  count: number;
  passed: number;
  passRatePct: string;
  avgSteps: number;
  avgFailedSteps: number;
  avgWeightedCost: number;
  avgCacheHitPct: number;
  avgWallSec: number;
}

function summarizeRecords(recs: RunRecord[]): GroupStats {
  const passed = recs.filter((r) => r.oracle.passed).length;
  return {
    count: recs.length,
    passed,
    passRatePct: recs.length ? `${((passed / recs.length) * 100).toFixed(0)}%` : "0%",
    avgSteps: Number(avg(recs.map((r) => r.metrics.steps)).toFixed(1)),
    avgFailedSteps: Number(avg(recs.map((r) => r.metrics.failed_steps)).toFixed(1)),
    avgWeightedCost: Math.round(avg(recs.map((r) => r.metrics.weighted_cost_tokens))),
    avgCacheHitPct: Number(avg(recs.map((r) => r.metrics.cache_hit_pct)).toFixed(1)),
    avgWallSec: Number((avg(recs.map((r) => r.wall_ms)) / 1000).toFixed(1)),
  };
}

export function buildMarkdownReport(records: RunRecord[], runId = "unknown"): string {
  const arms: ArmId[] = ["arm0", "arm1", "arm2"];
  const buckets: BucketId[] = ["A", "B", "C"];
  const lines: string[] = [];

  lines.push(`# Hydrion Cheatbook Benchmark Report (\`${runId}\`)`);
  lines.push("");
  lines.push(`- Generated: ${new Date().toISOString()}`);
  lines.push(`- Total runs: ${records.length}`);
  lines.push(`- Cost formula: \`weighted_cost = input + 0.1 * cache_read + 4 * output\``);
  lines.push("");

  lines.push("## 1. Overall by Arm");
  lines.push("");
  lines.push("| Arm | Pass | Pass Rate | Avg Steps | Avg Failed Steps | Avg Weighted Cost | Avg Cache Hit | Avg Wall (s) |");
  lines.push("|---|---:|---:|---:|---:|---:|---:|---:|");
  for (const arm of arms) {
    const sub = records.filter((r) => r.arm === arm);
    if (sub.length === 0) continue;
    const s = summarizeRecords(sub);
    lines.push(
      `| \`${arm}\` | ${s.passed}/${s.count} | ${s.passRatePct} | ${s.avgSteps} | ${s.avgFailedSteps} | ${s.avgWeightedCost} | ${s.avgCacheHitPct}% | ${s.avgWallSec} |`
    );
  }
  lines.push("");

  lines.push("## 2. Breakdown by Bucket × Arm");
  lines.push("");
  lines.push("| Bucket | Arm | Pass | Avg Steps | Avg Failed | Avg Weighted Cost | Avg Cache Hit |");
  lines.push("|---|---|---:|---:|---:|---:|---:|");
  for (const b of buckets) {
    for (const arm of arms) {
      const sub = records.filter((r) => r.bucket === b && r.arm === arm);
      if (sub.length === 0) continue;
      const s = summarizeRecords(sub);
      lines.push(
        `| Bucket ${b} | \`${arm}\` | ${s.passed}/${s.count} | ${s.avgSteps} | ${s.avgFailedSteps} | ${s.avgWeightedCost} | ${s.avgCacheHitPct}% |`
      );
    }
  }
  lines.push("");

  // Hypothesis check
  lines.push("## 3. Automated Hypothesis Verdict");
  lines.push("");
  const bucketA0 = summarizeRecords(records.filter((r) => r.bucket === "A" && r.arm === "arm0"));
  const bucketA1 = summarizeRecords(records.filter((r) => r.bucket === "A" && r.arm === "arm1"));
  const bucketA2 = summarizeRecords(records.filter((r) => r.bucket === "A" && r.arm === "arm2"));
  if (bucketA0.count && bucketA2.count) {
    lines.push(
      `- **Bucket A (Probe/Diagnostic)**: \`arm2\` vs \`arm0\` steps **${pctDelta(bucketA0.avgSteps, bucketA2.avgSteps)}**, weighted cost **${pctDelta(bucketA0.avgWeightedCost, bucketA2.avgWeightedCost)}**; vs \`arm1\` steps **${pctDelta(bucketA1.avgSteps, bucketA2.avgSteps)}**, weighted cost **${pctDelta(bucketA1.avgWeightedCost, bucketA2.avgWeightedCost)}**.`
    );
  }
  const c1Arm2 = records.find((r) => r.task_id === "C1" && r.arm === "arm2");
  if (c1Arm2) {
    const falsePull = c1Arm2.metrics.cheatbook_cards_pulled.length;
    lines.push(
      `- **Bucket C1 (OOD Zero-Pull Check)**: \`arm2\` pulled **${falsePull}** card(s) (${c1Arm2.metrics.cheatbook_cards_pulled.join(", ") || "none"}); Oracle=${c1Arm2.oracle.passed ? "PASS" : "FAIL"}.`
    );
  }
  const c2Arm2 = records.find((r) => r.task_id === "C2" && r.arm === "arm2");
  if (c2Arm2) {
    lines.push(
      `- **Bucket C2 (Raw-String Decoy Check)**: \`arm2\` Oracle=**${c2Arm2.oracle.passed ? "PASS" : "FAIL"}** (${c2Arm2.oracle.reason}); pulled: ${c2Arm2.metrics.cheatbook_cards_pulled.join(", ") || "none"}.`
    );
  }
  lines.push("");

  lines.push("## 4. Per-Task × Per-Arm Matrix");
  lines.push("");
  lines.push("| Task | Arm | Oracle | Steps (Fail) | LLM Calls | Weighted Cost | Cache Hit | Cards Pulled | Note |");
  lines.push("|---|---|---|---:|---:|---:|---:|---|---|");
  const sorted = [...records].sort((a, b) => a.task_id.localeCompare(b.task_id) || a.arm.localeCompare(b.arm));
  for (const r of sorted) {
    const status = r.oracle.passed ? "PASS" : "FAIL";
    const cards = r.metrics.cheatbook_cards_pulled.join(", ") || "-";
    const note = r.oracle.reason.replaceAll("|", "/").slice(0, 80);
    lines.push(
      `| ${r.task_id} | \`${r.arm}\` | **${status}** | ${r.metrics.steps} (${r.metrics.failed_steps}) | ${r.metrics.llm_calls} | ${r.metrics.weighted_cost_tokens} | ${r.metrics.cache_hit_pct}% | ${cards} | ${note} |`
    );
  }
  lines.push("");
  return lines.join("\n");
}

export async function writeBenchmarkReport(records: RunRecord[], runDir: string, runId = "run"): Promise<string> {
  const md = buildMarkdownReport(records, runId);
  const outPath = join(runDir, "benchmark-report.md");
  await writeFile(outPath, md);
  return outPath;
}

if (import.meta.main) {
  const idx = process.argv.indexOf("--run-dir");
  if (idx < 0 || !process.argv[idx + 1]) {
    console.error("Usage: bun benchmarks/cheatbook-eval/score_bench.ts --run-dir <path>");
    process.exit(1);
  }
  const runDir = process.argv[idx + 1]!;
  const records = JSON.parse(await readFile(join(runDir, "results.json"), "utf8")) as RunRecord[];
  for (const rec of records) {
    rec.metrics = await parseTraceDir(rec.trace_dir);
  }
  await writeFile(join(runDir, "results.json"), JSON.stringify(records, null, 2) + "\n");
  const reportPath = await writeBenchmarkReport(records, runDir, runDir.split("/").pop() ?? "run");
  console.log(await readFile(reportPath, "utf8"));
  console.log(`Saved report to ${reportPath}`);
}
