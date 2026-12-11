package sdk

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"hyperion"
)

// DefaultMCPConnectTimeout bounds each stdio MCP server handshake when no explicit timeout is configured.
const DefaultMCPConnectTimeout = 15 * time.Second

// CapabilityCollectOptions controls which host capabilities are assembled for a HostBridge.
// WorkspaceCapabilities are opt-in (WorkspaceCaps defaults to false because local-bun already
// has direct workspace filesystem access).
type CapabilityCollectOptions struct {
	WorkDir       string
	WorkspaceCaps bool
	ReadOnly      bool
	Explicit      []hyperion.Capability
	MCPClients    []*hyperion.MCPClient
}

// BridgeWiringOptions configures MCP server loading, connection, capability collection,
// and HostBridge assembly for a ManagedBridge.
type BridgeWiringOptions struct {
	WorkDir                 string
	WorkspaceCaps           bool
	ReadOnly                bool
	SafetyMode              hyperion.SafetyMode
	RequireApprovalForEdits bool
	Approver                hyperion.Approver
	Capabilities            []hyperion.Capability
	MCPConfigs              []hyperion.MCPServerConfig
	MCPConfigFile           string
	MCPFlagSpecs            []string
	MCPConnectTimeout       time.Duration
}

// ManagedBridge owns an assembled HostBridge and its backing MCPClient connections,
// guaranteeing idempotent LIFO teardown via Close.
type ManagedBridge struct {
	Bridge      *hyperion.HostBridge
	MCPClients  []*hyperion.MCPClient
	CapCount    int
	Diagnostics []Diagnostic

	mu                      sync.RWMutex
	readOnly                bool
	safetyMode              hyperion.SafetyMode
	workDir                 string
	workspaceCaps           bool
	requireApprovalForEdits bool
	baseApprover            hyperion.Approver
	explicitCaps            []hyperion.Capability

	closeOnce sync.Once
	closeErr  error
}

// LoadMCPServerConfigs loads stdio MCP server configs from an optional JSON config file
// followed by repeatable "name=command [args...]" CLI flag specs.
func LoadMCPServerConfigs(configFile string, flagSpecs []string) ([]hyperion.MCPServerConfig, error) {
	var configs []hyperion.MCPServerConfig
	if path := strings.TrimSpace(configFile); path != "" {
		fileConfigs, err := hyperion.LoadMCPConfigFile(path)
		if err != nil {
			return nil, err
		}
		configs = append(configs, fileConfigs...)
	}
	for _, spec := range flagSpecs {
		cfg, err := hyperion.ParseMCPFlagSpec(spec)
		if err != nil {
			return nil, err
		}
		configs = append(configs, cfg)
	}
	return configs, nil
}

// ConnectMCPClients connects to each configured MCP server sequentially with a
// bounded per-server timeout. If any server fails to connect, all previously opened
// clients are closed in LIFO order before returning the error.
func ConnectMCPClients(ctx context.Context, configs []hyperion.MCPServerConfig, perServerTimeout time.Duration) ([]*hyperion.MCPClient, error) {
	if len(configs) == 0 {
		return nil, nil
	}
	strict := make([]hyperion.MCPServerConfig, len(configs))
	for i, cfg := range configs {
		strict[i] = cloneMCPServerConfig(cfg)
		strict[i].SkipOnConnectError = false
	}
	clients, _, err := connectMCPClientsWithPolicy(ctx, strict, perServerTimeout)
	return clients, err
}

func connectMCPClientsWithPolicy(ctx context.Context, configs []hyperion.MCPServerConfig, perServerTimeout time.Duration) ([]*hyperion.MCPClient, []Diagnostic, error) {
	if len(configs) == 0 {
		return nil, nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if perServerTimeout <= 0 {
		perServerTimeout = DefaultMCPConnectTimeout
	}

	var diags []Diagnostic
	clients := make([]*hyperion.MCPClient, 0, len(configs))
	for _, cfg := range configs {
		if cfg.Disabled {
			continue
		}
		if err := ctx.Err(); err != nil {
			_ = closeMCPClientsLIFO(clients)
			return nil, nil, err
		}
		serverCtx, cancel := context.WithTimeout(ctx, perServerTimeout)
		client, err := hyperion.ConnectMCP(serverCtx, cfg)
		cancel()
		if err != nil {
			if cfg.SkipOnConnectError {
				diags = append(diags, Diagnostic{
					Severity: SeverityWarning,
					Source:   "mcp." + strings.TrimSpace(cfg.Name),
					Message:  fmt.Sprintf("mcp server %q skipped: %s", cfg.Name, hyperion.ScrubText(err.Error())),
					Err:      err,
				})
				continue
			}
			_ = closeMCPClientsLIFO(clients)
			return nil, nil, err
		}
		clients = append(clients, client)
	}
	return clients, diags, nil
}

// CollectCapabilities gathers workspace, explicit, and MCP capabilities for a session.
// Redundant WorkspaceCapabilities are skipped for local-bun (and by default) unless
// WorkspaceCaps is true; when ReadOnly is true, all non-read-only capabilities are filtered out.
func CollectCapabilities(opts CapabilityCollectOptions) []hyperion.Capability {
	var caps []hyperion.Capability
	seen := make(map[string]struct{})

	if shouldMountWorkspaceCaps(opts) {
		for _, capDef := range hyperion.WorkspaceCapabilities(opts.WorkDir) {
			if isAllowedCapability(capDef, opts.ReadOnly) {
				caps = append(caps, capDef)
				seen[capDef.FullName()] = struct{}{}
			}
		}
	}

	for _, capDef := range opts.Explicit {
		if isAllowedCapability(capDef, opts.ReadOnly) {
			caps = append(caps, capDef)
			seen[capDef.FullName()] = struct{}{}
		}
	}

	for _, client := range opts.MCPClients {
		if client == nil || client.Config().ExposeAsLLMTools {
			continue
		}
		for _, capDef := range client.Capabilities() {
			if !isAllowedCapability(capDef, opts.ReadOnly) {
				continue
			}
			full := capDef.FullName()
			if _, dup := seen[full]; dup {
				continue
			}
			seen[full] = struct{}{}
			caps = append(caps, capDef)
		}
	}

	return caps
}

// AssembleManagedBridge loads MCP configs, connects MCP servers with rollback on partial
// failure (or warning diagnostics when SkipOnConnectError is set), collects capabilities,
// and constructs a HostBridge when at least one capability is mounted or RequireApprovalForEdits is enabled.
func AssembleManagedBridge(ctx context.Context, opts BridgeWiringOptions) (*ManagedBridge, error) {
	configs := make([]hyperion.MCPServerConfig, 0, len(opts.MCPConfigs)+len(opts.MCPFlagSpecs))
	for _, cfg := range opts.MCPConfigs {
		configs = append(configs, cloneMCPServerConfig(cfg))
	}
	extraConfigs, err := LoadMCPServerConfigs(opts.MCPConfigFile, opts.MCPFlagSpecs)
	if err != nil {
		return nil, err
	}
	configs = append(configs, extraConfigs...)

	mcpClients, mcpDiags, err := connectMCPClientsWithPolicy(ctx, configs, opts.MCPConnectTimeout)
	if err != nil {
		return nil, err
	}

	readOnly := opts.ReadOnly || opts.SafetyMode == hyperion.SafetyModeReadOnly
	caps := CollectCapabilities(CapabilityCollectOptions{
		WorkDir:       opts.WorkDir,
		WorkspaceCaps: opts.WorkspaceCaps,
		ReadOnly:      readOnly,
		Explicit:      opts.Capabilities,
		MCPClients:    mcpClients,
	})

	mb := &ManagedBridge{
		MCPClients:              mcpClients,
		CapCount:                len(caps),
		Diagnostics:             mcpDiags,
		readOnly:                readOnly,
		safetyMode:              opts.SafetyMode,
		workDir:                 opts.WorkDir,
		workspaceCaps:           opts.WorkspaceCaps,
		requireApprovalForEdits: opts.RequireApprovalForEdits,
		baseApprover:            opts.Approver,
		explicitCaps:            slices.Clone(opts.Capabilities),
	}

	if len(caps) > 0 || (opts.RequireApprovalForEdits && !readOnly) || opts.SafetyMode == hyperion.SafetyModeRequest {
		bridge, err := hyperion.NewHostBridge(caps, mb.effectiveApprover())
		if err != nil {
			_ = closeMCPClientsLIFO(mcpClients)
			return nil, err
		}
		mb.Bridge = bridge
	}

	return mb, nil
}

func (m *ManagedBridge) effectiveApprover() hyperion.Approver {
	m.mu.RLock()
	mode := m.safetyMode
	base := m.baseApprover
	m.mu.RUnlock()

	if mode == "" {
		return base
	}
	if mode == hyperion.SafetyModeTurbo {
		return ApproveAll()
	}
	return func(ctx context.Context, req hyperion.ApprovalRequest) (bool, string) {
		m.mu.RLock()
		curMode := m.safetyMode
		curBase := m.baseApprover
		curRequireEdit := m.requireApprovalForEdits
		m.mu.RUnlock()

		switch curMode {
		case hyperion.SafetyModeTurbo:
			return true, ""
		case hyperion.SafetyModeAuto:
			if req.Capability == "workspace.edit_file" && !curRequireEdit {
				return true, ""
			}
		}
		if curBase == nil {
			return false, "no approver configured"
		}
		return curBase(ctx, req)
	}
}

// ApplySafetyMode updates capability filtering and approval behavior in place without
// reconnecting active MCP clients, lazily creating a HostBridge if required by mode.
func (m *ManagedBridge) ApplySafetyMode(mode hyperion.SafetyMode) (*hyperion.HostBridge, error) {
	if m == nil {
		return nil, nil
	}
	readOnly := mode == hyperion.SafetyModeReadOnly
	m.mu.Lock()
	defer m.mu.Unlock()

	caps := CollectCapabilities(CapabilityCollectOptions{
		WorkDir:       m.workDir,
		WorkspaceCaps: m.workspaceCaps,
		ReadOnly:      readOnly,
		Explicit:      m.explicitCaps,
		MCPClients:    m.MCPClients,
	})
	m.safetyMode = mode
	m.readOnly = readOnly
	m.CapCount = len(caps)

	needsBridge := len(caps) > 0 || (m.requireApprovalForEdits && !readOnly) || mode == hyperion.SafetyModeRequest
	if m.Bridge == nil {
		if !needsBridge {
			return nil, nil
		}
		m.mu.Unlock()
		approver := m.effectiveApprover()
		bridge, err := hyperion.NewHostBridge(caps, approver)
		m.mu.Lock()
		if err != nil {
			return nil, err
		}
		m.Bridge = bridge
		return m.Bridge, nil
	}

	if err := m.Bridge.ReplaceCapabilities(caps); err != nil {
		return nil, err
	}
	m.mu.Unlock()
	approver := m.effectiveApprover()
	m.mu.Lock()
	m.Bridge.SetApprover(approver)
	return m.Bridge, nil
}

// MCPServers returns connected logical MCP servers whose capabilities are mounted on this bridge.
func (m *ManagedBridge) MCPServers() []hyperion.MCPServerInfo {
	if m == nil || len(m.MCPClients) == 0 {
		return nil
	}

	var mounted map[string]struct{}
	if m.Bridge != nil {
		bridgeCaps := m.Bridge.Capabilities()
		mounted = make(map[string]struct{}, len(bridgeCaps))
		for _, c := range bridgeCaps {
			mounted[c.FullName()] = struct{}{}
		}
	}

	byServer := make(map[string]*hyperion.MCPServerInfo)
	for _, client := range m.MCPClients {
		if client == nil || client.Config().ExposeAsLLMTools {
			continue
		}
		for _, srv := range client.ServerInfos() {
			var tools []string
			if mounted != nil {
				for _, t := range srv.Tools {
					if _, ok := mounted["mcp."+srv.Name+"."+t]; ok {
						tools = append(tools, t)
					}
				}
				if len(tools) == 0 && (m.readOnly || len(srv.Tools) > 0) {
					continue
				}
			} else {
				tools = slices.Clone(srv.Tools)
			}

			existing, ok := byServer[srv.Name]
			if !ok {
				byServer[srv.Name] = &hyperion.MCPServerInfo{
					Name:      srv.Name,
					Transport: srv.Transport,
					Endpoint:  srv.Endpoint,
					Tools:     tools,
				}
				continue
			}
			for _, t := range tools {
				if !slices.Contains(existing.Tools, t) {
					existing.Tools = append(existing.Tools, t)
				}
			}
		}
	}

	if len(byServer) == 0 {
		return nil
	}
	names := slices.Sorted(maps.Keys(byServer))
	out := make([]hyperion.MCPServerInfo, 0, len(names))
	for _, name := range names {
		srv := byServer[name]
		slices.Sort(srv.Tools)
		out = append(out, *srv)
	}
	slices.SortFunc(out, func(a, b hyperion.MCPServerInfo) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

// DirectLLMTools converts capabilities from MCP clients configured with ExposeAsLLMTools
// into first-class ToolSpecs (bypassing ReadOnly filtering so read-only agents retain access).
func (m *ManagedBridge) DirectLLMTools() []ToolSpec {
	if m == nil || len(m.MCPClients) == 0 {
		return nil
	}

	var specs []ToolSpec
	for _, client := range m.MCPClients {
		if client == nil || !client.Config().ExposeAsLLMTools {
			continue
		}
		for _, capDef := range client.Capabilities() {
			name := strings.TrimSpace(capDef.Name)
			if name == "" {
				continue
			}
			params := capDef.InputSchema
			if params == nil {
				params = map[string]any{
					"type":       "object",
					"properties": map[string]any{},
				}
			}
			invoke := capDef.Invoke
			specs = append(specs, ToolSpec{
				Name:        name,
				Description: capDef.Description,
				Parameters:  params,
				Direct:      true,
				Execute: func(ctx context.Context, args json.RawMessage) (string, error) {
					if invoke == nil {
						return "", fmt.Errorf("direct mcp tool %q has no invoker", name)
					}
					normalized := json.RawMessage(`{}`)
					if trimmed := bytes.TrimSpace(args); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
						normalized = trimmed
					}
					res, err := invoke(ctx, normalized)
					if err != nil {
						return "", err
					}
					if res == nil {
						return "", nil
					}
					if s, ok := res.(string); ok {
						return s, nil
					}
					encoded, err := json.Marshal(res)
					if err != nil {
						return "", fmt.Errorf("marshal direct mcp tool %q result: %w", name, err)
					}
					return string(encoded), nil
				},
			})
		}
	}
	return specs
}

// HostBridge returns the underlying *hyperion.HostBridge (or nil if m is nil or no bridge was needed).
func (m *ManagedBridge) HostBridge() *hyperion.HostBridge {
	if m == nil {
		return nil
	}
	return m.Bridge
}

// Close shuts down the HostBridge first and then closes all MCPClients in LIFO order.
// It is safe on a nil receiver and idempotent across repeated calls.
func (m *ManagedBridge) Close(ctx context.Context) error {
	if m == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.closeOnce.Do(func() {
		var errs []error
		if m.Bridge != nil {
			if err := m.Bridge.Close(ctx); err != nil {
				errs = append(errs, fmt.Errorf("close host bridge: %w", err))
			}
		}
		if err := closeMCPClientsLIFO(m.MCPClients); err != nil {
			errs = append(errs, err)
		}
		m.closeErr = errors.Join(errs...)
	})
	return m.closeErr
}

func shouldMountWorkspaceCaps(opts CapabilityCollectOptions) bool {
	if !opts.WorkspaceCaps {
		return false
	}
	return strings.TrimSpace(opts.WorkDir) != ""
}

func isAllowedCapability(capDef hyperion.Capability, readOnly bool) bool {
	if !readOnly {
		return true
	}
	return capDef.Risk == hyperion.RiskReadOnly
}

func closeMCPClientsLIFO(clients []*hyperion.MCPClient) error {
	var errs []error
	for i := len(clients) - 1; i >= 0; i-- {
		if clients[i] == nil {
			continue
		}
		if err := clients[i].Close(); err != nil {
			errs = append(errs, fmt.Errorf("close mcp client #%d: %w", i, err))
		}
	}
	return errors.Join(errs...)
}
