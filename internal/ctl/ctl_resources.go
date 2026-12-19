package ctl

// Noun groups of `capi` that mirror what the panel does outside
// infrastructure: workflows, executions, the assistant's questions, data
// tables, apps, projects and folders, connections, AI providers, members,
// API keys, modules and the audit log. Every command calls the REST API, the
// same one the panel uses, so the server applies the same checks, roles and
// audit entries.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
	"golang.org/x/term"

	"capivaraflow/internal/domain"
)

// resourceGroups are the noun groups added to `capi`.
func resourceGroups() []*cobra.Command {
	return []*cobra.Command{
		workflowsCmd(), executionsCmd(), interactionsCmd(), waitsCmd(), assistantCmd(), roomsCmd(),
		tablesCmd(), lowCodeAppsCmd(),
		projectsCmd(), foldersCmd(),
		connectionsCmd(), providersCmd(),
		membersCmd(), keysCmd(), modulesCmd(), workspacesCmd(), usersCmd(), invitesCmd(), auditCmd(), whoamiCmd(), backupsCmd(), httpsCmd(), manifestsCmd(), mediaCmd(),
	}
}

// --- shared helpers -------------------------------------------------------------

// delegate runs one of the older verb commands (list, show, export) with the
// given arguments and flags, so a noun group and the verb print the same.
func delegate(cmd *cobra.Command, verb *cobra.Command, args []string, flags map[string]string) error {
	verb.SetContext(cmd.Context())
	for k, v := range flags {
		if v == "" {
			continue
		}
		if err := verb.Flags().Set(k, v); err != nil {
			return err
		}
	}
	return verb.RunE(verb, args)
}

// confirmDelete asks the user to type the name of what is about to be
// deleted, unless yes is set.
func confirmDelete(yes bool, what, name string) error {
	if yes {
		return nil
	}
	if connected != nil {
		announceTarget(connected.Context, connected.Server)
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return errors.New("add --yes to delete without a terminal to confirm on")
	}
	fmt.Fprintf(os.Stderr, "This deletes %s %q for good. Type its name to go on: ", what, name)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	if strings.TrimSpace(line) != name {
		return errors.New("nothing was deleted")
	}
	return nil
}

// jsonValue reads a value given on the command line: valid JSON (numbers,
// true/false, null, objects, lists, "quoted text") is taken as such, any
// other text as a string.
func jsonValue(s string) any {
	var v any
	if err := json.Unmarshal([]byte(s), &v); err == nil {
		return v
	}
	return s
}

// keyValues turns repeated KEY=VALUE flags into a map (values as jsonValue).
func keyValues(kvs []string, raw bool) (map[string]any, error) {
	out := map[string]any{}
	for _, kv := range kvs {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("%q: use KEY=VALUE", kv)
		}
		if raw {
			out[strings.TrimSpace(k)] = v
		} else {
			out[strings.TrimSpace(k)] = jsonValue(v)
		}
	}
	return out, nil
}

// readDoc reads JSON or YAML from --data (inline) or a file ("-" is standard
// input), and returns it as JSON-compatible values.
func readDoc(inline, file string) (any, error) {
	var data []byte
	switch {
	case inline != "" && file != "":
		return nil, errors.New("use --data or --file, not both")
	case inline != "":
		data = []byte(inline)
	case file != "":
		b, err := readInput(file)
		if err != nil {
			return nil, err
		}
		data = b
	default:
		return nil, nil
	}
	var v any
	if err := yaml.Unmarshal(data, &v); err != nil { // YAML is a superset of JSON
		return nil, fmt.Errorf("read the data: %w", err)
	}
	return v, nil
}

// readHidden asks for a value on the terminal without echo.
func readHidden(prompt string) (string, error) {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return "", fmt.Errorf("%s: no terminal to ask on; pass it in a file (or standard input)", prompt)
	}
	fmt.Fprint(os.Stderr, prompt+": ")
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	return string(b), err
}

// readLine asks for a value on the terminal, with echo.
func readLine(prompt string) (string, error) {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return "", fmt.Errorf("%s: no terminal to ask on", prompt)
	}
	fmt.Fprint(os.Stderr, prompt+": ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.TrimRight(line, "\r\n"), err
}

// historyWarning is printed when a secret came from a flag.
const historyWarning = "warning: values given as flags can stay in your shell history and are visible to other users in the process list; prefer --from-file, standard input or the prompt for secrets."

func outputFlag(cmd *cobra.Command, output *string) {
	cmd.Flags().StringVarP(output, "output", "o", "table", "table, json or yaml")
}

// --- workflows --------------------------------------------------------------------

func workflowsCmd() *cobra.Command {
	var output, projectName string
	cmd := &cobra.Command{
		Use:     "workflows",
		Aliases: []string{"workflow", "wf"},
		Short:   "List workflows; create, rename, move, publish, activate, restore and delete them",
		Long: `Workflows are found by name (any project, case-insensitive) or id. Their steps
are edited as YAML files: capi export NAME, then capi apply -f FILE.`,
		Example: `  capi workflow
  capi workflow create "Daily report" --project Billing
  capi workflow publish "Daily report" -m "first version"
  capi workflow deactivate "Daily report"
  capi workflow versions "Daily report"
  capi workflow resources "Daily report"
  capi workflow plan "Daily report"`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return delegate(cmd, listCmd(), []string{"workflows"}, map[string]string{"output": output, "project": projectName})
		},
	}
	outputFlag(cmd, &output)
	cmd.Flags().StringVar(&projectName, "project", "", "only workflows of this project")
	cmd.AddCommand(workflowCreateCmd(), workflowEditCmd(), workflowRenameCmd(), workflowMoveCmd(), workflowPublishCmd(),
		workflowActivateCmd(true), workflowActivateCmd(false), workflowVersionsCmd(), workflowResourcesCmd(), workflowPlanCmd(), workflowRestoreCmd(), workflowRemoveCmd())
	return cmd
}

// location resolves --project and --folder to ids; an empty project means
// the server's default (the first project).
func (c *Client) location(cmd *cobra.Command, projectName, folderName string) (projectID, folderID string, err error) {
	if projectName == "" && folderName == "" {
		return "", "", nil
	}
	p, err := c.findProjectNamed(cmd, projectName)
	if err != nil {
		return "", "", err
	}
	if folderName != "" {
		f, err := c.findFolder(cmd, p.ID, folderName)
		if err != nil {
			return "", "", err
		}
		folderID = f.ID
	}
	return p.ID, folderID, nil
}

func workflowCreateCmd() *cobra.Command {
	var projectName, folderName, description string
	cmd := &cobra.Command{
		Use:   "create NAME",
		Short: "Create an empty workflow (steps come from apply or the panel)",
		Example: `  capi workflow create "Daily report"
  capi workflow create Sync --project Billing --folder Imports`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			pid, fid, err := c.location(cmd, projectName, folderName)
			if err != nil {
				return err
			}
			var wf workflowSummary
			body := map[string]any{"name": args[0], "description": description, "projectId": pid, "folderId": fid}
			if err := c.Do(cmd.Context(), "POST", c.ws("/workflows"), body, &wf); err != nil {
				return err
			}
			fmt.Printf("Created workflow %q (%s).\n", wf.Name, wf.ID)
			return nil
		},
	}
	cmd.Flags().StringVar(&projectName, "project", "", "project (default: the first)")
	cmd.Flags().StringVar(&folderName, "folder", "", "folder inside the project")
	cmd.Flags().StringVar(&description, "description", "", "what the workflow does")
	return cmd
}

func workflowEditCmd() *cobra.Command {
	var name, description, errorWorkflow string
	cmd := &cobra.Command{
		Use:   "edit NAME",
		Short: "Change a workflow's name, description or error workflow",
		Example: `  capi workflow edit "Daily report" --description "Sends the dollar rate at 8:00"
  capi workflow edit "Daily report" --error-workflow "Alert on failures"
  capi workflow edit "Daily report" --error-workflow ""`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			body := map[string]any{}
			if cmd.Flags().Changed("name") {
				body["name"] = name
			}
			if cmd.Flags().Changed("description") {
				body["description"] = description
			}
			if cmd.Flags().Changed("error-workflow") {
				body["errorWorkflowId"] = ""
				if errorWorkflow != "" {
					c, err := connect()
					if err != nil {
						return err
					}
					target, err := c.findWorkflow(cmd.Context(), errorWorkflow)
					if err != nil {
						return err
					}
					body["errorWorkflowId"] = target.ID
				}
			}
			if len(body) == 0 {
				return errors.New("nothing to change: use --name, --description or --error-workflow")
			}
			return patchWorkflow(cmd, args[0], body, "Updated")
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "new name")
	cmd.Flags().StringVar(&description, "description", "", "new description")
	cmd.Flags().StringVar(&errorWorkflow, "error-workflow", "", `workflow called when a run fails (it starts at "When a workflow fails"); "" clears it`)
	return cmd
}

func workflowRenameCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "rename NAME NEW-NAME",
		Short:   "Rename a workflow",
		Example: `  capi workflow rename "Daily report" "Morning report"`,
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return patchWorkflow(cmd, args[0], map[string]any{"name": args[1]}, "Renamed")
		},
	}
}

func patchWorkflow(cmd *cobra.Command, ref string, body map[string]any, done string) error {
	c, err := connect()
	if err != nil {
		return err
	}
	wf, err := c.findWorkflow(cmd.Context(), ref)
	if err != nil {
		return err
	}
	var out workflowSummary
	if err := c.Do(cmd.Context(), "PATCH", c.ws("/workflows/"+wf.ID), body, &out); err != nil {
		return err
	}
	fmt.Printf("%s workflow %q.\n", done, out.Name)
	return nil
}

func workflowMoveCmd() *cobra.Command {
	var projectName, folderName string
	var root bool
	cmd := &cobra.Command{
		Use:   "move NAME",
		Short: "Move a workflow to another project or folder",
		Example: `  capi workflow move "Daily report" --project Billing
  capi workflow move "Daily report" --folder Reports
  capi workflow move "Daily report" --root`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			wf, err := c.findWorkflow(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			body := map[string]any{}
			pid := wf.ProjectID
			if projectName != "" {
				p, err := c.findProjectNamed(cmd, projectName)
				if err != nil {
					return err
				}
				pid = p.ID
				body["projectId"] = pid
			}
			switch {
			case root && folderName != "":
				return errors.New("use --folder or --root, not both")
			case root:
				body["folderId"] = ""
			case folderName != "":
				f, err := c.findFolder(cmd, pid, folderName)
				if err != nil {
					return err
				}
				body["folderId"] = f.ID
			}
			if len(body) == 0 {
				return errors.New("say where: --project, --folder or --root")
			}
			return patchWorkflow(cmd, wf.ID, body, "Moved")
		},
	}
	cmd.Flags().StringVar(&projectName, "project", "", "project to move it to")
	cmd.Flags().StringVar(&folderName, "folder", "", "folder (in the new project, or the current one)")
	cmd.Flags().BoolVar(&root, "root", false, "out of any folder, at the top of the project")
	return cmd
}

func workflowPublishCmd() *cobra.Command {
	var message string
	var noActivate bool
	cmd := &cobra.Command{
		Use:   "publish NAME",
		Short: "Publish the draft as a new version and turn its triggers on",
		Long: `Saves the current draft as a new version, the one triggers run. By default
the workflow is also activated (its schedules, webhooks and other triggers
start); --no-activate only publishes.`,
		Example: `  capi workflow publish "Daily report" -m "send at 8:00"
  capi workflow publish "Daily report" --no-activate`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			wf, err := c.findWorkflow(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			var out struct {
				Version  domain.WorkflowVersion `json:"version"`
				Workflow workflowSummary        `json:"workflow"`
			}
			body := map[string]any{"message": message, "activate": !noActivate}
			if err := c.Do(cmd.Context(), "POST", c.ws("/workflows/"+wf.ID+"/publish"), body, &out); err != nil {
				return err
			}
			fmt.Printf("Published %q as version %d (%s).\n", wf.Name, out.Version.Number, state(out.Workflow))
			return nil
		},
	}
	cmd.Flags().StringVarP(&message, "message", "m", "", "what changed in this version")
	cmd.Flags().BoolVar(&noActivate, "no-activate", false, "publish without turning the triggers on")
	return cmd
}

func workflowActivateCmd(on bool) *cobra.Command {
	use, short, done := "activate", "Turn a published workflow's triggers on", "active"
	if !on {
		use, short, done = "deactivate", "Turn a workflow's triggers off (it can still be run by hand)", "inactive"
	}
	return &cobra.Command{
		Use:     use + " NAME",
		Short:   short,
		Example: fmt.Sprintf("  capi workflow %s \"Daily report\"", use),
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			wf, err := c.findWorkflow(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if err := c.Do(cmd.Context(), "POST", c.ws("/workflows/"+wf.ID+"/activate"), map[string]any{"active": on}, nil); err != nil {
				return err
			}
			fmt.Printf("Workflow %q is %s.\n", wf.Name, done)
			return nil
		},
	}
}

func (c *Client) versions(cmd *cobra.Command, wfID string) ([]domain.WorkflowVersion, error) {
	var vs []domain.WorkflowVersion
	return vs, c.Do(cmd.Context(), "GET", c.ws("/workflows/"+wfID+"/versions"), nil, &vs)
}

func workflowVersionsCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:     "versions NAME",
		Short:   "List a workflow's published versions",
		Example: `  capi workflow versions "Daily report"`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			wf, err := c.findWorkflow(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			vs, err := c.versions(cmd, wf.ID)
			if err != nil {
				return err
			}
			return render(output, vs, func(t *table) {
				t.head("VERSION", "STEPS", "PUBLISHED", "MESSAGE", "CURRENT")
				for _, v := range vs {
					cur := ""
					if wf.PublishedVersionID != nil && *wf.PublishedVersionID == v.ID {
						cur = "*"
					}
					t.row(fmt.Sprint(v.Number), fmt.Sprint(len(v.Graph.Nodes)), ago(v.CreatedAt), dash(v.Message), cur)
				}
			})
		},
	}
	outputFlag(cmd, &output)
	return cmd
}

// linkedResource is one item of GET .../workflows/{id}/resources.
type linkedResource struct {
	Kind   string   `json:"kind"`
	Name   string   `json:"name"`
	ID     string   `json:"id,omitempty"`
	Exists bool     `json:"exists"`
	State  string   `json:"state,omitempty"`
	Rows   *int64   `json:"rows,omitempty"`
	Via    []string `json:"via"`
	Steps  []string `json:"steps,omitempty"`
}

func workflowResourcesCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "resources NAME",
		Short: "List the tables, apps and infrastructure a workflow uses or its assistant created",
		Long: `Tables and infrastructure its steps name, apps whose blocks call it, and what the
assistant created in its conversation. MISSING means a step names it but it does not
exist.`,
		Example: `  capi workflow resources "Daily report"
  capi workflow resources "Daily report" -o json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			wf, err := c.findWorkflow(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			var res map[string][]linkedResource
			if err := c.Do(cmd.Context(), "GET", c.ws("/workflows/"+wf.ID+"/resources"), nil, &res); err != nil {
				return err
			}
			return render(output, res, func(t *table) {
				t.head("KIND", "NAME", "STATE", "HOW")
				for _, group := range []string{"tables", "apps", "infra"} {
					for _, r := range res[group] {
						state := r.State
						switch {
						case !r.Exists:
							state = "MISSING"
						case r.Rows != nil:
							state = fmt.Sprintf("%d rows", *r.Rows)
						}
						how := strings.Join(r.Via, ", ")
						if len(r.Steps) > 0 {
							how += ": " + strings.Join(r.Steps, ", ")
						}
						t.row(r.Kind, r.Name, dash(state), how)
					}
				}
			})
		},
	}
	outputFlag(cmd, &output)
	return cmd
}

func workflowRestoreCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "restore NAME VERSION",
		Short: "Replace the draft with a published version (publish again to run it)",
		Example: `  capi workflow restore "Daily report" 3
  capi workflow publish "Daily report" -m "back to version 3"`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			wf, err := c.findWorkflow(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			vs, err := c.versions(cmd, wf.ID)
			if err != nil {
				return err
			}
			n, _ := strconv.Atoi(args[1])
			for _, v := range vs {
				if v.ID == args[1] || (n > 0 && v.Number == n) {
					if err := c.Do(cmd.Context(), "POST", c.ws("/workflows/"+wf.ID+"/versions/"+v.ID+"/restore"), map[string]any{}, nil); err != nil {
						return err
					}
					fmt.Printf("The draft of %q is now version %d. Publish it to run it from triggers.\n", wf.Name, v.Number)
					return nil
				}
			}
			return fmt.Errorf("%q has no version %s (see: capi workflow versions %q)", wf.Name, args[1], wf.Name)
		},
	}
}

func workflowRemoveCmd() *cobra.Command {
	var yes bool
	var resources string
	cmd := &cobra.Command{
		Use:     "rm NAME",
		Aliases: []string{"remove", "delete"},
		Short:   "Delete a workflow and its executions",
		Example: `  capi workflow delete "Old import" --yes`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			d := deleteCmd()
			if yes {
				_ = d.Flags().Set("yes", "true")
			}
			if resources != "" {
				_ = d.Flags().Set("resources", resources)
			}
			d.SetContext(cmd.Context())
			return d.RunE(d, []string{"workflow", args[0]})
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "do not ask")
	cmd.Flags().StringVar(&resources, "resources", "", "what to do with the infrastructure it manages: keep or delete (volumes and secrets are always kept)")
	return cmd
}

// --- executions -------------------------------------------------------------------

func executionsCmd() *cobra.Command {
	var output, workflowName string
	var failed bool
	var limit int
	cmd := &cobra.Command{
		Use:     "executions",
		Aliases: []string{"execution", "exec"},
		Short:   "List executions; stop a running one",
		Example: `  capi workflow execution --failed
  capi workflow execution stop 0193a7c2-...
  capi workflow execution logs 0193a7c2-...`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return delegate(cmd, listCmd(), []string{"executions"}, map[string]string{"output": output,
				"workflow": workflowName, "failed": strconv.FormatBool(failed), "limit": strconv.Itoa(limit)})
		},
	}
	outputFlag(cmd, &output)
	cmd.Flags().StringVar(&workflowName, "workflow", "", "only executions of this workflow")
	cmd.Flags().BoolVar(&failed, "failed", false, "only failed executions")
	cmd.Flags().IntVar(&limit, "limit", 20, "most executions to list")
	cmd.AddCommand(&cobra.Command{
		Use:     "stop ID",
		Short:   "Stop a running execution",
		Example: `  capi workflow execution stop 0193a7c2-...`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var out struct {
				Stopped bool `json:"stopped"`
			}
			if err := c.Do(cmd.Context(), "POST", c.ws("/executions/"+url.PathEscape(args[0])+"/stop"), map[string]any{}, &out); err != nil {
				return err
			}
			if !out.Stopped {
				fmt.Println("The execution was not running.")
				return nil
			}
			fmt.Println("Stopped execution", args[0])
			return nil
		},
	})
	return cmd
}

// --- the assistant's questions -------------------------------------------------------

type conversation struct {
	Messages  []domain.Message `json:"messages"`
	Busy      bool             `json:"busy"`
	Pending   []map[string]any `json:"pending"`
	LastError string           `json:"lastError"`
}

func (c *Client) conversation(cmd *cobra.Command, path string) (conversation, error) {
	var conv conversation
	return conv, c.Do(cmd.Context(), "GET", c.ws(path+"/conversation"), nil, &conv)
}

// interactionSummary says in one line what the assistant waits for.
func interactionSummary(p map[string]any) string {
	str := func(k string) string { s, _ := p[k].(string); return s }
	switch str("kind") {
	case "question":
		qs, _ := p["questions"].([]any)
		var parts []string
		for _, q := range qs {
			m, _ := q.(map[string]any)
			parts = append(parts, fmt.Sprintf("%v: %v", m["id"], m["question"]))
		}
		return strings.Join(parts, " | ")
	case "credential":
		return fmt.Sprintf("needs a %s connection: %s", str("credentialType"), str("reason"))
	case "run":
		return fmt.Sprintf("wants to run risky steps (%s risk)", str("risk"))
	}
	if s := str("summary"); s != "" {
		return s
	}
	return "-"
}

func interactionsCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:     "interactions WORKFLOW|-",
		Aliases: []string{"interaction", "asks"},
		Short:   "List what the assistant is waiting for on a workflow; approve, reject or answer it",
		Long: `While the assistant works on a workflow it may stop and ask: to approve a
change (kind patch or infra), to run risky steps (run), to answer questions
(question) or to create a connection (credential). These requests wait on the
server for up to 30 minutes; answer them here or in the panel.`,
		Example: `  capi workflow assistant interactions "Daily report"
  capi workflow assistant interactions approve 0193b1...
  capi workflow assistant interactions reject 0193b1... -m "keep the old URL"
  capi workflow assistant interactions answer 0193b1... --answer format=csv --answer day=monday
  capi workflow assistant interactions approve 0193b1... --connection "Team Telegram"`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			wf, err := c.chatTarget(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			conv, err := c.conversation(cmd, wf.Path)
			if err != nil {
				return err
			}
			return render(output, conv.Pending, func(t *table) {
				t.head("ID", "KIND", "WAITS FOR")
				for _, p := range conv.Pending {
					t.row(fmt.Sprint(p["id"]), fmt.Sprint(p["kind"]), interactionSummary(p))
				}
			})
		},
	}
	outputFlag(cmd, &output)
	cmd.AddCommand(interactionAnswerCmd("approve", true), interactionAnswerCmd("reject", false), interactionAnswerCmd("answer", true))
	return cmd
}

func interactionAnswerCmd(verb string, approved bool) *cobra.Command {
	var message, connection string
	var answers []string
	short := map[string]string{
		"approve": "Approve a change, a run or a connection request",
		"reject":  "Reject it (with -m to tell the assistant why)",
		"answer":  "Answer the assistant's questions (--answer ID=VALUE, repeat for several choices)",
	}[verb]
	cmd := &cobra.Command{
		Use:   verb + " ID",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			body := map[string]any{"approved": approved, "message": message}
			got := map[string]any{}
			for _, kv := range answers {
				k, v, ok := strings.Cut(kv, "=")
				if !ok {
					return fmt.Errorf("%q: use --answer ID=VALUE", kv)
				}
				switch prev := got[k].(type) {
				case nil:
					got[k] = v
				case string:
					got[k] = []string{prev, v}
				case []string:
					got[k] = append(prev, v)
				}
			}
			if connection != "" {
				cred, err := c.findConnection(cmd, connection)
				if err != nil {
					return err
				}
				got["credentialId"] = cred.ID
			}
			if verb == "answer" && len(got) == 0 {
				return errors.New("give at least one --answer ID=VALUE")
			}
			if len(got) > 0 {
				body["answers"] = got
			}
			if err := c.Do(cmd.Context(), "POST", c.ws("/interactions/"+url.PathEscape(args[0])), body, nil); err != nil {
				var ae *APIError
				if errors.As(err, &ae) && ae.Status == 404 {
					return errors.New("no request with this id is waiting (it may have been answered, or timed out)")
				}
				return err
			}
			fmt.Println("Sent.")
			return nil
		},
	}
	cmd.Flags().StringVarP(&message, "message", "m", "", "a note for the assistant")
	if verb != "reject" {
		cmd.Flags().StringArrayVar(&answers, "answer", nil, "ID=VALUE answer to a question (repeat)")
	}
	if verb == "approve" {
		cmd.Flags().StringVar(&connection, "connection", "", "for a connection request: the connection to give it")
	}
	return cmd
}

// --- the assistant ------------------------------------------------------------------

// messageText is what a message shows: its text, and a line per tool used.
func messageText(m domain.Message) string {
	var parts []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Name    string `json:"name"`
		Hidden  bool   `json:"hidden"`
		Content string `json:"content"`
		IsError bool   `json:"isError"`
	}
	_ = json.Unmarshal(m.Parts, &parts)
	var out []string
	for _, p := range parts {
		switch {
		case p.Hidden:
		case p.Type == "text" && strings.TrimSpace(p.Text) != "":
			out = append(out, strings.TrimSpace(p.Text))
		case p.Type == "tool_call":
			out = append(out, "  · "+p.Name)
		case p.Type == "tool_result" && p.IsError:
			msg := strings.Join(strings.Fields(p.Content), " ")
			if len(msg) > 300 {
				msg = msg[:300] + "…"
			}
			out = append(out, "  ✗ "+p.Name+" failed: "+msg)
		case p.Type == "summary":
			out = append(out, "[older messages summarised for the model]\n"+strings.TrimSpace(p.Text))
		}
	}
	return strings.Join(out, "\n")
}

func printMessages(ms []domain.Message) {
	for _, m := range ms {
		if t := messageText(m); t != "" {
			role := m.Role
			if role == "user" && strings.HasPrefix(t, "  ✗ ") {
				role = "tools" // a message of tool results only
			}
			fmt.Printf("%s:\n%s\n\n", role, t)
		}
	}
}

func assistantCmd() *cobra.Command {
	var output string
	var last int
	cmd := &cobra.Command{
		Use:     "assistant WORKFLOW|-",
		Aliases: []string{"chat"},
		Short:   "Talk to the AI assistant of a workflow (or, with -, the workspace's): history, ask, stop, clear",
		Long: `Talks to the AI assistant. WORKFLOW (a name or id) is the conversation in that
workflow's editor; "-" is your conversation with the workspace assistant, the one
the panel opens from any other screen (apps, tables, infrastructure).`,
		Example: `  capi workflow assistant "Daily report"
  capi workflow assistant ask - "Add a chart of orders per day to the Sales app"
  capi workflow assistant ask "Daily report" "Also send the euro rate" --mode ask
  capi workflow assistant stop "Daily report"`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			wf, err := c.chatTarget(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			conv, err := c.conversation(cmd, wf.Path)
			if err != nil {
				return err
			}
			if output == "json" || output == "yaml" {
				return render(output, conv, nil)
			}
			ms := conv.Messages
			if last > 0 && len(ms) > last {
				ms = ms[len(ms)-last:]
			}
			printMessages(ms)
			if len(conv.Pending) > 0 {
				// Busy too, but it does nothing until someone answers.
				fmt.Printf("(the assistant waits for your answer to go on: capi workflow assistant interactions %q)\n", wf.Name)
			} else if conv.Busy {
				fmt.Println("(the assistant is working)")
			}
			var ctxInfo struct {
				Model     string `json:"model"`
				Used      int    `json:"used"`
				Window    int    `json:"window"`
				CompactAt int    `json:"compactAt"`
				External  bool   `json:"external"`
			}
			if c.Do(cmd.Context(), "GET", c.ws(wf.Path+"/conversation/context"), nil, &ctxInfo) == nil && ctxInfo.Window > 0 {
				fmt.Printf("Context (%s): about %d of %d tokens (%d%%); older messages are summarised at %d.\n",
					ctxInfo.Model, ctxInfo.Used, ctxInfo.Window, ctxInfo.Used*100/ctxInfo.Window, ctxInfo.CompactAt)
			}
			return nil
		},
	}
	outputFlag(cmd, &output)
	cmd.Flags().IntVar(&last, "last", 20, "how many of the last messages (0: all)")
	cmd.AddCommand(assistantAskCmd(), assistantSimpleCmd("stop", "Stop the assistant's current answer", "/conversation/stop", "Stopped."),
		assistantSimpleCmd("clear", "Forget the conversation (the workflow is not changed)", "/conversation/clear", "Cleared."),
		assistantCompactCmd())
	return cmd
}

func assistantSimpleCmd(verb, short, path, done string) *cobra.Command {
	return &cobra.Command{
		Use:   verb + " WORKFLOW|-",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			wf, err := c.chatTarget(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if err := c.Do(cmd.Context(), "POST", c.ws(wf.Path+path), map[string]any{}, nil); err != nil {
				return err
			}
			fmt.Println(done)
			return nil
		},
	}
}

func assistantCompactCmd() *cobra.Command {
	var provider, model, focus string
	cmd := &cobra.Command{
		Use:   "compact WORKFLOW|-",
		Short: "Summarise the conversation's older messages to free the model's context",
		Long: `Replaces the older messages the model reads with a summary written by the
model; recent messages stay word for word and every message stays visible.
The assistant also does this by itself when a conversation nears the
model's limit.`,
		Example: `  capi workflow assistant compact "Daily report"
  capi workflow assistant compact "Daily report" --focus "the table columns we agreed on"`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			wf, err := c.chatTarget(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			body := map[string]any{"focus": focus, "model": model}
			if provider != "" {
				p, err := c.findProvider(cmd, provider)
				if err != nil {
					return err
				}
				body["providerId"] = p.ID
			}
			if err := c.Do(cmd.Context(), "POST", c.ws(wf.Path+"/conversation/compact"), body, nil); err != nil {
				return err
			}
			fmt.Println("Summarising. See it with: capi workflow assistant", strconvQuote(wf.Name))
			return nil
		},
	}
	cmd.Flags().StringVar(&provider, "provider", "", "model provider (name or id; default: the workspace's)")
	cmd.Flags().StringVar(&model, "model", "", "model that writes the summary")
	cmd.Flags().StringVar(&focus, "focus", "", "what the summary must keep in detail")
	return cmd
}

func assistantAskCmd() *cobra.Command {
	var mode, provider, model, effort string
	var noWait, replaceLast bool
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "ask WORKFLOW|- MESSAGE",
		Short: "Send a message to the assistant and print its answer",
		Long: `Sends a message to the workflow's assistant and waits for it to finish,
printing its answer. When it stops to ask for approval or answers, the
requests are printed with their ids; answer them with
"capi workflow assistant interactions approve|reject|answer ID" from another terminal.

Modes: plan (talk and propose only), ask (every change needs approval), auto
(edits the draft freely).`,
		Example: `  capi workflow assistant ask "Daily report" "Send it at 9 instead of 8"
  capi workflow assistant ask "Daily report" "Add error handling" --mode auto --no-wait
  capi workflow assistant ask "Daily report" "Send it at 10, not 9" --replace-last`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			wf, err := c.chatTarget(ctx, args[0])
			if err != nil {
				return err
			}
			before, err := c.conversation(cmd, wf.Path)
			if err != nil {
				return err
			}
			body := map[string]any{"text": args[1], "mode": mode, "model": model, "effort": effort}
			sent := len(before.Messages)
			if replaceLast {
				last := -1
				for i, m := range before.Messages {
					if m.Role == "user" {
						last = i
					}
				}
				if last < 0 {
					return errors.New("there is no message of yours to replace in this conversation")
				}
				body["replaceFrom"], sent = before.Messages[last].ID, last
			}
			if provider != "" {
				p, err := c.findProvider(cmd, provider)
				if err != nil {
					return err
				}
				body["providerId"] = p.ID
			}
			if err := c.Do(ctx, "POST", c.ws(wf.Path+"/conversation/messages"), body, nil); err != nil {
				return err
			}
			if noWait {
				fmt.Println("Sent. Read the answer with: capi workflow assistant", strconvQuote(wf.Name))
				return nil
			}
			seen := sent + 1 // the message just sent
			asked := map[string]bool{}
			deadline := time.Now().Add(timeout)
			for {
				time.Sleep(time.Second)
				conv, err := c.conversation(cmd, wf.Path)
				if err != nil {
					return err
				}
				if len(conv.Messages) > seen {
					var news []domain.Message
					for _, m := range conv.Messages[seen:] {
						if m.Role == "assistant" {
							news = append(news, m)
						}
					}
					printMessages(news)
					seen = len(conv.Messages)
				}
				for _, p := range conv.Pending {
					id := fmt.Sprint(p["id"])
					if !asked[id] {
						asked[id] = true
						fmt.Printf("The assistant waits for you (%v): %s\n  capi workflow assistant interactions approve|reject|answer %s\n\n", p["kind"], interactionSummary(p), id)
					}
				}
				if !conv.Busy {
					if conv.LastError != "" {
						return fmt.Errorf("the assistant stopped: %s", conv.LastError)
					}
					return nil
				}
				if time.Now().After(deadline) {
					return fmt.Errorf("the assistant is still working after %s; follow with: capi workflow assistant %s", timeout, strconvQuote(wf.Name))
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				default:
				}
			}
		},
	}
	cmd.Flags().StringVar(&mode, "mode", "", "plan, ask or auto (default: the server's)")
	cmd.Flags().StringVar(&provider, "provider", "", "AI provider by name (default: the workspace's)")
	cmd.Flags().StringVar(&model, "model", "", "model (default: the provider's)")
	cmd.Flags().StringVar(&effort, "effort", "", "how much the model reasons: off, low, medium, high or max (default: high)")
	cmd.Flags().BoolVar(&noWait, "no-wait", false, "send and return at once")
	cmd.Flags().BoolVar(&replaceLast, "replace-last", false, "put this message in the place of your last one: it and the answers after it leave the conversation")
	cmd.Flags().DurationVar(&timeout, "timeout", 30*time.Minute, "how long to wait for the answer")
	return cmd
}

// chatTarget is the conversation an assistant command talks to: a
// workflow's (by name or id), or with "-" the workspace assistant, the one
// the panel opens from any other screen.
type chatTarget struct{ Path, Name string }

func (c *Client) chatTarget(ctx context.Context, arg string) (chatTarget, error) {
	if arg == "-" {
		return chatTarget{Path: "/assistant", Name: "-"}, nil
	}
	wf, err := c.findWorkflow(ctx, arg)
	if err != nil {
		return chatTarget{}, err
	}
	return chatTarget{Path: "/workflows/" + wf.ID, Name: wf.Name}, nil
}

func strconvQuote(s string) string { return strconv.Quote(s) }

// sortedKeys returns the keys of a map in order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// workflowPlanCmd builds `capi workflow plan`: what publishing the draft
// would change in the infrastructure its steps declare, changing nothing.
func workflowPlanCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "plan NAME",
		Short: "Show what publishing a workflow would change in the infrastructure",
		Long: `The infrastructure steps of a workflow declare resources: publishing creates,
updates or deletes them. plan shows those changes for the current draft, and
what would be left with no owner, without changing anything (the editor's
"what will change" before Publish).`,
		Example: `  capi workflow plan "Shop"
  capi workflow plan "Shop" -o json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			wf, err := c.findWorkflow(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			var res struct {
				Results []outcome `json:"results"`
			}
			if err := c.Do(cmd.Context(), "POST", c.ws("/workflows/"+wf.ID+"/infra/plan"), nil, &res); err != nil {
				return err
			}
			if len(res.Results) == 0 && output != "json" && output != "yaml" {
				fmt.Println("Publishing changes no infrastructure.")
				return nil
			}
			return printOutcomes(res.Results, output)
		},
	}
	outputFlag(cmd, &output)
	return cmd
}
