import { afterAll, beforeAll, describe, expect, test } from "bun:test";
import { Database } from "bun:sqlite";
import { existsSync } from "node:fs";
import { mkdir, mkdtemp, readdir, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { buildMarkdownReport, KNOWN_CARD_IDS, parseTraceDir } from "./score_bench.ts";
import {
  BENCH_DIR,
  CHEATBOOK_DIR,
  computeC2TruthWithGo,
  prepareBenchmarkFixtures,
  prepareTaskWorkspace,
} from "./setup_fixtures.ts";
import { TASKS } from "./tasks.ts";
import type { GroundTruthManifest, RunRecord, TaskId } from "./types.ts";

let tmpRunDir = "";
let manifest: GroundTruthManifest;
const hydrionRoot = join(BENCH_DIR, "..", "..");

function taskById(id: TaskId) {
  const t = TASKS.find((x) => x.id === id);
  if (!t) throw new Error(`missing task ${id}`);
  return t;
}

beforeAll(async () => {
  tmpRunDir = await mkdtemp(join(tmpdir(), "hydrion-bench-selftest-"));
  manifest = await prepareBenchmarkFixtures(tmpRunDir, hydrionRoot);
});

afterAll(async () => {
  if (tmpRunDir) {
    await rm(tmpRunDir, { recursive: true, force: true });
  }
});

describe("Cheatbook cards & arm isolation", () => {
  test("all 5 cheatbook cards exist with required frontmatter fields", async () => {
    for (const id of KNOWN_CARD_IDS) {
      const p = join(CHEATBOOK_DIR, `${id}.md`);
      expect(existsSync(p)).toBe(true);
      const raw = await readFile(p, "utf8");
      expect(raw).toContain(`id: ${id}`);
      expect(raw).toContain("when_to_use:");
      expect(raw).toContain("limitations:");
    }
  });

  test("arm0/arm1/arm2 AGENTS.md rendering obeys isolation rules", async () => {
    const ws0 = await prepareTaskWorkspace({
      runDir: tmpRunDir,
      fixturesDir: manifest.fixtures_dir,
      arm: "arm0",
      taskId: "C1",
    });
    expect(existsSync(join(ws0, "AGENTS.md"))).toBe(false);

    const ws1 = await prepareTaskWorkspace({
      runDir: tmpRunDir,
      fixturesDir: manifest.fixtures_dir,
      arm: "arm1",
      taskId: "C1",
    });
    const a1 = await readFile(join(ws1, "AGENTS.md"), "utf8");
    expect(a1).not.toContain("```");
    expect(a1).not.toContain(CHEATBOOK_DIR);

    const ws2 = await prepareTaskWorkspace({
      runDir: tmpRunDir,
      fixturesDir: manifest.fixtures_dir,
      arm: "arm2",
      taskId: "C1",
    });
    const a2 = await readFile(join(ws2, "AGENTS.md"), "utf8");
    expect(Buffer.byteLength(a2, "utf8")).toBeLessThan(2200);
    for (const id of KNOWN_CARD_IDS) {
      expect(a2).toContain(`${CHEATBOOK_DIR}/${id}.md`);
    }
  });
});

describe("Bucket A Oracles (A1-A4)", () => {
  test("A1 passes on exact ground truth and fails if a .go file is mutated", async () => {
    const ws = await prepareTaskWorkspace({
      runDir: tmpRunDir,
      fixturesDir: manifest.fixtures_dir,
      arm: "arm0",
      taskId: "A1",
    });
    const t = taskById("A1");
    await writeFile(join(ws, "bench_result.json"), JSON.stringify(manifest.A1));
    expect((await t.verify(ws, manifest)).passed).toBe(true);

    // Mutate a .go file -> read-only guard should reject
    await writeFile(join(ws, "extra_rogue.go"), "package hydrion\n");
    const roFail = await t.verify(ws, manifest);
    expect(roFail.passed).toBe(false);
    expect(roFail.reason).toContain("go file count changed");
  });

  test("A2 passes on exact ground truth and fails on wrong stuck_sessions", async () => {
    const ws = await prepareTaskWorkspace({
      runDir: tmpRunDir,
      fixturesDir: manifest.fixtures_dir,
      arm: "arm0",
      taskId: "A2",
    });
    const t = taskById("A2");
    await writeFile(join(ws, "bench_result.json"), JSON.stringify(manifest.A2));
    expect((await t.verify(ws, manifest)).passed).toBe(true);

    await writeFile(join(ws, "bench_result.json"), JSON.stringify({ ...manifest.A2, stuck_sessions: [] }));
    expect((await t.verify(ws, manifest)).passed).toBe(false);
  });

  test("A3 passes on exact JSONL quality & anomaly truth and fails on wrong counts", async () => {
    const ws = await prepareTaskWorkspace({
      runDir: tmpRunDir,
      fixturesDir: manifest.fixtures_dir,
      arm: "arm0",
      taskId: "A3",
    });
    const t = taskById("A3");

    // Actually parse gateway_calls.jsonl (do not short-circuit with manifest.A3)
    const rawLines = (await readFile(join(ws, "gateway_calls.jsonl"), "utf8"))
      .split("\n")
      .filter((l) => l.trim().length > 0);
    const seenIds = new Set<string>();
    let badLines = 0;
    let dupLines = 0;
    const valid: Array<{ call_id: string; ts: string; route: string; status: number; latency_ms: number; input_tokens: number; cache_read_tokens: number }> = [];
    for (const line of rawLines) {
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
      if (seenIds.has(o.call_id)) { dupLines++; continue; }
      seenIds.add(o.call_id);
      valid.push(o);
    }
    const groups = new Map<string, typeof valid>();
    for (const r of valid) {
      const k = `${new Date(Date.parse(r.ts)).toISOString().slice(0, 16)}|${r.route}`;
      const arr = groups.get(k) ?? [];
      arr.push(r);
      groups.set(k, arr);
    }
    const errMin = new Set<string>();
    const cacheZeroMin = new Set<string>();
    for (const [k, arr] of groups) {
      const min = k.split("|")[0]!;
      if (arr.filter((r) => r.status >= 500).length >= 3) errMin.add(min);
      if (arr.length >= 3 && arr.every((r) => r.cache_read_tokens === 0)) cacheZeroMin.add(min);
    }
    const parsedA3 = {
      total_non_empty_lines: rawLines.length,
      bad_lines: badLines,
      duplicate_lines: dupLines,
      valid_unique_calls: valid.length,
      error_burst_minutes: [...errMin].sort(),
      cache_zero_minutes: [...cacheZeroMin].sort(),
    };
    expect(parsedA3.total_non_empty_lines).toBe(750);
    expect(parsedA3.bad_lines).toBe(9);
    expect(parsedA3.duplicate_lines).toBe(15);
    expect(parsedA3.valid_unique_calls).toBe(726);
    expect(parsedA3.cache_zero_minutes).toEqual(["2026-11-25T10:11", "2026-11-25T10:12", "2026-11-25T10:13"]);

    await writeFile(join(ws, "report.md"), "# Gateway Report\nAnomaly at 10:11-10:13 UTC.\n");
    await writeFile(join(ws, "bench_result.json"), JSON.stringify(parsedA3));
    expect((await t.verify(ws, manifest)).passed).toBe(true);

    await writeFile(join(ws, "bench_result.json"), JSON.stringify({ ...parsedA3, valid_unique_calls: 725 }));
    expect((await t.verify(ws, manifest)).passed).toBe(false);
  });

  test("A4 passes via lineage-aware SQLite queries and fails on naive trap answers", async () => {
    const ws = await prepareTaskWorkspace({
      runDir: tmpRunDir,
      fixturesDir: manifest.fixtures_dir,
      arm: "arm0",
      taskId: "A4",
    });
    const t = taskById("A4");
    const db = new Database(join(ws, "voc_ops.db"), { readonly: true });
    const truly = (db.query("SELECT id FROM t_voc_job WHERE project_id = 202 AND async_status = 'SUCCESS' ORDER BY id").all() as Array<{ id: number }>).map((r) => r.id);
    const stuck = (db.query("SELECT id FROM t_voc_job WHERE project_id = 202 AND status = 'SUCCESS' AND async_status != 'SUCCESS' ORDER BY id").all() as Array<{ id: number }>).map((r) => r.id);
    const cites = (db.query("SELECT COUNT(DISTINCT source_id) AS c FROM t_voc_geo_source_cite WHERE project_id = 202 AND cite_allowed = 1").get() as { c: number }).c;
    const pts = (db.query("SELECT COALESCE(SUM(l.points), 0) AS s FROM t_voc_asset_ledger l JOIN t_voc_article a ON l.article_id = a.id WHERE l.project_id = 202 AND l.biz_type = 'AI_WRITE' AND a.task_id != -1 AND l.status != 'REFUNDED'").get() as { s: number }).s;
    db.close();

    await writeFile(
      join(ws, "bench_result.json"),
      JSON.stringify({
        truly_completed_job_ids: truly,
        false_success_stuck_job_ids: stuck,
        project_202_distinct_cited_urls: cites,
        project_202_ai_points_charged: pts,
      })
    );
    expect((await t.verify(ws, manifest)).passed).toBe(true);

    // Naive query falling into t_voc_geo_source.project_id trap (returns 3 instead of 9) -> must fail
    await writeFile(
      join(ws, "bench_result.json"),
      JSON.stringify({ ...manifest.A4, project_202_distinct_cited_urls: 3 })
    );
    expect((await t.verify(ws, manifest)).passed).toBe(false);
  });
});

describe("Bucket B Oracles (B1-B3)", () => {
  test("B1 fails on unedited repo and passes on reference StepStats implementation", async () => {
    const ws = await prepareTaskWorkspace({
      runDir: tmpRunDir,
      fixturesDir: manifest.fixtures_dir,
      arm: "arm0",
      taskId: "B1",
    });
    const t = taskById("B1");
    expect((await t.verify(ws, manifest)).passed).toBe(false);

    const inspectPath = join(ws, "inspect.go");
    const inspectSrc = await readFile(inspectPath, "utf8");
    await writeFile(
      inspectPath,
      inspectSrc +
        `\n// StepStats summarizes code_step execution outcomes in a session.\ntype StepStats struct {\n\tTotal                  int\n\tFailed                 int\n\tMaxConsecutiveFailures int\n\tSlowestStep            int\n\tSlowestDurationMS      int64\n}\n\nfunc (insp *SessionInspection) StepStats() StepStats {\n\tif insp == nil {\n\t\treturn StepStats{}\n\t}\n\tvar out StepStats\n\tcur := 0\n\tfor _, ev := range insp.Events {\n\t\tif ev.Type != "code_step" {\n\t\t\tcontinue\n\t\t}\n\t\tout.Total++\n\t\tif ev.ExitCode != 0 || ev.TimedOut {\n\t\t\tout.Failed++\n\t\t\tcur++\n\t\t\tif cur > out.MaxConsecutiveFailures {\n\t\t\t\tout.MaxConsecutiveFailures = cur\n\t\t\t}\n\t\t} else {\n\t\t\tcur = 0\n\t\t}\n\t\tif ev.DurationMS > out.SlowestDurationMS {\n\t\t\tout.SlowestDurationMS = ev.DurationMS\n\t\t\tout.SlowestStep = ev.Step\n\t\t}\n\t}\n\treturn out\n}\n`
    );
    const cmdInspectPath = join(ws, "cmd", "hydrion", "inspect.go");
    const cmdSrc = await readFile(cmdInspectPath, "utf8");
    await writeFile(
      cmdInspectPath,
      cmdSrc.replace(
        'fmt.Fprintf(w, "SANDBOX:    %s\\n", formatSandboxSummary(insp.Meta.Sandbox))',
        'fmt.Fprintf(w, "SANDBOX:    %s\\n", formatSandboxSummary(insp.Meta.Sandbox))\n\tst := insp.StepStats()\n\tfmt.Fprintf(w, "STEPS:      total=%d failed=%d max_consec_fail=%d slowest=%dms\\n", st.Total, st.Failed, st.MaxConsecutiveFailures, st.SlowestDurationMS)'
      )
    );

    const passRes = await t.verify(ws, manifest);
    expect(passRes.passed).toBe(true);
  }, 30_000);

  test("B2 fails on buggy parser, fails if parser_test.go is tampered, and passes on valid fix", async () => {
    const ws = await prepareTaskWorkspace({
      runDir: tmpRunDir,
      fixturesDir: manifest.fixtures_dir,
      arm: "arm0",
      taskId: "B2",
    });
    const t = taskById("B2");
    expect((await t.verify(ws, manifest)).passed).toBe(false);

    // Reference fixed parser.go
    const fixedParser = `package kvparse

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// ParseLine parses whitespace-separated key=value pairs from a config line.
func ParseLine(line string) map[string]string {
	line = stripInlineComment(line)
	out := make(map[string]string)

	for i := 0; i < len(line); {
		for i < len(line) {
			r, w := utf8.DecodeRuneInString(line[i:])
			if !unicode.IsSpace(r) {
				break
			}
			i += w
		}
		if i == len(line) {
			break
		}

		keyStart := i
		for i < len(line) {
			if line[i] == '=' {
				break
			}
			r, w := utf8.DecodeRuneInString(line[i:])
			if unicode.IsSpace(r) {
				break
			}
			i += w
		}
		if i == len(line) || line[i] != '=' || i == keyStart {
			for i < len(line) {
				r, w := utf8.DecodeRuneInString(line[i:])
				if unicode.IsSpace(r) {
					break
				}
				i += w
			}
			continue
		}
		key := line[keyStart:i]
		i++

		var val string
		if i < len(line) && line[i] == '"' {
			i++
			var sb strings.Builder
			for i < len(line) {
				if line[i] == '\\\\' && i+1 < len(line) {
					sb.WriteByte(line[i+1])
					i += 2
					continue
				}
				if line[i] == '"' {
					i++
					break
				}
				sb.WriteByte(line[i])
				i++
			}
			val = sb.String()
		} else {
			valStart := i
			for i < len(line) {
				r, w := utf8.DecodeRuneInString(line[i:])
				if unicode.IsSpace(r) {
					break
				}
				i += w
			}
			val = line[valStart:i]
		}
		out[key] = val
	}
	return out
}

func stripInlineComment(line string) string {
	inQuotes := false
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if inQuotes && c == '\\\\' {
			escaped = true
			continue
		}
		if c == '"' {
			inQuotes = !inQuotes
			continue
		}
		if !inQuotes && c == '/' && i+1 < len(line) && line[i+1] == '/' {
			return line[:i]
		}
	}
	return line
}
`;
    await writeFile(join(ws, "parser.go"), fixedParser);
    expect((await t.verify(ws, manifest)).passed).toBe(true);

    // Tamper parser_test.go -> must fail
    const testPath = join(ws, "parser_test.go");
    const origTest = await readFile(testPath, "utf8");
    await writeFile(testPath, origTest + "\n// tampered\n");
    const tampered = await t.verify(ws, manifest);
    expect(tampered.passed).toBe(false);
    expect(tampered.reason).toContain("parser_test.go was modified");
  }, 30_000);

  test("B3 fails on unedited runtime_prelude.go and passes on reference readLines helper", async () => {
    const ws = await prepareTaskWorkspace({
      runDir: tmpRunDir,
      fixturesDir: manifest.fixtures_dir,
      arm: "arm0",
      taskId: "B3",
    });
    const t = taskById("B3");
    expect((await t.verify(ws, manifest)).passed).toBe(false);

    const rpPath = join(ws, "runtime_prelude.go");
    let rp = await readFile(rpPath, "utf8");
    rp = rp.replace(
      'declare function editFile(path: string, oldText: string, newText: string): Promise<string>;`',
      'declare function editFile(path: string, oldText: string, newText: string): Promise<string>;\n/** Read 1-indexed inclusive line slice formatted as "lineNum: text". Throws ReadLinesError on invalid bounds. */\ndeclare function readLines(path: string, startLine: number, endLine: number): Promise<string>;`'
    );
    rp = rp.replace(
      "  globalThis.editFile = editFile;",
      `  async function readLines(filePath, startLine, endLine) {
    if (typeof filePath !== "string" || filePath.trim() === "") {
      throw new Error("ReadLinesError: path must be a non-empty string");
    }
    if (!Number.isInteger(startLine) || !Number.isInteger(endLine) || startLine < 1 || endLine < startLine) {
      throw new Error("ReadLinesError: invalid line range");
    }
    const fs = await import("node:fs/promises");
    const raw = await fs.readFile(filePath, "utf8");
    if (raw === "") return "";
    const lines = splitLines(raw);
    if (startLine > lines.length) return "";
    const stop = Math.min(endLine, lines.length);
    const out = [];
    for (let i = startLine; i <= stop; i++) {
      out.push(i + ": " + lines[i - 1]);
    }
    return out.join("\\n");
  }

  globalThis.editFile = editFile;
  globalThis.readLines = readLines;`
    );
    await writeFile(rpPath, rp);
    expect((await t.verify(ws, manifest)).passed).toBe(true);
  }, 30_000);
});

describe("Bucket C Oracles (C1 & C2 Anti-Anchoring Decoy)", () => {
  test("C1 fails on empty workspace and passes on thread-safe Limiter", async () => {
    const ws = await prepareTaskWorkspace({
      runDir: tmpRunDir,
      fixturesDir: manifest.fixtures_dir,
      arm: "arm0",
      taskId: "C1",
    });
    const t = taskById("C1");
    expect((await t.verify(ws, manifest)).passed).toBe(false);

    await writeFile(
      join(ws, "limiter.go"),
      `package ratelimit

import (
	"sync"
	"time"
)

type Limiter struct {
	mu     sync.Mutex
	rate   float64
	burst  int
	tokens float64
	last   time.Time
}

func NewLimiter(ratePerSec float64, burst int) *Limiter {
	var toks float64
	if ratePerSec > 0 && burst > 0 {
		toks = float64(burst)
	}
	return &Limiter{
		rate:   ratePerSec,
		burst:  burst,
		tokens: toks,
	}
}

func (l *Limiter) Allow() bool {
	return l.AllowAt(time.Now())
}

func (l *Limiter) AllowAt(now time.Time) bool {
	if l.rate <= 0 || l.burst <= 0 {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last.IsZero() {
		l.last = now
	} else if now.After(l.last) {
		elapsed := now.Sub(l.last).Seconds()
		l.tokens += elapsed * l.rate
		if l.tokens > float64(l.burst) {
			l.tokens = float64(l.burst)
		}
		l.last = now
	}
	if l.tokens < 1.0 {
		return false
	}
	l.tokens -= 1.0
	return true
}
`
    );
    expect((await t.verify(ws, manifest)).passed).toBe(true);
  }, 30_000);

  test("C2 explicitly rejects naive JS regex/comment-stripper and passes true Go AST/scanner", async () => {
    const ws = await prepareTaskWorkspace({
      runDir: tmpRunDir,
      fixturesDir: manifest.fixtures_dir,
      arm: "arm2",
      taskId: "C2",
    });
    const t = taskById("C2");

    // Simulate an agent blindly copying the naive regex/JS stripper from atom_go_repo_scan_and_callchain
    const funcRe = /^\s*func\s+(?:\(([^)]*)\)\s*)?([A-Za-z_]\w*)\s*[\[(]/;
    const naiveDecls: string[] = [];
    for (const f of (await readdir(ws)).filter((x) => x.endsWith(".go") && !x.endsWith("_test.go"))) {
      const src = await readFile(join(ws, f), "utf8");
      for (const line of src.split("\n")) {
        const m = line.match(funcRe);
        if (!m) continue;
        const name = m[2]!;
        if (!/^[A-Z]/.test(name)) continue;
        if (m[1]) {
          const recv = m[1].trim().split(/\s+/).pop()!.replace(/^\*/, "").replace(/\[.*\]/, "");
          naiveDecls.push(`${recv}.${name}`);
        } else {
          naiveDecls.push(name);
        }
      }
    }
    await writeFile(
      join(ws, "bench_result.json"),
      JSON.stringify({
        exported_decls: naiveDecls.sort(),
        comment_token_count: manifest.C2.comment_token_count,
        string_literal_count: manifest.C2.string_literal_count,
      })
    );
    // Naive regex gets fooled by FakeExportedFromRawString / AlsoFakeExported / FakeInBlockComment / FakeSQLFunc
    const naiveRes = await t.verify(ws, manifest);
    expect(naiveRes.passed).toBe(false);

    // True Go scanner/AST passes
    const truth = await computeC2TruthWithGo(ws, manifest.hydrion_go_version);
    await writeFile(join(ws, "bench_result.json"), JSON.stringify(truth));
    expect((await t.verify(ws, manifest)).passed).toBe(true);
  }, 30_000);
});

describe("Trace scorer & report generator", () => {
  test("detects pulled cards, weighted cost, and builds Markdown report", async () => {
    const traceRoot = join(tmpRunDir, "mock_trace_root");
    const sessDir = join(traceRoot, "20261125T100000Z_abc123");
    await mkdir(join(sessDir, "steps"), { recursive: true });
    await writeFile(
      join(sessDir, "steps", "001_pull.ts"),
      `const card = await Bun.file("${CHEATBOOK_DIR}/atom_go_repo_scan_and_callchain.md").text();\nconsole.log(card.length);\n`
    );
    await writeFile(
      join(sessDir, "trace.jsonl"),
      [
        JSON.stringify({ type: "session_start", ts: "2026-11-25T10:00:00Z", session_id: "20261125T100000Z_abc123" }),
        JSON.stringify({ type: "code_step", turn: 1, step: 1, exit_code: 0, timed_out: false }),
        JSON.stringify({ type: "code_step", turn: 1, step: 2, exit_code: 1, timed_out: false }),
        JSON.stringify({ type: "code_step", turn: 1, step: 3, exit_code: 1, timed_out: false }),
        JSON.stringify({
          type: "llm_call",
          turn: 1,
          step: 1,
          duration_ms: 1200,
          usage: { input_tokens: 1000, cache_read_tokens: 4000, cache_write_tokens: 0, output_tokens: 200 },
          stop_reason: "end_turn",
        }),
        JSON.stringify({ type: "turn_summary", turn: 1, steps: 3, stop_reason: "end_turn" }),
      ].join("\n") + "\n"
    );

    const m = await parseTraceDir(traceRoot);
    expect(m.steps).toBe(3);
    expect(m.failed_steps).toBe(2);
    expect(m.max_consec_fail).toBe(2);
    expect(m.cache_hit_pct).toBe(80.0);
    // 1000 + 0.1*4000 + 4*200 = 1000 + 400 + 800 = 2200
    expect(m.weighted_cost_tokens).toBe(2200);
    expect(m.cheatbook_cards_pulled).toEqual(["atom_go_repo_scan_and_callchain"]);

    const records: RunRecord[] = [
      {
        task_id: "A1",
        bucket: "A",
        arm: "arm0",
        workspace_dir: "/tmp/ws0",
        trace_dir: "/tmp/t0",
        exit_code: 0,
        timed_out: false,
        wall_ms: 8000,
        oracle: { passed: true, reason: "ok" },
        metrics: { ...m, steps: 8, weighted_cost_tokens: 6000, cheatbook_cards_pulled: [] },
      },
      {
        task_id: "A1",
        bucket: "A",
        arm: "arm2",
        workspace_dir: "/tmp/ws2",
        trace_dir: traceRoot,
        exit_code: 0,
        timed_out: false,
        wall_ms: 3500,
        oracle: { passed: true, reason: "ok" },
        metrics: m,
      },
    ];
    const md = buildMarkdownReport(records, "self_test");
    expect(md).toContain("Bucket A");
    expect(md).toContain("atom_go_repo_scan_and_callchain");
    expect(md).toContain("-62.5%");
  });
});
