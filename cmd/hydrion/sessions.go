package main

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"hydrion"
	"hydrion/internal/scrub"
)

// resolveResumeSessionID resolves a -continue (empty query) or -resume query
// against saved sessions under traceDir using exact then unique-prefix match.
func resolveResumeSessionID(traceDir, query string) (string, error) {
	dir := strings.TrimSpace(traceDir)
	if dir == "" {
		return "", errors.New("trace directory is required to resume a session")
	}
	loc, err := hydrion.FindTraceLocation(dir, "", query)
	if err != nil {
		return "", err
	}
	return loc.SessionID, nil
}

// printSavedSessions renders saved session summaries from traceDir as a table.
func printSavedSessions(w io.Writer, traceDir string) error {
	return printSavedSessionsWithScope(w, traceDir, "", false)
}

// printSavedSessionsWithScope discovers saved sessions under baseTraceDir
// (optionally filtered to filterWorkDir unless includeAll is true) and renders them as a table.
func printSavedSessionsWithScope(w io.Writer, baseTraceDir, filterWorkDir string, includeAll bool) error {
	dir := strings.TrimSpace(baseTraceDir)
	if dir == "" {
		return errors.New("trace directory is required")
	}
	locs, err := hydrion.DiscoverTraces(dir, filterWorkDir, includeAll)
	if err != nil {
		return err
	}

	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	header := "SESSION_ID\tTURNS\tSTEPS\tMODEL\tUPDATED\tPROMPT"
	if includeAll {
		header += "\tWORK_DIR"
	}
	if _, err := fmt.Fprintln(tw, header); err != nil {
		return err
	}
	for _, loc := range locs {
		updated := "-"
		if !loc.UpdatedAt.IsZero() {
			updated = loc.UpdatedAt.Local().Format(time.DateTime)
		}
		prompt := formatPromptPreview(scrub.ScrubText(loc.FirstPrompt), 60)
		if includeAll {
			if _, err := fmt.Fprintf(tw, "%s\t%d\t%d\t%s\t%s\t%s\t%s\n",
				loc.SessionID, loc.Turns, loc.Steps, firstNonEmpty(loc.Model, "-"), updated, prompt, firstNonEmpty(loc.WorkDir, "-")); err != nil {
				return err
			}
			continue
		}
		if _, err := fmt.Fprintf(tw, "%s\t%d\t%d\t%s\t%s\t%s\n",
			loc.SessionID, loc.Turns, loc.Steps, firstNonEmpty(loc.Model, "-"), updated, prompt); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func formatPromptPreview(prompt string, maxRunes int) string {
	single := strings.Join(strings.Fields(prompt), " ")
	if single == "" {
		return "-"
	}
	runes := []rune(single)
	if len(runes) <= maxRunes {
		return single
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}
