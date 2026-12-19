package ctl

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"capivaraflow/internal/infra/resource"
)

// The infrastructure commands: one group per kind, made from the kinds'
// catalog, with the same grammar for all of them:
//
//	capi infra <kind> list | show NAME | create NAME | edit NAME | delete NAME
//	capi infra <kind> <action> NAME ...      (logs, exec, restart, run…)
//
// Changing replicas, the image or anything else is changing that field
// (edit, or apply a file): there are no separate commands that would
// drift from the stored definition.

// outcome is what create, edit, delete and apply answer.
type outcome struct {
	Kind    string            `json:"kind"`
	Name    string            `json:"name"`
	Action  string            `json:"action"`
	DryRun  bool              `json:"dryRun"`
	Changes []resource.Change `json:"changes"`
	Message string            `json:"message"`
}

func (o outcome) line() string {
	verb := o.Action
	if o.DryRun && o.Action != "unchanged" {
		verb = "would be " + o.Action
	}
	return fmt.Sprintf("%s/%s %s", o.Kind, o.Name, verb)
}

func printOutcomes(list []outcome, output string) error {
	if output == "json" || output == "yaml" {
		return render(output, list, nil)
	}
	for _, o := range list {
		fmt.Println(o.line())
		if ch := resource.FormatChanges(o.Changes); ch != "" && o.Action != "created" && o.Action != "deleted" {
			for _, l := range strings.Split(strings.TrimRight(ch, "\n"), "\n") {
				fmt.Println("  " + l)
			}
		}
	}
	return nil
}

// resourcePath is the API path of a kind, a resource or below it.
func (c *Client) resourcePath(kind, name string, more ...string) string {
	p := "/infra/" + kind
	if name != "" {
		p += "/" + url.PathEscape(name)
	}
	for _, m := range more {
		p += "/" + m
	}
	return c.ws(p)
}

// KindCommands are the groups of every kind.
func KindCommands() []*cobra.Command {
	var out []*cobra.Command
	for _, k := range resource.Kinds() {
		out = append(out, kindCommand(k))
	}
	return out
}

func kindCommand(k resource.Kind) *cobra.Command {
	root := &cobra.Command{
		Use:   k.Name,
		Short: strings.ToUpper(k.Help[:1]) + k.Help[1:],
		Long: fmt.Sprintf(`%s: %s.

The same verbs as every kind: list, show, create, edit, delete; files with
capi apply -f / capi diff -f / capi export --kind %s. Fields: capi explain %s`, k.Title, k.Help, k.Name, k.Name),
		Args: cobra.NoArgs,
	}
	root.AddCommand(kindListCmd(k), kindShowCmd(k))
	if k.Create {
		root.AddCommand(kindWriteCmd(k, "create"))
	}
	if k.Edit {
		root.AddCommand(kindWriteCmd(k, "edit"))
	}
	if k.Delete {
		root.AddCommand(kindDeleteCmd(k))
	}
	for _, a := range k.Actions {
		root.AddCommand(actionCmd(k, a))
	}
	switch k.Name {
	case "pod", "deployment":
		root.AddCommand(podCpCmd(k))
	case "volume":
		root.AddCommand(volumeCpCmd())
	case "image":
		root.AddCommand(imageBuildCmd())
	}
	return root
}

func kindListCmd(k resource.Kind) *cobra.Command {
	var output, project string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the " + k.Name + "s of the workspace",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var list []resource.Object
			if err := c.Do(cmd.Context(), "GET", c.resourcePath(k.Name, "")+projectQuery(project), nil, &list); err != nil {
				return err
			}
			if output == "yaml" {
				objs := make([]resource.Object, 0, len(list))
				for _, o := range list {
					objs = append(objs, o.Clean())
				}
				b, err := resource.EncodeYAML(objs...)
				if err != nil {
					return err
				}
				_, err = os.Stdout.Write(b)
				return err
			}
			return render(output, list, func(t *table) {
				t.head("NAME", "STATE", "SUMMARY", "PROJECT", "AGE")
				for _, o := range list {
					st := resource.Status{State: resource.StateUnknown}
					if o.Status != nil {
						st = *o.Status
					}
					state := st.State
					if st.Reason != "" {
						state += " (" + st.Reason + ")"
					}
					created := ""
					if o.Meta != nil && !o.Meta.CreatedAt.IsZero() {
						created = ago(o.Meta.CreatedAt)
					}
					t.row(o.Name, state, dash(st.Summary), dash(o.Project), dash(created))
				}
			})
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "", "table (default), yaml or json")
	projectFlag(cmd, &project, k.Name+"s")
	return cmd
}

func kindShowCmd(k resource.Kind) *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "show NAME",
		Short: "Show " + article(k.Name) + ": its fields and how it is",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var o resource.Object
			if err := c.Do(cmd.Context(), "GET", c.resourcePath(k.Name, args[0]), nil, &o); err != nil {
				return err
			}
			switch output {
			case "yaml":
				b, err := resource.EncodeYAML(o.Clean())
				if err != nil {
					return err
				}
				_, err = os.Stdout.Write(b)
				return err
			case "json":
				return render("json", o, nil)
			}
			describe(o)
			return nil
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "", "a description (default), yaml (the file) or json")
	return cmd
}

// describe prints a resource for people: how it is, then its file.
func describe(o resource.Object) {
	fmt.Printf("%s/%s\n", o.Kind, o.Name)
	if st := o.Status; st != nil {
		line := "State:    " + st.State
		if st.Summary != "" {
			line += ", " + st.Summary
		}
		fmt.Println(line)
		if st.Reason != "" {
			fmt.Printf("Reason:   %s: %s\n", st.Reason, st.Message)
		}
	}
	if m := o.Meta; m != nil {
		if m.ManagedBy != nil {
			fmt.Printf("Managed:  by the workflow %q (edit it there, or detach it)\n", m.ManagedBy.WorkflowName)
		}
		if m.Owner != "" {
			fmt.Printf("Owner:    %s\n", m.Owner)
		}
		if !m.UpdatedAt.IsZero() {
			fmt.Printf("Changed:  %s\n", ago(m.UpdatedAt))
		}
	}
	if b, err := resource.EncodeYAML(o.Clean()); err == nil {
		fmt.Println("\n" + strings.TrimRight(string(b), "\n"))
	}
	if st := o.Status; st != nil && st.Details != nil {
		if b, err := json.Marshal(st.Details); err == nil {
			var generic any
			_ = json.Unmarshal(b, &generic)
			fmt.Println()
			_ = render("yaml", map[string]any{"status": generic}, nil)
		}
	}
}

// fieldFlags adds a flag per field of the kind; read gives what was
// typed, as an object to create or merge.
func fieldFlags(cmd *cobra.Command, k resource.Kind) func() (resource.Object, error) {
	typed := map[string]*[]string{}
	for _, f := range k.Fields {
		v := new([]string)
		typed[f.Name] = v
		help := f.Help
		if f.Type == "map" {
			help += " (KEY=value, repeat)"
		} else if f.Type == "strings" {
			help += " (repeat, or a,b)"
		} else if f.Type == "object" {
			help += " (JSON)"
		}
		cmd.Flags().StringArrayVar(v, resource.FlagName(f.Name), nil, help)
		if f.Type == "bool" {
			cmd.Flags().Lookup(resource.FlagName(f.Name)).NoOptDefVal = "true"
		}
	}
	sets := cmd.Flags().StringArray("set", nil, "set any field by its path: health.readiness.path=/ready (repeat)")
	labels := cmd.Flags().StringArray("label", nil, "a label, KEY=value (KEY- removes it; repeat)")
	project := cmd.Flags().String("project", "", "the project it is in")
	return func() (resource.Object, error) {
		o := resource.Object{Kind: k.Name, Spec: map[string]any{}}
		for _, f := range k.Fields {
			vals := *typed[f.Name]
			if !cmd.Flags().Changed(resource.FlagName(f.Name)) {
				continue
			}
			v, err := resource.FieldValue(f, vals)
			if err != nil {
				return o, err
			}
			o.Spec[f.Name] = v
		}
		for _, s := range *sets {
			if err := resource.SetPath(o.Spec, s); err != nil {
				return o, err
			}
		}
		if len(*labels) > 0 {
			o.Labels = map[string]string{}
			for _, l := range *labels {
				if key, ok := strings.CutSuffix(l, "-"); ok && !strings.Contains(l, "=") {
					o.Labels[key] = ""
					continue
				}
				key, v, ok := strings.Cut(l, "=")
				if !ok {
					return o, fmt.Errorf("--label %q: write KEY=value", l)
				}
				o.Labels[key] = v
			}
		}
		o.Project = *project
		return o, nil
	}
}

// kindWriteCmd is create or edit.
func kindWriteCmd(k resource.Kind, verb string) *cobra.Command {
	var file, output string
	var dryRun bool
	cmd := &cobra.Command{Args: cobra.ExactArgs(1)}
	if k.ImageNames {
		cmd.Use = verb + " IMAGE"
	} else {
		cmd.Use = verb + " NAME"
	}
	if verb == "create" {
		cmd.Short = "Create " + article(k.Name) + " from flags or a file"
		cmd.Example = createExample(k)
	} else {
		cmd.Short = "Change fields of " + article(k.Name) + "; the others keep their values"
		cmd.Long = `Changes only the fields given (flags, --set or a file with just those fields);
the others keep their values. With no change given, in a terminal, it opens
the resource in your editor ($EDITOR) and saves what you change.`
		cmd.Example = fmt.Sprintf("  capi %s edit NAME --%s ...\n  capi %s edit NAME --set some.field=value\n  capi %s edit NAME", k.Name, resource.FlagName(k.Fields[0].Name), k.Name, k.Name)
		if k.Name == "deployment" {
			cmd.Example = "  capi infra deployment edit api --replicas 5\n  capi infra deployment edit api --image ghcr.io/me/api:1.3\n  capi infra deployment edit api --env LOG_LEVEL=debug\n  capi infra deployment edit api"
		}
	}
	read := fieldFlags(cmd, k)
	cmd.Flags().StringVarP(&file, "file", "f", "", "read the fields from a YAML file (- for standard input)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "only show what would change")
	cmd.Flags().StringVarP(&output, "output", "o", "", "what changed as yaml or json")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		o, err := read()
		if err != nil {
			return err
		}
		if file != "" {
			data, err := readInput(file)
			if err != nil {
				return err
			}
			objs, err := resource.Decode(data)
			if err != nil {
				return err
			}
			if len(objs) != 1 {
				return errors.New("the file holds one resource")
			}
			fromFile := objs[0]
			for key, v := range o.Spec {
				fromFile.Spec[key] = v
			}
			if o.Project != "" {
				fromFile.Project = o.Project
			}
			if o.Labels != nil {
				fromFile.Labels = o.Labels
			}
			o = fromFile
		}
		o.Kind, o.Name = k.Name, args[0]
		c, err := connect()
		if err != nil {
			return err
		}
		if verb == "edit" && file == "" && len(o.Spec) == 0 && o.Labels == nil && o.Project == "" {
			if o, err = editInEditor(cmd.Context(), c, k, args[0]); err != nil {
				return err
			}
		}
		q := ""
		if dryRun {
			q = "?dryRun=1"
		}
		var out outcome
		if verb == "create" {
			err = c.Do(cmd.Context(), "POST", c.resourcePath(k.Name, "")+q, o, &out)
		} else {
			err = c.Do(cmd.Context(), "PATCH", c.resourcePath(k.Name, args[0])+q, o, &out)
		}
		if err != nil {
			return err
		}
		return printOutcomes([]outcome{out}, output)
	}
	return cmd
}

func createExample(k resource.Kind) string {
	switch k.Name {
	case "pod":
		return "  capi infra pod create db --image postgres:17 --env POSTGRES_PASSWORD=secret:db/password --volumes pgdata:/var/lib/postgresql/data"
	case "deployment":
		return "  capi infra deployment create api --image ghcr.io/me/api:1.2 --replicas 3 --ports 8080\n  capi infra deployment create api -f api.yaml"
	case "route":
		return "  capi infra route create api --host api.example.com --to '{\"service\": \"api\", \"port\": 8080}'\n  capi infra route create shop --host shop.example.com --set to.app=shop\n  capi infra route create web --host '*.example.com' --to '{\"split\": [{\"service\": \"v1\", \"port\": 80, \"weight\": 9}, {\"service\": \"v2\", \"port\": 80, \"weight\": 1}]}'"
	case "job":
		return "  capi infra job create backup --image alpine:3 --command sh,-c,'tar czf /backup/x.tgz /data' --schedule '0 3 * * *'"
	case "volume":
		return "  capi infra volume create pgdata --size-mb 2048"
	case "secret":
		return "  capi infra secret create db --data password=s3cret --data user=app"
	case "config":
		return "  capi infra config create nginx --data nginx.conf=\"$(cat nginx.conf)\""
	case "network":
		return "  capi infra network create backend"
	case "service":
		return "  capi infra service create web --match app=web --ports 80"
	case "domain":
		return "  capi infra domain create example.com"
	case "image":
		return "  capi infra image create nginx:1.27-alpine\n  capi infra image create ghcr.io/me/api:1.2 --registry ghcr"
	case "build":
		return "  capi infra build create api --dockerfile \"$(cat Dockerfile)\""
	}
	return ""
}

// editInEditor opens the resource's file in $EDITOR and returns what the
// person changed.
func editInEditor(ctx context.Context, c *Client, k resource.Kind, name string) (resource.Object, error) {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return resource.Object{}, errors.New("say what to change (flags, --set or -f FILE)")
	}
	var cur resource.Object
	if err := c.Do(ctx, "GET", c.resourcePath(k.Name, name), nil, &cur); err != nil {
		return cur, err
	}
	b, err := resource.EncodeYAML(cur.Clean())
	if err != nil {
		return cur, err
	}
	f, err := os.CreateTemp("", "capi-"+k.Name+"-*.yaml")
	if err != nil {
		return cur, err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(b); err != nil {
		return cur, err
	}
	f.Close()
	editor := os.Getenv("VISUAL")
	if editor == "" {
		editor = os.Getenv("EDITOR")
	}
	if editor == "" {
		editor = "vi"
	}
	parts := strings.Fields(editor)
	run := exec.CommandContext(ctx, parts[0], append(parts[1:], f.Name())...)
	run.Stdin, run.Stdout, run.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := run.Run(); err != nil {
		return cur, fmt.Errorf("the editor ended with an error: %w", err)
	}
	after, err := os.ReadFile(f.Name())
	if err != nil {
		return cur, err
	}
	objs, err := resource.Decode(after)
	if err != nil {
		return cur, err
	}
	if len(objs) != 1 {
		return cur, errors.New("the file holds one resource")
	}
	o := objs[0]
	// A field taken out of the file is removed.
	for key := range cur.Spec {
		if _, ok := o.Spec[key]; !ok {
			o.Spec[key] = nil
		}
	}
	// So is a label (an empty value removes it).
	for key := range cur.Labels {
		if _, ok := o.Labels[key]; !ok {
			if o.Labels == nil {
				o.Labels = map[string]string{}
			}
			o.Labels[key] = ""
		}
	}
	return o, nil
}

func kindDeleteCmd(k resource.Kind) *cobra.Command {
	var yes, dryRun bool
	var output string
	cmd := &cobra.Command{
		Use:   "delete NAME",
		Short: "Delete " + article(k.Name),
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			if !dryRun {
				if err := confirmDelete(yes, k.Name, args[0]); err != nil {
					return err
				}
			}
			q := ""
			if dryRun {
				q = "?dryRun=1"
			}
			var out outcome
			if err := c.Do(cmd.Context(), "DELETE", c.resourcePath(k.Name, args[0])+q, nil, &out); err != nil {
				return err
			}
			return printOutcomes([]outcome{out}, output)
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask first")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "only check it could be deleted")
	cmd.Flags().StringVarP(&output, "output", "o", "", "the answer as yaml or json")
	return cmd
}

// actionCmd is one action of a kind: capi infra deployment restart api.
func actionCmd(k resource.Kind, a resource.Action) *cobra.Command {
	cmd := &cobra.Command{Use: a.Name + " NAME", Short: strings.ToUpper(a.Help[:1]) + a.Help[1:], Args: cobra.ExactArgs(1)}
	if a.Scope == resource.ScopeKind {
		cmd.Use, cmd.Args = a.Name, cobra.NoArgs
	}
	switch a.Mode {
	case resource.ModeStream:
		if k.Name == "pod" || k.Name == "deployment" {
			return logsCmd2(k, cmd)
		}
	case resource.ModeTerminal:
		return shellCmd(k, cmd)
	case resource.ModeTunnel:
		return portForwardCmd(k, cmd)
	}
	if a.Name == "exec" {
		return execCmd2(k, cmd)
	}
	typed := map[string]*[]string{}
	for _, f := range a.Args {
		v := new([]string)
		typed[f.Name] = v
		cmd.Flags().StringArrayVar(v, resource.FlagName(f.Name), nil, f.Help)
		if f.Type == "bool" {
			cmd.Flags().Lookup(resource.FlagName(f.Name)).NoOptDefVal = "true"
		}
	}
	var output string
	var dryRun bool
	cmd.Flags().StringVarP(&output, "output", "o", "", "the answer as yaml (default) or json")
	if a.Write {
		cmd.Flags().BoolVar(&dryRun, "dry-run", false, "only say what it would do")
	}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		c, err := connect()
		if err != nil {
			return err
		}
		in := map[string]any{}
		for _, f := range a.Args {
			if !cmd.Flags().Changed(resource.FlagName(f.Name)) {
				continue
			}
			v, err := resource.FieldValue(f, *typed[f.Name])
			if err != nil {
				return err
			}
			in[f.Name] = v
		}
		name := ""
		if len(args) == 1 {
			name = args[0]
		}
		var out any
		if err := c.Do(cmd.Context(), "POST", c.resourcePath(k.Name, name, "actions", a.Name), map[string]any{"args": in, "dryRun": dryRun}, &out); err != nil {
			return err
		}
		return printAction(a.Name, out, output)
	}
	return cmd
}

// printAction shows an action's answer: plain text for output and
// messages, YAML for the rest.
func printAction(action string, out any, output string) error {
	if output == "" {
		if m, ok := out.(map[string]any); ok {
			if text, ok := m["output"].(string); ok && len(m) <= 3 {
				fmt.Print(text)
				if text != "" && !strings.HasSuffix(text, "\n") {
					fmt.Println()
				}
				return nil
			}
			if msg, ok := m["message"].(string); ok && len(m) == 1 {
				fmt.Println(msg)
				return nil
			}
			if body, ok := m["body"].(string); ok && (action == "request" || action == "check") {
				if u, ok := m["url"].(string); ok {
					fmt.Printf("GET %s\n", u)
				}
				if n, ok := m["note"].(string); ok && n != "" {
					fmt.Println(n)
				}
				fmt.Printf("HTTP %v\n", m["status"])
				fmt.Println(body)
				return nil
			}
			if content, ok := m["content"].(string); ok && action == "read" {
				fmt.Print(content)
				return nil
			}
		}
		if list, ok := out.([]any); ok && (action == "logs" || action == "usage") && accessShaped(list) {
			printAccess(action, list)
			return nil
		}
		output = "yaml"
	}
	return render(output, out, nil)
}

// accessShaped reports whether a list is a route's access log or usage.
func accessShaped(list []any) bool {
	if len(list) == 0 {
		return true
	}
	m, ok := list[0].(map[string]any)
	if !ok {
		return false
	}
	_, req := m["requests"]
	_, status := m["status"]
	_, path := m["path"]
	return req || (status && path)
}

// printAccess shows a route's requests one per line, the way a web server
// logs them, or each route's usage as a table.
func printAccess(action string, list []any) {
	if len(list) == 0 {
		if action == "usage" {
			fmt.Println("no requests in that time")
		} else {
			fmt.Println("no requests")
		}
		return
	}
	num := func(v any) int64 {
		f, _ := v.(float64)
		return int64(f)
	}
	str := func(v any) string { s, _ := v.(string); return s }
	if action == "usage" {
		t := newTable()
		t.head("ROUTE", "REQUESTS", "5XX", "4XX", "SENT", "AVG", "MAX", "LAST")
		for _, x := range list {
			m, _ := x.(map[string]any)
			t.row(str(m["route"]), fmt.Sprint(num(m["requests"])), fmt.Sprint(num(m["errors"])), fmt.Sprint(num(m["clientErrors"])),
				humanBytes(num(m["bytes"])), fmt.Sprintf("%dms", num(m["avgMs"])), fmt.Sprintf("%dms", num(m["maxMs"])), shortTime(str(m["last"])))
		}
		t.flush()
		return
	}
	for _, x := range list {
		m, _ := x.(map[string]any)
		line := fmt.Sprintf("%s %s %s %s%s %d %s %dms", shortTime(str(m["at"])), str(m["ip"]), str(m["method"]), str(m["host"]), str(m["path"]),
			num(m["status"]), humanBytes(num(m["bytes"])), num(m["durationMs"]))
		if s := str(m["service"]); s != "" {
			line += " → " + s
		}
		fmt.Println(line)
	}
}

// shortTime is an RFC 3339 time in this machine's zone, to the second.
func shortTime(s string) string {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return s
	}
	return t.Local().Format("2006-01-02 15:04:05")
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1fGB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1fMB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1fKB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%dB", n)
}

// logsCmd2 prints a pod's or deployment's output, every pod's lines
// marked with its name; -f keeps printing new lines.
func logsCmd2(k resource.Kind, cmd *cobra.Command) *cobra.Command {
	var follow bool
	var tail int
	var pod string
	cmd.Example = fmt.Sprintf("  capi %s logs api\n  capi %s logs api -f\n  capi %s logs api --tail 50 --pod api-1a2b", k.Name, k.Name, k.Name)
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "keep printing new lines")
	cmd.Flags().IntVar(&tail, "tail", 200, "how many of the last lines")
	cmd.Flags().StringVar(&pod, "pod", "", "only this pod")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		c, err := connect()
		if err != nil {
			return err
		}
		q := url.Values{"tail": {strconv.Itoa(tail)}}
		if follow {
			q.Set("follow", "1")
		}
		if pod != "" {
			q.Set("pod", pod)
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
		defer stop()
		resp, err := c.Stream(ctx, "GET", c.resourcePath(k.Name, args[0], "logs")+"?"+q.Encode(), nil, "")
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		_, err = io.Copy(os.Stdout, resp.Body)
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	return cmd
}

func execCmd2(k resource.Kind, cmd *cobra.Command) *cobra.Command {
	var pod, user, workDir string
	var env []string
	var tty, interactive bool
	cmd.Use = "exec NAME -- COMMAND [ARGS...]"
	cmd.Args = cobra.MinimumNArgs(2)
	cmd.Long = `Runs a command in a pod (of the deployment: the first ready one, or --pod) and
prints what it writes; capi ends with the command's exit code. Input piped to
capi is given to the command. With -it the command gets a terminal joined to
this one (the same as capi ` + k.Name + ` shell NAME -- COMMAND).`
	cmd.Example = fmt.Sprintf("  capi %s exec api -- ls -la /app\n  echo 'select 1' | capi %s exec db -- psql -U postgres\n  capi %s exec -it api -- sh", k.Name, k.Name, k.Name)
	cmd.Flags().StringVar(&pod, "pod", "", "in this pod")
	cmd.Flags().StringVarP(&user, "user", "u", "", "user to run as")
	cmd.Flags().StringVarP(&workDir, "workdir", "w", "", "folder to run in")
	cmd.Flags().StringArrayVarP(&env, "env", "e", nil, "variable, KEY=VALUE (repeat)")
	cmd.Flags().BoolVarP(&tty, "tty", "t", false, "give the command a terminal")
	cmd.Flags().BoolVarP(&interactive, "interactive", "i", false, "keep input open (with -t)")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		c, err := connect()
		if err != nil {
			return err
		}
		q := ""
		if pod != "" {
			q = "?pod=" + url.QueryEscape(pod)
		}
		if tty {
			code, err := c.terminal(cmd.Context(), strings.TrimPrefix(c.resourcePath(k.Name, args[0], "shell"), c.ws(""))+q, args[1:], user)
			return exitWith(code, err)
		}
		body := map[string]any{"cmd": args[1:], "workDir": workDir, "user": user}
		if len(env) > 0 {
			m := map[string]string{}
			for _, kv := range env {
				key, v, _ := strings.Cut(kv, "=")
				m[key] = v
			}
			body["env"] = m
		}
		if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice == 0 {
			data, err := io.ReadAll(io.LimitReader(os.Stdin, 16<<20))
			if err != nil {
				return err
			}
			body["stdin"] = string(data)
		}
		code, err := c.exec(cmd.Context(), strings.TrimPrefix(c.resourcePath(k.Name, args[0], "exec"), c.ws(""))+q, body, os.Stdout, os.Stderr)
		return exitWith(code, err)
	}
	return cmd
}

func exitWith(code int, err error) error {
	if err != nil {
		return err
	}
	if code != 0 {
		os.Exit(code)
	}
	return nil
}

func shellCmd(k resource.Kind, cmd *cobra.Command) *cobra.Command {
	var pod, user string
	cmd.Use = "shell NAME [-- COMMAND [ARGS...]]"
	cmd.Args = cobra.MinimumNArgs(1)
	cmd.Long = `Opens a terminal in a pod: bash where the image has it, else sh, or the
command after "--". It needs a role that may change the workspace, is
recorded in the activity log, and closes after 30 minutes with nothing typed.`
	cmd.Example = fmt.Sprintf("  capi %s shell api\n  capi %s shell db -u postgres -- psql", k.Name, k.Name)
	cmd.Flags().StringVar(&pod, "pod", "", "in this pod (default: the first ready one)")
	cmd.Flags().StringVarP(&user, "user", "u", "", "user to run as")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		c, err := connect()
		if err != nil {
			return err
		}
		q := ""
		if pod != "" {
			q = "?pod=" + url.QueryEscape(pod)
		}
		code, err := c.terminal(cmd.Context(), strings.TrimPrefix(c.resourcePath(k.Name, args[0], "shell"), c.ws(""))+q, args[1:], user)
		return exitWith(code, err)
	}
	return cmd
}

// portForwardCmd listens on this machine and carries each connection to a
// port of the pod, deployment or service, through the server.
func portForwardCmd(k resource.Kind, cmd *cobra.Command) *cobra.Command {
	var address string
	cmd.Use = "port-forward NAME [LOCAL:]PORT"
	cmd.Args = cobra.ExactArgs(2)
	cmd.Long = `Opens a port on this machine that reaches a port of the ` + k.Name + ` on the server,
through an authenticated tunnel (the same rights as editing it). Each
connection goes to a ready pod; if pods are replaced, new connections reach
the new ones. Stop it with Ctrl+C.`
	cmd.Example = fmt.Sprintf("  capi %s port-forward api 8080          # localhost:8080 -> api:8080\n  capi %s port-forward api 9000:8080     # localhost:9000 -> api:8080", k.Name, k.Name)
	cmd.Flags().StringVar(&address, "address", "127.0.0.1", "the local address to listen on")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		local, remote, ok := strings.Cut(args[1], ":")
		if !ok {
			remote = local
		}
		port, err := strconv.Atoi(remote)
		if err != nil || port < 1 || port > 65535 {
			return fmt.Errorf("%q: write PORT or LOCAL:PORT", args[1])
		}
		c, err := connect()
		if err != nil {
			return err
		}
		ln, err := net.Listen("tcp", net.JoinHostPort(address, local))
		if err != nil {
			return err
		}
		defer ln.Close()
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
		defer stop()
		go func() { <-ctx.Done(); ln.Close() }()
		fmt.Fprintf(os.Stderr, "Forwarding %s -> %s/%s:%d (Ctrl+C to stop)\n", ln.Addr(), k.Name, args[0], port)
		path := c.resourcePath(k.Name, args[0], "port-forward") + "?port=" + strconv.Itoa(port)
		var wg sync.WaitGroup
		for {
			conn, err := ln.Accept()
			if err != nil {
				wg.Wait()
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer conn.Close()
				if err := c.tunnel(ctx, path, conn); err != nil {
					fmt.Fprintf(os.Stderr, "connection from %s: %v\n", conn.RemoteAddr(), err)
				}
			}()
		}
	}
	return cmd
}

// tunnel carries one local connection over a WebSocket to path.
func (c *Client) tunnel(ctx context.Context, path string, conn net.Conn) error {
	hc := *c.http
	hc.Timeout = 0
	addr := "ws" + strings.TrimPrefix(c.Server, "http") + "/api/v1" + path
	ws, resp, err := websocket.Dial(ctx, addr, &websocket.DialOptions{HTTPClient: &hc,
		HTTPHeader: http.Header{"Authorization": {"Bearer " + c.Token}, "User-Agent": {"capivaraflow-ctl"}}})
	if err != nil {
		if resp != nil && resp.Body != nil {
			var e struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.NewDecoder(resp.Body).Decode(&e) == nil && e.Error.Message != "" {
				return errors.New(e.Error.Message)
			}
		}
		return err
	}
	defer ws.CloseNow()
	ws.SetReadLimit(1 << 20)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		defer cancel()
		buf := make([]byte, 32<<10)
		for {
			n, err := conn.Read(buf)
			if n > 0 {
				if werr := ws.Write(ctx, websocket.MessageBinary, buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	for {
		_, data, err := ws.Read(ctx)
		if err != nil {
			return nil
		}
		if _, err := conn.Write(data); err != nil {
			return nil
		}
	}
}

// podCpCmd copies files between this machine and a pod (with tar and
// base64 in the pod's image, as most have).
func podCpCmd(k resource.Kind) *cobra.Command {
	var pod string
	cmd := &cobra.Command{
		Use:   "cp SRC DST",
		Short: "Copy files between this machine and a pod (NAME:PATH on the pod's side)",
		Long: `Copies a file or folder into a pod or out of it. The side in the pod is
NAME:PATH. It uses tar and base64 inside the pod (most images have them) and
copies up to 16 MB at a time. Files in a pod are lost when it is replaced:
keep data in a volume (capi infra volume cp).`,
		Example: fmt.Sprintf("  capi %s cp api:/app/config.json .\n  capi %s cp ./fixtures api:/tmp/fixtures", k.Name, k.Name),
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			q := ""
			if pod != "" {
				q = "?pod=" + url.QueryEscape(pod)
			}
			src, dst := args[0], args[1]
			sName, sPath, sRemote := remoteRef(src)
			dName, dPath, dRemote := remoteRef(dst)
			switch {
			case sRemote && !dRemote:
				execPath := strings.TrimPrefix(c.resourcePath(k.Name, sName, "exec"), c.ws("")) + q
				var out, errOut bytes.Buffer
				dir, base := path.Split(path.Clean(sPath))
				if dir == "" {
					dir = "."
				}
				code, err := c.exec(cmd.Context(), execPath, map[string]any{"cmd": []string{"sh", "-c", `tar cf - -C "$1" "$2" | base64`, "sh", dir, base}}, &out, &errOut)
				if err != nil {
					return err
				}
				if code != 0 {
					return fmt.Errorf("copy failed: %s", strings.TrimSpace(errOut.String()))
				}
				data, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(out.String()), ""))
				if err != nil {
					return fmt.Errorf("the pod's answer is not readable: %w", err)
				}
				return untar(bytes.NewReader(data), dst)
			case dRemote && !sRemote:
				var buf bytes.Buffer
				if err := tarPath(src, &buf); err != nil {
					return err
				}
				if buf.Len() > 16<<20 {
					return errors.New("at most 16 MB at a time; use a volume for more (capi infra volume cp)")
				}
				execPath := strings.TrimPrefix(c.resourcePath(k.Name, dName, "exec"), c.ws("")) + q
				var errOut bytes.Buffer
				code, err := c.exec(cmd.Context(), execPath, map[string]any{"cmd": []string{"sh", "-c", `mkdir -p "$1" && base64 -d | tar xf - -C "$1"`, "sh", dPath},
					"stdin": base64.StdEncoding.EncodeToString(buf.Bytes())}, io.Discard, &errOut)
				if err != nil {
					return err
				}
				if code != 0 {
					return fmt.Errorf("copy failed: %s", strings.TrimSpace(errOut.String()))
				}
				return nil
			}
			return errors.New("one side is NAME:PATH in the pod, the other a path here")
		},
	}
	cmd.Flags().StringVar(&pod, "pod", "", "this pod (default: the first ready one)")
	return cmd
}

// remoteRef splits NAME:PATH (a local path has no colon before a slash).
func remoteRef(s string) (name, p string, ok bool) {
	name, p, ok = strings.Cut(s, ":")
	if !ok || name == "" || strings.ContainsAny(name, `/\`) || p == "" {
		return "", "", false
	}
	return name, p, true
}

// tarPath writes a file or a folder (by its own name) as a tar archive.
func tarPath(src string, w io.Writer) error {
	if _, err := os.Lstat(src); err != nil {
		return err
	}
	tw := tar.NewWriter(w)
	base := filepath.Dir(filepath.Clean(src))
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		link := ""
		if fi.Mode()&fs.ModeSymlink != 0 {
			if link, err = os.Readlink(p); err != nil {
				return err
			}
		}
		hdr, err := tar.FileInfoHeader(fi, link)
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(base, p)
		hdr.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if fi.Mode().IsRegular() {
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			defer f.Close()
			if _, err := io.Copy(tw, f); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

// untar writes an archive from a pod into dst: a folder that exists gets
// the entries inside it; otherwise a single file is written as dst.
func untar(r io.Reader, dst string) error {
	tr := tar.NewReader(r)
	into := false
	if fi, err := os.Stat(dst); err == nil && fi.IsDir() {
		into = true
	}
	first := true
	root := ""
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := path.Clean(hdr.Name)
		if name == ".." || strings.HasPrefix(name, "../") || path.IsAbs(name) {
			return fmt.Errorf("the archive has an unsafe path %q", hdr.Name)
		}
		if first {
			root = strings.SplitN(name, "/", 2)[0]
			first = false
		}
		target := filepath.Join(dst, filepath.FromSlash(name))
		if !into {
			// dst is the new name of the copied file or folder.
			rest := strings.TrimPrefix(strings.TrimPrefix(name, root), "/")
			target = filepath.Join(dst, filepath.FromSlash(rest))
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode).Perm())
			if err != nil {
				return err
			}
			_, err = io.Copy(f, io.LimitReader(tr, 1<<30))
			f.Close()
			if err != nil {
				return err
			}
		}
	}
}

// --- files of any kind --------------------------------------------------------

// isResourceFile tells whether a YAML document is an infrastructure
// resource (it starts with kind:).
func isResourceFile(data []byte) bool {
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if l == "" || strings.HasPrefix(l, "#") || l == "---" {
			continue
		}
		if v, ok := strings.CutPrefix(l, "kind:"); ok {
			return resource.KindOf(strings.Trim(strings.TrimSpace(v), `"'`)) != nil
		}
		if strings.HasPrefix(l, "apiVersion:") {
			continue
		}
		return false
	}
	return false
}

// applyResources applies infrastructure files (all their documents at
// once: the server orders them) and prints what happened.
func applyResources(ctx context.Context, c *Client, data []byte, dryRun bool, diff bool, output string) error {
	path, body := "/infra/apply", map[string]any{"yaml": string(data), "dryRun": dryRun}
	if diff {
		path = "/infra/diff"
	}
	var res struct {
		Results []outcome `json:"results"`
		Error   *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	err := c.Do(ctx, "POST", c.ws(path), body, &res)
	var ae *APIError
	if errors.As(err, &ae) && len(ae.Body) > 0 {
		_ = json.Unmarshal(ae.Body, &res)
	}
	if perr := printOutcomes(res.Results, output); perr != nil {
		return perr
	}
	return err
}

func diffCmd() *cobra.Command {
	var files []string
	var output string
	cmd := &cobra.Command{
		Use:   "diff -f FILE",
		Short: "Show what capi apply would change in the infrastructure, without changing it",
		Example: `  capi diff -f api.yaml
  capi diff -f infra/ -o json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if len(files) == 0 {
				return errors.New("name a file with -f")
			}
			c, err := connect()
			if err != nil {
				return err
			}
			var all []byte
			for _, f := range files {
				data, err := readInput(f)
				if err != nil {
					return err
				}
				all = append(all, []byte("\n---\n")...)
				all = append(all, data...)
			}
			return applyResources(cmd.Context(), c, all, true, true, output)
		},
	}
	cmd.Flags().StringSliceVarP(&files, "file", "f", nil, "infrastructure file (repeat for several; - for standard input)")
	cmd.Flags().StringVarP(&output, "output", "o", "", "yaml or json")
	return cmd
}
