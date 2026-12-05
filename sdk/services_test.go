package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"hyperion"
	"hyperion/model"
)

func TestCreateServicesDiscoverySettingsAndDiagnostics(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()

	// Malformed pi models.json + malformed workspace settings.json + valid global settings.json.
	writeSDKTestFile(t, filepath.Join(home, ".pi", "agent", "models.json"), `{invalid`)
	writeSDKTestFile(t, filepath.Join(home, ".hyperion", "settings.json"), `{"default_model":"gpt-4o","max_steps":33,"trace_dir":"`+filepath.ToSlash(filepath.Join(home, "custom-traces"))+`"}`)
	writeSDKTestFile(t, filepath.Join(work, ".hyperion", "settings.json"), `{corrupt-work-settings`)

	svc, err := CreateServices(context.Background(),
		WithHomeDir(home),
		WithWorkDir(work),
		WithAppendSystemPrompt("Stay concise."),
		WithSkills(SkillDoc{Name: "s1", Content: "Do X."}),
	)
	if err != nil {
		t.Fatalf("CreateServices failed: %v", err)
	}

	absWork, _ := filepath.Abs(work)
	if svc.WorkDir != absWork || svc.HomeDir != home {
		t.Fatalf("unexpected paths: work=%q home=%q", svc.WorkDir, svc.HomeDir)
	}
	if svc.Settings.DefaultModel != "gpt-4o" || svc.Settings.MaxSteps != 33 {
		t.Fatalf("global settings not loaded: %+v", svc.Settings)
	}
	if svc.SessionManager.BaseTraceDir() != filepath.ToSlash(filepath.Join(home, "custom-traces")) {
		t.Fatalf("SessionManager did not inherit Settings.TraceDir: %q", svc.SessionManager.BaseTraceDir())
	}
	if len(svc.Resources.SystemPromptSections) != 1 || len(svc.Resources.Skills) != 1 {
		t.Fatalf("unexpected resources: %+v", svc.Resources)
	}
	// Expect 2 non-fatal warning diagnostics (bad workspace settings + bad pi models).
	if len(svc.Diagnostics) != 2 {
		t.Fatalf("expected 2 non-fatal diagnostics, got %d: %+v", len(svc.Diagnostics), svc.Diagnostics)
	}
}

func TestCreateServicesDIOverridesAndCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := CreateServices(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	customMR := NewInMemoryModelRuntime(ModelSpec{ID: "p/m", API: APIOpenAI, APIKey: "sk-1"})
	customSM := NewSessionManager(t.TempDir())
	customStore := NewInMemorySettingsStore(Settings{DefaultProvider: APIOpenAI, MaxTokens: 2048})

	svc, err := CreateServices(context.Background(),
		WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
		WithWorkDir(t.TempDir()),
		WithModelRuntime(customMR),
		WithSessionManager(customSM),
		WithSettingsStore(customStore),
	)
	if err != nil {
		t.Fatalf("CreateServices with DI failed: %v", err)
	}
	if svc.ModelRuntime != customMR || svc.SessionManager != customSM || svc.Settings.MaxTokens != 2048 {
		t.Fatalf("DI overrides not preserved: %+v", svc)
	}
	if len(svc.Diagnostics) != 0 {
		t.Fatalf("expected 0 diagnostics, got %+v", svc.Diagnostics)
	}
}

type stubResourceLoader struct {
	res LoadedResources
}

func (l stubResourceLoader) Load(context.Context, string) (LoadedResources, error) {
	return l.res, nil
}

func TestCreateServicesPreservesExplicitResourcesWithCustomLoader(t *testing.T) {
	loader := stubResourceLoader{
		res: LoadedResources{
			SystemPromptSections: []string{"From loader."},
			MCPServers: []hyperion.MCPServerConfig{{
				Name:      "loader-mcp",
				Transport: "http",
				URL:       "http://127.0.0.1:9999/mcp",
			}},
		},
	}

	svc, err := CreateServices(context.Background(),
		WithOptions(Options{DisableLocalDiscovery: true, DisableEnvDiscovery: true}),
		WithWorkDir(t.TempDir()),
		WithModelRuntime(NewInMemoryModelRuntime(ModelSpec{ID: "p/m", API: APIOpenAI, APIKey: "sk-1"})),
		WithSettingsStore(NewInMemorySettingsStore(Settings{})),
		WithResourceLoader(loader),
		WithAppendSystemPrompt("From option."),
		WithAppendSessionEnv("Env note."),
		WithSkills(SkillDoc{Name: "opt-skill", Content: "Follow option skill."}),
		WithHooks("opt.hooks", Hooks{
			AfterModelCall: func(context.Context, model.Response, time.Time) error { return nil },
		}),
		WithTools(ToolSpec{
			Name:        "opt_tool",
			Description: "Option tool",
			Parameters:  map[string]any{"type": "object"},
			Execute: func(context.Context, json.RawMessage) (string, error) {
				return "ok", nil
			},
		}),
	)
	if err != nil {
		t.Fatalf("CreateServices with custom ResourceLoader failed: %v", err)
	}

	if !slices.Equal(svc.Resources.SystemPromptSections, []string{"From loader.", "From option."}) {
		t.Fatalf("unexpected SystemPromptSections: %+v", svc.Resources.SystemPromptSections)
	}
	if !slices.Equal(svc.Resources.SessionEnvSections, []string{"Env note."}) {
		t.Fatalf("unexpected SessionEnvSections: %+v", svc.Resources.SessionEnvSections)
	}
	if len(svc.Resources.Skills) != 1 || svc.Resources.Skills[0].Name != "opt-skill" {
		t.Fatalf("unexpected Skills: %+v", svc.Resources.Skills)
	}
	if len(svc.Resources.Extensions) != 2 {
		t.Fatalf("expected 2 explicit extensions (hooks + tools), got %d", len(svc.Resources.Extensions))
	}
	if len(svc.Resources.MCPServers) != 1 || svc.Resources.MCPServers[0].Name != "loader-mcp" {
		t.Fatalf("unexpected MCPServers: %+v", svc.Resources.MCPServers)
	}
}
