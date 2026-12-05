package hyperion

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"slices"
	"strings"

	"hyperion/internal/scrub"
)

const (
	mcpProtocolVersion   = "2024-11-05"
	mcpClientName        = "hyperion"
	mcpClientVersion     = "0.2.0"
	mcpMaxListToolsPages = 32
)

var magpieHubDefaultExcludeTools = []string{"run_code", "find_tools", "call_tool", "get_skill"}

// MCPServerConfig describes a stdio or Streamable HTTP Model Context Protocol (MCP) server.
type MCPServerConfig struct {
	Name                       string            `json:"name,omitempty"`
	Transport                  string            `json:"transport,omitempty"` // "stdio" | "http"
	Command                    string            `json:"command,omitempty"`
	Args                       []string          `json:"args,omitempty"`
	Env                        map[string]string `json:"env,omitempty"`
	Dir                        string            `json:"cwd,omitempty"`
	URL                        string            `json:"url,omitempty"`
	Headers                    map[string]string `json:"headers,omitempty"`
	Disabled                   bool              `json:"disabled,omitempty"`
	ExcludeTools               []string          `json:"excludeTools,omitempty"`
	DeriveServerFromToolPrefix bool              `json:"deriveServerFromToolPrefix,omitempty"`
	SkipOnConnectError         bool              `json:"skipOnConnectError,omitempty"`
	ExposeAsLLMTools           bool              `json:"exposeAsLLMTools,omitempty"`
	CallTimeoutSec             int               `json:"callTimeoutSec,omitempty"`
}

// MCPServerInfo describes a connected logical MCP server and its mounted capabilities.
type MCPServerInfo struct {
	Name      string
	Transport string   // "stdio" | "http"
	Endpoint  string   // scrubbed command or URL
	Tools     []string // sorted capability tool names
}

type mcpConfigFile struct {
	MCPServers map[string]mcpServerEntry `json:"mcpServers"`
}

type mcpServerEntry struct {
	Type                       string            `json:"type,omitempty"`
	Transport                  string            `json:"transport,omitempty"`
	Command                    string            `json:"command,omitempty"`
	Args                       []string          `json:"args,omitempty"`
	Env                        map[string]string `json:"env,omitempty"`
	Dir                        string            `json:"cwd,omitempty"`
	URL                        string            `json:"url,omitempty"`
	Headers                    map[string]string `json:"headers,omitempty"`
	Disabled                   bool              `json:"disabled,omitempty"`
	Enabled                    *bool             `json:"enabled,omitempty"`
	ExcludeTools               []string          `json:"excludeTools,omitempty"`
	DeriveServerFromToolPrefix *bool             `json:"deriveServerFromToolPrefix,omitempty"`
	SkipOnConnectError         bool              `json:"skipOnConnectError,omitempty"`
	ExposeAsLLMTools           bool              `json:"exposeAsLLMTools,omitempty"`
	CallTimeoutSec             int               `json:"callTimeoutSec,omitempty"`
}

// EffectiveTransport resolves and validates the server's transport ("stdio" or "http").
func (c MCPServerConfig) EffectiveTransport() (string, error) {
	raw := strings.ToLower(strings.TrimSpace(c.Transport))
	switch raw {
	case "":
		hasCmd := strings.TrimSpace(c.Command) != ""
		hasURL := strings.TrimSpace(c.URL) != ""
		switch {
		case hasCmd && hasURL:
			return "", fmt.Errorf("mcp server %q: cannot specify both command and url without explicit transport", c.Name)
		case hasURL:
			return validateHTTPMCPURL(c.Name, c.URL)
		case hasCmd:
			return "stdio", nil
		default:
			return "", fmt.Errorf("mcp server %q: command or url must not be empty", c.Name)
		}
	case "stdio":
		if strings.TrimSpace(c.Command) == "" {
			return "", fmt.Errorf("mcp server %q: command must not be empty", c.Name)
		}
		return "stdio", nil
	case "http", "streamable-http", "streamable_http":
		return validateHTTPMCPURL(c.Name, c.URL)
	default:
		return "", fmt.Errorf("mcp server %q: unsupported transport %q", c.Name, c.Transport)
	}
}

func validateHTTPMCPURL(name, rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", fmt.Errorf("mcp server %q: url must not be empty", name)
	}
	lower := strings.ToLower(trimmed)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return "", fmt.Errorf("mcp server %q: invalid http url %q", name, scrub.ScrubText(trimmed))
	}
	return "http", nil
}

// LoadMCPConfigFile loads an MCP config JSON file of the form
// {"mcpServers": {"<name>": {...}}} supporting both stdio and Streamable HTTP
// servers, and returns enabled server configs sorted deterministically by Name.
func LoadMCPConfigFile(path string) ([]MCPServerConfig, error) {
	rawBytes, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read mcp config %q: %w", path, err)
	}

	var parsed mcpConfigFile
	if err := json.Unmarshal(rawBytes, &parsed); err != nil {
		return nil, fmt.Errorf("parse mcp config %q: %w", path, err)
	}

	configs := make([]MCPServerConfig, 0, len(parsed.MCPServers))
	for name, entry := range parsed.MCPServers {
		if strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("mcp config %q: server name must not be empty", path)
		}
		if entry.Disabled || (entry.Enabled != nil && !*entry.Enabled) {
			continue
		}

		transport := strings.TrimSpace(entry.Transport)
		if transport == "" {
			transport = strings.TrimSpace(entry.Type)
		}

		cfg := MCPServerConfig{
			Name:               name,
			Transport:          transport,
			Command:            strings.TrimSpace(entry.Command),
			Args:               slices.Clone(entry.Args),
			Env:                maps.Clone(entry.Env),
			Dir:                strings.TrimSpace(entry.Dir),
			URL:                strings.TrimSpace(entry.URL),
			Headers:            maps.Clone(entry.Headers),
			ExcludeTools:       slices.Clone(entry.ExcludeTools),
			SkipOnConnectError: entry.SkipOnConnectError,
			ExposeAsLLMTools:   entry.ExposeAsLLMTools,
			CallTimeoutSec:     entry.CallTimeoutSec,
		}
		if entry.DeriveServerFromToolPrefix != nil {
			cfg.DeriveServerFromToolPrefix = *entry.DeriveServerFromToolPrefix
		}

		effTransport, err := cfg.EffectiveTransport()
		if err != nil {
			return nil, fmt.Errorf("mcp config %q: %w", path, err)
		}
		cfg.Transport = effTransport
		applyMagpieHubDefaults(&cfg, entry.DeriveServerFromToolPrefix)
		configs = append(configs, cfg)
	}

	slices.SortFunc(configs, func(a, b MCPServerConfig) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return configs, nil
}

// ParseMCPFlagSpec parses a CLI flag specification formatted as
// "name=command [args...]" (stdio) or "name=https://..." (Streamable HTTP).
func ParseMCPFlagSpec(spec string) (MCPServerConfig, error) {
	name, target, ok := strings.Cut(spec, "=")
	if !ok {
		return MCPServerConfig{}, fmt.Errorf("invalid mcp spec %q: expected name=command [args...] or name=http(s)://url", spec)
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return MCPServerConfig{}, errors.New("invalid mcp spec: server name must not be empty")
	}

	fields := strings.Fields(target)
	if len(fields) == 0 {
		return MCPServerConfig{}, fmt.Errorf("invalid mcp spec for %q: command or url must not be empty", name)
	}

	if len(fields) == 1 && isHTTPURL(fields[0]) {
		cfg := MCPServerConfig{
			Name:      name,
			Transport: "http",
			URL:       fields[0],
		}
		applyMagpieHubDefaults(&cfg, nil)
		return cfg, nil
	}

	return MCPServerConfig{
		Name:      name,
		Transport: "stdio",
		Command:   fields[0],
		Args:      fields[1:],
	}, nil
}

func isHTTPURL(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func applyMagpieHubDefaults(cfg *MCPServerConfig, explicitDerive *bool) {
	if cfg == nil || cfg.Transport != "http" || !isMagpieHubURL(cfg.URL) {
		return
	}
	if explicitDerive == nil {
		cfg.DeriveServerFromToolPrefix = true
	}
	if len(cfg.ExcludeTools) == 0 {
		cfg.ExcludeTools = slices.Clone(magpieHubDefaultExcludeTools)
	}
}

func isMagpieHubURL(rawURL string) bool {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	p := strings.TrimRight(parsed.Path, "/")
	return p == "/mcp/magpie/hub" || strings.HasPrefix(p, "/mcp/magpie/hub/")
}

// MCPClient manages a single stdio or Streamable HTTP MCP server connection and exposes its tools.
type MCPClient struct {
	cfg       MCPServerConfig
	transport mcpRPCTransport
	tools     []mcpTool
}

type mcpToolAnnotations struct {
	ReadOnlyHint *bool `json:"readOnlyHint,omitempty"`
}

type mcpTool struct {
	Name        string              `json:"name"`
	Description string              `json:"description"`
	InputSchema map[string]any      `json:"inputSchema"`
	Annotations *mcpToolAnnotations `json:"annotations,omitempty"`
}

type mcpToolsListResult struct {
	Tools      []mcpTool `json:"tools"`
	NextCursor string    `json:"nextCursor"`
}

type mcpToolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type mcpToolCallResult struct {
	Content           []json.RawMessage `json:"content"`
	StructuredContent any               `json:"structuredContent,omitempty"`
	IsError           bool              `json:"isError,omitempty"`
}

type mcpContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ConnectMCP connects to the configured MCP server over stdio or Streamable HTTP.
func ConnectMCP(ctx context.Context, cfg MCPServerConfig) (*MCPClient, error) {
	transport, err := cfg.EffectiveTransport()
	if err != nil {
		return nil, err
	}
	cfg.Transport = transport
	if transport == "http" {
		return ConnectMCPHTTP(ctx, cfg)
	}
	return ConnectMCPStdio(ctx, cfg)
}

// ConnectMCPStdio spawns the configured MCP server over stdio, performs the
// MCP initialization handshake, and fetches the server's tool catalog.
func ConnectMCPStdio(ctx context.Context, cfg MCPServerConfig) (*MCPClient, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(cfg.Command) == "" {
		return nil, fmt.Errorf("mcp server %q: command must not be empty", cfg.Name)
	}

	cfg.Transport = "stdio"
	tr, err := startStdioMCPTransport(cfg)
	if err != nil {
		return nil, err
	}

	client := &MCPClient{
		cfg:       cfg,
		transport: tr,
	}

	if err := client.initialize(ctx); err != nil {
		_ = client.Close()
		return nil, err
	}
	if err := client.notify(ctx, "notifications/initialized", nil); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("mcp initialized notification %q: %w", cfg.Name, err)
	}
	tools, err := client.listTools(ctx)
	if err != nil {
		_ = client.Close()
		return nil, err
	}
	client.tools = tools
	return client, nil
}

// Close shuts down the underlying MCP transport cleanly and idempotently.
func (c *MCPClient) Close() error {
	if c == nil || c.transport == nil {
		return nil
	}
	return c.transport.close()
}

// Config returns a copy of the MCPServerConfig used to open this client.
func (c *MCPClient) Config() MCPServerConfig {
	if c == nil {
		return MCPServerConfig{}
	}
	cp := c.cfg
	cp.Args = slices.Clone(c.cfg.Args)
	cp.Env = maps.Clone(c.cfg.Env)
	cp.Headers = maps.Clone(c.cfg.Headers)
	cp.ExcludeTools = slices.Clone(c.cfg.ExcludeTools)
	return cp
}

type resolvedMCPTool struct {
	server   string
	name     string
	wireName string
	tool     mcpTool
}

func (c *MCPClient) resolvedTools() []resolvedMCPTool {
	if c == nil || len(c.tools) == 0 {
		return nil
	}

	excluded := make(map[string]struct{}, len(c.cfg.ExcludeTools))
	for _, name := range c.cfg.ExcludeTools {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			excluded[trimmed] = struct{}{}
		}
	}

	usedPerServer := make(map[string]map[string]int)
	out := make([]resolvedMCPTool, 0, len(c.tools))
	for _, tool := range c.tools {
		wireName := strings.TrimSpace(tool.Name)
		if wireName == "" {
			continue
		}
		if _, skip := excluded[wireName]; skip {
			continue
		}

		rawServer := c.cfg.Name
		rawShort := wireName
		if c.cfg.DeriveServerFromToolPrefix {
			if srv, short, ok := strings.Cut(wireName, "__"); ok && strings.TrimSpace(srv) != "" && strings.TrimSpace(short) != "" {
				rawServer = srv
				rawShort = short
			}
		}

		server := sanitizeMCPServerIdent(rawServer)
		used := usedPerServer[server]
		if used == nil {
			used = make(map[string]int)
			usedPerServer[server] = used
		}

		baseName := sanitizeJSIdent(rawShort)
		finalName := baseName
		if count, exists := used[baseName]; exists {
			suffix := count + 1
			for {
				candidate := fmt.Sprintf("%s_%d", baseName, suffix)
				if _, taken := used[candidate]; !taken {
					finalName = candidate
					used[baseName] = suffix
					break
				}
				suffix++
			}
		}
		used[finalName] = max(used[finalName], 1)

		out = append(out, resolvedMCPTool{
			server:   server,
			name:     finalName,
			wireName: tool.Name,
			tool:     tool,
		})
	}
	return out
}

// Capabilities maps the server's discovered MCP tools to harness Capability descriptors.
func (c *MCPClient) Capabilities() []Capability {
	resolved := c.resolvedTools()
	caps := make([]Capability, 0, len(resolved))
	for _, item := range resolved {
		wireName := item.wireName
		risk := RiskMutating
		if item.tool.Annotations != nil && item.tool.Annotations.ReadOnlyHint != nil && *item.tool.Annotations.ReadOnlyHint {
			risk = RiskReadOnly
		}
		caps = append(caps, Capability{
			Namespace:   "mcp." + item.server,
			Name:        item.name,
			Description: item.tool.Description,
			Risk:        risk,
			InputSchema: cloneSchemaMap(item.tool.InputSchema),
			Invoke: func(ctx context.Context, args json.RawMessage) (any, error) {
				return c.callTool(ctx, wireName, args)
			},
		})
	}
	return caps
}

// ServerInfos summarizes the connected logical MCP servers and their mounted tool names.
func (c *MCPClient) ServerInfos() []MCPServerInfo {
	if c == nil {
		return nil
	}
	transport, err := c.cfg.EffectiveTransport()
	if err != nil {
		transport = c.cfg.Transport
	}
	endpoint := c.endpointSummary(transport)

	resolved := c.resolvedTools()
	if len(resolved) == 0 {
		if strings.TrimSpace(c.cfg.Name) == "" {
			return nil
		}
		return []MCPServerInfo{{
			Name:      sanitizeMCPServerIdent(c.cfg.Name),
			Transport: transport,
			Endpoint:  endpoint,
		}}
	}

	byServer := make(map[string][]string)
	for _, item := range resolved {
		byServer[item.server] = append(byServer[item.server], item.name)
	}
	servers := slices.Sorted(maps.Keys(byServer))
	out := make([]MCPServerInfo, 0, len(servers))
	for _, srv := range servers {
		tools := byServer[srv]
		slices.Sort(tools)
		out = append(out, MCPServerInfo{
			Name:      srv,
			Transport: transport,
			Endpoint:  endpoint,
			Tools:     tools,
		})
	}
	return out
}

func (c *MCPClient) endpointSummary(transport string) string {
	if transport == "http" {
		return scrub.ScrubText(strings.TrimSpace(c.cfg.URL))
	}
	parts := make([]string, 0, 1+len(c.cfg.Args))
	if cmd := strings.TrimSpace(c.cfg.Command); cmd != "" {
		parts = append(parts, cmd)
	}
	parts = append(parts, c.cfg.Args...)
	return scrub.ScrubText(strings.Join(parts, " "))
}

func sanitizeMCPServerIdent(s string) string {
	ident := sanitizeJSIdent(s)
	if ident == "describe" {
		return "describe_server"
	}
	return ident
}

func (c *MCPClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if c == nil || c.transport == nil {
		return nil, errors.New("mcp client closed")
	}
	return c.transport.call(ctx, method, params)
}

func (c *MCPClient) notify(ctx context.Context, method string, params any) error {
	if c == nil || c.transport == nil {
		return errors.New("mcp client closed")
	}
	return c.transport.notify(ctx, method, params)
}

func (c *MCPClient) initialize(ctx context.Context) error {
	return c.initializeWithVersion(ctx, mcpProtocolVersion)
}

func (c *MCPClient) initializeWithVersion(ctx context.Context, protocolVersion string) error {
	params := map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]string{
			"name":    mcpClientName,
			"version": mcpClientVersion,
		},
	}
	if _, err := c.call(ctx, "initialize", params); err != nil {
		return fmt.Errorf("mcp initialize %q: %w", c.cfg.Name, err)
	}
	return nil
}

func (c *MCPClient) listTools(ctx context.Context) ([]mcpTool, error) {
	var all []mcpTool
	seenCursors := make(map[string]struct{})
	cursor := ""
	for pageIdx := 0; pageIdx < mcpMaxListToolsPages; pageIdx++ {
		var params any
		if cursor != "" {
			params = map[string]string{"cursor": cursor}
		}
		raw, err := c.call(ctx, "tools/list", params)
		if err != nil {
			return nil, fmt.Errorf("mcp tools/list %q: %w", c.cfg.Name, err)
		}

		var page mcpToolsListResult
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, fmt.Errorf("decode mcp tools/list %q: %w", c.cfg.Name, err)
		}
		all = append(all, page.Tools...)
		if page.NextCursor == "" {
			return all, nil
		}
		if _, seen := seenCursors[page.NextCursor]; seen {
			return nil, fmt.Errorf("mcp tools/list %q: repeated pagination cursor", c.cfg.Name)
		}
		seenCursors[page.NextCursor] = struct{}{}
		cursor = page.NextCursor
	}
	return nil, fmt.Errorf("mcp tools/list %q: exceeded maximum pagination pages (%d)", c.cfg.Name, mcpMaxListToolsPages)
}

func (c *MCPClient) callTool(ctx context.Context, toolName string, args json.RawMessage) (any, error) {
	raw, err := c.call(ctx, "tools/call", mcpToolCallParams{
		Name:      toolName,
		Arguments: normalizeToolArgs(args),
	})
	if err != nil {
		return nil, fmt.Errorf("mcp tools/call %q: %w", toolName, err)
	}
	return unwrapToolResult(toolName, raw)
}

func sortedEnvEntries(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	keys := slices.Sorted(maps.Keys(env))
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+env[k])
	}
	return out
}

func normalizeToolArgs(args json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(args)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return json.RawMessage(`{}`)
	}
	return trimmed
}

func unwrapToolResult(toolName string, raw json.RawMessage) (any, error) {
	var res mcpToolCallResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("decode mcp tool %q result: %w", toolName, err)
	}
	if res.IsError {
		return nil, fmt.Errorf("mcp tool %q error: %s", toolName, extractToolErrorText(res, raw))
	}
	if res.StructuredContent != nil {
		return res.StructuredContent, nil
	}
	if len(res.Content) == 0 {
		return nil, nil
	}

	if texts, ok := extractAllTextBlocks(res.Content); ok {
		return strings.Join(texts, "\n"), nil
	}

	decoded := make([]any, 0, len(res.Content))
	for _, blockRaw := range res.Content {
		var item any
		if err := json.Unmarshal(blockRaw, &item); err != nil {
			return nil, fmt.Errorf("decode mcp tool %q content: %w", toolName, err)
		}
		decoded = append(decoded, item)
	}
	return decoded, nil
}

func extractAllTextBlocks(blocks []json.RawMessage) ([]string, bool) {
	texts := make([]string, 0, len(blocks))
	for _, blockRaw := range blocks {
		var blk mcpContentBlock
		if err := json.Unmarshal(blockRaw, &blk); err != nil || blk.Type != "text" {
			return nil, false
		}
		texts = append(texts, blk.Text)
	}
	return texts, true
}

func extractToolErrorText(res mcpToolCallResult, raw json.RawMessage) string {
	var texts []string
	for _, blockRaw := range res.Content {
		var blk mcpContentBlock
		if err := json.Unmarshal(blockRaw, &blk); err == nil && blk.Text != "" {
			texts = append(texts, blk.Text)
		}
	}
	if len(texts) > 0 {
		return scrub.ScrubText(strings.Join(texts, "\n"))
	}
	if res.StructuredContent != nil {
		if b, err := json.Marshal(res.StructuredContent); err == nil {
			return scrub.ScrubText(string(b))
		}
	}
	if trimmed := strings.TrimSpace(string(raw)); trimmed != "" {
		return scrub.ScrubText(trimmed)
	}
	return "unknown tool error"
}

func sanitizeJSIdent(s string) string {
	if s == "" {
		return "tool"
	}
	var b strings.Builder
	b.Grow(len(s) + 1)
	for i, r := range s {
		if i == 0 && r >= '0' && r <= '9' {
			b.WriteByte('_')
		}
		if isJSIdentRune(r) {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func isJSIdentRune(r rune) bool {
	return (r >= 'a' && r <= 'z') ||
		(r >= 'A' && r <= 'Z') ||
		(r >= '0' && r <= '9') ||
		r == '_' ||
		r == '$'
}
