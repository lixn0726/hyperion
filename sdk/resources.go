package sdk

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"hydrion"
	"hydrion/model"
)

const (
	resourcesExtensionName = "sdk.resources"
	maxSkillDocBytes       = 256 * 1024
)

// SkillDoc represents a static markdown skill document loaded from inline config or disk.
type SkillDoc struct {
	Name        string
	Description string
	Path        string
	Content     string
}

// LoadedResources aggregates prompt sections, skills, extensions, MCP server configs,
// and non-fatal diagnostics gathered by a ResourceLoader before session creation.
type LoadedResources struct {
	SystemPromptSections []string
	SessionEnvSections   []string
	Skills               []SkillDoc
	Extensions           []hydrion.Extension
	MCPServers           []hydrion.MCPServerConfig
	Diagnostics          []Diagnostic
}

// ResourceLoader discovers and prepares session resources for a workspace.
type ResourceLoader interface {
	Load(ctx context.Context, workDir string) (LoadedResources, error)
}

// DefaultResourceLoader loads inline prompt sections, skills, skill markdown files/dirs,
// extensions, and MCP server configurations from config files and flag specs.
type DefaultResourceLoader struct {
	AppendSystemPrompt []string
	AppendSessionEnv   []string
	Skills             []SkillDoc
	SkillPaths         []string // Optional markdown files or directories to load
	Extensions         []hydrion.Extension
	MCPConfigs         []hydrion.MCPServerConfig
	MCPConfigFile      string
	MCPFlagSpecs       []string
}

var _ ResourceLoader = (*DefaultResourceLoader)(nil)

// Load resolves all configured resources deterministically. Missing or unreadable
// optional skill paths are reported as warning Diagnostics rather than fatal errors.
func (l *DefaultResourceLoader) Load(ctx context.Context, workDir string) (LoadedResources, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return LoadedResources{}, err
		}
	}
	if l == nil {
		return LoadedResources{}, nil
	}

	var res LoadedResources
	res.SystemPromptSections = filterNonEmptySections(l.AppendSystemPrompt)
	res.SessionEnvSections = filterNonEmptySections(l.AppendSessionEnv)

	for _, skill := range l.Skills {
		if normalized, ok := normalizeSkillDoc(skill); ok {
			res.Skills = append(res.Skills, normalized)
		}
	}

	for _, rawPath := range l.SkillPaths {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return LoadedResources{}, err
			}
		}
		trimmed := strings.TrimSpace(rawPath)
		if trimmed == "" {
			continue
		}
		resolvedPath := resolveResourcePath(workDir, trimmed)
		loadedSkills, diags := loadSkillsFromPath(resolvedPath)
		res.Skills = append(res.Skills, loadedSkills...)
		res.Diagnostics = append(res.Diagnostics, diags...)
	}

	for _, ext := range l.Extensions {
		if ext != nil {
			res.Extensions = append(res.Extensions, ext)
		}
	}

	for _, cfg := range l.MCPConfigs {
		res.MCPServers = append(res.MCPServers, cloneMCPServerConfig(cfg))
	}

	mcpConfigFile := resolveExistingResourcePath(workDir, strings.TrimSpace(l.MCPConfigFile))
	loadedMCP, err := LoadMCPServerConfigs(mcpConfigFile, l.MCPFlagSpecs)
	if err != nil {
		return LoadedResources{}, err
	}
	res.MCPServers = append(res.MCPServers, loadedMCP...)

	return res, nil
}

type resourcesExtension struct {
	systemSection     string
	sessionEnvSection string
}

var (
	_ hydrion.Extension         = (*resourcesExtension)(nil)
	_ hydrion.PromptContributor = (*resourcesExtension)(nil)
)

// NewResourcesExtension adapts LoadedResources into a cache-safe PromptContributor
// Extension whose prompt sections are frozen at construction time.
func NewResourcesExtension(res LoadedResources) hydrion.Extension {
	return &resourcesExtension{
		systemSection:     buildResourcesSystemSection(res.SystemPromptSections, res.Skills),
		sessionEnvSection: strings.Join(filterNonEmptySections(res.SessionEnvSections), "\n\n"),
	}
}

func (e *resourcesExtension) Name() string           { return resourcesExtensionName }
func (e *resourcesExtension) Tools() []model.ToolDef { return nil }
func (e *resourcesExtension) BeforeModelCall(context.Context, *hydrion.OutboundCall) error {
	return nil
}
func (e *resourcesExtension) AfterModelCall(context.Context, model.Response, time.Time) error {
	return nil
}
func (e *resourcesExtension) Close(context.Context) error     { return nil }
func (e *resourcesExtension) SystemPromptSection() string     { return e.systemSection }
func (e *resourcesExtension) SessionEnvSection(string) string { return e.sessionEnvSection }

func buildResourcesSystemSection(sections []string, skills []SkillDoc) string {
	parts := filterNonEmptySections(sections)
	if skillBlock := formatSkillsSection(skills); skillBlock != "" {
		parts = append(parts, skillBlock)
	}
	return strings.Join(parts, "\n\n")
}

func formatSkillsSection(skills []SkillDoc) string {
	var normalized []SkillDoc
	for _, skill := range skills {
		if doc, ok := normalizeSkillDoc(skill); ok {
			normalized = append(normalized, doc)
		}
	}
	if len(normalized) == 0 {
		return ""
	}

	var b strings.Builder
	b.WriteString("## Loaded Skills\n")
	for _, skill := range normalized {
		fmt.Fprintf(&b, "\n<skill name=%q", skill.Name)
		if skill.Description != "" {
			fmt.Fprintf(&b, " description=%q", skill.Description)
		}
		if skill.Path != "" {
			fmt.Fprintf(&b, " path=%q", skill.Path)
		}
		b.WriteString(">\n")
		b.WriteString(strings.TrimRight(skill.Content, "\n"))
		b.WriteString("\n</skill>\n")
	}
	return strings.TrimSpace(b.String())
}

func loadSkillsFromPath(path string) ([]SkillDoc, []Diagnostic) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, []Diagnostic{{
			Severity: SeverityWarning,
			Source:   path,
			Message:  fmt.Sprintf("failed to stat skill path: %v", err),
			Err:      err,
		}}
	}
	if !info.IsDir() {
		if !info.Mode().IsRegular() {
			return nil, []Diagnostic{{
				Severity: SeverityWarning,
				Source:   path,
				Message:  "skill path is not a regular file",
			}}
		}
		doc, diags := readSkillFile(path)
		if doc == nil {
			return nil, diags
		}
		return []SkillDoc{*doc}, diags
	}

	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, []Diagnostic{{
			Severity: SeverityWarning,
			Source:   path,
			Message:  fmt.Sprintf("failed to read skill directory: %v", err),
			Err:      err,
		}}
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int {
		return cmp.Compare(a.Name(), b.Name())
	})

	var docs []SkillDoc
	var diags []Diagnostic
	for _, entry := range entries {
		entryPath := filepath.Join(path, entry.Name())
		if entry.IsDir() {
			nestedSkill := filepath.Join(entryPath, "SKILL.md")
			nestedInfo, statErr := os.Stat(nestedSkill)
			if statErr != nil || !nestedInfo.Mode().IsRegular() {
				continue
			}
			doc, fileDiags := readSkillFile(nestedSkill)
			diags = append(diags, fileDiags...)
			if doc != nil {
				docs = append(docs, *doc)
			}
			continue
		}
		if !strings.EqualFold(filepath.Ext(entry.Name()), ".md") {
			continue
		}
		doc, fileDiags := readSkillFile(entryPath)
		diags = append(diags, fileDiags...)
		if doc != nil {
			docs = append(docs, *doc)
		}
	}
	return docs, diags
}

func readSkillFile(path string) (*SkillDoc, []Diagnostic) {
	f, err := os.Open(path)
	if err != nil {
		return nil, []Diagnostic{{
			Severity: SeverityWarning,
			Source:   path,
			Message:  fmt.Sprintf("failed to open skill file: %v", err),
			Err:      err,
		}}
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, maxSkillDocBytes+1))
	if err != nil {
		return nil, []Diagnostic{{
			Severity: SeverityWarning,
			Source:   path,
			Message:  fmt.Sprintf("failed to read skill file: %v", err),
			Err:      err,
		}}
	}

	var diags []Diagnostic
	if len(raw) > maxSkillDocBytes {
		raw = raw[:maxSkillDocBytes]
		diags = append(diags, Diagnostic{
			Severity: SeverityWarning,
			Source:   path,
			Message:  fmt.Sprintf("skill file truncated at %d bytes", maxSkillDocBytes),
		})
	}

	doc := parseSkillMarkdown(path, string(raw))
	normalized, ok := normalizeSkillDoc(doc)
	if !ok {
		return nil, diags
	}
	return &normalized, diags
}

func parseSkillMarkdown(path, raw string) SkillDoc {
	name, desc, body := parseSkillFrontmatter(raw)
	if name == "" {
		name = deriveSkillNameFromPath(path)
	}
	return SkillDoc{
		Name:        name,
		Description: desc,
		Path:        path,
		Content:     strings.TrimSpace(body),
	}
}

func parseSkillFrontmatter(raw string) (name, description, body string) {
	trimmedRaw := strings.TrimPrefix(raw, "\ufeff")
	normalized := strings.ReplaceAll(trimmedRaw, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	if len(lines) < 3 || strings.TrimSpace(lines[0]) != "---" {
		return "", "", trimmedRaw
	}
	endIdx := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			endIdx = i
			break
		}
	}
	if endIdx < 0 {
		return "", "", trimmedRaw
	}

	for _, line := range lines[1:endIdx] {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(k))
		val := unquoteTOMLValue(strings.TrimSpace(v))
		switch key {
		case "name":
			name = strings.TrimSpace(val)
		case "description":
			description = strings.TrimSpace(val)
		}
	}
	body = strings.Join(lines[endIdx+1:], "\n")
	return name, description, body
}

func deriveSkillNameFromPath(path string) string {
	base := filepath.Base(path)
	if strings.EqualFold(base, "SKILL.md") {
		parent := filepath.Base(filepath.Dir(path))
		if parent != "" && parent != "." && parent != string(filepath.Separator) {
			return parent
		}
	}
	ext := filepath.Ext(base)
	trimmed := strings.TrimSuffix(base, ext)
	if trimmed != "" {
		return trimmed
	}
	return "skill"
}

func normalizeSkillDoc(skill SkillDoc) (SkillDoc, bool) {
	skill.Content = strings.TrimSpace(skill.Content)
	skill.Description = strings.TrimSpace(skill.Description)
	skill.Path = strings.TrimSpace(skill.Path)
	skill.Name = strings.TrimSpace(skill.Name)
	if skill.Content == "" {
		return SkillDoc{}, false
	}
	if skill.Name == "" {
		if skill.Path != "" {
			skill.Name = deriveSkillNameFromPath(skill.Path)
		} else {
			skill.Name = "skill"
		}
	}
	return skill, true
}

func filterNonEmptySections(sections []string) []string {
	var out []string
	for _, s := range sections {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func resolveResourcePath(workDir, rawPath string) string {
	if filepath.IsAbs(rawPath) || strings.TrimSpace(workDir) == "" {
		return rawPath
	}
	return filepath.Join(workDir, rawPath)
}

func resolveExistingResourcePath(workDir, rawPath string) string {
	if rawPath == "" || filepath.IsAbs(rawPath) || strings.TrimSpace(workDir) == "" {
		return rawPath
	}
	candidate := filepath.Join(workDir, rawPath)
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}
	return rawPath
}

func cloneMCPServerConfig(cfg hydrion.MCPServerConfig) hydrion.MCPServerConfig {
	cfg.Args = slices.Clone(cfg.Args)
	if cfg.Env != nil {
		cfg.Env = maps.Clone(cfg.Env)
	}
	return cfg
}
