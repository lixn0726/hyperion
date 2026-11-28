import { mkdir, readFile, rm, writeFile } from "node:fs/promises";
import { basename, join } from "node:path";
import { parseTraceDir, writeBenchmarkReport } from "./score_bench.ts";
import { BENCH_DIR, prepareBenchmarkFixtures, prepareTaskWorkspace } from "./setup_fixtures.ts";
import { getTasksByIds, TASKS } from "./tasks.ts";
import type { ArmId, BucketId, GroundTruthManifest, RunRecord, TaskId } from "./types.ts";

interface CliOpts {
  runId: string;
  resume: boolean;
  arms: ArmId[];
  tasks: TaskId[];
  model?: string;
  provider?: string;
  reasoningEffort?: string;
  maxSteps: number;
  timeoutSec: number;
  dryRun: boolean;
}

function nowRunId(): string {
  const d = new Date();
  const p = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}${p(d.getMonth() + 1)}${p(d.getDate())}_${p(d.getHours())}${p(d.getMinutes())}${p(d.getSeconds())}`;
}

function parseArgs(argv: string[]): CliOpts {
  let runId = nowRunId();
  let resume = false;
  let arms: ArmId[] = ["arm0", "arm1", "arm2"];
  let taskIds: TaskId[] = TASKS.map((t) => t.id);
  let model: string | undefined;
  let provider: string | undefined;
  let reasoningEffort: string | undefined;
  let maxSteps = 20;
  let timeoutSec = 480;
  let dryRun = false;

  for (let i = 0; i < argv.length; i++) {
    const a = argv[i]!;
    const next = () => argv[++i] ?? "";
    if (a === "--run-id") {
      runId = next();
    } else if (a === "--resume") {
      runId = next();
      resume = true;
    } else if (a === "--arms") {
      arms = next().split(",").map((s) => s.trim() as ArmId).filter(Boolean);
    } else if (a === "--tasks") {
      taskIds = next().split(",").map((s) => s.trim() as TaskId).filter(Boolean);
    } else if (a === "--bucket") {
      const b = next().trim().toUpperCase() as BucketId;
      taskIds = TASKS.filter((t) => t.bucket === b).map((t) => t.id);
    } else if (a === "--quick") {
      taskIds = ["A1", "A3", "B2", "C1", "C2"];
    } else if (a === "--model") {
      model = next();
    } else if (a === "--provider") {
      provider = next();
    } else if (a === "--reasoning-effort") {
      reasoningEffort = next();
    } else if (a === "--max-steps") {
      maxSteps = Number(next()) || 20;
    } else if (a === "--timeout-sec") {
      timeoutSec = Number(next()) || 480;
    } else if (a === "--dry-run") {
      dryRun = true;
    } else if (a === "--help" || a === "-h") {
      console.log(`Usage: bun benchmarks/cheatbook-eval/run_bench.ts [options]
  --run-id <id>       Run identifier (default: timestamp)
  --resume <id>       Resume existing run, skipping completed (task, arm) pairs
  --arms <list>       Comma-separated arms (default: arm0,arm1,arm2)
  --tasks <list>      Comma-separated task IDs (e.g. A1,A3,C2)
  --bucket <A|B|C>    Run only one bucket
  --quick             Run 5-task core slice (A1,A3,B2,C1,C2)
  --model <name>            Pass -model to hydrion
  --provider <name>         Pass -provider to hydrion
  --reasoning-effort <lvl>  Pass -reasoning-effort to hydrion (e.g. low, medium, high)
  --max-steps <n>           Max steps per turn (default: 20)
  --timeout-sec <n>         Per-task timeout seconds (default: 480)
  --dry-run                 Build hydrion binary, materialize workspaces, print plan without calling LLM`);
      process.exit(0);
    } else {
      throw new Error(`Unknown flag: ${a}`);
    }
  }

  return { runId, resume, arms, tasks: taskIds, model, provider, reasoningEffort, maxSteps, timeoutSec, dryRun };
}

async function execHydrionWithTimeout(
  binPath: string,
  args: string[],
  timeoutMs: number
): Promise<{ exitCode: number; timedOut: boolean; stderrTail: string }> {
  const proc = Bun.spawn([binPath, ...args], {
    stdout: "pipe",
    stderr: "pipe",
    env: { ...process.env },
  });

  let timedOut = false;
  const timer = setTimeout(() => {
    timedOut = true;
    proc.kill("SIGKILL");
  }, timeoutMs);

  const [exitCode, stderrText] = await Promise.all([
    proc.exited,
    new Response(proc.stderr).text(),
    new Response(proc.stdout).text(),
  ]);
  clearTimeout(timer);

  return {
    exitCode,
    timedOut,
    stderrTail: stderrText.slice(-800),
  };
}

async function main() {
  const opts = parseArgs(process.argv.slice(2));
  const hydrionRoot = join(BENCH_DIR, "..", "..");
  const runDir = join(BENCH_DIR, ".runs", opts.runId);
  await mkdir(runDir, { recursive: true });

  const binDir = join(runDir, "bin");
  await mkdir(binDir, { recursive: true });
  const binPath = join(binDir, "hydrion");
  console.log(`[build] compiling hydrion -> ${binPath}`);
  const build = Bun.spawnSync(["go", "build", "-o", binPath, "./cmd/hydrion"], { cwd: hydrionRoot });
  if (build.exitCode !== 0) {
    throw new Error(`go build failed:\n${build.stderr.toString()}`);
  }

  let manifest: GroundTruthManifest;
  const manifestPath = join(runDir, "manifest.json");
  if (opts.resume) {
    manifest = JSON.parse(await readFile(manifestPath, "utf8")) as GroundTruthManifest;
  } else {
    console.log(`[fixtures] generating deterministic fixtures in ${runDir}/fixtures`);
    manifest = await prepareBenchmarkFixtures(runDir, hydrionRoot);
  }

  const resultsPath = join(runDir, "results.json");
  let records: RunRecord[] = [];
  if (opts.resume) {
    try {
      records = JSON.parse(await readFile(resultsPath, "utf8")) as RunRecord[];
    } catch {
      records = [];
    }
  }
  const doneKeys = new Set(records.map((r) => `${r.task_id}::${r.arm}`));
  const selectedTasks = getTasksByIds(opts.tasks);

  // Pre-materialize all workspaces cleanly so dry-run validates everything.
  const queue: Array<{ task: (typeof selectedTasks)[number]; arm: ArmId; wsDir: string; traceDir: string }> = [];
  for (const task of selectedTasks) {
    for (const arm of opts.arms) {
      if (opts.resume && doneKeys.has(`${task.id}::${arm}`)) continue;
      const wsDir = await prepareTaskWorkspace({
        runDir,
        fixturesDir: manifest.fixtures_dir,
        arm,
        taskId: task.id,
      });
      const traceDir = join(runDir, "traces", arm, task.id);
      if (!opts.dryRun) {
        await rm(traceDir, { recursive: true, force: true });
      }
      await mkdir(traceDir, { recursive: true });
      queue.push({ task, arm, wsDir, traceDir });
    }
  }

  console.log(`[plan] run_id=${opts.runId} tasks=${selectedTasks.map((t) => t.id).join(",")} arms=${opts.arms.join(",")} pending=${queue.length}`);
  if (opts.dryRun) {
    for (const item of queue) {
      console.log(
        `  DRY-RUN ${item.task.id} [${item.arm}] cwd=${item.wsDir} trace=${item.traceDir}`
      );
    }
    console.log(`[dry-run] ready. Binary=${basename(binPath)}, fixtures & ${queue.length} workspaces verified.`);
    return;
  }

  for (let i = 0; i < queue.length; i++) {
    const { task, arm, wsDir, traceDir } = queue[i]!;
    console.log(`\n[${i + 1}/${queue.length}] Running ${task.id} (${arm}) — ${task.title}`);
    const cmdArgs = [
      "-no-workspace-caps",
      "-cwd",
      wsDir,
      "-trace-dir",
      traceDir,
      "-max-steps",
      String(opts.maxSteps),
      "-p",
      task.prompt,
    ];
    if (opts.model) cmdArgs.push("-model", opts.model);
    if (opts.provider) cmdArgs.push("-provider", opts.provider);
    if (opts.reasoningEffort) cmdArgs.push("-reasoning-effort", opts.reasoningEffort);

    const t0 = Date.now();
    const execRes = await execHydrionWithTimeout(binPath, cmdArgs, opts.timeoutSec * 1000);
    const wallMs = Date.now() - t0;
    const oracle = await task.verify(wsDir, manifest);
    const metrics = await parseTraceDir(traceDir);

    const rec: RunRecord = {
      task_id: task.id,
      bucket: task.bucket,
      arm,
      workspace_dir: wsDir,
      trace_dir: traceDir,
      exit_code: execRes.exitCode,
      timed_out: execRes.timedOut,
      wall_ms: wallMs,
      stderr_tail: execRes.exitCode !== 0 ? execRes.stderrTail : undefined,
      oracle,
      metrics,
    };
    records.push(rec);
    await writeFile(resultsPath, JSON.stringify(records, null, 2) + "\n");

    console.log(
      `  -> ${oracle.passed ? "PASS" : "FAIL"} | steps=${metrics.steps} (fail=${metrics.failed_steps}) | cost=${metrics.weighted_cost_tokens} | cache=${metrics.cache_hit_pct}% | pulled=[${metrics.cheatbook_cards_pulled.join(",")}] | ${(wallMs / 1000).toFixed(1)}s`
    );
    if (execRes.exitCode !== 0 || execRes.timedOut) {
      const errDetail = execRes.stderrTail.trim();
      console.log(
        `     exec_error: exit=${execRes.exitCode} timed_out=${execRes.timedOut}${errDetail ? ` stderr=${errDetail}` : ""}`
      );
    }
    if (!oracle.passed) {
      console.log(`     reason: ${oracle.reason}`);
    }
  }

  const reportPath = await writeBenchmarkReport(records, runDir, opts.runId);
  console.log(`\n=== Benchmark Complete ===`);
  console.log(await readFile(reportPath, "utf8"));
  console.log(`Report saved: ${reportPath}`);
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
