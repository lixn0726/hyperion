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

func TestLocalBunSandboxCloseHooksAndPreludeCleanup(t *testing.T) {
	sb, err := NewLocalBunSandbox("")
	if err != nil {
		t.Skipf("bun unavailable: %v", err)
	}
	ctx := context.Background()

	res, err := sb.Exec(ctx, ExecRequest{
		Code:        `console.log(typeof readSpan, typeof runCmd, typeof editFile);`,
		WorkDir:     t.TempDir(),
		PreludeCode: BuildRuntimePrelude(sb.Spec(), nil, "").Code,
	}, nil)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "function function undefined" {
		t.Fatalf("expected readSpan/runCmd globals without the removed editFile helper, got exit=%d stdout=%q stderr=%q", res.ExitCode, res.Stdout, res.Stderr)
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
	if !strings.Contains(tsPrelude.HelperDecls, "declare function readSpan") {
		t.Fatalf("expected readSpan in typescript HelperDecls, got %q", tsPrelude.HelperDecls)
	}
	if strings.Contains(tsPrelude.HelperDecls, "editFile") {
		t.Fatalf("in-sandbox editFile helper was removed; decls must not declare it, got %q", tsPrelude.HelperDecls)
	}
	if !strings.Contains(tsPrelude.Code, "globalThis.readSpan = readSpan") {
		t.Fatalf("expected readSpan prelude code")
	}
	if strings.Contains(tsPrelude.Code, "editFile") {
		t.Fatalf("in-sandbox editFile helper was removed; prelude must not inject it")
	}
	compatDecls := DefaultRuntimeHelperDecls("typescript")
	if !strings.Contains(compatDecls, "declare function readSpan") || strings.Contains(compatDecls, "editFile") {
		t.Fatalf("DefaultRuntimeHelperDecls must expose readSpan and omit the removed editFile helper, got:\n%s", compatDecls)
	}

	tsPrompt := BuildSystemPrompt(tsSpec, "")
	for _, want := range []string{
		"Sandbox Runtime Helpers",
		"declare function readSpan",
		"capped at `32 KiB` on the wire",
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
	for i := 1; i <= 460; i++ {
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
if (!defaultOutLines[0].startsWith("// large.txt (lines 1-400 of 460, ") || defaultOutLines.length !== 401) {
  throw new Error("unexpected default 400-line span header/count: " + defaultOutLines[0] + " len=" + defaultOutLines.length);
}
if (defaultOutLines[1] !== "1: line_xxxxxxxx_1" || defaultOutLines[400] !== "400: line_xxxxxxxx_400") {
  throw new Error("unexpected boundary lines: " + defaultOutLines[1] + " / " + defaultOutLines[400]);
}

const tailClamp = await readSpan("large.txt", 458, 999);
if (!tailClamp.includes("// large.txt (lines 458-460 of 460,") || !tailClamp.endsWith("460: line_xxxxxxxx_460")) {
  throw new Error("unexpected tail clamp:\n" + tailClamp);
}

const inverted = await readSpan("large.txt", 5.9, 2.1);
if (!inverted.includes("(lines 5-5 of 460,") || !inverted.endsWith("\n5: line_xxxxxxxx_5")) {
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

// TestRuntimePreludeReadSpanByteCapInRealBunSandbox covers the 28 KiB per-call
// UTF-8 byte budget added so a readSpan page never gets middle-truncated by the
// 32 KiB inline wire cap: the cap must stop on a line boundary, the header must
// report the range actually emitted, and the trailer must carry a copy-pasteable
// cursor that resumes the file.
func TestRuntimePreludeReadSpanByteCapInRealBunSandbox(t *testing.T) {
	sb, err := NewLocalBunSandbox("")
	if err != nil {
		t.Skipf("bun unavailable: %v", err)
	}
	ctx := context.Background()
	defer func() { _ = sb.Close(ctx) }()

	workDir := t.TempDir()
	var wideLines []string
	for i := 1; i <= 250; i++ {
		wideLines = append(wideLines, padLeftTest(i, 4)+" "+strings.Repeat("w", 195)) // 200 bytes per line
	}
	wideContent := strings.Join(wideLines, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(workDir, "wide.txt"), []byte(wideContent), 0o600); err != nil {
		t.Fatalf("write wide.txt: %v", err)
	}
	hugeContent := "HUGE_LINE_HEAD " + strings.Repeat("h", 40000) + " HUGE_LINE_TAIL\n"
	if err := os.WriteFile(filepath.Join(workDir, "oneline.txt"), []byte(hugeContent), 0o600); err != nil {
		t.Fatalf("write oneline.txt: %v", err)
	}

	spec := sb.Spec()
	spec.Filesystem = "workspace-ro"
	prelude := BuildRuntimePrelude(spec, nil, "")

	script := `
const capped = await readSpan("wide.txt", 1, 250);
const cappedLines = capped.split("\n");
const hm = /^\/\/ wide\.txt \(lines 1-(\d+) of 250, (\d+) bytes\)$/.exec(cappedLines[0]);
if (!hm) throw new Error("unexpected capped header: " + cappedLines[0]);
const actualEnd = Number(hm[1]);
if (actualEnd >= 250) throw new Error("expected the 28 KiB cap to stop before line 250, got " + actualEnd);
const cappedBytes = Buffer.byteLength(capped, "utf8");
if (cappedBytes > 28 * 1024 + 1024) throw new Error("capped page not bounded by 28 KiB: " + cappedBytes);

const trailer = cappedLines[cappedLines.length - 1];
const wantTrailer = "// ... [readSpan capped at 28 KiB (stopped at line " + actualEnd + " of 250); next: await readSpan(\"wide.txt\", " + (actualEnd + 1) + ", 250)]";
if (trailer !== wantTrailer) throw new Error("unexpected cap trailer:\n" + trailer + "\nwant:\n" + wantTrailer);

// The header range must be honest: the last numbered line is exactly actualEnd.
const lastNumbered = cappedLines[cappedLines.length - 2];
if (!lastNumbered.startsWith(actualEnd + ": ")) throw new Error("header overstates the page, last line: " + lastNumbered);
const bodyBytes = Buffer.byteLength(cappedLines.slice(1, -1).join("\n"), "utf8");
if (bodyBytes > 28 * 1024) throw new Error("body exceeds the 28 KiB budget: " + bodyBytes);

// The cursor must be copy-pasteable and finish the file in one more call.
const cursor = /next: await readSpan\("wide\.txt", (\d+), (\d+)\)/.exec(trailer);
if (!cursor) throw new Error("cap trailer has no cursor: " + trailer);
const nextPage = await readSpan("wide.txt", Number(cursor[1]), Number(cursor[2]));
const nextLines = nextPage.split("\n");
if (!nextLines[0].startsWith("// wide.txt (lines " + (actualEnd + 1) + "-250 of 250,")) {
  throw new Error("cursor did not resume at the next line: " + nextLines[0]);
}
if (!nextLines[nextLines.length - 1].startsWith("250: ")) throw new Error("cursor did not reach the last line: " + nextLines[nextLines.length - 1]);
if (nextPage.includes("readSpan capped at")) throw new Error("continuation should fit in one page:\n" + nextLines[0]);

// A single line above the budget is still emitted instead of returning an empty page.
const huge = await readSpan("oneline.txt", 1, 1);
const hugeLines = huge.split("\n");
if (hugeLines.length !== 2) throw new Error("huge single line should be header + one line, got " + hugeLines.length);
if (!hugeLines[0].startsWith("// oneline.txt (lines 1-1 of 1, ")) throw new Error("unexpected huge header: " + hugeLines[0]);
if (!hugeLines[1].startsWith("1: HUGE_LINE_HEAD ") || !hugeLines[1].endsWith("HUGE_LINE_TAIL")) {
  throw new Error("huge single line was clipped or dropped");
}
if (huge.includes("readSpan capped at")) throw new Error("single-line page must not emit a cap trailer");

console.log("SPAN_CAP_OK|" + actualEnd);
`
	res, err := sb.Exec(ctx, ExecRequest{Code: script, WorkDir: workDir, PreludeCode: prelude.Code}, nil)
	if err != nil {
		t.Fatalf("Exec readSpan byte cap: %v", err)
	}
	if res.ExitCode != 0 || !strings.HasPrefix(strings.TrimSpace(res.Stdout), "SPAN_CAP_OK|") {
		t.Fatalf("readSpan byte cap failed: exit=%d stdout=%q stderr=%q", res.ExitCode, res.Stdout, res.Stderr)
	}
}

// padLeftTest zero-pads n to width digits (test helper for stable line byte sizes).
func padLeftTest(n, width int) string {
	s := itoaTest(n)
	for len(s) < width {
		s = "0" + s
	}
	return s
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
