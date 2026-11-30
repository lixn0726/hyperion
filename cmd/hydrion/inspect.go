package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"hydrion"
	"hydrion/model"
	"hydrion/sdk"
)

// printSessionInspection resolves a saved session (ID, unique prefix, or "latest")
// from traceDir and writes its summary, prompt snapshot, and event timeline to w.
func printSessionInspection(w io.Writer, traceDir, sessionQuery string, showFullMessages bool) error {
	loc, err := resolveInspectSessionLocation(traceDir, "", sessionQuery)
	if err != nil {
		return err
	}

	insp, err := hydrion.InspectTrace(loc.TraceRoot, loc.SessionID)
	if err != nil {
		return err
	}

	renderSessionSummary(w, insp)
	renderPromptSection(w, insp.Prompt)
	renderTimeline(w, insp.Events, showFullMessages)
	return nil
}

// printCurrentPrompt prints the active session's static prompt snapshot and
// effective environment block (including extension-contributed sections) for /prompt.
func printCurrentPrompt(w io.Writer, sess *hydrion.Session) {
	if w == nil || sess == nil {
		return
	}
	snap := sess.PromptSnapshot()
	renderPromptSection(w, &snap)
	fmt.Fprintln(w, "--- Session Env Block ---")
	fmt.Fprintln(w, hydrion.ScrubText(sess.EffectiveSessionEnv()))
}

func resolveInspectSessionLocation(traceDir, preferredWorkDir, sessionQuery string) (hydrion.TracedSessionLocation, error) {
	dir := strings.TrimSpace(traceDir)
	if dir == "" {
		return hydrion.TracedSessionLocation{}, errors.New("trace directory is required to inspect a session")
	}

	query := strings.TrimSpace(sessionQuery)
	if query == "" {
		return hydrion.TracedSessionLocation{}, errors.New("session query is required (pass a session ID, unique prefix, or \"latest\")")
	}
	return sdk.NewSessionManager(dir).Find(preferredWorkDir, query, strings.TrimSpace(preferredWorkDir) == "")
}

func renderSessionSummary(w io.Writer, insp *hydrion.SessionInspection) {
	fmt.Fprintln(w, "=== Session Summary ===")
	fmt.Fprintf(w, "SESSION_ID: %s\n", firstNonEmpty(insp.Meta.SessionID, "-"))
	fmt.Fprintf(w, "PROVIDER:   %s\n", firstNonEmpty(insp.Meta.Provider, "-"))
	fmt.Fprintf(w, "MODEL:      %s\n", firstNonEmpty(insp.Meta.Model, "-"))
	fmt.Fprintf(w, "WORK_DIR:   %s\n", firstNonEmpty(insp.Meta.WorkDir, "-"))
	if insp.Meta.GitHead != "" {
		fmt.Fprintf(w, "GIT_HEAD:   %s\n", hydrion.ScrubText(insp.Meta.GitHead))
	}
	fmt.Fprintf(w, "TRACE_DIR:  %s\n", firstNonEmpty(insp.TraceDir, "-"))
	fmt.Fprintf(w, "SANDBOX:    %s\n", formatSandboxSummary(insp.Meta.Sandbox))
	if insp.Version > 0 {
		fmt.Fprintf(w, "VERSION:    v%d\n", insp.Version)
	}
	if insp.Meta.ReasoningEffort != "" {
		fmt.Fprintf(w, "REASONING:  %s\n", hydrion.ScrubText(insp.Meta.ReasoningEffort))
	}
}

func formatSandboxSummary(spec hydrion.SandboxSpec) string {
	name := strings.TrimSpace(spec.Name)
	runtimeDesc := strings.TrimSpace(spec.RuntimeInfo)
	switch {
	case name != "" && runtimeDesc != "":
		return fmt.Sprintf("%s (%s)", name, runtimeDesc)
	case name != "":
		return name
	case runtimeDesc != "":
		return runtimeDesc
	default:
		return "-"
	}
}

func renderPromptSection(w io.Writer, snap *hydrion.PromptSnapshot) {
	fmt.Fprintln(w, "\n=== Prompt Snapshot ===")
	if snap == nil {
		fmt.Fprintln(w, "(unavailable: legacy trace has no prompt.json)")
		return
	}

	fmt.Fprintln(w, "--- SystemPrompt ---")
	if strings.TrimSpace(snap.SystemPrompt) == "" {
		fmt.Fprintln(w, "(empty)")
	} else {
		writeBlockText(w, hydrion.ScrubText(snap.SystemPrompt))
	}

	fmt.Fprintf(w, "--- Tools (%d) ---\n", len(snap.Tools))
	for _, tool := range snap.Tools {
		fmt.Fprintf(w, "- %s: %s\n", tool.Name, hydrion.ScrubText(tool.Description))
		if len(tool.Parameters) > 0 {
			if raw, err := json.Marshal(tool.Parameters); err == nil {
				fmt.Fprintf(w, "  parameters: %s\n", hydrion.ScrubText(string(raw)))
			}
		}
	}

	if strings.TrimSpace(snap.RuntimeDecls) != "" {
		fmt.Fprintln(w, "--- RuntimeDecls ---")
		writeBlockText(w, hydrion.ScrubText(snap.RuntimeDecls))
	}

	fmt.Fprintln(w, "--- SDKDecls ---")
	if strings.TrimSpace(snap.SDKDecls) == "" {
		fmt.Fprintln(w, "(none)")
	} else {
		writeBlockText(w, hydrion.ScrubText(snap.SDKDecls))
	}
}

func renderTimeline(w io.Writer, events []hydrion.InspectedEvent, showFullMessages bool) {
	fmt.Fprintf(w, "\n=== Timeline (%d events) ===\n", len(events))
	for _, ev := range events {
		renderInspectedEvent(w, ev, showFullMessages)
	}
}

func seqPrefix(seq int) string {
	if seq > 0 {
		return fmt.Sprintf("[seq #%d] ", seq)
	}
	return ""
}

func renderInspectedEvent(w io.Writer, ev hydrion.InspectedEvent, showFullMessages bool) {
	switch ev.Type {
	case "session_start":
		fmt.Fprintf(w, "[session_start] ts=%s\n", firstNonEmpty(ev.TS, "-"))
	case "user_message":
		fmt.Fprintf(w, "%s[turn %d] user_message ts=%s\n", seqPrefix(ev.Seq), ev.Turn, firstNonEmpty(ev.TS, "-"))
		writeIndentedText(w, "  ", hydrion.ScrubText(ev.Text))
		if showFullMessages && ev.WireText != "" && ev.WireText != ev.Text {
			fmt.Fprintln(w, "  wire_text:")
			writeIndentedText(w, "    ", hydrion.ScrubText(ev.WireText))
		}
	case "llm_call":
		renderLLMCallEvent(w, ev, showFullMessages)
	case "assistant_message":
		fmt.Fprintf(w, "%s[turn %d] assistant_message ts=%s", seqPrefix(ev.Seq), ev.Turn, firstNonEmpty(ev.TS, "-"))
		if ev.Model != "" {
			fmt.Fprintf(w, " model=%s", hydrion.ScrubText(ev.Model))
		}
		if ev.ReasoningEffort != "" {
			fmt.Fprintf(w, " reasoning=%s", hydrion.ScrubText(ev.ReasoningEffort))
		}
		fmt.Fprintln(w)
		if ev.Message != nil {
			renderMessageBlocks(w, "  ", ev.Message.Blocks)
		}
	case "code_step":
		renderCodeStepEvent(w, ev)
	case "file_edit":
		renderFileEditEvent(w, ev)
	case "host_call":
		renderHostCallEvent(w, ev)
	case "tool_results":
		fmt.Fprintf(w, "%s[turn %d] tool_results (%d)\n", seqPrefix(ev.Seq), ev.Turn, len(ev.Blocks))
		renderMessageBlocks(w, "  ", ev.Blocks)
	case "compaction":
		renderCompactionEvent(w, ev)
	case "compartment":
		renderCompartmentEvent(w, ev, showFullMessages)
	case "model_change":
		renderModelChangeEvent(w, ev)
	case "turn_summary":
		renderTurnSummaryEvent(w, ev)
	default:
		fmt.Fprintf(w, "[%s] ts=%s\n", ev.Type, firstNonEmpty(ev.TS, "-"))
	}
}

func renderCompactionEvent(w io.Writer, ev hydrion.InspectedEvent) {
	if ev.Compaction == nil {
		fmt.Fprintf(w, "%s[turn %d] compaction ts=%s\n", seqPrefix(ev.Seq), ev.Turn, firstNonEmpty(ev.TS, "-"))
		return
	}
	c := ev.Compaction
	turn := ev.Turn
	if turn == 0 {
		turn = c.Turn
	}
	fmt.Fprintf(w, "%s[turn %d] compaction tokens_before=%d first_kept_seq=%d ts=%s",
		seqPrefix(ev.Seq), turn, c.TokensBefore, c.FirstKeptSeq, firstNonEmpty(ev.TS, "-"))
	if c.Usage != nil {
		u := *c.Usage
		fmt.Fprintf(w, " in=%d out=%d", u.InputTokens, u.OutputTokens)
	}
	fmt.Fprintln(w)
	if strings.TrimSpace(c.Summary) != "" {
		fmt.Fprintln(w, "  --- summary ---")
		writeIndentedText(w, "  ", hydrion.ScrubText(c.Summary))
	}
}

func renderCompartmentEvent(w io.Writer, ev hydrion.InspectedEvent, showFullMessages bool) {
	if ev.Compartment == nil {
		fmt.Fprintf(w, "[turn %d] compartment ts=%s\n", ev.Turn, firstNonEmpty(ev.TS, "-"))
		return
	}
	seg := ev.Compartment
	turn := ev.Turn
	if turn == 0 {
		turn = seg.Turn
	}
	fmt.Fprintf(w, "[turn %d] compartment C%d seq=%d..%d importance=%d",
		turn, seg.ID, seg.StartSeq, seg.EndSeq, seg.Importance)
	if seg.Model != "" {
		fmt.Fprintf(w, " model=%s", hydrion.ScrubText(seg.Model))
	}
	if seg.ReasoningEffort != "" {
		fmt.Fprintf(w, " reasoning=%s", hydrion.ScrubText(seg.ReasoningEffort))
	}
	if seg.DurationMS > 0 {
		fmt.Fprintf(w, " duration=%dms", seg.DurationMS)
	}
	fmt.Fprintf(w, " ts=%s", firstNonEmpty(ev.TS, "-"))
	usage := seg.Usage
	if usage == nil {
		usage = ev.Usage
	}
	if usage != nil {
		fmt.Fprintf(w, " in=%d out=%d", usage.InputTokens, usage.OutputTokens)
	}
	fmt.Fprintln(w)

	tierText := seg.P4
	if showFullMessages {
		tierText = seg.P1
	}
	if strings.TrimSpace(tierText) != "" {
		writeIndentedText(w, "  ", hydrion.ScrubText(tierText))
	}
}

func renderModelChangeEvent(w io.Writer, ev hydrion.InspectedEvent) {
	var provider, modelName, reasoning string
	if ev.ModelChange != nil {
		provider = ev.ModelChange.Provider
		modelName = ev.ModelChange.Model
		reasoning = ev.ModelChange.ReasoningEffort
	}
	modelName = firstNonEmpty(modelName, ev.Model)
	reasoning = firstNonEmpty(reasoning, ev.ReasoningEffort)

	fmt.Fprintf(w, "[turn %d] model_change provider=%s model=%s",
		ev.Turn, firstNonEmpty(hydrion.ScrubText(provider), "-"), firstNonEmpty(hydrion.ScrubText(modelName), "-"))
	if reasoning != "" {
		fmt.Fprintf(w, " reasoning_effort=%s", hydrion.ScrubText(reasoning))
	}
	fmt.Fprintf(w, " ts=%s\n", firstNonEmpty(ev.TS, "-"))
}

func renderLLMCallEvent(w io.Writer, ev hydrion.InspectedEvent, showFullMessages bool) {
	if ev.LLMCall == nil {
		fmt.Fprintf(w, "[turn %d step %d] llm_call", ev.Turn, ev.Step)
		if ev.Model != "" {
			fmt.Fprintf(w, " model=%s", hydrion.ScrubText(ev.Model))
		}
		if ev.ReasoningEffort != "" {
			fmt.Fprintf(w, " reasoning=%s", hydrion.ScrubText(ev.ReasoningEffort))
		}
		fmt.Fprintf(w, " duration=%dms\n", ev.DurationMS)
		return
	}
	c := ev.LLMCall
	hitPct := c.CacheHitRatio * 100
	if hitPct == 0 {
		hitPct = c.Usage.CacheHitRatio() * 100
	}
	fmt.Fprintf(w, "[turn %d step %d] llm_call #%d", c.Turn, c.Step, c.CallSeq)
	if c.Model != "" {
		fmt.Fprintf(w, " model=%s", hydrion.ScrubText(c.Model))
	}
	if c.ReasoningEffort != "" {
		fmt.Fprintf(w, " reasoning=%s", hydrion.ScrubText(c.ReasoningEffort))
	}
	fmt.Fprintf(w, " duration=%dms in=%d cache_read=%d cache_write=%d out=%d cache_hit=%.1f%% stop=%s",
		c.DurationMS,
		c.Usage.InputTokens, c.Usage.CacheReadTokens, c.Usage.CacheWriteTokens, c.Usage.OutputTokens,
		hitPct, firstNonEmpty(c.StopReason, "-"))
	if c.RequestFile != "" {
		fmt.Fprintf(w, " request_file=%s", c.RequestFile)
	}
	fmt.Fprintln(w)
	if c.Error != "" {
		fmt.Fprintf(w, "  error: %s\n", hydrion.ScrubText(c.Error))
	}
	if showFullMessages {
		renderLLMCallMessages(w, c.Request.Messages)
	}
}

func renderLLMCallMessages(w io.Writer, msgs []model.Message) {
	if len(msgs) == 0 {
		fmt.Fprintln(w, "  messages: (none)")
		return
	}
	fmt.Fprintf(w, "  messages (%d):\n", len(msgs))
	for i, msg := range msgs {
		fmt.Fprintf(w, "    [%d] role=%s (%d blocks)\n", i, msg.Role, len(msg.Blocks))
		renderMessageBlocks(w, "      ", msg.Blocks)
	}
}

func renderMessageBlocks(w io.Writer, indent string, blocks []model.Block) {
	for _, blk := range blocks {
		switch blk.Kind {
		case model.BlockThinking:
			if blk.Redacted {
				if len(blk.Text) > 0 {
					fmt.Fprintf(w, "%s[thinking redacted=true] (%d bytes)\n", indent, len(blk.Text))
				} else {
					fmt.Fprintf(w, "%s[thinking redacted=true]\n", indent)
				}
			} else {
				fmt.Fprintf(w, "%s[thinking]\n", indent)
				writeIndentedText(w, indent+"  ", hydrion.ScrubText(blk.Text))
			}
		case model.BlockText:
			if blk.CacheBreakpoint {
				fmt.Fprintf(w, "%s[text cache_breakpoint=true]\n", indent)
			} else {
				fmt.Fprintf(w, "%s[text]\n", indent)
			}
			writeIndentedText(w, indent+"  ", hydrion.ScrubText(blk.Text))
		case model.BlockToolCall:
			input := strings.TrimSpace(string(blk.Input))
			if input == "" {
				input = "{}"
			}
			fmt.Fprintf(w, "%s[tool_call id=%s name=%s] %s\n",
				indent, firstNonEmpty(blk.ID, "-"), blk.Name, hydrion.ScrubText(input))
		case model.BlockToolResult:
			fmt.Fprintf(w, "%s[tool_result tool_use_id=%s is_error=%t]\n",
				indent, firstNonEmpty(blk.ToolUseID, "-"), blk.IsError)
			writeIndentedText(w, indent+"  ", hydrion.ScrubText(blk.Text))
		default:
			fmt.Fprintf(w, "%s[%s]\n", indent, blk.Kind)
		}
	}
}

func renderCodeStepEvent(w io.Writer, ev hydrion.InspectedEvent) {
	fmt.Fprintf(w, "[turn %d step %03d] code_step intent=%q exit=%d duration=%dms timed_out=%t truncated=%t script=%s out_file=%s",
		ev.Turn, ev.Step, hydrion.ScrubText(ev.Intent), ev.ExitCode, ev.DurationMS,
		ev.TimedOut, ev.Truncated, firstNonEmpty(ev.Script, "-"), firstNonEmpty(ev.OutFile, "-"))
	if len(ev.ChangedFiles) > 0 {
		fmt.Fprintf(w, " changed_files=%s", hydrion.ScrubText(strings.Join(ev.ChangedFiles, ",")))
	}
	fmt.Fprintln(w)
	if ev.ScriptContent != "" {
		fmt.Fprintln(w, "  --- script ---")
		writeIndentedText(w, "  ", hydrion.ScrubText(ev.ScriptContent))
	}
	if ev.OutputContent != "" {
		fmt.Fprintln(w, "  --- output ---")
		writeIndentedText(w, "  ", hydrion.ScrubText(ev.OutputContent))
	}
}

func renderFileEditEvent(w io.Writer, ev hydrion.InspectedEvent) {
	if ev.FileEdit == nil {
		fmt.Fprintf(w, "[turn %d step %03d] file_edit ts=%s\n", ev.Turn, ev.Step, firstNonEmpty(ev.TS, "-"))
		return
	}
	fe := ev.FileEdit
	fmt.Fprintf(w, "[turn %d step %03d] file_edit path=%s edits=%d bytes=%d",
		fe.Turn, fe.Step, firstNonEmpty(hydrion.ScrubText(fe.Path), "-"), fe.EditsApplied, fe.BytesWritten)
	if fe.ToolUseID != "" {
		fmt.Fprintf(w, " tool_use_id=%s", hydrion.ScrubText(fe.ToolUseID))
	}
	fmt.Fprintln(w)
}

func renderHostCallEvent(w io.Writer, ev hydrion.InspectedEvent) {
	if ev.HostCall == nil {
		fmt.Fprintf(w, "  ↳ [host] duration=%dms\n", ev.DurationMS)
		return
	}
	hc := ev.HostCall
	fmt.Fprintf(w, "  ↳ [host] %s (%s/%s) ok=%t %dms",
		hc.Capability, hc.Risk, firstNonEmpty(hc.Approval, "-"), hc.OK, hc.DurationMS)
	if args := strings.TrimSpace(string(hc.Args)); args != "" {
		fmt.Fprintf(w, " args=%s", hydrion.ScrubText(args))
	}
	if hc.ResultPreview != "" {
		fmt.Fprintf(w, " result=%s", hydrion.ScrubText(hc.ResultPreview))
	}
	if hc.Error != "" {
		fmt.Fprintf(w, " err=%s", hydrion.ScrubText(hc.Error))
	}
	fmt.Fprintln(w)
}

func renderTurnSummaryEvent(w io.Writer, ev hydrion.InspectedEvent) {
	fmt.Fprintf(w, "[turn %d] turn_summary stop=%s", ev.Turn, firstNonEmpty(ev.StopReason, "-"))
	if ev.Usage != nil {
		u := *ev.Usage
		fmt.Fprintf(w, " in=%d cache_read=%d cache_write=%d out=%d cache_hit=%.1f%%",
			u.InputTokens, u.CacheReadTokens, u.CacheWriteTokens, u.OutputTokens, u.CacheHitRatio()*100)
	}
	if ev.Error != "" {
		fmt.Fprintf(w, " err=%s", hydrion.ScrubText(ev.Error))
	}
	fmt.Fprintln(w)
}

func writeBlockText(w io.Writer, text string) {
	if text == "" {
		return
	}
	fmt.Fprint(w, text)
	if !strings.HasSuffix(text, "\n") {
		fmt.Fprintln(w)
	}
}

func writeIndentedText(w io.Writer, indent, text string) {
	if text == "" {
		return
	}
	trimmed := strings.TrimSuffix(text, "\n")
	for _, line := range strings.Split(trimmed, "\n") {
		fmt.Fprintf(w, "%s%s\n", indent, line)
	}
}
