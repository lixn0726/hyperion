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
)

const stepPreludeFileName = "_prelude.ts"

type replayStepTarget struct {
	step      int
	intent    string
	relScript string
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
// either a single step script (stepNum > 0) or all recorded code_step scripts in order
// (stepNum == 0) inside loaded.Meta.WorkDir.
func ReplayTrace(ctx context.Context, sb Sandbox, traceRoot, sessionID string, stepNum int) ([]ExecResult, error) {
	return ReplayTraceWithOptions(ctx, sb, traceRoot, sessionID, stepNum, ReplayOptions{})
}

// ReplayTraceWithOptions loads the saved trace for sessionID under traceRoot and replays
// either a single step script (stepNum > 0) or all recorded code_step scripts in order
// (stepNum == 0). When opts.WorkDir is non-empty, it overrides loaded.Meta.WorkDir.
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
	resolvedScript, ok := resolveTraceArtifact(sessionDir, target.relScript)
	if !ok {
		return ExecResult{}, fmt.Errorf("step %03d script %q not found in session trace", target.step, target.relScript)
	}
	preludeCode := fallbackPrelude
	if hasPreludeFile && scriptImportsStepPrelude(resolvedScript) {
		preludeCode = ""
	}
	res, err := sb.Exec(ctx, ExecRequest{
		StepID:      fmt.Sprintf("%03d", target.step),
		Intent:      target.intent,
		WorkDir:     workDir,
		ScriptPath:  resolvedScript,
		PreludeCode: preludeCode,
	}, nil)
	if err != nil {
		return ExecResult{}, err
	}
	res.ScriptPath = cmp.Or(res.ScriptPath, resolvedScript)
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
		target, matched, parseErr := parseCodeStepLine(raw)
		if parseErr != nil {
			pendingErr = fmt.Errorf("parse trace line %d: %w", lineNum, parseErr)
			continue
		}
		if matched {
			recorded = append(recorded, target)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan trace file: %w", err)
	}
	return recorded, nil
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
	if strings.TrimSpace(ev.Script) == "" {
		return replayStepTarget{}, false, nil
	}
	return replayStepTarget{step: ev.Step, intent: ev.Intent, relScript: ev.Script}, true, nil
}

func regularFileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

func scriptImportsStepPrelude(scriptPath string) bool {
	head, _, ok := readBoundedRegularFile(scriptPath, 1024)
	return ok && strings.Contains(head, `"./_prelude.ts"`)
}
