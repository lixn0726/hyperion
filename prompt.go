// prompt.go 负责构建两类性质截然不同的上下文：
//  1. BuildSystemPrompt：完全静态、确定性的系统前缀。跨轮次、跨恢复（ResumeSession）必须保持逐字节不变，
//     绝不塞时间戳或会变动的环境信息，以最大化 LLM 服务端的 Prompt KV Cache 命中率。
//  2. BuildSessionEnvBlock：随工作区变化的信息（cwd、OS、AGENTS.md/CLAUDE.md），仅在首轮用户消息
//     拼接一次（由 Session.RunTurn 负责），不污染系统前缀。
package hyperion

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"

	"hyperion/model"
)

const (
	maxProjectInstructionBytes = 16 * 1024
	defaultSDKDecls            = "// No extra host SDK capabilities registered in this session."

	editFileToolGuideline      = "Prefer `edit_file` over regex replace and batch related edits before building/testing; reuse/refactor existing core parsers/resolvers rather than duplicating parallel logic, and write real behavioral unit tests (never source-text grep tests)."
	searchHistoryToolGuideline = "Use `search_history` to inspect archived turns, past workspace sessions (`list_workspace_sessions` / `session_scope: \"workspace\"`), or `steps/*.out.txt` instead of re-running probes; keep stdout concise."

	// subagentSpawnToolName is the direct LLM tool advertised by hosts that
	// register intra-session subagents (e.g. Ion botbowl via DirectLLMTools).
	subagentSpawnToolName = "subagent_spawn"
)

// SystemPromptOptions configures deterministic, capability-driven assembly of the
// static system prompt.
type SystemPromptOptions struct {
	Sandbox           SandboxSpec
	RuntimeDecls      string
	RuntimeGuidelines []string
	ActiveTools       []model.ToolDef
	ExtraGuidelines   []string
	SDKDecls          string
	// PrefixOverride replaces the default persona and behavioral sections when non-empty,
	// while still appending active Sandbox Runtime Helpers, Host Capabilities + Safety
	// boundary (when real host capabilities are mounted), and trailing extension Sections.
	PrefixOverride string
	Sections       []string
}

// BuildSystemPrompt returns a deterministic, cache-safe static system prompt
// describing the code-first execution contract, replayable trace rules,
// host SDK declarations, approval boundaries, and verification standards.
func BuildSystemPrompt(spec SandboxSpec, sdkDecls string) string {
	return BuildSystemPromptWithSections(spec, sdkDecls)
}

// BuildSystemPromptWithSections returns BuildSystemPrompt followed by any non-empty
// static extension sections in deterministic registration order.
func BuildSystemPromptWithSections(spec SandboxSpec, sdkDecls string, sections ...string) string {
	return BuildSystemPromptWithOptions(SystemPromptOptions{
		Sandbox:           spec,
		RuntimeDecls:      DefaultRuntimeHelperDeclsForSpec(spec),
		RuntimeGuidelines: DefaultRuntimeHelperGuidelinesForSpec(spec),
		ActiveTools:       builtInToolDefsForSpec(spec, isReadOnlySpec(spec)),
		SDKDecls:          sdkDecls,
		Sections:          sections,
	})
}

// BuildSystemPromptWithOptions builds a deterministic, cache-safe static system prompt
// whose rules and capability blocks strictly track the active sandbox helpers, tools,
// host SDK declarations, and optional PrefixOverride.
func BuildSystemPromptWithOptions(opts SystemPromptOptions) string {
	if prefix := strings.TrimSpace(opts.PrefixOverride); prefix != "" {
		return buildOverriddenSystemPrompt(prefix, opts)
	}
	return buildDefaultSystemPrompt(opts)
}

func buildOverriddenSystemPrompt(prefix string, opts SystemPromptOptions) string {
	var b strings.Builder
	b.WriteString(prefix)
	b.WriteByte('\n')

	if helperDecls := strings.TrimSpace(opts.RuntimeDecls); helperDecls != "" {
		b.WriteByte('\n')
		writeRuntimeHelpersSection(&b, 0, opts.Sandbox, helperDecls)
	}

	if hasHostSDKDecls(opts.SDKDecls) {
		b.WriteByte('\n')
		writeHostCapabilitiesSection(&b, 0, strings.TrimSpace(opts.SDKDecls))
		b.WriteByte('\n')
		writeSafetyBoundarySection(&b, 0)
	}

	appendStaticSections(&b, opts.Sections)
	return b.String()
}

func buildDefaultSystemPrompt(opts SystemPromptOptions) string {
	spec := opts.Sandbox
	decls := strings.TrimSpace(opts.SDKDecls)
	if decls == "" {
		decls = defaultSDKDecls
	}

	var b strings.Builder
	b.WriteString("You are a code-first engineering agent.\n\n")

	// 第 1 节：Code-First 执行模型与按激活能力拼装的工程纪律：
	//   - 核心规则固定绑定 run_code（5-20 行原生脚本、32 KiB 流上限、只读边界）；
	//   - 沙箱助手规则（readSpan/runCmd）与 LLM 工具规则（edit_file/search_history/扩展工具）
	//     严格跟随实际挂载能力拼装，避免跨语言或关闭工具后残留幽灵指令。
	b.WriteString("## 1. Execution Model (Code-First)\n")
	for _, rule := range assembleExecutionGuidelines(opts) {
		b.WriteString("- ")
		b.WriteString(rule)
		b.WriteByte('\n')
	}
	b.WriteByte('\n')

	// 第 2 节：所有工具调用都携带简短 intent，作为 trace 里的「Why + What」。
	b.WriteString("## 2. Executable Trace Contract (Why + What)\n")
	b.WriteString("- Every advertised tool call whose schema requires `intent` must include a brief `intent` explaining why it runs and what it expects to observe or change. Write it in the user's language, using a concise form such as `Label: detail`; keep read-only probes separate from mutations. Direct LLM tools (e.g. `subagent_*`) whose schemas carry no `intent` are called directly without one.\n")
	b.WriteString("- Each `run_code` step is saved as a replayable trace script, so keep its intent sharp and single-sentence.\n\n")

	// 沙箱内嵌 Runtime Helpers 与宿主 Host Capabilities 分节声明：
	// 前者跟随沙箱语言（如 JS/TS 的 readSpan/runCmd），在沙箱本地运行、无需 HostBridge；
	// 后者依赖宿主审批网关与外部 MCP，即使 `-no-workspace-caps` 关闭 HostBridge 时也要保留清晰边界，
	// 防止模型把两者的能力来源和审批语义混淆。
	nextSec := 3
	if helperDecls := strings.TrimSpace(opts.RuntimeDecls); helperDecls != "" {
		writeRuntimeHelpersSection(&b, nextSec, spec, helperDecls)
		b.WriteByte('\n')
		nextSec++
	}

	writeHostCapabilitiesSection(&b, nextSec, decls)
	b.WriteByte('\n')
	nextSec++

	writeSafetyBoundarySection(&b, nextSec)
	b.WriteByte('\n')
	nextSec++

	// 验证与防死磕纪律：针对实测中「模型连续猜错 API 仍给旧脚本打补丁」的上下文锚定惯性，
	// 明确要求连续失败 2 次必须推翻当前临时脚本方案、换更直接的路线。
	fmt.Fprintf(&b, "## %d. Verification & Honesty\n", nextSec)
	b.WriteString("- Report only directly observed outputs and exit-code-0 verifications; if an approach fails twice, pause and switch to a simpler method instead of looping.\n")

	appendStaticSections(&b, opts.Sections)
	return b.String()
}

func assembleExecutionGuidelines(opts SystemPromptOptions) []string {
	spec := opts.Sandbox
	var rules []string
	seen := make(map[string]struct{})
	addRule := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		if _, dup := seen[trimmed]; dup {
			return
		}
		seen[trimmed] = struct{}{}
		rules = append(rules, trimmed)
	}

	// 先判定哪些「写文件」能力真正挂载，再拼装与之匹配的主执行规则：
	// 若 edit_file 可用，就把「运行代码」与「搬文件内容」拆成两条互斥规则，
	// 否则退回单一 run_code 规则，避免在只读/无文件系统沙箱里出现幽灵指令。
	hasEditFileTool := false
	hasSearchHistoryTool := false
	for _, td := range opts.ActiveTools {
		switch strings.TrimSpace(td.Name) {
		case editFileToolName:
			hasEditFileTool = !isReadOnlySpec(spec)
		case searchHistoryToolName:
			hasSearchHistoryTool = true
		}
	}
	hasSubagentSpawn := hasSubagentSpawnTool(opts.ActiveTools)

	sandboxClause := fmt.Sprintf(
		"sandbox %q (language: %s; network=%s, filesystem=%s)",
		fallbackStr(spec.Name, "default"), fallbackStr(spec.Language, "typescript"),
		fallbackStr(spec.Network, "unspecified"), fallbackStr(spec.Filesystem, "unspecified"),
	)
	if hasEditFileTool {
		addRule(fmt.Sprintf(
			"Run code, shell commands, host SDK calls, and MCP tools via `run_code` inside %s.", sandboxClause,
		))
		addRule("Create and edit workspace files with `edit_file`, never with shell redirection or in-sandbox file writes: `edit_file` carries file text verbatim, so there is no escaping layer to get wrong.")
	} else {
		addRule("Act primarily via `run_code` inside " + sandboxClause + ".")
	}
	addRule("Combine multi-step reads and analysis into the simplest 5-20 line script in the sandbox's native language.")
	addRule("Each `run_code` stream is capped at `32 KiB` on the wire (first 24 KiB + last 8 KiB; full output in `steps/*.out.txt`).")
	if hasSearchHistoryTool {
		// 截断后重跑同一探测器只会被同一条 32 KiB 边界再截一次，必须原地翻页。
		addRule("When a result is truncated and names `full_output_file`, page the omitted range with `search_history(ref=..., start_line=..., end_line=...)` instead of re-running the same probe (a re-run truncates at the same `32 KiB`).")
	}

	if hasSubagentSpawn {
		// `subagent_spawn` 经 DirectLLMTools 注册为一等 LLM tool，不走沙箱
		// run_code / host.mcp.* 通道；不在提示词里点明直调方式，模型会退回
		// 在主会话 run_code 里串行硬扛多目标调研/实现。
		addRule("`subagent_spawn` is a first-class direct LLM tool, not a `host.mcp.*` or `run_code` call: call it (and other direct tools such as `subagent_*` / `botbowl_*`) directly as LLM tools, while MCP tools and host SDK calls go via `run_code`.")
		addRule("When work spans >= 2 independent files, subsystems, or questions, or exploration/implementation is expected to take > 3 steps, prefer `subagent_spawn` to delegate focused subagents in parallel and synthesize their results; do not serially grind through long `run_code` probe loops in the main session.")
	}

	hasEditHelperGuideline := false
	hasTimeoutGuideline := false
	for _, g := range opts.RuntimeGuidelines {
		trimmed := strings.TrimSpace(g)
		if trimmed == "" {
			continue
		}
		if strings.Contains(trimmed, "`editFile`") {
			hasEditHelperGuideline = true
		}
		if strings.Contains(trimmed, "timeout_sec") {
			hasTimeoutGuideline = true
		}
		addRule(trimmed)
	}
	if !hasTimeoutGuideline {
		addRule("Pass `timeout_sec` (default 120, max 600) on `run_code` for slow builds or tests instead of `&` polling.")
	}

	if isReadOnlySpec(spec) {
		addRule("Workspace is mounted read-only (workspace-ro): do not attempt to modify workspace files.")
	}
	if isNoFilesystemSpec(spec) && spec.NoShell {
		addRule("Sandbox has no local filesystem or shell: operate strictly via in-memory computation and `globalThis.host` capabilities.")
	} else if isNoFilesystemSpec(spec) {
		addRule("Sandbox has no local filesystem access (filesystem=none): operate strictly via in-memory computation and `globalThis.host` capabilities.")
	} else if spec.NoShell {
		addRule("Shell execution (`runCmd`) is unavailable in this sandbox.")
	}
	if hasEditFileTool && !hasEditHelperGuideline {
		addRule(editFileToolGuideline)
	}
	if hasSearchHistoryTool {
		addRule(searchHistoryToolGuideline)
	} else {
		addRule("Keep stdout concise.")
	}

	addRule("A text-only reply ends the current turn immediately: never end a turn on a bare progress/commitment sentence (e.g. \"正在…\", \"接下来…\", \"再核实…\") without a tool call — either call the announced tool in the same reply or give the complete final answer.")

	for _, g := range opts.ExtraGuidelines {
		addRule(g)
	}
	return rules
}

func hasSubagentSpawnTool(tools []model.ToolDef) bool {
	for _, td := range tools {
		if strings.TrimSpace(td.Name) == subagentSpawnToolName {
			return true
		}
	}
	return false
}

func writeSectionHeading(b *strings.Builder, num int, title string) {
	if num > 0 {
		fmt.Fprintf(b, "## %d. %s\n", num, title)
		return
	}
	fmt.Fprintf(b, "## %s\n", title)
}

func writeRuntimeHelpersSection(b *strings.Builder, num int, spec SandboxSpec, helperDecls string) {
	fenceLang := "ts"
	if !isJSTSLanguage(spec.Language) && strings.TrimSpace(spec.Language) != "" {
		fenceLang = strings.ToLower(strings.TrimSpace(spec.Language))
	}
	writeSectionHeading(b, num, "Sandbox Runtime Helpers")
	if isJSTSLanguage(spec.Language) {
		b.WriteString("- Preloaded on globalThis (call directly as await readSpan(...) without redefining or importing):\n")
	} else {
		b.WriteString("- The sandbox preloads these lightweight local helpers (in-sandbox, no host bridge required):\n")
	}
	fmt.Fprintf(b, "```%s\n", fenceLang)
	b.WriteString(helperDecls)
	b.WriteString("\n```\n")
}

func writeHostCapabilitiesSection(b *strings.Builder, num int, decls string) {
	writeSectionHeading(b, num, "Host Capabilities & Anti-Hallucination")
	b.WriteString("- Never guess or invent host/SDK function names, parameter shapes, or return types.\n")
	b.WriteString("- Inspect available schemas or declarations first, and rely strictly on the registered capabilities below:\n")
	b.WriteString("```ts\n")
	b.WriteString(decls)
	b.WriteString("\n```\n")
}

func writeSafetyBoundarySection(b *strings.Builder, num int) {
	writeSectionHeading(b, num, "Safety & Approval Boundary")
	b.WriteString("- Credentials and API secrets remain strictly inside the host process and are never exposed to sandbox code.\n")
	b.WriteString("- Mutating or sensitive host operations may require explicit user approval; never attempt to bypass, work around, or circumvent a denial.\n")
}

func appendStaticSections(b *strings.Builder, sections []string) {
	for _, rawSection := range sections {
		if trimmed := strings.TrimSpace(rawSection); trimmed != "" {
			b.WriteByte('\n')
			b.WriteString(trimmed)
			b.WriteByte('\n')
		}
	}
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
	path, ok := resolveProjectDocPath(cwd, filepath.Join(cwd, name))
	if !ok {
		return
	}
	content, truncated, ok := readBoundedRegularFile(path, maxProjectInstructionBytes)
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

// resolveProjectDocPath vets a project doc (AGENTS.md / CLAUDE.md) before it is
// read into the first user turn. Project docs live in a possibly untrusted repo,
// so a planted AGENTS.md -> ~/.ssh/id_ed25519 must not be able to smuggle host
// secrets into the prompt.
//
// Policy: symlinks that stay inside the workspace are allowed (so the common
// CLAUDE.md -> AGENTS.md arrangement still works), symlinks that resolve outside
// cwd are refused, and the final target must be a regular file.
//
// Threat model: git-representable links only. Hard links are not detectable from
// this layer, and the TOCTOU window between Lstat and Open is accepted; neither
// can be expressed in a committed repo tree.
func resolveProjectDocPath(cwd, path string) (string, bool) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", false
	}
	if info.Mode()&os.ModeSymlink == 0 {
		if !info.Mode().IsRegular() {
			return "", false
		}
		return path, true
	}

	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", false
	}
	resolvedCwd, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(resolvedCwd, resolved)
	if err != nil {
		return "", false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}

	target, err := os.Lstat(resolved)
	if err != nil || !target.Mode().IsRegular() {
		return "", false
	}
	return resolved, true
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
