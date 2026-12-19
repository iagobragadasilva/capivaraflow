package ctl

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"capivaraflow/internal/infra/resource"
)

// Groups of the command line (the headings of "capi --help").
const (
	GroupContext = "context"
	GroupWork    = "work"
	GroupAccount = "account"
	GroupFiles   = "files"
	GroupServer  = "server"
)

// HelpGroups are the headings of "capi --help", in order.
func HelpGroups() []*cobra.Group {
	return []*cobra.Group{
		{ID: GroupContext, Title: "Servers (which server a command acts on: capi status):"},
		{ID: GroupWork, Title: "Work (the sections of the panel):"},
		{ID: GroupAccount, Title: "Settings, workspace and administration:"},
		{ID: GroupFiles, Title: "Files and reference (any section):"},
		{ID: GroupServer, Title: "This machine (runs here, not through a context):"},
	}
}

// Moved marks a command kept, hidden, under an older name: its value is the
// command that replaced it, said once on standard error when it runs.
const Moved = "capivaraflow/moved"

// Commands builds the client commands of capi, grouped like the panel:
// workflow, data, app, infra and room, then settings, workspace and admin,
// each with the same verbs (list, show, create, edit, delete), and a few
// that take files of any section (apply, diff, export, explain). The older
// top-level forms (capi workflows, capi pod, capi update...) stay, hidden, and
// say where they went. annotations marks them as not needing the server's
// config file.
func Commands(annotations map[string]string) []*cobra.Command {
	cur := topLevel()
	group := func(name, short string, subs ...*cobra.Command) *cobra.Command {
		g := &cobra.Command{Use: name, Short: short, Args: cobra.NoArgs}
		g.AddCommand(subs...)
		return g
	}

	workflow := rename(cur["workflows"], "workflow")
	workflow.Short = "Workflows: list, create, edit, run and publish them; their executions and assistant"
	workflow.AddCommand(rename(cur["executions"], "execution", "executions"), cur["assistant"])
	data := group("data", "Data: the workspace's tables (columns, rows, CSV import and export)",
		rename(cur["tables"], "table", "tables"))
	app := rename(cur["apps"], "app")
	app.Short = "Low-code apps: list them, print one as YAML, who can open it, its pictures"
	app.AddCommand(cur["media"])
	infra := cur["infra"]
	infra.Short = "Infrastructure: every kind (pod, deployment, service, route...), the overview, events and usage"
	infra.Long = `Each kind of infrastructure has the same verbs (list, show, create, edit, delete,
and its own actions): capi infra pod, deployment, service, route, domain, job, volume,
secret, config, network, image, build. Files: capi apply -f, capi diff -f,
capi export --kind KIND.

capi infra alone shows the overview; status, events, top, orphans and containers
concern all of them.`
	infra.Example = `  capi infra
  capi infra deployment list
  capi infra deployment create api --image nginx:1.27-alpine --replicas 2 --port 80
  capi infra route create site --host app.example.com --service api
  capi infra events --kind deployment --warnings
  capi infra top`
	for _, k := range resource.Kinds() {
		infra.AddCommand(cur[k.Name])
	}
	room := rename(cur["rooms"], "room")
	settings := group("settings", "Settings: connections (saved credentials), AI providers and node modules",
		rename(cur["connections"], "connection", "connections"),
		rename(cur["providers"], "provider", "providers"),
		rename(cur["modules"], "module", "modules"))
	ws := cur["workspace"]
	singular(ws, "members", "keys", "projects", "folders")
	admin := cur["admin"]
	singular(admin, "users", "invites", "backups", "manifests")
	admin.Short = "Administer the server through its API: update it, accounts, invites, backups, HTTPS, manifests"
	for _, sub := range admin.Commands() {
		if sub.Name() == "update" {
			admin.RemoveCommand(sub) // the older form, replaced by the one below
		}
	}
	// The older "capi admin update --install" installed without asking.
	update := cur["update"]
	install := *update.Flags().Lookup("yes")
	install.Name, install.Shorthand, install.Hidden, install.Usage = "install", "", true, "the older form of --yes"
	update.Flags().AddFlag(&install)
	admin.AddCommand(update)

	out := []*cobra.Command{}
	add := func(id string, cmds ...*cobra.Command) {
		for _, c := range cmds {
			c.GroupID = id
			out = append(out, c)
		}
	}
	add(GroupContext, cur["login"], cur["logout"], cur["use"], cur["status"])
	add(GroupWork, workflow, data, app, infra, room)
	add(GroupAccount, settings, ws, admin)
	add(GroupFiles, cur["apply"], cur["diff"], cur["export"], cur["explain"], cur["api"])
	out = append(out, cur["auth"])

	// The older forms, built again: hidden, each saying where it went.
	old := topLevel()
	moved := map[string]string{
		"workflows": "workflow", "executions": "workflow execution", "assistant": "workflow assistant",
		"rooms": "room", "tables": "data table", "apps": "app", "media": "app media",
		"connections": "settings connection", "providers": "settings provider", "modules": "settings module",
		"update": "admin update",
	}
	for _, k := range resource.Kinds() {
		moved[k.Name] = "infra " + k.Name
	}
	for name, to := range moved {
		c := old[name]
		c.Hidden = true
		c.GroupID = ""
		c.Aliases = nil // the new commands answer to these now
		c.Annotations = map[string]string{Moved: "capi " + to}
		for k, v := range annotations {
			c.Annotations[k] = v
		}
		out = append(out, c)
	}
	for _, c := range out {
		normalize(c)
		if c.Annotations[Moved] == "" {
			c.Annotations = annotations
		}
		c.SilenceUsage = true
	}
	return out
}

// topLevel builds, afresh, every client command as it stood before the
// sections (capi workflows, capi tables, capi pod...), by name.
func topLevel() map[string]*cobra.Command {
	workflows := workflowsCmd()
	workflows.AddCommand(
		named(runCmd(), "run"),
		pass(showCmd(), "show WORKFLOW", "Show a workflow: its steps, versions and state", "workflow", 1),
		pass(exportCmd(), "export WORKFLOW", "Print a workflow as a YAML file (capi apply takes it back)", "", 1),
	)
	executions := executionsCmd()
	executions.AddCommand(
		pass(showCmd(), "show ID", "Show an execution: what each step did", "execution", 1),
		named(logsCmd(), "logs"),
		waitsCmd(),
	)
	assistant := assistantCmd()
	assistant.AddCommand(interactionsCmd())

	// The older "capi auth login/logout/whoami", kept hidden for scripts.
	auth := &cobra.Command{Use: "auth", Short: "Sign in to a server, sign out, and see which account is in use (also capi login, logout, status)", Hidden: true}
	auth.AddCommand(loginCmd(), logoutCmd(), named(whoamiCmd(), "whoami", "status"))

	ws := workspacesCmd()
	ws.Use = "workspace"
	ws.Aliases = []string{"workspaces", "ws"}
	ws.Short = "Your workspaces, and the members, API keys, projects, folders and activity log of the one in use"
	ws.AddCommand(membersCmd(), keysCmd(), projectsCmd(), foldersCmd(), auditCmd())

	admin := &cobra.Command{Use: "admin", Short: "Administer the server through its API: accounts, invites, backups, HTTPS, manifests"}
	oldUpdate := serverUpdateCmd()
	oldUpdate.Hidden = true // the older form of capi admin update
	admin.AddCommand(usersCmd(), invitesCmd(), backupsCmd(), oldUpdate, httpsCmd(), manifestsCmd())

	all := []*cobra.Command{loginCmd(), logoutCmd(), useCmd(), statusCmd(), updateCmd(),
		workflows, executions, assistant, roomsCmd(), tablesCmd(), lowCodeAppsCmd(), mediaCmd(),
		connectionsCmd(), providersCmd(), modulesCmd(), InfraCommand(nil), auth, ws, admin,
		applyCmd(), diffCmd(), named(exportCmd(), "export"), explainCmd(), apiCmd()}
	all = append(all, KindCommands()...)
	out := map[string]*cobra.Command{}
	for _, c := range all {
		out[c.Name()] = c
	}
	return out
}

// rename gives a command a new name, keeping the old one as an alias.
func rename(c *cobra.Command, name string, aliases ...string) *cobra.Command {
	named(c, name, aliases...)
	return c
}

// singular names the given subcommands of c in the singular (members →
// member), the plural kept as an alias.
func singular(c *cobra.Command, plurals ...string) {
	for _, sub := range c.Commands() {
		for _, p := range plurals {
			if sub.Name() == p {
				rename(sub, strings.TrimSuffix(p, "s"), p)
			}
		}
	}
}

// Notice says, on standard error, the new name of a moved command it runs
// under (see Moved).
func Notice(cmd *cobra.Command) {
	if os.Getenv("CAPIVARAFLOW_NO_NOTICE") != "" {
		return
	}
	for p := cmd; p != nil; p = p.Parent() {
		if to := p.Annotations[Moved]; to != "" {
			fmt.Fprintf(stderr, "note: %q is now %q (capi --help)\n", p.CommandPath(), to)
			return
		}
	}
}

// named gives a command another first word (and extra aliases).
func named(c *cobra.Command, name string, aliases ...string) *cobra.Command {
	if f := strings.Fields(c.Use); len(f) > 0 {
		f[0] = name
		c.Use = strings.Join(f, " ")
	}
	c.Aliases = append(c.Aliases, aliases...)
	return c
}

// pass turns one of the older "verb KIND NAME" commands into a "NAME" one
// under a group: kind is put in front of the arguments.
func pass(verb *cobra.Command, use, short, kind string, nargs int) *cobra.Command {
	run := verb.RunE
	c := verb
	c.Use, c.Short, c.Long, c.Example = use, short, "", ""
	c.Args = cobra.ExactArgs(nargs)
	c.RunE = func(cmd *cobra.Command, args []string) error {
		if kind != "" {
			args = append([]string{kind}, args...)
		}
		return run(cmd, args)
	}
	return c
}

// normalize gives every group the same verbs: "show" (also "get"), "delete"
// (also "rm", "remove"), "edit", and "list" (also "ls") for a group that
// lists when called alone.
func normalize(c *cobra.Command) {
	for _, sub := range c.Commands() {
		switch sub.Name() {
		case "get":
			if (c.Name() != "tables" && c.Name() != "table") || !hasChild(c, "show") {
				named(sub, "show", "get")
			}
		case "rm":
			named(sub, "delete", "rm")
		}
		normalize(sub)
	}
	if c.RunE != nil && c.HasSubCommands() && !hasChild(c, "list") && c.Name() != "apply" {
		list := &cobra.Command{
			Use:     "list",
			Aliases: []string{"ls"},
			Short:   "List them (the same as " + c.CommandPath() + " alone)",
			Args:    c.Args,
			RunE:    c.RunE,
		}
		list.Flags().AddFlagSet(c.LocalNonPersistentFlags())
		c.AddCommand(list)
	}
	dedupe(c)
}

func hasChild(c *cobra.Command, name string) bool {
	for _, s := range c.Commands() {
		if s.Name() == name {
			return true
		}
	}
	return false
}

// dedupe drops aliases that are the command's own name or repeated.
func dedupe(c *cobra.Command) {
	seen := map[string]bool{c.Name(): true}
	keep := c.Aliases[:0]
	for _, a := range c.Aliases {
		if !seen[a] {
			seen[a] = true
			keep = append(keep, a)
		}
	}
	c.Aliases = keep
}

// Legacy is the old "capi ctl", kept hidden so scripts that use it go on
// working; it says once where its commands went.
func Legacy(annotations map[string]string) *cobra.Command {
	c := Command(annotations)
	c.Hidden = true
	c.Short = "The older form of the client commands (see capi --help)"
	c.PersistentPreRun = func(cmd *cobra.Command, _ []string) {
		Begin(cmd)
		if os.Getenv("CAPIVARAFLOW_NO_NOTICE") == "" {
			fmt.Fprintln(os.Stderr, `note: "capi ctl ..." is the older form; the same commands are now "capi workflow", "capi workflow execution", "capi login"... (capi --help)`)
		}
	}
	for _, s := range c.Commands() {
		normalize(s)
	}
	return c
}
