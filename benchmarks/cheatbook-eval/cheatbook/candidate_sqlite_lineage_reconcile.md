---
id: candidate_sqlite_lineage_reconcile
tier: candidate
confidence: 0.70
scope:
  languages: [typescript, sql]
  sandbox: [typescript, javascript]
  mode: read-only
provenance:
  positive_traces: [20261124T121756Z_3401d5#step1]
  verified_at: 2026-11-25
when_to_use: >
  Reconciling business counts or status queries against a local SQLite database (`*.db`) where
  `docs/data-lineage/` documentation defines table semantics and confusing column traps.
limitations: >
  SQLite dialect only (`bun:sqlite`). Never trust column names by intuition when `data-lineage` docs
  exist in the workspace—read the lineage README and referenced module doc(s) first.
---

### 1. Two-Hop Lineage First, Then `bun:sqlite` Schema + Query Verification

1. Before writing any SQL, read `docs/data-lineage/README.md` (especially the navigation table and confusing-concepts section), then read only the 1–2 relevant `docs/data-lineage/modules/*.md` files.
2. Open the SQLite DB read-only with `bun:sqlite` and verify actual column names and sample rows before running final aggregations:

```ts
import { Database } from "bun:sqlite";

const db = new Database("voc_ops.db", { readonly: true });
const tables = db.query("SELECT name, sql FROM sqlite_master WHERE type='table' ORDER BY name").all();
console.log(tables);

// Example parameterized query:
const rows = db.query("SELECT id, status, async_status FROM t_voc_job WHERE project_id = ?").all(202);
console.log(rows);
db.close();
```

### 2. Pitfalls
- Open with `{ readonly: true }` for read-only audit tasks so no `-wal` / `-shm` mutations happen.
- Cross-check sentinel values (`-1`, `'REFUNDED'`, `cite_allowed = 1`, `status` vs `async_status`) explicitly against the lineage docs before computing sums or distinct counts.
