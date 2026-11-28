package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"hydrion"
	"hydrion/internal/scrub"
)

func runCompactCommand(errOut io.Writer, sess *hydrion.Session, sigCh <-chan os.Signal) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	type compactCallOutcome struct {
		result hydrion.CompactionResult
		err    error
	}
	done := make(chan compactCallOutcome, 1)
	go func() {
		result, err := sess.Compact(ctx)
		done <- compactCallOutcome{result: result, err: err}
	}()

	var outcome compactCallOutcome
	if sigCh == nil {
		outcome = <-done
	} else {
		select {
		case outcome = <-done:
		case <-sigCh:
			cancel()
			outcome = <-done
		}
	}

	if outcome.err != nil {
		if errors.Is(outcome.err, context.Canceled) {
			fmt.Fprintln(errOut, "\n[compact canceled]")
			return
		}
		fmt.Fprintf(errOut, "error: %s\n", scrub.ScrubText(outcome.err.Error()))
		return
	}
	if !outcome.result.Performed {
		fmt.Fprintln(errOut, "[compact] nothing to compact")
		return
	}
	fmt.Fprintf(errOut, "[compact] kind=%s first_kept_seq=%d%s in=%d out=%d\n",
		outcome.result.Kind,
		outcome.result.FirstKeptSeq,
		formatCompactionMetadata(outcome.result),
		outcome.result.Usage.InputTokens,
		outcome.result.Usage.OutputTokens,
	)
}

func formatCompactionMetadata(outcome hydrion.CompactionResult) string {
	var details strings.Builder
	if outcome.CompartmentID > 0 {
		fmt.Fprintf(&details, " compartment=C%d", outcome.CompartmentID)
	}
	if outcome.ArchivedCount > 0 {
		fmt.Fprintf(&details, " archived=%d", outcome.ArchivedCount)
	}
	return details.String()
}
