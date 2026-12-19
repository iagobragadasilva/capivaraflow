package ctl

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"github.com/spf13/cobra"
)

// Projects in capi infra: a PROJECT column, --project to list one project's
// resources ("none": those in no project), and a move.

// projectQuery is the ?project= of a list ("" when not filtered); the API
// takes a project's id or name, or "none".
func projectQuery(name string) string {
	if name == "" {
		return ""
	}
	return "?project=" + url.QueryEscape(name)
}

// projectNamer names project ids ("-" for none), loading the projects once.
func (c *Client) projectNamer(ctx context.Context) (func(string) string, error) {
	ps, err := c.projects(ctx)
	if err != nil {
		return nil, err
	}
	return func(id string) string {
		if id == "" {
			return "-"
		}
		return projectNameOf(ps, id)
	}, nil
}

// projectFlag adds --project to a list command.
func projectFlag(cmd *cobra.Command, to *string, what string) {
	cmd.Flags().StringVar(to, "project", "", `only the `+what+` of this project ("none": those in no project)`)
}

// appMoveCmd moves a low-code app to another project.
func appMoveCmd() *cobra.Command {
	return moveToProjectCmd("app", "/apps", "capi app")
}

func moveToProjectCmd(kind, path, prefix string) *cobra.Command {
	var projectName string
	var none bool
	cmd := &cobra.Command{
		Use:   "move NAME (--project PROJECT | --no-project)",
		Short: "Move " + article(kind) + " to another project, or out of any project",
		Long: `Moves ` + article(kind) + ` to another project of the workspace. Its name stays,
so everything that reaches it by name (networks, routes, volume mounts, steps)
keeps working, and nothing restarts.`,
		Example: fmt.Sprintf("  %s move NAME --project \"Web shop\"\n  %s move NAME --no-project", prefix, prefix),
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if none == (projectName != "") {
				return errors.New("say where: --project NAME, or --no-project")
			}
			c, err := connect()
			if err != nil {
				return err
			}
			to := ""
			if !none {
				ps, err := c.projects(cmd.Context())
				if err != nil {
					return err
				}
				p, err := findProject(ps, projectName)
				if err != nil {
					return err
				}
				to = p.ID
			}
			var out struct {
				Name string `json:"name"`
				From string `json:"from"`
				To   string `json:"to"`
			}
			if err := c.Do(cmd.Context(), "POST", c.ws(path+"/"+url.PathEscape(args[0])+"/move"), map[string]any{"projectId": to}, &out); err != nil {
				return err
			}
			switch {
			case out.From == out.To:
				fmt.Printf("%s %q is already there.\n", kind, out.Name)
			case none:
				fmt.Printf("Moved %s %q out of its project.\n", kind, out.Name)
			default:
				fmt.Printf("Moved %s %q to project %s.\n", kind, out.Name, projectName)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&projectName, "project", "", "the project to move it to (name or id)")
	cmd.Flags().BoolVar(&none, "no-project", false, "take it out of any project")
	return cmd
}

func article(kind string) string {
	switch kind {
	case "application", "image", "app":
		return "an " + kind
	}
	return "a " + kind
}
