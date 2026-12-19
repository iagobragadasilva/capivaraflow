package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"capivaraflow/internal/app"
	"capivaraflow/internal/domain"
)

// userManageCmds are the account commands for the server itself, straight
// on the database: the way back in when nobody can sign in as an
// administrator any more (the only one was disabled, or lost the role).
// Day to day, the panel and "capi admin user" do the same through the API.
func (c *cli) userManageCmds() []*cobra.Command {
	list := &cobra.Command{
		Use:   "list",
		Short: "List the accounts of this server",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg := c.config()
			st, err := app.OpenStore(cmd.Context(), cfg, app.NewLogger(cfg), true)
			if err != nil {
				return err
			}
			defer st.Close()
			us, err := st.ListUsers(cmd.Context())
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "EMAIL\tNAME\tADMIN\tSTATE\tLAST SIGN-IN")
			for _, u := range us {
				state, last, admin := "active", "-", "no"
				if u.Disabled() {
					state = "disabled"
				}
				if u.LastLoginAt != nil {
					last = u.LastLoginAt.Local().Format("2006-01-02 15:04")
				}
				if u.IsAdmin {
					admin = "yes"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", u.Email, u.Name, admin, state, last)
			}
			return w.Flush()
		},
	}

	// change loads the account of --email, applies fn and saves it.
	change := func(use, short, long string, fn func(u *domain.User) (done, action string)) *cobra.Command {
		var email string
		cmd := &cobra.Command{
			Use: use, Short: short, Long: long, Args: cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				if strings.TrimSpace(email) == "" {
					return errors.New("say which account with --email")
				}
				cfg := c.config()
				ctx := cmd.Context()
				st, err := app.OpenStore(ctx, cfg, app.NewLogger(cfg), true)
				if err != nil {
					return err
				}
				defer st.Close()
				u, err := st.UserByEmail(ctx, email)
				if err != nil {
					return fmt.Errorf("no user with the e-mail %s", strings.TrimSpace(email))
				}
				done, action := fn(&u)
				if err := st.UpdateAccount(ctx, u); err != nil {
					return err
				}
				if u.Disabled() {
					if err := st.DeleteSessions(ctx, u.ID); err != nil {
						return err
					}
				}
				_ = st.Audit(ctx, domain.AuditEvent{UserID: u.ID, Actor: domain.ActorUser, Action: action, Target: u.ID, TargetName: u.Email, Via: "cli"})
				fmt.Printf(done+"\n", u.Email)
				return nil
			},
		}
		cmd.Flags().StringVar(&email, "email", "", "e-mail of the account")
		return cmd
	}

	disable := change("disable", "Switch an account off (it cannot sign in; its sessions and API keys stop)", "",
		func(u *domain.User) (string, string) {
			now := time.Now().UTC()
			u.DisabledAt = &now
			return "%s is disabled", "user.disable"
		})
	enable := change("enable", "Switch a disabled account back on", "",
		func(u *domain.User) (string, string) {
			u.DisabledAt = nil
			return "%s can sign in again", "user.enable"
		})
	var revoke bool
	admin := change("admin", "Make an account an instance administrator (--revoke takes the role away)",
		`Makes the account an instance administrator: it manages users, updates,
backups and every workspace's infrastructure. --revoke takes the role away.
Run it on the server when nobody can sign in as an administrator any more.`,
		func(u *domain.User) (string, string) {
			u.IsAdmin = !revoke
			if revoke {
				return "%s is no longer an administrator", "user.admin.revoke"
			}
			return "%s is an administrator", "user.admin.grant"
		})
	admin.Flags().BoolVar(&revoke, "revoke", false, "take the administrator role away")
	return []*cobra.Command{list, disable, enable, admin}
}
