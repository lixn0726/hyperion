// tool_exec.go dispatches model tool batches while preserving the 1:1 tool_call <-> tool_result protocol invariant:
//   - executeToolBatch: runs steering/ctx checks, dispatches ToolCallInterceptor middleware, and forward-completes 1:1 tool_results.
//   - executeRunCodeCall: short-lived sandbox execution, per-step HostBridge token lifecycle, and step artifact registration.
//   - executeEditFileCall / executeSearchHistoryCall / extension tools: workspace-confined edits, archived history search, and custom extensions.
package hyperion

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"hyperion/internal/scrub"
	"hyperion/model"
)

const (
	defaultExecTimeoutSecs = 120
	maxExecTimeoutSecs     = 600
	runCodeToolName        = "run_code"
)

type runCodeArgs struct {
	Intent     string `json:"intent"`
	Code       string `json:"code"`
	TimeoutSec int    `json:"timeout_sec,omitempty"`
}

// RunCodeToolDef returns the static schema definition for the sandbox code execution tool.
// Requiring intent preserves "why + what" auditability in step headers and trace.jsonl even without model CoT.
func RunCodeToolDef() model.ToolDef {
	return model.ToolDef{
		Name: runCodeToolName,
		Description: "Execute a self-contained code step in the sandbox: orchestration, computation, " +
			"running checks, host SDK calls, and MCP tools. " +
			"Do not create or rewrite workspace files here; use `edit_file`, which carries file text verbatim with no escaping.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"intent": map[string]any{
					"type":        "string",
					"minLength":   2,
					"description": "Sharp one-sentence statement of why this step runs and what it expects to observe or change.",
				},
				"code": map[string]any{
					"type":        "string",
					"description": "Self-contained source code to execute in the sandbox.",
				},
				"timeout_sec": map[string]any{
					"type":        "integer",
					"description": "Optional execution timeout in seconds (1-600; default 120). Pass 180-600 for heavy builds or test suites instead of backgrounding commands.",
				},
			},
			"required": []string{"intent", "code"},
		},
	}
}

func (s *Session) executeToolBatch(
	ctx context.Context,
	turn int,
	calls []model.Block,
	turnSteps *int,
	onEvent func(Event),
) ([]model.Block, error) {
	results := make([]model.Block, 0, len(calls))
	for i, call := range calls {
		if err := ctx.Err(); err != nil {
			for _, rem := range calls[i:] {
				results = append(results, toolErrBlock(rem.ID, formatAbortedToolMsg(rem.Name, err)))
			}
			return results, err
		}
		if s.queue.hasSteering() {
			// Peek without draining so runInnerLoop appends steering user messages after tool_results.
			for _, rem := range calls[i:] {
				results = append(results, toolErrBlock(rem.ID, formatSkippedForSteeringMsg(rem.Name)))
			}
			return results, nil
		}

		*turnSteps++
		blk, err := s.executeInterceptedToolCall(ctx, turn, call, onEvent)
		if err != nil {
			for _, rem := range calls[i:] {
				results = append(results, toolErrBlock(rem.ID, formatAbortedToolMsg(rem.Name, err)))
			}
			return results, err
		}
		results = append(results, blk)
	}
	return results, nil
}

func (s *Session) executeInterceptedToolCall(
	ctx context.Context,
	turn int,
	call model.Block,
	onEvent func(Event),
) (finalBlk model.Block, execErr error) {
	origID := call.ID
	toolName := call.Name
	workingCall := cloneBlock(call)
	candidateStep := s.StepCount() + 1
	startedAt := s.now()
	turnID := formatTurnID(turn)
	toolIntent := extractToolIntent(call.Input)

	s.emitEvent(onEvent, Event{
		Kind:       EventToolStart,
		Turn:       turn,
		TurnID:     turnID,
		Step:       candidateStep,
		ToolCallID: origID,
		ToolName:   toolName,
		Intent:     scrub.ScrubText(toolIntent),
		ToolInput:  scrubToolInputJSON(call.Input),
	})

	observedStep := candidateStep
	defer func() {
		durationMS := max(int64(0), s.now().Sub(startedAt).Milliseconds())
		var (
			toolOutput string
			toolError  bool
		)
		if execErr != nil {
			toolOutput = scrub.ScrubText(formatAbortedToolMsg(toolName, execErr))
			toolError = true
		} else {
			toolOutput = finalBlk.Text
			toolError = finalBlk.IsError
		}
		s.emitEvent(onEvent, Event{
			Kind:       EventToolEnd,
			Turn:       turn,
			TurnID:     turnID,
			Step:       observedStep,
			ToolCallID: origID,
			ToolName:   toolName,
			ToolOutput: toolOutput,
			ToolError:  toolError,
			DurationMS: durationMS,
		})
	}()

	shortCircuit, hookErr := s.extensions.BeforeToolCall(ctx, turn, candidateStep, &workingCall)
	workingCall.ID = origID
	if hookErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return model.Block{}, ctxErr
		}
		errResult := toolErrBlock(origID, scrub.ScrubText(hookErr.Error()))
		s.extensions.AfterToolCall(ctx, turn, candidateStep, workingCall, &errResult)
		return normalizeToolResultBlock(origID, errResult), nil
	}
	if shortCircuit != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return model.Block{}, ctxErr
		}
		shortResult := normalizeToolResultBlock(origID, *shortCircuit)
		s.extensions.AfterToolCall(ctx, turn, candidateStep, workingCall, &shortResult)
		return normalizeToolResultBlock(origID, shortResult), nil
	}

	blk, err := s.executeToolCall(ctx, turn, workingCall, onEvent)
	if err != nil {
		observedStep = max(candidateStep, s.StepCount())
		return model.Block{}, err
	}
	observedStep = max(candidateStep, s.StepCount())
	blk = normalizeToolResultBlock(origID, blk)
	s.extensions.AfterToolCall(ctx, turn, observedStep, workingCall, &blk)
	return normalizeToolResultBlock(origID, blk), nil
}

func (s *Session) executeToolCall(ctx context.Context, turn int, call model.Block, onEvent func(Event)) (model.Block, error) {
	switch call.Name {
	case runCodeToolName:
		return s.executeRunCodeCall(ctx, turn, call, onEvent)
	case editFileToolName:
		// Preserve the read-only and no-filesystem guards before requiring intent.
		if s.isReadOnly() || isNoFilesystemSpec(s.effectiveSpec()) {
			return s.executeEditFileCall(ctx, turn, call, onEvent)
		}
		if _, err := validateToolIntent(call.Input); err != nil {
			return toolErrBlock(call.ID, err.Error()), nil
		}
		call.Input = stripToolIntent(call.Input)
		return s.executeEditFileCall(ctx, turn, call, onEvent)
	case searchHistoryToolName:
		if _, err := validateToolIntent(call.Input); err != nil {
			return toolErrBlock(call.ID, err.Error()), nil
		}
		call.Input = stripToolIntent(call.Input)
		return s.executeSearchHistoryCall(ctx, call)
	default:
		return s.executeExtensionOrUnknownTool(ctx, call)
	}
}

func (s *Session) executeExtensionOrUnknownTool(ctx context.Context, call model.Block) (model.Block, error) {
	if s.extensions != nil {
		if extensionHasTool(s.extensions, call.Name) && !s.isIntentExemptTool(call.Name) {
			if _, err := validateToolIntent(call.Input); err != nil {
				return toolErrBlock(call.ID, err.Error()), nil
			}
			call.Input = stripToolIntent(call.Input)
		}
		blk, matched, err := s.extensions.ExecuteTool(ctx, call)
		if matched {
			return s.finalizeExtensionToolResult(ctx, call.ID, blk, err)
		}
	}
	toolNames := availableToolNames(s.activeTools())
	return toolErrBlock(call.ID, fmt.Sprintf("unknown tool %q; available tools: %s", call.Name, strings.Join(toolNames, ", "))), nil
}

func (s *Session) finalizeExtensionToolResult(ctx context.Context, toolUseID string, blk model.Block, err error) (model.Block, error) {
	s.incrementStep()
	if err == nil {
		return normalizeToolResultBlock(toolUseID, blk), nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return model.Block{}, ctxErr
	}
	return toolErrBlock(toolUseID, scrub.ScrubText(err.Error())), nil
}

func (s *Session) executeRunCodeCall(ctx context.Context, turn int, call model.Block, onEvent func(Event)) (model.Block, error) {
	var args runCodeArgs
	if err := json.Unmarshal(call.Input, &args); err != nil {
		return toolErrBlock(call.ID, fmt.Sprintf("invalid %s JSON arguments: %v", runCodeToolName, err)), nil
	}
	if err := validateIntentValue(args.Intent); err != nil {
		return toolErrBlock(call.ID, err.Error()), nil
	}
	if strings.TrimSpace(args.Code) == "" {
		return toolErrBlock(call.ID, "missing required argument: code"), nil
	}

	step := s.incrementStep()
	if s.SafetyMode() == SafetyModeRequest {
		if authErr := s.authorizeRequestAction(ctx, turn, step, call.ID, "sandbox.run_code", call.Input, onEvent); authErr != nil {
			if ctx.Err() != nil {
				return model.Block{}, ctx.Err()
			}
			return toolErrBlock(call.ID, scrub.ScrubText(authErr.Error())), nil
		}
	}
	timeout := resolveStepTimeout(args.TimeoutSec)

	// The sandbox owns the short-lived execution script. Trace storage keeps the
	// source in assistant_message and only materializes large output sidecars.
	relScript := ""
	threshold := defaultStepOutputFileThresholdBytes
	if s.contextMgr != nil {
		if configured := s.contextMgr.stepOutputPersistThreshold(); configured > 0 && configured < threshold {
			threshold = configured
		}
	}

	turnID := formatTurnID(turn)
	s.emitEvent(onEvent, Event{
		Kind:       EventStepStart,
		Turn:       turn,
		TurnID:     turnID,
		Step:       step,
		ToolCallID: call.ID,
		Intent:     args.Intent,
		Code:       args.Code,
		ScriptPath: "",
	})

	// Pass PreludeCode even when HostBridge is nil so local runtime helpers like readSpan stay available.
	execReq := ExecRequest{
		StepID:      fmt.Sprintf("%03d", step),
		Intent:      args.Intent,
		Code:        args.Code,
		WorkDir:     s.cfg.WorkDir,
		ScriptPath:  "",
		PreludeCode: s.prelude.Code,
		Timeout:     timeout,
	}
	if s.bridge != nil {
		token, revoke := s.bridge.IssueStepToken(turn, step)
		unbind := s.bindBridgeStepCallbacks(turn, step, call.ID, onEvent)
		defer unbind()
		defer revoke()
		execReq.BridgeAddr = s.bridge.Addr()
		execReq.BridgeAuth = token
	}

	var beforeSnap workspaceSnapshot
	if !s.isReadOnly() && !isNoFilesystemSpec(s.effectiveSpec()) {
		beforeSnap = captureWorkspaceSnapshot(ctx, s.cfg.WorkDir)
	}

	res, err := s.sandbox.Exec(ctx, execReq, func(ch StreamChunk) {
		s.emitEvent(onEvent, Event{
			Kind:       EventStepChunk,
			Turn:       turn,
			TurnID:     turnID,
			Step:       step,
			ToolCallID: call.ID,
			Stream:     ch.Stream,
			Text:       ch.Text,
		})
	})
	if err != nil {
		if ctx.Err() != nil {
			return model.Block{}, ctx.Err()
		}
		return toolErrBlock(call.ID, fmt.Sprintf("sandbox execution failed: %s", scrub.ScrubText(err.Error()))), nil
	}
	if beforeSnap != nil {
		res.ChangedFiles = diffWorkspaceSnapshots(beforeSnap, captureWorkspaceSnapshot(ctx, s.cfg.WorkDir))
	}
	scrubbedOut := scrub.ScrubText(res.Stdout)
	scrubbedErr := scrub.ScrubText(res.Stderr)
	outPath := ""
	if shouldPersistStepOutput(scrubbedOut, scrubbedErr, res.Truncated, threshold) {
		outPath = plannedStepOutputPath(s.TraceDir(), step, args.Intent)
	}
	_ = s.trace.RecordCallStepResult(call.ID, turn, step, args.Intent, relScript, outPath, res)
	persistedOutPath := ""
	if outPath != "" {
		persistedOutPath = outPath
	}
	if persistedOutPath != "" && s.contextMgr != nil {
		relOut := filepath.ToSlash(filepath.Join("steps", filepath.Base(persistedOutPath)))
		outputBytes := len(scrubbedOut) + len(scrubbedErr)
		s.contextMgr.RegisterToolArtifact(call.ID, ArchivedOutputRef{
			OutFile:   relOut,
			ByteCount: outputBytes,
		})
	}

	resCopy := res
	s.emitEvent(onEvent, Event{
		Kind:       EventStepEnd,
		Turn:       turn,
		TurnID:     turnID,
		Step:       step,
		ToolCallID: call.ID,
		Intent:     args.Intent,
		ScriptPath: "",
		Result:     &resCopy,
	})

	return model.Block{
		Kind:      model.BlockToolResult,
		ToolUseID: call.ID,
		Text:      FormatToolResult(res, persistedOutPath),
		IsError:   res.ExitCode != 0 || res.TimedOut,
	}, nil
}

func (s *Session) executeEditFileCall(ctx context.Context, turn int, call model.Block, onEvent func(Event)) (model.Block, error) {
	if s.isReadOnly() {
		return toolErrBlock(call.ID, "edit_file is disabled in read-only session mode"), nil
	}
	if isNoFilesystemSpec(s.effectiveSpec()) {
		return toolErrBlock(call.ID, "edit_file is disabled in isolated sandbox without local filesystem"), nil
	}
	var args editFileArgs
	if err := json.Unmarshal(call.Input, &args); err != nil {
		return toolErrBlock(call.ID, fmt.Sprintf("invalid %s JSON arguments: %v", editFileToolName, err)), nil
	}
	if strings.TrimSpace(args.Path) == "" {
		return toolErrBlock(call.ID, "missing required argument: path"), nil
	}
	if len(args.Edits) == 0 {
		return toolErrBlock(call.ID, "missing required argument: edits"), nil
	}

	step := s.incrementStep()

	var (
		applied AppliedFileEdit
		execErr error
	)
	if s.bridge != nil {
		unbind := s.bindBridgeStepCallbacks(turn, step, call.ID, onEvent)
		defer unbind()
		rawResult, authErr := s.bridge.RunAuthorizedTool(ctx, turn, step, "workspace.edit_file", RiskMutating, call.Input, func(context.Context) (any, error) {
			return ApplyAtomicFileEdits(s.cfg.WorkDir, args.Path, args.Edits)
		})
		execErr = authErr
		if authErr == nil {
			applied, _ = rawResult.(AppliedFileEdit)
		}
	} else if s.SafetyMode() == SafetyModeRequest {
		if authErr := s.authorizeRequestAction(ctx, turn, step, call.ID, "workspace.edit_file", call.Input, onEvent); authErr != nil {
			execErr = authErr
		} else {
			applied, execErr = ApplyAtomicFileEdits(s.cfg.WorkDir, args.Path, args.Edits)
		}
	} else {
		applied, execErr = ApplyAtomicFileEdits(s.cfg.WorkDir, args.Path, args.Edits)
	}

	if execErr != nil {
		if ctx.Err() != nil {
			return model.Block{}, ctx.Err()
		}
		return toolErrBlock(call.ID, scrub.ScrubText(execErr.Error())), nil
	}

	_ = s.trace.RecordFileEdit(FileEditRecord{
		Turn:         turn,
		Step:         step,
		ToolUseID:    call.ID,
		Path:         applied.RelPath,
		EditsApplied: applied.EditsApplied,
		BytesWritten: applied.BytesWritten,
	})

	return model.Block{
		Kind:      model.BlockToolResult,
		ToolUseID: call.ID,
		Text:      scrub.ScrubText(formatAppliedEditResult(applied)),
		IsError:   false,
	}, nil
}

func (s *Session) executeSearchHistoryCall(ctx context.Context, call model.Block) (model.Block, error) {
	args, err := parseSearchHistoryArgs(call.Input)
	if err != nil {
		return toolErrBlock(call.ID, err.Error()), nil
	}

	s.incrementStep()
	var input HistorySearchInput
	if s.contextMgr != nil {
		input = s.contextMgr.BuildHistorySearchInput(
			args.Query,
			args.Limit,
			s.TraceFile(),
			s.TraceDir(),
			s.snapshotMessages(),
			s.snapshotArchivedMessages(),
		)
	} else {
		input = HistorySearchInput{
			Query:     args.Query,
			Limit:     args.Limit,
			TraceFile: s.TraceFile(),
			TraceDir:  s.TraceDir(),
		}
	}
	input.Ref, input.ContextSeqs, input.StartLine, input.EndLine = args.Ref, args.ContextSeqs, args.StartLine, args.EndLine
	input.SessionScope = args.SessionScope
	input.TargetSessionID = args.SessionID
	input.ListWorkspaceSessions = args.ListWorkspaceSessions
	input.EventType = args.EventType
	input.PathGlob = args.PathGlob
	input.TurnRange = args.TurnRange
	input.WorkspaceTraceRoot = s.cfg.TraceDir
	input.WorkspaceDir = s.cfg.WorkDir
	input.CurrentSessionID = s.cfg.SessionID

	hits, err := SearchSessionHistory(input)
	if err != nil {
		if ctx.Err() != nil {
			return model.Block{}, ctx.Err()
		}
		return toolErrBlock(call.ID, scrub.ScrubText(err.Error())), nil
	}
	label := args.Query
	if strings.TrimSpace(label) == "" {
		label = args.Ref
	}
	if args.ListWorkspaceSessions {
		label = "workspace sessions"
	}
	if strings.TrimSpace(label) == "" {
		label = "filtered history"
	}
	return model.Block{
		Kind:      model.BlockToolResult,
		ToolUseID: call.ID,
		Text:      FormatHistorySearchResults(label, hits),
		IsError:   false,
	}, nil
}

func availableToolNames(defs []model.ToolDef) []string {
	names := make([]string, 0, len(defs))
	for _, def := range defs {
		if strings.TrimSpace(def.Name) != "" {
			names = append(names, def.Name)
		}
	}
	return names
}

func (s *Session) bindBridgeStepCallbacks(turn, step int, toolCallID string, onEvent func(Event)) func() {
	if s.bridge == nil {
		return func() {}
	}
	turnID := formatTurnID(turn)
	s.bridge.SetOnCall(func(rec HostCallRecord) {
		_ = s.trace.RecordHostCall(rec)
		recCopy := rec
		s.emitEvent(onEvent, Event{
			Kind:       EventHostCall,
			Turn:       turn,
			TurnID:     turnID,
			Step:       step,
			ToolCallID: toolCallID,
			HostCall:   &recCopy,
		})
	})
	return func() {
		s.bridge.SetOnCall(nil)
	}
}

func scrubToolInputJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	scrubbed := []byte(scrub.ScrubText(string(raw)))
	if json.Valid(scrubbed) {
		return scrubbed
	}
	encoded, err := json.Marshal(string(scrubbed))
	if err != nil {
		return nil
	}
	return encoded
}

func formatAppliedEditResult(applied AppliedFileEdit) string {
	var b strings.Builder
	if applied.Created {
		fmt.Fprintf(&b, "path: %s\ncreated: true\nbytes_written: %d", applied.RelPath, applied.BytesWritten)
		if applied.CreatedParentDir != "" {
			fmt.Fprintf(&b, "\n(created new directory %s)", applied.CreatedParentDir)
		}
	} else {
		fmt.Fprintf(&b, "path: %s\nedits_applied: %d\nbytes_written: %d", applied.RelPath, applied.EditsApplied, applied.BytesWritten)
	}
	if strings.TrimSpace(applied.Diff) != "" {
		b.WriteString("\n\n")
		b.WriteString(strings.TrimRight(applied.Diff, "\n"))
	}
	return b.String()
}

func resolveStepTimeout(secs int) time.Duration {
	if secs <= 0 {
		return defaultExecTimeoutSecs * time.Second
	}
	if secs > maxExecTimeoutSecs {
		secs = maxExecTimeoutSecs
	}
	return time.Duration(secs) * time.Second
}

func extractToolCalls(msg model.Message) []model.Block {
	var calls []model.Block
	for _, blk := range msg.Blocks {
		if blk.Kind == model.BlockToolCall {
			calls = append(calls, blk)
		}
	}
	return calls
}

func isTruncatedStopReason(reason string) bool {
	return reason == "max_tokens" || reason == "length"
}

func truncatedToolCallResults(calls []model.Block) []model.Block {
	results := make([]model.Block, 0, len(calls))
	for _, call := range calls {
		name := call.Name
		if name == "" {
			name = runCodeToolName
		}
		results = append(results, toolErrBlock(call.ID, fmt.Sprintf(
			"tool call %q was not executed: model output hit max_tokens so arguments may be truncated; re-issue a shorter, self-contained step",
			name,
		)))
	}
	return results
}

func formatAbortedToolMsg(name string, err error) string {
	if name == "" {
		name = runCodeToolName
	}
	return fmt.Sprintf("tool call %q aborted before completion: %v", name, err)
}

func formatSkippedForSteeringMsg(name string) string {
	if name == "" {
		name = runCodeToolName
	}
	return fmt.Sprintf("tool call %q skipped due to queued user steering message", name)
}

func normalizeToolResultBlock(toolUseID string, blk model.Block) model.Block {
	blk.Kind = model.BlockToolResult
	blk.ToolUseID = toolUseID
	blk.Text = scrub.ScrubText(blk.Text)
	return blk
}

func (s *Session) authorizeRequestAction(
	ctx context.Context,
	turn, step int,
	toolCallID, capability string,
	rawArgs json.RawMessage,
	onEvent func(Event),
) error {
	s.metaMu.RLock()
	bridge := s.bridge
	approver := s.cfg.Approver
	s.metaMu.RUnlock()

	if bridge != nil {
		unbind := s.bindBridgeStepCallbacks(turn, step, toolCallID, onEvent)
		defer unbind()
		_, err := bridge.RunAuthorizedTool(ctx, turn, step, capability, RiskMutating, rawArgs, func(context.Context) (any, error) {
			return map[string]any{"authorized": true}, nil
		})
		return err
	}
	if approver == nil {
		return fmt.Errorf("tool %s denied: no approver configured", capability)
	}
	allowed, reason := approver(ctx, ApprovalRequest{
		Turn:       turn,
		Step:       step,
		Capability: capability,
		Risk:       RiskMutating,
		Args:       rawArgs,
	})
	if allowed {
		return nil
	}
	if strings.TrimSpace(reason) == "" {
		reason = "denied"
	}
	return fmt.Errorf("tool %s denied: %s", capability, scrub.ScrubText(reason))
}

func toolErrBlock(toolUseID, msg string) model.Block {
	return model.Block{
		Kind:      model.BlockToolResult,
		ToolUseID: toolUseID,
		Text:      msg,
		IsError:   true,
	}
}
