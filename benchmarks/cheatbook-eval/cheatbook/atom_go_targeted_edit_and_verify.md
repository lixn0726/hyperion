---
id: atom_go_targeted_edit_and_verify
tier: atom
confidence: 0.88
scope:
  languages: [go]
  sandbox: [typescript, javascript]
  mode: read-write
provenance:
  positive_traces: [20261124T121804Z_bc3a85#step1-3, 20261124T121811Z_e20174#step8]
  negative_traces: [20261124T121811Z_e20174#step4, 20261124T121811Z_e20174#step7]
  verified_at: 2026-11-25
when_to_use: >
  Modifying existing Go source files and running Go formatting, static analysis, and race-enabled
  unit tests inside the hydrion Bun sandbox.
limitations: >
  `editFile(path, oldText, newText)` requires `oldText` to match uniquely once in the file; for
  brand-new files, use `Bun.write`. Never modify existing test files unless explicitly asked.
---

### 1. Three-Step Go Edit & Verification Loop

1. **Read target file + tests in 1 script** (confirm exact surrounding context before editing).
2. **Apply atomic edits via `editFile(path, oldText, newText)`** and inspect the returned unified diff. Never use `String.prototype.replace(...)` on Go source (it silently replaces only the first match and interprets `$&` / `$1`).
3. **Run the full verification pipeline in one script** with explicit `import { $ } from "bun";`:

```ts
import { $ } from "bun";

const targets = ["."]; // or specific modified files for gofmt
const res = await $`gofmt -w . && go vet ./... && go test -race -v ./...`.quiet().nothrow();
console.log(res.stdout.toString());
console.error(res.stderr.toString());
console.log(`verify_exit=${res.exitCode}`);
if (res.exitCode !== 0) {
  throw new Error(`verification failed with exit code ${res.exitCode}`);
}
```

### 2. Pitfalls
- **`$` is NOT global in `.ts` step scripts**: always include `import { $ } from "bun";` at the top.
- **Check repeated occurrences**: when fixing a bug in a loop (e.g., ASCII `' '` whitespace checks), check ALL occurrences in the file, not just the first match.
- **Check `gofmt -l .`** and unused imports after editing.
