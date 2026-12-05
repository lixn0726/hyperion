// Command 03-custom-tools-and-hooks demonstrates registering custom tools
// (ToolSpec and ToolFunc), lifecycle Hooks, inline Skills, and approval policy presets.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	"hyperion"
	"hyperion/model"
	"hyperion/sdk"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	ctx := context.Background()

	// Single-function ergonomic tool extension.
	runtimeInfoTool := sdk.ToolFunc(
		"host_runtime_info",
		"Return Go runtime OS, architecture, and Go version.",
		nil, // nil defaults to an empty JSON object schema
		func(_ context.Context, _ json.RawMessage) (string, error) {
			return fmt.Sprintf("go=%s os=%s arch=%s", runtime.Version(), runtime.GOOS, runtime.GOARCH), nil
		},
	)

	// Multi-tool spec bundled via sdk.WithTools.
	lookupTool := sdk.ToolSpec{
		Name:        "lookup_service_owner",
		Description: "Look up the owning engineering team for an internal service name.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"service": map[string]any{"type": "string", "description": "Service name"},
			},
			"required": []string{"service"},
		},
		Execute: func(_ context.Context, raw json.RawMessage) (string, error) {
			var args struct {
				Service string `json:"service"`
			}
			if err := json.Unmarshal(raw, &args); err != nil {
				return "", err
			}
			owners := map[string]string{
				"hyperion": "agent-runtime-team",
				"rpc":     "protocol-platform-team",
			}
			if owner, ok := owners[strings.ToLower(strings.TrimSpace(args.Service))]; ok {
				return owner, nil
			}
			return "unassigned", nil
		},
	}

	// Approval preset: allow only workspace.write_file and workspace.edit_file, fail closed after 30s.
	approver := sdk.WithApprovalTimeout(
		30*time.Second,
		sdk.AllowCapabilities("workspace.write_file", "workspace.edit_file"),
	)

	sess, _, err := sdk.Open(ctx,
		sdk.WithInMemory(),
		sdk.WithTools(lookupTool),
		sdk.WithExtensions(runtimeInfoTool),
		sdk.WithHooks("audit-hooks", sdk.Hooks{
			SystemPromptSection: func() string {
				return "## Organization Policy\nAlways use lookup_service_owner before guessing service owners."
			},
			BeforeTurn: func(_ context.Context, turn int, prompt *string) error {
				fmt.Fprintf(os.Stderr, "[hook] starting turn %d (%d chars)\n", turn, len(*prompt))
				return nil
			},
			BeforeToolCall: func(_ context.Context, turn, step int, call *model.Block) (*model.Block, error) {
				fmt.Fprintf(os.Stderr, "[hook] turn=%d step=%d calling tool %s\n", turn, step, call.Name)
				return nil, nil
			},
			AfterToolCall: func(_ context.Context, turn, step int, call model.Block, result *model.Block) {
				fmt.Fprintf(os.Stderr, "[hook] turn=%d step=%d tool %s completed (is_error=%t)\n", turn, step, call.Name, result.IsError)
			},
			AfterTurn: func(_ context.Context, res hyperion.TurnResult, turnErr error) {
				fmt.Fprintf(os.Stderr, "[hook] turn %s finished outcome=%s err=%v\n", res.TurnID, res.Outcome, turnErr)
			},
		}),
		sdk.WithSkills(sdk.SkillDoc{
			Name:        "concise-audit",
			Description: "Keep engineering answers concise and evidence-backed.",
			Content:     "Cite exact tool outputs and avoid speculation.",
		}),
		sdk.WithAppendSessionEnv("environment_profile: sdk-example"),
		sdk.WithWorkspaceCaps(true),
		sdk.WithApprovalForEdits(true),
		sdk.WithApprover(approver),
	)
	if err != nil {
		return err
	}
	defer func() { _ = sess.Close(ctx) }()

	res, err := sess.Prompt(ctx, "Check host_runtime_info and who owns the hyperion service.", nil)
	if err != nil {
		return err
	}
	fmt.Println(res.Reply)
	return nil
}
