package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"hyperion"
	"hyperion/magpie"
	"hyperion/model"
	"hyperion/sdk"
	"hyperion/tui"
)

var version = "0.1.0"

const (
	startupTimeout  = 30 * time.Second
	shutdownTimeout = 5 * time.Second
)

type repeatableArgs []string

func (s *repeatableArgs) String() string { return strings.Join(*s, ", ") }

func (s *repeatableArgs) Set(val string) error {
	*s = append(*s, val)
	return nil
}

type cliConfig struct {
	cwd            string
	model          string
	thinking       string
	continueLast   bool
	resume         string
	readOnly       bool
	readOnlySet    bool
	safetyMode     string
	sandboxRuntime string
	approvalEdits  bool
	noSkills       bool
	noMCP          bool
	mcpConfig      string
	mcpSpecs       repeatableArgs
	magpieDir      string
	showVersion    bool
}

func resolveProgName(arg0 string) string {
	trimmed := strings.TrimSpace(arg0)
	if trimmed == "" {
		return "hyperion-tui"
	}
	base := filepath.Base(trimmed)
	if base == "" || base == "." || base == string(filepath.Separator) {
		return "hyperion-tui"
	}
	return base
}

func main() {
	progName := "hyperion-tui"
	if len(os.Args) > 0 {
		progName = resolveProgName(os.Args[0])
	}
	os.Exit(run(progName, os.Args[1:], os.Stdout, os.Stderr))
}

func run(progName string, args []string, stdout, stderr io.Writer) int {
	progName = resolveProgName(progName)
	cfg, err := parseFlags(progName, args, stderr)
	if err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if cfg.showVersion {
		fmt.Fprintf(stdout, "%s %s\n", progName, version)
		return 0
	}
	if cfg.continueLast && strings.TrimSpace(cfg.resume) != "" {
		fmt.Fprintf(stderr, "%s: -continue and -resume are mutually exclusive\n", progName)
		return 2
	}

	workDir, err := resolveAndStatWorkDir(cfg.cwd)
	if err != nil {
		fmt.Fprintf(stderr, "%s: invalid -cwd %q: %v\n", progName, cfg.cwd, err)
		return 2
	}

	// Discover Magpie gateway (optional unless -magpie-dir is specified), models, and skills before entering raw terminal mode.
	loadCtx, stopLoadSig := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	loadCtx, cancelLoad := context.WithTimeout(loadCtx, startupTimeout)
	env, loadDiags, err := magpie.Load(loadCtx, magpie.LoadOptions{
		WorkDir:       workDir,
		ConfigDir:     cfg.magpieDir,
		DisableSkills: cfg.noSkills,
		DisableMCP:    cfg.noMCP,
	})
	cancelLoad()
	stopLoadSig()
	if err != nil {
		if strings.TrimSpace(cfg.magpieDir) != "" {
			fmt.Fprintf(stderr, "%s: failed to load Magpie environment: %v\n", progName, err)
			fmt.Fprintln(stderr, "Hint: ensure the Magpie gateway is running (check ~/.config/magpie/gateway.json or pass -magpie-dir).")
			return 1
		}
		standEnv, standDiags := magpie.LoadStandalone(workDir, cfg.noSkills, nil)
		env = standEnv
		loadDiags = append([]sdk.Diagnostic{{
			Severity: sdk.SeverityWarning,
			Source:   "magpie",
			Message:  fmt.Sprintf("Magpie gateway unavailable (%s); running standalone with local model/MCP discovery", hyperion.ScrubText(err.Error())),
		}}, standDiags...)
	}

	backend := newSDKBackend(env, workDir, loadDiags)
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		_ = backend.Close(shutdownCtx)
	}()

	rt, err := initRuntime(context.Background(), cfg, workDir, env, backend)
	if err != nil {
		fmt.Fprintf(stderr, "%s: failed to initialize runtime: %v\n", progName, err)
		return 1
	}
	backend.setRuntime(rt)

	runErr := tui.Run(context.Background(), backend, tui.Options{
		Version: version,
	})

	var lastSessionID string
	var lastTurns int
	if sess := rt.Session(); sess != nil {
		st := sess.State()
		lastSessionID = st.SessionID
		lastTurns = st.Turns
	}

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), shutdownTimeout)
	closeErr := backend.Close(shutdownCtx)
	cancelShutdown()

	if lastTurns > 0 && lastSessionID != "" {
		fmt.Fprintf(stderr, "Resume this session: %s -resume %s\n", progName, lastSessionID)
	}
	if runErr != nil {
		fmt.Fprintf(stderr, "%s: %v\n", progName, runErr)
		return 1
	}
	if closeErr != nil {
		fmt.Fprintf(stderr, "%s: shutdown warning: %v\n", progName, closeErr)
	}
	return 0
}

func parseFlags(progName string, args []string, stderr io.Writer) (cliConfig, error) {
	var cfg cliConfig
	fs := flag.NewFlagSet(resolveProgName(progName), flag.ContinueOnError)
	fs.SetOutput(stderr)

	fs.StringVar(&cfg.cwd, "cwd", ".", "working directory for the session")
	fs.StringVar(&cfg.model, "model", "", "model ID or query override")
	fs.StringVar(&cfg.thinking, "thinking", "", "initial reasoning effort level")
	fs.BoolVar(&cfg.continueLast, "continue", false, "continue the most recent session in this workspace")
	fs.StringVar(&cfg.resume, "resume", "", "resume a previous session by ID or prefix")
	fs.BoolVar(&cfg.readOnly, "read-only", false, "disable mutating workspace capabilities")
	fs.StringVar(&cfg.safetyMode, "safety-mode", "", "safety mode: readonly, request, auto, or turbo")
	fs.StringVar(&cfg.sandboxRuntime, "sandbox-runtime", "", "sandbox runtime: bun or quickjs")
	fs.BoolVar(&cfg.approvalEdits, "approval-edits", false, "require interactive approval before file edits")
	fs.BoolVar(&cfg.noSkills, "no-skills", false, "disable local skill discovery")
	fs.Var(&cfg.mcpSpecs, "mcp", "mount a stdio or HTTP MCP server (repeatable: name=command [args...] or name=https://url)")
	fs.StringVar(&cfg.mcpConfig, "mcp-config", "", "load stdio/HTTP MCP servers from JSON config file")
	fs.BoolVar(&cfg.noMCP, "no-mcp", false, "disable all MCP server connections (Magpie Hub, local mcp.json, and flags)")
	fs.StringVar(&cfg.magpieDir, "magpie-dir", "", "override Magpie config directory (default ~/.config/magpie)")
	fs.BoolVar(&cfg.showVersion, "version", false, "print version and exit")

	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "read-only" {
			cfg.readOnlySet = true
		}
	})
	if err := validateCLISafetyConfig(&cfg); err != nil {
		if stderr != nil {
			fmt.Fprintf(stderr, "%s: %v\n", resolveProgName(progName), err)
		}
		return cfg, err
	}
	return cfg, nil
}

func validateCLISafetyConfig(cfg *cliConfig) error {
	if rawMode := strings.TrimSpace(cfg.safetyMode); rawMode != "" {
		parsedMode, err := hyperion.ParseSafetyMode(rawMode)
		if err != nil {
			return err
		}
		if cfg.readOnlySet {
			if cfg.readOnly && parsedMode != hyperion.SafetyModeReadOnly {
				return fmt.Errorf("-read-only conflicts with -safety-mode %s", parsedMode)
			}
			if !cfg.readOnly && parsedMode == hyperion.SafetyModeReadOnly {
				return fmt.Errorf("-read-only=false conflicts with -safety-mode %s", parsedMode)
			}
		}
		cfg.safetyMode = string(parsedMode)
	}
	if rawRT := strings.TrimSpace(cfg.sandboxRuntime); rawRT != "" {
		parsedRT, err := hyperion.ParseSandboxRuntime(rawRT)
		if err != nil {
			return err
		}
		cfg.sandboxRuntime = string(parsedRT)
	}
	return nil
}

func resolveAndStatWorkDir(cwd string) (string, error) {
	trimmed := strings.TrimSpace(cwd)
	if trimmed == "" {
		trimmed = "."
	}
	absDir, err := filepath.Abs(trimmed)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(absDir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", absDir)
	}
	return absDir, nil
}

func initRuntime(ctx context.Context, cfg cliConfig, workDir string, env *magpie.Environment, backend *sdkBackend) (*sdk.Runtime, error) {
	modelID := strings.TrimSpace(cfg.model)
	if modelID == "" && env != nil {
		modelID = env.DefaultModel
	}

	opts := []sdk.Option{
		sdk.WithWorkDir(workDir),
		sdk.WithApprover(backend.approve),
		sdk.WithApprovalForEdits(cfg.approvalEdits),
		sdk.WithHooks("tui.telemetry", sdk.Hooks{
			AfterModelCall: func(_ context.Context, resp model.Response, _ time.Time) error {
				backend.recordPromptTokens(resp.Usage.PromptTokens())
				return nil
			},
		}),
	}
	if rawMode := strings.TrimSpace(cfg.safetyMode); rawMode != "" {
		parsedMode, err := hyperion.ParseSafetyMode(rawMode)
		if err != nil {
			return nil, err
		}
		opts = append(opts, sdk.WithSafetyMode(parsedMode))
	} else if cfg.readOnlySet || cfg.readOnly {
		opts = append(opts, sdk.WithReadOnly(cfg.readOnly))
	}
	if rawRT := strings.TrimSpace(cfg.sandboxRuntime); rawRT != "" {
		parsedRT, err := hyperion.ParseSandboxRuntime(rawRT)
		if err != nil {
			return nil, err
		}
		opts = append(opts, sdk.WithSandboxRuntime(parsedRT))
	}
	if env != nil && env.ModelRuntime != nil {
		opts = append(opts, sdk.WithModelRuntime(env.ModelRuntime))
	}
	if env != nil && env.ResourceLoader != nil {
		opts = append(opts, sdk.WithResourceLoader(env.ResourceLoader))
	}
	if cfg.noMCP {
		opts = append(opts, sdk.WithDisableMCP(true))
	} else {
		if strings.TrimSpace(cfg.mcpConfig) != "" {
			opts = append(opts, sdk.WithMCPConfigFile(cfg.mcpConfig))
		}
		if len(cfg.mcpSpecs) > 0 {
			opts = append(opts, sdk.WithMCPFlagSpecs(cfg.mcpSpecs...))
		}
	}
	if modelID != "" {
		opts = append(opts, sdk.WithModel(modelID))
	}
	if thinking := strings.TrimSpace(cfg.thinking); thinking != "" {
		opts = append(opts, sdk.WithReasoningEffort(thinking))
	}
	if cfg.continueLast {
		opts = append(opts, sdk.WithContinueRecent(false))
	} else if resume := strings.TrimSpace(cfg.resume); resume != "" {
		opts = append(opts, sdk.WithResume(resume, false))
	}

	rt, err := sdk.NewRuntime(ctx, opts...)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.thinking) == "" {
		specs := rt.ListModels()
		if len(specs) == 0 && env != nil {
			specs = env.Models
		}
		applyDefaultThinking(rt.Session(), specs)
	}
	return rt, nil
}
