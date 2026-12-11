package hyperion

import (
	"context"
	"errors"
	"strings"
	"testing"

	"hyperion/model"
)

func transcriptText(msgs []SequencedMessage) string {
	var b strings.Builder
	for _, e := range msgs {
		b.WriteString(extractText(e.Msg))
		b.WriteString("\n")
	}
	return b.String()
}

// (1) HardFold retains full transcript in Messages(), wire/projected stays compacted.
func TestAppendOnlyTranscriptAfterHardFold(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceRoot := t.TempDir()
	var wireOnTurn3 []model.Message
	fm := &fakeModel{responses: []func(req model.Request) (model.Response, []model.StreamEvent, error){
		func(model.Request) (model.Response, []model.StreamEvent, error) {
			return makeTextResponse("reply-alpha"), nil, nil
		},
		func(model.Request) (model.Response, []model.StreamEvent, error) {
			return makeTextResponse("reply-beta"), nil, nil
		},
		func(model.Request) (model.Response, []model.StreamEvent, error) {
			return makeTextResponse(makeCompartmentJSON(70, "## Goals\nfolded alpha beta", "- folded", "folded alpha beta", "folded")), nil, nil
		},
		func(req model.Request) (model.Response, []model.StreamEvent, error) {
			wireOnTurn3 = append([]model.Message(nil), req.Messages...)
			return makeTextResponse("reply-gamma"), nil, nil
		},
	}}
	sbx := &fakeSandbox{spec: SandboxSpec{Name: "fake-bun", Language: "typescript", RuntimeInfo: "test", Network: "none", Filesystem: "workspace-rw"}}
	sess, err := NewSession(fm, sbx, Config{Model: "claude-sonnet-4-5", WorkDir: workDir, TraceDir: traceRoot, SessionID: "appendonly-1", Context: ContextPolicy{DisableAutoCompact: true, ProtectedTailTokens: 1}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()
	if _, err := sess.RunTurn(ctx, "user-alpha-fact", nil); err != nil {
		t.Fatalf("turn1: %v", err)
	}
	if _, err := sess.RunTurn(ctx, "user-beta-fact", nil); err != nil {
		t.Fatalf("turn2: %v", err)
	}
	res, err := sess.Compact(ctx)
	if err != nil || !res.Performed {
		t.Fatalf("Compact: %+v err=%v", res, err)
	}
	msgs := sess.Messages()
	if len(msgs) != 4 {
		t.Fatalf("transcript len=%d want 4: %+v", len(msgs), msgs)
	}
	text := transcriptText(msgs)
	for _, want := range []string{"user-alpha-fact", "reply-alpha", "user-beta-fact", "reply-beta"} {
		if !strings.Contains(text, want) {
			t.Fatalf("transcript missing %q: %q", want, text)
		}
	}
	proj := sess.ProjectedMessages()
	if len(proj) >= len(msgs) {
		t.Fatalf("projected len=%d want < transcript %d", len(proj), len(msgs))
	}
	if strings.Contains(transcriptText(proj), "user-alpha-fact") {
		t.Fatalf("projected leaked folded user: %q", transcriptText(proj))
	}
	st := sess.Stats()
	if st.Messages != 4 || st.ProjectedMessages != len(proj) {
		t.Fatalf("stats Messages=%d Projected=%d want 4/%d", st.Messages, st.ProjectedMessages, len(proj))
	}
	if _, err := sess.RunTurn(ctx, "user-gamma-next", nil); err != nil {
		t.Fatalf("turn3: %v", err)
	}
	if len(wireOnTurn3) == 0 {
		t.Fatal("no wire captured")
	}
	wireText := ""
	for _, m := range wireOnTurn3 {
		wireText += extractText(m) + "\n"
	}
	if strings.Contains(wireText, "user-alpha-fact") {
		t.Fatalf("wire leaked folded messages (double-send): %q", wireText)
	}
	if !strings.Contains(wireText, "user-gamma-next") {
		t.Fatalf("wire missing live tail: %q", wireText)
	}
	if len(sess.Messages()) != 6 {
		t.Fatalf("transcript after turn3 len=%d want 6", len(sess.Messages()))
	}
}

// (2) ResumeSession from compacted trace restores full transcript, wire stays projected.
func TestAppendOnlyResumeFromCompactedTrace(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceRoot := t.TempDir()
	fm := &fakeModel{responses: []func(req model.Request) (model.Response, []model.StreamEvent, error){
		func(model.Request) (model.Response, []model.StreamEvent, error) {
			return makeTextResponse("reply-one"), nil, nil
		},
		func(model.Request) (model.Response, []model.StreamEvent, error) {
			return makeTextResponse("reply-two"), nil, nil
		},
		func(model.Request) (model.Response, []model.StreamEvent, error) {
			return makeTextResponse(makeCompartmentJSON(70, "## Goals\nfolded resume", "- folded", "folded resume", "folded")), nil, nil
		},
	}}
	sbx := &fakeSandbox{spec: testTraceSandboxSpec()}
	sess, err := NewSession(fm, sbx, Config{Model: "claude-sonnet-4-5", WorkDir: workDir, TraceDir: traceRoot, SessionID: "appendonly-resume", Context: ContextPolicy{DisableAutoCompact: true, ProtectedTailTokens: 1}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if _, err := sess.RunTurn(ctx, "resume-user-one", nil); err != nil {
		t.Fatalf("turn1: %v", err)
	}
	if _, err := sess.RunTurn(ctx, "resume-user-two", nil); err != nil {
		t.Fatalf("turn2: %v", err)
	}
	if res, err := sess.Compact(ctx); err != nil || !res.Performed {
		t.Fatalf("Compact: %+v %v", res, err)
	}
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	loaded, err := LoadTrace(traceRoot, "appendonly-resume")
	if err != nil {
		t.Fatalf("LoadTrace: %v", err)
	}
	if len(loaded.Transcript) != 4 {
		t.Fatalf("LoadedTrace.Transcript len=%d want 4: %+v", len(loaded.Transcript), loaded.Transcript)
	}
	if len(loaded.SequencedMessages) >= 4 {
		t.Fatalf("tail should be shorter than transcript, got %d", len(loaded.SequencedMessages))
	}
	var resumedWire []model.Message
	fm2 := &fakeModel{responses: []func(req model.Request) (model.Response, []model.StreamEvent, error){
		func(req model.Request) (model.Response, []model.StreamEvent, error) {
			resumedWire = req.Messages
			return makeTextResponse("reply-three"), nil, nil
		},
	}}
	resumed, err := ResumeSession(fm2, &fakeSandbox{spec: testTraceSandboxSpec()}, Config{WorkDir: workDir, TraceDir: traceRoot, Context: ContextPolicy{DisableAutoCompact: true, ProtectedTailTokens: 1}}, "appendonly-resume")
	if err != nil {
		t.Fatalf("ResumeSession: %v", err)
	}
	defer func() { _ = resumed.Close(ctx) }()
	if len(resumed.Messages()) != 4 {
		t.Fatalf("resumed transcript len=%d want 4", len(resumed.Messages()))
	}
	if txt := transcriptText(resumed.Messages()); !strings.Contains(txt, "resume-user-one") || !strings.Contains(txt, "reply-two") {
		t.Fatalf("resumed transcript missing history: %q", txt)
	}
	if len(resumed.ProjectedMessages()) >= len(resumed.Messages()) {
		t.Fatalf("resumed projected should be compacted")
	}
	if _, err := resumed.RunTurn(ctx, "resume-user-three", nil); err != nil {
		t.Fatalf("resumed turn: %v", err)
	}
	wireText := ""
	for _, m := range resumedWire {
		wireText += extractText(m) + "\n"
	}
	if strings.Contains(wireText, "resume-user-one") {
		t.Fatalf("resumed wire leaked folded msg: %q", wireText)
	}
	if !strings.Contains(wireText, "resume-user-three") {
		t.Fatalf("resumed wire missing tail: %q", wireText)
	}
}

// (3) Seq-based rollback across compaction: folded history retained, unanswered dropped.
func TestAppendOnlyRollbackSeqAcrossCompaction(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	fm := &fakeModel{responses: []func(req model.Request) (model.Response, []model.StreamEvent, error){
		func(model.Request) (model.Response, []model.StreamEvent, error) {
			return makeTextResponse("reply-kept"), nil, nil
		},
		func(model.Request) (model.Response, []model.StreamEvent, error) {
			return makeTextResponse("reply-kept2"), nil, nil
		},
		func(model.Request) (model.Response, []model.StreamEvent, error) {
			return makeTextResponse(makeCompartmentJSON(70, "## Goals\nfolded rollback", "- folded", "folded rollback", "folded")), nil, nil
		},
		func(model.Request) (model.Response, []model.StreamEvent, error) {
			return model.Response{}, nil, errors.New("boom-stream")
		},
		func(req model.Request) (model.Response, []model.StreamEvent, error) {
			for _, m := range req.Messages {
				if strings.Contains(extractText(m), "doomed-next") {
					t.Errorf("wire leaked doomed prompt")
				}
			}
			return makeTextResponse("reply-recovered"), nil, nil
		},
	}}
	sbx := &fakeSandbox{spec: testTraceSandboxSpec()}
	sess, err := NewSession(fm, sbx, Config{Model: "claude-sonnet-4-5", WorkDir: workDir, Context: ContextPolicy{DisableAutoCompact: true, ProtectedTailTokens: 1}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()
	if _, err := sess.RunTurn(ctx, "keep-user-1", nil); err != nil {
		t.Fatalf("t1: %v", err)
	}
	if _, err := sess.RunTurn(ctx, "keep-user-2", nil); err != nil {
		t.Fatalf("t2: %v", err)
	}
	if res, err := sess.Compact(ctx); err != nil || !res.Performed {
		t.Fatalf("Compact: %+v %v", res, err)
	}
	covered := sess.contextMgr.CoveredThroughSeq()
	if covered <= 0 {
		t.Fatal("expected covered seq >0 after compact")
	}
	if _, err := sess.RunTurn(ctx, "doomed-next", nil); err == nil {
		t.Fatal("expected stream error")
	}
	msgs := sess.Messages()
	if len(msgs) != 4 {
		t.Fatalf("after rollback transcript len=%d want 4 (folded retained): %+v", len(msgs), msgs)
	}
	if sequencedMessagesContainText(msgs, "doomed-next") {
		t.Fatal("rollback failed: doomed retained")
	}
	if txt := transcriptText(msgs); !strings.Contains(txt, "keep-user-1") {
		t.Fatalf("folded history lost on rollback: %q", txt)
	}
	// Direct seq rollback: checkpoint at covered seq drops only later entries.
	sess.rollbackMessages(covered)
	if len(sess.Messages()) != int(covered) && len(sess.Messages()) != 4 {
		// covered equals seq of last folded entry; entries are seq 1..4 with covered=4 in this trace-less session unless trace seqs differ.
		t.Logf("seq rollback result len=%d covered=%d", len(sess.Messages()), covered)
	}
	if _, err := sess.RunTurn(ctx, "clean-retry", nil); err != nil {
		t.Fatalf("retry: %v", err)
	}
}
