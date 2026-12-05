package hyperion

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"hyperion/internal/scrub"
	"hyperion/model"
)

// SavePromptSnapshot scrubs sensitive prompt strings and persists <dir>/prompt.json
// (or buffers it in memory until a lazy TraceWriter flushes on the first event).
func (w *TraceWriter) SavePromptSnapshot(snap PromptSnapshot) error {
	snap.SystemPrompt = scrub.ScrubText(snap.SystemPrompt)
	snap.RuntimeDecls = scrub.ScrubText(snap.RuntimeDecls)
	snap.SDKDecls = scrub.ScrubText(snap.SDKDecls)

	encoded, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal prompt snapshot: %w", err)
	}
	encoded = append(encoded, '\n')

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errors.New("trace writer is closed")
	}
	if !w.flushed {
		w.pendingPrompt = encoded
		return nil
	}
	path := filepath.Join(w.dir, promptSnapshotFile)
	if err := writeAtomicPrivateFile(w.dir, ".prompt-*.tmp", path, encoded); err != nil {
		return fmt.Errorf("write %s: %w", promptSnapshotFile, err)
	}
	return nil
}

// LoadPromptSnapshot reads <dir>/prompt.json if present (or returns the buffered
// snapshot if the writer has not yet flushed), returning (nil, nil) when missing.
func (w *TraceWriter) LoadPromptSnapshot() (*PromptSnapshot, error) {
	w.mu.Lock()
	dir := w.dir
	flushed := w.flushed
	pending := w.pendingPrompt
	w.mu.Unlock()

	if !flushed && len(pending) > 0 {
		var snap PromptSnapshot
		if err := json.Unmarshal(pending, &snap); err != nil {
			return nil, fmt.Errorf("parse prompt snapshot: %w", err)
		}
		return &snap, nil
	}
	return loadPromptSnapshot(dir)
}

// RecordHostCall scrubs host call arguments, output previews, and errors, then
// appends a host_call event to trace.jsonl.
func (w *TraceWriter) RecordHostCall(rec HostCallRecord) error {
	rec.Args = scrubRawJSON(rec.Args)
	rec.ResultPreview = scrub.ScrubText(rec.ResultPreview)
	rec.Error = scrub.ScrubText(rec.Error)

	return w.appendJSONLine(hostCallEvent{
		Type:           "host_call",
		TS:             nowUTC(),
		HostCallRecord: rec,
	})
}

// RecordLLMCall scrubs the request and error, optionally writes the full snapshot
// to <dir>/llm_calls/call_<NNN>.json when DumpLLMRequests is enabled, and appends
// a compact llm_call event to trace.jsonl.
func (w *TraceWriter) RecordLLMCall(snap LLMCallSnapshot) error {
	if snap.TS == "" {
		snap.TS = nowUTC()
	}
	if snap.CacheHitRatio == 0 {
		snap.CacheHitRatio = snap.Usage.CacheHitRatio()
	}
	snap.Request = scrubRequest(snap.Request)
	snap.Error = scrub.ScrubText(snap.Error)

	w.mu.Lock()
	dump := w.dumpLLMRequests
	snap.Model = scrub.ScrubText(firstNonEmpty(snap.Model, snap.Request.Model, w.meta.Model))
	snap.ReasoningEffort = scrub.ScrubText(firstNonEmpty(snap.ReasoningEffort, snap.Request.ReasoningEffort, w.meta.ReasoningEffort))
	if snap.Model != "" {
		w.meta.Model = snap.Model
	}
	w.mu.Unlock()

	var relFile string
	if dump {
		fileName := fmt.Sprintf("call_%03d.json", snap.CallSeq)
		relFile = filepath.ToSlash(filepath.Join(llmCallsDirName, fileName))
		snap.RequestFile = relFile

		encoded, err := json.MarshalIndent(snap, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal llm call snapshot: %w", err)
		}
		encoded = append(encoded, '\n')

		callsDir := filepath.Join(w.dir, llmCallsDirName)
		fullPath := filepath.Join(callsDir, fileName)
		if err := w.writePrivateFile(callsDir, fullPath, encoded); err != nil {
			return err
		}
	}

	ts := parseTraceTimestamp(snap.TS)
	return w.appendEvent(func() (any, error) {
		w.turns = max(w.turns, snap.Turn)
		if !ts.IsZero() && ts.After(w.updatedAt) {
			w.updatedAt = ts
		}
		return llmCallEvent{
			Type:            "llm_call",
			TS:              snap.TS,
			CallSeq:         snap.CallSeq,
			Turn:            snap.Turn,
			Step:            snap.Step,
			Model:           snap.Model,
			ReasoningEffort: snap.ReasoningEffort,
			RequestFile:     relFile,
			MessageCount:    len(snap.Request.Messages),
			DurationMS:      snap.DurationMS,
			Usage:           snap.Usage,
			CacheHitRatio:   snap.CacheHitRatio,
			StopReason:      snap.StopReason,
			Error:           snap.Error,
		}, nil
	}, false)
}

func (w *TraceWriter) writePrivateFile(ensureDir, path string, content []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.ensureFlushedLocked(); err != nil {
		return err
	}
	if ensureDir != "" {
		if err := os.MkdirAll(ensureDir, 0o700); err != nil {
			return fmt.Errorf("create trace dir: %w", err)
		}
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	return nil
}

func applyInspectLLMCall(dir string, raw []byte, out *SessionInspection, proj *traceProjection) error {
	var ev llmCallEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return err
	}
	out.Meta.Model = firstNonEmpty(ev.Model, out.Meta.Model)
	out.Meta.ReasoningEffort = firstNonEmpty(ev.ReasoningEffort, out.Meta.ReasoningEffort)

	snap := LLMCallSnapshot{
		CallSeq:         ev.CallSeq,
		Turn:            ev.Turn,
		Step:            ev.Step,
		TS:              ev.TS,
		DurationMS:      ev.DurationMS,
		Model:           firstNonEmpty(ev.Model, out.Meta.Model),
		ReasoningEffort: firstNonEmpty(ev.ReasoningEffort, out.Meta.ReasoningEffort),
		StopReason:      ev.StopReason,
		Usage:           ev.Usage,
		CacheHitRatio:   ev.CacheHitRatio,
		Error:           ev.Error,
		RequestFile:     ev.RequestFile,
	}

	var loadedFull *LLMCallSnapshot
	if ev.RequestFile != "" {
		full, err := loadLLMCallSnapshot(dir, ev.RequestFile)
		if err != nil {
			return err
		}
		loadedFull = full
	}
	if loadedFull != nil {
		snap.Request = loadedFull.Request
	} else {
		snap.Request = reconstructOutboundRequest(out, proj, snap.Model, snap.ReasoningEffort)
	}

	out.LLMCalls = append(out.LLMCalls, snap)
	snapCopy := snap
	usage := snap.Usage
	out.Events = append(out.Events, InspectedEvent{
		Type:            ev.Type,
		TS:              ev.TS,
		Turn:            snap.Turn,
		Step:            snap.Step,
		Model:           snap.Model,
		ReasoningEffort: snap.ReasoningEffort,
		DurationMS:      snap.DurationMS,
		Usage:           &usage,
		StopReason:      snap.StopReason,
		Error:           snap.Error,
		LLMCall:         &snapCopy,
	})
	return nil
}

func reconstructOutboundRequest(out *SessionInspection, proj *traceProjection, modelName, reasoningEffort string) model.Request {
	req := model.Request{
		SessionID:       out.Meta.SessionID,
		Model:           modelName,
		ReasoningEffort: reasoningEffort,
		Messages:        cloneModelMessages(proj.buildMessages()),
	}
	if out.Prompt != nil {
		req.System = out.Prompt.SystemPrompt
		req.Tools = append([]model.ToolDef(nil), out.Prompt.Tools...)
	}
	return req
}

func cloneModelMessages(msgs []model.Message) []model.Message {
	if len(msgs) == 0 {
		return nil
	}
	out := make([]model.Message, len(msgs))
	for i, msg := range msgs {
		out[i] = model.Message{
			Role:   msg.Role,
			Blocks: append([]model.Block(nil), msg.Blocks...),
		}
	}
	return out
}

func loadPromptSnapshot(dir string) (*PromptSnapshot, error) {
	resolved, ok := resolveTraceArtifact(dir, promptSnapshotFile)
	if !ok {
		return nil, nil
	}
	raw, err := os.ReadFile(resolved)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read prompt snapshot: %w", err)
	}
	var snap PromptSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil, fmt.Errorf("parse prompt snapshot: %w", err)
	}
	return &snap, nil
}

func loadLLMCallSnapshot(dir, relPath string) (*LLMCallSnapshot, error) {
	resolved, ok := resolveTraceArtifact(dir, relPath)
	if !ok {
		return nil, nil
	}
	raw, err := os.ReadFile(resolved)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read llm call snapshot %q: %w", relPath, err)
	}
	var snap LLMCallSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil, fmt.Errorf("parse llm call snapshot %q: %w", relPath, err)
	}
	return &snap, nil
}

func readTraceArtifact(dir, relOrAbs string) string {
	resolved, ok := resolveTraceArtifact(dir, relOrAbs)
	if !ok {
		return ""
	}
	content, _, ok := readBoundedRegularFile(resolved, maxInspectArtifactBytes)
	if !ok {
		return ""
	}
	return content
}

// resolveTraceArtifact confines artifact reads strictly within EvalSymlinks(dir),
// rejecting directory paths, .. traversals, symlinks escaping dir, and outside-dir absolute paths.
func resolveTraceArtifact(dir, relOrAbs string) (string, bool) {
	if strings.TrimSpace(dir) == "" || strings.TrimSpace(relOrAbs) == "" {
		return "", false
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", false
	}
	realRoot, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		return "", false
	}
	rootStat, err := os.Stat(realRoot)
	if err != nil || !rootStat.IsDir() {
		return "", false
	}

	candidate := filepath.Join(realRoot, filepath.FromSlash(relOrAbs))
	if filepath.IsAbs(relOrAbs) {
		candidate = filepath.Clean(relOrAbs)
	}

	if _, lstatErr := os.Lstat(candidate); errors.Is(lstatErr, os.ErrNotExist) {
		return resolveMissingArtifactWithinRoot(realRoot, candidate)
	} else if lstatErr != nil {
		return "", false
	}

	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil || !isStrictlyWithinDir(realRoot, resolved) {
		return "", false
	}
	targetStat, err := os.Stat(resolved)
	if err != nil || !targetStat.Mode().IsRegular() {
		return "", false
	}
	return resolved, true
}

func resolveMissingArtifactWithinRoot(realRoot, candidate string) (string, bool) {
	cur := candidate
	var missing []string
	for {
		_, lstatErr := os.Lstat(cur)
		if lstatErr == nil {
			return joinResolvedAncestor(realRoot, cur, missing)
		}
		if !errors.Is(lstatErr, os.ErrNotExist) {
			return "", false
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		missing = append(missing, filepath.Base(cur))
		cur = parent
	}
}

func joinResolvedAncestor(realRoot, existingAncestor string, missingReverse []string) (string, bool) {
	realAncestor, err := filepath.EvalSymlinks(existingAncestor)
	if err != nil {
		return "", false
	}
	if realAncestor != realRoot && !isStrictlyWithinDir(realRoot, realAncestor) {
		return "", false
	}
	parts := make([]string, 0, 1+len(missingReverse))
	parts = append(parts, realAncestor)
	for i := len(missingReverse) - 1; i >= 0; i-- {
		parts = append(parts, missingReverse[i])
	}
	joined := filepath.Join(parts...)
	if !isStrictlyWithinDir(realRoot, joined) {
		return "", false
	}
	return joined, true
}

func isStrictlyWithinDir(realRoot, target string) bool {
	rel, err := filepath.Rel(realRoot, target)
	if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func scrubRequest(req model.Request) model.Request {
	req.System = scrub.ScrubText(req.System)
	if len(req.Messages) == 0 {
		return req
	}
	msgs := make([]model.Message, len(req.Messages))
	for i, msg := range req.Messages {
		msgs[i] = scrubMessage(msg)
	}
	req.Messages = msgs
	return req
}

func scrubRawJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	scrubbed := []byte(scrub.ScrubText(string(raw)))
	if json.Valid(scrubbed) {
		return scrubbed
	}
	return raw
}
