package sdk

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"hydrion"
	"hydrion/model"
)

// CreateSessionResult bundles a newly opened Session with its backing Services,
// non-fatal Diagnostics, and any ModelFallback explanation.
type CreateSessionResult struct {
	Session       *Session
	Services      *Services
	Diagnostics   []Diagnostic
	ModelFallback string // Non-empty when resumed/requested model fell back
}

// Open is the concise zero-config happy-path entry point for opening a ready-to-prompt Session.
func Open(ctx context.Context, opts ...Option) (*Session, []Diagnostic, error) {
	res, err := CreateSession(ctx, opts...)
	if err != nil {
		return nil, nil, err
	}
	return res.Session, res.Diagnostics, nil
}

// CreateSession initializes Services and creates or resumes a Session with atomic resource rollback.
func CreateSession(ctx context.Context, opts ...Option) (*CreateSessionResult, error) {
	svc, err := CreateServices(ctx, opts...)
	if err != nil {
		return nil, err
	}
	o := applyOptions(opts)
	return createSessionWithOptions(ctx, svc, o, false, nil)
}

// CreateSessionFromServices creates or resumes a Session using pre-built Services,
// rolling back any MCP clients, HostBridge, or owned Sandbox if construction fails halfway.
func CreateSessionFromServices(ctx context.Context, svc *Services, opts ...Option) (*CreateSessionResult, error) {
	if svc == nil {
		return nil, errors.New("hydrion/sdk: services must not be nil")
	}
	o := applyOptions(opts)
	return createSessionWithOptions(ctx, svc, o, true, nil)
}

func createSessionWithOptions(
	ctx context.Context,
	svc *Services,
	o Options,
	includeOptionResources bool,
	explicitTarget *SessionTarget,
) (*CreateSessionResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if svc == nil {
		return nil, errors.New("hydrion/sdk: services must not be nil")
	}

	diags := slices.Clone(svc.Diagnostics)

	workDir, err := resolveSessionWorkDir(svc.WorkDir, o)
	if err != nil {
		return nil, err
	}

	readOnly := resolveBoolSetting(o.ReadOnly, o.readOnlySet, svc.Settings.ReadOnly)
	dumpLLMRequests := resolveBoolSetting(o.DumpLLMRequests, o.dumpLLMRequestsSet, svc.Settings.DumpLLMRequests)
	workspaceCaps := resolveBoolSetting(o.WorkspaceCaps, o.workspaceCapsSet, svc.Settings.WorkspaceCaps)
	maxSteps := cmp.Or(o.MaxSteps, svc.Settings.MaxSteps)
	maxTokens := cmp.Or(o.MaxTokens, svc.Settings.MaxTokens)
	reasoningEffort := strings.TrimSpace(o.ReasoningEffort)
	if !o.reasoningEffortSet && reasoningEffort == "" {
		reasoningEffort = strings.TrimSpace(svc.Settings.ReasoningEffort)
	}
	synthesizeOnMaxSteps := resolveSynthesizeOnMaxSteps(o.SynthesizeOnMaxSteps, svc.Settings.SynthesizeOnMaxSteps)
	contextPolicy := resolveContextPolicy(o, svc.Settings.Context)

	target, err := resolveSessionTarget(svc, o, workDir, explicitTarget)
	if err != nil {
		return nil, err
	}
	if target.Mode == SessionModeResume && !o.WorkDirExplicit && strings.TrimSpace(target.WorkDir) != "" {
		workDir = target.WorkDir
	}

	var modelHint string
	if target.Mode == SessionModeResume && target.ResumeMeta != nil && !hasExplicitModelOrProvider(o) {
		modelHint = strings.TrimSpace(target.ResumeMeta.Model)
	}

	client, modelRT, provider, displayModel, requestModel, modelFallback, err := resolveSessionModel(svc, o, modelHint)
	if err != nil {
		return nil, err
	}
	if modelFallback != "" {
		diags = append(diags, Diagnostic{
			Severity: SeverityWarning,
			Source:   "model-runtime",
			Message:  modelFallback,
		})
	}

	combinedRes, extraDiags, err := combineSessionResources(ctx, workDir, svc.Resources, o, includeOptionResources)
	if err != nil {
		return nil, err
	}
	diags = append(diags, extraDiags...)

	extensions := assembleSessionExtensions(workDir, combinedRes)

	var (
		managedBridge *ManagedBridge
		sb            hydrion.Sandbox
		ownsSandbox   bool
		committed     bool
	)
	defer func() {
		if committed {
			return
		}
		cleanCtx := context.Background()
		if ownsSandbox && sb != nil {
			_ = sb.Close(cleanCtx)
		}
		if managedBridge != nil {
			_ = managedBridge.Close(cleanCtx)
		}
	}()

	managedBridge, err = AssembleManagedBridge(ctx, BridgeWiringOptions{
		WorkDir:                 workDir,
		WorkspaceCaps:           workspaceCaps,
		ReadOnly:                readOnly,
		RequireApprovalForEdits: o.RequireApprovalForEdits,
		Approver:                o.Approver,
		Capabilities:            o.Capabilities,
		MCPConfigs:              combinedRes.MCPServers,
		MCPConnectTimeout:       o.MCPConnectTimeout,
	})
	if err != nil {
		return nil, err
	}

	sb, ownsSandbox, err = resolveSessionSandbox(o, readOnly)
	if err != nil {
		return nil, err
	}

	var onClose []hydrion.CloseHook
	if managedBridge != nil && (managedBridge.Bridge != nil || len(managedBridge.MCPClients) > 0) {
		onClose = append(onClose, managedBridge.Close)
	}

	cfg := hydrion.Config{
		Model:                requestModel,
		WorkDir:              workDir,
		TraceDir:             target.TraceRoot,
		MaxSteps:             maxSteps,
		MaxTokens:            maxTokens,
		ReasoningEffort:      reasoningEffort,
		DumpLLMRequests:      dumpLLMRequests,
		ReadOnly:             readOnly,
		SynthesizeOnMaxSteps: synthesizeOnMaxSteps,
		Bridge:               managedBridge.HostBridge(),
		Context:              contextPolicy,
		Extensions:           extensions,
		EventSinks:           o.EventSinks,
		TraceObservers:       o.TraceObservers,
		OnClose:              onClose,
	}

	var coreSess *hydrion.Session
	if target.Mode == SessionModeResume {
		coreSess, err = hydrion.ResumeSession(client, sb, cfg, target.SessionID)
	} else {
		coreSess, err = hydrion.NewSession(client, sb, cfg)
	}
	if err != nil {
		return nil, err
	}

	sess := newSession(coreSess, managedBridge, modelRT, provider, displayModel, requestModel)
	committed = true

	return &CreateSessionResult{
		Session:       sess,
		Services:      svc,
		Diagnostics:   diags,
		ModelFallback: modelFallback,
	}, nil
}

func resolveSessionWorkDir(serviceWorkDir string, o Options) (string, error) {
	raw := serviceWorkDir
	if o.WorkDirExplicit || strings.TrimSpace(o.WorkDir) != "" {
		raw = strings.TrimSpace(o.WorkDir)
	}
	if raw == "" {
		raw = DefaultWorkDir()
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", fmt.Errorf("resolve work dir %q: %w", raw, err)
	}
	return abs, nil
}

func resolveBoolSetting(optVal, optExplicit, settingVal bool) bool {
	if optExplicit {
		return optVal
	}
	return optVal || settingVal
}

func resolveSynthesizeOnMaxSteps(optVal, settingVal *bool) bool {
	if optVal != nil {
		return *optVal
	}
	if settingVal != nil {
		return *settingVal
	}
	return true
}

func resolveContextPolicy(o Options, fallback hydrion.ContextPolicy) hydrion.ContextPolicy {
	if o.contextPolicySet || hasConfiguredContextPolicy(o.ContextPolicy) {
		return o.ContextPolicy
	}
	return fallback
}

func hasConfiguredContextPolicy(p hydrion.ContextPolicy) bool {
	return p.DisableAutoCompact ||
		p.ContextWindowTokens != 0 ||
		p.ProtectedTailTokens != 0 ||
		p.HistoryBudgetTokens != 0 ||
		p.SoftThresholdRatio != 0 ||
		p.ForceThresholdRatio != 0 ||
		p.CacheTTL != 0 ||
		p.ArchiveOutputBytes != 0 ||
		p.KeepRecentRawSteps != 0 ||
		p.Clock != nil ||
		p.SummaryClient != nil ||
		strings.TrimSpace(p.SummaryModel) != "" ||
		strings.TrimSpace(p.SummaryReasoningEffort) != "" ||
		p.TokenEstimator != nil ||
		p.CompartmentObserver != nil
}

func resolveSessionTarget(svc *Services, o Options, workDir string, explicitTarget *SessionTarget) (SessionTarget, error) {
	if explicitTarget != nil {
		return *explicitTarget, nil
	}

	sm := o.SessionManager
	if sm == nil {
		sm = svc.SessionManager
	}
	if sm == nil {
		sm = NewSessionManager("")
	}

	switch o.SessionMode {
	case SessionModeInMemory:
		return sm.InMemory(workDir), nil
	case SessionModeResume:
		lookupSM := sm
		if o.TraceDirExplicit && strings.TrimSpace(o.TraceDir) != "" {
			lookupSM = NewSessionManager(o.TraceDir)
		}
		scopeDir := workDir
		if o.TraceDirExplicit && !o.WorkDirExplicit {
			scopeDir = ""
		}
		return lookupSM.Open(scopeDir, o.SessionQuery, o.AllWorkspaces)
	case "", SessionModeCreate:
		explicitTrace := ""
		if o.TraceDirExplicit {
			explicitTrace = o.TraceDir
		}
		return sm.Create(workDir, explicitTrace), nil
	default:
		return SessionTarget{}, fmt.Errorf("hydrion/sdk: unsupported session mode %q", o.SessionMode)
	}
}

func hasExplicitModelOrProvider(o Options) bool {
	return o.modelSet || o.providerSet ||
		strings.TrimSpace(o.Model) != "" ||
		strings.TrimSpace(o.Provider) != ""
}

func resolveSessionModel(
	svc *Services,
	o Options,
	modelHint string,
) (client model.Client, modelRT *ModelRuntime, provider, displayModel, requestModel, fallbackMsg string, err error) {
	modelRT = o.ModelRuntime
	if modelRT == nil {
		modelRT = svc.ModelRuntime
	}

	if o.ModelClient != nil {
		provider = o.ModelClient.Provider()
		modelName := firstNonEmpty(o.Model, modelHint, svc.Settings.DefaultModel)
		if modelName == "" {
			modelName = resolveDefaultModelName(provider, "")
		}
		return o.ModelClient, modelRT, provider, modelName, modelName, "", nil
	}

	if modelRT == nil {
		return nil, nil, "", "", "", "", errors.New("hydrion/sdk: model runtime or explicit model client is required")
	}

	reqProvider := strings.TrimSpace(o.Provider)
	reqModel := strings.TrimSpace(o.Model)
	if reqProvider == "" && reqModel == "" && modelHint == "" {
		reqProvider = strings.TrimSpace(svc.Settings.DefaultProvider)
		reqModel = strings.TrimSpace(svc.Settings.DefaultModel)
	}

	resolved, err := modelRT.Resolve(ModelResolveRequest{
		Provider:   reqProvider,
		Model:      reqModel,
		ModelHint:  modelHint,
		BaseURL:    o.BaseURL,
		APIKey:     o.APIKey,
		Headers:    o.Headers,
		BaseURLSet: o.baseURLSet || strings.TrimSpace(o.BaseURL) != "",
		APIKeySet:  o.apiKeySet || strings.TrimSpace(o.APIKey) != "",
	})
	if err != nil {
		return nil, nil, "", "", "", "", err
	}
	client, err = modelRT.BuildClient(resolved)
	if err != nil {
		return nil, nil, "", "", "", "", err
	}
	return client, modelRT, resolved.Provider, resolved.DisplayModel, resolved.RequestModel, resolved.FallbackMessage, nil
}

func combineSessionResources(
	ctx context.Context,
	workDir string,
	base LoadedResources,
	o Options,
	includeOptionResources bool,
) (LoadedResources, []Diagnostic, error) {
	combined := LoadedResources{
		SystemPromptSections: slices.Clone(base.SystemPromptSections),
		SessionEnvSections:   slices.Clone(base.SessionEnvSections),
		Skills:               slices.Clone(base.Skills),
		Extensions:           slices.Clone(base.Extensions),
		MCPServers:           make([]hydrion.MCPServerConfig, len(base.MCPServers)),
	}
	for i, cfg := range base.MCPServers {
		combined.MCPServers[i] = cloneMCPServerConfig(cfg)
	}

	if !includeOptionResources {
		return combined, nil, nil
	}

	var extra LoadedResources
	var err error
	if o.ResourceLoader != nil {
		extra, err = o.ResourceLoader.Load(ctx, workDir)
		if err != nil {
			return LoadedResources{}, nil, fmt.Errorf("load session resources: %w", err)
		}
	} else {
		extraLoader := &DefaultResourceLoader{
			AppendSystemPrompt: o.AppendPrompt,
			AppendSessionEnv:   o.AppendSessionEnv,
			Skills:             o.Skills,
			Extensions:         o.Extensions,
			MCPConfigs:         o.MCPConfigs,
			MCPConfigFile:      o.MCPConfigFile,
			MCPFlagSpecs:       o.MCPFlagSpecs,
		}
		extra, err = extraLoader.Load(ctx, workDir)
		if err != nil {
			return LoadedResources{}, nil, fmt.Errorf("load session resources: %w", err)
		}
	}

	combined.SystemPromptSections = append(combined.SystemPromptSections, extra.SystemPromptSections...)
	combined.SessionEnvSections = append(combined.SessionEnvSections, extra.SessionEnvSections...)
	combined.Skills = append(combined.Skills, extra.Skills...)
	combined.Extensions = append(combined.Extensions, extra.Extensions...)
	combined.MCPServers = append(combined.MCPServers, extra.MCPServers...)
	return combined, extra.Diagnostics, nil
}

func assembleSessionExtensions(workDir string, res LoadedResources) []hydrion.Extension {
	var exts []hydrion.Extension
	resExt := NewResourcesExtension(res)
	if contributor, ok := resExt.(hydrion.PromptContributor); ok {
		if strings.TrimSpace(contributor.SystemPromptSection()) != "" ||
			strings.TrimSpace(contributor.SessionEnvSection(workDir)) != "" {
			exts = append(exts, resExt)
		}
	}
	for _, ext := range res.Extensions {
		if ext != nil {
			exts = append(exts, ext)
		}
	}
	return exts
}

func resolveSessionSandbox(o Options, readOnly bool) (hydrion.Sandbox, bool, error) {
	if o.Sandbox != nil {
		return o.Sandbox, false, nil
	}
	if o.SandboxFactory != nil {
		sb, err := o.SandboxFactory(readOnly)
		if err != nil {
			return nil, false, err
		}
		if sb == nil {
			return nil, false, errors.New("hydrion/sdk: sandbox factory returned nil sandbox")
		}
		return sb, true, nil
	}
	sb, err := hydrion.NewLocalBunSandboxWithOptions(hydrion.LocalBunOptions{ReadOnly: readOnly})
	if err != nil {
		return nil, false, err
	}
	return sb, true, nil
}
