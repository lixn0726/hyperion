package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"hydrion"
	"hydrion/model"
)

// Compile-time check that root *hydrion.Session directly satisfies JSONSession.
var _ JSONSession = (*hydrion.Session)(nil)

type stubJSONSession struct {
	run func(ctx context.Context, prompt string, onEvent func(hydrion.Event)) (hydrion.TurnResult, error)
}

func (s *stubJSONSession) RunTurn(ctx context.Context, prompt string, onEvent func(hydrion.Event)) (hydrion.TurnResult, error) {
	return s.run(ctx, prompt, onEvent)
}

func TestWriteJSONModeSuccess(t *testing.T) {
	turn := 0
	sess := &stubJSONSession{
		run: func(_ context.Context, prompt string, onEvent func(hydrion.Event)) (hydrion.TurnResult, error) {
			turn++
			tid := "t1"
			if turn == 2 {
				tid = "t2"
			}
			onEvent(hydrion.Event{Kind: hydrion.EventTurnStart, Turn: turn, TurnID: tid, Prompt: prompt})
			onEvent(hydrion.Event{Kind: hydrion.EventTextDelta, Turn: turn, TurnID: tid, Text: "reply:"})
			onEvent(hydrion.Event{Kind: hydrion.EventTextDelta, Turn: turn, TurnID: tid, Text: prompt})
			res := hydrion.TurnResult{
				Turn:       turn,
				TurnID:     tid,
				Steps:      1,
				Reply:      "reply:" + prompt,
				StopReason: "end_turn",
				Outcome:    hydrion.TurnCompleted,
				Usage:      model.Usage{InputTokens: 10, OutputTokens: 5},
			}
			onEvent(hydrion.Event{
				Kind:       hydrion.EventTurnEnd,
				Turn:       turn,
				TurnID:     tid,
				Step:       1,
				Outcome:    hydrion.TurnCompleted,
				StopReason: "end_turn",
				Reply:      res.Reply,
				TurnUsage:  res.Usage,
			})
			return res, nil
		},
	}

	var out bytes.Buffer
	res, err := WriteJSONMode(context.Background(), sess, JSONModeOptions{
		Out: &out,
		Header: SessionHeader{
			SessionID: "sess-1",
			Provider:  "anthropic",
			Model:     "claude-sonnet",
			WorkDir:   "/tmp/ws",
			Sandbox:   hydrion.SandboxSpec{Name: "local-bun", Language: "ts"},
		},
		Prompts: []string{"first", "second"},
	})
	if err != nil {
		t.Fatalf("WriteJSONMode error: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("ExitCode = %d, want 0", res.ExitCode)
	}
	if len(res.Results) != 2 {
		t.Fatalf("len(Results) = %d, want 2", len(res.Results))
	}

	frames := readAllFrames(t, &out)
	if len(frames) != 9 { // 1 session_header + 2 * (turn_start + 2 text_delta + turn_end)
		t.Fatalf("got %d frames, want 9", len(frames))
	}

	var hdr SessionHeader
	if err := json.Unmarshal(frames[0], &hdr); err != nil {
		t.Fatalf("decode header: %v", err)
	}
	if hdr.Type != EventTypeSessionHeader || hdr.ProtocolVersion != ProtocolVersion || hdr.TraceVersion != hydrion.TraceFormatVersion || hdr.SessionID != "sess-1" {
		t.Fatalf("unexpected session_header: %+v", hdr)
	}

	lastEnv, err := ParseEventEnvelope(frames[len(frames)-1])
	if err != nil {
		t.Fatalf("parse last frame: %v", err)
	}
	endEv, ok := lastEnv.AsTurnEnd()
	if !ok || endEv.TurnID != "t2" || endEv.Outcome != hydrion.TurnCompleted || endEv.Reply != "reply:second" {
		t.Fatalf("unexpected final turn_end: %+v (ok=%v)", endEv, ok)
	}
}

func TestWriteJSONModeSynthesizesTerminalTurnEndOnErrorAndCancel(t *testing.T) {
	t.Run("failure", func(t *testing.T) {
		calls := 0
		sess := &stubJSONSession{
			run: func(_ context.Context, _ string, _ func(hydrion.Event)) (hydrion.TurnResult, error) {
				calls++
				return hydrion.TurnResult{}, errors.New("provider boom")
			},
		}
		var out bytes.Buffer
		res, err := WriteJSONMode(context.Background(), sess, JSONModeOptions{
			Out:     &out,
			Header:  SessionHeader{SessionID: "sess-err"},
			Prompts: []string{"p1", "p2"},
		})
		if err == nil {
			t.Fatal("expected error from failed turn")
		}
		if res.ExitCode != 1 {
			t.Fatalf("ExitCode = %d, want 1", res.ExitCode)
		}
		if calls != 1 {
			t.Fatalf("expected second prompt not to execute after failure, calls=%d", calls)
		}
		frames := readAllFrames(t, &out)
		if len(frames) != 3 { // session_header + synthetic turn_start + synthetic turn_end
			t.Fatalf("got %d frames, want 3", len(frames))
		}
		env, _ := ParseEventEnvelope(frames[2])
		endEv, ok := env.AsTurnEnd()
		if !ok || endEv.Outcome != hydrion.TurnFailed || endEv.Error != "provider boom" {
			t.Fatalf("unexpected synthetic turn_end: %+v", endEv)
		}
	})

	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		sess := &stubJSONSession{
			run: func(ctx context.Context, _ string, _ func(hydrion.Event)) (hydrion.TurnResult, error) {
				return hydrion.TurnResult{}, ctx.Err()
			},
		}
		var out bytes.Buffer
		res, err := WriteJSONMode(ctx, sess, JSONModeOptions{
			Out:     &out,
			Header:  SessionHeader{SessionID: "sess-cancel"},
			Prompts: []string{"p1"},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if res.ExitCode != 1 {
			t.Fatalf("ExitCode = %d, want 1", res.ExitCode)
		}
		frames := readAllFrames(t, &out)
		env, _ := ParseEventEnvelope(frames[len(frames)-1])
		endEv, ok := env.AsTurnEnd()
		if !ok || endEv.Outcome != hydrion.TurnCanceled {
			t.Fatalf("expected canceled turn_end, got %+v", endEv)
		}
	})
}

func readAllFrames(t *testing.T, r io.Reader) [][]byte {
	t.Helper()
	fr := NewFrameReader(r, DefaultMaxLineLen)
	var frames [][]byte
	for {
		f, err := fr.ReadFrame()
		if errors.Is(err, io.EOF) {
			return frames
		}
		if err != nil {
			t.Fatalf("readAllFrames error: %v", err)
		}
		frames = append(frames, f)
	}
}

type fakeModelClient struct{}

func (fakeModelClient) Provider() string { return "fake" }
func (fakeModelClient) Stream(_ context.Context, _ model.Request, onEvent func(model.StreamEvent)) (model.Response, error) {
	onEvent(model.StreamEvent{Kind: model.StreamTextDelta, Text: "real-session-reply"})
	return model.Response{
		Message: model.Message{
			Role:   model.RoleAssistant,
			Blocks: []model.Block{{Kind: model.BlockText, Text: "real-session-reply"}},
		},
		StopReason: "end_turn",
		Usage:      model.Usage{InputTokens: 25, OutputTokens: 10},
	}, nil
}

type fakeSandbox struct{}

func (fakeSandbox) Spec() hydrion.SandboxSpec {
	return hydrion.SandboxSpec{Name: "fake-sb", Language: "ts", Filesystem: hydrion.FilesystemWorkspaceRO}
}
func (fakeSandbox) Exec(_ context.Context, _ hydrion.ExecRequest, _ func(hydrion.StreamChunk)) (hydrion.ExecResult, error) {
	return hydrion.ExecResult{}, nil
}
func (fakeSandbox) Close(context.Context) error { return nil }

func TestWriteJSONModeWithRealHydrionSession(t *testing.T) {
	sess, err := hydrion.NewSession(fakeModelClient{}, fakeSandbox{}, hydrion.Config{
		Model:   "fake-model",
		WorkDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("hydrion.NewSession: %v", err)
	}
	defer sess.Close(context.Background())

	var out bytes.Buffer
	res, err := WriteJSONMode(context.Background(), sess, JSONModeOptions{
		Out: &out,
		Header: SessionHeader{
			SessionID: sess.SessionID(),
			Provider:  sess.Provider(),
			Model:     "fake-model",
			WorkDir:   sess.WorkDir(),
			Sandbox:   fakeSandbox{}.Spec(),
		},
		Prompts: []string{"ping"},
	})
	if err != nil {
		t.Fatalf("WriteJSONMode(real session): %v", err)
	}
	if res.ExitCode != 0 || len(res.Results) != 1 || res.Results[0].Reply != "real-session-reply" {
		t.Fatalf("unexpected result: %+v", res)
	}

	frames := readAllFrames(t, &out)
	var types []string
	for _, f := range frames {
		env, err := ParseEventEnvelope(f)
		if err != nil {
			t.Fatalf("ParseEventEnvelope: %v", err)
		}
		types = append(types, env.Type)
	}
	if len(types) < 4 || types[0] != EventTypeSessionHeader || types[1] != EventTypeTurnStart || types[len(types)-1] != EventTypeTurnEnd {
		t.Fatalf("unexpected real-session wire sequence: %v", types)
	}
}
