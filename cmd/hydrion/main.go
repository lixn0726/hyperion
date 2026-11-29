// Command hydrion runs an interactive or single-shot CLI for the code-first
// agent harness backed by a local Bun TypeScript sandbox.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"hydrion"
	"hydrion/internal/scrub"
	"hydrion/model"
)

const (
	providerAnthropic         = "anthropic"
	providerAnthropicMessages = "anthropic-messages"
	providerOpenAI            = "openai"
	providerOpenAICompletions = "openai-completions"
	providerOpenAIResponses   = "openai-responses"
	providerCodex             = "codex"
	defaultAnthropicModel     = "claude-sonnet-4-5"
	defaultOpenAIModel        = "gpt-4o"
	defaultMaxSteps           = 20
	maxScannerTokenBytes      = 1024 * 1024
	defaultMCPConnectTimeout  = 15 * time.Second
)

type repeatableArgs []string

func (s *repeatableArgs) String() string { return strings.Join(*s, ", ") }

func (s *repeatableArgs) Set(val string) error {
	*s = append(*s, val)
	return nil
}

type options struct {
	provider, model, requestModel, reasoningEffort string
	baseURL, apiKey, cwd, traceDir, baseTraceDir   string
	prompt, inspect, replay, mcpConfig, resume     string
	resumeSessionID                                string
	headers                                        map[string]string
	mcpSpecs                                       repeatableArgs
	extraArgs                                      []string
	maxSteps                                       int
	providerSet, modelSet, baseURLSet, apiKeySet   bool
	cwdSet, traceDirSet, readOnlySet               bool
	listModels, listSessions, allSessions          bool
	dumpLLMRequests, inspectFull, readOnly         bool
	autoApprove, workspaceCaps, noWorkspaceCaps    bool
	continueLast                                   bool
}

func (o options) effectiveModel() string {
	return cmp.Or(strings.TrimSpace(o.requestModel), o.model)
}

func (o options) sessionScopeWorkDir() string {
	if o.allSessions || (o.traceDirSet && !o.cwdSet) {
		return ""
	}
	return strings.TrimSpace(o.cwd)
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", scrub.ScrubText(err.Error()))
		os.Exit(1)
	}
}

func run(args []string) error {
	opts, err := parseOptions(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if done, cmdErr := runStandaloneQueryCommand(opts); done {
		return cmdErr
	}
	return runAgentSession(opts)
}

func runStandaloneQueryCommand(opts options) (bool, error) {
	if strings.TrimSpace(opts.replay) != "" {
		return true, runReplayCommand(os.Stdout, opts)
	}
	if strings.TrimSpace(opts.inspect) != "" {
		loc, err := hydrion.FindTraceLocation(opts.baseTraceDir, opts.sessionScopeWorkDir(), opts.inspect)
		if err != nil {
			return true, err
		}
		return true, printSessionInspection(os.Stdout, loc.TraceRoot, loc.SessionID, opts.inspectFull)
	}
	if opts.listModels {
		homeDir, _ := os.UserHomeDir()
		return true, printLocalModels(os.Stdout, homeDir)
	}
	if opts.listSessions {
		return true, printSavedSessionsWithScope(os.Stdout, opts.baseTraceDir, opts.sessionScopeWorkDir(), opts.allSessions)
	}
	return false, nil
}

func loadMCPServerConfigs(mcpConfig string, mcpSpecs []string) ([]hydrion.MCPServerConfig, error) {
	var configs []hydrion.MCPServerConfig
	if path := strings.TrimSpace(mcpConfig); path != "" {
		fileConfigs, err := hydrion.LoadMCPConfigFile(path)
		if err != nil {
			return nil, err
		}
		configs = append(configs, fileConfigs...)
	}
	for _, spec := range mcpSpecs {
		cfg, err := hydrion.ParseMCPFlagSpec(spec)
		if err != nil {
			return nil, err
		}
		configs = append(configs, cfg)
	}
	return configs, nil
}

func connectMCPClients(configs []hydrion.MCPServerConfig) ([]*hydrion.MCPClient, error) {
	clients := make([]*hydrion.MCPClient, 0, len(configs))
	for _, cfg := range configs {
		ctx, cancel := context.WithTimeout(context.Background(), defaultMCPConnectTimeout)
		c, err := hydrion.ConnectMCPStdio(ctx, cfg)
		cancel()
		if err != nil {
			closeMCPClients(clients)
			return nil, err
		}
		clients = append(clients, c)
	}
	return clients, nil
}

func closeMCPClients(clients []*hydrion.MCPClient) {
	for _, c := range clients {
		if c != nil {
			_ = c.Close()
		}
	}
}

func collectCapabilities(opts options, mcpClients []*hydrion.MCPClient) []hydrion.Capability {
	var caps []hydrion.Capability
	if opts.workspaceCaps && !opts.noWorkspaceCaps {
		for _, capDef := range hydrion.WorkspaceCapabilities(opts.cwd) {
			if opts.readOnly && capDef.Risk != hydrion.RiskReadOnly {
				continue
			}
			caps = append(caps, capDef)
		}
	}
	for _, c := range mcpClients {
		if c != nil {
			caps = append(caps, c.Capabilities()...)
		}
	}
	return caps
}

func parseOptions(args []string) (options, error) {
	fs := flag.NewFlagSet("hydrion", flag.ContinueOnError)
	var opts options

	fs.StringVar(&opts.provider, "provider", "", "Model provider: anthropic, openai, openai-responses, or codex (auto-detected if omitted)")
	fs.StringVar(&opts.model, "model", os.Getenv("HYDRION_MODEL"), "Model name (defaults to HYDRION_MODEL, local models, or provider default)")
	fs.StringVar(&opts.reasoningEffort, "reasoning-effort", "", "Optional reasoning effort level (e.g. low, medium, high, xhigh)")
	fs.StringVar(&opts.baseURL, "base-url", "", "Override provider base URL (defaults to ANTHROPIC_BASE_URL or OPENAI_BASE_URL)")
	fs.StringVar(&opts.apiKey, "api-key", "", "Override provider API key env var")
	fs.StringVar(&opts.cwd, "cwd", defaultWorkingDir(), "Working directory for sandbox execution")
	fs.StringVar(&opts.traceDir, "trace-dir", defaultTraceDir(), "Directory for session trace output")
	fs.IntVar(&opts.maxSteps, "max-steps", defaultMaxSteps, "Maximum run_code steps per turn")
	fs.StringVar(&opts.prompt, "p", "", "Run a single prompt and exit")
	fs.BoolVar(&opts.listModels, "list-models", false, "List discovered local models and exit")
	fs.BoolVar(&opts.listSessions, "list-sessions", false, "List saved sessions in -trace-dir and exit")
	fs.BoolVar(&opts.allSessions, "all", false, "Include sessions across all workspaces in -list-sessions, -continue, and -inspect latest")
	fs.BoolVar(&opts.dumpLLMRequests, "dump-llm-requests", false, "Write full per-call request payloads to llm_calls/call_NNN.json")
	fs.StringVar(&opts.inspect, "inspect", "", "Inspect a saved session by ID, unique prefix, or 'latest' and exit")
	fs.BoolVar(&opts.inspectFull, "inspect-full", false, "Expand full outbound messages[] in -inspect output")
	fs.StringVar(&opts.replay, "replay", "", "Replay saved trace step(s) in sandbox (e.g. 'latest', '<session_id>', or '<session_id>:8') and exit")
	fs.Var(&opts.mcpSpecs, "mcp", "Mount a stdio MCP server (repeatable: name=command [args...])")
	fs.StringVar(&opts.mcpConfig, "mcp-config", "", "Load stdio MCP servers from JSON config file")
	fs.BoolVar(&opts.autoApprove, "auto-approve", false, "Auto-approve mutating host capability calls")
	fs.BoolVar(&opts.readOnly, "read-only", false, "Enforce OS-level read-only sandbox and disable edit_file")
	fs.BoolVar(&opts.workspaceCaps, "workspace-caps", false, "Mount built-in host.workspace.* RPC capabilities even when local-bun has direct filesystem access")
	fs.BoolVar(&opts.noWorkspaceCaps, "no-workspace-caps", false, "Disable built-in host.workspace.* capabilities (override; skipped by default in local-bun)")
	fs.StringVar(&opts.resume, "resume", "", "Resume a saved session by ID or unique prefix")
	fs.BoolVar(&opts.continueLast, "continue", false, "Resume the latest saved session in -trace-dir")

	if err := fs.Parse(args); err != nil {
		return options{}, err
	}
	opts.extraArgs = fs.Args()
	recordExplicitSwitches(fs, &opts)
	opts.baseTraceDir = opts.traceDir

	if opts.continueLast && strings.TrimSpace(opts.resume) != "" {
		return options{}, errors.New("cannot specify both -resume and -continue")
	}
	if err := normalizeCwd(&opts); err != nil {
		return options{}, err
	}
	if opts.listModels || opts.listSessions || strings.TrimSpace(opts.inspect) != "" || strings.TrimSpace(opts.replay) != "" {
		return opts, nil
	}
	if err := resolveOptions(&opts); err != nil {
		return options{}, err
	}
	return opts, nil
}

func recordExplicitSwitches(fs *flag.FlagSet, opts *options) {
	setters := map[string]*bool{
		"provider": &opts.providerSet, "model": &opts.modelSet, "base-url": &opts.baseURLSet,
		"api-key": &opts.apiKeySet, "cwd": &opts.cwdSet, "trace-dir": &opts.traceDirSet,
		"read-only": &opts.readOnlySet,
	}
	fs.Visit(func(f *flag.Flag) {
		if dst, ok := setters[f.Name]; ok {
			*dst = true
		}
	})
}

func normalizeCwd(opts *options) error {
	raw := cmp.Or(strings.TrimSpace(opts.cwd), defaultWorkingDir())
	absCwd, err := filepath.Abs(raw)
	if err != nil {
		return fmt.Errorf("resolve cwd %q: %w", raw, err)
	}
	opts.cwd = absCwd
	return nil
}

func resolveOptions(opts *options) error {
	homeDir, _ := os.UserHomeDir()
	return resolveOptionsWithHome(opts, homeDir)
}

func resolveOptionsWithHome(opts *options, homeDir string) error {
	applyImplicitOptionOverrides(opts)
	modelHint, err := resolveResumeMeta(opts)
	if err != nil {
		return err
	}
	if err := resolveProviderAndModel(opts, homeDir, modelHint); err != nil {
		return err
	}
	if err := validateAuth(opts); err != nil {
		return err
	}
	if err := normalizeCwd(opts); err != nil {
		return err
	}
	if opts.maxSteps <= 0 {
		opts.maxSteps = defaultMaxSteps
	}
	return nil
}

func resolveResumeMeta(opts *options) (string, error) {
	resumeQuery := strings.TrimSpace(opts.resume)
	if opts.continueLast && resumeQuery != "" {
		return "", errors.New("cannot specify both -resume and -continue")
	}
	if !opts.continueLast && resumeQuery == "" {
		return "", nil
	}
	baseDir := firstNonEmpty(opts.baseTraceDir, opts.traceDir)
	if strings.TrimSpace(baseDir) == "" {
		return "", errors.New("-resume and -continue require a non-empty -trace-dir")
	}

	loc, err := hydrion.FindTraceLocation(baseDir, opts.sessionScopeWorkDir(), resumeQuery)
	if err != nil {
		return "", err
	}
	loaded, err := hydrion.LoadTrace(loc.TraceRoot, loc.SessionID)
	if err != nil {
		return "", err
	}
	opts.traceDir = loc.TraceRoot
	opts.resumeSessionID = loc.SessionID
	if !opts.cwdSet && strings.TrimSpace(loaded.Meta.WorkDir) != "" {
		opts.cwd = loaded.Meta.WorkDir
	}
	if !opts.modelSet && !opts.providerSet {
		return strings.TrimSpace(loaded.Meta.Model), nil
	}
	return "", nil
}

func applyImplicitOptionOverrides(opts *options) {
	opts.providerSet = opts.providerSet || strings.TrimSpace(opts.provider) != ""
	if strings.TrimSpace(opts.model) == "" {
		opts.model = strings.TrimSpace(os.Getenv("HYDRION_MODEL"))
	}
	opts.modelSet = opts.modelSet || strings.TrimSpace(opts.model) != ""
	opts.baseURLSet = opts.baseURLSet || strings.TrimSpace(opts.baseURL) != ""
	opts.apiKeySet = opts.apiKeySet || strings.TrimSpace(opts.apiKey) != ""
}

func resolveProviderAndModel(opts *options, homeDir, modelHint string) error {
	rawProvider := strings.ToLower(strings.TrimSpace(opts.provider))
	if rawProvider == providerCodex {
		return resolveFromCodex(opts, homeDir)
	}

	hasModelQuery := opts.modelSet || strings.TrimSpace(os.Getenv("HYDRION_MODEL")) != ""
	if hasModelQuery && !opts.apiKeySet && explicitEnvAPIKey(opts.providerSet, rawProvider) == "" {
		if matched, err := resolveModelFromPi(opts, homeDir, rawProvider); err != nil || matched {
			return err
		}
	}
	if !opts.modelSet && !opts.providerSet && !opts.apiKeySet && modelHint != "" {
		if matched, err := resolveModelHintFromLocal(opts, homeDir, modelHint); err != nil || matched {
			return err
		}
	}
	if !opts.providerSet && os.Getenv("ANTHROPIC_API_KEY") == "" && os.Getenv("OPENAI_API_KEY") == "" && !opts.apiKeySet {
		if matched, err := resolveDefaultLocalModel(opts, homeDir); err != nil || matched {
			return err
		}
	}

	provider, err := resolveProvider(opts.provider)
	if err != nil {
		return err
	}
	opts.provider = provider
	if strings.TrimSpace(opts.apiKey) == "" {
		opts.apiKey = envAPIKey(provider)
	}
	if !opts.baseURLSet && strings.TrimSpace(opts.baseURL) == "" {
		opts.baseURL = envBaseURL(provider)
	}
	opts.model = resolveModel(provider, opts.model)
	return nil
}

func resolveModelHintFromLocal(opts *options, homeDir, modelHint string) (bool, error) {
	specs, err := discoverAllLocalModels(homeDir)
	if err != nil || len(specs) == 0 {
		return false, err
	}
	spec, err := findLocalModel(specs, modelHint)
	if err != nil {
		// Fall back to standard model resolution when the traced model is unavailable or ambiguous.
		return false, nil
	}
	if err := applyLocalModelSpec(opts, spec, ""); err != nil {
		return false, err
	}
	return true, nil
}

func resolveFromCodex(opts *options, homeDir string) error {
	spec, err := discoverCodexConfig(homeDir)
	if err != nil {
		return err
	}
	if spec == nil {
		if !opts.apiKeySet {
			return errors.New("codex config not found (~/.codex/auth.json or ~/.codex/config.toml)")
		}
		opts.provider = providerOpenAIResponses
		if !opts.baseURLSet && strings.TrimSpace(opts.baseURL) == "" {
			opts.baseURL = envBaseURL(providerOpenAIResponses)
		}
		opts.model = resolveModel(providerOpenAIResponses, opts.model)
		return nil
	}

	opts.provider = spec.API
	if !opts.baseURLSet {
		opts.baseURL = spec.BaseURL
	}
	if !opts.apiKeySet {
		opts.apiKey = spec.APIKey
	}
	opts.headers = cloneHeaders(spec.Headers)
	if !opts.modelSet && strings.TrimSpace(opts.model) == "" {
		opts.model = spec.ModelID
		opts.requestModel = spec.effectiveRawModelID()
	}
	return nil
}

func resolveModelFromPi(opts *options, homeDir, explicitProvider string) (bool, error) {
	specs, _, err := discoverPiModels(homeDir)
	if err != nil || len(specs) == 0 {
		return false, err
	}
	spec, err := findLocalModel(specs, opts.model)
	if err != nil {
		if errors.Is(err, errLocalModelNotFound) {
			return false, nil
		}
		return false, err
	}
	if err := applyLocalModelSpec(opts, spec, explicitProvider); err != nil {
		return false, err
	}
	return true, nil
}

func resolveDefaultLocalModel(opts *options, homeDir string) (bool, error) {
	specs, preferred, err := discoverPiModels(homeDir)
	if err != nil {
		return false, err
	}
	if spec, ok := pickDefaultLocalGPT(specs, preferred); ok {
		if err := applyLocalModelSpec(opts, spec, ""); err != nil {
			return false, err
		}
		return true, nil
	}
	codexSpec, err := discoverCodexConfig(homeDir)
	if err != nil || codexSpec == nil {
		return false, err
	}
	if err := applyLocalModelSpec(opts, *codexSpec, ""); err != nil {
		return false, err
	}
	return true, nil
}

func applyLocalModelSpec(opts *options, spec localModelSpec, explicitProvider string) error {
	targetProvider := spec.API
	if opts.providerSet && explicitProvider != "" {
		targetProvider = explicitProvider
	}
	resolved, err := resolveProvider(targetProvider)
	if err != nil {
		return err
	}
	opts.provider = resolved
	if !opts.baseURLSet {
		opts.baseURL = spec.BaseURL
	}
	if !opts.apiKeySet {
		opts.apiKey = spec.APIKey
	}
	opts.headers = cloneHeaders(spec.Headers)
	opts.model = spec.ModelID
	opts.requestModel = spec.effectiveRawModelID()
	return nil
}

func explicitEnvAPIKey(providerSet bool, rawProvider string) string {
	if !providerSet || rawProvider == "" {
		return ""
	}
	return envAPIKey(rawProvider)
}

func resolveProvider(raw string) (string, error) {
	p := strings.ToLower(strings.TrimSpace(raw))
	if p == "" {
		if os.Getenv("ANTHROPIC_API_KEY") != "" {
			return providerAnthropic, nil
		}
		if os.Getenv("OPENAI_API_KEY") != "" {
			return providerOpenAI, nil
		}
		return "", errors.New("cannot auto-detect provider: set ANTHROPIC_API_KEY or OPENAI_API_KEY, configure local models, or pass -provider")
	}
	if isAnthropicProvider(p) || isOpenAIProvider(p) {
		return p, nil
	}
	return "", fmt.Errorf("unsupported provider %q (must be anthropic, openai, openai-responses, or codex)", raw)
}

func isAnthropicProvider(p string) bool {
	return p == providerAnthropic || p == providerAnthropicMessages
}

func isOpenAIProvider(p string) bool {
	return p == providerOpenAI || p == providerOpenAICompletions || p == providerOpenAIResponses
}

func envAPIKey(provider string) string {
	if isAnthropicProvider(provider) {
		return os.Getenv("ANTHROPIC_API_KEY")
	}
	return os.Getenv("OPENAI_API_KEY")
}

func envBaseURL(provider string) string {
	if isAnthropicProvider(provider) {
		return os.Getenv("ANTHROPIC_BASE_URL")
	}
	return os.Getenv("OPENAI_BASE_URL")
}

func validateAuth(opts *options) error {
	if isAnthropicProvider(opts.provider) && strings.TrimSpace(opts.apiKey) == "" {
		return errors.New("anthropic requires an API key (-api-key or ANTHROPIC_API_KEY)")
	}
	// Allow empty API key for OpenAI-compatible local servers (e.g. Ollama) when -base-url is set.
	if !isAnthropicProvider(opts.provider) && strings.TrimSpace(opts.apiKey) == "" && !opts.baseURLSet && strings.TrimSpace(opts.baseURL) == "" {
		return errors.New("openai requires an API key (-api-key or OPENAI_API_KEY) unless -base-url is provided")
	}
	return nil
}

func resolveModel(provider, raw string) string {
	if trimmed := strings.TrimSpace(raw); trimmed != "" {
		return trimmed
	}
	if isAnthropicProvider(provider) {
		return defaultAnthropicModel
	}
	return defaultOpenAIModel
}

func defaultWorkingDir() string {
	if wd, err := os.Getwd(); err == nil {
		return wd
	}
	return "."
}

func defaultTraceDir() string {
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".hydrion", "traces")
	}
	return ""
}

func buildClient(opts options) (model.Client, error) {
	headers := cloneHeaders(opts.headers)
	var base model.Client
	switch opts.provider {
	case providerAnthropic, providerAnthropicMessages:
		base = &model.AnthropicClient{APIKey: opts.apiKey, BaseURL: opts.baseURL, Headers: headers}
	case providerOpenAI, providerOpenAICompletions:
		base = &model.OpenAIClient{APIKey: opts.apiKey, BaseURL: opts.baseURL, Headers: headers}
	case providerOpenAIResponses:
		base = &model.OpenAIResponsesClient{APIKey: opts.apiKey, BaseURL: opts.baseURL, Headers: headers}
	default:
		return nil, fmt.Errorf("unsupported provider %q", opts.provider)
	}
	return model.WrapClient(base, model.WithRetry(model.RetryPolicy{})), nil
}
