package hydrion

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"hydrion/internal/scrub"
	"hydrion/model"
)

const (
	maxToolStreamBytes  = 12 * 1024
	headToolStreamBytes = 9 * 1024
	tailToolStreamBytes = 3 * 1024
	maxSlugLen          = 48
)

type traceSink interface {
	Dir() string
	FilePath() string
	LastSeq() int
	AddObserver(obs TraceObserver) func()
	SetPreludeCode(code string)
	SavePromptSnapshot(snap PromptSnapshot) error
	LoadPromptSnapshot() (*PromptSnapshot, error)
	PrepareStepScript(turn, step int, intent, code string) (scriptPath, outPath, relScript string, err error)
	RecordStepResult(turn, step int, intent, relScript, outPath string, res ExecResult) error
	RecordCallStepResult(toolUseID string, turn, step int, intent, relScript, outPath string, res ExecResult) error
	RecordFileEdit(rec FileEditRecord) error
	RecordUserMessage(turn int, text, wireText string) error
	RecordAssistantMessage(turn int, msg model.Message) error
	RecordToolResults(turn int, blocks []model.Block) error
	RecordTurnSummary(turn, steps int, usage model.Usage, stopReason, errText string) error
	RecordCompaction(rec CompactionRecord) error
	RecordCompartment(seg Compartment) error
	RecordModelChange(rec ModelChangeRecord) error
	RecordHostCall(rec HostCallRecord) error
	RecordLLMCall(snap LLMCallSnapshot) error
	Close() error
}

var (
	_ traceSink = (*TraceWriter)(nil)
	_ traceSink = noopTraceSink{}
)

type noopTraceSink struct{}

func (noopTraceSink) Dir() string                                  { return "" }
func (noopTraceSink) FilePath() string                             { return "" }
func (noopTraceSink) LastSeq() int                                 { return 0 }
func (noopTraceSink) AddObserver(TraceObserver) func()             { return func() {} }
func (noopTraceSink) SetPreludeCode(string)                        {}
func (noopTraceSink) SavePromptSnapshot(PromptSnapshot) error      { return nil }
func (noopTraceSink) LoadPromptSnapshot() (*PromptSnapshot, error) { return nil, nil }
func (noopTraceSink) PrepareStepScript(int, int, string, string) (string, string, string, error) {
	return "", "", "", nil
}
func (noopTraceSink) RecordStepResult(int, int, string, string, string, ExecResult) error { return nil }
func (noopTraceSink) RecordCallStepResult(string, int, int, string, string, string, ExecResult) error {
	return nil
}
func (noopTraceSink) RecordFileEdit(FileEditRecord) error                           { return nil }
func (noopTraceSink) RecordUserMessage(int, string, string) error                   { return nil }
func (noopTraceSink) RecordAssistantMessage(int, model.Message) error               { return nil }
func (noopTraceSink) RecordToolResults(int, []model.Block) error                    { return nil }
func (noopTraceSink) RecordTurnSummary(int, int, model.Usage, string, string) error { return nil }
func (noopTraceSink) RecordCompaction(CompactionRecord) error                       { return nil }
func (noopTraceSink) RecordCompartment(Compartment) error                           { return nil }
func (noopTraceSink) RecordModelChange(ModelChangeRecord) error                     { return nil }
func (noopTraceSink) RecordHostCall(HostCallRecord) error                           { return nil }
func (noopTraceSink) RecordLLMCall(LLMCallSnapshot) error                           { return nil }
func (noopTraceSink) Close() error                                                  { return nil }

type sessionStartEvent struct {
	Type    string `json:"type"`
	TS      string `json:"ts"`
	Version int    `json:"version,omitempty"`
	SessionMeta
}

type codeStepEvent struct {
	Type         string   `json:"type"`
	TS           string   `json:"ts"`
	Turn         int      `json:"turn"`
	Step         int      `json:"step"`
	ToolUseID    string   `json:"tool_use_id,omitempty"`
	Intent       string   `json:"intent"`
	Script       string   `json:"script"`
	OutFile      string   `json:"out_file"`
	OutputBytes  int      `json:"output_bytes,omitempty"`
	ExitCode     int      `json:"exit_code"`
	DurationMS   int64    `json:"duration_ms"`
	TimedOut     bool     `json:"timed_out"`
	Truncated    bool     `json:"truncated"`
	ChangedFiles []string `json:"changed_files,omitempty"`
}

type fileEditEvent struct {
	Type string `json:"type"`
	TS   string `json:"ts"`
	FileEditRecord
}

type userMessageEvent struct {
	Type     string `json:"type"`
	TS       string `json:"ts"`
	Seq      int    `json:"seq,omitempty"`
	Turn     int    `json:"turn"`
	Text     string `json:"text"`
	WireText string `json:"wire_text,omitempty"`
}

type assistantMessageEvent struct {
	Type            string        `json:"type"`
	TS              string        `json:"ts"`
	Seq             int           `json:"seq,omitempty"`
	Turn            int           `json:"turn"`
	Model           string        `json:"model,omitempty"`
	ReasoningEffort string        `json:"reasoning_effort,omitempty"`
	Message         model.Message `json:"message"`
}

type toolResultsEvent struct {
	Type   string        `json:"type"`
	TS     string        `json:"ts"`
	Seq    int           `json:"seq,omitempty"`
	Turn   int           `json:"turn"`
	Blocks []model.Block `json:"blocks"`
}

type turnSummaryEvent struct {
	Type       string      `json:"type"`
	TS         string      `json:"ts"`
	Turn       int         `json:"turn"`
	Steps      int         `json:"steps"`
	Usage      model.Usage `json:"usage"`
	StopReason string      `json:"stop_reason,omitempty"`
	Error      string      `json:"error,omitempty"`
}

type compactionEvent struct {
	Type string `json:"type"`
	TS   string `json:"ts"`
	CompactionRecord
}

type compartmentEvent struct {
	Type string `json:"type"`
	TS   string `json:"ts"`
	Compartment
}

type modelChangeEvent struct {
	Type string `json:"type"`
	TS   string `json:"ts"`
	ModelChangeRecord
}

func extractObservationFields(ev any, rawJSON []byte) (eventType string, turn, step, seq int) {
	switch typed := ev.(type) {
	case codeStepEvent:
		return typed.Type, typed.Turn, typed.Step, 0
	case fileEditEvent:
		return typed.Type, typed.Turn, typed.Step, 0
	case userMessageEvent:
		return typed.Type, typed.Turn, 0, typed.Seq
	case assistantMessageEvent:
		return typed.Type, typed.Turn, 0, typed.Seq
	case toolResultsEvent:
		return typed.Type, typed.Turn, 0, typed.Seq
	case turnSummaryEvent:
		return typed.Type, typed.Turn, 0, 0
	case compactionEvent:
		return typed.Type, typed.Turn, 0, typed.Seq
	case compartmentEvent:
		return typed.Type, typed.Turn, 0, 0
	case modelChangeEvent:
		return typed.Type, typed.Turn, 0, 0
	case hostCallEvent:
		return typed.Type, typed.Turn, typed.Step, typed.Seq
	case llmCallEvent:
		return typed.Type, typed.Turn, typed.Step, 0
	}
	var env struct {
		Type string `json:"type"`
		Turn int    `json:"turn"`
		Step int    `json:"step"`
		Seq  int    `json:"seq"`
	}
	_ = json.Unmarshal(rawJSON, &env)
	return env.Type, env.Turn, env.Step, env.Seq
}

// FormatCompactionCheckpoint formats a compaction summary into the checkpoint block injected as context.
func FormatCompactionCheckpoint(summary string) string {
	return "<context_checkpoint>\n" + strings.TrimSpace(summary) + "\n</context_checkpoint>"
}

// FormatToolResult formats an ExecResult concisely for the LLM, capping each
// output stream at 12 KiB (Head 9 KiB + Tail 3 KiB with UTF-8 safe boundaries)
// and referencing outPath when output is truncated.
func FormatToolResult(res ExecResult, outPath string) string {
	displayOutPath, relOutPath := normalizeStepOutPath(outPath)
	stdout, stdoutTrunc := truncateToolStreamWithRef("stdout", scrub.ScrubText(res.Stdout), relOutPath)
	stderr, stderrTrunc := truncateToolStreamWithRef("stderr", scrub.ScrubText(res.Stderr), relOutPath)
	truncated := res.Truncated || stdoutTrunc || stderrTrunc

	var b strings.Builder
	fmt.Fprintf(&b, "exit_code: %d\n", res.ExitCode)
	fmt.Fprintf(&b, "duration_ms: %d\n", res.Duration.Milliseconds())
	fmt.Fprintf(&b, "timed_out: %t\n", res.TimedOut)
	if res.TimedOut {
		b.WriteString("timeout_hint: step exceeded timeout; retry synchronously with a larger timeout_sec (up to 600) instead of backgrounding commands with '&' and polling\n")
	}
	if res.ScriptPath != "" {
		fmt.Fprintf(&b, "script: %s\n", res.ScriptPath)
	}
	if truncated && displayOutPath != "" {
		fmt.Fprintf(&b, "full_output_file: %s\n", displayOutPath)
	}

	writeStreamSection(&b, "stdout", stdout)
	if stderr != "" || stderrTrunc {
		writeStreamSection(&b, "stderr", stderr)
	}
	return strings.TrimRight(b.String(), "\n")
}

func normalizeStepOutPath(outPath string) (displayPath, stepRef string) {
	trimmed := strings.TrimSpace(outPath)
	if trimmed == "" {
		return "", ""
	}
	clean := filepath.Clean(trimmed)
	if filepath.Base(filepath.Dir(clean)) == "steps" {
		rel := filepath.ToSlash(filepath.Join("steps", filepath.Base(clean)))
		return rel, rel
	}
	return trimmed, ""
}

func truncateToolStream(streamName, s string) (string, bool) {
	return truncateToolStreamWithRef(streamName, s, "")
}

func truncateToolStreamWithRef(streamName, s, relOutPath string) (string, bool) {
	if len(s) <= maxToolStreamBytes {
		return s, false
	}
	headEnd := trimUTF8End(s, headToolStreamBytes)
	tailStart := trimUTF8Start(s, len(s)-tailToolStreamBytes)
	head := s[:headEnd]
	omitted := s[headEnd:tailStart]
	tail := s[tailStart:]
	omittedLines := strings.Count(omitted, "\n")

	var b strings.Builder
	b.Grow(len(head) + len(tail) + 192)
	b.WriteString(head)
	if head != "" && !strings.HasSuffix(head, "\n") {
		b.WriteByte('\n')
	}
	if relOutPath != "" {
		fmt.Fprintf(&b, "... [%s truncated at 12 KiB of %d bytes (%d lines omitted); showing first 9 KiB and last 3 KiB — call search_history(ref=%q, start_line=..., end_line=...) to inspect omitted lines] ...\n",
			streamName, len(s), omittedLines, relOutPath)
	} else {
		fmt.Fprintf(&b, "... [%s truncated at 12 KiB of %d bytes (%d lines omitted); showing first 9 KiB and last 3 KiB] ...\n",
			streamName, len(s), omittedLines)
	}
	b.WriteString(tail)
	return b.String(), true
}

func trimUTF8End(s string, maxBytes int) int {
	cut := min(maxBytes, len(s))
	for step := 0; step < utf8.UTFMax-1 && cut > 0 && !utf8.RuneStart(s[cut]); step++ {
		cut--
	}
	return cut
}

func trimUTF8Start(s string, minStart int) int {
	start := max(0, minStart)
	for step := 0; step < utf8.UTFMax-1 && start < len(s) && !utf8.RuneStart(s[start]); step++ {
		start++
	}
	return start
}

func formatStepOutputFile(res ExecResult, stdout, stderr string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "exit_code: %d\nduration_ms: %d\ntimed_out: %t\ntruncated: %t\n",
		res.ExitCode, res.Duration.Milliseconds(), res.TimedOut, res.Truncated)
	b.WriteString("\n--- stdout ---\n")
	b.WriteString(stdout)
	if stdout != "" && !strings.HasSuffix(stdout, "\n") {
		b.WriteByte('\n')
	}
	b.WriteString("\n--- stderr ---\n")
	b.WriteString(stderr)
	if stderr != "" && !strings.HasSuffix(stderr, "\n") {
		b.WriteByte('\n')
	}
	return b.String()
}

func writeStreamSection(b *strings.Builder, name, content string) {
	fmt.Fprintf(b, "\n[%s]\n", name)
	if content == "" {
		b.WriteString("(empty)\n")
		return
	}
	b.WriteString(content)
	if !strings.HasSuffix(content, "\n") {
		b.WriteByte('\n')
	}
}

func scrubMessage(msg model.Message) model.Message {
	if len(msg.Blocks) == 0 {
		return msg
	}
	out := model.Message{Role: msg.Role, Blocks: make([]model.Block, len(msg.Blocks))}
	for i, blk := range msg.Blocks {
		// Preserve opaque encrypted payloads on redacted thinking blocks verbatim.
		if blk.Kind != model.BlockThinking || !blk.Redacted {
			blk.Text = scrub.ScrubText(blk.Text)
		}
		if len(blk.Input) > 0 {
			scrubbed := []byte(scrub.ScrubText(string(blk.Input)))
			if json.Valid(scrubbed) {
				blk.Input = scrubbed
			}
		}
		out.Blocks[i] = blk
	}
	return out
}

func slugifyIntent(intent string) string {
	var b strings.Builder
	lastHyphen := false
	for _, r := range intent {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
			lastHyphen = false
			continue
		}
		if b.Len() > 0 && !lastHyphen {
			b.WriteByte('-')
			lastHyphen = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) > maxSlugLen {
		trimmed, _ := truncateUTF8(slug, maxSlugLen)
		slug = strings.TrimRight(trimmed, "-")
	}
	if slug == "" {
		return "step"
	}
	return slug
}

func singleLine(s string) string {
	return strings.TrimSpace(strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ").Replace(s))
}

func validateTraceSession(rootDir, sessionID string) (dir, stepsDir, filePath string, err error) {
	if strings.TrimSpace(rootDir) == "" {
		return "", "", "", errors.New("trace root directory is required")
	}
	if strings.TrimSpace(sessionID) == "" || sessionID == "." || sessionID == ".." || strings.ContainsAny(sessionID, `/\`) {
		return "", "", "", fmt.Errorf("invalid session id %q", sessionID)
	}
	dir = filepath.Join(rootDir, sessionID)
	return dir, filepath.Join(dir, "steps"), filepath.Join(dir, "trace.jsonl"), nil
}

func nowUTC() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}
