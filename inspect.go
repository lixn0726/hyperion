package hyperion

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"

	"hyperion/model"
)

const (
	promptSnapshotFile      = "prompt.json"
	llmCallsDirName         = "llm_calls"
	maxInspectArtifactBytes = 256 * 1024
)

// PromptSnapshot captures the static prompt, tool schemas, runtime helpers, and host SDK
// declarations assembled for a session.
type PromptSnapshot struct {
	SessionID    string          `json:"session_id"`
	Provider     string          `json:"provider"`
	Model        string          `json:"model"`
	WorkDir      string          `json:"work_dir"`
	Sandbox      SandboxSpec     `json:"sandbox"`
	SystemPrompt string          `json:"system_prompt"`
	Tools        []model.ToolDef `json:"tools"`
	RuntimeDecls string          `json:"runtime_decls,omitempty"`
	SDKDecls     string          `json:"sdk_decls,omitempty"`
}

// LLMCallSnapshot captures a full outbound model request alongside response
// metadata, usage, and cache-hit metrics for one streaming call.
type LLMCallSnapshot struct {
	CallSeq         int           `json:"call_seq"`
	Turn            int           `json:"turn"`
	Step            int           `json:"step"`
	TS              string        `json:"ts"`
	DurationMS      int64         `json:"duration_ms"`
	Model           string        `json:"model,omitempty"`
	ReasoningEffort string        `json:"reasoning_effort,omitempty"`
	Request         model.Request `json:"request"`
	StopReason      string        `json:"stop_reason,omitempty"`
	Usage           model.Usage   `json:"usage"`
	CacheHitRatio   float64       `json:"cache_hit_ratio"`
	Error           string        `json:"error,omitempty"`
	RequestFile     string        `json:"request_file,omitempty"`
}

// InspectedEvent is a unified, timeline-ordered view of one event in trace.jsonl,
// enriched with referenced step scripts, outputs, and LLM request payloads.
type InspectedEvent struct {
	Type                string             `json:"type"`
	TS                  string             `json:"ts"`
	Seq                 int                `json:"seq,omitempty"`
	Turn                int                `json:"turn,omitempty"`
	Step                int                `json:"step,omitempty"`
	Model               string             `json:"model,omitempty"`
	ReasoningEffort     string             `json:"reasoning_effort,omitempty"`
	Text                string             `json:"text,omitempty"`
	WireText            string             `json:"wire_text,omitempty"`
	Message             *model.Message     `json:"message,omitempty"`
	Intent              string             `json:"intent,omitempty"`
	Script              string             `json:"script,omitempty"`
	ScriptContent       string             `json:"script_content,omitempty"`
	OutFile             string             `json:"out_file,omitempty"`
	OutputContent       string             `json:"output_content,omitempty"`
	ExitCode            int                `json:"exit_code,omitempty"`
	InnerExitCode       *int               `json:"inner_exit_code,omitempty"`
	InnerExitCodeSource string             `json:"inner_exit_code_source,omitempty"`
	InnerTimedOut       bool               `json:"inner_timed_out,omitempty"`
	DurationMS          int64              `json:"duration_ms,omitempty"`
	TimedOut            bool               `json:"timed_out,omitempty"`
	Truncated           bool               `json:"truncated,omitempty"`
	ChangedFiles        []string           `json:"changed_files,omitempty"`
	Blocks              []model.Block      `json:"blocks,omitempty"`
	Usage               *model.Usage       `json:"usage,omitempty"`
	StopReason          string             `json:"stop_reason,omitempty"`
	Error               string             `json:"error,omitempty"`
	HostCall            *HostCallRecord    `json:"host_call,omitempty"`
	FileEdit            *FileEditRecord    `json:"file_edit,omitempty"`
	LLMCall             *LLMCallSnapshot   `json:"llm_call,omitempty"`
	Compaction          *CompactionRecord  `json:"compaction,omitempty"`
	Compartment         *Compartment       `json:"compartment,omitempty"`
	ModelChange         *ModelChangeRecord `json:"model_change,omitempty"`
}

// SessionInspection aggregates all persisted trace artifacts for one session.
type SessionInspection struct {
	Version   int
	Meta      SessionMeta
	Prompt    *PromptSnapshot
	LLMCalls  []LLMCallSnapshot
	HostCalls []HostCallRecord
	Events    []InspectedEvent
	TraceDir  string
}

type hostCallEvent struct {
	Type string `json:"type"`
	TS   string `json:"ts"`
	HostCallRecord
}

type llmCallEvent struct {
	Type            string      `json:"type"`
	TS              string      `json:"ts"`
	CallSeq         int         `json:"call_seq"`
	Turn            int         `json:"turn"`
	Step            int         `json:"step"`
	Model           string      `json:"model,omitempty"`
	ReasoningEffort string      `json:"reasoning_effort,omitempty"`
	RequestFile     string      `json:"request_file,omitempty"`
	MessageCount    int         `json:"message_count"`
	DurationMS      int64       `json:"duration_ms"`
	Usage           model.Usage `json:"usage"`
	CacheHitRatio   float64     `json:"cache_hit_ratio"`
	StopReason      string      `json:"stop_reason,omitempty"`
	Error           string      `json:"error,omitempty"`
}

// InspectTrace loads all trace artifacts for sessionID under rootDir into a
// SessionInspection, tolerating truncated final lines and older sessions that
// lack prompt.json or llm_calls/*.json.
func InspectTrace(rootDir, sessionID string) (*SessionInspection, error) {
	dir, _, filePath, err := validateTraceSession(rootDir, sessionID)
	if err != nil {
		return nil, err
	}

	promptSnap, err := loadPromptSnapshot(dir)
	if err != nil {
		return nil, err
	}

	f, err := os.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("open trace file: %w", err)
	}
	defer f.Close()

	out := &SessionInspection{
		Prompt:   promptSnap,
		TraceDir: dir,
	}
	if err := scanInspectTrace(f, dir, out); err != nil {
		return nil, err
	}
	if out.Meta.SessionID == "" {
		out.Meta.SessionID = sessionID
	}
	return out, nil
}

func scanInspectTrace(f *os.File, dir string, out *SessionInspection) error {
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, traceScanInitBytes), traceScanMaxBytes)

	proj := newTraceProjection()
	var runCodeSources runCodeSourceMatcher
	var pendingErr error
	for lineNum := 1; scanner.Scan(); lineNum++ {
		raw := bytes.TrimSpace(scanner.Bytes())
		if len(raw) == 0 {
			continue
		}
		// Defer returning a parse error by one non-empty line so a truncated tail from a crash is tolerated.
		if pendingErr != nil {
			return pendingErr
		}
		if err := applyInspectLineWithSources(dir, raw, out, proj, &runCodeSources); err != nil {
			pendingErr = fmt.Errorf("parse trace line %d: %w", lineNum, err)
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("scan trace file: %w", err)
	}
	return nil
}

func applyInspectLine(dir string, raw []byte, out *SessionInspection, proj *traceProjection) error {
	return applyInspectLineWithSources(dir, raw, out, proj, nil)
}

func applyInspectLineWithSources(dir string, raw []byte, out *SessionInspection, proj *traceProjection, runCodeSources *runCodeSourceMatcher) error {
	var env traceLineEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return err
	}

	switch env.Type {
	case "session_start":
		var ev sessionStartEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return err
		}
		out.Version = ev.Version
		out.Meta = ev.SessionMeta
		out.Events = append(out.Events, InspectedEvent{Type: ev.Type, TS: ev.TS})
	case "user_message":
		return applyInspectUserMessage(raw, out, proj)
	case "assistant_message":
		if runCodeSources != nil {
			calls, _, err := parseAssistantRunCodeLine(raw)
			if err != nil {
				return err
			}
			runCodeSources.add(calls)
		}
		return applyInspectAssistantMessage(raw, out, proj)
	case "tool_results":
		return applyInspectToolResults(raw, out, proj)
	case "compaction":
		return applyInspectCompaction(raw, out, proj)
	case "compartment":
		return applyInspectCompartment(raw, out)
	case "model_change":
		return applyInspectModelChange(raw, out)
	case "code_step":
		return applyInspectCodeStep(dir, raw, out, runCodeSources)
	case "file_edit":
		return applyInspectFileEdit(raw, out)
	case "turn_summary":
		return applyInspectTurnSummary(raw, out, proj)
	case "host_call":
		return applyInspectHostCall(raw, out)
	case "llm_call":
		return applyInspectLLMCall(dir, raw, out, proj)
	default:
		out.Events = append(out.Events, InspectedEvent{Type: env.Type, TS: env.TS})
	}
	return nil
}

func applyInspectUserMessage(raw []byte, out *SessionInspection, proj *traceProjection) error {
	var ev userMessageEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return err
	}
	seq := proj.appendUser(ev.Seq, model.Message{
		Role:   model.RoleUser,
		Blocks: []model.Block{{Kind: model.BlockText, Text: firstNonEmpty(ev.WireText, ev.Text)}},
	})
	out.Events = append(out.Events, InspectedEvent{
		Type:     ev.Type,
		TS:       ev.TS,
		Seq:      seq,
		Turn:     ev.Turn,
		Text:     ev.Text,
		WireText: ev.WireText,
	})
	return nil
}

func applyInspectAssistantMessage(raw []byte, out *SessionInspection, proj *traceProjection) error {
	var ev assistantMessageEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return err
	}
	seq := proj.appendAssistant(ev.Seq, ev.Message)
	out.Meta.Model = firstNonEmpty(ev.Model, out.Meta.Model)
	out.Meta.ReasoningEffort = firstNonEmpty(ev.ReasoningEffort, out.Meta.ReasoningEffort)
	msg := ev.Message
	out.Events = append(out.Events, InspectedEvent{
		Type:            ev.Type,
		TS:              ev.TS,
		Seq:             seq,
		Turn:            ev.Turn,
		Model:           ev.Model,
		ReasoningEffort: ev.ReasoningEffort,
		Message:         &msg,
	})
	return nil
}

func applyInspectToolResults(raw []byte, out *SessionInspection, proj *traceProjection) error {
	var ev toolResultsEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return err
	}
	seq := proj.appendToolResults(ev.Seq, model.Message{Role: model.RoleUser, Blocks: ev.Blocks})
	out.Events = append(out.Events, InspectedEvent{
		Type:   ev.Type,
		TS:     ev.TS,
		Seq:    seq,
		Turn:   ev.Turn,
		Blocks: ev.Blocks,
	})
	return nil
}

func applyInspectCompaction(raw []byte, out *SessionInspection, proj *traceProjection) error {
	var ev compactionEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return err
	}
	seq := proj.applyCompaction(ev.CompactionRecord)
	rec := ev.CompactionRecord
	rec.Seq = seq
	var usageCopy *model.Usage
	if rec.Usage != nil {
		u := *rec.Usage
		usageCopy = &u
	}
	out.Events = append(out.Events, InspectedEvent{
		Type:       ev.Type,
		TS:         ev.TS,
		Seq:        seq,
		Turn:       ev.Turn,
		Usage:      usageCopy,
		Compaction: &rec,
	})
	return nil
}

func applyInspectCompartment(raw []byte, out *SessionInspection) error {
	var ev compartmentEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return err
	}
	segCopy := ev.Compartment
	var usageCopy *model.Usage
	if segCopy.Usage != nil {
		copiedSegUsage := *segCopy.Usage
		copiedEventUsage := *segCopy.Usage
		segCopy.Usage = &copiedSegUsage
		usageCopy = &copiedEventUsage
	}
	out.Events = append(out.Events, InspectedEvent{
		Type:            ev.Type,
		TS:              ev.TS,
		Turn:            ev.Turn,
		Model:           segCopy.Model,
		ReasoningEffort: segCopy.ReasoningEffort,
		DurationMS:      segCopy.DurationMS,
		Usage:           usageCopy,
		Compartment:     &segCopy,
	})
	return nil
}

func applyInspectModelChange(raw []byte, out *SessionInspection) error {
	var ev modelChangeEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return err
	}
	out.Meta.Provider = firstNonEmpty(ev.Provider, out.Meta.Provider)
	out.Meta.Model = firstNonEmpty(ev.Model, out.Meta.Model)
	out.Meta.ReasoningEffort = ev.ReasoningEffort
	rec := ev.ModelChangeRecord
	out.Events = append(out.Events, InspectedEvent{
		Type:            ev.Type,
		TS:              ev.TS,
		Turn:            ev.Turn,
		Model:           ev.Model,
		ReasoningEffort: ev.ReasoningEffort,
		ModelChange:     &rec,
	})
	return nil
}

func applyInspectTurnSummary(raw []byte, out *SessionInspection, proj *traceProjection) error {
	var ev turnSummaryEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return err
	}
	if ev.Error != "" {
		proj.rollbackUnansweredOnError()
	}
	usage := ev.Usage
	out.Events = append(out.Events, InspectedEvent{
		Type:       ev.Type,
		TS:         ev.TS,
		Turn:       ev.Turn,
		Usage:      &usage,
		StopReason: ev.StopReason,
		Error:      ev.Error,
	})
	return nil
}

func applyInspectCodeStep(dir string, raw []byte, out *SessionInspection, runCodeSources *runCodeSourceMatcher) error {
	var ev codeStepEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return err
	}
	scriptContent := readTraceArtifact(dir, ev.Script)
	if scriptContent == "" && runCodeSources != nil {
		if source, ok := runCodeSources.match(replayStepTarget{intent: ev.Intent, toolUseID: ev.ToolUseID}); ok {
			scriptContent = source.code
		}
	}
	out.Events = append(out.Events, InspectedEvent{
		Type:                ev.Type,
		TS:                  ev.TS,
		Turn:                ev.Turn,
		Step:                ev.Step,
		Intent:              ev.Intent,
		Script:              ev.Script,
		ScriptContent:       scriptContent,
		OutFile:             ev.OutFile,
		OutputContent:       readTraceArtifact(dir, ev.OutFile),
		ExitCode:            ev.ExitCode,
		InnerExitCode:       ev.InnerExitCode,
		InnerExitCodeSource: ev.InnerExitCodeSource,
		InnerTimedOut:       ev.InnerTimedOut,
		DurationMS:          ev.DurationMS,
		TimedOut:            ev.TimedOut,
		Truncated:           ev.Truncated,
		ChangedFiles:        ev.ChangedFiles,
	})
	return nil
}

func applyInspectFileEdit(raw []byte, out *SessionInspection) error {
	var ev fileEditEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return err
	}
	rec := ev.FileEditRecord
	out.Events = append(out.Events, InspectedEvent{
		Type:     ev.Type,
		TS:       ev.TS,
		Turn:     rec.Turn,
		Step:     rec.Step,
		FileEdit: &rec,
	})
	return nil
}

func applyInspectHostCall(raw []byte, out *SessionInspection) error {
	var ev hostCallEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return err
	}
	rec := ev.HostCallRecord
	out.HostCalls = append(out.HostCalls, rec)

	recCopy := rec
	out.Events = append(out.Events, InspectedEvent{
		Type:       ev.Type,
		TS:         ev.TS,
		Turn:       rec.Turn,
		Step:       rec.Step,
		DurationMS: rec.DurationMS,
		Error:      rec.Error,
		HostCall:   &recCopy,
	})
	return nil
}
