package sdk

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"hyperion"
)

// Settings holds persisted user and workspace defaults applied by the SDK.
type Settings struct {
	DefaultProvider      string                    `json:"default_provider,omitempty"`
	DefaultModel         string                    `json:"default_model,omitempty"`
	ReasoningEffort      string                    `json:"reasoning_effort,omitempty"`
	MaxSteps             int                       `json:"max_steps,omitempty"`
	MaxTokens            int                       `json:"max_tokens,omitempty"`
	ReadOnly             bool                      `json:"read_only,omitempty"`
	SafetyMode           hyperion.SafetyMode       `json:"safety_mode,omitempty"`
	SandboxRuntime       hyperion.SandboxRuntime   `json:"sandbox_runtime,omitempty"`
	OSSandbox            *hyperion.OSSandboxConfig `json:"os_sandbox,omitempty"`
	SynthesizeOnMaxSteps *bool                     `json:"synthesize_on_max_steps,omitempty"`
	DumpLLMRequests      bool                      `json:"dump_llm_requests,omitempty"`
	WorkspaceCaps        bool                      `json:"workspace_caps,omitempty"`
	TraceDir             string                    `json:"trace_dir,omitempty"`
	Context              hyperion.ContextPolicy    `json:"-"`
}

// SettingsStore loads and saves layered SDK Settings.
type SettingsStore interface {
	Load() (Settings, []Diagnostic, error)
	Save(Settings) error
}

type inMemorySettingsStore struct {
	mu      sync.RWMutex
	current Settings
}

// NewInMemorySettingsStore returns an isolated SettingsStore backed solely by memory.
func NewInMemorySettingsStore(initial Settings) SettingsStore {
	return &inMemorySettingsStore{current: cloneSettings(initial)}
}

func (s *inMemorySettingsStore) Load() (Settings, []Diagnostic, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneSettings(s.current), nil, nil
}

func (s *inMemorySettingsStore) Save(next Settings) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current = cloneSettings(next)
	return nil
}

type fileSettingsStore struct {
	mu      sync.Mutex
	homeDir string
	workDir string
}

// NewFileSettingsStore returns a SettingsStore that layers global settings
// (<homeDir>/.hyperion/settings.json) beneath workspace settings
// (<workDir>/.hyperion/settings.json). Missing files are skipped; invalid JSON
// layers emit non-fatal warning Diagnostics without aborting Load.
func NewFileSettingsStore(homeDir, workDir string) SettingsStore {
	return &fileSettingsStore{
		homeDir: strings.TrimSpace(homeDir),
		workDir: strings.TrimSpace(workDir),
	}
}

func (s *fileSettingsStore) Load() (Settings, []Diagnostic, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var merged Settings
	var diags []Diagnostic

	for _, path := range s.layerPaths() {
		raw, err := os.ReadFile(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			diags = append(diags, Diagnostic{
				Severity: SeverityWarning,
				Source:   path,
				Message:  fmt.Sprintf("failed to read settings file: %v", err),
				Err:      err,
			})
			continue
		}

		// Unmarshal onto a defensive clone so a malformed workspace layer cannot
		// partially overwrite previously merged global settings, while explicit
		// false values in workspace JSON still override true values from global JSON.
		candidate := cloneSettings(merged)
		if err := json.Unmarshal(raw, &candidate); err != nil {
			diags = append(diags, Diagnostic{
				Severity: SeverityWarning,
				Source:   path,
				Message:  fmt.Sprintf("invalid settings JSON: %v", err),
				Err:      err,
			})
			continue
		}
		merged = normalizeSettings(candidate)
	}

	return merged, diags, nil
}

func (s *fileSettingsStore) Save(next Settings) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	targetPath := s.saveTargetPath()
	if targetPath == "" {
		return errors.New("hyperion/sdk: settings store has no target directory")
	}

	normalized := normalizeSettings(cloneSettings(next))
	encoded, err := json.MarshalIndent(normalized, "", "  ")
	if err != nil {
		return fmt.Errorf("encode settings: %w", err)
	}
	encoded = append(encoded, '\n')

	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return fmt.Errorf("create settings dir: %w", err)
	}
	return writeFileAtomically(targetPath, encoded, 0o600)
}

func (s *fileSettingsStore) layerPaths() []string {
	var paths []string
	var globalClean string
	if s.homeDir != "" {
		globalPath := filepath.Join(s.homeDir, ".hyperion", "settings.json")
		globalClean = filepath.Clean(globalPath)
		paths = append(paths, globalPath)
	}
	if s.workDir != "" {
		workPath := filepath.Join(s.workDir, ".hyperion", "settings.json")
		if filepath.Clean(workPath) != globalClean {
			paths = append(paths, workPath)
		}
	}
	return paths
}

func (s *fileSettingsStore) saveTargetPath() string {
	if s.workDir != "" {
		return filepath.Join(s.workDir, ".hyperion", "settings.json")
	}
	if s.homeDir != "" {
		return filepath.Join(s.homeDir, ".hyperion", "settings.json")
	}
	return ""
}

func cloneSettings(s Settings) Settings {
	if s.SynthesizeOnMaxSteps != nil {
		v := *s.SynthesizeOnMaxSteps
		s.SynthesizeOnMaxSteps = &v
	}
	if s.OSSandbox != nil {
		cp := s.OSSandbox.Clone()
		s.OSSandbox = &cp
	}
	return s
}

func normalizeSettings(s Settings) Settings {
	s.DefaultProvider = strings.TrimSpace(s.DefaultProvider)
	s.DefaultModel = strings.TrimSpace(s.DefaultModel)
	s.ReasoningEffort = strings.TrimSpace(s.ReasoningEffort)
	s.TraceDir = strings.TrimSpace(s.TraceDir)
	if raw := strings.TrimSpace(string(s.SafetyMode)); raw != "" {
		if parsed, err := hyperion.ParseSafetyMode(raw); err == nil {
			s.SafetyMode = parsed
		}
	}
	if raw := strings.TrimSpace(string(s.SandboxRuntime)); raw != "" {
		if parsed, err := hyperion.ParseSandboxRuntime(raw); err == nil {
			s.SandboxRuntime = parsed
		}
	}
	if s.OSSandbox != nil {
		if normalized, err := hyperion.NormalizeOSSandboxConfig(*s.OSSandbox); err == nil {
			s.OSSandbox = &normalized
		}
	}
	return s
}

func writeFileAtomically(target string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(target), ".settings-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp settings file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp settings file: %w", err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp settings file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp settings file: %w", err)
	}
	if err := os.Rename(tmpName, target); err != nil {
		return fmt.Errorf("rename settings file: %w", err)
	}
	cleanup = false
	return nil
}
