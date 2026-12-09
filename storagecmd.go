package main

import (
	"errors"
	"fmt"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/pipelineorbit/fc-scaleset/internal/store"
)

func addStorageCommands(cmd *cobra.Command) {
	const defaultStateDir = "/var/lib/fc-scaleset-controller"
	var backupDir, statusDir, restoreDir string
	var opts store.RestoreOptions
	backup := &cobra.Command{
		Use: "backup <file>", Short: "Back up the controller database while it runs",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return store.BackupFile(cmd.Context(), backupDir, args[0])
		},
	}
	backup.Flags().StringVar(&backupDir, "state-dir", defaultStateDir, "The controller's state directory (independent of config)")
	status := &cobra.Command{
		Use: "status", Short: "Show database migration status without changing it",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			all, err := store.StatusFile(cmd.Context(), statusDir)
			if err != nil {
				return err
			}
			out := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			if _, err := fmt.Fprintln(out, "VERSION\tSTATUS\tMIGRATION"); err != nil {
				return err
			}
			for _, m := range all {
				state := "pending"
				if m.Applied {
					state = "applied"
				}
				if _, err := fmt.Fprintf(out, "%d\t%s\t%s\n", m.Version, state, m.Name); err != nil {
					return err
				}
			}
			return out.Flush()
		},
	}
	status.Flags().StringVar(&statusDir, "state-dir", defaultStateDir, "The controller's state directory (independent of config)")
	migrate := &cobra.Command{Use: "migrate", Short: "Inspect controller database migrations", Args: cobra.NoArgs}
	migrate.AddCommand(status)
	restore := &cobra.Command{
		Use: "restore <file>", Short: "Restore the database with the controller stopped",
		Long: "Restore a backup, preserving the current database in backups/. All UI sessions and join tokens are deleted. " +
			"Servers revoked since the backup stay revoked. Restoring costs jobs created since the backup.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			err := store.RestoreFile(cmd.Context(), restoreDir, args[0], opts)
			var ack *store.RestoreAcknowledgement
			if errors.As(err, &ack) {
				for _, name := range ack.Servers {
					if _, writeErr := fmt.Fprintf(cmd.ErrOrStderr(), "Backup server: %q\n", name); writeErr != nil {
						return writeErr
					}
				}
			}
			return err
		},
	}
	restore.Flags().StringVar(&restoreDir, "state-dir", defaultStateDir, "The controller's state directory (independent of config)")
	restore.Flags().StringArrayVar(&opts.DeleteServers, "delete-server", nil, "Revoke a server from the backup (repeat for each server)")
	restore.Flags().BoolVar(&opts.KeepServers, "keep-servers", false, "Acknowledge that no backup server was revoked when the current database is unavailable")
	cmd.AddCommand(backup, migrate, restore)
}
