package rpc

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"hyperion"
)

// SessionHeader is always emitted as line 1 in one-shot JSON mode (-mode json).
type SessionHeader struct {
	Type            string              `json:"type"` // always "session_header"
	TS              string              `json:"ts"`
	ProtocolVersion int                 `json:"protocol_version"`
	TraceVersion    int                 `json:"trace_version"`
	SessionID       string              `json:"session_id"`
	Provider        string              `json:"provider"`
	Model           string              `json:"model"`
	ReasoningEffort string              `json:"reasoning_effort,omitempty"`
	WorkDir         string              `json:"work_dir"`
	TraceDir        string              `json:"trace_dir,omitempty"`
	TraceFile       string              `json:"trace_file,omitempty"`
	Sandbox         hyperion.SandboxSpec `json:"sandbox"`
}

// JSONModeOptions configures one-shot LF-JSONL execution via WriteJSONMode.
type JSONModeOptions struct {
	Out     io.Writer
	Header  SessionHeader
	Prompts []string
}

// JSONModeResult summarizes all turns executed by WriteJSONMode.
type JSONModeResult struct {
	Results  []hyperion.TurnResult
	ExitCode int // 0 if all prompts outcome=="completed", else 1
}

// WriteJSONMode writes SessionHeader as line 1, runs each prompt sequentially
// while streaming delta-only wire events, guarantees a terminal turn_end for
// every attempted prompt, and returns ExitCode 0 iff every prompt completed.
func WriteJSONMode(ctx context.Context, sess JSONSession, opts JSONModeOptions) (JSONModeResult, error) {
	if sess == nil {
		return JSONModeResult{ExitCode: 1}, errors.New("rpc: json session is required")
	}
	if opts.Out == nil {
		return JSONModeResult{ExitCode: 1}, errors.New("rpc: output writer is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	fw := NewFrameWriter(opts.Out)
	header := opts.Header
	header.Type = EventTypeSessionHeader
	if header.TS == "" {
		header.TS = formatTimestamp(time.Now())
	}
	if header.ProtocolVersion == 0 {
		header.ProtocolVersion = ProtocolVersion
	}
	if header.TraceVersion == 0 {
		header.TraceVersion = hyperion.TraceFormatVersion
	}
	if err := fw.WriteJSON(header); err != nil {
		return JSONModeResult{ExitCode: 1}, err
	}

	results := make([]hyperion.TurnResult, 0, len(opts.Prompts))
	allCompleted := true

	for i, prompt := range opts.Prompts {
		var (
			sawTurnStart bool
			sawTurnEnd   bool
			writeErr     error
			lastTurn     int
			lastTurnID   string
		)
		fallbackTurn := i + 1

		writeFrame := func(v any) {
			if writeErr != nil {
				return
			}
			if err := fw.WriteJSON(v); err != nil {
				writeErr = err
			}
		}

		res, turnErr := sess.RunTurn(ctx, prompt, func(ev hyperion.Event) {
			if ev.Turn > 0 {
				lastTurn = ev.Turn
			}
			if ev.TurnID != "" {
				lastTurnID = ev.TurnID
			}
			turn := cmp.Or(ev.Turn, lastTurn, fallbackTurn)
			turnID := cmp.Or(ev.TurnID, lastTurnID, fmt.Sprintf("t%d", turn))
			ev.Turn = turn
			ev.TurnID = turnID

			switch ev.Kind {
			case hyperion.EventTurnStart:
				if sawTurnStart {
					return
				}
				sawTurnStart = true
			case hyperion.EventTurnEnd:
				if !sawTurnStart {
					sawTurnStart = true
					writeFrame(TurnStartEvent{
						Type:   EventTypeTurnStart,
						TS:     formatTimestamp(time.Now()),
						TurnID: turnID,
						Turn:   turn,
						Prompt: prompt,
					})
				}
				if sawTurnEnd {
					return
				}
				sawTurnEnd = true
			default:
				if !sawTurnStart {
					sawTurnStart = true
					writeFrame(TurnStartEvent{
						Type:   EventTypeTurnStart,
						TS:     formatTimestamp(time.Now()),
						TurnID: turnID,
						Turn:   turn,
						Prompt: prompt,
					})
				}
			}

			if wireEv, ok := EncodeHyperionEvent(ev, time.Now()); ok {
				writeFrame(wireEv)
			}
		})

		turn := cmp.Or(res.Turn, lastTurn, fallbackTurn)
		turnID := cmp.Or(res.TurnID, lastTurnID, fmt.Sprintf("t%d", turn))
		outcome, stopReason, errText := settleTurnOutcome(ctx, res, turnErr, false)
		res.Turn = turn
		res.TurnID = turnID
		res.Outcome = outcome

		if !sawTurnStart {
			writeFrame(TurnStartEvent{
				Type:   EventTypeTurnStart,
				TS:     formatTimestamp(time.Now()),
				TurnID: turnID,
				Turn:   turn,
				Prompt: prompt,
			})
		}
		if !sawTurnEnd {
			writeFrame(TurnEndEvent{
				Type:       EventTypeTurnEnd,
				TS:         formatTimestamp(time.Now()),
				TurnID:     turnID,
				Turn:       turn,
				Outcome:    outcome,
				StopReason: stopReason,
				Steps:      res.Steps,
				Reply:      res.Reply,
				Error:      errText,
				Usage:      res.Usage,
			})
		}

		results = append(results, res)
		if writeErr != nil {
			return JSONModeResult{Results: results, ExitCode: 1}, writeErr
		}
		if outcome != hyperion.TurnCompleted || turnErr != nil {
			allCompleted = false
			return JSONModeResult{Results: results, ExitCode: 1}, turnErr
		}
	}

	exitCode := 0
	if !allCompleted {
		exitCode = 1
	}
	return JSONModeResult{Results: results, ExitCode: exitCode}, nil
}
