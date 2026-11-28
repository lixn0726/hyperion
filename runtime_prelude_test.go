package hydrion

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"hydrion/model"
)

func TestEditFileRuntimeHelperInRealBunSandbox(t *testing.T) {
	sb, err := NewLocalBunSandbox("")
	if err != nil {
		t.Skipf("bun unavailable: %v", err)
	}
	ctx := context.Background()
	defer func() { _ = sb.Close(ctx) }()

	workDir := t.TempDir()
	traceRoot := t.TempDir()

	target := filepath.Join(workDir, "sample.go")
	initial := strings.Join([]string{
		"package main",
		"",
		"func greet() string {",
		`	return "hello"`,
		"}",
		"",
		"func dup() int { return 1 }",
		"func dup2() int { return 1 }",
		"",
	}, "\n")
	if err := os.WriteFile(target, []byte(initial), 0o600); err != nil {
		t.Fatalf("write sample.go: %v", err)
	}

	// Verify unique match, literal $&/$1 preservation, and unified diff output,
	// as well as EditFileError guards for 0 matches, >1 matches, and no-op edits.
	script := `
const diff = await editFile("sample.go", 'func greet() string {\n\treturn "hello"\n}', 'func greet() string {\n\treturn "hi $& $1"\n}');
if (!diff.includes("--- a/sample.go") || !diff.includes("+++ b/sample.go") || !diff.includes('-\treturn "hello"') || !diff.includes('+\treturn "hi $& $1"')) {
  throw new Error("unexpected diff:\n" + diff);
}

async function expectErr(label, fn, substr) {
  let caught = null;
  try {
    await fn();
  } catch (e) {
    caught = e instanceof Error ? e.message : String(e);
  }
  if (!caught || !caught.includes(substr)) {
    throw new Error(label + ": expected error containing " + JSON.stringify(substr) + ", got " + JSON.stringify(caught));
  }
}

await expectErr("missing", () => editFile("sample.go", "DOES_NOT_EXIST", "x"), "EditFileError: oldText not found");
await expectErr("ambiguous", () => editFile("sample.go", "return 1", "return 2"), "EditFileError: oldText matched 2 times");
await expectErr("noop", () => editFile("sample.go", 'return "hi $& $1"', 'return "hi $& $1"'), "EditFileError: oldText and newText must differ");
console.log("EDIT_DIFF_OK\n" + diff);
`

	cm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			makeRunCodeResponse("tc-edit-1", "Test editFile runtime helper", script),
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				tr := lastToolResult(t, req.Messages, "tc-edit-1")
				if tr.IsError {
					t.Fatalf("expected step 1 to succeed, got error:\n%s", tr.Text)
				}
				if !strings.Contains(tr.Text, "EDIT_DIFF_OK") || !strings.Contains(tr.Text, `+$1`[:0]) {
					// Keep check focused on marker and diff payload.
				}
				if !strings.Contains(tr.Text, "EDIT_DIFF_OK") || !strings.Contains(tr.Text, `return "hi $& $1"`) {
					t.Fatalf("unexpected step 1 output:\n%s", tr.Text)
				}
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "done"}},
					},
					StopReason: "end_turn",
				}, nil, nil
			},
		},
	}

	sess, err := NewSession(cm, sb, Config{
		Model:    "claude-test",
		WorkDir:  workDir,
		TraceDir: traceRoot,
		Bridge:   nil, // Pure code-only mode without HostBridge.
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	res, err := sess.RunTurn(ctx, "edit sample.go", nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Reply != "done" {
		t.Fatalf("unexpected reply: %q", res.Reply)
	}

	after, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read sample.go after edit: %v", err)
	}
	if !strings.Contains(string(after), `return "hi $& $1"`) {
		t.Fatalf("expected literal $& $1 replacement in sample.go, got:\n%s", string(after))
	}
	if strings.Count(string(after), "return 1") != 2 {
		t.Fatalf("ambiguous edit mutated file unexpectedly:\n%s", string(after))
	}
}

func TestLocalBunSandboxCloseHooksAndPreludeCleanup(t *testing.T) {
	sb, err := NewLocalBunSandbox("")
	if err != nil {
		t.Skipf("bun unavailable: %v", err)
	}
	ctx := context.Background()

	res, err := sb.Exec(ctx, ExecRequest{
		Code:        `console.log(typeof editFile);`,
		WorkDir:     t.TempDir(),
		PreludeCode: BuildRuntimePrelude(sb.Spec(), nil, "").Code,
	}, nil)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "function" {
		t.Fatalf("expected editFile global function, got exit=%d stdout=%q stderr=%q", res.ExitCode, res.Stdout, res.Stderr)
	}

	sb.mu.Lock()
	preludeDir := sb.preludeDir
	sb.mu.Unlock()
	if preludeDir == "" {
		t.Fatal("expected LocalBunSandbox to materialize a prelude dir")
	}

	var order []string
	var dirExistsDuringHook bool
	errHook := errors.New("hook-boom")

	sb.OnClose(func(_ context.Context, ev SandboxCloseEvent) error {
		order = append(order, "first:"+ev.Spec.Name)
		_, statErr := os.Stat(preludeDir)
		dirExistsDuringHook = statErr == nil
		return errHook
	})
	sb.OnClose(func(_ context.Context, _ SandboxCloseEvent) error {
		order = append(order, "second")
		return nil
	})

	closeErr1 := sb.Close(ctx)
	if !errors.Is(closeErr1, errHook) {
		t.Fatalf("expected Close to return joined hook error %v, got %v", errHook, closeErr1)
	}
	if !dirExistsDuringHook {
		t.Fatal("expected close hooks to run before preludeDir removal")
	}
	if !slices.Equal(order, []string{"first:local-bun", "second"}) {
		t.Fatalf("unexpected hook execution order: %v", order)
	}
	if _, err := os.Stat(preludeDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected preludeDir %s to be removed after Close, stat err=%v", preludeDir, err)
	}

	// Idempotent second Close must not re-fire hooks and must return the same error.
	closeErr2 := sb.Close(ctx)
	if !errors.Is(closeErr2, errHook) {
		t.Fatalf("expected second Close to return %v, got %v", errHook, closeErr2)
	}
	if len(order) != 2 {
		t.Fatalf("expected hooks to fire once across repeated Close calls, got %v", order)
	}
}

func TestWithCloseHooksAndConfigOnSandboxClose(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceRoot := t.TempDir()

	sb := &fakeSandbox{
		spec: SandboxSpec{Name: "fake-python", Language: "python"},
	}

	var events []string
	cm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "ok"}},
					},
					StopReason: "end_turn",
				}, nil, nil
			},
		},
	}

	sess, err := NewSession(cm, sb, Config{
		Model:    "claude-test",
		WorkDir:  workDir,
		TraceDir: traceRoot,
		OnSandboxClose: []SandboxCloseHook{
			func(_ context.Context, ev SandboxCloseEvent) error {
				sb.mu.Lock()
				alreadyClosed := sb.closed
				sb.mu.Unlock()
				if alreadyClosed {
					t.Error("expected OnSandboxClose hook to run before inner Sandbox.Close")
				}
				events = append(events, "hook1:"+ev.Spec.Language)
				return nil
			},
			func(_ context.Context, _ SandboxCloseEvent) error {
				events = append(events, "hook2")
				return nil
			},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if _, err := sess.RunTurn(ctx, "hi", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Session.Close: %v", err)
	}

	if !sb.closed {
		t.Fatal("expected inner fakeSandbox to be closed")
	}
	if !slices.Equal(events, []string{"hook1:python", "hook2"}) {
		t.Fatalf("unexpected hook events: %v", events)
	}
}

func TestRuntimePreludeLanguageScopingAndPromptDisciplines(t *testing.T) {
	pySpec := SandboxSpec{Name: "py-sandbox", Language: "python"}
	pyPrelude := BuildRuntimePrelude(pySpec, nil, "")
	if pyPrelude.HelperDecls != "" || pyPrelude.Code != "" {
		t.Fatalf("expected no JS runtime helpers for python sandbox, got %+v", pyPrelude)
	}
	pyPrompt := BuildSystemPrompt(pySpec, "")
	if strings.Contains(pyPrompt, "Sandbox Runtime Helpers") {
		t.Fatalf("did not expect TS runtime helpers section in python prompt:\n%s", pyPrompt)
	}

	tsSpec := SandboxSpec{Name: "local-bun", Language: "typescript"}
	tsPrelude := BuildRuntimePrelude(tsSpec, nil, "")
	if !strings.Contains(tsPrelude.HelperDecls, "declare function editFile") {
		t.Fatalf("expected editFile decl for typescript, got %q", tsPrelude.HelperDecls)
	}
	if !strings.Contains(tsPrelude.Code, "globalThis.editFile = editFile") {
		t.Fatalf("expected globalThis.editFile binding in JS prelude")
	}

	tsPrompt := BuildSystemPrompt(tsSpec, "")
	for _, want := range []string{
		"Sandbox Runtime Helpers",
		"declare function editFile",
		"simplest 5-20 line script",
		"fails twice",
		defaultSDKDecls,
	} {
		if !strings.Contains(tsPrompt, want) {
			t.Fatalf("expected BuildSystemPrompt to include %q, got:\n%s", want, tsPrompt)
		}
	}

	// Ensure JSON marshal/unmarshal keeps PromptSnapshot.RuntimeDecls intact.
	raw, err := json.Marshal(PromptSnapshot{RuntimeDecls: tsPrelude.HelperDecls})
	if err != nil || !strings.Contains(string(raw), "runtime_decls") {
		t.Fatalf("unexpected PromptSnapshot JSON: %s err=%v", string(raw), err)
	}
}
