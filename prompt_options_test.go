package hyperion

import (
	"context"
	"strings"
	"testing"
	"time"

	"hyperion/model"
)

type guidelineTestExtension struct {
	name       string
	section    string
	guidelines []string
	tools      []model.ToolDef
}

func (e guidelineTestExtension) Name() string                                         { return e.name }
func (e guidelineTestExtension) Tools() []model.ToolDef                               { return e.tools }
func (e guidelineTestExtension) BeforeModelCall(context.Context, *OutboundCall) error { return nil }
func (e guidelineTestExtension) AfterModelCall(context.Context, model.Response, time.Time) error {
	return nil
}
func (e guidelineTestExtension) Close(context.Context) error      { return nil }
func (e guidelineTestExtension) SystemPromptSection() string      { return e.section }
func (e guidelineTestExtension) SessionEnvSection(string) string  { return "" }
func (e guidelineTestExtension) SystemPromptGuidelines() []string { return e.guidelines }

func TestBuildSystemPromptWithOptions_CapabilityDrivenRules(t *testing.T) {
	t.Run("python writable sandbox omits JS helper ghost rules and keeps edit_file tool rule", func(t *testing.T) {
		pySpec := SandboxSpec{Name: "py-sandbox", Language: "python", Network: "none", Filesystem: FilesystemWorkspaceRW}
		prompt := BuildSystemPrompt(pySpec, "")

		for _, want := range []string{
			"capped at `32 KiB` on the wire",
			"timeout_sec",
			"Prefer `edit_file` over regex replace",
			"Use `search_history` to inspect archived turns",
		} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("python rw prompt missing %q:\n%s", want, prompt)
			}
		}
		for _, forbidden := range []string{
			"Sandbox Runtime Helpers",
			"readSpan",
			"await runCmd",
			"`editFile`",
		} {
			if strings.Contains(prompt, forbidden) {
				t.Fatalf("python rw prompt leaked JS helper reference %q:\n%s", forbidden, prompt)
			}
		}
	})

	t.Run("python read-only sandbox omits edit_file rule too", func(t *testing.T) {
		pyRO := SandboxSpec{Name: "py-sandbox", Language: "python", Filesystem: FilesystemWorkspaceRO}
		prompt := BuildSystemPrompt(pyRO, "")

		if !strings.Contains(prompt, "Workspace is mounted read-only (workspace-ro)") {
			t.Fatalf("expected read-only notice:\n%s", prompt)
		}
		for _, forbidden := range []string{"edit_file", "editFile", "readSpan", "runCmd"} {
			if strings.Contains(prompt, forbidden) {
				t.Fatalf("python ro prompt must omit %q:\n%s", forbidden, prompt)
			}
		}
	})

	t.Run("omitting search_history drops search_history guideline and keeps concise stdout rule", func(t *testing.T) {
		spec := SandboxSpec{Name: "local-bun", Language: "typescript", Filesystem: FilesystemWorkspaceRW}
		prompt := BuildSystemPromptWithOptions(SystemPromptOptions{
			Sandbox:           spec,
			RuntimeDecls:      DefaultRuntimeHelperDeclsForSpec(spec),
			RuntimeGuidelines: DefaultRuntimeHelperGuidelinesForSpec(spec),
			ActiveTools:       []model.ToolDef{RunCodeToolDef(), EditFileToolDef()},
		})
		if strings.Contains(prompt, "search_history") {
			t.Fatalf("did not expect search_history rule when tool is inactive:\n%s", prompt)
		}
		if !strings.Contains(prompt, "Keep stdout concise.") {
			t.Fatalf("expected fallback concise stdout rule:\n%s", prompt)
		}
		// The first-class edit_file guideline is the single editing rule; the removed
		// in-sandbox editFile helper must not add a second, contradictory one.
		if count := strings.Count(prompt, "carries file text verbatim"); count != 1 {
			t.Fatalf("expected exactly 1 edit_file guideline, got %d:\n%s", count, prompt)
		}
		if strings.Contains(prompt, "`editFile`") {
			t.Fatalf("prompt must not reference the removed editFile helper:\n%s", prompt)
		}
	})

	t.Run("omitting edit_file tool in JS writable sandbox avoids leaking edit_file reference", func(t *testing.T) {
		spec := SandboxSpec{Name: "local-bun", Language: "typescript", Filesystem: FilesystemWorkspaceRW}
		prompt := BuildSystemPromptWithOptions(SystemPromptOptions{
			Sandbox:           spec,
			RuntimeDecls:      DefaultRuntimeHelperDeclsForSpec(spec),
			RuntimeGuidelines: DefaultRuntimeHelperGuidelinesForSpec(spec),
			ActiveTools:       []model.ToolDef{RunCodeToolDef()},
		})
		for _, forbidden := range []string{"edit_file", "editFile"} {
			if strings.Contains(prompt, forbidden) {
				t.Fatalf("must not mention inactive edit_file tool or removed editFile helper (%q):\n%s", forbidden, prompt)
			}
		}
		if !strings.Contains(prompt, "Act primarily via `run_code`") {
			t.Fatalf("expected run_code-first rule when no editing tool is active:\n%s", prompt)
		}
	})

	t.Run("subagent_spawn active adds direct-tool parallel delegation guidance", func(t *testing.T) {
		spec := SandboxSpec{Name: "local-bun", Language: "typescript", Filesystem: FilesystemWorkspaceRW}
		withSubagent := BuildSystemPromptWithOptions(SystemPromptOptions{
			Sandbox:           spec,
			RuntimeDecls:      DefaultRuntimeHelperDeclsForSpec(spec),
			RuntimeGuidelines: DefaultRuntimeHelperGuidelinesForSpec(spec),
			ActiveTools:       append(BuiltInToolDefs(), model.ToolDef{Name: "subagent_spawn"}),
		})
		for _, want := range []string{
			"`subagent_spawn` is a first-class direct LLM tool",
			"not a `host.mcp.*` or `run_code` call",
			"call it (and other direct tools such as `subagent_*` / `botbowl_*`) directly",
			"MCP tools and host SDK calls go via `run_code`",
			">= 2 independent files, subsystems, or questions",
			"> 3 steps",
			"prefer `subagent_spawn`",
			"do not serially grind through long `run_code` probe loops",
		} {
			if !strings.Contains(withSubagent, want) {
				t.Fatalf("subagent prompt missing %q:\n%s", want, withSubagent)
			}
		}
		if !hasSubagentSpawnTool([]model.ToolDef{{Name: " subagent_spawn "}}) || hasSubagentSpawnTool(BuiltInToolDefs()) {
			t.Fatal("hasSubagentSpawnTool misdetected subagent_spawn")
		}

		withoutSubagent := BuildSystemPromptWithOptions(SystemPromptOptions{
			Sandbox:           spec,
			RuntimeDecls:      DefaultRuntimeHelperDeclsForSpec(spec),
			RuntimeGuidelines: DefaultRuntimeHelperGuidelinesForSpec(spec),
			ActiveTools:       BuiltInToolDefs(),
		})
		if strings.Contains(withoutSubagent, "subagent_spawn") {
			t.Fatalf("prompt without subagent_spawn leaked delegation guidance:\n%s", withoutSubagent)
		}
	})

	t.Run("extra guidelines are appended deterministically and deduplicated", func(t *testing.T) {
		spec := SandboxSpec{Name: "local-bun", Language: "typescript", Filesystem: FilesystemWorkspaceRW}
		prompt := BuildSystemPromptWithOptions(SystemPromptOptions{
			Sandbox:           spec,
			RuntimeDecls:      DefaultRuntimeHelperDeclsForSpec(spec),
			RuntimeGuidelines: DefaultRuntimeHelperGuidelinesForSpec(spec),
			ActiveTools:       BuiltInToolDefs(),
			ExtraGuidelines: []string{
				"  Prefer sql_query before scanning raw CSVs.  ",
				"",
				"Prefer sql_query before scanning raw CSVs.",
				"Always cite row counts.",
			},
		})
		if count := strings.Count(prompt, "Prefer sql_query before scanning raw CSVs."); count != 1 {
			t.Fatalf("expected deduplicated guideline count 1, got %d:\n%s", count, prompt)
		}
		idxFirst := strings.Index(prompt, "Prefer sql_query before scanning raw CSVs.")
		idxSecond := strings.Index(prompt, "Always cite row counts.")
		if idxFirst < 0 || idxSecond <= idxFirst {
			t.Fatalf("expected deterministic guideline order:\n%s", prompt)
		}
	})
}

func TestBuildSystemPromptWithOptions_PrefixOverride(t *testing.T) {
	tsSpec := SandboxSpec{Name: "local-bun", Language: "typescript", Filesystem: FilesystemWorkspaceRW}

	t.Run("without host capabilities keeps unnumbered runtime helpers and trailing sections only", func(t *testing.T) {
		prompt := BuildSystemPromptWithOptions(SystemPromptOptions{
			Sandbox:        tsSpec,
			RuntimeDecls:   DefaultRuntimeHelperDeclsForSpec(tsSpec),
			PrefixOverride: "You are a strict SQL migration reviewer.",
			Sections:       []string{"## Review Checklist\n- Check locks."},
		})

		if !strings.HasPrefix(prompt, "You are a strict SQL migration reviewer.\n") {
			t.Fatalf("expected custom prefix at start:\n%s", prompt)
		}
		for _, want := range []string{
			"## Sandbox Runtime Helpers",
			"declare function readSpan",
			"## Review Checklist",
			"- Check locks.",
		} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("overridden prompt missing %q:\n%s", want, prompt)
			}
		}
		for _, forbidden := range []string{
			"You are a code-first engineering agent.",
			"## 1. Execution Model",
			"## 2. Executable Trace Contract",
			"## Host Capabilities & Anti-Hallucination",
			"## Safety & Approval Boundary",
			"Verification & Honesty",
		} {
			if strings.Contains(prompt, forbidden) {
				t.Fatalf("overridden prompt without host bridge must omit %q:\n%s", forbidden, prompt)
			}
		}
	})

	t.Run("with host capabilities preserves unnumbered host capabilities and safety boundary", func(t *testing.T) {
		hostDecls := "declare const host: { db: { query(sql: string): Promise<any>; }; };"
		prompt := BuildSystemPromptWithOptions(SystemPromptOptions{
			Sandbox:        tsSpec,
			RuntimeDecls:   DefaultRuntimeHelperDeclsForSpec(tsSpec),
			SDKDecls:       hostDecls,
			PrefixOverride: "You are a read-only database analyst.",
			Sections:       []string{"<available_skills>\n- sql-audit (path: /s/SKILL.md)\n</available_skills>"},
		})

		for _, want := range []string{
			"You are a read-only database analyst.",
			"## Sandbox Runtime Helpers",
			"## Host Capabilities & Anti-Hallucination",
			hostDecls,
			"## Safety & Approval Boundary",
			"Credentials and API secrets remain strictly inside the host process",
			"<available_skills>",
		} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("overridden prompt with host bridge missing %q:\n%s", want, prompt)
			}
		}
		if strings.Contains(prompt, "## 3.") || strings.Contains(prompt, "## 4.") {
			t.Fatalf("overridden prompt should use unnumbered auto sections:\n%s", prompt)
		}
	})
}

func TestSession_PromptGuidelineContributorAndPrefixOverrideResume(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	traceRoot := t.TempDir()

	sb := &fakeSandbox{spec: SandboxSpec{Name: "local-bun", Language: "typescript", Filesystem: FilesystemWorkspaceRW}}
	cm := &fakeModel{
		provider: "openai",
		responses: []func(model.Request) (model.Response, []model.StreamEvent, error){
			func(req model.Request) (model.Response, []model.StreamEvent, error) {
				return model.Response{
					Message: model.Message{
						Role:   model.RoleAssistant,
						Blocks: []model.Block{{Kind: model.BlockText, Text: "ok"}},
					},
					StopReason: "end_turn",
				}, nil, nil
			},
		},
	}

	ext := guidelineTestExtension{
		name:       "db-ext",
		section:    "## DB Domain\n- Tables are partitioned by day.",
		guidelines: []string{"Use `db_inspect` before running ad-hoc queries."},
	}
	sess, err := NewSession(cm, sb, Config{
		Model:      "gpt-test",
		WorkDir:    workDir,
		TraceDir:   traceRoot,
		Extensions: []Extension{ext},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sys := sess.SystemPrompt()
	if !strings.Contains(sys, "- Use `db_inspect` before running ad-hoc queries.") {
		t.Fatalf("expected extension guideline in section 1:\n%s", sys)
	}
	if !strings.Contains(sys, "## DB Domain") {
		t.Fatalf("expected extension static section:\n%s", sys)
	}
	// Run one turn so lazy trace persistence flushes trace.jsonl and prompt.json to disk.
	if _, err := sess.RunTurn(ctx, "seed session", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(cm.requests) != 1 || cm.requests[0].System != sys {
		t.Fatalf("expected outbound request System to match Session.SystemPrompt()")
	}
	sessionID := sess.SessionID()
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Resume without PrefixOverride preserves saved prompt snapshot when bare Config matches.
	resumedDefault, err := ResumeSession(cm, sb, Config{
		Model:    "gpt-test",
		WorkDir:  workDir,
		TraceDir: traceRoot,
	}, sessionID)
	if err != nil {
		t.Fatalf("ResumeSession default: %v", err)
	}
	if resumedDefault.SystemPrompt() != sys {
		t.Fatalf("expected bare ResumeSession to preserve saved SystemPrompt snapshot")
	}
	_ = resumedDefault.Close(ctx)

	// Resume WITH explicit SystemPromptPrefixOverride must apply the new prefix rather than reusing old snapshot.
	resumedOverride, err := ResumeSession(cm, sb, Config{
		Model:                      "gpt-test",
		WorkDir:                    workDir,
		TraceDir:                   traceRoot,
		SystemPromptPrefixOverride: "You are a custom resumed specialist.",
	}, sessionID)
	if err != nil {
		t.Fatalf("ResumeSession override: %v", err)
	}
	defer func() { _ = resumedOverride.Close(ctx) }()

	gotOverride := resumedOverride.SystemPrompt()
	if !strings.HasPrefix(gotOverride, "You are a custom resumed specialist.\n") {
		t.Fatalf("expected explicit prefix override on resume, got:\n%s", gotOverride)
	}
	if strings.Contains(gotOverride, "You are a code-first engineering agent.") {
		t.Fatalf("resumed prompt leaked old default prefix:\n%s", gotOverride)
	}
}
