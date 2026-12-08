// runtime_prelude.go 负责构建「沙箱运行时薄 Helper 层」与「宿主能力代理 Prelude」的组合源码。
//
// 设计定位对比（为何把 readSpan 放在这里，而不是做成额外 LLM Tool 或 HostBridge 能力）：
//   - LLM Tool 层：保持极小且稳定的内建工具面，最大化 Prompt Cache 前缀命中；文件读写走
//     一等公民 `edit_file`，正文以 JSON 参数传递，不经过宿主语言字符串字面量；
//   - Sandbox Runtime Helper 层（本文件）：跟随沙箱语言与读写边界注入极薄本地助手
//     （JS/TS 常驻注入 readSpan，非只读模式下注入 runCmd），不经过 HostBridge、不涉及密钥；
//   - Host Capability 层（bridge.go / sdkgen.go）：只承载需要宿主密钥、审批拦截或外部 MCP 的跨边界调用。
package hyperion

import "strings"

const jsReadSpanDecl = `/** Read 1-based inclusive lines (default 1..200) with line numbers and size header. */
declare function readSpan(path: string, startLine?: number, endLine?: number): Promise<string>;`

const jsRunCmdDecl = `/** Run a shell command without throwing on non-zero exit; returns {exitCode,timedOut,durationMs,stdout,stderr,output}. */
declare function runCmd(command: string, opts?: { cwd?: string; timeoutMs?: number; env?: Record<string, string> }): Promise<{ exitCode: number; timedOut: boolean; durationMs: number; stdout: string; stderr: string; output: string }>;`

const (
	jsReadSpanGuideline = "Use `readSpan(path, startLine, endLine)` for large files instead of dumping whole files."
	jsRunCmdGuideline   = "Run shell/build/test commands via `await runCmd(cmd)` (avoid `execSync`/`grep` error filtering); pass `timeout_sec` (default 120, max 600) for slow builds instead of `&` polling."
)

type runtimeHelperSpec struct {
	name      string
	decl      string
	guideline string
	jsSource  func() string
}

// RuntimePrelude holds the language-matched runtime helper declarations,
// co-located prompt guidelines, host SDK declarations, and combined prelude
// source injected into a Sandbox.
type RuntimePrelude struct {
	HelperDecls      string
	HelperGuidelines []string
	HostDecls        string
	Code             string
}

func defaultRuntimeHelpersForSpec(spec SandboxSpec) []runtimeHelperSpec {
	if !isJSTSLanguage(spec.Language) {
		return nil
	}
	hasLocalFS := !isNoFilesystemSpec(spec)
	var helpers []runtimeHelperSpec
	if hasLocalFS {
		helpers = append(helpers, runtimeHelperSpec{
			name:      "readSpan",
			decl:      jsReadSpanDecl,
			guideline: jsReadSpanGuideline,
			jsSource:  generateReadSpanHelperJS,
		})
	}
	if !spec.NoShell {
		helpers = append(helpers, runtimeHelperSpec{
			name:      "runCmd",
			decl:      jsRunCmdDecl,
			guideline: jsRunCmdGuideline,
			jsSource:  generateRunCmdHelperJS,
		})
	}
	return helpers
}

// DefaultRuntimeHelperDecls returns TypeScript ambient declarations for thin
// built-in sandbox helpers when language is JavaScript/TypeScript, or "" otherwise.
func DefaultRuntimeHelperDecls(language string) string {
	return DefaultRuntimeHelperDeclsForSpec(SandboxSpec{Language: language})
}

// DefaultRuntimeHelperDeclsForSpec returns TypeScript ambient declarations for
// built-in sandbox helpers matching spec. Read-only sandboxes ("workspace-ro")
// always include readSpan and runCmd; writes go through the first-class edit_file tool.
func DefaultRuntimeHelperDeclsForSpec(spec SandboxSpec) string {
	helpers := defaultRuntimeHelpersForSpec(spec)
	if len(helpers) == 0 {
		return ""
	}
	decls := make([]string, 0, len(helpers))
	for _, h := range helpers {
		if d := strings.TrimSpace(h.decl); d != "" {
			decls = append(decls, d)
		}
	}
	return strings.Join(decls, "\n\n")
}

// DefaultRuntimeHelperGuidelinesForSpec returns deterministic prompt guidelines
// co-located with each built-in runtime helper active for spec.
func DefaultRuntimeHelperGuidelinesForSpec(spec SandboxSpec) []string {
	helpers := defaultRuntimeHelpersForSpec(spec)
	if len(helpers) == 0 {
		return nil
	}
	guidelines := make([]string, 0, len(helpers))
	for _, h := range helpers {
		if g := strings.TrimSpace(h.guideline); g != "" {
			guidelines = append(guidelines, g)
		}
	}
	return guidelines
}

// BuildRuntimePrelude assembles the runtime helper declarations, co-located helper
// prompt guidelines, host capability declarations, and executable prelude code for
// spec, an optional HostBridge, and any RuntimePreludeContributor extensions in
// registration order.
//
// 按 SandboxSpec.Language 与 Filesystem 条件拼接：
//   - 非 JS/TS 沙箱（如 Python 沙箱）不会误注入 JS 代码或 JS 规则，保证多语言扩展安全；
//   - JS/TS 沙箱注入 readSpan，非只读且非 no-shell 时注入 runCmd；文件写入统一走 `edit_file` 工具。
func BuildRuntimePrelude(spec SandboxSpec, bridge *HostBridge, sdkHint string, extensions ...Extension) RuntimePrelude {
	helpers := defaultRuntimeHelpersForSpec(spec)
	var declParts []string
	var guidelines []string
	var parts []string
	for _, h := range helpers {
		if d := strings.TrimSpace(h.decl); d != "" {
			declParts = append(declParts, d)
		}
		if g := strings.TrimSpace(h.guideline); g != "" {
			guidelines = append(guidelines, g)
		}
		if h.jsSource != nil {
			parts = append(parts, h.jsSource())
		}
	}

	var hostDecls string
	if bridge != nil {
		hostDecls = GenerateSDKDecls(bridge.Capabilities())
	} else {
		// 仅在调用方显式传入 Config.SDKDecls（自定义沙箱自注入 host SDK）时透传声明。
		hostDecls = strings.TrimSpace(sdkHint)
	}

	if bridge != nil {
		if hostJS := strings.TrimSpace(GenerateHostPreloadJS(bridge.Capabilities())); hostJS != "" {
			parts = append(parts, hostJS)
		}
	}

	extraCodes, extraDecls := collectRuntimePreludes(spec.Language, extensions)
	declParts = append(declParts, extraDecls...)
	parts = append(parts, extraCodes...)

	return RuntimePrelude{
		HelperDecls:      strings.Join(declParts, "\n\n"),
		HelperGuidelines: guidelines,
		HostDecls:        hostDecls,
		Code:             strings.Join(parts, "\n"),
	}
}

func isJSTSLanguage(language string) bool {
	switch strings.ToLower(strings.TrimSpace(language)) {
	case "", "typescript", "ts", "javascript", "js":
		return true
	default:
		return false
	}
}

func isReadOnlySpec(spec SandboxSpec) bool {
	return strings.TrimSpace(spec.Filesystem) == FilesystemWorkspaceRO
}

func isNoFilesystemSpec(spec SandboxSpec) bool {
	return strings.TrimSpace(spec.Filesystem) == FilesystemNone
}

func generateRuntimeHelpersJS() string {
	return generateRuntimeHelpersJSForSpec(SandboxSpec{Language: "typescript"})
}

func generateRuntimeHelpersJSForSpec(spec SandboxSpec) string {
	helpers := defaultRuntimeHelpersForSpec(spec)
	if len(helpers) == 0 {
		return ""
	}
	parts := make([]string, 0, len(helpers))
	for _, h := range helpers {
		if h.jsSource != nil {
			parts = append(parts, h.jsSource())
		}
	}
	return strings.Join(parts, "\n")
}

// generateReadSpanHelperJS 生成挂载到 globalThis.readSpan 的惰性按行分页读取辅助脚本，
// 返回带总行数/UTF-8 字节数元信息的头部，使模型一次读取即可掌握全文件规模与精确行号。
func generateReadSpanHelperJS() string {
	return `(() => {
  function splitSpanLines(rawText) {
    if (rawText === "") return [];
    const normalized = rawText.replace(/\r\n/g, "\n");
    const lines = normalized.split("\n");
    if (lines.length > 0 && lines[lines.length - 1] === "") {
      lines.pop();
    }
    return lines;
  }

  async function readSpan(filePath, startLine, endLine) {
    if (typeof filePath !== "string" || filePath.trim() === "") {
      throw new Error("ReadSpanError: path must be a non-empty string");
    }
    const rawStart = startLine === undefined || startLine === null ? 1 : Number(startLine);
    if (!Number.isFinite(rawStart)) {
      throw new Error("ReadSpanError: startLine must be a finite number");
    }
    const normStart = Math.max(1, Math.trunc(rawStart));
    const rawEnd = endLine === undefined || endLine === null ? normStart + 199 : Number(endLine);
    if (!Number.isFinite(rawEnd)) {
      throw new Error("ReadSpanError: endLine must be a finite number");
    }
    const normEnd = Math.max(normStart, Math.trunc(rawEnd));

    const fs = await import("node:fs/promises");
    const raw = await fs.readFile(filePath, "utf8");
    const byteLen = Buffer.byteLength(raw, "utf8");
    const lines = splitSpanLines(raw);
    const totalLines = lines.length;
    if (totalLines === 0) {
      return "// " + filePath + " (lines 0-0 of 0, " + byteLen + " bytes)";
    }

    const clampedStart = Math.min(normStart, totalLines);
    const clampedEnd = Math.min(normEnd, totalLines);
    const selected = [
      "// " + filePath + " (lines " + clampedStart + "-" + clampedEnd + " of " + totalLines + ", " + byteLen + " bytes)",
    ];
    for (let lineNo = clampedStart; lineNo <= clampedEnd; lineNo++) {
      selected.push(lineNo + ": " + lines[lineNo - 1]);
    }
    return selected.join("\n");
  }

  globalThis.readSpan = readSpan;
})();
`
}

// generateRunCmdHelperJS 生成挂载到 globalThis.runCmd 的高保真命令执行助手：
//  1. 惰性加载 node:child_process，只读脚本零启动开销；
//  2. 非零退出码不抛异常，完整返回 exitCode / timedOut / durationMs / stdout / stderr / output，
//     避免模型手写 try { execSync("... | grep error") } catch 吞掉关键编译与单测堆栈；
//  3. 每条流按 512 KiB（Head 128 KiB + Tail 384 KiB）UTF-8 安全边界保留，兼顾首错与尾部总账；
//  4. 支持独立进程组超时终止（SIGTERM → 1s → SIGKILL），彻底防止孤儿构建进程残留。
func generateRunCmdHelperJS() string {
	return `(() => {
  // Capture the host-side command log path once, then remove it from the
  // environment so sandbox code cannot append forged entries.
  const cmdLogPath = typeof process !== "undefined" && process.env ? process.env.HYPERION_CMD_LOG : undefined;
  if (typeof process !== "undefined" && process.env) delete process.env.HYPERION_CMD_LOG;
  const MAX_STREAM_BYTES = 512 * 1024;
  const HEAD_BYTES = 128 * 1024;
  const TAIL_BYTES = MAX_STREAM_BYTES - HEAD_BYTES;

  function utf8LeadLen(b) {
    if (b < 0x80) return 1;
    if ((b & 0xe0) === 0xc0) return 2;
    if ((b & 0xf0) === 0xe0) return 3;
    if ((b & 0xf8) === 0xf0) return 4;
    return 1;
  }

  function sliceUtf8End(buf, limit) {
    let end = Math.min(buf.length, limit);
    if (end <= 0) return buf.subarray(0, 0);
    // Walk back past up to 3 trailing continuation bytes to inspect the final rune's lead byte.
    let lead = end - 1;
    let cont = 0;
    while (lead > 0 && cont < 3 && (buf[lead] & 0xc0) === 0x80) {
      lead--;
      cont++;
    }
    const leadByte = buf[lead];
    if ((leadByte & 0xc0) === 0x80) {
      return buf.subarray(0, lead);
    }
    if (lead + utf8LeadLen(leadByte) > end) {
      return buf.subarray(0, lead);
    }
    return buf.subarray(0, end);
  }

  function sliceUtf8Start(buf, startIdx) {
    let start = Math.max(0, startIdx);
    let adv = 0;
    while (start < buf.length && adv < 4 && (buf[start] & 0xc0) === 0x80) {
      start++;
      adv++;
    }
    return buf.subarray(start);
  }

  function createStreamCollector() {
    let total = 0;
    let truncated = false;
    const headChunks = [];
    let headLen = 0;
    let tailBuf = Buffer.alloc(0);

    return {
      push(chunk) {
        const buf = Buffer.isBuffer(chunk) ? chunk : Buffer.from(String(chunk), "utf8");
        if (buf.length === 0) return;
        total += buf.length;
        if (!truncated && total <= MAX_STREAM_BYTES) {
          headChunks.push(buf);
          headLen += buf.length;
          return;
        }
        if (!truncated) {
          truncated = true;
          const allSoFar = Buffer.concat(headChunks, headLen);
          headChunks.length = 0;
          headChunks.push(allSoFar.subarray(0, Math.min(HEAD_BYTES, allSoFar.length)));
          headLen = headChunks[0].length;
          const rest = allSoFar.length > HEAD_BYTES ? allSoFar.subarray(HEAD_BYTES) : Buffer.alloc(0);
          const merged = rest.length > 0 ? Buffer.concat([rest, buf]) : buf;
          tailBuf = merged.length > TAIL_BYTES ? merged.subarray(merged.length - TAIL_BYTES) : merged;
          return;
        }
        if (buf.length >= TAIL_BYTES) {
          tailBuf = buf.subarray(buf.length - TAIL_BYTES);
        } else {
          const combined = Buffer.concat([tailBuf, buf], tailBuf.length + buf.length);
          tailBuf = combined.length > TAIL_BYTES ? combined.subarray(combined.length - TAIL_BYTES) : combined;
        }
      },
      finish() {
        if (!truncated) {
          return Buffer.concat(headChunks, headLen).toString("utf8");
        }
        const head = sliceUtf8End(headChunks[0], HEAD_BYTES).toString("utf8");
        const tail = sliceUtf8Start(tailBuf, 0).toString("utf8");
        const omitted = Math.max(0, total - headChunks[0].length - tailBuf.length);
        const sep = (head && !head.endsWith("\n") ? "\n" : "") +
          "... [runCmd stream capped at 512 KiB of " + total + " bytes (" + omitted + " bytes omitted)] ...\n";
        return head + sep + tail;
      },
    };
  }

  function killProcessTree(child, signal) {
    if (!child || typeof child.pid !== "number") return;
    if (process.platform !== "win32") {
      try {
        process.kill(-child.pid, signal);
        return;
      } catch {}
    }
    try {
      child.kill(signal);
    } catch {}
  }

  async function runCmd(command, opts) {
    if (typeof command !== "string" || command.trim() === "") {
      throw new Error("RunCmdError: command must be a non-empty string");
    }
    const options = opts && typeof opts === "object" ? opts : {};
    let timeoutMs = 0;
    if (options.timeoutMs !== undefined && options.timeoutMs !== null) {
      const parsed = Number(options.timeoutMs);
      if (!Number.isFinite(parsed) || parsed <= 0) {
        throw new Error("RunCmdError: timeoutMs must be a positive finite number");
      }
      timeoutMs = Math.trunc(parsed);
    }

    const cp = await import("node:child_process");
    const spawnEnv = Object.assign({}, process.env, options.env && typeof options.env === "object" ? options.env : {});
    // Never expose the host-side command log to child commands: it is trace
    // metadata, and letting a script append forged entries would corrupt it.
    delete spawnEnv.HYPERION_CMD_LOG;

    return await new Promise((resolve) => {
      const startMs = Date.now();
      const outCol = createStreamCollector();
      const errCol = createStreamCollector();
      let settled = false;
      let timedOut = false;
      let termTimer = null;
      let killTimer = null;

      function clearTimers() {
        if (termTimer) { clearTimeout(termTimer); termTimer = null; }
        if (killTimer) { clearTimeout(killTimer); killTimer = null; }
      }

      function done(exitCode, extraErr) {
        if (settled) return;
        settled = true;
        clearTimers();
        const durationMs = Date.now() - startMs;
        const stdout = outCol.finish();
        let stderr = errCol.finish();
        if (extraErr) {
          stderr = stderr ? stderr + "\n" + extraErr : extraErr;
        }
        const header = "[cmd] exit_code=" + exitCode + " duration_ms=" + durationMs + (timedOut ? " timed_out=true" : "");
        const sections = [header];
        if (stdout !== "") sections.push(stdout.replace(/\n$/, ""));
        if (stderr !== "") sections.push("[stderr]\n" + stderr.replace(/\n$/, ""));
        // Structured side-channel: the host appends HYPERION_CMD_LOG to the child env and
        // parses one JSON line per runCmd, so inner exit codes survive stdout truncation and
        // can never be forged by a script that cats an old .out.txt marker. Best-effort only.
        // The path was captured and removed from process.env at preload time.
        if (typeof cmdLogPath === "string" && cmdLogPath !== "") {
          try {
            const fs = require("node:fs");
            fs.appendFileSync(cmdLogPath, JSON.stringify({
              exit_code: exitCode,
              timed_out: timedOut,
              duration_ms: durationMs,
            }) + "\n", "utf8");
          } catch {}
        }
        resolve({
          exitCode,
          timedOut,
          durationMs,
          stdout,
          stderr,
          output: sections.join("\n"),
        });
      }

      const child = cp.spawn(command, {
        shell: true,
        cwd: typeof options.cwd === "string" && options.cwd.trim() !== "" ? options.cwd : undefined,
        env: spawnEnv,
        detached: process.platform !== "win32",
        stdio: ["ignore", "pipe", "pipe"],
      });

      if (child.stdout) child.stdout.on("data", (chunk) => outCol.push(chunk));
      if (child.stderr) child.stderr.on("data", (chunk) => errCol.push(chunk));

      if (timeoutMs > 0) {
        termTimer = setTimeout(() => {
          timedOut = true;
          killProcessTree(child, "SIGTERM");
          killTimer = setTimeout(() => killProcessTree(child, "SIGKILL"), 1000);
          if (killTimer.unref) killTimer.unref();
        }, timeoutMs);
        if (termTimer.unref) termTimer.unref();
      }

      child.on("error", (err) => {
        done(-1, err instanceof Error ? err.message : String(err));
      });
      child.on("close", (code) => {
        done(timedOut ? -1 : (typeof code === "number" ? code : -1), "");
      });
    });
  }

  globalThis.runCmd = runCmd;
})();
`
}
