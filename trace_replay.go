package hyperion

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"hyperion/model"
)

const stepPreludeFileName = "_prelude.ts"

type replayStepTarget struct {
	step      int
	intent    string
	relScript string
	code      string
	toolUseID string
}

// runCodeSourceMatcher pairs code_step events with assistant_message run_code
// payloads, preferring tool IDs and falling back to intent/source order.
type runCodeSourceMatcher struct {
	calls []replayStepTarget
	used  []bool
}

func (m *runCodeSourceMatcher) add(calls []replayStepTarget) {
	for _, call := range calls {
		m.calls = append(m.calls, call)
		m.used = append(m.used, false)
	}
}

func (m *runCodeSourceMatcher) match(target replayStepTarget) (replayStepTarget, bool) {
	match := -1
	if target.toolUseID != "" {
		for i, call := range m.calls {
			if !m.used[i] && call.toolUseID == target.toolUseID {
				match = i
				break
			}
		}
	}
	if match < 0 && strings.TrimSpace(target.intent) != "" {
		for i, call := range m.calls {
			if !m.used[i] && call.intent == target.intent {
				match = i
				break
			}
		}
	}
	if match < 0 {
		for i := range m.calls {
			if !m.used[i] {
				match = i
				break
			}
		}
	}
	if match < 0 {
		return replayStepTarget{}, false
	}
	m.used[match] = true
	return m.calls[match], true
}

// SetPreludeCode stores the runtime prelude source materialized lazily into steps/_prelude.ts
// when step scripts are prepared, making saved steps/*.ts scripts standalone-executable via `bun run`.
func (w *TraceWriter) SetPreludeCode(code string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.preludeCode != code {
		w.preludeCode = code
		w.preludeWritten = false
	}
}

func (w *TraceWriter) ensureStepPreludeLocked() (bool, error) {
	if strings.TrimSpace(w.preludeCode) == "" || !isJSTSLanguage(w.meta.Sandbox.Language) {
		return false, nil
	}
	if w.preludeWritten {
		return true, nil
	}
	preludePath := filepath.Join(w.stepsDir, stepPreludeFileName)
	body := formatStepPreludeFile(w.preludeCode)
	if err := os.WriteFile(preludePath, []byte(body), 0o600); err != nil {
		return false, fmt.Errorf("write step prelude: %w", err)
	}
	w.preludeWritten = true
	return true, nil
}

func formatStepPreludeFile(preludeCode string) string {
	var b strings.Builder
	b.WriteString("// Auto-generated Hyperion runtime prelude for standalone `bun run` replay.\n")
	b.WriteString("if (\n")
	b.WriteString("  !(globalThis as Record<string, unknown>).__hyperionPreludeLoaded &&\n")
	b.WriteString("  typeof (globalThis as Record<string, unknown>).readSpan !== \"function\" &&\n")
	b.WriteString("  typeof (globalThis as Record<string, unknown>).host === \"undefined\"\n")
	b.WriteString(") {\n")
	b.WriteString("  (globalThis as Record<string, unknown>).__hyperionPreludeLoaded = true;\n")
	b.WriteString(preludeCode)
	if !strings.HasSuffix(preludeCode, "\n") {
		b.WriteByte('\n')
	}
	b.WriteString("}\n")
	b.WriteString("export {};\n")
	return b.String()
}

func formatStepScript(turn, step int, intent, code string, includePreludeImport bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "// step: %03d | turn: %d\n// intent: %s\n", step, turn, singleLine(intent))
	if includePreludeImport {
		b.WriteString("import \"./_prelude.ts\";\n")
	}
	b.WriteByte('\n')
	b.WriteString(code)
	if !strings.HasSuffix(code, "\n") {
		b.WriteByte('\n')
	}
	return b.String()
}

// ReplayOptions customizes trace replay execution.
type ReplayOptions struct {
	// WorkDir overrides loaded.Meta.WorkDir when non-empty.
	WorkDir string
	// AllowWrites permits replaying recorded steps into a writable sandbox. Such steps
	// may re-execute destructive side effects (rm -rf, npm uninstall, workspace writes),
	// so replay is refused unless this is set or the replay sandbox itself is read-only,
	// regardless of whether the recorded session was workspace-rw or workspace-ro.
	AllowWrites bool
}

// ReplayTrace loads the saved trace for sessionID under traceRoot and replays
// either a single step (stepNum > 0) or all recorded steps in order (stepNum == 0)
// inside loaded.Meta.WorkDir. Slim traces materialize inline run_code source on demand.
func ReplayTrace(ctx context.Context, sb Sandbox, traceRoot, sessionID string, stepNum int) ([]ExecResult, error) {
	return ReplayTraceWithOptions(ctx, sb, traceRoot, sessionID, stepNum, ReplayOptions{})
}

// ReplayTraceWithOptions loads the saved trace for sessionID under traceRoot and replays
// either a single step (stepNum > 0) or all recorded steps in order (stepNum == 0).
// When opts.WorkDir is non-empty, it overrides loaded.Meta.WorkDir.
func ReplayTraceWithOptions(ctx context.Context, sb Sandbox, traceRoot, sessionID string, stepNum int, opts ReplayOptions) ([]ExecResult, error) {
	if sb == nil {
		return nil, errors.New("hyperion: sandbox is required")
	}
	if stepNum < 0 {
		return nil, fmt.Errorf("hyperion: invalid step number %d (must be >= 0)", stepNum)
	}
	loaded, err := LoadTrace(traceRoot, sessionID)
	if err != nil {
		return nil, err
	}
	sessionDir, stepsDir, tracePath, err := validateTraceSession(traceRoot, sessionID)
	if err != nil {
		return nil, err
	}
	recorded, err := readRecordedCodeSteps(tracePath)
	if err != nil {
		return nil, err
	}
	targets, err := selectReplayTargets(stepsDir, loaded.Meta.SessionID, recorded, stepNum)
	if err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return []ExecResult{}, nil
	}
	// Write protection is a single axis: the replay sandbox decides whether side effects are
	// allowed. The recorded session's filesystem mode only explains the refusal, because a
	// workspace-ro session may have been recorded with a writable sandbox and a workspace-rw
	// session may contain steps that ran under a temporary read-only switch. A filesystem=none
	// sandbox (e.g. QuickJS) has no writable workspace at all, so it is also safe.
	if !opts.AllowWrites && !isReadOnlySpec(sb.Spec()) && !isNoFilesystemSpec(sb.Spec()) {
		recordedFilesystem := "a writable"
		if isReadOnlySpec(loaded.Meta.Sandbox) {
			recordedFilesystem = "a read-only"
		}
		return nil, fmt.Errorf("hyperion: session %s was recorded with %s workspace and the replay sandbox is writable; refusing to replay %d recorded step(s) that may repeat destructive side effects (pass CLI -replay-writes or set SDK ReplayOptions.AllowWrites, or replay with a read-only sandbox)", sessionID, recordedFilesystem, len(targets))
	}

	effectiveWorkDir := cmp.Or(strings.TrimSpace(opts.WorkDir), loaded.Meta.WorkDir)
	fallbackPrelude := BuildRuntimePrelude(sb.Spec(), nil, "").Code
	hasPreludeFile := regularFileExists(filepath.Join(stepsDir, stepPreludeFileName))
	results := make([]ExecResult, 0, len(targets))
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		res, err := executeReplayTarget(ctx, sb, sessionDir, effectiveWorkDir, target, hasPreludeFile, fallbackPrelude)
		if err != nil {
			return results, err
		}
		results = append(results, res)
	}
	return results, nil
}

func executeReplayTarget(
	ctx context.Context,
	sb Sandbox,
	sessionDir, workDir string,
	target replayStepTarget,
	hasPreludeFile bool,
	fallbackPrelude string,
) (ExecResult, error) {
	resolvedScript, hasDiskScript := resolveTraceArtifact(sessionDir, target.relScript)
	if !hasDiskScript && strings.TrimSpace(target.code) == "" {
		if strings.TrimSpace(target.relScript) == "" {
			return ExecResult{}, fmt.Errorf("step %03d has no replayable script or inline code", target.step)
		}
		return ExecResult{}, fmt.Errorf("step %03d script %q not found and trace has no inline code", target.step, target.relScript)
	}

	preludeCode := fallbackPrelude
	request := ExecRequest{
		StepID:      fmt.Sprintf("%03d", target.step),
		Intent:      target.intent,
		WorkDir:     workDir,
		PreludeCode: preludeCode,
	}
	if hasDiskScript {
		request.ScriptPath = resolvedScript
		if hasPreludeFile && scriptImportsStepPrelude(resolvedScript) {
			request.PreludeCode = ""
		}
	} else {
		// Slim traces keep the run_code source in assistant_message and omit the
		// durable steps/*.ts artifact. Sandbox.Exec writes its own short-lived
		// temp script for Code, so replay does not recreate a persistent trace file.
		request.Code = target.code
	}
	res, err := sb.Exec(ctx, request, nil)
	if err != nil {
		return ExecResult{}, err
	}
	if hasDiskScript {
		res.ScriptPath = cmp.Or(res.ScriptPath, resolvedScript)
	}
	return res, nil
}

func selectReplayTargets(stepsDir, sessionID string, recorded []replayStepTarget, stepNum int) ([]replayStepTarget, error) {
	if stepNum == 0 {
		return recorded, nil
	}
	for _, item := range recorded {
		if item.step == stepNum {
			return []replayStepTarget{item}, nil
		}
	}
	matches, err := filepath.Glob(filepath.Join(stepsDir, fmt.Sprintf("%03d_*.ts", stepNum)))
	if err == nil && len(matches) == 1 {
		rel := filepath.ToSlash(filepath.Join("steps", filepath.Base(matches[0])))
		return []replayStepTarget{{step: stepNum, relScript: rel}}, nil
	}
	return nil, fmt.Errorf("step %d not found in session %s", stepNum, sessionID)
}

func readRecordedCodeSteps(tracePath string) ([]replayStepTarget, error) {
	f, err := os.Open(tracePath)
	if err != nil {
		return nil, fmt.Errorf("open trace file: %w", err)
	}
	defer f.Close()

	var recorded []replayStepTarget
	var assistantCalls []replayStepTarget
	var pendingErr error
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, traceScanInitBytes), traceScanMaxBytes)
	for lineNum := 1; scanner.Scan(); lineNum++ {
		raw := bytes.TrimSpace(scanner.Bytes())
		if len(raw) == 0 {
			continue
		}
		if pendingErr != nil {
			return nil, pendingErr
		}
		var (
			targets  []replayStepTarget
			matched  bool
			parseErr error
		)
		var env traceLineEnvelope
		if err := json.Unmarshal(raw, &env); err != nil {
			parseErr = err
		} else {
			switch env.Type {
			case "code_step":
				var target replayStepTarget
				target, matched, parseErr = parseCodeStepLine(raw)
				if matched {
					targets = []replayStepTarget{target}
				}
			case "assistant_message":
				targets, matched, parseErr = parseAssistantRunCodeLine(raw)
			}
		}
		if parseErr != nil {
			// A complete assistant_message with an invalid run_code payload is a
			// replay error, even when it happens to be the final line. JSON syntax
			// errors retain the existing truncated-tail tolerance below.
			if env.Type == "assistant_message" && strings.HasPrefix(parseErr.Error(), "run_code tool call ") {
				return nil, fmt.Errorf("parse trace line %d: %w", lineNum, parseErr)
			}
			pendingErr = fmt.Errorf("parse trace line %d: %w", lineNum, parseErr)
			continue
		}
		if env.Type == "code_step" && matched {
			recorded = append(recorded, targets...)
		}
		if env.Type == "assistant_message" && matched {
			assistantCalls = append(assistantCalls, targets...)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan trace file: %w", err)
	}
	return materializeReplayTargets(recorded, assistantCalls), nil
}

func parseCodeStepLine(raw []byte) (replayStepTarget, bool, error) {
	var env traceLineEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return replayStepTarget{}, false, err
	}
	if env.Type != "code_step" {
		return replayStepTarget{}, false, nil
	}
	var ev codeStepEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return replayStepTarget{}, false, err
	}
	return replayStepTarget{
		step:      ev.Step,
		intent:    ev.Intent,
		relScript: ev.Script,
		toolUseID: strings.TrimSpace(ev.ToolUseID),
	}, true, nil
}

// parseAssistantRunCodeLine extracts run_code calls from an assistant message.
// Slim traces omit code_step and keep this message as the replay source of truth.
func parseAssistantRunCodeLine(raw []byte) ([]replayStepTarget, bool, error) {
	var ev assistantMessageEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return nil, false, err
	}
	var calls []replayStepTarget
	for _, block := range ev.Message.Blocks {
		if block.Kind != model.BlockToolCall || block.Name != runCodeToolName {
			continue
		}
		var args runCodeArgs
		if len(bytes.TrimSpace(block.Input)) == 0 {
			return nil, false, fmt.Errorf("run_code tool call %q has empty input", firstNonEmpty(block.ID, block.ToolUseID))
		}
		if err := json.Unmarshal(block.Input, &args); err != nil {
			return nil, false, fmt.Errorf("run_code tool call %q has invalid arguments: %w", firstNonEmpty(block.ID, block.ToolUseID), err)
		}
		if strings.TrimSpace(args.Code) == "" {
			return nil, false, fmt.Errorf("run_code tool call %q has empty code", firstNonEmpty(block.ID, block.ToolUseID))
		}
		calls = append(calls, replayStepTarget{
			intent:    args.Intent,
			code:      args.Code,
			toolUseID: firstNonEmpty(block.ID, block.ToolUseID),
		})
	}
	return calls, len(calls) > 0, nil
}

func materializeReplayTargets(recorded, assistantCalls []replayStepTarget) []replayStepTarget {
	if len(recorded) == 0 {
		return nil
	}
	matcher := runCodeSourceMatcher{calls: assistantCalls, used: make([]bool, len(assistantCalls))}
	for i := range recorded {
		if recorded[i].step <= 0 {
			recorded[i].step = i + 1
		}
		call, ok := matcher.match(recorded[i])
		if !ok {
			continue
		}
		if strings.TrimSpace(recorded[i].intent) == "" {
			recorded[i].intent = call.intent
		}
		if recorded[i].toolUseID == "" {
			recorded[i].toolUseID = call.toolUseID
		}
		if strings.TrimSpace(recorded[i].code) == "" {
			recorded[i].code = call.code
		}
	}
	return recorded
}

func regularFileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

func scriptImportsStepPrelude(scriptPath string) bool {
	head, _, ok := readBoundedRegularFile(scriptPath, 1024)
	return ok && strings.Contains(head, `"./_prelude.ts"`)
}
