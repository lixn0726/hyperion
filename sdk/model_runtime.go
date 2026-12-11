package sdk

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"hyperion/model"
)

// Canonical model transport API identifiers.
const (
	APIAnthropic       = "anthropic"
	APIOpenAI          = "openai"
	APIOpenAIResponses = "openai-responses"

	apiAnthropicMessages = "anthropic-messages"
	apiOpenAICompletions = "openai-completions"

	defaultAnthropicModel = "claude-sonnet-4-5"
	defaultOpenAIModel    = "gpt-4o"
)

// ModelSpec describes a discovered or programmatically registered model.
// Credentials (APIKey and Headers) are excluded from JSON serialization.
type ModelSpec struct {
	ID              string            `json:"id"`
	RequestModel    string            `json:"request_model,omitempty"`
	Provider        string            `json:"provider"`
	DisplayName     string            `json:"display_name,omitempty"`
	API             string            `json:"api"`
	BaseURL         string            `json:"base_url,omitempty"`
	APIKey          string            `json:"-"` // Never serialized
	Headers         map[string]string `json:"-"` // Never serialized
	Source          string            `json:"source,omitempty"`
	ThinkingLevels  []string          `json:"thinking_levels,omitempty"`
	DefaultThinking string            `json:"default_thinking,omitempty"`
	ContextWindow   int64             `json:"context_window,omitempty"`
}

// WireModelID returns the upstream model identifier sent on provider API requests.
func (s ModelSpec) WireModelID() string {
	if trimmed := strings.TrimSpace(s.RequestModel); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(s.ID)
}

// ModelResolveRequest specifies explicit overrides and fallback hints when resolving
// a concrete model and provider credentials via ModelRuntime.Resolve.
type ModelResolveRequest struct {
	Provider   string
	Model      string
	ModelHint  string // Resumed session's saved model fallback
	BaseURL    string
	APIKey     string
	Headers    map[string]string
	BaseURLSet bool
	APIKeySet  bool
}

// ResolvedModel carries the resolved provider transport, model IDs, and credentials
// ready to pass into ModelRuntime.BuildClient.
type ResolvedModel struct {
	Spec            ModelSpec
	Provider        string // Normalized transport API ("anthropic" | "openai" | "openai-responses")
	DisplayModel    string // Canonical ID ("provider/model")
	RequestModel    string // Wire ID sent to provider API
	BaseURL         string
	APIKey          string
	Headers         map[string]string
	FallbackMessage string
}

// ClientFactory constructs a base model.Client for a custom or overridden API transport.
type ClientFactory func(resolved ResolvedModel) (model.Client, error)

// ModelRuntimeOptions configures ModelRuntime discovery, environment lookup, and HTTP transport.
type ModelRuntimeOptions struct {
	HomeDir               string
	DisableLocalDiscovery bool
	DisableEnvDiscovery   bool
	DefaultRetryPolicy    *model.RetryPolicy
	HTTPClient            *http.Client
	StreamIdleTimeout     time.Duration
	FirstByteTimeout      time.Duration
	Middlewares           []model.Middleware
	EnvLookup             func(string) string // Defaults to os.Getenv
}

// ModelRuntime owns model catalog discovery, registration, credential resolution,
// and retry-wrapped model.Client construction.
type ModelRuntime struct {
	mu sync.RWMutex

	disableEnv        bool
	envLookup         func(string) string
	defaultRetry      *model.RetryPolicy
	httpClient        *http.Client
	streamIdleTimeout time.Duration
	firstByteTimeout  time.Duration
	middlewares       []model.Middleware

	order          []string
	specs          map[string]ModelSpec
	codexSpec      *ModelSpec
	defaultPiModel string
	runtimeKeys    map[string]string
	factories      map[string]ClientFactory
}

// NewModelRuntime initializes a ModelRuntime, running optional local Pi and Codex
// discovery and surfacing non-fatal discovery problems as structured Diagnostics.
func NewModelRuntime(opts ModelRuntimeOptions) (*ModelRuntime, []Diagnostic) {
	envLookup := opts.EnvLookup
	if envLookup == nil {
		envLookup = os.Getenv
	}
	var retryCopy *model.RetryPolicy
	if opts.DefaultRetryPolicy != nil {
		cp := *opts.DefaultRetryPolicy
		retryCopy = &cp
	}

	rt := &ModelRuntime{
		disableEnv:        opts.DisableEnvDiscovery,
		envLookup:         envLookup,
		defaultRetry:      retryCopy,
		httpClient:        opts.HTTPClient,
		streamIdleTimeout: opts.StreamIdleTimeout,
		firstByteTimeout:  opts.FirstByteTimeout,
		middlewares:       slices.Clone(opts.Middlewares),
		specs:             make(map[string]ModelSpec),
		runtimeKeys:       make(map[string]string),
		factories:         make(map[string]ClientFactory),
	}

	if opts.DisableLocalDiscovery {
		return rt, nil
	}

	homeDir := strings.TrimSpace(opts.HomeDir)
	if homeDir == "" {
		var err error
		homeDir, err = os.UserHomeDir()
		if err != nil {
			return rt, []Diagnostic{{
				Severity: SeverityWarning,
				Source:   "local-discovery",
				Message:  fmt.Sprintf("failed to determine user home directory: %v", err),
				Err:      err,
			}}
		}
	}

	var diags []Diagnostic
	piSpecs, defaultModel, piDiags, piErr := discoverPiModelsWithDiagnostics(homeDir)
	diags = append(diags, piDiags...)
	if piErr != nil {
		diags = append(diags, Diagnostic{
			Severity: SeverityWarning,
			Source:   sourcePiModels,
			Message:  fmt.Sprintf("failed to discover pi models: %v", piErr),
			Err:      piErr,
		})
	} else {
		rt.defaultPiModel = defaultModel
		for _, spec := range piSpecs {
			rt.upsertLocked(spec)
		}
	}

	codexSpec, codexErr := DiscoverCodexConfig(homeDir)
	if codexErr != nil {
		diags = append(diags, Diagnostic{
			Severity: SeverityWarning,
			Source:   sourceCodex,
			Message:  fmt.Sprintf("failed to discover codex config: %v", codexErr),
			Err:      codexErr,
		})
	} else if codexSpec != nil {
		cp := cloneModelSpec(*codexSpec)
		rt.codexSpec = &cp
		rt.upsertLocked(cp)
	}

	return rt, diags
}

// SetFirstByteTimeout updates the maximum time to wait for the first model
// stream event on clients built by this runtime.
func (r *ModelRuntime) SetFirstByteTimeout(timeout time.Duration) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.firstByteTimeout = timeout
	r.mu.Unlock()
}

// NewInMemoryModelRuntime creates an isolated ModelRuntime with local and environment
// discovery disabled and the given specs pre-registered.
func NewInMemoryModelRuntime(specs ...ModelSpec) *ModelRuntime {
	rt, _ := NewModelRuntime(ModelRuntimeOptions{
		DisableLocalDiscovery: true,
		DisableEnvDiscovery:   true,
	})
	for _, spec := range specs {
		normalized := normalizeRegisteredSpec(spec)
		if normalized.ID == "" {
			continue
		}
		rt.upsertLocked(normalized)
		if normalized.Source == sourceCodex || strings.EqualFold(normalized.Provider, providerCodex) {
			if rt.codexSpec == nil {
				cp := cloneModelSpec(normalized)
				rt.codexSpec = &cp
			}
		}
	}
	return rt
}

// Register validates and registers (or updates) a ModelSpec in the runtime catalog.
func (r *ModelRuntime) Register(spec ModelSpec) error {
	if r == nil {
		return errors.New("hyperion/sdk: model runtime is nil")
	}
	normalized := normalizeRegisteredSpec(spec)
	if normalized.ID == "" {
		return errors.New("hyperion/sdk: model spec id must not be empty")
	}
	if normalized.API == "" {
		return fmt.Errorf("%w: model %q has empty api", ErrProviderInvalid, normalized.ID)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.isSupportedAPILocked(normalized.API) {
		return fmt.Errorf("%w: %q", ErrProviderInvalid, normalized.API)
	}
	r.upsertLocked(normalized)
	if normalized.Source == sourceCodex || strings.EqualFold(normalized.Provider, providerCodex) {
		if r.codexSpec == nil {
			cp := cloneModelSpec(normalized)
			r.codexSpec = &cp
		}
	}
	return nil
}

// SetRuntimeAPIKey stores a runtime credential override for provider (cleared when apiKey is blank).
func (r *ModelRuntime) SetRuntimeAPIKey(provider, apiKey string) {
	if r == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(provider))
	if key == "" {
		return
	}
	trimmed := strings.TrimSpace(apiKey)

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.runtimeKeys == nil {
		r.runtimeKeys = make(map[string]string)
	}
	if trimmed == "" {
		delete(r.runtimeKeys, key)
		return
	}
	r.runtimeKeys[key] = trimmed
}

// SetClientFactory registers a custom ClientFactory for the given transport API name.
// Passing a nil fn removes the custom factory.
func (r *ModelRuntime) SetClientFactory(api string, fn ClientFactory) {
	if r == nil {
		return
	}
	key := normalizeAPIAlias(api)
	if key == "" {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.factories == nil {
		r.factories = make(map[string]ClientFactory)
	}
	if fn == nil {
		delete(r.factories, key)
		return
	}
	r.factories[key] = fn
}

// List returns a deterministic, sorted, credential-scrubbed snapshot of all catalog models.
func (r *ModelRuntime) List() []ModelSpec {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	out := make([]ModelSpec, 0, len(r.order))
	for _, id := range r.order {
		if spec, ok := r.specs[id]; ok {
			out = append(out, scrubModelSpec(spec))
		}
	}
	r.mu.RUnlock()

	slices.SortFunc(out, func(a, b ModelSpec) int {
		if c := cmp.Compare(a.ID, b.ID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Provider, b.Provider); c != 0 {
			return c
		}
		return cmp.Compare(a.Source, b.Source)
	})
	return out
}

// Find resolves query against the catalog by exact ID, then unique wire/raw model ID,
// then unique "/<query>" suffix, returning a credential-scrubbed copy.
func (r *ModelRuntime) Find(query string) (ModelSpec, error) {
	if r == nil {
		return ModelSpec{}, ErrModelNotFound
	}
	r.mu.RLock()
	spec, err := r.findLocked(query)
	r.mu.RUnlock()
	if err != nil {
		return ModelSpec{}, err
	}
	return scrubModelSpec(spec), nil
}

// Resolve applies provider, model, local catalog, ModelHint fallback, and credential
// precedence to produce a concrete ResolvedModel ready for BuildClient.
func (r *ModelRuntime) Resolve(req ModelResolveRequest) (ResolvedModel, error) {
	if r == nil {
		return ResolvedModel{}, errors.New("hyperion/sdk: model runtime is nil")
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	rawProvider := strings.ToLower(strings.TrimSpace(req.Provider))
	providerSet := rawProvider != ""
	modelQuery := strings.TrimSpace(req.Model)
	if modelQuery == "" {
		modelQuery = strings.TrimSpace(r.lookupEnv("HYPERION_MODEL"))
	}
	modelSet := modelQuery != ""
	apiKey := strings.TrimSpace(req.APIKey)
	apiKeySet := req.APIKeySet || apiKey != ""
	baseURL := strings.TrimSpace(req.BaseURL)
	baseURLSet := req.BaseURLSet || baseURL != ""
	modelHint := strings.TrimSpace(req.ModelHint)

	// 1. Explicit -provider codex path.
	if rawProvider == providerCodex {
		return r.resolveCodexLocked(req, modelQuery, modelSet, baseURL, baseURLSet, apiKey, apiKeySet)
	}

	// 2. Explicit model query lookup against catalog when not forced to a direct provider+credential.
	if modelSet && !(providerSet && (apiKeySet || r.explicitProviderKeyLocked(rawProvider) != "")) {
		spec, err := r.findLocked(modelQuery)
		if err == nil {
			return r.applyCatalogSpecLocked(spec, rawProvider, providerSet, baseURL, baseURLSet, apiKey, apiKeySet, req.Headers, "")
		}
		if !errors.Is(err, ErrModelNotFound) {
			return ResolvedModel{}, err
		}
	}

	// 3. Resumed session ModelHint lookup before falling back to standard defaults.
	var hintFallbackReason string
	if !modelSet && !providerSet && !apiKeySet && modelHint != "" {
		spec, err := r.findLocked(modelHint)
		if err == nil {
			return r.applyCatalogSpecLocked(spec, "", false, baseURL, baseURLSet, "", false, req.Headers, "")
		}
		if errors.Is(err, ErrModelAmbiguous) {
			hintFallbackReason = "is ambiguous"
		} else {
			hintFallbackReason = "is unavailable"
		}
	}

	// 4. Zero-flag auto-selection from local catalog when no explicit provider/model/auth is set.
	if !providerSet && !modelSet && !apiKeySet && !baseURLSet && !r.hasDefaultProviderKeyLocked() {
		if spec, ok := r.pickDefaultCatalogLocked(); ok {
			res, err := r.applyCatalogSpecLocked(spec, "", false, "", false, "", false, req.Headers, "")
			if err != nil {
				return ResolvedModel{}, err
			}
			res.FallbackMessage = formatModelFallback(modelHint, hintFallbackReason, res)
			return res, nil
		}
	}

	// 5. Direct provider / env / keyless OpenAI-compatible resolution.
	res, err := r.resolveDirectLocked(req, rawProvider, providerSet, modelQuery, modelSet, baseURL, baseURLSet, apiKey, apiKeySet)
	if err != nil {
		return ResolvedModel{}, err
	}
	res.FallbackMessage = formatModelFallback(modelHint, hintFallbackReason, res)
	return res, nil
}

// BuildClient instantiates a provider model.Client from resolved and wraps it with
// retry middleware and any configured ModelRuntimeOptions.Middlewares.
func (r *ModelRuntime) BuildClient(resolved ResolvedModel) (model.Client, error) {
	if r == nil {
		return nil, errors.New("hyperion/sdk: model runtime is nil")
	}

	r.mu.RLock()
	factory := r.lookupFactoryLocked(resolved.Provider, resolved.Spec.API)
	httpClient := r.httpClient
	idleTimeout := r.streamIdleTimeout
	firstByteTimeout := r.firstByteTimeout
	retryPolicy := model.RetryPolicy{}
	if r.defaultRetry != nil {
		retryPolicy = *r.defaultRetry
	}
	middlewares := slices.Clone(r.middlewares)
	r.mu.RUnlock()

	var (
		base model.Client
		err  error
	)
	if factory != nil {
		factoryInput := resolved
		factoryInput.Spec = cloneModelSpec(resolved.Spec)
		factoryInput.Headers = cloneHeaders(resolved.Headers)
		base, err = factory(factoryInput)
		if err != nil {
			return nil, err
		}
		if base == nil {
			return nil, fmt.Errorf("%w: client factory for %q returned nil client", ErrProviderInvalid, resolved.Provider)
		}
	} else {
		headers := cloneHeaders(resolved.Headers)
		switch normalizeAPIAlias(resolved.Provider) {
		case APIAnthropic:
			base = &model.AnthropicClient{
				APIKey:            resolved.APIKey,
				BaseURL:           resolved.BaseURL,
				Headers:           headers,
				HTTPClient:        httpClient,
				StreamIdleTimeout: idleTimeout,
				FirstByteTimeout:  firstByteTimeout,
			}
		case APIOpenAI:
			base = &model.OpenAIClient{
				APIKey:            resolved.APIKey,
				BaseURL:           resolved.BaseURL,
				Headers:           headers,
				HTTPClient:        httpClient,
				StreamIdleTimeout: idleTimeout,
				FirstByteTimeout:  firstByteTimeout,
			}
		case APIOpenAIResponses:
			base = &model.OpenAIResponsesClient{
				APIKey:            resolved.APIKey,
				BaseURL:           resolved.BaseURL,
				Headers:           headers,
				HTTPClient:        httpClient,
				StreamIdleTimeout: idleTimeout,
				FirstByteTimeout:  firstByteTimeout,
			}
		default:
			return nil, fmt.Errorf("%w: %q", ErrProviderInvalid, resolved.Provider)
		}
	}

	chain := make([]model.Middleware, 0, len(middlewares)+1)
	chain = append(chain, model.WithRetry(retryPolicy))
	chain = append(chain, middlewares...)
	return model.WrapClient(base, chain...), nil
}

func (r *ModelRuntime) resolveCodexLocked(
	req ModelResolveRequest,
	modelQuery string,
	modelSet bool,
	baseURL string,
	baseURLSet bool,
	apiKey string,
	apiKeySet bool,
) (ResolvedModel, error) {
	if r.codexSpec == nil {
		effKey := apiKey
		if !apiKeySet {
			effKey = r.runtimeKeyForLocked(providerCodex, APIOpenAIResponses)
		}
		if effKey == "" {
			return ResolvedModel{}, fmt.Errorf("%w: codex config not found (~/.codex/auth.json or ~/.codex/config.toml)", ErrAuthRequired)
		}
		effBaseURL := baseURL
		if !baseURLSet && effBaseURL == "" {
			effBaseURL = r.envBaseURL(APIOpenAIResponses)
		}
		effModel := resolveDefaultModelName(APIOpenAIResponses, modelQuery)
		return ResolvedModel{
			Spec: ModelSpec{
				ID:           effModel,
				RequestModel: effModel,
				Provider:     providerCodex,
				API:          APIOpenAIResponses,
				BaseURL:      effBaseURL,
				Source:       sourceCodex,
			},
			Provider:     APIOpenAIResponses,
			DisplayModel: effModel,
			RequestModel: effModel,
			BaseURL:      effBaseURL,
			APIKey:       effKey,
			Headers:      cloneHeaders(req.Headers),
		}, nil
	}

	spec := *r.codexSpec
	effBaseURL := spec.BaseURL
	if baseURLSet {
		effBaseURL = baseURL
	}
	effKey := spec.APIKey
	if apiKeySet {
		effKey = apiKey
	} else if rtKey := r.runtimeKeyForLocked(providerCodex, APIOpenAIResponses); rtKey != "" {
		effKey = rtKey
	}

	displayModel := spec.ID
	requestModel := spec.WireModelID()
	if modelSet {
		displayModel = modelQuery
		requestModel = modelQuery
	}

	resolved := ResolvedModel{
		Spec:         scrubModelSpec(spec),
		Provider:     APIOpenAIResponses,
		DisplayModel: displayModel,
		RequestModel: requestModel,
		BaseURL:      effBaseURL,
		APIKey:       effKey,
		Headers:      mergeHeaders(spec.Headers, req.Headers),
	}
	if err := r.validateAuthLocked(resolved, baseURLSet); err != nil {
		return ResolvedModel{}, err
	}
	return resolved, nil
}

func (r *ModelRuntime) resolveDirectLocked(
	req ModelResolveRequest,
	rawProvider string,
	providerSet bool,
	modelQuery string,
	modelSet bool,
	baseURL string,
	baseURLSet bool,
	apiKey string,
	apiKeySet bool,
) (ResolvedModel, error) {
	provider, err := r.resolveProviderLocked(rawProvider, providerSet, modelQuery, modelSet)
	if err != nil {
		return ResolvedModel{}, err
	}

	effKey := apiKey
	if !apiKeySet {
		effKey = r.explicitProviderKeyLocked(provider)
	}
	effBaseURL := baseURL
	if !baseURLSet && effBaseURL == "" {
		effBaseURL = r.envBaseURL(provider)
	}
	effModel := resolveDefaultModelName(provider, modelQuery)

	resolved := ResolvedModel{
		Spec: ModelSpec{
			ID:           effModel,
			RequestModel: effModel,
			Provider:     provider,
			API:          provider,
			BaseURL:      effBaseURL,
		},
		Provider:     provider,
		DisplayModel: effModel,
		RequestModel: effModel,
		BaseURL:      effBaseURL,
		APIKey:       effKey,
		Headers:      cloneHeaders(req.Headers),
	}
	if err := r.validateAuthLocked(resolved, baseURLSet); err != nil {
		return ResolvedModel{}, err
	}
	return resolved, nil
}

func (r *ModelRuntime) applyCatalogSpecLocked(
	spec ModelSpec,
	rawProvider string,
	providerSet bool,
	baseURL string,
	baseURLSet bool,
	apiKey string,
	apiKeySet bool,
	extraHeaders map[string]string,
	fallbackMsg string,
) (ResolvedModel, error) {
	targetAPI := spec.API
	if providerSet && rawProvider != "" {
		targetAPI = rawProvider
	}
	provider := normalizeAPIAlias(targetAPI)
	if provider == "" || !r.isSupportedAPILocked(provider) {
		return ResolvedModel{}, fmt.Errorf("%w: %q", ErrProviderInvalid, targetAPI)
	}

	effBaseURL := spec.BaseURL
	if baseURLSet {
		effBaseURL = baseURL
	}

	effKey := spec.APIKey
	if apiKeySet {
		effKey = apiKey
	} else if rtKey := r.runtimeKeyForLocked(spec.Provider, provider); rtKey != "" {
		effKey = rtKey
	} else if effKey == "" && effBaseURL == "" {
		// Only fall back to provider env credentials when no custom base URL is set,
		// preventing leakage of official API keys to keyless local endpoints.
		effKey = r.envAPIKey(provider)
	}

	resolved := ResolvedModel{
		Spec:            scrubModelSpec(spec),
		Provider:        provider,
		DisplayModel:    spec.ID,
		RequestModel:    spec.WireModelID(),
		BaseURL:         effBaseURL,
		APIKey:          effKey,
		Headers:         mergeHeaders(spec.Headers, extraHeaders),
		FallbackMessage: fallbackMsg,
	}
	if err := r.validateAuthLocked(resolved, baseURLSet); err != nil {
		return ResolvedModel{}, err
	}
	return resolved, nil
}

func (r *ModelRuntime) resolveProviderLocked(rawProvider string, providerSet bool, modelQuery string, modelSet bool) (string, error) {
	if !providerSet {
		if r.explicitProviderKeyLocked(APIAnthropic) != "" {
			return APIAnthropic, nil
		}
		if r.explicitProviderKeyLocked(APIOpenAI) != "" {
			return APIOpenAI, nil
		}
		if modelSet && len(r.order) > 0 {
			return "", fmt.Errorf("%w: %q", ErrModelNotFound, modelQuery)
		}
		return "", fmt.Errorf("%w: cannot auto-detect provider (set ANTHROPIC_API_KEY or OPENAI_API_KEY, configure local models, or specify provider)", ErrAuthRequired)
	}

	normalized := normalizeAPIAlias(rawProvider)
	if r.isSupportedAPILocked(normalized) {
		return normalized, nil
	}
	return "", fmt.Errorf("%w: %q (must be anthropic, openai, openai-responses, or codex)", ErrProviderInvalid, rawProvider)
}

func (r *ModelRuntime) validateAuthLocked(resolved ResolvedModel, baseURLSet bool) error {
	if r.lookupFactoryLocked(resolved.Provider, resolved.Spec.API) != nil {
		return nil
	}
	if resolved.Provider == APIAnthropic && strings.TrimSpace(resolved.APIKey) == "" {
		return fmt.Errorf("%w: anthropic requires an API key (ANTHROPIC_API_KEY or explicit APIKey)", ErrAuthRequired)
	}
	// Allow keyless OpenAI-compatible local servers (e.g. Ollama) when BaseURL is provided.
	if resolved.Provider != APIAnthropic && strings.TrimSpace(resolved.APIKey) == "" && !baseURLSet && strings.TrimSpace(resolved.BaseURL) == "" {
		return fmt.Errorf("%w: openai requires an API key (OPENAI_API_KEY or explicit APIKey) unless BaseURL is provided", ErrAuthRequired)
	}
	return nil
}

func (r *ModelRuntime) pickDefaultCatalogLocked() (ModelSpec, bool) {
	primary := r.primaryCatalogSpecsLocked()
	if spec, ok := PickDefaultLocalModel(primary, r.defaultPiModel); ok {
		return spec, true
	}
	if r.codexSpec != nil {
		return cloneModelSpec(*r.codexSpec), true
	}
	return ModelSpec{}, false
}

func (r *ModelRuntime) primaryCatalogSpecsLocked() []ModelSpec {
	out := make([]ModelSpec, 0, len(r.order))
	for _, id := range r.order {
		spec, ok := r.specs[id]
		if !ok || spec.Source == sourceCodex {
			continue
		}
		out = append(out, spec)
	}
	return out
}

func (r *ModelRuntime) allSpecsLocked() []ModelSpec {
	out := make([]ModelSpec, 0, len(r.order))
	for _, id := range r.order {
		if spec, ok := r.specs[id]; ok {
			out = append(out, spec)
		}
	}
	return out
}

func (r *ModelRuntime) findLocked(query string) (ModelSpec, error) {
	return findModelSpec(r.allSpecsLocked(), query)
}

func (r *ModelRuntime) upsertLocked(spec ModelSpec) {
	if _, exists := r.specs[spec.ID]; !exists {
		r.order = append(r.order, spec.ID)
	}
	r.specs[spec.ID] = cloneModelSpec(spec)
}

func (r *ModelRuntime) explicitProviderKeyLocked(provider string) string {
	normalized := normalizeAPIAlias(provider)
	if rtKey := r.runtimeKeyForLocked(provider, normalized); rtKey != "" {
		return rtKey
	}
	return r.envAPIKey(normalized)
}

func (r *ModelRuntime) hasDefaultProviderKeyLocked() bool {
	return r.explicitProviderKeyLocked(APIAnthropic) != "" ||
		r.explicitProviderKeyLocked(APIOpenAI) != ""
}

func (r *ModelRuntime) runtimeKeyForLocked(names ...string) string {
	for _, raw := range names {
		k := strings.ToLower(strings.TrimSpace(raw))
		if k == "" {
			continue
		}
		if v := r.runtimeKeys[k]; v != "" {
			return v
		}
		if norm := normalizeAPIAlias(k); norm != k && norm != "" {
			if v := r.runtimeKeys[norm]; v != "" {
				return v
			}
		}
	}
	return ""
}

func (r *ModelRuntime) lookupEnv(key string) string {
	if r.disableEnv || r.envLookup == nil {
		return ""
	}
	return r.envLookup(key)
}

func (r *ModelRuntime) envAPIKey(provider string) string {
	if normalizeAPIAlias(provider) == APIAnthropic {
		return strings.TrimSpace(r.lookupEnv("ANTHROPIC_API_KEY"))
	}
	return strings.TrimSpace(r.lookupEnv("OPENAI_API_KEY"))
}

func (r *ModelRuntime) envBaseURL(provider string) string {
	if normalizeAPIAlias(provider) == APIAnthropic {
		return strings.TrimSpace(r.lookupEnv("ANTHROPIC_BASE_URL"))
	}
	return strings.TrimSpace(r.lookupEnv("OPENAI_BASE_URL"))
}

func (r *ModelRuntime) isSupportedAPILocked(api string) bool {
	norm := normalizeAPIAlias(api)
	if isBuiltinAPI(norm) {
		return true
	}
	return r.lookupFactoryLocked(norm, api) != nil
}

func (r *ModelRuntime) lookupFactoryLocked(keys ...string) ClientFactory {
	for _, raw := range keys {
		k := normalizeAPIAlias(raw)
		if k == "" {
			continue
		}
		if fn, ok := r.factories[k]; ok && fn != nil {
			return fn
		}
	}
	return nil
}

// findModelSpec matches query by exact ID first, then unique WireModelID,
// then unique "/<query>" suffix on ID.
func findModelSpec(specs []ModelSpec, query string) (ModelSpec, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return ModelSpec{}, ErrModelNotFound
	}
	for _, s := range specs {
		if s.ID == q {
			return s, nil
		}
	}

	var wireMatches []ModelSpec
	for _, s := range specs {
		if s.WireModelID() == q {
			wireMatches = append(wireMatches, s)
		}
	}
	if len(wireMatches) == 1 {
		return wireMatches[0], nil
	}
	if len(wireMatches) > 1 {
		return ModelSpec{}, ambiguousModelError(q, wireMatches)
	}

	var suffixMatches []ModelSpec
	suffix := "/" + q
	for _, s := range specs {
		if strings.HasSuffix(s.ID, suffix) {
			suffixMatches = append(suffixMatches, s)
		}
	}
	switch len(suffixMatches) {
	case 0:
		return ModelSpec{}, fmt.Errorf("%w: %q", ErrModelNotFound, q)
	case 1:
		return suffixMatches[0], nil
	default:
		return ModelSpec{}, ambiguousModelError(q, suffixMatches)
	}
}

func ambiguousModelError(query string, matches []ModelSpec) error {
	ids := make([]string, len(matches))
	for i, m := range matches {
		ids[i] = m.ID
	}
	return fmt.Errorf("%w: %q matches %s", ErrModelAmbiguous, query, strings.Join(ids, ", "))
}

func formatModelFallback(hint, reason string, resolved ResolvedModel) string {
	if hint == "" || reason == "" {
		return ""
	}
	if strings.EqualFold(resolved.DisplayModel, hint) || strings.EqualFold(resolved.RequestModel, hint) {
		return ""
	}
	return fmt.Sprintf("saved model %q %s; fell back to %s", hint, reason, resolved.DisplayModel)
}

func normalizeRegisteredSpec(spec ModelSpec) ModelSpec {
	spec.ID = strings.TrimSpace(spec.ID)
	spec.RequestModel = strings.TrimSpace(spec.RequestModel)
	spec.Provider = strings.TrimSpace(spec.Provider)
	spec.DisplayName = strings.TrimSpace(spec.DisplayName)
	spec.API = strings.TrimSpace(spec.API)
	spec.BaseURL = strings.TrimSpace(spec.BaseURL)
	spec.APIKey = strings.TrimSpace(spec.APIKey)
	spec.Source = strings.TrimSpace(spec.Source)
	spec.DefaultThinking = strings.TrimSpace(spec.DefaultThinking)
	if spec.Provider == "" && spec.ID != "" {
		if prefix, _, ok := strings.Cut(spec.ID, "/"); ok && prefix != "" {
			spec.Provider = prefix
		} else {
			spec.Provider = normalizeAPIAlias(spec.API)
		}
	}
	return cloneModelSpec(spec)
}

func normalizeAPIAlias(api string) string {
	switch p := strings.ToLower(strings.TrimSpace(api)); p {
	case APIAnthropic, apiAnthropicMessages:
		return APIAnthropic
	case APIOpenAI, apiOpenAICompletions:
		return APIOpenAI
	case APIOpenAIResponses:
		return APIOpenAIResponses
	default:
		return p
	}
}

func isBuiltinAPI(normalizedAPI string) bool {
	switch normalizedAPI {
	case APIAnthropic, APIOpenAI, APIOpenAIResponses:
		return true
	default:
		return false
	}
}

func resolveDefaultModelName(provider, raw string) string {
	if trimmed := strings.TrimSpace(raw); trimmed != "" {
		return trimmed
	}
	if normalizeAPIAlias(provider) == APIAnthropic {
		return defaultAnthropicModel
	}
	return defaultOpenAIModel
}

func cloneModelSpec(spec ModelSpec) ModelSpec {
	spec.Headers = cloneHeaders(spec.Headers)
	if spec.ThinkingLevels != nil {
		spec.ThinkingLevels = slices.Clone(spec.ThinkingLevels)
	}
	return spec
}

func scrubModelSpec(spec ModelSpec) ModelSpec {
	cloned := cloneModelSpec(spec)
	cloned.APIKey = ""
	cloned.Headers = nil
	return cloned
}
