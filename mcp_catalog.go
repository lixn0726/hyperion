package hyperion

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

const (
	mcpDescribeCapabilityName  = "mcp.describe"
	mcpCatalogMaxPerServer     = 40
	mcpCatalogMaxTotal         = 150
	mcpDescribeSummaryMaxRunes = 120
	mcpDescribeDefaultServer   = 20
	mcpDescribeDefaultSearch   = 10
	mcpDescribeMaxLimit        = 50
)

type mcpDescribeRequest struct {
	Query  string `json:"query,omitempty"`
	Server string `json:"server,omitempty"`
	Name   string `json:"name,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

type mcpDescribeToolDetail struct {
	Capability  string         `json:"capability"`
	Call        string         `json:"call"`
	Server      string         `json:"server"`
	Name        string         `json:"name"`
	Risk        RiskLevel      `json:"risk"`
	Description string         `json:"description,omitempty"`
	Signature   string         `json:"signature"`
	InputSchema map[string]any `json:"inputSchema,omitempty"`
}

type mcpDescribeCatalogEntry struct {
	Name       string    `json:"name"`
	Capability string    `json:"capability"`
	Risk       RiskLevel `json:"risk"`
	Summary    string    `json:"summary,omitempty"`
}

type mcpDescribeCatalogServer struct {
	Name      string                    `json:"name"`
	ToolCount int                       `json:"toolCount"`
	Tools     []mcpDescribeCatalogEntry `json:"tools"`
}

func isMCPCapability(c Capability) bool {
	return c.Namespace == "mcp" || strings.HasPrefix(c.Namespace, "mcp.")
}

func mcpServerOf(c Capability) string {
	if c.Namespace == "mcp" || c.Namespace == "" {
		return "default"
	}
	if rest, ok := strings.CutPrefix(c.Namespace, "mcp."); ok {
		if srv, _, hasSub := strings.Cut(rest, "."); hasSub {
			return srv
		}
		if rest != "" {
			return rest
		}
	}
	return "default"
}

func formatLazyMCPDecls(mcpCaps []Capability, indent string) string {
	if len(mcpCaps) == 0 {
		return ""
	}

	byServer := make(map[string][]Capability)
	for _, c := range mcpCaps {
		srv := mcpServerOf(c)
		byServer[srv] = append(byServer[srv], c)
	}
	servers := slices.Sorted(maps.Keys(byServer))
	for _, srv := range servers {
		slices.SortFunc(byServer[srv], func(a, b Capability) int {
			return cmp.Compare(a.FullName(), b.FullName())
		})
	}

	innerIndent := indent + "  "
	var b strings.Builder
	fmt.Fprintf(&b, "%smcp: {\n", indent)
	fmt.Fprintf(&b, "%s/** [read_only] Inspect full descriptions and parameter schemas for MCP tools on demand. Pass a tool name (\"mcp.server.tool\"), server name (\"server\"), search query, or omit for catalog summary. */\n", innerIndent)
	fmt.Fprintf(&b, "%sdescribe(query?: string | { query?: string; server?: string; name?: string; limit?: number }): Promise<unknown>;\n", innerIndent)
	fmt.Fprintf(&b, "%s// Available MCP tools (lazy schemas; call host.mcp.describe(...) before invoking an unfamiliar tool, then call await host.mcp.<server>.<tool>(args); [ro] = read-only):\n", innerIndent)

	emittedTotal := 0
	for idx, srv := range servers {
		tools := byServer[srv]
		if emittedTotal >= mcpCatalogMaxTotal {
			remainingServers := len(servers) - idx
			fmt.Fprintf(&b, "%s// ... (+%d more servers; call host.mcp.describe())\n", innerIndent, remainingServers)
			break
		}

		budget := min(len(tools), mcpCatalogMaxPerServer, mcpCatalogMaxTotal-emittedTotal)
		labels := make([]string, 0, budget)
		for i := 0; i < budget; i++ {
			t := tools[i]
			if t.Risk == RiskReadOnly {
				labels = append(labels, t.Name+" [ro]")
			} else {
				labels = append(labels, t.Name)
			}
		}
		emittedTotal += budget

		line := fmt.Sprintf("%s// - %s (%d): %s", innerIndent, srv, len(tools), strings.Join(labels, ", "))
		if omitted := len(tools) - budget; omitted > 0 {
			line += fmt.Sprintf(" (+%d more; call host.mcp.describe(%q))", omitted, srv)
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}

	fmt.Fprintf(&b, "%s[server: string]: Record<string, (args?: Record<string, unknown>) => Promise<unknown>>;\n", innerIndent)
	fmt.Fprintf(&b, "%s};\n", indent)
	return b.String()
}

func describeMCPCapabilities(allCaps []Capability, rawArgs json.RawMessage) (any, error) {
	req, err := parseMCPDescribeRequest(rawArgs)
	if err != nil {
		return nil, err
	}

	mcpCaps := make([]Capability, 0, len(allCaps))
	for _, c := range allCaps {
		if isMCPCapability(c) {
			mcpCaps = append(mcpCaps, c)
		}
	}
	slices.SortFunc(mcpCaps, func(a, b Capability) int {
		return cmp.Compare(a.FullName(), b.FullName())
	})

	// Mode 1: Exact tool match via Name or Query.
	if target := firstNonEmptyMCPString(req.Name, req.Query); target != "" {
		if exact := findExactMCPToolMatches(mcpCaps, target); len(exact) > 0 {
			details := make([]mcpDescribeToolDetail, 0, len(exact))
			for _, c := range exact {
				details = append(details, buildMCPToolDetail(c))
			}
			return map[string]any{
				"mode":  "detail",
				"tools": details,
			}, nil
		}
		if strings.TrimSpace(req.Name) != "" {
			return map[string]any{
				"mode":  "detail",
				"name":  strings.TrimSpace(req.Name),
				"tools": []mcpDescribeToolDetail{},
			}, nil
		}
	}

	// Mode 2: Server match via Server or exact server Query.
	serverQuery := strings.TrimSpace(req.Server)
	if serverQuery == "" {
		q := strings.TrimSpace(req.Query)
		if q != "" && hasMatchingMCPServer(mcpCaps, q) {
			serverQuery = q
		}
	}
	if serverQuery != "" {
		normalizedSrv := strings.TrimPrefix(strings.ToLower(serverQuery), "mcp.")
		var matched []Capability
		resolvedName := normalizedSrv
		for _, c := range mcpCaps {
			srv := mcpServerOf(c)
			if strings.EqualFold(srv, normalizedSrv) {
				matched = append(matched, c)
				resolvedName = srv
			}
		}
		limit := clampMCPDescribeLimit(req.Limit, mcpDescribeDefaultServer)
		total := len(matched)
		truncated := total > limit
		if truncated {
			matched = matched[:limit]
		}
		details := make([]mcpDescribeToolDetail, 0, len(matched))
		for _, c := range matched {
			details = append(details, buildMCPToolDetail(c))
		}
		return map[string]any{
			"mode":      "server",
			"server":    resolvedName,
			"total":     total,
			"truncated": truncated,
			"tools":     details,
		}, nil
	}

	// Mode 3: Keyword search.
	if q := strings.TrimSpace(req.Query); q != "" {
		type scoredCap struct {
			cap   Capability
			score int
		}
		tokens := tokenizeMCPQuery(q)
		var scored []scoredCap
		for _, c := range mcpCaps {
			if score := scoreMCPCapability(c, q, tokens); score > 0 {
				scored = append(scored, scoredCap{cap: c, score: score})
			}
		}
		slices.SortFunc(scored, func(a, b scoredCap) int {
			if c := cmp.Compare(b.score, a.score); c != 0 {
				return c
			}
			return cmp.Compare(a.cap.FullName(), b.cap.FullName())
		})
		limit := clampMCPDescribeLimit(req.Limit, mcpDescribeDefaultSearch)
		total := len(scored)
		truncated := total > limit
		if truncated {
			scored = scored[:limit]
		}
		details := make([]mcpDescribeToolDetail, 0, len(scored))
		for _, item := range scored {
			details = append(details, buildMCPToolDetail(item.cap))
		}
		return map[string]any{
			"mode":      "search",
			"query":     q,
			"total":     total,
			"truncated": truncated,
			"tools":     details,
		}, nil
	}

	// Mode 4: Empty request returns compact catalog grouped by server (no inputSchema).
	return buildMCPCatalogSummary(mcpCaps), nil
}

func parseMCPDescribeRequest(rawArgs json.RawMessage) (mcpDescribeRequest, error) {
	trimmed := strings.TrimSpace(string(rawArgs))
	if trimmed == "" || trimmed == "null" || trimmed == "{}" {
		return mcpDescribeRequest{}, nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var q string
		if err := json.Unmarshal(rawArgs, &q); err != nil {
			return mcpDescribeRequest{}, fmt.Errorf("invalid mcp.describe query: %w", err)
		}
		return mcpDescribeRequest{Query: q}, nil
	}
	var req mcpDescribeRequest
	if err := json.Unmarshal(rawArgs, &req); err != nil {
		return mcpDescribeRequest{}, fmt.Errorf("invalid mcp.describe arguments: %w", err)
	}
	return req, nil
}

func findExactMCPToolMatches(mcpCaps []Capability, target string) []Capability {
	q := strings.ToLower(strings.TrimSpace(target))
	if q == "" {
		return nil
	}
	var exactFull, exactShort []Capability
	for _, c := range mcpCaps {
		srv := mcpServerOf(c)
		full := strings.ToLower(c.FullName())
		srvTool := strings.ToLower(srv + "." + c.Name)
		if q == full || q == srvTool {
			exactFull = append(exactFull, c)
			continue
		}
		if q == strings.ToLower(c.Name) {
			exactShort = append(exactShort, c)
		}
	}
	if len(exactFull) > 0 {
		return exactFull
	}
	if len(exactShort) == 1 {
		return exactShort
	}
	return nil
}

func hasMatchingMCPServer(mcpCaps []Capability, query string) bool {
	q := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(query)), "mcp.")
	if q == "" {
		return false
	}
	for _, c := range mcpCaps {
		if strings.EqualFold(mcpServerOf(c), q) {
			return true
		}
	}
	return false
}

func tokenizeMCPQuery(q string) []string {
	return strings.FieldsFunc(strings.ToLower(q), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.')
	})
}

func scoreMCPCapability(c Capability, rawQuery string, tokens []string) int {
	srv := strings.ToLower(mcpServerOf(c))
	name := strings.ToLower(c.Name)
	full := strings.ToLower(c.FullName())
	desc := strings.ToLower(c.Description)
	propKeys := extractSchemaPropKeysLower(c.InputSchema)

	if len(tokens) == 0 {
		tokens = []string{strings.ToLower(strings.TrimSpace(rawQuery))}
	}

	score := 0
	for _, tok := range tokens {
		if tok == "" {
			continue
		}
		switch {
		case name == tok || full == tok:
			score += 100
		case srv == tok:
			score += 60
		case strings.Contains(name, tok):
			score += 40
		case strings.Contains(srv, tok):
			score += 25
		case strings.Contains(full, tok):
			score += 20
		}
		for _, pk := range propKeys {
			if pk == tok {
				score += 20
			} else if strings.Contains(pk, tok) {
				score += 10
			}
		}
		if strings.Contains(desc, tok) {
			score += 10
		}
	}
	return score
}

func extractSchemaPropKeysLower(schema map[string]any) []string {
	props, ok := schema["properties"].(map[string]any)
	if !ok || len(props) == 0 {
		return nil
	}
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, strings.ToLower(k))
	}
	return keys
}

func buildMCPToolDetail(c Capability) mcpDescribeToolDetail {
	risk := c.Risk
	if risk == "" {
		risk = RiskMutating
	}
	return mcpDescribeToolDetail{
		Capability:  c.FullName(),
		Call:        "host." + c.FullName(),
		Server:      mcpServerOf(c),
		Name:        c.Name,
		Risk:        risk,
		Description: strings.TrimSpace(c.Description),
		Signature:   formatMCPCapabilitySignature(c),
		InputSchema: cloneSchemaMap(c.InputSchema),
	}
}

func formatMCPCapabilitySignature(c Capability) string {
	argsType := "Record<string, unknown>"
	opt := "?"
	if len(c.InputSchema) > 0 {
		argsType = schemaToTS(c.InputSchema)
		if hasRequiredFields(c.InputSchema) {
			opt = ""
		}
	}
	return fmt.Sprintf("host.%s(args%s: %s): Promise<unknown>", c.FullName(), opt, argsType)
}

func buildMCPCatalogSummary(mcpCaps []Capability) map[string]any {
	byServer := make(map[string][]mcpDescribeCatalogEntry)
	for _, c := range mcpCaps {
		srv := mcpServerOf(c)
		risk := c.Risk
		if risk == "" {
			risk = RiskMutating
		}
		byServer[srv] = append(byServer[srv], mcpDescribeCatalogEntry{
			Name:       c.Name,
			Capability: c.FullName(),
			Risk:       risk,
			Summary:    compactMCPDescription(c.Description, mcpDescribeSummaryMaxRunes),
		})
	}
	serverNames := slices.Sorted(maps.Keys(byServer))
	servers := make([]mcpDescribeCatalogServer, 0, len(serverNames))
	for _, srv := range serverNames {
		entries := byServer[srv]
		servers = append(servers, mcpDescribeCatalogServer{
			Name:      srv,
			ToolCount: len(entries),
			Tools:     entries,
		})
	}
	return map[string]any{
		"mode":        "catalog",
		"serverCount": len(servers),
		"toolCount":   len(mcpCaps),
		"servers":     servers,
	}
}

func compactMCPDescription(desc string, maxRunes int) string {
	single := strings.Join(strings.Fields(desc), " ")
	if single == "" || maxRunes <= 0 {
		return single
	}
	runes := []rune(single)
	if len(runes) <= maxRunes {
		return single
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return strings.TrimSpace(string(runes[:maxRunes-3])) + "..."
}

func clampMCPDescribeLimit(raw, fallback int) int {
	if raw <= 0 {
		return fallback
	}
	if raw > mcpDescribeMaxLimit {
		return mcpDescribeMaxLimit
	}
	return raw
}

func firstNonEmptyMCPString(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
