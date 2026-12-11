package hyperion

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestBuildDarwinSeatbeltProfileExtraWritableFileVsDir(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "betterwright")
	browserDir := filepath.Join(home, "browser")
	vaultDir := filepath.Join(home, "vault")
	for _, dir := range []string{browserDir, vaultDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	// daemon.log exists; daemon.sock / daemon.json deliberately do not.
	if err := os.WriteFile(filepath.Join(home, "daemon.log"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	profile, err := buildDarwinSeatbeltProfile(osSandboxRequest{
		Mode:    SafetyModeAuto,
		WorkDir: root,
		Config: OSSandboxConfig{
			NetworkAccess: NetworkAccessFull,
			ExtraWritableDirs: []string{
				browserDir,
				filepath.Join(home, "daemon.sock"),
				filepath.Join(home, "daemon.log"),
				filepath.Join(home, "daemon.json"),
			},
			DenyReadDirs: []string{vaultDir},
		},
	})
	if err != nil {
		t.Fatalf("buildDarwinSeatbeltProfile: %v", err)
	}

	for _, want := range []string{
		"(allow file-write* (subpath \"" + browserDir + "\"))",
		"(allow file-write* (literal \"" + filepath.Join(home, "daemon.sock") + "\"))",
		"(allow file-write* (literal \"" + filepath.Join(home, "daemon.log") + "\"))",
		"(allow file-write* (literal \"" + filepath.Join(home, "daemon.json") + "\"))",
		"(deny file-read-data (subpath \"" + vaultDir + "\"))",
	} {
		if !strings.Contains(profile, want) {
			t.Fatalf("profile missing %q\nprofile:\n%s", want, profile)
		}
	}
	// A daemon file must never widen to its whole home directory.
	if strings.Contains(profile, "(subpath \""+home+"\")") {
		t.Fatalf("profile must not grant the whole betterwright home:\n%s", profile)
	}
}

func TestSandboxPathVariantsCanonicalizesMissingLeaf(t *testing.T) {
	// t.TempDir() sits under $TMPDIR (/var/folders/... -> /private/var/folders
	// on macOS): a not-yet-created file must still get a rule matching the
	// canonical path Seatbelt checks.
	missing := filepath.Join(t.TempDir(), "daemon.sock")
	variants := sandboxPathVariants(missing)
	if len(variants) == 0 || variants[0] != missing {
		t.Fatalf("variants = %v, want first %q", variants, missing)
	}
	foundCanonical := false
	for _, v := range variants[1:] {
		if resolved, err := filepath.EvalSymlinks(filepath.Dir(v)); err == nil && resolved == filepath.Dir(v) {
			foundCanonical = true
		}
	}
	if runtime.GOOS == "darwin" && !foundCanonical && len(variants) < 2 {
		t.Fatalf("variants = %v, want a canonical variant for %q", variants, missing)
	}
	rule := buildExtraWritableSeatbeltRule(missing)
	if !strings.Contains(rule, "(literal \"") || !strings.Contains(rule, "daemon.sock") {
		t.Fatalf("rule = %q, want literal daemon.sock rule(s) covering canonical path", rule)
	}
}

func TestDefaultOSSandboxConfigDoesNotAllowBetterwright(t *testing.T) {
	cfg := DefaultOSSandboxConfig()
	if cfg.NetworkAccess != NetworkAccessFull {
		t.Fatalf("default NetworkAccess = %q, want %q", cfg.NetworkAccess, NetworkAccessFull)
	}
	for _, p := range cfg.ExtraWritableDirs {
		if strings.Contains(p, "betterwright") {
			t.Fatalf("default ExtraWritableDirs must not include betterwright: %v", cfg.ExtraWritableDirs)
		}
	}
	for _, want := range []string{"~/.ssh", "~/.aws", "~/.gnupg"} {
		if !strings.Contains(strings.Join(cfg.DenyReadDirs, ","), want) {
			t.Fatalf("default DenyReadDirs %v missing %q", cfg.DenyReadDirs, want)
		}
	}
}

// TestSeatbeltSmokeBetterwrightSandboxPaths is a real sandbox-exec smoke
// test against a throwaway fake betterwright home: creating/appending
// daemon.log, writing under browser/, reading vault (must fail), and
// writing an unlisted sibling file in the home root (must fail).
func TestSeatbeltSmokeBetterwrightSandboxPaths(t *testing.T) {
	if runtime.GOOS != "darwin" || !hasDarwinSeatbelt() {
		t.Skip("macOS sandbox-exec not available on this host")
	}
	// NOTE: must not live under $TMPDIR — the profile unconditionally allows
	// writes there, which would mask the unlisted-sibling assertions below.
	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	root, err := os.MkdirTemp(homeDir, ".hyperion-bw-smoke-")
	if err != nil {
		t.Fatalf("MkdirTemp under home: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	home := filepath.Join(root, "betterwright")
	browserDir := filepath.Join(home, "browser")
	vaultDir := filepath.Join(home, "vault")
	workDir := filepath.Join(root, "work")
	for _, dir := range []string{browserDir, vaultDir, workDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "vault.enc"), []byte("SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	profile, err := buildDarwinSeatbeltProfile(osSandboxRequest{
		Mode:    SafetyModeAuto,
		WorkDir: workDir,
		Config: OSSandboxConfig{
			NetworkAccess: NetworkAccessFull,
			ExtraWritableDirs: []string{
				browserDir,
				filepath.Join(home, "artifacts"),
				filepath.Join(home, "sessions"),
				filepath.Join(home, "daemon.sock"),
				filepath.Join(home, "daemon.log"),
				filepath.Join(home, "daemon.log.1"),
				filepath.Join(home, "daemon.json"),
			},
			DenyReadDirs: []string{vaultDir},
		},
	})
	if err != nil {
		t.Fatalf("buildDarwinSeatbeltProfile: %v", err)
	}

	script := `set +e
printf x >> "$1/daemon.log" 2>/dev/null && echo log_create=ok || echo log_create=blocked
printf y >> "$1/daemon.log" 2>/dev/null && echo log_append=ok || echo log_append=blocked
printf '{}' > "$1/daemon.json" 2>/dev/null && echo json_create=ok || echo json_create=blocked
mkdir -p "$1/browser/profile" 2>/dev/null && printf 1 > "$1/browser/profile/f" 2>/dev/null && echo browser_write=ok || echo browser_write=blocked
mkdir -p "$1/artifacts" 2>/dev/null && echo artifacts_mkdir=ok || echo artifacts_mkdir=blocked
cat "$1/vault/vault.enc" >/dev/null 2>&1 && echo vault_read=ALLOWED || echo vault_read=blocked
printf 1 > "$1/config.json" 2>/dev/null && echo root_other_write=ALLOWED || echo root_other_write=blocked
printf 1 > "$1/vault/new" 2>/dev/null && echo vault_write=ALLOWED || echo vault_write=blocked
mv "$1/daemon.log" "$1/daemon.log.1" 2>/dev/null && echo log_rotate=ok || echo log_rotate=blocked
`
	cmd := exec.Command(darwinSandboxExecBin, "-p", profile, "/bin/sh", "-c", script, "sh", home)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sandbox-exec run: %v\nout=%s\nprofile:\n%s", err, out, profile)
	}
	text := string(out)
	for _, want := range []string{
		"log_create=ok", "log_append=ok", "json_create=ok", "browser_write=ok",
		"artifacts_mkdir=ok", "vault_read=blocked", "root_other_write=blocked",
		"vault_write=blocked", "log_rotate=ok",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("smoke output missing %q; got:\n%s\nprofile:\n%s", want, text, profile)
		}
	}
	if _, statErr := os.Stat(filepath.Join(vaultDir, "vault.enc")); statErr != nil {
		t.Fatalf("vault fixture mutated: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(home, "config.json")); !os.IsNotExist(statErr) {
		t.Fatalf("unlisted sibling file was created in home root: statErr=%v", statErr)
	}

	// Unix socket bind at the not-yet-existing daemon.sock path.
	if py, lookErr := exec.LookPath("python3"); lookErr == nil {
		sockScript := "import socket,sys; s=socket.socket(socket.AF_UNIX); s.bind(sys.argv[1]); s.listen(1); print('sock_bind=ok')"
		cmd := exec.Command(darwinSandboxExecBin, "-p", profile, py, "-c", sockScript, filepath.Join(home, "daemon.sock"))
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "sock_bind=ok") {
			t.Fatalf("socket bind smoke failed: err=%v out=%s\nprofile:\n%s", err, out, profile)
		}
		_ = os.Remove(filepath.Join(home, "daemon.sock"))
	}
}

func TestLinuxBwrapExtraWritableFileLikePlaceholder(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "betterwright")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(home, "daemon.sock")
	browserDir := filepath.Join(home, "browser")
	args, err := buildLinuxBwrapArgs(osSandboxRequest{
		Mode:    SafetyModeAuto,
		WorkDir: root,
		Config: OSSandboxConfig{
			NetworkAccess:     NetworkAccessFull,
			ExtraWritableDirs: []string{sockPath, browserDir},
		},
	}, "/usr/bin/bun", []string{"run", "step.ts"})
	if err != nil {
		t.Fatalf("buildLinuxBwrapArgs: %v", err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{"--bind " + sockPath, "--bind " + browserDir} {
		if !strings.Contains(joined, want) {
			t.Fatalf("bwrap args missing %q: %s", want, joined)
		}
	}
	if info, err := os.Stat(sockPath); err != nil || info.IsDir() {
		t.Fatalf("placeholder socket file: info=%v err=%v", info, err)
	}
	if info, err := os.Stat(browserDir); err != nil || !info.IsDir() {
		t.Fatalf("created browser dir: info=%v err=%v", info, err)
	}
}
