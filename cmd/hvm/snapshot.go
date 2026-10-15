package main

import (
	"context"
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/kenaucly/hvm/api"
)

// snapshot runs `hvm snapshot VERB ...`: take NAME LABEL, ls or rm LABEL.
// No verb or an unknown one prints the usage.
func snapshot(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return errUsage
	}
	verb, args := args[0], args[1:]
	switch verb {
	case "take":
		return snapshotTake(ctx, ep, args, stderr)
	case "ls":
		return snapshotLs(ctx, ep, args, stdout, stderr)
	case "rm":
		return snapshotRm(ctx, ep, args, stderr)
	default:
		fmt.Fprint(stderr, usage)
		return errUsage
	}
}

// snapshotTake copies the disks of workspace NAME to a snapshot labelled
// LABEL.
func snapshotTake(ctx context.Context, ep *endpoint, args []string, stderr io.Writer) error {
	pos, err := parseArgs(newFlagSet("snapshot", stderr), args, 2, stderr)
	if err != nil {
		return err
	}
	_, err = ep.client.TakeSnapshot(ctx, pos[0], pos[1])
	return err
}

// snapshotLs prints the snapshots as a table, with their owners when ls
// would show the workspaces' owners.
func snapshotLs(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	if _, err := parseArgs(newFlagSet("snapshot", stderr), args, 0, stderr); err != nil {
		return err
	}
	list, err := ep.client.ListSnapshots(ctx)
	if err != nil {
		return err
	}
	return writeSnapshotTable(stdout, list, showOwner(ep))
}

// snapshotRm deletes the snapshot LABEL.
func snapshotRm(ctx context.Context, ep *endpoint, args []string, stderr io.Writer) error {
	pos, err := parseArgs(newFlagSet("snapshot", stderr), args, 1, stderr)
	if err != nil {
		return err
	}
	return ep.client.RemoveSnapshot(ctx, pos[0])
}

// clone makes the stopped workspace NAME from the snapshot LABEL.
func clone(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	pos, err := parseArgs(newFlagSet("clone", stderr), args, 2, stderr)
	if err != nil {
		return err
	}
	_, err = ep.client.Clone(ctx, pos[0], pos[1])
	return err
}

// restore replaces the disks of the stopped workspace NAME with those of the
// snapshot LABEL.
func restore(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	pos, err := parseArgs(newFlagSet("restore", stderr), args, 2, stderr)
	if err != nil {
		return err
	}
	_, err = ep.client.Restore(ctx, pos[0], pos[1])
	return err
}

// writeSnapshotTable writes list to w as an aligned table, one row per
// snapshot in the given order, with an OWNER column last when owner is set.
// SIZE is the root and data disks' together, CREATED the creation time in
// local time.
func writeSnapshotTable(w io.Writer, list []api.Snapshot, owner bool) error {
	tw := tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
	// Rows end without a tab, so the last column is not padded.
	header := "LABEL\tSOURCE\tSIZE\tCREATED\tSTATE"
	if owner {
		header += "\tOWNER"
	}
	fmt.Fprintln(tw, header)
	for _, x := range list {
		fmt.Fprintf(tw, "%s\t%s\t%d GiB\t%s\t%s", x.Label, x.Source, x.SizeGiB, x.CreatedAt.Local().Format("2006-01-02 15:04"), x.State)
		if owner {
			fmt.Fprintf(tw, "\t%d", x.OwnerUID)
		}
		fmt.Fprintln(tw)
	}
	return tw.Flush()
}
