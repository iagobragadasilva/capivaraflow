package ctl

import (
	"github.com/spf13/cobra"

	"capivaraflow/internal/infra/resource"
)

// orphansCmd lists what workflows let go: the volumes and secrets a
// workflow stopped declaring, and the resources of a deleted workflow that
// were kept. Each one is changed by hand again, or attached to a workflow.
func orphansCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "orphans",
		Short: "List the resources workflows let go that nobody has taken",
		Long: `A workflow's steps declare its infrastructure. A volume or secret whose step
is removed, and every resource of a deleted workflow that was kept, have no
owner: they keep working and are listed here until they are changed by hand
or attached to a workflow (capi KIND attach NAME --workflow WORKFLOW).`,
		Example: `  capi infra orphans
  capi infra volume attach data --workflow "Shop"`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var list []resource.Object
			if err := c.Do(cmd.Context(), "GET", c.ws("/infra/orphans"), nil, &list); err != nil {
				return err
			}
			return render(output, list, func(t *table) {
				t.head("KIND", "NAME", "LET GO BY", "AGE")
				for _, o := range list {
					from, created := "", ""
					if o.Meta != nil {
						from = o.Meta.ReleasedFrom
						if !o.Meta.CreatedAt.IsZero() {
							created = ago(o.Meta.CreatedAt)
						}
					}
					t.row(o.Kind, o.Name, dash(from), dash(created))
				}
			})
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "", "table (default) or json")
	return cmd
}
