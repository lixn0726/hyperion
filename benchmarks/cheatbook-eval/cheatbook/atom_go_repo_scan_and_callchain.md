---
id: atom_go_repo_scan_and_callchain
tier: atom
confidence: 0.91
scope:
  languages: [go]
  sandbox: [typescript, javascript]
  mode: read-only
provenance:
  positive_traces: [20261124T121756Z_3401d5#step1, 20261124T121756Z_3401d5#step2, 20261124T121756Z_3401d5#step5-9]
  negative_traces: [20261124T121237Z_eced9a#step7-16, 20261124T121811Z_e20174#step4]
  verified_at: 2026-11-25
when_to_use: >
  Read-only inventory of Go files (LOC, test counts, exported functions/methods by regex) or
  locating cross-file call chains and exact line ranges in a Go repository.
limitations: >
  The lightweight JS comment stripper does NOT parse Go raw string literals (`...`) or double-quoted
  strings containing `//` or `/*`, and regex symbol matching can be fooled by `func ` inside raw strings.
  If a task requires exact Go lexer/AST counts (comments, string literals, raw-string-safe declarations,
  or generic receiver accuracy), DO NOT use the JS stripper—use Go's `go/scanner` + `go/parser` instead.
---

### 1. Single-Step Go File Walk + Non-Comment LOC + Symbol Line Locator (~20ms)

```ts
import { readdir, readFile } from "node:fs/promises";
import { join, relative } from "node:path";

const INCLUDE_TESTS = true; // set false to exclude *_test.go
const TARGET_RE = /\b(ResumeSession|LoadTrace|LoadPromptSnapshot|BuildRuntimePrelude)\b/;

async function listGoFiles(dir: string, out: string[] = []): Promise<string[]> {
  for (const e of await readdir(dir, { withFileTypes: true })) {
    if (e.name.startsWith(".") || e.name === "vendor" || e.name === "node_modules") continue;
    const p = join(dir, e.name);
    if (e.isDirectory()) await listGoFiles(p, out);
    else if (e.isFile() && p.endsWith(".go") && (INCLUDE_TESTS || !p.endsWith("_test.go"))) {
      out.push(p);
    }
  }
  return out.sort();
}

function countCodeLinesNoRawStrings(src: string): number {
  let count = 0;
  let inBlock = false;
  for (const line of src.split("\n")) {
    let code = "";
    let i = 0;
    while (i < line.length) {
      if (inBlock) {
        const end = line.indexOf("*/", i);
        if (end < 0) { i = line.length; break; }
        inBlock = false; i = end + 2; continue;
      }
      const blk = line.indexOf("/*", i);
      const sl = line.indexOf("//", i);
      if (blk >= 0 && (sl < 0 || blk < sl)) { code += line.slice(i, blk); inBlock = true; i = blk + 2; }
      else if (sl >= 0) { code += line.slice(i, sl); break; }
      else { code += line.slice(i); break; }
    }
    if (code.trim()) count++;
  }
  return count;
}

for (const f of await listGoFiles(process.cwd())) {
  const src = await readFile(f, "utf8");
  const lines = src.split("\n");
  const hits = lines.flatMap((l, idx) => TARGET_RE.test(l) ? [`  L${idx + 1}: ${l.trim()}`] : []);
  console.log(`${relative(process.cwd(), f)} | loc=${countCodeLinesNoRawStrings(src)}`);
  if (hits.length) console.log(hits.join("\n"));
}
```

### 2. Batch Exact-Line Slice Reader (After Locating Candidate Line Numbers)

```ts
import { readFile } from "node:fs/promises";

const slices: Record<string, [number, number][]> = {
  "cmd/hydrion/main.go": [[165, 195]],
  "loop.go": [[200, 275]],
};
for (const [file, ranges] of Object.entries(slices)) {
  const ls = (await readFile(file, "utf8")).split("\n");
  for (const [a, b] of ranges) {
    console.log(`\n=== ${file}:${a}-${b} ===`);
    for (let i = a; i <= Math.min(b, ls.length); i++) console.log(`${i}: ${ls[i - 1]}`);
  }
}
```

### 3. When Exact Go Lexer/AST Is Required (Go `go/scanner` + `go/parser` Pitfalls)
- `go/scanner` has **no** `ScanIdents` (that belongs to `text/scanner`) and **no** `token.GoTokens`.
- Valid initialization for `scanner.Scanner` is:
  `sc.Init(fset.AddFile(path, fset.Base(), len(src)), src, nil, scanner.ScanComments)` (or mode `0` to skip comments).
- `parser.ParseFile(fset, path, src, parser.ParseComments)` handles raw strings, comments, generics, and `ast.FuncDecl` receivers cleanly; strip `*ast.StarExpr`, `*ast.IndexExpr`, and `*ast.IndexListExpr` to get the receiver base type name.
- Always clean up any temporary `/tmp/*.go` script (or pipe / remove in `finally`), and always write `import { $ } from "bun";` explicitly at the top of `.ts` files.
