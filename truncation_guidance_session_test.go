package hyperion

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"hyperion/model"
)

func truncToolCallResp(id, name string, args any) model.Response {
	raw, _ := json.Marshal(args)
	return model.Response{
		Message: model.Message{
			Role:   model.RoleAssistant,
			Blocks: []model.Block{{Kind: model.BlockToolCall, ID: id, Name: name, Input: raw}},
		},
		StopReason: "tool_use",
	}
}

// L2 mechanism test: the hint's coordinates, passed verbatim to search_history inside a real Session,
// read the omitted lines back without re-running the sandbox. This proves the path works; it says
// nothing about whether a real model chooses to page (that is L3).
func TestTruncationHintRoundTripThroughSession(t *testing.T) {
	ctx := context.Background()
	const needle = "NEEDLE-ANSWER-42 found in the omitted middle"
	rows := strings.Split(strings.TrimSuffix(truncNumberedStdout(2000), "\n"), "\n")
	rows[999] = needle // stdout line 1000, well inside the omitted range
	stdout := strings.Join(rows, "\n") + "\n"

	sb := &fakeSandbox{
		spec: SandboxSpec{Name: "fake-bun", Language: "typescript", RuntimeInfo: "Bun fake", Network: "none", Filesystem: "workspace-rw"},
		results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{Stdout: stdout, Duration: 5 * time.Millisecond}, nil, nil
			},
		},
	}

	cm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return truncToolCallResp("c1", "run_code", runCodeArgs{Intent: "dump rows", Code: `console.log("rows")`}), nil, nil
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				tr := lastToolResult(t, req.Messages, "c1")
				if strings.Contains(tr.Text, "NEEDLE-ANSWER-42") {
					t.Fatalf("needle must sit in the omitted range but is visible in the preview:\n%s", tr.Text)
				}
				m := truncHintCoordsRe.FindStringSubmatch(tr.Text)
				if m == nil {
					t.Fatalf("truncated tool result has no concrete search_history coordinates: %s", truncHintLine(tr.Text))
				}
				start, _ := strconv.Atoi(m[2])
				end, _ := strconv.Atoi(m[3])
				return truncToolCallResp("c2", "search_history", map[string]any{"intent": "Read omitted lines", "ref": m[1], "start_line": start, "end_line": end}), nil, nil
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				tr := lastToolResult(t, req.Messages, "c2")
				if tr.IsError || !strings.Contains(tr.Text, "NEEDLE-ANSWER-42") {
					t.Fatalf("search_history(ref from hint) should return the needle, isError=%v text:\n%s", tr.IsError, tr.Text)
				}
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "The answer is 42."}},
					},
					StopReason: "end_turn",
				}, []model.StreamEvent{{Kind: model.StreamTextDelta, Text: "The answer is 42."}}, nil
			},
		},
	}

	sess, err := NewSession(cm, sb, Config{
		Model:     "fake-model",
		WorkDir:   t.TempDir(),
		TraceDir:  t.TempDir(),
		SessionID: "sess-trunc-l2",
		MaxSteps:  5,
		MaxTokens: 1024,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	res, err := sess.RunTurn(ctx, "find the needle in the dump", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Reply != "The answer is 42." || res.StopReason != "end_turn" {
		t.Fatalf("unexpected TurnResult: %+v", res)
	}
	if len(sb.reqs) != 1 {
		t.Fatalf("sandbox ran %d times, want 1 (paging through search_history must not re-execute)", len(sb.reqs))
	}
}
