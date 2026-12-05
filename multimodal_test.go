package hyperion

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hyperion/model"
)

func TestMultimodalRunTurnSteerFollowUpAndTraceRoundTrip(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceDir := t.TempDir()

	pngBytes := []byte("\x89PNG\r\n\x1a\nfake-png-payload")
	jpgBytes := []byte("\xff\xd8\xff\xe0fake-jpg-payload")
	webpBytes := []byte("RIFF\x00\x00\x00\x00WEBPfake")
	pngB64 := base64.StdEncoding.EncodeToString(pngBytes)
	jpgB64 := base64.StdEncoding.EncodeToString(jpgBytes)
	webpB64 := base64.StdEncoding.EncodeToString(webpBytes)

	var sess *Session
	fm := &fakeModel{
		responses: []func(req model.Request) (model.Response, []model.StreamEvent, error){
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				// Queue image-only steering mid-turn and text+image follow-up.
				if err := sess.SteerWithBlocks("", []model.Block{model.ImageBlock("image/jpeg", jpgB64)}); err != nil {
					t.Fatalf("SteerWithBlocks failed: %v", err)
				}
				if err := sess.FollowUpWithBlocks("follow-up caption", []model.Block{model.ImageBlock("image/webp", webpB64)}); err != nil {
					t.Fatalf("FollowUpWithBlocks failed: %v", err)
				}
				return model.Response{
					Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "initial reply"}}},
					StopReason: "end_turn",
				}, nil, nil
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "after steer"}}},
					StopReason: "end_turn",
				}, nil, nil
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "after follow-up"}}},
					StopReason: "end_turn",
				}, nil, nil
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					Message:    model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "turn 2 image-only"}}},
					StopReason: "end_turn",
				}, nil, nil
			},
		},
	}

	var err error
	sess, err = NewSession(fm, &fakeSandbox{}, Config{
		Model:     "claude-sonnet-4-5",
		WorkDir:   workDir,
		TraceDir:  traceDir,
		SessionID: "mm-sess-1",
	})
	if err != nil {
		t.Fatalf("NewSession failed: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	// Empty prompt without valid BlockImage must fail.
	if _, err := sess.RunTurnWithBlocks(ctx, "   ", []model.Block{{Kind: model.BlockImage, MediaType: "image/png"}}, nil); err == nil {
		t.Fatal("expected error for empty prompt without valid BlockImage")
	}

	// Turn 1: image-only prompt on first turn injects <session_env> cleanly in leading BlockText ahead of image block.
	res1, err := sess.RunTurnWithBlocks(ctx, "", []model.Block{model.ImageBlock("image/png", pngB64)}, nil)
	if err != nil {
		t.Fatalf("RunTurnWithBlocks turn 1 failed: %v", err)
	}
	if res1.Reply != "after follow-up" {
		t.Fatalf("res1.Reply = %q, want %q", res1.Reply, "after follow-up")
	}

	// Turn 2: image-only prompt on subsequent turn (no <session_env>) omits empty BlockText.
	res2, err := sess.RunTurnWithBlocks(ctx, "", []model.Block{model.ImageBlock("image/png", pngB64)}, nil)
	if err != nil {
		t.Fatalf("RunTurnWithBlocks turn 2 failed: %v", err)
	}
	if res2.Reply != "turn 2 image-only" {
		t.Fatalf("res2.Reply = %q, want %q", res2.Reply, "turn 2 image-only")
	}

	if len(fm.requests) != 4 {
		t.Fatalf("expected 4 LLM requests, got %d", len(fm.requests))
	}
	// Request 0: [BlockText("<session_env>..."), BlockImage(png)]
	req0User := fm.requests[0].Messages[0]
	if len(req0User.Blocks) != 2 || req0User.Blocks[0].Kind != model.BlockText || !strings.HasPrefix(req0User.Blocks[0].Text, "<session_env>") || strings.HasSuffix(req0User.Blocks[0].Text, "\n\n") {
		t.Fatalf("turn 1 leading text block not clean: %+v", req0User.Blocks)
	}
	if req0User.Blocks[1].Kind != model.BlockImage || req0User.Blocks[1].MediaType != "image/png" || req0User.Blocks[1].Data != pngB64 {
		t.Fatalf("turn 1 image block mismatch: %+v", req0User.Blocks[1])
	}
	// Request 1: steering image-only message (index 2)
	req1Steer := fm.requests[1].Messages[2]
	if len(req1Steer.Blocks) != 1 || req1Steer.Blocks[0].Kind != model.BlockImage || req1Steer.Blocks[0].MediaType != "image/jpeg" || req1Steer.Blocks[0].Data != jpgB64 {
		t.Fatalf("steering image block mismatch: %+v", req1Steer.Blocks)
	}
	// Request 2: follow-up message (index 4)
	req2Follow := fm.requests[2].Messages[4]
	if len(req2Follow.Blocks) != 2 || req2Follow.Blocks[0].Text != "follow-up caption" || req2Follow.Blocks[1].MediaType != "image/webp" {
		t.Fatalf("follow-up blocks mismatch: %+v", req2Follow.Blocks)
	}
	// Request 3: turn 2 image-only message (index 6)
	req3User := fm.requests[3].Messages[6]
	if len(req3User.Blocks) != 1 || req3User.Blocks[0].Kind != model.BlockImage || req3User.Blocks[0].Data != pngB64 {
		t.Fatalf("turn 2 image-only blocks mismatch: %+v", req3User.Blocks)
	}

	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// Verify trace.jsonl never inlines base64 payloads.
	traceBytes, err := os.ReadFile(filepath.Join(traceDir, "mm-sess-1", "trace.jsonl"))
	if err != nil {
		t.Fatalf("read trace.jsonl: %v", err)
	}
	if bytes.Contains(traceBytes, []byte(pngB64)) || bytes.Contains(traceBytes, []byte(jpgB64)) || bytes.Contains(traceBytes, []byte(webpB64)) {
		t.Fatal("trace.jsonl must not inline base64 image payloads")
	}

	// Verify sidecar attachments permissions and contents.
	attDir := filepath.Join(traceDir, "mm-sess-1", "attachments")
	attDirInfo, err := os.Stat(attDir)
	if err != nil {
		t.Fatalf("stat attachments dir: %v", err)
	}
	if perm := attDirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("attachments dir perm = %o, want 0700", perm)
	}
	pngPath := filepath.Join(attDir, "seq_001_img_1.png")
	pngInfo, err := os.Stat(pngPath)
	if err != nil {
		t.Fatalf("stat seq_001_img_1.png: %v", err)
	}
	if perm := pngInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("attachment file perm = %o, want 0600", perm)
	}
	rawDiskPNG, err := os.ReadFile(pngPath)
	if err != nil || !bytes.Equal(rawDiskPNG, pngBytes) {
		t.Fatalf("sidecar png mismatch: err=%v bytes=%q", err, rawDiskPNG)
	}

	// Verify LoadTrace round-trip reconstructs image blocks.
	loaded, err := LoadTrace(traceDir, "mm-sess-1")
	if err != nil {
		t.Fatalf("LoadTrace failed: %v", err)
	}
	if len(loaded.Messages) != 8 {
		t.Fatalf("expected 8 loaded messages, got %d", len(loaded.Messages))
	}
	if loaded.Messages[0].Blocks[1].Kind != model.BlockImage || loaded.Messages[0].Blocks[1].Data != pngB64 {
		t.Fatalf("loaded turn 1 image mismatch: %+v", loaded.Messages[0].Blocks)
	}
	if loaded.Messages[2].Blocks[0].Kind != model.BlockImage || loaded.Messages[2].Blocks[0].Data != jpgB64 {
		t.Fatalf("loaded steer image mismatch: %+v", loaded.Messages[2].Blocks)
	}
	if loaded.Messages[4].Blocks[1].Kind != model.BlockImage || loaded.Messages[4].Blocks[1].Data != webpB64 {
		t.Fatalf("loaded follow-up image mismatch: %+v", loaded.Messages[4].Blocks)
	}

	// Verify ForkTrace copies referenced attachments and LoadTrace on forked session succeeds.
	forkedLoc, err := ForkTrace(traceDir, "mm-sess-1", ForkTraceOptions{
		NewSessionID: "mm-sess-fork",
		UpToTurn:     1,
	})
	if err != nil {
		t.Fatalf("ForkTrace failed: %v", err)
	}
	forkLoaded, err := LoadTrace(forkedLoc.TraceRoot, forkedLoc.SessionID)
	if err != nil {
		t.Fatalf("LoadTrace on fork failed: %v", err)
	}
	if len(forkLoaded.Messages) != 6 {
		t.Fatalf("expected 6 forked messages (turn 1), got %d", len(forkLoaded.Messages))
	}
	if forkLoaded.Messages[0].Blocks[1].Data != pngB64 || forkLoaded.Messages[2].Blocks[0].Data != jpgB64 {
		t.Fatalf("forked attachments did not round-trip")
	}

	// Verify missing attachment on disk yields graceful text note instead of failing LoadTrace.
	if err := os.Remove(filepath.Join(forkedLoc.TraceRoot, forkedLoc.SessionID, "attachments", "seq_001_img_1.png")); err != nil {
		t.Fatalf("remove forked attachment: %v", err)
	}
	forkMissing, err := LoadTrace(forkedLoc.TraceRoot, forkedLoc.SessionID)
	if err != nil {
		t.Fatalf("LoadTrace with missing attachment should succeed gracefully, got: %v", err)
	}
	if gotNote := forkMissing.Messages[0].Blocks[1]; gotNote.Kind != model.BlockText || !strings.Contains(gotNote.Text, "[missing image attachment: attachments/seq_001_img_1.png]") {
		t.Fatalf("expected missing attachment note, got %+v", gotNote)
	}
}

func TestTraceLoaderRejectsEscapingAttachmentPaths(t *testing.T) {
	traceDir := t.TempDir()
	outsideFile := filepath.Join(t.TempDir(), "secret.png")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	sessDir := filepath.Join(traceDir, "bad-att")
	if err := os.MkdirAll(filepath.Join(sessDir, "attachments"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	// Test traversal rejection ("..").
	traceEscape := `{"type":"session_start","ts":"2026-11-30T00:00:00Z","version":2,"session_id":"bad-att","provider":"anthropic","model":"m","work_dir":"/tmp","sandbox":{}}` + "\n" +
		`{"type":"user_message","ts":"2026-11-30T00:00:01Z","seq":1,"turn":1,"text":"hi","attachments":[{"path":"../secret.png","media_type":"image/png"}]}` + "\n" +
		`{"type":"assistant_message","ts":"2026-11-30T00:00:02Z","seq":2,"turn":1,"message":{"role":"assistant","blocks":[{"kind":"text","text":"ok"}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(sessDir, "trace.jsonl"), []byte(traceEscape), 0o600); err != nil {
		t.Fatalf("write trace.jsonl: %v", err)
	}
	if _, err := LoadTrace(traceDir, "bad-att"); err == nil {
		t.Fatal("expected LoadTrace to reject .. attachment path")
	}

	// Test symlink escape rejection.
	if err := os.Symlink(outsideFile, filepath.Join(sessDir, "attachments", "link.png")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	traceSymlink := `{"type":"session_start","ts":"2026-11-30T00:00:00Z","version":2,"session_id":"bad-att","provider":"anthropic","model":"m","work_dir":"/tmp","sandbox":{}}` + "\n" +
		`{"type":"user_message","ts":"2026-11-30T00:00:01Z","seq":1,"turn":1,"text":"hi","attachments":[{"path":"attachments/link.png","media_type":"image/png"}]}` + "\n" +
		`{"type":"assistant_message","ts":"2026-11-30T00:00:02Z","seq":2,"turn":1,"message":{"role":"assistant","blocks":[{"kind":"text","text":"ok"}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(sessDir, "trace.jsonl"), []byte(traceSymlink), 0o600); err != nil {
		t.Fatalf("write symlink trace.jsonl: %v", err)
	}
	if _, err := LoadTrace(traceDir, "bad-att"); err == nil {
		t.Fatal("expected LoadTrace to reject symlink escaping trace dir")
	}
}

func TestScrubMessageCompactionAndTokenEstimationForBlockImage(t *testing.T) {
	// Payload containing a secret-like prefix sk-ant-... to ensure scrubMessage preserves BlockImage.Data verbatim.
	opaqueB64 := "sk-ant-api03-NOTAREALKEYjustOPAQUEbase64PAYLOAD==" + strings.Repeat("QUJDRA==", 400000) // > 3 MB
	imgBlk := model.ImageBlock("image/png", opaqueB64)

	scrubbed := scrubMessage(model.Message{
		Role: model.RoleUser,
		Blocks: []model.Block{
			{Kind: model.BlockText, Text: "bearer sk-ant-api03-1234567890abcdef1234567890"},
			imgBlk,
		},
	})
	if strings.Contains(scrubbed.Blocks[0].Text, "1234567890") {
		t.Fatalf("expected BlockText secret scrubbed, got %q", scrubbed.Blocks[0].Text)
	}
	if scrubbed.Blocks[1].Data != opaqueB64 {
		t.Fatal("scrubMessage must preserve BlockImage.Data verbatim")
	}

	// Fixed token estimate: ~1600 tokens even for >3MB base64 payload.
	if gotBytes := estimateBlockBytes(imgBlk, nil); gotBytes != 6400 {
		t.Fatalf("estimateBlockBytes(BlockImage) = %d, want 6400", gotBytes)
	}
	if gotTokens := estimateBlockTokens(imgBlk, nil, func(s string) int64 { return int64(len(s)) }); gotTokens != imageBlockTokenEstimate {
		t.Fatalf("estimateBlockTokens(BlockImage) = %d, want %d", gotTokens, imageBlockTokenEstimate)
	}
	msgTokens := estimateMessageTokens(model.Message{Role: model.RoleUser, Blocks: []model.Block{imgBlk}}, nil)
	if msgTokens != 1616 {
		t.Fatalf("estimateMessageTokens(image-only) = %d, want 1616", msgTokens)
	}

	// Compaction transcript omits base64 and emits [image attachment (image/png)].
	transcript := formatTranscriptBlock(imgBlk, nil)
	if transcript != "[image attachment (image/png)]\n" {
		t.Fatalf("formatTranscriptBlock = %q, want %q", transcript, "[image attachment (image/png)]\n")
	}
	if strings.Contains(transcript, "QUJDRA") {
		t.Fatal("compaction transcript must never include base64 payload")
	}

	// lastRealUserIndex matches image-only user messages.
	msgs := []SequencedMessage{
		{Seq: 1, Msg: model.Message{Role: model.RoleUser, Blocks: []model.Block{{Kind: model.BlockText, Text: "turn 1"}}}},
		{Seq: 2, Msg: model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "reply 1"}}}},
		{Seq: 3, Msg: model.Message{Role: model.RoleUser, Blocks: []model.Block{imgBlk}}},
	}
	if idx := lastRealUserIndex(msgs, 0); idx != 2 {
		t.Fatalf("lastRealUserIndex = %d, want 2 for image-only user message", idx)
	}

	// buildArchivedMessageCandidate indexes [image: image/png] without indexing blk.Data.
	cand, ok := buildArchivedMessageCandidate(3, 2, model.Message{Role: model.RoleUser, Blocks: []model.Block{imgBlk}})
	if !ok {
		t.Fatal("expected buildArchivedMessageCandidate ok=true for image-only message")
	}
	if !strings.Contains(cand.body, "[image: image/png]") || strings.Contains(cand.body, "QUJDRA") {
		t.Fatalf("unexpected archived candidate body: %q", cand.body)
	}
}

func TestClearQueuePreservesTextsAndAllowsImageOnlyQueue(t *testing.T) {
	fm := &fakeModel{}
	sess, err := NewSession(fm, &fakeSandbox{}, Config{Model: "claude-sonnet-4-5", WorkDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewSession failed: %v", err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	if err := sess.SteerWithBlocks("", nil); err == nil {
		t.Fatal("expected error for empty steer with nil blocks")
	}
	if err := sess.FollowUpWithBlocks(" ", []model.Block{{Kind: model.BlockImage, MediaType: "image/png"}}); err == nil {
		t.Fatal("expected error for empty follow-up with invalid image block")
	}
	if err := sess.SteerWithBlocks("steer text", []model.Block{model.ImageBlock("image/png", "AAAA")}); err != nil {
		t.Fatalf("SteerWithBlocks failed: %v", err)
	}
	if err := sess.FollowUpWithBlocks("", []model.Block{model.ImageBlock("image/gif", "R0lGODlh")}); err != nil {
		t.Fatalf("FollowUpWithBlocks image-only failed: %v", err)
	}
	st, fu := sess.ClearQueue()
	if len(st) != 1 || st[0] != "steer text" || len(fu) != 1 || fu[0] != "" {
		t.Fatalf("ClearQueue = st=%q fu=%q, want [steer text] [\"\"]", st, fu)
	}
}
