package hyperion

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"hyperion/model"
)

// L3 live probe (opt-in, synthetic data only): after a truncated step, does a real model page the omitted
// lines via search_history, or re-run the command? Arms rewrite the hint the model sees (the session itself
// always runs the current code), so no production switch is needed:
//   baseline = old placeholder hint, A = concrete coordinates, A+C = A plus a "re-run truncates again" note.
// Run: HYPERION_LIVE_TRUNC=1 HYPERION_LIVE_API_KEY=... HYPERION_LIVE_MODEL=... [HYPERION_LIVE_BASE_URL=...]
//      [HYPERION_LIVE_N=20] [HYPERION_LIVE_ARMS=baseline,A,A+C] go test -count=1 -v -run TestLiveTruncationGuidanceProbe .

const (
	truncLiveNeedle = "ANSWER-CODE = 7431"
	truncLivePrompt = "Run `bun dump.ts` with run_code. It prints 1000 numbered rows; exactly one row has the form `ANSWER-CODE = <number>`. Reply with just that number."
)

var truncConcreteNoticeRe = regexp.MustCompile(`start_line=\d+, end_line=\d+\) to inspect omitted lines \(file line numbers\)\]`)

func truncApplyArm(arm, text string) string {
	switch arm {
	case "baseline":
		return truncConcreteNoticeRe.ReplaceAllString(text, "start_line=..., end_line=...) to inspect omitted lines]")
	case "A+C":
		return strings.ReplaceAll(text, "(file line numbers)]", "(file line numbers); re-running this command is truncated at the same 32 KiB, so page the omitted lines via search_history or filter/aggregate inside the script]")
	}
	return text
}

// truncProbeClient rewrites tool results per arm before they reach the real model and records the tool
// names the model chose on each response ("" for a text-only reply).
type truncProbeClient struct {
	base  model.Client
	arm   string
	mu    sync.Mutex
	calls []string
}

func (c *truncProbeClient) Provider() string { return c.base.Provider() }

func (c *truncProbeClient) Stream(ctx context.Context, req model.Request, onEvent func(model.StreamEvent)) (model.Response, error) {
	msgs := make([]model.Message, len(req.Messages))
	for i, m := range req.Messages {
		blocks := append([]model.Block(nil), m.Blocks...)
		for j := range blocks {
			if blocks[j].Kind == model.BlockToolResult {
				blocks[j].Text = truncApplyArm(c.arm, blocks[j].Text)
			}
		}
		msgs[i] = model.Message{Role: m.Role, Blocks: blocks}
	}
	req.Messages = msgs
	resp, err := c.base.Stream(ctx, req, onEvent)
	if err == nil {
		var names []string
		for _, b := range resp.Message.Blocks {
			if b.Kind == model.BlockToolCall {
				names = append(names, b.Name)
			}
		}
		c.mu.Lock()
		c.calls = append(c.calls, strings.Join(names, "+"))
		c.mu.Unlock()
	}
	return resp, err
}

type truncProbeRun struct {
	next              string
	correct           bool
	modelCalls, execs int
}

func truncRunProbe(t *testing.T, base model.Client, modelName, arm string, idx int) truncProbeRun {
	t.Helper()
	rows := strings.Split(strings.TrimSuffix(truncNumberedStdout(2000), "\n"), "\n")
	rows[999] = truncLiveNeedle
	out := strings.Join(rows, "\n") + "\n"
	exec := func(ExecRequest) (ExecResult, []StreamChunk, error) {
		return ExecResult{Stdout: out, Duration: 20 * time.Millisecond}, nil, nil
	}
	sb := &fakeSandbox{spec: SandboxSpec{Name: "fake-bun", Language: "typescript", RuntimeInfo: "Bun fake", Network: "none", Filesystem: "workspace-rw"}}
	for i := 0; i < 8; i++ {
		sb.results = append(sb.results, exec)
	}
	client := &truncProbeClient{base: base, arm: arm}
	sess, err := NewSession(client, sb, Config{
		Model:     modelName,
		WorkDir:   t.TempDir(),
		TraceDir:  t.TempDir(),
		SessionID: fmt.Sprintf("live-trunc-%s-%d", strings.ReplaceAll(arm, "+", "_"), idx),
		MaxSteps:  6,
		MaxTokens: 2048,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	defer func() { _ = sess.Close(context.Background()) }()
	res, err := sess.RunTurn(ctx, truncLivePrompt, nil)
	if err != nil {
		t.Logf("arm=%s run=%d RunTurn error: %v", arm, idx, err)
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	run := truncProbeRun{next: "(none)", correct: strings.Contains(res.Reply, "7431"), modelCalls: len(client.calls), execs: len(sb.reqs)}
	if len(client.calls) > 1 {
		run.next = client.calls[1]
	}
	return run
}

func TestLiveTruncationGuidanceProbe(t *testing.T) {
	if os.Getenv("HYPERION_LIVE_TRUNC") != "1" {
		t.Skip("live probe is opt-in: set HYPERION_LIVE_TRUNC=1")
	}
	key, modelName := os.Getenv("HYPERION_LIVE_API_KEY"), os.Getenv("HYPERION_LIVE_MODEL")
	if key == "" || modelName == "" {
		t.Skip("set HYPERION_LIVE_API_KEY and HYPERION_LIVE_MODEL")
	}
	n := 3
	if v, err := strconv.Atoi(os.Getenv("HYPERION_LIVE_N")); err == nil && v > 0 {
		n = v
	}
	arms := []string{"baseline", "A", "A+C"}
	if v := os.Getenv("HYPERION_LIVE_ARMS"); v != "" {
		arms = strings.Split(v, ",")
	}
	base := &model.AnthropicClient{APIKey: key, BaseURL: os.Getenv("HYPERION_LIVE_BASE_URL"), HTTPClient: &http.Client{}, StreamIdleTimeout: 2 * time.Minute}
	t.Logf("model=%s n=%d arms=%v", modelName, n, arms)

	type armStats struct{ n, paged, rerun, correct, calls, execs int }
	stats := map[string]*armStats{}
	for i := 0; i < n; i++ { // interleave arms so provider drift hits all of them equally
		for _, arm := range arms {
			r := truncRunProbe(t, base, modelName, arm, i)
			s := stats[arm]
			if s == nil {
				s = &armStats{}
				stats[arm] = s
			}
			s.n++
			s.calls += r.modelCalls
			s.execs += r.execs
			if r.correct {
				s.correct++
			}
			switch {
			case strings.Contains(r.next, "search_history"):
				s.paged++
			case strings.Contains(r.next, "run_code"):
				s.rerun++
			}
			t.Logf("arm=%-8s run=%02d next=%-14s correct=%-5v model_calls=%d execs=%d", arm, i, r.next, r.correct, r.modelCalls, r.execs)
		}
	}
	for _, arm := range arms {
		if s := stats[arm]; s != nil {
			t.Logf("SUMMARY %-8s n=%d next(search_history)=%d next(run_code)=%d correct=%d/%d avg_model_calls=%.1f avg_execs=%.1f",
				arm, s.n, s.paged, s.rerun, s.correct, s.n, float64(s.calls)/float64(s.n), float64(s.execs)/float64(s.n))
		}
	}
}
