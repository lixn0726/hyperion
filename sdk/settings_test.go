package sdk

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func boolPtr(v bool) *bool { return &v }

func TestInMemorySettingsStore(t *testing.T) {
	initial := Settings{
		DefaultProvider:      APIAnthropic,
		DefaultModel:         "claude-sonnet-4-5",
		MaxSteps:             25,
		SynthesizeOnMaxSteps: boolPtr(true),
	}
	store := NewInMemorySettingsStore(initial)
	// Mutating initial pointer after construction must not affect store.
	*initial.SynthesizeOnMaxSteps = false

	loaded, diags, err := store.Load()
	if err != nil || len(diags) != 0 {
		t.Fatalf("Load failed: diags=%+v err=%v", diags, err)
	}
	if loaded.SynthesizeOnMaxSteps == nil || !*loaded.SynthesizeOnMaxSteps || loaded.MaxSteps != 25 {
		t.Fatalf("unexpected loaded settings: %+v", loaded)
	}
	// Mutating loaded pointer must not affect store.
	*loaded.SynthesizeOnMaxSteps = false

	again, _, err := store.Load()
	if err != nil || again.SynthesizeOnMaxSteps == nil || !*again.SynthesizeOnMaxSteps {
		t.Fatalf("store was mutated via loaded pointer: %+v", again)
	}

	if err := store.Save(Settings{DefaultModel: "gpt-4o", ReadOnly: true}); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	saved, _, err := store.Load()
	if err != nil || saved.DefaultModel != "gpt-4o" || !saved.ReadOnly {
		t.Fatalf("unexpected saved settings: %+v", saved)
	}

	// Race test concurrent Load/Save.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _, _ = store.Load()
		}()
		go func() {
			defer wg.Done()
			_ = store.Save(Settings{MaxSteps: 10, SynthesizeOnMaxSteps: boolPtr(true)})
		}()
	}
	wg.Wait()
}

func TestFileSettingsStoreLayeringDiagnosticsAndSave(t *testing.T) {
	t.Run("missing files return zero settings without diagnostics", func(t *testing.T) {
		store := NewFileSettingsStore(t.TempDir(), t.TempDir())
		got, diags, err := store.Load()
		if err != nil || len(diags) != 0 {
			t.Fatalf("expected clean empty Load, got settings=%+v diags=%+v err=%v", got, diags, err)
		}
		if got.DefaultModel != "" || got.MaxSteps != 0 || got.ReadOnly {
			t.Fatalf("expected zero Settings, got %+v", got)
		}
	})

	t.Run("workspace layer overrides global including explicit false booleans", func(t *testing.T) {
		home := t.TempDir()
		work := t.TempDir()

		writeSDKTestFile(t, filepath.Join(home, ".hyperion", "settings.json"), `{
  "default_provider": "anthropic",
  "default_model": "claude-sonnet-4-5",
  "reasoning_effort": "medium",
  "max_steps": 30,
  "max_tokens": 4096,
  "read_only": true,
  "synthesize_on_max_steps": true,
  "dump_llm_requests": true,
  "workspace_caps": true,
  "trace_dir": "/tmp/global-traces"
}`)
		writeSDKTestFile(t, filepath.Join(work, ".hyperion", "settings.json"), `{
  "default_model": "codex/gpt-6.2-sol",
  "read_only": false,
  "synthesize_on_max_steps": false,
  "max_steps": 15
}`)

		store := NewFileSettingsStore(home, work)
		got, diags, err := store.Load()
		if err != nil || len(diags) != 0 {
			t.Fatalf("Load failed: diags=%+v err=%v", diags, err)
		}
		if got.DefaultProvider != "anthropic" || got.ReasoningEffort != "medium" || got.MaxTokens != 4096 || !got.DumpLLMRequests || !got.WorkspaceCaps || got.TraceDir != "/tmp/global-traces" {
			t.Fatalf("global fields were lost: %+v", got)
		}
		if got.DefaultModel != "codex/gpt-6.2-sol" || got.MaxSteps != 15 {
			t.Fatalf("workspace overrides not applied: %+v", got)
		}
		if got.ReadOnly {
			t.Fatalf("expected workspace read_only=false to override global true")
		}
		if got.SynthesizeOnMaxSteps == nil || *got.SynthesizeOnMaxSteps {
			t.Fatalf("expected workspace synthesize_on_max_steps=false to override global true, got %v", got.SynthesizeOnMaxSteps)
		}
	})

	t.Run("invalid JSON in one layer emits non-fatal diagnostic without breaking other layer", func(t *testing.T) {
		home := t.TempDir()
		work := t.TempDir()

		writeSDKTestFile(t, filepath.Join(home, ".hyperion", "settings.json"), `{"default_model":"from-global","max_steps":40}`)
		writeSDKTestFile(t, filepath.Join(work, ".hyperion", "settings.json"), `{"default_model":"partial", invalid`)

		store := NewFileSettingsStore(home, work)
		got, diags, err := store.Load()
		if err != nil {
			t.Fatalf("Load should be non-fatal on invalid JSON, got err=%v", err)
		}
		if len(diags) != 1 || diags[0].Severity != SeverityWarning || diags[0].Err == nil {
			t.Fatalf("expected 1 warning diagnostic, got %+v", diags)
		}
		// Global settings must remain intact (not partially mutated by invalid workspace JSON).
		if got.DefaultModel != "from-global" || got.MaxSteps != 40 {
			t.Fatalf("global settings corrupted by malformed workspace JSON: %+v", got)
		}

		// Also verify invalid global JSON still allows valid workspace layer.
		home2 := t.TempDir()
		work2 := t.TempDir()
		writeSDKTestFile(t, filepath.Join(home2, ".hyperion", "settings.json"), `{bad`)
		writeSDKTestFile(t, filepath.Join(work2, ".hyperion", "settings.json"), `{"default_model":"from-work","workspace_caps":true}`)
		got2, diags2, err2 := NewFileSettingsStore(home2, work2).Load()
		if err2 != nil || len(diags2) != 1 || got2.DefaultModel != "from-work" || !got2.WorkspaceCaps {
			t.Fatalf("unexpected load with bad global layer: got=%+v diags=%+v err=%v", got2, diags2, err2)
		}
	})

	t.Run("same homeDir and workDir deduplicates layer", func(t *testing.T) {
		dir := t.TempDir()
		writeSDKTestFile(t, filepath.Join(dir, ".hyperion", "settings.json"), `{bad-json`)
		_, diags, err := NewFileSettingsStore(dir, dir).Load()
		if err != nil || len(diags) != 1 {
			t.Fatalf("expected deduplicated single diagnostic, got len=%d err=%v", len(diags), err)
		}
	})

	t.Run("Save writes atomically and round-trips", func(t *testing.T) {
		home := t.TempDir()
		work := t.TempDir()
		store := NewFileSettingsStore(home, work)

		want := Settings{
			DefaultProvider:      APIOpenAI,
			DefaultModel:         "gpt-4o",
			MaxSteps:             12,
			ReadOnly:             true,
			SynthesizeOnMaxSteps: boolPtr(false),
		}
		if err := store.Save(want); err != nil {
			t.Fatalf("Save failed: %v", err)
		}

		target := filepath.Join(work, ".hyperion", "settings.json")
		if _, err := os.Stat(target); err != nil {
			t.Fatalf("expected settings file at %s: %v", target, err)
		}
		got, diags, err := store.Load()
		if err != nil || len(diags) != 0 {
			t.Fatalf("Load after Save failed: diags=%+v err=%v", diags, err)
		}
		if got.DefaultProvider != want.DefaultProvider || got.DefaultModel != want.DefaultModel ||
			got.MaxSteps != want.MaxSteps || got.ReadOnly != want.ReadOnly ||
			got.SynthesizeOnMaxSteps == nil || *got.SynthesizeOnMaxSteps != false {
			t.Fatalf("round-trip mismatch: got=%+v want=%+v", got, want)
		}

		// Empty directories fail cleanly on Save.
		if err := NewFileSettingsStore("", "").Save(want); err == nil {
			t.Fatal("expected error when saving without homeDir or workDir")
		}
	})
}
