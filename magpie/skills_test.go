package magpie

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"hyperion"
	"hyperion/sdk"
)

func TestSkillDiscoverySymlinksPriorityFrontmatterAndCompactIndex(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	configDir := filepath.Join(homeDir, ".config", "magpie")
	externalRepo := t.TempDir()
	extraDir := t.TempDir()

	// 1. Project skill overriding agents skill with same name (case-insensitive).
	writeSkill(t, filepath.Join(workDir, ".hyperion", "skills", "shared-skill"), `---
name: Shared-Skill
description: "Project override: wins over global agents skill"
---
# Project Shared Skill
Body from project.
`)

	// 2. Project .agents/skills with folded multi-line >- description and huge body.
	hugeBody := strings.Repeat("This is a very detailed skill instruction line for testing prompt budget.\n", 1500)
	writeSkill(t, filepath.Join(workDir, ".agents", "skills", "folded-desc"), "---\nname: folded-desc\ndescription: >-\n  First line of folded\n  description with 中文支持\n  and enough extra words to verify compact truncation happens cleanly at roughly one hundred sixty runes without breaking UTF-8 characters anywhere in the summary text.\nnotes: |\n  name: ignored-nested-name\n  description: ignored-nested-desc\n---\n# Folded\n"+hugeBody)

	// 3. Magpie library skill using literal block scalar |-.
	writeSkill(t, filepath.Join(configDir, "library", "magpie-lib-skill"), `---
name: magpie-lib-skill
description: |-
  Literal line one
  Literal line two
---
# Magpie Library Skill
`)

	// 4. Shared ~/.agents/skills:
	//    - Duplicate lower-case "shared-skill" (must lose to project "Shared-Skill")
	//    - Real directory symlink pointing into externalRepo
	//    - Broken symlink (must be silently skipped)
	//    - Non-skill helper directories (_shared, _templates) lacking SKILL.md
	//    - Stray regular file (must be skipped)
	agentsSkills := filepath.Join(homeDir, ".agents", "skills")
	writeSkill(t, filepath.Join(agentsSkills, "shared-skill"), `---
name: shared-skill
description: Global version that should lose priority
---
Global body.
`)
	symlinkTarget := filepath.Join(externalRepo, "linked-skill")
	writeSkill(t, symlinkTarget, "---\r\nname: 'linked-skill'\r\ndescription: 'Single quoted with ''escaped'' quote'\r\n---\r\n# Linked Skill\r\nSymlink body.\r\n")
	if err := os.Symlink(symlinkTarget, filepath.Join(agentsSkills, "linked-skill")); err != nil {
		t.Fatalf("symlink failed: %v", err)
	}
	if err := os.Symlink(filepath.Join(externalRepo, "does-not-exist"), filepath.Join(agentsSkills, "broken-link")); err != nil {
		t.Fatalf("broken symlink failed: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(agentsSkills, "_shared"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentsSkills, "_shared", "helper.js"), []byte("export {}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(agentsSkills, "_templates"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentsSkills, "README.md"), []byte("not a skill dir"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 5. ~/.pi/agent/skills with fallback dir name (no name in frontmatter) and broken symlink.
	piSkills := filepath.Join(homeDir, ".pi", "agent", "skills")
	writeSkill(t, filepath.Join(piSkills, "geo-api-generator"), "\ufeff---\ndescription: Generate GEO API clients # inline comment\n---\n# Geo API Generator\n")
	if err := os.Symlink(filepath.Join(externalRepo, "missing-pi-skill"), filepath.Join(piSkills, "stale-pi-link")); err != nil {
		t.Fatal(err)
	}

	// 6. Extra skill dir.
	writeSkill(t, filepath.Join(extraDir, "custom-extra"), `---
name: custom-extra
description: Extra root skill
---
# Extra
`)

	skills := discoverSkills(workDir, homeDir, configDir, []string{extraDir})

	byName := make(map[string]SkillEntry, len(skills))
	for _, s := range skills {
		byName[s.Name] = s
	}

	if len(skills) != 6 {
		t.Fatalf("discovered %d skills, want 6: %+v", len(skills), skills)
	}

	// Priority dedup check: project wins over agents.
	shared, ok := byName["Shared-Skill"]
	if !ok {
		t.Fatalf("expected project Shared-Skill to win dedup, got %+v", skills)
	}
	if shared.Source != "project" || !strings.Contains(shared.Description, "Project override") {
		t.Errorf("unexpected Shared-Skill entry: %+v", shared)
	}

	// Folded multi-line description check (nested notes block ignored).
	folded := byName["folded-desc"]
	if folded.Source != "project" {
		t.Errorf("folded-desc source = %q, want project", folded.Source)
	}
	if !strings.Contains(folded.Description, "First line of folded description with 中文支持") {
		t.Errorf("folded-desc description = %q", folded.Description)
	}

	// Literal block scalar check.
	magpieLib := byName["magpie-lib-skill"]
	if magpieLib.Source != "magpie" || magpieLib.Description != "Literal line one\nLiteral line two" {
		t.Errorf("magpie-lib-skill = %+v", magpieLib)
	}

	// Symlink directory + single-quoted escape check.
	linked := byName["linked-skill"]
	if linked.Source != "agents" || linked.Description != "Single quoted with 'escaped' quote" {
		t.Errorf("linked-skill = %+v", linked)
	}

	// Pi skill + BOM + dir-basename fallback + inline comment stripped.
	geo := byName["geo-api-generator"]
	if geo.Source != "pi" || geo.Description != "Generate GEO API clients" {
		t.Errorf("geo-api-generator = %+v", geo)
	}

	// Extra dir skill.
	extra := byName["custom-extra"]
	if extra.Source != "extra" {
		t.Errorf("custom-extra = %+v", extra)
	}

	// Verify ResourceLoader emits metadata-only LoadedResources.Skills (no SystemPromptSections)
	// and sdk.NewResourcesExtension formats the compact <available_skills> index.
	loader := newSkillIndexResourceLoader(skills)
	res, err := loader.Load(context.Background(), workDir)
	if err != nil {
		t.Fatalf("ResourceLoader.Load failed: %v", err)
	}
	if len(res.SystemPromptSections) != 0 {
		t.Fatalf("expected 0 SystemPromptSections, got %d", len(res.SystemPromptSections))
	}
	if len(res.Skills) != len(skills) {
		t.Fatalf("expected %d metadata-only LoadedResources.Skills, got %d", len(skills), len(res.Skills))
	}
	for i, doc := range res.Skills {
		if doc.Content != "" {
			t.Errorf("skill %d (%s) Content must be empty, got %d bytes", i, doc.Name, len(doc.Content))
		}
		if doc.InlineInSystemPrompt {
			t.Errorf("skill %d (%s) InlineInSystemPrompt must be false", i, doc.Name)
		}
		if doc.Path == "" {
			t.Errorf("skill %d (%s) Path must be non-empty", i, doc.Name)
		}
	}

	ext := sdk.NewResourcesExtension(res)
	contributor, ok := ext.(hyperion.PromptContributor)
	if !ok {
		t.Fatal("NewResourcesExtension did not implement hyperion.PromptContributor")
	}
	index := contributor.SystemPromptSection()
	if !strings.HasPrefix(index, "<available_skills>") || !strings.HasSuffix(index, "</available_skills>") {
		t.Fatalf("unexpected skill index envelope:\n%s", index)
	}
	if !strings.Contains(index, "readSpan") {
		t.Errorf("expected readSpan instruction in index")
	}
	if strings.Contains(index, "Body from project") || strings.Contains(index, "very detailed skill instruction") {
		t.Fatalf("skill bodies must NOT be dumped into system prompt index")
	}
	if len(index) >= 4096 {
		t.Fatalf("compact index unexpectedly large (%d bytes) for 6 skills", len(index))
	}
	if !utf8.ValidString(index) {
		t.Fatalf("compact index contains invalid UTF-8")
	}
	// Ensure folded-desc description was truncated to <= 160 runes on a single line.
	foundFoldedLine := false
	for _, line := range strings.Split(index, "\n") {
		if strings.HasPrefix(line, "- folded-desc: ") {
			foundFoldedLine = true
			if !strings.Contains(line, "...") {
				t.Errorf("expected long description to be truncated with ellipsis: %s", line)
			}
		}
	}
	if !foundFoldedLine {
		t.Errorf("expected folded-desc entry in compact index:\n%s", index)
	}

	// Verify Environment.FindSkill & ReadSkillBody (including case-insensitive lookup & 256 KiB cap).
	env := &Environment{Skills: skills}
	if got, ok := env.FindSkill("shared-skill"); !ok || got.Name != "Shared-Skill" {
		t.Fatalf("FindSkill case-insensitive failed: (%+v, %v)", got, ok)
	}
	if _, ok := env.FindSkill("nonexistent"); ok {
		t.Fatalf("FindSkill unexpectedly found nonexistent")
	}

	entry, body, err := env.ReadSkillBody("linked-skill")
	if err != nil {
		t.Fatalf("ReadSkillBody failed: %v", err)
	}
	if entry.Name != "linked-skill" || !strings.Contains(body, "Symlink body.") {
		t.Fatalf("unexpected ReadSkillBody result: entry=%+v body=%q", entry, body)
	}

	if _, _, err := env.ReadSkillBody("missing-skill"); err == nil {
		t.Fatal("expected error for missing skill")
	}

	// Test 256 KiB safety cap with multi-byte UTF-8 characters.
	oversizeDir := filepath.Join(extraDir, "oversize")
	oversizeContent := "---\nname: oversize\ndescription: Huge skill\n---\n" + strings.Repeat("中", 100*1024) // 300 KiB UTF-8
	writeSkill(t, oversizeDir, oversizeContent)
	env.Skills = append(env.Skills, SkillEntry{
		Name: "oversize",
		Path: filepath.Join(oversizeDir, "SKILL.md"),
	})
	_, truncatedBody, err := env.ReadSkillBody("oversize")
	if err != nil {
		t.Fatalf("ReadSkillBody oversize failed: %v", err)
	}
	if !strings.HasSuffix(truncatedBody, "... [truncated at 256 KiB]") {
		t.Fatalf("expected truncation marker on oversize skill")
	}
	if !utf8.ValidString(truncatedBody) {
		t.Fatalf("truncated body broke UTF-8 boundary")
	}
}

func TestSkillDiscoveryDisabled(t *testing.T) {
	loader := newSkillIndexResourceLoader(nil)
	res, err := loader.Load(context.Background(), "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if len(res.SystemPromptSections) != 0 || len(res.Skills) != 0 {
		t.Fatalf("expected empty resources for nil skills, got %+v", res)
	}
}

func writeSkill(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
