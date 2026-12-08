package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"hyperion"
	"hyperion/sdk"
)

func TestResolveReplayExecutionPlan(t *testing.T) {
	traceRoot := t.TempDir()
	origDir := t.TempDir()
	cloneDir := t.TempDir()

	rwSpec := hyperion.SandboxSpec{Name: "local-bun", Language: "typescript", Filesystem: hyperion.FilesystemWorkspaceRW}
	roSpec := hyperion.SandboxSpec{Name: "local-bun", Language: "typescript", Filesystem: hyperion.FilesystemWorkspaceRO}
	writeSyntheticReplayTrace(t, traceRoot, "sess-rw", origDir, rwSpec, `console.log("rw");`)
	writeSyntheticReplayTrace(t, traceRoot, "sess-ro", origDir, roSpec, `console.log("ro");`)

	sm := sdk.NewSessionManager(traceRoot)
	cases := []struct {
		name            string
		sessionID       string
		opts            options
		wantOverrideDir string
		wantEffective   string
		wantReadOnly    bool
		wantAllowWrites bool
	}{
		{
			name:            "explicit cwd overrides meta WorkDir",
			sessionID:       "sess-rw",
			opts:            options{cwd: cloneDir, cwdSet: true},
			wantOverrideDir: cloneDir,
			wantEffective:   cloneDir,
			wantReadOnly:    false,
		},
		{
			name:            "implicit cwd preserves meta WorkDir",
			sessionID:       "sess-rw",
			opts:            options{cwd: cloneDir, cwdSet: false},
			wantOverrideDir: "",
			wantEffective:   origDir,
			wantReadOnly:    false,
		},
		{
			name:            "workspace-ro session auto-inherits read-only when flag omitted",
			sessionID:       "sess-ro",
			opts:            options{cwd: cloneDir, cwdSet: false, readOnly: false, readOnlySet: false},
			wantOverrideDir: "",
			wantEffective:   origDir,
			wantReadOnly:    true,
		},
		{
			name:            "explicit -read-only=false overrides workspace-ro inheritance",
			sessionID:       "sess-ro",
			opts:            options{cwd: cloneDir, cwdSet: true, readOnly: false, readOnlySet: true},
			wantOverrideDir: cloneDir,
			wantEffective:   cloneDir,
			wantReadOnly:    false,
		},
		{
			name:            "explicit -read-only=true enforces read-only on workspace-rw session",
			sessionID:       "sess-rw",
			opts:            options{readOnly: true, readOnlySet: true},
			wantOverrideDir: "",
			wantEffective:   origDir,
			wantReadOnly:    true,
		},
		{
			name:            "-replay-writes passes through to ReplayOpts.AllowWrites",
			sessionID:       "sess-ro",
			opts:            options{readOnly: false, readOnlySet: true, replayWrites: true, replayWritesSet: true},
			wantOverrideDir: "",
			wantEffective:   origDir,
			wantReadOnly:    false,
			wantAllowWrites: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			override := ""
			if tc.opts.cwdSet {
				override = tc.opts.cwd
			}
			got, err := sm.PlanReplay("", tc.sessionID, sdk.ReplayPlanOptions{
				WorkDirOverride:  override,
				ReadOnly:         tc.opts.readOnly,
				ReadOnlyExplicit: tc.opts.readOnlySet,
				AllowWrites:      tc.opts.replayWrites,
				AllWorkspaces:    true,
			})
			if err != nil {
				t.Fatalf("PlanReplay failed: %v", err)
			}
			if got.ReplayOpts.WorkDir != tc.wantOverrideDir {
				t.Fatalf("ReplayOpts.WorkDir = %q, want %q", got.ReplayOpts.WorkDir, tc.wantOverrideDir)
			}
			if got.ReplayOpts.AllowWrites != tc.wantAllowWrites {
				t.Fatalf("ReplayOpts.AllowWrites = %t, want %t", got.ReplayOpts.AllowWrites, tc.wantAllowWrites)
			}
			if got.WorkDir != tc.wantEffective {
				t.Fatalf("effective WorkDir = %q, want %q", got.WorkDir, tc.wantEffective)
			}
			if got.ReadOnly != tc.wantReadOnly {
				t.Fatalf("ReadOnly = %t, want %t", got.ReadOnly, tc.wantReadOnly)
			}
		})
	}
}

func TestReplayParseOptionsReadOnlyExplicitFlagTracking(t *testing.T) {
	traceRoot := t.TempDir()

	omitted, err := parseOptions([]string{"-trace-dir", traceRoot, "-replay", "latest"})
	if err != nil {
		t.Fatalf("parseOptions omitted: %v", err)
	}
	if omitted.readOnly || omitted.readOnlySet {
		t.Fatalf("expected readOnly=false, readOnlySet=false when omitted; got %t/%t", omitted.readOnly, omitted.readOnlySet)
	}

	enabled, err := parseOptions([]string{"-trace-dir", traceRoot, "-read-only", "-replay", "latest"})
	if err != nil {
		t.Fatalf("parseOptions -read-only: %v", err)
	}
	if !enabled.readOnly || !enabled.readOnlySet {
		t.Fatalf("expected readOnly=true, readOnlySet=true; got %t/%t", enabled.readOnly, enabled.readOnlySet)
	}

	disabled, err := parseOptions([]string{"-trace-dir", traceRoot, "-read-only=false", "-replay", "latest"})
	if err != nil {
		t.Fatalf("parseOptions -read-only=false: %v", err)
	}
	if disabled.readOnly || !disabled.readOnlySet {
		t.Fatalf("expected readOnly=false, readOnlySet=true; got %t/%t", disabled.readOnly, disabled.readOnlySet)
	}

	writes, err := parseOptions([]string{"-trace-dir", traceRoot, "-replay-writes", "-replay", "latest"})
	if err != nil {
		t.Fatalf("parseOptions -replay-writes: %v", err)
	}
	if !writes.replayWrites || !writes.replayWritesSet {
		t.Fatalf("expected replayWrites=true, replayWritesSet=true; got %t/%t", writes.replayWrites, writes.replayWritesSet)
	}

	// -replay-writes without -replay is a no-op and must be rejected.
	if _, err := parseOptions([]string{"-trace-dir", traceRoot, "-replay-writes"}); err == nil {
		t.Fatal("expected -replay-writes without -replay to be rejected")
	}

	// -replay-writes combined with -read-only silently disables the flag, so it must be rejected.
	if _, err := parseOptions([]string{"-trace-dir", traceRoot, "-read-only", "-replay-writes", "-replay", "latest"}); err == nil {
		t.Fatal("expected -replay-writes with -read-only to be rejected")
	}
}

func TestReplayCommandCwdOverrideAndWorkspaceROInheritance(t *testing.T) {
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skip("bun binary unavailable")
	}

	traceRoot := t.TempDir()
	origDir := t.TempDir()
	cloneDir := t.TempDir()

	if err := os.WriteFile(filepath.Join(origDir, "target.txt"), []byte("before\n"), 0o600); err != nil {
		t.Fatalf("write orig target.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cloneDir, "target.txt"), []byte("before\n"), 0o600); err != nil {
		t.Fatalf("write clone target.txt: %v", err)
	}

	// 1. Writable session recorded in origDir, replayed with explicit -cwd cloneDir.
	rwSessionID := "sess-cli-replay-cwd"
	rwSpec := hyperion.SandboxSpec{Name: "local-bun", Language: "typescript", Network: "full", Filesystem: hyperion.FilesystemWorkspaceRW}
	writeSyntheticReplayTrace(t, traceRoot, rwSessionID, origDir, rwSpec,
		`{ const before = await Bun.file("target.txt").text(); await Bun.write("target.txt", before.replace("before", "after")); } await Bun.write("clone_only.txt", "ok\n");`)

	optsCwd, err := parseOptions([]string{"-trace-dir", traceRoot, "-cwd", cloneDir, "-replay-writes", "-replay", rwSessionID})
	if err != nil {
		t.Fatalf("parseOptions cwd override: %v", err)
	}
	var cwdBuf bytes.Buffer
	if err := runReplayCommand(&cwdBuf, optsCwd); err != nil {
		t.Fatalf("runReplayCommand(-cwd cloneDir) failed: %v\noutput:\n%s", err, cwdBuf.String())
	}
	wantCwdHeader := "[replay] session=" + rwSessionID + " work_dir=" + cloneDir + " steps=1 read_only=false"
	if !strings.Contains(cwdBuf.String(), wantCwdHeader) {
		t.Fatalf("expected header %q, got:\n%s", wantCwdHeader, cwdBuf.String())
	}
	cloneBody, err := os.ReadFile(filepath.Join(cloneDir, "target.txt"))
	if err != nil || string(cloneBody) != "after\n" {
		t.Fatalf("expected cloneDir/target.txt to be updated to 'after', got %q err=%v", string(cloneBody), err)
	}
	if _, err := os.Stat(filepath.Join(cloneDir, "clone_only.txt")); err != nil {
		t.Fatalf("expected cloneDir/clone_only.txt to exist, err=%v", err)
	}
	origBody, err := os.ReadFile(filepath.Join(origDir, "target.txt"))
	if err != nil || string(origBody) != "before\n" {
		t.Fatalf("expected origDir/target.txt to remain untouched, got %q err=%v", string(origBody), err)
	}
	if _, err := os.Stat(filepath.Join(origDir, "clone_only.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected origDir/clone_only.txt not to exist, err=%v", err)
	}

	// 2. workspace-ro session replayed WITHOUT -read-only must auto-inherit read_only=true.
	roSessionID := "sess-cli-replay-ro-inherit"
	roSpec := hyperion.SandboxSpec{Name: "local-bun", Language: "typescript", Network: "full", Filesystem: hyperion.FilesystemWorkspaceRO}
	writeSyntheticReplayTrace(t, traceRoot, roSessionID, origDir, roSpec,
		`console.log(await readSpan("target.txt", 1, 1));`)

	optsRO, err := parseOptions([]string{"-trace-dir", traceRoot, "-replay", roSessionID})
	if err != nil {
		t.Fatalf("parseOptions ro inherit: %v", err)
	}
	var roBuf bytes.Buffer
	if err := runReplayCommand(&roBuf, optsRO); err != nil {
		t.Fatalf("runReplayCommand(ro inherit) failed: %v\noutput:\n%s", err, roBuf.String())
	}
	wantROHeader := "[replay] session=" + roSessionID + " work_dir=" + origDir + " steps=1 read_only=true"
	if !strings.Contains(roBuf.String(), wantROHeader) {
		t.Fatalf("expected inherited read-only header %q, got:\n%s", wantROHeader, roBuf.String())
	}

	// 3. On macOS, auto-inherited workspace-ro must block workspace writes at the OS sandbox level,
	// while explicit -read-only=false opts out when replaying into a clean clone.
	if runtime.GOOS == "darwin" {
		roMutID := "sess-cli-replay-ro-mut"
		writeSyntheticReplayTrace(t, traceRoot, roMutID, origDir, roSpec,
			`import * as fs from "node:fs"; fs.writeFileSync("blocked_by_ro.txt", "boom");`)

		optsBlocked, err := parseOptions([]string{"-trace-dir", traceRoot, "-replay", roMutID})
		if err != nil {
			t.Fatalf("parseOptions ro mut: %v", err)
		}
		var blockedBuf bytes.Buffer
		if err := runReplayCommand(&blockedBuf, optsBlocked); err == nil {
			t.Fatalf("expected auto-inherited workspace-ro replay to fail on write, output:\n%s", blockedBuf.String())
		}
		if !strings.Contains(blockedBuf.String(), "read_only=true") {
			t.Fatalf("expected read_only=true in blocked replay output:\n%s", blockedBuf.String())
		}
		if _, err := os.Stat(filepath.Join(origDir, "blocked_by_ro.txt")); !os.IsNotExist(err) {
			t.Fatalf("expected origDir/blocked_by_ro.txt to be blocked, err=%v", err)
		}

		// Explicit -read-only=false on a workspace-ro session makes the sandbox writable, so
		// the step's writes now replay into a writable sandbox: -replay-writes is required.
		optsNoWrites, err := parseOptions([]string{"-trace-dir", traceRoot, "-cwd", cloneDir, "-read-only=false", "-replay", roMutID})
		if err != nil {
			t.Fatalf("parseOptions ro override without -replay-writes: %v", err)
		}
		var refusedBuf bytes.Buffer
		if err := runReplayCommand(&refusedBuf, optsNoWrites); err == nil {
			t.Fatalf("expected workspace-ro replay with -read-only=false to be refused without -replay-writes, output:\n%s", refusedBuf.String())
		} else if !strings.Contains(err.Error(), "-replay-writes") {
			t.Fatalf("expected refusal to mention -replay-writes, got: %v", err)
		}
		if _, err := os.Stat(filepath.Join(cloneDir, "blocked_by_ro.txt")); !os.IsNotExist(err) {
			t.Fatalf("expected no write before -replay-writes opt-in, err=%v", err)
		}

		// Explicit -read-only=false + -replay-writes + -cwd cloneDir allows mutation inside cloneDir only.
		optsOverride, err := parseOptions([]string{"-trace-dir", traceRoot, "-cwd", cloneDir, "-read-only=false", "-replay-writes", "-replay", roMutID})
		if err != nil {
			t.Fatalf("parseOptions ro override: %v", err)
		}
		var overrideBuf bytes.Buffer
		if err := runReplayCommand(&overrideBuf, optsOverride); err != nil {
			t.Fatalf("expected explicit -read-only=false replay in cloneDir to succeed, err=%v\noutput:\n%s", err, overrideBuf.String())
		}
		if !strings.Contains(overrideBuf.String(), "work_dir="+cloneDir+" steps=1 read_only=false") {
			t.Fatalf("unexpected override output:\n%s", overrideBuf.String())
		}
		if _, err := os.Stat(filepath.Join(cloneDir, "blocked_by_ro.txt")); err != nil {
			t.Fatalf("expected blocked_by_ro.txt written in cloneDir under explicit -read-only=false, err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(origDir, "blocked_by_ro.txt")); !os.IsNotExist(err) {
			t.Fatalf("expected origDir to remain untouched, err=%v", err)
		}
	}
}

func writeSyntheticReplayTrace(t *testing.T, traceRoot, sessionID, workDir string, spec hyperion.SandboxSpec, stepCode string) {
	t.Helper()
	tw, err := hyperion.NewTraceWriter(traceRoot, sessionID, hyperion.SessionMeta{
		SessionID: sessionID,
		WorkDir:   workDir,
		Sandbox:   spec,
	})
	if err != nil {
		t.Fatalf("NewTraceWriter(%s): %v", sessionID, err)
	}
	tw.SetPreludeCode(hyperion.BuildRuntimePrelude(spec, nil, "").Code)
	_, outPath, relScript, err := tw.PrepareStepScript(1, 1, "Replay test step", stepCode)
	if err != nil {
		t.Fatalf("PrepareStepScript(%s): %v", sessionID, err)
	}
	if err := tw.RecordStepResult(1, 1, "Replay test step", relScript, outPath, hyperion.ExecResult{ExitCode: 0}); err != nil {
		t.Fatalf("RecordStepResult(%s): %v", sessionID, err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close(%s): %v", sessionID, err)
	}
}
