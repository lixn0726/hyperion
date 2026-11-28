# Cheatbook Index (Pull-on-Demand)

Before writing exploratory or verification scripts in `run_code`, scan this index.
- If a card clearly matches your task, read **only** that card via `await Bun.file(path).text()` inside `run_code`, and **check its `limitations` field before using its code**.
- If **no** card matches your task (e.g., building a brand-new standalone algorithm/package from scratch), **do not** read any card—proceed directly.

| ID | Tier | When to use | Limitations | Path |
|---|---|---|---|---|
| `atom_go_repo_scan_and_callchain` | atom | Read-only Go file/LOC/symbol scan & line-slice call-chain tracing | JS stripper fails on Go raw strings (`` `...` ``) & `//` inside strings; use `go/scanner`+`go/parser` for exact Go lexing | `{{CHEATBOOK_DIR}}/atom_go_repo_scan_and_callchain.md` |
| `candidate_jsonl_quality_and_burst` | candidate | Dirty JSONL validation, first-seen dedup, p50/p95, minute-bucket burst/cache drops | In-memory; verify field names on sample lines first | `{{CHEATBOOK_DIR}}/candidate_jsonl_quality_and_burst.md` |
| `candidate_hydrion_trace_corpus_audit` | candidate | Auditing `hydrion` `<id>/trace.jsonl` sessions for failures, streaks, cache hit & latency | Hydrion JSONL event schema only | `{{CHEATBOOK_DIR}}/candidate_hydrion_trace_corpus_audit.md` |
| `candidate_sqlite_lineage_reconcile` | candidate | Reconciling `*.db` SQLite counts alongside `docs/data-lineage/` traps | SQLite (`bun:sqlite`); must read lineage README + module docs first | `{{CHEATBOOK_DIR}}/candidate_sqlite_lineage_reconcile.md` |
| `atom_go_targeted_edit_and_verify` | atom | Editing existing Go files (`editFile`) & running `gofmt` + `go vet` + `go test -race` | Requires unique `oldText`; new files use `Bun.write` | `{{CHEATBOOK_DIR}}/atom_go_targeted_edit_and_verify.md` |
