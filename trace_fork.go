// trace_fork.go implements v2-compatible session trace forking:
//   - Copies a validated prefix (full clone, BeforeTurn, UpToTurn, or UpToSeq) into a new session trace.
//   - Rejects cuts that split an incomplete assistant tool_call / tool_result pair with ErrInvalidForkBoundary.
//   - Copies steps/_prelude.ts and referenced step/LLM artifacts under EvalSymlinks confinement,
//     writes rewritten prompt.json, v2 trace.jsonl, and atomic summary.json.
package hyperion

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"hyperion/model"
)

// ErrInvalidForkBoundary is returned by ForkTrace when the requested fork boundary
// splits an incomplete assistant tool_call / tool_result pair.
var ErrInvalidForkBoundary = errors.New("hyperion: fork boundary splits an incomplete tool call pair")

// ForkTraceOptions configures how ForkTrace copies a prefix of an existing session trace
// into a new v2 session directory. At most one of BeforeTurn, UpToTurn, or UpToSeq may be > 0.
type ForkTraceOptions struct {
	TargetTraceRoot string // Defaults to sourceTraceRoot
	NewSessionID    string // Auto-generated if empty
	WorkDir         string // Defaults to parent's WorkDir
	BeforeTurn      int    // > 0: keeps turns < BeforeTurn (BeforeTurn == 1 produces a valid 0-turn fork)
	UpToTurn        int    // > 0: inclusive turn cut (keeps turns <= UpToTurn)
	UpToSeq         int    // > 0: inclusive seq cut; rejects mid-tool-pair cuts with ErrInvalidForkBoundary
}

type parsedForkLine struct {
	raw            []byte
	eventType      string
	turn           int
	msgSeq         int
	hasMsgSeq      bool
	scriptRel      string
	outFileRel     string
	reqFileRel     string
	attachmentRels []string
}

// ForkTrace copies a validated prefix of sourceSessionID under sourceTraceRoot into a new
// v2 session trace readable by LoadTrace, InspectTrace, ListTraces, ReplayTrace, and ResumeSession.
func ForkTrace(sourceTraceRoot, sourceSessionID string, opts ForkTraceOptions) (loc TracedSessionLocation, retErr error) {
	if err := validateForkBoundaryOpts(opts); err != nil {
		return TracedSessionLocation{}, err
	}
	sourceDir, _, sourceTracePath, err := validateTraceSession(sourceTraceRoot, sourceSessionID)
	if err != nil {
		return TracedSessionLocation{}, err
	}

	targetRoot := cmp.Or(strings.TrimSpace(opts.TargetTraceRoot), sourceTraceRoot)
	newSessionID := cmp.Or(strings.TrimSpace(opts.NewSessionID), generateSessionID())
	targetDir, targetStepsDir, targetTracePath, err := validateTraceSession(targetRoot, newSessionID)
	if err != nil {
		return TracedSessionLocation{}, err
	}
	if filepath.Clean(targetDir) == filepath.Clean(sourceDir) {
		return TracedSessionLocation{}, fmt.Errorf("hyperion: fork target session %q matches source session", newSessionID)
	}

	sourceMeta, lines, err := readSourceTraceForFork(sourceTracePath, sourceSessionID)
	if err != nil {
		return TracedSessionLocation{}, err
	}

	kept := selectForkLines(lines, opts)
	forkedFromTurn, forkedFromSeq, err := validateAndMeasureForkPrefix(kept, opts)
	if err != nil {
		return TracedSessionLocation{}, err
	}

	effectiveWorkDir := cmp.Or(strings.TrimSpace(opts.WorkDir), sourceMeta.WorkDir)
	effectiveGitHead := sourceMeta.GitHead
	if strings.TrimSpace(opts.WorkDir) != "" && !SameWorkDir(opts.WorkDir, sourceMeta.WorkDir) {
		effectiveGitHead = detectGitHead(effectiveWorkDir)
	}

	if err := os.MkdirAll(targetRoot, 0o700); err != nil {
		return TracedSessionLocation{}, fmt.Errorf("create target trace root: %w", err)
	}
	if err := os.Mkdir(targetDir, 0o700); err != nil {
		return TracedSessionLocation{}, fmt.Errorf("create target session dir: %w", err)
	}
	createdTarget := true
	defer func() {
		if retErr != nil && createdTarget {
			_ = os.RemoveAll(targetDir)
		}
	}()
	if err := os.MkdirAll(targetStepsDir, 0o700); err != nil {
		return TracedSessionLocation{}, fmt.Errorf("create target steps dir: %w", err)
	}

	if err := copyForkArtifacts(sourceDir, targetDir, kept); err != nil {
		return TracedSessionLocation{}, err
	}
	if err := copyForkPromptSnapshot(sourceDir, targetDir, newSessionID, effectiveWorkDir); err != nil {
		return TracedSessionLocation{}, err
	}

	forkedMeta := sourceMeta
	forkedMeta.SessionID = newSessionID
	forkedMeta.WorkDir = effectiveWorkDir
	forkedMeta.GitHead = effectiveGitHead
	forkedMeta.ParentSessionID = sourceMeta.SessionID
	forkedMeta.ForkedFromSeq = forkedFromSeq
	forkedMeta.ForkedFromTurn = forkedFromTurn

	if err := writeForkedTraceFile(targetDir, targetTracePath, forkedMeta, kept); err != nil {
		return TracedSessionLocation{}, err
	}
	summary, err := finalizeForkSummary(targetRoot, targetDir, targetTracePath, newSessionID)
	if err != nil {
		return TracedSessionLocation{}, err
	}
	return TracedSessionLocation{
		SessionSummary: summary,
		TraceRoot:      targetRoot,
	}, nil
}

func validateForkBoundaryOpts(opts ForkTraceOptions) error {
	if opts.BeforeTurn < 0 || opts.UpToTurn < 0 || opts.UpToSeq < 0 {
		return errors.New("hyperion: fork boundary values must be non-negative")
	}
	cuts := 0
	if opts.BeforeTurn > 0 {
		cuts++
	}
	if opts.UpToTurn > 0 {
		cuts++
	}
	if opts.UpToSeq > 0 {
		cuts++
	}
	if cuts > 1 {
		return errors.New("hyperion: BeforeTurn, UpToTurn, and UpToSeq are mutually exclusive")
	}
	return nil
}

func readSourceTraceForFork(tracePath, sourceSessionID string) (SessionMeta, []parsedForkLine, error) {
	f, err := os.Open(tracePath)
	if err != nil {
		return SessionMeta{}, nil, fmt.Errorf("open source trace file: %w", err)
	}
	defer f.Close()

	var (
		foundStart bool
		startMeta  SessionMeta
		lines      []parsedForkLine
		autoSeq    int
		pendingErr error
	)
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, traceScanInitBytes), traceScanMaxBytes)

	for lineNum := 1; scanner.Scan(); lineNum++ {
		raw := bytes.TrimSpace(scanner.Bytes())
		if len(raw) == 0 {
			continue
		}
		if pendingErr != nil {
			return SessionMeta{}, nil, pendingErr
		}
		isStart, meta, parsed, parseErr := parseForkLine(bytes.Clone(raw), &autoSeq)
		if parseErr != nil {
			pendingErr = fmt.Errorf("parse source trace line %d: %w", lineNum, parseErr)
			continue
		}
		if isStart {
			foundStart = true
			startMeta = meta
			continue
		}
		lines = append(lines, parsed)
	}
	if err := scanner.Err(); err != nil {
		return SessionMeta{}, nil, fmt.Errorf("scan source trace file: %w", err)
	}
	if !foundStart {
		return SessionMeta{}, nil, errors.New("hyperion: source trace missing session_start")
	}
	startMeta.SessionID = firstNonEmpty(startMeta.SessionID, sourceSessionID)
	return startMeta, lines, nil
}

func parseForkLine(raw []byte, autoSeq *int) (isStart bool, startMeta SessionMeta, parsed parsedForkLine, err error) {
	var env struct {
		Type string `json:"type"`
		Turn int    `json:"turn"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return false, SessionMeta{}, parsedForkLine{}, err
	}
	if env.Type == "session_start" {
		var ev sessionStartEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return false, SessionMeta{}, parsedForkLine{}, err
		}
		return true, ev.SessionMeta, parsedForkLine{}, nil
	}

	parsed = parsedForkLine{
		raw:       raw,
		eventType: env.Type,
		turn:      env.Turn,
	}
	switch env.Type {
	case "user_message":
		var ev userMessageEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return false, SessionMeta{}, parsedForkLine{}, err
		}
		parsed.turn = ev.Turn
		parsed.hasMsgSeq = true
		parsed.msgSeq = resolveForkSeq(ev.Seq, autoSeq)
		for _, att := range ev.Attachments {
			if trimmed := strings.TrimSpace(att.Path); trimmed != "" {
				parsed.attachmentRels = append(parsed.attachmentRels, trimmed)
			}
		}
	case "assistant_message":
		var ev assistantMessageEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return false, SessionMeta{}, parsedForkLine{}, err
		}
		parsed.turn = ev.Turn
		parsed.hasMsgSeq = true
		parsed.msgSeq = resolveForkSeq(ev.Seq, autoSeq)
	case "tool_results":
		var ev toolResultsEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return false, SessionMeta{}, parsedForkLine{}, err
		}
		parsed.turn = ev.Turn
		parsed.hasMsgSeq = true
		parsed.msgSeq = resolveForkSeq(ev.Seq, autoSeq)
	case "compaction":
		var ev compactionEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return false, SessionMeta{}, parsedForkLine{}, err
		}
		parsed.turn = ev.Turn
		parsed.hasMsgSeq = true
		parsed.msgSeq = resolveForkSeq(ev.Seq, autoSeq)
	case "code_step":
		var ev codeStepEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return false, SessionMeta{}, parsedForkLine{}, err
		}
		parsed.turn = ev.Turn
		parsed.scriptRel = ev.Script
		parsed.outFileRel = ev.OutFile
	case "llm_call":
		var ev llmCallEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return false, SessionMeta{}, parsedForkLine{}, err
		}
		parsed.turn = ev.Turn
		parsed.reqFileRel = ev.RequestFile
	}
	return false, SessionMeta{}, parsed, nil
}

func resolveForkSeq(explicit int, autoSeq *int) int {
	if explicit > 0 {
		*autoSeq = max(*autoSeq, explicit)
		return explicit
	}
	*autoSeq++
	return *autoSeq
}

func selectForkLines(lines []parsedForkLine, opts ForkTraceOptions) []parsedForkLine {
	var kept []parsedForkLine
	switch {
	case opts.BeforeTurn > 0 || opts.UpToTurn > 0:
		maxTurn := opts.UpToTurn
		if opts.BeforeTurn > 0 {
			maxTurn = opts.BeforeTurn - 1
		}
		kept = selectForkLinesByTurn(lines, maxTurn)
	case opts.UpToSeq > 0:
		kept = selectForkLinesBySeq(lines, opts.UpToSeq)
	default:
		kept = lines
	}
	return dropForkSessionEndLines(kept)
}

// dropForkSessionEndLines discards session_end events from a fork prefix: they
// summarise the parent session and would contradict the forked child trace. The
// child regenerates its own session_end from its accumulated totals on Close.
func dropForkSessionEndLines(lines []parsedForkLine) []parsedForkLine {
	kept := make([]parsedForkLine, 0, len(lines))
	for _, line := range lines {
		if line.eventType == "session_end" {
			continue
		}
		kept = append(kept, line)
	}
	return kept
}

func selectForkLinesByTurn(lines []parsedForkLine, maxTurn int) []parsedForkLine {
	kept := make([]parsedForkLine, 0, len(lines))
	for _, line := range lines {
		if maxTurn == 0 {
			if line.eventType == "model_change" && line.turn == 0 {
				kept = append(kept, line)
			}
			continue
		}
		if line.turn <= maxTurn {
			kept = append(kept, line)
		}
	}
	return kept
}

func selectForkLinesBySeq(lines []parsedForkLine, upToSeq int) []parsedForkLine {
	lastKeptIdx := -1
	for i, line := range lines {
		if line.hasMsgSeq && line.msgSeq <= upToSeq {
			lastKeptIdx = i
		}
	}
	if lastKeptIdx < 0 {
		return selectForkLinesByTurn(lines, 0)
	}
	endIdx := lastKeptIdx + 1
	cutTurn := lines[lastKeptIdx].turn
	for endIdx < len(lines) {
		next := lines[endIdx]
		if next.eventType == "turn_summary" && next.turn == cutTurn {
			endIdx++
			continue
		}
		break
	}
	return lines[:endIdx]
}

func validateAndMeasureForkPrefix(kept []parsedForkLine, opts ForkTraceOptions) (forkedFromTurn, forkedFromSeq int, err error) {
	probe := &LoadedTrace{ToolArtifacts: make(map[string]ArchivedOutputRef)}
	proj := newTraceProjection()
	var firstPrompt string
	for _, line := range kept {
		if applyErr := applyTraceLine("", line.raw, probe, proj, &firstPrompt); applyErr != nil {
			return 0, 0, fmt.Errorf("replay fork prefix: %w", applyErr)
		}
	}
	hasCut := opts.BeforeTurn > 0 || opts.UpToTurn > 0 || opts.UpToSeq > 0
	if hasCut && hasIncompleteToolPairTail(proj.entries) {
		return 0, 0, ErrInvalidForkBoundary
	}
	return probe.Turns, proj.lastSeq, nil
}

func hasIncompleteToolPairTail(entries []projectedMessageEntry) bool {
	if len(entries) == 0 {
		return false
	}
	last := entries[len(entries)-1]
	if last.msg.Role == model.RoleAssistant && hasToolCall(last.msg) {
		return true
	}
	if !last.isToolResult || len(entries) < 2 {
		return false
	}
	prev := entries[len(entries)-2]
	if prev.msg.Role != model.RoleAssistant || !hasToolCall(prev.msg) {
		return false
	}
	answered := make(map[string]struct{}, len(last.msg.Blocks))
	for _, blk := range last.msg.Blocks {
		if blk.Kind == model.BlockToolResult && blk.ToolUseID != "" {
			answered[blk.ToolUseID] = struct{}{}
		}
	}
	for _, blk := range prev.msg.Blocks {
		if blk.Kind == model.BlockToolCall && blk.ID != "" {
			if _, ok := answered[blk.ID]; !ok {
				return true
			}
		}
	}
	return false
}

func copyForkArtifacts(sourceDir, targetDir string, kept []parsedForkLine) error {
	absSrcDir, err := filepath.Abs(sourceDir)
	if err != nil {
		return fmt.Errorf("resolve source trace dir: %w", err)
	}
	realSrcRoot, err := filepath.EvalSymlinks(absSrcDir)
	if err != nil {
		return fmt.Errorf("eval source trace symlinks: %w", err)
	}
	absDstDir, err := filepath.Abs(targetDir)
	if err != nil {
		return fmt.Errorf("resolve target trace dir: %w", err)
	}
	realDstRoot, err := filepath.EvalSymlinks(absDstDir)
	if err != nil {
		return fmt.Errorf("eval target trace symlinks: %w", err)
	}

	copied := make(map[string]struct{})
	copyOne := func(relOrAbs string) error {
		trimmed := strings.TrimSpace(relOrAbs)
		if trimmed == "" {
			return nil
		}
		if _, done := copied[trimmed]; done {
			return nil
		}
		copied[trimmed] = struct{}{}
		return copyConfinedTraceArtifact(sourceDir, realSrcRoot, realDstRoot, trimmed)
	}

	if err := copyOne(filepath.ToSlash(filepath.Join("steps", stepPreludeFileName))); err != nil {
		return err
	}
	for _, line := range kept {
		if err := copyOne(line.scriptRel); err != nil {
			return err
		}
		if err := copyOne(line.outFileRel); err != nil {
			return err
		}
		if err := copyOne(line.reqFileRel); err != nil {
			return err
		}
		for _, attRel := range line.attachmentRels {
			if filepath.IsAbs(attRel) || strings.HasPrefix(filepath.ToSlash(attRel), "/") {
				continue
			}
			if err := copyOne(attRel); err != nil {
				return err
			}
		}
	}
	return nil
}

func copyConfinedTraceArtifact(sourceDir, realSrcRoot, realDstRoot, relOrAbs string) error {
	resolvedSrc, ok := resolveTraceArtifact(sourceDir, relOrAbs)
	if !ok {
		return nil
	}
	srcInfo, err := os.Stat(resolvedSrc)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat source trace artifact %q: %w", relOrAbs, err)
	}
	if !srcInfo.Mode().IsRegular() {
		return nil
	}
	relDst := filepath.Clean(filepath.FromSlash(relOrAbs))
	if filepath.IsAbs(relOrAbs) {
		relFromSrc, relErr := filepath.Rel(realSrcRoot, resolvedSrc)
		if relErr != nil {
			return nil
		}
		relDst = relFromSrc
	}
	dstPath := filepath.Join(realDstRoot, relDst)
	if !isStrictlyWithinDir(realDstRoot, dstPath) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
		return fmt.Errorf("create target artifact dir: %w", err)
	}
	raw, err := os.ReadFile(resolvedSrc)
	if err != nil {
		return fmt.Errorf("read source trace artifact %q: %w", relDst, err)
	}
	if err := os.WriteFile(dstPath, raw, 0o600); err != nil {
		return fmt.Errorf("write target trace artifact %q: %w", relDst, err)
	}
	return nil
}

func copyForkPromptSnapshot(sourceDir, targetDir, newSessionID, workDir string) error {
	snap, err := loadPromptSnapshot(sourceDir)
	if err != nil {
		return err
	}
	if snap == nil {
		return nil
	}
	snap.SessionID = newSessionID
	snap.WorkDir = workDir
	encoded, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal forked prompt snapshot: %w", err)
	}
	promptPath := filepath.Join(targetDir, promptSnapshotFile)
	if err := writeAtomicPrivateFile(targetDir, ".prompt-*.tmp", promptPath, append(encoded, '\n')); err != nil {
		return fmt.Errorf("write forked %s: %w", promptSnapshotFile, err)
	}
	return nil
}

func writeForkedTraceFile(targetDir, targetTracePath string, meta SessionMeta, kept []parsedForkLine) error {
	startEv := sessionStartEvent{
		Type:        "session_start",
		TS:          nowUTC(),
		Version:     TraceFormatVersion,
		SessionMeta: meta,
	}
	startLine, err := json.Marshal(startEv)
	if err != nil {
		return fmt.Errorf("marshal forked session_start: %w", err)
	}
	var buf bytes.Buffer
	buf.Write(startLine)
	buf.WriteByte('\n')
	for _, line := range kept {
		buf.Write(line.raw)
		buf.WriteByte('\n')
	}
	if err := writeAtomicPrivateFile(targetDir, ".trace-*.tmp", targetTracePath, buf.Bytes()); err != nil {
		return fmt.Errorf("write forked trace file: %w", err)
	}
	return nil
}

func finalizeForkSummary(targetRoot, targetDir, targetTracePath, newSessionID string) (SessionSummary, error) {
	loaded, firstPrompt, err := loadTrace(targetRoot, newSessionID)
	if err != nil {
		return SessionSummary{}, fmt.Errorf("verify forked trace: %w", err)
	}
	traceStat, err := os.Stat(targetTracePath)
	if err != nil {
		return SessionSummary{}, fmt.Errorf("stat forked trace file: %w", err)
	}
	updatedAt := loaded.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = traceStat.ModTime().UTC()
	}
	summary := SessionSummary{
		SessionID:       loaded.Meta.SessionID,
		ParentSessionID: loaded.Meta.ParentSessionID,
		Provider:        loaded.Meta.Provider,
		Model:           loaded.Meta.Model,
		WorkDir:         loaded.Meta.WorkDir,
		Turns:           loaded.Turns,
		Steps:           loaded.Steps,
		FirstPrompt:     firstPrompt,
		GitHead:         loaded.Meta.GitHead,
		LastPrompt:      loaded.LastPrompt,
		TouchedFiles:    slices.Clone(loaded.TouchedFiles),
		StepIntents:     slices.Clone(loaded.StepIntents),
		TotalUsage:      loaded.TotalUsage,
		UpdatedAt:       updatedAt,
	}
	persisted := persistedSessionSummary{
		SessionSummary: summary,
		TraceSize:      traceStat.Size(),
	}
	encoded, err := json.MarshalIndent(persisted, "", "  ")
	if err != nil {
		return SessionSummary{}, fmt.Errorf("marshal forked summary: %w", err)
	}
	summaryPath := filepath.Join(targetDir, summaryFileName)
	if err := writeAtomicPrivateFile(targetDir, ".summary-*.tmp", summaryPath, append(encoded, '\n')); err != nil {
		return SessionSummary{}, fmt.Errorf("write forked summary: %w", err)
	}
	return summary, nil
}
