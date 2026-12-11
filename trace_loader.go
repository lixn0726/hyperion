package hyperion

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"hyperion/internal/scrub"
	"hyperion/model"
)

const (
	traceScanInitBytes   = 64 * 1024
	traceScanMaxBytes    = 4 * 1024 * 1024
	traceTailWindowBytes = 64 * 1024
	traceHeadCheckBytes  = 8 * 1024
)

// LoadedTrace holds reconstructed session state loaded from a trace.jsonl file.
type LoadedTrace struct {
	Version           int
	Meta              SessionMeta
	Messages          []model.Message    // projected: compaction checkpoint + tail (legacy/inspect semantics)
	Transcript        []SequencedMessage // full append-only history, never compacted away
	Tail              []SequencedMessage // post-compaction tail only (alias of SequencedMessages)
	SequencedMessages []SequencedMessage // post-compaction tail only (kept for compatibility)
	LatestCompaction  *CompactionRecord
	Compartments      []Compartment
	SessionEnvHeader  string
	ToolArtifacts     map[string]ArchivedOutputRef
	Turns             int
	Steps             int
	LLMCalls          int
	LastSeq           int
	Compactions       int
	TotalUsage        model.Usage
	UpdatedAt         time.Time
	LastPrompt        string
	TouchedFiles      []string
	StepIntents       []string
}

// LoadTrace reconstructs session metadata, conversation history, step/turn counters,
// and cumulative usage from <rootDir>/<sessionID>/trace.jsonl.
// It ignores a truncated final JSON line and trims any trailing unpaired assistant tool call.
func LoadTrace(rootDir, sessionID string) (*LoadedTrace, error) {
	loaded, _, err := loadTrace(rootDir, sessionID)
	return loaded, err
}

type traceLineEnvelope struct {
	Type string `json:"type"`
	TS   string `json:"ts"`
}

type projectedMessageEntry struct {
	seq          int
	isToolResult bool
	msg          model.Message
}

type traceProjection struct {
	entries          []projectedMessageEntry
	autoSeq          int
	lastSeq          int
	unansweredIdx    int
	latestCompaction *CompactionRecord
}

func newTraceProjection() *traceProjection {
	return &traceProjection{unansweredIdx: -1}
}

func (p *traceProjection) resolveSeq(explicit int) int {
	if explicit > 0 {
		p.autoSeq, p.lastSeq = max(p.autoSeq, explicit), max(p.lastSeq, explicit)
		return explicit
	}
	p.autoSeq++
	p.lastSeq = max(p.lastSeq, p.autoSeq)
	return p.autoSeq
}

func (p *traceProjection) appendUser(explicitSeq int, msg model.Message) int {
	seq := p.resolveSeq(explicitSeq)
	p.entries = append(p.entries, projectedMessageEntry{seq: seq, msg: msg})
	p.unansweredIdx = len(p.entries) - 1
	return seq
}

func (p *traceProjection) appendAssistant(explicitSeq int, msg model.Message) int {
	seq := p.resolveSeq(explicitSeq)
	p.entries = append(p.entries, projectedMessageEntry{seq: seq, msg: msg})
	p.unansweredIdx = -1
	return seq
}

func (p *traceProjection) appendToolResults(explicitSeq int, msg model.Message) int {
	seq := p.resolveSeq(explicitSeq)
	p.entries = append(p.entries, projectedMessageEntry{seq: seq, isToolResult: true, msg: msg})
	p.unansweredIdx = -1
	return seq
}

func (p *traceProjection) applyCompaction(rec CompactionRecord) int {
	seq := p.resolveSeq(rec.Seq)
	rec.Seq = seq
	p.latestCompaction = &rec
	if p.unansweredIdx < 0 || p.unansweredIdx >= len(p.entries) {
		p.unansweredIdx = -1
		return seq
	}
	retainNone := rec.FirstKeptSeq <= 0 || rec.FirstKeptSeq >= seq
	if retainNone || p.entries[p.unansweredIdx].seq < rec.FirstKeptSeq {
		p.unansweredIdx = -1
	}
	return seq
}

func (p *traceProjection) rollbackUnansweredOnError() {
	if p.unansweredIdx >= 0 && p.unansweredIdx < len(p.entries) {
		p.entries = p.entries[:p.unansweredIdx]
		p.unansweredIdx = -1
	}
}

func (p *traceProjection) buildMessages() []model.Message {
	if p.latestCompaction == nil {
		out := make([]model.Message, len(p.entries))
		for i, e := range p.entries {
			out[i] = e.msg
		}
		return out
	}
	c := p.latestCompaction
	out := make([]model.Message, 0, 1+len(p.entries))
	out = append(out, model.Message{
		Role:   model.RoleUser,
		Blocks: []model.Block{{Kind: model.BlockText, Text: FormatCompactionCheckpoint(c.Summary)}},
	})
	for _, entry := range p.keptEntriesAfterCompaction(c) {
		out = append(out, entry.msg)
	}
	return out
}

func (p *traceProjection) buildTailSequencedMessages() []SequencedMessage {
	if p.latestCompaction == nil {
		out := make([]SequencedMessage, len(p.entries))
		for i, e := range p.entries {
			out[i] = SequencedMessage{Seq: e.seq, Msg: cloneMessage(e.msg)}
		}
		return out
	}
	kept := p.keptEntriesAfterCompaction(p.latestCompaction)
	out := make([]SequencedMessage, len(kept))
	for i, e := range kept {
		out[i] = SequencedMessage{Seq: e.seq, Msg: cloneMessage(e.msg)}
	}
	return out
}

// buildTranscriptSequencedMessages returns every projected entry in seq order,
// regardless of compaction watermarks.
func (p *traceProjection) buildTranscriptSequencedMessages() []SequencedMessage {
	out := make([]SequencedMessage, len(p.entries))
	for i, e := range p.entries {
		out[i] = SequencedMessage{Seq: e.seq, Msg: cloneMessage(e.msg)}
	}
	return out
}

func (p *traceProjection) keptEntriesAfterCompaction(c *CompactionRecord) []projectedMessageEntry {
	retainNone := c.FirstKeptSeq <= 0 || c.FirstKeptSeq >= c.Seq
	kept := make([]projectedMessageEntry, 0, len(p.entries))
	skippedLeadingToolResults := false
	for _, e := range p.entries {
		if (retainNone && e.seq <= c.Seq) || (!retainNone && e.seq < c.FirstKeptSeq) {
			continue
		}
		if !skippedLeadingToolResults && e.isToolResult {
			continue
		}
		skippedLeadingToolResults = true
		kept = append(kept, e)
	}
	return kept
}

func loadTrace(rootDir, sessionID string) (*LoadedTrace, string, error) {
	dir, _, filePath, err := validateTraceSession(rootDir, sessionID)
	if err != nil {
		return nil, "", err
	}
	f, err := os.Open(filePath)
	if err != nil {
		return nil, "", fmt.Errorf("open trace file: %w", err)
	}
	defer f.Close()

	fileStat, err := f.Stat()
	if err != nil {
		return nil, "", fmt.Errorf("stat trace file: %w", err)
	}

	loaded := &LoadedTrace{ToolArtifacts: make(map[string]ArchivedOutputRef)}
	proj := newTraceProjection()
	var firstPrompt string
	var pendingErr error
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, traceScanInitBytes), traceScanMaxBytes)

	for lineNum := 1; scanner.Scan(); lineNum++ {
		raw := bytes.TrimSpace(scanner.Bytes())
		if len(raw) == 0 {
			continue
		}
		// Defer returning a parse error by one non-empty line so a truncated tail from a crash is tolerated.
		if pendingErr != nil {
			return nil, "", pendingErr
		}
		if err := applyTraceLine(dir, raw, loaded, proj, &firstPrompt); err != nil {
			pendingErr = fmt.Errorf("parse trace line %d: %w", lineNum, err)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, "", fmt.Errorf("scan trace file: %w", err)
	}

	finalizeLoadedTrace(loaded, proj, sessionID, fileStat.ModTime().UTC())
	if pendingErr == nil && fileStat.Size() > 0 {
		if digest, ok := computeTraceEdgeDigest(f, fileStat.Size()); ok {
			storeTraceWriterSeed(filePath, fileStat.Size(), fileStat.ModTime().UnixNano(), digest, seedFromLoadedTrace(loaded, firstPrompt))
		}
	}
	return loaded, firstPrompt, nil
}

func finalizeLoadedTrace(loaded *LoadedTrace, proj *traceProjection, sessionID string, fallbackTime time.Time) {
	loaded.Meta.SessionID = firstNonEmpty(loaded.Meta.SessionID, sessionID)
	loaded.Meta.GitHead = scrub.ScrubText(loaded.Meta.GitHead)
	loaded.LastPrompt = scrub.ScrubText(loaded.LastPrompt)
	loaded.TouchedFiles = scrubbedMetadataList(loaded.TouchedFiles, maxSummaryTouchedFiles)
	loaded.StepIntents = scrubbedMetadataList(loaded.StepIntents, maxSummaryStepIntents)
	if loaded.UpdatedAt.IsZero() {
		loaded.UpdatedAt = fallbackTime
	}
	loaded.LastSeq = proj.lastSeq
	if proj.latestCompaction != nil {
		compCopy := *proj.latestCompaction
		if compCopy.Usage != nil {
			usageCopy := *compCopy.Usage
			compCopy.Usage = &usageCopy
		}
		loaded.LatestCompaction = &compCopy
	}
	loaded.Messages = proj.buildMessages()
	loaded.SequencedMessages = proj.buildTailSequencedMessages()
	loaded.Transcript = proj.buildTranscriptSequencedMessages()
	loaded.Tail = CloneSequencedMessages(loaded.SequencedMessages)

	if n := len(loaded.Messages); n > 0 && loaded.Messages[n-1].Role == model.RoleAssistant && hasToolCall(loaded.Messages[n-1]) {
		loaded.Messages = loaded.Messages[:n-1]
	}
	if n := len(loaded.SequencedMessages); n > 0 && loaded.SequencedMessages[n-1].Msg.Role == model.RoleAssistant && hasToolCall(loaded.SequencedMessages[n-1].Msg) {
		loaded.SequencedMessages = loaded.SequencedMessages[:n-1]
		loaded.Tail = CloneSequencedMessages(loaded.SequencedMessages)
	}
	if n := len(loaded.Transcript); n > 0 && loaded.Transcript[n-1].Msg.Role == model.RoleAssistant && hasToolCall(loaded.Transcript[n-1].Msg) {
		loaded.Transcript = loaded.Transcript[:n-1]
	}
}

func applyTraceLine(traceDir string, raw []byte, loaded *LoadedTrace, proj *traceProjection, firstPrompt *string) error {
	var env traceLineEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return err
	}
	if ts, err := time.Parse(time.RFC3339Nano, env.TS); err == nil && ts.After(loaded.UpdatedAt) {
		loaded.UpdatedAt = ts
	}

	switch env.Type {
	case "session_start":
		var ev sessionStartEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return err
		}
		loaded.Version, loaded.Meta = ev.Version, ev.SessionMeta
	case "user_message":
		return applyLoadedUserMessage(traceDir, raw, loaded, proj, firstPrompt)
	case "assistant_message":
		var ev assistantMessageEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return err
		}
		proj.appendAssistant(ev.Seq, ev.Message)
		loaded.Turns = max(loaded.Turns, ev.Turn)
		loaded.Meta.Model = firstNonEmpty(ev.Model, loaded.Meta.Model)
		loaded.Meta.ReasoningEffort = firstNonEmpty(ev.ReasoningEffort, loaded.Meta.ReasoningEffort)
	case "tool_results":
		var ev toolResultsEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return err
		}
		proj.appendToolResults(ev.Seq, model.Message{Role: model.RoleUser, Blocks: ev.Blocks})
		loaded.Turns = max(loaded.Turns, ev.Turn)
	case "compaction":
		var ev compactionEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return err
		}
		proj.applyCompaction(ev.CompactionRecord)
		loaded.Compactions++
		loaded.Turns = max(loaded.Turns, ev.Turn)
		if ev.Usage != nil {
			loaded.TotalUsage.Add(*ev.Usage)
		}
	case "compartment":
		return applyLoadedCompartment(raw, loaded)
	case "model_change":
		var ev modelChangeEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return err
		}
		loaded.Meta.Provider = firstNonEmpty(ev.Provider, loaded.Meta.Provider)
		loaded.Meta.Model = firstNonEmpty(ev.Model, loaded.Meta.Model)
		loaded.Meta.ReasoningEffort = ev.ReasoningEffort
		loaded.Turns = max(loaded.Turns, ev.Turn)
	case "mode_change":
		var ev modeChangeEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return err
		}
		if ev.SafetyMode != "" {
			loaded.Meta.SafetyMode = ev.SafetyMode
		}
		if ev.SandboxRuntime != "" {
			loaded.Meta.SandboxRuntime = ev.SandboxRuntime
		}
		if ev.Sandbox != nil {
			loaded.Meta.Sandbox = mergeModeChangeSandbox(loaded.Meta.Sandbox, *ev.Sandbox)
		}
		loaded.Turns = max(loaded.Turns, ev.Turn)
	case "llm_call":
		var ev llmCallEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return err
		}
		loaded.LLMCalls = max(loaded.LLMCalls, max(1, ev.CallSeq))
		loaded.Turns = max(loaded.Turns, ev.Turn)
		loaded.Meta.Model = firstNonEmpty(ev.Model, loaded.Meta.Model)
		loaded.Meta.ReasoningEffort = firstNonEmpty(ev.ReasoningEffort, loaded.Meta.ReasoningEffort)
	case "code_step":
		return applyLoadedCodeStep(raw, loaded)
	case "file_edit":
		return applyLoadedFileEdit(raw, loaded)
	case "turn_summary":
		var ev turnSummaryEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return err
		}
		loaded.Turns = max(loaded.Turns, ev.Turn)
		loaded.TotalUsage.Add(ev.Usage)
		if ev.Error != "" {
			proj.rollbackUnansweredOnError()
		}
	}
	return nil
}

// mergeModeChangeSandbox applies a mode_change sandbox spec onto the session meta accumulated
// so far. The filesystem mode is merged monotonically instead of being overwritten so a replay
// write gate built from meta can never be fooled by a session that briefly switched to
// read-only: once a session has been observed as workspace-rw it stays writable.
func mergeModeChangeSandbox(current, next SandboxSpec) SandboxSpec {
	merged := next
	merged.Filesystem = mergeModeChangeFilesystem(current.Filesystem, next.Filesystem)
	return merged
}

// mergeModeChangeFilesystem resolves the filesystem mode for a mode_change event:
//   - an empty next mode inherits the current value, so partial spec updates never clear it;
//   - workspace-rw is never downgraded to workspace-ro (a temporary -read-only switch must not
//     disguise a writable session as read-only);
//   - workspace-ro upgrades to workspace-rw, and any other mode wins as recorded.
func mergeModeChangeFilesystem(current, next string) string {
	cur, nxt := strings.TrimSpace(current), strings.TrimSpace(next)
	switch {
	case nxt == "":
		return cur
	case cur == FilesystemWorkspaceRW && nxt == FilesystemWorkspaceRO:
		return cur
	default:
		return nxt
	}
}

func applyLoadedUserMessage(traceDir string, raw []byte, loaded *LoadedTrace, proj *traceProjection, firstPrompt *string) error {
	var ev userMessageEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return err
	}
	if *firstPrompt == "" {
		*firstPrompt = ev.Text
	}
	if scrubbedText := scrub.ScrubText(ev.Text); scrubbedText != "" {
		loaded.LastPrompt = scrubbedText
	}
	wireOrRaw := firstNonEmpty(ev.WireText, ev.Text)
	if loaded.SessionEnvHeader == "" {
		loaded.SessionEnvHeader, _ = extractSessionEnvHeader(wireOrRaw)
	}
	blocks := make([]model.Block, 0, 1+len(ev.Attachments))
	if wireOrRaw != "" || len(ev.Attachments) == 0 {
		blocks = append(blocks, model.Block{Kind: model.BlockText, Text: wireOrRaw})
	}
	if traceDir != "" {
		for _, att := range ev.Attachments {
			blk, err := loadAttachmentBlock(traceDir, att)
			if err != nil {
				return err
			}
			blocks = append(blocks, blk)
		}
	}
	proj.appendUser(ev.Seq, model.Message{Role: model.RoleUser, Blocks: blocks})
	loaded.Turns = max(loaded.Turns, ev.Turn)
	return nil
}

func loadAttachmentBlock(traceDir string, att UserAttachmentRef) (model.Block, error) {
	relPath := strings.TrimSpace(att.Path)
	if relPath == "" {
		return model.Block{}, errors.New("empty attachment path")
	}
	if filepath.IsAbs(relPath) || strings.HasPrefix(filepath.ToSlash(relPath), "/") {
		return model.Block{}, fmt.Errorf("attachment path %q must be relative", att.Path)
	}
	cleanRel := filepath.Clean(filepath.FromSlash(relPath))
	if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) || filepath.IsAbs(cleanRel) {
		return model.Block{}, fmt.Errorf("attachment path %q escapes trace directory", att.Path)
	}

	absDir, err := filepath.Abs(traceDir)
	if err != nil {
		return model.Block{}, fmt.Errorf("resolve trace dir: %w", err)
	}
	realRoot, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		return model.Block{}, fmt.Errorf("eval trace dir symlinks: %w", err)
	}
	candidate := filepath.Join(realRoot, cleanRel)
	if !isStrictlyWithinDir(realRoot, candidate) {
		return model.Block{}, fmt.Errorf("attachment path %q escapes trace directory", att.Path)
	}

	if _, lstatErr := os.Lstat(candidate); errors.Is(lstatErr, os.ErrNotExist) {
		return model.Block{
			Kind: model.BlockText,
			Text: fmt.Sprintf("[missing image attachment: %s]", att.Path),
		}, nil
	} else if lstatErr != nil {
		return model.Block{}, fmt.Errorf("stat attachment %q: %w", att.Path, lstatErr)
	}

	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return model.Block{}, fmt.Errorf("resolve attachment %q: %w", att.Path, err)
	}
	if !isStrictlyWithinDir(realRoot, resolved) {
		return model.Block{}, fmt.Errorf("attachment path %q escapes trace directory", att.Path)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return model.Block{}, fmt.Errorf("stat attachment %q: %w", att.Path, err)
	}
	if !info.Mode().IsRegular() {
		return model.Block{}, fmt.Errorf("attachment %q is not a regular file", att.Path)
	}
	rawBytes, err := os.ReadFile(resolved)
	if err != nil {
		return model.Block{}, fmt.Errorf("read attachment %q: %w", att.Path, err)
	}
	return model.Block{
		Kind:      model.BlockImage,
		MediaType: att.MediaType,
		Data:      base64.StdEncoding.EncodeToString(rawBytes),
	}, nil
}

func applyLoadedCompartment(raw []byte, loaded *LoadedTrace) error {
	var ev compartmentEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return err
	}
	seg := ev.Compartment
	if seg.Usage != nil {
		copied := *seg.Usage
		seg.Usage = &copied
		loaded.TotalUsage.Add(copied)
	}
	loaded.Compartments = append(loaded.Compartments, seg)
	loaded.Turns = max(loaded.Turns, ev.Turn)
	return nil
}

func applyLoadedCodeStep(raw []byte, loaded *LoadedTrace) error {
	var ev codeStepEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return err
	}
	if ev.ToolUseID != "" && ev.OutFile != "" {
		if loaded.ToolArtifacts == nil {
			loaded.ToolArtifacts = make(map[string]ArchivedOutputRef)
		}
		loaded.ToolArtifacts[ev.ToolUseID] = ArchivedOutputRef{OutFile: ev.OutFile, ByteCount: ev.OutputBytes}
	}
	loaded.Steps, loaded.Turns = max(loaded.Steps, ev.Step), max(loaded.Turns, ev.Turn)
	loaded.StepIntents = appendUniqueMetadata(loaded.StepIntents, singleLine(ev.Intent), maxSummaryStepIntents)
	for _, path := range ev.ChangedFiles {
		loaded.TouchedFiles = appendUniqueMetadata(loaded.TouchedFiles, path, maxSummaryTouchedFiles)
	}
	return nil
}

func applyLoadedFileEdit(raw []byte, loaded *LoadedTrace) error {
	var ev fileEditEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return err
	}
	loaded.Steps, loaded.Turns = max(loaded.Steps, ev.Step), max(loaded.Turns, ev.Turn)
	loaded.TouchedFiles = appendUniqueMetadata(loaded.TouchedFiles, ev.Path, maxSummaryTouchedFiles)
	return nil
}

// sanitizeTraceTail removes a truncated final JSON line left by a crash so
// subsequent appends to trace.jsonl keep the file valid JSONL.
// For healthy traces > 64 KiB, it validates the header and trailing 64 KiB window in O(1) I/O.
func sanitizeTraceTail(filePath string) error {
	healthy, err := hasHealthyTraceTail(filePath)
	if err != nil || healthy {
		return err
	}
	return scanAndRepairTraceTail(filePath)
}

func hasHealthyTraceTail(filePath string) (bool, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return false, fmt.Errorf("open trace file for tail check: %w", err)
	}
	defer f.Close()

	fileStat, err := f.Stat()
	if err != nil {
		return false, fmt.Errorf("stat trace file for tail check: %w", err)
	}
	size := fileStat.Size()
	if size == 0 {
		return true, nil
	}
	if size <= traceTailWindowBytes || !hasValidTraceHeader(f, size) {
		return false, nil
	}

	tailBuf := make([]byte, traceTailWindowBytes)
	if _, err := io.ReadFull(io.NewSectionReader(f, size-traceTailWindowBytes, traceTailWindowBytes), tailBuf); err != nil {
		return false, nil
	}
	if tailBuf[len(tailBuf)-1] != '\n' {
		return false, nil
	}
	firstNL := bytes.IndexByte(tailBuf, '\n')
	if firstNL < 0 || firstNL == len(tailBuf)-1 {
		return false, nil
	}
	return allCompleteLinesValidJSON(tailBuf[firstNL+1:]), nil
}

func hasValidTraceHeader(f *os.File, size int64) bool {
	headBuf := make([]byte, min(size, int64(traceHeadCheckBytes)))
	if _, err := io.ReadFull(io.NewSectionReader(f, 0, int64(len(headBuf))), headBuf); err != nil {
		return false
	}
	if nl := bytes.IndexByte(headBuf, '\n'); nl >= 0 {
		firstLine := bytes.TrimSpace(headBuf[:nl])
		return len(firstLine) > 0 && json.Valid(firstLine)
	}
	trimmed := bytes.TrimLeft(headBuf, " \t\r\n")
	return len(trimmed) > 0 && trimmed[0] == '{'
}

func allCompleteLinesValidJSON(chunk []byte) bool {
	validLines := 0
	for len(chunk) > 0 {
		nl := bytes.IndexByte(chunk, '\n')
		if nl < 0 {
			return false
		}
		trimmed := bytes.TrimSpace(chunk[:nl])
		if len(trimmed) == 0 || !json.Valid(trimmed) {
			return false
		}
		validLines++
		chunk = chunk[nl+1:]
	}
	return validLines > 0
}

func scanAndRepairTraceTail(filePath string) error {
	f, err := os.OpenFile(filePath, os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open trace file for tail check: %w", err)
	}
	defer f.Close()

	reader := bufio.NewReader(f)
	var offset, lastValidEnd int64
	var pendingBadOffset int64 = -1
	endsWithNewline := true

	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			if err := checkTailLine(line, offset, &lastValidEnd, &pendingBadOffset, &endsWithNewline); err != nil {
				return err
			}
			offset += int64(len(line))
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return fmt.Errorf("read trace file: %w", readErr)
		}
	}

	if pendingBadOffset >= 0 {
		if err := f.Truncate(lastValidEnd); err != nil {
			return fmt.Errorf("truncate corrupt trace tail: %w", err)
		}
		return nil
	}
	if lastValidEnd > 0 && !endsWithNewline {
		if _, err := f.WriteAt([]byte{'\n'}, lastValidEnd); err != nil {
			return fmt.Errorf("append missing newline to trace: %w", err)
		}
	}
	return nil
}

func checkTailLine(line []byte, offset int64, lastValidEnd, pendingBadOffset *int64, endsWithNewline *bool) error {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return nil
	}
	if *pendingBadOffset >= 0 {
		return fmt.Errorf("corrupt non-final trace line before byte %d", offset)
	}
	if !json.Valid(trimmed) {
		*pendingBadOffset = offset
		return nil
	}
	*lastValidEnd = offset + int64(len(line))
	*endsWithNewline = line[len(line)-1] == '\n'
	return nil
}

func hasToolCall(msg model.Message) bool {
	for _, blk := range msg.Blocks {
		if blk.Kind == model.BlockToolCall {
			return true
		}
	}
	return false
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
