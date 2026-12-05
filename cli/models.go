package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"hyperion/magpie"
	"hyperion/rpc"
	"hyperion/sdk"
)

const (
	magpieListModelsTimeout = 1500 * time.Millisecond
	magpieRPCTimeout        = 3 * time.Second
)

// printLocalModels renders discovered local models without exposing any keys, tokens, or headers.
func printLocalModels(w io.Writer, homeDir string) error {
	specs, err := sdk.DiscoverLocalModels(homeDir)
	if err != nil {
		return err
	}

	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "MODEL_ID\tPROVIDER\tAPI\tBASE_URL\tSOURCE"); err != nil {
		return err
	}
	for _, s := range specs {
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
			s.ID, s.Provider, s.API, s.BaseURL, s.Source); err != nil {
			return err
		}
	}
	return tw.Flush()
}

// printModelsJSON writes discovered local and optional Magpie models as compact JSON.
func printModelsJSON(ctx context.Context, w io.Writer, homeDir string, opts options) error {
	mr, magpieEnv := buildCLIModelRuntime(ctx, homeDir, opts.cwd, opts, false)
	if magpieEnv != nil {
		defer func() { _ = magpieEnv.Close() }()
	}

	specs := mr.List()
	models := make([]rpc.ModelInfo, 0, len(specs))
	for _, spec := range specs {
		models = append(models, rpc.ModelInfo{
			Provider:       spec.Provider,
			ID:             spec.ID,
			DisplayName:    spec.DisplayName,
			API:            spec.API,
			Source:         spec.Source,
			Reasoning:       len(spec.ThinkingLevels) > 0 || strings.TrimSpace(spec.DefaultThinking) != "",
			ThinkingLevels:  slices.Clone(spec.ThinkingLevels),
			DefaultThinking: spec.DefaultThinking,
			ContextWindow:   spec.ContextWindow,
		})
	}
	return json.NewEncoder(w).Encode(rpc.ListModelsData{Models: models})
}

func buildCLIModelRuntime(
	ctx context.Context,
	homeDir string,
	workDir string,
	opts options,
	includeMagpieMCP bool,
) (*sdk.ModelRuntime, *magpie.Environment) {
	if ctx == nil {
		ctx = context.Background()
	}
	mr, _ := sdk.NewModelRuntime(sdk.ModelRuntimeOptions{HomeDir: homeDir})
	if opts.noMagpie || !shouldLoadMagpie(homeDir, opts) {
		return mr, nil
	}

	timeout := magpieRPCTimeout
	if opts.listModelsJSON {
		timeout = magpieListModelsTimeout
	}
	loadCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	env, _, err := magpie.Load(loadCtx, magpie.LoadOptions{
		WorkDir:       workDir,
		ConfigDir:     opts.magpieConfigDir,
		GatewayAddr:   opts.magpieAddr,
		DisableSkills: true,
		DisableMCP:    !includeMagpieMCP || opts.noMCP,
		HTTPTimeout:   timeout,
	})
	if err != nil || env == nil {
		return mr, nil
	}
	for _, spec := range env.Models {
		if strings.TrimSpace(spec.APIKey) == "" && spec.Source == "magpie" {
			spec.APIKey = "magpie"
		}
		_ = mr.Register(spec)
	}
	return mr, env
}

func shouldLoadMagpie(homeDir string, opts options) bool {
	if strings.TrimSpace(opts.magpieAddr) != "" {
		return true
	}
	configDir := resolveMagpieConfigDir(opts.magpieConfigDir, homeDir)
	if configDir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(configDir, "gateway.json"))
	return err == nil
}

func resolveMagpieConfigDir(override, homeDir string) string {
	trimmed := strings.TrimSpace(override)
	if trimmed != "" {
		if homeDir != "" {
			if trimmed == "~" {
				return homeDir
			}
			if strings.HasPrefix(trimmed, "~/") {
				return filepath.Join(homeDir, strings.TrimPrefix(trimmed, "~/"))
			}
		}
		return trimmed
	}
	if strings.TrimSpace(homeDir) == "" {
		return ""
	}
	return filepath.Join(homeDir, ".config", "magpie")
}
