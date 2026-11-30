package sdk

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"hydrion"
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
	Explicit      []hydrion.Capability
	MCPClients    []*hydrion.MCPClient
}

// BridgeWiringOptions configures MCP server loading, connection, capability collection,
// and HostBridge assembly for a ManagedBridge.
type BridgeWiringOptions struct {
	WorkDir                 string
	WorkspaceCaps           bool
	ReadOnly                bool
	RequireApprovalForEdits bool
	Approver                hydrion.Approver
	Capabilities            []hydrion.Capability
	MCPConfigs              []hydrion.MCPServerConfig
	MCPConfigFile           string
	MCPFlagSpecs            []string
	MCPConnectTimeout       time.Duration
}

// ManagedBridge owns an assembled HostBridge and its backing MCPClient connections,
// guaranteeing idempotent LIFO teardown via Close.
type ManagedBridge struct {
	Bridge     *hydrion.HostBridge
	MCPClients []*hydrion.MCPClient
	CapCount   int

	closeOnce sync.Once
	closeErr  error
}

// LoadMCPServerConfigs loads stdio MCP server configs from an optional JSON config file
// followed by repeatable "name=command [args...]" CLI flag specs.
func LoadMCPServerConfigs(configFile string, flagSpecs []string) ([]hydrion.MCPServerConfig, error) {
	var configs []hydrion.MCPServerConfig
	if path := strings.TrimSpace(configFile); path != "" {
		fileConfigs, err := hydrion.LoadMCPConfigFile(path)
		if err != nil {
			return nil, err
		}
		configs = append(configs, fileConfigs...)
	}
	for _, spec := range flagSpecs {
		cfg, err := hydrion.ParseMCPFlagSpec(spec)
		if err != nil {
			return nil, err
		}
		configs = append(configs, cfg)
	}
	return configs, nil
}

// ConnectMCPClients connects to each configured stdio MCP server sequentially with a
// bounded per-server timeout. If any server fails to connect, all previously opened
// clients are closed in LIFO order before returning the error.
func ConnectMCPClients(ctx context.Context, configs []hydrion.MCPServerConfig, perServerTimeout time.Duration) ([]*hydrion.MCPClient, error) {
	if len(configs) == 0 {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if perServerTimeout <= 0 {
		perServerTimeout = DefaultMCPConnectTimeout
	}

	clients := make([]*hydrion.MCPClient, 0, len(configs))
	for _, cfg := range configs {
		if err := ctx.Err(); err != nil {
			_ = closeMCPClientsLIFO(clients)
			return nil, err
		}
		serverCtx, cancel := context.WithTimeout(ctx, perServerTimeout)
		client, err := hydrion.ConnectMCPStdio(serverCtx, cfg)
		cancel()
		if err != nil {
			_ = closeMCPClientsLIFO(clients)
			return nil, err
		}
		clients = append(clients, client)
	}
	return clients, nil
}

// CollectCapabilities gathers workspace, explicit, and MCP capabilities for a session.
// Redundant WorkspaceCapabilities are skipped for local-bun (and by default) unless
// WorkspaceCaps is true; when ReadOnly is true, all non-read-only capabilities are filtered out.
func CollectCapabilities(opts CapabilityCollectOptions) []hydrion.Capability {
	var caps []hydrion.Capability

	if shouldMountWorkspaceCaps(opts) {
		for _, capDef := range hydrion.WorkspaceCapabilities(opts.WorkDir) {
			if isAllowedCapability(capDef, opts.ReadOnly) {
				caps = append(caps, capDef)
			}
		}
	}

	for _, capDef := range opts.Explicit {
		if isAllowedCapability(capDef, opts.ReadOnly) {
			caps = append(caps, capDef)
		}
	}

	for _, client := range opts.MCPClients {
		if client == nil {
			continue
		}
		for _, capDef := range client.Capabilities() {
			if isAllowedCapability(capDef, opts.ReadOnly) {
				caps = append(caps, capDef)
			}
		}
	}

	return caps
}

// AssembleManagedBridge loads MCP configs, connects MCP servers with rollback on partial
// failure, collects capabilities, and constructs a HostBridge when at least one capability
// is mounted or RequireApprovalForEdits is enabled.
func AssembleManagedBridge(ctx context.Context, opts BridgeWiringOptions) (*ManagedBridge, error) {
	configs := make([]hydrion.MCPServerConfig, 0, len(opts.MCPConfigs)+len(opts.MCPFlagSpecs))
	for _, cfg := range opts.MCPConfigs {
		configs = append(configs, cloneMCPServerConfig(cfg))
	}
	extraConfigs, err := LoadMCPServerConfigs(opts.MCPConfigFile, opts.MCPFlagSpecs)
	if err != nil {
		return nil, err
	}
	configs = append(configs, extraConfigs...)

	mcpClients, err := ConnectMCPClients(ctx, configs, opts.MCPConnectTimeout)
	if err != nil {
		return nil, err
	}

	caps := CollectCapabilities(CapabilityCollectOptions{
		WorkDir:       opts.WorkDir,
		WorkspaceCaps: opts.WorkspaceCaps,
		ReadOnly:      opts.ReadOnly,
		Explicit:      opts.Capabilities,
		MCPClients:    mcpClients,
	})

	var bridge *hydrion.HostBridge
	if len(caps) > 0 || (opts.RequireApprovalForEdits && !opts.ReadOnly) {
		bridge, err = hydrion.NewHostBridge(caps, opts.Approver)
		if err != nil {
			_ = closeMCPClientsLIFO(mcpClients)
			return nil, err
		}
	}

	return &ManagedBridge{
		Bridge:     bridge,
		MCPClients: mcpClients,
		CapCount:   len(caps),
	}, nil
}

// HostBridge returns the underlying *hydrion.HostBridge (or nil if m is nil or no bridge was needed).
func (m *ManagedBridge) HostBridge() *hydrion.HostBridge {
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

func isAllowedCapability(capDef hydrion.Capability, readOnly bool) bool {
	if !readOnly {
		return true
	}
	return capDef.Risk == hydrion.RiskReadOnly
}

func closeMCPClientsLIFO(clients []*hydrion.MCPClient) error {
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
