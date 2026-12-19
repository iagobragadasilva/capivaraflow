// Package cli defines the capivaraflow command line with cobra. Every command
// reads its configuration through viper (flags > env > capivaraflow.yaml >
// defaults).
package cli

import (
	"os"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"

	"capivaraflow/internal/app"
	"capivaraflow/internal/config"
	"capivaraflow/internal/ctl"
)

type cli struct {
	cfgFile string
	v       *viper.Viper
}

// Execute runs the CLI.
func Execute() error { return newRoot().Execute() }

// newRoot builds the whole command line.
func newRoot() *cobra.Command {
	c := &cli{v: config.New()}
	root := &cobra.Command{
		Use:   "capi",
		Short: "Automations, apps and infrastructure in a single binary",
		Long: "capivaraflow runs workflows, low-code apps and containers. This one binary is the server\n" +
			"and the client that controls servers from any machine.\n\n" +
			"The commands follow the sections of the panel: capi workflow, data, app, infra, room;\n" +
			"then settings, workspace and admin. Each has the same verbs: list, show, create, edit,\n" +
			"delete.\n\n" +
			"They act on the server of the current context: sign in with \"capi login URL\", see\n" +
			"every context and which one is current with \"capi status\", switch with \"capi use NAME\",\n" +
			"or add --context NAME to one command. A command that changes something prints its\n" +
			"target first: → NAME (address).\n\n" +
			"\"capi admin update\" updates that server; \"capi self-update\" updates only this machine's capi.\n" +
			"\"capi local\" acts on this machine's own server (install, start, config), not through a context.",
		SilenceUsage: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			ctl.Begin(cmd)
			ctl.Notice(cmd)
			// Client commands and those that need no server settings run
			// anywhere, by anyone, without reading the server's config file.
			for p := cmd; p != nil; p = p.Parent() {
				if p.Annotations[noConfig] != "" {
					return nil
				}
			}
			return config.ReadFile(c.v, c.cfgFile)
		},
	}
	// The server's own settings: the config file, the database and how it
	// listens. One set of flags, shared by every command that reads them.
	serverFlags := pflag.NewFlagSet("server", pflag.ContinueOnError)
	serverFlags.StringVar(&c.cfgFile, "config", os.Getenv("CAPIVARAFLOW_CONFIG"), "config file (default: $CAPIVARAFLOW_CONFIG, ./capivaraflow.yaml, the user config dir, /etc/capivaraflow, then the install folder's config.yaml)")
	config.BindDBFlags(c.v, serverFlags)
	serveFlags := pflag.NewFlagSet("serve", pflag.ContinueOnError)
	config.BindServeFlags(c.v, serveFlags)

	ctl.Version = app.Version
	ctl.GlobalFlags(root.PersistentFlags())
	root.AddGroup(ctl.HelpGroups()...)
	client := map[string]string{noConfig: "1"}
	root.AddCommand(ctl.Commands(client)...)
	selfUpdate := c.selfUpdateCmd()
	selfUpdate.GroupID, selfUpdate.Annotations = ctl.GroupContext, client
	root.AddCommand(selfUpdate, c.localCmd(serverFlags, serveFlags), versionCmd())

	// The older forms stay, hidden, so services and scripts that use them
	// keep working, each saying where it went: capi server (the units of
	// servers installed before 0.1.52 run "capi server start" and "capi server
	// update"), capi install, and older still: capi serve, capi user, capi ctl...
	server := c.serverCmd(serverFlags, serveFlags)
	server.Hidden, server.GroupID = true, ""
	movedTo(server, "capi local")
	for _, sub := range server.Commands() {
		switch sub.Name() {
		case "start":
			movedTo(sub, "capi local run")
		case "update":
			movedTo(sub, "capi local recover")
		}
	}
	install := installCmd()
	install.Hidden, install.GroupID = true, ""
	movedTo(install, "capi local install")
	root.AddCommand(server, install)
	for _, old := range []*cobra.Command{c.serveCmd(serveFlags), c.migrateCmd(), c.userCmd(), keygenCmd(),
		c.rotateKeyCmd(), c.backupCmd()} {
		old.Hidden = true
		old.PersistentFlags().AddFlagSet(serverFlags)
		root.AddCommand(old)
	}
	root.AddCommand(ctl.Legacy(client))
	for _, cmd := range root.Commands() {
		if cmd.Name() == "update" {
			c.keepOldUpdate(cmd, serverFlags)
		}
	}
	return root
}

// keepOldUpdate lets "capi update" still be the updater of this machine's
// binary when it is given that command's flags (--install, --request,
// --restart, --health, --config...). Before 0.1.18 that was its meaning, and
// the capivaraflow-update unit of servers installed then still runs
// "capivaraflow update --config FILE --request FILE --restart UNIT". Without
// those flags it updates the server of the current context.
func (c *cli) keepOldUpdate(cmd *cobra.Command, serverFlags *pflag.FlagSet) {
	old := c.updateCmd()
	var added []*pflag.Flag
	add := func(f *pflag.Flag) {
		if cmd.Flags().Lookup(f.Name) != nil || (f.Shorthand != "" && cmd.Flags().ShorthandLookup(f.Shorthand) != nil) {
			return
		}
		f.Hidden = true
		cmd.Flags().AddFlag(f)
		added = append(added, f)
	}
	old.Flags().VisitAll(add)
	serverFlags.VisitAll(add)
	run := cmd.RunE
	cmd.RunE = func(cc *cobra.Command, args []string) error {
		for _, f := range added {
			if f.Changed {
				if err := config.ReadFile(c.v, c.cfgFile); err != nil {
					return err
				}
				return old.RunE(cc, args)
			}
		}
		return run(cc, args)
	}
}

// noConfig marks a command that does not read the server configuration.
const noConfig = "capivaraflow/no-config"

func (c *cli) config() *config.Config { return config.Load(c.v) }

// serverCmd groups what runs on the server's own machine: starting it, its
// configuration, database, accounts, keys, updates, backups and service.
func (c *cli) serverCmd(serverFlags, serveFlags *pflag.FlagSet) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "server",
		GroupID: ctl.GroupServer,
		Short:   "THIS machine's server: start it, its config, database, accounts, keys, recovery and service",
		Long: `Commands that act on THIS machine: they run where the server runs and read its
configuration (flags > CAPIVARAFLOW_* environment > config file > defaults), not
through a context. They are for the service and for emergencies. To control a
server, this one included, use the other commands: "capi login URL" (or the
context "local" on the server itself) and "capi status".`,
		Example: `  capi server start
  capi server config init
  capi server users create --email ana@example.com --admin
  sudo capi server service install
  sudo capi server update --install v0.1.29   # recovery, with the server down`,
	}
	cmd.PersistentFlags().AddFlagSet(serverFlags)
	start := c.serveCmd(serveFlags)
	start.Use, start.Short, start.Aliases = "start", "Start the server", []string{"serve", "run"}
	users := c.userCmd()
	users.Use, users.Aliases = "users", []string{"user"}
	restore := c.backupCmd().Commands()[0]
	restore.Short = "Put a backup back into data_dir (stop the server first)"
	cmd.AddCommand(start, c.migrateCmd(), c.configCmd(), users, keygenCmd(), c.rotateKeyCmd(), c.updateCmd(), restore, serviceCmd())
	return cmd
}

// localCmd is "capi local": this machine's own server, run here and not
// through a context. The service commands (install, start, stop...) are
// right under it; "run" starts the server in the foreground.
func (c *cli) localCmd(serverFlags, serveFlags *pflag.FlagSet) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "local",
		GroupID: ctl.GroupServer,
		Short:   "THIS machine's server: install it as a service, start and stop it, its config, accounts, keys and recovery",
		Long: `Commands that act on THIS machine: they run where the server runs and read its
configuration (flags > CAPIVARAFLOW_* environment > config file > defaults), not
through a context. To control a server, this one included, use the other commands:
"capi login URL" (or the context "local" on the server itself) and "capi status".

install, uninstall, start, stop, restart, enable, disable, status and logs manage the
systemd service under /opt/capivaraflow; run starts the server in the foreground
(without systemd, in a container image).`,
		Example: `  sudo capi local install --public-ports
  sudo capi local users create --email ana@example.com --admin
  sudo capi local config validate && sudo capi local restart
  capi local logs -f
  capi local run                               # in the foreground
  sudo capi local recover --install v0.1.29    # with the server down`,
	}
	cmd.PersistentFlags().AddFlagSet(serverFlags)
	run := c.serveCmd(serveFlags)
	run.Use, run.Short, run.Aliases = "run", "Start the server in the foreground (the service runs this)", []string{"serve"}
	users := c.userCmd()
	users.Use, users.Aliases = "user", []string{"users"}
	restore := c.backupCmd().Commands()[0]
	restore.Short = "Put a backup back into data_dir (stop the server first)"
	recover := c.updateCmd()
	recover.Use = "recover"
	cmd.AddCommand(run, c.migrateCmd(), c.configCmd(), users, keygenCmd(), c.rotateKeyCmd(), recover, restore)
	for _, sub := range serviceCmd().Commands() {
		sub.Annotations = map[string]string{noConfig: "1"}
		cmd.AddCommand(sub)
	}
	return cmd
}

// movedTo marks an older command kept hidden: it says where it went.
func movedTo(c *cobra.Command, to string) {
	if c.Annotations == nil {
		c.Annotations = map[string]string{}
	}
	c.Annotations[ctl.Moved] = to
}

// installCmd is "capi install": it makes this machine a server, the same as
// capi server service install.
func installCmd() *cobra.Command {
	for _, sub := range serviceCmd().Commands() {
		if sub.Name() != "install" {
			continue
		}
		sub.GroupID = ctl.GroupServer
		sub.Annotations = map[string]string{noConfig: "1"}
		sub.Short = "Make THIS machine a capivaraflow server (a systemd service; the same as capi server service install)"
		sub.Example = `  sudo capi install
  sudo capi install --address 0.0.0.0 --port 8000 --public-ports`
		return sub
	}
	panic("capi server service has no install")
}
