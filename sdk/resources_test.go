package sdk

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"hyperion"
)

func TestDefaultResourceLoaderLoad(t *testing.T) {
	t.Run("nil loader and canceled context", func(t *testing.T) {
		var nilLoader *DefaultResourceLoader
		res, err := nilLoader.Load(context.Background(), t.TempDir())
		if err != nil || len(res.Skills) != 0 || len(res.MCPServers) != 0 {
			t.Fatalf("unexpected nil loader result: res=%+v err=%v", res, err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := (&DefaultResourceLoader{}).Load(ctx, t.TempDir()); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})

	t.Run("prompts skills frontmatter dirs missing paths and MCP configs", func(t *testing.T) {
		workDir := t.TempDir()

		// Single markdown file with BOM + YAML frontmatter.
		writeSDKTestFile(t, filepath.Join(workDir, "docs", "deploy.md"),
			"\ufeff---\nname: deploy-guide\ndescription: \"How to deploy: safely\"\n---\nRun tests before deploy.\n")

		// Skill directory containing flat *.md, <subdir>/SKILL.md with block scalar description, + non-md file (ignored).
		writeSDKTestFile(t, filepath.Join(workDir, "skills", "alpha.md"), "# Alpha\nAlways check exit codes.")
		writeSDKTestFile(t, filepath.Join(workDir, "skills", "beta-tool", "SKILL.md"), "---\ndescription: >-\n  Beta helper\n  with folded description\n---\nUse beta carefully.")
		writeSDKTestFile(t, filepath.Join(workDir, "skills", "ignore.txt"), "not markdown")

		// MCP config file.
		writeSDKTestFile(t, filepath.Join(workDir, "mcp.json"), `{
  "mcpServers": {
    "beta": { "command": "node", "args": ["beta.js"] },
    "alpha": { "command": "/usr/bin/alpha" }
  }
}`)

		ext := ToolFunc("ping", "Ping tool", nil, nil)
		loader := &DefaultResourceLoader{
			SystemPromptPrefixOverride: "  Custom prefix persona  ",
			AppendSystemPrompt:         []string{"  Rule 1  ", "", "   ", "Rule 2"},
			AppendSessionEnv:           []string{"env: staging", "  "},
			Skills: []SkillDoc{
				{Name: "inline-skill", Description: "Inline", Content: "Follow inline conventions."},
				{Name: "empty-ignored", Content: "   "},
			},
			SkillPaths: []string{
				"docs/deploy.md",
				"skills",
				"does-not-exist.md",
			},
			Extensions:    []hyperion.Extension{nil, ext},
			MCPConfigs:    []hyperion.MCPServerConfig{{Name: "inline", Command: "echo", Args: []string{"hi"}}},
			MCPConfigFile: "mcp.json",
			MCPFlagSpecs:  []string{"gamma=python3 -m gamma --stdio"},
		}

		res, err := loader.Load(context.Background(), workDir)
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}

		if res.SystemPromptPrefixOverride != "Custom prefix persona" {
			t.Fatalf("unexpected SystemPromptPrefixOverride: %q", res.SystemPromptPrefixOverride)
		}
		if len(res.SystemPromptSections) != 2 || res.SystemPromptSections[0] != "Rule 1" || res.SystemPromptSections[1] != "Rule 2" {
			t.Fatalf("unexpected SystemPromptSections: %+v", res.SystemPromptSections)
		}
		if len(res.SessionEnvSections) != 1 || res.SessionEnvSections[0] != "env: staging" {
			t.Fatalf("unexpected SessionEnvSections: %+v", res.SessionEnvSections)
		}
		if len(res.Extensions) != 1 || res.Extensions[0].Name() != "tool.ping" {
			t.Fatalf("unexpected Extensions: %+v", res.Extensions)
		}
		if len(res.Diagnostics) != 1 || res.Diagnostics[0].Severity != SeverityWarning {
			t.Fatalf("expected 1 warning diagnostic for missing skill path, got %+v", res.Diagnostics)
		}

		// Skills order: inline-skill (in-memory), deploy-guide, alpha, beta-tool (file-backed progressive index).
		if len(res.Skills) != 4 {
			t.Fatalf("expected 4 skills, got %d: %+v", len(res.Skills), res.Skills)
		}
		if res.Skills[0].Name != "inline-skill" || res.Skills[0].Content != "Follow inline conventions." {
			t.Fatalf("unexpected inline skill: %+v", res.Skills[0])
		}
		if res.Skills[1].Name != "deploy-guide" || res.Skills[1].Description != "How to deploy: safely" ||
			res.Skills[2].Name != "alpha" ||
			res.Skills[3].Name != "beta-tool" || res.Skills[3].Description != "Beta helper with folded description" {
			t.Fatalf("unexpected file-backed skills: %+v", res.Skills[1:])
		}
		for _, s := range res.Skills[1:] {
			if s.InlineInSystemPrompt {
				t.Fatalf("expected default SkillPaths to use progressive index mode, got InlineInSystemPrompt=true for %+v", s)
			}
			if s.Content != "" {
				t.Fatalf("expected empty Content in progressive index mode for %+v", s)
			}
			if !filepath.IsAbs(s.Path) {
				t.Fatalf("expected absolute Path for file-backed skill, got %q", s.Path)
			}
		}

		// MCP servers order: inline, alpha, beta, gamma.
		if len(res.MCPServers) != 4 ||
			res.MCPServers[0].Name != "inline" ||
			res.MCPServers[1].Name != "alpha" ||
			res.MCPServers[2].Name != "beta" ||
			res.MCPServers[3].Name != "gamma" {
			t.Fatalf("unexpected MCPServers: %+v", res.MCPServers)
		}
	})

	t.Run("oversized skill file index-only vs inline truncation warning and invalid MCP spec errors", func(t *testing.T) {
		workDir := t.TempDir()
		huge := "---\nname: huge-skill\ndescription: Large body skill\n---\n" + strings.Repeat("a", maxSkillDocBytes+64)
		writeSDKTestFile(t, filepath.Join(workDir, "huge.md"), huge)

		// Default progressive index mode: reads metadata only, no body, no truncation warning.
		idxRes, err := (&DefaultResourceLoader{SkillPaths: []string{"huge.md"}}).Load(context.Background(), workDir)
		if err != nil {
			t.Fatalf("Load huge skill (index mode) failed: %v", err)
		}
		if len(idxRes.Skills) != 1 || idxRes.Skills[0].Name != "huge-skill" || idxRes.Skills[0].Description != "Large body skill" ||
			idxRes.Skills[0].Content != "" || idxRes.Skills[0].InlineInSystemPrompt {
			t.Fatalf("unexpected index-only huge skill: %+v", idxRes.Skills)
		}
		if len(idxRes.Diagnostics) != 0 {
			t.Fatalf("expected 0 diagnostics in index-only mode, got %+v", idxRes.Diagnostics)
		}

		// Explicit InlineSkillsInSystemPrompt: true reads bounded body and emits truncation diagnostic.
		hugeBodyOnly := strings.Repeat("a", maxSkillDocBytes+64)
		writeSDKTestFile(t, filepath.Join(workDir, "huge-raw.md"), hugeBodyOnly)

		inlineRes, err := (&DefaultResourceLoader{
			SkillPaths:                 []string{"huge-raw.md"},
			InlineSkillsInSystemPrompt: true,
		}).Load(context.Background(), workDir)
		if err != nil {
			t.Fatalf("Load huge skill (inline mode) failed: %v", err)
		}
		if len(inlineRes.Skills) != 1 || !inlineRes.Skills[0].InlineInSystemPrompt || len(inlineRes.Skills[0].Content) != maxSkillDocBytes {
			t.Fatalf("expected inlined truncated skill of %d bytes, got %+v", maxSkillDocBytes, inlineRes.Skills)
		}
		if len(inlineRes.Diagnostics) != 1 || !strings.Contains(inlineRes.Diagnostics[0].Message, "truncated") {
			t.Fatalf("expected truncation diagnostic, got %+v", inlineRes.Diagnostics)
		}

		if _, err := (&DefaultResourceLoader{MCPFlagSpecs: []string{"bad-spec-no-equals"}}).Load(context.Background(), workDir); err == nil {
			t.Fatal("expected error for invalid MCP flag spec")
		}
	})
}

func TestNewResourcesExtensionCacheSafePromptContributor(t *testing.T) {
	// Empty resources produce zero prompt drift.
	emptyReg, err := hyperion.NewExtensionRegistry(NewResourcesExtension(LoadedResources{}))
	if err != nil {
		t.Fatalf("NewExtensionRegistry(empty): %v", err)
	}
	if secs := emptyReg.SystemPromptSections(); len(secs) != 0 {
		t.Fatalf("expected no system prompt sections for empty resources, got %+v", secs)
	}
	if secs := emptyReg.SessionEnvSections("/tmp"); len(secs) != 0 {
		t.Fatalf("expected no session env sections for empty resources, got %+v", secs)
	}

	res := LoadedResources{
		SystemPromptSections: []string{"Section A", "Section B"},
		SessionEnvSections:   []string{"Env Note 1"},
		Skills: []SkillDoc{
			// File-backed default (InlineInSystemPrompt=false): indexed in <available_skills>, body NOT inlined.
			{Name: "tdd", Description: "Write tests first", Path: "/skills/tdd/SKILL.md", Content: "SECRET_PROGRESSIVE_BODY"},
			// File-backed with no description: index omits ": ".
			{Path: "/skills/minimal/SKILL.md"},
			// File-backed explicit opt-in (InlineInSystemPrompt=true): body inlined in ## Loaded Skills.
			{Name: "inline-file", Description: "Inlined file skill", Path: "/skills/inline.md", Content: "Inlined file instructions.", InlineInSystemPrompt: true},
			// Pathless in-memory skill: body inlined in ## Loaded Skills.
			{Name: "memory-rule", Description: "In-memory", Content: "Red -> Green -> Refactor"},
		},
	}
	ext := NewResourcesExtension(res)

	// Mutating original LoadedResources after constructing extension must NOT change output.
	res.SystemPromptSections[0] = "MUTATED"
	res.SessionEnvSections[0] = "MUTATED_ENV"
	res.Skills[0].Description = "MUTATED_DESC"
	res.Skills[3].Content = "MUTATED_SKILL"

	reg, err := hyperion.NewExtensionRegistry(ext)
	if err != nil {
		t.Fatalf("NewExtensionRegistry: %v", err)
	}

	sysSecs := reg.SystemPromptSections()
	if len(sysSecs) != 1 {
		t.Fatalf("expected 1 combined system prompt section, got %+v", sysSecs)
	}
	for _, want := range []string{
		"Section A",
		"Section B",
		"<available_skills>",
		"When a task matches a skill below, read its SKILL.md with readSpan before proceeding.",
		"- tdd: Write tests first (path: /skills/tdd/SKILL.md)",
		"- minimal (path: /skills/minimal/SKILL.md)",
		"</available_skills>",
		"## Loaded Skills",
		`<skill name="inline-file" description="Inlined file skill" path="/skills/inline.md">`,
		"Inlined file instructions.",
		`<skill name="memory-rule" description="In-memory">`,
		"Red -> Green -> Refactor",
	} {
		if !strings.Contains(sysSecs[0], want) {
			t.Fatalf("system prompt section missing %q:\n%s", want, sysSecs[0])
		}
	}
	if strings.Contains(sysSecs[0], "SECRET_PROGRESSIVE_BODY") {
		t.Fatalf("progressive file-backed skill body must NOT be inlined:\n%s", sysSecs[0])
	}
	if strings.Contains(sysSecs[0], "MUTATED") {
		t.Fatalf("system prompt section mutated after construction:\n%s", sysSecs[0])
	}

	envSecs := reg.SessionEnvSections("/work")
	if len(envSecs) != 1 || envSecs[0] != "Env Note 1" {
		t.Fatalf("unexpected SessionEnvSections: %+v", envSecs)
	}

	// Deterministic across repeated calls (KV-cache stability).
	if reg.SystemPromptSections()[0] != sysSecs[0] {
		t.Fatal("SystemPromptSection is non-deterministic across calls")
	}
	if err := reg.BeforeModelCall(context.Background(), &hyperion.OutboundCall{}); err != nil {
		t.Fatalf("BeforeModelCall failed: %v", err)
	}
	if err := reg.Close(context.Background()); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}

func TestFormatAvailableSkillsIndexCompaction(t *testing.T) {
	if got := FormatAvailableSkillsIndex(nil); got != "" {
		t.Fatalf("expected empty index for nil slice, got %q", got)
	}
	if got := FormatAvailableSkillsIndex([]SkillDoc{{Name: "mem-only", Content: "body"}}); got != "" {
		t.Fatalf("expected pathless skills to be omitted from index, got %q", got)
	}

	longDesc := strings.Repeat("word ", 50) // > 160 runes with spaces
	got := FormatAvailableSkillsIndex([]SkillDoc{
		{Name: "long", Description: "  line1\n\tline2  " + longDesc, Path: "/abs/long/SKILL.md"},
	})
	if !strings.HasPrefix(got, "<available_skills>\n") || !strings.HasSuffix(got, "</available_skills>") {
		t.Fatalf("unexpected wrapper:\n%s", got)
	}
	lines := strings.Split(got, "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 lines (open, hint, 1 bullet, close), got %d:\n%s", len(lines), got)
	}
	bullet := lines[2]
	if !strings.HasPrefix(bullet, "- long: line1 line2 ") || !strings.Contains(bullet, "... (path: /abs/long/SKILL.md)") {
		t.Fatalf("expected compacted & ellipsis-truncated bullet, got %q", bullet)
	}
}

func TestDiscoverLocalMCPConfigsMergeAndWarnings(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()

	writeSDKTestFile(t, filepath.Join(home, ".hyperion", "mcp.json"), `{
  "mcpServers": {
    "shared": { "command": "global-cmd", "args": ["g"] },
    "global_only": { "url": "https://global.example.com/mcp" }
  }
}`)
	writeSDKTestFile(t, filepath.Join(work, ".hyperion", "mcp.json"), `{
  "mcpServers": {
    "shared": { "command": "work-cmd", "args": ["w"] },
    "disabled_ws": { "command": "nope", "disabled": true }
  }
}`)

	cfgs, diags := DiscoverLocalMCPConfigs(home, work)
	if len(diags) != 0 {
		t.Fatalf("expected 0 diagnostics, got %+v", diags)
	}
	if len(cfgs) != 2 {
		t.Fatalf("expected 2 merged configs, got %d (%+v)", len(cfgs), cfgs)
	}
	if cfgs[0].Name != "global_only" || cfgs[0].Transport != "http" || !cfgs[0].SkipOnConnectError {
		t.Fatalf("unexpected global_only config: %+v", cfgs[0])
	}
	if cfgs[1].Name != "shared" || cfgs[1].Command != "work-cmd" || !cfgs[1].SkipOnConnectError {
		t.Fatalf("expected workspace override for shared, got: %+v", cfgs[1])
	}

	badWork := t.TempDir()
	writeSDKTestFile(t, filepath.Join(badWork, ".hyperion", "mcp.json"), `{invalid-json`)
	badCfgs, badDiags := DiscoverLocalMCPConfigs("", badWork)
	if len(badCfgs) != 0 || len(badDiags) != 1 || badDiags[0].Severity != SeverityWarning {
		t.Fatalf("expected non-fatal warning diagnostic on bad mcp.json, got cfgs=%+v diags=%+v", badCfgs, badDiags)
	}
}
