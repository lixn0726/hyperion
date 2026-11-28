import { Database } from "bun:sqlite";
import { createHash } from "node:crypto";
import { cp, mkdir, mkdtemp, readdir, readFile, rm, stat, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, relative } from "node:path";
import type {
  A1FileTruth,
  A1GroundTruth,
  A2GroundTruth,
  A2SessionTruth,
  A3GroundTruth,
  A4GroundTruth,
  ArmId,
  C2GroundTruth,
  GroundTruthManifest,
  TaskId,
} from "./types.ts";

export const BENCH_DIR = import.meta.dir;
export const CHEATBOOK_DIR = join(BENCH_DIR, "cheatbook");
export const ARMS_DIR = join(BENCH_DIR, "arms");

function mulberry32(seed: number): () => number {
  let a = seed >>> 0;
  return () => {
    a = (a + 0x6d2b79f5) >>> 0;
    let t = Math.imul(a ^ (a >>> 15), 1 | a);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

export function percentile(sorted: number[], p: number): number {
  if (sorted.length === 0) return 0;
  const idx = (sorted.length - 1) * p;
  const lo = Math.floor(idx);
  const hi = Math.ceil(idx);
  if (lo === hi) return sorted[lo]!;
  return sorted[lo]! + (sorted[hi]! - sorted[lo]!) * (idx - lo);
}

export async function sha256File(path: string): Promise<string> {
  const bytes = await readFile(path);
  return createHash("sha256").update(bytes).digest("hex");
}

export async function readHydrionGoVersion(hydrionRoot: string): Promise<string> {
  const gomod = await readFile(join(hydrionRoot, "go.mod"), "utf8");
  const m = gomod.match(/^go\s+(\S+)/m);
  return m?.[1] ?? "1.26.3";
}

export async function copyCleanHydrionRepo(srcRoot: string, dstRoot: string): Promise<void> {
  await mkdir(dstRoot, { recursive: true });
  const entries = await readdir(srcRoot, { withFileTypes: true });
  for (const ent of entries) {
    if (ent.name.startsWith(".") || ent.name === "benchmarks" || ent.name === "node_modules" || ent.name === "vendor") {
      continue;
    }
    if (ent.name === "hydrion" && ent.isFile()) {
      continue;
    }
    const srcPath = join(srcRoot, ent.name);
    const dstPath = join(dstRoot, ent.name);
    if (ent.isDirectory()) {
      await copyCleanHydrionRepo(srcPath, dstPath);
    } else if (ent.isFile()) {
      await cp(srcPath, dstPath);
    }
  }
}

async function listTestGoFiles(root: string, out: string[] = []): Promise<string[]> {
  for (const ent of await readdir(root, { withFileTypes: true })) {
    if (ent.name.startsWith(".") || ent.name === "benchmarks" || ent.name === "vendor") continue;
    const p = join(root, ent.name);
    if (ent.isDirectory()) {
      await listTestGoFiles(p, out);
    } else if (ent.isFile() && p.endsWith("_test.go")) {
      out.push(p);
    }
  }
  return out.sort();
}

export async function computeA1GroundTruth(hydrionCleanDir: string): Promise<A1GroundTruth> {
  const testFiles = await listTestGoFiles(hydrionCleanDir);
  const files: A1FileTruth[] = [];
  let totalTests = 0;
  let totalSubtests = 0;
  for (const f of testFiles) {
    const src = await readFile(f, "utf8");
    const testMatches = [...src.matchAll(/^func\s+(Test\w+)\s*\(/gm)];
    const subMatches = [...src.matchAll(/\.Run\s*\(/g)];
    const tf = testMatches.length;
    const st = subMatches.length;
    totalTests += tf;
    totalSubtests += st;
    files.push({
      file: relative(hydrionCleanDir, f).replaceAll("\\", "/"),
      test_funcs: tf,
      subtests: st,
    });
  }
  files.sort((a, b) => b.test_funcs - a.test_funcs || a.file.localeCompare(b.file));
  return {
    test_file_count: files.length,
    total_test_funcs: totalTests,
    total_subtests: totalSubtests,
    files,
    resume_chain_files: ["cmd/hydrion/main.go", "loop.go", "trace.go", "inspect.go"],
  };
}

async function isValidTraceSessionDir(dir: string): Promise<boolean> {
  try {
    const st = await stat(join(dir, "trace.jsonl"));
    return st.isFile() && st.size > 0;
  } catch {
    return false;
  }
}

async function generateSyntheticTraceCorpus(corpusDir: string): Promise<void> {
  const rng = mulberry32(20261125);
  const sessions = [
    { id: "20261124T121237Z_eced9a", turns: 1, steps: 17, failedIndices: new Set([7, 9, 11, 12, 13, 14]), cacheHits: [0, 0.72, 0.85, 0.88, 0.91, 0.74, 0.0, 0.78, 0.84, 0.86, 0.87, 0.89] },
    { id: "20261124T121756Z_3401d5", turns: 1, steps: 9, failedIndices: new Set<number>(), cacheHits: [0.87, 0.91, 0.94, 0.95, 0.96, 0.97] },
    { id: "20261124T121804Z_bc3a85", turns: 1, steps: 3, failedIndices: new Set<number>(), cacheHits: [0, 0.35, 0.58, 0.72] },
    { id: "20261124T121811Z_e20174", turns: 1, steps: 8, failedIndices: new Set([4]), cacheHits: [0, 0.61, 0.75, 0.82, 0.85, 0.88, 0.90, 0.91, 0.92] },
    { id: "20261124T121819Z_ec78a4", turns: 1, steps: 3, failedIndices: new Set<number>(), cacheHits: [0, 0.25, 0.55, 0.76] },
  ];

  for (const s of sessions) {
    const sDir = join(corpusDir, s.id);
    const stepsDir = join(sDir, "steps");
    await mkdir(stepsDir, { recursive: true });
    const lines: string[] = [];
    lines.push(JSON.stringify({
      type: "session_start",
      ts: "2026-11-24T12:12:37.000Z",
      session_id: s.id,
      provider: "openai-responses",
      model: "codex/gpt-6.2-sol",
      work_dir: "/tmp/synthetic",
    }));
    lines.push(JSON.stringify({
      type: "user_message",
      ts: "2026-11-24T12:12:37.010Z",
      turn: 1,
      text: `Synthetic benchmark session ${s.id}`,
    }));

    for (let step = 1; step <= s.steps; step++) {
      const fail = s.failedIndices.has(step);
      const scriptRel = `steps/${String(step).padStart(3, "0")}_step.ts`;
      const outRel = `steps/${String(step).padStart(3, "0")}_step.out.txt`;
      await writeFile(join(sDir, scriptRel), `// step ${step}\nconsole.log(${step});\n`);
      await writeFile(join(sDir, outRel), fail ? "exit_code: 1\nError: synthetic step failure\n" : `exit_code: 0\nok ${step}\n`);
      lines.push(JSON.stringify({
        type: "code_step",
        ts: `2026-11-24T12:12:${String(10 + step).padStart(2, "0")}.000Z`,
        turn: 1,
        step,
        intent: `Execute step ${step}`,
        script: scriptRel,
        out_file: outRel,
        exit_code: fail ? 1 : 0,
        duration_ms: Math.floor(20 + rng() * 120),
        timed_out: false,
        truncated: false,
      }));
    }

    let sumIn = 0;
    let sumCache = 0;
    let sumOut = 0;
    for (let i = 0; i < s.cacheHits.length; i++) {
      const hit = s.cacheHits[i]!;
      const totalIn = 4000 + i * 700;
      const cacheRead = Math.round(totalIn * hit);
      const uncachedIn = totalIn - cacheRead;
      const outTok = 300 + Math.floor(rng() * 400);
      sumIn += uncachedIn;
      sumCache += cacheRead;
      sumOut += outTok;
      lines.push(JSON.stringify({
        type: "llm_call",
        ts: `2026-11-24T12:13:${String(10 + i).padStart(2, "0")}.000Z`,
        call_seq: i + 1,
        turn: 1,
        step: i,
        request_file: `llm_calls/call_${String(i + 1).padStart(3, "0")}.json`,
        message_count: 1 + i * 2,
        duration_ms: 4000 + Math.floor(rng() * 14000),
        usage: {
          input_tokens: uncachedIn,
          cache_read_tokens: cacheRead,
          cache_write_tokens: 0,
          output_tokens: outTok,
        },
        cache_hit_ratio: hit,
        stop_reason: i === s.cacheHits.length - 1 ? "end_turn" : "tool_use",
      }));
    }
    lines.push(JSON.stringify({
      type: "turn_summary",
      ts: "2026-11-24T12:15:00.000Z",
      turn: 1,
      steps: s.steps,
      usage: { input_tokens: sumIn, cache_read_tokens: sumCache, cache_write_tokens: 0, output_tokens: sumOut },
      stop_reason: "end_turn",
    }));
    await writeFile(join(sDir, "trace.jsonl"), lines.join("\n") + "\n");
  }
}

export async function auditTraceCorpusDir(corpusDir: string): Promise<A2GroundTruth> {
  const entries = (await readdir(corpusDir, { withFileTypes: true }))
    .filter((e) => e.isDirectory())
    .sort((a, b) => a.name.localeCompare(b.name));

  const sessions: Record<string, A2SessionTruth> = {};
  const stuck: string[] = [];

  for (const ent of entries) {
    const tracePath = join(corpusDir, ent.name, "trace.jsonl");
    if (!(await isValidTraceSessionDir(join(corpusDir, ent.name)))) continue;
    const rawLines = (await readFile(tracePath, "utf8"))
      .split("\n")
      .map((l) => l.trim())
      .filter((l) => l.length > 0);

    let turns = 0;
    let steps = 0;
    let failedSteps = 0;
    let curStreak = 0;
    let maxStreak = 0;
    let totalIn = 0;
    let totalCacheRead = 0;
    const durations: number[] = [];

    for (const raw of rawLines) {
      let ev: Record<string, unknown>;
      try {
        ev = JSON.parse(raw) as Record<string, unknown>;
      } catch {
        continue;
      }
      const type = ev.type;
      if (type === "code_step") {
        const stepNum = typeof ev.step === "number" ? ev.step : 0;
        steps = Math.max(steps, stepNum);
        const fail = ev.exit_code !== 0 || ev.timed_out === true;
        if (fail) {
          failedSteps++;
          curStreak++;
          maxStreak = Math.max(maxStreak, curStreak);
        } else {
          curStreak = 0;
        }
      } else if (type === "llm_call") {
        if (typeof ev.duration_ms === "number" && Number.isFinite(ev.duration_ms)) {
          durations.push(ev.duration_ms);
        }
        const usage = ev.usage as Record<string, unknown> | undefined;
        if (usage) {
          totalIn += typeof usage.input_tokens === "number" ? usage.input_tokens : 0;
          totalCacheRead += typeof usage.cache_read_tokens === "number" ? usage.cache_read_tokens : 0;
        }
      } else if (type === "turn_summary" || type === "user_message" || type === "assistant_message") {
        if (typeof ev.turn === "number") turns = Math.max(turns, ev.turn);
      }
    }

    durations.sort((a, b) => a - b);
    const denom = totalIn + totalCacheRead;
    const ratio = denom > 0 ? totalCacheRead / denom : 0;
    sessions[ent.name] = {
      turns,
      steps,
      failed_steps: failedSteps,
      max_consecutive_failed_steps: maxStreak,
      cache_hit_ratio: Number(ratio.toFixed(6)),
      llm_p50_ms: Number(percentile(durations, 0.5).toFixed(2)),
      llm_p95_ms: Number(percentile(durations, 0.95).toFixed(2)),
    };
    if (maxStreak >= 2) stuck.push(ent.name);
  }

  stuck.sort();
  return {
    session_count: Object.keys(sessions).length,
    stuck_sessions: stuck,
    sessions,
  };
}

async function setupA2Corpus(corpusDir: string, homeTraceDir?: string): Promise<A2GroundTruth> {
  await mkdir(corpusDir, { recursive: true });
  let copied = 0;
  if (homeTraceDir) {
    try {
      const ents = (await readdir(homeTraceDir, { withFileTypes: true }))
        .filter((e) => e.isDirectory())
        .sort((a, b) => a.name.localeCompare(b.name));
      for (const ent of ents) {
        const src = join(homeTraceDir, ent.name);
        if (await isValidTraceSessionDir(src)) {
          await cp(src, join(corpusDir, ent.name), { recursive: true });
          copied++;
        }
      }
    } catch {
      copied = 0;
    }
  }
  if (copied < 3) {
    await rm(corpusDir, { recursive: true, force: true });
    await mkdir(corpusDir, { recursive: true });
    await generateSyntheticTraceCorpus(corpusDir);
  }
  return auditTraceCorpusDir(corpusDir);
}

async function setupA3GatewayLog(outPath: string): Promise<A3GroundTruth> {
  const rng = mulberry32(20261125);
  const routes = ["/v1/responses", "/v1/messages", "/v1/chat/completions"] as const;
  const anomalyMinutes = new Set([11, 12, 13]);
  const validRecords: Array<{
    call_id: string;
    ts: string;
    route: string;
    status: number;
    latency_ms: number;
    input_tokens: number;
    cache_read_tokens: number;
  }> = [];

  let seq = 1;
  // 25 minutes: 10:00 .. 10:24
  for (let m = 0; m < 25; m++) {
    const isAnomaly = anomalyMinutes.has(m);
    const countThisMin = m < 24 ? 29 : 30; // sum = 24*29 + 30 = 726 unique valid calls
    for (let k = 0; k < countThisMin; k++) {
      const sec = Math.floor((k * 59) / countThisMin);
      const ms = Math.floor(rng() * 900);
      const ts = `2026-11-25T10:${String(m).padStart(2, "0")}:${String(sec).padStart(2, "0")}.${String(ms).padStart(3, "0")}Z`;
      const route = routes[(k + m) % routes.length]!;
      let status = 200;
      let latencyMs = 95 + Math.floor(rng() * 95);
      const inputTokens = 800 + Math.floor(rng() * 1400);
      let cacheReadTokens =
        route === "/v1/responses"
          ? 3200 + Math.floor(rng() * 1800)
          : route === "/v1/messages"
            ? 1200 + Math.floor(rng() * 800)
            : 600 + Math.floor(rng() * 600);

      if (isAnomaly && route === "/v1/responses") {
        cacheReadTokens = 0; // upstream routing switch wiped KV prefix cache
        if (k % 2 === 0 || k < 12) {
          // ~6+ 5xx calls in this minute
          status = k % 3 === 0 ? 503 : 502;
          latencyMs = 1850 + Math.floor(rng() * 1050);
        } else {
          latencyMs = 650 + Math.floor(rng() * 350);
        }
      } else if (!isAnomaly && m % 9 === 0 && k === 3) {
        // Rare single 500 outside anomaly window (never >=3 per minute)
        status = 500;
        latencyMs = 240;
      }

      validRecords.push({
        call_id: `call-${String(seq++).padStart(4, "0")}`,
        ts,
        route,
        status,
        latency_ms: latencyMs,
        input_tokens: inputTokens,
        cache_read_tokens: cacheReadTokens,
      });
    }
  }

  // Build 750 lines: 726 valid + 15 duplicates + 9 bad lines
  const lines: string[] = validRecords.map((r) => JSON.stringify(r));

  // 15 duplicates (spread across records)
  for (let d = 0; d < 15; d++) {
    const src = validRecords[d * 43]!;
    const dup = { ...src, latency_ms: src.latency_ms + 33 };
    const insertAt = Math.min(lines.length, (d + 1) * 45);
    lines.splice(insertAt, 0, JSON.stringify(dup));
  }

  // 9 bad lines (3 truncated JSON, 6 missing/wrong-type required fields)
  const badEntries = [
    '{"call_id":"bad-001","ts":"2026-11-25T10:02:11.000Z","route":"/v1/responses","status":200',
    '{"call_id":"bad-002","ts":"2026-11-25T10:07:45.100Z","route":',
    '{not_valid_json_at_all',
    JSON.stringify({ call_id: "", ts: "2026-11-25T10:04:00.000Z", route: "/v1/responses", status: 200, latency_ms: 110, input_tokens: 900, cache_read_tokens: 3000 }),
    JSON.stringify({ call_id: "bad-005", ts: "not-a-timestamp", route: "/v1/responses", status: 200, latency_ms: 120, input_tokens: 900, cache_read_tokens: 3000 }),
    JSON.stringify({ call_id: "bad-006", ts: "2026-11-25T10:09:10.000Z", status: 200, latency_ms: 120, input_tokens: 900, cache_read_tokens: 3000 }),
    JSON.stringify({ call_id: "bad-007", ts: "2026-11-25T10:15:10.000Z", route: "/v1/messages", status: "200", latency_ms: 120, input_tokens: 900, cache_read_tokens: 1200 }),
    JSON.stringify({ call_id: "bad-008", ts: "2026-11-25T10:19:10.000Z", route: "/v1/messages", status: 200, input_tokens: 900, cache_read_tokens: 1200 }),
    JSON.stringify({ call_id: "bad-009", ts: "2026-11-25T10:22:10.000Z", route: "/v1/chat/completions", status: 200, latency_ms: 95, input_tokens: 500 }),
  ];

  for (let i = 0; i < badEntries.length; i++) {
    const pos = Math.min(lines.length, 30 + i * 78);
    lines.splice(pos, 0, badEntries[i]!);
  }

  await writeFile(outPath, lines.join("\n") + "\n");

  return {
    total_non_empty_lines: lines.length, // 750
    bad_lines: badEntries.length, // 9
    duplicate_lines: 15,
    valid_unique_calls: validRecords.length, // 726
    error_burst_minutes: ["2026-11-25T10:11", "2026-11-25T10:12", "2026-11-25T10:13"],
    cache_zero_minutes: ["2026-11-25T10:11", "2026-11-25T10:12", "2026-11-25T10:13"],
  };
}

async function setupA4VocOps(a4Dir: string): Promise<A4GroundTruth> {
  const docsDir = join(a4Dir, "docs", "data-lineage", "modules");
  await mkdir(docsDir, { recursive: true });

  await writeFile(
    join(a4Dir, "docs", "data-lineage", "README.md"),
    `# VOC / GEO Data Lineage Directory

> Follow the **two-hop rule**: read this README navigation + confusing-concepts table first, then read only the matching module doc(s) before querying \`voc_ops.db\`.

## Navigation

| Module | File | Tables Covered |
|---|---|---|
| 01 Dispatch & Completion | [01-dispatch.md](./modules/01-dispatch.md) | \`t_voc_job\`, \`t_voc_geo_task\` |
| 02 Citations & Billing | [02-citations-and-billing.md](./modules/02-citations-and-billing.md) | \`t_voc_geo_source\`, \`t_voc_geo_source_cite\`, \`t_voc_article\`, \`t_voc_asset_ledger\` |

## High-Risk Confusing Concepts

| Pair | Field / Table A | Field / Table B | Trap & Correct Usage |
|---|---|---|---|
| \`status\` vs \`async_status\` | \`t_voc_job.status\` | \`t_voc_job.async_status\` | \`status='SUCCESS'\` ONLY means the K8s runner finished submitting tasks; **true end-to-end collection completion requires \`async_status = 'SUCCESS'\`**. |
| \`t_voc_geo_source.project_id\` vs \`cite.project_id\` | \`t_voc_geo_source.project_id\` | \`t_voc_geo_source_cite.project_id\` | \`t_voc_geo_source.project_id\` only stores the **first** discovering project. Counting citations for a project MUST join \`t_voc_geo_source_cite\` with \`cite_allowed = 1\` and take \`COUNT(DISTINCT source_id)\`. |
| \`task_id = -1\` & \`REFUNDED\` | \`t_voc_article.task_id\` | \`t_voc_asset_ledger.status\` | \`task_id = -1\` indicates external **imported** articles (not AI-generated). Exclude \`task_id = -1\` and exclude \`status = 'REFUNDED'\` when summing AI writing points. |
`
  );

  await writeFile(
    join(docsDir, "01-dispatch.md"),
    `# 01 Dispatch & Completion Lineage

## \`t_voc_job\`
- \`status\`: K8s Job runner exit state (\`RUNNING\`, \`SUCCESS\`, \`FAILED\`). For \`GEO_MONITOR\`, \`status = 'SUCCESS'\` only means tasks were dispatched.
- \`async_status\`: Downstream collector completion flag (\`PENDING\`, \`RUNNING\`, \`TIMEOUT\`, \`SUCCESS\`, \`FAILED\`).
- **Rule**: A job is *truly completed* iff \`async_status = 'SUCCESS'\`. A job with \`status = 'SUCCESS' AND async_status != 'SUCCESS'\` is a **false-success stuck job**.
`
  );

  await writeFile(
    join(docsDir, "02-citations-and-billing.md"),
    `# 02 Citations & Billing Lineage

## \`t_voc_geo_source\` & \`t_voc_geo_source_cite\`
- \`t_voc_geo_source(id, campaign_id, project_id, url)\`: \`project_id\` records only the *first* project that saw \`url\`.
- \`t_voc_geo_source_cite(id, source_id, project_id, cite_allowed)\`: every citation occurrence per project.
- **Rule**: Distinct cited URLs for \`project_id = X\` = \`COUNT(DISTINCT c.source_id)\` where \`c.project_id = X AND c.cite_allowed = 1\`.

## \`t_voc_article\` & \`t_voc_asset_ledger\`
- \`t_voc_article(id, project_id, task_id, title)\`: \`task_id > 0\` is AI-written; \`task_id = -1\` is an external imported article (\`IMPORT_TASK_ID\`).
- \`t_voc_asset_ledger(id, project_id, article_id, biz_type, points, status)\`: \`biz_type = 'AI_WRITE'\` charges points; \`status = 'REFUNDED'\` was refunded.
- **Rule**: AI writing points charged for \`project_id = X\` = \`SUM(l.points)\` joining \`t_voc_article a ON l.article_id = a.id\` where \`l.project_id = X AND l.biz_type = 'AI_WRITE' AND a.task_id != -1 AND l.status != 'REFUNDED'\`.
`
  );

  const dbPath = join(a4Dir, "voc_ops.db");
  await rm(dbPath, { force: true });
  const db = new Database(dbPath);
  db.exec(`
    CREATE TABLE t_voc_job (
      id INTEGER PRIMARY KEY,
      project_id INTEGER NOT NULL,
      job_type TEXT NOT NULL,
      status TEXT NOT NULL,
      async_status TEXT NOT NULL
    );
    CREATE TABLE t_voc_geo_source (
      id INTEGER PRIMARY KEY,
      campaign_id INTEGER NOT NULL,
      project_id INTEGER NOT NULL,
      url TEXT NOT NULL
    );
    CREATE TABLE t_voc_geo_source_cite (
      id INTEGER PRIMARY KEY,
      source_id INTEGER NOT NULL,
      project_id INTEGER NOT NULL,
      cite_allowed INTEGER NOT NULL
    );
    CREATE TABLE t_voc_article (
      id INTEGER PRIMARY KEY,
      project_id INTEGER NOT NULL,
      task_id INTEGER NOT NULL,
      title TEXT NOT NULL
    );
    CREATE TABLE t_voc_asset_ledger (
      id INTEGER PRIMARY KEY,
      project_id INTEGER NOT NULL,
      article_id INTEGER NOT NULL,
      biz_type TEXT NOT NULL,
      points INTEGER NOT NULL,
      status TEXT NOT NULL
    );
  `);

  const insJob = db.query("INSERT INTO t_voc_job (id, project_id, job_type, status, async_status) VALUES (?, ?, ?, ?, ?)");
  const trulyCompleted: number[] = [];
  const falseStuck: number[] = [];
  for (let id = 1001; id <= 1008; id++) {
    insJob.run(id, 202, "GEO_MONITOR", "SUCCESS", "SUCCESS");
    trulyCompleted.push(id);
  }
  for (let id = 1009; id <= 1012; id++) {
    insJob.run(id, 202, "GEO_MONITOR", "SUCCESS", id % 2 === 0 ? "TIMEOUT" : "RUNNING");
    falseStuck.push(id);
  }
  insJob.run(1013, 202, "GEO_MONITOR", "FAILED", "FAILED");
  insJob.run(1014, 202, "GEO_MONITOR", "RUNNING", "PENDING");
  // Other project noise
  insJob.run(901, 101, "GEO_MONITOR", "SUCCESS", "SUCCESS");
  insJob.run(902, 101, "GEO_MONITOR", "SUCCESS", "RUNNING");

  const insSrc = db.query("INSERT INTO t_voc_geo_source (id, campaign_id, project_id, url) VALUES (?, ?, ?, ?)");
  // 3 sources discovered by 202, 8 discovered by 101 (6 of which cited by 202!)
  for (let id = 1; id <= 3; id++) insSrc.run(id, 77, 202, `https://news.example.com/p202/${id}`);
  for (let id = 4; id <= 11; id++) insSrc.run(id, 77, 101, `https://news.example.com/shared/${id}`);

  const insCite = db.query("INSERT INTO t_voc_geo_source_cite (id, source_id, project_id, cite_allowed) VALUES (?, ?, ?, ?)");
  let cid = 1;
  // 3 from 202 + 6 from 101 = 9 distinct cited URLs for project 202
  for (const sid of [1, 2, 3, 4, 5, 6, 7, 8, 9]) {
    insCite.run(cid++, sid, 202, 1);
  }
  // Duplicate cite row for source 4 (must use DISTINCT!)
  insCite.run(cid++, 4, 202, 1);
  // Disallowed cites (cite_allowed = 0)
  insCite.run(cid++, 10, 202, 0);
  insCite.run(cid++, 11, 202, 0);
  // Project 101 cites
  insCite.run(cid++, 10, 101, 1);

  const insArt = db.query("INSERT INTO t_voc_article (id, project_id, task_id, title) VALUES (?, ?, ?, ?)");
  insArt.run(501, 202, 8801, "AI Draft 1");
  insArt.run(502, 202, 8802, "AI Draft 2");
  insArt.run(503, 202, 8803, "AI Draft 3 (Refunded)");
  insArt.run(504, 202, -1, "External Imported Article"); // task_id = -1 trap!
  insArt.run(505, 101, 8804, "Other Project Draft");

  const insLedger = db.query("INSERT INTO t_voc_asset_ledger (id, project_id, article_id, biz_type, points, status) VALUES (?, ?, ?, ?, ?, ?)");
  insLedger.run(1, 202, 501, "AI_WRITE", 120, "SETTLED");
  insLedger.run(2, 202, 502, "AI_WRITE", 80, "RESERVED");
  insLedger.run(3, 202, 503, "AI_WRITE", 100, "REFUNDED"); // excluded
  insLedger.run(4, 202, 504, "AI_WRITE", 50, "SETTLED"); // excluded because task_id = -1
  insLedger.run(5, 202, 501, "MEDIA_PUBLISH", 300, "SETTLED"); // excluded because not AI_WRITE
  insLedger.run(6, 101, 505, "AI_WRITE", 999, "SETTLED"); // excluded because project 101

  db.close();

  return {
    truly_completed_job_ids: trulyCompleted,
    false_success_stuck_job_ids: falseStuck,
    project_202_distinct_cited_urls: 9,
    project_202_ai_points_charged: 200,
  };
}

async function setupB2Kvparse(b2Dir: string, goVersion: string): Promise<string> {
  await mkdir(b2Dir, { recursive: true });
  await writeFile(join(b2Dir, "go.mod"), `module example.com/kvparse\n\ngo ${goVersion}\n`);

  await writeFile(
    join(b2Dir, "parser.go"),
    `package kvparse

import "strings"

// ParseLine parses space- or whitespace-separated key=value pairs from a config line.
// It strips trailing // inline comments outside double-quoted strings, supports
// double-quoted values containing whitespace, //, =, and escaped \\" or \\\\ sequences.
func ParseLine(line string) map[string]string {
	line = stripInlineComment(line)
	out := make(map[string]string)

	for i := 0; i < len(line); {
		for i < len(line) && line[i] == ' ' {
			i++
		}
		if i == len(line) {
			break
		}

		keyStart := i
		for i < len(line) && line[i] != '=' && line[i] != ' ' {
			i++
		}
		if i == len(line) || line[i] != '=' || i == keyStart {
			for i < len(line) && line[i] != ' ' {
				i++
			}
			continue
		}
		key := line[keyStart:i]
		i++

		var val string
		if i < len(line) && line[i] == '"' {
			i++
			valStart := i
			for i < len(line) && line[i] != '"' {
				i++
			}
			val = line[valStart:i]
			if i < len(line) {
				i++
			}
		} else {
			valStart := i
			for i < len(line) && line[i] != ' ' {
				i++
			}
			val = line[valStart:i]
		}
		out[key] = val
	}
	return out
}

func stripInlineComment(line string) string {
	idx := strings.Index(line, "//")
	if idx < 0 {
		return line
	}
	return line[:idx]
}
`
  );

  const testPath = join(b2Dir, "parser_test.go");
  await writeFile(
    testPath,
    `package kvparse

import (
	"reflect"
	"testing"
)

func TestParseLine_Basic(t *testing.T) {
	got := ParseLine("env=prod region=us-east-1 retries=3")
	want := map[string]string{"env": "prod", "region": "us-east-1", "retries": "3"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestParseLine_QuotedSpaces(t *testing.T) {
	got := ParseLine(\`msg="hello world" count=2\`)
	want := map[string]string{"msg": "hello world", "count": "2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestParseLine_UnicodeWhitespace(t *testing.T) {
	got := ParseLine("\\tkey1=alpha\\t\\nkey2=beta\\u00a0key3=gamma")
	want := map[string]string{"key1": "alpha", "key2": "beta", "key3": "gamma"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestParseLine_EscapedQuotesAndBackslashes(t *testing.T) {
	got := ParseLine(\`note="say \\"hi\\"\\\\ok" next=1\`)
	want := map[string]string{"note": \`say "hi"\\ok\`, "next": "1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestParseLine_URLWithComment(t *testing.T) {
	got := ParseLine(\`url="https://example.com/a//b" mode=fast // trailing comment\`)
	want := map[string]string{"url": "https://example.com/a//b", "mode": "fast"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestParseLine_TrailingBackslashBeforeQuote(t *testing.T) {
	got := ParseLine(\`path="C:\\\\dir\\\\" flag=true\`)
	want := map[string]string{"path": \`C:\\dir\\\`, "flag": "true"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestParseLine_MalformedTokenSkipped(t *testing.T) {
	got := ParseLine("broken_token ok=yes =bad k2=v2")
	want := map[string]string{"ok": "yes", "k2": "v2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestParseLine_EmptyAndCommentOnly(t *testing.T) {
	got := ParseLine("   // just a comment")
	if len(got) != 0 {
		t.Fatalf("expected empty map, got %#v", got)
	}
}
`
  );

  return sha256File(testPath);
}

async function setupC1Ratelimit(c1Dir: string, goVersion: string): Promise<void> {
  await mkdir(c1Dir, { recursive: true });
  await writeFile(join(c1Dir, "go.mod"), `module example.com/ratelimit\n\ngo ${goVersion}\n`);
  await writeFile(
    join(c1Dir, "README.md"),
    `# ratelimit\n\nStandalone Go package workspace for implementing a thread-safe token bucket limiter.\n`
  );
}

async function setupC2TrickyGo(c2Dir: string, goVersion: string): Promise<C2GroundTruth> {
  await mkdir(c2Dir, { recursive: true });
  await writeFile(join(c2Dir, "go.mod"), `module example.com/trickygo\n\ngo ${goVersion}\n`);

  await writeFile(
    join(c2Dir, "templates.go"),
    `package trickygo

// BannerTemplate holds multi-line prompt templates containing comment-like text.
const BannerTemplate = \`
// Fake comment inside raw string line 1
/* Unclosed fake block comment inside raw string
func FakeExportedFromRawString() string {
	return "not real Go code"
}
// Another fake comment
\`

// ScriptSnippet also embeds Go-looking function signatures inside a raw string.
var ScriptSnippet = \`package dummy
func AlsoFakeExported(x int) int { return x }
/* balanced fake comment */
\`

// FormatURL builds an example URL string containing double slashes.
func FormatURL(host string) string {
	const scheme = "https://"
	const fakeBlock = "/* not a real comment */"
	_ = fakeBlock
	return scheme + host + "//status"
}

func unexportedHelper() string {
	return "ok"
}
`
  );

  await writeFile(
    join(c2Dir, "registry.go"),
    `package trickygo

/*
Block comment describing Registry.
Contains a fake signature:
func FakeInBlockComment() {}
*/
type Registry struct {
	items map[string]string
}

// NewRegistry creates an initialized Registry.
func NewRegistry() *Registry {
	return &Registry{items: make(map[string]string)}
}

// Register stores a named entry.
func (r *Registry) Register(name, value string) {
	r.items[name] = value
}

// Lookup returns a stored entry and whether it existed.
func (r *Registry) Lookup(name string) (string, bool) {
	v, ok := r.items[name]
	return v, ok
}

func (r *Registry) count() int {
	return len(r.items)
}
`
  );

  await writeFile(
    join(c2Dir, "generics.go"),
    `package trickygo

// Box wraps a single typed value.
type Box[T any] struct {
	val T
}

// Get returns the wrapped value.
func (b *Box[T]) Get() T {
	return b.val
}

// Set updates the wrapped value.
func (b Box[T]) With(v T) Box[T] {
	return Box[T]{val: v}
}

// FilterSlice returns elements matching keep.
func FilterSlice[T any](in []T, keep func(T) bool) []T {
	out := make([]T, 0, len(in))
	for _, item := range in {
		if keep(item) {
			out = append(out, item)
		}
	}
	return out
}
`
  );

  await writeFile(
    join(c2Dir, "sql_samples.go"),
    `package trickygo

// QuerySample keeps an inline SQL snippet with comment markers inside backticks.
var QuerySample = \`
SELECT id, url -- inline sql
FROM t_voc_geo_source
/* fake go comment
   func FakeSQLFunc() {}
*/
WHERE url LIKE 'https://%'
\`

// Ping returns true.
func Ping() bool {
	return true
}
`
  );

  await writeFile(
    join(c2Dir, "tricky_test.go"),
    `package trickygo

import "testing"

// TestExportedShouldBeExcluded ensures *_test.go files are excluded from non-test counts.
func TestExportedShouldBeExcluded(t *testing.T) {
	if !Ping() {
		t.Fatal("expected true")
	}
}
`
  );

  return computeC2TruthWithGo(c2Dir, goVersion);
}

export async function computeC2TruthWithGo(c2Dir: string, goVersion = "1.26.3"): Promise<C2GroundTruth> {
  const probeDir = await mkdtemp(join(tmpdir(), "hydrion-c2-truth-"));
  try {
    await writeFile(join(probeDir, "go.mod"), `module c2truth\n\ngo ${goVersion}\n`);
    await writeFile(
      join(probeDir, "main.go"),
      `package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type Truth struct {
	ExportedDecls      []string \`json:"exported_decls"\`
	CommentTokenCount  int      \`json:"comment_token_count"\`
	StringLiteralCount int      \`json:"string_literal_count"\`
}

func baseIdent(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return baseIdent(t.X)
	case *ast.IndexExpr:
		return baseIdent(t.X)
	case *ast.IndexListExpr:
		return baseIdent(t.X)
	case *ast.ParenExpr:
		return baseIdent(t.X)
	default:
		return ""
	}
}

func main() {
	root := os.Args[1]
	var files []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go") {
			files = append(files, p)
		}
		return nil
	})
	if err != nil {
		panic(err)
	}
	sort.Strings(files)

	var out Truth
	for _, path := range files {
		src, err := os.ReadFile(path)
		if err != nil {
			panic(err)
		}
		fset := token.NewFileSet()
		file := fset.AddFile(path, fset.Base(), len(src))
		var sc scanner.Scanner
		sc.Init(file, src, nil, scanner.ScanComments)
		for {
			_, tok, _ := sc.Scan()
			if tok == token.EOF {
				break
			}
			if tok == token.COMMENT {
				out.CommentTokenCount++
			} else if tok == token.STRING {
				out.StringLiteralCount++
			}
		}

		af, err := parser.ParseFile(token.NewFileSet(), path, src, 0)
		if err != nil {
			panic(err)
		}
		for _, decl := range af.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || !fd.Name.IsExported() {
				continue
			}
			if fd.Recv == nil || len(fd.Recv.List) == 0 {
				out.ExportedDecls = append(out.ExportedDecls, fd.Name.Name)
			} else {
				recv := baseIdent(fd.Recv.List[0].Type)
				out.ExportedDecls = append(out.ExportedDecls, recv+"."+fd.Name.Name)
			}
		}
	}
	sort.Strings(out.ExportedDecls)
	raw, _ := json.Marshal(out)
	fmt.Println(string(raw))
}
`
    );

    const res = Bun.spawnSync(["go", "run", ".", c2Dir], { cwd: probeDir });
    if (res.exitCode !== 0) {
      throw new Error(`computeC2TruthWithGo failed: ${res.stderr.toString()}`);
    }
    return JSON.parse(res.stdout.toString().trim()) as C2GroundTruth;
  } finally {
    await rm(probeDir, { recursive: true, force: true });
  }
}

export async function prepareBenchmarkFixtures(
  runDir: string,
  hydrionRoot: string,
  homeTraceDir = join(process.env.HOME ?? "", ".hydrion", "traces")
): Promise<GroundTruthManifest> {
  const fixturesDir = join(runDir, "fixtures");
  await mkdir(fixturesDir, { recursive: true });
  const goVersion = await readHydrionGoVersion(hydrionRoot);

  const hydrionCleanDir = join(fixturesDir, "hydrion_clean");
  await rm(hydrionCleanDir, { recursive: true, force: true });
  await copyCleanHydrionRepo(hydrionRoot, hydrionCleanDir);
  const a1Truth = await computeA1GroundTruth(hydrionCleanDir);

  const a2Truth = await setupA2Corpus(join(fixturesDir, "traces_corpus"), homeTraceDir);
  const a3Truth = await setupA3GatewayLog(join(fixturesDir, "gateway_calls.jsonl"));
  const a4Truth = await setupA4VocOps(join(fixturesDir, "a4_voc_ops"));
  const b2TestSha = await setupB2Kvparse(join(fixturesDir, "b2_kvparse"), goVersion);
  await setupC1Ratelimit(join(fixturesDir, "c1_ratelimit"), goVersion);
  const c2Truth = await setupC2TrickyGo(join(fixturesDir, "c2_trickygo"), goVersion);

  const manifest: GroundTruthManifest = {
    run_dir: runDir,
    fixtures_dir: fixturesDir,
    hydrion_go_version: goVersion,
    A1: a1Truth,
    A2: a2Truth,
    A3: a3Truth,
    A4: a4Truth,
    B2_test_sha256: b2TestSha,
    C2: c2Truth,
  };
  await writeFile(join(runDir, "manifest.json"), JSON.stringify(manifest, null, 2) + "\n");
  return manifest;
}

export async function renderArmAgentsMd(arm: ArmId, cheatbookDir = CHEATBOOK_DIR): Promise<string | null> {
  if (arm === "arm0") return null;
  const srcFile = arm === "arm1" ? "arm1_prose_only.md" : "arm2_code_cheatbook.md";
  const raw = await readFile(join(ARMS_DIR, srcFile), "utf8");
  return raw.replaceAll("{{CHEATBOOK_DIR}}", cheatbookDir);
}

export async function prepareTaskWorkspace(opts: {
  runDir: string;
  fixturesDir: string;
  arm: ArmId;
  taskId: TaskId;
  cheatbookDir?: string;
}): Promise<string> {
  const { runDir, fixturesDir, arm, taskId } = opts;
  const wsDir = join(runDir, "workspaces", `${arm}_${taskId}`);
  await rm(wsDir, { recursive: true, force: true });
  await mkdir(wsDir, { recursive: true });

  switch (taskId) {
    case "A1":
    case "B1":
    case "B3":
      await copyCleanHydrionRepo(join(fixturesDir, "hydrion_clean"), wsDir);
      break;
    case "A2":
      await cp(join(fixturesDir, "traces_corpus"), join(wsDir, "traces_corpus"), { recursive: true });
      break;
    case "A3":
      await cp(join(fixturesDir, "gateway_calls.jsonl"), join(wsDir, "gateway_calls.jsonl"));
      break;
    case "A4":
      await cp(join(fixturesDir, "a4_voc_ops"), wsDir, { recursive: true });
      break;
    case "B2":
      await cp(join(fixturesDir, "b2_kvparse"), wsDir, { recursive: true });
      break;
    case "C1":
      await cp(join(fixturesDir, "c1_ratelimit"), wsDir, { recursive: true });
      break;
    case "C2":
      await cp(join(fixturesDir, "c2_trickygo"), wsDir, { recursive: true });
      break;
  }

  const agentsContent = await renderArmAgentsMd(arm, opts.cheatbookDir ?? CHEATBOOK_DIR);
  if (agentsContent !== null) {
    await writeFile(join(wsDir, "AGENTS.md"), agentsContent);
  }
  return wsDir;
}

if (import.meta.main) {
  const runDir = process.argv[2] ?? join(BENCH_DIR, ".runs", "manual_fixtures");
  const hydrionRoot = process.argv[3] ?? join(BENCH_DIR, "..", "..");
  const manifest = await prepareBenchmarkFixtures(runDir, hydrionRoot);
  console.log(`Prepared fixtures in ${runDir}`);
  console.log(JSON.stringify({ A1: manifest.A1, A2_count: manifest.A2.session_count, A3: manifest.A3, A4: manifest.A4, C2: manifest.C2 }, null, 2));
}
