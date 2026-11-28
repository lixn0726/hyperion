package hydrion

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"

	"hydrion/internal/scrub"
)

const (
	mcpProtocolVersion   = "2024-11-05"
	mcpClientName        = "hydrion"
	mcpClientVersion     = "0.2.0"
	mcpMaxListToolsPages = 32
)

// MCPServerConfig describes a stdio Model Context Protocol (MCP) server process.
type MCPServerConfig struct {
	Name    string            `json:"name,omitempty"`
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Dir     string            `json:"cwd,omitempty"`
}

type mcpConfigFile struct {
	MCPServers map[string]mcpServerEntry `json:"mcpServers"`
}

type mcpServerEntry struct {
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
	Dir     string            `json:"cwd,omitempty"`
}

// LoadMCPConfigFile loads an MCP config JSON file of the form
// {"mcpServers": {"<name>": {"command": "...", "args": [...], "env": {...}, "cwd": "..."}}}
// and returns server configs sorted deterministically by Name.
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
		if strings.TrimSpace(entry.Command) == "" {
			return nil, fmt.Errorf("mcp config %q: server %q has empty command", path, name)
		}
		configs = append(configs, MCPServerConfig{
			Name:    name,
			Command: entry.Command,
			Args:    slices.Clone(entry.Args),
			Env:     maps.Clone(entry.Env),
			Dir:     strings.TrimSpace(entry.Dir),
		})
	}

	slices.SortFunc(configs, func(a, b MCPServerConfig) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return configs, nil
}

// ParseMCPFlagSpec parses a CLI flag specification formatted as "name=command arg1 arg2".
func ParseMCPFlagSpec(spec string) (MCPServerConfig, error) {
	name, cmdLine, ok := strings.Cut(spec, "=")
	if !ok {
		return MCPServerConfig{}, fmt.Errorf("invalid mcp spec %q: expected name=command [args...]", spec)
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return MCPServerConfig{}, errors.New("invalid mcp spec: server name must not be empty")
	}

	fields := strings.Fields(cmdLine)
	if len(fields) == 0 {
		return MCPServerConfig{}, fmt.Errorf("invalid mcp spec for %q: command must not be empty", name)
	}

	return MCPServerConfig{
		Name:    name,
		Command: fields[0],
		Args:    fields[1:],
	}, nil
}

// MCPClient manages a single stdio MCP server subprocess and exposes its tools.
type MCPClient struct {
	cfg   MCPServerConfig
	cmd   *exec.Cmd
	tools []mcpTool

	stderr   *rollingBuffer
	waitDone chan struct{}

	writeMu     sync.Mutex
	stdin       io.WriteCloser
	stdinClosed bool

	mu      sync.Mutex
	closed  bool
	nextID  int64
	pending map[int64]chan rpcResponse

	closeOnce sync.Once
	closeErr  error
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

// ConnectMCPStdio spawns the configured MCP server over stdio, performs the
// MCP initialization handshake, and fetches the server's tool catalog.
func ConnectMCPStdio(ctx context.Context, cfg MCPServerConfig) (*MCPClient, error) {
	if strings.TrimSpace(cfg.Command) == "" {
		return nil, fmt.Errorf("mcp server %q: command must not be empty", cfg.Name)
	}

	// Do not bind cmd to the connect ctx so the server outlives the handshake context.
	cmd := exec.Command(cfg.Command, cfg.Args...)
	if dir := strings.TrimSpace(cfg.Dir); dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = scrub.ScrubChildEnv(os.Environ(), sortedEnvEntries(cfg.Env))

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp stdin pipe %q: %w", cfg.Name, err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return nil, fmt.Errorf("mcp stdout pipe %q: %w", cfg.Name, err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = stdinPipe.Close()
		_ = stdoutPipe.Close()
		return nil, fmt.Errorf("mcp stderr pipe %q: %w", cfg.Name, err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		_ = stdoutPipe.Close()
		_ = stderrPipe.Close()
		return nil, fmt.Errorf("start mcp server %q: %s", cfg.Name, scrub.ScrubText(err.Error()))
	}

	client := &MCPClient{
		cfg:      cfg,
		cmd:      cmd,
		stdin:    stdinPipe,
		stderr:   newRollingBuffer(mcpStderrBufferBytes),
		waitDone: make(chan struct{}),
		pending:  make(map[int64]chan rpcResponse),
	}

	stdoutDone := make(chan struct{})
	stderrDone := make(chan struct{})
	go client.drainStderr(stderrPipe, stderrDone)
	go client.readStdout(stdoutPipe, stdoutDone)
	go client.awaitSubprocessExit(stdoutDone, stderrDone)

	if err := client.initialize(ctx); err != nil {
		_ = client.Close()
		return nil, err
	}
	if err := client.notify("notifications/initialized", nil); err != nil {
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

// Capabilities maps the server's discovered MCP tools to harness Capability descriptors.
func (c *MCPClient) Capabilities() []Capability {
	caps := make([]Capability, 0, len(c.tools))
	ns := "mcp." + sanitizeJSIdent(c.cfg.Name)
	for _, tool := range c.tools {
		toolName := tool.Name
		risk := RiskMutating
		if tool.Annotations != nil && tool.Annotations.ReadOnlyHint != nil && *tool.Annotations.ReadOnlyHint {
			risk = RiskReadOnly
		}
		caps = append(caps, Capability{
			Namespace:   ns,
			Name:        sanitizeJSIdent(toolName),
			Description: tool.Description,
			Risk:        risk,
			InputSchema: cloneSchemaMap(tool.InputSchema),
			Invoke: func(ctx context.Context, args json.RawMessage) (any, error) {
				return c.callTool(ctx, toolName, args)
			},
		})
	}
	return caps
}

func (c *MCPClient) initialize(ctx context.Context) error {
	params := map[string]any{
		"protocolVersion": mcpProtocolVersion,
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
