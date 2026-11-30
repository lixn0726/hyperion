// loop.go orchestrates the dual-loop turn runtime:
//   - Outer loop: runs TurnLifecycleHook, appends userPrompt, runs the inner loop, then drains queued followUp prompts.
//   - Inner loop: projects outbound context via Extensions, streams model steps, guards against truncated tool
//     calls, executes tool batches with forward-completed 1:1 tool_results, and consumes mid-turn steering.
package hydrion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"hydrion/internal/scrub"
	"hydrion/model"
)

const (
	defaultMaxSteps         = 20
	maxStepsSynthesisStop   = "max_steps_synthesized"
	maxStepsSynthesisPrompt = "[Step budget reached: do not call any more tools. Synthesize your complete, detailed final response now based on all evidence gathered so far.]"
)

// ErrMaxStepsReached indicates a turn hit Config.MaxSteps before the model produced a final reply.
var ErrMaxStepsReached = errors.New("hydrion: max steps reached")

// TurnOutcome classifies the terminal settlement status of a RunTurn invocation.
type TurnOutcome string

const (
	TurnCompleted TurnOutcome = "completed"
	TurnFailed    TurnOutcome = "failed"
	TurnCanceled  TurnOutcome = "canceled"
)

// EventKind classifies live progress events emitted during Session.RunTurn.
type EventKind string

const (
	EventTextDelta     EventKind = "text_delta"
	EventThinkingDelta EventKind = "thinking_delta"
	EventStepStart     EventKind = "step_start"
	EventStepChunk     EventKind = "step_chunk"
	EventStepEnd       EventKind = "step_end"
	EventHostCall      EventKind = "host_call"
	EventSteering      EventKind = "steering"
	EventFollowUp      EventKind = "follow_up"
	EventCompaction    EventKind = "compaction"
	EventUsage         EventKind = "usage"
	EventTurnStart     EventKind = "turn_start"
	EventTurnEnd       EventKind = "turn_end"
	EventToolStart     EventKind = "tool_start"
	EventToolEnd       EventKind = "tool_end"
)

// Event delivers real-time streaming updates from Session.RunTurn to callers and registered EventSinks.
type Event struct {
	Kind       EventKind
	Turn       int
	TurnID     string
	Step       int
	Prompt     string
	Text       string
	Intent     string
	Code       string
	ScriptPath string
	Stream     string
	Result     *ExecResult
	HostCall   *HostCallRecord
	Compaction *CompactionResult
	TurnUsage  model.Usage
	TotalUsage model.Usage
	ToolCallID string
	ToolName   string
	ToolInput  json.RawMessage
	ToolOutput string
	ToolError  bool
	DurationMS int64
	Outcome    TurnOutcome
	StopReason string
	Reply      string
	Error      string
}

// TurnResult summarizes one completed (or step-capped) RunTurn invocation.
type TurnResult struct {
	Turn       int
	TurnID     string
	Steps      int
	Reply      string
	StopReason string
	Outcome    TurnOutcome
	Usage      model.Usage
}

type eventSinkEntry struct {
	id uint64
	fn func(Event)
}

// AddEventSink subscribes sink to live Session events alongside per-turn onEvent callbacks.
// The returned unsubscribe function is idempotent and safe to call from any goroutine, including inside sink.
func (s *Session) AddEventSink(sink func(Event)) func() {
	if s == nil || sink == nil {
		return func() {}
	}
	s.sinkMu.Lock()
	s.nextSinkID++
	sinkID := s.nextSinkID
	s.eventSinks = append(s.eventSinks, eventSinkEntry{id: sinkID, fn: sink})
	s.sinkMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.sinkMu.Lock()
			s.eventSinks = slices.DeleteFunc(s.eventSinks, func(entry eventSinkEntry) bool {
				return entry.id == sinkID
			})
			s.sinkMu.Unlock()
		})
	}
}

func (s *Session) emitEvent(onEvent func(Event), ev Event) {
	if ev.TurnID == "" && ev.Turn > 0 {
		ev.TurnID = formatTurnID(ev.Turn)
	}
	if onEvent != nil {
		onEvent(ev)
	}
	if s == nil {
		return
	}
	s.sinkMu.RLock()
	sinks := slices.Clone(s.eventSinks)
	s.sinkMu.RUnlock()
	for _, entry := range sinks {
		entry.fn(ev)
	}
}

func formatTurnID(turn int) string {
	if turn <= 0 {
		return ""
	}
	return fmt.Sprintf("t%d", turn)
}

func classifyTurnOutcome(ctx context.Context, err error) TurnOutcome {
	if err == nil {
		return TurnCompleted
	}
	if errors.Is(err, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return TurnCanceled
	}
	return TurnFailed
}

// RunTurn appends userPrompt and runs the dual-loop runtime until no tool calls,
// steering messages, or queued follow-up prompts remain.
func (s *Session) RunTurn(ctx context.Context, userPrompt string, onEvent func(Event)) (res TurnResult, turnErr error) {
	release, err := s.beginOperation()
	if err != nil {
		return TurnResult{}, err
	}
	defer release()
	opCtx, endCancel := s.beginCancelable(ctx)
	defer endCancel()

	if strings.TrimSpace(userPrompt) == "" {
		return TurnResult{}, errors.New("hydrion: user prompt is empty")
	}

	candidateTurn := s.TurnCount() + 1
	effectivePrompt := userPrompt
	if err := s.extensions.BeforeTurn(opCtx, candidateTurn, &effectivePrompt); err != nil {
		return TurnResult{}, err
	}
	if strings.TrimSpace(effectivePrompt) == "" {
		return TurnResult{}, errors.New("hydrion: user prompt is empty")
	}

	turn := s.incrementTurn()
	turnID := formatTurnID(turn)
	s.setActiveTurnID(turnID)

	defer func() {
		if res.Turn == 0 {
			res.Turn = turn
		}
		res.TurnID = turnID
		res.Outcome = classifyTurnOutcome(opCtx, turnErr)
		s.extensions.AfterTurn(ctx, res, turnErr)
		var errText string
		if turnErr != nil {
			errText = scrub.ScrubText(turnErr.Error())
		}
		s.emitEvent(onEvent, Event{
			Kind:       EventTurnEnd,
			Turn:       turn,
			TurnID:     turnID,
			Step:       res.Steps,
			Outcome:    res.Outcome,
			StopReason: res.StopReason,
			Reply:      res.Reply,
			Error:      errText,
			TurnUsage:  res.Usage,
			TotalUsage: s.TotalUsage(),
		})
	}()

	s.emitEvent(onEvent, Event{
		Kind:   EventTurnStart,
		Turn:   turn,
		TurnID: turnID,
		Prompt: effectivePrompt,
	})

	wireContent := effectivePrompt
	// Inject workspace metadata only once before any conversation or compaction baseline exists
	// so retain-none compaction never re-injects <session_env> onto later turns.
	if s.shouldInjectSessionEnv() {
		wireContent = s.EffectiveSessionEnv() + "\n\n" + effectivePrompt
	}

	rollbackCheckpoint := s.messageSliceLen()
	s.appendUserText(turn, effectivePrompt, wireContent)

	var turnUsage model.Usage
	turnSteps := 0

	for {
		reply, stopReason, innerErr := s.runInnerLoop(opCtx, turn, &turnSteps, &turnUsage, rollbackCheckpoint, onEvent)
		if innerErr != nil {
			_ = s.trace.RecordTurnSummary(turn, turnSteps, turnUsage, stopReason, innerErr.Error())
			return TurnResult{
				Turn:       turn,
				TurnID:     turnID,
				Steps:      turnSteps,
				StopReason: stopReason,
				Outcome:    classifyTurnOutcome(opCtx, innerErr),
				Usage:      turnUsage,
			}, innerErr
		}

		nextPrompt, ok := s.queue.dequeueFollowUp()
		if !ok {
			_ = s.trace.RecordTurnSummary(turn, turnSteps, turnUsage, stopReason, "")
			return TurnResult{
				Turn:       turn,
				TurnID:     turnID,
				Steps:      turnSteps,
				Reply:      reply,
				StopReason: stopReason,
				Outcome:    TurnCompleted,
				Usage:      turnUsage,
			}, nil
		}

		s.emitEvent(onEvent, Event{
			Kind:   EventFollowUp,
			Turn:   turn,
			TurnID: turnID,
			Text:   nextPrompt,
		})
		rollbackCheckpoint = s.messageSliceLen()
		s.appendUserText(turn, nextPrompt, nextPrompt)
	}
}

func (s *Session) runInnerLoop(
	ctx context.Context,
	turn int,
	turnSteps *int,
	turnUsage *model.Usage,
	rollbackCheckpoint int,
	onEvent func(Event),
) (string, string, error) {
	for i := 0; i < s.cfg.MaxSteps; i++ {
		resp, err := s.streamStep(ctx, turn, onEvent)
		if err != nil {
			// Roll back unanswered user/steering/followUp entries in memory so consecutive user prompts
			// never dangle on retry, while preserving trace.jsonl entries on disk for diagnostics.
			s.rollbackMessages(rollbackCheckpoint)
			s.trimBaselineMessages(0)
			return "", "", err
		}
		rollbackCheckpoint = -1
		s.trimBaselineMessages(0)

		turnUsage.Add(resp.Usage)
		cumulativeUsage := s.addTotalUsage(resp.Usage)
		s.emitEvent(onEvent, Event{
			Kind:       EventUsage,
			Turn:       turn,
			TurnUsage:  *turnUsage,
			TotalUsage: cumulativeUsage,
		})

		s.appendAssistantMessage(turn, resp.Message)

		calls := extractToolCalls(resp.Message)
		if len(calls) == 0 {
			if steering := s.queue.drainSteering(); len(steering) > 0 {
				rollbackCheckpoint = s.messageSliceLen()
				s.appendSteeringMessages(turn, steering, onEvent)
				continue
			}
			return extractText(resp.Message), resp.StopReason, nil
		}

		var (
			results []model.Block
			execErr error
		)
		if isTruncatedStopReason(resp.StopReason) {
			// Never execute potentially truncated tool arguments when output hit max_tokens/length.
			results = truncatedToolCallResults(calls)
		} else {
			results, execErr = s.executeToolBatch(ctx, turn, calls, turnSteps, onEvent)
		}

		// Forward-complete 1:1 tool_results even on cancellation so assistant(N tool_calls) <-> user(N tool_results)
		// pairing stays valid for subsequent turns in the same session.
		s.appendToolResults(turn, results)
		if execErr != nil {
			return "", "", execErr
		}

		if steering := s.queue.drainSteering(); len(steering) > 0 {
			rollbackCheckpoint = s.messageSliceLen()
			s.appendSteeringMessages(turn, steering, onEvent)
		}
	}

	if !s.cfg.SynthesizeOnMaxSteps {
		return "", "max_steps", ErrMaxStepsReached
	}
	return s.runMaxStepsSynthesis(ctx, turn, turnUsage, onEvent)
}

func (s *Session) runMaxStepsSynthesis(
	ctx context.Context,
	turn int,
	turnUsage *model.Usage,
	onEvent func(Event),
) (string, string, error) {
	resp, err := s.streamSynthesisStep(ctx, turn, onEvent)
	s.trimBaselineMessages(0)
	if err != nil {
		return "", "", err
	}
	turnUsage.Add(resp.Usage)
	cumulativeUsage := s.addTotalUsage(resp.Usage)
	s.emitEvent(onEvent, Event{
		Kind:       EventUsage,
		Turn:       turn,
		TurnUsage:  *turnUsage,
		TotalUsage: cumulativeUsage,
	})
	synthMsg := sanitizeSynthesisMessage(resp.Message)
	s.appendAssistantMessage(turn, synthMsg)
	return extractText(synthMsg), maxStepsSynthesisStop, nil
}

func sanitizeSynthesisMessage(msg model.Message) model.Message {
	kept := make([]model.Block, 0, len(msg.Blocks))
	for _, blk := range msg.Blocks {
		if blk.Kind != model.BlockToolCall {
			kept = append(kept, blk)
		}
	}
	if len(kept) == 0 {
		kept = []model.Block{{Kind: model.BlockText, Text: ""}}
	}
	return model.Message{Role: model.RoleAssistant, Blocks: kept}
}

func (s *Session) streamStep(ctx context.Context, turn int, onEvent func(Event)) (model.Response, error) {
	return s.streamStepWith(ctx, turn, s.activeTools(), "", onEvent)
}

func (s *Session) streamSynthesisStep(ctx context.Context, turn int, onEvent func(Event)) (model.Response, error) {
	return s.streamStepWith(ctx, turn, nil, maxStepsSynthesisPrompt, onEvent)
}

func (s *Session) streamStepWith(
	ctx context.Context,
	turn int,
	tools []model.ToolDef,
	transientPrompt string,
	onEvent func(Event),
) (model.Response, error) {
	client, modelName, reasoningEffort := s.activeModelConfig()
	msgs := s.snapshotMessages()
	if transientPrompt != "" {
		msgs = append(msgs, SequencedMessage{
			Seq: s.peekNextSeq(msgs),
			Msg: model.Message{
				Role:   model.RoleUser,
				Blocks: []model.Block{{Kind: model.BlockText, Text: transientPrompt}},
			},
		})
	}
	call := OutboundCall{
		Turn:            turn,
		Model:           modelName,
		System:          s.systemPrompt,
		Messages:        msgs,
		LastInputTokens: s.lastInputTokens,
		LastResponseAt:  s.lastResponseAt,
		OnCompacted: func(res CompactionResult) {
			s.lastInputTokens = 0
			resCopy := res
			s.emitEvent(onEvent, Event{
				Kind:       EventCompaction,
				Turn:       turn,
				Compaction: &resCopy,
			})
		},
	}
	if err := s.extensions.BeforeModelCall(ctx, &call); err != nil {
		return model.Response{}, err
	}
	if s.contextMgr != nil {
		s.recordBaselineState(s.contextMgr.HasBaseline())
	}

	s.llmCalls++
	callSeq := s.llmCalls
	req := model.Request{
		SessionID:       s.cfg.SessionID,
		Model:           call.Model,
		System:          call.System,
		Messages:        call.WireMessages(),
		Tools:           tools,
		MaxTokens:       s.cfg.MaxTokens,
		ReasoningEffort: reasoningEffort,
	}
	startedAt := s.now()
	resp, err := client.Stream(ctx, req, func(ev model.StreamEvent) {
		switch ev.Kind {
		case model.StreamTextDelta:
			if ev.Text != "" {
				s.emitEvent(onEvent, Event{
					Kind: EventTextDelta,
					Turn: turn,
					Text: ev.Text,
				})
			}
		case model.StreamThinkingDelta:
			if ev.Text != "" {
				s.emitEvent(onEvent, Event{
					Kind: EventThinkingDelta,
					Turn: turn,
					Text: ev.Text,
				})
			}
		}
	})
	completedAt := s.now()
	snap := LLMCallSnapshot{
		CallSeq:         callSeq,
		Turn:            turn,
		Step:            s.StepCount(),
		DurationMS:      completedAt.Sub(startedAt).Milliseconds(),
		Model:           req.Model,
		ReasoningEffort: req.ReasoningEffort,
		Request:         req,
		StopReason:      resp.StopReason,
		Usage:           resp.Usage,
		CacheHitRatio:   resp.Usage.CacheHitRatio(),
	}
	if err != nil {
		snap.Error = err.Error()
	}
	_ = s.trace.RecordLLMCall(snap)
	if err == nil {
		s.lastInputTokens = resp.Usage.PromptTokens()
		s.lastResponseAt = completedAt
		_ = s.extensions.AfterModelCall(ctx, resp, completedAt)
	}
	return resp, err
}

func (s *Session) shouldInjectSessionEnv() bool {
	s.metaMu.RLock()
	emptyHistory := len(s.messages) == 0 && !s.hasBaseline
	s.metaMu.RUnlock()
	if !emptyHistory {
		return false
	}
	return s.contextMgr == nil || !s.contextMgr.HasBaseline()
}

func (s *Session) messageSliceLen() int {
	s.metaMu.RLock()
	defer s.metaMu.RUnlock()
	return len(s.messages)
}

func (s *Session) snapshotMessages() []SequencedMessage {
	s.metaMu.RLock()
	defer s.metaMu.RUnlock()
	return CloneSequencedMessages(s.messages)
}

func (s *Session) peekNextSeq(msgs []SequencedMessage) int {
	s.metaMu.RLock()
	seq := s.lastMsgSeq
	s.metaMu.RUnlock()
	if n := len(msgs); n > 0 {
		seq = max(seq, msgs[n-1].Seq)
	}
	return seq + 1
}

func (s *Session) snapshotArchivedMessages() []SequencedMessage {
	s.metaMu.RLock()
	defer s.metaMu.RUnlock()
	return CloneSequencedMessages(s.archivedMessages)
}

func (s *Session) trimBaselineMessages(firstKeptSeq int) {
	var coveredSeq int
	if s.contextMgr != nil {
		coveredSeq = s.contextMgr.BaselineCoveredSeq()
	}
	if firstKeptSeq > 0 {
		coveredSeq = max(coveredSeq, firstKeptSeq-1)
	}
	if coveredSeq <= 0 {
		return
	}
	archiveInMemory := s.TraceFile() == ""

	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if len(s.messages) == 0 {
		return
	}
	kept := s.messages[:0]
	keptAnyTail := false
	for _, entry := range s.messages {
		if entry.Seq <= coveredSeq || (!keptAnyTail && hasToolResultBlock(entry.Msg)) {
			if archiveInMemory && entry.Seq > 0 && entry.Seq <= coveredSeq {
				s.recordInMemoryArchiveLocked(entry)
			}
			continue
		}
		keptAnyTail, kept = true, append(kept, entry)
	}
	clear(s.messages[len(kept):])
	s.messages = kept
}

func (s *Session) recordInMemoryArchiveLocked(entry SequencedMessage) {
	if slices.ContainsFunc(s.archivedMessages, func(existing SequencedMessage) bool {
		return existing.Seq == entry.Seq
	}) {
		return
	}
	s.archivedMessages = append(s.archivedMessages, SequencedMessage{
		Seq: entry.Seq,
		Msg: cloneMessage(entry.Msg),
	})
	if overflow := len(s.archivedMessages) - maxInMemoryArchivedMessages; overflow > 0 {
		retained := slices.Clone(s.archivedMessages[overflow:])
		clear(s.archivedMessages)
		s.archivedMessages = retained
	}
}

func (s *Session) rollbackMessages(checkpoint int) {
	if checkpoint < 0 {
		return
	}
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if checkpoint <= len(s.messages) {
		clear(s.messages[checkpoint:])
		s.messages = s.messages[:checkpoint]
	}
}

func (s *Session) appendUserText(turn int, rawText, wireText string) {
	_ = s.trace.RecordUserMessage(turn, rawText, wireText)
	traceSeq := s.trace.LastSeq()
	s.metaMu.Lock()
	seq := s.nextSeqLocked(traceSeq)
	s.messages = append(s.messages, SequencedMessage{
		Seq: seq,
		Msg: model.Message{
			Role:   model.RoleUser,
			Blocks: []model.Block{{Kind: model.BlockText, Text: wireText}},
		},
	})
	s.metaMu.Unlock()
}

func (s *Session) appendAssistantMessage(turn int, msg model.Message) {
	_ = s.trace.RecordAssistantMessage(turn, msg)
	traceSeq := s.trace.LastSeq()
	cloned := cloneMessage(msg)
	s.metaMu.Lock()
	seq := s.nextSeqLocked(traceSeq)
	s.messages = append(s.messages, SequencedMessage{
		Seq: seq,
		Msg: cloned,
	})
	s.metaMu.Unlock()
}

func (s *Session) appendToolResults(turn int, results []model.Block) {
	_ = s.trace.RecordToolResults(turn, results)
	traceSeq := s.trace.LastSeq()
	cloned := cloneMessage(model.Message{Role: model.RoleUser, Blocks: results})
	s.metaMu.Lock()
	seq := s.nextSeqLocked(traceSeq)
	s.messages = append(s.messages, SequencedMessage{
		Seq: seq,
		Msg: cloned,
	})
	s.metaMu.Unlock()
}

func (s *Session) appendSteeringMessages(turn int, texts []string, onEvent func(Event)) {
	for _, text := range texts {
		s.emitEvent(onEvent, Event{
			Kind: EventSteering,
			Turn: turn,
			Text: text,
		})
		s.appendUserText(turn, text, text)
	}
}

func extractText(msg model.Message) string {
	var b strings.Builder
	for _, blk := range msg.Blocks {
		if blk.Kind == model.BlockText {
			b.WriteString(blk.Text)
		}
	}
	return b.String()
}
