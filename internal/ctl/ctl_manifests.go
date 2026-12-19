package ctl

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func manifestsCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "manifests",
		Short: "The server's manifests folder: YAML files applied when they change (administrators)",
		Long: `Shows the manifests folder (manifests.dir, data_dir/manifests by default) and
what each file did. The server reads it every few seconds and applies new or
changed files the way capi apply --publish does: workflows, apps,
tables, applications, routes, jobs and images, several per file with ---.

Files directly in the folder go to the oldest workspace; files in a subfolder
go to the workspace with that name (or id). They act as the workspace's
owner. Deleting a file deletes nothing: remove the resource itself.`,
		Example: `  capi admin manifest
  sudo cp site.yaml /opt/capivaraflow/data/manifests/Marketing/`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var out struct {
				Enabled bool   `json:"enabled"`
				Dir     string `json:"dir"`
				Files   []struct {
					Path      string    `json:"path"`
					Workspace string    `json:"workspace"`
					Status    string    `json:"status"`
					Messages  []string  `json:"messages"`
					Error     string    `json:"error"`
					AppliedAt time.Time `json:"appliedAt"`
				} `json:"files"`
			}
			if err := c.Do(cmd.Context(), "GET", "/manifests", nil, &out); err != nil {
				return err
			}
			return render(output, out, func(t *table) {
				if !out.Enabled {
					fmt.Println("The manifests folder is turned off (manifests.dir: off).")
					return
				}
				t.head("FILE", "WORKSPACE", "STATUS", "WHEN", "RESULT")
				for _, f := range out.Files {
					res := strings.Join(f.Messages, "; ")
					if f.Error != "" {
						res = f.Error
					}
					t.row(f.Path, f.Workspace, f.Status, f.AppliedAt.Local().Format("2006-01-02 15:04:05"), res)
				}
				t.flush()
				fmt.Printf("\nFolder: %s\n", out.Dir)
			})
		},
	}
	outputFlag(cmd, &output)
	return cmd
}
