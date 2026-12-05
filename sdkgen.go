package hyperion

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

type capNode struct {
	cap      *Capability
	children map[string]*capNode
}

func buildCapTree(caps []Capability) *capNode {
	root := &capNode{children: make(map[string]*capNode)}
	for i := range caps {
		c := caps[i]
		full := c.FullName()
		if full == "" {
			continue
		}
		cur := root
		parts := strings.Split(full, ".")
		valid := true
		for _, p := range parts {
			if p == "" {
				valid = false
				break
			}
			next, ok := cur.children[p]
			if !ok {
				next = &capNode{children: make(map[string]*capNode)}
				cur.children[p] = next
			}
			cur = next
		}
		if valid {
			cp := c
			cur.cap = &cp
		}
	}
	return root
}

func sortedChildKeys(n *capNode) []string {
	keys := make([]string, 0, len(n.children))
	for k := range n.children {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// GenerateSDKDecls builds TypeScript ambient declarations for the global host object
// from the provided capabilities. It returns "" when caps is empty.
//
// Non-MCP capabilities (e.g. workspace.*, explicit capabilities) render full TS signatures;
// MCP capabilities render a compact lazy catalog paired with host.mcp.describe(...) so large
// MCP toolsets do not bloat the static system prompt.
func GenerateSDKDecls(caps []Capability) string {
	if len(caps) == 0 {
		return ""
	}

	nonMCP := make([]Capability, 0, len(caps))
	var mcpCaps []Capability
	for _, c := range caps {
		if isMCPCapability(c) {
			mcpCaps = append(mcpCaps, c)
		} else {
			nonMCP = append(nonMCP, c)
		}
	}

	root := buildCapTree(nonMCP)

	var b strings.Builder
	b.WriteString("declare const host: {\n")
	writeTSNode(&b, root, 1)
	if len(mcpCaps) > 0 {
		b.WriteString(formatLazyMCPDecls(mcpCaps, "  "))
	}
	b.WriteString("  call(capability: string, args?: Record<string, unknown>): Promise<unknown>;\n")
	b.WriteString("};")
	return b.String()
}

func writeTSNode(b *strings.Builder, node *capNode, depth int) {
	indent := strings.Repeat("  ", depth)
	for _, key := range sortedChildKeys(node) {
		child := node.children[key]
		prop := formatPropKey(key)

		if child.cap != nil && len(child.children) == 0 {
			writeTSCapability(b, indent, prop, *child.cap)
			continue
		}
		if len(child.children) > 0 {
			fmt.Fprintf(b, "%s%s: {\n", indent, prop)
			writeTSNode(b, child, depth+1)
			fmt.Fprintf(b, "%s};\n", indent)
		}
	}
}

func writeTSCapability(b *strings.Builder, indent, prop string, c Capability) {
	riskTag := "[read_only]"
	if c.Risk != RiskReadOnly {
		riskTag = "[mutating: requires approval]"
	}
	desc := sanitizeJSDoc(c.Description)
	if desc != "" {
		fmt.Fprintf(b, "%s/** %s %s */\n", indent, riskTag, desc)
	} else {
		fmt.Fprintf(b, "%s/** %s */\n", indent, riskTag)
	}

	argsType := "Record<string, unknown>"
	opt := "?"
	if len(c.InputSchema) > 0 {
		argsType = schemaToTS(c.InputSchema)
		if hasRequiredFields(c.InputSchema) {
			opt = ""
		}
	}
	fmt.Fprintf(b, "%s%s(args%s: %s): Promise<unknown>;\n", indent, prop, opt, argsType)
}

func sanitizeJSDoc(s string) string {
	s = strings.ReplaceAll(s, "*/", "* /")
	return strings.Join(strings.Fields(s), " ")
}

func hasRequiredFields(schema map[string]any) bool {
	return len(extractRequiredSet(schema)) > 0
}

func schemaToTS(schema map[string]any) string {
	if len(schema) == 0 {
		return "unknown"
	}
	if enumVals, ok := schema["enum"]; ok {
		if ts := enumToTS(enumVals); ts != "" {
			return ts
		}
	}

	switch t := schema["type"].(type) {
	case string:
		return typedSchemaToTS(t, schema)
	case []any:
		return unionTypesToTS(t, schema)
	case []string:
		parts := make([]string, 0, len(t))
		for _, item := range t {
			parts = append(parts, typedSchemaToTS(item, schema))
		}
		return strings.Join(parts, " | ")
	default:
		if _, hasProps := schema["properties"]; hasProps {
			return objectSchemaToTS(schema)
		}
		return "unknown"
	}
}

func unionTypesToTS(types []any, schema map[string]any) string {
	parts := make([]string, 0, len(types))
	for _, item := range types {
		if s, ok := item.(string); ok {
			parts = append(parts, typedSchemaToTS(s, schema))
		}
	}
	if len(parts) == 0 {
		return "unknown"
	}
	return strings.Join(parts, " | ")
}

func typedSchemaToTS(typ string, schema map[string]any) string {
	switch typ {
	case "string":
		return "string"
	case "number", "integer":
		return "number"
	case "boolean":
		return "boolean"
	case "null":
		return "null"
	case "array":
		elemType := "unknown"
		if items, ok := schema["items"].(map[string]any); ok {
			elemType = schemaToTS(items)
		}
		if strings.Contains(elemType, " | ") {
			return "(" + elemType + ")[]"
		}
		return elemType + "[]"
	case "object":
		return objectSchemaToTS(schema)
	default:
		return "unknown"
	}
}

func objectSchemaToTS(schema map[string]any) string {
	rawProps, hasProps := schema["properties"]
	if !hasProps {
		return "Record<string, unknown>"
	}
	props, ok := rawProps.(map[string]any)
	if !ok {
		return "Record<string, unknown>"
	}
	if len(props) == 0 {
		return "{}"
	}

	required := extractRequiredSet(schema)
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	fields := make([]string, 0, len(keys))
	for _, k := range keys {
		opt := "?"
		if required[k] {
			opt = ""
		}
		fieldType := "unknown"
		if propSchema, ok := props[k].(map[string]any); ok {
			fieldType = schemaToTS(propSchema)
		}
		fields = append(fields, fmt.Sprintf("%s%s: %s", formatPropKey(k), opt, fieldType))
	}
	return "{ " + strings.Join(fields, "; ") + " }"
}

func extractRequiredSet(schema map[string]any) map[string]bool {
	out := make(map[string]bool)
	switch req := schema["required"].(type) {
	case []string:
		for _, k := range req {
			out[k] = true
		}
	case []any:
		for _, item := range req {
			if k, ok := item.(string); ok {
				out[k] = true
			}
		}
	}
	return out
}

func enumToTS(raw any) string {
	var items []any
	switch v := raw.(type) {
	case []any:
		items = v
	case []string:
		for _, s := range v {
			items = append(items, s)
		}
	default:
		return ""
	}
	if len(items) == 0 {
		return ""
	}

	parts := make([]string, 0, len(items))
	for _, item := range items {
		encoded, err := json.Marshal(item)
		if err != nil {
			continue
		}
		parts = append(parts, string(encoded))
	}
	return strings.Join(parts, " | ")
}

// GenerateHostPreloadJS generates the Bun --preload script that binds globalThis.host
// and scrubs bridge credentials from process.env and Bun.env immediately at startup.
func GenerateHostPreloadJS(caps []Capability) string {
	root := buildCapTree(caps)

	var b strings.Builder
	b.WriteString("(() => {\n")
	b.WriteString("  const addr = process.env.HYPERION_BRIDGE_ADDR ?? \"\";\n")
	b.WriteString("  const token = process.env.HYPERION_BRIDGE_AUTH ?? \"\";\n")
	b.WriteString("  delete process.env.HYPERION_BRIDGE_ADDR;\n")
	b.WriteString("  delete process.env.HYPERION_BRIDGE_AUTH;\n")
	b.WriteString("  if (typeof Bun !== \"undefined\" && Bun.env) {\n")
	b.WriteString("    delete Bun.env.HYPERION_BRIDGE_ADDR;\n")
	b.WriteString("    delete Bun.env.HYPERION_BRIDGE_AUTH;\n")
	b.WriteString("  }\n\n")
	b.WriteString("  async function invokeHost(capability, args = {}) {\n")
	b.WriteString("    const res = await fetch(addr, {\n")
	b.WriteString("      method: \"POST\",\n")
	b.WriteString("      headers: {\n")
	b.WriteString("        \"content-type\": \"application/json\",\n")
	b.WriteString("        authorization: \"Bearer \" + token,\n")
	b.WriteString("      },\n")
	b.WriteString("      body: JSON.stringify({ capability, args }),\n")
	b.WriteString("    });\n")
	b.WriteString("    let payload;\n")
	b.WriteString("    try {\n")
	b.WriteString("      payload = await res.json();\n")
	b.WriteString("    } catch {\n")
	b.WriteString("      throw new Error(\"HostCallError: \" + (res.statusText || \"invalid response\"));\n")
	b.WriteString("    }\n")
	b.WriteString("    if (!res.ok || !payload || !payload.ok) {\n")
	b.WriteString("      const prefix = payload && payload.denied ? \"HostDeniedError: \" : \"HostCallError: \";\n")
	b.WriteString("      throw new Error(prefix + ((payload && payload.error) || res.statusText));\n")
	b.WriteString("    }\n")
	b.WriteString("    return payload.result;\n")
	b.WriteString("  }\n\n")
	b.WriteString("  globalThis.host = {\n")
	writeJSNode(&b, root, 2)
	b.WriteString("    call: invokeHost,\n")
	b.WriteString("  };\n")
	b.WriteString("})();\n")
	return b.String()
}

func writeJSNode(b *strings.Builder, node *capNode, depth int) {
	indent := strings.Repeat("  ", depth)
	for _, key := range sortedChildKeys(node) {
		child := node.children[key]
		prop := formatPropKey(key)

		if child.cap != nil && len(child.children) == 0 {
			fmt.Fprintf(b, "%s%s: (args) => invokeHost(%s, args),\n", indent, prop, strconv.Quote(child.cap.FullName()))
			continue
		}
		if len(child.children) > 0 {
			fmt.Fprintf(b, "%s%s: {\n", indent, prop)
			if depth == 2 && key == "mcp" && child.children["describe"] == nil {
				childIndent := strings.Repeat("  ", depth+1)
				fmt.Fprintf(b, "%sdescribe: (query) => invokeHost(%q, typeof query === \"string\" ? { query } : (query ?? {})),\n", childIndent, mcpDescribeCapabilityName)
			}
			writeJSNode(b, child, depth+1)
			fmt.Fprintf(b, "%s},\n", indent)
		}
	}
}

func formatPropKey(name string) string {
	if isJSIdentifier(name) {
		return name
	}
	return strconv.Quote(name)
}

func isJSIdentifier(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == '$'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}
