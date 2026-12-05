package magpie

import (
	"cmp"
	"context"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"hyperion"
	"hyperion/internal/frontmatter"
	"hyperion/sdk"
)

const (
	maxSkillBodyBytes       = 256 * 1024
	maxSkillFrontmatterRead = 64 * 1024
)

type skillRoot struct {
	dir    string
	source string
}

type skillIndexResourceLoader struct {
	skills     []sdk.SkillDoc
	mcpServers []hyperion.MCPServerConfig
}

var _ sdk.ResourceLoader = (*skillIndexResourceLoader)(nil)

func newSkillIndexResourceLoader(skills []SkillEntry, mcpServers ...hyperion.MCPServerConfig) sdk.ResourceLoader {
	var skillDocs []sdk.SkillDoc
	if len(skills) > 0 {
		skillDocs = make([]sdk.SkillDoc, 0, len(skills))
		for _, s := range skills {
			skillDocs = append(skillDocs, sdk.SkillDoc{
				Name:                 s.Name,
				Description:          s.Description,
				Path:                 s.Path,
				Content:              "",
				InlineInSystemPrompt: false,
			})
		}
	}
	var cloned []hyperion.MCPServerConfig
	if len(mcpServers) > 0 {
		cloned = make([]hyperion.MCPServerConfig, 0, len(mcpServers))
		for _, cfg := range mcpServers {
			cloned = append(cloned, cloneMagpieMCPConfig(cfg))
		}
	}
	return &skillIndexResourceLoader{
		skills:     skillDocs,
		mcpServers: cloned,
	}
}

func (l *skillIndexResourceLoader) Load(ctx context.Context, _ string) (sdk.LoadedResources, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return sdk.LoadedResources{}, err
		}
	}
	if l == nil || (len(l.skills) == 0 && len(l.mcpServers) == 0) {
		return sdk.LoadedResources{}, nil
	}
	clonedSkills := slices.Clone(l.skills)
	var mcp []hyperion.MCPServerConfig
	if len(l.mcpServers) > 0 {
		mcp = make([]hyperion.MCPServerConfig, len(l.mcpServers))
		for i, cfg := range l.mcpServers {
			mcp[i] = cloneMagpieMCPConfig(cfg)
		}
	}
	return sdk.LoadedResources{
		Skills:     clonedSkills,
		MCPServers: mcp,
	}, nil
}

func cloneMagpieMCPConfig(cfg hyperion.MCPServerConfig) hyperion.MCPServerConfig {
	cfg.Args = slices.Clone(cfg.Args)
	if cfg.Env != nil {
		cfg.Env = maps.Clone(cfg.Env)
	}
	if cfg.Headers != nil {
		cfg.Headers = maps.Clone(cfg.Headers)
	}
	cfg.ExcludeTools = slices.Clone(cfg.ExcludeTools)
	return cfg
}

func discoverSkills(workDir, homeDir, configDir string, extraDirs []string) []SkillEntry {
	roots := buildSkillRoots(workDir, homeDir, configDir, extraDirs)

	seenNames := make(map[string]struct{})
	seenDirs := make(map[string]struct{})
	var skills []SkillEntry

	for _, root := range roots {
		cleanDir := filepath.Clean(root.dir)
		if _, dup := seenDirs[cleanDir]; dup {
			continue
		}
		seenDirs[cleanDir] = struct{}{}

		found := scanSkillRoot(cleanDir, root.source)
		for _, entry := range found {
			key := strings.ToLower(entry.Name)
			if _, exists := seenNames[key]; exists {
				continue
			}
			seenNames[key] = struct{}{}
			skills = append(skills, entry)
		}
	}

	slices.SortFunc(skills, func(a, b SkillEntry) int {
		if c := cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return cmp.Compare(a.Path, b.Path)
	})
	return skills
}

func buildSkillRoots(workDir, homeDir, configDir string, extraDirs []string) []skillRoot {
	var roots []skillRoot
	if workDir != "" {
		roots = append(roots,
			skillRoot{dir: filepath.Join(workDir, ".hyperion", "skills"), source: "project"},
			skillRoot{dir: filepath.Join(workDir, ".agents", "skills"), source: "project"},
		)
	}
	if configDir != "" {
		roots = append(roots, skillRoot{dir: filepath.Join(configDir, "library"), source: "magpie"})
	}
	if homeDir != "" {
		roots = append(roots,
			skillRoot{dir: filepath.Join(homeDir, ".agents", "skills"), source: "agents"},
			skillRoot{dir: filepath.Join(homeDir, ".pi", "agent", "skills"), source: "pi"},
		)
	}
	for _, raw := range extraDirs {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		resolved := expandHomePrefix(trimmed, homeDir)
		if !filepath.IsAbs(resolved) && workDir != "" {
			resolved = filepath.Join(workDir, resolved)
		}
		roots = append(roots, skillRoot{dir: resolved, source: "extra"})
	}
	return roots
}

func scanSkillRoot(rootDir, source string) []SkillEntry {
	rootInfo, err := os.Stat(rootDir)
	if err != nil || !rootInfo.IsDir() {
		return nil
	}

	entries, err := os.ReadDir(rootDir)
	if err != nil {
		return nil
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int {
		return cmp.Compare(a.Name(), b.Name())
	})

	var out []SkillEntry
	for _, entry := range entries {
		entryPath := filepath.Join(rootDir, entry.Name())
		// Use os.Stat so directory symlinks are followed and broken symlinks are skipped silently.
		entryInfo, statErr := os.Stat(entryPath)
		if statErr != nil || !entryInfo.IsDir() {
			continue
		}

		skillFile := filepath.Join(entryPath, "SKILL.md")
		fileInfo, fileErr := os.Stat(skillFile)
		if fileErr != nil || !fileInfo.Mode().IsRegular() {
			continue
		}

		absPath, absErr := filepath.Abs(skillFile)
		if absErr != nil {
			absPath = filepath.Clean(skillFile)
		}

		name, desc, ok := readSkillMetadata(absPath, entry.Name())
		if !ok {
			continue
		}
		out = append(out, SkillEntry{
			Name:        name,
			Description: desc,
			Path:        absPath,
			Source:      source,
		})
	}
	return out
}

func readSkillMetadata(skillPath, fallbackDirName string) (name, desc string, ok bool) {
	f, err := os.Open(skillPath)
	if err != nil {
		return "", "", false
	}
	defer func() { _ = f.Close() }()

	raw, err := io.ReadAll(io.LimitReader(f, maxSkillFrontmatterRead))
	if err != nil {
		return "", "", false
	}

	name, desc, _ = frontmatter.ParseSkill(string(raw))
	if name == "" {
		name = strings.TrimSpace(fallbackDirName)
	}
	if name == "" {
		return "", "", false
	}
	return name, desc, true
}

func readSkillFileBounded(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	raw, err := io.ReadAll(io.LimitReader(f, maxSkillBodyBytes+1))
	if err != nil {
		return "", err
	}

	truncated := len(raw) > maxSkillBodyBytes
	if truncated {
		raw = trimUTF8ToMaxBytes(raw, maxSkillBodyBytes)
	}
	text := strings.TrimPrefix(string(raw), "\ufeff")
	if truncated {
		text += "\n... [truncated at 256 KiB]"
	}
	return text, nil
}

func trimUTF8ToMaxBytes(b []byte, maxBytes int) []byte {
	if len(b) <= maxBytes {
		return b
	}
	b = b[:maxBytes]
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return b
}
