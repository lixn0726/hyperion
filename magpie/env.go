package magpie

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"hyperion"
	"hyperion/sdk"
)

const defaultHTTPTimeout = 10 * time.Second

// LoadOptions configures Magpie gateway model discovery, optional Hub MCP config, and local skill discovery.
type LoadOptions struct {
	WorkDir        string        // Workspace dir for project-local skill roots
	ConfigDir      string        // Default: ~/.config/magpie
	GatewayAddr    string        // Optional override; otherwise read from <ConfigDir>/gateway.json
	ExtraSkillDirs []string      // Optional additional skill roots
	DisableSkills  bool          // Skip skill discovery
	DisableMCP     bool          // Skip attaching optional Magpie Hub MCP config
	HTTPTimeout    time.Duration // Default: 10s for model list
}

// SkillEntry describes a discovered local skill markdown file.
type SkillEntry struct {
	Name        string
	Description string
	Path        string // Absolute path to SKILL.md
	Source      string // Root label e.g. "project", "magpie", "agents", "pi"
}

// Environment holds the discovered Magpie models and skills resource loader
// ready to wire into hyperion/sdk.
type Environment struct {
	GatewayAddr    string
	ModelRuntime   *sdk.ModelRuntime
	DefaultModel   string // Validated against live /v1/models (empty if none)
	Models         []sdk.ModelSpec
	MCPServers     []hyperion.MCPServerConfig
	ResourceLoader sdk.ResourceLoader // Injects compact <available_skills> index via system prompt
	Skills         []SkillEntry
}

// Load connects to the local Magpie gateway, builds an in-memory sdk.ModelRuntime
// from live /v1/models, and discovers local skills.
//
// Failure to reach the Magpie gateway or list models is fatal.
func Load(ctx context.Context, opts LoadOptions) (*Environment, []sdk.Diagnostic, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	var diags []sdk.Diagnostic

	homeDir, homeErr := os.UserHomeDir()
	if homeErr != nil {
		diags = append(diags, sdk.Diagnostic{
			Severity: sdk.SeverityWarning,
			Source:   "magpie.env",
			Message:  fmt.Sprintf("failed to resolve home directory: %v", homeErr),
			Err:      homeErr,
		})
	}

	configDir := resolveConfigDir(opts.ConfigDir, homeDir)
	workDir := resolveWorkDir(opts.WorkDir)
	httpTimeout := opts.HTTPTimeout
	if httpTimeout <= 0 {
		httpTimeout = defaultHTTPTimeout
	}

	gatewayAddr, baseURL, gatewayPath, err := resolveGatewayEndpoint(opts.GatewayAddr, configDir)
	if err != nil {
		return nil, diags, err
	}

	specs, err := fetchGatewayModels(ctx, baseURL, gatewayPath, httpTimeout)
	if err != nil {
		return nil, diags, err
	}
	if len(specs) == 0 {
		diags = append(diags, sdk.Diagnostic{
			Severity: sdk.SeverityWarning,
			Source:   "magpie.models",
			Message:  fmt.Sprintf("Magpie gateway at %s returned no active models", gatewayAddr),
		})
	}

	modelRT := sdk.NewInMemoryModelRuntime(specs...)
	models := modelRT.List()
	defaultModel := pickDefaultModel(models, workDir, homeDir, configDir)

	var skills []SkillEntry
	if !opts.DisableSkills {
		skills = discoverSkills(workDir, homeDir, configDir, opts.ExtraSkillDirs)
	}
	var mcpServers []hyperion.MCPServerConfig
	if !opts.DisableMCP {
		mcpServers = append(mcpServers, HubMCPConfig(baseURL))
	}
	loader := newSkillIndexResourceLoader(skills, mcpServers...)

	var envMCPServers []hyperion.MCPServerConfig
	if len(mcpServers) > 0 {
		envMCPServers = make([]hyperion.MCPServerConfig, len(mcpServers))
		for i, cfg := range mcpServers {
			envMCPServers[i] = cloneMagpieMCPConfig(cfg)
		}
	}

	env := &Environment{
		GatewayAddr:    gatewayAddr,
		ModelRuntime:   modelRT,
		DefaultModel:   defaultModel,
		Models:         models,
		MCPServers:     envMCPServers,
		ResourceLoader: loader,
		Skills:         skills,
	}

	return env, diags, nil
}

// HubMCPConfig returns the optional Streamable HTTP MCPServerConfig for a Magpie gateway's MCP hub,
// enabling <server>__<tool> namespace splitting, filtering nested meta-tools, and skipping non-fatally if unreachable.
func HubMCPConfig(baseURL string) hyperion.MCPServerConfig {
	return hyperion.MCPServerConfig{
		Name:                       "magpie",
		Transport:                  "http",
		URL:                        strings.TrimRight(strings.TrimSpace(baseURL), "/") + "/mcp/magpie/hub",
		ExcludeTools:               []string{"run_code", "find_tools", "call_tool", "get_skill"},
		DeriveServerFromToolPrefix: true,
		SkipOnConnectError:         true,
	}
}

// LoadStandalone discovers local skills without requiring a running Magpie gateway.
func LoadStandalone(workDir string, disableSkills bool, extraSkillDirs []string) (*Environment, []sdk.Diagnostic) {
	var diags []sdk.Diagnostic
	homeDir, homeErr := os.UserHomeDir()
	if homeErr != nil {
		diags = append(diags, sdk.Diagnostic{
			Severity: sdk.SeverityWarning,
			Source:   "magpie.env",
			Message:  fmt.Sprintf("failed to resolve home directory: %v", homeErr),
			Err:      homeErr,
		})
	}

	resolvedWork := resolveWorkDir(workDir)
	var skills []SkillEntry
	if !disableSkills {
		skills = discoverSkills(resolvedWork, homeDir, "", extraSkillDirs)
	}
	return &Environment{
		ResourceLoader: newSkillIndexResourceLoader(skills),
		Skills:         skills,
	}, diags
}

// Close releases any resources held by the environment.
// Close is nil-safe and idempotent.
func (e *Environment) Close() error {
	return nil
}

// FindSkill locates a discovered skill by exact name (falling back to a
// case-insensitive match).
func (e *Environment) FindSkill(name string) (SkillEntry, bool) {
	if e == nil {
		return SkillEntry{}, false
	}
	target := strings.TrimSpace(name)
	if target == "" {
		return SkillEntry{}, false
	}
	for _, s := range e.Skills {
		if s.Name == target {
			return s, true
		}
	}
	for _, s := range e.Skills {
		if strings.EqualFold(s.Name, target) {
			return s, true
		}
	}
	return SkillEntry{}, false
}

// ReadSkillBody locates a discovered skill by name and reads its SKILL.md
// contents (safely capped at 256 KiB) for explicit invocation.
func (e *Environment) ReadSkillBody(name string) (SkillEntry, string, error) {
	entry, ok := e.FindSkill(name)
	if !ok {
		return SkillEntry{}, "", fmt.Errorf("skill %q not found", strings.TrimSpace(name))
	}
	body, err := readSkillFileBounded(entry.Path)
	if err != nil {
		return SkillEntry{}, "", fmt.Errorf("read skill %q (%s): %w", entry.Name, entry.Path, err)
	}
	return entry, body, nil
}

func resolveConfigDir(override, homeDir string) string {
	if trimmed := strings.TrimSpace(override); trimmed != "" {
		return expandHomePrefix(trimmed, homeDir)
	}
	if homeDir == "" {
		return ""
	}
	return filepath.Join(homeDir, ".config", "magpie")
}

func resolveWorkDir(workDir string) string {
	trimmed := strings.TrimSpace(workDir)
	if trimmed == "" {
		return ""
	}
	if abs, err := filepath.Abs(trimmed); err == nil {
		return abs
	}
	return filepath.Clean(trimmed)
}

func expandHomePrefix(path, homeDir string) string {
	if homeDir == "" {
		return path
	}
	if path == "~" {
		return homeDir
	}
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(homeDir, strings.TrimPrefix(path, "~/"))
	}
	return path
}
