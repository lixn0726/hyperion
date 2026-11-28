// runtime_prelude.go 负责构建「沙箱运行时薄 Helper 层」与「宿主能力代理 Prelude」的组合源码。
//
// 设计定位对比（为何把 readSpan / editFile 放在这里，而不是做成额外 LLM Tool 或 HostBridge 能力）：
//   - LLM Tool 层：保持极小且稳定的内建工具面，最大化 Prompt Cache 前缀命中；
//   - Sandbox Runtime Helper 层（本文件）：跟随沙箱语言与读写边界注入极薄本地助手（JS/TS 常驻注入 readSpan，
//     非只读模式下注入 editFile），在沙箱内直接完成按行分页读取与原子局部修改，不经过 HostBridge、不涉及密钥；
//   - Host Capability 层（bridge.go / sdkgen.go）：只承载需要宿主密钥、审批拦截或外部 MCP 的跨边界调用。
package hydrion

import "strings"

const jsReadSpanDecl = `/** Read a 1-based inclusive line range from a UTF-8 file with line numbers and total line/byte metadata (defaults: startLine=1, endLine=startLine+199). */
declare function readSpan(path: string, startLine?: number, endLine?: number): Promise<string>;`

const jsEditFileDecl = `/** Replace an exact, unique substring in a UTF-8 file atomically and return a unified diff. Throws EditFileError on 0 matches, >1 matches, or no-op edits. */
declare function editFile(path: string, oldText: string, newText: string): Promise<string>;`

// RuntimePrelude holds the language-matched runtime helper declarations, host SDK
// declarations, and combined prelude source injected into a Sandbox.
type RuntimePrelude struct {
	HelperDecls string
	HostDecls   string
	Code        string
}

// DefaultRuntimeHelperDecls returns TypeScript ambient declarations for thin
// built-in sandbox helpers when language is JavaScript/TypeScript, or "" otherwise.
func DefaultRuntimeHelperDecls(language string) string {
	return DefaultRuntimeHelperDeclsForSpec(SandboxSpec{Language: language})
}

// DefaultRuntimeHelperDeclsForSpec returns TypeScript ambient declarations for
// built-in sandbox helpers matching spec. Read-only sandboxes ("workspace-ro")
// always include readSpan while omitting mutating editFile.
func DefaultRuntimeHelperDeclsForSpec(spec SandboxSpec) string {
	if !isJSTSLanguage(spec.Language) {
		return ""
	}
	if isReadOnlySpec(spec) {
		return jsReadSpanDecl
	}
	return jsReadSpanDecl + "\n\n" + jsEditFileDecl
}

// BuildRuntimePrelude assembles the runtime helper declarations, host capability
// declarations, and executable prelude code for spec, an optional HostBridge, and
// any RuntimePreludeContributor extensions in registration order.
//
// 按 SandboxSpec.Language 与 Filesystem 条件拼接：
//   - 非 JS/TS 沙箱（如 Python 沙箱）不会误注入 JS 代码，保证多语言扩展安全；
//   - JS/TS 沙箱始终注入 readSpan，且仅在非 workspace-ro 时注入 editFile。
func BuildRuntimePrelude(spec SandboxSpec, bridge *HostBridge, sdkHint string, extensions ...Extension) RuntimePrelude {
	var declParts []string
	if baseHelperDecls := strings.TrimSpace(DefaultRuntimeHelperDeclsForSpec(spec)); baseHelperDecls != "" {
		declParts = append(declParts, baseHelperDecls)
	}

	var hostDecls string
	if bridge != nil {
		hostDecls = GenerateSDKDecls(bridge.Capabilities())
	} else {
		// ResumeSession 且未重新挂载 Bridge 时，沿用 prompt.json 里保存的旧声明以维持历史语义一致。
		hostDecls = strings.TrimSpace(sdkHint)
	}

	var parts []string
	if isJSTSLanguage(spec.Language) {
		parts = append(parts, generateRuntimeHelpersJSForSpec(spec))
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
		HelperDecls: strings.Join(declParts, "\n\n"),
		HostDecls:   hostDecls,
		Code:        strings.Join(parts, "\n"),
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
	return strings.TrimSpace(spec.Filesystem) == "workspace-ro"
}

func generateRuntimeHelpersJS() string {
	return generateRuntimeHelpersJSForSpec(SandboxSpec{Language: "typescript"})
}

func generateRuntimeHelpersJSForSpec(spec SandboxSpec) string {
	if isReadOnlySpec(spec) {
		return generateReadSpanHelperJS()
	}
	return generateReadSpanHelperJS() + "\n" + generateEditFileHelperJS()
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

// generateEditFileHelperJS 生成挂载到 globalThis.editFile 的纯 IIFE 运行时辅助脚本。
// 内部的四道关键防线：
//  1. 惰性按需 import("node:fs/promises" / "node:path" / "node:crypto")：只读探测步零加载开销，且兼容 Bun / Node / Deno；
//  2. 严格唯一匹配校验：用 indexOf 计数，0 次或 >1 次直接抛 EditFileError，拒绝静默失败或误改多处；
//  3. 字符串切片拼接替代 String.prototype.replace：彻底避开 newText 中 `$&` / `$1` 等正则替换符被误解析的坑；
//  4. 同目录临时文件原子 rename + 基于公共前后缀行的 unified diff 回显，失败时清理临时文件。
func generateEditFileHelperJS() string {
	return `(() => {
  function splitLines(text) {
    if (text === "") return [];
    const lines = text.split("\n");
    if (lines.length > 0 && lines[lines.length - 1] === "") {
      lines.pop();
    }
    return lines;
  }

  function buildUnifiedDiff(filePath, beforeText, afterText) {
    const a = splitLines(beforeText);
    const b = splitLines(afterText);
    let prefix = 0;
    while (prefix < a.length && prefix < b.length && a[prefix] === b[prefix]) {
      prefix++;
    }
    let suffix = 0;
    while (
      suffix < a.length - prefix &&
      suffix < b.length - prefix &&
      a[a.length - 1 - suffix] === b[b.length - 1 - suffix]
    ) {
      suffix++;
    }

    const ctx = 2;
    const oldStart = Math.max(0, prefix - ctx);
    const oldEnd = Math.min(a.length, a.length - suffix + ctx);
    const newStart = Math.max(0, prefix - ctx);
    const newEnd = Math.min(b.length, b.length - suffix + ctx);

    const out = [
      "--- a/" + filePath,
      "+++ b/" + filePath,
      "@@ -" + (oldStart + 1) + "," + (oldEnd - oldStart) + " +" + (newStart + 1) + "," + (newEnd - newStart) + " @@",
    ];
    for (let i = oldStart; i < prefix; i++) {
      out.push(" " + a[i]);
    }
    for (let i = prefix; i < a.length - suffix; i++) {
      out.push("-" + a[i]);
    }
    for (let i = prefix; i < b.length - suffix; i++) {
      out.push("+" + b[i]);
    }
    for (let i = a.length - suffix; i < oldEnd; i++) {
      out.push(" " + a[i]);
    }
    return out.join("\n");
  }

  async function editFile(filePath, oldText, newText) {
    if (typeof filePath !== "string" || filePath.trim() === "") {
      throw new Error("EditFileError: path must be a non-empty string");
    }
    if (typeof oldText !== "string" || oldText === "") {
      throw new Error("EditFileError: oldText must be a non-empty string");
    }
    if (typeof newText !== "string") {
      throw new Error("EditFileError: newText must be a string");
    }
    if (oldText === newText) {
      throw new Error("EditFileError: oldText and newText must differ");
    }

    const fs = await import("node:fs/promises");
    const path = await import("node:path");
    const crypto = await import("node:crypto");

    const before = await fs.readFile(filePath, "utf8");
    const firstIdx = before.indexOf(oldText);
    if (firstIdx < 0) {
      throw new Error("EditFileError: oldText not found in " + filePath);
    }

    let count = 0;
    let pos = firstIdx;
    while (pos >= 0) {
      count++;
      pos = before.indexOf(oldText, pos + oldText.length);
    }
    if (count > 1) {
      throw new Error("EditFileError: oldText matched " + count + " times in " + filePath + "; provide more surrounding context");
    }

    const after = before.slice(0, firstIdx) + newText + before.slice(firstIdx + oldText.length);
    const dir = path.dirname(filePath);
    const stagingPath = path.join(dir, ".hydrion-edit-" + crypto.randomBytes(6).toString("hex") + ".tmp");

    try {
      await fs.writeFile(stagingPath, after, "utf8");
      await fs.rename(stagingPath, filePath);
    } catch (err) {
      try {
        await fs.unlink(stagingPath);
      } catch {}
      throw err;
    }

    return buildUnifiedDiff(filePath, before, after);
  }

  globalThis.editFile = editFile;
})();
`
}
