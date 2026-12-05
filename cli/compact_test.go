package cli

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"hyperion"
	"hyperion/model"
)

type blockingCompactModelClient struct {
	startedCh chan struct{}
	replyText string
}

func (c *blockingCompactModelClient) Provider() string { return "openai" }

func (c *blockingCompactModelClient) Stream(ctx context.Context, _ model.Request, _ func(model.StreamEvent)) (model.Response, error) {
	if c.startedCh != nil {
		c.startedCh <- struct{}{}
		<-ctx.Done()
		return model.Response{}, ctx.Err()
	}
	return model.Response{
		StopReason: "end_turn",
		Message: model.Message{
			Role:   model.RoleAssistant,
			Blocks: []model.Block{{Kind: model.BlockText, Text: c.replyText}},
		},
	}, nil
}

func TestRunCompactCommand_InterruptSignalCancelsWithoutExitingREPL(t *testing.T) {
	client := &blockingCompactModelClient{}
	sess, err := hyperion.NewSession(client, stubSandbox{}, hyperion.Config{
		Model:   "gpt-test",
		WorkDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	chunk := strings.Repeat("interruptible compact turn payload ", 600)
	for _, turnPrompt := range []string{"Turn 1\n" + chunk, "Turn 2\n" + chunk} {
		client.replyText = "Reply\n" + chunk
		if _, err := sess.RunTurn(context.Background(), turnPrompt, nil); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
	}

	client.startedCh = make(chan struct{}, 1)
	sigCh := make(chan os.Signal, 1)

	go func() {
		<-client.startedCh
		sigCh <- os.Interrupt
	}()

	var errBuf bytes.Buffer
	runCompactCommand(&errBuf, sess, sigCh)
	if !strings.Contains(errBuf.String(), "[compact canceled]") {
		t.Fatalf("expected [compact canceled] on SIGINT, got %q", errBuf.String())
	}
	if len(sigCh) != 0 {
		t.Fatalf("expected sigCh interrupt consumed by /compact so REPL loop stays open")
	}

	// Subsequent turn on the same session still works after canceled /compact.
	client.startedCh = nil
	client.replyText = "post-cancel reply ok"
	turnRes, err := sess.RunTurn(context.Background(), "follow-up after canceled compact", nil)
	if err != nil || turnRes.Reply != "post-cancel reply ok" {
		t.Fatalf("expected session usable after canceled /compact, got res=%+v err=%v", turnRes, err)
	}
}
