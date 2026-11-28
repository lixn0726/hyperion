---
id: candidate_jsonl_quality_and_burst
tier: candidate
confidence: 0.74
scope:
  languages: [typescript, javascript]
  sandbox: [typescript, javascript]
  mode: read-only
provenance:
  positive_traces: [20261124T121819Z_ec78a4#step1, 20261124T121819Z_ec78a4#step2]
  verified_at: 2026-11-25
when_to_use: >
  Validating dirty JSONL logs (bad JSON, missing/wrong-type fields, ID deduplication), computing
  latency percentiles (p50/p95), and detecting per-minute error bursts or cache-hit drop windows.
limitations: >
  In-memory single-pass parser assumes JSONL fits comfortably in RAM (< ~100MB). Verify actual
  field names and dedup ID key with a tiny sample first instead of assuming schema.
---

### 1. Schema Probe + Single-Pass Quality / Dedup / Minute-Bucket Anomaly Template

```ts
const text = await Bun.file("gateway_calls.jsonl").text();
const rawLines = text.split("\n");
const nonEmpty = rawLines.filter((l) => l.trim().length > 0);

const seenIds = new Set<string>();
let badLines = 0;
let dupLines = 0;
const valid: Array<{ call_id: string; ts: string; route: string; status: number; latency_ms: number; input_tokens: number; cache_read_tokens: number }> = [];

for (const line of nonEmpty) {
  let o: any;
  try { o = JSON.parse(line); } catch { badLines++; continue; }
  const ok =
    typeof o?.call_id === "string" && o.call_id !== "" &&
    typeof o?.ts === "string" && !Number.isNaN(Date.parse(o.ts)) &&
    typeof o?.route === "string" && o.route !== "" &&
    typeof o?.status === "number" && Number.isFinite(o.status) &&
    typeof o?.latency_ms === "number" && Number.isFinite(o.latency_ms) &&
    typeof o?.input_tokens === "number" && Number.isFinite(o.input_tokens) &&
    typeof o?.cache_read_tokens === "number" && Number.isFinite(o.cache_read_tokens);
  if (!ok) { badLines++; continue; }
  if (seenIds.has(o.call_id)) { dupLines++; continue; } // keep first occurrence
  seenIds.add(o.call_id);
  valid.push(o);
}

function percentile(sorted: number[], p: number): number {
  if (!sorted.length) return NaN;
  const idx = (sorted.length - 1) * p;
  const lo = Math.floor(idx), hi = Math.ceil(idx);
  return lo === hi ? sorted[lo] : sorted[lo] + (sorted[hi] - sorted[lo]) * (idx - lo);
}

// Group by UTC minute: YYYY-MM-DDTHH:MM
const byMin = new Map<string, typeof valid>();
for (const r of valid) {
  const minKey = new Date(Date.parse(r.ts)).toISOString().slice(0, 16);
  const arr = byMin.get(minKey) ?? [];
  arr.push(r);
  byMin.set(minKey, arr);
}
```

### 2. Pitfalls
- Count `nonEmpty` lines (excluding trailing blank newline after final `\n`) separately from raw `split("\n").length`.
- Check `Date.parse(o.ts)` for `NaN` so malformed timestamps count as bad lines rather than throwing `RangeError: Invalid time value` on `toISOString()`.
- Check both global minute buckets AND `(minute, route)` slices when looking for route-specific cache-hit drops (`cache_read_tokens === 0` across all calls of a route in a minute).
