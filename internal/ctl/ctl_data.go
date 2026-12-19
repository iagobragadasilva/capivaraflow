package ctl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"capivaraflow/internal/domain"
	"capivaraflow/internal/manifest"
)

// --- data tables ----------------------------------------------------------------------

type tableInfo struct {
	Name      string                 `json:"name"`
	Columns   []manifest.TableColumn `json:"columns"`
	Rows      int64                  `json:"rows"`
	ProjectID string                 `json:"projectId"`
	FolderID  string                 `json:"folderId"`
	UpdatedAt time.Time              `json:"updatedAt"`
}

func tablePath(name string) string { return "/tables/" + url.PathEscape(name) }

// placeNames returns a function that names the project and folder of a
// table ("-" for none), loading each project's folders once.
func (c *Client) placeNames(ctx context.Context, list []tableInfo) (func(tableInfo) (string, string), error) {
	ps, err := c.projects(ctx)
	if err != nil {
		return nil, err
	}
	folders := map[string][]domain.Folder{}
	for _, t := range list {
		if _, ok := folders[t.ProjectID]; t.FolderID != "" && !ok {
			d, err := c.projectDetailCtx(ctx, t.ProjectID)
			if err != nil {
				return nil, err
			}
			folders[t.ProjectID] = d.Folders
		}
	}
	return func(t tableInfo) (string, string) {
		f := "-"
		if t.FolderID != "" {
			if p := folderPath(folders[t.ProjectID], t.FolderID); p != "" {
				f = p
			}
		}
		return projectNameOf(ps, t.ProjectID), f
	}, nil
}

// placeIDs turns a project name and a folder path into ids.
func (c *Client) placeIDs(ctx context.Context, projectName, folderRef string) (string, string, error) {
	if projectName == "" {
		if folderRef != "" {
			return "", "", errors.New("a folder needs its project: add --project")
		}
		return "", "", nil
	}
	ps, err := c.projects(ctx)
	if err != nil {
		return "", "", err
	}
	p, err := findProject(ps, projectName)
	if err != nil {
		return "", "", err
	}
	if folderRef == "" {
		return p.ID, "", nil
	}
	f, err := c.findFolderCtx(ctx, p.ID, folderRef)
	if err != nil {
		return "", "", err
	}
	return p.ID, f.ID, nil
}

// applyTable applies a table file: creates the table, adds the columns it
// lacks and, when the file names a project, moves it there.
func applyTable(ctx context.Context, c *Client, data []byte, dryRun bool) (string, error) {
	t, err := manifest.ParseTable(data)
	if err != nil {
		return "", err
	}
	pid, fid, err := c.placeIDs(ctx, t.Project, t.Folder)
	if err != nil {
		return "", err
	}
	var cur tableInfo
	if err := c.Do(ctx, "GET", c.ws(tablePath(t.Table)), nil, &cur); err != nil {
		if dryRun {
			return fmt.Sprintf("table %q would be created", t.Table), nil
		}
		body := map[string]any{"name": t.Table, "columns": t.Columns, "projectId": pid, "folderId": fid}
		if err := c.Do(ctx, "POST", c.ws("/tables"), body, nil); err != nil {
			return "", err
		}
		return fmt.Sprintf("table %q created", t.Table), nil
	}
	have := map[string]bool{}
	for _, col := range cur.Columns {
		have[col.Name] = true
	}
	var add []manifest.TableColumn
	for _, col := range t.Columns {
		if !have[col.Name] {
			add = append(add, col)
		}
	}
	body := map[string]any{}
	if len(add) > 0 {
		body["add"] = add
	}
	move := t.Project != "" && (pid != cur.ProjectID || fid != cur.FolderID)
	if move {
		body["projectId"], body["folderId"] = pid, fid
	}
	var did []string
	if len(add) > 0 {
		did = append(did, fmt.Sprintf("%d column(s) added", len(add)))
	}
	if move {
		did = append(did, "moved to project "+t.Project)
	}
	if len(did) == 0 {
		return fmt.Sprintf("table %q unchanged", t.Table), nil
	}
	if dryRun {
		return fmt.Sprintf("table %q would change: %s", t.Table, strings.Join(did, ", ")), nil
	}
	if err := c.Do(ctx, "PATCH", c.ws(tablePath(t.Table)), body, nil); err != nil {
		return "", err
	}
	return fmt.Sprintf("table %q: %s", t.Table, strings.Join(did, ", ")), nil
}

// exportTable prints a table as a table file (its columns and place, no rows).
func exportTable(ctx context.Context, c *Client, name string) ([]byte, error) {
	var t tableInfo
	if err := c.Do(ctx, "GET", c.ws(tablePath(name)), nil, &t); err != nil {
		return nil, err
	}
	m := manifest.Table{Table: t.Name, Columns: t.Columns}
	if t.ProjectID != "" {
		places, err := c.placeNames(ctx, []tableInfo{t})
		if err != nil {
			return nil, err
		}
		m.Project, m.Folder = places(t)
		if m.Folder == "-" {
			m.Folder = ""
		}
	}
	return manifest.ExportTable(m)
}

func tablesCmd() *cobra.Command {
	var output, projectName string
	cmd := &cobra.Command{
		Use:     "tables",
		Aliases: []string{"table"},
		Short:   "List data tables; create, move, change columns, rows, import and export CSV, drop tables",
		Long: `Data tables keep the workspace's own data (apart from capivaraflow's database).
A table can belong to a project and a folder of it, like a workflow; its name
stays unique in the workspace, so steps and apps find it wherever it is.
Create a table with capi data table create, or with a "table:" file and capi apply
(see: capi explain table).`,
		Example: `  capi data table
  capi data table --project Finance
  capi data table --project none                  # tables in no project
  capi data table create quotes --column coin:text --column price:number --project Finance
  capi data table move quotes --project Finance --folder Reports
  capi data table rows ls quotes --where '[{"column":"coin","op":"eq","value":"USD"}]' --sort -id
  capi data table rows insert quotes --set coin=USD --set price=5.42
  capi data table import quotes quotes.csv --create
  capi data table export quotes -o quotes.csv
  capi data table alter quotes --rename price=bid --drop note`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return delegate(cmd, listCmd(), []string{"tables"}, map[string]string{"output": output, "project": projectName})
		},
	}
	outputFlag(cmd, &output)
	cmd.Flags().StringVar(&projectName, "project", "", `only the tables of this project ("none": those in no project)`)
	cmd.AddCommand(tableGetCmd(), tableCreateCmd(), tableMoveCmd(), tableAlterCmd(), tableDropCmd(), tableRowsCmd(), tableImportCmd(), tableExportCmd())
	return cmd
}

func tableGetCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:     "get NAME",
		Short:   "Show a table's columns and row count",
		Example: `  capi data table show quotes -o json`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var t tableInfo
			if err := c.Do(cmd.Context(), "GET", c.ws(tablePath(args[0])), nil, &t); err != nil {
				return err
			}
			return render(output, t, func(tb *table) {
				tb.head("COLUMN", "TYPE")
				for _, col := range t.Columns {
					tb.row(col.Name, col.Type)
				}
			})
		},
	}
	outputFlag(cmd, &output)
	return cmd
}

func tableCreateCmd() *cobra.Command {
	var columns []string
	var projectName, folderName string
	cmd := &cobra.Command{
		Use:     "create NAME",
		Aliases: []string{"new"},
		Short:   "Create a table, in a project and folder or in none",
		Long: `Creates a table. Columns are NAME[:TYPE] (text by default; types: text,
number, boolean, date, json). The name must be unique in the workspace.`,
		Example: `  capi data table create quotes --column coin --column price:number
  capi data table create invoices --column total:number --project Finance --folder Reports`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			pid, fid, err := c.placeIDs(cmd.Context(), projectName, folderName)
			if err != nil {
				return err
			}
			cols := []manifest.TableColumn{}
			for _, a := range columns {
				n, ty, ok := strings.Cut(a, ":")
				if !ok {
					ty = "text"
				}
				cols = append(cols, manifest.TableColumn{Name: n, Type: ty})
			}
			var out tableInfo
			body := map[string]any{"name": args[0], "columns": cols, "projectId": pid, "folderId": fid}
			if err := c.Do(cmd.Context(), "POST", c.ws("/tables"), body, &out); err != nil {
				return err
			}
			fmt.Printf("Created table %q.\n", out.Name)
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&columns, "column", nil, "NAME[:TYPE] column (repeat)")
	cmd.Flags().StringVar(&projectName, "project", "", "project to put it in (default: none)")
	cmd.Flags().StringVar(&folderName, "folder", "", "folder of that project (name or path, such as Reports/Daily)")
	return cmd
}

func tableMoveCmd() *cobra.Command {
	var projectName, folderName string
	var none, root bool
	cmd := &cobra.Command{
		Use:   "move NAME",
		Short: "Move a table to another project or folder, or out of any project",
		Long: `Moves a table. Its name, columns and rows stay as they are, so the steps and
apps that use it keep working.`,
		Example: `  capi data table move quotes --project Finance
  capi data table move quotes --project Finance --folder Reports/Daily
  capi data table move quotes --root          # out of its folder, at the top of its project
  capi data table move quotes --no-project`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			body := map[string]any{}
			switch {
			case none && (projectName != "" || folderName != "" || root):
				return errors.New("--no-project goes alone")
			case root && folderName != "":
				return errors.New("use --folder or --root, not both")
			case none:
				body["projectId"], body["folderId"] = "", ""
			default:
				var cur tableInfo
				if err := c.Do(ctx, "GET", c.ws(tablePath(args[0])), nil, &cur); err != nil {
					return err
				}
				pid := cur.ProjectID
				if projectName != "" {
					if pid, _, err = c.placeIDs(ctx, projectName, ""); err != nil {
						return err
					}
					body["projectId"] = pid
				}
				if pid == "" && (folderName != "" || root) {
					return errors.New("the table is in no project: add --project")
				}
				switch {
				case root:
					body["folderId"] = ""
				case folderName != "":
					f, err := c.findFolderCtx(ctx, pid, folderName)
					if err != nil {
						return err
					}
					body["folderId"] = f.ID
				}
			}
			if len(body) == 0 {
				return errors.New("say where: --project, --folder, --root or --no-project")
			}
			if err := c.Do(ctx, "PATCH", c.ws(tablePath(args[0])), body, nil); err != nil {
				return err
			}
			fmt.Printf("Moved table %q.\n", args[0])
			return nil
		},
	}
	cmd.Flags().StringVar(&projectName, "project", "", "project to move it to")
	cmd.Flags().StringVar(&folderName, "folder", "", "folder (in the new project, or the current one)")
	cmd.Flags().BoolVar(&root, "root", false, "out of any folder, at the top of the project")
	cmd.Flags().BoolVar(&none, "no-project", false, "out of any project")
	return cmd
}

func tableAlterCmd() *cobra.Command {
	var add, drop, rename []string
	cmd := &cobra.Command{
		Use:   "alter NAME",
		Short: "Add, rename or drop columns",
		Long: `Changes a table's columns. Types: text, number, boolean, date, json (see:
capi explain table). Dropping a column deletes its values.`,
		Example: `  capi data table alter quotes --add source:text --add when:date
  capi data table alter quotes --rename price=bid --drop note`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ch := map[string]any{}
			var cols []map[string]string
			for _, a := range add {
				n, t, ok := strings.Cut(a, ":")
				if !ok {
					t = "text"
				}
				cols = append(cols, map[string]string{"name": n, "type": t})
			}
			if len(cols) > 0 {
				ch["add"] = cols
			}
			if len(drop) > 0 {
				ch["drop"] = drop
			}
			if len(rename) > 0 {
				m, err := keyValues(rename, true)
				if err != nil {
					return err
				}
				ch["rename"] = m
			}
			if len(ch) == 0 {
				return errors.New("nothing to change: use --add, --rename or --drop")
			}
			c, err := connect()
			if err != nil {
				return err
			}
			if err := c.Do(cmd.Context(), "PATCH", c.ws(tablePath(args[0])), ch, nil); err != nil {
				return err
			}
			fmt.Printf("Changed table %q.\n", args[0])
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&add, "add", nil, "NAME[:TYPE] column to add (repeat)")
	cmd.Flags().StringArrayVar(&rename, "rename", nil, "OLD=NEW column to rename (repeat)")
	cmd.Flags().StringArrayVar(&drop, "drop", nil, "column to drop (repeat)")
	return cmd
}

func tableDropCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:     "rm NAME",
		Aliases: []string{"drop", "remove", "delete"},
		Short:   "Drop a table and all its rows",
		Example: `  capi data table delete old_quotes --yes`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			if err := confirmDelete(yes, "table", args[0]); err != nil {
				return err
			}
			if err := c.Do(cmd.Context(), "DELETE", c.ws(tablePath(args[0])), nil, nil); err != nil {
				return err
			}
			fmt.Printf("Dropped table %q.\n", args[0])
			return nil
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "do not ask")
	return cmd
}

func tableRowsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "rows",
		Short: "List, insert, update and delete a table's rows",
		Long: `Values given with --set KEY=VALUE are read as JSON when they are valid JSON
(numbers, true/false, null, objects, lists, "quoted text"); anything else is
text. Quote to keep digits as text: --set code='"007"'.`,
		Example: `  capi data table rows ls quotes --limit 10 --sort -id
  capi data table rows insert quotes --set coin=USD --set price=5.42
  capi data table rows insert quotes -f rows.json
  capi data table rows update quotes 12 --set price=5.5
  capi data table rows delete quotes 12 13`,
	}
	cmd.AddCommand(tableRowsListCmd(), tableRowsInsertCmd(), tableRowsUpdateCmd(), tableRowsDeleteCmd())
	return cmd
}

func tableRowsListCmd() *cobra.Command {
	var output, where, sortBy string
	var limit, offset int
	cmd := &cobra.Command{
		Use:     "ls TABLE",
		Aliases: []string{"list"},
		Short:   "List rows (filter with --where, order with --sort)",
		Example: `  capi data table rows ls quotes --sort -id --limit 5
  capi data table rows ls quotes --where '[{"column":"price","op":"gt","value":5}]' -o json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			q := url.Values{}
			q.Set("limit", strconv.Itoa(limit))
			if offset > 0 {
				q.Set("offset", strconv.Itoa(offset))
			}
			if sortBy != "" {
				q.Set("sort", sortBy)
			}
			if where != "" {
				q.Set("where", where)
			}
			var page struct {
				Rows  []map[string]any `json:"rows"`
				Total int64            `json:"total"`
			}
			if err := c.Do(cmd.Context(), "GET", c.ws(tablePath(args[0])+"/rows?"+q.Encode()), nil, &page); err != nil {
				return err
			}
			var t tableInfo
			if err := c.Do(cmd.Context(), "GET", c.ws(tablePath(args[0])), nil, &t); err != nil {
				return err
			}
			err = render(output, page.Rows, func(tb *table) {
				head := []string{"ID"}
				for _, col := range t.Columns {
					head = append(head, strings.ToUpper(col.Name))
				}
				tb.head(head...)
				for _, r := range page.Rows {
					row := []string{fmt.Sprint(r["id"])}
					for _, col := range t.Columns {
						row = append(row, cellText(r[col.Name]))
					}
					tb.row(row...)
				}
			})
			if err == nil && (output == "table" || output == "") && int64(len(page.Rows)) < page.Total {
				fmt.Fprintf(os.Stderr, "%d of %d rows (see --limit and --offset)\n", len(page.Rows), page.Total)
			}
			return err
		},
	}
	outputFlag(cmd, &output)
	cmd.Flags().StringVar(&where, "where", "", `filters as JSON: [{"column":"c","op":"eq|ne|gt|gte|lt|lte|contains|in","value":...}]`)
	cmd.Flags().StringVar(&sortBy, "sort", "", "columns to order by, -col for descending (comma-separated)")
	cmd.Flags().IntVar(&limit, "limit", 100, "most rows")
	cmd.Flags().IntVar(&offset, "offset", 0, "rows to skip")
	return cmd
}

func cellText(v any) string {
	switch x := v.(type) {
	case nil:
		return "-"
	case map[string]any, []any:
		b, _ := json.Marshal(x)
		return string(b)
	}
	return fmt.Sprint(v)
}

func tableRowsInsertCmd() *cobra.Command {
	var sets []string
	var data, file string
	cmd := &cobra.Command{
		Use:   "insert TABLE",
		Short: "Insert a row (--set) or rows (a JSON/YAML object or list, --data or -f)",
		Example: `  capi data table rows insert quotes --set coin=USD --set price=5.42
  echo '[{"coin":"EUR","price":6.1},{"coin":"GBP","price":7}]' | capi data table rows insert quotes -f -`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			body, err := readDoc(data, file)
			if err != nil {
				return err
			}
			if len(sets) > 0 {
				if body != nil {
					return errors.New("use --set or --data/--file, not both")
				}
				if body, err = keyValues(sets, false); err != nil {
					return err
				}
			}
			if body == nil {
				return errors.New("give the row with --set KEY=VALUE, --data or -f FILE")
			}
			c, err := connect()
			if err != nil {
				return err
			}
			var rows []map[string]any
			if err := c.Do(cmd.Context(), "POST", c.ws(tablePath(args[0])+"/rows"), body, &rows); err != nil {
				return err
			}
			ids := make([]string, len(rows))
			for i, r := range rows {
				ids[i] = fmt.Sprint(r["id"])
			}
			fmt.Printf("Inserted %d row(s) into %q: id %s\n", len(rows), args[0], strings.Join(ids, ", "))
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&sets, "set", nil, "COLUMN=VALUE (repeat)")
	cmd.Flags().StringVar(&data, "data", "", "a row (object) or rows (list) as JSON or YAML")
	cmd.Flags().StringVarP(&file, "file", "f", "", "file with the row(s) as JSON or YAML; - for standard input")
	return cmd
}

func tableRowsUpdateCmd() *cobra.Command {
	var sets []string
	var data, file string
	cmd := &cobra.Command{
		Use:     "update TABLE ID",
		Short:   "Change columns of a row",
		Example: `  capi data table rows update quotes 12 --set price=5.5 --set note=null`,
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			body, err := readDoc(data, file)
			if err != nil {
				return err
			}
			if len(sets) > 0 {
				if body != nil {
					return errors.New("use --set or --data/--file, not both")
				}
				if body, err = keyValues(sets, false); err != nil {
					return err
				}
			}
			if body == nil {
				return errors.New("give the changes with --set COLUMN=VALUE, --data or -f FILE")
			}
			c, err := connect()
			if err != nil {
				return err
			}
			if err := c.Do(cmd.Context(), "PATCH", c.ws(tablePath(args[0])+"/rows/"+url.PathEscape(args[1])), body, nil); err != nil {
				return err
			}
			fmt.Printf("Updated row %s of %q.\n", args[1], args[0])
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&sets, "set", nil, "COLUMN=VALUE (repeat)")
	cmd.Flags().StringVar(&data, "data", "", "the changes as a JSON or YAML object")
	cmd.Flags().StringVarP(&file, "file", "f", "", "file with the changes; - for standard input")
	return cmd
}

func tableRowsDeleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "rm TABLE ID...",
		Aliases: []string{"delete", "remove"},
		Short:   "Delete rows by id",
		Example: `  capi data table rows delete quotes 12 13`,
		Args:    cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			for _, id := range args[1:] {
				if err := c.Do(cmd.Context(), "DELETE", c.ws(tablePath(args[0])+"/rows/"+url.PathEscape(id)), nil, nil); err != nil {
					return fmt.Errorf("row %s: %w", id, err)
				}
			}
			fmt.Printf("Deleted %d row(s) from %q.\n", len(args)-1, args[0])
			return nil
		},
	}
}

func tableImportCmd() *cobra.Command {
	var create bool
	cmd := &cobra.Command{
		Use:   "import TABLE FILE.csv",
		Short: "Add the rows of a CSV file (first line: column names)",
		Long: `Adds every line of a CSV file as a row. The first line names the columns;
columns the table lacks are added as text. With --create a missing table is
made. FILE "-" reads standard input. Up to 20 MiB.`,
		Example: `  capi data table import quotes quotes.csv --create
  cat export.csv | capi data table import quotes -`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			var in io.Reader = os.Stdin
			if args[1] != "-" {
				f, err := os.Open(args[1])
				if err != nil {
					return err
				}
				defer f.Close()
				in = f
			}
			c, err := connect()
			if err != nil {
				return err
			}
			path := c.ws(tablePath(args[0]) + "/import")
			if create {
				path += "?create=1"
			}
			resp, err := c.Stream(cmd.Context(), "POST", path, in, "text/csv")
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			var out struct {
				Imported int `json:"imported"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
				return fmt.Errorf("unexpected answer from the server: %w", err)
			}
			fmt.Printf("Imported %d row(s) into %q.\n", out.Imported, args[0])
			return nil
		},
	}
	cmd.Flags().BoolVar(&create, "create", false, "create the table when it does not exist")
	return cmd
}

func tableExportCmd() *cobra.Command {
	var out string
	cmd := &cobra.Command{
		Use:     "export TABLE",
		Short:   "Write every row as CSV (up to 100 000)",
		Example: `  capi data table export quotes -o quotes.csv`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			resp, err := c.Stream(cmd.Context(), "GET", c.ws(tablePath(args[0])+"/export.csv"), nil, "")
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if out == "" || out == "-" {
				_, err = io.Copy(os.Stdout, resp.Body)
				return err
			}
			f, err := os.Create(out)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, resp.Body); err != nil {
				f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "Wrote %s\n", out)
			return nil
		},
	}
	cmd.Flags().StringVarP(&out, "output", "o", "", "file to write (default: standard output)")
	return cmd
}

// --- low-code apps ----------------------------------------------------------------------

func lowCodeAppsCmd() *cobra.Command {
	var output, projectName string
	cmd := &cobra.Command{
		Use:     "apps",
		Aliases: []string{"app"},
		Short:   "List low-code apps; print one as YAML, change who can open it or delete it",
		Long: `Apps are pages of blocks bound to the workspace's tables and workflows,
served at /apps/ID (a route gives one a public address). Create or change one with an "app:" file and
capi apply (see: capi explain app). Infrastructure applications
(containers) are under capi infra apps.`,
		Example: `  capi app
  capi app --project Finance
  capi app move prices --project Finance
  capi app show prices > prices.yaml
  capi apply -f prices.yaml
  capi app delete prices --yes`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return delegate(cmd, listCmd(), []string{"apps"}, map[string]string{"output": output, "project": projectName})
		},
	}
	outputFlag(cmd, &output)
	projectFlag(cmd, &projectName, "apps")
	cmd.AddCommand(appMoveCmd())
	var yes bool
	rm := &cobra.Command{
		Use:     "rm SLUG",
		Aliases: []string{"remove", "delete"},
		Short:   "Delete an app (its tables and workflows stay)",
		Example: `  capi app delete prices --yes`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			if err := confirmDelete(yes, "app", args[0]); err != nil {
				return err
			}
			if err := c.Do(cmd.Context(), "DELETE", c.ws("/apps/"+url.PathEscape(args[0])), nil, nil); err != nil {
				return err
			}
			fmt.Printf("Deleted app %q.\n", args[0])
			return nil
		},
	}
	rm.Flags().BoolVar(&yes, "yes", false, "do not ask")
	access := &cobra.Command{
		Use:   "access SLUG internal|restricted|public",
		Short: "Change who can open an app",
		Long: `internal: members of the workspace, signed in. restricted: whoever holds a
personal link (capi app links). public: anyone with the address.`,
		Example: `  capi app access prices public`,
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			path := c.ws("/apps/" + url.PathEscape(args[0]))
			var a map[string]any
			if err := c.Do(cmd.Context(), "GET", path, nil, &a); err != nil {
				return err
			}
			a["access"] = args[1]
			if err := c.Do(cmd.Context(), "PUT", path, a, nil); err != nil {
				return err
			}
			fmt.Printf("App %q is now %s.\n", args[0], args[1])
			return nil
		},
	}
	cmd.AddCommand(appLinksCmd(), access)
	cmd.AddCommand(&cobra.Command{
		Use:     "get SLUG",
		Short:   "Print an app as a YAML file (the format apply takes)",
		Example: `  capi app show prices > prices.yaml`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return delegate(cmd, exportCmd(), args, map[string]string{"app": "true"})
		},
	}, rm)
	return cmd
}
