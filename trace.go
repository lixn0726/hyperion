package hydrion

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"hydrion/internal/scrub"
	"hydrion/model"
)

const TraceFormatVersion = 2

// SessionMeta captures static metadata recorded at the start of a session trace.
type SessionMeta struct {
	SessionID       string      `json:"session_id"`
	Provider        string      `json:"provider"`
	Model           string      `json:"model"`
	ReasoningEffort string      `json:"reasoning_effort,omitempty"`
	WorkDir         string      `json:"work_dir"`
	GitHead         string      `json:"git_head,omitempty"`
	Sandbox         SandboxSpec `json:"sandbox"`
	ParentSessionID string      `json:"parent_session_id,omitempty"`
	ForkedFromSeq   int         `json:"forked_from_seq,omitempty"`
	ForkedFromTurn  int         `json:"forked_from_turn,omitempty"`
}

// CompactionRecord captures a context compaction checkpoint persisted to trace.jsonl.
type CompactionRecord struct {
	Seq                   int          `json:"seq,omitempty"`
	Turn                  int          `json:"turn,omitempty"`
	Summary               string       `json:"summary"`
	FirstKeptSeq          int          `json:"first_kept_seq"`
	BaselineCompartmentID int          `json:"baseline_compartment_id,omitempty"`
	TokensBefore          int64        `json:"tokens_before,omitempty"`
	Usage                 *model.Usage `json:"usage,omitempty"`
}

// ModelChangeRecord captures a mid-session or resume-time model/reasoning override.
type ModelChangeRecord struct {
	Turn            int    `json:"turn,omitempty"`
	Provider        string `json:"provider,omitempty"`
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

// FileEditRecord captures a committed first-class edit_file mutation persisted to trace.jsonl.
type FileEditRecord struct {
	Turn         int    `json:"turn"`
	Step         int    `json:"step"`
	ToolUseID    string `json:"tool_use_id,omitempty"`
	Path         string `json:"path"`
	EditsApplied int    `json:"edits_applied"`
	BytesWritten int    `json:"bytes_written"`
}

// TraceObservation captures an immutable snapshot of one persisted JSONL trace event.
type TraceObservation struct {
	SessionID string
	EventType string
	Turn      int
	Step      int
	Seq       int
	RawJSON   []byte
}

// TraceObserver receives live notifications whenever TraceWriter appends a JSONL event.
type TraceObserver func(TraceObservation)

type traceObserverEntry struct {
	id uint64
	fn TraceObserver
}

// TraceWriter persists replayable step scripts, scrubbed step outputs, and
// structured JSONL trace events for a single harness session.
// NewTraceWriter defers creating directories and files until the first recorded
// conversation/execution event (lazy flush), avoiding empty trace folders for unused sessions.
type TraceWriter struct {
	mu              sync.Mutex
	dir             string
	stepsDir        string
	filePath        string
	file            *os.File
	flushed         bool
	closed          bool
	pendingStart    []byte
	pendingPrompt   []byte
	nextSeq         int
	meta            SessionMeta
	firstPrompt     string
	turns           int
	steps           int
	totalUsage      model.Usage
	updatedAt       time.Time
	dumpLLMRequests bool
	preludeCode     string
	preludeWritten  bool
	nextObserverID  uint64
	observers       []traceObserverEntry
}

// NewTraceWriter validates session paths and buffers the initial session_start
// event in memory until the first real event flushes the trace directory to disk.
func NewTraceWriter(rootDir, sessionID string, meta SessionMeta) (*TraceWriter, error) {
	dir, stepsDir, filePath, err := validateTraceSession(rootDir, sessionID)
	if err != nil {
		return nil, err
	}
	if meta.SessionID == "" {
		meta.SessionID = sessionID
	}
	ev := sessionStartEvent{Type: "session_start", TS: nowUTC(), Version: TraceFormatVersion, SessionMeta: meta}
	startLine, err := json.Marshal(ev)
	if err != nil {
		return nil, fmt.Errorf("marshal trace event: %w", err)
	}
	return &TraceWriter{
		dir:          dir,
		stepsDir:     stepsDir,
		filePath:     filePath,
		pendingStart: append(startLine, '\n'),
		nextSeq:      1,
		meta:         meta,
	}, nil
}

// OpenTraceWriter opens an existing <rootDir>/<sessionID>/trace.jsonl in append
// mode without writing a new session_start event.
func OpenTraceWriter(rootDir, sessionID string) (*TraceWriter, error) {
	dir, stepsDir, filePath, err := validateTraceSession(rootDir, sessionID)
	if err != nil {
		return nil, err
	}
	fileStat, err := os.Stat(filePath)
	if err != nil {
		return nil, fmt.Errorf("stat trace file: %w", err)
	}
	if fileStat.IsDir() {
		return nil, fmt.Errorf("trace path %q is a directory", filePath)
	}
	if err := os.MkdirAll(stepsDir, 0o700); err != nil {
		return nil, fmt.Errorf("create trace steps dir: %w", err)
	}
	if err := sanitizeTraceTail(filePath); err != nil {
		return nil, err
	}

	seed, ok := lookupTraceWriterSeed(filePath)
	if !ok {
		loaded, firstPrompt, loadErr := loadTrace(rootDir, sessionID)
		if loadErr != nil {
			return nil, loadErr
		}
		seed = seedFromLoadedTrace(loaded, firstPrompt)
	}

	f, err := os.OpenFile(filePath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open trace file: %w", err)
	}
	return &TraceWriter{
		dir:         dir,
		stepsDir:    stepsDir,
		filePath:    filePath,
		file:        f,
		flushed:     true,
		nextSeq:     max(1, seed.lastSeq+1),
		meta:        seed.meta,
		firstPrompt: seed.firstPrompt,
		turns:       seed.turns,
		steps:       seed.steps,
		totalUsage:  seed.totalUsage,
		updatedAt:   seed.updatedAt,
	}, nil
}

// AddObserver registers a callback invoked outside internal locks after each appended JSONL event.
func (w *TraceWriter) AddObserver(obs TraceObserver) (unsubscribe func()) {
	if w == nil || obs == nil {
		return func() {}
	}
	w.mu.Lock()
	w.nextObserverID++
	id := w.nextObserverID
	w.observers = append(w.observers, traceObserverEntry{id: id, fn: obs})
	w.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() { w.removeObserver(id) })
	}
}

func (w *TraceWriter) removeObserver(id uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.observers = slices.DeleteFunc(w.observers, func(entry traceObserverEntry) bool {
		return entry.id == id
	})
}

// Dir returns the session trace directory path.
func (w *TraceWriter) Dir() string { return w.dir }

// FilePath returns the path to the session trace.jsonl file.
func (w *TraceWriter) FilePath() string { return w.filePath }

// LastSeq returns the highest sequence number assigned so far (0 if none).
func (w *TraceWriter) LastSeq() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.nextSeq - 1
}

// SetDumpLLMRequests enables or disables writing full per-call request JSON files under llm_calls/.
func (w *TraceWriter) SetDumpLLMRequests(enabled bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.dumpLLMRequests = enabled
}

// PrepareStepScript writes a numbered, replayable TypeScript file for a code
// step and returns its full script path, output file path, and relative script path.
func (w *TraceWriter) PrepareStepScript(turn, step int, intent, code string) (scriptPath, outPath, relScript string, err error) {
	base := fmt.Sprintf("%03d_%s", step, slugifyIntent(intent))
	scriptName, outName := base+".ts", base+".out.txt"
	scriptPath = filepath.Join(w.stepsDir, scriptName)
	outPath = filepath.Join(w.stepsDir, outName)
	relScript = filepath.ToSlash(filepath.Join("steps", scriptName))

	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.ensureFlushedLocked(); err != nil {
		return "", "", "", err
	}
	hasPrelude, err := w.ensureStepPreludeLocked()
	if err != nil {
		return "", "", "", err
	}
	scriptBody := formatStepScript(turn, step, intent, code, hasPrelude)
	if err := os.WriteFile(scriptPath, []byte(scriptBody), 0o600); err != nil {
		return "", "", "", fmt.Errorf("write step script: %w", err)
	}
	return scriptPath, outPath, relScript, nil
}

// RecordStepResult writes the full scrubbed execution output to outPath and appends a code_step event.
func (w *TraceWriter) RecordStepResult(turn, step int, intent, relScript, outPath string, res ExecResult) error {
	return w.RecordCallStepResult("", turn, step, intent, relScript, outPath, res)
}

// RecordCallStepResult writes the scrubbed step output to outPath and appends
// a code_step event linked to toolUseID for context artifact hydration.
func (w *TraceWriter) RecordCallStepResult(toolUseID string, turn, step int, intent, relScript, outPath string, res ExecResult) error {
	scrubbedOut := scrub.ScrubText(res.Stdout)
	scrubbedErr := scrub.ScrubText(res.Stderr)
	if outPath != "" {
		if err := w.writeStepOutput(outPath, formatStepOutputFile(res, scrubbedOut, scrubbedErr)); err != nil {
			return err
		}
	}

	ts := time.Now().UTC()
	ev := codeStepEvent{
		Type: "code_step", TS: ts.Format(time.RFC3339Nano), Turn: turn, Step: step,
		ToolUseID:    scrub.ScrubText(strings.TrimSpace(toolUseID)),
		Intent:       scrub.ScrubText(singleLine(intent)),
		Script:       relScript,
		OutFile:      w.relativeTracePath(outPath),
		OutputBytes:  len(scrubbedOut) + len(scrubbedErr),
		ExitCode:     res.ExitCode,
		DurationMS:   res.Duration.Milliseconds(),
		TimedOut:     res.TimedOut,
		Truncated:    res.Truncated,
		ChangedFiles: slices.Clone(res.ChangedFiles),
	}
	return w.appendEvent(func() (any, error) {
		w.steps, w.turns, w.updatedAt = max(w.steps, step), max(w.turns, turn), ts
		return ev, nil
	}, false)
}

// RecordFileEdit scrubs path/tool ID metadata and appends a file_edit event to trace.jsonl.
func (w *TraceWriter) RecordFileEdit(rec FileEditRecord) error {
	ts := time.Now().UTC()
	rec.ToolUseID = scrub.ScrubText(strings.TrimSpace(rec.ToolUseID))
	rec.Path = scrub.ScrubText(strings.TrimSpace(rec.Path))
	return w.appendEvent(func() (any, error) {
		w.steps, w.turns, w.updatedAt = max(w.steps, rec.Step), max(w.turns, rec.Turn), ts
		return fileEditEvent{Type: "file_edit", TS: ts.Format(time.RFC3339Nano), FileEditRecord: rec}, nil
	}, false)
}

func (w *TraceWriter) writeStepOutput(outPath, body string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.ensureFlushedLocked(); err != nil {
		return err
	}
	if err := os.WriteFile(outPath, []byte(body), 0o600); err != nil {
		return fmt.Errorf("write step output: %w", err)
	}
	return nil
}

// RecordUserMessage appends a user_message event to trace.jsonl.
func (w *TraceWriter) RecordUserMessage(turn int, text, wireText string) error {
	ts := time.Now().UTC()
	scrubbedText := scrub.ScrubText(text)
	scrubbedWire := ""
	if wireText != "" && wireText != text {
		scrubbedWire = scrub.ScrubText(wireText)
	}
	return w.appendEvent(func() (any, error) {
		seq := w.nextSeq
		w.nextSeq++
		if w.firstPrompt == "" {
			w.firstPrompt = scrubbedText
		}
		w.turns, w.updatedAt = max(w.turns, turn), ts
		return userMessageEvent{
			Type: "user_message", TS: ts.Format(time.RFC3339Nano),
			Seq: seq, Turn: turn, Text: scrubbedText, WireText: scrubbedWire,
		}, nil
	}, false)
}

// RecordAssistantMessage scrubs message text and appends an assistant_message event to trace.jsonl.
func (w *TraceWriter) RecordAssistantMessage(turn int, msg model.Message) error {
	ts := time.Now().UTC()
	scrubbed := scrubMessage(msg)
	return w.appendEvent(func() (any, error) {
		seq := w.nextSeq
		w.nextSeq++
		w.turns, w.updatedAt = max(w.turns, turn), ts
		return assistantMessageEvent{
			Type: "assistant_message", TS: ts.Format(time.RFC3339Nano),
			Seq: seq, Turn: turn, Model: w.meta.Model, ReasoningEffort: w.meta.ReasoningEffort, Message: scrubbed,
		}, nil
	}, false)
}

// RecordToolResults scrubs tool result blocks and appends a tool_results event to trace.jsonl.
func (w *TraceWriter) RecordToolResults(turn int, blocks []model.Block) error {
	ts := time.Now().UTC()
	scrubbed := scrubMessage(model.Message{Role: model.RoleUser, Blocks: blocks}).Blocks
	return w.appendEvent(func() (any, error) {
		seq := w.nextSeq
		w.nextSeq++
		w.turns, w.updatedAt = max(w.turns, turn), ts
		return toolResultsEvent{
			Type: "tool_results", TS: ts.Format(time.RFC3339Nano), Seq: seq, Turn: turn, Blocks: scrubbed,
		}, nil
	}, false)
}

// RecordTurnSummary appends a turn_summary event to trace.jsonl and updates summary.json.
func (w *TraceWriter) RecordTurnSummary(turn, steps int, usage model.Usage, stopReason, errText string) error {
	ts := time.Now().UTC()
	scrubbedErr := scrub.ScrubText(errText)
	return w.appendEvent(func() (any, error) {
		w.turns, w.updatedAt = max(w.turns, turn), ts
		w.totalUsage.Add(usage)
		return turnSummaryEvent{
			Type: "turn_summary", TS: ts.Format(time.RFC3339Nano),
			Turn: turn, Steps: steps, Usage: usage, StopReason: stopReason, Error: scrubbedErr,
		}, nil
	}, true)
}

// RecordCompaction appends a compaction checkpoint event to trace.jsonl and updates summary.json.
func (w *TraceWriter) RecordCompaction(rec CompactionRecord) error {
	if strings.TrimSpace(rec.Summary) == "" {
		return errors.New("compaction summary is required")
	}
	ts := time.Now().UTC()
	rec.Summary = scrub.ScrubText(rec.Summary)
	if rec.Usage != nil {
		u := *rec.Usage
		rec.Usage = &u
	}
	return w.appendEvent(func() (any, error) {
		if rec.Seq <= 0 {
			rec.Seq = w.nextSeq
			w.nextSeq++
		} else if rec.Seq >= w.nextSeq {
			w.nextSeq = rec.Seq + 1
		}
		if rec.Usage != nil {
			w.totalUsage.Add(*rec.Usage)
		}
		w.turns, w.updatedAt = max(w.turns, rec.Turn), ts
		return compactionEvent{Type: "compaction", TS: ts.Format(time.RFC3339Nano), CompactionRecord: rec}, nil
	}, true)
}

// RecordCompartment scrubs fidelity tiers, appends a compartment event to trace.jsonl,
// and refreshes summary.json immediately when summarizer token usage is recorded.
func (w *TraceWriter) RecordCompartment(seg Compartment) error {
	if seg.ID <= 0 {
		return errors.New("compartment id must be positive")
	}
	if strings.TrimSpace(seg.P1) == "" {
		return errors.New("compartment P1 text is required")
	}
	ts := time.Now().UTC()
	seg.P1, seg.P2 = scrub.ScrubText(seg.P1), scrub.ScrubText(seg.P2)
	seg.P3, seg.P4 = scrub.ScrubText(seg.P3), scrub.ScrubText(seg.P4)
	seg.Model = scrub.ScrubText(strings.TrimSpace(seg.Model))
	seg.ReasoningEffort = scrub.ScrubText(strings.TrimSpace(seg.ReasoningEffort))
	if seg.Usage != nil {
		copied := *seg.Usage
		seg.Usage = &copied
	}
	return w.appendEvent(func() (any, error) {
		if seg.Usage != nil {
			w.totalUsage.Add(*seg.Usage)
		}
		w.turns, w.updatedAt = max(w.turns, seg.Turn), ts
		return compartmentEvent{Type: "compartment", TS: ts.Format(time.RFC3339Nano), Compartment: seg}, nil
	}, seg.Usage != nil)
}

// RecordModelChange appends a model_change event to trace.jsonl and updates session metadata.
func (w *TraceWriter) RecordModelChange(rec ModelChangeRecord) error {
	if strings.TrimSpace(rec.Model) == "" {
		return errors.New("model name is required for model_change")
	}
	ts := time.Now().UTC()
	rec.Provider = scrub.ScrubText(strings.TrimSpace(rec.Provider))
	rec.Model = scrub.ScrubText(strings.TrimSpace(rec.Model))
	rec.ReasoningEffort = scrub.ScrubText(strings.TrimSpace(rec.ReasoningEffort))
	return w.appendEvent(func() (any, error) {
		if rec.Provider != "" {
			w.meta.Provider = rec.Provider
		}
		w.meta.Model, w.meta.ReasoningEffort = rec.Model, rec.ReasoningEffort
		w.turns, w.updatedAt = max(w.turns, rec.Turn), ts
		return modelChangeEvent{Type: "model_change", TS: ts.Format(time.RFC3339Nano), ModelChangeRecord: rec}, nil
	}, true)
}

// Close flushes summary.json (if trace output was flushed) and closes the underlying trace.jsonl file.
func (w *TraceWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.flushed && !w.closed && w.file != nil {
		_ = w.writeSessionSummaryLocked()
	}
	w.closed, w.pendingStart, w.pendingPrompt = true, nil, nil
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

func (w *TraceWriter) ensureFlushedLocked() error {
	if w.closed || (w.flushed && w.file == nil) {
		return errors.New("trace writer is closed")
	}
	if w.flushed {
		return nil
	}
	if err := os.MkdirAll(w.stepsDir, 0o700); err != nil {
		return fmt.Errorf("create trace steps dir: %w", err)
	}
	if len(w.pendingPrompt) > 0 {
		promptPath := filepath.Join(w.dir, promptSnapshotFile)
		if err := writeAtomicPrivateFile(w.dir, ".prompt-*.tmp", promptPath, w.pendingPrompt); err != nil {
			return fmt.Errorf("write %s: %w", promptSnapshotFile, err)
		}
		w.pendingPrompt = nil
	}
	if len(w.pendingStart) > 0 {
		if _, statErr := os.Stat(w.filePath); errors.Is(statErr, os.ErrNotExist) {
			if err := writeAtomicPrivateFile(w.dir, ".trace-init-*.tmp", w.filePath, w.pendingStart); err != nil {
				return fmt.Errorf("write trace event: %w", err)
			}
			w.pendingStart = nil
		}
	}
	f, err := os.OpenFile(w.filePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open trace file: %w", err)
	}
	if len(w.pendingStart) > 0 {
		if _, err := f.Write(w.pendingStart); err != nil {
			_ = f.Close()
			return fmt.Errorf("write trace event: %w", err)
		}
		w.pendingStart = nil
	}
	w.file, w.flushed = f, true
	return nil
}

func (w *TraceWriter) appendJSONLine(v any) error {
	return w.appendEvent(func() (any, error) { return v, nil }, false)
}

func (w *TraceWriter) appendEvent(build func() (any, error), updateSummary bool) error {
	w.mu.Lock()
	if err := w.ensureFlushedLocked(); err != nil {
		w.mu.Unlock()
		return err
	}
	ev, err := build()
	if err != nil {
		w.mu.Unlock()
		return err
	}
	rawPayload, err := json.Marshal(ev)
	if err != nil {
		w.mu.Unlock()
		return fmt.Errorf("marshal trace event: %w", err)
	}
	if _, err := w.file.Write(append(bytes.Clone(rawPayload), '\n')); err != nil {
		w.mu.Unlock()
		return fmt.Errorf("write trace event: %w", err)
	}
	if updateSummary {
		_ = w.writeSessionSummaryLocked()
	}
	sessionID := w.meta.SessionID
	var observers []TraceObserver
	if len(w.observers) > 0 {
		observers = make([]TraceObserver, len(w.observers))
		for i, entry := range w.observers {
			observers[i] = entry.fn
		}
	}
	w.mu.Unlock()

	if len(observers) == 0 {
		return nil
	}
	eventType, turn, step, seq := extractObservationFields(ev, rawPayload)
	for _, obs := range observers {
		obs(TraceObservation{
			SessionID: sessionID, EventType: eventType, Turn: turn, Step: step, Seq: seq,
			RawJSON: bytes.Clone(rawPayload),
		})
	}
	return nil
}

func (w *TraceWriter) relativeTracePath(path string) string {
	if path == "" {
		return ""
	}
	rel, err := filepath.Rel(w.dir, path)
	if err != nil || strings.HasPrefix(rel, "..") {
		return path
	}
	return filepath.ToSlash(rel)
}
