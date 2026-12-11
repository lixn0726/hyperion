package hyperion

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"hyperion/model"
)

type fakeModel struct {
	mu        sync.Mutex
	provider  string
	responses []func(req model.Request) (model.Response, []model.StreamEvent, error)
	requests  []model.Request
}

func (m *fakeModel) Provider() string {
	if m.provider != "" {
		return m.provider
	}
	return "fake-model"
}

func (m *fakeModel) Stream(_ context.Context, req model.Request, onEvent func(model.StreamEvent)) (model.Response, error) {
	m.mu.Lock()
	idx := len(m.requests)
	m.requests = append(m.requests, cloneRequest(req))
	var fn func(model.Request) (model.Response, []model.StreamEvent, error)
	if idx < len(m.responses) {
		fn = m.responses[idx]
	}
	m.mu.Unlock()

	if fn == nil {
		return model.Response{}, errors.New("fakeModel: unexpected extra call")
	}
	resp, events, err := fn(req)
	for _, ev := range events {
		if onEvent != nil {
			onEvent(ev)
		}
	}
	return resp, err
}

func cloneRequest(req model.Request) model.Request {
	msgs := make([]model.Message, len(req.Messages))
	for i, msg := range req.Messages {
		blocks := append([]model.Block(nil), msg.Blocks...)
		msgs[i] = model.Message{Role: msg.Role, Blocks: blocks}
	}
	tools := append([]model.ToolDef(nil), req.Tools...)
	return model.Request{
		SessionID: req.SessionID,
		Model:     req.Model,
		System:    req.System,
		Messages:  msgs,
		Tools:     tools,
		MaxTokens: req.MaxTokens,
	}
}

type fakeSandbox struct {
	mu      sync.Mutex
	spec    SandboxSpec
	results []func(req ExecRequest) (ExecResult, []StreamChunk, error)
	reqs    []ExecRequest
	closed  bool
}

func (s *fakeSandbox) Spec() SandboxSpec {
	return s.spec
}

func (s *fakeSandbox) Exec(_ context.Context, req ExecRequest, onChunk func(StreamChunk)) (ExecResult, error) {
	s.mu.Lock()
	idx := len(s.reqs)
	s.reqs = append(s.reqs, req)
	var fn func(ExecRequest) (ExecResult, []StreamChunk, error)
	if idx < len(s.results) {
		fn = s.results[idx]
	}
	s.mu.Unlock()

	if fn == nil {
		return ExecResult{}, errors.New("fakeSandbox: unexpected exec call")
	}
	res, chunks, err := fn(req)
	for _, ch := range chunks {
		if onChunk != nil {
			onChunk(ch)
		}
	}
	return res, err
}

func (s *fakeSandbox) Close(context.Context) error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}

func TestSystemPromptDeterministic(t *testing.T) {
	spec := SandboxSpec{
		Name:        "local-bun",
		Language:    "typescript",
		RuntimeInfo: "Bun 1.2.0 (TypeScript, top-level await)",
		Network:     "full",
		Filesystem:  "workspace-rw",
	}
	sdkDecls := "declare function readDoc(id: string): Promise<string>;"

	p1 := BuildSystemPrompt(spec, sdkDecls)
	p2 := BuildSystemPrompt(spec, sdkDecls)
	if p1 != p2 {
		t.Fatalf("BuildSystemPrompt is non-deterministic:\n--- p1 ---\n%s\n--- p2 ---\n%s", p1, p2)
	}
	if !strings.Contains(p1, sdkDecls) {
		t.Fatalf("expected system prompt to include SDK declarations")
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("Follow Go conventions.\n"), 0o600); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}
	// Exceed 16 KiB using multi-byte UTF-8 runes so truncation boundary safety is exercised too.
	hugeClaude := strings.Repeat("界", 6000) // 18,000 bytes (> 16 KiB)
	if err := os.WriteFile(filepath.Join(dir, "CLAUDE.md"), []byte(hugeClaude), 0o600); err != nil {
		t.Fatalf("write CLAUDE.md: %v", err)
	}

	envBlock := BuildSessionEnvBlock(dir, spec)
	for _, want := range []string{
		"cwd: " + dir,
		"host_os: " + runtime.GOOS,
		"host_arch: " + runtime.GOARCH,
		"sandbox_runtime: " + spec.RuntimeInfo,
		`<project_doc name="AGENTS.md">`,
		"Follow Go conventions.",
		`<project_doc name="CLAUDE.md">`,
		"... [truncated at 16 KiB; read full file if needed]",
	} {
		if !strings.Contains(envBlock, want) {
			t.Fatalf("BuildSessionEnvBlock missing %q in:\n%s", want, envBlock)
		}
	}
	if !utf8.ValidString(envBlock) {
		t.Fatalf("BuildSessionEnvBlock produced invalid UTF-8 after truncation")
	}
	claudeSection := extractDocSection(t, envBlock, "CLAUDE.md")
	// 18,000 bytes truncated cleanly at 16 KiB must stay well below original length.
	if len(claudeSection) > maxProjectInstructionBytes+128 {
		t.Fatalf("CLAUDE.md section too large after truncation: %d bytes", len(claudeSection))
	}
}

func extractDocSection(t *testing.T, envBlock, name string) string {
	t.Helper()
	startTag := `<project_doc name="` + name + `">`
	start := strings.Index(envBlock, startTag)
	if start < 0 {
		t.Fatalf("missing start tag %s", startTag)
	}
	rest := envBlock[start+len(startTag):]
	end := strings.Index(rest, "</project_doc>")
	if end < 0 {
		t.Fatalf("missing closing project_doc tag for %s", name)
	}
	return rest[:end]
}

func TestSessionMultiStepSelfHealAndTrace(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceRoot := t.TempDir()

	spec := SandboxSpec{
		Name:        "fake-bun",
		Language:    "typescript",
		RuntimeInfo: "Bun fake",
		Network:     "none",
		Filesystem:  "workspace-rw",
	}

	sb := &fakeSandbox{
		spec: spec,
		results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
			func(req ExecRequest) (ExecResult, []StreamChunk, error) {
				chunks := []StreamChunk{{Stream: "stderr", Text: "syntax oops\n"}}
				return ExecResult{
					Stderr:   "syntax oops\n",
					ExitCode: 1,
					Duration: 15 * time.Millisecond,
				}, chunks, nil
			},
			func(req ExecRequest) (ExecResult, []StreamChunk, error) {
				out := "all good\nsecret=sk-ant-1234567890\n"
				chunks := []StreamChunk{{Stream: "stdout", Text: out}}
				return ExecResult{
					Stdout:   out,
					ExitCode: 0,
					Duration: 22 * time.Millisecond,
				}, chunks, nil
			},
		},
	}

	cm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				args, _ := json.Marshal(runCodeArgs{
					Intent: "Run initial check",
					Code:   `console.log(broken(`,
				})
				return model.Response{
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{{
							Kind:  model.BlockToolCall,
							ID:    "c1",
							Name:  "run_code",
							Input: args,
						}},
					},
					StopReason: "tool_use",
					Usage:      model.Usage{InputTokens: 100, OutputTokens: 20, CacheWriteTokens: 50},
				}, nil, nil
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				toolRes := lastToolResult(t, req.Messages, "c1")
				if !toolRes.IsError {
					t.Fatalf("expected step 1 tool result IsError=true, got false")
				}
				if !strings.Contains(toolRes.Text, "syntax oops") || !strings.Contains(toolRes.Text, "[stderr]") {
					t.Fatalf("expected formatted stderr in tool result, got:\n%s", toolRes.Text)
				}

				args, _ := json.Marshal(runCodeArgs{
					Intent: "Fix syntax and re-run",
					Code:   `console.log("all good");`,
				})
				return model.Response{
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{{
							Kind:  model.BlockToolCall,
							ID:    "c2",
							Name:  "run_code",
							Input: args,
						}},
					},
					StopReason: "tool_use",
					Usage:      model.Usage{InputTokens: 120, OutputTokens: 25, CacheReadTokens: 80},
				}, nil, nil
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				toolRes := lastToolResult(t, req.Messages, "c2")
				if toolRes.IsError {
					t.Fatalf("expected step 2 tool result IsError=false, got true: %s", toolRes.Text)
				}
				if !strings.Contains(toolRes.Text, "all good") {
					t.Fatalf("expected stdout in step 2 tool result, got:\n%s", toolRes.Text)
				}
				if strings.Contains(toolRes.Text, "sk-ant-1234567890") || !strings.Contains(toolRes.Text, "[REDACTED]") {
					t.Fatalf("expected scrubbed secret in tool result, got:\n%s", toolRes.Text)
				}
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Finished successfully."}},
					},
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 140, OutputTokens: 15, CacheReadTokens: 120},
				}, []model.StreamEvent{{Kind: model.StreamTextDelta, Text: "Finished successfully."}}, nil
			},
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Second turn ok."}},
					},
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 30, OutputTokens: 5},
				}, []model.StreamEvent{{Kind: model.StreamTextDelta, Text: "Second turn ok."}}, nil
			},
		},
	}

	sess, err := NewSession(cm, sb, Config{
		Model:     "claude-test",
		WorkDir:   workDir,
		TraceDir:  traceRoot,
		SessionID: "sess-test-1",
		MaxSteps:  5,
		MaxTokens: 1024,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() {
		if err := sess.Close(ctx); err != nil {
			t.Fatalf("Session.Close: %v", err)
		}
	}()

	var events []Event
	res, err := sess.RunTurn(ctx, "Fix the script", func(ev Event) {
		events = append(events, ev)
	})
	if err != nil {
		t.Fatalf("RunTurn 1: %v", err)
	}

	if res.Turn != 1 || res.Steps != 2 || res.Reply != "Finished successfully." || res.StopReason != "end_turn" {
		t.Fatalf("unexpected TurnResult: %+v", res)
	}
	wantUsage := model.Usage{
		InputTokens:      360,
		OutputTokens:     60,
		CacheReadTokens:  200,
		CacheWriteTokens: 50,
	}
	if res.Usage != wantUsage {
		t.Fatalf("unexpected TurnResult.Usage: got %+v, want %+v", res.Usage, wantUsage)
	}

	if _, err := sess.RunTurn(ctx, "Follow up", nil); err != nil {
		t.Fatalf("RunTurn 2: %v", err)
	}

	assertRequestsCacheStable(t, cm.requests)
	assertEventKindsPresent(t, events, []EventKind{
		EventStepStart,
		EventStepChunk,
		EventStepEnd,
		EventTextDelta,
		EventUsage,
	})
	var stepStartCodes []string
	for _, ev := range events {
		if ev.Kind == EventStepStart {
			stepStartCodes = append(stepStartCodes, ev.Code)
		}
	}
	if len(stepStartCodes) != 2 || stepStartCodes[0] != "console.log(broken(" || stepStartCodes[1] != `console.log("all good");` {
		t.Fatalf("unexpected EventStepStart codes: %#v", stepStartCodes)
	}

	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Session.Close before trace inspection: %v", err)
	}
	if !sb.closed {
		t.Fatalf("expected sandbox Close to be called")
	}

	verifyTraceArtifacts(t, sess.TraceDir(), sess.TraceFile())
}

func lastToolResult(t *testing.T, msgs []model.Message, toolUseID string) model.Block {
	t.Helper()
	if len(msgs) == 0 {
		t.Fatalf("empty messages")
	}
	last := msgs[len(msgs)-1]
	for _, blk := range last.Blocks {
		if blk.Kind == model.BlockToolResult && blk.ToolUseID == toolUseID {
			return blk
		}
	}
	t.Fatalf("missing tool_result for %q in last message %+v", toolUseID, last)
	return model.Block{}
}

func assertRequestsCacheStable(t *testing.T, reqs []model.Request) {
	t.Helper()
	if len(reqs) < 4 {
		t.Fatalf("expected at least 4 model requests, got %d", len(reqs))
	}
	baseSystem := reqs[0].System
	baseTools, err := json.Marshal(reqs[0].Tools)
	if err != nil {
		t.Fatalf("marshal base tools: %v", err)
	}
	for i, req := range reqs[1:] {
		if req.System != baseSystem {
			t.Fatalf("request %d System changed across turns/steps", i+1)
		}
		gotTools, err := json.Marshal(req.Tools)
		if err != nil {
			t.Fatalf("marshal tools for request %d: %v", i+1, err)
		}
		if string(gotTools) != string(baseTools) {
			t.Fatalf("request %d Tools changed:\ngot:  %s\nwant: %s", i+1, gotTools, baseTools)
		}
	}
}

func assertEventKindsPresent(t *testing.T, events []Event, required []EventKind) {
	t.Helper()
	seen := make(map[EventKind]bool, len(events))
	for _, ev := range events {
		seen[ev.Kind] = true
	}
	for _, kind := range required {
		if !seen[kind] {
			t.Fatalf("expected event kind %q in stream, saw %v", kind, seen)
		}
	}
}

func verifyTraceArtifacts(t *testing.T, traceDir, traceFile string) {
	t.Helper()
	rawTrace, err := os.ReadFile(traceFile)
	if err != nil {
		t.Fatalf("read trace.jsonl: %v", err)
	}
	seenTypes := make(map[string]bool)
	for _, line := range strings.Split(strings.TrimSpace(string(rawTrace)), "\n") {
		if line == "" {
			continue
		}
		var rec struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal trace line %q: %v", line, err)
		}
		seenTypes[rec.Type] = true
	}
	for _, wantType := range []string{"session_start", "user_message", "assistant_message", "code_step", "turn_summary"} {
		if !seenTypes[wantType] {
			t.Fatalf("trace.jsonl missing event type %q; got %v", wantType, seenTypes)
		}
	}

	if _, err := os.Stat(filepath.Join(traceDir, "steps")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("small run_code outputs should not create steps directory, stat err=%v", err)
	}
	if !strings.Contains(string(rawTrace), "[REDACTED]") || strings.Contains(string(rawTrace), "sk-ant-1234567890") {
		t.Fatalf("trace output was not scrubbed as expected")
	}
	for _, line := range strings.Split(strings.TrimSpace(string(rawTrace)), "\n") {
		var rec struct {
			Type   string `json:"type"`
			Script string `json:"script"`
			Out    string `json:"out_file"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil || rec.Type != "code_step" {
			continue
		}
		if rec.Script != "" || rec.Out != "" {
			t.Fatalf("slim code_step unexpectedly references sidecars: %+v", rec)
		}
	}
}

func singleGlobMatch(t *testing.T, pattern string) string {
	t.Helper()
	matches, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatalf("glob %q: %v", pattern, err)
	}
	if len(matches) != 1 {
		t.Fatalf("expected 1 match for %q, got %d (%v)", pattern, len(matches), matches)
	}
	return matches[0]
}

func checkFileContains(t *testing.T, path string, subs ...string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	text := string(data)
	for _, sub := range subs {
		if !strings.Contains(text, sub) {
			t.Fatalf("%s missing %q in:\n%s", path, sub, text)
		}
	}
}

func TestSessionToolErrorsAndMaxSteps(t *testing.T) {
	t.Run("unknown_tool_and_invalid_json", func(t *testing.T) {
		ctx := context.Background()
		sb := &fakeSandbox{spec: SandboxSpec{Name: "fake"}}
		cm := &fakeModel{
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				func(model.Request) (model.Response, []model.StreamEvent, error) {
					return model.Response{
						Message: model.Message{
							Role: model.RoleAssistant,
							Blocks: []model.Block{{
								Kind:  model.BlockToolCall,
								ID:    "u1",
								Name:  "bash",
								Input: json.RawMessage(`{"cmd":"ls"}`),
							}},
						},
					}, nil, nil
				},
				func(req model.Request) (model.Response, []model.StreamEvent, error) {
					res := lastToolResult(t, req.Messages, "u1")
					if !res.IsError || !strings.Contains(res.Text, "unknown tool") {
						t.Fatalf("expected unknown tool IsError=true, got %+v", res)
					}
					return model.Response{
						Message: model.Message{
							Role: model.RoleAssistant,
							Blocks: []model.Block{{
								Kind:  model.BlockToolCall,
								ID:    "u2",
								Name:  "run_code",
								Input: json.RawMessage(`{invalid`),
							}},
						},
					}, nil, nil
				},
				func(req model.Request) (model.Response, []model.StreamEvent, error) {
					res := lastToolResult(t, req.Messages, "u2")
					if !res.IsError || !strings.Contains(res.Text, "invalid run_code JSON arguments") {
						t.Fatalf("expected invalid JSON IsError=true, got %+v", res)
					}
					return model.Response{
						Message: model.Message{
							Role:   model.RoleAssistant,
							Blocks: []model.Block{{Kind: model.BlockText, Text: "Recovered."}},
						},
						StopReason: "end_turn",
					}, nil, nil
				},
			},
		}

		sess, err := NewSession(cm, sb, Config{
			Model:   "test-model",
			WorkDir: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close(ctx)

		res, err := sess.RunTurn(ctx, "do something", nil)
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Reply != "Recovered." {
			t.Fatalf("unexpected reply: %q", res.Reply)
		}
		if len(sb.reqs) != 0 {
			t.Fatalf("expected 0 sandbox calls for invalid tool requests, got %d", len(sb.reqs))
		}
	})

	t.Run("max_steps_exhausted", func(t *testing.T) {
		ctx := context.Background()
		traceRoot := t.TempDir()
		sb := &fakeSandbox{
			spec: SandboxSpec{Name: "fake"},
			results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
				func(ExecRequest) (ExecResult, []StreamChunk, error) {
					return ExecResult{Stdout: "step 1\n", ExitCode: 0}, nil, nil
				},
				func(ExecRequest) (ExecResult, []StreamChunk, error) {
					return ExecResult{Stdout: "step 2\n", ExitCode: 0}, nil, nil
				},
			},
		}

		makeToolResp := func(id string) func(model.Request) (model.Response, []model.StreamEvent, error) {
			return func(model.Request) (model.Response, []model.StreamEvent, error) {
				args, _ := json.Marshal(runCodeArgs{Intent: "Loop step " + id, Code: `console.log("hi");`})
				return model.Response{
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{{
							Kind:  model.BlockToolCall,
							ID:    id,
							Name:  "run_code",
							Input: args,
						}},
					},
					StopReason: "tool_use",
				}, nil, nil
			}
		}

		cm := &fakeModel{
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				makeToolResp("s1"),
				makeToolResp("s2"),
			},
		}

		sess, err := NewSession(cm, sb, Config{
			Model:     "test-model",
			WorkDir:   t.TempDir(),
			TraceDir:  traceRoot,
			SessionID: "sess-max-steps",
			MaxSteps:  2,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close(ctx)

		res, err := sess.RunTurn(ctx, "loop forever", nil)
		if !errors.Is(err, ErrMaxStepsReached) {
			t.Fatalf("expected ErrMaxStepsReached, got %v", err)
		}
		if res.Steps != 2 {
			t.Fatalf("expected Steps == 2, got %d", res.Steps)
		}
		if err := sess.Close(ctx); err != nil {
			t.Fatalf("Session.Close: %v", err)
		}

		raw, err := os.ReadFile(sess.TraceFile())
		if err != nil {
			t.Fatalf("read trace.jsonl: %v", err)
		}
		var foundMaxSteps bool
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			var ev struct {
				Type       string `json:"type"`
				StopReason string `json:"stop_reason"`
				Steps      int    `json:"steps"`
			}
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				t.Fatalf("unmarshal trace line: %v", err)
			}
			if ev.Type == "turn_summary" && ev.StopReason == "max_steps" && ev.Steps == 2 {
				foundMaxSteps = true
			}
		}
		if !foundMaxSteps {
			t.Fatalf("expected turn_summary with stop_reason=max_steps in trace:\n%s", string(raw))
		}
	})
}

func TestLocalBunSandboxIntegration(t *testing.T) {
	sb, err := NewLocalBunSandbox("")
	if err != nil {
		t.Skipf("bun unavailable: %v", err)
	}
	ctx := context.Background()
	defer sb.Close(ctx)

	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-host-secret-123")
	t.Setenv("OPENAI_API_KEY", "sk-host-secret-456")

	t.Run("top_level_await_and_env_scrub", func(t *testing.T) {
		code := `
const v = await Promise.resolve(40 + 2);
console.log("val=" + v);
console.log("ant=" + (process.env.ANTHROPIC_API_KEY ?? ""));
console.log("oai=" + (process.env.OPENAI_API_KEY ?? ""));
`
		res, err := sb.Exec(ctx, ExecRequest{Code: code, WorkDir: t.TempDir()}, nil)
		if err != nil {
			t.Fatalf("Exec: %v", err)
		}
		if res.ExitCode != 0 {
			t.Fatalf("expected ExitCode 0, got %d (stderr=%q)", res.ExitCode, res.Stderr)
		}
		for _, want := range []string{"val=42\n", "ant=\n", "oai=\n"} {
			if !strings.Contains(res.Stdout, want) {
				t.Fatalf("expected %q in stdout, got %q", want, res.Stdout)
			}
		}
		if strings.Contains(res.Stdout, "sk-ant-host-secret-123") || strings.Contains(res.Stdout, "sk-host-secret-456") {
			t.Fatalf("host secret leaked into sandbox stdout: %q", res.Stdout)
		}
	})

	t.Run("non_zero_exit_code", func(t *testing.T) {
		res, err := sb.Exec(ctx, ExecRequest{Code: `process.exit(7);`, WorkDir: t.TempDir()}, nil)
		if err != nil {
			t.Fatalf("Exec: %v", err)
		}
		if res.ExitCode != 7 {
			t.Fatalf("expected ExitCode 7, got %d", res.ExitCode)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		res, err := sb.Exec(ctx, ExecRequest{
			Code:    `await Bun.sleep(5000);`,
			WorkDir: t.TempDir(),
			Timeout: 150 * time.Millisecond,
		}, nil)
		if err != nil {
			t.Fatalf("Exec: %v", err)
		}
		if !res.TimedOut {
			t.Fatalf("expected TimedOut=true, got %+v", res)
		}
	})

	t.Run("stdout_truncation", func(t *testing.T) {
		res, err := sb.Exec(ctx, ExecRequest{
			Code:    `console.log("x".repeat(600 * 1024));`,
			WorkDir: t.TempDir(),
		}, nil)
		if err != nil {
			t.Fatalf("Exec: %v", err)
		}
		if !res.Truncated {
			t.Fatalf("expected Truncated=true, got false")
		}
		if !strings.HasSuffix(res.Stdout, retainedCapNotice) {
			t.Fatalf("expected retainedCapNotice suffix in truncated stdout")
		}
		if len(res.Stdout) != maxStreamRetain+len(retainedCapNotice) {
			t.Fatalf("expected len(Stdout) == %d, got %d", maxStreamRetain+len(retainedCapNotice), len(res.Stdout))
		}
	})
}

func TestSessionResumeRoundtripAndCrashSafety(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceRoot := t.TempDir()
	sessionID := "sess-resume-1"
	spec := SandboxSpec{
		Name:        "fake-bun",
		Language:    "typescript",
		RuntimeInfo: "Bun fake",
		Network:     "none",
		Filesystem:  "workspace-rw",
	}

	makeToolCallResp := func(id, intent, code string, usage model.Usage) func(model.Request) (model.Response, []model.StreamEvent, error) {
		return func(model.Request) (model.Response, []model.StreamEvent, error) {
			args, _ := json.Marshal(runCodeArgs{Intent: intent, Code: code})
			return model.Response{
				Message: model.Message{
					Role: model.RoleAssistant,
					Blocks: []model.Block{{
						Kind:  model.BlockToolCall,
						ID:    id,
						Name:  "run_code",
						Input: args,
					}},
				},
				StopReason: "tool_use",
				Usage:      usage,
			}, nil, nil
		}
	}

	sb1 := &fakeSandbox{
		spec: spec,
		results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{Stdout: "step1-ok\n", ExitCode: 0}, nil, nil
			},
		},
	}
	cm1 := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			makeToolCallResp("tc-1", "Inspect workspace", `console.log("step1-ok");`, model.Usage{InputTokens: 100, OutputTokens: 20, CacheWriteTokens: 40}),
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				res := lastToolResult(t, req.Messages, "tc-1")
				if res.IsError || !strings.Contains(res.Text, "step1-ok") {
					t.Fatalf("unexpected step 1 tool result: %+v", res)
				}
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Turn 1 complete."}},
					},
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 120, OutputTokens: 15, CacheReadTokens: 80},
				}, nil, nil
			},
		},
	}

	sess1, err := NewSession(cm1, sb1, Config{
		Model:     "claude-test",
		WorkDir:   workDir,
		TraceDir:  traceRoot,
		SessionID: sessionID,
		MaxSteps:  5,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	res1, err := sess1.RunTurn(ctx, "First prompt", nil)
	if err != nil {
		t.Fatalf("RunTurn 1: %v", err)
	}
	if res1.Turn != 1 || res1.Steps != 1 {
		t.Fatalf("unexpected Turn 1 result: %+v", res1)
	}
	firstWireUserText := cm1.requests[0].Messages[0].Blocks[0].Text
	if !strings.Contains(firstWireUserText, "cwd: "+workDir) || !strings.Contains(firstWireUserText, "First prompt") {
		t.Fatalf("expected SessionEnvBlock + prompt in Turn 1 wire message, got:\n%s", firstWireUserText)
	}
	if cm1.requests[0].SessionID != sessionID {
		t.Fatalf("expected SessionID %q in Turn 1 request, got %q", sessionID, cm1.requests[0].SessionID)
	}
	traceFile := sess1.TraceFile()
	traceDir := sess1.TraceDir()
	if err := sess1.Close(ctx); err != nil {
		t.Fatalf("sess1.Close: %v", err)
	}

	sb2 := &fakeSandbox{
		spec: spec,
		results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				return ExecResult{Stdout: "step2-ok\n", ExitCode: 0}, nil, nil
			},
		},
	}
	cm2 := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			makeToolCallResp("tc-2", "Run second step", `console.log("step2-ok");`, model.Usage{InputTokens: 50, OutputTokens: 10, CacheReadTokens: 150}),
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				res := lastToolResult(t, req.Messages, "tc-2")
				if res.IsError || !strings.Contains(res.Text, "step2-ok") {
					t.Fatalf("unexpected step 2 tool result: %+v", res)
				}
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Turn 2 complete."}},
					},
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 60, OutputTokens: 12, CacheReadTokens: 180},
				}, nil, nil
			},
		},
	}

	resumed, err := ResumeSession(cm2, sb2, Config{TraceDir: traceRoot}, sessionID)
	if err != nil {
		t.Fatalf("ResumeSession: %v", err)
	}
	if resumed.TurnCount() != 1 || resumed.StepCount() != 1 || resumed.MessageCount() != 4 {
		t.Fatalf("unexpected resumed counts: turns=%d steps=%d msgs=%d", resumed.TurnCount(), resumed.StepCount(), resumed.MessageCount())
	}
	res2, err := resumed.RunTurn(ctx, "Second prompt", nil)
	if err != nil {
		t.Fatalf("RunTurn 2: %v", err)
	}
	if res2.Turn != 2 || res2.Steps != 1 {
		t.Fatalf("unexpected Turn 2 result: %+v", res2)
	}
	if err := resumed.Close(ctx); err != nil {
		t.Fatalf("resumed.Close: %v", err)
	}

	req2 := cm2.requests[0]
	if req2.SessionID != sessionID {
		t.Fatalf("expected SessionID %q in resumed request, got %q", sessionID, req2.SessionID)
	}
	if len(req2.Messages) != 5 {
		t.Fatalf("expected 5 messages in Turn 2 request (4 from Turn 1 + Turn 2 user), got %d", len(req2.Messages))
	}
	if req2.Messages[0].Blocks[0].Text != firstWireUserText {
		t.Fatalf("Turn 1 wire message did not replay byte-identically:\ngot:  %q\nwant: %q", req2.Messages[0].Blocks[0].Text, firstWireUserText)
	}
	if req2.Messages[1].Role != model.RoleAssistant || len(req2.Messages[1].Blocks) == 0 || req2.Messages[1].Blocks[0].ID != "tc-1" {
		t.Fatalf("expected Turn 1 assistant tool call tc-1 at index 1, got %+v", req2.Messages[1])
	}
	if req2.Messages[2].Role != model.RoleUser || len(req2.Messages[2].Blocks) == 0 || req2.Messages[2].Blocks[0].ToolUseID != "tc-1" {
		t.Fatalf("expected Turn 1 tool_result for tc-1 at index 2, got %+v", req2.Messages[2])
	}
	if req2.Messages[3].Role != model.RoleAssistant || extractText(req2.Messages[3]) != "Turn 1 complete." {
		t.Fatalf("expected Turn 1 reply at index 3, got %+v", req2.Messages[3])
	}

	if matches, _ := filepath.Glob(filepath.Join(traceDir, "steps", "*.ts")); len(matches) != 0 {
		t.Fatalf("slim trace unexpectedly materialized step scripts: %v", matches)
	}
	insp, err := InspectTrace(traceRoot, sessionID)
	if err != nil {
		t.Fatalf("InspectTrace slim trace: %v", err)
	}
	var inspectedScripts []string
	for _, ev := range insp.Events {
		if ev.Type == "code_step" {
			inspectedScripts = append(inspectedScripts, ev.ScriptContent)
		}
	}
	if len(inspectedScripts) != 2 || !strings.Contains(inspectedScripts[0], `console.log("step1-ok");`) || !strings.Contains(inspectedScripts[1], `console.log("step2-ok");`) {
		t.Fatalf("InspectTrace did not reconstruct slim step code: %q", inspectedScripts)
	}
	replaySB := &fakeSandbox{spec: spec, results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
		func(req ExecRequest) (ExecResult, []StreamChunk, error) {
			if req.ScriptPath != "" || !strings.Contains(req.Code, `console.log("step1-ok");`) {
				t.Errorf("slim replay did not materialize inline step code: %+v", req)
			}
			return ExecResult{Stdout: "replayed-step1\n", ExitCode: 0}, nil, nil
		},
	}}
	replayed, err := ReplayTraceWithOptions(ctx, replaySB, traceRoot, sessionID, 1, ReplayOptions{AllowWrites: true})
	if err != nil || len(replayed) != 1 || replayed[0].Stdout != "replayed-step1\n" {
		t.Fatalf("ReplayTrace slim step failed: results=%+v err=%v", replayed, err)
	}

	// Simulate a mid-turn crash: append an unpaired assistant tool_call plus a truncated JSON tail.
	dangling, err := json.Marshal(assistantMessageEvent{
		Type: "assistant_message",
		TS:   time.Now().UTC().Format(time.RFC3339Nano),
		Turn: 3,
		Message: model.Message{
			Role: model.RoleAssistant,
			Blocks: []model.Block{{
				Kind:  model.BlockToolCall,
				ID:    "tc-dangling",
				Name:  "run_code",
				Input: json.RawMessage(`{"intent":"crash","code":"console.log(1)"}`),
			}},
		},
	})
	if err != nil {
		t.Fatalf("marshal dangling event: %v", err)
	}
	f, err := os.OpenFile(traceFile, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open traceFile for crash injection: %v", err)
	}
	if _, err := f.Write(append(dangling, []byte("\n{\"type\":\"tool_results\",\"truncated")...)); err != nil {
		_ = f.Close()
		t.Fatalf("append crash tail: %v", err)
	}
	_ = f.Close()

	loaded, err := LoadTrace(traceRoot, sessionID)
	if err != nil {
		t.Fatalf("LoadTrace after crash tail: %v", err)
	}
	// Turn 1 (4 msgs) + Turn 2 (4 msgs) = 8 msgs; dangling assistant tool_call and truncated line must be trimmed.
	if len(loaded.Messages) != 8 {
		t.Fatalf("expected 8 messages after trimming dangling tool call, got %d", len(loaded.Messages))
	}
	for _, msg := range loaded.Messages {
		for _, blk := range msg.Blocks {
			if blk.ID == "tc-dangling" {
				t.Fatalf("dangling tool_call was not trimmed")
			}
		}
	}

	cm3 := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				if len(req.Messages) != 9 {
					t.Fatalf("expected 9 messages after crash-safe resume, got %d", len(req.Messages))
				}
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Recovered after crash."}},
					},
					StopReason: "end_turn",
				}, nil, nil
			},
		},
	}
	resumedAfterCrash, err := ResumeSession(cm3, &fakeSandbox{spec: spec}, Config{TraceDir: traceRoot}, sessionID)
	if err != nil {
		t.Fatalf("ResumeSession after crash: %v", err)
	}
	if _, err := resumedAfterCrash.RunTurn(ctx, "Third prompt", nil); err != nil {
		t.Fatalf("RunTurn 3 after crash: %v", err)
	}
	_ = resumedAfterCrash.Close(ctx)

	// Create a newer session so ListTraces sorting (most-recent first) is exercised.
	time.Sleep(5 * time.Millisecond)
	newerID := "sess-resume-2"
	cmNew := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Hello"}},
					},
					StopReason: "end_turn",
					Usage:      model.Usage{InputTokens: 10, OutputTokens: 5},
				}, nil, nil
			},
		},
	}
	sessNew, err := NewSession(cmNew, &fakeSandbox{spec: spec}, Config{
		Model:     "claude-test",
		WorkDir:   workDir,
		TraceDir:  traceRoot,
		SessionID: newerID,
	})
	if err != nil {
		t.Fatalf("NewSession newer: %v", err)
	}
	if _, err := sessNew.RunTurn(ctx, "Newer prompt", nil); err != nil {
		t.Fatalf("RunTurn newer: %v", err)
	}
	_ = sessNew.Close(ctx)

	summaries, err := ListTraces(traceRoot)
	if err != nil {
		t.Fatalf("ListTraces: %v", err)
	}
	if len(summaries) != 2 {
		t.Fatalf("expected 2 summaries, got %d", len(summaries))
	}
	if summaries[0].SessionID != newerID || summaries[0].FirstPrompt != "Newer prompt" {
		t.Fatalf("expected newer session first, got %+v", summaries[0])
	}
	s1 := summaries[1]
	wantTotal := model.Usage{
		InputTokens:      330,
		OutputTokens:     57,
		CacheReadTokens:  410,
		CacheWriteTokens: 40,
	}
	if s1.SessionID != sessionID || s1.FirstPrompt != "First prompt" || s1.Turns != 4 || s1.Steps != 2 || s1.TotalUsage != wantTotal {
		t.Fatalf("unexpected summary for %s: %+v (want usage %+v)", sessionID, s1, wantTotal)
	}
}

func TestTraceWriterLazyFlushAndNoopSink(t *testing.T) {
	ctx := context.Background()

	t.Run("unused session leaves no trace files on disk", func(t *testing.T) {
		traceRoot := t.TempDir()
		sess, err := NewSession(&fakeModel{provider: "anthropic"}, &fakeSandbox{
			spec: SandboxSpec{Name: "fake"},
		}, Config{
			Model:     "claude-test",
			WorkDir:   t.TempDir(),
			TraceDir:  traceRoot,
			SessionID: "sess-unused",
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		if sess.TraceDir() == "" || sess.TraceFile() == "" {
			t.Fatalf("expected non-empty TraceDir/TraceFile, got dir=%q file=%q", sess.TraceDir(), sess.TraceFile())
		}
		if _, err := os.Stat(sess.TraceDir()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected no trace dir before first message, stat err=%v", err)
		}
		if err := sess.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := os.Stat(sess.TraceDir()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected no trace dir after closing unused session, stat err=%v", err)
		}
		summaries, err := ListTraces(traceRoot)
		if err != nil {
			t.Fatalf("ListTraces: %v", err)
		}
		if len(summaries) != 0 {
			t.Fatalf("expected 0 saved sessions for unused session, got %+v", summaries)
		}
	})

	t.Run("first turn error still flushes prompt, user_message, and failed llm_call", func(t *testing.T) {
		traceRoot := t.TempDir()
		streamBoom := errors.New("upstream timeout")
		sess, err := NewSession(&fakeModel{
			provider: "anthropic",
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				func(model.Request) (model.Response, []model.StreamEvent, error) {
					return model.Response{}, nil, streamBoom
				},
			},
		}, &fakeSandbox{spec: SandboxSpec{Name: "fake"}}, Config{
			Model:     "claude-test",
			WorkDir:   t.TempDir(),
			TraceDir:  traceRoot,
			SessionID: "sess-first-turn-fail",
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer func() { _ = sess.Close(ctx) }()

		_, runErr := sess.RunTurn(ctx, "hello before crash", nil)
		if !errors.Is(runErr, streamBoom) {
			t.Fatalf("expected %v, got %v", streamBoom, runErr)
		}
		if err := sess.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}

		insp, err := InspectTrace(traceRoot, "sess-first-turn-fail")
		if err != nil {
			t.Fatalf("InspectTrace: %v", err)
		}
		if insp.Prompt == nil || insp.Prompt.SessionID != "sess-first-turn-fail" {
			t.Fatalf("expected flushed PromptSnapshot, got %+v", insp.Prompt)
		}
		if len(insp.LLMCalls) != 1 || !strings.Contains(insp.LLMCalls[0].Error, "upstream timeout") {
			t.Fatalf("expected 1 failed LLMCall snapshot, got %+v", insp.LLMCalls)
		}
		var hasSessionStart, hasUserMsg, hasTurnSummary bool
		for _, ev := range insp.Events {
			switch ev.Type {
			case "session_start":
				hasSessionStart = true
			case "user_message":
				hasUserMsg = ev.Text == "hello before crash"
			case "turn_summary":
				hasTurnSummary = strings.Contains(ev.Error, "upstream timeout")
			}
		}
		if !hasSessionStart || !hasUserMsg || !hasTurnSummary {
			t.Fatalf("missing flushed events: start=%v user=%v summary=%v", hasSessionStart, hasUserMsg, hasTurnSummary)
		}
	})

	t.Run("empty TraceDir uses noop sink without disk output", func(t *testing.T) {
		sb := &fakeSandbox{
			spec: SandboxSpec{Name: "fake"},
			results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
				func(req ExecRequest) (ExecResult, []StreamChunk, error) {
					if req.ScriptPath != "" {
						t.Errorf("expected empty ScriptPath with noop sink, got %q", req.ScriptPath)
					}
					return ExecResult{Stdout: "ok\n", ExitCode: 0}, nil, nil
				},
			},
		}
		cm := &fakeModel{
			provider: "anthropic",
			responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
				func(model.Request) (model.Response, []model.StreamEvent, error) {
					args, _ := json.Marshal(runCodeArgs{Intent: "Run check", Code: `console.log("ok")`})
					return model.Response{
						Message: model.Message{
							Role: model.RoleAssistant,
							Blocks: []model.Block{{
								Kind:  model.BlockToolCall,
								ID:    "tc-noop",
								Name:  "run_code",
								Input: args,
							}},
						},
						StopReason: "tool_use",
					}, nil, nil
				},
				func(model.Request) (model.Response, []model.StreamEvent, error) {
					return model.Response{
						Message: model.Message{
							Role:   model.RoleAssistant,
							Blocks: []model.Block{{Kind: model.BlockText, Text: "noop ok"}},
						},
						StopReason: "end_turn",
					}, nil, nil
				},
			},
		}

		sess, err := NewSession(cm, sb, Config{
			Model:   "claude-test",
			WorkDir: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		if sess.TraceDir() != "" || sess.TraceFile() != "" {
			t.Fatalf("expected empty TraceDir/TraceFile for noop sink, got %q / %q", sess.TraceDir(), sess.TraceFile())
		}
		res, err := sess.RunTurn(ctx, "run without trace", nil)
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Reply != "noop ok" {
			t.Fatalf("unexpected reply: %q", res.Reply)
		}
		if err := sess.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}
