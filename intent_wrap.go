package hyperion

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"hyperion/model"
)

const toolIntentDescription = "Brief statement of why this call runs and what it expects to observe or change (write in the user's language, e.g. 'Label: detail')."

// IntentExemptToolProvider is an optional Extension interface: tools it
// names are direct LLM tools (registered via DirectLLMTools from MCP
// ExposeAsLLMTools capabilities) and are exempt from required-`intent`
// schema injection and enforcement. Built-in tools keep requiring intent.
type IntentExemptToolProvider interface {
	IntentExemptToolNames() []string
}

// isIntentExemptDirectToolName reports whether name belongs to a direct LLM
// tool family whose host-side schema already carries its own contract
// (Ion subagent/botbowl tools). Injecting a required `intent` would diverge
// from that contract (additionalProperties:false downstream).
func isIntentExemptDirectToolName(name string) bool {
	trimmed := strings.TrimSpace(name)
	return strings.HasPrefix(trimmed, "subagent_") || strings.HasPrefix(trimmed, "botbowl_")
}

// intentExemptToolNames collects the direct-tool names declared by
// registered extensions via IntentExemptToolProvider.
func (s *Session) intentExemptToolNames() map[string]struct{} {
	out := make(map[string]struct{})
	if s == nil || s.extensions == nil {
		return out
	}
	for _, ext := range s.extensions.snapshot() {
		provider, ok := ext.(IntentExemptToolProvider)
		if !ok {
			continue
		}
		for _, name := range provider.IntentExemptToolNames() {
			if trimmed := strings.TrimSpace(name); trimmed != "" {
				out[trimmed] = struct{}{}
			}
		}
	}
	return out
}

// isIntentExemptTool reports whether the named tool is a direct LLM tool:
// either a known direct family or declared exempt by its owning extension.
func (s *Session) isIntentExemptTool(name string) bool {
	if isIntentExemptDirectToolName(name) {
		return true
	}
	_, exempt := s.intentExemptToolNames()[strings.TrimSpace(name)]
	return exempt
}

// wrapToolWithIntent returns an isolated tool definition whose schema requires
// the audit intent shared by built-in and extension tools.
func wrapToolWithIntent(td model.ToolDef) model.ToolDef {
	parameters := cloneSchemaMap(td.Parameters)
	if parameters == nil {
		parameters = make(map[string]any)
	}
	parameters["type"] = "object"
	properties, ok := parameters["properties"].(map[string]any)
	if !ok || properties == nil {
		properties = make(map[string]any)
	}
	intent, _ := properties["intent"].(map[string]any)
	if intent == nil {
		intent = make(map[string]any)
	}
	intent["type"] = "string"
	intent["minLength"] = 2
	description, _ := intent["description"].(string)
	if strings.TrimSpace(description) == "" {
		intent["description"] = toolIntentDescription
	}
	properties["intent"] = intent
	parameters["properties"] = properties
	parameters["required"] = requireIntent(parameters["required"])
	td.Parameters = parameters
	return td
}

func requireIntent(raw any) any {
	seen := map[string]struct{}{}
	add := func(name string) {
		if name != "" {
			seen[name] = struct{}{}
		}
	}
	switch required := raw.(type) {
	case []string:
		out := make([]string, 0, len(required)+1)
		for _, name := range required {
			if _, exists := seen[name]; exists {
				continue
			}
			add(name)
			out = append(out, name)
		}
		if _, exists := seen["intent"]; !exists {
			out = append(out, "intent")
		}
		return out
	case []any:
		out := make([]any, 0, len(required)+1)
		for _, value := range required {
			name, ok := value.(string)
			if !ok {
				out = append(out, value)
				continue
			}
			if _, exists := seen[name]; exists {
				continue
			}
			add(name)
			out = append(out, name)
		}
		if _, exists := seen["intent"]; !exists {
			out = append(out, "intent")
		}
		return out
	default:
		return []string{"intent"}
	}
}

func extractToolIntent(raw json.RawMessage) string {
	var input map[string]any
	if err := json.Unmarshal(raw, &input); err != nil {
		return ""
	}
	intent, _ := input["intent"].(string)
	return intent
}

func validateToolIntent(raw json.RawMessage) (string, error) {
	// Preserve the built-in parsers' existing malformed-JSON diagnostics. A
	// malformed payload cannot satisfy the intent contract, but it also cannot
	// be meaningfully inspected until the tool-specific decoder reports the
	// syntax error.
	if len(raw) > 0 && !json.Valid(raw) {
		return "", nil
	}
	intent := extractToolIntent(raw)
	if err := validateIntentValue(intent); err != nil {
		return "", err
	}
	return intent, nil
}

func validateIntentValue(intent string) error {
	if strings.TrimSpace(intent) == "" {
		return fmt.Errorf("missing required argument: intent")
	}
	if utf8.RuneCountInString(strings.TrimSpace(intent)) < 2 {
		return fmt.Errorf("intent must be at least 2 characters")
	}
	return nil
}

func stripToolIntent(raw json.RawMessage) json.RawMessage {
	var input map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&input); err != nil || input == nil {
		return raw
	}
	delete(input, "intent")
	stripped, err := json.Marshal(input)
	if err != nil {
		return raw
	}
	return stripped
}

func extensionHasTool(registry *ExtensionRegistry, name string) bool {
	if registry == nil {
		return false
	}
	for _, tool := range registry.Tools() {
		if strings.TrimSpace(tool.Name) == name {
			return true
		}
	}
	return false
}
