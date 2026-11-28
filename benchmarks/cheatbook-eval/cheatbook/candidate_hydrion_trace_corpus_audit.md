---
id: candidate_hydrion_trace_corpus_audit
tier: candidate
confidence: 0.72
scope:
  languages: [typescript, javascript]
  sandbox: [typescript, javascript]
  mode: read-only
provenance:
  positive_traces: [20261124T121756Z_3401d5#step3, 20261124T121756Z_3401d5#step7]
  verified_at: 2026-11-25
when_to_use: >
  Auditing a directory of `hydrion` session trace subdirectories (`<id>/trace.jsonl`) for turns,
  code step failures, consecutive failure streaks, cache hit ratio, and LLM call latency percentiles.
limitations: >
  Assumes hydrion JSONL event schema (`session_start`, `code_step`, `llm_call`, `turn_summary`).
  Tolerate blank lines or a truncated trailing line when scanning `trace.jsonl`.
---

### 1. `hydrion` Trace Schema & Per-Session Aggregator

Key events inside `<session_dir>/trace.jsonl`:
- `code_step`: `{ turn, step, intent, script, out_file, exit_code, duration_ms, timed_out }` — step failed iff `exit_code !== 0 || timed_out === true`.
- `llm_call`: `{ turn, step, duration_ms, usage: { input_tokens, cache_read_tokens, cache_write_tokens, output_tokens }, cache_hit_ratio, stop_reason }`.
- `turn_summary`: `{ turn, steps, usage: { input_tokens, cache_read_tokens, cache_write_tokens, output_tokens }, stop_reason }`.
- Overall session cache hit ratio: `total_cache_read / (total_input + total_cache_read)` (0 if denominator is 0).

```ts
import { readdir, readFile } from "node:fs/promises";
import { join } from "node:path";

function percentile(sorted: number[], p: number): number {
  if (!sorted.length) return 0;
  const idx = (sorted.length - 1) * p;
  const lo = Math.floor(idx), hi = Math.ceil(idx);
  return lo === hi ? sorted[lo] : sorted[lo] + (sorted[hi] - sorted[lo]) * (idx - lo);
}

const corpusDir = "traces_corpus";
for (const ent of (await readdir(corpusDir, { withFileTypes: true })).filter(e => e.isDirectory()).sort((a, b) => a.name.localeCompare(b.name))) {
  const lines = (await readFile(join(corpusDir, ent.name, "trace.jsonl"), "utf8")).split("\n").filter(l => l.trim());
  let turns = 0, steps = 0, failed = 0, curStreak = 0, maxStreak = 0;
  let totalIn = 0, totalCacheRead = 0;
  const durations: number[] = [];

  for (const raw of lines) {
    let ev: any;
    try { ev = JSON.parse(raw); } catch { continue; }
    if (ev.type === "code_step") {
      steps = Math.max(steps, ev.step ?? 0);
      const isFail = ev.exit_code !== 0 || ev.timed_out === true;
      if (isFail) { failed++; curStreak++; maxStreak = Math.max(maxStreak, curStreak); }
      else { curStreak = 0; }
    } else if (ev.type === "llm_call") {
      if (typeof ev.duration_ms === "number") durations.push(ev.duration_ms);
      totalIn += ev.usage?.input_tokens ?? 0;
      totalCacheRead += ev.usage?.cache_read_tokens ?? 0;
    } else if (ev.type === "turn_summary") {
      turns = Math.max(turns, ev.turn ?? 0);
    }
  }
  durations.sort((a, b) => a - b);
  const denom = totalIn + totalCacheRead;
  const hitRatio = denom > 0 ? totalCacheRead / denom : 0;
  console.log({ session: ent.name, turns, steps, failed, maxStreak, hitRatio, p50: percentile(durations, 0.5), p95: percentile(durations, 0.95) });
}
```

### 2. Pitfalls
- Sum `usage` from `llm_call` events OR `turn_summary` events—never both (that double-counts tokens).
- `code_step` events are already in chronological step order; compute consecutive failure streak sequentially across `code_step` events.
