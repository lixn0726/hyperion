package rpc

import (
	"context"
	"hyperion"
	"hyperion/model"
	"strings"
	"testing"
)

func TestGetMessagesReturnsFullTranscriptAfterCompaction(t *testing.T) {
	rt := newFakeRuntime()
	rt.active.mu.Lock()
	rt.active.messages = []hyperion.SequencedMessage{
		{Seq: 1, Msg: model.Message{Role: model.RoleUser, Blocks: []model.Block{{Kind: model.BlockText, Text: "pre-compact-user"}}}},
		{Seq: 2, Msg: model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "pre-compact-assistant"}}}},
		{Seq: 3, Msg: model.Message{Role: model.RoleUser, Blocks: []model.Block{{Kind: model.BlockText, Text: "post-compact-user"}}}},
		{Seq: 4, Msg: model.Message{Role: model.RoleAssistant, Blocks: []model.Block{{Kind: model.BlockText, Text: "post-compact-assistant"}}}},
	}
	rt.active.state.Messages = 4
	rt.active.mu.Unlock()
	h := newPipeHarness(t, rt, nil, nil, 0)
	client := NewClient(h.clientIn, h.clientOut)
	defer client.Close()
	msgs, err := client.GetMessages(context.Background())
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 4 {
		t.Fatalf("get_messages len=%d want 4", len(msgs))
	}
	joined := ""
	for _, m := range msgs {
		for _, b := range m.Message.Blocks {
			joined += b.Text + "\n"
		}
	}
	for _, want := range []string{"pre-compact-user", "pre-compact-assistant", "post-compact-user"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q: %q", want, joined)
		}
	}
}
