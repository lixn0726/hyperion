package magpie

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"hyperion"
	"hyperion/sdk"
)

const (
	magpieAPIKey          = "magpie"
	magpieModelSource     = "magpie"
	maxModelsBodyBytes    = 8 * 1024 * 1024
	maxErrorSnippetBytes  = 512
	defaultGatewayDisplay = "~/.config/magpie/gateway.json"
)

type gatewayFile struct {
	Addr string `json:"addr"`
}

type gatewayModelsResponse struct {
	Data []gatewayModelItem `json:"data"`
}

type gatewayModelItem struct {
	ID              string   `json:"id"`
	OwnedBy         string   `json:"owned_by"`
	DisplayName     string   `json:"display_name"`
	MagpieLabel     string   `json:"magpie_label"`
	ContextWindow   int64    `json:"context_window"`
	ContextLength   int64    `json:"context_length"`
	NativeEndpoints []string `json:"native_endpoints"`
	Reasoning       bool     `json:"reasoning"`
	ReasoningLevels []string `json:"reasoning_levels"`
}

type hyperionSettingsHint struct {
	DefaultModelSnake string `json:"default_model"`
	DefaultModelCamel string `json:"defaultModel"`
}

type appliedEntry struct {
	Fields map[string]any `json:"fields"`
}

func resolveGatewayEndpoint(overrideAddr, configDir string) (addr, baseURL, gatewayPath string, err error) {
	if trimmed := strings.TrimSpace(overrideAddr); trimmed != "" {
		addr, baseURL, err = normalizeGatewayAddr(trimmed)
		if err != nil {
			return "", "", "", fmt.Errorf("invalid Magpie gateway address %q: %w", trimmed, err)
		}
		return addr, baseURL, "", nil
	}

	gatewayPath = defaultGatewayDisplay
	if configDir != "" {
		gatewayPath = filepath.Join(configDir, "gateway.json")
	} else {
		return "", "", gatewayPath, fmt.Errorf("cannot locate %s: home directory is unavailable; pass GatewayAddr or ensure Magpie is running", defaultGatewayDisplay)
	}

	raw, readErr := os.ReadFile(gatewayPath)
	if readErr != nil {
		if errors.Is(readErr, os.ErrNotExist) {
			return "", "", gatewayPath, fmt.Errorf("Magpie gateway config not found at %s (expected %s): ensure Magpie is running", gatewayPath, defaultGatewayDisplay)
		}
		return "", "", gatewayPath, fmt.Errorf("failed to read Magpie gateway config %s: %w (ensure Magpie is running)", gatewayPath, readErr)
	}

	var gw gatewayFile
	if unmarshalErr := json.Unmarshal(raw, &gw); unmarshalErr != nil {
		return "", "", gatewayPath, fmt.Errorf("failed to parse Magpie gateway config %s: %w (ensure Magpie is running)", gatewayPath, unmarshalErr)
	}
	if strings.TrimSpace(gw.Addr) == "" {
		return "", "", gatewayPath, fmt.Errorf("Magpie gateway config %s has empty \"addr\": ensure Magpie is running", gatewayPath)
	}

	addr, baseURL, err = normalizeGatewayAddr(gw.Addr)
	if err != nil {
		return "", "", gatewayPath, fmt.Errorf("Magpie gateway config %s has invalid \"addr\" %q: %w", gatewayPath, gw.Addr, err)
	}
	return addr, baseURL, gatewayPath, nil
}

func normalizeGatewayAddr(raw string) (addr, baseURL string, err error) {
	s := strings.TrimRight(strings.TrimSpace(raw), "/")
	if s == "" {
		return "", "", errors.New("gateway address must not be empty")
	}
	switch {
	case strings.HasPrefix(s, "http://"):
		host := strings.TrimRight(strings.TrimPrefix(s, "http://"), "/")
		if host == "" {
			return "", "", errors.New("gateway address host is empty")
		}
		return host, "http://" + host, nil
	case strings.HasPrefix(s, "https://"):
		host := strings.TrimRight(strings.TrimPrefix(s, "https://"), "/")
		if host == "" {
			return "", "", errors.New("gateway address host is empty")
		}
		return host, "https://" + host, nil
	default:
		return s, "http://" + s, nil
	}
}

func fetchGatewayModels(ctx context.Context, baseURL, gatewayPath string, timeout time.Duration) ([]sdk.ModelSpec, error) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	endpoint := baseURL + "/v1/models"
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("build Magpie models request %s: %w", endpoint, err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return nil, gatewayUnreachableError(endpoint, gatewayPath, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxModelsBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read Magpie models response from %s: %s", endpoint, hyperion.ScrubText(err.Error()))
	}
	if len(body) > maxModelsBodyBytes {
		return nil, fmt.Errorf("Magpie models response from %s exceeded %d bytes", endpoint, maxModelsBodyBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := truncateSnippet(hyperion.ScrubText(strings.TrimSpace(string(body))), maxErrorSnippetBytes)
		if snippet != "" {
			return nil, fmt.Errorf("Magpie gateway %s returned HTTP %d: %s (check %s and ensure Magpie is running)", endpoint, resp.StatusCode, snippet, configHint(gatewayPath))
		}
		return nil, fmt.Errorf("Magpie gateway %s returned HTTP %d (check %s and ensure Magpie is running)", endpoint, resp.StatusCode, configHint(gatewayPath))
	}

	var payload gatewayModelsResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("decode Magpie models from %s: %w", endpoint, err)
	}

	specs := make([]sdk.ModelSpec, 0, len(payload.Data))
	for _, item := range payload.Data {
		spec, ok := mapGatewayModel(item, baseURL)
		if ok {
			specs = append(specs, spec)
		}
	}

	slices.SortFunc(specs, func(a, b sdk.ModelSpec) int {
		if c := cmp.Compare(a.ID, b.ID); c != 0 {
			return c
		}
		return cmp.Compare(a.Provider, b.Provider)
	})
	return specs, nil
}

func gatewayUnreachableError(endpoint, gatewayPath string, err error) error {
	return fmt.Errorf(
		"failed to reach Magpie gateway at %s: %s (check %s and ensure Magpie is running)",
		endpoint,
		hyperion.ScrubText(err.Error()),
		configHint(gatewayPath),
	)
}

func configHint(gatewayPath string) string {
	if strings.TrimSpace(gatewayPath) != "" {
		return gatewayPath
	}
	return defaultGatewayDisplay
}

func mapGatewayModel(item gatewayModelItem, baseURL string) (sdk.ModelSpec, bool) {
	id := strings.TrimSpace(item.ID)
	if id == "" {
		return sdk.ModelSpec{}, false
	}

	api, modelBaseURL := routeModelTransport(item.NativeEndpoints, baseURL)
	provider := resolveModelProvider(item.OwnedBy, id)
	displayName := firstNonEmpty(item.MagpieLabel, item.DisplayName, id)
	contextWindow := item.ContextWindow
	if contextWindow <= 0 {
		contextWindow = item.ContextLength
	}
	levels := cleanStringSlice(item.ReasoningLevels)

	return sdk.ModelSpec{
		ID:              id,
		RequestModel:    id,
		Provider:        provider,
		DisplayName:     displayName,
		API:             api,
		BaseURL:         modelBaseURL,
		APIKey:          magpieAPIKey,
		Source:          magpieModelSource,
		ThinkingLevels:  levels,
		DefaultThinking: chooseDefaultThinking(item.Reasoning, levels),
		ContextWindow:   contextWindow,
	}, true
}

func routeModelTransport(nativeEndpoints []string, baseURL string) (api, modelBaseURL string) {
	// native_endpoints is advertised in preference order: first recognized entry wins.
	for _, raw := range nativeEndpoints {
		switch strings.TrimRight(strings.TrimSpace(raw), "/") {
		case "/v1/messages":
			// AnthropicClient appends /v1/messages when BaseURL does not end with /v1.
			return sdk.APIAnthropic, baseURL
		case "/v1/responses":
			return sdk.APIOpenAIResponses, baseURL + "/v1"
		case "/v1/chat/completions":
			return sdk.APIOpenAI, baseURL + "/v1"
		}
	}
	return sdk.APIOpenAI, baseURL + "/v1"
}

func resolveModelProvider(ownedBy, modelID string) string {
	if trimmed := strings.TrimSpace(ownedBy); trimmed != "" {
		return trimmed
	}
	if prefix, _, ok := strings.Cut(modelID, "/"); ok {
		if trimmed := strings.TrimSpace(prefix); trimmed != "" {
			return trimmed
		}
	}
	return magpieModelSource
}

func chooseDefaultThinking(reasoning bool, levels []string) string {
	if !reasoning || len(levels) == 0 {
		return ""
	}
	for _, preferred := range []string{"high", "medium"} {
		for _, lvl := range levels {
			if strings.EqualFold(lvl, preferred) {
				return lvl
			}
		}
	}
	return levels[0]
}

func pickDefaultModel(models []sdk.ModelSpec, workDir, homeDir, configDir string) string {
	if len(models) == 0 {
		return ""
	}

	candidates := collectDefaultModelHints(workDir, homeDir, configDir)
	for _, hint := range candidates {
		if matched, ok := matchLiveModel(models, hint); ok {
			return matched
		}
	}

	for _, m := range models {
		if strings.HasPrefix(strings.ToLower(m.ID), "codex/") {
			return m.ID
		}
	}
	return models[0].ID
}

func collectDefaultModelHints(workDir, homeDir, configDir string) []string {
	var hints []string
	var seenPaths []string
	addSettingsFile := func(path string) {
		if path == "" {
			return
		}
		clean := filepath.Clean(path)
		if slices.Contains(seenPaths, clean) {
			return
		}
		seenPaths = append(seenPaths, clean)
		if modelID := readSettingsDefaultModel(clean); modelID != "" {
			hints = append(hints, modelID)
		}
	}

	// Workspace Hyperion settings override user Hyperion settings, followed by Pi and Magpie applied hints.
	if workDir != "" {
		addSettingsFile(filepath.Join(workDir, ".hyperion", "settings.json"))
	}
	if homeDir != "" {
		addSettingsFile(filepath.Join(homeDir, ".hyperion", "settings.json"))
		addSettingsFile(filepath.Join(homeDir, ".pi", "agent", "settings.json"))
	}
	if configDir != "" {
		hints = append(hints, readAppliedDefaultModels(filepath.Join(configDir, "applied.json"))...)
	}
	return hints
}

func readSettingsDefaultModel(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var s hyperionSettingsHint
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return firstNonEmpty(s.DefaultModelSnake, s.DefaultModelCamel)
}

func readAppliedDefaultModels(path string) []string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var parsed map[string]appliedEntry
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil
	}

	preferredAgents := []string{"hyperion", "pi", "codex", "opencode", "claude"}
	seen := make(map[string]struct{}, len(preferredAgents))
	var out []string
	appendModel := func(agent string) {
		entry, ok := parsed[agent]
		if !ok || entry.Fields == nil {
			return
		}
		if rawModel, ok := entry.Fields["model"].(string); ok {
			if trimmed := strings.TrimSpace(rawModel); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}

	for _, agent := range preferredAgents {
		seen[agent] = struct{}{}
		appendModel(agent)
	}

	var rest []string
	for agent := range parsed {
		if _, ok := seen[agent]; !ok {
			rest = append(rest, agent)
		}
	}
	slices.Sort(rest)
	for _, agent := range rest {
		appendModel(agent)
	}
	return out
}

func matchLiveModel(models []sdk.ModelSpec, candidate string) (string, bool) {
	trimmed := strings.TrimSpace(candidate)
	if trimmed == "" {
		return "", false
	}

	forms := []string{trimmed}
	if stripped, ok := strings.CutPrefix(trimmed, "magpie/"); ok && strings.TrimSpace(stripped) != "" {
		forms = append(forms, strings.TrimSpace(stripped))
	}

	for _, form := range forms {
		for _, m := range models {
			if m.ID == form {
				return m.ID, true
			}
		}
	}
	for _, form := range forms {
		for _, m := range models {
			if strings.EqualFold(m.ID, form) {
				return m.ID, true
			}
		}
	}
	return "", false
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func cleanStringSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, v := range in {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func truncateSnippet(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes] + "..."
}
