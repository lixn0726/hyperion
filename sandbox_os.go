package hyperion

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	darwinSandboxExecBin = "/usr/bin/sandbox-exec"
	linuxBwrapBin        = "bwrap"
)

type osSandboxRequest struct {
	Mode       SafetyMode
	WorkDir    string
	ScriptPath string
	BridgeAddr string
	Config     OSSandboxConfig
}

func buildOSSandboxedCommand(req osSandboxRequest, bin string, args []string) (*exec.Cmd, error) {
	return buildOSSandboxedCommandForOS(runtime.GOOS, req, bin, args)
}

func buildOSSandboxedCommandForOS(goos string, req osSandboxRequest, bin string, args []string) (*exec.Cmd, error) {
	if req.Mode == "" || req.Mode == SafetyModeTurbo {
		return exec.Command(bin, args...), nil
	}

	normalized, err := NormalizeOSSandboxConfig(req.Config)
	if err != nil {
		return nil, err
	}
	req.Config = normalized

	switch goos {
	case "darwin":
		if !hasDarwinSeatbelt() {
			return nil, fmt.Errorf("hyperion: OS sandbox required for %s mode, but %s is unavailable; switch to turbo mode to run unsandboxed", req.Mode, darwinSandboxExecBin)
		}
		profile, err := buildDarwinSeatbeltProfile(req)
		if err != nil {
			return nil, fmt.Errorf("build macOS seatbelt profile: %w", err)
		}
		seatbeltArgs := make([]string, 0, 3+len(args))
		seatbeltArgs = append(seatbeltArgs, "-p", profile, bin)
		seatbeltArgs = append(seatbeltArgs, args...)
		return exec.Command(darwinSandboxExecBin, seatbeltArgs...), nil

	case "linux":
		bwrapPath, err := exec.LookPath(linuxBwrapBin)
		if err != nil {
			return nil, fmt.Errorf("hyperion: OS sandbox required for %s mode, but %q (bubblewrap) was not found in PATH; install bubblewrap or switch to turbo mode", req.Mode, linuxBwrapBin)
		}
		bwrapArgs, err := buildLinuxBwrapArgs(req, bin, args)
		if err != nil {
			return nil, fmt.Errorf("build linux bwrap sandbox: %w", err)
		}
		return exec.Command(bwrapPath, bwrapArgs...), nil

	default:
		return nil, fmt.Errorf("hyperion: OS sandbox is not supported on %s for %s mode; switch to turbo mode or quickjs runtime", goos, req.Mode)
	}
}

func hasDarwinSeatbelt() bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	_, err := exec.LookPath(darwinSandboxExecBin)
	return err == nil
}

// buildDarwinSeatbeltProfile constructs an SBPL profile enforcing:
//   - readonly: deny all file-write* globally except temp/scratch directories and standard device nodes;
//   - auto/request: deny all file-write* globally except WorkDir, temp directories, configured ExtraWritableDirs, and device nodes;
//   - deny file-read-data on configured DenyReadDirs (default: ~/.ssh, ~/.aws, ~/.gnupg);
//   - bridge-only network: deny outbound IP traffic except loopback to the step's HostBridge port.
func buildDarwinSeatbeltProfile(req osSandboxRequest) (string, error) {
	var realWorkDir string
	if strings.TrimSpace(req.WorkDir) != "" {
		resolved, err := resolveWorkRoot(req.WorkDir)
		if err != nil {
			return "", err
		}
		realWorkDir = resolved
	}

	var b strings.Builder
	b.WriteString("(version 1)\n")
	b.WriteString("(allow default)\n")
	b.WriteString("(deny file-write*)\n")

	// Allow standard non-persistent device nodes needed by Bun and child CLI tools.
	b.WriteString("(allow file-write*\n")
	b.WriteString("  (literal \"/dev/null\")\n")
	b.WriteString("  (literal \"/dev/zero\")\n")
	b.WriteString("  (literal \"/dev/tty\")\n")
	b.WriteString("  (literal \"/dev/dtracehelper\")\n")
	b.WriteString("  (literal \"/dev/random\")\n")
	b.WriteString("  (literal \"/dev/urandom\"))\n")

	// Allow OS scratch/temp directories so Bun, compilers, and os.tmpdir() work normally.
	for _, tmpDir := range resolveTempWritableDirs() {
		fmt.Fprintf(&b, "(allow file-write* (subpath \"%s\"))\n", escapeSBPLString(tmpDir))
	}

	if req.Mode == SafetyModeReadOnly {
		// Emit explicit WorkDir deny AFTER temp-dir allows (Seatbelt last-match-wins),
		// so workspaces located under $TMPDIR (e.g. Go t.TempDir()) remain strictly read-only.
		if realWorkDir != "" {
			fmt.Fprintf(&b, "(deny file-write* (subpath \"%s\"))\n", escapeSBPLString(realWorkDir))
			if allowRule := buildTraceScriptAllowRule(realWorkDir, req.ScriptPath); allowRule != "" {
				b.WriteString(allowRule)
				b.WriteByte('\n')
			}
		}
	} else {
		if realWorkDir != "" {
			fmt.Fprintf(&b, "(allow file-write* (subpath \"%s\"))\n", escapeSBPLString(realWorkDir))
		}
		for _, extra := range expandSandboxPaths(req.Config.ExtraWritableDirs) {
			fmt.Fprintf(&b, "(allow file-write* (subpath \"%s\"))\n", escapeSBPLString(extra))
		}
	}

	// Block reading configured sensitive credential directories (e.g. ~/.ssh, ~/.aws, ~/.gnupg).
	for _, denyDir := range expandSandboxPaths(req.Config.DenyReadDirs) {
		fmt.Fprintf(&b, "(deny file-read-data (subpath \"%s\"))\n", escapeSBPLString(denyDir))
	}

	if req.Config.NetworkAccess == NetworkAccessBridgeOnly {
		b.WriteString("(deny network-outbound (remote ip))\n")
		if port := extractBridgeLoopbackPort(req.BridgeAddr); port != "" {
			fmt.Fprintf(&b, "(allow network-outbound (remote ip \"localhost:%s\"))\n", escapeSBPLString(port))
		}
	}

	return b.String(), nil
}

// buildLinuxBwrapArgs constructs Bubblewrap (bwrap) arguments providing equivalent
// mount-namespace filesystem confinement on Linux hosts.
func buildLinuxBwrapArgs(req osSandboxRequest, bin string, args []string) ([]string, error) {
	var realWorkDir string
	if strings.TrimSpace(req.WorkDir) != "" {
		resolved, err := resolveWorkRoot(req.WorkDir)
		if err != nil {
			return nil, err
		}
		realWorkDir = resolved
	}

	bwrapArgs := []string{
		"--ro-bind", "/", "/",
		"--dev", "/dev",
		"--proc", "/proc",
		"--tmpfs", "/tmp",
		"--die-with-parent",
	}

	if req.Mode != SafetyModeReadOnly {
		if realWorkDir != "" {
			bwrapArgs = append(bwrapArgs, "--bind", realWorkDir, realWorkDir)
		}
		for _, extra := range expandSandboxPaths(req.Config.ExtraWritableDirs) {
			if _, statErr := os.Stat(extra); statErr == nil {
				bwrapArgs = append(bwrapArgs, "--bind", extra, extra)
			}
		}
	}

	// Mask configured sensitive directories with an empty read-only tmpfs mount when present.
	for _, denyDir := range expandSandboxPaths(req.Config.DenyReadDirs) {
		if info, statErr := os.Stat(denyDir); statErr == nil && info.IsDir() {
			bwrapArgs = append(bwrapArgs, "--tmpfs", denyDir)
		}
	}

	if req.Config.NetworkAccess == NetworkAccessBridgeOnly {
		if strings.TrimSpace(req.BridgeAddr) != "" {
			return nil, fmt.Errorf("linux bwrap cannot combine network_access=bridge-only with loopback HostBridge (%s); use network_access=full or quickjs runtime", req.BridgeAddr)
		}
		bwrapArgs = append(bwrapArgs, "--unshare-net")
	}

	bwrapArgs = append(bwrapArgs, "--", bin)
	bwrapArgs = append(bwrapArgs, args...)
	return bwrapArgs, nil
}

func resolveTempWritableDirs() []string {
	candidates := []string{"/tmp", "/private/tmp"}
	if tmp := strings.TrimSpace(os.TempDir()); tmp != "" {
		candidates = append(candidates, tmp)
	}
	return dedupeCanonicalPaths(candidates)
}

func expandSandboxPaths(rawPaths []string) []string {
	if len(rawPaths) == 0 {
		return nil
	}
	home, _ := os.UserHomeDir()
	expanded := make([]string, 0, len(rawPaths)*2)
	for _, raw := range rawPaths {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if p == "~" && home != "" {
			p = home
		} else if strings.HasPrefix(p, "~/") && home != "" {
			p = filepath.Join(home, p[2:])
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			continue
		}
		expanded = append(expanded, abs)
		if resolved, err := filepath.EvalSymlinks(abs); err == nil && resolved != abs {
			expanded = append(expanded, resolved)
		}
	}
	return dedupeCanonicalPaths(expanded)
}

func dedupeCanonicalPaths(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		cleaned := filepath.Clean(strings.TrimSpace(p))
		if cleaned == "" || cleaned == "." {
			continue
		}
		if _, dup := seen[cleaned]; dup {
			continue
		}
		seen[cleaned] = struct{}{}
		out = append(out, cleaned)
		if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
			resolvedClean := filepath.Clean(resolved)
			if _, dup := seen[resolvedClean]; !dup {
				seen[resolvedClean] = struct{}{}
				out = append(out, resolvedClean)
			}
		}
	}
	return out
}

func extractBridgeLoopbackPort(bridgeAddr string) string {
	trimmed := strings.TrimSpace(bridgeAddr)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil || strings.TrimSpace(port) == "" {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(host)) {
	case "127.0.0.1", "localhost", "::1":
		return port
	default:
		return ""
	}
}
