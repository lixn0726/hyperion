package sdk

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"hydrion"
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

		// Skill directory containing both flat *.md and <subdir>/SKILL.md + non-md file (ignored).
		writeSDKTestFile(t, filepath.Join(workDir, "skills", "alpha.md"), "# Alpha\nAlways check exit codes.")
		writeSDKTestFile(t, filepath.Join(workDir, "skills", "beta-tool", "SKILL.md"), "---\ndescription: Beta helper\n---\nUse beta carefully.")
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
			AppendSystemPrompt: []string{"  Rule 1  ", "", "   ", "Rule 2"},
			AppendSessionEnv:   []string{"env: staging", "  "},
			Skills: []SkillDoc{
				{Name: "inline-skill", Description: "Inline", Content: "Follow inline conventions."},
				{Name: "empty-ignored", Content: "   "},
			},
			SkillPaths: []string{
				"docs/deploy.md",
				"skills",
				"does-not-exist.md",
			},
			Extensions:    []hydrion.Extension{nil, ext},
			MCPConfigs:    []hydrion.MCPServerConfig{{Name: "inline", Command: "echo", Args: []string{"hi"}}},
			MCPConfigFile: "mcp.json",
			MCPFlagSpecs:  []string{"gamma=python3 -m gamma --stdio"},
		}

		res, err := loader.Load(context.Background(), workDir)
		if err != nil {
			t.Fatalf("Load failed: %v", err)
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

		// Skills order: inline-skill, deploy-guide, alpha, beta-tool.
		if len(res.Skills) != 4 {
			t.Fatalf("expected 4 skills, got %d: %+v", len(res.Skills), res.Skills)
		}
		if res.Skills[0].Name != "inline-skill" ||
			res.Skills[1].Name != "deploy-guide" || res.Skills[1].Description != "How to deploy: safely" ||
			res.Skills[2].Name != "alpha" ||
			res.Skills[3].Name != "beta-tool" || res.Skills[3].Description != "Beta helper" {
			t.Fatalf("unexpected skills: %+v", res.Skills)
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

	t.Run("oversized skill file emits truncation warning and invalid MCP spec errors", func(t *testing.T) {
		workDir := t.TempDir()
		huge := strings.Repeat("a", maxSkillDocBytes+64)
		writeSDKTestFile(t, filepath.Join(workDir, "huge.md"), huge)

		res, err := (&DefaultResourceLoader{SkillPaths: []string{"huge.md"}}).Load(context.Background(), workDir)
		if err != nil {
			t.Fatalf("Load huge skill failed: %v", err)
		}
		if len(res.Skills) != 1 || len(res.Skills[0].Content) != maxSkillDocBytes {
			t.Fatalf("expected truncated skill of %d bytes, got %d", maxSkillDocBytes, len(res.Skills[0].Content))
		}
		if len(res.Diagnostics) != 1 || !strings.Contains(res.Diagnostics[0].Message, "truncated") {
			t.Fatalf("expected truncation diagnostic, got %+v", res.Diagnostics)
		}

		if _, err := (&DefaultResourceLoader{MCPFlagSpecs: []string{"bad-spec-no-equals"}}).Load(context.Background(), workDir); err == nil {
			t.Fatal("expected error for invalid MCP flag spec")
		}
	})
}

func TestNewResourcesExtensionCacheSafePromptContributor(t *testing.T) {
	// Empty resources produce zero prompt drift.
	emptyReg, err := hydrion.NewExtensionRegistry(NewResourcesExtension(LoadedResources{}))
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
			{Name: "tdd", Description: "Write tests first", Path: "/skills/tdd.md", Content: "Red -> Green -> Refactor"},
		},
	}
	ext := NewResourcesExtension(res)

	// Mutating original LoadedResources after constructing extension must NOT change output.
	res.SystemPromptSections[0] = "MUTATED"
	res.SessionEnvSections[0] = "MUTATED_ENV"
	res.Skills[0].Content = "MUTATED_SKILL"

	reg, err := hydrion.NewExtensionRegistry(ext)
	if err != nil {
		t.Fatalf("NewExtensionRegistry: %v", err)
	}

	sysSecs := reg.SystemPromptSections()
	if len(sysSecs) != 1 {
		t.Fatalf("expected 1 combined system prompt section, got %+v", sysSecs)
	}
	for _, want := range []string{"Section A", "Section B", "## Loaded Skills", `<skill name="tdd" description="Write tests first" path="/skills/tdd.md">`, "Red -> Green -> Refactor"} {
		if !strings.Contains(sysSecs[0], want) {
			t.Fatalf("system prompt section missing %q:\n%s", want, sysSecs[0])
		}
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
	if err := reg.BeforeModelCall(context.Background(), &hydrion.OutboundCall{}); err != nil {
		t.Fatalf("BeforeModelCall failed: %v", err)
	}
	if err := reg.Close(context.Background()); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}
