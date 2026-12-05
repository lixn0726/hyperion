package hyperion

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// SafetyMode controls the sandbox isolation boundary and approval posture for a Session.
type SafetyMode string

const (
	// SafetyModeReadOnly enforces an OS-level read-only sandbox and disables mutating tools/capabilities.
	SafetyModeReadOnly SafetyMode = "readonly"
	// SafetyModeRequest enforces an OS-level workspace sandbox and requires approval before every run_code, edit_file, and mutating host call.
	SafetyModeRequest SafetyMode = "request"
	// SafetyModeAuto enforces an OS-level workspace sandbox (default): workspace operations run automatically while mutating host capabilities ask approval.
	SafetyModeAuto SafetyMode = "auto"
	// SafetyModeTurbo disables OS-level sandbox restrictions and auto-approves all operations.
	SafetyModeTurbo SafetyMode = "turbo"
)

// SandboxRuntime identifies the execution engine backing a Session's code sandbox.
type SandboxRuntime string

const (
	// SandboxRuntimeBun executes TypeScript steps in a local short-lived Bun child process.
	SandboxRuntimeBun SandboxRuntime = "bun"
	// SandboxRuntimeQuickJS executes isolated JS/TS orchestration steps in-process with no local FS or shell.
	SandboxRuntimeQuickJS SandboxRuntime = "quickjs"
)

// NetworkAccessPolicy controls outbound network permissions in OS-sandboxed modes.
type NetworkAccessPolicy string

const (
	// NetworkAccessFull allows outbound network access (default for auto/request/readonly).
	NetworkAccessFull NetworkAccessPolicy = "full"
	// NetworkAccessBridgeOnly denies external network access and allows only loopback HostBridge calls.
	NetworkAccessBridgeOnly NetworkAccessPolicy = "bridge-only"
)

// OSSandboxConfig configures OS-level sandbox policy (macOS Seatbelt / Linux bwrap)
// for auto, request, and readonly modes.
type OSSandboxConfig struct {
	NetworkAccess     NetworkAccessPolicy `json:"network_access,omitempty"`
	ExtraWritableDirs []string            `json:"extra_writable_dirs,omitempty"`
	DenyReadDirs      []string            `json:"deny_read_dirs,omitempty"`
}

// DefaultOSSandboxConfig returns the default OS sandbox policy used by auto/request/readonly modes.
func DefaultOSSandboxConfig() OSSandboxConfig {
	return OSSandboxConfig{
		NetworkAccess: NetworkAccessFull,
		DenyReadDirs:  []string{"~/.ssh", "~/.aws", "~/.gnupg"},
	}
}

// Clone returns a defensive copy of cfg.
func (cfg OSSandboxConfig) Clone() OSSandboxConfig {
	return OSSandboxConfig{
		NetworkAccess:     cfg.NetworkAccess,
		ExtraWritableDirs: slices.Clone(cfg.ExtraWritableDirs),
		DenyReadDirs:      slices.Clone(cfg.DenyReadDirs),
	}
}

// IsZero reports whether no fields on cfg have been explicitly populated.
func (cfg OSSandboxConfig) IsZero() bool {
	return strings.TrimSpace(string(cfg.NetworkAccess)) == "" &&
		len(cfg.ExtraWritableDirs) == 0 &&
		len(cfg.DenyReadDirs) == 0
}

// NormalizeOSSandboxConfig validates and fills defaults on cfg.
// When DenyReadDirs is nil (unset), default sensitive credential directories are applied;
// pass an explicit empty slice ([]string{}) to disable default read denials.
func NormalizeOSSandboxConfig(cfg OSSandboxConfig) (OSSandboxConfig, error) {
	out := cfg.Clone()
	if strings.TrimSpace(string(out.NetworkAccess)) == "" {
		out.NetworkAccess = NetworkAccessFull
	} else {
		parsed, err := ParseNetworkAccessPolicy(string(out.NetworkAccess))
		if err != nil {
			return OSSandboxConfig{}, err
		}
		out.NetworkAccess = parsed
	}
	if out.DenyReadDirs == nil {
		out.DenyReadDirs = DefaultOSSandboxConfig().DenyReadDirs
	}
	out.ExtraWritableDirs = cleanNonEmptyStrings(out.ExtraWritableDirs)
	out.DenyReadDirs = cleanNonEmptyStrings(out.DenyReadDirs)
	return out, nil
}

func cleanNonEmptyStrings(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, s := range in {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

// ParseSafetyMode normalizes and validates a safety mode identifier.
func ParseSafetyMode(raw string) (SafetyMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "readonly", "read-only", "ro":
		return SafetyModeReadOnly, nil
	case "request", "review":
		return SafetyModeRequest, nil
	case "auto", "safe", "default":
		return SafetyModeAuto, nil
	case "turbo", "unrestricted", "full":
		return SafetyModeTurbo, nil
	default:
		return "", fmt.Errorf("hyperion: unknown safety mode %q (want readonly, request, auto, or turbo)", raw)
	}
}

// ParseSandboxRuntime normalizes and validates a sandbox runtime identifier.
func ParseSandboxRuntime(raw string) (SandboxRuntime, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "bun", "local-bun":
		return SandboxRuntimeBun, nil
	case "quickjs", "qjs":
		return SandboxRuntimeQuickJS, nil
	default:
		return "", fmt.Errorf("hyperion: unknown sandbox runtime %q (want bun or quickjs)", raw)
	}
}

// ParseNetworkAccessPolicy normalizes and validates an OS sandbox network policy.
func ParseNetworkAccessPolicy(raw string) (NetworkAccessPolicy, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "full":
		return NetworkAccessFull, nil
	case "bridge-only", "bridge_only", "none":
		return NetworkAccessBridgeOnly, nil
	default:
		return "", fmt.Errorf("hyperion: unknown os_sandbox network_access %q (want full or bridge-only)", raw)
	}
}

// SafetyModeInfo describes one SafetyMode choice for CLI/TUI/RPC presentation.
type SafetyModeInfo struct {
	Mode        SafetyMode `json:"mode"`
	Title       string     `json:"title"`
	Description string     `json:"description"`
}

// AllSafetyModes returns the canonical ordered list of SafetyModes from strictest to most permissive.
func AllSafetyModes() []SafetyModeInfo {
	return []SafetyModeInfo{
		{
			Mode:        SafetyModeReadOnly,
			Title:       "Read-Only",
			Description: "Inspect only. No file writes or mutating tools.",
		},
		{
			Mode:        SafetyModeRequest,
			Title:       "Request",
			Description: "Every code run, file edit, and mutating action requires approval.",
		},
		{
			Mode:        SafetyModeAuto,
			Title:       "Auto",
			Description: "OS-sandboxed to workspace. Ask before sensitive host actions.",
		},
		{
			Mode:        SafetyModeTurbo,
			Title:       "Turbo",
			Description: "Unrestricted local execution. Auto-approve all operations.",
		},
	}
}

// SandboxRuntimeInfo describes one SandboxRuntime choice for CLI/TUI/RPC presentation.
type SandboxRuntimeInfo struct {
	Runtime     SandboxRuntime `json:"runtime"`
	Title       string         `json:"title"`
	Description string         `json:"description"`
}

// AllSandboxRuntimes returns the canonical list of SandboxRuntimes.
func AllSandboxRuntimes() []SandboxRuntimeInfo {
	return []SandboxRuntimeInfo{
		{
			Runtime:     SandboxRuntimeBun,
			Title:       "Bun",
			Description: "Local TypeScript runtime with workspace files and shell.",
		},
		{
			Runtime:     SandboxRuntimeQuickJS,
			Title:       "QuickJS",
			Description: "Isolated in-process JS runtime (HostBridge only, no local FS or shell).",
		},
	}
}

// SandboxBuildOptions carries parameters passed to a registered SandboxRuntimeFactory.
type SandboxBuildOptions struct {
	Mode      SafetyMode
	WorkDir   string
	BunBin    string
	OSSandbox OSSandboxConfig
	Bridge    *HostBridge
}

// SandboxRuntimeFactory constructs a Sandbox instance for a registered SandboxRuntime.
type SandboxRuntimeFactory func(opts SandboxBuildOptions) (Sandbox, error)

// ErrSandboxRuntimeUnavailable indicates that a requested SandboxRuntime is not registered in this binary.
var ErrSandboxRuntimeUnavailable = errors.New("hyperion: sandbox runtime is not registered")

var (
	sandboxRegistryMu sync.RWMutex
	sandboxFactories  = make(map[SandboxRuntime]SandboxRuntimeFactory)
)

// RegisterSandboxRuntime registers factory for runtime so BuildSandbox and hyperion/sdk can instantiate it.
func RegisterSandboxRuntime(rt SandboxRuntime, factory SandboxRuntimeFactory) {
	if strings.TrimSpace(string(rt)) == "" || factory == nil {
		return
	}
	sandboxRegistryMu.Lock()
	sandboxFactories[rt] = factory
	sandboxRegistryMu.Unlock()
}

// IsSandboxRuntimeRegistered reports whether runtime has a registered factory.
func IsSandboxRuntimeRegistered(rt SandboxRuntime) bool {
	sandboxRegistryMu.RLock()
	_, ok := sandboxFactories[rt]
	sandboxRegistryMu.RUnlock()
	return ok
}

// RegisteredSandboxRuntimes returns all currently registered SandboxRuntime identifiers in deterministic order.
func RegisteredSandboxRuntimes() []SandboxRuntime {
	sandboxRegistryMu.RLock()
	defer sandboxRegistryMu.RUnlock()
	out := make([]SandboxRuntime, 0, len(sandboxFactories))
	for rt := range sandboxFactories {
		out = append(out, rt)
	}
	slices.Sort(out)
	return out
}

// BuildSandbox constructs a Sandbox for the requested runtime using the registered factory.
func BuildSandbox(rt SandboxRuntime, opts SandboxBuildOptions) (Sandbox, error) {
	if strings.TrimSpace(string(rt)) == "" {
		rt = SandboxRuntimeBun
	}
	sandboxRegistryMu.RLock()
	factory, ok := sandboxFactories[rt]
	sandboxRegistryMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrSandboxRuntimeUnavailable, rt)
	}
	return factory(opts)
}
