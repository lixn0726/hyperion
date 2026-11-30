package main

import (
	"fmt"
	"io"
	"text/tabwriter"

	"hydrion/sdk"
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
