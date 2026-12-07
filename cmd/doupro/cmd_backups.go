package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/arnaudcharles/doupro/internal/backup"
)

func backupsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "backups",
		Short: "List and restore database-volume snapshots",
	}

	var stack string
	list := &cobra.Command{
		Use:   "list",
		Short: "List database snapshot attempts, newest first",
		RunE: func(cmd *cobra.Command, args []string) error {
			snaps, err := client().ListDBSnapshots(cmd.Context(), stack)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(snaps)
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "ID\tCREATED\tSTACK\tDATABASE\tVOLUME\tSIZE\tPAIRED WITH\tSTATUS")
			for _, s := range snaps {
				status := s.Status
				if s.Error != "" {
					status += ": " + s.Error
				}
				_, _ = fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%d\t%s @ %s\t%s\n", s.ID, s.CreatedAt, s.Stack,
					s.SourceContainer, s.Volume, s.SizeBytes, s.AppContainer, shortID(s.AppImageDigest), status)
			}
			return tw.Flush()
		},
	}
	list.Flags().StringVar(&stack, "stack", "", "only this stack")

	var yes bool
	restore := &cobra.Command{
		Use:   "restore <id>",
		Short: "Restore a snapshot into its database container (stops it; writes since the snapshot are lost)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil {
				return fmt.Errorf("invalid snapshot id %q", args[0])
			}
			if !yes {
				return errors.New("restoring replaces the database volume's contents and loses writes made since the snapshot; re-run with --yes to confirm")
			}
			if err := client().RestoreDBSnapshot(cmd.Context(), id); err != nil {
				return err
			}
			fmt.Printf("snapshot %d restored\n", id)
			return nil
		},
	}
	restore.Flags().BoolVar(&yes, "yes", false, "confirm the restore")

	cmd.AddCommand(list, restore)
	return cmd
}

func shortID(id string) string {
	if len(id) > 19 {
		return id[:19]
	}
	return id
}

// dbRestoreHelperCmd runs inside the short-lived restore helper container
// started by internal/backup; never invoked by hand.
func dbRestoreHelperCmd() *cobra.Command {
	var archive, target string
	cmd := &cobra.Command{
		Use: backup.RestoreHelperCommand, Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			err := backup.RunRestoreHelper(archive, target)
			if errors.Is(err, backup.ErrTargetUntouched) {
				_, _ = fmt.Fprintln(os.Stderr, err)
				os.Exit(backup.ExitCodeUntouched)
			}
			return err
		},
	}
	cmd.Flags().StringVar(&archive, "archive", "", "")
	cmd.Flags().StringVar(&target, "target", "", "")
	_ = cmd.MarkFlagRequired("archive")
	_ = cmd.MarkFlagRequired("target")
	return cmd
}
