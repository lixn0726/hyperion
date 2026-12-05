package sdk

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const (
	sourcePiModels           = "pi-models"
	sourceCodex              = "codex"
	providerCodex            = "codex"
	defaultCodexTokenBaseURL = "https://chatgpt.com/backend-api/codex"
	defaultCodexKeyBaseURL   = "https://api.openai.com/v1"
	defaultCodexModel        = "gpt-6.2-sol"
)

type piModelsFile struct {
	Providers map[string]piProviderConfig `json:"providers"`
}

type piProviderConfig struct {
	API     string            `json:"api"`
	BaseURL string            `json:"baseUrl"`
	APIKey  string            `json:"apiKey"`
	Headers map[string]string `json:"headers"`
	Models  []piModelEntry    `json:"models"`
}

type piModelEntry struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	API           string            `json:"api"`
	BaseURL       string            `json:"baseUrl"`
	APIKey        string            `json:"apiKey"`
	Headers       map[string]string `json:"headers"`
	Reasoning     bool              `json:"reasoning,omitempty"`
	ContextWindow int64             `json:"contextWindow,omitempty"`
}

type piSettingsFile struct {
	DefaultModel string `json:"defaultModel"`
}

type codexAuthFile struct {
	OpenAIAPIKey string `json:"OPENAI_API_KEY"`
	Tokens       struct {
		AccessToken string `json:"access_token"`
		AccountID   string `json:"account_id"`
	} `json:"tokens"`
}

// DiscoverPiModels reads <homeDir>/.pi/agent/models.json and optional settings.json,
// returning a deterministically ordered slice of ModelSpec and the configured default model.
func DiscoverPiModels(homeDir string) (specs []ModelSpec, defaultModel string, err error) {
	specs, defaultModel, _, err = discoverPiModelsWithDiagnostics(homeDir)
	return specs, defaultModel, err
}

func discoverPiModelsWithDiagnostics(homeDir string) ([]ModelSpec, string, []Diagnostic, error) {
	if strings.TrimSpace(homeDir) == "" {
		return nil, "", nil, nil
	}

	modelsPath := filepath.Join(homeDir, ".pi", "agent", "models.json")
	raw, err := os.ReadFile(modelsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", nil, nil
		}
		return nil, "", nil, fmt.Errorf("read pi models config: %w", err)
	}

	var parsed piModelsFile
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, "", nil, fmt.Errorf("parse pi models config: %w", err)
	}

	providerNames := make([]string, 0, len(parsed.Providers))
	for name := range parsed.Providers {
		providerNames = append(providerNames, name)
	}
	slices.Sort(providerNames)

	var specs []ModelSpec
	for _, providerName := range providerNames {
		prov := parsed.Providers[providerName]
		for _, m := range prov.Models {
			rawID := strings.TrimSpace(m.ID)
			if rawID == "" {
				continue
			}
			modelID := rawID
			if !strings.HasPrefix(modelID, providerName+"/") {
				modelID = providerName + "/" + rawID
			}
			var thinkingLevels []string
			if m.Reasoning {
				thinkingLevels = []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}
			}
			specs = append(specs, ModelSpec{
				ID:             modelID,
				RequestModel:   rawID,
				Provider:       providerName,
				DisplayName:    strings.TrimSpace(m.Name),
				API:            firstNonEmpty(m.API, prov.API),
				BaseURL:        firstNonEmpty(m.BaseURL, prov.BaseURL),
				APIKey:         firstNonEmpty(m.APIKey, prov.APIKey),
				Headers:        mergeHeaders(prov.Headers, m.Headers),
				Source:         sourcePiModels,
				ThinkingLevels: thinkingLevels,
				ContextWindow:  m.ContextWindow,
			})
		}
	}

	settingsPath := filepath.Join(homeDir, ".pi", "agent", "settings.json")
	defaultModel, diags := readPiDefaultModel(settingsPath)
	return specs, defaultModel, diags, nil
}

func readPiDefaultModel(settingsPath string) (string, []Diagnostic) {
	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", []Diagnostic{{
			Severity: SeverityWarning,
			Source:   settingsPath,
			Message:  fmt.Sprintf("failed to read pi settings: %v", err),
			Err:      err,
		}}
	}
	var settings piSettingsFile
	if err := json.Unmarshal(raw, &settings); err != nil {
		return "", []Diagnostic{{
			Severity: SeverityWarning,
			Source:   settingsPath,
			Message:  fmt.Sprintf("failed to parse pi settings JSON: %v", err),
			Err:      err,
		}}
	}
	return strings.TrimSpace(settings.DefaultModel), nil
}

// DiscoverCodexConfig reads <homeDir>/.codex/auth.json and config.toml to build
// an OpenAI Responses ModelSpec, or returns (nil, nil) when neither provides config.
func DiscoverCodexConfig(homeDir string) (*ModelSpec, error) {
	if strings.TrimSpace(homeDir) == "" {
		return nil, nil
	}

	auth, err := readCodexAuth(filepath.Join(homeDir, ".codex", "auth.json"))
	if err != nil {
		return nil, err
	}

	topLevel, err := readCodexTopLevelTOML(filepath.Join(homeDir, ".codex", "config.toml"))
	if err != nil {
		return nil, err
	}

	apiKey, headers, usedAccessToken := resolveCodexAuth(auth)
	baseURL := strings.TrimSpace(topLevel["openai_base_url"])
	modelID := strings.TrimSpace(topLevel["model"])

	if apiKey == "" && baseURL == "" && modelID == "" {
		return nil, nil
	}

	if baseURL == "" {
		if usedAccessToken {
			baseURL = defaultCodexTokenBaseURL
		} else {
			baseURL = defaultCodexKeyBaseURL
		}
	}
	if modelID == "" {
		modelID = defaultCodexModel
	}

	return &ModelSpec{
		ID:           modelID,
		RequestModel: modelID,
		Provider:     providerCodex,
		API:          APIOpenAIResponses,
		BaseURL:      baseURL,
		APIKey:       apiKey,
		Headers:      headers,
		Source:       sourceCodex,
	}, nil
}

// DiscoverLocalModels combines models discovered from Pi and Codex configurations.
func DiscoverLocalModels(homeDir string) ([]ModelSpec, error) {
	piSpecs, _, err := DiscoverPiModels(homeDir)
	if err != nil {
		return nil, err
	}
	codexSpec, err := DiscoverCodexConfig(homeDir)
	if err != nil {
		return nil, err
	}
	if codexSpec != nil {
		piSpecs = append(piSpecs, *codexSpec)
	}
	return piSpecs, nil
}

// PickDefaultLocalModel selects the best local model for zero-flag startup,
// preferring Codex GPT models, then real OpenAI-family GPT models (excluding gpt-oss),
// then any GPT model, then preferred, and finally the first spec.
func PickDefaultLocalModel(specs []ModelSpec, preferred string) (ModelSpec, bool) {
	if len(specs) == 0 {
		return ModelSpec{}, false
	}

	predicates := []func(ModelSpec) bool{
		func(s ModelSpec) bool { return matchesModelExact(s, "codex/gpt-6.2-sol") },
		func(s ModelSpec) bool { return matchesModelPrefix(s, "codex/gpt-") },
		func(s ModelSpec) bool {
			return containsGPT(s.ID) && !containsGPTOSS(s.ID) && isOpenAIAPI(s.API)
		},
		func(s ModelSpec) bool { return containsGPT(s.ID) && !containsGPTOSS(s.ID) },
		func(s ModelSpec) bool { return containsGPT(s.ID) && isOpenAIAPI(s.API) },
		func(s ModelSpec) bool { return containsGPT(s.ID) },
	}
	for _, match := range predicates {
		for _, s := range specs {
			if match(s) {
				return cloneModelSpec(s), true
			}
		}
	}

	if strings.TrimSpace(preferred) != "" {
		if spec, err := findModelSpec(specs, preferred); err == nil {
			return cloneModelSpec(spec), true
		}
	}
	return cloneModelSpec(specs[0]), true
}

func readCodexAuth(path string) (codexAuthFile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return codexAuthFile{}, nil
		}
		return codexAuthFile{}, fmt.Errorf("read codex auth: %w", err)
	}
	var auth codexAuthFile
	if err := json.Unmarshal(raw, &auth); err != nil {
		return codexAuthFile{}, fmt.Errorf("parse codex auth: %w", err)
	}
	return auth, nil
}

func readCodexTopLevelTOML(path string) (map[string]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read codex config: %w", err)
	}
	return parseTopLevelTOML(raw), nil
}

func resolveCodexAuth(auth codexAuthFile) (apiKey string, headers map[string]string, usedAccessToken bool) {
	if k := strings.TrimSpace(auth.OpenAIAPIKey); k != "" {
		return k, nil, false
	}
	if tok := strings.TrimSpace(auth.Tokens.AccessToken); tok != "" {
		if acct := strings.TrimSpace(auth.Tokens.AccountID); acct != "" {
			headers = map[string]string{"ChatGPT-Account-Id": acct}
		}
		return tok, headers, true
	}
	return "", nil, false
}

// parseTopLevelTOML extracts top-level key=value pairs before the first [section] header.
func parseTopLevelTOML(data []byte) map[string]string {
	out := make(map[string]string)
	for _, line := range strings.Split(string(data), "\n") {
		clean := strings.TrimSpace(stripTOMLComment(strings.TrimSuffix(line, "\r")))
		if clean == "" {
			continue
		}
		if strings.HasPrefix(clean, "[") {
			break
		}
		key, val, ok := strings.Cut(clean, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		out[key] = unquoteTOMLValue(strings.TrimSpace(val))
	}
	return out
}

func stripTOMLComment(line string) string {
	var inDouble, inSingle, escaped bool
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '#':
			return line[:i]
		}
	}
	return line
}

func unquoteTOMLValue(v string) string {
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		if u, err := strconv.Unquote(v); err == nil {
			return u
		}
		return v[1 : len(v)-1]
	}
	if len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'' {
		return v[1 : len(v)-1]
	}
	return v
}

func matchesModelExact(s ModelSpec, target string) bool {
	return strings.EqualFold(s.ID, target) || strings.EqualFold(s.WireModelID(), target)
}

func matchesModelPrefix(s ModelSpec, prefix string) bool {
	p := strings.ToLower(prefix)
	return strings.HasPrefix(strings.ToLower(s.ID), p) ||
		strings.HasPrefix(strings.ToLower(s.WireModelID()), p)
}

func containsGPT(modelID string) bool {
	return strings.Contains(strings.ToLower(modelID), "gpt")
}

func containsGPTOSS(modelID string) bool {
	return strings.Contains(strings.ToLower(modelID), "gpt-oss")
}

func isOpenAIAPI(api string) bool {
	switch normalizeAPIAlias(api) {
	case APIOpenAI, APIOpenAIResponses:
		return true
	default:
		return false
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func cloneHeaders(h map[string]string) map[string]string {
	if len(h) == 0 {
		return nil
	}
	return maps.Clone(h)
}

func mergeHeaders(base, override map[string]string) map[string]string {
	if len(base) == 0 && len(override) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(override))
	maps.Copy(out, base)
	maps.Copy(out, override)
	return out
}
