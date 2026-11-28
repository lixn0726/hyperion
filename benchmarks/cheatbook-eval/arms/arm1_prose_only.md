# Engineering Heuristics (Prose Only)

When working in this sandbox (`run_code` with Bun TypeScript), follow these empirical lessons from past tasks:

1. **Go repository inspection & call-chain tracing**:
   - For standard file counting, test counting, or locating symbol line numbers, write a single cohesive TypeScript script using `node:fs/promises` (`readdir` + `readFile`) instead of spawning temporary Go programs. After finding target line numbers, read the exact line slices in one batch script.
   - Beware: a lightweight JS comment stripper does not parse Go raw string literals (backticks) or strings containing `//` or `/*`. Whenever a task asks for exact Go token counts, string/comment counts, or declarations in files with raw strings, use Go's real `go/scanner` + `go/parser`. Note that `go/scanner` does NOT have `ScanIdents` or `token.GoTokens`—use `sc.Init(fsetFile, src, nil, scanner.ScanComments)` (or `0`), and always clean up temporary `/tmp/*.go` files.

2. **Dirty JSONL log analysis**:
   - Sample a few lines first to confirm exact field names.
   - Then validate all non-empty lines in one pass: reject unparseable JSON, missing/wrong-type fields, and invalid timestamps (`Number.isNaN(Date.parse(ts))`), deduplicate by keeping the first occurrence of the ID, compute percentiles via linear interpolation on sorted values, and aggregate by UTC `YYYY-MM-DDTHH:MM` minute buckets (and per-route minute slices) to catch both error bursts and cache-hit drops to zero.

3. **Hydrion trace corpus auditing**:
   - Read `<session_dir>/trace.jsonl`. A `code_step` fails when `exit_code !== 0 || timed_out === true`; compute consecutive failure streaks in step order.
   - Sum `input_tokens` and `cache_read_tokens` from `llm_call` events (not both `llm_call` and `turn_summary` to avoid double counting); `cache_hit_ratio = cache_read / (input + cache_read)`.

4. **SQLite & data-lineage queries**:
   - If `docs/data-lineage/README.md` exists, read its navigation and confusing-concepts table first, then read the relevant module doc(s) before writing SQL. Always inspect `sqlite_master` via `bun:sqlite` (`new Database(path, { readonly: true })`) before running final aggregations.

5. **Targeted Go code edits & verification**:
   - Read target files and tests in one script first.
   - Prefer `editFile(path, oldText, newText)` with unique context over `String.prototype.replace` (which silently touches only the first match and mishandles `$&`). Check all similar loops in the file when fixing a pattern bug.
   - Always write `import { $ } from "bun";` explicitly at the top of scripts using `$`, and chain `gofmt -w . && go vet ./... && go test -race -v ./...` in one verification step.
