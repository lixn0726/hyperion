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
	"unicode/utf8"

	"hyperion"
	"hyperion/internal/frontmatter"
	"hyperion/model"
)

const (
	resourcesExtensionName  = "sdk.resources"
	maxSkillDocBytes        = 256 * 1024
	maxSkillFrontmatterRead = 64 * 1024
	maxSkillDescRunes       = 160
)

// SkillDoc represents a static markdown skill document loaded from inline config or disk.
type SkillDoc struct {
	Name        string
	Description string
	Path        string
	Content     string
	// InlineInSystemPrompt explicitly opts a file-backed skill into inlining its full Content
	// into the system prompt. When false (default), file-backed skills render as a compact
	// <available_skills> index for progressive on-demand loading.
	InlineInSystemPrompt bool
}

// LoadedResources aggregates prompt overrides/sections, skills, extensions, MCP server configs,
// and non-fatal diagnostics gathered by a ResourceLoader before session creation.
type LoadedResources struct {
	SystemPromptPrefixOverride string
	SystemPromptSections       []string
	SessionEnvSections         []string
	Skills                     []SkillDoc
	Extensions                 []hyperion.Extension
	MCPServers                 []hyperion.MCPServerConfig
	Diagnostics                []Diagnostic
}

// ResourceLoader discovers and prepares session resources for a workspace.
type ResourceLoader interface {
	Load(ctx context.Context, workDir string) (LoadedResources, error)
}

// DefaultResourceLoader loads prompt prefix overrides, inline prompt sections, skills,
// skill markdown files/dirs, extensions, and MCP server configurations from config files and flag specs.
type DefaultResourceLoader struct {
	SystemPromptPrefixOverride string
	AppendSystemPrompt         []string
	AppendSessionEnv           []string
	Skills                     []SkillDoc
	SkillPaths                 []string // Optional markdown files or directories to load
	InlineSkillsInSystemPrompt bool     // Opt-in: read & inline full SkillPaths bodies into system prompt
	Extensions                 []hyperion.Extension
	MCPConfigs                 []hyperion.MCPServerConfig
	MCPConfigFile              string
	MCPFlagSpecs               []string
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
	res.SystemPromptPrefixOverride = strings.TrimSpace(l.SystemPromptPrefixOverride)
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
		resolvedPath := canonicalSkillPath(resolveResourcePath(workDir, trimmed))
		loadedSkills, diags := loadSkillsFromPath(resolvedPath, l.InlineSkillsInSystemPrompt)
		res.Skills = append(res.Skills, loadedSkills...)
		res.Diagnostics = append(res.Diagnostics, diags...)
	}

	for _, ext := range l.Extensions {
		if ext != nil {
			res.Extensions = append(res.Extensions, ext)
		}
	}

	explicitMCPs, err := loadExplicitMCPConfigs(workDir, l.MCPConfigs, l.MCPConfigFile, l.MCPFlagSpecs)
	if err != nil {
		return LoadedResources{}, err
	}
	res.MCPServers = append(res.MCPServers, explicitMCPs...)

	return res, nil
}

func loadExplicitMCPConfigs(workDir string, inline []hyperion.MCPServerConfig, configFile string, flagSpecs []string) ([]hyperion.MCPServerConfig, error) {
	out := make([]hyperion.MCPServerConfig, 0, len(inline)+len(flagSpecs))
	for _, cfg := range inline {
		out = append(out, cloneMCPServerConfig(cfg))
	}
	resolvedFile := resolveExistingResourcePath(workDir, strings.TrimSpace(configFile))
	loadedMCP, err := LoadMCPServerConfigs(resolvedFile, flagSpecs)
	if err != nil {
		return nil, err
	}
	out = append(out, loadedMCP...)
	return out, nil
}

type resourcesExtension struct {
	systemSection     string
	sessionEnvSection string
}

var (
	_ hyperion.Extension         = (*resourcesExtension)(nil)
	_ hyperion.PromptContributor = (*resourcesExtension)(nil)
)

// NewResourcesExtension adapts LoadedResources into a cache-safe PromptContributor
// Extension whose prompt sections are frozen at construction time.
func NewResourcesExtension(res LoadedResources) hyperion.Extension {
	return &resourcesExtension{
		systemSection:     buildResourcesSystemSection(res.SystemPromptSections, res.Skills),
		sessionEnvSection: strings.Join(filterNonEmptySections(res.SessionEnvSections), "\n\n"),
	}
}

func (e *resourcesExtension) Name() string           { return resourcesExtensionName }
func (e *resourcesExtension) Tools() []model.ToolDef { return nil }
func (e *resourcesExtension) BeforeModelCall(context.Context, *hyperion.OutboundCall) error {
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

// FormatAvailableSkillsIndex formats normalized file-backed skills into a compact
// <available_skills> index for progressive on-demand loading via readSpan.
func FormatAvailableSkillsIndex(skills []SkillDoc) string {
	var entries []SkillDoc
	for _, skill := range skills {
		doc, ok := normalizeSkillDoc(skill)
		if !ok || doc.Path == "" {
			continue
		}
		entries = append(entries, doc)
	}
	if len(entries) == 0 {
		return ""
	}

	var b strings.Builder
	b.WriteString("<available_skills>\n")
	b.WriteString("When a task matches a skill below, read its SKILL.md with readSpan before proceeding.\n")
	for _, skill := range entries {
		desc := compactSkillDescription(skill.Description, maxSkillDescRunes)
		if desc != "" {
			fmt.Fprintf(&b, "- %s: %s (path: %s)\n", skill.Name, desc, skill.Path)
		} else {
			fmt.Fprintf(&b, "- %s (path: %s)\n", skill.Name, skill.Path)
		}
	}
	b.WriteString("</available_skills>")
	return b.String()
}

func formatSkillsSection(skills []SkillDoc) string {
	var indexed []SkillDoc
	var inlined []SkillDoc
	for _, skill := range skills {
		doc, ok := normalizeSkillDoc(skill)
		if !ok {
			continue
		}
		if doc.Path != "" && !doc.InlineInSystemPrompt {
			indexed = append(indexed, doc)
		} else {
			inlined = append(inlined, doc)
		}
	}

	var parts []string
	if indexBlock := FormatAvailableSkillsIndex(indexed); indexBlock != "" {
		parts = append(parts, indexBlock)
	}
	if inlinedBlock := formatInlinedSkillsBlock(inlined); inlinedBlock != "" {
		parts = append(parts, inlinedBlock)
	}
	return strings.Join(parts, "\n\n")
}

func formatInlinedSkillsBlock(skills []SkillDoc) string {
	if len(skills) == 0 {
		return ""
	}

	var b strings.Builder
	b.WriteString("## Loaded Skills\n")
	for _, skill := range skills {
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

func compactSkillDescription(desc string, maxRunes int) string {
	singleLine := strings.Join(strings.Fields(desc), " ")
	if singleLine == "" || maxRunes <= 0 {
		return singleLine
	}
	runes := []rune(singleLine)
	if len(runes) <= maxRunes {
		return singleLine
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return strings.TrimSpace(string(runes[:maxRunes-3])) + "..."
}

func canonicalSkillPath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return filepath.Clean(path)
}

func loadSkillsFromPath(path string, inlineContent bool) ([]SkillDoc, []Diagnostic) {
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
		doc, diags := readSkillFile(path, inlineContent)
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
			doc, fileDiags := readSkillFile(nestedSkill, inlineContent)
			diags = append(diags, fileDiags...)
			if doc != nil {
				docs = append(docs, *doc)
			}
			continue
		}
		if !strings.EqualFold(filepath.Ext(entry.Name()), ".md") {
			continue
		}
		doc, fileDiags := readSkillFile(entryPath, inlineContent)
		diags = append(diags, fileDiags...)
		if doc != nil {
			docs = append(docs, *doc)
		}
	}
	return docs, diags
}

func readSkillFile(path string, inlineContent bool) (*SkillDoc, []Diagnostic) {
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

	if !inlineContent {
		raw, readErr := io.ReadAll(io.LimitReader(f, maxSkillFrontmatterRead))
		if readErr != nil {
			return nil, []Diagnostic{{
				Severity: SeverityWarning,
				Source:   path,
				Message:  fmt.Sprintf("failed to read skill file: %v", readErr),
				Err:      readErr,
			}}
		}
		name, desc, _ := frontmatter.ParseSkill(string(raw))
		doc := SkillDoc{
			Name:                 name,
			Description:          desc,
			Path:                 path,
			Content:              "",
			InlineInSystemPrompt: false,
		}
		normalized, ok := normalizeSkillDoc(doc)
		if !ok {
			return nil, nil
		}
		return &normalized, nil
	}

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
		raw = trimUTF8Bytes(raw, maxSkillDocBytes)
		diags = append(diags, Diagnostic{
			Severity: SeverityWarning,
			Source:   path,
			Message:  fmt.Sprintf("skill file truncated at %d bytes", maxSkillDocBytes),
		})
	}

	doc := parseSkillMarkdown(path, string(raw))
	doc.InlineInSystemPrompt = true
	normalized, ok := normalizeSkillDoc(doc)
	if !ok {
		return nil, diags
	}
	return &normalized, diags
}

func trimUTF8Bytes(raw []byte, maxBytes int) []byte {
	if maxBytes <= 0 {
		return nil
	}
	if len(raw) <= maxBytes {
		return raw
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(raw[cut]) {
		cut--
	}
	return raw[:cut]
}

func parseSkillMarkdown(path, raw string) SkillDoc {
	name, desc, body := frontmatter.ParseSkill(raw)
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
	indexOnly := skill.Path != "" && !skill.InlineInSystemPrompt
	if !indexOnly && skill.Content == "" {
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

// DiscoverLocalMCPConfigs discovers optional MCP server configs from
// <homeDir>/.hyperion/mcp.json and <workDir>/.hyperion/mcp.json (workspace overrides global).
// Missing files are skipped; read/parse errors emit warning Diagnostics instead of failing.
func DiscoverLocalMCPConfigs(homeDir, workDir string) ([]hyperion.MCPServerConfig, []Diagnostic) {
	var paths []string
	var globalClean string
	if h := strings.TrimSpace(homeDir); h != "" {
		gp := filepath.Join(h, ".hyperion", "mcp.json")
		globalClean = filepath.Clean(gp)
		paths = append(paths, gp)
	}
	if w := strings.TrimSpace(workDir); w != "" {
		wp := filepath.Join(w, ".hyperion", "mcp.json")
		if filepath.Clean(wp) != globalClean {
			paths = append(paths, wp)
		}
	}

	var layers [][]hyperion.MCPServerConfig
	var diags []Diagnostic
	for _, path := range paths {
		if _, statErr := os.Stat(path); statErr != nil {
			if os.IsNotExist(statErr) {
				continue
			}
			diags = append(diags, Diagnostic{
				Severity: SeverityWarning,
				Source:   path,
				Message:  fmt.Sprintf("failed to stat mcp config: %v", statErr),
				Err:      statErr,
			})
			continue
		}
		cfgs, loadErr := hyperion.LoadMCPConfigFile(path)
		if loadErr != nil {
			diags = append(diags, Diagnostic{
				Severity: SeverityWarning,
				Source:   path,
				Message:  fmt.Sprintf("failed to load mcp config: %v", loadErr),
				Err:      loadErr,
			})
			continue
		}
		for i := range cfgs {
			cfgs[i].SkipOnConnectError = true
		}
		layers = append(layers, cfgs)
	}
	return mergeMCPServerConfigs(layers...), diags
}

func mergeMCPServerConfigs(layers ...[]hyperion.MCPServerConfig) []hyperion.MCPServerConfig {
	byName := make(map[string]hyperion.MCPServerConfig)
	for _, layer := range layers {
		for _, cfg := range layer {
			name := strings.TrimSpace(cfg.Name)
			if name == "" || cfg.Disabled {
				continue
			}
			cp := cloneMCPServerConfig(cfg)
			cp.Name = name
			byName[name] = cp
		}
	}
	if len(byName) == 0 {
		return nil
	}
	names := slices.Sorted(maps.Keys(byName))
	out := make([]hyperion.MCPServerConfig, 0, len(names))
	for _, name := range names {
		out = append(out, byName[name])
	}
	return out
}

func cloneMCPServerConfig(cfg hyperion.MCPServerConfig) hyperion.MCPServerConfig {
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
