package hyperion

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"hyperion/internal/scrub"
	"hyperion/model"
)

func parseSeqRef(ref string) (start, end int, around bool, ok bool) {
	value := strings.TrimSpace(ref)
	if strings.HasPrefix(strings.ToLower(value), "seq:") {
		value = strings.TrimSpace(value[len("seq:"):])
	} else if strings.HasPrefix(strings.ToLower(value), "seq ") {
		value = strings.TrimSpace(value[len("seq "):])
	} else {
		return 0, 0, false, false
	}
	if strings.HasPrefix(value, "#") {
		value = strings.TrimSpace(value[1:])
	}
	if paren := strings.IndexByte(value, '('); paren >= 0 {
		value = strings.TrimSpace(value[:paren])
	}
	separator := ""
	if strings.Contains(value, "..") {
		separator = ".."
	} else if strings.Contains(value, "-") {
		separator = "-"
	}
	if separator == "" {
		seq, err := strconv.Atoi(value)
		return seq, seq, true, err == nil && seq >= 1
	}
	left, right, _ := strings.Cut(value, separator)
	start, startErr := strconv.Atoi(strings.TrimSpace(left))
	end, endErr := strconv.Atoi(strings.TrimSpace(right))
	return start, end, false, startErr == nil && endErr == nil && start >= 1 && end >= start
}

type verbatimTraceMessage struct {
	seq  int
	turn int
	msg  model.Message
}

func inspectSeqRange(input HistorySearchInput, requestedStart, requestedEnd int, around bool, startLine, endLine int) ([]HistorySearchHit, error) {
	if requestedStart < 1 || requestedEnd < requestedStart {
		return nil, errors.New("seq range must use positive inclusive sequence numbers")
	}
	if input.CoveredThroughSeq <= 0 {
		return nil, errors.New("requested seq range is in the active live tail (no archived seq is available)")
	}
	if around && input.CoveredThroughSeq > 0 && requestedStart > input.CoveredThroughSeq {
		return nil, fmt.Errorf("requested seq %d is in the active live tail (covered through seq %d)", requestedStart, input.CoveredThroughSeq)
	}
	if around {
		// An exact seq:N returns only seq N by default; callers opt into
		// neighbouring seqs explicitly via context_seqs (seq:A-B ranges
		// never expand).
		contextSeqs := min(max(input.ContextSeqs, 0), maxContextSeqs)
		if contextSeqs > 0 {
			requestedStart = max(1, requestedStart-contextSeqs)
			if requestedEnd > math.MaxInt-contextSeqs {
				requestedEnd = math.MaxInt
			} else {
				requestedEnd += contextSeqs
			}
		}
	}
	if input.CoveredThroughSeq > 0 {
		if requestedStart > input.CoveredThroughSeq {
			return nil, fmt.Errorf("requested seq range %d..%d is in the active live tail (covered through seq %d)", requestedStart, requestedEnd, input.CoveredThroughSeq)
		}
		requestedEnd = min(requestedEnd, input.CoveredThroughSeq)
	}
	if requestedEnd-requestedStart > 39 {
		requestedEnd = requestedStart + 39
	}
	messages, err := readVerbatimSeqMessages(input)
	if err != nil {
		return nil, err
	}
	var transcript strings.Builder
	for _, entry := range messages {
		if entry.seq < requestedStart || entry.seq > requestedEnd || entry.seq <= 0 {
			continue
		}
		body := verbatimMessageText(entry.msg)
		fmt.Fprintf(&transcript, "[seq=%d turn=%d role=%s]", entry.seq, max(1, entry.turn), entry.msg.Role)
		if body != "" {
			transcript.WriteString("\n")
			transcript.WriteString(body)
		}
		transcript.WriteString("\n")
	}
	if transcript.Len() == 0 {
		return nil, fmt.Errorf("no archived messages found for seq %d..%d", requestedStart, requestedEnd)
	}
	return formatNumberedRefSpan(fmt.Sprintf("seq %d..%d", requestedStart, requestedEnd), fmt.Sprintf("seq:%d-%d", requestedStart, requestedEnd), SearchSourceArchivedMessage, scrub.ScrubText(strings.TrimSpace(transcript.String())), startLine, endLine)
}

func readVerbatimSeqMessages(input HistorySearchInput) ([]verbatimTraceMessage, error) {
	if strings.TrimSpace(input.TraceFile) != "" {
		return readAllTraceMessages(input.TraceFile)
	}
	messages := make([]verbatimTraceMessage, 0, len(input.ArchivedMessages))
	turn := 0
	for _, entry := range input.ArchivedMessages {
		if entry.Msg.Role == model.RoleUser && !hasToolResultBlock(entry.Msg) {
			turn++
		}
		messages = append(messages, verbatimTraceMessage{seq: entry.Seq, turn: turn, msg: entry.Msg})
	}
	return messages, nil
}

func readAllTraceMessages(traceFile string) ([]verbatimTraceMessage, error) {
	file, err := os.Open(filepath.Clean(traceFile))
	if err != nil {
		return nil, fmt.Errorf("read archived trace messages: %w", err)
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, traceScanInitBytes), traceScanMaxBytes)
	var messages []verbatimTraceMessage
	seq := 0
	var pendingErr error
	unansweredCut, unansweredSeq, lastToolCallCut := -1, 0, -1
	for lineNum := 1; scanner.Scan(); lineNum++ {
		raw := bytes.TrimSpace(scanner.Bytes())
		if len(raw) == 0 {
			continue
		}
		if pendingErr != nil {
			return nil, pendingErr
		}
		var header struct {
			Type string `json:"type"`
			Seq  int    `json:"seq"`
		}
		if err := json.Unmarshal(raw, &header); err != nil {
			pendingErr = fmt.Errorf("parse archived trace line %d: %w", lineNum, err)
			continue
		}
		resolve := func(explicit int) int {
			if explicit > 0 {
				seq = max(seq, explicit)
				return explicit
			}
			seq++
			return seq
		}
		switch header.Type {
		case "user_message":
			var ev userMessageEvent
			if err := json.Unmarshal(raw, &ev); err != nil {
				pendingErr = fmt.Errorf("parse archived trace line %d: %w", lineNum, err)
				continue
			}
			text := cmp.Or(ev.Text, ev.WireText)
			blocks := []model.Block{{Kind: model.BlockText, Text: text}}
			for _, attachment := range ev.Attachments {
				blocks = append(blocks, model.Block{Kind: model.BlockImage, MediaType: attachment.MediaType})
			}
			messageSeq := resolve(ev.Seq)
			if unansweredCut < 0 {
				unansweredCut, unansweredSeq = len(messages), messageSeq
			}
			lastToolCallCut = -1
			messages = append(messages, verbatimTraceMessage{seq: messageSeq, turn: ev.Turn, msg: model.Message{Role: model.RoleUser, Blocks: blocks}})
		case "assistant_message":
			var ev assistantMessageEvent
			if err := json.Unmarshal(raw, &ev); err != nil {
				pendingErr = fmt.Errorf("parse archived trace line %d: %w", lineNum, err)
				continue
			}
			messageSeq := resolve(ev.Seq)
			unansweredCut, lastToolCallCut = -1, -1
			previousLength := len(messages)
			messages = append(messages, verbatimTraceMessage{seq: messageSeq, turn: ev.Turn, msg: ev.Message})
			if len(messages) > previousLength && hasToolCall(ev.Message) {
				lastToolCallCut = previousLength
			}
		case "tool_results":
			var ev toolResultsEvent
			if err := json.Unmarshal(raw, &ev); err != nil {
				pendingErr = fmt.Errorf("parse archived trace line %d: %w", lineNum, err)
				continue
			}
			messageSeq := resolve(ev.Seq)
			unansweredCut, lastToolCallCut = -1, -1
			messages = append(messages, verbatimTraceMessage{seq: messageSeq, turn: ev.Turn, msg: model.Message{Role: model.RoleUser, Blocks: ev.Blocks}})
		case "compaction":
			var ev compactionEvent
			if err := json.Unmarshal(raw, &ev); err != nil {
				pendingErr = fmt.Errorf("parse archived trace line %d: %w", lineNum, err)
				continue
			}
			compactionSeq := resolve(cmp.Or(ev.Seq, header.Seq))
			if unansweredCut >= 0 && (ev.FirstKeptSeq <= 0 || ev.FirstKeptSeq >= compactionSeq || unansweredSeq < ev.FirstKeptSeq) {
				unansweredCut = -1
			}
			lastToolCallCut = -1
		case "turn_summary":
			var ev turnSummaryEvent
			if err := json.Unmarshal(raw, &ev); err != nil {
				pendingErr = fmt.Errorf("parse archived trace line %d: %w", lineNum, err)
				continue
			}
			if ev.Error != "" && unansweredCut >= 0 && unansweredCut <= len(messages) {
				messages = messages[:unansweredCut]
				unansweredCut = -1
			}
		default:
			if header.Seq > 0 {
				seq = max(seq, header.Seq)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan archived trace messages: %w", err)
	}
	if lastToolCallCut >= 0 && lastToolCallCut <= len(messages) {
		messages = messages[:lastToolCallCut]
	}
	return messages, nil
}

func verbatimMessageText(msg model.Message) string {
	var parts []string
	for _, block := range msg.Blocks {
		if block.Kind == model.BlockThinking {
			continue
		}
		text := block.Text
		if block.Kind == model.BlockText && msg.Role == model.RoleUser && !hasToolResultBlock(msg) {
			_, text = extractSessionEnvHeader(text)
		}
		text = strings.TrimSpace(text)
		if text == "" && block.Kind == model.BlockToolCall {
			text = fmt.Sprintf("tool_call(%s): %s", block.Name, string(block.Input))
		}
		if block.Kind == model.BlockImage {
			text = fmt.Sprintf("[image: %s]", cmp.Or(block.MediaType, "image"))
		}
		if text != "" {
			parts = append(parts, text)
		}
	}
	return scrub.ScrubText(strings.Join(parts, "\n"))
}

func splitWorkspaceSessionRef(ref string) (inner, sessionID string, ok bool) {
	trimmed := strings.TrimSpace(ref)
	if !strings.HasPrefix(strings.ToLower(trimmed), "session:") {
		return "", "", false
	}
	prefix, rest, found := strings.Cut(trimmed, " | ")
	if !found {
		return "", "", false
	}
	return strings.TrimSpace(rest), strings.TrimSpace(prefix[len("session:"):]), true
}

func hasWorkspaceSessionRef(ref string) bool {
	_, _, ok := splitWorkspaceSessionRef(ref)
	return ok
}

func prefixWorkspaceRef(sessionID, ref string) string {
	return "session:" + sessionID + " | " + ref
}

func prefixWorkspaceHitRefs(hits []HistorySearchHit, sessionID string) []HistorySearchHit {
	for i := range hits {
		hits[i].Ref = scrub.ScrubText(prefixWorkspaceRef(sessionID, hits[i].Ref))
		hits[i].Snippet = scrub.ScrubText(hits[i].Snippet)
	}
	return hits
}
