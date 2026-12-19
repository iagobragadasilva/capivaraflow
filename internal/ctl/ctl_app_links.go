package ctl

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/spf13/cobra"

	"capivaraflow/internal/domain"
)

// appLinksCmd manages the personal links of a restricted app.
func appLinksCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:     "links APP",
		Aliases: []string{"link"},
		Short:   "Personal links to a restricted app: list, create, take back",
		Long: `An app whose access is "restricted" opens for the workspace's members and for
whoever holds one of its personal links. Each person gets their own link, with
no account or password, and one can be taken back without touching the others.
The link is printed once, when it is made: only a hash of its key is stored.`,
		Example: `  capi app links orders
  capi app links create orders --for "Maria"
  capi app links delete orders 01a2...`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var list []domain.AppLink
			if err := c.Do(cmd.Context(), "GET", c.ws("/apps/"+url.PathEscape(args[0])+"/links"), nil, &list); err != nil {
				return err
			}
			return render(output, list, func(t *table) {
				t.head("ID", "FOR", "LAST OPENED", "CREATED")
				for _, l := range list {
					used := "never"
					if l.LastUsedAt != nil {
						used = ago(*l.LastUsedAt)
					}
					t.row(l.ID, l.Label, used, ago(l.CreatedAt))
				}
			})
		},
	}
	outputFlag(cmd, &output)
	var who string
	create := &cobra.Command{
		Use:     "create APP --for NAME",
		Aliases: []string{"new", "add"},
		Short:   "Make a personal link for one person (printed once)",
		Example: `  capi app links create orders --for "Maria"`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var out struct {
				Link domain.AppLink `json:"link"`
				Path string         `json:"path"`
			}
			if err := c.Do(cmd.Context(), "POST", c.ws("/apps/"+url.PathEscape(args[0])+"/links"), map[string]any{"label": who}, &out); err != nil {
				return err
			}
			fmt.Printf("Link for %s (not shown again):\n%s%s\n", out.Link.Label, strings.TrimRight(c.Server, "/"), out.Path)
			return nil
		},
	}
	create.Flags().StringVar(&who, "for", "", "who the link is for (a note of yours)")
	_ = create.MarkFlagRequired("for")
	cmd.AddCommand(create, &cobra.Command{
		Use:     "rm APP ID",
		Aliases: []string{"remove", "delete"},
		Short:   "Take a personal link back (that person stops seeing the app)",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			if err := c.Do(cmd.Context(), "DELETE", c.ws("/apps/"+url.PathEscape(args[0])+"/links/"+url.PathEscape(args[1])), nil, nil); err != nil {
				return err
			}
			fmt.Println("Link taken back.")
			return nil
		},
	})
	return cmd
}
