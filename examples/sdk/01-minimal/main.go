// Command 01-minimal demonstrates the 5-line zero-config hyperion/sdk happy path:
// auto-discovering local models/env credentials, Bun sandbox, workspace trace, and retry.
package main

import (
	"context"
	"fmt"
	"os"
	"strings"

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

	sess, diags, err := sdk.Open(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = sess.Close(ctx) }()

	for _, d := range diags {
		fmt.Fprintf(os.Stderr, "[%s] %s: %s\n", d.Severity, d.Source, d.Message)
	}

	prompt := "Summarize go.mod and the main exported packages in this repository."
	if len(os.Args) > 1 {
		prompt = strings.Join(os.Args[1:], " ")
	}

	res, err := sess.Prompt(ctx, prompt, nil)
	if err != nil {
		return err
	}
	fmt.Println(res.Reply)
	return nil
}
