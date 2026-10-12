package main

import (
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/kenaucly/hvm/api"
)

// writeTable writes ws to w as an aligned table, one row per workspace in
// the given order, with an OWNER column last when owner is set.
func writeTable(w io.Writer, ws []api.Workspace, owner bool) error {
	tw := tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
	// Rows end without a tab, so the last column is not padded.
	header := "NAME\tSTATE\tADDRESS\tVCPUS\tMEMORY\tDISK"
	if owner {
		header += "\tOWNER"
	}
	fmt.Fprintln(tw, header)
	for _, x := range ws {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d MiB\t%d GiB", x.Name, x.State, x.Address, x.VCPUs, x.MemoryMiB, x.DiskGiB)
		if owner {
			fmt.Fprintf(tw, "\t%d", x.OwnerUID)
		}
		fmt.Fprintln(tw)
	}
	return tw.Flush()
}
