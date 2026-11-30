// Command hydrion runs an interactive REPL, single-shot print mode, JSONL event
// stream (-mode json), or bidirectional JSONL RPC server (-mode rpc) over hydrion/sdk.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"hydrion"
	"hydrion/rpc"
	"hydrion/sdk"
)

const (
	defaultMaxSteps      = 20
	maxScannerTokenBytes = 1024 * 1024

	modeAuto  = ""
	modeREPL  = "repl"
	modePrint = "print"
	modeJSON  = "json"
	modeRPC   = "rpc"
)

type repeatableArgs []string

func (s *repeatableArgs) String() string { return strings.Join(*s, ", ") }

func (s *repeatableArgs) Set(val string) error {
	*s = append(*s, val)
	return nil
}

type options struct {
	mode, provider, model, reasoningEffort            string
	baseURL, apiKey, cwd, traceDir, baseTraceDir      string
	prompt, inspect, replay, mcpConfig, resume        string
	mcpSpecs                                          repeatableArgs
	extraArgs                                         []string
	maxSteps                                          int
	providerSet, modelSet, reasoningEffortSet         bool
	baseURLSet, apiKeySet, cwdSet, traceDirSet        bool
	readOnlySet, dumpLLMRequestsSet, workspaceCapsSet bool
	listModels, listSessions, allSessions             bool
	dumpLLMRequests, inspectFull, readOnly            bool
	autoApprove, workspaceCaps, noWorkspaceCaps       bool
	continueLast                                      bool
}

func (o options) sessionScopeWorkDir() string {
	if o.allSessions || (o.traceDirSet && !o.cwdSet) {
		return ""
	}
	return strings.TrimSpace(o.cwd)
}

func (o options) effectiveMode() string {
	if o.mode != modeAuto {
		return o.mode
	}
	if strings.TrimSpace(o.prompt) != "" {
		return modePrint
	}
	return modeREPL
}

func (o options) effectiveWorkspaceCaps() bool {
	return o.workspaceCaps && !o.noWorkspaceCaps
}

func (o options) sdkOptions(approver hydrion.Approver, requireApprovalForEdits bool) []sdk.Option {
	var opts []sdk.Option

	if o.cwdSet {
		opts = append(opts, sdk.WithWorkDir(o.cwd))
	}
	if o.traceDirSet {
		opts = append(opts, sdk.WithTraceDir(o.traceDir))
	} else if strings.TrimSpace(o.baseTraceDir) != "" {
		opts = append(opts, sdk.WithSessionManager(sdk.NewSessionManager(o.baseTraceDir)))
	}

	if o.continueLast {
		opts = append(opts, sdk.WithContinueRecent(o.allSessions))
	} else if strings.TrimSpace(o.resume) != "" {
		opts = append(opts, sdk.WithResume(o.resume, o.allSessions))
	}

	if o.providerSet || strings.TrimSpace(o.provider) != "" {
		opts = append(opts, sdk.WithProvider(o.provider))
	}
	if o.modelSet {
		opts = append(opts, sdk.WithModel(o.model))
	}
	if o.reasoningEffortSet || strings.TrimSpace(o.reasoningEffort) != "" {
		opts = append(opts, sdk.WithReasoningEffort(o.reasoningEffort))
	}
	if o.baseURLSet || strings.TrimSpace(o.baseURL) != "" {
		opts = append(opts, sdk.WithBaseURL(o.baseURL))
	}
	if o.apiKeySet || strings.TrimSpace(o.apiKey) != "" {
		opts = append(opts, sdk.WithAPIKey(o.apiKey))
	}
	if o.maxSteps > 0 {
		opts = append(opts, sdk.WithMaxSteps(o.maxSteps))
	}
	if o.dumpLLMRequestsSet || o.dumpLLMRequests {
		opts = append(opts, sdk.WithDumpLLMRequests(o.dumpLLMRequests))
	}
	if o.readOnlySet || o.readOnly {
		opts = append(opts, sdk.WithReadOnly(o.readOnly))
	}
	if o.noWorkspaceCaps {
		opts = append(opts, sdk.WithWorkspaceCaps(false))
	} else if o.workspaceCapsSet || o.workspaceCaps {
		opts = append(opts, sdk.WithWorkspaceCaps(o.workspaceCaps))
	}
	if strings.TrimSpace(o.mcpConfig) != "" {
		opts = append(opts, sdk.WithMCPConfigFile(o.mcpConfig))
	}
	if len(o.mcpSpecs) > 0 {
		opts = append(opts, sdk.WithMCPFlagSpecs(o.mcpSpecs...))
	}
	if requireApprovalForEdits {
		opts = append(opts, sdk.WithApprovalForEdits(true))
	}
	if approver != nil {
		opts = append(opts, sdk.WithApprover(approver))
	}
	return opts
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", hydrion.ScrubText(err.Error()))
		os.Exit(1)
	}
}

func run(args []string) error {
	opts, err := parseOptions(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if done, cmdErr := runStandaloneQueryCommand(opts); done {
		return cmdErr
	}
	return runByMode(opts)
}

func runByMode(opts options) error {
	switch mode := opts.effectiveMode(); mode {
	case modeJSON:
		return runJSONMode(opts)
	case modeRPC:
		return runRPCMode(opts)
	case modePrint, modeREPL:
		return runInteractiveOrPrintMode(opts, mode)
	default:
		return fmt.Errorf("unsupported -mode %q (must be repl, print, json, or rpc)", mode)
	}
}

func runStandaloneQueryCommand(opts options) (bool, error) {
	if strings.TrimSpace(opts.replay) != "" {
		return true, runReplayCommand(os.Stdout, opts)
	}
	if strings.TrimSpace(opts.inspect) != "" {
		sm := sdk.NewSessionManager(opts.baseTraceDir)
		loc, err := sm.Find(opts.sessionScopeWorkDir(), opts.inspect, opts.sessionScopeWorkDir() == "")
		if err != nil {
			return true, err
		}
		return true, printSessionInspection(os.Stdout, loc.TraceRoot, loc.SessionID, opts.inspectFull)
	}
	if opts.listModels {
		homeDir, _ := os.UserHomeDir()
		return true, printLocalModels(os.Stdout, homeDir)
	}
	if opts.listSessions {
		return true, printSavedSessionsWithScope(os.Stdout, opts.baseTraceDir, opts.sessionScopeWorkDir(), opts.allSessions)
	}
	return false, nil
}

func runJSONMode(opts options) error {
	guard, err := rpc.AcquireStdoutGuard()
	if err != nil {
		return err
	}
	defer func() { _ = guard.Close() }()

	prompt, err := resolveSingleShotPrompt(opts.prompt, os.Stdin, modeJSON)
	if err != nil {
		return err
	}

	approver := sdk.DenyAll("mutating capability requires -auto-approve in -mode json")
	if opts.autoApprove {
		approver = sdk.ApproveAll()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	rt, err := sdk.NewRuntime(ctx, opts.sdkOptions(approver, false)...)
	if err != nil {
		return err
	}
	defer func() { _ = rt.Close(context.Background()) }()

	printDiagnostics(os.Stderr, rt.Diagnostics())

	sess := rt.Session()
	res, writeErr := rpc.WriteJSONMode(ctx, sess.Core(), rpc.JSONModeOptions{
		Out:     guard.ProtocolWriter(),
		Header:  buildSessionHeader(sess.State()),
		Prompts: []string{prompt},
	})
	if writeErr != nil {
		return writeErr
	}
	if res.ExitCode != 0 {
		return errors.New("turn did not complete")
	}
	return nil
}

func runRPCMode(opts options) error {
	guard, err := rpc.AcquireStdoutGuard()
	if err != nil {
		return err
	}
	defer func() { _ = guard.Close() }()

	approvalBridge := rpc.NewApprovalBridge(rpc.ApprovalBridgeOptions{})
	dialogBridge := rpc.NewDialogBridge(0)

	approver := approvalBridge.Approver()
	requireEditApproval := !opts.autoApprove
	if opts.autoApprove {
		approver = sdk.ApproveAll()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	rt, err := sdk.NewRuntime(ctx, opts.sdkOptions(approver, requireEditApproval)...)
	if err != nil {
		return err
	}
	defer func() { _ = rt.Close(context.Background()) }()

	printDiagnostics(os.Stderr, rt.Diagnostics())

	srv := rpc.NewServer(rpc.NewSDKBackend(rt), rpc.ServerOptions{
		In:             os.Stdin,
		Out:            guard.ProtocolWriter(),
		ApprovalBridge: approvalBridge,
		DialogBridge:   dialogBridge,
	})
	return srv.Serve(ctx)
}

func buildSessionHeader(st sdk.SessionState) rpc.SessionHeader {
	return rpc.SessionHeader{
		Type:            rpc.EventTypeSessionHeader,
		ProtocolVersion: rpc.ProtocolVersion,
		TraceVersion:    hydrion.TraceFormatVersion,
		SessionID:       st.SessionID,
		Provider:        st.Provider,
		Model:           st.Model,
		ReasoningEffort: st.ReasoningEffort,
		WorkDir:         st.WorkDir,
		TraceDir:        st.TraceDir,
		TraceFile:       st.TraceFile,
		Sandbox:         st.Sandbox,
	}
}

func resolveSingleShotPrompt(flagPrompt string, in *os.File, mode string) (string, error) {
	if strings.TrimSpace(flagPrompt) != "" {
		return flagPrompt, nil
	}
	if in != nil && !isInteractiveTerminal(in) {
		raw, err := io.ReadAll(in)
		if err != nil {
			return "", fmt.Errorf("read prompt from stdin: %w", err)
		}
		if trimmed := strings.TrimSpace(string(raw)); trimmed != "" {
			return trimmed, nil
		}
	}
	return "", fmt.Errorf("-mode %s requires -p <prompt> or non-empty piped stdin", mode)
}

func printDiagnostics(errOut io.Writer, diags []sdk.Diagnostic) {
	if errOut == nil {
		return
	}
	for _, d := range diags {
		fmt.Fprintf(errOut, "[%s] %s: %s\n", d.Severity, d.Source, hydrion.ScrubText(d.Message))
	}
}

func parseOptions(args []string) (options, error) {
	fs := flag.NewFlagSet("hydrion", flag.ContinueOnError)
	var opts options

	fs.StringVar(&opts.mode, "mode", "", "Execution mode: auto (default), repl, print, json, or rpc")
	fs.StringVar(&opts.provider, "provider", "", "Model provider: anthropic, openai, openai-responses, or codex (auto-detected if omitted)")
	fs.StringVar(&opts.model, "model", "", "Model name (defaults to HYDRION_MODEL, local models, or provider default)")
	fs.StringVar(&opts.reasoningEffort, "reasoning-effort", "", "Optional reasoning effort level (e.g. low, medium, high, xhigh)")
	fs.StringVar(&opts.baseURL, "base-url", "", "Override provider base URL (defaults to ANTHROPIC_BASE_URL or OPENAI_BASE_URL)")
	fs.StringVar(&opts.apiKey, "api-key", "", "Override provider API key env var")
	fs.StringVar(&opts.cwd, "cwd", sdk.DefaultWorkDir(), "Working directory for sandbox execution")
	fs.StringVar(&opts.traceDir, "trace-dir", sdk.DefaultTraceDir(""), "Directory for session trace output")
	fs.IntVar(&opts.maxSteps, "max-steps", defaultMaxSteps, "Maximum run_code steps per turn")
	fs.StringVar(&opts.prompt, "p", "", "Run a single prompt and exit")
	fs.BoolVar(&opts.listModels, "list-models", false, "List discovered local models and exit")
	fs.BoolVar(&opts.listSessions, "list-sessions", false, "List saved sessions in -trace-dir and exit")
	fs.BoolVar(&opts.allSessions, "all", false, "Include sessions across all workspaces in -list-sessions, -continue, and -inspect latest")
	fs.BoolVar(&opts.dumpLLMRequests, "dump-llm-requests", false, "Write full per-call request payloads to llm_calls/call_NNN.json")
	fs.StringVar(&opts.inspect, "inspect", "", "Inspect a saved session by ID, unique prefix, or 'latest' and exit")
	fs.BoolVar(&opts.inspectFull, "inspect-full", false, "Expand full outbound messages[] in -inspect output")
	fs.StringVar(&opts.replay, "replay", "", "Replay saved trace step(s) in sandbox (e.g. 'latest', '<session_id>', or '<session_id>:8') and exit")
	fs.Var(&opts.mcpSpecs, "mcp", "Mount a stdio MCP server (repeatable: name=command [args...])")
	fs.StringVar(&opts.mcpConfig, "mcp-config", "", "Load stdio MCP servers from JSON config file")
	fs.BoolVar(&opts.autoApprove, "auto-approve", false, "Auto-approve mutating host capability calls")
	fs.BoolVar(&opts.readOnly, "read-only", false, "Enforce OS-level read-only sandbox and disable edit_file")
	fs.BoolVar(&opts.workspaceCaps, "workspace-caps", false, "Mount built-in host.workspace.* RPC capabilities even when local-bun has direct filesystem access")
	fs.BoolVar(&opts.noWorkspaceCaps, "no-workspace-caps", false, "Disable built-in host.workspace.* capabilities (override; skipped by default in local-bun)")
	fs.StringVar(&opts.resume, "resume", "", "Resume a saved session by ID or unique prefix")
	fs.BoolVar(&opts.continueLast, "continue", false, "Resume the latest saved session in -trace-dir")

	if err := fs.Parse(args); err != nil {
		return options{}, err
	}
	opts.extraArgs = fs.Args()
	recordExplicitSwitches(fs, &opts)
	opts.baseTraceDir = opts.traceDir

	if err := validateMode(&opts); err != nil {
		return options{}, err
	}
	if opts.continueLast && strings.TrimSpace(opts.resume) != "" {
		return options{}, errors.New("cannot specify both -resume and -continue")
	}
	if err := normalizeCwd(&opts); err != nil {
		return options{}, err
	}
	return opts, nil
}

func validateMode(opts *options) error {
	opts.mode = strings.ToLower(strings.TrimSpace(opts.mode))
	switch opts.mode {
	case modeAuto, modeREPL, modePrint, modeJSON, modeRPC:
		return nil
	default:
		return fmt.Errorf("unsupported -mode %q (must be repl, print, json, or rpc)", opts.mode)
	}
}

func recordExplicitSwitches(fs *flag.FlagSet, opts *options) {
	setters := map[string]*bool{
		"provider":          &opts.providerSet,
		"model":             &opts.modelSet,
		"reasoning-effort":  &opts.reasoningEffortSet,
		"base-url":          &opts.baseURLSet,
		"api-key":           &opts.apiKeySet,
		"cwd":               &opts.cwdSet,
		"trace-dir":         &opts.traceDirSet,
		"read-only":         &opts.readOnlySet,
		"dump-llm-requests": &opts.dumpLLMRequestsSet,
		"workspace-caps":    &opts.workspaceCapsSet,
	}
	fs.Visit(func(f *flag.Flag) {
		if dst, ok := setters[f.Name]; ok {
			*dst = true
		}
	})
}

func normalizeCwd(opts *options) error {
	raw := cmp.Or(strings.TrimSpace(opts.cwd), sdk.DefaultWorkDir())
	absCwd, err := filepath.Abs(raw)
	if err != nil {
		return fmt.Errorf("resolve cwd %q: %w", raw, err)
	}
	opts.cwd = absCwd
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
