package ctl

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"capivaraflow/internal/domain"
)

// --- projects ------------------------------------------------------------------------

// findProjectNamed finds a project by name or id; an empty name is the first
// project (the one the server uses by default).
func (c *Client) findProjectNamed(cmd *cobra.Command, name string) (project, error) {
	ps, err := c.projects(cmd.Context())
	if err != nil {
		return project{}, err
	}
	if name == "" {
		if len(ps) == 0 {
			return project{}, errors.New("the workspace has no project")
		}
		return ps[0], nil
	}
	return findProject(ps, name)
}

type projectDetail struct {
	Project   domain.Project    `json:"project"`
	Folders   []domain.Folder   `json:"folders"`
	Workflows []workflowSummary `json:"workflows"`
}

func (c *Client) projectDetail(cmd *cobra.Command, id string) (projectDetail, error) {
	return c.projectDetailCtx(cmd.Context(), id)
}

func (c *Client) projectDetailCtx(ctx context.Context, id string) (projectDetail, error) {
	var d projectDetail
	return d, c.Do(ctx, "GET", c.ws("/projects/"+url.PathEscape(id)), nil, &d)
}

// folderPath is a folder's place in its project, such as "Reports/Daily".
func folderPath(fs []domain.Folder, id string) string { return domain.FolderPath(fs, id) }

// findFolder finds a folder of a project by id, name or path ("A/B").
func (c *Client) findFolder(cmd *cobra.Command, projectID, ref string) (domain.Folder, error) {
	return c.findFolderCtx(cmd.Context(), projectID, ref)
}

func (c *Client) findFolderCtx(ctx context.Context, projectID, ref string) (domain.Folder, error) {
	d, err := c.projectDetailCtx(ctx, projectID)
	if err != nil {
		return domain.Folder{}, err
	}
	var hits []domain.Folder
	for _, f := range d.Folders {
		if f.ID == ref {
			return f, nil
		}
		if strings.EqualFold(folderPath(d.Folders, f.ID), ref) || strings.EqualFold(f.Name, ref) {
			hits = append(hits, f)
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return domain.Folder{}, fmt.Errorf("no folder %q in project %q (see: capi workspace folder --project %q)", ref, d.Project.Name, d.Project.Name)
	}
	var paths []string
	for _, h := range hits {
		paths = append(paths, folderPath(d.Folders, h.ID))
	}
	return domain.Folder{}, fmt.Errorf("%d folders are named %q; use the path: %s", len(hits), ref, strings.Join(paths, ", "))
}

func projectsCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:     "projects",
		Aliases: []string{"project"},
		Short:   "List projects; show, create, rename and delete them",
		Example: `  capi workspace project
  capi workspace project show Billing
  capi workspace project create Billing --description "Invoices and payments"
  capi workspace project rename Billing Finance
  capi workspace project delete Finance --yes`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return delegate(cmd, listCmd(), []string{"projects"}, map[string]string{"output": output})
		},
	}
	outputFlag(cmd, &output)
	cmd.AddCommand(projectGetCmd(), projectCreateCmd(), projectEditCmd(), projectRenameCmd(), projectRemoveCmd())
	return cmd
}

func projectGetCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:     "get NAME",
		Short:   "Show a project's folders and workflows",
		Example: `  capi workspace project show Billing`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			p, err := c.findProjectNamed(cmd, args[0])
			if err != nil {
				return err
			}
			d, err := c.projectDetail(cmd, p.ID)
			if err != nil {
				return err
			}
			if output == "json" || output == "yaml" {
				return render(output, d, nil)
			}
			fmt.Printf("Project: %s (%s)\n", d.Project.Name, d.Project.ID)
			if d.Project.Description != "" {
				fmt.Println("Description:", d.Project.Description)
			}
			t := newTable()
			t.head("WORKFLOW", "FOLDER", "STATE", "UPDATED")
			for _, w := range d.Workflows {
				t.row(w.Name, dash(folderPath(d.Folders, w.FolderID)), state(w), ago(w.UpdatedAt))
			}
			for _, f := range d.Folders {
				if !folderUsed(d.Workflows, f.ID) {
					t.row("-", folderPath(d.Folders, f.ID), "(empty folder)", "")
				}
			}
			fmt.Println()
			t.flush()
			return nil
		},
	}
	outputFlag(cmd, &output)
	return cmd
}

func folderUsed(ws []workflowSummary, id string) bool {
	for _, w := range ws {
		if w.FolderID == id {
			return true
		}
	}
	return false
}

func projectCreateCmd() *cobra.Command {
	var description string
	cmd := &cobra.Command{
		Use:     "create NAME",
		Short:   "Create a project",
		Example: `  capi workspace project create Billing --description "Invoices and payments"`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var p domain.Project
			if err := c.Do(cmd.Context(), "POST", c.ws("/projects"), map[string]any{"name": args[0], "description": description}, &p); err != nil {
				return err
			}
			fmt.Printf("Created project %q (%s).\n", p.Name, p.ID)
			return nil
		},
	}
	cmd.Flags().StringVar(&description, "description", "", "what the project is for")
	return cmd
}

func patchProject(cmd *cobra.Command, ref string, body map[string]any, done string) error {
	c, err := connect()
	if err != nil {
		return err
	}
	p, err := c.findProjectNamed(cmd, ref)
	if err != nil {
		return err
	}
	var out domain.Project
	if err := c.Do(cmd.Context(), "PATCH", c.ws("/projects/"+url.PathEscape(p.ID)), body, &out); err != nil {
		return err
	}
	fmt.Printf("%s project %q.\n", done, out.Name)
	return nil
}

func projectEditCmd() *cobra.Command {
	var name, description string
	cmd := &cobra.Command{
		Use:     "edit NAME",
		Short:   "Change a project's name or description",
		Example: `  capi workspace project edit Billing --description "Invoices"`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			body := map[string]any{}
			if cmd.Flags().Changed("name") {
				body["name"] = name
			}
			if cmd.Flags().Changed("description") {
				body["description"] = description
			}
			if len(body) == 0 {
				return errors.New("nothing to change: use --name or --description")
			}
			return patchProject(cmd, args[0], body, "Updated")
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "new name")
	cmd.Flags().StringVar(&description, "description", "", "new description")
	return cmd
}

func projectRenameCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "rename NAME NEW-NAME",
		Short:   "Rename a project",
		Example: `  capi workspace project rename Billing Finance`,
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return patchProject(cmd, args[0], map[string]any{"name": args[1]}, "Renamed")
		},
	}
}

func projectRemoveCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:     "rm NAME",
		Aliases: []string{"remove", "delete"},
		Short:   "Delete a project with its folders and workflows (a workspace keeps at least one)",
		Example: `  capi workspace project delete Old --yes`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			p, err := c.findProjectNamed(cmd, args[0])
			if err != nil {
				return err
			}
			if err := confirmDelete(yes, "project (with its workflows)", p.Name); err != nil {
				return err
			}
			if err := c.Do(cmd.Context(), "DELETE", c.ws("/projects/"+url.PathEscape(p.ID)), nil, nil); err != nil {
				return err
			}
			fmt.Printf("Deleted project %q.\n", p.Name)
			return nil
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "do not ask")
	return cmd
}

// --- folders -------------------------------------------------------------------------

func foldersCmd() *cobra.Command {
	var output, projectName string
	cmd := &cobra.Command{
		Use:     "folders",
		Aliases: []string{"folder"},
		Short:   "List a project's folders; create, rename, move and delete them",
		Long: `Folders organise a project's workflows. --project picks the project (default:
the first). Folders are found by id, name or path ("Reports/Daily"). Move a
workflow into a folder with: capi workflow move NAME --folder FOLDER.`,
		Example: `  capi workspace folder --project Billing
  capi workspace folder create Reports --project Billing
  capi workspace folder create Daily --parent Reports
  capi workspace folder rename Reports/Daily Everyday
  capi workspace folder move Reports/Everyday --root
  capi workspace folder delete Everyday`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			p, err := c.findProjectNamed(cmd, projectName)
			if err != nil {
				return err
			}
			d, err := c.projectDetail(cmd, p.ID)
			if err != nil {
				return err
			}
			sort.Slice(d.Folders, func(i, j int) bool {
				return folderPath(d.Folders, d.Folders[i].ID) < folderPath(d.Folders, d.Folders[j].ID)
			})
			return render(output, d.Folders, func(t *table) {
				t.head("FOLDER", "WORKFLOWS", "ID")
				for _, f := range d.Folders {
					n := 0
					for _, w := range d.Workflows {
						if w.FolderID == f.ID {
							n++
						}
					}
					t.row(folderPath(d.Folders, f.ID), fmt.Sprint(n), f.ID)
				}
			})
		},
	}
	outputFlag(cmd, &output)
	cmd.PersistentFlags().StringVar(&projectName, "project", "", "project (default: the first)")
	cmd.AddCommand(folderCreateCmd(&projectName), folderRenameCmd(&projectName), folderMoveCmd(&projectName), folderRemoveCmd(&projectName))
	return cmd
}

func folderCreateCmd(projectName *string) *cobra.Command {
	var parent string
	cmd := &cobra.Command{
		Use:     "create NAME",
		Short:   "Create a folder",
		Example: `  capi workspace folder create Daily --parent Reports --project Billing`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			p, err := c.findProjectNamed(cmd, *projectName)
			if err != nil {
				return err
			}
			body := map[string]any{"name": args[0]}
			if parent != "" {
				f, err := c.findFolder(cmd, p.ID, parent)
				if err != nil {
					return err
				}
				body["parentId"] = f.ID
			}
			var f domain.Folder
			if err := c.Do(cmd.Context(), "POST", c.ws("/projects/"+url.PathEscape(p.ID)+"/folders"), body, &f); err != nil {
				return err
			}
			fmt.Printf("Created folder %q in project %q (%s).\n", f.Name, p.Name, f.ID)
			return nil
		},
	}
	cmd.Flags().StringVar(&parent, "parent", "", "folder to create it in")
	return cmd
}

func patchFolder(cmd *cobra.Command, projectName, ref string, body func(c *Client, projectID string) (map[string]any, error), done string) error {
	c, err := connect()
	if err != nil {
		return err
	}
	p, err := c.findProjectNamed(cmd, projectName)
	if err != nil {
		return err
	}
	f, err := c.findFolder(cmd, p.ID, ref)
	if err != nil {
		return err
	}
	b, err := body(c, p.ID)
	if err != nil {
		return err
	}
	var out domain.Folder
	if err := c.Do(cmd.Context(), "PATCH", c.ws("/projects/"+url.PathEscape(p.ID)+"/folders/"+url.PathEscape(f.ID)), b, &out); err != nil {
		return err
	}
	fmt.Printf("%s folder %q.\n", done, out.Name)
	return nil
}

func folderRenameCmd(projectName *string) *cobra.Command {
	return &cobra.Command{
		Use:     "rename FOLDER NEW-NAME",
		Short:   "Rename a folder",
		Example: `  capi workspace folder rename Reports Monthly --project Billing`,
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return patchFolder(cmd, *projectName, args[0], func(*Client, string) (map[string]any, error) {
				return map[string]any{"name": args[1]}, nil
			}, "Renamed")
		},
	}
}

func folderMoveCmd(projectName *string) *cobra.Command {
	var parent string
	var root bool
	cmd := &cobra.Command{
		Use:   "move FOLDER",
		Short: "Move a folder into another folder, or to the top of the project",
		Example: `  capi workspace folder move Daily --parent Archive
  capi workspace folder move Archive/Daily --root`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if root == (parent != "") {
				return errors.New("say where: --parent FOLDER or --root")
			}
			return patchFolder(cmd, *projectName, args[0], func(c *Client, pid string) (map[string]any, error) {
				if root {
					return map[string]any{"parentId": ""}, nil
				}
				f, err := c.findFolder(cmd, pid, parent)
				if err != nil {
					return nil, err
				}
				return map[string]any{"parentId": f.ID}, nil
			}, "Moved")
		},
	}
	cmd.Flags().StringVar(&parent, "parent", "", "folder to move it into")
	cmd.Flags().BoolVar(&root, "root", false, "to the top of the project")
	return cmd
}

func folderRemoveCmd(projectName *string) *cobra.Command {
	return &cobra.Command{
		Use:     "rm FOLDER",
		Aliases: []string{"remove", "delete"},
		Short:   "Delete an empty folder",
		Example: `  capi workspace folder delete Reports/Old`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			p, err := c.findProjectNamed(cmd, *projectName)
			if err != nil {
				return err
			}
			f, err := c.findFolder(cmd, p.ID, args[0])
			if err != nil {
				return err
			}
			if err := c.Do(cmd.Context(), "DELETE", c.ws("/projects/"+url.PathEscape(p.ID)+"/folders/"+url.PathEscape(f.ID)), nil, nil); err != nil {
				return err
			}
			fmt.Printf("Deleted folder %q.\n", f.Name)
			return nil
		},
	}
}

// --- connections (credentials) --------------------------------------------------------

type credentialType struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	Fields      []struct {
		Name        string `json:"name"`
		Label       string `json:"label"`
		Type        string `json:"type"`
		Required    bool   `json:"required"`
		Secret      bool   `json:"secret"`
		Description string `json:"description"`
		Default     any    `json:"default"`
	} `json:"fields"`
}

func (c *Client) credentialType(cmd *cobra.Command, name string) (credentialType, error) {
	var ts []credentialType
	if err := c.Do(cmd.Context(), "GET", "/credential-types", nil, &ts); err != nil {
		return credentialType{}, err
	}
	for _, t := range ts {
		if strings.EqualFold(t.Name, name) {
			return t, nil
		}
	}
	return credentialType{}, fmt.Errorf("no connection type %q (see: capi settings connection types)", name)
}

func (c *Client) findConnection(cmd *cobra.Command, ref string) (domain.Credential, error) {
	var list []domain.Credential
	if err := c.Do(cmd.Context(), "GET", c.ws("/credentials"), nil, &list); err != nil {
		return domain.Credential{}, err
	}
	var hits []domain.Credential
	for _, x := range list {
		if x.ID == ref {
			return x, nil
		}
		if strings.EqualFold(x.Name, ref) {
			hits = append(hits, x)
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return domain.Credential{}, fmt.Errorf("no connection named %q (see: capi settings connection)", ref)
	}
	var ids []string
	for _, h := range hits {
		ids = append(ids, h.ID)
	}
	return domain.Credential{}, fmt.Errorf("%d connections are named %q; use the id: %s", len(hits), ref, strings.Join(ids, ", "))
}

func connectionsCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:     "connections",
		Aliases: []string{"connection", "credentials", "creds"},
		Short:   "List connections (saved credentials); create, edit and delete them",
		Long: `Connections keep the credentials steps use, encrypted on the server. Secret
values are never printed: not by get, not after create or edit.

Give values with --set FIELD=VALUE, from a JSON or YAML file (--from-file,
"-" for standard input) or, on a terminal, at the prompt: required fields
left out are asked for, secret ones without echo. --ask FIELD asks for one
field. Prefer the file or the prompt for secrets: flags can stay in the shell
history.`,
		Example: `  capi settings connection
  capi settings connection types
  capi settings connection create httpBearer --name "Billing API"        # asks for the token
  capi settings connection create httpBasic --name Jira --set user=bot --from-file jira-secret.yaml
  pass show jira | capi settings connection edit Jira --stdin-field password
  capi settings connection show "Billing API"
  capi settings connection delete Jira --yes`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return delegate(cmd, listCmd(), []string{"connections"}, map[string]string{"output": output})
		},
	}
	outputFlag(cmd, &output)
	cmd.AddCommand(connectionTypesCmd(), connectionGetCmd(), connectionSaveCmd(true), connectionSaveCmd(false), connectionRemoveCmd(), connectionConnectCmd(), connectionDisconnectCmd())
	return cmd
}

func connectionTypesCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "types [TYPE]",
		Short: "List connection types, or one type's fields (* secret, ! required)",
		Example: `  capi settings connection types
  capi settings connection types httpBasic`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			if len(args) == 1 {
				ct, err := c.credentialType(cmd, args[0])
				if err != nil {
					return err
				}
				return render(output, ct, func(t *table) {
					t.head("FIELD", "LABEL", "REQUIRED", "SECRET", "DESCRIPTION")
					for _, f := range ct.Fields {
						t.row(f.Name, f.Label, yesNo(f.Required), yesNo(f.Secret), dash(f.Description))
					}
				})
			}
			var ts []credentialType
			if err := c.Do(cmd.Context(), "GET", "/credential-types", nil, &ts); err != nil {
				return err
			}
			return render(output, ts, func(t *table) {
				t.head("TYPE", "NAME", "FIELDS")
				for _, x := range ts {
					var fs []string
					for _, f := range x.Fields {
						n := f.Name
						if f.Secret {
							n += "*"
						}
						if f.Required {
							n += "!"
						}
						fs = append(fs, n)
					}
					t.row(x.Name, x.DisplayName, strings.Join(fs, " "))
				}
			})
		},
	}
	outputFlag(cmd, &output)
	return cmd
}

func connectionGetCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:     "get NAME",
		Short:   "Show a connection's type and non-secret fields (secrets show as set or not)",
		Example: `  capi settings connection show "Billing API"`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			cred, err := c.findConnection(cmd, args[0])
			if err != nil {
				return err
			}
			var out struct {
				Credential domain.Credential `json:"credential"`
				Fields     map[string]any    `json:"fields"`
				OAuth      *struct {
					Connected bool       `json:"connected"`
					Renews    bool       `json:"renews"`
					ExpiresAt *time.Time `json:"expiresAt,omitempty"`
				} `json:"oauth,omitempty"`
			}
			if err := c.Do(cmd.Context(), "GET", c.ws("/credentials/"+url.PathEscape(cred.ID)), nil, &out); err != nil {
				return err
			}
			return render(output, out, func(t *table) {
				t.row("Name:", out.Credential.Name)
				t.row("ID:", out.Credential.ID)
				t.row("Type:", out.Credential.Type)
				t.row("Updated:", ago(out.Credential.UpdatedAt))
				for _, k := range sortedKeys(out.Fields) {
					t.row(k+":", fmt.Sprint(out.Fields[k])) // secrets come masked from the server
				}
				if o := out.OAuth; o != nil {
					switch {
					case !o.Connected:
						t.row("Account:", "not connected (capi settings connection connect)")
					case o.Renews:
						t.row("Account:", "connected; access is renewed automatically")
					default:
						t.row("Account:", "connected; connect again when the access ends")
					}
				}
			})
		},
	}
	outputFlag(cmd, &output)
	return cmd
}

// connectionSaveCmd is `create TYPE` (create) or `edit NAME`.
func connectionSaveCmd(create bool) *cobra.Command {
	var name, file, stdinField string
	var sets, ask []string
	use, short := "edit NAME", "Change a connection's name or fields (fields left out keep their value)"
	example := `  capi settings connection edit Jira --set user=bot2
  capi settings connection edit Jira --ask password
  capi settings connection edit Jira --name "Jira cloud"`
	if create {
		use, short = "create TYPE", "Create a connection of a type (see: capi settings connection types)"
		example = `  capi settings connection create httpBearer --name "Billing API"
  capi settings connection create httpBasic --name Jira --set user=bot --ask password
  capi settings connection create httpHeader --name X --from-file header.yaml
  printf %s "$TOKEN" | capi settings connection create httpBearer --name CI --stdin-field token`
	}
	cmd := &cobra.Command{
		Use:     use,
		Short:   short,
		Example: example,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var cred domain.Credential
			typeName := args[0]
			if !create {
				if cred, err = c.findConnection(cmd, args[0]); err != nil {
					return err
				}
				typeName = cred.Type
			}
			ct, err := c.credentialType(cmd, typeName)
			if err != nil {
				return err
			}
			secret, known := map[string]bool{}, map[string]bool{}
			for _, f := range ct.Fields {
				secret[f.Name], known[f.Name] = f.Secret, true
			}
			data := map[string]any{}
			if file != "" {
				if file == "-" && stdinField != "" {
					return errors.New("standard input can feed --from-file or --stdin-field, not both")
				}
				doc, err := readDoc("", file)
				if err != nil {
					return err
				}
				m, ok := doc.(map[string]any)
				if !ok {
					return errors.New("the file must hold FIELD: VALUE pairs")
				}
				for k, v := range m {
					data[k] = v
				}
			}
			flagged, err := keyValues(sets, true)
			if err != nil {
				return err
			}
			warned := false
			for k, v := range flagged {
				if secret[k] && !warned {
					fmt.Fprintln(os.Stderr, historyWarning)
					warned = true
				}
				data[k] = v
			}
			if stdinField != "" {
				b, err := readInput("-")
				if err != nil {
					return err
				}
				data[stdinField] = strings.TrimRight(string(b), "\r\n")
			}
			toAsk := append([]string{}, ask...)
			if create {
				for _, f := range ct.Fields {
					if _, ok := data[f.Name]; !ok && f.Required && !contains(toAsk, f.Name) {
						toAsk = append(toAsk, f.Name)
					}
				}
			}
			for _, k := range toAsk {
				if !known[k] {
					return fmt.Errorf("type %s has no field %q (see: capi settings connection types %s)", ct.Name, k, ct.Name)
				}
				label := labelOf(ct, k)
				var v string
				if secret[k] {
					v, err = readHidden(label)
				} else {
					v, err = readLine(label)
				}
				if err != nil {
					return fmt.Errorf("%w (missing required field %q)", err, k)
				}
				data[k] = v
			}
			for k := range data {
				if !known[k] {
					return fmt.Errorf("type %s has no field %q (see: capi settings connection types %s)", ct.Name, k, ct.Name)
				}
			}
			if create {
				var out domain.Credential
				if err := c.Do(cmd.Context(), "POST", c.ws("/credentials"), map[string]any{"name": name, "type": ct.Name, "data": data}, &out); err != nil {
					return err
				}
				fmt.Printf("Created connection %q (%s, %s).\n", out.Name, out.Type, out.ID)
				return nil
			}
			body := map[string]any{"name": name}
			if len(data) > 0 {
				body["data"] = data
			}
			if name == "" && len(data) == 0 {
				return errors.New("nothing to change: use --name, --set, --ask, --from-file or --stdin-field")
			}
			if err := c.Do(cmd.Context(), "PATCH", c.ws("/credentials/"+url.PathEscape(cred.ID)), body, nil); err != nil {
				return err
			}
			fmt.Printf("Updated connection %q (fields: %s).\n", cred.Name, strings.Join(sortedKeys(data), ", "))
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "connection name")
	cmd.Flags().StringArrayVar(&sets, "set", nil, "FIELD=VALUE (repeat; secrets here can end up in the shell history)")
	cmd.Flags().StringArrayVar(&ask, "ask", nil, "FIELD to type at a prompt (secret fields without echo; repeat)")
	cmd.Flags().StringVar(&file, "from-file", "", "JSON or YAML file of FIELD: VALUE; - for standard input")
	cmd.Flags().StringVar(&stdinField, "stdin-field", "", "read this FIELD's value from standard input")
	return cmd
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func labelOf(ct credentialType, field string) string {
	for _, f := range ct.Fields {
		if f.Name == field && f.Label != "" {
			return f.Label + " (" + f.Name + ")"
		}
	}
	return field
}

func connectionRemoveCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:     "rm NAME",
		Aliases: []string{"remove", "delete"},
		Short:   "Delete a connection (steps that use it stop working)",
		Example: `  capi settings connection delete Jira --yes`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			cred, err := c.findConnection(cmd, args[0])
			if err != nil {
				return err
			}
			if err := confirmDelete(yes, "connection", cred.Name); err != nil {
				return err
			}
			if err := c.Do(cmd.Context(), "DELETE", c.ws("/credentials/"+url.PathEscape(cred.ID)), nil, nil); err != nil {
				return err
			}
			fmt.Printf("Deleted connection %q.\n", cred.Name)
			return nil
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "do not ask")
	return cmd
}

// --- AI providers ----------------------------------------------------------------------

type providerView struct {
	ID           string `json:"id"`
	Kind         string `json:"kind"`
	Name         string `json:"name"`
	DefaultModel string `json:"defaultModel"`
	FromEnv      bool   `json:"fromEnv"`
	BaseURL      string `json:"baseUrl"`
	Access       string `json:"access"`
	Installed    *bool  `json:"installed,omitempty"`
}

func (c *Client) findProvider(cmd *cobra.Command, ref string) (providerView, error) {
	var list []providerView
	if err := c.Do(cmd.Context(), "GET", c.ws("/providers"), nil, &list); err != nil {
		return providerView{}, err
	}
	for _, p := range list {
		if p.ID == ref || strings.EqualFold(p.Name, ref) {
			return p, nil
		}
	}
	return providerView{}, fmt.Errorf("no AI provider named %q (see: capi settings provider)", ref)
}

func providersCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:     "providers",
		Aliases: []string{"provider", "llm"},
		Short:   "List AI providers; add, edit and remove them, list their models",
		Long: `AI providers are the model services the assistant and AI steps use. The API
key is read from a file, standard input or a prompt without echo, and never
printed. Providers set by the server's environment (FROM ENV) cannot be
changed here.`,
		Example: `  capi settings provider
  capi settings provider kinds
  capi settings provider create anthropic --model claude-opus-5-5     # asks for the key
  capi settings provider create ollama --base-url http://gpu:11434
  capi settings provider models Claude
  capi settings provider delete Claude --yes`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var list []providerView
			if err := c.Do(cmd.Context(), "GET", c.ws("/providers"), nil, &list); err != nil {
				return err
			}
			return render(output, list, func(t *table) {
				t.head("NAME", "KIND", "MODEL", "ADDRESS", "FROM ENV")
				for _, p := range list {
					t.row(p.Name, p.Kind, dash(p.DefaultModel), dash(p.BaseURL), yesNo(p.FromEnv))
				}
			})
		},
	}
	outputFlag(cmd, &output)
	cmd.AddCommand(providerKindsCmd(), providerSaveCmd(true), providerSaveCmd(false), providerModelsCmd(), providerRemoveCmd())
	return cmd
}

type providerKind struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Access    string `json:"access"`
	Key       string `json:"key"`
	BaseURL   string `json:"baseUrl"`
	ModelHint string `json:"modelHint"`
	Installed *bool  `json:"installed"`
}

func providerKindsCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:     "kinds",
		Short:   "List the kinds of provider and what each needs",
		Example: `  capi settings provider kinds`,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var ks []providerKind
			if err := c.Do(cmd.Context(), "GET", "/provider-kinds", nil, &ks); err != nil {
				return err
			}
			return render(output, ks, func(t *table) {
				t.head("KIND", "NAME", "API KEY", "ADDRESS", "MODEL HINT")
				for _, k := range ks {
					t.row(k.Kind, k.Name, k.Key, k.BaseURL, dash(k.ModelHint))
				}
			})
		},
	}
	outputFlag(cmd, &output)
	return cmd
}

// providerSaveCmd is `create KIND` or `edit NAME`.
func providerSaveCmd(create bool) *cobra.Command {
	var name, baseURL, model, keyFile string
	var askKey bool
	use, short := "edit NAME", "Change a provider's name, address, default model or API key"
	example := `  capi settings provider edit Claude --model claude-sonnet-5-5
  capi settings provider edit Claude --ask-key
  capi settings provider edit Claude --api-key-file ~/.secrets/anthropic`
	if create {
		use, short = "create KIND", "Add an AI provider (see: capi settings provider kinds)"
		example = `  capi settings provider create anthropic --name Claude
  printf %s "$OPENAI_KEY" | capi settings provider create openai --api-key-file -
  capi settings provider create openai_compat --name Groq --base-url https://api.groq.com/openai/v1 --ask-key`
	}
	cmd := &cobra.Command{
		Use:     use,
		Short:   short,
		Example: example,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var key *string
			if keyFile != "" {
				b, err := readInput(keyFile)
				if err != nil {
					return err
				}
				k := strings.TrimSpace(string(b))
				key = &k
			}
			if create && key == nil && !askKey {
				var ks []providerKind
				if err := c.Do(cmd.Context(), "GET", "/provider-kinds", nil, &ks); err != nil {
					return err
				}
				for _, k := range ks {
					if k.Kind == args[0] && k.Key == "required" {
						askKey = true
					}
				}
			}
			if askKey && key == nil {
				k, err := readHidden("API key")
				if err != nil {
					return err
				}
				k = strings.TrimSpace(k)
				key = &k
			}
			if create {
				body := map[string]any{"kind": args[0], "name": name, "baseUrl": baseURL, "defaultModel": model}
				if key != nil {
					body["apiKey"] = *key
				}
				var p domain.LLMProvider
				if err := c.Do(cmd.Context(), "POST", c.ws("/providers"), body, &p); err != nil {
					return err
				}
				fmt.Printf("Added provider %q (%s).\n", p.Name, p.Kind)
				return nil
			}
			p, err := c.findProvider(cmd, args[0])
			if err != nil {
				return err
			}
			if p.FromEnv {
				return fmt.Errorf("%q comes from the server's environment; change it there", p.Name)
			}
			// The API replaces the address and the model with what it gets, so
			// send the current values for what is not being changed.
			body := map[string]any{"name": name, "baseUrl": p.BaseURL, "defaultModel": p.DefaultModel}
			if cmd.Flags().Changed("base-url") {
				body["baseUrl"] = baseURL
			}
			if cmd.Flags().Changed("model") {
				body["defaultModel"] = model
			}
			if key != nil {
				body["apiKey"] = *key
			}
			if err := c.Do(cmd.Context(), "PATCH", c.ws("/providers/"+url.PathEscape(p.ID)), body, nil); err != nil {
				return err
			}
			fmt.Printf("Updated provider %q.\n", p.Name)
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "display name (default: the kind's)")
	cmd.Flags().StringVar(&baseURL, "base-url", "", "address of the service (for Ollama and OpenAI-compatible)")
	cmd.Flags().StringVar(&model, "model", "", "default model")
	cmd.Flags().StringVar(&keyFile, "api-key-file", "", "file holding the API key; - for standard input")
	cmd.Flags().BoolVar(&askKey, "ask-key", false, "type the API key at a prompt, without echo")
	return cmd
}

func providerModelsCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:     "models NAME",
		Short:   "List the models a provider offers",
		Example: `  capi settings provider models Claude`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			p, err := c.findProvider(cmd, args[0])
			if err != nil {
				return err
			}
			var out struct {
				Models  []any  `json:"models"`
				Default string `json:"default"`
			}
			if err := c.Do(cmd.Context(), "GET", c.ws("/providers/"+url.PathEscape(p.ID)+"/models"), nil, &out); err != nil {
				return err
			}
			return render(output, out, func(t *table) {
				t.head("MODEL", "DEFAULT")
				for _, m := range out.Models {
					id := fmt.Sprint(m)
					if mm, ok := m.(map[string]any); ok {
						id = fmt.Sprint(mm["id"])
					}
					d := ""
					if id == out.Default {
						d = "*"
					}
					t.row(id, d)
				}
			})
		},
	}
	outputFlag(cmd, &output)
	return cmd
}

func providerRemoveCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:     "rm NAME",
		Aliases: []string{"remove", "delete"},
		Short:   "Remove an AI provider and its saved key",
		Example: `  capi settings provider delete Claude --yes`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			p, err := c.findProvider(cmd, args[0])
			if err != nil {
				return err
			}
			if p.FromEnv {
				return fmt.Errorf("%q comes from the server's environment; remove it there", p.Name)
			}
			if err := confirmDelete(yes, "AI provider", p.Name); err != nil {
				return err
			}
			if err := c.Do(cmd.Context(), "DELETE", c.ws("/providers/"+url.PathEscape(p.ID)), nil, nil); err != nil {
				return err
			}
			fmt.Printf("Removed provider %q.\n", p.Name)
			return nil
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "do not ask")
	return cmd
}

// --- members ----------------------------------------------------------------------------

func (c *Client) findMember(cmd *cobra.Command, ref string) (domain.Member, error) {
	var ms []domain.Member
	if err := c.Do(cmd.Context(), "GET", c.ws("/members"), nil, &ms); err != nil {
		return domain.Member{}, err
	}
	for _, m := range ms {
		if m.UserID == ref || (m.User != nil && (strings.EqualFold(m.User.Email, ref) || strings.EqualFold(m.User.Name, ref))) {
			return m, nil
		}
	}
	return domain.Member{}, fmt.Errorf("no member %q (see: capi workspace member)", ref)
}

func membersCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:     "members",
		Aliases: []string{"member"},
		Short:   "List the workspace's members; add them, change their role, remove them",
		Long: `Roles: admin (everything but owning), editor (workflows, tables, apps,
infrastructure), viewer (read only). The account must exist first (an
administrator creates it in the panel or with capi local user on the server).`,
		Example: `  capi workspace member
  capi workspace member add ana@example.com --role editor
  capi workspace member set-role ana@example.com viewer
  capi workspace member delete ana@example.com`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var ms []domain.Member
			if err := c.Do(cmd.Context(), "GET", c.ws("/members"), nil, &ms); err != nil {
				return err
			}
			return render(output, ms, func(t *table) {
				t.head("EMAIL", "NAME", "ROLE", "SINCE")
				for _, m := range ms {
					email, name := m.UserID, "-"
					if m.User != nil {
						email, name = m.User.Email, m.User.Name
					}
					t.row(email, name, string(m.Role), ago(m.CreatedAt))
				}
			})
		},
	}
	outputFlag(cmd, &output)
	var role string
	add := &cobra.Command{
		Use:     "add EMAIL",
		Short:   "Add an existing account to the workspace",
		Example: `  capi workspace member add ana@example.com --role editor`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			if err := c.Do(cmd.Context(), "POST", c.ws("/members"), map[string]any{"email": args[0], "role": role}, nil); err != nil {
				return err
			}
			fmt.Printf("Added %s as %s.\n", args[0], role)
			return nil
		},
	}
	add.Flags().StringVar(&role, "role", "editor", "admin, editor or viewer")
	setRole := &cobra.Command{
		Use:     "set-role MEMBER ROLE",
		Short:   "Change a member's role (admin, editor or viewer)",
		Example: `  capi workspace member set-role ana@example.com viewer`,
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			m, err := c.findMember(cmd, args[0])
			if err != nil {
				return err
			}
			if err := c.Do(cmd.Context(), "PATCH", c.ws("/members/"+url.PathEscape(m.UserID)), map[string]any{"role": args[1]}, nil); err != nil {
				return err
			}
			fmt.Printf("%s is now %s.\n", args[0], args[1])
			return nil
		},
	}
	var yes bool
	rm := &cobra.Command{
		Use:     "rm MEMBER",
		Aliases: []string{"remove"},
		Short:   "Remove a member from the workspace (the account stays)",
		Example: `  capi workspace member delete ana@example.com --yes`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			m, err := c.findMember(cmd, args[0])
			if err != nil {
				return err
			}
			if err := confirmDelete(yes, "member", args[0]); err != nil {
				return err
			}
			if err := c.Do(cmd.Context(), "DELETE", c.ws("/members/"+url.PathEscape(m.UserID)), nil, nil); err != nil {
				return err
			}
			fmt.Printf("Removed %s from the workspace.\n", args[0])
			return nil
		},
	}
	rm.Flags().BoolVar(&yes, "yes", false, "do not ask")
	cmd.AddCommand(add, setRole, rm)
	return cmd
}

// --- API keys, modules, workspaces, users, audit ------------------------------------

func keysCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:     "keys",
		Aliases: []string{"key", "api-keys"},
		Short:   "List your API keys (create and revoke them in the panel)",
		Long: `Lists the API keys of the account this login acts as. Only the start of each
key is kept by the server. An API key cannot create or revoke keys: that
needs a person signed in to the panel (Settings > API keys), so a leaked key
cannot mint more.`,
		Example: `  capi workspace key`,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var ks []struct {
				ID         string     `json:"id"`
				Name       string     `json:"name"`
				Prefix     string     `json:"prefix"`
				Scopes     []string   `json:"scopes"`
				ReadOnly   bool       `json:"readOnly"`
				LastUsedAt *time.Time `json:"lastUsedAt"`
				CreatedAt  time.Time  `json:"createdAt"`
			}
			if err := c.Do(cmd.Context(), "GET", "/api-keys", nil, &ks); err != nil {
				return err
			}
			return render(output, ks, func(t *table) {
				t.head("NAME", "STARTS WITH", "FOR", "READ ONLY", "LAST USED", "CREATED")
				for _, k := range ks {
					last := "never"
					if k.LastUsedAt != nil {
						last = ago(*k.LastUsedAt)
					}
					t.row(k.Name, k.Prefix+"…", strings.Join(k.Scopes, ","), yesNo(k.ReadOnly), last, ago(k.CreatedAt))
				}
			})
		},
	}
	outputFlag(cmd, &output)
	return cmd
}

func modulesCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:     "modules",
		Aliases: []string{"module"},
		Short:   "List installed node modules (install and remove them in the panel)",
		Long: `Node modules add step types and connection types for the whole server.
Installing and removing one needs an instance administrator signed in to the
panel (Settings > Modules); an API key cannot, so a leaked key cannot add
code to the server.`,
		Example: `  capi settings module`,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var ms []struct {
				Module   string   `json:"module"`
				Version  string   `json:"version"`
				Name     string   `json:"name"`
				Hosts    []string `json:"hosts"`
				Nodes    []string `json:"nodes"`
				Source   string   `json:"source"`
				Error    string   `json:"error"`
				Included bool     `json:"included"`
			}
			if err := c.Do(cmd.Context(), "GET", "/modules", nil, &ms); err != nil {
				return err
			}
			return render(output, ms, func(t *table) {
				t.head("MODULE", "VERSION", "NAME", "STEPS", "REACHES", "STATE")
				for _, m := range ms {
					st := "installed"
					if m.Included {
						st = "included"
					}
					if m.Error != "" {
						st = "error: " + m.Error
					}
					t.row(m.Module, m.Version, m.Name, strconv.Itoa(len(m.Nodes)), dash(strings.Join(m.Hosts, ",")), st)
				}
			})
		},
	}
	outputFlag(cmd, &output)
	return cmd
}

func workspacesCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:     "workspaces",
		Aliases: []string{"workspace", "ws"},
		Short:   "List your workspaces (* is the one in use); create one",
		Example: `  capi workspace
  capi workspace create Marketing
  capi login URL --workspace Marketing   # switch`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var wss []workspace
			if err := c.Do(cmd.Context(), "GET", "/workspaces", nil, &wss); err != nil {
				return err
			}
			return render(output, wss, func(t *table) {
				t.head("", "NAME", "ROLE", "ID")
				for _, w := range wss {
					cur := ""
					if w.ID == c.Workspace {
						cur = "*"
					}
					t.row(cur, w.Name, w.Role, w.ID)
				}
			})
		},
	}
	outputFlag(cmd, &output)
	cmd.AddCommand(quotaCmd())
	cmd.AddCommand(&cobra.Command{
		Use:     "create NAME",
		Short:   "Create a workspace (you own it)",
		Example: `  capi workspace create Marketing`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var w workspace
			if err := c.Do(cmd.Context(), "POST", "/workspaces", map[string]any{"name": args[0]}, &w); err != nil {
				return err
			}
			fmt.Printf("Created workspace %q (%s). Switch to it with: capi login %s --workspace %q\n", w.Name, w.ID, c.Server, w.Name)
			return nil
		},
	})
	return cmd
}

func usersCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:     "users",
		Aliases: []string{"user"},
		Short:   "The server's accounts: list, show, disable, sign out (instance administrators)",
		Long: `Manages the accounts of the server; only instance administrators may.

Creating an account, giving it a new password and making it an administrator
are left to a person: in the panel (Settings > Users), or on the server itself
with "capi local user". Belonging to a workspace is "capi workspace member".`,
		Example: `  capi admin user
  capi admin user show ana@example.com
  capi admin user disable ana@example.com
  capi admin user signout ana@example.com
  capi admin user edit ana@example.com --name "Ana Souza"`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var us []domain.User
			if err := c.Do(cmd.Context(), "GET", "/users", nil, &us); err != nil {
				return err
			}
			return render(output, us, func(t *table) {
				t.head("EMAIL", "NAME", "ADMIN", "STATE", "LAST SIGN-IN", "CREATED")
				for _, u := range us {
					t.row(u.Email, u.Name, yesNo(u.IsAdmin), accountState(u), agoPtr(u.LastLoginAt), ago(u.CreatedAt))
				}
			})
		},
	}
	outputFlag(cmd, &output)

	var showOut string
	show := &cobra.Command{
		Use:     "show EMAIL",
		Short:   "An account and the workspaces it belongs to",
		Example: `  capi admin user show ana@example.com`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var out struct {
				User       domain.User                `json:"user"`
				Workspaces []domain.WorkspaceWithRole `json:"workspaces"`
			}
			if err := c.Do(cmd.Context(), "GET", "/users/"+url.PathEscape(args[0]), nil, &out); err != nil {
				return err
			}
			if showOut != "" && showOut != "table" {
				return render(showOut, out, nil)
			}
			u := out.User
			fmt.Printf("%s <%s>\n", u.Name, u.Email)
			fmt.Printf("  administrator: %s\n  state:         %s\n  last sign-in:  %s\n  created:       %s\n",
				yesNo(u.IsAdmin), accountState(u), agoPtr(u.LastLoginAt), ago(u.CreatedAt))
			fmt.Println("  workspaces:")
			for _, w := range out.Workspaces {
				fmt.Printf("    %s (%s)\n", w.Name, w.Role)
			}
			return nil
		},
	}
	outputFlag(show, &showOut)

	patch := func(use, short, done string, body map[string]any) *cobra.Command {
		return &cobra.Command{
			Use: use + " EMAIL", Short: short, Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				c, err := connect()
				if err != nil {
					return err
				}
				if err := c.Do(cmd.Context(), "PATCH", "/users/"+url.PathEscape(args[0]), body, nil); err != nil {
					return err
				}
				fmt.Printf(done+"\n", args[0])
				return nil
			},
		}
	}
	disable := patch("disable", "Switch an account off: it cannot sign in, and its sessions and API keys stop working",
		"%s is disabled.", map[string]any{"disabled": true})
	enable := patch("enable", "Switch a disabled account back on", "%s can sign in again.", map[string]any{"disabled": false})

	signout := &cobra.Command{
		Use: "signout EMAIL", Short: "End every session of an account and revoke its API keys", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			if err := c.Do(cmd.Context(), "POST", "/users/"+url.PathEscape(args[0])+"/signout", map[string]any{}, nil); err != nil {
				return err
			}
			fmt.Printf("%s was signed out everywhere.\n", args[0])
			return nil
		},
	}

	var name, email string
	edit := &cobra.Command{
		Use:     "edit EMAIL",
		Short:   "Change an account's name or e-mail",
		Example: `  capi admin user edit ana@example.com --name "Ana Souza" --email ana.souza@example.com`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			body := map[string]any{}
			if cmd.Flags().Changed("name") {
				body["name"] = name
			}
			if cmd.Flags().Changed("email") {
				body["email"] = email
			}
			if len(body) == 0 {
				return fmt.Errorf("give --name or --email")
			}
			c, err := connect()
			if err != nil {
				return err
			}
			if err := c.Do(cmd.Context(), "PATCH", "/users/"+url.PathEscape(args[0]), body, nil); err != nil {
				return err
			}
			fmt.Printf("Updated %s.\n", args[0])
			return nil
		},
	}
	edit.Flags().StringVar(&name, "name", "", "new name")
	edit.Flags().StringVar(&email, "email", "", "new e-mail")

	cmd.AddCommand(show, edit, disable, enable, signout)
	return cmd
}

func accountState(u domain.User) string {
	if u.Disabled() {
		return "disabled"
	}
	return "active"
}

func agoPtr(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return ago(*t)
}

func auditCmd() *cobra.Command {
	var output, projectName, workflowName, action, actor string
	var limit int
	cmd := &cobra.Command{
		Use:   "audit",
		Short: "Show the workspace's activity log (admins)",
		Example: `  capi workspace audit --limit 20
  capi workspace audit --action credential. -o json
  capi workspace audit --workflow "Daily report"
  capi workspace audit -o csv > audit.csv`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			q := url.Values{}
			if limit > 0 {
				q.Set("limit", strconv.Itoa(limit))
			}
			if action != "" {
				q.Set("action", action)
			}
			if actor != "" {
				q.Set("actor", actor)
			}
			if projectName != "" {
				p, err := c.findProjectNamed(cmd, projectName)
				if err != nil {
					return err
				}
				q.Set("projectId", p.ID)
			}
			if workflowName != "" {
				wf, err := c.findWorkflow(cmd.Context(), workflowName)
				if err != nil {
					return err
				}
				q.Set("workflowId", wf.ID)
			}
			if output == "csv" {
				q.Set("format", "csv")
				var data []byte
				if err := c.Do(cmd.Context(), "GET", c.ws("/audit?"+q.Encode()), nil, &data); err != nil {
					return err
				}
				_, err = os.Stdout.Write(data)
				return err
			}
			var list []domain.AuditEvent
			if err := c.Do(cmd.Context(), "GET", c.ws("/audit?"+q.Encode()), nil, &list); err != nil {
				return err
			}
			return render(output, list, func(t *table) {
				t.head("WHEN", "WHO", "VIA", "ACTION", "TARGET")
				for _, e := range list {
					who := e.UserName
					if who == "" {
						who = e.Actor
					}
					target := e.TargetName
					if target == "" {
						target = e.Target
					}
					t.row(e.CreatedAt.Local().Format("2006-01-02 15:04:05"), dash(who), dash(e.Via), e.Action, dash(target))
				}
			})
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "table", "table, json, yaml or csv")
	cmd.Flags().StringVar(&projectName, "project", "", "only this project")
	cmd.Flags().StringVar(&workflowName, "workflow", "", "only this workflow")
	cmd.Flags().StringVar(&action, "action", "", "only actions starting with this (e.g. workflow. or credential.create)")
	cmd.Flags().StringVar(&actor, "actor", "", "only this actor")
	cmd.Flags().IntVar(&limit, "limit", 50, "most entries")
	return cmd
}

func whoamiCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:     "whoami",
		Short:   "Show the account, server and workspace this login uses",
		Example: `  capi auth whoami    # the older form; capi status says the same`,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var me struct {
				User       domain.User `json:"user"`
				Workspaces []workspace `json:"workspaces"`
			}
			if err := c.Do(cmd.Context(), "GET", "/auth/me", nil, &me); err != nil {
				return err
			}
			return render(output, me, func(t *table) {
				t.row("Server:", c.Server)
				t.row("Account:", fmt.Sprintf("%s <%s>", me.User.Name, me.User.Email))
				if me.User.IsAdmin {
					t.row("Administrator:", "yes")
				}
				for _, w := range me.Workspaces {
					if w.ID == c.Workspace {
						t.row("Workspace:", fmt.Sprintf("%s (%s)", w.Name, w.Role))
					}
				}
			})
		},
	}
	outputFlag(cmd, &output)
	return cmd
}

// connectionConnectCmd gives a connection access to an account: it prints the
// address to open in a browser and waits until the service sends the person back.
func connectionConnectCmd() *cobra.Command {
	var wait time.Duration
	cmd := &cobra.Command{
		Use:   "connect NAME",
		Short: "Connect a connection to an account (prints the address to open in a browser)",
		Long: `For connections that sign in to an account (they have a client ID). Register
the printed callback address at the service first, then open the address this
command prints and give access. The command ends when the account is connected.`,
		Example: `  capi settings connection connect "Team calendar"`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			cred, err := c.findConnection(cmd, args[0])
			if err != nil {
				return err
			}
			path := c.ws("/credentials/" + url.PathEscape(cred.ID))
			var out struct{ URL, RedirectURI string }
			if err := c.Do(cmd.Context(), "POST", path+"/oauth/start", map[string]any{"origin": strings.TrimRight(c.Server, "/")}, &out); err != nil {
				return err
			}
			fmt.Printf("Callback address (register it at the service): %s\n\nOpen this address in a browser and give access:\n\n%s\n\n", out.RedirectURI, out.URL)
			if wait <= 0 {
				return nil
			}
			fmt.Println("Waiting for the account...")
			since := time.Now().Add(-time.Second)
			deadline := time.Now().Add(wait)
			for time.Now().Before(deadline) {
				select {
				case <-cmd.Context().Done():
					return cmd.Context().Err()
				case <-time.After(2 * time.Second):
				}
				var got struct {
					OAuth struct {
						Connected   bool       `json:"connected"`
						ConnectedAt *time.Time `json:"connectedAt"`
					} `json:"oauth"`
				}
				if err := c.Do(cmd.Context(), "GET", path, nil, &got); err != nil {
					return err
				}
				if got.OAuth.Connected && got.OAuth.ConnectedAt != nil && got.OAuth.ConnectedAt.After(since) {
					fmt.Printf("Connected %q.\n", cred.Name)
					return nil
				}
			}
			return fmt.Errorf("no answer in %s; run the command again when ready", wait)
		},
	}
	cmd.Flags().DurationVar(&wait, "wait", 10*time.Minute, "how long to wait for the account (0: only print the address)")
	return cmd
}

func connectionDisconnectCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "disconnect NAME",
		Short:   "Forget the account a connection is connected to (its other fields stay)",
		Example: `  capi settings connection disconnect "Team calendar"`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			cred, err := c.findConnection(cmd, args[0])
			if err != nil {
				return err
			}
			if err := c.Do(cmd.Context(), "DELETE", c.ws("/credentials/"+url.PathEscape(cred.ID)+"/oauth"), nil, nil); err != nil {
				return err
			}
			fmt.Printf("Disconnected %q.\n", cred.Name)
			return nil
		},
	}
}
