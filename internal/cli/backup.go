package cli

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"capivaraflow/internal/backup"
)

// backupCmd restores a backup on this machine. Making, listing and
// downloading backups go through the running server (capi admin backup).
func (c *cli) backupCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "backup",
		Short: "Restore a backup of this server (make them with capi admin backup)",
	}
	var yes bool
	restore := &cobra.Command{
		Use:   "restore FILE",
		Short: "Put a backup back into data_dir (capivaraflow must be stopped)",
		Long: `Restores a backup made by capivaraflow (Settings > Backups, or capi admin backup):
the database (SQLite), the workspaces' tables, the named volumes it holds,
certificates and installed modules.

Stop capivaraflow first (sudo capi local stop). What the backup replaces is
moved to data_dir/before-restore-<time>, not deleted, so a restore can be undone
by moving it back. Volumes the backup does not hold stay as they are.

Connections and AI keys stay encrypted in the backup: start capivaraflow with the
same master key it had when the backup was made. With Postgres or MySQL the
database is not in the backup; restore it with that database's own tools.`,
		Example: `  sudo capi local stop
  sudo -u capivaraflow capi local restore /opt/capivaraflow/data/backups/capivaraflow-20261214-030000.tar.gz
  sudo capi local start`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := c.config()
			if conn, err := net.DialTimeout("tcp", net.JoinHostPort(cfg.Address, cfg.Port), time.Second); err == nil {
				conn.Close()
				return fmt.Errorf("capivaraflow is running on %s:%s: stop it first (sudo capi local stop)", cfg.Address, cfg.Port)
			}
			man, err := backup.ReadManifest(args[0])
			if err != nil {
				return err
			}
			fmt.Printf("Backup made %s by capivaraflow %s (%s).\n", man.Created.Local().Format("2006-01-02 15:04"), man.Version, man.Trigger)
			fmt.Printf("It replaces, in %s:\n", cfg.DataDir)
			if man.Database == "included" {
				fmt.Println("  - the database")
			} else {
				fmt.Printf("  - not the database (%s: restore it with its own tools)\n", man.Driver)
			}
			fmt.Printf("  - the tables of %d workspace(s), certificates and installed modules\n", len(man.Workspaces))
			if len(man.Volumes) > 0 {
				fmt.Printf("  - volumes: %s\n", strings.Join(man.Volumes, ", "))
			}
			if !yes {
				fmt.Print("What it replaces is moved aside, not deleted. Restore? Type yes: ")
				line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
				if strings.TrimSpace(strings.ToLower(line)) != "yes" {
					return fmt.Errorf("not restored")
				}
			}
			_, aside, err := backup.Restore(args[0], cfg.DataDir, filepath.Join(cfg.DataDir, "containers", "volumes"))
			if err != nil {
				if aside != "" {
					return fmt.Errorf("%w (what was there before is in %s)", err, aside)
				}
				return err
			}
			fmt.Printf("Restored. What was there before is in %s.\nStart capivaraflow with the same master key as when the backup was made.\n", aside)
			return nil
		},
	}
	restore.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask for confirmation")
	cmd.AddCommand(restore)
	return cmd
}
