// prompt.go 负责构建两类性质截然不同的上下文：
//  1. BuildSystemPrompt：完全静态、确定性的系统前缀。跨轮次、跨恢复（ResumeSession）必须保持逐字节不变，
//     绝不塞时间戳或会变动的环境信息，以最大化 LLM 服务端的 Prompt KV Cache 命中率。
//  2. BuildSessionEnvBlock：随工作区变化的信息（cwd、OS、AGENTS.md/CLAUDE.md），仅在首轮用户消息
//     拼接一次（由 Session.RunTurn 负责），不污染系统前缀。
package hydrion

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"
)

const (
	maxProjectInstructionBytes = 16 * 1024
	defaultSDKDecls            = "// No extra host SDK capabilities registered in this session."
)

// BuildSystemPrompt returns a deterministic, cache-safe static system prompt
// describing the code-first execution contract, replayable trace rules,
// host SDK declarations, approval boundaries, and verification standards.
func BuildSystemPrompt(spec SandboxSpec, sdkDecls string) string {
	return buildSystemPrompt(spec, DefaultRuntimeHelperDeclsForSpec(spec), sdkDecls, nil)
}

// BuildSystemPromptWithSections returns BuildSystemPrompt followed by any non-empty
// static extension sections in deterministic registration order.
func BuildSystemPromptWithSections(spec SandboxSpec, sdkDecls string, sections ...string) string {
	return buildSystemPrompt(spec, DefaultRuntimeHelperDeclsForSpec(spec), sdkDecls, sections)
}

func buildSystemPrompt(spec SandboxSpec, runtimeDecls, sdkDecls string, sections []string) string {
	decls := strings.TrimSpace(sdkDecls)
	if decls == "" {
		decls = defaultSDKDecls
	}

	var b strings.Builder
	b.WriteString("You are a code-first engineering agent.\n\n")

	// 第 1 节：Code-First 执行模型与实测总结的工程纪律：
	//   - 优先写 5~20 行沙箱原生简单脚本，防「跨语言生成临时程序（如 TS 里套 Go AST）」导致 API 幻觉飙升 Token；
	//   - 显式披露 12 KiB 流上限与 readSpan 分页助手，消除大文件盲目整份打印引发的反复重读税；
	//   - 读写工作区局部修改优先用 edit_file / editFile，只读工作区（workspace-ro）明确声明禁止写文件。
	b.WriteString("## 1. Execution Model (Code-First)\n")
	fmt.Fprintf(&b, "- Act primarily via the `run_code` tool inside sandbox %q (language: %s).\n",
		fallbackStr(spec.Name, "default"), fallbackStr(spec.Language, "typescript"))
	fmt.Fprintf(&b, "- Sandbox boundaries: network=%s, filesystem=%s.\n",
		fallbackStr(spec.Network, "unspecified"), fallbackStr(spec.Filesystem, "unspecified"))
	b.WriteString("- Combine multi-step reads, filtering, analysis, and edits into one cohesive script instead of issuing many tiny tool calls.\n")
	b.WriteString("- Prefer the simplest 5-20 line script in the sandbox's native language; avoid generating temporary programs in another language unless strictly required.\n")
	b.WriteString("- Each `run_code` stream (`stdout` / `stderr`) is capped at `12 KiB` on the wire (Head 9 KiB + Tail 3 KiB preview, full output saved to `steps/*.out.txt`); for large or unfamiliar files, inspect line counts/symbols first or call `readSpan(path, startLine, endLine)` (when available) rather than dumping multiple whole files to `stdout`.\n")
	if isReadOnlySpec(spec) {
		b.WriteString("- Workspace is mounted read-only (workspace-ro): do not attempt to modify workspace files.\n")
	} else {
		b.WriteString("- For targeted edits to existing files, prefer the native `edit_file` tool (or `editFile(path, oldText, newText)` inside scripts when available) over raw `String.replace` or full-file rewrites, and inspect the returned diff.\n")
	}
	b.WriteString("- When earlier conversation turns or step outputs have been compacted/archived (e.g. `[... older history segment(s) archived ...]` or `[step output archived ...]`), use `search_history` to recall prior decisions, messages, or `steps/*.out.txt` snippets before re-running redundant probes.\n")
	b.WriteString("- Print concise, high-signal summaries to stdout; write large intermediate payloads or reports to artifact files rather than flooding stdout.\n\n")

	// 第 2 节：强制要求单句 intent，与代码一同落盘为 trace 里的「Why + What」。
	b.WriteString("## 2. Executable Trace Contract (Why + What)\n")
	b.WriteString("- Every `run_code` invocation is persisted as a numbered, replayable step script in the session trace.\n")
	b.WriteString("- Always supply a sharp, single-sentence `intent` stating why the step runs and what it expects to observe or change.\n")
	b.WriteString("- Keep read-only probes separate from state-mutating scripts so failures are easy to diagnose and replay.\n\n")

	// 沙箱内嵌 Runtime Helpers 与宿主 Host Capabilities 分节声明：
	// 前者跟随沙箱语言（如 JS/TS 的 editFile），在沙箱本地运行、无需 HostBridge；
	// 后者依赖宿主审批网关与外部 MCP，即使 `-no-workspace-caps` 关闭 HostBridge 时也要保留清晰边界，
	// 防止模型把两者的能力来源和审批语义混淆。
	nextSec := 3
	if helperDecls := strings.TrimSpace(runtimeDecls); helperDecls != "" {
		fenceLang := "ts"
		if !isJSTSLanguage(spec.Language) && strings.TrimSpace(spec.Language) != "" {
			fenceLang = strings.ToLower(strings.TrimSpace(spec.Language))
		}
		fmt.Fprintf(&b, "## %d. Sandbox Runtime Helpers\n", nextSec)
		if isJSTSLanguage(spec.Language) {
			b.WriteString("- Preloaded on globalThis (call directly as await readSpan(...) without redefining or importing):\n")
		} else {
			b.WriteString("- The sandbox preloads these lightweight local helpers (in-sandbox, no host bridge required):\n")
		}
		fmt.Fprintf(&b, "```%s\n", fenceLang)
		b.WriteString(helperDecls)
		b.WriteString("\n```\n\n")
		nextSec++
	}

	fmt.Fprintf(&b, "## %d. Host Capabilities & Anti-Hallucination\n", nextSec)
	b.WriteString("- Never guess or invent host/SDK function names, parameter shapes, or return types.\n")
	b.WriteString("- Inspect available schemas or declarations first, and rely strictly on the registered capabilities below:\n")
	b.WriteString("```ts\n")
	b.WriteString(decls)
	b.WriteString("\n```\n\n")
	nextSec++

	fmt.Fprintf(&b, "## %d. Safety & Approval Boundary\n", nextSec)
	b.WriteString("- Credentials and API secrets remain strictly inside the host process and are never exposed to sandbox code.\n")
	b.WriteString("- Mutating or sensitive host operations may require explicit user approval; never attempt to bypass, work around, or circumvent a denial.\n\n")
	nextSec++

	// 验证与防死磕纪律：针对实测中「模型连续猜错 API 仍给旧脚本打补丁」的上下文锚定惯性，
	// 明确要求连续失败 2 次必须推翻当前临时脚本方案、换更直接的路线。
	fmt.Fprintf(&b, "## %d. Verification & Honesty\n", nextSec)
	b.WriteString("- Never claim tests, linters, or builds passed unless you executed them and observed exit code 0.\n")
	b.WriteString("- If a throwaway script fails twice on syntax, library API, or runtime errors, abandon that approach and switch to a simpler, more direct method instead of patching it blindly.\n")
	b.WriteString("- Report only directly observed outputs, file paths, and results; if the same approach fails twice, pause and revise your hypothesis instead of looping blindly.\n")

	for _, rawSection := range sections {
		if trimmed := strings.TrimSpace(rawSection); trimmed != "" {
			b.WriteByte('\n')
			b.WriteString(trimmed)
			b.WriteByte('\n')
		}
	}

	return b.String()
}

// BuildSessionEnvBlock builds the initial per-session environment block for the
// first user turn, including host/sandbox details and bounded AGENTS.md / CLAUDE.md
// instructions if present in cwd.
//
// 注意：AGENTS.md / CLAUDE.md 只在首轮用户消息拼入一次，且单文件硬上限 16 KiB，
// 既避免大仓文档把首轮上下文撑爆，又防止文件变动破坏系统提示词前缀缓存。
func BuildSessionEnvBlock(cwd string, spec SandboxSpec) string {
	return BuildSessionEnvBlockWithSections(cwd, spec)
}

// BuildSessionEnvBlockWithSections builds the per-session <session_env> block and
// embeds any non-empty extension-contributed workspace sections before </session_env>.
func BuildSessionEnvBlockWithSections(cwd string, spec SandboxSpec, sections ...string) string {
	var b strings.Builder
	b.WriteString("<session_env>\n")
	fmt.Fprintf(&b, "cwd: %s\n", fallbackStr(cwd, "."))
	fmt.Fprintf(&b, "host_os: %s\n", runtime.GOOS)
	fmt.Fprintf(&b, "host_arch: %s\n", runtime.GOARCH)
	fmt.Fprintf(&b, "sandbox_runtime: %s\n", fallbackStr(spec.RuntimeInfo, "unspecified"))
	fmt.Fprintf(&b, "sandbox_network: %s\n", fallbackStr(spec.Network, "unspecified"))
	fmt.Fprintf(&b, "sandbox_filesystem: %s\n", fallbackStr(spec.Filesystem, "unspecified"))

	for _, rawSection := range sections {
		if trimmed := strings.TrimSpace(rawSection); trimmed != "" {
			b.WriteByte('\n')
			b.WriteString(trimmed)
			b.WriteByte('\n')
		}
	}

	if cwd != "" {
		appendProjectDoc(&b, cwd, "AGENTS.md")
		appendProjectDoc(&b, cwd, "CLAUDE.md")
	}
	b.WriteString("</session_env>")
	return b.String()
}

func appendProjectDoc(b *strings.Builder, cwd, name string) {
	content, truncated, ok := readBoundedRegularFile(filepath.Join(cwd, name), maxProjectInstructionBytes)
	if !ok {
		return
	}
	fmt.Fprintf(b, "\n<project_doc name=%q>\n", name)
	b.WriteString(strings.TrimRight(content, "\n"))
	if truncated {
		b.WriteString("\n... [truncated at 16 KiB; read full file if needed]")
	}
	b.WriteString("\n</project_doc>\n")
}

func readBoundedRegularFile(path string, maxBytes int) (string, bool, bool) {
	fileStat, err := os.Stat(path)
	// 只读取普通文件，跳过目录/命名管道/设备节点等防止阻塞。
	if err != nil || !fileStat.Mode().IsRegular() {
		return "", false, false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false, false
	}
	defer f.Close()

	// 多读 1 字节用于精确判断是否发生截断，避免把超大文件整份读进内存。
	raw, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return "", false, false
	}
	trimmed, truncated := truncateUTF8(string(raw), maxBytes)
	return trimmed, truncated, true
}

func truncateUTF8(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 {
		return "", len(s) > 0
	}
	if len(s) <= maxBytes {
		return s, false
	}
	cut := maxBytes
	// 向前跳过 UTF-8 续字节（10xxxxxx），保证截断点落在完整字符边界上，不会产出乱码。
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

func fallbackStr(val, fallback string) string {
	if strings.TrimSpace(val) == "" {
		return fallback
	}
	return val
}
