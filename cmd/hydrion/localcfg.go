package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
)

const (
	sourcePiModels           = "pi-models"
	sourceCodex              = "codex"
	defaultCodexTokenBaseURL = "https://chatgpt.com/backend-api/codex"
	defaultCodexKeyBaseURL   = "https://api.openai.com/v1"
	defaultCodexModel        = "gpt-6.2-sol"
)

var errLocalModelNotFound = errors.New("local model not found")

type localModelSpec struct {
	ProviderName string
	ModelID      string
	DisplayName  string
	API          string
	BaseURL      string
	APIKey       string
	Headers      map[string]string
	Source       string
	rawID        string
}

func (s localModelSpec) effectiveRawModelID() string {
	if strings.TrimSpace(s.rawID) != "" {
		return s.rawID
	}
	return s.ModelID
}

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
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	API     string            `json:"api"`
	BaseURL string            `json:"baseUrl"`
	APIKey  string            `json:"apiKey"`
	Headers map[string]string `json:"headers"`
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

// discoverPiModels reads <homeDir>/.pi/agent/models.json and optional
// settings.json, returning a deterministic slice of localModelSpec and defaultModel.
func discoverPiModels(homeDir string) ([]localModelSpec, string, error) {
	if strings.TrimSpace(homeDir) == "" {
		return nil, "", nil
	}

	modelsPath := filepath.Join(homeDir, ".pi", "agent", "models.json")
	raw, err := os.ReadFile(modelsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", nil
		}
		return nil, "", fmt.Errorf("read pi models config: %w", err)
	}

	var parsed piModelsFile
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, "", fmt.Errorf("parse pi models config: %w", err)
	}

	providerNames := make([]string, 0, len(parsed.Providers))
	for name := range parsed.Providers {
		providerNames = append(providerNames, name)
	}
	slices.Sort(providerNames)

	var specs []localModelSpec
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
			specs = append(specs, localModelSpec{
				ProviderName: providerName,
				ModelID:      modelID,
				DisplayName:  strings.TrimSpace(m.Name),
				API:          firstNonEmpty(m.API, prov.API),
				BaseURL:      firstNonEmpty(m.BaseURL, prov.BaseURL),
				APIKey:       firstNonEmpty(m.APIKey, prov.APIKey),
				Headers:      mergeHeaders(prov.Headers, m.Headers),
				Source:       sourcePiModels,
				rawID:        rawID,
			})
		}
	}

	defaultModel := readPiDefaultModel(filepath.Join(homeDir, ".pi", "agent", "settings.json"))
	return specs, defaultModel, nil
}

func readPiDefaultModel(settingsPath string) string {
	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		return ""
	}
	var settings piSettingsFile
	if err := json.Unmarshal(raw, &settings); err != nil {
		return ""
	}
	return strings.TrimSpace(settings.DefaultModel)
}

// discoverCodexConfig reads <homeDir>/.codex/auth.json and config.toml to build
// an OpenAI Responses model spec, or returns (nil, nil) if neither provides config.
func discoverCodexConfig(homeDir string) (*localModelSpec, error) {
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
	model := strings.TrimSpace(topLevel["model"])

	if apiKey == "" && baseURL == "" && model == "" {
		return nil, nil
	}

	if baseURL == "" {
		if usedAccessToken {
			baseURL = defaultCodexTokenBaseURL
		} else {
			baseURL = defaultCodexKeyBaseURL
		}
	}
	if model == "" {
		model = defaultCodexModel
	}

	return &localModelSpec{
		ProviderName: providerCodex,
		ModelID:      model,
		API:          providerOpenAIResponses,
		BaseURL:      baseURL,
		APIKey:       apiKey,
		Headers:      headers,
		Source:       sourceCodex,
		rawID:        model,
	}, nil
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

// findLocalModel matches query against ModelID exactly first, then by unique "/<query>" suffix.
func findLocalModel(specs []localModelSpec, query string) (localModelSpec, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return localModelSpec{}, errLocalModelNotFound
	}
	for _, s := range specs {
		if s.ModelID == q {
			return s, nil
		}
	}

	var matches []localModelSpec
	suffix := "/" + q
	for _, s := range specs {
		if strings.HasSuffix(s.ModelID, suffix) {
			matches = append(matches, s)
		}
	}

	switch len(matches) {
	case 0:
		return localModelSpec{}, fmt.Errorf("%w: %q", errLocalModelNotFound, q)
	case 1:
		return matches[0], nil
	default:
		ids := make([]string, len(matches))
		for i, m := range matches {
			ids[i] = m.ModelID
		}
		return localModelSpec{}, fmt.Errorf("model %q is ambiguous (matches: %s); pass a full model ID or run -list-models", q, strings.Join(ids, ", "))
	}
}

// pickDefaultLocalGPT selects the best local GPT model for zero-flag startup.
func pickDefaultLocalGPT(specs []localModelSpec, preferred string) (localModelSpec, bool) {
	if len(specs) == 0 {
		return localModelSpec{}, false
	}

	predicates := []func(localModelSpec) bool{
		func(s localModelSpec) bool { return matchesModelExact(s, "codex/gpt-6.2-sol") },
		func(s localModelSpec) bool { return matchesModelPrefix(s, "codex/gpt-") },
		func(s localModelSpec) bool {
			return containsGPT(s.ModelID) && !containsGPTOSS(s.ModelID) && isOpenAIAPI(s.API)
		},
		func(s localModelSpec) bool { return containsGPT(s.ModelID) && !containsGPTOSS(s.ModelID) },
		func(s localModelSpec) bool { return containsGPT(s.ModelID) && isOpenAIAPI(s.API) },
		func(s localModelSpec) bool { return containsGPT(s.ModelID) },
	}
	for _, match := range predicates {
		for _, s := range specs {
			if match(s) {
				return s, true
			}
		}
	}

	if strings.TrimSpace(preferred) != "" {
		if spec, err := findLocalModel(specs, preferred); err == nil {
			return spec, true
		}
	}
	return specs[0], true
}

func matchesModelExact(s localModelSpec, target string) bool {
	return strings.EqualFold(s.ModelID, target) || strings.EqualFold(s.effectiveRawModelID(), target)
}

func matchesModelPrefix(s localModelSpec, prefix string) bool {
	p := strings.ToLower(prefix)
	return strings.HasPrefix(strings.ToLower(s.ModelID), p) ||
		strings.HasPrefix(strings.ToLower(s.effectiveRawModelID()), p)
}

func containsGPT(modelID string) bool {
	return strings.Contains(strings.ToLower(modelID), "gpt")
}

func containsGPTOSS(modelID string) bool {
	return strings.Contains(strings.ToLower(modelID), "gpt-oss")
}

func isOpenAIAPI(api string) bool {
	switch strings.ToLower(strings.TrimSpace(api)) {
	case providerOpenAI, providerOpenAICompletions, providerOpenAIResponses:
		return true
	default:
		return false
	}
}

func discoverAllLocalModels(homeDir string) ([]localModelSpec, error) {
	piSpecs, _, err := discoverPiModels(homeDir)
	if err != nil {
		return nil, err
	}
	codexSpec, err := discoverCodexConfig(homeDir)
	if err != nil {
		return nil, err
	}
	if codexSpec != nil {
		piSpecs = append(piSpecs, *codexSpec)
	}
	return piSpecs, nil
}

// printLocalModels renders discovered local models without exposing any keys, tokens, or headers.
func printLocalModels(w io.Writer, homeDir string) error {
	specs, err := discoverAllLocalModels(homeDir)
	if err != nil {
		return err
	}

	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "MODEL_ID\tPROVIDER\tAPI\tBASE_URL\tSOURCE"); err != nil {
		return err
	}
	for _, s := range specs {
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
			s.ModelID, s.ProviderName, s.API, s.BaseURL, s.Source); err != nil {
			return err
		}
	}
	return tw.Flush()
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
