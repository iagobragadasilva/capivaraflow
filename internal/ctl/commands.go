package ctl

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
	"golang.org/x/term"

	"capivaraflow/internal/domain"
	"capivaraflow/internal/infra/resource"
	"capivaraflow/internal/manifest"
	"capivaraflow/internal/nodes"
)

// Command builds `capi`. annotations marks it (and so every
// subcommand) as not needing the server's config file.
func Command(annotations map[string]string) *cobra.Command {
	root := &cobra.Command{
		Use:   "ctl",
		Short: "Control an capivaraflow server from the terminal (workflows, executions)",
		Long: `Control an capivaraflow server through its REST API, from this machine or any other.

Start by connecting with an API key (Settings > API keys in the panel):

  capi login https://capivaraflow.example.com

In CI and scripts, set CAPIVARAFLOW_SERVER and CAPIVARAFLOW_TOKEN instead.`,
		Example: `  capi workflow
  capi workflow run "Daily report"
  capi workflow execution logs <execution>
  capi export "Daily report" > report.yaml
  capi apply -f report.yaml
  capi explain workflow`,
		Annotations:   annotations,
		SilenceUsage:  true,
		SilenceErrors: false,
	}
	root.AddCommand(loginCmd(), logoutCmd(), listCmd(), showCmd(), runCmd(), logsCmd(),
		exportCmd(), applyCmd(), deleteCmd(), explainCmd(), apiCmd(), serverUpdateCmd())
	root.AddCommand(resourceGroups()...)
	return root
}

func connect() (*Client, error) {
	s, err := Load()
	if err != nil {
		return nil, err
	}
	c, err := NewClient(s)
	if err != nil {
		return nil, err
	}
	if c.Workspace == "" {
		return nil, errors.New("no workspace chosen: run capi login again")
	}
	connected = c
	return c, nil
}

// connected is the client of the command running, so a question asked
// before a change can name its target first.
var connected *Client

// --- login ------------------------------------------------------------------

type workspace struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Role string `json:"role"`
}

func loginCmd() *cobra.Command {
	var s Settings
	var wsName, name string
	var withToken bool
	cmd := &cobra.Command{
		Use:   "login URL",
		Short: "Sign in to a server through the browser and save it as a context",
		Long: `Signs this terminal in to a capivaraflow server and saves the login as a
context: a name for that server (by default its host[:port], or --name), which
becomes the current context. Every command then acts on the current context;
see them all with "capi status", switch with "capi use NAME", or pick one for a
single command with --context NAME.

It shows a code and opens the panel in the browser: check the code and press
Authorize there, and the terminal gets its own API key (revocable in
Settings > API keys). Without a browser here, open the address it prints on any
device. Logging in again to a saved server replaces its key.

On the server itself no login is needed: capi reads the server's
data_dir/ctl.yaml (see ctl_file) as the context "local", like kubectl on a k3s node.

For scripts, pipe an API key instead (or set CAPIVARAFLOW_SERVER and CAPIVARAFLOW_TOKEN):

  echo "$TOKEN" | capi login https://capivaraflow.example.com

The contexts are kept in ~/.config/capivaraflow/ctl.yaml, readable by you only.`,
		Example: `  capi login https://capivaraflow.example.com
  capi login https://capivaraflow.example.com --name prod
  capi login http://localhost:7731 --name dev --workspace Marketing
  capi login https://capivaraflow.example.com --with-token   # type an API key`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				s.Server = args[0]
			}
			if s.Server == "" {
				return errors.New("name the server: capi login https://capivaraflow.example.com")
			}
			if !strings.Contains(s.Server, "://") {
				s.Server = "https://" + s.Server
				if isLocal(s.Server) {
					s.Server = "http://" + strings.TrimPrefix(s.Server, "https://")
				}
			}
			ctxName, err := contextFor(s.Server, name)
			if err != nil {
				return err
			}
			approvedWS := ""
			if s.Token == "" {
				if withToken || !term.IsTerminal(int(os.Stdin.Fd())) {
					tok, err := readToken()
					if err != nil {
						return err
					}
					s.Token = tok
				} else {
					tok, ws, _, err := browserLogin(cmd.Context(), s)
					if err != nil {
						return err
					}
					s.Token, approvedWS = tok, ws
				}
			}
			c, err := NewClient(s)
			if err != nil {
				return err
			}
			var me struct {
				User struct {
					Name  string `json:"name"`
					Email string `json:"email"`
				} `json:"user"`
				Workspaces []workspace `json:"workspaces"`
			}
			if err := c.Do(cmd.Context(), "GET", "/auth/me", nil, &me); err != nil {
				return err
			}
			if len(me.Workspaces) == 0 {
				return errors.New("this account belongs to no workspace")
			}
			chosen := me.Workspaces[0]
			for _, w := range me.Workspaces {
				if w.ID == approvedWS {
					chosen = w
				}
			}
			if wsName != "" {
				found := false
				for _, w := range me.Workspaces {
					if strings.EqualFold(w.Name, wsName) || w.ID == wsName {
						chosen, found = w, true
					}
				}
				if !found {
					return fmt.Errorf("no workspace named %q (yours: %s)", wsName, wsNames(me.Workspaces))
				}
			}
			c.Settings.Workspace = chosen.ID
			c.Settings.Context = ctxName
			file, err := Save(c.Settings)
			if err != nil {
				return err
			}
			fmt.Printf("Logged in to %s as %s, workspace %q (%s).\nSaved as the context %q, now the current one, in %s.\n", c.Server, me.User.Name, chosen.Name, chosen.Role, ctxName, file)
			if c.Insecure {
				fmt.Fprintln(os.Stderr, "warning: --insecure: the server's certificate is not checked. Use it only for tests.")
			}
			if strings.HasPrefix(c.Server, "http://") && !isLocal(c.Server) {
				fmt.Fprintln(os.Stderr, "warning: the connection is not encrypted (http://); the token can be read on the network. Use https://.")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&s.Server, "server", "", "server address, e.g. https://capivaraflow.example.com (or give it as the argument)")
	cmd.Flags().StringVar(&s.Token, "token", "", "API key instead of the browser (prefer --with-token, so it stays out of the shell history)")
	cmd.Flags().BoolVar(&withToken, "with-token", false, "type or pipe an API key instead of signing in through the browser")
	cmd.Flags().StringVar(&wsName, "workspace", "", "workspace to use (default: your first)")
	cmd.Flags().StringVar(&name, "name", "", "name of the context (default: the server's host[:port])")
	cmd.Flags().BoolVar(&s.Insecure, "insecure", false, "do not check the TLS certificate (self-signed test servers only)")
	return cmd
}

func isLocal(server string) bool {
	u, err := url.Parse(server)
	if err != nil {
		return false
	}
	h := u.Hostname()
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

func wsNames(ws []workspace) string {
	var n []string
	for _, w := range ws {
		n = append(n, w.Name)
	}
	return strings.Join(n, ", ")
}

func readToken() (string, error) {
	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprint(os.Stderr, "API key: ")
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(b)), nil
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && err != io.EOF {
		return "", err
	}
	if line = strings.TrimSpace(line); line == "" {
		return "", errors.New("no API key given")
	}
	return line, nil
}

func logoutCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "logout [NAME]",
		Short: "Forget a context (without a name, the current one)",
		Long: `Forgets a saved context: its server address and API key are removed from
ctl.yaml. The API key itself still works until it is deleted in the panel
(Settings > API keys). The context "local" (this machine's server) is not saved
and cannot be forgotten.`,
		Example: `  capi logout
  capi logout staging`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			f, _, err := readCtlFile()
			if err != nil {
				return err
			}
			name := contextFlag
			if len(args) == 1 {
				name = args[0]
			}
			if name == "" {
				name = f.Current
			}
			if name == "" {
				return errors.New("no current context to log out of; name one (see capi status)")
			}
			c, ok := f.find(name)
			if !ok {
				if name == LocalContext {
					return errors.New(`"local" is this machine's server, read from its data_dir/ctl.yaml: there is no login to forget`)
				}
				return fmt.Errorf("no context named %q (%s)", name, knownNames(f))
			}
			keep := f.Contexts[:0]
			for _, x := range f.Contexts {
				if x.Name != name {
					keep = append(keep, x)
				}
			}
			f.Contexts = keep
			wasCurrent := f.Current == name
			if wasCurrent {
				f.Current = ""
			}
			if _, err := writeCtlFile(f); err != nil {
				return err
			}
			fmt.Printf("Logged out of %s (%s). The API key itself still works until it is deleted in the panel.\n", name, c.Server)
			if wasCurrent && len(f.Contexts) > 0 {
				fmt.Printf("There is no current context now: choose one with capi use NAME (%s).\n", strings.Join(f.names(), ", "))
			}
			return nil
		},
	}
}

// --- list -------------------------------------------------------------------

type workflowSummary struct {
	ID                 string     `json:"id"`
	ProjectID          string     `json:"projectId"`
	FolderID           string     `json:"folderId,omitempty"`
	Name               string     `json:"name"`
	Description        string     `json:"description"`
	Active             bool       `json:"active"`
	PublishedVersionID *string    `json:"publishedVersionId"`
	NodeCount          int        `json:"nodeCount"`
	UpdatedAt          time.Time  `json:"updatedAt"`
	LastStatus         string     `json:"lastStatus,omitempty"`
	LastRunAt          *time.Time `json:"lastRunAt,omitempty"`
}

type project struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Workflows int    `json:"workflows"`
	Tables    int    `json:"tables"`
	Apps      int    `json:"apps"`
	Infra     int    `json:"infra"`
}

type executionSummary struct {
	ID           string     `json:"id"`
	WorkflowID   string     `json:"workflowId"`
	WorkflowName string     `json:"workflowName"`
	Status       string     `json:"status"`
	Mode         string     `json:"mode"`
	Error        string     `json:"error,omitempty"`
	CreatedAt    time.Time  `json:"createdAt"`
	StartedAt    *time.Time `json:"startedAt"`
	FinishedAt   *time.Time `json:"finishedAt"`
}

func listCmd() *cobra.Command {
	var output, projectName, workflowName string
	var failed bool
	var limit int
	cmd := &cobra.Command{
		Use:   "list workflows|executions|projects|connections|tables|apps|applications|routes|jobs|types",
		Short: "List workflows, executions, projects, connections, data tables, apps, infrastructure or step types",
		Example: `  capi workflow
  capi workflow --project Billing
  capi workflow execution --failed
  capi workflow execution --workflow "Daily report" -o json`,
		Args:      cobra.ExactArgs(1),
		ValidArgs: []string{"workflows", "executions", "projects", "connections", "tables", "apps", "applications", "routes", "jobs", "types"},
		RunE: func(cmd *cobra.Command, args []string) error {
			// Infrastructure has its own commands now.
			if name, ok := map[string]string{"application": "deployment", "route": "route", "job": "job"}[strings.TrimSuffix(args[0], "s")]; ok {
				return fmt.Errorf("use: capi infra %s list", name)
			}
			c, err := connect()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			switch strings.TrimSuffix(args[0], "s") {
			case "workflow":
				projects, err := c.projects(ctx)
				if err != nil {
					return err
				}
				var list []workflowSummary
				path := "/workflows"
				if projectName != "" {
					p, err := findProject(projects, projectName)
					if err != nil {
						return err
					}
					path += "?projectId=" + url.QueryEscape(p.ID)
				}
				if err := c.Do(ctx, "GET", c.ws(path), nil, &list); err != nil {
					return err
				}
				return render(output, list, func(t *table) {
					t.head("NAME", "PROJECT", "STATE", "STEPS", "LAST RUN", "UPDATED")
					for _, w := range list {
						last := "-"
						if w.LastRunAt != nil {
							last = w.LastStatus + " " + ago(*w.LastRunAt)
						}
						t.row(w.Name, projectNameOf(projects, w.ProjectID), state(w), fmt.Sprint(w.NodeCount), last, ago(w.UpdatedAt))
					}
				})
			case "execution":
				q := url.Values{}
				if failed {
					q.Set("status", "error")
				}
				if limit > 0 {
					q.Set("limit", fmt.Sprint(limit))
				}
				if workflowName != "" {
					wf, err := c.findWorkflow(ctx, workflowName)
					if err != nil {
						return err
					}
					q.Set("workflowId", wf.ID)
				}
				var list []executionSummary
				if err := c.Do(ctx, "GET", c.ws("/executions?"+q.Encode()), nil, &list); err != nil {
					return err
				}
				return render(output, list, func(t *table) {
					t.head("ID", "WORKFLOW", "STATUS", "STARTED BY", "WHEN", "TOOK")
					for _, e := range list {
						t.row(e.ID, e.WorkflowName, e.Status, e.Mode, ago(e.CreatedAt), took(e.StartedAt, e.FinishedAt))
					}
				})
			case "app":
				var list []domain.App
				if err := c.Do(ctx, "GET", c.ws("/apps"+projectQuery(projectName)), nil, &list); err != nil {
					return err
				}
				projectOf, err := c.projectNamer(ctx)
				if err != nil {
					return err
				}
				return render(output, list, func(t *table) {
					t.head("NAME", "PROJECT", "ADDRESS", "ACCESS", "PAGES", "UPDATED")
					for _, a := range list {
						t.row(a.Name, projectOf(a.ProjectID), "/apps/"+a.ID, a.Access, fmt.Sprint(len(a.Pages)), ago(a.UpdatedAt))
					}
				})
			case "table":
				var list []tableInfo
				path := "/tables"
				if projectName != "" {
					path += "?project=" + url.QueryEscape(projectName)
				}
				if err := c.Do(ctx, "GET", c.ws(path), nil, &list); err != nil {
					return err
				}
				if output != "" && output != "table" {
					return render(output, list, nil)
				}
				places, err := c.placeNames(ctx, list)
				if err != nil {
					return err
				}
				return render(output, list, func(t *table) {
					t.head("NAME", "PROJECT", "FOLDER", "ROWS", "COLUMNS", "UPDATED")
					for _, x := range list {
						cols := make([]string, len(x.Columns))
						for i, c := range x.Columns {
							cols[i] = c.Name + ":" + c.Type
						}
						p, f := places(x)
						t.row(x.Name, p, f, fmt.Sprint(x.Rows), strings.Join(cols, " "), ago(x.UpdatedAt))
					}
				})
			case "project":
				list, err := c.projects(ctx)
				if err != nil {
					return err
				}
				return render(output, list, func(t *table) {
					t.head("NAME", "WORKFLOWS", "TABLES", "APPS", "INFRA")
					for _, p := range list {
						t.row(p.Name, fmt.Sprint(p.Workflows), fmt.Sprint(p.Tables), fmt.Sprint(p.Apps), fmt.Sprint(p.Infra))
					}
				})
			case "connection":
				var list []struct {
					ID        string    `json:"id"`
					Name      string    `json:"name"`
					Type      string    `json:"type"`
					UpdatedAt time.Time `json:"updatedAt"`
				}
				if err := c.Do(ctx, "GET", c.ws("/credentials"), nil, &list); err != nil {
					return err
				}
				return render(output, list, func(t *table) {
					t.head("NAME", "TYPE", "UPDATED")
					for _, x := range list {
						t.row(x.Name, x.Type, ago(x.UpdatedAt))
					}
				})
			case "type":
				ds, err := c.types(ctx)
				if err != nil {
					return err
				}
				if output != "" && output != "table" {
					return render(output, ds, nil)
				}
				fmt.Print(manifest.ExplainTypes(ds))
				return nil
			}
			return fmt.Errorf("unknown kind %q: use workflows, executions, projects, connections or types", args[0])
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "table", "table, json or yaml")
	cmd.Flags().StringVar(&projectName, "project", "", "only workflows or tables of this project (tables: \"none\" for those in no project)")
	cmd.Flags().StringVar(&workflowName, "workflow", "", "only executions of this workflow")
	cmd.Flags().BoolVar(&failed, "failed", false, "only failed executions")
	cmd.Flags().IntVar(&limit, "limit", 20, "most executions to list")
	return cmd
}

func state(w workflowSummary) string {
	switch {
	case w.Active:
		return "active"
	case w.PublishedVersionID != nil:
		return "published"
	}
	return "draft"
}

func (c *Client) projects(ctx context.Context) ([]project, error) {
	var list []project
	return list, c.Do(ctx, "GET", c.ws("/projects"), nil, &list)
}

func (c *Client) types(ctx context.Context) ([]nodes.Descriptor, error) {
	var ds []nodes.Descriptor
	return ds, c.Do(ctx, "GET", "/node-types", nil, &ds)
}

func findProject(ps []project, name string) (project, error) {
	var names []string
	for _, p := range ps {
		if strings.EqualFold(p.Name, name) || p.ID == name {
			return p, nil
		}
		names = append(names, p.Name)
	}
	return project{}, fmt.Errorf("no project named %q (projects: %s)", name, strings.Join(names, ", "))
}

func projectNameOf(ps []project, id string) string {
	for _, p := range ps {
		if p.ID == id {
			return p.Name
		}
	}
	return "-"
}

// findWorkflow finds a workflow by id or name (any project).
func (c *Client) findWorkflow(ctx context.Context, ref string) (workflowSummary, error) {
	var list []workflowSummary
	if err := c.Do(ctx, "GET", c.ws("/workflows"), nil, &list); err != nil {
		return workflowSummary{}, err
	}
	var hits []workflowSummary
	for _, w := range list {
		if w.ID == ref {
			return w, nil
		}
		if strings.EqualFold(w.Name, ref) {
			hits = append(hits, w)
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return workflowSummary{}, fmt.Errorf("no workflow named %q (see: capi workflow)", ref)
	}
	var ids []string
	for _, h := range hits {
		ids = append(ids, h.ID)
	}
	return workflowSummary{}, fmt.Errorf("%d workflows are named %q; use the id: %s", len(hits), ref, strings.Join(ids, ", "))
}

// --- show -------------------------------------------------------------------

func showCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "show workflow NAME | show execution ID | show table NAME",
		Short: "Show the details of a workflow or an execution, or the rows of a data table",
		Example: `  capi workflow show "Daily report"
  capi workflow execution show 0193a7c2-...
  capi data table show quotes -o json`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			switch strings.TrimSuffix(args[0], "s") {
			case "table":
				var page struct {
					Rows  []map[string]any `json:"rows"`
					Total int64            `json:"total"`
				}
				if err := c.Do(ctx, "GET", c.ws("/tables/"+url.PathEscape(args[1])+"/rows?limit=1000"), nil, &page); err != nil {
					return err
				}
				var meta struct {
					Columns []struct {
						Name string `json:"name"`
					} `json:"columns"`
				}
				if err := c.Do(ctx, "GET", c.ws("/tables/"+url.PathEscape(args[1])), nil, &meta); err != nil {
					return err
				}
				return render(output, page.Rows, func(t *table) {
					head := []string{"ID"}
					for _, c := range meta.Columns {
						head = append(head, strings.ToUpper(c.Name))
					}
					t.head(head...)
					for _, r := range page.Rows {
						row := []string{fmt.Sprint(r["id"])}
						for _, c := range meta.Columns {
							v := r[c.Name]
							if v == nil {
								row = append(row, "-")
							} else {
								row = append(row, fmt.Sprint(v))
							}
						}
						t.row(row...)
					}
				})
			case "workflow":
				sum, err := c.findWorkflow(ctx, args[1])
				if err != nil {
					return err
				}
				var wf struct {
					workflowSummary
					Revision int `json:"revision"`
					Graph    struct {
						Nodes []struct {
							Name     string `json:"name"`
							Type     string `json:"type"`
							Disabled bool   `json:"disabled"`
						} `json:"nodes"`
					} `json:"graph"`
				}
				if err := c.Do(ctx, "GET", c.ws("/workflows/"+sum.ID), nil, &wf); err != nil {
					return err
				}
				if output != "" && output != "table" {
					var raw any
					if err := c.Do(ctx, "GET", c.ws("/workflows/"+sum.ID), nil, &raw); err != nil {
						return err
					}
					return render(output, raw, nil)
				}
				projects, _ := c.projects(ctx)
				t := newTable()
				t.row("Name:", wf.Name)
				t.row("ID:", wf.ID)
				t.row("Project:", projectNameOf(projects, wf.ProjectID))
				if wf.Description != "" {
					t.row("Description:", wf.Description)
				}
				t.row("State:", state(sum))
				t.row("Updated:", ago(wf.UpdatedAt)+fmt.Sprintf(" (revision %d)", wf.Revision))
				if sum.LastRunAt != nil {
					t.row("Last run:", sum.LastStatus+" "+ago(*sum.LastRunAt))
				}
				t.flush()
				fmt.Println("\nSteps:")
				t = newTable()
				for _, n := range wf.Graph.Nodes {
					extra := ""
					if n.Disabled {
						extra = "(disabled)"
					}
					t.row("  "+n.Name, n.Type, extra)
				}
				t.flush()
				fmt.Printf("\nAs a file: capi export %q\n", wf.Name)
				return nil
			case "execution":
				ex, err := c.execution(ctx, args[1])
				if err != nil {
					return err
				}
				if output != "" && output != "table" {
					return render(output, ex, nil)
				}
				printExecution(ex, "", true)
				return nil
			}
			return fmt.Errorf("unknown kind %q: use workflow or execution", args[0])
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "table", "table, json or yaml")
	return cmd
}

// --- run and logs ----------------------------------------------------------

type nodeRun struct {
	NodeName   string                      `json:"nodeName"`
	Status     string                      `json:"status"`
	Input      []map[string]any            `json:"input"`
	Output     map[string][]map[string]any `json:"output"`
	Error      string                      `json:"error,omitempty"`
	StartedAt  time.Time                   `json:"startedAt"`
	FinishedAt *time.Time                  `json:"finishedAt"`
	DurationMs int64                       `json:"durationMs"`
	Logs       []struct {
		Time    time.Time `json:"time"`
		Message string    `json:"message"`
	} `json:"logs,omitempty"`
}

type execution struct {
	ID         string     `json:"id"`
	WorkflowID string     `json:"workflowId"`
	Status     string     `json:"status"`
	Mode       string     `json:"mode"`
	Error      string     `json:"error,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
	StartedAt  *time.Time `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt"`
	NodeRuns   []nodeRun  `json:"nodeRuns"`
	Check      bool       `json:"check,omitempty"`
	Plan       []planStep `json:"plan,omitempty"`
}

// planStep is what one step of a check run would do (domain.PlanStep).
type planStep struct {
	NodeName string `json:"nodeName"`
	Status   string `json:"status"`
	Changes  []struct {
		Action string `json:"action"`
		Target string `json:"target"`
		Detail string `json:"detail"`
	} `json:"changes,omitempty"`
	Unchanged int    `json:"unchanged,omitempty"`
	Error     string `json:"error,omitempty"`
}

// printPlan shows a check run the way "terraform plan" or "ansible
// --check" would: what would change, step by step, then the totals.
func printPlan(ex execution) {
	fmt.Fprintf(os.Stderr, "Check run %s: %s. Nothing was changed.\n", ex.ID, ex.Status)
	if ex.Error != "" {
		fmt.Fprintf(os.Stderr, "Error: %s\n", ex.Error)
	}
	changes, skipped := 0, 0
	for _, st := range ex.Plan {
		switch st.Status {
		case "change":
			fmt.Printf("%s\n", st.NodeName)
			for _, c := range st.Changes {
				line := "  ~ " + c.Action
				if c.Target != "" {
					line += "  " + c.Target
				}
				if c.Detail != "" {
					line += "  (" + c.Detail + ")"
				}
				fmt.Println(line)
				changes++
			}
			if st.Unchanged > 0 {
				fmt.Printf("  = %d already as asked\n", st.Unchanged)
			}
		case "none":
			fmt.Printf("%s\n  = already as asked\n", st.NodeName)
		case "skipped":
			fmt.Printf("%s\n  ? not run: it changes things and cannot say what beforehand\n", st.NodeName)
			skipped++
		case "error":
			fmt.Printf("%s\n  ! %s\n", st.NodeName, st.Error)
		}
	}
	if len(ex.Plan) == 0 {
		fmt.Println("No step of this workflow changes anything.")
	}
	fmt.Printf("\nPlan: %d to change, %d not checked.\n", changes, skipped)
}

func finished(status string) bool {
	return status == "success" || status == "error" || status == "canceled"
}

func (c *Client) execution(ctx context.Context, id string) (execution, error) {
	var ex execution
	return ex, c.Do(ctx, "GET", c.ws("/executions/"+url.PathEscape(id)), nil, &ex)
}

func runCmd() *cobra.Command {
	var data, dataFile, output string
	var noWait, check bool
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "run WORKFLOW",
		Short: "Run a workflow and show what each step did",
		Long: `Runs the workflow's current draft, as the Run button does, waits for it to
finish and shows each step. The command fails when the execution fails, so it
can gate a CI job. Data for the trigger comes from --data or --data-file.

With --check nothing is changed: steps that only read run as usual, steps
that manage containers, applications, jobs or send HTTP calls say what they
would do, and other steps with side effects are not run. The plan is shown
instead of the result.`,
		Example: `  capi workflow run "Daily report"
  capi workflow run "New customer" --data '{"email": "ana@example.com"}'
  capi workflow run "Import" --data-file input.json --no-wait
  capi workflow run "Deploy the shop" --check        # what would change`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			wf, err := c.findWorkflow(ctx, args[0])
			if err != nil {
				return err
			}
			body := map[string]any{}
			if dataFile != "" {
				b, err := readInput(dataFile)
				if err != nil {
					return err
				}
				data = string(b)
			}
			if data != "" {
				var td map[string]any
				if err := json.Unmarshal([]byte(data), &td); err != nil {
					return fmt.Errorf("--data must be a JSON object: %w", err)
				}
				body["triggerData"] = td
			}
			if check {
				body["check"] = true
			}
			var started struct {
				ExecutionID string `json:"executionId"`
			}
			if err := c.Do(ctx, "POST", c.ws("/workflows/"+wf.ID+"/run"), body, &started); err != nil {
				return err
			}
			if noWait {
				fmt.Println(started.ExecutionID)
				return nil
			}
			fmt.Fprintf(os.Stderr, "Running %q (execution %s)\n", wf.Name, started.ExecutionID)
			ex, err := c.follow(ctx, started.ExecutionID, timeout, output == "table" || output == "")
			if err != nil {
				return err
			}
			if output != "" && output != "table" {
				if err := render(output, ex, nil); err != nil {
					return err
				}
			} else if ex.Check {
				printPlan(ex)
			} else {
				printResult(ex)
			}
			if ex.Status != "success" {
				return fmt.Errorf("the execution ended with %s", ex.Status)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&data, "data", "", "trigger data, a JSON object")
	cmd.Flags().StringVar(&dataFile, "data-file", "", "file with the trigger data (- for standard input)")
	cmd.Flags().BoolVar(&noWait, "no-wait", false, "start it and print the execution id")
	cmd.Flags().BoolVar(&check, "check", false, "change nothing and show what the run would change")
	cmd.Flags().DurationVar(&timeout, "timeout", 30*time.Minute, "how long to wait")
	cmd.Flags().StringVarP(&output, "output", "o", "table", "table, json or yaml")
	return cmd
}

func logsCmd() *cobra.Command {
	var follow bool
	var step, output string
	cmd := &cobra.Command{
		Use:   "logs EXECUTION",
		Short: "Show what each step of an execution received and returned",
		Example: `  capi workflow execution logs 0193a7c2-...
  capi workflow execution logs 0193a7c2-... -f               # follow until it ends
  capi workflow execution logs 0193a7c2-... --step "Get the rate"`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			var ex execution
			if follow {
				ex, err = c.follow(ctx, args[0], 24*time.Hour, true)
			} else {
				ex, err = c.execution(ctx, args[0])
			}
			if err != nil {
				return err
			}
			if output != "" && output != "table" {
				return render(output, ex, nil)
			}
			if !follow {
				printExecution(ex, step, step != "")
			} else if step != "" {
				printExecution(ex, step, true)
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "follow the execution until it ends")
	cmd.Flags().StringVar(&step, "step", "", "show the full input and output of this step")
	cmd.Flags().StringVarP(&output, "output", "o", "table", "table, json or yaml")
	return cmd
}

// follow polls an execution until it ends, printing each step as it finishes.
func (c *Client) follow(ctx context.Context, id string, timeout time.Duration, show bool) (execution, error) {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	printed := map[int]bool{}
	for {
		ex, err := c.execution(ctx, id)
		if err != nil {
			if ctx.Err() != nil {
				return ex, fmt.Errorf("stopped waiting; it may still be running: capi workflow execution logs %s -f", id)
			}
			return ex, err
		}
		if show {
			for i, r := range ex.NodeRuns {
				if !printed[i] && (finished(r.Status) || r.Status == "skipped") {
					printed[i] = true
					printStep(r)
				}
			}
		}
		if finished(ex.Status) {
			return ex, nil
		}
		select {
		case <-ctx.Done():
			return ex, fmt.Errorf("stopped waiting; it may still be running: capi workflow execution logs %s -f", id)
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func mark(status string) string {
	switch status {
	case "success":
		return "ok  "
	case "error":
		return "FAIL"
	case "skipped":
		return "skip"
	case "canceled":
		return "stop"
	}
	return "... "
}

func printStep(r nodeRun) {
	items := 0
	for _, out := range r.Output {
		items += len(out)
	}
	line := fmt.Sprintf("  %s %-32s %6s  %d item(s)", mark(r.Status), r.NodeName, fmt.Sprintf("%dms", r.DurationMs), items)
	if r.Error != "" {
		line += "\n         " + r.Error
	}
	fmt.Fprintln(os.Stderr, line)
}

func printExecution(ex execution, step string, details bool) {
	fmt.Printf("Execution %s: %s (started by %s, %s, took %s)\n", ex.ID, ex.Status, ex.Mode, ago(ex.CreatedAt), took(ex.StartedAt, ex.FinishedAt))
	if ex.Error != "" {
		fmt.Printf("Error: %s\n", ex.Error)
	}
	found := false
	for _, r := range ex.NodeRuns {
		if step != "" && !strings.EqualFold(r.NodeName, step) {
			continue
		}
		found = true
		if !details {
			items := 0
			for _, out := range r.Output {
				items += len(out)
			}
			fmt.Printf("  %s %-32s %6s  %d item(s)\n", mark(r.Status), r.NodeName, fmt.Sprintf("%dms", r.DurationMs), items)
			if r.Error != "" {
				fmt.Printf("         %s\n", r.Error)
			}
			continue
		}
		fmt.Printf("\n== %s (%s, %dms)\n", r.NodeName, r.Status, r.DurationMs)
		if r.Error != "" {
			fmt.Printf("Error: %s\n", r.Error)
		}
		for _, l := range r.Logs {
			fmt.Printf("log %s %s\n", l.Time.Local().Format("15:04:05"), l.Message)
		}
		fmt.Println("Input:")
		printJSON(r.Input, "  ")
		ports := make([]string, 0, len(r.Output))
		for p := range r.Output {
			ports = append(ports, p)
		}
		sort.Strings(ports)
		for _, p := range ports {
			fmt.Printf("Output (%s):\n", p)
			printJSON(r.Output[p], "  ")
		}
	}
	if step != "" && !found {
		fmt.Printf("No step named %q ran in this execution.\n", step)
	} else if !details {
		fmt.Printf("\nDetails of a step: capi workflow execution logs %s --step NAME\n", ex.ID)
	}
}

// printResult shows the output of the last step that ran.
func printResult(ex execution) {
	fmt.Fprintf(os.Stderr, "Execution %s: %s, took %s\n", ex.ID, ex.Status, took(ex.StartedAt, ex.FinishedAt))
	if ex.Error != "" {
		fmt.Fprintf(os.Stderr, "Error: %s\n", ex.Error)
	}
	for i := len(ex.NodeRuns) - 1; i >= 0; i-- {
		r := ex.NodeRuns[i]
		if r.Status != "success" {
			continue
		}
		var items []map[string]any
		for _, out := range r.Output {
			items = append(items, out...)
		}
		fmt.Fprintf(os.Stderr, "Result of %q:\n", r.NodeName)
		b, _ := json.MarshalIndent(items, "", "  ")
		fmt.Println(string(b))
		return
	}
}

func printJSON(v any, indent string) {
	b, _ := json.MarshalIndent(v, indent, "  ")
	s := string(b)
	const max = 4000
	if len(s) > max {
		s = s[:max] + "\n" + indent + "... (cut; use -o json for everything)"
	}
	fmt.Println(indent + s)
}

// --- export, apply, delete --------------------------------------------------

func exportCmd() *cobra.Command {
	var out, kind string
	var asApp bool
	cmd := &cobra.Command{
		Use:   "export WORKFLOW | export --kind app|table|KIND [NAME]",
		Short: "Print a workflow, an app, a table or an infrastructure resource as a YAML file",
		Long: `Prints the workflow's draft as a simple YAML file, to keep in git, review and
apply elsewhere. Secrets are never included: connections appear by name.
See the format with: capi explain workflow`,
		Example: `  capi export "Daily report" > daily-report.yaml
  capi export "Daily report" -o daily-report.yaml
  capi export --kind table quotes -o quotes.yaml
  capi export --kind deployment api -o api.yaml
  capi export --kind infra -o infra.yaml      # every infrastructure resource`,
		Args: func(cmd *cobra.Command, args []string) error {
			if k, _ := cmd.Flags().GetString("kind"); (k == "infra" || resource.KindOf(k) != nil) && len(args) == 0 {
				return nil
			}
			return cobra.ExactArgs(1)(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var data []byte
			if asApp {
				kind = "app"
			}
			if kind == "table" {
				if data, err = exportTable(cmd.Context(), c, args[0]); err != nil {
					return err
				}
			} else if kind != "" && kind != "app" && kind != "workflow" {
				name := ""
				if len(args) == 1 {
					name = args[0]
				}
				if kind == "infra" {
					kind = ""
				}
				if data, err = exportInfra(cmd.Context(), c, kind, name); err != nil {
					return err
				}
			} else if kind == "app" {
				var a domain.App
				if err := c.Do(cmd.Context(), "GET", c.ws("/apps/"+url.PathEscape(args[0])), nil, &a); err != nil {
					return err
				}
				if data, err = manifest.ExportApp(a); err != nil {
					return err
				}
				if a.ProjectID != "" {
					ps, err := c.projects(cmd.Context())
					if err != nil {
						return err
					}
					if name := projectNameOf(ps, a.ProjectID); name != "-" {
						data = manifest.WithProject(data, name)
					}
				}
			} else {
				wf, err := c.findWorkflow(cmd.Context(), args[0])
				if err != nil {
					return err
				}
				if err := c.Do(cmd.Context(), "GET", c.ws("/workflows/"+wf.ID+"/export"), nil, &data); err != nil {
					return err
				}
			}
			if out == "" || out == "-" {
				_, err = os.Stdout.Write(data)
				return err
			}
			if err := os.WriteFile(out, data, 0o644); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "Wrote %s\n", out)
			return nil
		},
	}
	cmd.Flags().StringVarP(&out, "output", "o", "", "file to write (default: standard output)")
	cmd.Flags().BoolVar(&asApp, "app", false, "export the app with this slug instead of a workflow (same as --kind app)")
	cmd.Flags().StringVar(&kind, "kind", "", "what to export: workflow (default), app, table, an infrastructure kind (deployment, route…) or infra (all of it)")
	return cmd
}

// exportInfra prints infrastructure resources (of a kind, or one) as a file.
func exportInfra(ctx context.Context, c *Client, kind, name string) ([]byte, error) {
	var data []byte
	q := url.Values{"kind": {kind}, "name": {name}}
	err := c.Do(ctx, "GET", c.ws("/infra/export?"+q.Encode()), nil, &data)
	return data, err
}

// applyResource applies an app, table, application, route or job file and says what happened.
func applyResource(ctx context.Context, c *Client, kind string, data []byte, dryRun bool) (string, error) {
	switch kind {
	case "app":
		a, err := manifest.ParseApp(data)
		if err != nil {
			return "", err
		}
		// project: NAME puts the app there; without it the app stays where
		// it is (a new one is in no project).
		if name := manifest.FileProject(data); name != "" {
			ps, err := c.projects(ctx)
			if err != nil {
				return "", err
			}
			p, err := findProject(ps, name)
			if err != nil {
				return "", err
			}
			a.ProjectID = p.ID
		}
		var cur domain.App
		exists := c.Do(ctx, "GET", c.ws("/apps/"+url.PathEscape(a.Slug)), nil, &cur) == nil
		if dryRun {
			if exists {
				return fmt.Sprintf("app %q would be replaced (/apps/%s)", a.Name, cur.ID), nil
			}
			return fmt.Sprintf("app %q would be created", a.Name), nil
		}
		var out domain.App
		if exists {
			if err := c.Do(ctx, "PUT", c.ws("/apps/"+cur.ID), a, &out); err != nil {
				return "", err
			}
			return fmt.Sprintf("app %q replaced, at /apps/%s", out.Name, out.ID), nil
		}
		if err := c.Do(ctx, "POST", c.ws("/apps"), a, &out); err != nil {
			return "", err
		}
		return fmt.Sprintf("app %q created, at /apps/%s", out.Name, out.ID), nil
	case "table":
		return applyTable(ctx, c, data, dryRun)
	case "infra":
		var res struct {
			Results []outcome `json:"results"`
		}
		err := c.Do(ctx, "POST", c.ws("/infra/apply"), map[string]any{"yaml": string(data), "dryRun": dryRun}, &res)
		var ae *APIError
		if errors.As(err, &ae) && len(ae.Body) > 0 {
			_ = json.Unmarshal(ae.Body, &res)
		}
		var lines []string
		for _, o := range res.Results {
			lines = append(lines, o.line())
		}
		return strings.Join(lines, "; "), err
	}
	return "", fmt.Errorf("unknown kind %q", kind)
}

type applyResult struct {
	Workflow *struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"workflow"`
	Created   bool                  `json:"created"`
	Changed   bool                  `json:"changed"`
	DryRun    bool                  `json:"dryRun"`
	Published *struct{ Number int } `json:"published"`
	Problems  []manifest.Problem    `json:"problems"`
}

func applyCmd() *cobra.Command {
	var files []string
	var publish, dryRun, strict bool
	cmd := &cobra.Command{
		Use:   "apply -f FILE",
		Short: "Create or update workflows, apps, tables and infrastructure from YAML files",
		Long: `Creates the workflow named in the file, or updates its draft when it exists
(matched by name inside its project). Applying the same file again changes
nothing. --publish also publishes it and turns its triggers on.

A setting a step cannot read (pairs in a shape it does not know, JavaScript
that does not parse) is an error. An unknown setting is a warning; --strict
makes it an error too, so a pipeline stops on a typo.

A file that starts with app: creates or replaces the app with that slug; one
that starts with table: creates the table or adds the columns it lacks (it
never removes columns or rows). Documents with kind: (deployment, route,
secret…) create or update infrastructure; fields they leave out keep their
value, and capi diff -f shows what would change. See: capi explain
app|table|infrastructure`,
		Example: `  capi apply -f daily-report.yaml
  capi apply -f workflows/*.yaml --publish
  capi apply -f daily-report.yaml --dry-run      # only check it
  capi apply -f workflows/*.yaml --strict        # warnings are errors (CI)
  capi apply -f api.yaml                         # kind: deployment, route…
  cat daily-report.yaml | capi apply -f -`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if len(files) == 0 {
				return errors.New("name a file with -f (or -f - for standard input)")
			}
			c, err := connect()
			if err != nil {
				return err
			}
			bad := 0
			for _, f := range files {
				data, err := readInput(f)
				if err != nil {
					return err
				}
				res, err := ApplyWith(cmd.Context(), c, data, ApplyOptions{Publish: publish, DryRun: dryRun, Strict: strict})
				for _, n := range res.Notes {
					fmt.Fprintf(os.Stderr, "%s: %s\n", f, n)
				}
				if err != nil {
					if res.Kind == "" || res.Kind == "workflow" && len(res.Notes) == 0 && !errors.Is(err, errUnprocessable) {
						return fmt.Errorf("%s: %w", f, err)
					}
					if len(res.Notes) == 0 {
						fmt.Fprintf(os.Stderr, "%s: error: %v\n", f, err)
					}
					bad++
					continue
				}
				fmt.Printf("%s: %s\n", f, res.Message)
			}
			if bad > 0 {
				return fmt.Errorf("%d file(s) not applied", bad)
			}
			return nil
		},
	}
	cmd.Flags().StringSliceVarP(&files, "file", "f", nil, "workflow, app, table or infrastructure file (repeat for several; - for standard input)")
	cmd.Flags().BoolVar(&publish, "publish", false, "publish after applying and turn its triggers on")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "only check the file; change nothing")
	cmd.Flags().BoolVar(&strict, "strict", false, "refuse workflow files that have warnings (an unknown setting)")
	return cmd
}

func deleteCmd() *cobra.Command {
	var yes bool
	var resources string
	cmd := &cobra.Command{
		Use:   "delete workflow NAME",
		Short: "Delete a workflow",
		Long: "Deletes a workflow and its history. It asks you to type the name first, unless --yes is given. " +
			"A workflow that manages infrastructure asks what to do with it: keep it (with no owner) or delete it (--resources keep|delete); volumes and secrets are always kept.",
		Example: `  capi workflow delete "Old import"
  capi workflow delete 0193a7c2-... --yes
  capi workflow delete "Shop" --yes --resources keep`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSuffix(args[0], "s") != "workflow" {
				return fmt.Errorf("only workflows can be deleted here, not %q", args[0])
			}
			c, err := connect()
			if err != nil {
				return err
			}
			wf, err := c.findWorkflow(cmd.Context(), args[1])
			if err != nil {
				return err
			}
			if !yes {
				if !term.IsTerminal(int(os.Stdin.Fd())) {
					return errors.New("add --yes to delete without a terminal to confirm on")
				}
				fmt.Fprintf(os.Stderr, "This deletes %q and its executions for good. Type its name to go on: ", wf.Name)
				line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
				if strings.TrimSpace(line) != wf.Name {
					return errors.New("nothing was deleted")
				}
			}
			choice, err := c.resourcesChoice(cmd.Context(), wf, resources)
			if err != nil {
				return err
			}
			path := c.ws("/workflows/" + wf.ID)
			if choice != "" {
				path += "?resources=" + choice
			}
			if err := c.Do(cmd.Context(), "DELETE", path, nil, nil); err != nil {
				return err
			}
			fmt.Printf("Deleted workflow %q.\n", wf.Name)
			return nil
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "do not ask")
	cmd.Flags().StringVar(&resources, "resources", "", "what to do with the infrastructure it manages: keep or delete (volumes and secrets are always kept)")
	return cmd
}

// resourcesChoice asks what to do with the infrastructure a workflow that
// is being deleted manages ("" when it manages none).
func (c *Client) resourcesChoice(ctx context.Context, wf workflowSummary, given string) (string, error) {
	if given != "" && given != "keep" && given != "delete" {
		return "", errors.New("--resources is keep or delete")
	}
	var held []resource.Object
	if err := c.Do(ctx, "GET", c.ws("/workflows/"+wf.ID+"/infra"), nil, &held); err != nil || len(held) == 0 {
		return given, nil
	}
	if given != "" {
		return given, nil
	}
	var names []string
	for _, o := range held {
		names = append(names, o.Kind+"/"+o.Name)
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return "", fmt.Errorf("%q manages %s: add --resources keep or --resources delete", wf.Name, strings.Join(names, ", "))
	}
	fmt.Fprintf(os.Stderr, "%q manages %s.\nKeep them (with no owner) or delete them? Volumes and secrets are kept either way. [keep/delete]: ", wf.Name, strings.Join(names, ", "))
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	switch strings.TrimSpace(strings.ToLower(line)) {
	case "keep":
		return "keep", nil
	case "delete":
		return "delete", nil
	}
	return "", errors.New("nothing was deleted")
}

// --- explain ----------------------------------------------------------------

func explainCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "explain workflow | app | table | infrastructure | KIND | types | TYPE",
		Short: "Explain the file formats and the step types",
		Long: `Quick reference without leaving the terminal:

  capi explain workflow         the YAML format, field by field
  capi explain app              app files and every block
  capi explain table            table files
  capi explain infrastructure   infrastructure files: every kind, its fields and actions
  capi explain deployment       one kind (pod, deployment, service, route, job, volume…)
  capi explain types            every step type, by category
  capi explain http.request     one type: its settings and an example`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if args[0] == "workflow" || args[0] == "workflows" || args[0] == "file" {
				fmt.Print(manifest.Reference)
				return nil
			}
			switch args[0] {
			case "app", "apps":
				fmt.Print(manifest.AppReference)
				return nil
			case "table", "tables":
				fmt.Print(manifest.TableReference)
				return nil
			case "infra", "infrastructure":
				fmt.Print(resource.Reference())
				return nil
			}
			if k := resource.KindOf(args[0]); k != nil {
				fmt.Print(resource.KindReference(*k))
				return nil
			}
			c, err := connect()
			if err != nil {
				return err
			}
			ds, err := c.types(cmd.Context())
			if err != nil {
				return err
			}
			if args[0] == "types" || args[0] == "type" || args[0] == "steps" {
				fmt.Print(manifest.ExplainTypes(ds))
				return nil
			}
			var names []string
			for _, d := range ds {
				if strings.EqualFold(d.Type, args[0]) {
					fmt.Print(manifest.ExplainType(d))
					return nil
				}
				names = append(names, d.Type)
			}
			var near []string
			for _, n := range names {
				if strings.Contains(strings.ToLower(n), strings.ToLower(args[0])) {
					near = append(near, n)
				}
			}
			if len(near) > 0 {
				return fmt.Errorf("no step type %q; similar: %s", args[0], strings.Join(near, ", "))
			}
			return fmt.Errorf("no step type %q (see: capi explain types)", args[0])
		},
	}
}

// --- output helpers ---------------------------------------------------------

type table struct{ w *tabwriter.Writer }

func newTable() *table { return &table{tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)} }

func (t *table) head(cols ...string) { t.row(cols...) }
func (t *table) row(cols ...string)  { fmt.Fprintln(t.w, strings.Join(cols, "\t")) }
func (t *table) flush()              { t.w.Flush() }

// print writes v as JSON or YAML, or as a table built by fill.
func render(format string, v any, fill func(*table)) error {
	switch format {
	case "json":
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	case "yaml":
		// Through JSON, so field names match the API.
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		var generic any
		if err := json.Unmarshal(b, &generic); err != nil {
			return err
		}
		out, err := yaml.Marshal(generic)
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(out)
		return err
	case "table", "":
		if fill == nil {
			return render("yaml", v, nil)
		}
		t := newTable()
		fill(t)
		t.flush()
		return nil
	}
	return fmt.Errorf("unknown output %q: use table, json or yaml", format)
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return t.Local().Format("2006-01-02")
}

func took(start, end *time.Time) string {
	if start == nil {
		return "-"
	}
	stop := time.Now()
	if end != nil {
		stop = *end
	}
	d := stop.Sub(*start)
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return d.Round(100 * time.Millisecond).String()
}

func readInput(name string) ([]byte, error) {
	if name == "-" {
		return io.ReadAll(io.LimitReader(os.Stdin, 8<<20))
	}
	return os.ReadFile(name)
}

func apiCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "api [FILTER]",
		Short: "List the REST API's routes: what each does and who may call it",
		Long: `Prints the server's API reference (GET /api/v1/reference). A filter keeps
the routes whose group, path or description contains it.`,
		Example: `  capi api
  capi api tables
  capi api --json`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			q := url.Values{}
			if len(args) == 1 {
				q.Set("q", args[0])
			}
			if !asJSON {
				q.Set("format", "markdown")
			}
			var out []byte
			if err := c.Do(cmd.Context(), "GET", "/reference?"+q.Encode(), nil, &out); err != nil {
				return err
			}
			_, err = os.Stdout.Write(out)
			return err
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON instead of Markdown")
	return cmd
}
