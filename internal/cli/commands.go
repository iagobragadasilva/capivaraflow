package cli

import (
	"bufio"
	"capivaraflow/internal/config"
	"context"
	"errors"
	"fmt"
	"golang.org/x/term"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"capivaraflow/internal/app"
	"capivaraflow/internal/auth"
	"capivaraflow/internal/ctl"
	"capivaraflow/internal/domain"
)

func (c *cli) serveCmd(fs *pflag.FlagSet) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Start the server (default command)",
		RunE:  func(cmd *cobra.Command, _ []string) error { return c.serve(cmd.Context()) },
	}
	cmd.Flags().AddFlagSet(fs) // same flag objects as the root command
	return cmd
}

func (c *cli) serve(parent context.Context) error {
	if parent == nil {
		parent = context.Background()
	}
	// Wrong values stop the start with the line to fix; unknown keys (typos)
	// are reported and ignored.
	if f := c.v.ConfigFileUsed(); f != "" {
		if data, err := os.ReadFile(f); err == nil {
			bad := 0
			for _, p := range config.Validate(data) {
				level := "warning"
				if !p.Warning {
					level, bad = "error", bad+1
				}
				fmt.Fprintf(os.Stderr, "%s: %s: %s\n", f, level, p)
			}
			if bad > 0 {
				return fmt.Errorf("fix %s and start again (check it with: capi local config validate %s)", f, f)
			}
		}
	}
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	a, err := app.New(ctx, c.config())
	if err != nil {
		return err
	}
	return a.Run(ctx)
}

func (c *cli) migrateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Apply pending database migrations",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg := c.config()
			st, err := app.OpenStore(cmd.Context(), cfg, app.NewLogger(cfg), true)
			if err != nil {
				return err
			}
			return st.Close()
		},
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "Show applied and pending migrations",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg := c.config()
			st, err := app.OpenStore(cmd.Context(), cfg, app.NewLogger(cfg), false)
			if err != nil {
				return err
			}
			defer st.Close()
			applied, pending, err := st.MigrationStatus(cmd.Context())
			if err != nil {
				return err
			}
			fmt.Printf("applied: %v\npending: %v\n", applied, pending)
			return nil
		},
	})
	return cmd
}

func (c *cli) userCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "user", Short: "Accounts, on the server itself (no sign-in needed)",
		Long: `Works on this server's database directly, without signing in: creating the
first account, a new password or the administrator role for someone locked
out, switching an account off. Run it on the server, as root or the service
user. From anywhere else, "capi admin user" does the day-to-day through the API.`}
	var email, name string
	var admin bool
	create := &cobra.Command{
		Use:   "create",
		Short: "Create a user (the first user becomes administrator and gets a workspace)",
		Long:  "Create a user. Missing values are asked interactively; the password can come from CAPIVARAFLOW_NEW_PASSWORD.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			in := bufio.NewReader(os.Stdin)
			ask := func(label string, cur *string) {
				for strings.TrimSpace(*cur) == "" {
					fmt.Print(label + ": ")
					s, err := in.ReadString('\n')
					*cur = strings.TrimSpace(s)
					if err != nil && *cur == "" {
						return
					}
				}
			}
			ask("E-mail", &email)
			ask("Name", &name)
			pw := os.Getenv("CAPIVARAFLOW_NEW_PASSWORD")
			ask("Password (min. 8 characters)", &pw)
			if err := auth.ValidatePassword(pw); err != nil {
				return err
			}
			cfg := c.config()
			ctx := cmd.Context()
			st, err := app.OpenStore(ctx, cfg, app.NewLogger(cfg), true)
			if err != nil {
				return err
			}
			defer st.Close()
			hash, err := auth.HashPassword(pw)
			if err != nil {
				return err
			}
			u := &domain.User{Email: email, Name: name, PasswordHash: hash}
			if n, _ := st.CountUsers(ctx); n == 0 {
				if _, err := st.Bootstrap(ctx, u, "My workspace"); err != nil {
					return err
				}
			} else {
				u.IsAdmin = admin
				if err := st.CreateUser(ctx, u); err != nil {
					return err
				}
				if _, err := st.CreateWorkspace(ctx, u.Name+"'s workspace", u.ID); err != nil {
					return err
				}
			}
			fmt.Printf("user %s created (admin: %v)\n", u.Email, u.IsAdmin)
			return nil
		},
	}
	create.Flags().StringVar(&email, "email", "", "e-mail")
	create.Flags().StringVar(&name, "name", "", "display name")
	create.Flags().BoolVar(&admin, "admin", false, "make the user an instance administrator")
	cmd.AddCommand(create)

	var pwEmail string
	password := &cobra.Command{
		Use:   "password",
		Short: "Set a new password for a user who cannot sign in",
		Long: `Sets a new password for the account with this e-mail and ends its sessions.
For when a password was lost or mistyped: there is no reset by e-mail. The
password is asked twice without showing it, or comes from
CAPIVARAFLOW_NEW_PASSWORD. Run it on the server, as root or the service user.`,
		Example: `  sudo capi local user password --email ana@example.com`,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(pwEmail) == "" {
				return errors.New("say whose password with --email")
			}
			cfg := c.config()
			ctx := cmd.Context()
			st, err := app.OpenStore(ctx, cfg, app.NewLogger(cfg), true)
			if err != nil {
				return err
			}
			defer st.Close()
			u, err := st.UserByEmail(ctx, pwEmail)
			if err != nil {
				return fmt.Errorf("no user with the e-mail %s", strings.TrimSpace(pwEmail))
			}
			pw := os.Getenv("CAPIVARAFLOW_NEW_PASSWORD")
			if pw == "" {
				if pw, err = askNewPassword(); err != nil {
					return err
				}
			}
			if err := auth.ValidatePassword(pw); err != nil {
				return err
			}
			if u.PasswordHash, err = auth.HashPassword(pw); err != nil {
				return err
			}
			if err := st.UpdateUser(ctx, u); err != nil {
				return err
			}
			if err := st.DeleteOtherSessions(ctx, u.ID, ""); err != nil {
				return err
			}
			_ = st.Audit(ctx, domain.AuditEvent{UserID: u.ID, Actor: domain.ActorUser, Action: "auth.password", Target: u.Email, Via: "cli"})
			fmt.Printf("password of %s changed; its sessions were ended\n", u.Email)
			return nil
		},
	}
	password.Flags().StringVar(&pwEmail, "email", "", "e-mail of the account")
	cmd.AddCommand(password)

	var label string
	var days int
	invite := &cobra.Command{
		Use:   "invite",
		Short: "Make a single-use link that lets a person create their own account",
		Long: `Prints the path of an invite link. Hand it to the person however you like
(no e-mail is sent): whoever opens it on this server's address chooses a
password and gets an account with a workspace of their own. The link works
once and until it expires. Administrators can also make and cancel invites
in the panel (Settings); capi admin invite lists and cancels them.`,
		Example: `  capi local user invite --for "Mom" --days 7`,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(label) == "" {
				return errors.New("say who the invite is for with --for")
			}
			if days < 1 || days > 30 {
				return errors.New("--days goes from 1 to 30")
			}
			cfg := c.config()
			st, err := app.OpenStore(cmd.Context(), cfg, app.NewLogger(cfg), true)
			if err != nil {
				return err
			}
			defer st.Close()
			token, hash, err := auth.NewToken("inv_")
			if err != nil {
				return err
			}
			inv, err := st.CreateInvite(cmd.Context(), hash, strings.TrimSpace(label), "", time.Now().Add(time.Duration(days)*24*time.Hour))
			if err != nil {
				return err
			}
			fmt.Printf("Invite for %s, valid until %s. Open on this server's address:\n/invite/%s\n", inv.Label, inv.ExpiresAt.Local().Format("2006-01-02 15:04"), token)
			return nil
		},
	}
	invite.Flags().StringVar(&label, "for", "", "who the invite is for (a note for you)")
	invite.Flags().IntVar(&days, "days", 7, "how many days the link works (1 to 30)")
	cmd.AddCommand(invite)
	cmd.AddCommand(c.userManageCmds()...)
	return cmd
}

// askNewPassword reads a password twice from the terminal without showing it.
func askNewPassword() (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return "", errors.New("no terminal to ask the password on; set CAPIVARAFLOW_NEW_PASSWORD")
	}
	fmt.Print("New password (min. 8 characters): ")
	a, err := term.ReadPassword(fd)
	fmt.Println()
	if err != nil {
		return "", err
	}
	fmt.Print("Repeat it: ")
	b, err := term.ReadPassword(fd)
	fmt.Println()
	if err != nil {
		return "", err
	}
	if string(a) != string(b) {
		return "", errors.New("the two passwords differ; nothing was changed")
	}
	return string(a), nil
}

// versionCmd prints this capi's version on the first line (scripts read it)
// and, when there is a context, the version of its server.
func versionCmd() *cobra.Command {
	return &cobra.Command{
		Annotations: map[string]string{noConfig: "1"},
		Use:         "version",
		Short:       "Print this capi's version, and the version of the current context's server",
		Args:        cobra.NoArgs,
		Run: func(cmd *cobra.Command, _ []string) {
			fmt.Println(app.Version)
			name, server, v, err := ctl.ServerVersion(cmd.Context())
			switch {
			case name == "":
				// no context: only this capi
			case err != nil:
				fmt.Printf("server %s (%s): not reachable\n", name, server)
			case v == "":
				fmt.Printf("server %s (%s): version unknown\n", name, server)
			default:
				fmt.Printf("server %s (%s): %s\n", name, server, v)
			}
		},
	}
}
