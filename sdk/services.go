package sdk

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Services bundles shared, session-independent SDK infrastructure: workspace/home paths,
// ModelRuntime, SessionManager, layered Settings, loaded resources, and startup Diagnostics.
type Services struct {
	WorkDir        string
	HomeDir        string
	ModelRuntime   *ModelRuntime
	SessionManager *SessionManager
	Settings       Settings
	Resources      LoadedResources
	Diagnostics    []Diagnostic
}

// CreateServices initializes shared SDK services without writing to stdout/stderr or
// terminating the process. Non-fatal discovery/config issues are surfaced in Services.Diagnostics.
func CreateServices(ctx context.Context, opts ...Option) (*Services, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	o := applyOptions(opts)
	var diags []Diagnostic

	homeDir := strings.TrimSpace(o.HomeDir)
	if homeDir == "" && !o.DisableLocalDiscovery {
		resolvedHome, err := os.UserHomeDir()
		if err != nil {
			diags = append(diags, Diagnostic{
				Severity: SeverityWarning,
				Source:   "services",
				Message:  fmt.Sprintf("failed to resolve home directory: %v", err),
				Err:      err,
			})
		} else {
			homeDir = strings.TrimSpace(resolvedHome)
		}
	}

	rawWorkDir := strings.TrimSpace(o.WorkDir)
	if rawWorkDir == "" {
		rawWorkDir = DefaultWorkDir()
	}
	workDir, err := filepath.Abs(rawWorkDir)
	if err != nil {
		return nil, fmt.Errorf("resolve work dir %q: %w", rawWorkDir, err)
	}

	settingsStore := o.SettingsStore
	if settingsStore == nil {
		if o.DisableLocalDiscovery {
			settingsStore = NewInMemorySettingsStore(Settings{})
		} else {
			settingsStore = NewFileSettingsStore(homeDir, workDir)
		}
	}
	settings, settingsDiags, err := settingsStore.Load()
	if err != nil {
		return nil, fmt.Errorf("load settings: %w", err)
	}
	diags = append(diags, settingsDiags...)

	modelRT := o.ModelRuntime
	if modelRT == nil {
		var mrDiags []Diagnostic
		modelRT, mrDiags = NewModelRuntime(ModelRuntimeOptions{
			HomeDir:               homeDir,
			DisableLocalDiscovery: o.DisableLocalDiscovery,
			DisableEnvDiscovery:   o.DisableEnvDiscovery,
			DefaultRetryPolicy:    o.RetryPolicy,
		})
		diags = append(diags, mrDiags...)
	}

	sessionMgr := o.SessionManager
	if sessionMgr == nil {
		baseTraceDir := firstNonEmpty(o.TraceDir, settings.TraceDir)
		if baseTraceDir == "" && !o.TraceDirExplicit && (homeDir != "" || !o.DisableLocalDiscovery) {
			baseTraceDir = DefaultTraceDir(homeDir)
		}
		sessionMgr = NewSessionManager(baseTraceDir)
	}

	loader := o.ResourceLoader
	if loader == nil {
		loader = &DefaultResourceLoader{
			AppendSystemPrompt: o.AppendPrompt,
			AppendSessionEnv:   o.AppendSessionEnv,
			Skills:             o.Skills,
			Extensions:         o.Extensions,
			MCPConfigs:         o.MCPConfigs,
			MCPConfigFile:      o.MCPConfigFile,
			MCPFlagSpecs:       o.MCPFlagSpecs,
		}
	}
	resources, err := loader.Load(ctx, workDir)
	if err != nil {
		return nil, fmt.Errorf("load resources: %w", err)
	}
	diags = append(diags, resources.Diagnostics...)

	return &Services{
		WorkDir:        workDir,
		HomeDir:        homeDir,
		ModelRuntime:   modelRT,
		SessionManager: sessionMgr,
		Settings:       settings,
		Resources:      resources,
		Diagnostics:    diags,
	}, nil
}
