package sdk

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestCreateServicesDiscoverySettingsAndDiagnostics(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()

	// Malformed pi models.json + malformed workspace settings.json + valid global settings.json.
	writeSDKTestFile(t, filepath.Join(home, ".pi", "agent", "models.json"), `{invalid`)
	writeSDKTestFile(t, filepath.Join(home, ".hydrion", "settings.json"), `{"default_model":"gpt-4o","max_steps":33,"trace_dir":"`+filepath.ToSlash(filepath.Join(home, "custom-traces"))+`"}`)
	writeSDKTestFile(t, filepath.Join(work, ".hydrion", "settings.json"), `{corrupt-work-settings`)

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
