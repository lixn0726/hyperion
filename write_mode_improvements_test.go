package hyperion

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"hyperion/model"
)

func TestWriteModeTimeoutDefaultsAndActionableHint(t *testing.T) {
	if got := resolveStepTimeout(0); got != 120*time.Second {
		t.Fatalf("resolveStepTimeout(0) = %v, want 120s", got)
	}
	if got := resolveStepTimeout(180); got != 180*time.Second {
		t.Fatalf("resolveStepTimeout(180) = %v, want 180s", got)
	}
	if got := resolveStepTimeout(999); got != 600*time.Second {
		t.Fatalf("resolveStepTimeout(999) = %v, want 600s", got)
	}

	timedOut := FormatToolResult(ExecResult{
		ExitCode: -1,
		Duration: 120 * time.Second,
		TimedOut: true,
		Stderr:   "killed",
	}, "")
	if !strings.Contains(timedOut, "timeout_hint:") || !strings.Contains(timedOut, "timeout_sec") {
		t.Fatalf("expected actionable timeout_hint on timed-out result, got:\n%s", timedOut)
	}

	normal := FormatToolResult(ExecResult{
		ExitCode: 0,
		Duration: 25 * time.Millisecond,
		Stdout:   "ok",
	}, "")
	if strings.Contains(normal, "timeout_hint:") {
		t.Fatalf("did not expect timeout_hint on normal result, got:\n%s", normal)
	}
}

func TestWriteModePromptDisciplines(t *testing.T) {
	rwSpec := SandboxSpec{Name: "local-bun", Language: "typescript", Network: "full", Filesystem: FilesystemWorkspaceRW}
	roSpec := SandboxSpec{Name: "local-bun", Language: "typescript", Network: "full", Filesystem: FilesystemWorkspaceRO}

	rwPrompt := BuildSystemPrompt(rwSpec, "")
	for _, want := range []string{
		"declare function runCmd",
		"await runCmd(cmd)",
		"timeout_sec",
		"default 120, max 600",
		"declare function editFile(path: string, edits: Array<{ oldText: string; newText: string }>)",
		"batch related edits before building/testing",
		"reuse/refactor existing core parsers/resolvers",
		"real behavioral unit tests (never source-text grep tests)",
	} {
		if !strings.Contains(rwPrompt, want) {
			t.Fatalf("rw prompt missing %q:\n%s", want, rwPrompt)
		}
	}

	roPrompt := BuildSystemPrompt(roSpec, "")
	for _, want := range []string{"declare function readSpan", "declare function runCmd", "await runCmd(cmd)"} {
		if !strings.Contains(roPrompt, want) {
			t.Fatalf("ro prompt missing %q:\n%s", want, roPrompt)
		}
	}
	for _, forbidden := range []string{
		"editFile",
		"edit_file",
		"batch related edits",
		"reuse/refactor existing core parsers/resolvers",
		"source-text grep tests",
	} {
		if strings.Contains(roPrompt, forbidden) {
			t.Fatalf("ro prompt must omit %q:\n%s", forbidden, roPrompt)
		}
	}
}

func TestRunCmdAndMultiHunkEditFileInRealBunSandbox(t *testing.T) {
	sb, err := NewLocalBunSandbox("")
	if err != nil {
		t.Skipf("bun unavailable: %v", err)
	}
	ctx := context.Background()
	defer func() { _ = sb.Close(ctx) }()

	workDir := t.TempDir()
	target := filepath.Join(workDir, "multi.txt")
	initial := "alpha = 1\nbeta = 2\ngamma = 3\ndup = x\ndup = x\n"
	if err := os.WriteFile(target, []byte(initial), 0o600); err != nil {
		t.Fatalf("write multi.txt: %v", err)
	}
	subDir := filepath.Join(workDir, "sub")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}

	prelude := BuildRuntimePrelude(sb.Spec(), nil, "").Code
	script := `
// 1. runCmd exit 0 + env + cwd
const ok = await runCmd("pwd && printf '%s' \"$CUSTOM_VAR\" && printf 'warn_line\\n' >&2", { cwd: "sub", env: { CUSTOM_VAR: "hello_env" } });
if (ok.exitCode !== 0 || ok.timedOut !== false || !ok.stdout.includes("sub") || !ok.stdout.includes("hello_env") || !ok.stderr.includes("warn_line")) {
  throw new Error("unexpected ok runCmd: " + JSON.stringify(ok));
}
if (!ok.output.includes("[cmd] exit_code=0") || !ok.output.includes("[stderr]")) {
  throw new Error("unexpected ok.output: " + ok.output);
}

// 2. runCmd non-zero exit must NOT throw and must retain stderr diagnostics
const fail = await runCmd("echo out_before_fail && echo root_cause_stack >&2 && exit 42");
if (fail.exitCode !== 42 || fail.timedOut !== false || !fail.stdout.includes("out_before_fail") || !fail.stderr.includes("root_cause_stack")) {
  throw new Error("unexpected fail runCmd: " + JSON.stringify(fail));
}

// 3. runCmd timeoutMs terminates child cleanly
const timed = await runCmd("sleep 10", { timeoutMs: 250 });
if (!timed.timedOut || timed.exitCode !== -1 || timed.durationMs > 4000) {
  throw new Error("unexpected timeout runCmd: " + JSON.stringify(timed));
}

// 4. runCmd 512 KiB stream cap with 3-byte CJK runes must remain valid UTF-8 (no U+FFFD)
const big = await runCmd("bun -e 'console.log(\"HEAD_MARK\\n\" + \"汉\".repeat(220000) + \"\\nTAIL_MARK\")'");
if (big.exitCode !== 0 || !big.stdout.includes("HEAD_MARK") || !big.stdout.includes("TAIL_MARK") || !big.stdout.includes("runCmd stream capped at 512 KiB")) {
  throw new Error("unexpected capped runCmd output len=" + big.stdout.length);
}
if (big.stdout.includes("\uFFFD")) {
  throw new Error("runCmd UTF-8 cap split multibyte rune!");
}

// 5. runCmd validation
let cmdErr = "";
try { await runCmd("   "); } catch (e) { cmdErr = String(e); }
if (!cmdErr.includes("RunCmdError")) throw new Error("expected RunCmdError, got: " + cmdErr);

// 6. editFile multi-hunk atomic rollback when hunk #2 fails
let atomicErr = "";
try {
  await editFile("multi.txt", [
    { oldText: "alpha = 1", newText: "alpha = 99" },
    { oldText: "dup = x", newText: "dup = y" },
  ]);
} catch (e) {
  atomicErr = String(e);
}
if (!atomicErr.includes("EditFileError: hunk #2: oldText matched 2 times")) {
  throw new Error("unexpected atomic rollback error: " + atomicErr);
}
const afterFail = await Bun.file("multi.txt").text();
if (!afterFail.includes("alpha = 1")) {
  throw new Error("failed multi-hunk edit mutated file on disk!");
}

// 7. editFile multi-hunk success + literal $& / $1 preservation
const diff = await editFile("multi.txt", [
  { oldText: "alpha = 1", newText: "alpha = 10 $&" },
  { oldText: "gamma = 3", newText: "gamma = 30 $1" },
]);
if (!diff.includes("-alpha = 1") || !diff.includes("+alpha = 10 $&") || !diff.includes("-gamma = 3") || !diff.includes("+gamma = 30 $1")) {
  throw new Error("unexpected multi-hunk diff:\n" + diff);
}

console.log("ALL_PRELUDE_CHECKS_OK");
`
	res, err := sb.Exec(ctx, ExecRequest{
		Code:        script,
		WorkDir:     workDir,
		PreludeCode: prelude,
		Timeout:     30 * time.Second,
	}, nil)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "ALL_PRELUDE_CHECKS_OK") {
		t.Fatalf("prelude checks failed: exit=%d stdout=%q stderr=%q", res.ExitCode, res.Stdout, res.Stderr)
	}

	// Verify read-only spec exposes runCmd and readSpan, but omits editFile.
	roSpec := sb.Spec()
	roSpec.Filesystem = FilesystemWorkspaceRO
	roRes, err := sb.Exec(ctx, ExecRequest{
		Code:        `console.log(typeof readSpan, typeof runCmd, typeof editFile);`,
		WorkDir:     workDir,
		PreludeCode: BuildRuntimePrelude(roSpec, nil, "").Code,
	}, nil)
	if err != nil {
		t.Fatalf("Exec ro: %v", err)
	}
	if strings.TrimSpace(roRes.Stdout) != "function function undefined" {
		t.Fatalf("unexpected ro prelude types: %q", roRes.Stdout)
	}
}

func TestDetectGitHeadLooseDetachedPackedAndWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary unavailable")
	}
	// Non-git dir returns "".
	if head := detectGitHead(t.TempDir()); head != "" {
		t.Fatalf("expected empty head for non-git dir, got %q", head)
	}

	repo := initTempGitRepo(t)
	wantHead := gitOutput(t, repo, "rev-parse", "HEAD")

	// 1. Loose ref (normal repo + nested subdir).
	if got := detectGitHead(repo); got != wantHead {
		t.Fatalf("loose ref head = %q, want %q", got, wantHead)
	}
	sub := filepath.Join(repo, "nested", "dir")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	if got := detectGitHead(sub); got != wantHead {
		t.Fatalf("subdir head = %q, want %q", got, wantHead)
	}

	// 2. Packed refs (`git pack-refs --all` removes loose branch ref).
	gitMustRun(t, repo, "pack-refs", "--all")
	if got := detectGitHead(repo); got != wantHead {
		t.Fatalf("packed-refs head = %q, want %q", got, wantHead)
	}

	// 3. Linked git worktree (.git file with gitdir: + commondir).
	wtDir := filepath.Join(t.TempDir(), "wt")
	gitMustRun(t, repo, "worktree", "add", "-b", "wt-branch", wtDir)
	if got := detectGitHead(wtDir); got != wantHead {
		t.Fatalf("worktree head = %q, want %q", got, wantHead)
	}

	// 4. Detached HEAD.
	gitMustRun(t, wtDir, "checkout", "--detach", "HEAD")
	if got := detectGitHead(wtDir); got != wantHead {
		t.Fatalf("detached head = %q, want %q", got, wantHead)
	}
}

func TestParsePorcelainZStatusRenamesAndSpaces(t *testing.T) {
	raw := []byte(" M dir/file with space.java\x00R  new name.go\x00old name.go\x00?? 中文.txt\x00")
	entries := parsePorcelainZStatus(raw)
	if len(entries) != 4 {
		t.Fatalf("expected 4 entries, got %+v", entries)
	}
	paths := []string{entries[0].path, entries[1].path, entries[2].path, entries[3].path}
	want := []string{"dir/file with space.java", "new name.go", "old name.go", "中文.txt"}
	if !slices.Equal(paths, want) {
		t.Fatalf("paths = %v, want %v", paths, want)
	}
}

func TestSessionWriteTraceRecordsGitHeadAndPerStepChangedFiles(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary unavailable")
	}
	sb, err := NewLocalBunSandbox("")
	if err != nil {
		t.Skipf("bun unavailable: %v", err)
	}
	ctx := context.Background()
	defer func() { _ = sb.Close(ctx) }()

	repo := initTempGitRepo(t)
	wantHead := gitOutput(t, repo, "rev-parse", "HEAD")
	traceRoot := t.TempDir()

	// Step 1: read-only probe using runCmd -> ChangedFiles must be empty.
	step1 := `const r = await runCmd("echo probe_ok"); console.log(r.output);`
	// Step 2: modify tracked file, create untracked file, and write gitignored build/artifact.log.
	step2 := `
await editFile("main.txt", "line1", "line1_v2");
await Bun.write("added.txt", "brand new\n");
const fs = await import("node:fs/promises");
await fs.mkdir("build", { recursive: true });
await Bun.write("build/artifact.log", "ignored build output\n");
console.log("step2_done");
`
	// Step 3: re-modify already-dirty main.txt (must still be detected via mtime/size change).
	step3 := `
await new Promise((r) => setTimeout(r, 20));
await editFile("main.txt", "line1_v2", "line1_v3_longer");
console.log("step3_done");
`

	cm := &fakeModel{
		provider: "anthropic",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			makeRunCodeResponse("tc-1", "Read-only probe with runCmd", step1),
			makeRunCodeResponse("tc-2", "Edit main.txt and add added.txt", step2),
			makeRunCodeResponse("tc-3", "Re-edit dirty main.txt", step3),
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "all done"}},
					},
					StopReason: "end_turn",
				}, nil, nil
			},
		},
	}

	sess, err := NewSession(cm, sb, Config{
		Model:    "claude-test",
		WorkDir:  repo,
		TraceDir: traceRoot,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sessionID := sess.SessionID()
	if _, err := sess.RunTurn(ctx, "do edits", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	_ = sess.Close(ctx)

	insp, err := InspectTrace(traceRoot, sessionID)
	if err != nil {
		t.Fatalf("InspectTrace: %v", err)
	}
	if insp.Meta.GitHead != wantHead {
		t.Fatalf("Meta.GitHead = %q, want %q", insp.Meta.GitHead, wantHead)
	}

	var codeSteps []InspectedEvent
	for _, ev := range insp.Events {
		if ev.Type == "code_step" {
			codeSteps = append(codeSteps, ev)
		}
	}
	if len(codeSteps) != 3 {
		t.Fatalf("expected 3 code_step events, got %d", len(codeSteps))
	}
	if len(codeSteps[0].ChangedFiles) != 0 {
		t.Fatalf("step 1 (read-only) ChangedFiles = %v, want empty", codeSteps[0].ChangedFiles)
	}
	if !slices.Equal(codeSteps[1].ChangedFiles, []string{"added.txt", "main.txt"}) {
		t.Fatalf("step 2 ChangedFiles = %v, want [added.txt main.txt] (build/artifact.log must be ignored)", codeSteps[1].ChangedFiles)
	}
	if !slices.Equal(codeSteps[2].ChangedFiles, []string{"main.txt"}) {
		t.Fatalf("step 3 (re-edit dirty file) ChangedFiles = %v, want [main.txt]", codeSteps[2].ChangedFiles)
	}

	// Standalone `bun run` of step 1 (which calls globalThis.runCmd) must succeed via steps/_prelude.ts.
	step1Script := filepath.Join(insp.TraceDir, filepath.FromSlash(codeSteps[0].Script))
	bunBin, err := exec.LookPath("bun")
	if err == nil {
		cmd := exec.Command(bunBin, "run", step1Script)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "probe_ok") {
			t.Fatalf("standalone bun run of runCmd step failed: err=%v out=%s", err, string(out))
		}
	}
}

func initTempGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitMustRun(t, dir, "init", "-q")
	gitMustRun(t, dir, "config", "user.name", "Test")
	gitMustRun(t, dir, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("build/\n"), 0o600); err != nil {
		t.Fatalf("write .gitignore: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.txt"), []byte("line1\nline2\n"), 0o600); err != nil {
		t.Fatalf("write main.txt: %v", err)
	}
	gitMustRun(t, dir, "add", ".gitignore", "main.txt")
	gitMustRun(t, dir, "commit", "-q", "-m", "init")
	return dir
}

func gitMustRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}
