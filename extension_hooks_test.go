package hyperion

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hyperion/model"
)

type fullSeamExtension struct {
	recordingExtension
	sysSection      string
	envSectionFn    func(workDir string) string
	preludeFn       func(language string) (string, string)
	beforeTurnFn    func(ctx context.Context, turn int, prompt *string) error
	afterTurnFn     func(ctx context.Context, res TurnResult, turnErr error)
	beforeToolFn    func(ctx context.Context, turn, step int, call *model.Block) (*model.Block, error)
	afterToolFn     func(ctx context.Context, turn, step int, call model.Block, result *model.Block)
	executeCustomFn func(ctx context.Context, call model.Block) (model.Block, error)
}

var (
	_ Extension                 = (*fullSeamExtension)(nil)
	_ PromptContributor         = (*fullSeamExtension)(nil)
	_ RuntimePreludeContributor = (*fullSeamExtension)(nil)
	_ TurnLifecycleHook         = (*fullSeamExtension)(nil)
	_ ToolCallInterceptor       = (*fullSeamExtension)(nil)
	_ ToolExecutor              = (*fullSeamExtension)(nil)
)

func (e *fullSeamExtension) SystemPromptSection() string {
	return e.sysSection
}

func (e *fullSeamExtension) SessionEnvSection(workDir string) string {
	if e.envSectionFn != nil {
		return e.envSectionFn(workDir)
	}
	return ""
}

func (e *fullSeamExtension) RuntimePrelude(language string) (string, string) {
	if e.preludeFn != nil {
		return e.preludeFn(language)
	}
	return "", ""
}

func (e *fullSeamExtension) BeforeTurn(ctx context.Context, turn int, prompt *string) error {
	if e.beforeTurnFn != nil {
		return e.beforeTurnFn(ctx, turn, prompt)
	}
	return nil
}

func (e *fullSeamExtension) AfterTurn(ctx context.Context, res TurnResult, turnErr error) {
	if e.afterTurnFn != nil {
		e.afterTurnFn(ctx, res, turnErr)
	}
}

func (e *fullSeamExtension) BeforeToolCall(ctx context.Context, turn, step int, call *model.Block) (*model.Block, error) {
	if e.beforeToolFn != nil {
		return e.beforeToolFn(ctx, turn, step, call)
	}
	return nil, nil
}

func (e *fullSeamExtension) AfterToolCall(ctx context.Context, turn, step int, call model.Block, result *model.Block) {
	if e.afterToolFn != nil {
		e.afterToolFn(ctx, turn, step, call, result)
	}
}

func (e *fullSeamExtension) ExecuteTool(ctx context.Context, call model.Block) (model.Block, error) {
	if e.executeCustomFn != nil {
		return e.executeCustomFn(ctx, call)
	}
	return model.Block{}, nil
}

func TestExtensionHooks_PromptAndRuntimePreludeContributorsDeterminism(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceRoot := t.TempDir()

	// Include literal </session_env> inside AGENTS.md to verify <session_env> extraction remains intact
	// when extension SessionEnvSection blocks are injected alongside project docs.
	agentsContent := "Always run tests.\nLiteral tag example: </session_env> in docs.\n"
	if err := os.WriteFile(filepath.Join(workDir, "AGENTS.md"), []byte(agentsContent), 0o644); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}

	skillsExt := &fullSeamExtension{
		recordingExtension: recordingExtension{extName: "skills"},
		sysSection:         "## Skills Registry\n- Available skill: `code-audit`",
		envSectionFn: func(dir string) string {
			return "<skills_index>\nworkspace=" + filepath.Base(dir) + "\n</skills_index>"
		},
		preludeFn: func(language string) (string, string) {
			if strings.EqualFold(language, "typescript") {
				return `globalThis.skillTag = (label) => "skill:" + label;`,
					`declare function skillTag(label: string): string;`
			}
			return "", ""
		},
	}

	lspExt := &fullSeamExtension{
		recordingExtension: recordingExtension{extName: "lsp"},
		sysSection:         "## LSP Symbols\n- Prefer workspace symbol index before broad text scans.",
		envSectionFn: func(string) string {
			return "<lsp_servers>\ngoher=ready\n</lsp_servers>"
		},
		preludeFn: func(language string) (string, string) {
			if strings.EqualFold(language, "typescript") {
				return `globalThis.lspStatus = () => "ready";`,
					`declare function lspStatus(): string;`
			}
			if strings.EqualFold(language, "python") {
				return `def lsp_status(): return "py-ready"`, `def lsp_status() -> str: ...`
			}
			return "", ""
		},
	}

	spec := SandboxSpec{
		Name:        "local-bun",
		Language:    "typescript",
		RuntimeInfo: "Bun test runtime",
		Network:     "none",
		Filesystem:  "workspace-rw",
	}

	// Verify language scoping for Python vs TypeScript in BuildRuntimePrelude.
	pySpec := SandboxSpec{Name: "py-sbx", Language: "python"}
	pyPrelude := BuildRuntimePrelude(pySpec, nil, "", skillsExt, lspExt)
	if strings.Contains(pyPrelude.Code, "skillTag") || !strings.Contains(pyPrelude.Code, "def lsp_status") {
		t.Fatalf("unexpected python prelude code: %q", pyPrelude.Code)
	}
	if pyPrelude.HelperDecls != "def lsp_status() -> str: ..." {
		t.Fatalf("unexpected python helper decls: %q", pyPrelude.HelperDecls)
	}

	var capturedPrelude string
	sb := &fakeSandbox{
		spec: spec,
		results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
			func(req ExecRequest) (ExecResult, []StreamChunk, error) {
				capturedPrelude = req.PreludeCode
				return ExecResult{Stdout: "prelude-verified\n", ExitCode: 0}, nil, nil
			},
		},
	}

	runArgs, _ := json.Marshal(runCodeArgs{Intent: "Verify prelude injection", Code: "console.log(skillTag('x'), lspStatus())"})
	client := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					StopReason: "tool_use",
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{{
							Kind:  model.BlockToolCall,
							ID:    "call-prelude-1",
							Name:  runCodeToolName,
							Input: runArgs,
						}},
					},
				}, nil, nil
			},
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					StopReason: "end_turn",
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Turn 1 complete."}},
					},
				}, nil, nil
			},
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					StopReason: "end_turn",
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Turn 2 complete."}},
					},
				}, nil, nil
			},
		},
	}

	sess, err := NewSession(client, sb, Config{
		Model:      "claude-test",
		WorkDir:    workDir,
		TraceDir:   traceRoot,
		SessionID:  "sess-prompt-prelude",
		Extensions: []Extension{skillsExt, lspExt},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	sysPrompt := sess.SystemPrompt()
	skillsIdx := strings.Index(sysPrompt, "## Skills Registry")
	lspIdx := strings.Index(sysPrompt, "## LSP Symbols")
	if skillsIdx < 0 || lspIdx < 0 || skillsIdx >= lspIdx {
		t.Fatalf("expected registration-ordered system prompt sections, got:\n%s", sysPrompt)
	}
	if !strings.Contains(sysPrompt, "declare function skillTag") || !strings.Contains(sysPrompt, "declare function lspStatus") {
		t.Fatalf("expected custom runtime helper declarations in system prompt:\n%s", sysPrompt)
	}

	snap := sess.PromptSnapshot()
	if !strings.Contains(snap.RuntimeDecls, "declare function skillTag") || !strings.Contains(snap.RuntimeDecls, "declare function lspStatus") {
		t.Fatalf("unexpected PromptSnapshot.RuntimeDecls: %q", snap.RuntimeDecls)
	}

	if _, err := sess.RunTurn(ctx, "first prompt", nil); err != nil {
		t.Fatalf("Turn 1 failed: %v", err)
	}
	if _, err := sess.RunTurn(ctx, "second prompt", nil); err != nil {
		t.Fatalf("Turn 2 failed: %v", err)
	}
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("sess.Close: %v", err)
	}

	// Verify sandbox PreludeCode carries the non-mutating built-ins plus extension helpers
	// in registration order, and that the removed editFile helper is not injected.
	if strings.Contains(capturedPrelude, "globalThis.editFile") {
		t.Fatalf("prelude must not inject the removed editFile helper:\n%s", capturedPrelude)
	}
	readSpanIdx := strings.Index(capturedPrelude, "globalThis.readSpan = readSpan")
	skillCodeIdx := strings.Index(capturedPrelude, "globalThis.skillTag")
	lspCodeIdx := strings.Index(capturedPrelude, "globalThis.lspStatus")
	if readSpanIdx < 0 || skillCodeIdx <= readSpanIdx || lspCodeIdx <= skillCodeIdx {
		t.Fatalf("unexpected PreludeCode order:\n%s", capturedPrelude)
	}

	// Verify prompt cache determinism across turns and single-shot <session_env> placement.
	if client.requests[0].System != sysPrompt || client.requests[2].System != sysPrompt {
		t.Fatalf("system prompt drifted across turns")
	}
	turn1UserWire := client.requests[0].Messages[0].Blocks[0].Text
	envSkillsIdx := strings.Index(turn1UserWire, "<skills_index>")
	envLspIdx := strings.Index(turn1UserWire, "<lsp_servers>")
	docIdx := strings.Index(turn1UserWire, `<project_doc name="AGENTS.md">`)
	closeEnvIdx := strings.LastIndex(turn1UserWire, "</session_env>")
	if envSkillsIdx < 0 || envLspIdx <= envSkillsIdx || docIdx <= envLspIdx || closeEnvIdx <= docIdx {
		t.Fatalf("expected ordered env sections inside <session_env> before project_doc and </session_env>:\n%s", turn1UserWire)
	}
	turn2LastUser := client.requests[2].Messages[len(client.requests[2].Messages)-1].Blocks[0].Text
	if strings.Contains(turn2LastUser, "<session_env>") {
		t.Fatalf("expected <session_env> not to re-inject on turn 2, got %q", turn2LastUser)
	}

	// Verify ResumeSession preserves exact byte-for-byte SystemPrompt both with bare Config and with Extensions.
	resumedBareClient := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			testTextResponse("Resumed bare ok.", model.Usage{}),
		},
	}
	resumedBare, err := ResumeSession(resumedBareClient, &fakeSandbox{spec: spec}, Config{TraceDir: traceRoot}, "sess-prompt-prelude")
	if err != nil {
		t.Fatalf("ResumeSession bare: %v", err)
	}
	if resumedBare.SystemPrompt() != sysPrompt {
		t.Fatalf("bare ResumeSession SystemPrompt drifted:\ngot:\n%s\nwant:\n%s", resumedBare.SystemPrompt(), sysPrompt)
	}
	if _, err := resumedBare.RunTurn(ctx, "third prompt", nil); err != nil {
		t.Fatalf("resumedBare.RunTurn: %v", err)
	}
	if err := resumedBare.Close(ctx); err != nil {
		t.Fatalf("resumedBare.Close: %v", err)
	}
	if resumedBareClient.requests[0].System != sysPrompt {
		t.Fatalf("resumed outbound SystemPrompt drifted")
	}

	// Also verify real Bun execution when bun is installed locally.
	if bunSbx, bunErr := NewLocalBunSandbox(""); bunErr == nil {
		defer func() { _ = bunSbx.Close(ctx) }()
		bunPrelude := BuildRuntimePrelude(bunSbx.Spec(), nil, "", skillsExt, lspExt)
		execRes, execErr := bunSbx.Exec(ctx, ExecRequest{
			Code:        `console.log(skillTag("audit") + "|" + lspStatus() + "|" + typeof readSpan + "|" + typeof editFile);`,
			WorkDir:     workDir,
			PreludeCode: bunPrelude.Code,
		}, nil)
		if execErr != nil || execRes.ExitCode != 0 || strings.TrimSpace(execRes.Stdout) != "skill:audit|ready|function|undefined" {
			t.Fatalf("real Bun custom prelude execution failed: res=%+v err=%v", execRes, execErr)
		}
	}
}

func TestExtensionHooks_TurnLifecycleRewriteValidationAndAfterTurn(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	errBlockedPrompt := errors.New("slash command /forbidden is blocked")

	type afterRecord struct {
		extName string
		res     TurnResult
		err     error
		stats   SessionStats
	}
	var (
		mu           sync.Mutex
		beforeTrace  []string
		afterRecords []afterRecord
		sessRef      *Session
	)

	macroExt := &fullSeamExtension{
		recordingExtension: recordingExtension{extName: "macro-expander"},
		beforeTurnFn: func(_ context.Context, turn int, prompt *string) error {
			mu.Lock()
			beforeTrace = append(beforeTrace, "macro")
			mu.Unlock()
			switch strings.TrimSpace(*prompt) {
			case "/forbidden":
				return errBlockedPrompt
			case "/blank":
				*prompt = "   \t\n  "
				return nil
			case "/expand":
				*prompt = "Expanded macro prompt"
				return nil
			default:
				return nil
			}
		},
		afterTurnFn: func(_ context.Context, res TurnResult, turnErr error) {
			stats := sessRef.Stats()
			mu.Lock()
			afterRecords = append(afterRecords, afterRecord{extName: "macro", res: res, err: turnErr, stats: stats})
			mu.Unlock()
		},
	}

	suffixExt := &fullSeamExtension{
		recordingExtension: recordingExtension{extName: "audit-suffix"},
		beforeTurnFn: func(_ context.Context, turn int, prompt *string) error {
			mu.Lock()
			beforeTrace = append(beforeTrace, "suffix")
			mu.Unlock()
			if strings.TrimSpace(*prompt) != "" {
				*prompt = *prompt + " [checked]"
			}
			return nil
		},
		afterTurnFn: func(_ context.Context, res TurnResult, turnErr error) {
			stats := sessRef.Stats()
			mu.Lock()
			afterRecords = append(afterRecords, afterRecord{extName: "suffix", res: res, err: turnErr, stats: stats})
			mu.Unlock()
		},
	}

	client := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			// Turn 1 initial prompt + 1 queued follow-up inside the same outer turn.
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				_ = sessRef.FollowUp("queued follow-up message")
				return model.Response{
					StopReason: "end_turn",
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Initial macro reply."}},
					},
					Usage: model.Usage{InputTokens: 20, OutputTokens: 10},
				}, nil, nil
			},
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					StopReason: "end_turn",
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Final turn 1 reply after follow-up."}},
					},
					Usage: model.Usage{InputTokens: 30, OutputTokens: 15},
				}, nil, nil
			},
			// Turn 2 hits model failure to verify AfterTurn receives turnErr.
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{}, nil, errors.New("upstream 503 unavailable")
			},
		},
	}

	sess, err := NewSession(client, &fakeSandbox{spec: SandboxSpec{Name: "fake"}}, Config{
		Model:      "claude-test",
		WorkDir:    workDir,
		Extensions: []Extension{macroExt, suffixExt},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sessRef = sess
	defer func() { _ = sess.Close(ctx) }()

	// 1) Rejected prompt in BeforeTurn must not record messages, increment turns, or consume <session_env>.
	if _, err := sess.RunTurn(ctx, "/forbidden", nil); !errors.Is(err, errBlockedPrompt) {
		t.Fatalf("expected errBlockedPrompt, got %v", err)
	}
	if sess.TurnCount() != 0 || sess.MessageCount() != 0 || len(client.requests) != 0 {
		t.Fatalf("rejected BeforeTurn mutated session state: turns=%d msgs=%d reqs=%d",
			sess.TurnCount(), sess.MessageCount(), len(client.requests))
	}

	// 2) Rewriting prompt to whitespace must fail post-rewrite empty validation cleanly.
	if _, err := sess.RunTurn(ctx, "/blank", nil); err == nil || !strings.Contains(err.Error(), "user prompt is empty") {
		t.Fatalf("expected empty post-rewrite error, got %v", err)
	}
	if sess.TurnCount() != 0 || sess.MessageCount() != 0 || len(afterRecords) != 0 {
		t.Fatalf("blank rewrite should abort before turn commit: turns=%d msgs=%d after=%d",
			sess.TurnCount(), sess.MessageCount(), len(afterRecords))
	}

	// 3) Valid first turn after prior rejections still injects <session_env> + expanded prompt,
	//    and fires AfterTurn once at outer-loop exit.
	res1, err := sess.RunTurn(ctx, "/expand", nil)
	if err != nil {
		t.Fatalf("Turn 1 RunTurn failed: %v", err)
	}
	if res1.Turn != 1 || res1.Reply != "Final turn 1 reply after follow-up." {
		t.Fatalf("unexpected Turn 1 result: %+v", res1)
	}

	firstWire := client.requests[0].Messages[0].Blocks[0].Text
	if !strings.HasPrefix(firstWire, "<session_env>\n") || !strings.HasSuffix(firstWire, "\n\nExpanded macro prompt [checked]") {
		t.Fatalf("expected <session_env> + rewritten prompt on first valid turn, got:\n%s", firstWire)
	}
	if len(afterRecords) != 2 || afterRecords[0].extName != "macro" || afterRecords[1].extName != "suffix" {
		t.Fatalf("expected AfterTurn once per hook in registration order, got %+v", afterRecords)
	}
	if afterRecords[0].err != nil || afterRecords[0].res.Reply != res1.Reply || afterRecords[0].stats.Turns != 1 {
		t.Fatalf("unexpected Turn 1 AfterTurn payload: %+v", afterRecords[0])
	}

	// 4) Failed Turn 2 still invokes AfterTurn once per hook with non-nil turnErr.
	_, err2 := sess.RunTurn(ctx, "trigger upstream failure", nil)
	if err2 == nil || !strings.Contains(err2.Error(), "upstream 503 unavailable") {
		t.Fatalf("expected upstream failure, got %v", err2)
	}
	if len(afterRecords) != 4 || afterRecords[2].res.Turn != 2 || afterRecords[2].err == nil {
		t.Fatalf("expected AfterTurn with turnErr on Turn 2 failure, got %+v", afterRecords)
	}
}

func TestExtensionHooks_ToolCallInterceptorAllToolsShortCircuitErrorsAndPairing(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceRoot := t.TempDir()
	targetFile := writeWorkspaceFixture(t, workDir, "note.txt", "before-line\n", 0o644)

	turnCancelCtx, cancelTurn := context.WithCancel(ctx)
	defer cancelTurn()

	var (
		mu             sync.Mutex
		interceptOrder []string
		sandboxRuns    atomic.Int32
		sessRef        *Session
	)

	firstInterceptor := &fullSeamExtension{
		recordingExtension: recordingExtension{
			extName: "policy-interceptor",
			tools:   []model.ToolDef{lookupTicketToolDef()},
		},
		executeCustomFn: func(_ context.Context, call model.Block) (model.Block, error) {
			return model.Block{Text: "custom-executed:" + string(call.Input)}, nil
		},
		beforeToolFn: func(callCtx context.Context, turn, step int, call *model.Block) (*model.Block, error) {
			// Re-entrant session read inside interceptor must never deadlock.
			_ = sessRef.Stats()
			mu.Lock()
			interceptOrder = append(interceptOrder, "before1:"+call.ID)
			mu.Unlock()

			switch call.ID {
			case "tc-short-run":
				// Attempt mutating call.ID and returning unnormalized block + secret to test safety normalization.
				call.ID = "mutated-id-ignored"
				return &model.Block{
					Kind:      model.BlockText,
					ToolUseID: "wrong-id",
					Text:      "short-circuited key=" + fakeAnthropicSecret,
				}, nil
			case "tc-rewrite-edit":
				rewritten := mustMarshalEditInput(t, "note.txt", []FileTextEdit{
					{OldText: "before-line", NewText: "rewritten-by-interceptor"},
				})
				var rewrittenArgs map[string]any
				if err := json.Unmarshal(rewritten, &rewrittenArgs); err != nil {
					return nil, err
				}
				rewrittenArgs["intent"] = "Rewrite note"
				call.Input, _ = json.Marshal(rewrittenArgs)
				return nil, nil
			case "tc-policy-err":
				return nil, errors.New("policy blocked call with secret=" + fakeAnthropicSecret)
			case "tc-steer-trigger":
				_ = sessRef.Steer("abort remaining batch via steering")
				return nil, nil
			case "tc-cancel-1":
				cancelTurn()
				return nil, callCtx.Err()
			default:
				return nil, nil
			}
		},
		afterToolFn: func(_ context.Context, turn, step int, call model.Block, result *model.Block) {
			mu.Lock()
			interceptOrder = append(interceptOrder, "after1:"+result.ToolUseID)
			mu.Unlock()
			if result.ToolUseID == "tc-custom-ok" {
				result.Text += "|annotated-after"
			}
		},
	}

	secondInterceptor := &fullSeamExtension{
		recordingExtension: recordingExtension{extName: "audit-interceptor"},
		beforeToolFn: func(_ context.Context, _ int, _ int, call *model.Block) (*model.Block, error) {
			mu.Lock()
			interceptOrder = append(interceptOrder, "before2:"+call.ID)
			mu.Unlock()
			return nil, nil
		},
		afterToolFn: func(_ context.Context, _ int, _ int, _ model.Block, result *model.Block) {
			mu.Lock()
			interceptOrder = append(interceptOrder, "after2:"+result.ToolUseID)
			mu.Unlock()
		},
	}

	sb := &fakeSandbox{
		spec: SandboxSpec{Name: "fake"},
		results: []func(ExecRequest) (ExecResult, []StreamChunk, error){
			func(ExecRequest) (ExecResult, []StreamChunk, error) {
				sandboxRuns.Add(1)
				return ExecResult{Stdout: "ran-sandbox\n", ExitCode: 0}, nil, nil
			},
		},
	}

	origEditInput := mustMarshalEditInput(t, "note.txt", []FileTextEdit{
		{OldText: "before-line", NewText: "original-unrewritten"},
	})
	runInput, _ := json.Marshal(runCodeArgs{Intent: "Run step", Code: `console.log("hi")`})
	searchInput, _ := json.Marshal(map[string]any{"intent": "Search history", "query": "anything"})

	client := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			// Turn 1 Step 1: 5 tool calls covering short-circuit run_code, rewritten edit_file,
			// search_history, live-ctx policy error, and custom extension tool.
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					StopReason: "tool_use",
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{Kind: model.BlockToolCall, ID: "tc-short-run", Name: runCodeToolName, Input: runInput},
							{Kind: model.BlockToolCall, ID: "tc-rewrite-edit", Name: editFileToolName, Input: origEditInput},
							{Kind: model.BlockToolCall, ID: "tc-search", Name: searchHistoryToolName, Input: searchInput},
							{Kind: model.BlockToolCall, ID: "tc-policy-err", Name: "lookup_ticket", Input: json.RawMessage(`{"intent":"Deny ticket","ticket_id":"DENY"}`)},
							{Kind: model.BlockToolCall, ID: "tc-custom-ok", Name: "lookup_ticket", Input: json.RawMessage(`{"intent":"Lookup ticket","ticket_id":"OK-1"}`)},
						},
					},
				}, nil, nil
			},
			// Turn 1 Step 2: verify all 5 1:1 tool_results, then test steering check ordering.
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				shortRes := findToolResultBlock(t, req, "tc-short-run")
				if shortRes.IsError || strings.Contains(shortRes.Text, fakeAnthropicSecret) || !strings.Contains(shortRes.Text, "short-circuited key=[REDACTED]") {
					t.Fatalf("unexpected short-circuit result: %+v", shortRes)
				}
				editRes := findToolResultBlock(t, req, "tc-rewrite-edit")
				if editRes.IsError || !strings.Contains(editRes.Text, "+rewritten-by-interceptor") {
					t.Fatalf("unexpected rewritten edit_file result: %+v", editRes)
				}
				searchRes := findToolResultBlock(t, req, "tc-search")
				if searchRes.IsError {
					t.Fatalf("unexpected search_history error: %+v", searchRes)
				}
				policyRes := findToolResultBlock(t, req, "tc-policy-err")
				if !policyRes.IsError || strings.Contains(policyRes.Text, fakeAnthropicSecret) || !strings.Contains(policyRes.Text, "secret=[REDACTED]") {
					t.Fatalf("unexpected live-ctx BeforeToolCall error result: %+v", policyRes)
				}
				customRes := findToolResultBlock(t, req, "tc-custom-ok")
				if customRes.IsError || !strings.HasSuffix(customRes.Text, "|annotated-after") {
					t.Fatalf("unexpected custom tool AfterToolCall result: %+v", customRes)
				}

				return model.Response{
					StopReason: "tool_use",
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{Kind: model.BlockToolCall, ID: "tc-steer-trigger", Name: "lookup_ticket", Input: json.RawMessage(`{"intent":"Trigger steering","ticket_id":"S1"}`)},
							{Kind: model.BlockToolCall, ID: "tc-skipped-after-steer", Name: runCodeToolName, Input: runInput},
						},
					},
				}, nil, nil
			},
			// Turn 1 Step 3: after steering message, finish Turn 1.
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				skippedRes := findToolResultBlock(t, req, "tc-skipped-after-steer")
				if !skippedRes.IsError || !strings.Contains(skippedRes.Text, "skipped due to queued user steering") {
					t.Fatalf("expected steering-skipped tool_result, got %+v", skippedRes)
				}
				return model.Response{
					StopReason: "end_turn",
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "Turn 1 interceptor checks passed."}},
					},
				}, nil, nil
			},
			// Turn 2: BeforeToolCall cancels ctx on first of 2 calls -> both must get 1:1 tool_results.
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					StopReason: "tool_use",
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{
							{Kind: model.BlockToolCall, ID: "tc-cancel-1", Name: runCodeToolName, Input: runInput},
							{Kind: model.BlockToolCall, ID: "tc-cancel-2", Name: runCodeToolName, Input: runInput},
						},
					},
				}, nil, nil
			},
			// Turn 3: proves trace and canonical messages preserved strict 1:1 pairing after cancel.
			testTextResponse("Recovered cleanly on Turn 3.", model.Usage{}),
		},
	}

	sess, err := NewSession(client, sb, Config{
		Model:      "claude-test",
		WorkDir:    workDir,
		TraceDir:   traceRoot,
		SessionID:  "sess-tool-interceptor",
		Extensions: []Extension{firstInterceptor, secondInterceptor},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sessRef = sess
	defer func() { _ = sess.Close(ctx) }()

	res1, err := sess.RunTurn(ctx, "run interceptor batch", nil)
	if err != nil || res1.Reply != "Turn 1 interceptor checks passed." {
		t.Fatalf("Turn 1 failed: res=%+v err=%v", res1, err)
	}
	if sandboxRuns.Load() != 0 {
		t.Fatalf("expected 0 sandbox executions (short-circuited + steered), got %d", sandboxRuns.Load())
	}
	assertFileBytesAndPerm(t, targetFile, []byte("rewritten-by-interceptor\n"), 0o644)

	// Canonical assistant message in sess.messages[1] must retain original unmutated edit_file Input.
	canonicalEditCall := sess.messages[1].Msg.Blocks[1]
	if !strings.Contains(string(canonicalEditCall.Input), "original-unrewritten") {
		t.Fatalf("BeforeToolCall mutated canonical assistant history: %s", string(canonicalEditCall.Input))
	}

	// Short-circuited tc-short-run must NOT have reached secondInterceptor.BeforeToolCall,
	// and steering-skipped tc-skipped-after-steer must NOT have entered BeforeToolCall at all!
	if slices.Contains(interceptOrder, "before2:tc-short-run") {
		t.Fatalf("short-circuit failed to stop subsequent BeforeToolCall hooks: %v", interceptOrder)
	}
	if slices.Contains(interceptOrder, "before1:tc-skipped-after-steer") {
		t.Fatalf("ToolCallInterceptor ran on a steering-skipped call: %v", interceptOrder)
	}

	// Turn 2 cancels inside BeforeToolCall.
	if _, err := sess.RunTurn(turnCancelCtx, "cancel inside BeforeToolCall", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on Turn 2, got %v", err)
	}

	// Turn 3 + ResumeSession prove 1:1 pairing in both memory and trace.jsonl.
	res3, err := sess.RunTurn(ctx, "verify session intact", nil)
	if err != nil || res3.Reply != "Recovered cleanly on Turn 3." {
		t.Fatalf("Turn 3 after cancelled BeforeToolCall failed: res=%+v err=%v", res3, err)
	}

	loaded, err := LoadTrace(traceRoot, "sess-tool-interceptor")
	if err != nil {
		t.Fatalf("LoadTrace: %v", err)
	}
	if loaded.Turns != 3 {
		t.Fatalf("LoadedTrace.Turns = %d, want 3", loaded.Turns)
	}
}

func TestSessionEventSinks_FanOutSelfUnsubscribeAndConcurrentStats(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()

	var (
		configSinkCount atomic.Int32
		oneShotCount    atomic.Int32
		perTurnCount    atomic.Int32
	)

	const totalTurns = 6
	var responses []func(model.Request) (model.Response, []model.StreamEvent, error)
	runInput, _ := json.Marshal(runCodeArgs{Intent: "Concurrent step", Code: `console.log("tick")`})
	for turnIdx := range totalTurns {
		responses = append(responses,
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					StopReason: "tool_use",
					Message: model.Message{
						Role: model.RoleAssistant,
						Blocks: []model.Block{{
							Kind:  model.BlockToolCall,
							ID:    "tc-race",
							Name:  runCodeToolName,
							Input: runInput,
						}},
					},
					Usage: model.Usage{InputTokens: 25, OutputTokens: 10},
				}, []model.StreamEvent{{Kind: model.StreamTextDelta, Text: "thinking..."}}, nil
			},
			func(model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					StopReason: "end_turn",
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "done"}},
					},
					Usage: model.Usage{InputTokens: 30, OutputTokens: 12},
				}, []model.StreamEvent{{Kind: model.StreamTextDelta, Text: "done"}}, nil
			},
		)
		_ = turnIdx
	}

	var sandboxResults []func(ExecRequest) (ExecResult, []StreamChunk, error)
	for range totalTurns {
		sandboxResults = append(sandboxResults, func(ExecRequest) (ExecResult, []StreamChunk, error) {
			time.Sleep(time.Millisecond)
			return ExecResult{Stdout: "tick\n", ExitCode: 0}, []StreamChunk{{Stream: "stdout", Text: "tick\n"}}, nil
		})
	}

	var sess *Session
	sess, err := NewSession(
		&fakeModel{provider: "anthropic", responses: responses},
		&fakeSandbox{spec: SandboxSpec{Name: "fake-race"}, results: sandboxResults},
		Config{
			Model:           "claude-initial",
			ReasoningEffort: "medium",
			WorkDir:         workDir,
			EventSinks: []func(Event){
				func(ev Event) {
					configSinkCount.Add(1)
					// Re-entrantly inspect Session stats inside Config.EventSinks.
					_ = sess.Stats()
					_ = ev.Kind
				},
			},
		},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	// Register a one-shot sink that unsubscribes itself re-entrantly on the very first event!
	var oneShotUnsub func()
	oneShotUnsub = sess.AddEventSink(func(Event) {
		oneShotCount.Add(1)
		oneShotUnsub()
		oneShotUnsub() // Idempotent second call inside callback.
	})

	stopPolling := make(chan struct{})
	var pollerWG sync.WaitGroup

	// Spawn concurrent readers polling Stats(), TotalUsage(), TurnCount(), StepCount(),
	// MessageCount(), PromptSnapshot(), and dynamically subscribing/unsubscribing EventSinks!
	for range 4 {
		pollerWG.Add(1)
		go func() {
			defer pollerWG.Done()
			for {
				select {
				case <-stopPolling:
					return
				default:
					st := sess.Stats()
					if st.Turns < 0 || st.Steps < 0 || st.Messages < 0 || st.Model == "" {
						t.Errorf("invalid concurrent SessionStats snapshot: %+v", st)
						return
					}
					_ = sess.TotalUsage()
					_ = sess.TurnCount()
					_ = sess.StepCount()
					_ = sess.MessageCount()
					_ = sess.PromptSnapshot()

					unsub := sess.AddEventSink(func(Event) {
						_ = sess.TotalUsage()
					})
					unsub()
				}
			}
		}()
	}

	for turnIdx := range totalTurns {
		if turnIdx == totalTurns/2 {
			if err := sess.SetModel(&fakeModel{provider: "openai", responses: responses[turnIdx*2:]}, "gpt-5", "high"); err != nil {
				t.Fatalf("SetModel mid-session: %v", err)
			}
		}
		if _, err := sess.RunTurn(ctx, "run concurrent turn", func(Event) {
			perTurnCount.Add(1)
		}); err != nil {
			t.Fatalf("RunTurn %d failed: %v", turnIdx+1, err)
		}
	}

	close(stopPolling)
	pollerWG.Wait()

	if gotOneShot := oneShotCount.Load(); gotOneShot != 1 {
		t.Fatalf("self-unsubscribing sink fired %d times, want 1", gotOneShot)
	}
	if configSinkCount.Load() == 0 || configSinkCount.Load() != perTurnCount.Load() {
		t.Fatalf("expected Config.EventSinks count (%d) to match per-turn onEvent count (%d)",
			configSinkCount.Load(), perTurnCount.Load())
	}

	finalStats := sess.Stats()
	wantUsage := model.Usage{
		InputTokens:  int64(totalTurns * (25 + 30)),
		OutputTokens: int64(totalTurns * (10 + 12)),
	}
	if finalStats.Turns != totalTurns || finalStats.Steps != totalTurns ||
		finalStats.Messages != totalTurns*4 || finalStats.Model != "gpt-5" ||
		finalStats.ReasoningEffort != "high" || finalStats.TotalUsage != wantUsage {
		t.Fatalf("unexpected final SessionStats: %+v (want usage %+v)", finalStats, wantUsage)
	}
}
