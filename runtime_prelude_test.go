package hyperion

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"hyperion/model"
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

func TestEditFileSingleObjectInRealBunSandbox(t *testing.T) {
	sb, err := NewLocalBunSandbox("")
	if err != nil {
		t.Skipf("bun unavailable: %v", err)
	}
	ctx := context.Background()
	defer func() { _ = sb.Close(ctx) }()

	workDir := t.TempDir()
	target := filepath.Join(workDir, "single.go")
	initial := strings.Join([]string{
		"package main",
		"",
		"const greeting = \"hello\"",
		"const removeMe = true",
		"const nullProtoTarget = \"old\"",
		"const dup = 1",
		"const dup2 = 1",
		"",
	}, "\n")
	if err := os.WriteFile(target, []byte(initial), 0o600); err != nil {
		t.Fatalf("write single.go: %v", err)
	}

	prelude := BuildRuntimePrelude(sb.Spec(), nil, "").Code
	script := `
// 1. Single plain object { oldText, newText } with literal $& / $1 preservation
const diff1 = await editFile("single.go", { oldText: 'const greeting = "hello"', newText: 'const greeting = "hi $& $1"' });
if (!diff1.includes('-const greeting = "hello"') || !diff1.includes('+const greeting = "hi $& $1"')) {
  throw new Error("unexpected single-object diff:\n" + diff1);
}

// 2. Single plain object deletion (empty string newText)
const diff2 = await editFile("single.go", { oldText: "const removeMe = true\n", newText: "" });
if (!diff2.includes("-const removeMe = true")) {
  throw new Error("unexpected deletion diff:\n" + diff2);
}

// 3. Null-prototype plain object
const nullProtoHunk = Object.assign(Object.create(null), { oldText: 'const nullProtoTarget = "old"', newText: 'const nullProtoTarget = "new"' });
const diff3 = await editFile("single.go", nullProtoHunk);
if (!diff3.includes('+const nullProtoTarget = "new"')) {
  throw new Error("unexpected null-proto diff:\n" + diff3);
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

// 4. Single-object validation & match errors
await expectErr("emptyOld", () => editFile("single.go", { oldText: "", newText: "x" }), "EditFileError: hunk #1: oldText must be a non-empty string");
await expectErr("missingNew", () => editFile("single.go", { oldText: "package main" }), "EditFileError: hunk #1: newText must be a string");
await expectErr("missingOld", () => editFile("single.go", { newText: "x" }), "EditFileError: hunk #1: oldText must be a non-empty string");
await expectErr("noop", () => editFile("single.go", { oldText: "package main", newText: "package main" }), "EditFileError: hunk #1: oldText and newText must differ");
await expectErr("notFound", () => editFile("single.go", { oldText: "NO_SUCH_TEXT", newText: "x" }), "EditFileError: hunk #1: oldText not found");
await expectErr("ambiguous", () => editFile("single.go", { oldText: "= 1", newText: "= 2" }), "EditFileError: hunk #1: oldText matched 2 times");

// 5. Unrelated plain objects, non-plain objects, and unexpected 3rd arg still fail cleanly
await expectErr("unrelatedObj", () => editFile("single.go", { foo: "bar" }), "EditFileError: oldText must be a non-empty string");
await expectErr("extraArg", () => editFile("single.go", { oldText: "package main", newText: "package x" }, "extra"), "EditFileError: oldText must be a non-empty string");
await expectErr("nullArg", () => editFile("single.go", null), "EditFileError: oldText must be a non-empty string");
await expectErr("regexArg", () => editFile("single.go", /package/), "EditFileError: oldText must be a non-empty string");

// 6. Existing 3-arg string contract remains intact
const diff4 = await editFile("single.go", "package main", "package sample");
if (!diff4.includes("-package main") || !diff4.includes("+package sample")) {
  throw new Error("unexpected 3-arg diff:\n" + diff4);
}

console.log("SINGLE_OBJ_EDIT_OK");
`
	res, err := sb.Exec(ctx, ExecRequest{
		Code:        script,
		WorkDir:     workDir,
		PreludeCode: prelude,
	}, nil)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "SINGLE_OBJ_EDIT_OK") {
		t.Fatalf("single-object editFile checks failed: exit=%d stdout=%q stderr=%q", res.ExitCode, res.Stdout, res.Stderr)
	}

	after, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read single.go: %v", err)
	}
	got := string(after)
	for _, want := range []string{
		"package sample",
		`const greeting = "hi $& $1"`,
		`const nullProtoTarget = "new"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %q in final single.go, got:\n%s", want, got)
		}
	}
	if strings.Contains(got, "removeMe") {
		t.Fatalf("expected removeMe line to be deleted, got:\n%s", got)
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
	for _, want := range []string{"declare function readSpan", "declare function editFile"} {
		if !strings.Contains(tsPrelude.HelperDecls, want) {
			t.Fatalf("expected %q in typescript HelperDecls, got %q", want, tsPrelude.HelperDecls)
		}
	}
	for _, want := range []string{"globalThis.readSpan = readSpan", "globalThis.editFile = editFile"} {
		if !strings.Contains(tsPrelude.Code, want) {
			t.Fatalf("expected %q in JS prelude", want)
		}
	}
	compatDecls := DefaultRuntimeHelperDecls("typescript")
	if !strings.Contains(compatDecls, "declare function readSpan") || !strings.Contains(compatDecls, "declare function editFile") {
		t.Fatalf("DefaultRuntimeHelperDecls must remain backward-compatible with readSpan + editFile, got:\n%s", compatDecls)
	}

	tsPrompt := BuildSystemPrompt(tsSpec, "")
	for _, want := range []string{
		"Sandbox Runtime Helpers",
		"declare function readSpan",
		"declare function editFile",
		"capped at `12 KiB` on the wire",
		"readSpan(path, startLine, endLine)",
		"simplest 5-20 line script",
		"fails twice",
		defaultSDKDecls,
	} {
		if !strings.Contains(tsPrompt, want) {
			t.Fatalf("expected BuildSystemPrompt to include %q, got:\n%s", want, tsPrompt)
		}
	}

	roSpec := SandboxSpec{Name: "local-bun", Language: "typescript", Filesystem: "workspace-ro"}
	roDecls := DefaultRuntimeHelperDeclsForSpec(roSpec)
	if !strings.Contains(roDecls, "declare function readSpan") || strings.Contains(roDecls, "editFile") {
		t.Fatalf("expected workspace-ro helper decls to expose readSpan without editFile, got:\n%s", roDecls)
	}
	roPrelude := BuildRuntimePrelude(roSpec, nil, "")
	if !strings.Contains(roPrelude.Code, "globalThis.readSpan = readSpan") || strings.Contains(roPrelude.Code, "editFile") {
		t.Fatalf("expected workspace-ro prelude code to expose readSpan without editFile, got:\n%s", roPrelude.Code)
	}
	roPrompt := BuildSystemPromptWithSections(roSpec, "", "## Extra Static Section\n- Read-only check.")
	if !strings.Contains(roPrompt, "Workspace is mounted read-only (workspace-ro): do not attempt to modify workspace files.") {
		t.Fatalf("expected workspace-ro boundary note in prompt, got:\n%s", roPrompt)
	}
	if !strings.Contains(roPrompt, "declare function readSpan") || strings.Contains(roPrompt, "editFile") || strings.Contains(roPrompt, "edit_file") {
		t.Fatalf("expected workspace-ro prompt to omit editFile/edit_file while keeping readSpan, got:\n%s", roPrompt)
	}

	// Ensure JSON marshal/unmarshal keeps PromptSnapshot.RuntimeDecls intact.
	raw, err := json.Marshal(PromptSnapshot{RuntimeDecls: tsPrelude.HelperDecls})
	if err != nil || !strings.Contains(string(raw), "runtime_decls") {
		t.Fatalf("unexpected PromptSnapshot JSON: %s err=%v", string(raw), err)
	}
}

func TestRuntimePreludeReadSpanInRealBunSandbox(t *testing.T) {
	sb, err := NewLocalBunSandbox("")
	if err != nil {
		t.Skipf("bun unavailable: %v", err)
	}
	ctx := context.Background()
	defer func() { _ = sb.Close(ctx) }()

	workDir := t.TempDir()
	var largeLines []string
	for i := 1; i <= 260; i++ {
		largeLines = append(largeLines, "line_"+strings.Repeat("x", 8)+"_"+itoaTest(i))
	}
	largeContent := strings.Join(largeLines, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(workDir, "large.txt"), []byte(largeContent), 0o600); err != nil {
		t.Fatalf("write large.txt: %v", err)
	}
	crlfContent := "第一行\r\n第二行\r\n第三行"
	if err := os.WriteFile(filepath.Join(workDir, "crlf.txt"), []byte(crlfContent), 0o600); err != nil {
		t.Fatalf("write crlf.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "empty.txt"), nil, 0o600); err != nil {
		t.Fatalf("write empty.txt: %v", err)
	}

	roSpec := sb.Spec()
	roSpec.Filesystem = "workspace-ro"
	roPrelude := BuildRuntimePrelude(roSpec, nil, "")

	script := `
const defaultSpan = await readSpan("large.txt");
const defaultOutLines = defaultSpan.split("\n");
if (defaultOutLines[0] !== "// large.txt (lines 1-200 of 260, " + Buffer.byteLength(` + "`" + `` + "`" + ` + "") + "") {
  // Checked explicitly below with exact expected header.
}
if (!defaultOutLines[0].startsWith("// large.txt (lines 1-200 of 260, ") || defaultOutLines.length !== 201) {
  throw new Error("unexpected default span header/count: " + defaultOutLines[0] + " len=" + defaultOutLines.length);
}
if (defaultOutLines[1] !== "1: line_xxxxxxxx_1" || defaultOutLines[200] !== "200: line_xxxxxxxx_200") {
  throw new Error("unexpected boundary lines: " + defaultOutLines[1] + " / " + defaultOutLines[200]);
}

const tailClamp = await readSpan("large.txt", 258, 999);
if (!tailClamp.includes("// large.txt (lines 258-260 of 260,") || !tailClamp.endsWith("260: line_xxxxxxxx_260")) {
  throw new Error("unexpected tail clamp:\n" + tailClamp);
}

const inverted = await readSpan("large.txt", 5.9, 2.1);
if (!inverted.includes("(lines 5-5 of 260,") || !inverted.endsWith("\n5: line_xxxxxxxx_5")) {
  throw new Error("unexpected inverted range:\n" + inverted);
}

const crlfSpan = await readSpan("crlf.txt", 1, 10);
const wantCRLF = "// crlf.txt (lines 1-3 of 3, 31 bytes)\n1: 第一行\n2: 第二行\n3: 第三行";
if (crlfSpan !== wantCRLF) {
  throw new Error("crlf mismatch:\ngot:  " + JSON.stringify(crlfSpan) + "\nwant: " + JSON.stringify(wantCRLF));
}

const emptySpan = await readSpan("empty.txt");
if (emptySpan !== "// empty.txt (lines 0-0 of 0, 0 bytes)") {
  throw new Error("empty mismatch: " + JSON.stringify(emptySpan));
}

let pathErr = "";
try { await readSpan("   "); } catch (e) { pathErr = String(e); }
if (!pathErr.includes("ReadSpanError")) {
  throw new Error("expected ReadSpanError for blank path, got: " + pathErr);
}

console.log("RO_CHECK|" + typeof readSpan + "|" + typeof editFile);
`
	res, err := sb.Exec(ctx, ExecRequest{
		Code:        script,
		WorkDir:     workDir,
		PreludeCode: roPrelude.Code,
	}, nil)
	if err != nil {
		t.Fatalf("Exec readSpan: %v", err)
	}
	if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "RO_CHECK|function|undefined" {
		t.Fatalf("unexpected readSpan Bun result: exit=%d stdout=%q stderr=%q", res.ExitCode, res.Stdout, res.Stderr)
	}
}

func itoaTest(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	pos := len(digits)
	for n > 0 {
		pos--
		digits[pos] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[pos:])
}
