// Command 05-runtime-full-control demonstrates two-phase CreateServices +
// NewRuntimeFromServices with explicit ModelRuntime, SettingsStore, ResourceLoader,
// persistent Runtime.Subscribe across NewSession/SwitchSession/Fork, and Diagnostics.
package main

import (
	"context"
	"fmt"
	"os"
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
	workDir := sdk.DefaultWorkDir()
	traceDir, err := os.MkdirTemp("", "hyperion-sdk-runtime-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(traceDir) }()

	// 1. Explicit ModelRuntime with local discovery + programmatic registration/override.
	mr, mrDiags := sdk.NewModelRuntime(sdk.ModelRuntimeOptions{
		DefaultRetryPolicy: &model.RetryPolicy{
			MaxAttempts: 3,
			BaseDelay:   250 * time.Millisecond,
			MaxDelay:    5 * time.Second,
		},
	})
	_ = mr.Register(sdk.ModelSpec{
		ID:      "local-ollama/llama3.3",
		API:     sdk.APIOpenAI,
		BaseURL: "http://127.0.0.1:11434/v1",
		Source:  "programmatic",
	})
	if key := os.Getenv("CUSTOM_OPENAI_KEY"); key != "" {
		mr.SetRuntimeAPIKey(sdk.APIOpenAI, key)
	}

	// 2. Explicit SettingsStore and ResourceLoader.
	settingsStore := sdk.NewInMemorySettingsStore(sdk.Settings{
		MaxSteps: 12,
	})
	resourceLoader := &sdk.DefaultResourceLoader{
		AppendSystemPrompt: []string{"Prefer concise, verifiable engineering answers."},
		AppendSessionEnv:   []string{"runtime_mode: full-control-example"},
		Skills: []sdk.SkillDoc{
			{
				Name:        "repo-check",
				Description: "Verify claims against repository files.",
				Content:     "Inspect go.mod or source files before summarizing.",
			},
		},
	}

	// 3. Phase 1: Assemble shared Services once.
	svc, err := sdk.CreateServices(ctx,
		sdk.WithWorkDir(workDir),
		sdk.WithTraceDir(traceDir),
		sdk.WithModelRuntime(mr),
		sdk.WithSettingsStore(settingsStore),
		sdk.WithResourceLoader(resourceLoader),
	)
	if err != nil {
		return err
	}

	for _, d := range append(mrDiags, svc.Diagnostics...) {
		fmt.Fprintf(os.Stderr, "[diag:%s] %s: %s\n", d.Severity, d.Source, d.Message)
	}

	// 4. Phase 2: Open a managed Runtime over Services.
	rt, err := sdk.NewRuntimeFromServices(ctx, svc,
		sdk.WithApprover(sdk.DenyAll("example runs non-interactively")),
	)
	if err != nil {
		return err
	}
	defer func() { _ = rt.Close(ctx) }()

	// Runtime.Subscribe persists automatically across NewSession, SwitchSession, and Fork.
	unsubEvents := rt.Subscribe(func(ev hyperion.Event) {
		switch ev.Kind {
		case hyperion.EventTurnStart:
			fmt.Fprintf(os.Stderr, "[event] turn %s started\n", ev.TurnID)
		case hyperion.EventTurnEnd:
			fmt.Fprintf(os.Stderr, "[event] turn %s ended (%s)\n", ev.TurnID, ev.Outcome)
		}
	})
	defer unsubEvents()

	unsubChanges := rt.OnSessionChanged(func(ev sdk.SessionChangedEvent) {
		fmt.Fprintf(os.Stderr, "[session_changed] reason=%s prev=%s next=%s\n",
			ev.Reason, ev.PreviousSessionID, ev.Session.State().SessionID)
	})
	defer unsubChanges()

	// Inspect scrubbed model catalog.
	fmt.Printf("[models] %d model(s) available\n", len(rt.ListModels()))

	// Run a turn on session 1, then fork, then create a fresh session, then switch back.
	s1 := rt.Session()
	s1ID := s1.State().SessionID
	if _, err := s1.Prompt(ctx, "Reply briefly with SESSION_ONE.", nil); err != nil {
		return err
	}

	forked, err := rt.Fork(ctx, sdk.ForkOptions{UpToTurn: 1})
	if err != nil {
		return err
	}
	if _, err := forked.Prompt(ctx, "Reply briefly with FORKED_BRANCH.", nil); err != nil {
		return err
	}

	fresh, err := rt.NewSession(ctx)
	if err != nil {
		return err
	}
	if _, err := fresh.Prompt(ctx, "Reply briefly with FRESH_SESSION.", nil); err != nil {
		return err
	}

	if _, err := rt.SwitchSession(ctx, s1ID); err != nil {
		return err
	}

	sessions, err := rt.ListSessions(true)
	if err != nil {
		return err
	}
	fmt.Printf("[sessions] %d persisted session(s); active=%s; diagnostics=%d\n",
		len(sessions), rt.Session().State().SessionID, len(rt.Diagnostics()))
	return nil
}
