package sdk

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"hyperion"
	"hyperion/model"
)

// Option configures SDK service, session, and runtime construction.
type Option func(*Options)

// SandboxFactory builds a fresh Sandbox for each created, resumed, or forked session.
type SandboxFactory func(readOnly bool) (hyperion.Sandbox, error)

// Options holds the complete configuration surface for CreateServices, CreateSession,
// Open, and NewRuntime. Zero values select safe defaults.
type Options struct {
	WorkDir, HomeDir, TraceDir        string
	BunBin                            string
	TraceDirExplicit, WorkDirExplicit bool
	Provider, Model, ReasoningEffort  string
	BaseURL, APIKey                   string
	Headers                           map[string]string
	MaxSteps, MaxTokens               int
	FirstByteTimeout                  time.Duration
	ReadOnly                          bool
	SafetyMode                        hyperion.SafetyMode
	SandboxRuntime                    hyperion.SandboxRuntime
	OSSandbox                         hyperion.OSSandboxConfig
	SynthesizeOnMaxSteps              *bool // Defaults to true in SDK (override false for strict ErrMaxStepsReached)
	DumpLLMRequests                   bool
	WorkspaceCaps                     bool // Opt-in host.workspace.* RPCs (false by default for local-bun)
	RequireApprovalForEdits           bool // Mount HostBridge even with 0 caps so edit_file uses Approver
	DisableLocalDiscovery             bool
	DisableEnvDiscovery               bool
	DisableMCP                        bool

	// Session persistence mode:
	SessionMode   SessionMode // "" (default Create), SessionModeInMemory, SessionModeCreate, SessionModeResume
	SessionQuery  string      // Session ID, unique prefix, or "latest" (for Resume / Continue)
	AllWorkspaces bool        // Include all workspaces when resolving SessionQuery

	// Explicit DI overrides:
	ModelClient                model.Client
	ModelRuntime               *ModelRuntime
	SessionManager             *SessionManager
	SettingsStore              SettingsStore
	ResourceLoader             ResourceLoader
	Sandbox                    hyperion.Sandbox
	SandboxFactory             SandboxFactory
	Approver                   hyperion.Approver
	RetryPolicy                *model.RetryPolicy
	ContextPolicy              hyperion.ContextPolicy
	Capabilities               []hyperion.Capability
	MCPConfigs                 []hyperion.MCPServerConfig
	MCPConfigFile              string
	MCPFlagSpecs               []string
	MCPConnectTimeout          time.Duration // Default 15s
	SystemPromptPrefixOverride string
	AppendPrompt               []string
	AppendSessionEnv           []string
	Skills                     []SkillDoc
	Extensions                 []hyperion.Extension
	EventSinks                 []func(hyperion.Event)
	TraceObservers             []hyperion.TraceObserver

	// Internal explicit-override flags so With*(false) overrides Settings true values cleanly.
	providerSet        bool
	modelSet           bool
	reasoningEffortSet bool
	baseURLSet         bool
	apiKeySet          bool
	readOnlySet        bool
	safetyModeSet      bool
	sandboxRuntimeSet  bool
	osSandboxSet       bool
	dumpLLMRequestsSet bool
	workspaceCapsSet   bool
	contextPolicySet   bool
}

// WithOptions replaces all fields in the target Options with a defensive copy of o.
func WithOptions(o Options) Option {
	cloned := cloneOptions(o)
	return func(dst *Options) {
		*dst = cloneOptions(cloned)
	}
}

// WithWorkDir sets the workspace directory explicitly.
func WithWorkDir(dir string) Option {
	return func(o *Options) {
		o.WorkDir = dir
		o.WorkDirExplicit = true
	}
}

// WithHomeDir overrides the home directory used for local discovery, settings, and default traces.
func WithHomeDir(dir string) Option {
	return func(o *Options) {
		o.HomeDir = dir
	}
}

// WithBunBin overrides the Bun executable path used by the default LocalBunSandbox.
func WithBunBin(bin string) Option {
	return func(o *Options) {
		o.BunBin = bin
	}
}

// WithTraceDir sets an explicit trace directory (flat root when creating a session).
func WithTraceDir(dir string) Option {
	return func(o *Options) {
		o.TraceDir = dir
		o.TraceDirExplicit = true
	}
}

// WithInMemory disables session trace persistence for the session.
func WithInMemory() Option {
	return func(o *Options) {
		o.SessionMode = SessionModeInMemory
		o.SessionQuery = ""
	}
}

// WithContinueRecent resumes the most recent saved session (workspace-scoped unless allWorkspaces is true).
func WithContinueRecent(allWorkspaces bool) Option {
	return func(o *Options) {
		o.SessionMode = SessionModeResume
		o.SessionQuery = ""
		o.AllWorkspaces = allWorkspaces
	}
}

// WithResume resumes a saved session matching query (session ID, unique prefix, or "latest").
func WithResume(query string, allWorkspaces bool) Option {
	return func(o *Options) {
		o.SessionMode = SessionModeResume
		o.SessionQuery = query
		o.AllWorkspaces = allWorkspaces
	}
}

// WithProvider sets the model provider/transport name ("anthropic", "openai", "openai-responses", "codex", or custom).
func WithProvider(provider string) Option {
	return func(o *Options) {
		o.Provider = provider
		o.providerSet = strings.TrimSpace(provider) != ""
	}
}

// WithModel sets the requested model ID or catalog query.
func WithModel(modelID string) Option {
	return func(o *Options) {
		o.Model = modelID
		o.modelSet = strings.TrimSpace(modelID) != ""
	}
}

// WithReasoningEffort sets the reasoning effort level (e.g. "low", "medium", "high", "xhigh").
func WithReasoningEffort(level string) Option {
	return func(o *Options) {
		o.ReasoningEffort = level
		o.reasoningEffortSet = true
	}
}

// WithBaseURL overrides the provider base URL.
func WithBaseURL(url string) Option {
	return func(o *Options) {
		o.BaseURL = url
		o.baseURLSet = true
	}
}

// WithAPIKey overrides the provider API key.
func WithAPIKey(key string) Option {
	return func(o *Options) {
		o.APIKey = key
		o.apiKeySet = true
	}
}

// WithHeaders merges custom HTTP headers onto provider requests.
func WithHeaders(headers map[string]string) Option {
	cloned := cloneHeaders(headers)
	return func(o *Options) {
		o.Headers = mergeHeaders(o.Headers, cloned)
	}
}

// WithMaxSteps overrides the maximum tool execution steps per turn.
func WithMaxSteps(n int) Option {
	return func(o *Options) {
		o.MaxSteps = n
	}
}

// WithMaxTokens overrides the provider max output token limit.
func WithMaxTokens(n int) Option {
	return func(o *Options) {
		o.MaxTokens = n
	}
}

// WithFirstByteTimeout configures the maximum time to wait for the first model
// stream event before the request is considered stalled.
func WithFirstByteTimeout(timeout time.Duration) Option {
	return func(o *Options) {
		o.FirstByteTimeout = timeout
	}
}

// WithReadOnly toggles read-only mode across sandbox execution, edit_file, and host capabilities.
func WithReadOnly(ro bool) Option {
	return func(o *Options) {
		o.ReadOnly = ro
		o.readOnlySet = true
		if ro {
			o.SafetyMode = hyperion.SafetyModeReadOnly
			o.safetyModeSet = true
		} else if o.SafetyMode == hyperion.SafetyModeReadOnly {
			o.SafetyMode = hyperion.SafetyModeAuto
			o.safetyModeSet = true
		}
	}
}

// WithSafetyMode selects the session's SafetyMode (readonly, request, auto, or turbo).
func WithSafetyMode(mode hyperion.SafetyMode) Option {
	return func(o *Options) {
		o.SafetyMode = mode
		o.safetyModeSet = true
		o.ReadOnly = mode == hyperion.SafetyModeReadOnly
		o.readOnlySet = true
	}
}

// WithSandboxRuntime selects the sandbox execution engine (bun or quickjs).
func WithSandboxRuntime(rt hyperion.SandboxRuntime) Option {
	return func(o *Options) {
		o.SandboxRuntime = rt
		o.sandboxRuntimeSet = true
	}
}

// WithOSSandbox overrides the OS-level sandbox policy applied in auto, request, and readonly modes.
func WithOSSandbox(cfg hyperion.OSSandboxConfig) Option {
	cloned := cfg.Clone()
	return func(o *Options) {
		o.OSSandbox = cloned.Clone()
		o.osSandboxSet = true
	}
}

// WithSynthesizeOnMaxSteps controls whether hitting MaxSteps triggers a final synthesis step
// (true by default in the SDK; pass false for strict hyperion.ErrMaxStepsReached).
func WithSynthesizeOnMaxSteps(enabled bool) Option {
	return func(o *Options) {
		v := enabled
		o.SynthesizeOnMaxSteps = &v
	}
}

// WithDumpLLMRequests enables or disables per-call llm_calls/call_NNN.json request snapshots.
func WithDumpLLMRequests(enabled bool) Option {
	return func(o *Options) {
		o.DumpLLMRequests = enabled
		o.dumpLLMRequestsSet = true
	}
}

// WithWorkspaceCaps opts into or out of mounting host.workspace.* RPC capabilities.
func WithWorkspaceCaps(enabled bool) Option {
	return func(o *Options) {
		o.WorkspaceCaps = enabled
		o.workspaceCapsSet = true
	}
}

// WithApprovalForEdits mounts a HostBridge even with zero host capabilities so edit_file uses Approver.
func WithApprovalForEdits(enabled bool) Option {
	return func(o *Options) {
		o.RequireApprovalForEdits = enabled
	}
}

// WithModelClient injects a pre-built model.Client directly, bypassing ModelRuntime resolution.
func WithModelClient(client model.Client) Option {
	return func(o *Options) {
		o.ModelClient = client
	}
}

// WithModelRuntime injects a pre-configured ModelRuntime.
func WithModelRuntime(mr *ModelRuntime) Option {
	return func(o *Options) {
		o.ModelRuntime = mr
	}
}

// WithSessionManager injects a pre-configured SessionManager.
func WithSessionManager(sm *SessionManager) Option {
	return func(o *Options) {
		o.SessionManager = sm
	}
}

// WithSettingsStore injects a custom SettingsStore.
func WithSettingsStore(store SettingsStore) Option {
	return func(o *Options) {
		o.SettingsStore = store
	}
}

// WithResourceLoader injects a custom ResourceLoader.
func WithResourceLoader(loader ResourceLoader) Option {
	return func(o *Options) {
		o.ResourceLoader = loader
	}
}

// WithSandbox injects a pre-built hyperion.Sandbox instance.
func WithSandbox(sb hyperion.Sandbox) Option {
	return func(o *Options) {
		o.Sandbox = sb
	}
}

// WithSandboxFactory injects a factory used to construct a fresh Sandbox for each session.
func WithSandboxFactory(fn SandboxFactory) Option {
	return func(o *Options) {
		o.SandboxFactory = fn
	}
}

// WithApprover sets the approval policy for mutating host capabilities and edit_file (when enabled).
func WithApprover(approver hyperion.Approver) Option {
	return func(o *Options) {
		o.Approver = approver
	}
}

// WithRetryPolicy configures the retry middleware policy used by ModelRuntime.BuildClient.
func WithRetryPolicy(policy model.RetryPolicy) Option {
	cp := policy
	return func(o *Options) {
		p := cp
		o.RetryPolicy = &p
	}
}

// WithContextPolicy overrides automatic context compaction and projection settings.
func WithContextPolicy(policy hyperion.ContextPolicy) Option {
	return func(o *Options) {
		o.ContextPolicy = policy
		o.contextPolicySet = true
	}
}

// WithCapabilities appends custom host capabilities mounted on the session HostBridge.
func WithCapabilities(caps ...hyperion.Capability) Option {
	copied := slices.Clone(caps)
	return func(o *Options) {
		o.Capabilities = append(o.Capabilities, copied...)
	}
}

// WithMCPConfigs appends programmatic stdio MCP server configurations.
func WithMCPConfigs(cfgs ...hyperion.MCPServerConfig) Option {
	copied := make([]hyperion.MCPServerConfig, len(cfgs))
	for i, cfg := range cfgs {
		copied[i] = cloneMCPServerConfig(cfg)
	}
	return func(o *Options) {
		for _, cfg := range copied {
			o.MCPConfigs = append(o.MCPConfigs, cloneMCPServerConfig(cfg))
		}
	}
}

// WithMCPConfigFile sets a JSON MCP server configuration file path to load.
func WithMCPConfigFile(path string) Option {
	return func(o *Options) {
		o.MCPConfigFile = path
	}
}

// WithMCPFlagSpecs appends repeatable "name=command [args...]" MCP server specifications.
func WithMCPFlagSpecs(specs ...string) Option {
	copied := slices.Clone(specs)
	return func(o *Options) {
		o.MCPFlagSpecs = append(o.MCPFlagSpecs, copied...)
	}
}

// WithMCPConnectTimeout sets the per-server timeout for MCP handshakes.
func WithMCPConnectTimeout(d time.Duration) Option {
	return func(o *Options) {
		o.MCPConnectTimeout = d
	}
}

// WithDisableMCP disables connecting to auto-discovered, loader-provided, or configured MCP servers.
func WithDisableMCP(disabled bool) Option {
	return func(o *Options) {
		o.DisableMCP = disabled
	}
}

// WithSystemPromptPrefixOverride replaces the default system prompt persona and
// behavioral sections while preserving active sandbox runtime helpers, mounted host
// capabilities + safety boundaries, and trailing extension sections.
func WithSystemPromptPrefixOverride(prefix string) Option {
	return func(o *Options) {
		o.SystemPromptPrefixOverride = prefix
	}
}

// WithAppendSystemPrompt appends cache-safe static guidance sections to the system prompt.
func WithAppendSystemPrompt(sections ...string) Option {
	copied := slices.Clone(sections)
	return func(o *Options) {
		o.AppendPrompt = append(o.AppendPrompt, copied...)
	}
}

// WithAppendSessionEnv appends workspace-scoped sections inside <session_env>.
func WithAppendSessionEnv(sections ...string) Option {
	copied := slices.Clone(sections)
	return func(o *Options) {
		o.AppendSessionEnv = append(o.AppendSessionEnv, copied...)
	}
}

// WithSkills attaches SkillDoc entries to the session's static system prompt:
// file-backed skills (Path != "") render as a compact <available_skills> progressive index
// by default unless InlineInSystemPrompt is true, while pathless skills inline their Content.
func WithSkills(skills ...SkillDoc) Option {
	copied := slices.Clone(skills)
	return func(o *Options) {
		o.Skills = append(o.Skills, copied...)
	}
}

// WithExtensions appends custom hyperion.Extension instances.
func WithExtensions(exts ...hyperion.Extension) Option {
	copied := slices.Clone(exts)
	return func(o *Options) {
		for _, ext := range copied {
			if ext != nil {
				o.Extensions = append(o.Extensions, ext)
			}
		}
	}
}

// WithTools bundles one or more ToolSpecs into a uniquely named tool Extension.
func WithTools(tools ...ToolSpec) Option {
	copied := slices.Clone(tools)
	for i := range copied {
		copied[i].PromptGuidelines = slices.Clone(copied[i].PromptGuidelines)
	}
	return func(o *Options) {
		if len(copied) == 0 {
			return
		}
		extName := nextUniqueExtensionName(o.Extensions, "sdk.tools")
		o.Extensions = append(o.Extensions, NewToolExtension(extName, copied...))
	}
}

// WithHooks wraps Hooks as an Extension and appends it to the session.
func WithHooks(name string, hooks Hooks) Option {
	return func(o *Options) {
		o.Extensions = append(o.Extensions, NewHooksExtension(name, hooks))
	}
}

// WithEventSinks appends live hyperion.Event callbacks attached at session creation.
func WithEventSinks(sinks ...func(hyperion.Event)) Option {
	copied := slices.Clone(sinks)
	return func(o *Options) {
		for _, sink := range copied {
			if sink != nil {
				o.EventSinks = append(o.EventSinks, sink)
			}
		}
	}
}

// WithTraceObservers appends TraceObservers registered before the initial trace flush.
func WithTraceObservers(obs ...hyperion.TraceObserver) Option {
	copied := slices.Clone(obs)
	return func(o *Options) {
		for _, ob := range copied {
			if ob != nil {
				o.TraceObservers = append(o.TraceObservers, ob)
			}
		}
	}
}

func applyOptions(opts []Option) Options {
	var o Options
	for _, fn := range opts {
		if fn != nil {
			fn(&o)
		}
	}
	return o
}

func cloneOptions(o Options) Options {
	o.Headers = cloneHeaders(o.Headers)
	o.OSSandbox = o.OSSandbox.Clone()
	if o.SynthesizeOnMaxSteps != nil {
		v := *o.SynthesizeOnMaxSteps
		o.SynthesizeOnMaxSteps = &v
	}
	if o.RetryPolicy != nil {
		cp := *o.RetryPolicy
		o.RetryPolicy = &cp
	}
	o.Capabilities = slices.Clone(o.Capabilities)
	if len(o.MCPConfigs) > 0 {
		copied := make([]hyperion.MCPServerConfig, len(o.MCPConfigs))
		for i, cfg := range o.MCPConfigs {
			copied[i] = cloneMCPServerConfig(cfg)
		}
		o.MCPConfigs = copied
	}
	o.MCPFlagSpecs = slices.Clone(o.MCPFlagSpecs)
	o.AppendPrompt = slices.Clone(o.AppendPrompt)
	o.AppendSessionEnv = slices.Clone(o.AppendSessionEnv)
	o.Skills = slices.Clone(o.Skills)
	o.Extensions = slices.Clone(o.Extensions)
	o.EventSinks = slices.Clone(o.EventSinks)
	o.TraceObservers = slices.Clone(o.TraceObservers)
	return o
}

func nextUniqueExtensionName(existing []hyperion.Extension, base string) string {
	used := make(map[string]struct{}, len(existing))
	for _, ext := range existing {
		if ext != nil {
			used[strings.TrimSpace(ext.Name())] = struct{}{}
		}
	}
	if _, exists := used[base]; !exists {
		return base
	}
	for i := 2; ; i++ {
		candidate := fmt.Sprintf("%s.%d", base, i)
		if _, exists := used[candidate]; !exists {
			return candidate
		}
	}
}
