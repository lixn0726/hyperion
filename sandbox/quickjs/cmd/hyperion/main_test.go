package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"hyperion"
	"hyperion/rpc"
)

func TestQuickJSHyperionBinarySupportsBothBunAndQuickJS(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// 1. Build the QuickJS-enabled hyperion binary with CGO_ENABLED=0.
	binName := "hyperion-quickjs"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(t.TempDir(), binName)
	buildCmd := exec.CommandContext(ctx, "go", "build", "-o", binPath, ".")
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("CGO_ENABLED=0 go build failed (%v):\n%s", err, string(out))
	}

	workDir := t.TempDir()
	traceDir := t.TempDir()
	homeDir := t.TempDir()

	args := []string{
		"-cwd", workDir,
		"-trace-dir", traceDir,
		"-provider", "openai",
		"-model", "gpt-5",
		"-api-key", "test-key",
		"-base-url", "http://127.0.0.1:1",
		"-no-mcp",
		"-no-magpie",
	}

	// Ensure bun resolution succeeds even in environments without bun on PATH.
	if _, err := exec.LookPath("bun"); err != nil {
		fakeBun := filepath.Join(t.TempDir(), "fake-bun")
		if writeErr := os.WriteFile(fakeBun, []byte("#!/bin/sh\necho 1.0.0-test\n"), 0o755); writeErr != nil {
			t.Fatalf("write fake bun stub: %v", writeErr)
		}
		args = append(args, "-bun", fakeBun)
	}

	// 2. Launch the built binary in -mode rpc (default runtime = bun).
	client, err := rpc.DialProcess(ctx, rpc.ProcessOptions{
		BinaryPath: binPath,
		Args:       args,
		Dir:        workDir,
		Env:        []string{"HOME=" + homeDir},
	})
	if err != nil {
		t.Fatalf("DialProcess failed: %v", err)
	}
	defer func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		_ = client.Shutdown(shutdownCtx)
		_ = client.Close()
	}()

	// 3. Initial get_state confirms bun runtime is registered and active by default.
	st0, err := client.GetState(ctx)
	if err != nil {
		t.Fatalf("GetState (initial) failed: %v (stderr=%s)", err, client.Stderr())
	}
	if st0.SandboxRuntime != hyperion.SandboxRuntimeBun {
		t.Fatalf("initial sandbox_runtime = %q, want %q (state=%+v)", st0.SandboxRuntime, hyperion.SandboxRuntimeBun, st0)
	}
	if st0.Sandbox.Name != "local-bun" {
		t.Fatalf("initial sandbox.name = %q, want %q (state=%+v)", st0.Sandbox.Name, "local-bun", st0)
	}

	// 4. Switch via set_mode to sandbox_runtime="quickjs" and safety_mode="readonly".
	stQJS, err := client.SetMode(ctx, rpc.SetModeParams{
		SafetyMode:     hyperion.SafetyModeReadOnly,
		SandboxRuntime: hyperion.SandboxRuntimeQuickJS,
	})
	if err != nil {
		t.Fatalf("SetMode(quickjs, readonly) failed: %v (stderr=%s)", err, client.Stderr())
	}
	if stQJS.SandboxRuntime != hyperion.SandboxRuntimeQuickJS {
		t.Fatalf("set_mode sandbox_runtime = %q, want %q (state=%+v)", stQJS.SandboxRuntime, hyperion.SandboxRuntimeQuickJS, stQJS)
	}
	if stQJS.SafetyMode != hyperion.SafetyModeReadOnly || !stQJS.ReadOnly {
		t.Fatalf("set_mode safety_mode = %q read_only=%v, want readonly/true (state=%+v)", stQJS.SafetyMode, stQJS.ReadOnly, stQJS)
	}
	if stQJS.Sandbox.Name != "quickjs" || stQJS.Sandbox.Filesystem != hyperion.FilesystemNone || !stQJS.Sandbox.NoShell {
		t.Fatalf("unexpected quickjs sandbox spec: %+v", stQJS.Sandbox)
	}

	// 5. Follow-up get_state confirms quickjs + readonly persisted.
	st1, err := client.GetState(ctx)
	if err != nil {
		t.Fatalf("GetState (after quickjs) failed: %v (stderr=%s)", err, client.Stderr())
	}
	if st1.SandboxRuntime != hyperion.SandboxRuntimeQuickJS ||
		st1.SafetyMode != hyperion.SafetyModeReadOnly ||
		!st1.ReadOnly ||
		st1.Sandbox.Name != "quickjs" {
		t.Fatalf("GetState after SetMode mismatch: %+v", st1)
	}

	// 6. Switch back to bun + auto to prove switching works bidirectionally.
	stBun, err := client.SetMode(ctx, rpc.SetModeParams{
		SafetyMode:     hyperion.SafetyModeAuto,
		SandboxRuntime: hyperion.SandboxRuntimeBun,
	})
	if err != nil {
		t.Fatalf("SetMode(bun, auto) failed: %v (stderr=%s)", err, client.Stderr())
	}
	if stBun.SandboxRuntime != hyperion.SandboxRuntimeBun ||
		stBun.SafetyMode != hyperion.SafetyModeAuto ||
		stBun.ReadOnly ||
		stBun.Sandbox.Name != "local-bun" {
		t.Fatalf("unexpected state after switching back to bun: %+v", stBun)
	}
}
